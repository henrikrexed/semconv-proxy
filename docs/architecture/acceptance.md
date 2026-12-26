# Acceptance / End-to-end

> **Status:** Delivered — WS5 ([ISI-8518](/ISI/issues/ISI-8518) suite,
> [ISI-8575](/ISI/issues/ISI-8575) docs). Parent: ISI-8504.
> The authoritative, reproducible proof behind this page is
> `tests/integration/acceptance_test.go` — every claim below maps 1:1 to a test.

This page walks the whole SemConv Proxy phase end-to-end: the proxy sits between
a Collector and a backend, and in one story it discovers conventions live,
configures a Weaver pipeline, governs cardinality and PII before the backend, and
— by default — forwards everything untouched. Five acceptance criteria capture
that story, and each is pinned by a hermetic, CI-runnable Go test so the
narrative can never drift from the code.

```mermaid
flowchart LR
    App["Your App"] --> Coll["OTel Collector"]
    Coll --> Proxy["SemConv Proxy"]
    Proxy -->|"forward (default: unmodified)"| Backend["Backend"]
    Proxy --> GUI["Live dictionary<br/>+ Weaver Builder<br/>(GUI / REST)"]
    Proxy --> Prom["Prometheus<br/>enforcement + detection<br/>metrics"]
```

## The phase in five proofs

| # | What it proves | Acceptance test |
|---|----------------|-----------------|
| **AC1** | The live convention dictionary the GUI renders is populated from real traffic. | `TestAcceptance_AC1_LiveDictionary` |
| **AC2** | A Weaver pipeline is configured in the builder and validated in-proxy. | `TestAcceptance_AC2_PipelineConfigureAndValidate` |
| **AC3** | A high-cardinality attribute is blocked before the backend, with a metric to alert on. | `TestAcceptance_AC3_HighCardinalityBlocked` |
| **AC4** | A PII-bearing log is redacted before the backend. | `TestAcceptance_AC4_PIIRedacted` |
| **AC5** | The transparent default forwards every signal unmodified — fail-open by construction. | `TestAcceptance_AC5_TransparentDefault` |
| **Budget** | Enforcement stays within its hot-path latency budget. | `TestAcceptance_EnforcementBudget` + `BenchmarkEnforcePass` |

The suite wires the **real** stack — OTLP receiver → opt-in enforcement engine →
forwarder → a capturing backend — with the **real** cardinality and
sensitive-data policies and the **real** analysis extractor (the same adapter
`cmd/semconv-proxy/main.go` uses in production). No policies are mocked.

---

## AC1 — The GUI dictionary is live

The proxy's value starts with *seeing* what you emit. Every signal that enters
the receiver is enqueued to the observe-only analysis path (ring buffer → worker
pool → 64-shard dictionary), so the attribute dictionary the web UI renders is
not a static list — it is populated from traffic as it flows.

**The proof:** a trace carrying `http.request.method` is sent to the OTLP
endpoint; within a few hundred milliseconds that attribute surfaces in
`GET /api/v1/dictionary`, which is exactly what the **My Telemetry** tab of the
Web UI reads.

```bash
# send a span carrying an attribute, then read it back from the live dictionary
curl http://localhost:8080/api/v1/dictionary | jq '.[] | select(.name=="http.request.method")'
```

Analysis always observes the **original** payload — before any enforcement — so
the dictionary reflects what the customer actually sent, not what the proxy let
through.

## AC2 — A Weaver pipeline, configured and validated in-proxy

Discovery feeds authoring. From the Weaver Asset Builder you describe a pipeline
— for example, "rename `http.request.method` to `http.method` on traces" — and
the proxy renders a ready-to-run Collector transform configuration.

**The proof:** `POST /api/v1/builder/pipeline` with that step returns a config
containing a `transform/semconv` processor and the configured rename target. The
same spec renders deterministically off the hot path through
`export.EmitCollectorPipeline`, so the GUI and the library agree.

```bash
curl -X POST http://localhost:8080/api/v1/builder/pipeline \
  -H 'Content-Type: application/json' \
  -d '{"steps":[{"attribute":"http.request.method","action":"rename","rename_to":"http.method","signal_types":["trace"]}]}'
```

Validation is the honest part. In-proxy validation (`POST /api/v1/builder/validate`)
runs the OTel Weaver binary against your telemetry when that binary is available.
When it is **not** present, the endpoint returns the documented degraded contract
— `503 WEAVER_UNAVAILABLE` — rather than pretending to validate. The acceptance
test asserts whichever contract applies to the environment it runs in, so CI
without Weaver still verifies the degraded path. (Weaver is a build/CI-time
asset-authoring tool by design; it never runs on the per-signal hot path. See the
[Enforcement Stage design](enforcement-stage.md), §5.)

## AC3 — High cardinality, blocked before the backend

This is where the proxy stops being read-only. Cardinality tracking is
observe-only by default; the enforcement stage lets you *act* on it. With a
budget configured for an attribute, a signal carrying a value that has blown past
that budget is dropped **before it reaches the backend** — and the drop is
counted, so you can alert on it.

**The proof:** with enforcement enabled and `http.target` pushed past its budget,
a trace carrying `http.target` is dropped (0 reach the backend) while a benign
metric with no rogue attribute is forwarded (1 reaches the backend). The drop is
recorded in `semconv_proxy_enforcement_actions_total{action="dropped",policy="cardinality"}`.

```promql
# a drop you can alert on
sum(rate(semconv_proxy_enforcement_actions_total{action="dropped",policy="cardinality"}[5m]))
```

Crucially, the OTLP client still receives `200 OK` on a governance drop — the
proxy intentionally absorbs the signal rather than signalling an error upstream.
A governance drop is a distinct, intentional category; it is never conflated with
a delivery failure (`signals_dropped_total`, reserved for backend outages). See
[Cardinality Enforcement (WS4a)](cardinality-enforcement.md).

## AC4 — PII, redacted before the backend

The sensitive-data policy (WS4b) applies the same enforcement stage to content.
A log carrying an email address is forwarded with the PII **removed** — from both
the log body and its attributes — so the backend never sees it. Unlike a drop,
redaction forwards a rewritten payload: you keep the log, minus the sensitive
field.

**The proof:** a log reading `user login from alice@secret.example.com succeeded`
with an `enduser.email` attribute is sent through the proxy. Exactly one log
reaches the backend, and the email appears in neither its body nor its
attributes. The detection is recorded in `semconv_proxy_sensitive_detections_total`.

```promql
sum(rate(semconv_proxy_sensitive_detections_total{action="redact"}[5m]))
```

## AC5 — Transparent by default (fail-open)

The most important proof is the one about what the proxy does *not* do. With no
enforcement engine installed — the shipping default — every signal is forwarded
**unmodified**. This is not a configuration you reach for; it is the state you
inherit.

**The proof:** with enforcement off, a PII log, a high-cardinality trace, and a
high-cardinality metric are all forwarded untouched. Nothing is dropped, and the
PII is still present in the forwarded log — transparent means *unmodified*, not
*redacted*. Enforcement is something you turn on, never something you inherit; the
transparent zero-loss default is byte-for-byte identical to behaviour before the
governance work landed.

This fail-open posture is enforced at three layers (engine-internal `recover`, an
evaluation deadline, and a degraded-but-serving state when a policy fails to
load) so that no single enforcement bug can take down a customer's telemetry
pipeline. The design rationale is in the [Enforcement Stage design](enforcement-stage.md), §3.

---

## Hot-path budget

Enforcement earns its place on the forwarding path only if it is effectively
free. The WS0 design set a hard acceptance gate: added p99 latency on the
pass/allowlist-matcher path must stay **≤ 1 ms** over the transparent baseline,
with a 10 ms evaluation timeout as a fail-open backstop.

`TestAcceptance_EnforcementBudget` drives the real engine with both policies
across 8 goroutines × 2000 evaluations and measures the pass-path latency:

```
enforcement pass-path budget: n=16000  p50=1.83µs  p99=11.26µs  throughput≈1,024,960 eval/s
WS0 design target: pass p99 ≤ 1 ms      (measured p99 ≈ 11µs — ~90× under budget)
CI assertion ceiling: 3 ms              (runner-headroom guard against gross regression)
```

The unmarshal-once design is why: the dominant new cost is a proto decode the
analysis path was going to pay anyway, and enforcement reuses it. The re-marshal
cost is incurred only when a Redact/Sample decision actually mutates the payload —
a Pass reuses the original bytes verbatim.

## Run it yourself

The whole phase stands up as a single hermetic Go test — no containers, no
network, no external backend:

```bash
go test ./tests/integration/ -run TestAcceptance        # the 5 criteria + the budget gate
go test ./tests/integration/ -run TestAcceptance -v      # with per-criterion logs
go test ./tests/integration/ -bench BenchmarkEnforcePass -run '^$'   # precise pass-path cost
```

The suite runs green in CI, and the pass-path latency assertion runs there as a
regression guard — the same observe-only → CI-gate pattern the cardinality budget
already uses.
