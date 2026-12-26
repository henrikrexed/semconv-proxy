package collapse

import (
	"fmt"
	"testing"
)

// buildSample constructs a controlled record sample with KNOWN relationships so
// we can assert the detector classifies them correctly. This validates the
// measurement instrument — it is NOT a yield measurement on real traffic.
//
//	pod.name  ↔ pod.uid   : bijection over 300 pods      → EQUIVALENT (1:1)
//	pod.*     →  host.name : 3 pods per host (100 hosts)  → DETERMINED (host redundant)
//	request.id            : unique per record (N distinct) → INDEPENDENT (dropped)
func buildSample(n int) []Record {
	scope := Scope{Signal: "metric", Scope: "test"}
	recs := make([]Record, 0, n)
	for i := 0; i < n; i++ {
		pod := i % 300
		recs = append(recs, Record{
			Scope: scope,
			Attrs: map[string]string{
				"pod.name":   fmt.Sprintf("pod-%d", pod),
				"pod.uid":    fmt.Sprintf("uid-%d", pod),
				"host.name":  fmt.Sprintf("host-%d", pod/3),
				"request.id": fmt.Sprintf("req-%d", i),
			},
		})
	}
	return recs
}

func find(cands []Candidate, x, y string) (Candidate, bool) {
	// pair key is canonical (sorted), so normalise the lookup too.
	if x > y {
		x, y = y, x
	}
	for _, c := range cands {
		if c.A == x && c.B == y {
			return c, true
		}
	}
	return Candidate{}, false
}

func TestMeasure_ClassifiesKnownRelationships(t *testing.T) {
	recs := buildSample(1200)
	cfg := Config{HighCardinalityThreshold: 50, MinSamples: 100, HLLPrecision: 14, Tolerance: 0.05}

	rep := Measure(recs, cfg, nil)

	// 1:1 equivalent pair must be found.
	eq, ok := find(rep.Candidates, "pod.name", "pod.uid")
	if !ok {
		t.Fatalf("expected equivalent candidate pod.name/pod.uid; got %+v", rep.Candidates)
	}
	if eq.Relation != RelationEquivalent {
		t.Errorf("pod.name/pod.uid: want %q, got %q", RelationEquivalent, eq.Relation)
	}
	// Emitted at all means it cleared the tolerance band; confidence is
	// positive and scales inversely with residual HLL disagreement.
	if eq.Confidence <= 0 {
		t.Errorf("pod.name/pod.uid: expected positive confidence, got %.3f", eq.Confidence)
	}

	// Determined pair: host.name is a function of pod.name → host redundant.
	det, ok := find(rep.Candidates, "pod.name", "host.name")
	if !ok {
		t.Fatalf("expected determined candidate pod.name/host.name; got %+v", rep.Candidates)
	}
	if det.Relation != RelationDetermined {
		t.Errorf("pod.name/host.name: want %q, got %q", RelationDetermined, det.Relation)
	}
	if det.Redundant != "host.name" {
		t.Errorf("pod.name/host.name: redundant want host.name, got %q", det.Redundant)
	}

	// request.id is independent of everything → must NOT appear.
	for _, c := range rep.Candidates {
		if c.A == "request.id" || c.B == "request.id" {
			t.Errorf("request.id is independent and must not be a collapse candidate: %+v", c)
		}
	}

	if rep.Collapsible == 0 || rep.NovelVsWS3Count != rep.Collapsible {
		t.Errorf("with nil ws3Flagged every collapsible pair is novel: collapsible=%d novel=%d",
			rep.Collapsible, rep.NovelVsWS3Count)
	}
}

func TestMeasure_NovelVsWS3Discount(t *testing.T) {
	recs := buildSample(1200)
	cfg := Config{HighCardinalityThreshold: 50, MinSamples: 100, HLLPrecision: 14, Tolerance: 0.05}

	// WS3 already flags host.name for removal → determined candidates whose
	// redundant member is host.name are no longer incremental.
	rep := Measure(recs, cfg, map[string]bool{"host.name": true})

	if rep.NovelVsWS3Count >= rep.Collapsible {
		t.Errorf("flagging host.name should discount ≥1 candidate: collapsible=%d novel=%d",
			rep.Collapsible, rep.NovelVsWS3Count)
	}
	for _, c := range rep.Candidates {
		if c.Redundant == "host.name" && c.NovelVsWS3 {
			t.Errorf("candidate with host.name redundant should not be novel vs WS3: %+v", c)
		}
	}
}

func TestMeasure_MinSamplesGate(t *testing.T) {
	recs := buildSample(1200)
	// Require more co-present samples than exist → nothing emitted.
	cfg := Config{HighCardinalityThreshold: 50, MinSamples: 100000, HLLPrecision: 14, Tolerance: 0.05}
	rep := Measure(recs, cfg, nil)
	if rep.Collapsible != 0 {
		t.Errorf("MinSamples gate should suppress all candidates, got %d", rep.Collapsible)
	}
}
