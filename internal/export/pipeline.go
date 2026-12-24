package export

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// Pipeline actions mirror the suggest-engine Action vocabulary (WS3). They are
// duplicated as plain strings here so the export package stays free of a
// dependency on internal/suggest — the builder GUI maps a suggestion card's
// action straight onto a PipelineStep.
const (
	PipelineActionDrop      = "drop"
	PipelineActionAggregate = "aggregate"
	PipelineActionRedact    = "redact"
	PipelineActionRename    = "rename"
	// PipelineActionFlag is a human-review marker with no transform; steps that
	// carry it are intentionally skipped by the emitter.
	PipelineActionFlag = "flag"
)

// redactedValue is the placeholder a redact step writes over the attribute value.
const redactedValue = "REDACTED"

// processorName is the single transform processor the builder emits. It is
// namespaced (`transform/semconv`) so it slots into an existing collector config
// without colliding with a user's other transform processors.
const processorName = "transform/semconv"

// signalMapping ties a captured-telemetry signal type to the OTTL context the
// transform processor uses for attribute-level statements and to the collector
// service-pipeline key that must reference the processor.
type signalMapping struct {
	signal   string // dictionary.SignalType value: trace | metric | log
	context  string // OTTL context for attribute statements
	pipeline string // service.pipelines key
}

var signalMappings = []signalMapping{
	{signal: "trace", context: "span", pipeline: "traces"},
	{signal: "metric", context: "datapoint", pipeline: "metrics"},
	{signal: "log", context: "log", pipeline: "logs"},
}

// PipelineStep is one attribute-scoped transform derived from a WS3 suggestion.
// Action is the suggested operation; SignalTypes scopes it to the signals the
// attribute was observed on (empty = all signals). RenameTo is required only for
// a rename action.
type PipelineStep struct {
	Attribute   string   `json:"attribute"`
	Action      string   `json:"action"`
	SignalTypes []string `json:"signal_types,omitempty"`
	RenameTo    string   `json:"rename_to,omitempty"`
}

// PipelineSpec is the builder's Collector-pipeline input: an ordered set of
// attribute transforms over captured conventions. It is deliberately NOT a
// general collector-config model — only the semconv transform processor and the
// pipelines that must reference it are emitted (ISI-8516 scope).
type PipelineSpec struct {
	Steps []PipelineStep `json:"steps"`
}

// collectorConfig is the emitted YAML shape: one transform processor plus the
// service pipelines that reference it. Only populated signals appear.
type collectorConfig struct {
	Processors map[string]transformProcessor `yaml:"processors"`
	Service    serviceConfig                 `yaml:"service"`
}

type transformProcessor struct {
	ErrorMode        string              `yaml:"error_mode"`
	TraceStatements  []contextStatements `yaml:"trace_statements,omitempty"`
	MetricStatements []contextStatements `yaml:"metric_statements,omitempty"`
	LogStatements    []contextStatements `yaml:"log_statements,omitempty"`
}

type contextStatements struct {
	Context    string   `yaml:"context"`
	Statements []string `yaml:"statements"`
}

type serviceConfig struct {
	Pipelines map[string]pipelineConfig `yaml:"pipelines"`
}

type pipelineConfig struct {
	Processors []string `yaml:"processors"`
}

// stmtAccumulator collects OTTL statements for one signal, preserving the input
// order while de-duplicating identical statements (two suggestions may target the
// same attribute on the same signal).
type stmtAccumulator struct {
	order []string
	seen  map[string]bool
}

func (a *stmtAccumulator) add(stmt string) {
	if a.seen == nil {
		a.seen = map[string]bool{}
	}
	if a.seen[stmt] {
		return
	}
	a.seen[stmt] = true
	a.order = append(a.order, stmt)
}

// statementsFor returns the OTTL statement(s) a step contributes to one context.
// It returns nil when the step produces nothing for that context (e.g. a rename
// missing its target, or a flag step).
func statementsFor(step PipelineStep) []string {
	attr := step.Attribute
	switch step.Action {
	case PipelineActionDrop, PipelineActionAggregate:
		// Both collapse the attribute off the signal: drop removes it outright;
		// aggregate removes it as a metric dimension so series fold together. The
		// OTTL is identical — delete the key — the distinction is which context it
		// lands in (handled by the caller's signal scoping).
		return []string{fmt.Sprintf("delete_key(attributes, %q)", attr)}
	case PipelineActionRedact:
		// Mask the value in place rather than dropping the key, so the attribute's
		// presence (and cardinality shape) is preserved while the PII value is not.
		return []string{fmt.Sprintf("set(attributes[%q], %q) where attributes[%q] != nil", attr, redactedValue, attr)}
	case PipelineActionRename:
		if strings.TrimSpace(step.RenameTo) == "" {
			return nil
		}
		// Copy old→new then delete old. The collector has no native rename, so this
		// two-statement form is the canonical OTTL idiom; order matters.
		return []string{
			fmt.Sprintf("set(attributes[%q], attributes[%q]) where attributes[%q] != nil", step.RenameTo, attr, attr),
			fmt.Sprintf("delete_key(attributes, %q)", attr),
		}
	default:
		// flag and any unknown action contribute no transform.
		return nil
	}
}

// signalsFor resolves which signal types a step applies to. An aggregate is
// inherently a metric-dimension operation, so it is pinned to the metric signal
// regardless of the observed set. Otherwise the step's SignalTypes scope it; an
// empty set falls back to all signals (the attribute could ride any of them).
func signalsFor(step PipelineStep) map[string]bool {
	if step.Action == PipelineActionAggregate {
		return map[string]bool{"metric": true}
	}
	out := map[string]bool{}
	for _, s := range step.SignalTypes {
		switch s {
		case "trace", "metric", "log":
			out[s] = true
		}
	}
	if len(out) == 0 {
		return map[string]bool{"trace": true, "metric": true, "log": true}
	}
	return out
}

// EmitCollectorPipeline renders a PipelineSpec to an OpenTelemetry Collector
// config fragment: a single `transform/semconv` processor carrying the OTTL
// statements for each captured-convention transform, plus the service pipelines
// that reference it. Only signals that actually receive a statement are emitted,
// and a pipeline is wired only when its signal has at least one statement.
//
// It returns ("", nil-adjacent error) semantics: when no step produces any
// statement, it returns an empty-but-commented fragment and a nil error so the
// GUI can show "nothing to transform" rather than an error.
func EmitCollectorPipeline(spec PipelineSpec) (string, error) {
	// One accumulator per signal, keyed by signal type.
	acc := map[string]*stmtAccumulator{
		"trace":  {},
		"metric": {},
		"log":    {},
	}

	for _, step := range spec.Steps {
		stmts := statementsFor(step)
		if len(stmts) == 0 {
			continue
		}
		signals := signalsFor(step)
		for sig := range signals {
			for _, st := range stmts {
				acc[sig].add(st)
			}
		}
	}

	proc := transformProcessor{ErrorMode: "ignore"}
	pipelines := map[string]pipelineConfig{}
	for _, m := range signalMappings {
		a := acc[m.signal]
		if len(a.order) == 0 {
			continue
		}
		cs := []contextStatements{{Context: m.context, Statements: a.order}}
		switch m.signal {
		case "trace":
			proc.TraceStatements = cs
		case "metric":
			proc.MetricStatements = cs
		case "log":
			proc.LogStatements = cs
		}
		pipelines[m.pipeline] = pipelineConfig{Processors: []string{processorName}}
	}

	header := "# Generated by semconv-proxy — Weaver/Collector pipeline builder (ISI-8516 WS2).\n" +
		"# Scoped to attribute transforms over captured conventions (drop / aggregate /\n" +
		"# redact / rename). Merge the processor and pipeline refs into your collector\n" +
		"# config; it is not a standalone collector configuration.\n"

	if len(pipelines) == 0 {
		return header + "# No transforms selected — nothing to emit.\n", nil
	}

	cfg := collectorConfig{
		Processors: map[string]transformProcessor{processorName: proc},
		Service:    serviceConfig{Pipelines: pipelines},
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("export: marshal collector pipeline: %w", err)
	}
	return header + string(data), nil
}
