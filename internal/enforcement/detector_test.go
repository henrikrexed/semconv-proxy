package enforcement

import (
	"strings"
	"testing"
)

// mustDetector builds a detector over the built-in rules with the given rule ids
// promoted to the given action; all other built-ins stay at their default
// (report). Unknown ids fail the test.
func mustDetector(t *testing.T, promote map[string]RuleAction) *Detector {
	t.Helper()
	specs := DefaultRuleSpecs()
	for id, act := range promote {
		found := false
		for i := range specs {
			if specs[i].ID == id {
				specs[i].Action = act
				found = true
			}
		}
		if !found {
			t.Fatalf("promote: unknown rule id %q", id)
		}
	}
	rules, err := CompileRules(specs)
	if err != nil {
		t.Fatalf("CompileRules: %v", err)
	}
	return NewDetector(rules)
}

func TestBuiltinRulesCompile(t *testing.T) {
	rules := DefaultRules() // panics on a bad built-in pattern
	if len(rules) == 0 {
		t.Fatal("expected built-in rules")
	}
	for _, r := range rules {
		if r.Action != RuleActionReport {
			t.Errorf("built-in %q defaults to %q, want report (safe default)", r.ID, r.Action)
		}
	}
}

func TestDetectPII(t *testing.T) {
	d := mustDetector(t, nil)
	cases := []struct {
		name  string
		value string
		rule  string
		sens  Sensitivity
	}{
		{"email", "contact alice@example.com now", "pii.email", SensitivityPII},
		{"ssn", "ssn 123-45-6789 on file", "pii.us_ssn", SensitivityPII},
		{"visa", "card 4111 1111 1111 1111 charged", "pii.credit_card", SensitivityPII},
		{"jwt", "auth eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.abc123def", "token.jwt", SensitivityToken},
		{"aws", "key AKIAIOSFODNN7EXAMPLE leaked", "secret.aws_access_key", SensitivitySecret},
		{"bearer", "Authorization: Bearer abcdef123456ghijkl", "token.bearer", SensitivityToken},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----", "secret.private_key", SensitivitySecret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := d.Evaluate(tc.value)
			if !res.Matched() {
				t.Fatalf("expected a match for %q", tc.value)
			}
			if !contains(res.RuleIDs, tc.rule) {
				t.Errorf("rules = %v, want to contain %q", res.RuleIDs, tc.rule)
			}
			if !containsSens(res.Sensitivities, tc.sens) {
				t.Errorf("sensitivities = %v, want %q", res.Sensitivities, tc.sens)
			}
		})
	}
}

func TestCreditCardLuhnGating(t *testing.T) {
	d := mustDetector(t, nil)
	// A 16-digit run that fails Luhn (e.g. an order id) must not be flagged.
	if res := d.Evaluate("order 1234567812345678 shipped"); res.Matched() {
		t.Errorf("non-Luhn digit run flagged as card: %v", res.RuleIDs)
	}
	// A valid test Visa passes Luhn and is flagged.
	if res := d.Evaluate("4111111111111111"); !contains(res.RuleIDs, "pii.credit_card") {
		t.Errorf("valid Luhn card not flagged: %v", res.RuleIDs)
	}
}

func TestNoFalsePositiveOnCleanText(t *testing.T) {
	d := mustDetector(t, nil)
	for _, v := range []string{
		"", "user logged in", "http.method=GET status=200",
		"duration 1234567 ns", "service checkout-v2 started",
	} {
		if res := d.Evaluate(v); res.Matched() {
			t.Errorf("clean value %q flagged by %v", v, res.RuleIDs)
		}
	}
}

func TestRedactMasksValue(t *testing.T) {
	d := mustDetector(t, map[string]RuleAction{"pii.email": RuleActionRedact})
	res := d.Evaluate("from bob@example.com to carol@example.com")
	if res.Action != RuleActionRedact {
		t.Fatalf("action = %q, want redact", res.Action)
	}
	if strings.Contains(res.Redacted, "@example.com") {
		t.Errorf("redacted value still leaks email: %q", res.Redacted)
	}
	if n := strings.Count(res.Redacted, mask); n != 2 {
		t.Errorf("mask count = %d, want 2 (one per email): %q", n, res.Redacted)
	}
}

func TestBlockBeatsRedactBeatsReport(t *testing.T) {
	// A value carrying both an email (promoted to redact) and an AWS key
	// (promoted to block) must take the strongest action: block.
	d := mustDetector(t, map[string]RuleAction{
		"pii.email":             RuleActionRedact,
		"secret.aws_access_key": RuleActionBlock,
	})
	res := d.Evaluate("alice@example.com used AKIAIOSFODNN7EXAMPLE")
	if res.Action != RuleActionBlock {
		t.Fatalf("action = %q, want block (strongest)", res.Action)
	}
	// Redacted is populated regardless of action (the caller decides whether to
	// apply it); a record-level block drops the record and ignores it, but the
	// masked value must still be leak-free for resource-level use.
	if strings.Contains(res.Redacted, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(res.Redacted, "@example.com") {
		t.Errorf("masked value still leaks: %q", res.Redacted)
	}
}

func TestRedactMergesOverlappingSpans(t *testing.T) {
	// bearer and jwt rules both match the same token region; redaction must emit
	// a single mask over the merged span, not two masks with a leak between.
	d := mustDetector(t, map[string]RuleAction{
		"token.bearer": RuleActionRedact,
		"token.jwt":    RuleActionRedact,
	})
	res := d.Evaluate("Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.abc123def")
	if res.Action != RuleActionRedact {
		t.Fatalf("action = %q, want redact", res.Action)
	}
	if strings.Contains(res.Redacted, "eyJ") {
		t.Errorf("redacted value still leaks token header: %q", res.Redacted)
	}
}

func TestDisabledRuleNotEvaluated(t *testing.T) {
	specs := DefaultRuleSpecs()
	for i := range specs {
		specs[i].Enabled = false
	}
	rules, err := CompileRules(specs)
	if err != nil {
		t.Fatalf("CompileRules: %v", err)
	}
	d := NewDetector(rules)
	if res := d.Evaluate("alice@example.com AKIAIOSFODNN7EXAMPLE"); res.Matched() {
		t.Errorf("disabled rules still fired: %v", res.RuleIDs)
	}
}

func TestBadPatternIsCompileError(t *testing.T) {
	_, err := RuleSpec{ID: "bad", Pattern: "("}.Compile()
	if err == nil {
		t.Fatal("expected compile error for invalid regex")
	}
	_, err = RuleSpec{ID: "", Pattern: "x"}.Compile()
	if err == nil {
		t.Fatal("expected error for empty id")
	}
	_, err = RuleSpec{ID: "nocl", Pattern: "x", Classifier: "nope"}.Compile()
	if err == nil {
		t.Fatal("expected error for unknown classifier")
	}
}

func TestLuhn(t *testing.T) {
	for _, v := range []string{"4111111111111111", "4111 1111 1111 1111", "79927398713"} {
		if !luhnValid(v) {
			t.Errorf("luhnValid(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "1", "1234567812345678", "79927398710"} {
		if luhnValid(v) {
			t.Errorf("luhnValid(%q) = true, want false", v)
		}
	}
}

func contains(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}

func containsSens(s []Sensitivity, want Sensitivity) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}
