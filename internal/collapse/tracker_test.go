package collapse

import (
	"fmt"
	"testing"
)

// TestTrackerMatchesMeasure feeds the same records one-at-a-time to the live
// Tracker and in bulk to Measure; the streaming path must reach the same
// classification (an equivalent cluster + an independent control that stays
// out) as the batch validator it productionizes.
func TestTrackerMatchesMeasure(t *testing.T) {
	scope := Scope{Signal: "trace", Scope: "k8s"}
	var recs []Record
	for i := 0; i < 2000; i++ {
		// pod.uid <-> pod.name are 1:1; region cycles on a coprime period (401)
		// so it varies independently of the pod identity (joint ≫ max ⇒ keep
		// both); seq is near-unique (must be excluded by the near-unique guard,
		// so it collapses nothing).
		recs = append(recs, Record{Scope: scope, Attrs: map[string]string{
			"k8s.pod.uid":  fmt.Sprintf("uid-%d", i%400),
			"k8s.pod.name": fmt.Sprintf("name-%d", i%400),
			"region":       fmt.Sprintf("r-%d", i%401),
			"seq":          fmt.Sprintf("s-%d", i),
		}})
	}

	cfg := Config{HighCardinalityThreshold: 100, MinSamples: 200}
	all := func(string) bool { return true }

	tr := NewTracker(cfg, 0, 0)
	for _, r := range recs {
		tr.Observe(r, all)
	}
	rep := tr.Report(nil)

	// uid<->name must be the only collapse candidate; region independent; seq
	// near-unique and excluded.
	if rep.Collapsible != 1 {
		t.Fatalf("collapsible = %d, want 1\ncandidates: %+v", rep.Collapsible, rep.Candidates)
	}
	c := rep.Candidates[0]
	if c.Relation != RelationEquivalent {
		t.Errorf("relation = %q, want equivalent", c.Relation)
	}
	if !((c.A == "k8s.pod.name" && c.B == "k8s.pod.uid") || (c.A == "k8s.pod.uid" && c.B == "k8s.pod.name")) {
		t.Errorf("pair = (%q,%q), want the pod.uid/pod.name pair", c.A, c.B)
	}

	// Streaming result must agree with the batch Measure over the same input.
	m := Measure(recs, cfg, nil)
	if m.Collapsible != rep.Collapsible {
		t.Errorf("streaming collapsible %d != batch %d", rep.Collapsible, m.Collapsible)
	}

	// CollapseRecommendations groups the pair into one card.
	cards := tr.CollapseRecommendations()
	if len(cards) != 1 || cards[0].Kind != "equivalent-cluster" {
		t.Fatalf("cards = %+v, want 1 equivalent-cluster", cards)
	}
	if len(cards[0].Members) != 2 {
		t.Errorf("members = %v, want 2", cards[0].Members)
	}
}

// TestTrackerHighCardGate verifies the predicate actually gates pairing: when
// an attribute is reported low-card it is never paired, so no candidate forms.
func TestTrackerHighCardGate(t *testing.T) {
	scope := Scope{Signal: "metric", Scope: "host"}
	tr := NewTracker(Config{MinSamples: 10}, 0, 0)
	only := func(name string) bool { return name == "host.id" } // name is gated out
	for i := 0; i < 500; i++ {
		tr.Observe(Record{Scope: scope, Attrs: map[string]string{
			"host.id":   fmt.Sprintf("h-%d", i%50),
			"host.name": fmt.Sprintf("n-%d", i%50),
		}}, only)
	}
	rep := tr.Report(nil)
	if rep.CandidatePairs != 0 {
		t.Fatalf("candidate pairs = %d, want 0 (only one attr passed the gate)", rep.CandidatePairs)
	}
}

// TestTrackerMaxPairs caps total sketched pairs regardless of input breadth.
func TestTrackerMaxPairs(t *testing.T) {
	tr := NewTracker(Config{HighCardinalityThreshold: 1, MinSamples: 1, MaxCandidatesPerScope: 50}, 8, 3)
	all := func(string) bool { return true }
	attrs := map[string]string{}
	for i := 0; i < 6; i++ { // C(6,2)=15 pairs possible, capped to 3
		attrs[fmt.Sprintf("a%d", i)] = fmt.Sprintf("v%d", i)
	}
	tr.Observe(Record{Scope: Scope{Signal: "log", Scope: "s"}, Attrs: attrs}, all)
	if got := tr.Report(nil).CandidatePairs; got != 3 {
		t.Fatalf("candidate pairs = %d, want 3 (MaxPairs cap)", got)
	}
}
