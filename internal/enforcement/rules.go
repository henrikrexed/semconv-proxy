// Package enforcement — sensitive-data detection (WS4b, ISI-8513).
//
// This file and sensitive_detector.go provide the self-contained PII/secret/token
// detection domain logic for the opt-in, fail-open enforcement stage designed in
// WS0 (docs/architecture/enforcement-stage.md). They deliberately depend on
// nothing from the WS4a Engine/Policy skeleton (ISI-8512) so they can be developed
// and tested independently and then plugged into that Engine via a thin
// SensitivePolicy once WS4a lands (see docs/architecture/ws4b-sensitive-data.md
// for the integration contract and the open redaction-seam question).
//
// Naming note: the per-rule decision type here is RuleAction (report/redact/block)
// to avoid colliding with the engine-level Action vocabulary WS4a defines
// (pass/dropped/sampled/redacted/…). The two are distinct concepts — a rule's
// action vs. the whole-signal decision — and keeping the names apart lets both
// files coexist in the enforcement package after a merge.
package enforcement

import (
	"fmt"
	"regexp"
)

// Sensitivity is the coarse class a rule assigns to a match. It is deliberately
// small and stable: it becomes a metric label and the value surfaced to the
// governance view, so dashboards can group by it without knowing rule names.
type Sensitivity string

const (
	SensitivityPII    Sensitivity = "pii"
	SensitivitySecret Sensitivity = "secret"
	SensitivityToken  Sensitivity = "token"
)

// RuleAction is what a rule does when it fires. Report is the safe on-ramp
// (detect + count only, never mutate); Redact masks the matched substring in
// place; Block requests that the carrying record be dropped. RuleAction is
// per-rule and opt-in so an operator promotes rules report → redact → block one
// at a time as confidence grows, bounding false-positive blast radius.
type RuleAction string

const (
	RuleActionReport RuleAction = "report"
	RuleActionRedact RuleAction = "redact"
	RuleActionBlock  RuleAction = "block"
)

// Classifier is an optional secondary check run against a regex candidate before
// it is accepted as a real match. It cuts false positives on shape-ambiguous
// patterns (a 16-digit run is only a credit card if it passes Luhn). nil means
// "the regex match is authoritative".
type Classifier func(candidate string) bool

// Rule is one detector: a compiled pattern, the class it assigns, the action it
// takes, and whether it is active. A rule with a classifier only counts a regex
// hit as a match when the classifier also accepts the matched substring.
type Rule struct {
	ID          string
	Sensitivity Sensitivity
	Action      RuleAction
	Enabled     bool

	pattern    *regexp.Regexp
	classifier Classifier
}

// RuleSpec is the declarative, config-facing shape of a rule. The engine compiles
// specs into Rules at construction time so a bad regex is a startup error, never a
// hot-path surprise. The built-in rule set is expressed as specs too.
type RuleSpec struct {
	ID          string      `mapstructure:"id"`
	Sensitivity Sensitivity `mapstructure:"sensitivity"`
	Action      RuleAction  `mapstructure:"action"`
	Enabled     bool        `mapstructure:"enabled"`
	// Pattern is a Go RE2 regular expression. Required.
	Pattern string `mapstructure:"pattern"`
	// Classifier names a built-in secondary check (currently only "luhn"); empty
	// means the regex match is authoritative.
	Classifier string `mapstructure:"classifier"`
}

var namedClassifiers = map[string]Classifier{
	"luhn": luhnValid,
}

// Compile turns a spec into a ready-to-evaluate Rule, validating the regex and
// resolving any named classifier. A zero Action normalizes to Report (fail-safe:
// an unspecified action never mutates or drops).
func (s RuleSpec) Compile() (Rule, error) {
	if s.ID == "" {
		return Rule{}, fmt.Errorf("enforcement: rule has empty id")
	}
	if s.Pattern == "" {
		return Rule{}, fmt.Errorf("enforcement: rule %q has empty pattern", s.ID)
	}
	re, err := regexp.Compile(s.Pattern)
	if err != nil {
		return Rule{}, fmt.Errorf("enforcement: rule %q: invalid pattern: %w", s.ID, err)
	}
	action := s.Action
	if action == "" {
		action = RuleActionReport
	}
	var cl Classifier
	if s.Classifier != "" {
		c, ok := namedClassifiers[s.Classifier]
		if !ok {
			return Rule{}, fmt.Errorf("enforcement: rule %q: unknown classifier %q", s.ID, s.Classifier)
		}
		cl = c
	}
	return Rule{
		ID:          s.ID,
		Sensitivity: s.Sensitivity,
		Action:      action,
		Enabled:     s.Enabled,
		pattern:     re,
		classifier:  cl,
	}, nil
}

// CompileRules compiles a slice of specs, failing on the first invalid one. The
// returned rules preserve input order, which also fixes action precedence when a
// value matches several rules (see Detector.Evaluate).
func CompileRules(specs []RuleSpec) ([]Rule, error) {
	rules := make([]Rule, 0, len(specs))
	for _, s := range specs {
		r, err := s.Compile()
		if err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// builtinSpecs is the default rule set. Every built-in starts in Report mode so
// enabling enforcement out of the box never drops or mutates a customer's
// telemetry — the operator opts each rule up to redact/block deliberately. The
// patterns are intentionally conservative (anchored on structural markers) to
// keep false positives low; redact/block being opt-in is the second safety net.
var builtinSpecs = []RuleSpec{
	{
		ID:          "pii.email",
		Sensitivity: SensitivityPII,
		Action:      RuleActionReport,
		Enabled:     true,
		Pattern:     `[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`,
	},
	{
		ID:          "pii.credit_card",
		Sensitivity: SensitivityPII,
		Action:      RuleActionReport,
		Enabled:     true,
		// 13–19 digits, optionally grouped by spaces or hyphens. Luhn gates it so
		// arbitrary long digit runs (order ids, timestamps) are not flagged.
		Pattern:    `\b(?:\d[ -]?){12,18}\d\b`,
		Classifier: "luhn",
	},
	{
		ID:          "pii.us_ssn",
		Sensitivity: SensitivityPII,
		Action:      RuleActionReport,
		Enabled:     true,
		Pattern:     `\b\d{3}-\d{2}-\d{4}\b`,
	},
	{
		ID:          "secret.aws_access_key",
		Sensitivity: SensitivitySecret,
		Action:      RuleActionReport,
		Enabled:     true,
		Pattern:     `\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`,
	},
	{
		ID:          "secret.private_key",
		Sensitivity: SensitivitySecret,
		Action:      RuleActionReport,
		Enabled:     true,
		Pattern:     `-----BEGIN (?:RSA |EC |OPENSSH |DSA |PGP )?PRIVATE KEY-----`,
	},
	{
		ID:          "token.jwt",
		Sensitivity: SensitivityToken,
		Action:      RuleActionReport,
		Enabled:     true,
		// Three base64url segments separated by dots; the header almost always
		// starts with "eyJ" (base64 of `{"`), anchoring us off random triples.
		Pattern: `\beyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\b`,
	},
	{
		ID:          "token.bearer",
		Sensitivity: SensitivityToken,
		Action:      RuleActionReport,
		Enabled:     true,
		Pattern:     `(?i)\bbearer\s+[A-Za-z0-9_\-.=]{10,}`,
	},
}

// DefaultRules returns a freshly compiled copy of the built-in rule set. It
// panics only on a programmer error (a malformed built-in pattern), which the
// package tests catch rather than it ever reaching production.
func DefaultRules() []Rule {
	rules, err := CompileRules(builtinSpecs)
	if err != nil {
		panic(fmt.Sprintf("enforcement: built-in rules failed to compile: %v", err))
	}
	return rules
}

// DefaultRuleSpecs returns a copy of the built-in specs, for config templates and
// documentation generators that show operators the starting rule set.
func DefaultRuleSpecs() []RuleSpec {
	out := make([]RuleSpec, len(builtinSpecs))
	copy(out, builtinSpecs)
	return out
}

// BuildRules returns the built-in rule set with per-rule overrides applied,
// compiled and ready for a Detector. actions maps a rule id to one of
// "report"/"redact"/"block" (promoting it from its safe report default);
// disabled lists rule ids to turn off entirely. An unknown id in either input is
// an error so a config typo fails fast at startup rather than silently no-op'ing
// — the opposite failure (a rule quietly not enforcing) is the dangerous one.
func BuildRules(actions map[string]string, disabled []string) ([]Rule, error) {
	specs := DefaultRuleSpecs()
	index := make(map[string]int, len(specs))
	for i := range specs {
		index[specs[i].ID] = i
	}
	for id, act := range actions {
		i, ok := index[id]
		if !ok {
			return nil, fmt.Errorf("enforcement: sensitive-data action override for unknown rule %q", id)
		}
		switch RuleAction(act) {
		case RuleActionReport, RuleActionRedact, RuleActionBlock:
			specs[i].Action = RuleAction(act)
		default:
			return nil, fmt.Errorf("enforcement: rule %q: action must be report|redact|block, got %q", id, act)
		}
	}
	for _, id := range disabled {
		i, ok := index[id]
		if !ok {
			return nil, fmt.Errorf("enforcement: sensitive-data disable for unknown rule %q", id)
		}
		specs[i].Enabled = false
	}
	return CompileRules(specs)
}

// luhnValid reports whether the digits in s satisfy the Luhn checksum. Non-digit
// bytes (spaces, hyphens) are ignored so grouped card numbers validate. A string
// with fewer than two digits is rejected.
func luhnValid(s string) bool {
	sum := 0
	alt := false
	digits := 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		digits++
		d := int(c - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return digits >= 2 && sum%10 == 0
}
