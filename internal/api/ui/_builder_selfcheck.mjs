// Runnable self-check for the ISI-8554 validate-panel parsing helpers.
// No framework: `node _builder_selfcheck.mjs` exits non-zero if any assert fails.
// The `_` prefix keeps this out of the `//go:embed ui/*` binary bundle.
// These helpers derive finding context (severity bucket, attribute, category,
// quick-fix) from weaver's { severity, message } — the only fields the API carries.
import assert from "node:assert/strict";
import { bucketOf, attrOf, categoryOf, quickFixOf, stepCategory, cardMeter, humanizeCount, collapseToCard, canRepick, dropFor, collapsePlan } from "./builder.js";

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

// --- ISI-8572 collapse-recommendation card helpers ---

// collapseToCard: advisory cards start opted-OUT — a collapse is never auto-enforced.
const eqRec = {
  kind: "equivalent-cluster",
  scope: { signal: "trace", scope: "k8s" },
  keep: "k8s.pod.uid",
  drop: ["k8s.pod.ip", "k8s.pod.name"],
  members: ["k8s.pod.ip", "k8s.pod.name", "k8s.pod.uid"],
  confidence: 0.99,
  samples: 4200,
};
const detRec = {
  kind: "determined",
  scope: { signal: "metric", scope: "host" },
  keep: "host.id",
  drop: ["host.name"],
  members: ["host.id", "host.name"],
  confidence: 0.9,
  samples: 900,
};
const eqCard = collapseToCard(eqRec, 0);
const detCard = collapseToCard(detRec, 1);
assert.equal(eqCard.selected, false, "collapse cards must start opted-out (advisory, never auto-enforced)");
assert.equal(eqCard.keep, "k8s.pod.uid");
assert.deepEqual(eqCard.members, eqRec.members);

// canRepick: equivalence clusters let the operator re-pick the kept member; a
// determined card's keep is the key and is fixed.
assert.equal(canRepick(eqCard), true);
assert.equal(canRepick(detCard), false);

// dropFor: everything except the kept member; follows a re-pick.
assert.deepEqual(dropFor(eqCard), ["k8s.pod.ip", "k8s.pod.name"]);
const repicked = { ...eqCard, keep: "k8s.pod.name" };
assert.deepEqual(dropFor(repicked), ["k8s.pod.ip", "k8s.pod.uid"]);

// collapsePlan: only opted-in cards count toward the drop tally.
assert.deepEqual(collapsePlan([eqCard, detCard]), { clusters: 0, dropAttrs: 0 });
assert.deepEqual(collapsePlan([{ ...eqCard, selected: true }, { ...detCard, selected: true }]), { clusters: 2, dropAttrs: 3 });

console.log("builder.selfcheck: all assertions passed");
