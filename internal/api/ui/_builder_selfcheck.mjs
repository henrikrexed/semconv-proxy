// Runnable self-check for the ISI-8554 validate-panel parsing helpers.
// No framework: `node _builder_selfcheck.mjs` exits non-zero if any assert fails.
// The `_` prefix keeps this out of the `//go:embed ui/*` binary bundle.
// These helpers derive finding context (severity bucket, attribute, category,
// quick-fix) from weaver's { severity, message } — the only fields the API carries.
import assert from "node:assert/strict";
import { bucketOf, attrOf, categoryOf, quickFixOf, stepCategory, cardMeter, humanizeCount } from "./builder.js";

// bucketOf: weaver severities collapse into the three accordion groups.
assert.equal(bucketOf("error"), "error");
assert.equal(bucketOf("ERROR"), "error");
assert.equal(bucketOf("warning"), "warning");
assert.equal(bucketOf("warn"), "warning");
assert.equal(bucketOf("hint"), "info");
assert.equal(bucketOf(""), "info");
assert.equal(bucketOf(undefined), "info");

// attrOf: pull the quoted attribute name from a policy message; "" when absent.
assert.equal(attrOf("attribute 'http.request.method' is missing a stability level"), "http.request.method");
assert.equal(attrOf("deprecated attribute 'db.name' has no replacement (renamed_to)"), "db.name");
assert.equal(attrOf("registry resolution failed: duplicate group"), "");

// categoryOf: derive a policy-category label from the message text.
assert.equal(categoryOf("attribute 'x' is missing a stability level"), "stability");
assert.equal(categoryOf("attribute 'x' is missing a requirement_level"), "requirement_level");
assert.equal(categoryOf("attribute 'x' must use the required prefix myorg"), "namespace");
assert.equal(categoryOf("deprecated attribute 'x' has no replacement"), "deprecation");
assert.equal(categoryOf("attribute 'x' must have type string"), "type");
assert.equal(categoryOf("some unrelated resolution error"), "");

// quickFixOf: only stability / requirement_level findings are auto-fixable.
assert.equal(quickFixOf("missing a stability level").field, "stability");
assert.equal(quickFixOf("missing a stability level").value, "development");
assert.equal(quickFixOf("missing a requirement_level").field, "requirement_level");
assert.equal(quickFixOf("missing a requirement_level").value, "recommended");
assert.equal(quickFixOf("must have type string"), null);

// Precedence: a stability message is classified as stability, not type, even
// though "stability" findings never mention "type" — guards the ordering.
assert.equal(categoryOf("missing a stability level"), "stability");

// ---- ISI-8555 pipeline-tab helpers ----

// stepCategory: rule wins over action; redact without a rule still reads as PII;
// unknown/flag falls back to Review.
assert.equal(stepCategory({ rule: "high-cardinality", action: "drop" }), "Cardinality");
assert.equal(stepCategory({ rule: "pii-shaped", action: "redact" }), "PII");
assert.equal(stepCategory({ rule: "", action: "redact" }), "PII");
assert.equal(stepCategory({ rule: "deprecated", action: "rename" }), "Deprecated");
assert.equal(stepCategory({ rule: "type-mismatch", action: "flag" }), "Type");
assert.equal(stepCategory({ rule: "not-in-registry", action: "flag" }), "Review");
assert.equal(stepCategory({ rule: "", action: "flag" }), "Review");

// humanizeCount: thousands/millions shortening, trailing ".0" trimmed.
assert.equal(humanizeCount(42), "42");
assert.equal(humanizeCount(57000), "57k");
assert.equal(humanizeCount(1500), "1.5k");
assert.equal(humanizeCount(2_000_000), "2M");

// cardMeter: fraction vs cap, three threshold bands, cap→threshold fallback,
// null when there is no cardinality signal.
assert.equal(cardMeter({ cardinality: 0, evidence: {} }), null);
const mLow = cardMeter({ cardinality: 100, evidence: { cap: "1000" } });
assert.equal(mLow.level, "low");   // 10%
assert.equal(mLow.basis, "cap");
assert.equal(cardMeter({ cardinality: 600, evidence: { cap: "1000" } }).level, "mid");  // 60%
assert.equal(cardMeter({ cardinality: 900, evidence: { cap: "1000" } }).level, "high"); // 90%
// No cap → fall back to the absolute threshold, and the fill fraction clamps at 1.
const mFallback = cardMeter({ cardinality: 5000, evidence: { threshold: "1000" } });
assert.equal(mFallback.basis, "threshold");
assert.equal(mFallback.frac, 1);
assert.equal(mFallback.level, "high");

console.log("builder.selfcheck: all assertions passed");
