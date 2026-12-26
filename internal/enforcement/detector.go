package enforcement

import "sort"

// Detector evaluates a set of compiled rules against string values. It is
// stateless and safe for concurrent use: all mutable work happens in locals, so a
// single Detector can back the whole receiver hot path.
type Detector struct {
	rules []Rule
}

// NewDetector builds a detector over the given rules. Disabled rules are retained
// but skipped at evaluation time, so a config hot-reload can flip Enabled without
// rebuilding the detector.
func NewDetector(rules []Rule) *Detector {
	return &Detector{rules: rules}
}

// Match is a single rule firing against a value.
type Match struct {
	RuleID      string
	Sensitivity Sensitivity
	Action      RuleAction
	// Start and End are byte offsets of the matched span within the scanned value.
	Start int
	End   int
}

// Scan returns every rule match in value, in rule order. A rule with a classifier
// only yields a match when the classifier accepts the matched substring. The
// result is unsorted across rules by offset; callers that need ordered spans
// (redaction) use Evaluate, which sorts internally.
func (d *Detector) Scan(value string) []Match {
	if value == "" || len(d.rules) == 0 {
		return nil
	}
	var matches []Match
	for i := range d.rules {
		r := &d.rules[i]
		if !r.Enabled {
			continue
		}
		locs := r.pattern.FindAllStringIndex(value, -1)
		for _, loc := range locs {
			if r.classifier != nil && !r.classifier(value[loc[0]:loc[1]]) {
				continue
			}
			matches = append(matches, Match{
				RuleID:      r.ID,
				Sensitivity: r.Sensitivity,
				Action:      r.Action,
				Start:       loc[0],
				End:         loc[1],
			})
		}
	}
	return matches
}

// actionRank orders the three actions by severity so a value matching several
// rules takes the strongest: Block wins over Redact wins over Report.
func actionRank(a RuleAction) int {
	switch a {
	case RuleActionBlock:
		return 3
	case RuleActionRedact:
		return 2
	default:
		return 1
	}
}

// Result summarizes scanning one value: the strongest action requested by any
// match, the distinct sensitivities seen, the rule ids that fired, and — when the
// strongest action is Redact — the value with every matched span masked.
type Result struct {
	Action        RuleAction
	Sensitivities []Sensitivity
	RuleIDs       []string
	// Redacted is the value with every matched span masked. It is populated
	// whenever any rule matched, independent of Action — the detector is a pure
	// function and leaves the apply/drop choice to the caller. (A record-level
	// block drops the record and ignores this; a resource/scope-level match that
	// cannot be surgically dropped uses it to mask instead.)
	Redacted string
}

// Matched reports whether any rule fired.
func (r Result) Matched() bool { return len(r.RuleIDs) > 0 }

// mask is the fixed replacement token for a redacted span. A constant-width token
// (rather than per-character stars) avoids leaking the original value length.
const mask = "[REDACTED]"

// Evaluate scans value and returns the aggregated Result: the strongest action
// across all matches, the distinct sensitivities and rule ids that fired, and the
// fully-masked value (every matched span replaced, overlapping spans merged so
// nothing sensitive survives). Redacted is populated whenever any rule matched,
// independent of Action; the caller decides whether to apply it.
func (d *Detector) Evaluate(value string) Result {
	matches := d.Scan(value)
	if len(matches) == 0 {
		return Result{Action: RuleActionReport}
	}

	strongest := RuleActionReport
	sensSet := map[Sensitivity]struct{}{}
	ruleSet := map[string]struct{}{}
	for _, m := range matches {
		if actionRank(m.Action) > actionRank(strongest) {
			strongest = m.Action
		}
		sensSet[m.Sensitivity] = struct{}{}
		ruleSet[m.RuleID] = struct{}{}
	}

	return Result{
		Action:        strongest,
		Sensitivities: sortedSensitivities(sensSet),
		RuleIDs:       sortedKeys(ruleSet),
		Redacted:      redactSpans(value, matches),
	}
}

// redactSpans replaces every matched span with the mask token, merging
// overlapping spans so a region covered by two rules is masked exactly once and
// no sensitive bytes leak between adjacent matches.
func redactSpans(value string, matches []Match) string {
	spans := make([][2]int, 0, len(matches))
	for _, m := range matches {
		spans = append(spans, [2]int{m.Start, m.End})
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i][0] != spans[j][0] {
			return spans[i][0] < spans[j][0]
		}
		return spans[i][1] < spans[j][1]
	})

	var b []byte
	cursor := 0
	i := 0
	for i < len(spans) {
		start, end := spans[i][0], spans[i][1]
		j := i + 1
		for j < len(spans) && spans[j][0] <= end {
			if spans[j][1] > end {
				end = spans[j][1]
			}
			j++
		}
		if start > cursor {
			b = append(b, value[cursor:start]...)
		}
		b = append(b, mask...)
		cursor = end
		i = j
	}
	if cursor < len(value) {
		b = append(b, value[cursor:]...)
	}
	return string(b)
}

func sortedSensitivities(set map[Sensitivity]struct{}) []Sensitivity {
	out := make([]Sensitivity, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
