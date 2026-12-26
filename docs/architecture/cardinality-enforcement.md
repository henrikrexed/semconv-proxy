# Cardinality Enforcement (WS4a)

> **Status:** Implemented — ISI-8512 (WS4a). Parent: ISI-8504. Builds on the
> [Enforcement Stage design](enforcement-stage.md) (WS0, ISI-8510).

Cardinality tracking in the proxy was **observe-only**: `internal/cardinality`
counted distinct attribute values and the forwarder passed every signal through
unchanged. WS4a adds the first *active* consumer of the enforcement stage: it can
**block (drop)** or **sample** signals that carry attributes whose cardinality
has blown past a configured budget, before they reach the backend.

The transparent zero-loss default is preserved: enforcement is **opt-in** and
**fail-open**. With `enforcement.enabled: false` (the default) the receiver keeps
its raw-bytes fast path and the engine is never built — byte-for-byte identical
to prior behavior.

## How it works

The enforcement engine (`internal/enforcement`) is a synchronous interceptor on
the forwarding path (`receiver → [enforcement] → forwarder`). For an enabled
engine, each OTLP export request is:

1. decoded once into attributes (reusing the analysis extractor);
2. evaluated by each registered `Policy` in order; the first non-pass `Decision`
   wins;
3. applied — `Drop`/`Sample` withhold the request from the forwarder (the client
   still gets `200 OK`; the proxy intentionally absorbs it), `Redact` forwards a
   rewritten payload (WS4b), `Pass` forwards the original.

Analysis **always** observes the original payload, so the dictionary and
cardinality view reflect what the customer actually sent.

### The cardinality policy

`CardinalityPolicy` reads each attribute's observed cardinality from the shared
(observe-only) tracker and compares it to a budget:

- **per-attribute budgets** (`budgets`) take precedence;
- a **default budget** (`default-budget`, `0` = off) applies to any other tracked
  attribute;
- an attribute whose observed cardinality **strictly exceeds** its budget is
  *rogue*.

When a request carries a rogue attribute:

- **`action: drop`** — the whole request is withheld.
- **`action: sample`** — the rogue attribute's value is hashed (FNV-1a) into a
  deterministic keep/drop bucket sized by `sample-rate`. The *same* high-
  cardinality value is consistently kept or dropped across requests, so the
  distinct values forwarded for that attribute are bounded to roughly
  `sample-rate × cardinality` — a stable cap, not a random subset.

Because the policy reads the tracker that the analysis path populates, there is a
brief warmup before a newly-rogue attribute is recognized; during that window the
policy under-enforces (passes), which is the safe direction.

> **Granularity:** v1 enforces at OTLP-request level — a request is withheld if
> *any* of its datapoints carries a rogue, dropped-bucket value. Per-datapoint
> rewriting is out of scope for WS4a.

## Configuration

Enforcement is a nested config subtree (file-driven; see WS0 §4). Keys are
hyphenated to match the CLI flag style.

```yaml
enforcement:
  enabled: true           # default false — off means fully transparent
  mode: observe           # observe (dry-run, count only) | enforce
  fail-open: true         # default true; false (fail-closed) is dangerous, opt-in
  timeout: 10ms           # per-signal evaluation deadline (backstop)
  max-body-bytes: 0       # payloads larger than this skip evaluation (fail-open); 0 = no limit
  cardinality:
    action: drop          # drop | sample
    default-budget: 0     # applies to any tracked attr without an explicit budget; 0 = off
    sample-rate: 0.1      # fraction of rogue values to KEEP when action=sample
    budgets:
      user.id: 1000       # per-attribute distinct-value budgets
      http.target: 500
```

**Recommended on-ramp:** start with `mode: observe`. Policies are evaluated and
the *would-be* actions are counted (labeled `mode="observe"`) but never applied,
so you can validate budgets against real traffic before flipping to
`mode: enforce`.

## Metrics

Added to the `semconv_proxy_*` namespace:

| Metric | Type | Labels | Meaning |
|--------|------|--------|---------|
| `enforcement_actions_total` | counter | `signal_type`, `action`, `policy`, `mode` | actions taken; `action ∈ {pass, dropped, sampled, redacted, fail_open, error}`; `mode` distinguishes dry-run from applied |
| `enforcement_eval_duration_seconds` | histogram | `signal_type` | hot-path evaluation latency (the WS0 budget guard's data source) |
| `enforcement_healthy` | gauge | — | `1` healthy, `0` degraded (no policy/extractor loaded — governance blind, delivery unaffected) |

Enforcement drops are a distinct category from `signals_dropped_total`, which
stays reserved for **delivery** failures (forward retries exhausted). A policy
drop is never conflated with a backend outage.

## Fail-open (three layers)

Guaranteed by the engine so no single bug drops telemetry:

1. **panic** — a policy panic is recovered, counted `action="error"`, and the
   signal is forwarded unconditionally (even under fail-closed).
2. **deadline** — evaluation runs under `timeout` (default 10ms), checked at
   policy boundaries; on timeout the default (fail-open) forwards and counts
   `action="fail_open"`.
3. **degraded / oversized** — a missing policy set, or a payload over
   `max-body-bytes`, forwards unchanged (`enforcement_healthy=0` for the former).

`fail-open: false` (fail-closed) is an explicit, documented-as-dangerous opt-in
for high-assurance deployments that would rather drop than leak; it does **not**
apply to the panic layer.

## Extension point (WS4b)

The engine hosts multiple policies through one interface:

```go
type Policy interface {
    Name() string
    Evaluate(sig SignalType, attrs []Attribute, data []byte) Decision
}

type Decision struct {
    Verdict Verdict // Pass | Drop | Sample | Redact | FailOpen | Error
    Payload []byte  // re-marshaled bytes to forward on Redact; nil = forward original
    Policy  string
    Reason  string
}
```

The [sensitive-data policy (WS4b, ISI-8513)](enforcement-stage.md) registers a
`SensitivePolicy` that returns `VerdictRedact` with a re-marshaled `Payload`
(PII/secret masked) or `VerdictDrop`. It owns its own pdata walk + re-marshal —
`data` is passed through for exactly this — so the engine stays free of
pdata-type coupling. No receiver changes are needed to add it.
