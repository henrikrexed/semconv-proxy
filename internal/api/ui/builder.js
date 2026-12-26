// Weaver Asset Builder — Definitions surface (Phase 2 · S2).
//
// A self-contained Preact + htm island (no JSX, no build step) mounted on demand
// by app.js when the Builder scope is opened. It seeds the editable attribute
// table from GET /api/v1/builder/seed and drives a live generated-YAML preview
// through POST /api/v1/builder/generate.
import { html, render, useState, useEffect, useRef } from "./vendor/preact-htm.standalone.module.js";

const STABILITIES = ["stable", "development", "release_candidate", "deprecated"];
const REQUIREMENTS = ["required", "recommended", "opt_in", "conditionally_required"];
// FindingLevel enum for a finding filter's min_level ("" = no minimum).
const FINDING_LEVELS = ["", "information", "improvement", "violation"];

// toList splits a comma/newline-separated textarea/input into a trimmed string[].
function toList(text) {
  return String(text || "")
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

// Cross-ref classification → status-chip label + reused badge class.
const CROSS_REF = {
  matched: { label: "matched", badge: "stable" },
  "type-mismatch": { label: "type mismatch", badge: "development" },
  deprecated: { label: "deprecated", badge: "deprecated" },
  "not-in-registry": { label: "not in registry", badge: "release_candidate" },
};

function chipFor(crossRef) {
  return CROSS_REF[crossRef] || { label: crossRef || "?", badge: "" };
}

// Pipeline action → status-chip badge class, reusing the shared badge palette.
// These mirror the WS3 suggest-engine action vocabulary (drop|aggregate|redact|
// rename|flag). flag is advisory only and is not emitted as a transform.
const ACTION_BADGE = {
  drop: "deprecated",
  aggregate: "development",
  redact: "deprecated",
  rename: "release_candidate",
  flag: "stable",
};
// Actions that produce a collector transform (flag is review-only, so excluded).
const TRANSFORM_ACTIONS = new Set(["drop", "aggregate", "redact", "rename"]);
// Actions a user may pick in the per-card .action-select (flag excluded — it is
// a human-review marker, never emitted).
const SELECTABLE_ACTIONS = ["drop", "aggregate", "redact", "rename"];

// SEV_TOKEN mirrors ACTION_BADGE: it maps a suggestion severity to its CSS
// modifier so severity color is driven from one place and never hard-coded.
// Unknown/absent severity falls back to medium (the step-card accent default).
const SEV_TOKEN = { high: "high", medium: "medium", low: "low" };
function sevClass(sev) {
  return SEV_TOKEN[sev] || "medium";
}

// stepCategory derives the single-word category tag/filter bucket for a pipeline
// step from its suggestion rule (preferred) then action (REDLINES §2.2). Named
// distinctly from the validate-panel's categoryOf(message), which classifies a
// finding string.
function stepCategory(step) {
  const rule = step.rule || "";
  if (rule === "pii-shaped" || step.action === "redact") return "PII";
  if (rule === "high-cardinality") return "Cardinality";
  if (rule === "deprecated") return "Deprecated";
  if (rule === "type-mismatch") return "Type";
  return "Review"; // not-in-registry / flag / unknown
}

// cardMeter derives the cardinality-utilisation meter model from a step's
// evidence: fill fraction vs the per-attribute cap (falls back to the absolute
// threshold when no cap was configured), plus the low/mid/high threshold class.
// Returns null when there is no cardinality signal to show.
function cardMeter(step) {
  const ev = step.evidence || {};
  const distinct = step.cardinality || Number(ev.cardinality) || 0;
  if (!distinct) return null;
  const cap = Number(ev.cap) || 0;
  const denom = cap || Number(ev.threshold) || 0;
  if (!denom) return null;
  const frac = distinct / denom;
  const level = frac >= 0.8 ? "high" : frac >= 0.5 ? "mid" : "low";
  const pct = Math.round(frac * 100);
  const basis = cap ? "cap" : "threshold";
  return { distinct, denom, frac: Math.min(1, frac), pct, level, basis };
}

// humanizeCount shortens large series counts for the impact ribbon (57000→"57k").
function humanizeCount(n) {
  if (n >= 1e6) return (n / 1e6).toFixed(n >= 1e7 ? 0 : 1).replace(/\.0$/, "") + "M";
  if (n >= 1e3) return (n / 1e3).toFixed(n >= 1e4 ? 0 : 1).replace(/\.0$/, "") + "k";
  return String(n);
}

// suggestionToStep shapes one /api/v1/suggestions card into the pipeline step
// model. Transformable suggestions start selected; a rename pre-fills its target
// from the registry replacement key when the engine supplied one.
function suggestionToStep(sug, i) {
  const transform = TRANSFORM_ACTIONS.has(sug.action);
  return {
    key: "p" + i,
    attribute: sug.attribute,
    action: sug.action,
    signalTypes: sug.signal_types || [],
    renameTo: sug.action === "rename" ? sug.registry_key || "" : "",
    title: sug.title || "",
    rationale: sug.rationale || "",
    severity: sug.severity || "",
    rule: sug.rule || "",
    cardinality: sug.cardinality || 0,
    evidence: sug.evidence || {},
    transform,
    selected: transform,
  };
}

// manualStep builds a user-authored transform step for an attribute the engine
// did not flag (toolbar "+ Add manual transform"). It starts selected so it
// flows straight into buildPipelineSpec; no severity/rule → "Review" category.
function manualStep(attribute, action, i) {
  return {
    key: "m" + i,
    attribute,
    action,
    signalTypes: [],
    renameTo: "",
    title: "Manually added transform.",
    rationale: "Added by hand — not surfaced by the suggestion engine.",
    severity: "",
    rule: "",
    cardinality: 0,
    evidence: {},
    manual: true,
    transform: TRANSFORM_ACTIONS.has(action),
    selected: true,
  };
}

// buildPipelineSpec turns the selected transform steps into the PipelineSpec the
// /builder/pipeline endpoint consumes. flag/unselected steps are dropped.
function buildPipelineSpec(steps) {
  return {
    steps: steps
      .filter((s) => s.selected && TRANSFORM_ACTIONS.has(s.action))
      .map((s) => ({
        attribute: s.attribute,
        action: s.action,
        signal_types: s.signalTypes.length ? s.signalTypes : undefined,
        rename_to: s.action === "rename" ? s.renameTo || undefined : undefined,
      })),
  };
}

// Collapse-recommendation card kind → badge class (shared palette). An
// equivalent-cluster is a mutual 1:1 set (keep any one); a determined card is
// directional (keep the key, the determined attr is redundant).
const COLLAPSE_KIND_BADGE = {
  "equivalent-cluster": "release_candidate",
  determined: "development",
};

// collapseToCard shapes one /api/v1/collapse-candidates recommendation into the
// editable card model. Advisory: it starts opted-OUT (selected:false) — a
// collapse is NEVER auto-enforced; the operator opts in explicitly.
function collapseToCard(rec, i) {
  return {
    key: "c" + i,
    kind: rec.kind,
    signal: (rec.scope && rec.scope.signal) || "",
    scopeName: (rec.scope && rec.scope.scope) || "",
    members: rec.members || [],
    keep: rec.keep,
    confidence: rec.confidence || 0,
    samples: rec.samples || 0,
    selected: false,
  };
}

// canRepick: only an equivalence cluster lets the operator choose which member
// to keep (all members are 1:1). A determined card's keep is the key — dropping
// it instead of the determined attr would lose information, so it is fixed.
function canRepick(card) {
  return card.kind === "equivalent-cluster";
}

// dropFor returns the members a card would collapse away given its kept member.
function dropFor(card) {
  return (card.members || []).filter((m) => m !== card.keep);
}

// collapsePlan tallies the opted-in cards: how many clusters and how many
// attributes they would drop. Pure, so the self-check can exercise it.
function collapsePlan(cards) {
  let clusters = 0;
  let dropAttrs = 0;
  for (const c of cards) {
    if (!c.selected) continue;
    clusters += 1;
    dropAttrs += dropFor(c).length;
  }
  return { clusters, dropAttrs };
}

function downloadText(name, content) {
  const blob = new Blob([content], { type: "text/yaml" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

async function getJSON(url) {
  const r = await fetch(url);
  if (!r.ok) throw new Error(r.status + " " + r.statusText);
  return r.json();
}

// examplesToText / textToExamples bridge the string the user types and the
// string[] the generate endpoint expects (one example per line).
function examplesToText(arr) {
  return (arr || []).join("\n");
}
function textToExamples(text) {
  return String(text || "")
    .split("\n")
    .map((s) => s.trim())
    .filter(Boolean);
}

// seedToRow shapes one /builder/seed attribute into the editable row model.
// Suggested registry enrichment (brief/stability/requirement) pre-fills the
// editable fields so a matched attribute starts from the official wording; the
// observed type is the authoritative type pre-fill (acceptance requirement).
function seedToRow(a) {
  return {
    id: a.id,
    namespace: a.namespace || "custom",
    type: a.type || "string",
    observedType: a.observed_type || a.type || "",
    brief: a.brief || "",
    stability: a.stability || "development",
    requirement_level: a.requirement_level || "recommended",
    examplesText: examplesToText(a.examples),
    crossRef: a.cross_ref,
    registryType: a.registry_type || "",
    selected: false,
  };
}

// checkComplete reports whether a check carries enough input to emit valid rego:
// a raw check needs non-empty rego; a template check needs all required params.
function checkComplete(c, catalog) {
  if (c.rawMode) return String(c.raw || "").trim() !== "";
  const tmpl = (catalog || []).find((t) => t.id === c.template_id);
  if (!tmpl) return false;
  return (tmpl.params || []).every((p) => !p.required || String(c.params[p.name] || "").trim() !== "");
}

// checkToPolicy maps a UI check to a PolicyInput. string_list params stay as the
// raw textarea string — the backend splits on commas/newlines.
function checkToPolicy(c) {
  if (c.rawMode) return { name: c.name || undefined, raw: c.raw };
  return { template_id: c.template_id, name: c.name || undefined, params: { ...c.params } };
}

// configToPayload maps the Config-tab model to the BuilderState.config object.
// Returns undefined when config emission is disabled, so no `.weaver.toml` is
// generated. List/optional fields collapse to undefined when empty so the
// backend defaults (registry.path ".", policy.paths ["policies"]) can apply.
function configToPayload(config) {
  if (!config || !config.enabled) return undefined;
  const policyPaths = toList(config.policy_paths);
  const filters = (config.filters || [])
    .map((f) => ({
      exclude: toList(f.exclude),
      exclude_samples: toList(f.exclude_samples),
      min_level: f.min_level || undefined,
      signal_type: f.signal_type || undefined,
    }))
    .map((f) => ({
      exclude: f.exclude.length ? f.exclude : undefined,
      exclude_samples: f.exclude_samples.length ? f.exclude_samples : undefined,
      min_level: f.min_level,
      signal_type: f.signal_type,
    }))
    .filter((f) => f.exclude || f.exclude_samples || f.min_level || f.signal_type);
  return {
    registry_path: config.registry_path || undefined,
    policy_paths: policyPaths.length ? policyPaths : undefined,
    policy_skip: config.policy_skip || undefined,
    advice_policies: config.advice_policies || undefined,
    advice_preprocessor: config.advice_preprocessor || undefined,
    diagnostics_format: config.diagnostics_format || undefined,
    finding_filters: filters.length ? filters : undefined,
  };
}

// buildState turns the row + check models into the BuilderState payload that the
// generate endpoint (and WeaverExporter) consume. Only complete checks are sent
// so an in-progress check form does not break the whole preview.
function buildState(manifest, rows, checks, catalog, config) {
  return {
    manifest: {
      schema_url: manifest.schema_url,
      description: manifest.description || undefined,
    },
    groups: rows.map((r) => ({
      namespace: r.namespace || "custom",
      attributes: [
        {
          id: r.id,
          type: r.type || undefined,
          brief: r.brief || undefined,
          stability: r.stability || undefined,
          requirement_level: r.requirement_level || undefined,
          examples: textToExamples(r.examplesText),
        },
      ],
    })),
    policies: (checks || []).filter((c) => checkComplete(c, catalog)).map(checkToPolicy),
    config: configToPayload(config),
  };
}

function downloadFile(path, content) {
  const name = path.split("/").pop();
  const blob = new Blob([content], { type: "text/yaml" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

function ManifestForm({ manifest, setManifest }) {
  const upd = (k, v) => setManifest({ ...manifest, [k]: v });
  return html`
    <div class="bld-manifest">
      <label class="bld-field">
        <span>Schema URL <em>(required, versioned)</em></span>
        <input
          type="url"
          placeholder="https://acme.com/schemas/0.1.0"
          value=${manifest.schema_url}
          onInput=${(e) => upd("schema_url", e.target.value)}
        />
      </label>
      <label class="bld-field">
        <span>Description</span>
        <input
          placeholder="Acme custom semantic conventions."
          value=${manifest.description}
          onInput=${(e) => upd("description", e.target.value)}
        />
      </label>
    </div>
  `;
}

function GroupTools({ rows, setRows }) {
  const [ns, setNs] = useState("");
  const selectedCount = rows.filter((r) => r.selected).length;
  const allSelected = rows.length > 0 && selectedCount === rows.length;

  const toggleAll = () =>
    setRows(rows.map((r) => ({ ...r, selected: !allSelected })));
  const apply = () => {
    if (!ns.trim()) return;
    setRows(rows.map((r) => (r.selected ? { ...r, namespace: ns.trim(), selected: false } : r)));
    setNs("");
  };

  return html`
    <div class="bld-tools">
      <label class="bld-check">
        <input type="checkbox" checked=${allSelected} onChange=${toggleAll} />
        <span>Select all</span>
      </label>
      <span class="bld-muted">${selectedCount} selected</span>
      <input
        class="bld-ns-input"
        placeholder="namespace (e.g. acme.payments)"
        value=${ns}
        onInput=${(e) => setNs(e.target.value)}
      />
      <button class="bld-btn" disabled=${selectedCount === 0 || !ns.trim()} onClick=${apply}>
        Add selected to group
      </button>
    </div>
  `;
}

function AttrTable({ rows, setRows }) {
  const upd = (i, k, v) => setRows(rows.map((r, j) => (j === i ? { ...r, [k]: v } : r)));
  if (rows.length === 0) {
    return html`<p class="empty">No telemetry attributes observed yet. Send data through the proxy, then reopen the Builder.</p>`;
  }
  return html`
    <div class="bld-table-wrap">
      <table class="bld-table">
        <thead>
          <tr>
            <th class="bld-col-sel"></th>
            <th>Attribute</th>
            <th>Namespace</th>
            <th>Type</th>
            <th>Stability</th>
            <th>Requirement</th>
            <th>Brief</th>
            <th>Examples</th>
            <th>Community</th>
          </tr>
        </thead>
        <tbody>
          ${rows.map((r, i) => {
            const chip = chipFor(r.crossRef);
            return html`
              <tr key=${r.id} id=${"attr-" + r.id}>
                <td class="bld-col-sel">
                  <input
                    type="checkbox"
                    checked=${r.selected}
                    onChange=${(e) => upd(i, "selected", e.target.checked)}
                  />
                </td>
                <td class="bld-attr-name">${r.id}</td>
                <td><input value=${r.namespace} onInput=${(e) => upd(i, "namespace", e.target.value)} /></td>
                <td>
                  <input
                    class="bld-type"
                    value=${r.type}
                    title=${r.observedType ? "observed type: " + r.observedType : ""}
                    onInput=${(e) => upd(i, "type", e.target.value)}
                  />
                </td>
                <td>
                  <select value=${r.stability} onChange=${(e) => upd(i, "stability", e.target.value)}>
                    ${STABILITIES.map((s) => html`<option value=${s} selected=${s === r.stability}>${s}</option>`)}
                  </select>
                </td>
                <td>
                  <select value=${r.requirement_level} onChange=${(e) => upd(i, "requirement_level", e.target.value)}>
                    ${REQUIREMENTS.map((s) => html`<option value=${s} selected=${s === r.requirement_level}>${s}</option>`)}
                  </select>
                </td>
                <td><input value=${r.brief} placeholder="Describe this attribute…" onInput=${(e) => upd(i, "brief", e.target.value)} /></td>
                <td>
                  <input
                    value=${r.examplesText.replace(/\n/g, ", ")}
                    placeholder="one, per, comma"
                    onInput=${(e) => upd(i, "examplesText", e.target.value.split(",").map((s) => s.trim()).filter(Boolean).join("\n"))}
                  />
                </td>
                <td>
                  <span class=${"badge " + chip.badge} title=${r.registryType ? "registry type: " + r.registryType : ""}>${chip.label}</span>
                </td>
              </tr>
            `;
          })}
        </tbody>
      </table>
    </div>
  `;
}

// buildTree turns the flat path->content map into a nested directory tree so the
// preview mirrors the registry layout the user will commit (manifest at root,
// groups/ and policies/ as folders).
function buildTree(files) {
  const root = { name: "", dirs: {}, files: [] };
  for (const path of Object.keys(files)) {
    const parts = path.split("/");
    let node = root;
    for (let i = 0; i < parts.length - 1; i++) {
      const seg = parts[i];
      if (!node.dirs[seg]) node.dirs[seg] = { name: seg, dirs: {}, files: [] };
      node = node.dirs[seg];
    }
    node.files.push({ path, name: parts[parts.length - 1] });
  }
  return root;
}

// FileNode renders one generated file: a header (name + per-file download) and a
// collapsible source preview.
function FileNode({ node, content }) {
  const [open, setOpen] = useState(true);
  return html`
    <div class="bld-file" key=${node.path}>
      <div class="bld-file-head">
        <button class="bld-tree-toggle" onClick=${() => setOpen(!open)} aria-expanded=${open} title=${open ? "Collapse" : "Expand"}>
          ${open ? "▾" : "▸"}
        </button>
        <code>${node.name}</code>
        <button class="bld-btn bld-btn-sm" onClick=${() => downloadFile(node.path, content)}>Download</button>
      </div>
      ${open ? html`<pre>${content}</pre>` : null}
    </div>
  `;
}

// TreeNode renders a directory level: nested folders first (sorted), then the
// files at this level (sorted).
function TreeNode({ node, files }) {
  const dirNames = Object.keys(node.dirs).sort();
  const fileNodes = [...node.files].sort((a, b) => a.name.localeCompare(b.name));
  return html`
    <div class="bld-tree-level">
      ${dirNames.map(
        (d) => html`
          <div class="bld-tree-dir" key=${d}>
            <div class="bld-tree-dir-name">📁 <code>${d}/</code></div>
            <div class="bld-tree-children">
              <${TreeNode} node=${node.dirs[d]} files=${files} />
            </div>
          </div>
        `
      )}
      ${fileNodes.map((f) => html`<${FileNode} key=${f.path} node=${f} content=${files[f.path]} />`)}
    </div>
  `;
}

// --- Validate-panel helpers (ISI-8554, ISI-8545 §4) --------------------------
//
// weaver only emits { severity, message } per finding (export.ValidationFinding) —
// there is no stage/attr/file field on the API despite the ISI-8545 redline's
// assumption. We bucket by severity for the accordion and derive the attribute
// name from the policy message text, which embeds it as 'attr.name' (see the
// sprintf templates in internal/export/policy.go).
// ponytail: attribute/category are parsed from the message string, not first-class
// API fields; if a message format changes the chip simply drops out — no hard
// dependency, no API change (per the ticket's "no API change" scope).
const SEV_GROUPS = [
  { key: "error", label: "Errors", sev: "high", open: true },
  { key: "warning", label: "Warnings", sev: "medium", open: true },
  { key: "info", label: "Info", sev: "low", open: false },
];

// bucketOf maps a weaver severity onto one of the three accordion groups.
function bucketOf(severity) {
  const s = (severity || "").toLowerCase();
  if (s === "error") return "error";
  if (s === "warning" || s === "warn") return "warning";
  return "info";
}

// attrOf extracts the attribute name a finding refers to from its message. Policy
// messages quote it ('attr.name'); returns "" when no quoted token is present.
function attrOf(message) {
  const m = /'([^']+)'/.exec(message || "");
  return m ? m[1] : "";
}

// categoryOf derives a human policy-category label from the message so each
// finding carries context even though weaver doesn't tag a stage. "" = no match.
function categoryOf(message) {
  const m = (message || "").toLowerCase();
  if (m.includes("stability")) return "stability";
  if (m.includes("requirement_level")) return "requirement_level";
  if (m.includes("prefix") || m.includes("namespace") || m.includes("allow-list")) return "namespace";
  if (m.includes("renamed") || m.includes("deprecated")) return "deprecation";
  if (m.includes("type")) return "type";
  return "";
}

// quickFixOf detects the two auto-fixable policy findings and returns the row
// field + value to set, or null. semconv's "experimental" is the local
// "development" stability value.
function quickFixOf(message) {
  const m = (message || "").toLowerCase();
  if (m.includes("stability")) return { field: "stability", value: "development", label: "Quick-fix: set stability development" };
  if (m.includes("requirement_level")) return { field: "requirement_level", value: "recommended", label: "Quick-fix: set requirement_level recommended" };
  return null;
}

function copyText(text) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(text).catch(() => {});
  }
}

// Finding renders one diagnostic: the message, derived context chips (category +
// attribute), a jump-to-source View link, and an optional client-side quick-fix.
function Finding({ finding, onViewFinding, onQuickFix }) {
  const attr = attrOf(finding.message);
  const cat = categoryOf(finding.message);
  const fix = attr ? quickFixOf(finding.message) : null;
  return html`
    <div class="finding">
      <div class="f-msg">${finding.message}</div>
      <div class="f-ctx">
        ${cat ? html`<span class="badge stable" title="Policy category">${cat}</span>` : null}
        ${attr ? html`<span class="badge type" title="Attribute">attr</span><span class="f-attr">${attr}</span>` : null}
        <div class="f-actions">
          ${fix ? html`<button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${() => onQuickFix(attr, fix)} title=${fix.label}>${fix.label}</button>` : null}
          ${attr ? html`<button class="f-view" onClick=${() => onViewFinding(attr)} title="Jump to this attribute in Definitions">View →</button>` : null}
        </div>
      </div>
    </div>
  `;
}

// AccGroup is one collapsible severity section. Errors/Warnings default open, Info
// collapsed; keyboard-toggleable (Enter/Space) with role=button + aria-expanded.
function AccGroup({ group, findings, onViewFinding, onQuickFix }) {
  const [open, setOpen] = useState(group.open);
  if (!findings.length) return null;
  const toggle = () => setOpen((o) => !o);
  const onKey = (e) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      toggle();
    }
  };
  return html`
    <div class="acc-group" aria-expanded=${open}>
      <div class="acc-head" role="button" tabindex="0" aria-expanded=${open}
           aria-label=${group.label + ": " + findings.length + " finding" + (findings.length === 1 ? "" : "s")}
           onClick=${toggle} onKeyDown=${onKey}>
        <span class=${"dot " + group.sev}></span>
        <span class="acc-label">${group.label}</span>
        <span class="chevron">▾</span>
        <span class=${"count-pill " + group.sev}>${findings.length}</span>
      </div>
      <div class="acc-body">
        ${findings.map((f, i) => html`<${Finding} key=${i} finding=${f} onViewFinding=${onViewFinding} onQuickFix=${onQuickFix} />`)}
      </div>
    </div>
  `;
}

// ValidationResults renders the outcome of the in-proxy validate loop across its
// four states (running / passed / failed / gated-503), plus a generic run error.
// Findings group into a severity accordion with per-finding context + quick-fix.
function ValidationResults({ validation, onRerun, onViewFinding, onQuickFix, onDownloadZip, hasFiles }) {
  if (!validation) return null;

  // Running — skeleton ribbon + skeleton rows while the check is in flight.
  if (validation.loading) {
    return html`
      <div class="bld-validate-result">
        <div class="validate-ribbon run">
          <span class="glyph">◐</span>
          <div class="rib-main">
            <span class="rib-title">Running weaver registry check…</span>
            <span class="rib-sub">validating the generated registry</span>
          </div>
        </div>
        <div class="skeleton-row"></div>
        <div class="skeleton-row"></div>
        <div class="skeleton-row"></div>
      </div>
    `;
  }

  // Gated (503) — actionable card with a copy-ready CLI command.
  if (validation.gated) {
    const cmd = "weaver registry check -r ./registry --policy ./registry/policies";
    return html`
      <div class="bld-validate-result">
        <div class="validate-gated-card">
          <div class="vg-head"><span class="glyph">⚙</span><strong>In-proxy validation isn't enabled here</strong></div>
          <p class="bld-muted">The generated assets are still valid and downloadable. Run the check in your own pipeline, or set <code>WEAVER_BIN</code> to enable the live loop.</p>
          <div class="validate-cmd">
            <code>${cmd}</code>
            <button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${() => copyText(cmd)} title="Copy command">Copy</button>
          </div>
        </div>
      </div>
    `;
  }

  // Infrastructure / network error — not a weaver verdict.
  if (validation.error) {
    return html`
      <div class="bld-validate-result">
        <div class="validate-ribbon fail">
          <span class="glyph">✗</span>
          <div class="rib-main">
            <span class="rib-title">Validation could not run</span>
            <span class="rib-sub">${validation.error}</span>
          </div>
          <div class="rib-right">
            <button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${onRerun}>Re-run</button>
          </div>
        </div>
      </div>
    `;
  }

  const res = validation.result;
  if (!res) return null;
  const findings = res.findings || [];
  const byBucket = { error: [], warning: [], info: [] };
  findings.forEach((f) => byBucket[bucketOf(f.severity)].push(f));
  const counts = SEV_GROUPS.map((g) => ({ g, n: byBucket[g.key].length })).filter((x) => x.n);
  const sub = `weaver registry check · exit ${res.exit_code} · ${findings.length} finding${findings.length === 1 ? "" : "s"}`;

  // Passed — green ribbon, All-clear pill, download; no accordion.
  if (res.ok) {
    return html`
      <div class="bld-validate-result">
        <div class="validate-ribbon pass">
          <span class="glyph">✓</span>
          <div class="rib-main">
            <span class="rib-title">Validation passed</span>
            <span class="rib-sub">${sub}</span>
          </div>
          <div class="rib-right">
            <span class="allclear-pill">All clear</span>
            <button class="bld-btn bld-btn-sm" disabled=${!hasFiles} onClick=${onDownloadZip} title="Download the whole registry as a zip">Download all (.zip)</button>
            <button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${onRerun}>Re-run</button>
          </div>
        </div>
      </div>
    `;
  }

  // Failed — red ribbon + per-severity count pills + accordion.
  return html`
    <div class="bld-validate-result">
      <div class="validate-ribbon fail">
        <span class="glyph">✗</span>
        <div class="rib-main">
          <span class="rib-title">Validation reported issues</span>
          <span class="rib-sub">${sub}</span>
        </div>
        <div class="rib-right">
          ${counts.map(({ g, n }) => html`<span class=${"count-pill " + g.sev} key=${g.key}>${n} ${g.label}</span>`)}
          <button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${onRerun}>Re-run</button>
        </div>
      </div>
      ${SEV_GROUPS.map(
        (g) => html`<${AccGroup} key=${g.key} group=${g} findings=${byBucket[g.key]} onViewFinding=${onViewFinding} onQuickFix=${onQuickFix} />`
      )}
    </div>
  `;
}

function Preview({ files, error, loading, onDownloadZip, onValidate, validation, onRerun, onViewFinding, onQuickFix }) {
  const paths = Object.keys(files);
  const tree = buildTree(files);
  const hasFiles = paths.length > 0;
  return html`
    <div class="bld-preview">
      <div class="bld-preview-head">
        <h3>Generated registry ${loading ? html`<span class="bld-muted">· generating…</span>` : null}</h3>
        ${onValidate
          ? html`<button class="bld-btn bld-btn-sm" disabled=${!hasFiles || (validation && validation.loading)} onClick=${onValidate} title="Run weaver registry check against the generated registry">
              Validate
            </button>`
          : null}
        <button class="bld-btn bld-btn-sm" disabled=${!hasFiles} onClick=${onDownloadZip} title="Download the whole registry as a zip">
          Download all (.zip)
        </button>
      </div>
      ${error ? html`<p class="bld-error">${error}</p>` : null}
      <${ValidationResults}
        validation=${validation}
        onRerun=${onValidate}
        onViewFinding=${onViewFinding}
        onQuickFix=${onQuickFix}
        onDownloadZip=${onDownloadZip}
        hasFiles=${hasFiles}
      />
      ${!hasFiles && !error
        ? html`<p class="bld-muted">Set a valid schema URL to preview the generated registry.</p>`
        : html`<${TreeNode} node=${tree} files=${files} />`}
    </div>
  `;
}

let checkSeq = 0;

// newTemplateCheck instantiates a check from a catalog template, pre-filling
// param defaults.
function newTemplateCheck(tmpl) {
  const params = {};
  (tmpl.params || []).forEach((p) => {
    params[p.name] = p.default || "";
  });
  return { key: "c" + ++checkSeq, rawMode: false, template_id: tmpl.id, title: tmpl.title, stage: tmpl.stage, name: "", params };
}

function newRawCheck() {
  return {
    key: "c" + ++checkSeq,
    rawMode: true,
    name: "",
    raw: "package after_resolution\nimport rego.v1\n\ndeny contains v if {\n\t# your rule here\n\tfalse\n}\n",
  };
}

// ChecksCatalog lists the parameterised templates; each card adds a configurable
// check instance. Raw Rego is the advanced escape hatch.
function ChecksCatalog({ catalog, onAdd, onAddRaw }) {
  return html`
    <div class="bld-cat">
      ${catalog.map(
        (t) => html`
          <div class="bld-cat-card" key=${t.id}>
            <div class="bld-cat-head">
              <strong>${t.title}</strong>
              <span class="badge stable" title="Weaver stage (rego package)">${t.stage}</span>
            </div>
            <p class="bld-muted">${t.description}</p>
            <button class="bld-btn bld-btn-sm" onClick=${() => onAdd(t)}>Add check</button>
          </div>
        `
      )}
      <div class="bld-cat-card bld-cat-raw">
        <div class="bld-cat-head">
          <strong>Raw Rego</strong>
          <span class="badge release_candidate" title="Advanced escape hatch">advanced</span>
        </div>
        <p class="bld-muted">Hand-write a policy. Output is passed through unmodified — you own the §10.2 contract.</p>
        <button class="bld-btn bld-btn-sm" onClick=${onAddRaw}>Add raw policy</button>
      </div>
    </div>
  `;
}

function CheckParam({ param, value, onChange }) {
  if (param.type === "string_list") {
    return html`
      <label class="bld-field">
        <span>${param.label} <em>${param.required ? "(required)" : ""}</em></span>
        <textarea
          class="bld-raw"
          rows="3"
          placeholder=${param.help || "one per line"}
          value=${value}
          onInput=${(e) => onChange(e.target.value)}
        ></textarea>
      </label>
    `;
  }
  return html`
    <label class="bld-field">
      <span>${param.label} <em>${param.required ? "(required)" : ""}</em></span>
      <input
        placeholder=${param.help || ""}
        value=${value}
        onInput=${(e) => onChange(e.target.value)}
      />
    </label>
  `;
}

// CheckCard renders one selected check: its param form (or raw editor) plus a
// remove control.
function CheckCard({ check, catalog, onUpdate, onRemove }) {
  const tmpl = check.rawMode ? null : catalog.find((t) => t.id === check.template_id);
  const setParam = (name, v) => onUpdate({ ...check, params: { ...check.params, [name]: v } });
  return html`
    <div class="bld-check-card">
      <div class="bld-check-head">
        <strong>${check.rawMode ? "Raw Rego" : check.title}</strong>
        ${check.stage ? html`<span class="badge stable">${check.stage}</span>` : null}
        <button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${onRemove} title="Remove check">Remove</button>
      </div>
      <label class="bld-field">
        <span>File name <em>(optional)</em></span>
        <input
          placeholder=${check.rawMode ? "custom_check" : check.template_id}
          value=${check.name}
          onInput=${(e) => onUpdate({ ...check, name: e.target.value })}
        />
      </label>
      ${check.rawMode
        ? html`
            <label class="bld-field">
              <span>Rego source</span>
              <textarea
                class="bld-raw bld-raw-tall"
                rows="8"
                value=${check.raw}
                onInput=${(e) => onUpdate({ ...check, raw: e.target.value })}
              ></textarea>
            </label>
          `
        : (tmpl && tmpl.params || []).map(
            (p) => html`<${CheckParam} key=${p.name} param=${p} value=${check.params[p.name] || ""} onChange=${(v) => setParam(p.name, v)} />`
          )}
    </div>
  `;
}

function ChecksPanel({ catalog, catalogError, checks, setChecks }) {
  if (catalogError) return html`<p class="bld-error">Could not load the check catalog: ${catalogError}</p>`;
  const add = (t) => setChecks([...checks, newTemplateCheck(t)]);
  const addRaw = () => setChecks([...checks, newRawCheck()]);
  const update = (i, c) => setChecks(checks.map((x, j) => (j === i ? c : x)));
  const remove = (i) => setChecks(checks.filter((_, j) => j !== i));
  return html`
    <div class="bld-checks">
      <p class="bld-muted">
        Add checks from the catalog below; each emits a <code>policies/&lt;name&gt;.rego</code> file in the preview.
        Pick a template (the common path) or hand-write Rego as an advanced escape hatch.
      </p>
      <${ChecksCatalog} catalog=${catalog} onAdd=${add} onAddRaw=${addRaw} />
      ${checks.length === 0
        ? html`<p class="bld-muted">No checks added yet.</p>`
        : html`<div class="bld-check-list">
            ${checks.map((c, i) => html`<${CheckCard} key=${c.key} check=${c} catalog=${catalog} onUpdate=${(x) => update(i, x)} onRemove=${() => remove(i)} />`)}
          </div>`}
    </div>
  `;
}

let filterSeq = 0;

function newFilter() {
  return { key: "f" + ++filterSeq, exclude: "", exclude_samples: "", min_level: "", signal_type: "" };
}

// FindingFilterRow edits one `[[live_check.finding_filters]]` entry. signal_type
// options come from the user's known signal types (seed response).
function FindingFilterRow({ filter, signalTypes, onUpdate, onRemove }) {
  const upd = (k, v) => onUpdate({ ...filter, [k]: v });
  return html`
    <div class="bld-check-card">
      <div class="bld-check-head">
        <strong>Finding filter</strong>
        <button class="bld-btn bld-btn-sm bld-btn-ghost" onClick=${onRemove} title="Remove filter">Remove</button>
      </div>
      <label class="bld-field">
        <span>Exclude finding IDs <em>(comma or newline)</em></span>
        <input placeholder="missing_attribute, deprecated_attribute" value=${filter.exclude} onInput=${(e) => upd("exclude", e.target.value)} />
      </label>
      <label class="bld-field">
        <span>Exclude samples <em>(attribute keys)</em></span>
        <input placeholder="trace.parent_id, trace.span_id" value=${filter.exclude_samples} onInput=${(e) => upd("exclude_samples", e.target.value)} />
      </label>
      <label class="bld-field">
        <span>Minimum level</span>
        <select value=${filter.min_level} onChange=${(e) => upd("min_level", e.target.value)}>
          ${FINDING_LEVELS.map((l) => html`<option value=${l} selected=${l === filter.min_level}>${l || "(any)"}</option>`)}
        </select>
      </label>
      <label class="bld-field">
        <span>Signal type scope</span>
        <select value=${filter.signal_type} onChange=${(e) => upd("signal_type", e.target.value)}>
          <option value="" selected=${filter.signal_type === ""}>(all)</option>
          ${(signalTypes || []).map((s) => html`<option value=${s} selected=${s === filter.signal_type}>${s}</option>`)}
        </select>
      </label>
    </div>
  `;
}

// ConfigPanel drives the `.weaver.toml` emitter: a master enable toggle plus the
// registry / policy / live-check / diagnostics sections and finding-filter rows.
function ConfigPanel({ config, setConfig, signalTypes }) {
  const upd = (k, v) => setConfig({ ...config, [k]: v });
  const updFilter = (i, f) => setConfig({ ...config, filters: config.filters.map((x, j) => (j === i ? f : x)) });
  const addFilter = () => setConfig({ ...config, filters: [...config.filters, newFilter()] });
  const removeFilter = (i) => setConfig({ ...config, filters: config.filters.filter((_, j) => j !== i) });

  return html`
    <div class="bld-checks">
      <label class="bld-check">
        <input type="checkbox" checked=${config.enabled} onChange=${(e) => upd("enabled", e.target.checked)} />
        <span>Emit <code>.weaver.toml</code></span>
      </label>
      <p class="bld-muted">
        Generates the Weaver config that wires your registry, the generated <code>policies/</code> checks,
        and live-check finding filters. Leave a field blank to take the default
        (<code>registry.path = "."</code>, <code>policy.paths = ["policies"]</code>).
      </p>
      ${!config.enabled
        ? null
        : html`
            <div class="bld-cfg">
              <h4>Registry &amp; policy</h4>
              <label class="bld-field">
                <span>Registry path</span>
                <input placeholder="." value=${config.registry_path} onInput=${(e) => upd("registry_path", e.target.value)} />
              </label>
              <label class="bld-field">
                <span>Policy paths <em>(comma or newline)</em></span>
                <input placeholder="policies" value=${config.policy_paths} onInput=${(e) => upd("policy_paths", e.target.value)} />
              </label>
              <label class="bld-check">
                <input type="checkbox" checked=${config.policy_skip} onChange=${(e) => upd("policy_skip", e.target.checked)} />
                <span>Skip policy checks</span>
              </label>

              <h4>Live check</h4>
              <label class="bld-field">
                <span>Advice policies directory</span>
                <input placeholder="advice" value=${config.advice_policies} onInput=${(e) => upd("advice_policies", e.target.value)} />
              </label>
              <label class="bld-field">
                <span>Advice preprocessor <em>(jq)</em></span>
                <input placeholder=".groups" value=${config.advice_preprocessor} onInput=${(e) => upd("advice_preprocessor", e.target.value)} />
              </label>

              <h4>Diagnostics</h4>
              <label class="bld-field">
                <span>Format</span>
                <input placeholder="ansi" value=${config.diagnostics_format} onInput=${(e) => upd("diagnostics_format", e.target.value)} />
              </label>

              <h4>Finding filters</h4>
              <p class="bld-muted">Drop live-check findings by id, sample, minimum level, or signal-type scope.</p>
              <button class="bld-btn bld-btn-sm" onClick=${addFilter}>Add filter</button>
              ${config.filters.length === 0
                ? html`<p class="bld-muted">No filters added.</p>`
                : html`<div class="bld-check-list">
                    ${config.filters.map((f, i) => html`<${FindingFilterRow} key=${f.key} filter=${f} signalTypes=${signalTypes} onUpdate=${(x) => updFilter(i, x)} onRemove=${() => removeFilter(i)} />`)}
                  </div>`}
            </div>
          `}
    </div>
  `;
}

// ActionSelect is the editable per-card action: a native <select> styled as the
// colored action pill (REDLINES §2.5), so the user can override the engine's
// recommendation. flag is never an option (non-transform), so this only renders
// for transformable steps. Emitted OTTL is unchanged — buildPipelineSpec reads
// step.action regardless of how it was set.
function ActionSelect({ step, onUpdate }) {
  const cls = "badge " + (ACTION_BADGE[step.action] || "") + " action-select";
  return html`
    <select
      class=${cls}
      title="pipeline action — override the engine here"
      value=${step.action}
      onChange=${(e) => onUpdate({ ...step, action: e.target.value })}
    >
      ${SELECTABLE_ACTIONS.map((a) => html`<option key=${a} value=${a}>${a}</option>`)}
    </select>
  `;
}

// StepDetail renders the action-specific third row of a step card (REDLINES
// §3.4): a cardinality meter for drop/aggregate, before→after for rename, a
// masked-value preview for redact, and a needs-review note for flag.
function StepDetail({ step, onUpdate }) {
  if (step.action === "rename") {
    return html`
      <div class="bld-pipe-detail">
        <div class="bld-rename-row">
          <code>${step.attribute}</code>
          <span class="arrow">→</span>
          <input
            class="bld-rename-input"
            placeholder="target.attribute.name"
            value=${step.renameTo}
            onInput=${(e) => onUpdate({ ...step, renameTo: e.target.value })}
          />
        </div>
      </div>
    `;
  }
  if (step.action === "redact") {
    const sample = (step.evidence && step.evidence.top_values || "").split(",")[0].trim();
    return html`
      <div class="bld-pipe-detail bld-mask-row">
        ${sample ? html`<code>${sample}</code>` : html`<code class="bld-muted">value</code>`}
        <span class="arrow">→</span>
        <code class="masked">•••••••</code>
        <span class="bld-muted">(masked)</span>
      </div>
    `;
  }
  if (step.action === "flag") {
    return html`
      <div class="bld-pipe-detail bld-mask-row">
        <span class="needs-review">Needs review</span>
        <span class="bld-muted">emits no transform until a human decides.</span>
      </div>
    `;
  }
  // drop / aggregate → cardinality utilisation meter.
  const m = cardMeter(step);
  if (!m) return null;
  const label = `${humanizeCount(m.distinct)} / ${humanizeCount(m.denom)} series · ${m.pct}% of ${m.basis}`;
  return html`
    <div class="bld-pipe-detail">
      <div
        class=${"meter " + m.level}
        role="progressbar"
        aria-valuenow=${m.pct}
        aria-valuemin="0"
        aria-valuemax="100"
        aria-label=${label}
      >
        <span style=${"width:" + m.frac * 100 + "%"}></span>
      </div>
      <div class="meter-label">${label}</div>
    </div>
  `;
}

// PipelineStepCard renders one suggestion as a toggleable collector-pipeline
// step with a severity left-accent bar, editable action, category tag, impact
// line, and an action-specific detail row. flag steps carry the dashed `review`
// treatment, keep the static badge, and cannot be selected.
function PipelineStepCard({ step, onUpdate }) {
  const toggleable = TRANSFORM_ACTIONS.has(step.action);
  const sev = sevClass(step.severity);
  const cls =
    "bld-check-card bld-pipe-step sev-" + sev +
    (step.selected ? " selected" : "") +
    (toggleable ? "" : " review");
  const impact = step.title || step.rationale || "";
  return html`
    <div class=${cls}>
      <div class="bld-check-head">
        <input
          type="checkbox"
          class="bld-pipe-check"
          checked=${step.selected}
          disabled=${!toggleable}
          onChange=${(e) => onUpdate({ ...step, selected: e.target.checked })}
        />
        <code class="bld-pipe-attr">${step.attribute}</code>
        ${toggleable
          ? html`<${ActionSelect} step=${step} onUpdate=${onUpdate} />`
          : html`<span class=${"badge " + (ACTION_BADGE[step.action] || "")} title="recommended pipeline action">${step.action}</span>`}
        <span class="tag-chip">${stepCategory(step)}</span>
        ${step.severity ? html`<span class=${"sev-pill " + sev}>${step.severity}</span>` : null}
        ${step.signalTypes.map((s) => html`<span class="badge" key=${s}>${s}</span>`)}
      </div>
      ${impact ? html`<p class="bld-pipe-impact bld-muted" title=${step.rationale}>${impact}</p>` : null}
      <${StepDetail} step=${step} onUpdate=${onUpdate} />
    </div>
  `;
}

// PipelinePanel is the WS2 pipeline surface: it seeds collector-pipeline steps
// from the WS3 suggestion engine (/api/v1/suggestions), lets the user toggle and
// tune them, and renders a live OpenTelemetry Collector config fragment
// (/api/v1/builder/pipeline) — no hand-written YAML. Scoped to transforms over
// captured conventions (drop/aggregate/redact/rename).
function PipelinePanel() {
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [steps, setSteps] = useState([]);
  const [config, setConfig] = useState("");
  const [genError, setGenError] = useState("");
  const [filter, setFilter] = useState("All");
  const [seedNames, setSeedNames] = useState([]);
  const [adding, setAdding] = useState(false);
  const [draftAttr, setDraftAttr] = useState("");
  const [draftAction, setDraftAction] = useState("drop");
  const [copied, setCopied] = useState(false);
  const debounceRef = useRef(null);
  const manualSeq = useRef(0);

  useEffect(() => {
    let cancelled = false;
    getJSON("/api/v1/suggestions")
      .then((data) => {
        if (cancelled) return;
        setSteps((data.suggestions || []).map(suggestionToStep));
        setLoading(false);
      })
      .catch((err) => {
        if (cancelled) return;
        setLoadError(err.message);
        setLoading(false);
      });
    // Seed attribute names power the manual-add autocomplete; a failure here is
    // non-fatal — the user can still type a name free-hand.
    getJSON("/api/v1/builder/seed")
      .then((data) => {
        if (!cancelled) setSeedNames((data.attributes || []).map((a) => a.id).filter(Boolean));
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, []);

  // Regenerate the collector fragment (debounced) whenever the selected steps or
  // a rename target change.
  useEffect(() => {
    clearTimeout(debounceRef.current);
    debounceRef.current = setTimeout(async () => {
      try {
        const r = await fetch("/api/v1/builder/pipeline", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(buildPipelineSpec(steps)),
        });
        const data = await r.json().catch(() => ({}));
        if (!r.ok) {
          setGenError(data.error || r.status + " " + r.statusText);
          setConfig("");
        } else {
          setGenError("");
          setConfig(data.config || "");
        }
      } catch (err) {
        setGenError(err.message);
        setConfig("");
      }
    }, 300);
    return () => clearTimeout(debounceRef.current);
  }, [steps]);

  const update = (i, s) => setSteps(steps.map((x, j) => (j === i ? s : x)));

  // Ribbon stats — all derived from the current selection so the numbers update
  // live as the user toggles, edits an action, or adds a manual transform.
  const sel = steps.filter((s) => s.selected && TRANSFORM_ACTIONS.has(s.action));
  const selectedCount = sel.length;
  const seriesFolded = sel
    .filter((s) => s.action === "drop" || s.action === "aggregate")
    .reduce((n, s) => n + (s.cardinality || Number((s.evidence || {}).cardinality) || 0), 0);
  const redactCount = sel.filter((s) => s.action === "redact").length;
  const renameCount = sel.filter((s) => s.action === "rename").length;

  // Filter chips: All + High (severity) + each category present. Each carries a
  // live count of the steps it matches.
  const matches = (s, f) =>
    f === "All" ? true : f === "High" ? s.severity === "high" : stepCategory(s) === f;
  const chips = ["All"];
  if (steps.some((s) => s.severity === "high")) chips.push("High");
  ["PII", "Cardinality", "Deprecated", "Type", "Review"].forEach((c) => {
    if (steps.some((s) => stepCategory(s) === c)) chips.push(c);
  });
  const visibleSteps = steps
    .map((s, i) => [s, i])
    .filter(([s]) => matches(s, filter));

  const selectAllHigh = () =>
    setSteps(steps.map((s) =>
      s.severity === "high" && TRANSFORM_ACTIONS.has(s.action) ? { ...s, selected: true } : s));

  const addManualStep = () => {
    const name = draftAttr.trim();
    if (!name) return;
    setSteps([...steps, manualStep(name, draftAction, manualSeq.current++)]);
    setDraftAttr("");
    setAdding(false);
  };

  const copyConfig = () => {
    if (!config || !navigator.clipboard) return;
    navigator.clipboard.writeText(config).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    }).catch(() => {});
  };

  if (loading) return html`<p class="bld-muted">Loading pipeline suggestions…</p>`;
  if (loadError) return html`<p class="bld-error">Could not load suggestions: ${loadError}</p>`;

  const empty = steps.length === 0;

  return html`
    <div class="bld-checks">
      <p class="bld-muted">
        Configure a Collector pipeline over the conventions this proxy has observed. Steps are seeded from the
        heuristic suggestion engine; toggle the ones to apply and the <code>transform/semconv</code> processor
        config updates live. No hand-written YAML.
      </p>

      ${empty
        ? html`
            <div class="bld-pipe-empty">
              <div class="glyph">◎</div>
              <h3>No suggestions yet</h3>
              <p class="bld-muted">
                Send telemetry through the proxy so it can observe your conventions, then reopen the Pipeline tab —
                high-cardinality, PII-shaped, and deprecated attributes will surface here as tunable transforms.
              </p>
              <a class="bld-btn bld-btn-ghost bld-btn-sm" href="/docs/" target="_blank" rel="noopener">How to send telemetry →</a>
            </div>
          `
        : html`
            <div class="stat-ribbon">
              <div class="stat-tile"><div class="num" style="color:var(--accent)">${selectedCount}</div><div class="lbl">transforms active</div></div>
              <div class="stat-tile"><div class="num" style="color:var(--stable)">~${humanizeCount(seriesFolded)}</div><div class="lbl">metric series folded</div></div>
              <div class="stat-tile"><div class="num" style="color:var(--deprecated)">${redactCount}</div><div class="lbl">PII field(s) redacted</div></div>
              <div class="stat-tile"><div class="num" style="color:var(--rc)">${renameCount}</div><div class="lbl">deprecated renamed</div></div>
            </div>

            <div class="bld-pipe-toolbar">
              <div class="scope bld-pipe-filters">
                ${chips.map((c) => {
                  const n = c === "All" ? steps.length : steps.filter((s) => matches(s, c)).length;
                  return html`
                    <button
                      key=${c}
                      class=${"scope-btn" + (filter === c ? " active" : "")}
                      onClick=${() => setFilter(c)}
                    >${c} ${n}</button>
                  `;
                })}
              </div>
              <div class="bld-pipe-toolbar-actions">
                <button class="bld-btn bld-btn-ghost bld-btn-sm" onClick=${selectAllHigh} disabled=${!steps.some((s) => s.severity === "high" && TRANSFORM_ACTIONS.has(s.action))}>
                  Select all high
                </button>
                <button class="bld-btn bld-btn-sm" onClick=${() => setAdding(!adding)}>+ Add manual transform</button>
              </div>
            </div>

            ${adding
              ? html`
                  <div class="bld-pipe-addrow">
                    <input
                      class="bld-pipe-addattr"
                      list="bld-seed-names"
                      placeholder="attribute.name"
                      value=${draftAttr}
                      onInput=${(e) => setDraftAttr(e.target.value)}
                      onKeyDown=${(e) => e.key === "Enter" && addManualStep()}
                    />
                    <datalist id="bld-seed-names">
                      ${seedNames.map((n) => html`<option key=${n} value=${n}></option>`)}
                    </datalist>
                    <select
                      class=${"badge " + (ACTION_BADGE[draftAction] || "") + " action-select"}
                      value=${draftAction}
                      onChange=${(e) => setDraftAction(e.target.value)}
                    >
                      ${SELECTABLE_ACTIONS.map((a) => html`<option key=${a} value=${a}>${a}</option>`)}
                    </select>
                    <button class="bld-btn bld-btn-sm" onClick=${addManualStep} disabled=${!draftAttr.trim()}>Add</button>
                    <button class="bld-btn bld-btn-ghost bld-btn-sm" onClick=${() => setAdding(false)}>Cancel</button>
                  </div>
                `
              : null}
          `}

      ${empty
        ? null
        : html`
            <div class="bld-pipe-layout">
              <div class="bld-pipe-steps">
                ${visibleSteps.length === 0
                  ? html`<p class="bld-muted">No steps match the <strong>${filter}</strong> filter.</p>`
                  : html`
                      <div class="bld-check-list">
                        ${visibleSteps.map(([s, i]) => html`<${PipelineStepCard} key=${s.key} step=${s} onUpdate=${(x) => update(i, x)} />`)}
                      </div>
                    `}
              </div>
              <div class="bld-pipe-pane">
                <div class="bld-preview">
                  <div class="bld-preview-head">
                    <h3>Collector pipeline config</h3>
                    <span class="badge stable" title="generated from your selections">auto-generated · no YAML by hand</span>
                    <button class="bld-btn bld-btn-ghost bld-btn-sm" onClick=${copyConfig} disabled=${!config}>
                      ${copied ? "Copied" : "Copy"}
                    </button>
                  </div>
                  ${genError ? html`<p class="bld-error">${genError}</p>` : null}
                  ${config
                    ? html`<pre>${config}</pre>`
                    : html`<p class="bld-muted">Select a suggestion to generate the pipeline config.</p>`}
                  <div class="bld-pipe-pane-foot">
                    <span class="bld-muted">${selectedCount} transform(s) wired</span>
                    <button
                      class="bld-btn bld-btn-sm"
                      disabled=${!config || selectedCount === 0}
                      onClick=${() => downloadText("semconv-pipeline.yaml", config)}
                      title="Download the collector config fragment"
                    >
                      Download .yaml
                    </button>
                  </div>
                </div>
              </div>
            </div>
          `}
    </div>
  `;
}

// CollapseCard renders one advisory cluster-grouped collapse recommendation:
// "keep one of {members}, drop the rest". It is opt-in (the checkbox) and never
// auto-enforced. For an equivalence cluster the operator can re-pick which
// member to keep; a determined card's keep is the key and is fixed.
function CollapseCard({ card, onUpdate }) {
  const badge = COLLAPSE_KIND_BADGE[card.kind] || "";
  const drop = dropFor(card);
  const pct = Math.round((card.confidence || 0) * 100);
  return html`
    <div class=${"bld-check-card bld-collapse-card" + (card.selected ? " selected" : "")}>
      <div class="bld-check-head">
        <label class="bld-check">
          <input type="checkbox" checked=${card.selected} onChange=${(e) => onUpdate({ ...card, selected: e.target.checked })} />
          <span>Apply collapse</span>
        </label>
        <span class=${"badge " + badge} title="collapse recommendation kind">${card.kind}</span>
        ${card.signal ? html`<span class="badge" title="signal">${card.signal}</span>` : null}
        ${card.scopeName ? html`<span class="bld-muted">${card.scopeName}</span>` : null}
        <span class="bld-collapse-meta bld-muted" title="weakest supporting confidence · smallest co-present sample count">
          ${pct}% conf · ${card.samples.toLocaleString()} samples
        </span>
      </div>
      <p class="bld-muted">
        ${canRepick(card)
          ? html`These <strong>${card.members.length}</strong> attributes are 1:1 — keep one, drop the rest.`
          : html`<code>${drop[0]}</code> is a function of <code>${card.keep}</code> — keep the key, drop the redundant attribute.`}
      </p>
      <div class="bld-collapse-keep">
        <span class="bld-muted">Keep</span>
        ${canRepick(card)
          ? html`
              <select value=${card.keep} onChange=${(e) => onUpdate({ ...card, keep: e.target.value })} aria-label="attribute to keep">
                ${card.members.map((m) => html`<option value=${m} key=${m} selected=${m === card.keep}>${m}</option>`)}
              </select>
            `
          : html`<code>${card.keep}</code>`}
      </div>
      <div class="bld-collapse-drop">
        <span class="bld-muted">Drop</span>
        ${drop.length ? drop.map((m) => html`<code class="bld-drop-chip" key=${m}>${m}</code>`) : html`<span class="bld-muted">—</span>`}
      </div>
    </div>
  `;
}

// CollapsePanel is the WS1/WS3 collapse-recommendation surface. It loads the
// advisory cluster cards produced by the live FD detector
// (/api/v1/collapse-candidates), lets the operator opt into a collapse and pick
// which member of an equivalence cluster to keep, and tallies the plan. Purely
// advisory — there is no enforcement here; it surfaces redundancy the
// per-attribute WS3 heuristics cannot see.
function CollapsePanel() {
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [gated, setGated] = useState(false);
  const [cards, setCards] = useState([]);
  const [summary, setSummary] = useState({});
  const [dropTotal, setDropTotal] = useState(0);

  useEffect(() => {
    let cancelled = false;
    fetch("/api/v1/collapse-candidates")
      .then(async (r) => {
        if (cancelled) return;
        if (r.status === 503) {
          setGated(true);
          setLoading(false);
          return;
        }
        if (!r.ok) throw new Error(r.status + " " + r.statusText);
        const data = await r.json();
        setCards((data.recommendations || []).map(collapseToCard));
        setSummary(data.summary || {});
        setDropTotal(data.drop_total || 0);
        setLoading(false);
      })
      .catch((err) => {
        if (cancelled) return;
        setLoadError(err.message);
        setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const update = (i, c) => setCards(cards.map((x, j) => (j === i ? c : x)));
  const plan = collapsePlan(cards);

  if (loading) return html`<p class="bld-muted">Loading collapse recommendations…</p>`;
  if (gated)
    return html`<p class="bld-muted">The collapse detector isn't running. It observes live traffic for redundant
      (functionally-dependent) attribute groups; send telemetry through the proxy, then reopen this tab.</p>`;
  if (loadError) return html`<p class="bld-error">Could not load collapse recommendations: ${loadError}</p>`;

  return html`
    <div class="bld-checks">
      <p class="bld-muted">
        Attribute groups that carry the <strong>same information</strong> — observed over live traffic by the
        functional-dependency detector. Collapsing a group keeps one attribute and drops the rest, cutting cardinality
        with no loss. These are <strong>advisory</strong>: opt in per group, nothing is auto-enforced.
      </p>
      ${cards.length === 0
        ? html`<p class="bld-muted">No collapsible groups found yet.</p>`
        : html`
            <div class="bld-pipe-summary bld-muted">
              ${plan.clusters} of ${cards.length} group(s) selected · would drop ${plan.dropAttrs} attribute(s)
              ${Object.keys(summary).length
                ? html` · ${Object.entries(summary).map(([k, n]) => html`<span key=${k} class="bld-pipe-tally">${k}: ${n}</span>`)}`
                : null}
              ${dropTotal ? html`<span class="bld-pipe-tally">${dropTotal} droppable</span>` : null}
            </div>
            <div class="bld-check-list">
              ${cards.map((c, i) => html`<${CollapseCard} key=${c.key} card=${c} onUpdate=${(x) => update(i, x)} />`)}
            </div>
          `}
    </div>
  `;
}

function Builder() {
  const [loading, setLoading] = useState(true);
  const [seedError, setSeedError] = useState("");
  const [manifest, setManifest] = useState({ schema_url: "https://example.com/schemas/0.1.0", description: "" });
  const [rows, setRows] = useState([]);
  const [files, setFiles] = useState({});
  const [genError, setGenError] = useState("");
  const [generating, setGenerating] = useState(false);
  const [tab, setTab] = useState("definitions"); // "definitions" | "checks" | "config"
  const [catalog, setCatalog] = useState([]);
  const [catalogError, setCatalogError] = useState("");
  const [checks, setChecks] = useState([]);
  const [signalTypes, setSignalTypes] = useState([]);
  const [config, setConfig] = useState({
    enabled: false,
    registry_path: "",
    policy_paths: "",
    policy_skip: false,
    advice_policies: "",
    advice_preprocessor: "",
    diagnostics_format: "",
    filters: [],
  });
  const [validation, setValidation] = useState({ loading: false, result: null, error: "", gated: false });
  const debounceRef = useRef(null);

  // Seed the definitions table and load the check catalog once on mount.
  useEffect(() => {
    let cancelled = false;
    getJSON("/api/v1/builder/seed")
      .then((data) => {
        if (cancelled) return;
        setRows((data.attributes || []).map(seedToRow));
        setSignalTypes(data.known_signal_types || []);
        setLoading(false);
      })
      .catch((err) => {
        if (cancelled) return;
        setSeedError(err.message);
        setLoading(false);
      });
    getJSON("/api/v1/builder/policy-templates")
      .then((data) => {
        if (!cancelled) setCatalog(data.templates || []);
      })
      .catch((err) => {
        if (!cancelled) setCatalogError(err.message);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  // Regenerate the preview (debounced) whenever the manifest or rows change.
  useEffect(() => {
    if (!manifest.schema_url) {
      setFiles({});
      setGenError("");
      return;
    }
    clearTimeout(debounceRef.current);
    debounceRef.current = setTimeout(async () => {
      setGenerating(true);
      try {
        const r = await fetch("/api/v1/builder/generate", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(buildState(manifest, rows, checks, catalog, config)),
        });
        const data = await r.json().catch(() => ({}));
        if (!r.ok) {
          setGenError(data.error || r.status + " " + r.statusText);
          setFiles({});
        } else {
          setGenError("");
          setFiles(data.files || {});
        }
      } catch (err) {
        setGenError(err.message);
        setFiles({});
      } finally {
        setGenerating(false);
      }
    }, 400);
    return () => clearTimeout(debounceRef.current);
  }, [manifest, rows, checks, catalog, config]);

  // Bundle the current builder state into a registry.zip and trigger a download.
  // Reuses the same state payload as the live preview so the archive matches what
  // the tree shows.
  async function downloadZip() {
    try {
      const r = await fetch("/api/v1/builder/export.zip", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(buildState(manifest, rows, checks, catalog, config)),
      });
      if (!r.ok) {
        const data = await r.json().catch(() => ({}));
        setGenError(data.error || r.status + " " + r.statusText);
        return;
      }
      const blob = await r.blob();
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = "registry.zip";
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);
    } catch (err) {
      setGenError(err.message);
    }
  }

  // Run the in-proxy validation loop: post the current registry state to
  // /builder/validate and surface weaver's diagnostics. A 503 means the loop is
  // gated off (no weaver binary) — handled distinctly so the UI explains it
  // rather than showing a generic error.
  async function validate(rowsArg) {
    // rowsArg lets quick-fix validate against freshly-patched rows without waiting
    // for the setRows re-render; a click event (from onRerun) is ignored.
    const useRows = Array.isArray(rowsArg) ? rowsArg : rows;
    setValidation({ loading: true, result: null, error: "", gated: false });
    try {
      const r = await fetch("/api/v1/builder/validate", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(buildState(manifest, useRows, checks, catalog, config)),
      });
      const data = await r.json().catch(() => ({}));
      if (r.status === 503) {
        setValidation({ loading: false, result: null, error: data.error || "validation unavailable", gated: true });
        return;
      }
      if (!r.ok) {
        setValidation({ loading: false, result: null, error: data.error || r.status + " " + r.statusText, gated: false });
        return;
      }
      setValidation({ loading: false, result: data, error: "", gated: false });
    } catch (err) {
      setValidation({ loading: false, result: null, error: err.message, gated: false });
    }
  }

  // viewFinding jumps to the Definitions tab and scrolls the referenced attribute
  // row into view, flashing it briefly. Deferred one tick so the tab has rendered.
  function viewFinding(attr) {
    setTab("definitions");
    setTimeout(() => {
      const el = document.getElementById("attr-" + attr);
      if (el) {
        el.scrollIntoView({ behavior: "smooth", block: "center" });
        el.classList.add("bld-row-flash");
        setTimeout(() => el.classList.remove("bld-row-flash"), 1600);
      }
    }, 60);
  }

  // quickFix patches the matching attribute row in place and re-validates against
  // the patched rows (the generate preview re-runs on its own via the rows effect).
  function quickFix(attr, fix) {
    let changed = false;
    const newRows = rows.map((r) => {
      if (r.id === attr) {
        changed = true;
        return { ...r, [fix.field]: fix.value };
      }
      return r;
    });
    if (!changed) return;
    setRows(newRows);
    validate(newRows);
  }

  if (loading) return html`<p class="bld-muted">Loading discovered attributes…</p>`;
  if (seedError) return html`<p class="bld-error">Could not seed the builder: ${seedError}</p>`;

  return html`
    <div class="bld">
      <header class="bld-header">
        <h2>Weaver Asset Builder</h2>
        <p class="bld-muted">
          Author a custom semantic-convention registry from the attributes this proxy has observed,
          cross-referenced against the official registry. The generated assets update live.
        </p>
      </header>
      <div class="bld-subtabs" role="tablist">
        <button class=${"bld-subtab" + (tab === "definitions" ? " active" : "")} role="tab" aria-selected=${tab === "definitions"} onClick=${() => setTab("definitions")}>Definitions</button>
        <button class=${"bld-subtab" + (tab === "checks" ? " active" : "")} role="tab" aria-selected=${tab === "checks"} onClick=${() => setTab("checks")}>Checks</button>
        <button class=${"bld-subtab" + (tab === "config" ? " active" : "")} role="tab" aria-selected=${tab === "config"} onClick=${() => setTab("config")}>Config</button>
        <button class=${"bld-subtab" + (tab === "pipeline" ? " active" : "")} role="tab" aria-selected=${tab === "pipeline"} onClick=${() => setTab("pipeline")}>Pipeline</button>
        <button class=${"bld-subtab" + (tab === "collapse" ? " active" : "")} role="tab" aria-selected=${tab === "collapse"} onClick=${() => setTab("collapse")}>Collapse</button>
        <button class=${"bld-subtab" + (tab === "assist" ? " active" : "")} role="tab" aria-selected=${tab === "assist"} onClick=${() => setTab("assist")}>Assist ✦</button>
      </div>
      ${tab === "pipeline"
        ? html`<${PipelinePanel} />`
        : tab === "collapse"
        ? html`<${CollapsePanel} />`
        : tab === "assist"
        ? html`<${AssistPanel} />`
        : html`
            <${ManifestForm} manifest=${manifest} setManifest=${setManifest} />
            ${tab === "definitions"
              ? html`
                  <${GroupTools} rows=${rows} setRows=${setRows} />
                  <${AttrTable} rows=${rows} setRows=${setRows} />
                `
              : tab === "checks"
              ? html`<${ChecksPanel} catalog=${catalog} catalogError=${catalogError} checks=${checks} setChecks=${setChecks} />`
              : html`<${ConfigPanel} config=${config} setConfig=${setConfig} signalTypes=${signalTypes} />`}
            <${Preview}
              files=${files}
              error=${genError}
              loading=${generating}
              onDownloadZip=${downloadZip}
              onValidate=${validate}
              validation=${validation}
              onViewFinding=${viewFinding}
              onQuickFix=${quickFix}
            />
          `}
    </div>
  `;
}

// AssistPanel is the WS2-ML surface (ISI-8517): describe an intent in plain
// language, a bring-your-own LLM proposes a draft pipeline, and the deterministic
// validate loop disposes — every proposed step is checked against the observed
// conventions server-side before any config is emitted. The feature is off by
// default; a 503 renders a "not enabled" explainer rather than an error.
function AssistPanel() {
  const [intent, setIntent] = useState("");
  const [loading, setLoading] = useState(false);
  const [result, setResult] = useState(null);
  const [error, setError] = useState("");
  const [disabled, setDisabled] = useState(false);
  const [copied, setCopied] = useState(false);

  const submit = async () => {
    if (!intent.trim()) return;
    setLoading(true);
    setError("");
    setResult(null);
    setDisabled(false);
    try {
      const r = await fetch("/api/v1/builder/assist", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ intent }),
      });
      const data = await r.json().catch(() => ({}));
      if (r.status === 503) {
        setDisabled(true);
      } else if (!r.ok) {
        setError(data.error || r.status + " " + r.statusText);
      } else {
        setResult(data);
      }
    } catch (err) {
      setError(err.message);
    } finally {
      setLoading(false);
    }
  };

  const copyConfig = () => {
    if (!result || !result.config || !navigator.clipboard) return;
    navigator.clipboard.writeText(result.config).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    }).catch(() => {});
  };

  return html`
    <div class="bld-checks">
      <p class="bld-muted">
        Describe what you want the pipeline to do — the assistant drafts collector transforms over the conventions
        this proxy has observed. <strong>The model proposes; the proxy disposes:</strong> every step is validated
        against your observed attributes before any config is emitted, so a hallucinated attribute is rejected, not
        applied. Your intent is <strong>PII-redacted</strong> and only attribute <em>metadata</em> (names, types,
        cardinality — never values) is sent to the endpoint.
      </p>

      <div class="bld-assist-input">
        <textarea
          class="bld-assist-intent"
          rows="3"
          placeholder="e.g. Reduce cost by folding high-cardinality user and session identifiers out of metrics, and redact anything that looks like PII in logs."
          value=${intent}
          onInput=${(e) => setIntent(e.target.value)}
        ></textarea>
        <div class="bld-assist-actions">
          <button class="bld-btn" disabled=${loading || !intent.trim()} onClick=${submit}>
            ${loading ? "Drafting…" : "Draft pipeline ✦"}
          </button>
        </div>
      </div>

      ${disabled
        ? html`
            <div class="bld-pipe-empty">
              <div class="glyph">✦</div>
              <h3>Assist is not enabled</h3>
              <p class="bld-muted">
                LLM-assisted drafting is opt-in and off by default. An operator enables it with
                <code>--assist-enabled</code> and a bring-your-own endpoint (<code>--assist-endpoint</code>,
                <code>--assist-model</code>, and an API key in the configured env var). The generate / validate
                paths work without it.
              </p>
            </div>
          `
        : ""}

      ${error ? html`<p class="bld-error">Assist failed: ${error}</p>` : ""}

      ${result
        ? html`
            <div class="stat-ribbon">
              <div class="stat-tile"><div class="num" style="color:var(--accent)">${(result.accepted || []).length}</div><div class="lbl">steps accepted</div></div>
              <div class="stat-tile"><div class="num" style="color:var(--rc)">${(result.rejected || []).length}</div><div class="lbl">rejected (unvalidated)</div></div>
              <div class="stat-tile"><div class="num" style="color:var(--deprecated)">${result.redacted_spans || 0}</div><div class="lbl">PII span(s) redacted</div></div>
              <div class="stat-tile"><div class="num" style="color:var(--stable)">${result.context_attrs || 0}</div><div class="lbl">attrs in context</div></div>
            </div>

            ${result.redacted_spans
              ? html`<p class="bld-muted">Redacted intent sent to <code>${result.model || "model"}</code>: <em>${result.safe_intent}</em></p>`
              : ""}

            ${(result.accepted || []).length
              ? html`
                  <h4 class="bld-assist-h">Accepted transforms</h4>
                  <ul class="bld-assist-list">
                    ${result.accepted.map((s, i) => html`
                      <li key=${i}>
                        <span class=${"badge " + (ACTION_BADGE[s.action] || "stable")}>${s.action}</span>
                        <code>${s.attribute}</code>
                        ${s.rename_to ? html` → <code>${s.rename_to}</code>` : ""}
                        ${(s.signal_types && s.signal_types.length) ? html`<span class="bld-muted"> (${s.signal_types.join(", ")})</span>` : ""}
                      </li>
                    `)}
                  </ul>
                `
              : html`<p class="bld-muted">No steps survived validation — refine the intent and try again.</p>`}

            ${(result.rejected || []).length
              ? html`
                  <h4 class="bld-assist-h">Rejected by validation</h4>
                  <ul class="bld-assist-list bld-assist-rejected">
                    ${result.rejected.map((rj, i) => html`
                      <li key=${i}>
                        <code>${(rj.step || {}).attribute || "—"}</code>
                        <span class="bld-muted"> ${(rj.step || {}).action || ""}</span>
                        — <span class="bld-assist-reason">${rj.reason}</span>
                      </li>
                    `)}
                  </ul>
                `
              : ""}

            ${result.config
              ? html`
                  <div class="bld-assist-cfg-head">
                    <h4 class="bld-assist-h">Draft collector config</h4>
                    <button class="bld-btn bld-btn-ghost bld-btn-sm" onClick=${copyConfig}>${copied ? "Copied ✓" : "Copy"}</button>
                  </div>
                  <pre class="bld-code"><code>${result.config}</code></pre>
                `
              : ""}
          `
        : ""}
    </div>
  `;
}

export function mount(container) {
  render(html`<${Builder} />`, container);
}

// Exported for the pure-logic self-check (_builder_selfcheck.mjs). Not used by the
// browser island, which only calls mount().
export { bucketOf, attrOf, categoryOf, quickFixOf };
export { stepCategory, cardMeter, humanizeCount };
export { collapseToCard, canRepick, dropFor, collapsePlan };
