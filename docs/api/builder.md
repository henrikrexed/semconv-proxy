# Builder & Compare API

These endpoints back the [Weaver Asset Builder](../operations/weaver-builder.md)
and the **Compare** scope of the [web UI](../operations/web-ui.md). All are
served on the API port (`:8080`).

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/v1/semconv/compare` | GET | Bucket live telemetry against the official registry |
| `/api/v1/builder/seed` | GET | Seed the Definitions table from live telemetry |
| `/api/v1/builder/policy-templates` | GET | Policy-check catalog |
| `/api/v1/builder/generate` | POST | Emit the Weaver registry file set |
| `/api/v1/builder/export.zip` | POST | Bundle the registry file set as a zip |
| `/api/v1/builder/pipeline` | POST | Emit a Collector pipeline config from suggestion-derived transforms |
| `/api/v1/builder/validate` | POST | Run `weaver registry check` over the generated registry (gated) |
| `/api/v1/builder/assist` | POST | LLM-assisted draft pipeline from a plain-language intent (opt-in) |

## Compare

```
GET /api/v1/semconv/compare
```

Classifies every observed attribute against the embedded official registry into
buckets — `matched`, `type-mismatch`, `deprecated`, `not-in-registry` — with
per-bucket counts and a total. Drives the **Compare** scope in the UI.

Returns `503 REGISTRY_UNAVAILABLE` if the embedded registry failed to load.

## Seed

```
GET /api/v1/builder/seed?q=&limit=
```

Seeds the Builder's Definitions table from the live dictionary,
cross-referenced against the embedded registry.

### Query parameters

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `q` | string | — | Filter discovered attributes by name pattern |
| `limit` | int | `500` (max `2000`) | Maximum rows returned |

### Response

```json
{
  "total": 128,
  "limit": 500,
  "attributes": [
    {
      "id": "http.request.method",
      "namespace": "http",
      "type": "string",
      "observed_type": "string",
      "cross_ref": "matched",
      "signal_types": ["span"],
      "cardinality": 6,
      "registry_key": "http.request.method",
      "registry_type": "string",
      "brief": "HTTP request method.",
      "stability": "stable",
      "requirement_level": "recommended",
      "examples": ["GET", "POST"]
    }
  ],
  "default_dependency": { "name": "otel", "registry": "https://..." },
  "known_signal_types": ["span", "metric", "log"]
}
```

- `type` is pre-filled from the *observed* telemetry type.
- `cross_ref` is one of `matched`, `type-mismatch`, `deprecated`,
  `not-in-registry`.
- For matched attributes, the official `brief` / `stability` /
  `requirement_level` / `examples` are surfaced as suggested enrichment.
- `known_signal_types` sources the Config tab's finding-filter signal-type
  dropdown.

Returns `503 REGISTRY_UNAVAILABLE` or `503 DICTIONARY_UNAVAILABLE` if those
subsystems are not ready.

## Policy templates

```
GET /api/v1/builder/policy-templates
```

Returns the static, proxy-versioned catalog of policy-check templates that
drives the Builder's **Checks** tab. Each template carries its parameter schema
and its Weaver stage (Rego package).

```json
{
  "templates": [
    {
      "id": "naming_prefix_required",
      "title": "Naming prefix required",
      "description": "Every attribute name must start with a required prefix …",
      "stage": "after_resolution",
      "params": [
        { "name": "prefix", "label": "Required prefix", "type": "string", "required": true }
      ]
    }
  ]
}
```

## Generate

```
POST /api/v1/builder/generate
```

Turns posted builder state into a Weaver registry file set (`path -> content`).

### Request body

A `BuilderState` object:

```json
{
  "manifest": {
    "schema_url": "https://acme.com/schemas/0.1.0",
    "description": "Acme custom semantic conventions."
  },
  "groups": [
    {
      "namespace": "acme.payments",
      "attributes": [
        {
          "id": "acme.payments.provider",
          "type": "string",
          "brief": "Payment provider.",
          "stability": "development",
          "requirement_level": "recommended",
          "examples": ["stripe", "adyen"]
        }
      ]
    }
  ],
  "policies": [
    { "template_id": "naming_prefix_required", "params": { "prefix": "acme." } }
  ],
  "config": {
    "registry_path": ".",
    "policy_paths": ["policies"],
    "finding_filters": [
      { "min_level": "violation", "signal_type": "span" }
    ]
  }
}
```

Validation rules (shared with `export.zip`):

- `manifest.schema_url` is **required** and must be a versioned OTel schema URL.
- `manifest.dependencies` allows at most one entry.
- `config.finding_filters[].min_level`, when set, must be one of
  `information` / `improvement` / `violation`.

When the state declares no dependencies, the pinned OTel dependency derived from
the embedded registry is injected as the default.

### Response

```json
{
  "files": {
    "registry_manifest.yaml": "...",
    "groups/acme.payments.yaml": "...",
    "policies/naming_prefix_required.rego": "...",
    ".weaver.toml": "..."
  }
}
```

## Export zip

```
POST /api/v1/builder/export.zip
```

Takes the same `BuilderState` body as `/generate` and returns the generated file
set bundled into a single archive. The response is
`Content-Type: application/zip` with
`Content-Disposition: attachment; filename="registry.zip"`. The archive unpacks
to a directory that passes `weaver registry check -r <dir>`.

> Served over `POST` (not `GET`) because the full builder state cannot be carried
> in a URL.

## Pipeline

```
POST /api/v1/builder/pipeline
```

Turns a set of attribute transforms — typically derived from the
[suggestion engine](suggestions.md) (`drop` / `aggregate` / `redact` / `rename`)
— into an OpenTelemetry **Collector** pipeline config fragment. This is the
"configure a pipeline over captured conventions" surface: no hand-written YAML,
and deliberately **not** a general Collector-config editor.

Request body:

```json
{
  "steps": [
    { "attribute": "enduser.id", "action": "redact", "signal_types": ["trace", "log"] },
    { "attribute": "k8s.pod.uid", "action": "aggregate", "signal_types": ["metric"] },
    { "attribute": "http.status", "action": "rename", "signal_types": ["metric"], "rename_to": "http.response.status_code" }
  ]
}
```

- `action` ∈ `drop | aggregate | redact | rename` (a `flag` step is review-only
  and emits no transform). `aggregate` is always applied to the metric signal
  (it removes a metric dimension so series collapse).
- `signal_types` scopes a step to the signals the attribute was observed on;
  omit it to apply across traces, metrics and logs.
- `rename_to` is required for a `rename`.

The response carries the rendered YAML and a suggested download filename:

```json
{ "config": "# Generated by semconv-proxy …\nprocessors:\n …", "filename": "semconv-pipeline.yaml" }
```

The emitted fragment is a single `transform/semconv` processor (OTTL statements
grouped by OTTL context — `span` / `datapoint` / `log`) plus the
`service.pipelines` entries that reference it. Merge it into your Collector
config; only signals that receive a statement are emitted. A spec with no
transformable steps returns a commented, empty fragment (not an error).

## Validate

```
POST /api/v1/builder/validate
```

The in-proxy validation loop. Takes the same `BuilderState` body as `/generate`,
generates the registry **hermetically** (no remote dependency clone), and runs
`weaver registry check` (with `--policy` when the state declares checks) against
it, returning the diagnostics so you can confirm the assets pass before
committing them.

```json
{
  "ok": true,
  "exit_code": 0,
  "findings": [
    { "severity": "warning", "message": "Missing stability field." }
  ]
}
```

`ok` reflects a zero weaver exit (no errors or policy violations). `findings`
flattens weaver's JSON diagnostics (`severity` lower-cased).

!!! note "Gated feature"
    The loop requires the `weaver` binary. It is resolved from `WEAVER_BIN`, then
    `PATH`, then the bundled `.spike-weaver/bin/weaver`. When no binary is
    available the endpoint returns **503 `WEAVER_UNAVAILABLE`** and the UI
    degrades gracefully — the generate/download paths still produce valid assets
    you can validate with the Weaver CLI in your own pipeline.

## Assist (LLM-assisted draft)

```
POST /api/v1/builder/assist
```

The opt-in **WS2-ML** surface (ISI-8517): describe an intent in plain language and
a bring-your-own LLM proposes a draft Collector pipeline. **The model proposes;
the proxy disposes** — every proposed step is validated against the conventions
this proxy has actually observed before any config is emitted, so a hallucinated
attribute or an unknown action is rejected (with a reason), never silently
applied. It is control-plane only (one user-triggered call, bounded spend) and
never runs on the data-plane hot path.

### Request body

```json
{ "intent": "fold high-cardinality user ids out of metrics and redact PII in logs",
  "signal_types": ["metric", "log"] }
```

`signal_types` is optional and narrows the attribute catalog handed to the model.

### Response

```json
{
  "safe_intent": "fold high-cardinality user ids out of metrics …",
  "redacted_spans": 0,
  "model": "gpt-4o-mini",
  "context_attrs": 42,
  "accepted": [ { "attribute": "user.id", "action": "drop", "signal_types": ["metric"] } ],
  "rejected": [ { "step": { "attribute": "made.up.attr", "action": "drop" },
                 "reason": "unknown attribute (not in observed conventions)" } ],
  "config": "# Generated by semconv-proxy …\nprocessors:\n …"
}
```

`accepted` are the validated steps (identical shape to a [Pipeline](#pipeline)
step); `config` is the rendered Collector fragment for those steps only.
`rejected` surfaces every step the validate loop refused and why.

### Privacy guardrails (mandatory)

- **Off by default.** The feature is wired only when `assist.enabled` is set; until
  then the endpoint returns **503 `ASSIST_UNAVAILABLE`**.
- **Metadata-only prompts.** Only attribute *metadata* — names, types, the signals
  they appear on, and cardinality — is sent. The live dictionary never stores raw
  telemetry values, and none are ever included in a prompt.
- **PII-redacted intent.** The free-text intent is scrubbed through the same WS4b
  sensitive-data ruleset (ISI-8513) before it leaves the process; `redacted_spans`
  and `safe_intent` report what was masked.
- **Bring-your-own endpoint.** Configure any OpenAI-compatible `/chat/completions`
  endpoint (hosted or local); the API key is read from an operator-named env var,
  never stored in config.

### Configuration

| Flag / key | Env | Default | Meaning |
|------------|-----|---------|---------|
| `assist.enabled` | `SEMCONV_PROXY_ASSIST_ENABLED` | `false` | Enable the endpoint |
| `assist.endpoint` | `SEMCONV_PROXY_ASSIST_ENDPOINT` | — | BYO chat/completions URL |
| `assist.model` | `SEMCONV_PROXY_ASSIST_MODEL` | — | Model name |
| `assist.api-key-env` | `SEMCONV_PROXY_ASSIST_API_KEY_ENV` | `SEMCONV_PROXY_ASSIST_API_KEY` | Env var holding the key |
| `assist.timeout` | — | `30s` | Per-call deadline |
| `assist.max-context-attrs` | — | `200` | Cap on attributes (metadata) per prompt |
| `assist.max-steps` | — | `50` | Cap on transforms a draft may contribute |

## Error responses

In addition to the [shared error codes](index.md#error-responses), the Builder
endpoints can return:

| Code | HTTP Status | Meaning |
|------|-------------|---------|
| `REGISTRY_UNAVAILABLE` | 503 | Embedded semconv registry failed to load |
| `DICTIONARY_UNAVAILABLE` | 503 | Dictionary subsystem not ready |
| `GENERATE_ERROR` | 500 | Registry generation failed |
| `BUNDLE_ERROR` | 500 | Zip bundling failed |
| `PIPELINE_ERROR` | 500 | Collector pipeline generation failed |
| `WEAVER_UNAVAILABLE` | 503 | In-proxy validation loop is gated off (no weaver binary) |
| `VALIDATE_ERROR` | 500 | `weaver registry check` run failed to execute |
| `ASSIST_UNAVAILABLE` | 503 | LLM assist is not enabled (opt-in) |
| `ASSIST_UNPARSEABLE` | 502 | Model output was not a valid pipeline draft |
| `ASSIST_ERROR` | 502 | Assist request to the BYO endpoint failed |
