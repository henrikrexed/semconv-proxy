package suggest

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
)

// highCardinalityRule recommends dropping or aggregating an attribute whose
// distinct-value count is high enough to blow up cardinality budgets. Metrics
// get an "aggregate" recommendation (remove the label so series collapse);
// traces and logs get "drop". Severity escalates once an attribute is at or
// over its cap, or an order of magnitude past the absolute threshold, since
// those are actively shedding values or dominating the budget.
func (e *Engine) highCardinalityRule(entry *dictionary.AttributeEntry, card int64) (Suggestion, bool) {
	cap := e.cfg.PerAttrCap
	util := 0.0
	if cap > 0 {
		util = float64(card) / float64(cap)
	}

	overAbsolute := card >= e.cfg.HighCardinalityThreshold
	overUtil := cap > 0 && util >= e.cfg.HighCardinalityUtilPct
	if !overAbsolute && !overUtil {
		return Suggestion{}, false
	}

	action := ActionDrop
	target := "drop the attribute"
	if hasSignal(entry.SignalTypes, dictionary.SignalTypeMetric) {
		action = ActionAggregate
		target = "drop it as a metric dimension so series aggregate"
	}

	severity := SeverityMedium
	if util >= 1.0 || card >= 10*e.cfg.HighCardinalityThreshold {
		severity = SeverityHigh
	}

	evidence := map[string]string{
		"cardinality": strconv.FormatInt(card, 10),
		"threshold":   strconv.FormatInt(e.cfg.HighCardinalityThreshold, 10),
	}
	if cap > 0 {
		evidence["cap"] = strconv.Itoa(cap)
		evidence["utilization_pct"] = strconv.FormatFloat(util*100, 'f', 1, 64)
	}
	if e.profiler != nil {
		if sample := topValueSample(e.profiler.TopValues(entry.Name), 3); sample != "" {
			evidence["top_values"] = sample
		}
	}

	rationale := fmt.Sprintf("%q has ~%d distinct values", entry.Name, card)
	if cap > 0 {
		rationale += fmt.Sprintf(" (%.0f%% of the %d cap)", util*100, cap)
	}
	rationale += "; " + target + " to protect the cardinality budget."

	return Suggestion{
		Attribute:   entry.Name,
		SignalTypes: entry.SignalTypes,
		Action:      action,
		Severity:    severity,
		Rule:        RuleHighCardinality,
		Title:       fmt.Sprintf("High cardinality: %s", entry.Name),
		Rationale:   rationale,
		Cardinality: card,
		Evidence:    evidence,
	}, true
}

// piiRule recommends redacting an attribute that looks like it carries personal
// or secret data, detected by name shape and by sampled values. PII is almost
// always high-cardinality, so the tracker's top values are a cheap, effective
// signal. This is a deterministic heuristic that ships before the WS4b
// sensitive-data detector; it errs toward surfacing a redaction card for review
// rather than silently enforcing anything.
func (e *Engine) piiRule(entry *dictionary.AttributeEntry, card int64) (Suggestion, bool) {
	var sample []string
	if e.profiler != nil {
		for _, tv := range e.profiler.TopValues(entry.Name) {
			sample = append(sample, tv.Value)
		}
	}

	match, ok := detectPII(entry.Name, sample)
	if !ok {
		return Suggestion{}, false
	}

	evidence := map[string]string{
		"category": match.category,
		"matched":  match.source,
	}
	if match.pattern != "" {
		evidence["pattern"] = match.pattern
	}

	return Suggestion{
		Attribute:   entry.Name,
		SignalTypes: entry.SignalTypes,
		Action:      ActionRedact,
		Severity:    match.severity,
		Rule:        RulePIIShaped,
		Title:       fmt.Sprintf("Possible %s data: %s", match.category, entry.Name),
		Rationale: fmt.Sprintf("%q looks like %s (%s); redact its value before it leaves the pipeline.",
			entry.Name, match.category, match.detail),
		Cardinality: card,
		Evidence:    evidence,
	}, true
}

// classificationRules recommends action based on how the attribute stands
// against the official registry: deprecated -> rename, type-mismatch -> flag,
// not-in-registry -> flag (experimental). A clean match yields nothing.
func (e *Engine) classificationRules(entry *dictionary.AttributeEntry, card int64) []Suggestion {
	class, item, found := e.classify(entry)
	switch class {
	case semconv.ClassDeprecated:
		return []Suggestion{e.deprecatedSuggestion(entry, item, card)}
	case semconv.ClassTypeMismatch:
		return []Suggestion{e.typeMismatchSuggestion(entry, item, card)}
	case semconv.ClassNotInRegistry:
		return []Suggestion{e.notInRegistrySuggestion(entry, card)}
	default:
		// ClassMatched or unknown/empty (registry unavailable): nothing to flag.
		_ = found
		return nil
	}
}

func (e *Engine) deprecatedSuggestion(entry *dictionary.AttributeEntry, item semconv.Item, card int64) Suggestion {
	action := ActionFlag
	renamedTo := ""
	detail := "it is deprecated in the registry"
	if item.Deprecated != nil {
		if item.Deprecated.RenamedTo != "" {
			renamedTo = item.Deprecated.RenamedTo
			action = ActionRename
			detail = fmt.Sprintf("it is deprecated; the registry renames it to %q", renamedTo)
		} else if item.Deprecated.Reason != "" {
			detail = "it is deprecated: " + item.Deprecated.Reason
		}
	}
	evidence := map[string]string{}
	if renamedTo != "" {
		evidence["renamed_to"] = renamedTo
	}
	if len(evidence) == 0 {
		evidence = nil
	}
	return Suggestion{
		Attribute:      entry.Name,
		SignalTypes:    entry.SignalTypes,
		Action:         action,
		Severity:       SeverityMedium,
		Rule:           RuleDeprecated,
		Title:          fmt.Sprintf("Deprecated attribute: %s", entry.Name),
		Rationale:      fmt.Sprintf("%q is a deprecated convention; %s.", entry.Name, detail),
		Cardinality:    card,
		Classification: semconv.ClassDeprecated,
		RegistryKey:    item.Key,
		Evidence:       evidence,
	}
}

func (e *Engine) typeMismatchSuggestion(entry *dictionary.AttributeEntry, item semconv.Item, card int64) Suggestion {
	evidence := map[string]string{
		"observed_type": entry.Type,
		"registry_type": item.ValueType,
	}
	return Suggestion{
		Attribute:   entry.Name,
		SignalTypes: entry.SignalTypes,
		Action:      ActionFlag,
		Severity:    SeverityMedium,
		Rule:        RuleTypeMismatch,
		Title:       fmt.Sprintf("Type mismatch: %s", entry.Name),
		Rationale: fmt.Sprintf("%q is emitted as %q but the registry declares %q; align the emitted type.",
			entry.Name, entry.Type, item.ValueType),
		Cardinality:    card,
		Classification: semconv.ClassTypeMismatch,
		RegistryKey:    item.Key,
		Evidence:       evidence,
	}
}

func (e *Engine) notInRegistrySuggestion(entry *dictionary.AttributeEntry, card int64) Suggestion {
	return Suggestion{
		Attribute:   entry.Name,
		SignalTypes: entry.SignalTypes,
		Action:      ActionFlag,
		Severity:    SeverityLow,
		Rule:        RuleNotInRegistry,
		Title:       fmt.Sprintf("Not in registry: %s", entry.Name),
		Rationale: fmt.Sprintf("%q is not part of the official semantic conventions; review whether it is "+
			"experimental, should be namespaced, or standardized.", entry.Name),
		Cardinality:    card,
		Classification: semconv.ClassNotInRegistry,
	}
}

// classify resolves the attribute's standing against the registry. When no
// registry is wired it falls back to the classification the drift engine wrote
// onto the entry, so the rules still fire from persisted state.
func (e *Engine) classify(entry *dictionary.AttributeEntry) (string, semconv.Item, bool) {
	if e.registry != nil {
		return e.registry.Classify(entry.Name, entry.Type)
	}
	if entry.Classification != nil {
		return *entry.Classification, semconv.Item{}, false
	}
	return "", semconv.Item{}, false
}

// hasSignal reports whether the attribute is observed on the given signal type.
func hasSignal(sts []dictionary.SignalType, want dictionary.SignalType) bool {
	for _, st := range sts {
		if st == want {
			return true
		}
	}
	return false
}

// topValueSample renders up to n sampled values as a compact comma-separated
// string for display in a card's evidence.
func topValueSample(vals []cardinality.TopKItem, n int) string {
	if len(vals) == 0 {
		return ""
	}
	if len(vals) > n {
		vals = vals[:n]
	}
	parts := make([]string, 0, len(vals))
	for _, v := range vals {
		parts = append(parts, v.Value)
	}
	return strings.Join(parts, ", ")
}
