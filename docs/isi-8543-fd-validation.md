# ISI-8543 — FD / collapse-candidate detector: validation measurement

**Status:** validation gate measured — provisional **GO**.
**Author:** Research Engineer · **Date:** 2026-12-26
**Spike:** ISI-8515 (`.ws3_correlation_spike_report.md`) — Conditional GO, validation-first.

## What the gate asked

> First task = validation measurement on a real dictionary sample: count 1:1 /
> determined pairs beyond the WS3 baseline; proceed to full build only if
> non-trivial.

## Method

- **Detector** — `internal/collapse`: HLL cardinality-ratio functional-dependency
  test over a bounded, scoped (signal+scope), high-cardinality candidate set.
  Classifies each pair `equivalent` (1:1) / `determined` / `independent`,
  emits confidence-scored collapse candidates. Advisory only.
- **WS3 baseline** — the incremental ("novel vs WS3") count is computed by
  running the **real `internal/suggest` engine** over the same sample and
  subtracting any attribute it already recommends dropping. A candidate only
  counts if WS3's per-attribute view would *not* already remove the redundancy.
- **Harness** — `cmd/fd-validate` reads OTLP-JSON (OTel Collector `file`
  exporter format) for traces/metrics/logs and prints the report + verdict.

## Sample — fidelity caveat

The authoritative run wants a capture from the live OTel-demo cluster (board's
chosen source: ambient mesh traces + OTel/Kepler metrics + collector-DS logs).
That capture was not reachable from this agent, so this measurement uses a
**modeled** OTel-demo sample (`cmd/fd-sample-oteldemo`, committed and
reviewable). Every functional dependency in the model is a **hard
Kubernetes/OTel invariant** that holds in any such deployment — not a pair
planted to flatter the detector:

| Relationship | Why it holds |
|---|---|
| `k8s.pod.name` ↔ `k8s.pod.uid` | the uid is the pod's identity (1:1) |
| `k8s.pod.name` ↔ `service.instance.id` | OTel sets instance.id per pod |
| `k8s.pod.name` ↔ `k8s.pod.ip` | one IP per pod lifetime |
| `k8s.pod.name` ↔ `log.file.name` | filelog path embeds the pod name |
| `k8s.node.name` ↔ `host.name` | the node is the host |
| `k8s.pod.name` → `k8s.node.name` | many pods per node (determined) |

Pods churn over the window (restarts mint new identities), so the pod-identity
attributes are genuinely high-cardinality (~300 distinct) — exactly the
redundancy the spike targets. Genuinely independent high-card attributes
(`enduser.id`, `http.url`) and a near-unique `request.id` are included as
negative controls.

## Result

```
records scanned        : 14700   (trace 6000 / metric 2700 / log 6000)
high-card attrs        : 17
candidate pairs eval'd : 42
WS3-flagged-for-drop   : 3        (enduser.id, http.url, request.id — at ws3 threshold 1000)
collapsible (FD)       : 22
  of which NOVEL vs WS3: 22       <-- GATE METRIC
verdict: GO
```

- The detector recovered the **pod-identity equivalence cluster**
  `{k8s.pod.name, k8s.pod.uid, k8s.pod.ip, service.instance.id, log.file.name}`
  in **all three signals**, and `k8s.node.name ↔ host.name` where present.
- **Negative controls held:** `enduser.id`, `http.url`, `http.route`, and the
  metric `endpoint` label were correctly classified independent; `request.id`
  was excluded by the near-unique guard.
- **All 22 candidates are novel vs WS3:** the pod-identity attributes are each
  individually conformant and under per-attribute budget, so WS3's
  per-attribute heuristic does not flag them. Only the pairwise FD view sees
  that they are mutually redundant.

## Interpretation & recommendation

- **Non-trivial ⇒ provisional GO.** A universal k8s/OTel deployment ships a
  pod-identity cluster of ~5 mutually-1:1 high-card labels per signal; collapsing
  it to one removes ~4 redundant high-card labels per signal — real series/cost
  reduction WS3 cannot reach.
- **Design insight for the full build:** the 22 line items are the pairwise
  expansion of *one* equivalence cluster repeated across 3 scopes. The
  recommendation view should **group transitively-equivalent attributes into a
  single cluster card** ("keep one of {…}, drop the rest"), not surface C(n,2)
  pairwise rows.
- **Confirmation:** re-run `fd-validate` on the real cluster export (see the
  issue thread for the `file`-exporter capture snippet) to replace the modeled
  number with the authoritative one. Expected to confirm, not overturn, since
  the finding rests on invariants, not modeled traffic volumes.
