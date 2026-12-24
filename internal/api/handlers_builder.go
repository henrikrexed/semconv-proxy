package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/export"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
)

// validateTimeout bounds a single in-proxy `weaver registry check` run so a
// pathological registry cannot wedge the request.
const validateTimeout = 30 * time.Second

// isVersionedSchemaURL enforces §10.1: schema_url MUST be a versioned OTel schema
// URL (http[s]://server[:port]/path/<version>). The check is intentionally
// lenient — it requires an http(s) scheme, a host, and a trailing path segment
// that looks like a version (contains a digit).
func isVersionedSchemaURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	p := strings.Trim(u.Path, "/")
	if p == "" {
		return false
	}
	seg := p
	if i := strings.LastIndex(p, "/"); i >= 0 {
		seg = p[i+1:]
	}
	return strings.ContainsAny(seg, "0123456789")
}

// decodeBuilderState decodes an export.BuilderState from the request body and
// applies the §10 validation shared by /generate, /export.zip and /validate. On
// any failure it writes the appropriate error response and returns ok=false so
// the caller can stop.
func (s *Server) decodeBuilderState(w http.ResponseWriter, r *http.Request) (export.BuilderState, bool) {
	var state export.BuilderState
	if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "BAD_REQUEST")
		return state, false
	}

	if state.Manifest.SchemaURL == "" {
		writeError(w, http.StatusBadRequest, "manifest.schema_url is required", "BAD_REQUEST")
		return state, false
	}
	if !isVersionedSchemaURL(state.Manifest.SchemaURL) {
		writeError(w, http.StatusBadRequest, "manifest.schema_url must be a versioned OTel schema URL (e.g. https://host/path/1.2.3)", "BAD_REQUEST")
		return state, false
	}
	if len(state.Manifest.Dependencies) > 1 {
		writeError(w, http.StatusBadRequest, "manifest.dependencies allows at most one entry (weaver v0.23, weaver#604)", "BAD_REQUEST")
		return state, false
	}
	if state.Config != nil {
		for _, f := range state.Config.FindingFilters {
			if f.MinLevel != "" && !export.ValidFindingLevel(f.MinLevel) {
				writeError(w, http.StatusBadRequest, "config.finding_filters min_level must be one of information|improvement|violation", "BAD_REQUEST")
				return state, false
			}
		}
	}
	return state, true
}

// decodeAndGenerate decodes and validates a BuilderState, then returns the
// generated file set using the pinned OTel default dependency. On any failure it
// writes the error response and returns ok=false.
func (s *Server) decodeAndGenerate(w http.ResponseWriter, r *http.Request) (map[string]string, bool) {
	state, ok := s.decodeBuilderState(w, r)
	if !ok {
		return nil, false
	}

	var defaultDep *export.DependencySpec
	if s.semconv != nil {
		dep := export.DefaultOTelDependency(s.semconv.URL())
		defaultDep = &dep
	}

	files, err := s.exporter.Generate(state, defaultDep)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generation failed", "GENERATE_ERROR")
		return nil, false
	}
	return files, true
}

// handleBuilderGenerate turns posted builder state into a Weaver registry file
// set (path -> content).
//
//	POST /api/v1/builder/generate
//
// The body is an export.BuilderState. schema_url on the manifest is required.
// When the state declares no dependencies, the pinned OTel dependency derived
// from the embedded registry is injected as the default.
func (s *Server) handleBuilderGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	files, ok := s.decodeAndGenerate(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"files": files,
	})
}

// handleBuilderExportZip bundles the generated registry file set into a single
// downloadable archive whose entries unpack to a directory that passes
// `weaver registry check -r <dir>`.
//
//	POST /api/v1/builder/export.zip
//
// The body is the same export.BuilderState as /generate. (The asset is named
// `export.zip` per the design surface; it is served over POST because the full
// builder state cannot be carried in a GET.)
func (s *Server) handleBuilderExportZip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	files, ok := s.decodeAndGenerate(w, r)
	if !ok {
		return
	}
	archive, err := export.BundleZip(files)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "bundling failed", "BUNDLE_ERROR")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="registry.zip"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(archive)
}

// handleBuilderPipeline turns a posted pipeline spec (a set of attribute
// transforms derived from WS3 suggestions) into an OpenTelemetry Collector config
// fragment — the semconv transform processor plus the pipelines that reference
// it (ISI-8516 WS2). This is the "configure a pipeline over captured conventions"
// surface: no hand-written YAML, scoped to drop/aggregate/redact/rename.
//
//	POST /api/v1/builder/pipeline
//
// Body is an export.PipelineSpec. The response carries the rendered YAML plus a
// suggested filename for client-side download.
func (s *Server) handleBuilderPipeline(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	var spec export.PipelineSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "BAD_REQUEST")
		return
	}
	config, err := export.EmitCollectorPipeline(spec)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "pipeline generation failed", "PIPELINE_ERROR")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"config":   config,
		"filename": "semconv-pipeline.yaml",
	})
}

// handleBuilderValidate runs the in-proxy validation loop: it generates the
// registry from the posted builder state (hermetically — no remote dependency
// clone) and runs `weaver registry check` against it, returning the diagnostics
// so the UI can show whether the assets the user is about to commit pass.
//
//	POST /api/v1/builder/validate
//
// The loop is gated on the weaver binary being available (WEAVER_BIN / PATH /
// bundled). When it is not, the endpoint returns 503 with WEAVER_UNAVAILABLE so
// the GUI can degrade gracefully — the generate/download paths still work without
// it (design §6).
func (s *Server) handleBuilderValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	binary := s.weaverBinary()
	if binary == "" {
		writeError(w, http.StatusServiceUnavailable, "in-proxy validation is not enabled (weaver binary unavailable); set WEAVER_BIN or install weaver to use it", "WEAVER_UNAVAILABLE")
		return
	}

	state, ok := s.decodeBuilderState(w, r)
	if !ok {
		return
	}

	// Generate with a nil default dependency so the check stays hermetic: weaver
	// does not clone the pinned OTel registry into its cache for a validation run.
	files, err := s.exporter.Generate(state, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generation failed", "GENERATE_ERROR")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), validateTimeout)
	defer cancel()

	result, err := export.RunWeaverCheck(ctx, binary, files)
	if err != nil {
		s.logger.Error("weaver validation run failed", "error", err)
		writeError(w, http.StatusInternalServerError, "validation run failed", "VALIDATE_ERROR")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleBuilderPolicyTemplates serves the static, proxy-versioned policy check
// catalog that drives the Checks UI.
//
//	GET /api/v1/builder/policy-templates
//
// Each template carries its parameter schema and its Weaver stage (rego package);
// the UI renders a form per template and the emitter (POST /builder/generate)
// turns the filled form into a `policies/<name>.rego` file.
func (s *Server) handleBuilderPolicyTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"templates": export.PolicyCatalog(),
	})
}

// seedAttribute is one discovered attribute shaped for the Definitions table. It
// carries both the editable authoring fields (pre-filled from the observed
// telemetry and, when matched, the official registry) and the community
// cross-reference state that drives the table's status chip.
type seedAttribute struct {
	ID           string                  `json:"id"`
	Namespace    string                  `json:"namespace"`
	Type         string                  `json:"type"` // pre-fill = observed dictionary type
	ObservedType string                  `json:"observed_type"`
	CrossRef     string                  `json:"cross_ref"` // matched | type-mismatch | deprecated | not-in-registry
	SignalTypes  []dictionary.SignalType `json:"signal_types"`
	Cardinality  int64                   `json:"cardinality"`
	RegistryKey  string                  `json:"registry_key,omitempty"`
	RegistryType string                  `json:"registry_type,omitempty"`
	// Suggested enrichment, surfaced from the registry when the attribute matched
	// so the user can accept the official wording instead of typing it.
	Brief            string               `json:"brief,omitempty"`
	Stability        string               `json:"stability,omitempty"`
	RequirementLevel string               `json:"requirement_level,omitempty"`
	Examples         []string             `json:"examples,omitempty"`
	Deprecation      *semconv.Deprecation `json:"deprecation,omitempty"`
}

// handleBuilderSeed seeds the Definitions-table state from the live dictionary,
// cross-referenced against the embedded official registry.
//
//	GET /api/v1/builder/seed?q=&limit=
//
// Each observed attribute is returned with its type pre-filled from the observed
// telemetry type and tagged with its community cross-ref bucket (matched /
// type-mismatch / deprecated / not-in-registry), reusing the Phase 1 compare
// classification. For matched attributes, the official brief/stability/
// requirement-level/examples are surfaced as suggested enrichment.
func (s *Server) handleBuilderSeed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	if s.semconv == nil {
		writeError(w, http.StatusServiceUnavailable, "semconv registry unavailable", "REGISTRY_UNAVAILABLE")
		return
	}
	if s.dict == nil {
		writeError(w, http.StatusServiceUnavailable, "dictionary unavailable", "DICTIONARY_UNAVAILABLE")
		return
	}

	q := r.URL.Query()
	limit := parseIntDefault(q.Get("limit"), 500, 2000)

	entries := s.dict.List(&dictionary.Filter{Pattern: q.Get("q")})

	// Collect the distinct signal types observed across the full result set
	// (before the row limit) so the Config tab's finding-filter signal_type
	// dropdown is sourced from the user's known signals (S4 acceptance).
	knownSignals := distinctSignalTypes(entries)

	attrs := make([]seedAttribute, 0, len(entries))
	for _, e := range entries {
		if len(attrs) >= limit {
			break
		}
		class, regItem, found := s.classifyAttribute(e)

		card := e.Cardinality
		if s.tracker != nil {
			card = s.tracker.Cardinality(e.Name)
		}

		a := seedAttribute{
			ID:           e.Name,
			Namespace:    namespaceFromAttr(e.Name),
			Type:         firstNonEmpty(e.Type, defaultAttributeTypeSeed),
			ObservedType: e.Type,
			CrossRef:     class,
			SignalTypes:  e.SignalTypes,
			Cardinality:  card,
		}
		if found {
			a.RegistryKey = regItem.Key
			a.RegistryType = regItem.ValueType
			a.Brief = regItem.Brief
			a.Stability = regItem.Stability
			a.RequirementLevel = regItem.Requirement
			a.Examples = regItem.Examples
			a.Deprecation = regItem.Deprecated
		}
		attrs = append(attrs, a)
	}

	var defaultDep *export.DependencySpec
	if s.semconv != nil {
		dep := export.DefaultOTelDependency(s.semconv.URL())
		defaultDep = &dep
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"total":              len(entries),
		"limit":              limit,
		"attributes":         attrs,
		"default_dependency": defaultDep,
		"known_signal_types": knownSignals,
	})
}

// distinctSignalTypes returns the unique signal types across the entries,
// preserving first-seen order so the dropdown is stable.
func distinctSignalTypes(entries []*dictionary.AttributeEntry) []dictionary.SignalType {
	seen := make(map[dictionary.SignalType]bool)
	out := make([]dictionary.SignalType, 0, 3)
	for _, e := range entries {
		for _, st := range e.SignalTypes {
			if st != "" && !seen[st] {
				seen[st] = true
				out = append(out, st)
			}
		}
	}
	return out
}

const defaultAttributeTypeSeed = "string"

// namespaceFromAttr returns the leading dotted segment of an attribute name as
// its suggested namespace (e.g. "http.request.method" -> "http"), falling back
// to "custom" for un-namespaced names.
func namespaceFromAttr(name string) string {
	if i := strings.IndexByte(name, '.'); i >= 0 && i > 0 {
		return name[:i]
	}
	return "custom"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
