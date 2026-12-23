# Pipeline Suggestions API

Heuristic pipeline recommendations derived from the telemetry the proxy has
actually observed — the live attribute dictionary, the cardinality profile, and
the embedded semantic-convention registry — using deterministic rules.

This is the WS3 suggestion engine. It ships before any ML and covers the
high-value cases:

- **high-cardinality → drop / aggregate** — attributes that threaten the
  cardinality budget,
- **PII-shaped → redact** — attributes that look like personal or secret data,
  detected by name shape and by sampled values,
- **experimental / not-in-registry / deprecated / type-mismatch → flag / rename**
  — attributes whose standing against the official conventions needs attention.

The engine is **read-only**. It never mutates the dictionary or the telemetry
stream — it only emits suggestion *cards* for a human (or the WS2 GUI) to act
on. Enforcement of a suggestion is a separate, opt-in stage.

## List suggestions

```
GET /api/v1/suggestions
```

### Query Parameters

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `action` | string | all | Filter to one recommended action: `drop`, `aggregate`, `redact`, `flag`, `rename`. |
| `rule` | string | all | Filter to one rule id: `high-cardinality`, `pii-shaped`, `deprecated`, `type-mismatch`, `not-in-registry`. |
| `limit` | int | `200` | Max cards returned (max: 1000). Cards are already ordered most-severe first. |

The `summary` tally always reflects the **full, unfiltered** set, so the GUI
header stays stable as filters change. `returned` is the count after filtering
and the limit.

### Response

```json
{
  "generated_at": "2026-12-23T18:04:00Z",
  "total": 3,
  "returned": 3,
  "limit": 200,
  "summary": { "drop": 1, "redact": 1, "flag": 1 },
  "suggestions": [
    {
      "attribute": "user.email",
      "signal_types": ["log"],
      "action": "redact",
      "severity": "high",
      "rule": "pii-shaped",
      "title": "Possible email data: user.email",
      "rationale": "\"user.email\" looks like email (a email field by name); redact its value before it leaves the pipeline.",
      "cardinality": 9000,
      "evidence": { "category": "email", "matched": "name" }
    },
    {
      "attribute": "http.target",
      "signal_types": ["trace"],
      "action": "drop",
      "severity": "high",
      "rule": "high-cardinality",
      "title": "High cardinality: http.target",
      "rationale": "\"http.target\" has ~5000 distinct values (500% of the 1000 cap); drop the attribute to protect the cardinality budget.",
      "cardinality": 5000,
      "evidence": { "cardinality": "5000", "cap": "1000", "utilization_pct": "500.0", "threshold": "1000" }
    },
    {
      "attribute": "my.custom.attr",
      "signal_types": ["metric"],
      "action": "flag",
      "severity": "low",
      "rule": "not-in-registry",
      "title": "Not in registry: my.custom.attr",
      "rationale": "\"my.custom.attr\" is not part of the official semantic conventions; review whether it is experimental, should be namespaced, or standardized.",
      "cardinality": 12,
      "classification": "not-in-registry"
    }
  ]
}
```

A single attribute can produce more than one card (a high-cardinality PII field
is both), so the GUI can group by attribute and show every concern.

### Suggestion fields

| Field | Description |
|-------|-------------|
| `attribute` | The observed attribute name. |
| `signal_types` | Signals the attribute was seen on (`metric`, `trace`, `log`). |
| `action` | Recommended pipeline operation. |
| `severity` | `high`, `medium`, or `low`. Cards are sorted by descending severity, then descending cardinality. |
| `rule` | The rule that fired (stable id). |
| `title` / `rationale` | Human-readable card copy. |
| `cardinality` | Distinct-value count (live tracker, falling back to the last value recorded on the dictionary entry). |
| `classification` | Registry standing, when the card came from a classification rule. |
| `registry_key` | Matched registry item key, when applicable. |
| `evidence` | The concrete signals that fired the rule, so the card is explainable (e.g. utilization percentage, matched PII pattern, rename target). |

## Rules

| Rule | Trigger | Action | Severity |
|------|---------|--------|----------|
| `high-cardinality` | Distinct values ≥ `suggest-high-card-threshold`, **or** ≥ `suggest-high-card-util` × per-attribute cap | `aggregate` for metrics, `drop` otherwise | `high` at/over cap or ≥ 10× threshold, else `medium` |
| `pii-shaped` | Name matches a PII token, or a sampled value matches an email / JWT / Luhn-valid card / IPv4 pattern | `redact` | `high` (personal/secret), `medium` for network identifiers |
| `deprecated` | Registry marks the attribute deprecated | `rename` when the registry has a replacement, else `flag` | `medium` |
| `type-mismatch` | Observed wire type contradicts the registry's declared type | `flag` | `medium` |
| `not-in-registry` | Attribute is absent from the official registry | `flag` | `low` |

## Configuration

| Flag | Env | Default | Description |
|------|-----|---------|-------------|
| `--suggest-high-card-threshold` | — | `1000` | Absolute distinct-value count that marks an attribute high-cardinality. |
| `--suggest-high-card-util` | — | `0.8` | Fraction (0..1) of the per-attribute cap that marks an attribute high-cardinality. |

The per-attribute cap used for utilization is the dictionary's
`--per-attr-cap`.
