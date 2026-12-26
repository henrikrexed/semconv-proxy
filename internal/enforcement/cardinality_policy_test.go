package enforcement

import (
	"fmt"
	"log/slog"
	"testing"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
)

// trackerWith returns a cardinality tracker that has observed `distinct` unique
// values for attrName, so attrName's measured cardinality is `distinct`.
func trackerWith(attrName string, distinct int) *cardinality.Tracker {
	tr := cardinality.NewTracker(1_000_000, 100_000, slog.Default())
	for i := 0; i < distinct; i++ {
		tr.TrackValue(attrName, fmt.Sprintf("v%d", i))
	}
	return tr
}

func TestCardinalityNilTrackerPasses(t *testing.T) {
	p := NewCardinalityPolicy(nil, CardinalityPolicyConfig{DefaultBudget: 1})
	if got := p.Evaluate(SignalMetric, []Attribute{{Name: "x", Value: "y"}}, nil); got.Verdict != VerdictPass {
		t.Fatalf("nil tracker verdict = %q, want pass", got.Verdict)
	}
}

func TestCardinalityUnderBudgetPasses(t *testing.T) {
	tr := trackerWith("user.id", 3)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{DefaultBudget: 10})
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "v0"}}, nil)
	if got.Verdict != VerdictPass {
		t.Fatalf("under-budget verdict = %q, want pass", got.Verdict)
	}
}

func TestCardinalityNoBudgetNoDefaultPasses(t *testing.T) {
	tr := trackerWith("user.id", 100)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{}) // no budgets, no default
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "v0"}}, nil)
	if got.Verdict != VerdictPass {
		t.Fatalf("unbudgeted attr verdict = %q, want pass", got.Verdict)
	}
}

func TestCardinalityOverBudgetDrops(t *testing.T) {
	tr := trackerWith("user.id", 50)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{
		Budgets: map[string]int64{"user.id": 10},
		Action:  CardinalityDrop,
	})
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "v0"}}, nil)
	if got.Verdict != VerdictDrop {
		t.Fatalf("over-budget verdict = %q, want dropped", got.Verdict)
	}
	if got.Policy != "cardinality" {
		t.Fatalf("policy = %q, want cardinality", got.Policy)
	}
}

func TestCardinalityDefaultBudgetApplies(t *testing.T) {
	tr := trackerWith("rogue.attr", 50)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{DefaultBudget: 10, Action: CardinalityDrop})
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "rogue.attr", Value: "v0"}}, nil)
	if got.Verdict != VerdictDrop {
		t.Fatalf("default-budget verdict = %q, want dropped", got.Verdict)
	}
}

func TestCardinalityPerAttrBudgetOverridesDefault(t *testing.T) {
	tr := trackerWith("user.id", 50)
	// Explicit high budget for user.id exempts it despite a strict default.
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{
		Budgets:       map[string]int64{"user.id": 1000},
		DefaultBudget: 10,
		Action:        CardinalityDrop,
	})
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "v0"}}, nil)
	if got.Verdict != VerdictPass {
		t.Fatalf("explicitly-exempted attr verdict = %q, want pass", got.Verdict)
	}
}

func TestCardinalitySampleIsDeterministic(t *testing.T) {
	tr := trackerWith("user.id", 50)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{
		Budgets:    map[string]int64{"user.id": 10},
		Action:     CardinalitySample,
		SampleRate: 0.5,
	})

	// The same value must get the same verdict every time.
	first := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "stable-value"}}, nil)
	for i := 0; i < 20; i++ {
		again := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "stable-value"}}, nil)
		if again.Verdict != first.Verdict {
			t.Fatalf("sample verdict not deterministic: %q then %q", first.Verdict, again.Verdict)
		}
	}

	// Across many distinct values, sampling must both keep some (pass) and drop
	// some (sampled) — roughly SampleRate kept.
	var kept, dropped int
	for i := 0; i < 1000; i++ {
		d := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: fmt.Sprintf("val-%d", i)}}, nil)
		switch d.Verdict {
		case VerdictPass:
			kept++
		case VerdictSample:
			dropped++
		default:
			t.Fatalf("unexpected verdict %q", d.Verdict)
		}
	}
	if kept == 0 || dropped == 0 {
		t.Fatalf("sampling degenerate: kept=%d dropped=%d", kept, dropped)
	}
	// Expect roughly half kept; allow a wide band for hash distribution.
	if kept < 300 || kept > 700 {
		t.Fatalf("kept=%d out of 1000 at sampleRate=0.5, outside [300,700]", kept)
	}
}

func TestCardinalitySampleRateZeroDropsAll(t *testing.T) {
	tr := trackerWith("user.id", 50)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{
		Budgets:    map[string]int64{"user.id": 10},
		Action:     CardinalitySample,
		SampleRate: 0,
	})
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "anything"}}, nil)
	if got.Verdict != VerdictSample {
		t.Fatalf("sampleRate=0 verdict = %q, want sampled (drop)", got.Verdict)
	}
}

func TestCardinalitySampleRateOneKeepsAll(t *testing.T) {
	tr := trackerWith("user.id", 50)
	p := NewCardinalityPolicy(tr, CardinalityPolicyConfig{
		Budgets:    map[string]int64{"user.id": 10},
		Action:     CardinalitySample,
		SampleRate: 1,
	})
	got := p.Evaluate(SignalMetric, []Attribute{{Name: "user.id", Value: "anything"}}, nil)
	if got.Verdict != VerdictPass {
		t.Fatalf("sampleRate=1 verdict = %q, want pass (keep all)", got.Verdict)
	}
}
