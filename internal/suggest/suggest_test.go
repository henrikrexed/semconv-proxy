package suggest

import (
	"testing"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
)

// --- test doubles -----------------------------------------------------------

type stubLister struct{ entries []*dictionary.AttributeEntry }

func (s stubLister) List(*dictionary.Filter) []*dictionary.AttributeEntry { return s.entries }

type stubProfiler struct {
	card map[string]int64
	top  map[string][]cardinality.TopKItem
}

func (s stubProfiler) Cardinality(name string) int64 { return s.card[name] }
func (s stubProfiler) TopValues(name string) []cardinality.TopKItem {
	return s.top[name]
}

type stubClassifier struct {
	class map[string]string
	item  map[string]semconv.Item
}

func (s stubClassifier) Classify(name, _ string) (string, semconv.Item, bool) {
	c, ok := s.class[name]
	if !ok {
		return semconv.ClassNotInRegistry, semconv.Item{}, false
	}
	return c, s.item[name], true
}

func entry(name, typ string, signals ...dictionary.SignalType) *dictionary.AttributeEntry {
	if len(signals) == 0 {
		signals = []dictionary.SignalType{dictionary.SignalTypeTrace}
	}
	return &dictionary.AttributeEntry{Name: name, Type: typ, SignalTypes: signals}
}

// engineWith builds an engine from explicit doubles, bypassing the typed
// constructor so tests can inject interfaces directly.
func engineWith(l lister, c classifier, p profiler, cfg Config) *Engine {
	return &Engine{dict: l, registry: c, profiler: p, cfg: cfg.withDefaults()}
}

func findRule(r Report, attr, rule string) (Suggestion, bool) {
	for _, s := range r.Suggestions {
		if s.Attribute == attr && s.Rule == rule {
			return s, true
		}
	}
	return Suggestion{}, false
}

// --- tests ------------------------------------------------------------------

func TestHighCardinalityDropForTraces(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("http.target", "string")}},
		stubClassifier{class: map[string]string{"http.target": semconv.ClassMatched}},
		stubProfiler{card: map[string]int64{"http.target": 5000}},
		Config{HighCardinalityThreshold: 1000, PerAttrCap: 1000},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "http.target", RuleHighCardinality)
	if !ok {
		t.Fatal("expected a high-cardinality suggestion")
	}
	if s.Action != ActionDrop {
		t.Errorf("trace attribute should drop, got %q", s.Action)
	}
	if s.Severity != SeverityHigh { // 5000 >= cap -> util 500% -> high
		t.Errorf("expected high severity, got %q", s.Severity)
	}
	if s.Cardinality != 5000 {
		t.Errorf("cardinality = %d, want 5000", s.Cardinality)
	}
}

func TestHighCardinalityAggregateForMetrics(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("custom.dim", "string", dictionary.SignalTypeMetric)}},
		stubClassifier{class: map[string]string{"custom.dim": semconv.ClassNotInRegistry}},
		stubProfiler{card: map[string]int64{"custom.dim": 1200}},
		Config{HighCardinalityThreshold: 1000, PerAttrCap: 1000},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "custom.dim", RuleHighCardinality)
	if !ok {
		t.Fatal("expected a high-cardinality suggestion")
	}
	if s.Action != ActionAggregate {
		t.Errorf("metric attribute should aggregate, got %q", s.Action)
	}
}

func TestHighCardinalityUtilizationTrigger(t *testing.T) {
	// Below the absolute threshold but at 90% of cap -> should still fire.
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("a.b", "string")}},
		stubClassifier{class: map[string]string{"a.b": semconv.ClassMatched}},
		stubProfiler{card: map[string]int64{"a.b": 900}},
		Config{HighCardinalityThreshold: 10000, HighCardinalityUtilPct: 0.8, PerAttrCap: 1000},
	)
	r := e.Suggest(time.Unix(0, 0))
	if _, ok := findRule(r, "a.b", RuleHighCardinality); !ok {
		t.Fatal("expected utilization-based high-cardinality suggestion")
	}
}

func TestLowCardinalityNoSuggestion(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("http.method", "string")}},
		stubClassifier{class: map[string]string{"http.method": semconv.ClassMatched}},
		stubProfiler{card: map[string]int64{"http.method": 7}},
		Config{HighCardinalityThreshold: 1000, PerAttrCap: 1000},
	)
	r := e.Suggest(time.Unix(0, 0))
	if r.Total != 0 {
		t.Fatalf("clean low-card matched attribute should yield no cards, got %d: %+v", r.Total, r.Suggestions)
	}
}

func TestPIIByName(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("user.email", "string")}},
		stubClassifier{class: map[string]string{"user.email": semconv.ClassMatched}},
		stubProfiler{},
		Config{},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "user.email", RulePIIShaped)
	if !ok {
		t.Fatal("expected a PII suggestion for user.email")
	}
	if s.Action != ActionRedact || s.Severity != SeverityHigh {
		t.Errorf("got action=%q severity=%q, want redact/high", s.Action, s.Severity)
	}
	if s.Evidence["category"] != "email" {
		t.Errorf("category = %q, want email", s.Evidence["category"])
	}
}

func TestPIIByValueEmail(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("contact", "string")}},
		stubClassifier{class: map[string]string{"contact": semconv.ClassNotInRegistry}},
		stubProfiler{top: map[string][]cardinality.TopKItem{
			"contact": {{Value: "jane@example.com", Count: 3}},
		}},
		Config{},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "contact", RulePIIShaped)
	if !ok {
		t.Fatal("expected a PII suggestion from an email-shaped value")
	}
	if s.Evidence["pattern"] != "email" || s.Evidence["matched"] != "value" {
		t.Errorf("evidence = %+v, want pattern=email matched=value", s.Evidence)
	}
}

func TestPIIByValueCreditCardLuhn(t *testing.T) {
	// 4111111111111111 is a valid Luhn test number; 4111111111111112 is not.
	good := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("acct", "string")}},
		stubClassifier{},
		stubProfiler{top: map[string][]cardinality.TopKItem{"acct": {{Value: "4111 1111 1111 1111", Count: 2}}}},
		Config{},
	)
	if _, ok := findRule(good.Suggest(time.Unix(0, 0)), "acct", RulePIIShaped); !ok {
		t.Fatal("expected PII suggestion for valid Luhn card number")
	}
	bad := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("order", "string")}},
		stubClassifier{},
		stubProfiler{top: map[string][]cardinality.TopKItem{"order": {{Value: "4111111111111112", Count: 2}}}},
		Config{},
	)
	if _, ok := findRule(bad.Suggest(time.Unix(0, 0)), "order", RulePIIShaped); ok {
		t.Fatal("non-Luhn digit string should not be flagged as a card number")
	}
}

func TestDeprecatedRename(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("http.method", "string")}},
		stubClassifier{
			class: map[string]string{"http.method": semconv.ClassDeprecated},
			item: map[string]semconv.Item{"http.method": {
				Key:        "attribute:http.method",
				Deprecated: &semconv.Deprecation{RenamedTo: "http.request.method"},
			}},
		},
		stubProfiler{},
		Config{},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "http.method", RuleDeprecated)
	if !ok {
		t.Fatal("expected a deprecated suggestion")
	}
	if s.Action != ActionRename {
		t.Errorf("action = %q, want rename", s.Action)
	}
	if s.Evidence["renamed_to"] != "http.request.method" {
		t.Errorf("renamed_to = %q, want http.request.method", s.Evidence["renamed_to"])
	}
}

func TestTypeMismatchFlag(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("http.response.status_code", "string")}},
		stubClassifier{
			class: map[string]string{"http.response.status_code": semconv.ClassTypeMismatch},
			item:  map[string]semconv.Item{"http.response.status_code": {Key: "attribute:http.response.status_code", ValueType: "int"}},
		},
		stubProfiler{},
		Config{},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "http.response.status_code", RuleTypeMismatch)
	if !ok {
		t.Fatal("expected a type-mismatch suggestion")
	}
	if s.Action != ActionFlag || s.Evidence["registry_type"] != "int" || s.Evidence["observed_type"] != "string" {
		t.Errorf("unexpected suggestion: %+v", s)
	}
}

func TestNotInRegistryFlag(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("my.custom.attr", "string")}},
		stubClassifier{class: map[string]string{}}, // -> not-in-registry
		stubProfiler{},
		Config{},
	)
	r := e.Suggest(time.Unix(0, 0))
	s, ok := findRule(r, "my.custom.attr", RuleNotInRegistry)
	if !ok {
		t.Fatal("expected a not-in-registry suggestion")
	}
	if s.Action != ActionFlag || s.Severity != SeverityLow {
		t.Errorf("got action=%q severity=%q, want flag/low", s.Action, s.Severity)
	}
}

func TestMultipleCardsPerAttribute(t *testing.T) {
	// user.email is both PII and high-cardinality and not-in-registry: expect
	// three distinct cards for the one attribute.
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{entry("user.email", "string")}},
		stubClassifier{class: map[string]string{}}, // not-in-registry
		stubProfiler{card: map[string]int64{"user.email": 9000}},
		Config{HighCardinalityThreshold: 1000, PerAttrCap: 1000},
	)
	r := e.Suggest(time.Unix(0, 0))
	for _, rule := range []string{RulePIIShaped, RuleHighCardinality, RuleNotInRegistry} {
		if _, ok := findRule(r, "user.email", rule); !ok {
			t.Errorf("expected rule %q to fire for user.email", rule)
		}
	}
	if r.Summary[ActionRedact] != 1 || r.Summary[ActionDrop] != 1 || r.Summary[ActionFlag] != 1 {
		t.Errorf("summary tally wrong: %+v", r.Summary)
	}
}

func TestSuggestionsSortedBySeverity(t *testing.T) {
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{
			entry("custom.one", "string"),    // not-in-registry -> low
			entry("user.password", "string"), // PII -> high
		}},
		stubClassifier{class: map[string]string{}},
		stubProfiler{},
		Config{},
	)
	r := e.Suggest(time.Unix(0, 0))
	if len(r.Suggestions) < 2 {
		t.Fatalf("expected at least 2 suggestions, got %d", len(r.Suggestions))
	}
	if r.Suggestions[0].Severity.rank() < r.Suggestions[len(r.Suggestions)-1].Severity.rank() {
		t.Error("suggestions not ordered by descending severity")
	}
}

func TestCardinalityFallbackToEntry(t *testing.T) {
	// No profiler: the engine should use the cardinality recorded on the entry.
	ent := entry("x.y", "string")
	ent.Cardinality = 4000
	e := engineWith(
		stubLister{[]*dictionary.AttributeEntry{ent}},
		stubClassifier{class: map[string]string{"x.y": semconv.ClassMatched}},
		nil,
		Config{HighCardinalityThreshold: 1000, PerAttrCap: 1000},
	)
	r := e.Suggest(time.Unix(0, 0))
	if _, ok := findRule(r, "x.y", RuleHighCardinality); !ok {
		t.Fatal("expected high-cardinality from entry-recorded cardinality")
	}
}

func TestNilRegistryUsesEntryClassification(t *testing.T) {
	cls := semconv.ClassDeprecated
	ent := entry("old.attr", "string")
	ent.Classification = &cls
	e := engineWith(stubLister{[]*dictionary.AttributeEntry{ent}}, nil, nil, Config{})
	r := e.Suggest(time.Unix(0, 0))
	if _, ok := findRule(r, "old.attr", RuleDeprecated); !ok {
		t.Fatal("expected deprecated card from entry classification when registry is nil")
	}
}

func TestReportStampedAndSummed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	e := engineWith(stubLister{nil}, stubClassifier{}, stubProfiler{}, Config{})
	r := e.Suggest(now)
	if !r.GeneratedAt.Equal(now) {
		t.Errorf("GeneratedAt = %v, want %v", r.GeneratedAt, now)
	}
	if r.Total != 0 || len(r.Summary) != 0 {
		t.Errorf("empty dictionary should yield empty report, got total=%d summary=%+v", r.Total, r.Summary)
	}
}
