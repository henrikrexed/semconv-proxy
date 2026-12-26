package assist

import "github.com/henrikrexed/semconv-proxy/internal/enforcement"

// DetectorRedactor adapts the WS4b sensitive-data detector (ISI-8513) to the
// assist Redactor seam, so the same PII/secret/token ruleset that guards the
// data plane also scrubs an assist intent before it reaches the LLM. It uses the
// detector's always-populated masked value regardless of each rule's configured
// action: assist only ever masks, it never blocks a request.
type DetectorRedactor struct {
	d *enforcement.Detector
}

// NewDetectorRedactor wraps a detector as a Redactor.
func NewDetectorRedactor(d *enforcement.Detector) *DetectorRedactor {
	return &DetectorRedactor{d: d}
}

// Redact masks every sensitive span in value and returns the count of distinct
// rules that fired (0 = clean, value returned unchanged).
func (r *DetectorRedactor) Redact(value string) (string, int) {
	res := r.d.Evaluate(value)
	if !res.Matched() {
		return value, 0
	}
	return res.Redacted, len(res.RuleIDs)
}
