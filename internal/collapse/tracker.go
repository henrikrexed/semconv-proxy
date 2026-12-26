package collapse

import (
	"sync"
	"sync/atomic"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
)

// Tracker is the live, streaming counterpart to Measure: it accumulates the
// same per-pair joint-HLL sketches as records flow through the extraction hot
// path, so the FD/collapse recommendations reflect live traffic without ever
// buffering the record stream.
//
// It is observe-only (it never mutates or drops telemetry) and bounded in both
// work and memory so it is safe on the hot path:
//
//   - A record only forms pairs among its HIGH-CARDINALITY attributes, decided
//     by the caller-supplied predicate (which reuses the global
//     cardinality.Tracker estimate). Low-card attrs collapse nothing, so they
//     are never paired — this keeps the per-record pair fan-out tiny.
//   - Each scope tracks at most cfg.MaxCandidatesPerScope distinct high-card
//     attrs (first-seen wins), capping per-scope pairs at C(N,2).
//   - A global MaxPairs hard cap bounds total sketch memory; once reached, no
//     new pairs are created (existing ones keep updating).
//
// Two documented divergences from the batch Measure, both bounded (ISI-8573
// review):
//
//   - ponytail (warmup, converges): high-card membership is decided per record
//     from the running global estimate, so an attr's pairs only begin
//     accumulating once it has crossed the threshold — records seen before that
//     are not retro-counted. For a long-lived advisory stream this converges to
//     steady state; the upgrade path is a warmup buffer if early-window accuracy
//     ever matters.
//   - per-scope cap (steady-state, does NOT converge): the per-scope attr cap is
//     first-seen-wins, whereas batch Measure keeps the top-N by cardinality. In a
//     scope with more than MaxCandidatesPerScope high-card attrs the tracked set
//     can differ from batch permanently. >100 high-card attrs in one scope is
//     unusual, so this is a rare-case note, not a correctness bug.
type Tracker struct {
	cfg       Config
	maxScopes int
	maxPairs  int

	seen atomic.Int64

	mu     sync.Mutex
	scopes map[Scope]map[string]struct{} // high-card attr names tracked per scope
	pairs  map[pairKey]*pairState
}

// NewTracker builds a live collapse tracker. cfg tunes the FD test (zero fields
// take the package defaults); maxScopes and maxPairs bound memory (zero ⇒ 64
// scopes / 1024 pairs). cfg.MaxCandidatesPerScope caps the distinct high-card
// attrs tracked per scope.
func NewTracker(cfg Config, maxScopes, maxPairs int) *Tracker {
	cfg = cfg.withDefaults()
	if maxScopes <= 0 {
		maxScopes = 64
	}
	if maxPairs <= 0 {
		maxPairs = 1024
	}
	return &Tracker{
		cfg:       cfg,
		maxScopes: maxScopes,
		maxPairs:  maxPairs,
		scopes:    make(map[Scope]map[string]struct{}),
		pairs:     make(map[pairKey]*pairState),
	}
}

// HighCardThreshold is the cardinality at/above which an attribute is eligible
// for pairing. Callers build their high-card predicate against this so the live
// gate matches the tracker's own config (single source of truth).
func (t *Tracker) HighCardThreshold() int64 { return t.cfg.HighCardinalityThreshold }

// Observe folds one record into the running sketches. highCard reports whether
// an attribute name is currently high-cardinality (nil ⇒ treat all as eligible,
// used in tests). Safe for concurrent use.
//
// Empty attribute values are treated as absent (not paired). This is a minor
// parity gap with batch Measure, which pairs on empty values too; so the
// "classifies identically to batch" guarantee holds for non-empty-valued attrs.
func (t *Tracker) Observe(rec Record, highCard func(string) bool) {
	if t == nil {
		return
	}
	t.seen.Add(1)

	// Present high-card attrs on this record, in canonical (sorted) order so
	// pair keys are stable (a < b). The map iteration order is random, so we
	// collect then insertion-sort — present is tiny (a handful of high-card
	// attrs per record) so this is cheaper than sort.Strings' overhead.
	var present []string
	for name, val := range rec.Attrs {
		if val == "" {
			continue
		}
		if highCard != nil && !highCard(name) {
			continue
		}
		present = insertSorted(present, name)
	}
	if len(present) < 2 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	known := t.scopes[rec.Scope]
	if known == nil {
		if len(t.scopes) >= t.maxScopes {
			return // scope budget exhausted; don't start tracking new scopes
		}
		known = make(map[string]struct{})
		t.scopes[rec.Scope] = known
	}

	// tracked = the present attrs this scope will actually pair: already-known
	// ones, plus new ones while under the per-scope attr cap. present is sorted,
	// so tracked stays sorted ⇒ a < b canonical below.
	tracked := present[:0:0]
	for _, n := range present {
		if _, ok := known[n]; ok {
			tracked = append(tracked, n)
			continue
		}
		if len(known) < t.cfg.MaxCandidatesPerScope {
			known[n] = struct{}{}
			tracked = append(tracked, n)
		}
	}
	if len(tracked) < 2 {
		return
	}

	for i := 0; i < len(tracked); i++ {
		for j := i + 1; j < len(tracked); j++ {
			key := pairKey{rec.Scope, tracked[i], tracked[j]}
			ps := t.pairs[key]
			if ps == nil {
				if len(t.pairs) >= t.maxPairs {
					continue // global pair budget exhausted
				}
				ps = &pairState{
					hllA:     cardinality.NewHyperLogLog(t.cfg.HLLPrecision),
					hllB:     cardinality.NewHyperLogLog(t.cfg.HLLPrecision),
					hllJoint: cardinality.NewHyperLogLog(t.cfg.HLLPrecision),
				}
				t.pairs[key] = ps
			}
			av, bv := rec.Attrs[tracked[i]], rec.Attrs[tracked[j]]
			ps.hllA.Add(fnvHash(av))
			ps.hllB.Add(fnvHash(bv))
			ps.hllJoint.Add(fnvHash(av + "\x00" + bv))
			ps.samples++
		}
	}
}

// insertSorted appends name into the sorted slice s, keeping it sorted and
// de-duplicated. s is tiny (high-card attrs per record), so linear is fine.
func insertSorted(s []string, name string) []string {
	i := 0
	for i < len(s) && s[i] < name {
		i++
	}
	if i < len(s) && s[i] == name {
		return s
	}
	s = append(s, "")
	copy(s[i+1:], s[i:])
	s[i] = name
	return s
}

// Report snapshots the current sketches into the same Report shape Measure
// produces. ws3Flagged nil ⇒ every candidate counts as novel. Safe for
// concurrent use; it holds t.mu across the full buildCandidates scan (3×
// HLL.Count per pair), so it briefly blocks sampled Observe for that window.
// Since the collapse-candidates HTTP handler calls this from a request
// goroutine, a high-frequency external poll couples to ingestion latency — fine
// for an observe-only, sampled, default-OFF feature; revisit before wiring a
// high-rate dashboard poll. (Lock-free snapshotting would require deep-copying
// every sketch, trading the memory the bounds exist to save.)
func (t *Tracker) Report(ws3Flagged map[string]bool) Report {
	t.mu.Lock()
	defer t.mu.Unlock()
	rep := Report{
		Config:         t.cfg,
		RecordsScanned: int(t.seen.Load()),
		ScopesScanned:  len(t.scopes),
		CandidatePairs: len(t.pairs),
	}
	for _, attrs := range t.scopes {
		rep.HighCardAttrs += len(attrs)
	}
	rep.Candidates = buildCandidates(t.pairs, t.cfg, ws3Flagged)
	rep.Collapsible = len(rep.Candidates)
	for _, c := range rep.Candidates {
		if c.NovelVsWS3 {
			rep.NovelVsWS3Count++
		}
	}
	return rep
}

// CollapseRecommendations returns the grouped advisory recommendations observed
// over live traffic, ordered most-confident first. It implements the
// api.CollapseProvider interface the collapse-candidates endpoint serves.
func (t *Tracker) CollapseRecommendations() []ClusterRecommendation {
	return Clusters(t.Report(nil))
}
