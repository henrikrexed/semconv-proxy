// Package assist implements the WS2-ML "describe intent -> validated draft
// config" layer on top of the WS2 pipeline builder (ISI-8517).
//
// The contract is "LLM proposes; the deterministic validate loop disposes" — a
// model never produces config that is trusted blind. An assist request is
// redacted of PII/secrets, enriched with metadata-only context about the
// observed conventions, sent to a bring-your-own LLM, and the returned draft is
// validated step-by-step against the live dictionary before any collector config
// is emitted. Steps that reference attributes the proxy has never observed, or
// use an unknown action, are rejected with a reason rather than silently passed
// through.
//
// Privacy guardrails are mandatory (ISI-8517): prompts are metadata-only or
// PII-redacted (never raw telemetry values), the backing endpoint is BYO, and the
// whole feature is off by default. The engine runs on the control plane
// (POST /api/v1/builder/assist), not the data-plane hot path, so spend is bounded
// and user-triggered.
package assist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/export"
)

// Default bounds applied when Options leaves them zero.
const (
	defaultMaxContextAttrs = 200
	defaultMaxSteps        = 50
)

var (
	// ErrEmptyIntent is returned when the request carries no intent text.
	ErrEmptyIntent = errors.New("assist: intent is required")
	// ErrUnparseable is returned when the model's output cannot be decoded into
	// the pipeline schema — the "dispose" side of the loop refusing a blind trust.
	ErrUnparseable = errors.New("assist: model output is not a valid pipeline draft")
)

// systemPrompt pins the model to a strict, JSON-only contract. It is a constant:
// the only variable parts of a prompt are the (redacted) intent and the
// metadata-only catalog, assembled by the Proposer.
const systemPrompt = `You are a telemetry pipeline assistant for the OpenTelemetry Collector.
Given a user's intent and a catalog of OBSERVED attributes (metadata only — names,
types, the signals they appear on, and cardinality), propose a minimal set of
attribute transforms.

Rules:
- Respond with STRICT JSON only, no prose, no markdown fences.
- Shape: {"steps":[{"attribute":"<name>","action":"<action>","signal_types":["trace|metric|log"],"rename_to":"<name>"}]}.
- "action" is one of: drop, aggregate, redact, rename, flag.
- "rename_to" is required only for a rename action; omit it otherwise.
- ONLY use attributes that appear in the provided catalog. Never invent attributes.
- Never emit raw attribute values; you were given none and must not fabricate any.
- Prefer the smallest set of steps that satisfies the intent.`

// CatalogAttr is one observed attribute, metadata only: its name, type, the
// signals it rode, and its cardinality. It deliberately carries NO telemetry
// values — the live dictionary never stores them, and the privacy guardrail
// forbids sending raw values to the LLM.
type CatalogAttr struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	SignalTypes []string `json:"signal_types"`
	Cardinality int64    `json:"cardinality"`
}

// Prompt is the metadata-only payload handed to a Proposer. System carries the
// fixed JSON-output contract; Intent is the already-redacted user request;
// Catalog is the observed-convention metadata the model may draw on.
type Prompt struct {
	System  string
	Intent  string
	Catalog []CatalogAttr
}

// Proposer turns a bounded, metadata-only prompt into a candidate pipeline draft
// (raw model text). The hosted/BYO LLM lives behind this seam so the engine — and
// its tests — never depend on a concrete model or an outbound network call.
type Proposer interface {
	Propose(ctx context.Context, p Prompt) (string, error)
	// Model identifies the backing model, for response provenance.
	Model() string
}

// Redactor scrubs sensitive spans (PII/secret/token) from free text before it
// leaves the process. The WS4b sensitive-data detector (ISI-8513) implements it
// via DetectorRedactor; tests supply a fake.
type Redactor interface {
	// Redact returns value with every sensitive span masked and the number of
	// distinct rules that fired (0 = clean).
	Redact(value string) (string, int)
}

// CardinalitySource supplies the live distinct-value estimate for an attribute,
// used to order the catalog most-expensive-first. The cardinality.Tracker
// implements it; it is optional (nil falls back to the dictionary's stored count).
type CardinalitySource interface {
	Cardinality(attrName string) int64
}

// Request is the control-plane assist input: a natural-language intent plus an
// optional signal-type scope that narrows the catalog handed to the model.
type Request struct {
	Intent      string   `json:"intent"`
	SignalTypes []string `json:"signal_types,omitempty"`
}

// RejectedStep is a proposed step the validate loop refused, with the reason —
// surfaced to the operator so an LLM hallucination is visible, not hidden.
type RejectedStep struct {
	Step   export.PipelineStep `json:"step"`
	Reason string              `json:"reason"`
}

// Response is the disposed result: what was accepted, what was rejected and why,
// the redaction accounting, and the collector config rendered from the surviving
// steps. SafeIntent is the redacted text actually sent to the model.
type Response struct {
	SafeIntent    string                `json:"safe_intent"`
	RedactedSpans int                   `json:"redacted_spans"`
	Model         string                `json:"model"`
	ContextAttrs  int                   `json:"context_attrs"`
	Accepted      []export.PipelineStep `json:"accepted"`
	Rejected      []RejectedStep        `json:"rejected"`
	Config        string                `json:"config"`
}

// Options configures an Engine. Dict and Proposer are required; the rest are
// optional (Redactor off = no scrubbing, which main.go never does; Tracker nil =
// dictionary cardinality; zero bounds take the package defaults).
type Options struct {
	Dict            *dictionary.Dictionary
	Tracker         CardinalitySource
	Proposer        Proposer
	Redactor        Redactor
	MaxContextAttrs int
	MaxSteps        int
}

// Engine orchestrates one assist round: redact -> build metadata catalog ->
// propose -> parse -> dispose -> emit.
type Engine struct {
	dict     *dictionary.Dictionary
	tracker  CardinalitySource
	proposer Proposer
	redactor Redactor
	maxAttrs int
	maxSteps int
}

// NewEngine builds an Engine, applying default bounds for any zero Option.
func NewEngine(opts Options) *Engine {
	e := &Engine{
		dict:     opts.Dict,
		tracker:  opts.Tracker,
		proposer: opts.Proposer,
		redactor: opts.Redactor,
		maxAttrs: opts.MaxContextAttrs,
		maxSteps: opts.MaxSteps,
	}
	if e.maxAttrs <= 0 {
		e.maxAttrs = defaultMaxContextAttrs
	}
	if e.maxSteps <= 0 {
		e.maxSteps = defaultMaxSteps
	}
	return e
}

// Assist runs one propose-then-dispose round. It returns ErrEmptyIntent for a
// blank intent and ErrUnparseable when the model's output cannot be decoded; a
// proposer transport error is wrapped. A successful call always returns a
// Response even when every proposed step was rejected (Config then carries the
// "nothing to transform" fragment).
func (e *Engine) Assist(ctx context.Context, req Request) (Response, error) {
	intent := strings.TrimSpace(req.Intent)
	if intent == "" {
		return Response{}, ErrEmptyIntent
	}

	// 1. Guardrail: scrub PII/secret/token spans from the intent before it leaves
	// the process. A user may paste a real log line; the redactor masks it.
	safe, spans := intent, 0
	if e.redactor != nil {
		safe, spans = e.redactor.Redact(intent)
	}

	// 2. Metadata-only context: observed attribute names/types/signals/cardinality,
	// never values.
	catalog := e.buildCatalog(req.SignalTypes)

	// 3. Propose.
	raw, err := e.proposer.Propose(ctx, Prompt{System: systemPrompt, Intent: safe, Catalog: catalog})
	if err != nil {
		return Response{}, fmt.Errorf("assist: propose: %w", err)
	}

	// 4. Parse the draft.
	spec, err := parseSpec(raw)
	if err != nil {
		return Response{}, err
	}

	// 5. Dispose: validate each step against the observed conventions.
	accepted, rejected := e.dispose(spec, catalog)

	// 6. Emit the collector config from the surviving steps only.
	cfg, err := export.EmitCollectorPipeline(export.PipelineSpec{Steps: accepted})
	if err != nil {
		return Response{}, fmt.Errorf("assist: emit: %w", err)
	}

	return Response{
		SafeIntent:    safe,
		RedactedSpans: spans,
		Model:         e.proposer.Model(),
		ContextAttrs:  len(catalog),
		Accepted:      accepted,
		Rejected:      rejected,
		Config:        cfg,
	}, nil
}

// buildCatalog snapshots the live dictionary into a bounded, metadata-only
// catalog, ordered most-expensive-first (cardinality desc, then name) so the
// highest-value governance candidates survive the MaxContextAttrs cap. An
// optional signal filter narrows it to attributes seen on those signals.
func (e *Engine) buildCatalog(signalFilter []string) []CatalogAttr {
	entries := e.dict.List(nil)
	want := toSet(signalFilter)

	out := make([]CatalogAttr, 0, len(entries))
	for _, en := range entries {
		sigs := signalStrings(en.SignalTypes)
		if len(want) > 0 && !anyIn(sigs, want) {
			continue
		}
		card := en.Cardinality
		if e.tracker != nil {
			if c := e.tracker.Cardinality(en.Name); c > 0 {
				card = c
			}
		}
		out = append(out, CatalogAttr{
			Name:        en.Name,
			Type:        en.Type,
			SignalTypes: sigs,
			Cardinality: card,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Cardinality != out[j].Cardinality {
			return out[i].Cardinality > out[j].Cardinality
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > e.maxAttrs {
		out = out[:e.maxAttrs]
	}
	return out
}

// dispose validates each proposed step against the catalog. A step is rejected
// (with a reason) when its attribute was never observed, its action is unknown,
// or a rename is missing its target; accepted steps have their signal scope
// clamped to the attribute's observed signals. The maxSteps cap bounds how many
// transforms a single draft can contribute, regardless of how many the model
// returned.
func (e *Engine) dispose(spec export.PipelineSpec, catalog []CatalogAttr) ([]export.PipelineStep, []RejectedStep) {
	known := make(map[string]CatalogAttr, len(catalog))
	for _, c := range catalog {
		known[c.Name] = c
	}

	var accepted []export.PipelineStep
	var rejected []RejectedStep
	for _, st := range spec.Steps {
		if strings.TrimSpace(st.Attribute) == "" {
			rejected = append(rejected, RejectedStep{Step: st, Reason: "empty attribute"})
			continue
		}
		cat, ok := known[st.Attribute]
		if !ok {
			rejected = append(rejected, RejectedStep{Step: st, Reason: "unknown attribute (not in observed conventions)"})
			continue
		}
		if !validAction(st.Action) {
			rejected = append(rejected, RejectedStep{Step: st, Reason: fmt.Sprintf("unknown action %q", st.Action)})
			continue
		}
		if st.Action == export.PipelineActionRename && strings.TrimSpace(st.RenameTo) == "" {
			rejected = append(rejected, RejectedStep{Step: st, Reason: "rename requires rename_to"})
			continue
		}
		if len(accepted) >= e.maxSteps {
			rejected = append(rejected, RejectedStep{Step: st, Reason: "exceeds max steps"})
			continue
		}
		// Clamp the step's signal scope to the attribute's observed signals, so we
		// never emit a transform on a signal the attribute was never seen on; an
		// empty or fully-invalid scope defaults to the observed set.
		st.SignalTypes = resolveSignals(st.SignalTypes, cat.SignalTypes)
		accepted = append(accepted, st)
	}
	return accepted, rejected
}

// parseSpec decodes the model's raw output into a PipelineSpec. It tolerates a
// JSON object wrapped in markdown fences or surrounding prose by extracting the
// outermost {...} span. An output with no decodable object is ErrUnparseable.
func parseSpec(raw string) (export.PipelineSpec, error) {
	obj := extractJSONObject(raw)
	if obj == "" {
		return export.PipelineSpec{}, ErrUnparseable
	}
	var spec export.PipelineSpec
	if err := json.Unmarshal([]byte(obj), &spec); err != nil {
		return export.PipelineSpec{}, ErrUnparseable
	}
	return spec, nil
}

// extractJSONObject returns the substring from the first '{' to the last '}'
// (inclusive), or "" when the text contains no brace pair. This is deliberately
// lenient: models wrap JSON in ```json fences or a sentence of preamble, and the
// outer object is what we want.
func extractJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end < 0 || end < start {
		return ""
	}
	return s[start : end+1]
}

// validAction reports whether a is one of the pipeline-action vocabulary values.
func validAction(a string) bool {
	switch a {
	case export.PipelineActionDrop, export.PipelineActionAggregate,
		export.PipelineActionRedact, export.PipelineActionRename, export.PipelineActionFlag:
		return true
	default:
		return false
	}
}

// resolveSignals keeps only the proposed signals that the attribute was actually
// observed on; when the proposal is empty or none survive, it falls back to the
// observed set so the emitter still scopes the transform correctly.
func resolveSignals(proposed, observed []string) []string {
	obs := toSet(observed)
	var out []string
	for _, s := range proposed {
		if obs[s] {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return observed
	}
	return out
}

func signalStrings(sts []dictionary.SignalType) []string {
	out := make([]string, 0, len(sts))
	for _, s := range sts {
		if s != "" {
			out = append(out, string(s))
		}
	}
	return out
}

func toSet(vals []string) map[string]bool {
	if len(vals) == 0 {
		return nil
	}
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		if v != "" {
			m[v] = true
		}
	}
	return m
}

func anyIn(vals []string, set map[string]bool) bool {
	for _, v := range vals {
		if set[v] {
			return true
		}
	}
	return false
}
