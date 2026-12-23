# Enforcement Stage — Design Spike (ISI-8510, WS0)

> **Status:** Design spike / GATE for WS4a ([ISI-8512](/ISI/issues/ISI-8512)) and WS4b ([ISI-8513](/ISI/issues/ISI-8513)). Parent: [ISI-8504](/ISI/issues/ISI-8504).
> **Author:** Winston (Architect) · **Date:** 2026-12-23
> **Decision posture:** pragmatic, fail-open, opt-in. The transparent zero-loss default is sacred — enforcement is something you *turn on*, never something you *inherit*.

## 1. Problem & Guiding Principle

The proxy is **transparent by design**. Every signal that enters the receiver is forwarded unmodified (`internal/exporter/forwarder.go`), and the semantic-convention analysis path is strictly observe-only (ring buffer → worker pool → dictionary). Cardinality budgets observe; they do not act.

Governance (ISI-8504) now needs the proxy to *optionally* act: drop, sample, or redact signals that violate a policy. The risk is obvious — an enforcement bug must never take down a customer's telemetry pipeline.

**Guiding principle:** For an observation-only user, the binary must behave byte-for-byte as it does today. Enforcement is an opt-in stage that is **fail-open by default**: any malfunction forwards the original payload unchanged. A signal is dropped/altered *only* by an explicit, healthy policy decision — never by an enforcement error, timeout, or panic.

## 2. Where the Stage Sits

Today the receiver handler does (per signal, synchronously, see `internal/receiver/otlp.go`):

```
body := io.ReadAll(req.Body)            // or req.MarshalProto() on gRPC
forwarder.Forward{Metrics,Traces,Logs}  // transparent, errors only logged, always 200 OK
enqueueAnalysis(body)                    // async, observe-only
```

The enforcement stage is a **synchronous interceptor on the forwarding path**, between reception and forward:

```mermaid
sequenceDiagram
    participant Recv as OTLP Receiver
    participant Enf as Enforcement Engine (opt-in)
    participant Fwd as Forwarder
    participant RB as Ring Buffer (analysis, async)

    Recv->>Recv: read body + unmarshal pdata (once)
    alt enforcement disabled (default)
        Recv->>Fwd: forward original bytes (unchanged)
    else enforcement enabled
        Recv->>Enf: Evaluate(pdata)
        Note over Enf: fail-open on error/timeout/panic
        Enf-->>Recv: Decision{Pass | Redact(payload) | Sample(payload) | Drop}
        alt Pass / fail-open
            Recv->>Fwd: forward original bytes
        else Redact / Sample
            Recv->>Fwd: forward re-marshaled payload
        else Drop
            Note over Recv: not forwarded (counted)
        end
    end
    Recv->>RB: enqueue (always observe the ORIGINAL)
```

Key placement decisions:

- **Unmarshal once.** The receiver currently keeps raw `protoBytes`. Enforcement needs structured `pdata` (`pmetric.Metrics` / `ptrace.Traces` / `plog.Logs`). We unmarshal once in the handler and hand the same `pdata` to both enforcement and (optionally) analysis, avoiding a double decode. When enforcement is **disabled**, we skip the unmarshal entirely and keep the current raw-bytes fast path — zero added cost for observation-only users.
- **Analysis always sees the original.** Enqueue the pre-enforcement payload to the ring buffer so the dictionary and cardinality view reflect what the customer *actually sent*, not what we let through. (Config flag `enforcement.analyze_post_action` can flip this later if a user wants to see the post-enforcement view; out of scope for v1.)
- **Interface boundary.** New package `internal/enforcement` exposing:

```go
type Decision struct {
    Action  Action        // Pass | Redact | Sample | Drop
    Payload []byte        // re-marshaled bytes for Redact/Sample; nil => reuse original
    Policy  string        // policy id that fired, for metrics/audit
}

type Engine interface {
    // Evaluate is called on the hot path. It MUST NOT panic (recovered
    // internally) and MUST honor the deadline in ctx; on any error it
    // returns Pass so the caller forwards the original payload.
    Evaluate(ctx context.Context, sig SignalType, data pdata) Decision
}
```

The receiver holds an optional `Engine` (nil when disabled), exactly mirroring how it already holds an optional `*metrics.Metrics`. No change to the forwarder's contract — it still receives bytes.

## 3. Fail-Open Semantics (non-negotiable)

Fail-open is enforced at three layers so no single bug can drop telemetry:

1. **Engine-internal recover.** `Evaluate` wraps policy evaluation in `defer recover()`. A panic → log + `enforcement_actions_total{action="error"}` + return `Pass`.
2. **Deadline.** The handler passes `context.WithTimeout(ctx, cfg.Enforcement.Timeout)` (default **10ms**). If evaluation exceeds it, the engine returns `Pass` and increments `action="fail_open"`. The budget (§6) is set well under this ceiling so the timeout is a backstop, not a normal path.
3. **Nil/unhealthy engine.** If the policy source fails to load at startup, or a hot-reload produces an invalid policy set, the engine enters a **degraded state** that returns `Pass` for everything and surfaces `enforcement_healthy=0`. The proxy still boots and forwards — governance visibility is lost, delivery is not.

`fail_open: false` (strict/fail-closed) is a **non-default, explicitly-opt-in** knob for high-assurance deployments that would rather drop than leak. It is gated behind a config flag and documented as dangerous. Default stays `true`.

`mode: observe` (dry-run) is the recommended on-ramp: policies are evaluated and **counted** (what *would* have been dropped/redacted) but never applied. This lets an operator validate a policy set against real traffic before flipping `mode: enforce`. Directly reuses the muscle memory of the cardinality observe-only tracker.

## 4. Config / CRD Surface

Add an `Enforcement` block to `internal/config/config.go` (same mapstructure + viper overlay pattern as the rest of `Config`; file keys snake_case for the Helm ConfigMap, hyphenated for CLI):

```go
type EnforcementConfig struct {
    Enabled      bool          `mapstructure:"enabled"`        // default false
    Mode         string        `mapstructure:"mode"`           // "observe" (dry-run) | "enforce"; default "observe"
    FailOpen     bool          `mapstructure:"fail-open"`      // default true
    Timeout      time.Duration `mapstructure:"timeout"`        // default 10ms
    PolicySource string        `mapstructure:"policy-source"`  // file path or CRD ref
    MaxBodyBytes int           `mapstructure:"max-body-bytes"` // skip (fail-open) oversized payloads
}
```

- **Enable/disable:** a single `enforcement.enabled=false` default means the stage does not exist for anyone who does not ask for it. Flipping it on without a policy source → degraded/Pass (visible, safe).
- **CRD surface — reuse, don't reinvent.** The policy vocabulary is the **ContentPolicy CRD** already designed in ISI-8051/8052/8074 (scrub-allowlist). We extend it with an `enforcement` section (`action: drop|sample|redact`, `match:` selector, `sampleRate`, `redact:` field list) rather than minting a new CRD. In-cluster, a lightweight controller/informer watches ContentPolicy objects and writes the resolved policy set to the proxy's `policy-source` path (or pushes via the existing API). Out-of-cluster / bare-binary users point `policy-source` at a YAML file. Hot-reload via fsnotify on that path; a bad reload keeps the last-good set and flags `enforcement_healthy=0`.

Helm `values.yaml` gains an `enforcement:` map mapping 1:1 to the env vars `SEMCONV_PROXY_ENFORCEMENT_*` (extend the `envKeys` table in `config.go`).

## 5. Weaver-Binary Strategy for the In-Proxy Validate Loop

**Decision: the Weaver binary does NOT run on the hot path. The in-proxy validate loop evaluates a pre-resolved registry snapshot in-process.**

The three options, honestly weighed:

| Option | Latency | Ops cost | Verdict |
|--------|---------|----------|---------|
| **Shell-out per request** (`exec.Command(weaver, "registry", "check", …)`) | Process spawn (~ms–tens of ms) + temp-dir materialization **per signal** | Low | ❌ Fatal for a per-signal hot path. This is the pattern we use for CI/builder (`weaver_validate_test.go`, `handlers_builder.go`) and it belongs there, not here. |
| **Bundle in-process** | Native | — | ❌ Weaver is a Rust binary with no Go binding. Cannot call its resolver in-process without CGO/FFI we won't take on. |
| **Long-lived sidecar** (`weaver registry live-check` streaming mode) | One network hop per batch | Medium (extra container, lifecycle, backpressure) | ⚠️ Viable as a **power mode** for users who want Weaver's full rego/advice engine online, but overkill and an availability liability for the common case. |

**Chosen design — snapshot + in-process matcher:**

- Weaver stays a **build/CI-time asset-authoring tool**. It resolves the registry offline into the snapshot `data/registry.json` — exactly the pattern `internal/semconv/registry.go` already consumes. The ContentPolicy / allowlist is compiled against that snapshot.
- The hot-path validate loop is a **Go-native matcher** over already-unmarshaled `pdata`: allowlist/denylist and schema-shape checks are map lookups on attribute keys + cheap type/enum checks. This is O(attributes) with no allocation beyond the decision, and keeps us inside the §6 budget.
- **Rego/OPA** (the same policy language the Weaver Builder already emits, `internal/export/policy.go`) is offered as an **opt-in power mode**: either embed `github.com/open-policy-agent/opa` for in-process rego eval, or route to the Weaver live-check **sidecar**. Both are gated, off by default, and documented with their latency cost. v1 ships the Go-native matcher only; the `Engine` interface makes the rego backend a drop-in later.

Net: we reuse the Weaver investment where it shines (offline authoring + CI, already built in P2) and refuse to pay process-spawn latency on every span. Boring, and it scales.

## 6. Latency & Throughput Budget (hard limits)

These are **acceptance gates** for WS4a/WS4b, not aspirations:

| Metric | Budget | Backstop |
|--------|--------|----------|
| Added p99 latency, **Pass / allowlist-matcher** path | ≤ **1 ms** over transparent baseline | `timeout=10ms` fails open |
| Added p99 latency, **Redact** path (regex/field-strip + re-marshal) | ≤ **5 ms** | same |
| Sustained throughput (signals/s) with a pass-through policy | ≥ **95%** of transparent baseline at equal core count | — |
| Steady-state heap growth from enforcement | ~0 (no per-request retained allocation beyond the decision) | — |
| Enabled-but-degraded (no policy) overhead | indistinguishable from transparent | — |

The unmarshal-once design means the dominant new cost is the proto decode we were going to pay in the analysis path anyway; enforcement reuses it. The re-marshal cost is only incurred when a Redact/Sample decision actually mutates the payload — Pass reuses the original bytes verbatim.

### Load-Test Plan

Delivered as part of WS0→WS4 handoff; executed by WS5 ([ISI-8518](/ISI/issues/ISI-8518), Testing Architect) as an acceptance gate.

1. **Harness.** Synthetic OTLP generator (`telemetrygen` or a Go-benchmark feeding `pmetric/ptrace/plog` fixtures) → proxy → a `/dev/null` OTLP sink (httptest server returning 200). Reuse `internal/exporter/forwarder_test.go` sink patterns.
2. **Matrix.** `{transparent baseline}` × `{enforcement observe}` × `{enforcement enforce, pass-through}` × `{enforcement enforce, 10% redact}`, across metrics/traces/logs, at 1/4/16 cores.
3. **Measurements.** p50/p95/p99 added latency, sustained throughput, heap/GC, and a chaos case: a deliberately slow/panicking policy to prove fail-open holds (zero dropped signals, `fail_open`/`error` counters increment, latency bounded by `timeout`).
4. **Pass criteria.** The budget table above. CI runs the pass-through latency check as a regression guard (mirrors the cardinality CI gate, ISI-2238).

## 7. Action Metrics

Extend `internal/metrics/metrics.go` with the established `semconv_proxy_*` vocabulary:

```go
EnforcementActions   *prometheus.CounterVec  // {signal_type, action, policy}
EnforcementEvalTime  *prometheus.HistogramVec // {signal_type}
EnforcementHealthy   prometheus.Gauge        // 1 healthy, 0 degraded/no-policy
```

- `semconv_proxy_enforcement_actions_total{signal_type, action, policy}` where `action ∈ {pass, dropped, sampled, redacted, fail_open, error}`. In `mode=observe`, the *would-be* actions still increment (labeled the same) so dry-run is measurable; a `mode` label or a `dry_run` suffix distinguishes applied from counted — decided at implementation, documented either way.
- `semconv_proxy_enforcement_eval_duration_seconds{signal_type}` — the budget guard's data source.
- `semconv_proxy_enforcement_healthy` — alertable: `0` means governance is blind even though the pipeline is fine.

Existing `signals_dropped_total` stays reserved for **delivery** failures (forward retries exhausted). Enforcement drops are a distinct, intentional category — never conflate a policy drop with a backend outage.

## 8. Prior-Art Reuse (explicit)

| Source | What we reuse |
|--------|---------------|
| ContentPolicy CRD + scrub-allowlist (ISI-8051/8052/8074) | Policy CRD shape and allowlist semantics — extend with an `enforcement` action section; do not mint a new CRD. |
| Collector redaction (ISI-2239) | Redaction action vocabulary (field strip / hash / mask) and the attribute `Classification` field (present in the dictionary model, currently unused — this is its first consumer). |
| Cardinality CI (ISI-2238) | The observe-only → CI-gate pattern. `mode=observe` mirrors the cardinality tracker; the load-test regression gate mirrors the cardinality CI gate. |
| Weaver builder/validate (P2, `internal/export`) | Offline registry resolution → `data/registry.json` snapshot and the rego policy emitter (future OPA power mode). Kept off the hot path. |

## 9. Handoff / Open Decisions for WS4

Decisions deferred to implementation but scoped here so WS4a/WS4b are unblocked:

- **observe-action label scheme** (`mode` label vs `dry_run` suffix) — either is fine; pick one and document.
- **Sample determinism** — hash-based consistent sampling (trace-id aware) vs rate-based. Recommend trace-id-aware for traces so spans of one trace share a fate.
- **OPA power mode** — in-process embed vs live-check sidecar. Defer to a follow-up spike if a user needs full rego online; v1 is Go-native matcher.
- **Post-action analysis view** (`analyze_post_action`) — out of scope for v1.

These are knobs, not blockers. The interface (`Engine` + `Decision`), the placement (receiver interceptor, unmarshal-once), the fail-open contract (three layers), the config surface, the metrics, and the Weaver decision are settled. **WS4a (metrics/observability) and WS4b (implementation) can proceed.**
