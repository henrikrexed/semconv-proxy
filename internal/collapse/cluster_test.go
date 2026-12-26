package collapse

import "testing"

func TestClusters_TransitiveEquivalenceCollapsesToOneCard(t *testing.T) {
	s := Scope{Signal: "trace", Scope: "svc"}
	// Three mutually-1:1 attrs expressed as pairwise equivalent candidates
	// (a-b, b-c) must fold into ONE 3-member cluster, not 2 cards.
	rep := Report{Candidates: []Candidate{
		{Scope: s, A: "pod.name", B: "pod.uid", Relation: RelationEquivalent, Confidence: 0.8, Samples: 500, CardA: 300, CardB: 300},
		{Scope: s, A: "pod.uid", B: "pod.ip", Relation: RelationEquivalent, Confidence: 0.6, Samples: 400, CardA: 300, CardB: 290},
	}}
	cl := Clusters(rep)
	if len(cl) != 1 {
		t.Fatalf("want 1 cluster card, got %d: %+v", len(cl), cl)
	}
	c := cl[0]
	if c.Kind != "equivalent-cluster" {
		t.Errorf("kind = %q", c.Kind)
	}
	if len(c.Members) != 3 {
		t.Errorf("members = %v, want 3", c.Members)
	}
	if len(c.Drop) != 2 || contains(c.Drop, c.Keep) {
		t.Errorf("keep=%q drop=%v (drop must exclude keep, size 2)", c.Keep, c.Drop)
	}
	// Weakest supporting pair drives the conservative confidence/samples.
	if c.Confidence != 0.6 {
		t.Errorf("confidence = %.2f, want 0.6 (min)", c.Confidence)
	}
	if c.Samples != 400 {
		t.Errorf("samples = %d, want 400 (min)", c.Samples)
	}
}

func TestClusters_DeterminedSuppressedWhenRedundantInCluster(t *testing.T) {
	s := Scope{Signal: "metric", Scope: "svc"}
	rep := Report{Candidates: []Candidate{
		{Scope: s, A: "pod.name", B: "pod.uid", Relation: RelationEquivalent, Confidence: 0.9, Samples: 500, CardA: 300, CardB: 300},
		// pod.uid is already in the equivalence cluster → this determined row
		// (something -> pod.uid) must not produce a duplicate card.
		{Scope: s, A: "node.name", B: "pod.uid", Relation: RelationDetermined, Redundant: "pod.uid", Confidence: 0.7, Samples: 500, CardA: 5, CardB: 300},
		// A genuinely new determined relation survives.
		{Scope: s, A: "pod.name", B: "node.name", Relation: RelationDetermined, Redundant: "node.name", Confidence: 0.7, Samples: 500, CardA: 300, CardB: 5},
	}}
	cl := Clusters(rep)
	var eq, det int
	for _, c := range cl {
		switch c.Kind {
		case "equivalent-cluster":
			eq++
		case "determined":
			det++
			if c.Drop[0] == "pod.uid" {
				t.Errorf("determined card for pod.uid should be suppressed (already clustered)")
			}
		}
	}
	if eq != 1 || det != 1 {
		t.Errorf("want 1 equivalence + 1 determined, got eq=%d det=%d (%+v)", eq, det, cl)
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
