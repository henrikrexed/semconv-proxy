package enforcement

import (
	"hash/fnv"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
)

// CardinalityAction is the action a cardinality-budget violation triggers.
type CardinalityAction string

const (
	// CardinalityDrop withholds any signal carrying a rogue attribute.
	CardinalityDrop CardinalityAction = "drop"
	// CardinalitySample keeps a deterministic fraction of a rogue attribute's
	// values and drops the rest, capping the distinct values forwarded.
	CardinalitySample CardinalityAction = "sample"
)

// CardinalityPolicyConfig configures the cardinality enforcement policy.
type CardinalityPolicyConfig struct {
	// Budgets is the per-attribute distinct-value budget. An attribute whose
	// observed cardinality strictly exceeds its budget is "rogue".
	Budgets map[string]int64
	// DefaultBudget applies to any tracked attribute without an explicit budget.
	// Zero disables the default, so only explicitly-budgeted attributes are
	// enforced.
	DefaultBudget int64
	// Action is taken when a signal carries a rogue attribute. Defaults to drop.
	Action CardinalityAction
	// SampleRate is the fraction of rogue values to KEEP (0..1) when Action is
	// sample. Values outside [0,1] are clamped by keep().
	SampleRate float64
}

// CardinalityPolicy blocks or samples signals that carry attributes whose
// observed cardinality (as measured by the shared, observe-only tracker) has
// exceeded a configured budget. It reads cardinality from the tracker that the
// analysis path already populates — it never mutates the tracker — so there is a
// brief warmup window before a newly-rogue attribute is recognized; during that
// window the policy under-enforces (passes), which is the safe direction.
//
// Enforcement is at OTLP-request granularity: a request is withheld if any of
// its datapoints carries a rogue attribute whose value falls in the dropped
// sample bucket (or always, for the drop action). Per-datapoint rewriting is out
// of scope for WS4a; see the WS0 design handoff.
type CardinalityPolicy struct {
	tracker *cardinality.Tracker
	cfg     CardinalityPolicyConfig
}

// NewCardinalityPolicy constructs the policy. A nil tracker yields a policy that
// always passes (fail-open).
func NewCardinalityPolicy(tracker *cardinality.Tracker, cfg CardinalityPolicyConfig) *CardinalityPolicy {
	if cfg.Action == "" {
		cfg.Action = CardinalityDrop
	}
	return &CardinalityPolicy{tracker: tracker, cfg: cfg}
}

// Name implements Policy.
func (p *CardinalityPolicy) Name() string { return "cardinality" }

// budgetFor returns the effective budget for an attribute and whether it is
// enforced at all.
func (p *CardinalityPolicy) budgetFor(attr string) (int64, bool) {
	if b, ok := p.cfg.Budgets[attr]; ok {
		return b, true
	}
	if p.cfg.DefaultBudget > 0 {
		return p.cfg.DefaultBudget, true
	}
	return 0, false
}

// Evaluate implements Policy. It inspects attribute names/values only; the raw
// payload is unused (cardinality never rewrites the signal).
func (p *CardinalityPolicy) Evaluate(_ SignalType, attrs []Attribute, _ []byte) Decision {
	if p.tracker == nil {
		return pass()
	}
	for _, a := range attrs {
		budget, enforced := p.budgetFor(a.Name)
		if !enforced {
			continue
		}
		if p.tracker.Cardinality(a.Name) <= budget {
			continue
		}
		// a.Name is rogue (over budget).
		switch p.cfg.Action {
		case CardinalitySample:
			if p.keep(a.Name, a.Value) {
				continue // this value survives sampling; keep scanning other attrs
			}
			return Decision{
				Verdict: VerdictSample,
				Policy:  p.Name(),
				Reason:  "cardinality over budget: " + a.Name,
			}
		default: // CardinalityDrop
			return Decision{
				Verdict: VerdictDrop,
				Policy:  p.Name(),
				Reason:  "cardinality over budget: " + a.Name,
			}
		}
	}
	return pass()
}

// keep reports whether the (attr,value) pair falls in the retained sample slice.
// It is deterministic, so the same high-cardinality value is consistently kept
// or dropped across requests — bounding the distinct values forwarded for a
// rogue attribute to roughly SampleRate × cardinality rather than letting a
// random subset through.
func (p *CardinalityPolicy) keep(name, value string) bool {
	if p.cfg.SampleRate <= 0 {
		return false
	}
	if p.cfg.SampleRate >= 1 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(value))
	frac := float64(h.Sum64()%10000) / 10000.0
	return frac < p.cfg.SampleRate
}
