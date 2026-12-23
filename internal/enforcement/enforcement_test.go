package enforcement

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeExtractor struct {
	attrs []Attribute
	err   error
	calls int
}

func (f *fakeExtractor) Attributes(_ SignalType, _ []byte) ([]Attribute, error) {
	f.calls++
	return f.attrs, f.err
}

type fakePolicy struct {
	name   string
	dec    Decision
	panics bool
	calls  int
}

func (p *fakePolicy) Name() string { return p.name }

func (p *fakePolicy) Evaluate(_ SignalType, _ []Attribute, _ []byte) Decision {
	p.calls++
	if p.panics {
		panic("boom")
	}
	return p.dec
}

func newMetrics() *metrics.Metrics { return metrics.New(prometheus.NewRegistry()) }

func TestEngineDisabledIsTransparent(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	pol := &fakePolicy{name: "p", dec: Decision{Verdict: VerdictDrop}}
	e := NewEngine(Options{Enabled: false}, ex, []Policy{pol}, newMetrics(), nil)

	if got := e.Evaluate(context.Background(), SignalLog, []byte("x")); got.Verdict != VerdictPass {
		t.Fatalf("disabled engine verdict = %q, want pass", got.Verdict)
	}
	if ex.calls != 0 || pol.calls != 0 {
		t.Fatalf("disabled engine must not decode or evaluate (extractor=%d policy=%d)", ex.calls, pol.calls)
	}
	if e.Enabled() {
		t.Fatal("Enabled() = true for disabled engine")
	}
}

func TestEngineNilSafe(t *testing.T) {
	var e *Engine
	if e.Enabled() {
		t.Fatal("nil engine Enabled() = true")
	}
	if got := e.Evaluate(context.Background(), SignalLog, nil); got.Verdict != VerdictPass {
		t.Fatalf("nil engine verdict = %q, want pass", got.Verdict)
	}
}

func TestEngineObserveCountsButPasses(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	pol := &fakePolicy{name: "card", dec: Decision{Verdict: VerdictDrop, Policy: "card"}}
	m := newMetrics()
	e := NewEngine(Options{Enabled: true, Mode: ModeObserve, FailOpen: true}, ex, []Policy{pol}, m, nil)

	got := e.Evaluate(context.Background(), SignalMetric, []byte("x"))
	if got.Verdict != VerdictPass {
		t.Fatalf("observe mode verdict = %q, want pass (dry-run never applies)", got.Verdict)
	}
	// The would-be drop is still counted, labeled mode=observe.
	if c := testutil.ToFloat64(m.EnforcementActions.WithLabelValues("metric", "dropped", "card", "observe")); c != 1 {
		t.Fatalf("observe drop counter = %v, want 1", c)
	}
}

func TestEngineEnforceDrop(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	pol := &fakePolicy{name: "card", dec: Decision{Verdict: VerdictDrop, Policy: "card"}}
	m := newMetrics()
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce, FailOpen: true}, ex, []Policy{pol}, m, nil)

	got := e.Evaluate(context.Background(), SignalMetric, []byte("x"))
	if got.Verdict != VerdictDrop {
		t.Fatalf("enforce verdict = %q, want dropped", got.Verdict)
	}
	if !got.DropsSignal() {
		t.Fatal("DropsSignal() = false for drop verdict")
	}
	if c := testutil.ToFloat64(m.EnforcementActions.WithLabelValues("metric", "dropped", "card", "enforce")); c != 1 {
		t.Fatalf("enforce drop counter = %v, want 1", c)
	}
}

func TestEngineFailOpenOnExtractorError(t *testing.T) {
	ex := &fakeExtractor{err: errors.New("decode fail")}
	pol := &fakePolicy{name: "card", dec: Decision{Verdict: VerdictDrop}}
	m := newMetrics()
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce, FailOpen: true}, ex, []Policy{pol}, m, nil)

	got := e.Evaluate(context.Background(), SignalLog, []byte("x"))
	if got.Verdict != VerdictPass {
		t.Fatalf("fail-open verdict = %q, want pass", got.Verdict)
	}
	if pol.calls != 0 {
		t.Fatal("policy evaluated despite extractor error")
	}
	if c := testutil.ToFloat64(m.EnforcementActions.WithLabelValues("log", "fail_open", "none", "enforce")); c != 1 {
		t.Fatalf("fail_open counter = %v, want 1", c)
	}
}

func TestEngineFailClosedDropsOnError(t *testing.T) {
	ex := &fakeExtractor{err: errors.New("decode fail")}
	pol := &fakePolicy{name: "card", dec: Decision{Verdict: VerdictDrop}}
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce, FailOpen: false}, ex, []Policy{pol}, newMetrics(), nil)

	got := e.Evaluate(context.Background(), SignalLog, []byte("x"))
	if got.Verdict != VerdictDrop {
		t.Fatalf("fail-closed verdict = %q, want dropped", got.Verdict)
	}
}

func TestEnginePanicRecoversAndPasses(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	pol := &fakePolicy{name: "buggy", panics: true}
	m := newMetrics()
	// Even fail-closed must forward on a panic — a bug must never drop telemetry.
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce, FailOpen: false}, ex, []Policy{pol}, m, nil)

	got := e.Evaluate(context.Background(), SignalTrace, []byte("x"))
	if got.Verdict != VerdictPass {
		t.Fatalf("panic verdict = %q, want pass (unconditional)", got.Verdict)
	}
	if c := testutil.ToFloat64(m.EnforcementActions.WithLabelValues("trace", "error", "none", "enforce")); c != 1 {
		t.Fatalf("error counter = %v, want 1", c)
	}
}

func TestEngineDegradedWhenNoPolicies(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	m := newMetrics()
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce}, ex, nil, m, nil)

	if e.Healthy() {
		t.Fatal("engine with no policies should be degraded (Healthy=false)")
	}
	if got := e.Evaluate(context.Background(), SignalLog, []byte("x")); got.Verdict != VerdictPass {
		t.Fatalf("degraded verdict = %q, want pass", got.Verdict)
	}
	if c := testutil.ToFloat64(m.EnforcementHealthy); c != 0 {
		t.Fatalf("healthy gauge = %v, want 0", c)
	}
}

func TestEngineCanceledContextFailsOpen(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	pol := &fakePolicy{name: "card", dec: Decision{Verdict: VerdictDrop}}
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce, FailOpen: true}, ex, []Policy{pol}, newMetrics(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // deadline/cancel layer: already-done ctx must fail open

	if got := e.Evaluate(ctx, SignalLog, []byte("x")); got.Verdict != VerdictPass {
		t.Fatalf("canceled-ctx verdict = %q, want pass", got.Verdict)
	}
}

func TestEngineOversizedPayloadFailsOpen(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	pol := &fakePolicy{name: "card", dec: Decision{Verdict: VerdictDrop}}
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce, FailOpen: true, MaxBodyBytes: 4}, ex, []Policy{pol}, newMetrics(), nil)

	if got := e.Evaluate(context.Background(), SignalLog, []byte("too large")); got.Verdict != VerdictPass {
		t.Fatalf("oversized verdict = %q, want pass", got.Verdict)
	}
	if ex.calls != 0 {
		t.Fatal("oversized payload must skip decode")
	}
}

func TestEngineFirstNonPassWins(t *testing.T) {
	ex := &fakeExtractor{attrs: []Attribute{{Name: "a"}}}
	p1 := &fakePolicy{name: "p1", dec: Decision{Verdict: VerdictPass}}
	p2 := &fakePolicy{name: "p2", dec: Decision{Verdict: VerdictDrop}}
	p3 := &fakePolicy{name: "p3", dec: Decision{Verdict: VerdictSample}}
	e := NewEngine(Options{Enabled: true, Mode: ModeEnforce}, ex, []Policy{p1, p2, p3}, newMetrics(), nil)

	got := e.Evaluate(context.Background(), SignalLog, []byte("x"))
	if got.Verdict != VerdictDrop || got.Policy != "p2" {
		t.Fatalf("got verdict=%q policy=%q, want dropped/p2", got.Verdict, got.Policy)
	}
	if p3.calls != 0 {
		t.Fatal("evaluation did not short-circuit on first non-pass")
	}
}

func TestEngineDefaultTimeout(t *testing.T) {
	e := NewEngine(Options{Enabled: true}, &fakeExtractor{}, []Policy{&fakePolicy{name: "p"}}, nil, nil)
	if e.timeout != 10*time.Millisecond {
		t.Fatalf("default timeout = %s, want 10ms", e.timeout)
	}
	if e.mode != ModeObserve {
		t.Fatalf("default mode = %q, want observe", e.mode)
	}
}
