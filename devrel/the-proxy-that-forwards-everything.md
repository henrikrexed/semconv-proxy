# The proxy that forwards everything — until you tell it not to

*A walkthrough of what the SemConv Proxy phase actually proves, end to end.*

Most pieces of infrastructure you drop into a telemetry pipeline earn your trust
slowly. You deploy them in observe mode, watch them for a quarter, and only then
let them touch production traffic. The SemConv Proxy inverts that bargain. Out of
the box it does almost nothing — and that "nothing" is the most important feature
it ships.

Let me explain by walking the whole thing end to end, the way our acceptance
suite does. Because here's the fun part: every claim in this post is backed by a
single Go test you can run in a few seconds, with no containers and no network.
The story and the code can't drift apart.

## The setup

The proxy lives in one place: between your OpenTelemetry Collector and your
backend.

```
App → OTel Collector → SemConv Proxy → Backend
```

Every span, metric, and log your fleet emits passes through it. That position is
enormously powerful and enormously dangerous — a proxy on the hot path of all
your telemetry is one bug away from a very bad day. So the design starts from a
principle that never bends: **the transparent, zero-loss default is sacred.**
Everything the proxy *does* is something you opt into. Let's see it.

## Act 1: It shows you what you're actually emitting

Semantic conventions live in your code — attribute names, types, the agreement
that `http.request.method` means what everyone thinks it means. What actually
reaches your backend is a different question, and most teams can't answer it.

The proxy answers it by watching. Every signal that enters the receiver is
enqueued to an observe-only analysis path — a ring buffer feeding a worker pool
feeding a 64-shard concurrent dictionary — and the web UI renders that dictionary
live. Send a span carrying `http.request.method`, and within a few hundred
milliseconds the attribute shows up in the dictionary the GUI reads:

```bash
curl http://localhost:8080/api/v1/dictionary \
  | jq '.[] | select(.name=="http.request.method")'
```

No sampling config, no manual registration. The catalogue of what you emit builds
itself from the wire. And it always reflects the *original* payload — what your
services actually sent — not a post-processed view.

## Act 2: It helps you author a fix

Discovery is only useful if you can act on it. Say your fleet is split between
the old `http.request.method` and some service still emitting a legacy name. From
the Weaver Asset Builder you describe the fix as a pipeline step — "rename it on
traces" — and the proxy renders a ready-to-run Collector transform:

```bash
curl -X POST http://localhost:8080/api/v1/builder/pipeline \
  -H 'Content-Type: application/json' \
  -d '{"steps":[{"attribute":"http.request.method","action":"rename","rename_to":"http.method","signal_types":["trace"]}]}'
```

Back comes a config with a `transform/semconv` processor wired to do exactly
that. You can validate it in-proxy against the OpenTelemetry Weaver tool — and
here the proxy is scrupulously honest. If the Weaver binary isn't available in
your environment, the validate endpoint doesn't fake a green check; it returns a
documented `503 WEAVER_UNAVAILABLE`. The acceptance test asserts whichever
contract applies to the box it runs on, so our CI — which has no Weaver binary —
still verifies the degraded path is correct. Weaver is a build-time authoring
tool by design and never runs on the per-signal hot path.

## Act 3: It can stop the bleeding — before the backend

Now the proxy stops being read-only. Observability bills die by cardinality: one
rogue attribute — a full URL path, a user ID, a request ID — multiplied across
millions of time series. The proxy already *tracks* cardinality. Flip on
enforcement, set a budget, and it will **drop a signal carrying an over-budget
attribute before it ever reaches your backend.**

In the acceptance scenario, `http.target` is pushed past its budget. A trace
carrying it is dropped — zero reach the backend — while a benign metric alongside
it sails through untouched. And the drop isn't silent: it's a Prometheus series
you can alert on.

```promql
sum(rate(semconv_proxy_enforcement_actions_total{action="dropped",policy="cardinality"}[5m]))
```

One subtlety matters a lot here. The client that sent the dropped signal still
gets a `200 OK`. A governance drop is an *intentional* decision the proxy absorbs
— it is never conflated with a delivery failure. Those live in a different metric
entirely.

## Act 4: It can scrub what shouldn't leave the building

The same enforcement stage governs content, not just cardinality. A log line
reading `user login from alice@secret.example.com succeeded`, with the email also
sitting in an `enduser.email` attribute, is a compliance incident waiting in your
log store. Turn on the sensitive-data policy and the proxy forwards the log with
the PII stripped — from both the body and the attributes. You keep the log; the
backend never sees the email. And again, there's a counter:

```promql
sum(rate(semconv_proxy_sensitive_detections_total{action="redact"}[5m]))
```

Drop removes the whole signal; redact forwards a rewritten one. Two tools, same
stage, both provable.

## Act 5: The whole point — by default, none of this happens

Here's the act that matters most. Everything in Acts 3 and 4 is **off** unless
you turn it on. With no enforcement engine installed — the shipping default — a
PII log, a high-cardinality trace, and a high-cardinality metric are all forwarded
**unmodified**. The PII is still there. Nothing is dropped. Transparent means
*unmodified*, not *redacted*.

This isn't a config you remember to set. It's the state you inherit. Fail-open is
enforced at three independent layers: the engine recovers from any panic, an
evaluation deadline bounds the hot path, and if a policy set fails to load the
engine enters a degraded-but-serving state — governance goes blind, delivery does
not. No single enforcement bug can take down your pipeline. That is the whole
bargain: the proxy will govern your telemetry aggressively, but only ever on
purpose.

## "But what does it cost me on the hot path?"

A governance layer on the path of every signal is only acceptable if it's
effectively free. The design target was hard: added p99 latency on the pass path
must stay under 1 ms, with a 10 ms timeout as a fail-open backstop.

The measured reality, from a load test driving the real engine with both policies
across 8 goroutines and 16,000 evaluations:

```
p50 = 1.83µs   p99 = 11.26µs   throughput ≈ 1,024,960 eval/s
```

That's a p99 of about **11 microseconds** — roughly **90× under** the 1 ms
budget, at over a million evaluations a second. The trick is unmarshal-once: the
dominant new cost is a protobuf decode the analysis path was already paying, and
enforcement reuses it. A signal that passes reuses its original bytes verbatim;
the re-marshal cost only shows up when a policy actually rewrites a payload.

## Run the whole story in one command

None of the above is a slide. The entire phase stands up as a single hermetic Go
test — the real receiver, the real enforcement engine, the real policies, a
capturing backend standing in for yours — with nothing to install:

```bash
go test ./tests/integration/ -run TestAcceptance -v
```

Six checks, each mapped to one of the proofs above, green in CI, with the
hot-path latency assertion wired in as a regression guard. The proxy that
forwards everything by default — and governs exactly what you ask it to, provably,
at microsecond cost — is right there to run.

---

*The SemConv Proxy is an open-source transparent OTLP proxy that discovers,
governs, and exports OpenTelemetry semantic conventions in real time. Docs:
<https://henrikrexed.github.io/semconv-proxy/>.*
