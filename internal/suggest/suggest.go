// Package suggest turns the proxy's observed telemetry — the live attribute
// dictionary, the cardinality profile and the embedded semantic-convention
// registry — into actionable pipeline recommendations using deterministic
// rules. It is the heuristic engine that ships before any ML (ISI-8514, WS3)
// and covers the high-value cases: high-cardinality attributes that should be
// dropped or aggregated, PII-shaped attributes that should be redacted, and
// experimental / not-in-registry / deprecated / type-mismatched attributes that
// should be flagged for review.
//
// The engine is read-only: it never mutates the dictionary or the telemetry
// stream. Its output is a set of suggestion "cards" surfaced over the API and
// consumed by the WS2 GUI. Enforcement of a suggestion is a separate, opt-in
// stage (WS4); this package only recommends.
package suggest

import (
	"sort"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
)

// Action is the pipeline operation a suggestion recommends.
type Action string

const (
	// ActionDrop recommends dropping the attribute from the signal entirely.
	ActionDrop Action = "drop"
	// ActionAggregate recommends removing the attribute as a metric dimension so
	// series collapse (aggregate away a high-cardinality label).
	ActionAggregate Action = "aggregate"
	// ActionRedact recommends masking the attribute's value (PII / secret).
	ActionRedact Action = "redact"
	// ActionFlag recommends surfacing the attribute for human review without a
	// prescribed transform (experimental, not-in-registry, type mismatch).
	ActionFlag Action = "flag"
	// ActionRename recommends renaming a deprecated attribute to its registry
	// replacement.
	ActionRename Action = "rename"
)

// Severity ranks how strongly a suggestion should be acted on.
type Severity string

const (
	SeverityHigh   Severity = "high"
	SeverityMedium Severity = "medium"
	SeverityLow    Severity = "low"
)

func (s Severity) rank() int {
	switch s {
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 1
	default:
		return 0
	}
}

// Rule identifiers, stable so the UI and tests can key off them.
const (
	RuleHighCardinality = "high-cardinality"
	RulePIIShaped       = "pii-shaped"
	RuleDeprecated      = "deprecated"
	RuleTypeMismatch    = "type-mismatch"
	RuleNotInRegistry   = "not-in-registry"
)

// Suggestion is a single recommendation card for one attribute.
type Suggestion struct {
	Attribute      string                  `json:"attribute"`
	SignalTypes    []dictionary.SignalType `json:"signal_types,omitempty"`
	Action         Action                  `json:"action"`
	Severity       Severity                `json:"severity"`
	Rule           string                  `json:"rule"`
	Title          string                  `json:"title"`
	Rationale      string                  `json:"rationale"`
	Cardinality    int64                   `json:"cardinality"`
	Classification string                  `json:"classification,omitempty"`
	RegistryKey    string                  `json:"registry_key,omitempty"`
	// Evidence carries the concrete signals that fired the rule (e.g. the
	// utilization percentage, the matched PII pattern, the rename target), so the
	// card is explainable rather than a bare verdict.
	Evidence map[string]string `json:"evidence,omitempty"`
}

// Report is the full set of suggestions produced by one pass over the
// dictionary, plus a per-action tally for the GUI's summary header.
type Report struct {
	GeneratedAt time.Time      `json:"generated_at"`
	Total       int            `json:"total"`
	Summary     map[Action]int `json:"summary"`
	Suggestions []Suggestion   `json:"suggestions"`
}

// Config tunes the deterministic thresholds. Zero values are replaced by
// sensible defaults in NewEngine, so a zero Config is valid.
type Config struct {
	// HighCardinalityThreshold is the absolute distinct-value count at or above
	// which an attribute is considered high-cardinality regardless of its cap.
	HighCardinalityThreshold int64
	// HighCardinalityUtilPct is the fraction (0..1) of the per-attribute cap at
	// or above which an attribute is considered high-cardinality. This catches
	// attributes approaching the cap before they hit the absolute threshold.
	HighCardinalityUtilPct float64
	// PerAttrCap is the per-attribute cardinality cap used to compute
	// utilization. When zero, utilization-based triggering is disabled and only
	// the absolute threshold applies.
	PerAttrCap int
}

// DefaultConfig returns the engine defaults.
func DefaultConfig() Config {
	return Config{
		HighCardinalityThreshold: 1000,
		HighCardinalityUtilPct:   0.8,
		PerAttrCap:               1000,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.HighCardinalityThreshold <= 0 {
		c.HighCardinalityThreshold = d.HighCardinalityThreshold
	}
	if c.HighCardinalityUtilPct <= 0 {
		c.HighCardinalityUtilPct = d.HighCardinalityUtilPct
	}
	// PerAttrCap of 0 is a valid caller choice (disable utilization), so it is
	// left untouched here.
	return c
}

// lister is the slice of the dictionary the engine reads.
type lister interface {
	List(*dictionary.Filter) []*dictionary.AttributeEntry
}

// classifier cross-references an attribute against the registry. Satisfied by
// *semconv.Registry; kept as an interface for testing and nil-safety.
type classifier interface {
	Classify(name, observedType string) (string, semconv.Item, bool)
}

// profiler supplies accurate cardinality and sampled values for an attribute.
// Satisfied by *cardinality.Tracker.
type profiler interface {
	Cardinality(attrName string) int64
	TopValues(attrName string) []cardinality.TopKItem
}

// Engine evaluates the deterministic suggestion rules over the dictionary.
type Engine struct {
	dict     lister
	registry classifier // may be nil when the registry failed to load
	profiler profiler   // may be nil when no tracker is wired
	cfg      Config
}

// NewEngine builds a suggestion engine. The dictionary is required. A nil
// registry disables the classification-based rules (deprecated / type-mismatch
// / not-in-registry); a nil profiler falls back to the cardinality last
// recorded on each dictionary entry. Typed-nil interface values are rejected so
// a nil *semconv.Registry passed through does not panic on call.
func NewEngine(dict lister, registry *semconv.Registry, prof *cardinality.Tracker, cfg Config) *Engine {
	e := &Engine{
		dict: dict,
		cfg:  cfg.withDefaults(),
	}
	if registry != nil {
		e.registry = registry
	}
	if prof != nil {
		e.profiler = prof
	}
	return e
}

// Suggest runs every rule over the current dictionary and returns a sorted,
// summarized report. now stamps the report so repeated calls are comparable.
func (e *Engine) Suggest(now time.Time) Report {
	entries := e.dict.List(nil)

	var suggestions []Suggestion
	for _, entry := range entries {
		suggestions = append(suggestions, e.evaluate(entry)...)
	}

	sortSuggestions(suggestions)

	summary := make(map[Action]int, 5)
	for _, s := range suggestions {
		summary[s.Action]++
	}

	return Report{
		GeneratedAt: now,
		Total:       len(suggestions),
		Summary:     summary,
		Suggestions: suggestions,
	}
}

// evaluate runs all rules against a single attribute. An attribute can yield
// more than one card (e.g. a high-cardinality PII field is both), so the GUI
// can group by attribute and show every concern.
func (e *Engine) evaluate(entry *dictionary.AttributeEntry) []Suggestion {
	card := e.cardinalityOf(entry)

	var out []Suggestion
	if s, ok := e.piiRule(entry, card); ok {
		out = append(out, s)
	}
	if s, ok := e.highCardinalityRule(entry, card); ok {
		out = append(out, s)
	}
	out = append(out, e.classificationRules(entry, card)...)
	return out
}

// cardinalityOf prefers the live tracker's count and falls back to the value
// last recorded on the dictionary entry (e.g. restored from disk before the
// tracker has re-observed the attribute).
func (e *Engine) cardinalityOf(entry *dictionary.AttributeEntry) int64 {
	if e.profiler != nil {
		if c := e.profiler.Cardinality(entry.Name); c > 0 {
			return c
		}
	}
	return entry.Cardinality
}

// sortSuggestions orders cards by descending severity, then descending
// cardinality (the most impactful first), then attribute name and action for a
// fully deterministic ordering.
func sortSuggestions(s []Suggestion) {
	sort.SliceStable(s, func(i, j int) bool {
		if ri, rj := s[i].Severity.rank(), s[j].Severity.rank(); ri != rj {
			return ri > rj
		}
		if s[i].Cardinality != s[j].Cardinality {
			return s[i].Cardinality > s[j].Cardinality
		}
		if s[i].Attribute != s[j].Attribute {
			return s[i].Attribute < s[j].Attribute
		}
		return s[i].Action < s[j].Action
	})
}
