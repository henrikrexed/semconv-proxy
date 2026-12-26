package assist

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/export"
)

// fakeProposer returns a canned draft and records the prompt it was handed, so a
// test can assert what (metadata-only, redacted) content crossed the seam.
type fakeProposer struct {
	out    string
	err    error
	gotHad Prompt
}

func (f *fakeProposer) Propose(_ context.Context, p Prompt) (string, error) {
	f.gotHad = p
	return f.out, f.err
}
func (f *fakeProposer) Model() string { return "fake-model" }

// fakeRedactor masks any occurrence of "secret" and counts it as one rule firing.
type fakeRedactor struct{}

func (fakeRedactor) Redact(v string) (string, int) {
	if strings.Contains(v, "secret") {
		return strings.ReplaceAll(v, "secret", "[REDACTED]"), 1
	}
	return v, 0
}

func newDict(t *testing.T, attrs map[string][]dictionary.SignalType, card map[string]int64) *dictionary.Dictionary {
	t.Helper()
	d, err := dictionary.New(&dictionary.Config{ShardCount: 4, PerAttrCap: 100000}, slog.Default())
	if err != nil {
		t.Fatalf("dictionary.New: %v", err)
	}
	for name, sigs := range attrs {
		e := &dictionary.AttributeEntry{
			Name:        name,
			Type:        "string",
			SignalTypes: sigs,
			Cardinality: card[name],
		}
		d.Upsert(e)
	}
	return d
}

func sig(s ...string) []dictionary.SignalType {
	out := make([]dictionary.SignalType, len(s))
	for i, v := range s {
		out[i] = dictionary.SignalType(v)
	}
	return out
}

func TestAssist_AcceptsKnownRejectsUnknown(t *testing.T) {
	d := newDict(t,
		map[string][]dictionary.SignalType{
			"user.id":             sig("trace", "log"),
			"http.request.method": sig("trace"),
		},
		map[string]int64{"user.id": 5000, "http.request.method": 8},
	)
	fp := &fakeProposer{out: `{"steps":[
		{"attribute":"user.id","action":"drop"},
		{"attribute":"does.not.exist","action":"drop"},
		{"attribute":"http.request.method","action":"frobnicate"},
		{"attribute":"user.id","action":"rename"}
	]}`}
	e := NewEngine(Options{Dict: d, Proposer: fp, Redactor: fakeRedactor{}})

	resp, err := e.Assist(context.Background(), Request{Intent: "clean up high-cardinality attrs"})
	if err != nil {
		t.Fatalf("Assist: %v", err)
	}
	if len(resp.Accepted) != 1 || resp.Accepted[0].Attribute != "user.id" || resp.Accepted[0].Action != "drop" {
		t.Fatalf("accepted = %+v, want one user.id drop", resp.Accepted)
	}
	// unknown attr, unknown action, rename-without-target → three rejects.
	if len(resp.Rejected) != 3 {
		t.Fatalf("rejected = %+v, want 3", resp.Rejected)
	}
	if resp.Model != "fake-model" {
		t.Errorf("model = %q", resp.Model)
	}
	// The accepted drop step must scope to user.id's observed signals.
	if got := resp.Accepted[0].SignalTypes; len(got) != 2 {
		t.Errorf("signal scope = %v, want trace+log", got)
	}
	// The emitted config must mention the dropped key.
	if !strings.Contains(resp.Config, "user.id") {
		t.Errorf("config missing user.id:\n%s", resp.Config)
	}
}

func TestAssist_RedactsIntentBeforeProposing(t *testing.T) {
	d := newDict(t, map[string][]dictionary.SignalType{"user.id": sig("log")}, nil)
	fp := &fakeProposer{out: `{"steps":[]}`}
	e := NewEngine(Options{Dict: d, Proposer: fp, Redactor: fakeRedactor{}})

	resp, err := e.Assist(context.Background(), Request{Intent: "drop the secret token attribute"})
	if err != nil {
		t.Fatalf("Assist: %v", err)
	}
	if resp.RedactedSpans != 1 {
		t.Errorf("RedactedSpans = %d, want 1", resp.RedactedSpans)
	}
	if strings.Contains(fp.gotHad.Intent, "secret") {
		t.Errorf("raw 'secret' reached the proposer: %q", fp.gotHad.Intent)
	}
	if !strings.Contains(resp.SafeIntent, "[REDACTED]") {
		t.Errorf("SafeIntent not redacted: %q", resp.SafeIntent)
	}
}

func TestAssist_CatalogIsMetadataOnlyAndBounded(t *testing.T) {
	d := newDict(t,
		map[string][]dictionary.SignalType{"a": sig("trace"), "b": sig("trace"), "c": sig("metric")},
		map[string]int64{"a": 100, "b": 300, "c": 50},
	)
	fp := &fakeProposer{out: `{"steps":[]}`}
	e := NewEngine(Options{Dict: d, Proposer: fp, MaxContextAttrs: 2})

	if _, err := e.Assist(context.Background(), Request{Intent: "x"}); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	cat := fp.gotHad.Catalog
	if len(cat) != 2 {
		t.Fatalf("catalog len = %d, want 2 (bounded)", len(cat))
	}
	// Ordered most-expensive-first: b (300) then a (100).
	if cat[0].Name != "b" || cat[1].Name != "a" {
		t.Errorf("catalog order = %q,%q, want b,a", cat[0].Name, cat[1].Name)
	}
}

func TestAssist_SignalFilterNarrowsCatalog(t *testing.T) {
	d := newDict(t,
		map[string][]dictionary.SignalType{"t.attr": sig("trace"), "m.attr": sig("metric")},
		map[string]int64{"t.attr": 10, "m.attr": 10},
	)
	fp := &fakeProposer{out: `{"steps":[]}`}
	e := NewEngine(Options{Dict: d, Proposer: fp})

	if _, err := e.Assist(context.Background(), Request{Intent: "x", SignalTypes: []string{"metric"}}); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	if len(fp.gotHad.Catalog) != 1 || fp.gotHad.Catalog[0].Name != "m.attr" {
		t.Fatalf("catalog = %+v, want only m.attr", fp.gotHad.Catalog)
	}
}

func TestAssist_EmptyIntent(t *testing.T) {
	d := newDict(t, nil, nil)
	e := NewEngine(Options{Dict: d, Proposer: &fakeProposer{out: "{}"}})
	if _, err := e.Assist(context.Background(), Request{Intent: "   "}); err != ErrEmptyIntent {
		t.Fatalf("err = %v, want ErrEmptyIntent", err)
	}
}

func TestAssist_UnparseableModelOutput(t *testing.T) {
	d := newDict(t, nil, nil)
	e := NewEngine(Options{Dict: d, Proposer: &fakeProposer{out: "I cannot help with that."}})
	if _, err := e.Assist(context.Background(), Request{Intent: "x"}); err != ErrUnparseable {
		t.Fatalf("err = %v, want ErrUnparseable", err)
	}
}

func TestAssist_ToleratesFencedJSON(t *testing.T) {
	d := newDict(t, map[string][]dictionary.SignalType{"user.id": sig("log")}, nil)
	fp := &fakeProposer{out: "Sure! Here you go:\n```json\n{\"steps\":[{\"attribute\":\"user.id\",\"action\":\"redact\"}]}\n```\n"}
	e := NewEngine(Options{Dict: d, Proposer: fp})
	resp, err := e.Assist(context.Background(), Request{Intent: "x"})
	if err != nil {
		t.Fatalf("Assist: %v", err)
	}
	if len(resp.Accepted) != 1 || resp.Accepted[0].Action != "redact" {
		t.Fatalf("accepted = %+v, want one redact", resp.Accepted)
	}
}

func TestAssist_MaxStepsBound(t *testing.T) {
	d := newDict(t, map[string][]dictionary.SignalType{"a": sig("trace")}, nil)
	fp := &fakeProposer{out: `{"steps":[
		{"attribute":"a","action":"drop"},
		{"attribute":"a","action":"drop"},
		{"attribute":"a","action":"drop"}
	]}`}
	e := NewEngine(Options{Dict: d, Proposer: fp, MaxSteps: 2})
	resp, err := e.Assist(context.Background(), Request{Intent: "x"})
	if err != nil {
		t.Fatalf("Assist: %v", err)
	}
	if len(resp.Accepted) != 2 {
		t.Fatalf("accepted = %d, want 2 (capped)", len(resp.Accepted))
	}
	if len(resp.Rejected) != 1 || resp.Rejected[0].Reason != "exceeds max steps" {
		t.Fatalf("rejected = %+v, want 1 exceeds-max-steps", resp.Rejected)
	}
}

func TestResolveSignals(t *testing.T) {
	observed := []string{"trace", "log"}
	// proposed subset kept
	if got := resolveSignals([]string{"log"}, observed); len(got) != 1 || got[0] != "log" {
		t.Errorf("subset: got %v", got)
	}
	// proposed signal not observed → dropped, falls back to observed
	if got := resolveSignals([]string{"metric"}, observed); len(got) != 2 {
		t.Errorf("not-observed: got %v, want observed fallback", got)
	}
	// empty → observed
	if got := resolveSignals(nil, observed); len(got) != 2 {
		t.Errorf("empty: got %v", got)
	}
}

// Ensure the engine satisfies the behavior the API handler depends on without a
// redactor (nil redactor = passthrough, never panics).
func TestAssist_NilRedactorPassthrough(t *testing.T) {
	d := newDict(t, map[string][]dictionary.SignalType{"a": sig("trace")}, nil)
	fp := &fakeProposer{out: `{"steps":[{"attribute":"a","action":"drop"}]}`}
	e := NewEngine(Options{Dict: d, Proposer: fp})
	resp, err := e.Assist(context.Background(), Request{Intent: "keep secret"})
	if err != nil {
		t.Fatalf("Assist: %v", err)
	}
	if resp.RedactedSpans != 0 || resp.SafeIntent != "keep secret" {
		t.Errorf("passthrough failed: spans=%d intent=%q", resp.RedactedSpans, resp.SafeIntent)
	}
	_ = export.PipelineActionDrop
}
