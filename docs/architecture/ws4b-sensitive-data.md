# WS4b — Sensitive-data protection (PII/secret/token)

> **Issue:** [ISI-8513](/ISI/issues/ISI-8513) · **Parent:** [ISI-8504](/ISI/issues/ISI-8504)
> **Builds on:** WS0 enforcement-stage design ([ISI-8510](/ISI/issues/ISI-8510)) and
> the WS4a enforcement Engine/Policy skeleton ([ISI-8512](/ISI/issues/ISI-8512), merged).
> **Status:** complete — detection core + `SensitivePolicy` wired into the shared Engine.

## 1. What this delivers

Detect and **redact or block** PII, secrets, and tokens transiting in logs, as an
opt-in Policy plugged into the WS4a enforcement Engine.

- `internal/enforcement/rules.go` — configurable rule set (`RuleSpec` → compiled
  `Rule`): regex + optional named classifier (Luhn for card numbers), a stable
  `Sensitivity` class (`pii`/`secret`/`token`), and a per-rule `RuleAction`
  (`report`/`redact`/`block`). Built-in starter set: email, Luhn-gated credit
  card, US SSN, AWS access key, PEM private key, JWT, bearer token — **all default
  to `report`** so enabling the policy never drops or mutates until an operator
  opts a rule up. `BuildRules(actions, disabled)` applies per-rule overrides from
  config; a bad regex or unknown rule id is a startup error, never a hot-path
  surprise.
- `internal/enforcement/detector.go` — stateless `Detector.Evaluate(value)` →
  strongest action (block > redact > report), sensitivities, rule ids, and the
  fully-masked value (overlapping spans merged).
- `internal/enforcement/sensitive_policy.go` — `SensitivePolicy` implementing the
  WS4a `Policy` interface. For log signals it walks the decoded pdata (record
  bodies — including free-text string bodies the attribute extractor does not
  surface — plus record, scope, and resource attributes, recursing through
  map/slice values) and:
  - **report** → counts the detection, forwards unchanged (`VerdictPass`);
  - **redact** → masks the matched value in place, returns `VerdictRedact` with the
    re-marshaled `Decision.Payload`;
  - **block** → drops the carrying log record; returns `VerdictRedact` with the
    surviving records (or `VerdictDrop` if none remain). Resource/scope-level
    matches are masked rather than dropped (dropping a whole resource's logs is too
    coarse).
- Config: `enforcement.sensitive-data.{enabled, actions, disabled}` (see §3).
- Metrics: `semconv_proxy_sensitive_detections_total{sensitivity, action}` plus the
  WS4a `enforcement_actions_total{…, policy="sensitive-data"}` verdict counter.
- Tests: `detector_test.go` (detection, Luhn gating, redaction/span-merge, action
  precedence, compile errors) and `sensitive_policy_test.go` (pdata redact of
  bodies/attributes, record-level block, full-signal drop, report/clean/non-log
  pass, fail-open on undecodable payload, config override validation).

## 2. How it plugs into the WS4a Engine

WS4a owns the Engine, the `Policy` interface, and the fail-open contract (panic
recover → deadline → degraded, all forwarding the original). `SensitivePolicy` is
registered in `cmd/semconv-proxy/main.go` after the cardinality policy:

```
policies := []enforcement.Policy{cardPolicy}
if cfg.Enforcement.SensitiveData.Enabled {
    rules, _ := enforcement.BuildRules(cfg...Actions, cfg...Disabled)
    policies = append(policies, enforcement.NewSensitivePolicy(rules, m))
}
```

The Engine evaluates policies in order and returns the first non-Pass decision, so
cardinality drop/sample short-circuits a rogue signal; otherwise the sensitive-data
policy redacts/drops matches in whatever cardinality lets through. (One Decision per
signal means the two policies don't compose on the same signal — acceptable for v1;
a composing pipeline is a possible follow-up.)

The redaction seam matches WS0 §2: `Decision{Verdict, Payload []byte, …}`. The WS4a
`Policy.Evaluate(sig, attrs, data []byte)` passes the original proto `data` through,
and a redacting policy **owns its own pdata walk + re-marshal**, returning the result
in `Payload` — keeping the Engine free of pdata-type coupling. The Engine forwards
`Payload` only on `VerdictRedact` in `enforce` mode; `observe` mode counts the
would-be verdict and forwards the original.

## 3. Configuration

```yaml
enforcement:
  enabled: true
  mode: observe            # observe (dry-run, count only) | enforce
  sensitive-data:
    enabled: true
    actions:               # promote built-in rules from their report default
      pii.email: redact
      secret.aws_access_key: block
    disabled:              # turn built-in rules off
      - token.bearer
```

`SEMCONV_PROXY_ENFORCEMENT_SENSITIVE_DATA_ENABLED` toggles the policy via env;
`actions`/`disabled` are config-file only. Recommended rollout: `enabled` with
`mode: observe` to measure `sensitive_detections_total` against real traffic, then
promote individual rules to `redact`/`block` and flip `mode: enforce`.

## 4. Notes

- **Scope:** logs (where sensitive data overwhelmingly transits, incl. free-text
  bodies). Trace/metric attribute redaction is a documented follow-up; non-log
  signals Pass.
- **`Classification`:** the dictionary's `Classification` field is owned by the
  drift engine ([ISI-8511](/ISI/issues/ISI-8511)) for semconv standing
  (matched/deprecated/…). Sensitive-data classification is an orthogonal axis and
  is surfaced via the `sensitive_detections_total{sensitivity,…}` metric rather
  than overloading that field; a dedicated dictionary `Sensitivity` field is a
  possible follow-up if governance wants per-attribute persistence.
