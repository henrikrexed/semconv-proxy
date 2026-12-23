// Package enforcement implements the opt-in, fail-open active-enforcement stage
// designed in WS0 (docs/architecture/enforcement-stage.md). It sits
// synchronously between the OTLP receiver and the forwarder and may drop,
// sample, or redact signals that violate a policy, while preserving the
// transparent zero-loss default for observation-only users.
//
// The transparent default is sacred: when the engine is nil or disabled the
// receiver keeps its raw-bytes fast path and this package adds zero cost. A
// signal is dropped/altered only by an explicit, healthy policy decision —
// never by an enforcement error, timeout, or panic (fail-open, three layers;
// see Engine.Evaluate).
//
// Two policies compose into one Engine:
//   - WS4a (ISI-8512): the cardinality Policy (cardinality_policy.go) blocks or
//     samples signals carrying rogue high-cardinality attributes;
//   - WS4b (ISI-8513): a PII/secret Policy wraps the Detector (rules.go,
//     detector.go) and emits VerdictRedact (with a re-marshaled Payload) or
//     VerdictDrop.
//
// The engine-level outcome is Verdict; it is deliberately distinct from the
// rule-level Action (report/redact/block) in rules.go, which is one layer below.
package enforcement

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/metrics"
)

// Verdict is the engine-level outcome recorded for a single OTLP export request.
// It mirrors the Decision.Action vocabulary of the WS0 design (§2); it is named
// Verdict to stay distinct from the rule-level Action type in rules.go.
type Verdict string

const (
	// VerdictPass forwards the signal unchanged.
	VerdictPass Verdict = "pass"
	// VerdictDrop intentionally does not forward the signal (governance drop,
	// distinct from a delivery failure).
	VerdictDrop Verdict = "dropped"
	// VerdictSample is a drop decided by a sampling rule (a fraction of matching
	// signals is kept). Like VerdictDrop, the receiver does not forward it.
	VerdictSample Verdict = "sampled"
	// VerdictRedact forwards a rewritten payload (Decision.Payload). Emitted by
	// the WS4b PII policy; the receiver forwards Payload in its place.
	VerdictRedact Verdict = "redacted"
	// VerdictFailOpen marks a signal forwarded unchanged because evaluation
	// errored or timed out under fail-open (the default).
	VerdictFailOpen Verdict = "fail_open"
	// VerdictError marks a recovered policy panic (always forwarded).
	VerdictError Verdict = "error"
)

// Mode controls whether decisions are applied or only counted.
type Mode string

const (
	// ModeObserve (dry-run) evaluates policies and counts the would-be verdict
	// but always forwards. The recommended on-ramp to validate a policy set
	// against real traffic before flipping to enforce.
	ModeObserve Mode = "observe"
	// ModeEnforce applies decisions (drop/sample/redact).
	ModeEnforce Mode = "enforce"
)

// SignalType identifies the OTLP signal under evaluation.
type SignalType string

const (
	SignalMetric SignalType = "metric"
	SignalTrace  SignalType = "trace"
	SignalLog    SignalType = "log"
)

// Attribute is a decoded telemetry attribute handed to a Policy. It mirrors the
// analysis extractor's output so enforcement reuses the same decode semantics.
type Attribute struct {
	Name  string
	Value string
	Type  string
}

// Decision is the result of evaluating one signal against the policy set.
type Decision struct {
	Verdict Verdict
	// Payload is the re-marshaled bytes to forward when Verdict is VerdictRedact.
	// Nil means "forward the original bytes" (all non-redact verdicts).
	Payload []byte
	Policy  string // id of the policy that fired; empty when Pass
	Reason  string // human-readable, for logs/audit
}

// DropsSignal reports whether the receiver must withhold the signal from the
// forwarder. Only Drop and Sample withhold; Pass/FailOpen/Error/Redact forward
// (Redact forwards Decision.Payload).
func (d Decision) DropsSignal() bool {
	return d.Verdict == VerdictDrop || d.Verdict == VerdictSample
}

func pass() Decision { return Decision{Verdict: VerdictPass} }

// Policy is one pluggable enforcement rule. WS4a provides CardinalityPolicy;
// WS4b plugs in a PII/secret policy. Evaluate MUST be cheap (a Go-native matcher
// over already-decoded attributes, per WS0 design §5) and MUST return Pass on
// any internal uncertainty — the Engine recovers panics but a well-behaved
// policy never relies on that.
//
// attrs is the decoded attribute set (sufficient for detection and for
// drop/sample decisions). data is the original OTLP proto payload, passed
// through for policies that must rewrite it: a VerdictRedact policy owns its own
// pdata walk + re-marshal and returns the result in Decision.Payload, keeping
// this package free of pdata-type coupling. Policies that only inspect
// attributes (e.g. cardinality) ignore data.
type Policy interface {
	Name() string
	Evaluate(sig SignalType, attrs []Attribute, data []byte) Decision
}

// Extractor decodes an OTLP proto payload into the attributes a Policy inspects.
// It is injected so this package stays decoupled from internal/analysis and
// trivially unit-testable with a fake.
type Extractor interface {
	Attributes(sig SignalType, data []byte) ([]Attribute, error)
}

// errPanic is the sentinel returned by evaluateGuarded when a policy panicked,
// so Evaluate can forward unconditionally (a bug must never drop telemetry) even
// under fail-closed.
var errPanic = errors.New("enforcement: policy panicked")

// Options configures an Engine.
type Options struct {
	Enabled      bool
	Mode         Mode
	FailOpen     bool
	Timeout      time.Duration // per-signal evaluation deadline; default 10ms
	MaxBodyBytes int           // payloads larger than this skip evaluation (fail-open); 0 = no limit
}

// Engine is the synchronous enforcement interceptor. The zero value is unusable;
// construct with NewEngine. A nil *Engine is safe to call (Enabled reports false).
type Engine struct {
	enabled  bool
	mode     Mode
	failOpen bool
	timeout  time.Duration
	maxBody  int

	policies  []Policy
	extractor Extractor
	m         *metrics.Metrics
	logger    *slog.Logger

	healthy atomic.Bool
}

// NewEngine builds an Engine. If enabled but missing an extractor or any policy
// the engine is degraded: it forwards everything and reports Healthy()==false so
// operators can alert on blind governance without risking delivery.
func NewEngine(opts Options, extractor Extractor, policies []Policy, m *metrics.Metrics, logger *slog.Logger) *Engine {
	if opts.Mode == "" {
		opts.Mode = ModeObserve
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Millisecond
	}
	if logger == nil {
		logger = slog.Default()
	}
	e := &Engine{
		enabled:   opts.Enabled,
		mode:      opts.Mode,
		failOpen:  opts.FailOpen,
		timeout:   opts.Timeout,
		maxBody:   opts.MaxBodyBytes,
		policies:  policies,
		extractor: extractor,
		m:         m,
		logger:    logger,
	}
	healthy := opts.Enabled && extractor != nil && len(policies) > 0
	e.healthy.Store(healthy)
	if m != nil {
		m.SetEnforcementHealthy(healthy)
	}
	if opts.Enabled && !healthy {
		logger.Warn("enforcement enabled but degraded (no extractor or policies); forwarding everything",
			"policies", len(policies), "extractor", extractor != nil)
	}
	return e
}

// Enabled reports whether the engine should be consulted on the hot path. Safe
// on a nil receiver.
func (e *Engine) Enabled() bool { return e != nil && e.enabled }

// Mode returns the engine mode (observe or enforce).
func (e *Engine) Mode() Mode {
	if e == nil {
		return ModeObserve
	}
	return e.mode
}

// Healthy reports whether a policy set is loaded and evaluable. A degraded
// engine still forwards; it just cannot enforce.
func (e *Engine) Healthy() bool { return e != nil && e.healthy.Load() }

// Evaluate inspects one signal and returns the decision the receiver must apply.
//
// Fail-open is enforced in three layers so no single bug drops telemetry:
//  1. panic — evaluateGuarded recovers, counts a VerdictError, and passes
//     unconditionally (even under fail-closed);
//  2. deadline — a context timeout (Options.Timeout, default 10ms) is a backstop
//     checked at policy boundaries; on timeout the default (fail-open) passes and
//     counts VerdictFailOpen;
//  3. degraded/oversized — a missing policy set or an over-MaxBodyBytes payload
//     passes.
//
// In ModeObserve the would-be verdict is still counted but Evaluate always
// returns Pass, so dry-run is measurable without affecting delivery.
func (e *Engine) Evaluate(ctx context.Context, sig SignalType, data []byte) Decision {
	if e == nil || !e.enabled {
		return pass()
	}

	start := time.Now()
	defer func() {
		if e.m != nil {
			e.m.ObserveEnforcementEval(string(sig), time.Since(start).Seconds())
		}
	}()

	// Layer 3a: degraded engine forwards everything.
	if !e.healthy.Load() {
		e.record(sig, VerdictPass, "")
		return pass()
	}
	// Layer 3b: oversized payloads skip evaluation to bound latency.
	if e.maxBody > 0 && len(data) > e.maxBody {
		e.record(sig, VerdictFailOpen, "")
		return pass()
	}

	evalCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	dec, err := e.evaluateGuarded(evalCtx, sig, data)
	switch {
	case errors.Is(err, errPanic):
		// Layer 1: already counted inside the recover; forward unconditionally.
		return pass()
	case err != nil:
		// Layer 2 (timeout) or a decode error.
		if e.failOpen {
			e.record(sig, VerdictFailOpen, "")
			return pass()
		}
		// Fail-closed (dangerous, opt-in): rather drop than leak.
		e.logger.Warn("enforcement fail-closed drop on evaluation error",
			"signal_type", sig, "error", err)
		e.record(sig, VerdictError, "")
		if e.mode == ModeEnforce {
			return Decision{Verdict: VerdictDrop, Policy: "fail_closed", Reason: err.Error()}
		}
		return pass()
	default:
		e.record(sig, dec.Verdict, dec.Policy)
		if e.mode == ModeObserve {
			return pass()
		}
		return dec
	}
}

func (e *Engine) evaluateGuarded(ctx context.Context, sig SignalType, data []byte) (dec Decision, err error) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("enforcement policy panic recovered", "signal_type", sig, "panic", r)
			e.record(sig, VerdictError, "")
			dec = pass()
			err = errPanic
		}
	}()

	if ctx.Err() != nil {
		return pass(), ctx.Err()
	}

	attrs, aerr := e.extractor.Attributes(sig, data)
	if aerr != nil {
		return pass(), aerr
	}

	for _, p := range e.policies {
		if ctx.Err() != nil {
			return pass(), ctx.Err()
		}
		d := p.Evaluate(sig, attrs, data)
		if d.Verdict != VerdictPass {
			if d.Policy == "" {
				d.Policy = p.Name()
			}
			return d, nil
		}
	}
	return pass(), nil
}

// record emits the action counter, labeled with the engine mode so dry-run
// (observe) and applied (enforce) decisions are distinguishable per WS0 §7.
func (e *Engine) record(sig SignalType, verdict Verdict, policy string) {
	if e.m != nil {
		e.m.RecordEnforcementAction(string(sig), string(verdict), policy, string(e.mode))
	}
}
