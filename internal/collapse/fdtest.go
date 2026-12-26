// Package collapse implements the scoped, advisory functional-dependency (FD)
// detector described in the WS3 correlation spike (ISI-8515) and approved for
// build under ISI-8543.
//
// It finds pairs of high-cardinality attributes within the same signal+scope
// whose VALUES are functionally dependent — one determines the other, or the
// two are 1:1 equivalent — and emits confidence-scored "collapse candidates".
// Such pairs multiply series/cardinality for zero added dimensionality, and are
// invisible to the per-attribute WS3/WS4 heuristics by construction.
//
// The test is decidable from cardinalities alone (no joint value histogram):
// maintain distinct(X), distinct(Y) and distinct(X‖Y) over the records where
// both attributes are present, using HyperLogLog. Then:
//
//	distinct(joint) ≈ distinct(X) ≈ distinct(Y)  ⇒ 1:1 equivalent  (collapse to one)
//	distinct(joint) ≈ max(distinct(X),distinct(Y)) ⇒ smaller is determined by larger (redundant)
//	distinct(joint) ≫ max(distinct(X),distinct(Y)) ⇒ independent    (keep both)
//
// Output is ADVISORY ONLY — surfaced into the WS1/WS3 recommendation view,
// opt-in, never auto-enforced (correlation ≠ safe-to-collapse).
package collapse

import (
	"sort"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
)

// Scope identifies the (signal, scope) bucket a candidate pair lives in.
// Candidate pairs are only formed within the same Scope — cross-scope
// correlation is semantically noisy and rarely actionable (per the spike).
type Scope struct {
	Signal string `json:"signal"`
	Scope  string `json:"scope"`
}

// Record is one observed telemetry record (a span, a metric datapoint, or a
// log record): its attribute name→value map plus the signal+scope it belongs
// to. This is the record-level sample the validation gate measures over.
type Record struct {
	Scope Scope
	Attrs map[string]string
}

// Relation classifies the value relationship between a candidate pair.
type Relation string

const (
	// RelationEquivalent — X and Y are 1:1; they carry the same information.
	RelationEquivalent Relation = "equivalent"
	// RelationDetermined — one attribute is a function of the other; the
	// determined (lower-cardinality) attribute is redundant given the key.
	RelationDetermined Relation = "determined"
	// RelationIndependent — values vary independently; keep both.
	RelationIndependent Relation = "independent"
)

// Candidate is a scored collapse candidate for an attribute pair.
type Candidate struct {
	Scope     Scope    `json:"scope"`
	A         string   `json:"a"`
	B         string   `json:"b"`
	CardA     int64    `json:"card_a"`
	CardB     int64    `json:"card_b"`
	CardJoint int64    `json:"card_joint"`
	Relation  Relation `json:"relation"`
	// Redundant is the attribute recommended for collapse. For a determined
	// pair it is the lower-cardinality (derivable) attribute; for an
	// equivalent pair either works, so Redundant holds the lower-cardinality
	// member by convention.
	Redundant string `json:"redundant"`
	// Confidence is 0..1: how cleanly the cardinality ratio matches the FD
	// bound, scaled by the tolerance band. 1.0 == exact.
	Confidence float64 `json:"confidence"`
	// Samples is the number of records where both A and B were present.
	Samples int `json:"samples"`
	// NovelVsWS3 is true when the redundant attribute is NOT already flagged
	// for removal by the per-attribute WS3 heuristics — i.e. this candidate
	// represents redundancy WS3 cannot see. This is the gate metric.
	NovelVsWS3 bool `json:"novel_vs_ws3"`
}

// Config tunes the detector. Zero values fall back to the defaults below.
type Config struct {
	// HighCardinalityThreshold: only attributes whose distinct count is at
	// least this are considered (collapsing low-card attrs saves nothing).
	HighCardinalityThreshold int64
	// MaxCandidatesPerScope bounds the candidate set to the top-N highest
	// cardinality attributes per scope, so pair space is O(N²) not O(A²).
	MaxCandidatesPerScope int
	// HLLPrecision is the HyperLogLog precision p for the per-pair sketches.
	HLLPrecision uint8
	// MinSamples: a pair must co-occur on at least this many records before a
	// candidate is emitted (HLL is unreliable on tiny samples).
	MinSamples int
	// Tolerance is the relative band for "approximately equal" cardinalities.
	// HLL error at p=12 is ~±2%; 0.05 gives margin against false equivalence.
	Tolerance float64
}

func (c Config) withDefaults() Config {
	if c.HighCardinalityThreshold <= 0 {
		c.HighCardinalityThreshold = 100
	}
	if c.MaxCandidatesPerScope <= 0 {
		c.MaxCandidatesPerScope = 100
	}
	if c.HLLPrecision == 0 {
		// p=14 matches the tracker's HLL. Lower precision makes two
		// independently-estimated sketches of a true 1:1 pair disagree enough
		// to be falsely split; p=14 keeps per-sketch error well under the band.
		c.HLLPrecision = 14
	}
	if c.MinSamples <= 0 {
		c.MinSamples = 200
	}
	if c.Tolerance <= 0 {
		c.Tolerance = 0.05
	}
	return c
}

// Report is the output of a validation measurement over a record sample.
type Report struct {
	Config          Config      `json:"config"`
	RecordsScanned  int         `json:"records_scanned"`
	ScopesScanned   int         `json:"scopes_scanned"`
	HighCardAttrs   int         `json:"high_card_attrs"`
	CandidatePairs  int         `json:"candidate_pairs_evaluated"`
	Collapsible     int         `json:"collapsible"`              // equivalent+determined emitted
	NovelVsWS3Count int         `json:"collapsible_novel_vs_ws3"` // the gate metric
	Candidates      []Candidate `json:"candidates"`
}

// pairKey is a canonical (ordered) key for a pair of attribute names.
type pairKey struct {
	scope Scope
	a, b  string
}

type pairState struct {
	hllA, hllB, hllJoint *cardinality.HyperLogLog
	samples              int
}

// fnvHash is FNV-1a 64-bit, matching internal/cardinality so joint hashes are
// consistent with the tracker's per-attribute cardinalities.
func fnvHash(s string) uint64 {
	h := uint64(2166136261)
	for _, c := range s {
		h ^= uint64(c) // #nosec G115 -- rune is a Unicode code point, always non-negative
		h *= 16777619
	}
	return h
}

// card64 converts an HLL cardinality estimate to int64. The estimate is bounded
// by the number of observed values in a validation sample, far below MaxInt64,
// so the conversion cannot overflow in practice.
func card64(u uint64) int64 {
	return int64(u) // #nosec G115 -- HLL count is bounded by the sample size
}

// Measure runs the FD validation measurement over a record sample. ws3Flagged
// is the set of attribute names the per-attribute WS3 heuristics already
// recommend for removal; it is used to compute the incremental ("novel")
// collapse set — the number the ISI-8543 build gate turns on. Pass nil if no
// WS3 output is available (every candidate is then counted as novel).
func Measure(records []Record, cfg Config, ws3Flagged map[string]bool) Report {
	cfg = cfg.withDefaults()

	// Pass 1 — per (scope, attr) cardinality, to pick high-card candidates.
	perAttr := map[Scope]map[string]*cardinality.HyperLogLog{}
	scopes := map[Scope]struct{}{}
	for _, rec := range records {
		scopes[rec.Scope] = struct{}{}
		byAttr := perAttr[rec.Scope]
		if byAttr == nil {
			byAttr = map[string]*cardinality.HyperLogLog{}
			perAttr[rec.Scope] = byAttr
		}
		for name, val := range rec.Attrs {
			h := byAttr[name]
			if h == nil {
				h = cardinality.NewHyperLogLog(cfg.HLLPrecision)
				byAttr[name] = h
			}
			h.Add(fnvHash(val))
		}
	}

	// Select the top-N high-cardinality attributes per scope.
	highCard := map[Scope][]string{}
	totalHigh := 0
	for scope, byAttr := range perAttr {
		type ac struct {
			name string
			card int64
		}
		var acs []ac
		for name, h := range byAttr {
			if c := card64(h.Count()); c >= cfg.HighCardinalityThreshold {
				acs = append(acs, ac{name, c})
			}
		}
		sort.Slice(acs, func(i, j int) bool {
			if acs[i].card != acs[j].card {
				return acs[i].card > acs[j].card
			}
			return acs[i].name < acs[j].name // stable, deterministic
		})
		if len(acs) > cfg.MaxCandidatesPerScope {
			acs = acs[:cfg.MaxCandidatesPerScope]
		}
		names := make([]string, len(acs))
		for i, a := range acs {
			names[i] = a.name
		}
		sort.Strings(names)
		highCard[scope] = names
		totalHigh += len(names)
	}

	// Pass 2 — per candidate pair, accumulate distinct(A), distinct(B),
	// distinct(A‖B) over the records where BOTH are present.
	pairs := map[pairKey]*pairState{}
	for _, rec := range records {
		names := highCard[rec.Scope]
		// present = high-card attrs present on this record (bounded, tiny).
		var present []string
		for _, n := range names {
			if _, ok := rec.Attrs[n]; ok {
				present = append(present, n)
			}
		}
		for i := 0; i < len(present); i++ {
			for j := i + 1; j < len(present); j++ {
				a, b := present[i], present[j] // names sorted ⇒ a<b canonical
				key := pairKey{rec.Scope, a, b}
				ps := pairs[key]
				if ps == nil {
					ps = &pairState{
						hllA:     cardinality.NewHyperLogLog(cfg.HLLPrecision),
						hllB:     cardinality.NewHyperLogLog(cfg.HLLPrecision),
						hllJoint: cardinality.NewHyperLogLog(cfg.HLLPrecision),
					}
					pairs[key] = ps
				}
				av, bv := rec.Attrs[a], rec.Attrs[b]
				ps.hllA.Add(fnvHash(av))
				ps.hllB.Add(fnvHash(bv))
				ps.hllJoint.Add(fnvHash(av + "\x00" + bv))
				ps.samples++
			}
		}
	}

	rep := Report{
		Config:         cfg,
		RecordsScanned: len(records),
		ScopesScanned:  len(scopes),
		HighCardAttrs:  totalHigh,
		CandidatePairs: len(pairs),
	}
	rep.Candidates = buildCandidates(pairs, cfg, ws3Flagged)
	rep.Collapsible = len(rep.Candidates)
	for _, c := range rep.Candidates {
		if c.NovelVsWS3 {
			rep.NovelVsWS3Count++
		}
	}
	return rep
}

// buildCandidates turns accumulated pair sketches into sorted, scored collapse
// candidates. It is shared by the batch Measure and the streaming Tracker so the
// two paths classify identically. ws3Flagged nil ⇒ every candidate counts as
// novel.
func buildCandidates(pairs map[pairKey]*pairState, cfg Config, ws3Flagged map[string]bool) []Candidate {
	var cands []Candidate
	for key, ps := range pairs {
		if ps.samples < cfg.MinSamples {
			continue
		}
		dx := card64(ps.hllA.Count())
		dy := card64(ps.hllB.Count())
		dj := card64(ps.hllJoint.Count())
		rel, redundant, conf := classify(key.a, key.b, dx, dy, dj, ps.samples, cfg.Tolerance)
		if rel == RelationIndependent {
			continue
		}
		novel := ws3Flagged == nil || !ws3Flagged[redundant]
		cands = append(cands, Candidate{
			Scope:      key.scope,
			A:          key.a,
			B:          key.b,
			CardA:      dx,
			CardB:      dy,
			CardJoint:  dj,
			Relation:   rel,
			Redundant:  redundant,
			Confidence: conf,
			Samples:    ps.samples,
			NovelVsWS3: novel,
		})
	}
	// Deterministic, useful ordering: highest confidence first.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Confidence != cands[j].Confidence {
			return cands[i].Confidence > cands[j].Confidence
		}
		if cands[i].A != cands[j].A {
			return cands[i].A < cands[j].A
		}
		return cands[i].B < cands[j].B
	})
	return cands
}

// classify applies the cardinality-ratio FD test. Returns the relation, the
// attribute recommended for collapse (empty for independent), and a 0..1
// confidence scaled by the tolerance band.
func classify(a, b string, dx, dy, dj int64, samples int, tol float64) (Relation, string, float64) {
	if dx == 0 || dy == 0 || dj == 0 {
		return RelationIndependent, "", 0
	}
	dmax := dx
	if dy > dmax {
		dmax = dy
	}
	// Near-unique guard: an attribute whose cardinality ≈ the co-present
	// sample count (a trace/request/span id) trivially "determines" every
	// other attribute, yielding spurious FDs that collapse nothing useful.
	// Exclude any pair whose key is essentially unique per record.
	if dmax >= int64(float64(samples)*(1-tol)) {
		return RelationIndependent, "", 0
	}

	relErr := func(got, want int64) float64 {
		if want == 0 {
			return 1
		}
		d := float64(got - want)
		if d < 0 {
			d = -d
		}
		return d / float64(want)
	}
	approx := func(got, want int64) bool { return relErr(got, want) <= tol }
	// Confidence: 1 at exact match, 0 at the tolerance edge.
	conf := func(err float64) float64 {
		c := 1 - err/tol
		if c < 0 {
			return 0
		}
		if c > 1 {
			return 1
		}
		return c
	}

	switch {
	case approx(dj, dx) && approx(dj, dy):
		// 1:1 equivalent. Redundant = lower-cardinality member by convention.
		redundant := a
		if dy < dx {
			redundant = b
		}
		err := relErr(dj, dx)
		if e := relErr(dj, dy); e > err {
			err = e
		}
		return RelationEquivalent, redundant, conf(err)
	case approx(dj, dmax):
		// The larger-cardinality attribute is the key; the smaller is a
		// function of it and therefore redundant.
		redundant := b
		if dx < dy {
			redundant = a
		}
		return RelationDetermined, redundant, conf(relErr(dj, dmax))
	default:
		return RelationIndependent, "", 0
	}
}
