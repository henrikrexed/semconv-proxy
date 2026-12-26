package api

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/assist"
	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/collapse"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/drift"
	"github.com/henrikrexed/semconv-proxy/internal/export"
	"github.com/henrikrexed/semconv-proxy/internal/health"
	"github.com/henrikrexed/semconv-proxy/internal/metrics"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
	"github.com/henrikrexed/semconv-proxy/internal/suggest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Server struct {
	httpServer *http.Server
	dict       *dictionary.Dictionary
	tracker    *cardinality.Tracker
	exporter   *export.WeaverExporter
	logger     *slog.Logger
	healthAgg  *health.Aggregator
	m          *metrics.Metrics
	semconv    *semconv.Registry
	drift      *drift.Engine
	suggest    *suggest.Engine
	collapse   CollapseProvider
	assist     AssistProvider
	ready      bool

	// weaverBin is the resolved weaver binary for the in-proxy validation loop,
	// memoized on first use via weaverOnce. An empty string means validation is
	// gated off (no binary available) and /builder/validate returns 503.
	weaverOnce sync.Once
	weaverBin  string
}

// weaverBinary resolves and memoizes the weaver binary path. Resolution (env /
// PATH / bundled walk-up) runs once; subsequent calls return the cached value.
func (s *Server) weaverBinary() string {
	s.weaverOnce.Do(func() {
		s.weaverBin = export.LocateWeaver()
	})
	return s.weaverBin
}

func NewServer(port int, dict *dictionary.Dictionary, tracker *cardinality.Tracker, exporter *export.WeaverExporter, logger *slog.Logger, healthAgg *health.Aggregator, registry *prometheus.Registry, m *metrics.Metrics) *Server {
	s := &Server{
		dict:      dict,
		tracker:   tracker,
		exporter:  exporter,
		logger:    logger,
		healthAgg: healthAgg,
		m:         m,
	}

	// Load the embedded official semantic-convention snapshot. A failure here is
	// non-fatal: the community endpoints return 503 and the rest of the proxy
	// keeps serving.
	if reg, err := semconv.Load(); err != nil {
		logger.Error("failed to load embedded semconv registry", "error", err)
	} else {
		s.semconv = reg
		logger.Info("loaded semconv registry", "items", reg.Len(), "source", reg.URL())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/dictionary", s.handleDictionary)
	mux.HandleFunc("/api/v1/dictionary/", s.handleDictionaryEntry)
	mux.HandleFunc("/api/v1/cardinality", s.handleCardinality)
	mux.HandleFunc("/api/v1/export", s.handleExport)
	mux.HandleFunc("/api/v1/semconv/community", s.handleCommunitySearch)
	mux.HandleFunc("/api/v1/semconv/community/", s.handleCommunityEntry)
	mux.HandleFunc("/api/v1/semconv/compare", s.handleCompare)
	mux.HandleFunc("/api/v1/drift/events", s.handleDriftEvents)
	mux.HandleFunc("/api/v1/suggestions", s.handleSuggestions)
	mux.HandleFunc("/api/v1/collapse-candidates", s.handleCollapseCandidates)
	mux.HandleFunc("/api/v1/builder/seed", s.handleBuilderSeed)
	mux.HandleFunc("/api/v1/builder/generate", s.handleBuilderGenerate)
	mux.HandleFunc("/api/v1/builder/policy-templates", s.handleBuilderPolicyTemplates)
	mux.HandleFunc("/api/v1/builder/export.zip", s.handleBuilderExportZip)
	mux.HandleFunc("/api/v1/builder/pipeline", s.handleBuilderPipeline)
	mux.HandleFunc("/api/v1/builder/validate", s.handleBuilderValidate)
	mux.HandleFunc("/api/v1/builder/assist", s.handleBuilderAssist)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.Handle("/", uiHandler())

	var handler http.Handler = mux
	handler = loggingMiddleware(logger)(handler)
	handler = metricsMiddleware(s.m)(handler)
	handler = recoveryMiddleware(logger)(handler)

	s.httpServer = &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: handler,
	}
	return s
}

func (s *Server) SetMetrics(m *metrics.Metrics) {
	s.m = m
}

// Registry returns the loaded semantic-convention registry (nil if it failed to
// load), so callers can share the single loaded copy — e.g. to build the drift
// engine without loading the embedded snapshot twice.
func (s *Server) Registry() *semconv.Registry {
	return s.semconv
}

// SetDrift wires the drift engine whose event history the drift endpoint serves.
func (s *Server) SetDrift(engine *drift.Engine) {
	s.drift = engine
}

// SetSuggest wires the heuristic suggestion engine the suggestions endpoint
// evaluates on demand.
func (s *Server) SetSuggest(engine *suggest.Engine) {
	s.suggest = engine
}

// CollapseProvider supplies the current advisory cluster-grouped collapse
// recommendations observed over live traffic. The live FD candidate tracker
// (ISI-8570, collapse.Tracker) implements this; the collapse-candidates handler
// stays source-agnostic so the API + GUI can ship and be tested against any
// provider.
// Implementations must be safe for concurrent use — the handler reads from
// request goroutines.
type CollapseProvider interface {
	// CollapseRecommendations returns the grouped advisory recommendations
	// (one card per scope-cluster), already ordered most-confident first.
	CollapseRecommendations() []collapse.ClusterRecommendation
}

// SetCollapse wires the live FD collapse-candidate tracker whose grouped
// recommendations the collapse-candidates endpoint serves. Leaving it unset
// makes the endpoint return 503 (the detector isn't running) — the same posture
// as the suggestions endpoint before the suggest engine is wired.
func (s *Server) SetCollapse(p CollapseProvider) {
	s.collapse = p
}

// AssistProvider turns a natural-language intent into a validated draft pipeline
// (WS2-ML, ISI-8517). The assist.Engine implements it; the handler stays
// source-agnostic so it can be tested against a fake. Leaving it unset makes
// /builder/assist return 503 — the feature is off by default.
// Implementations must be safe for concurrent use (handler reads from request
// goroutines).
type AssistProvider interface {
	Assist(ctx context.Context, req assist.Request) (assist.Response, error)
}

// SetAssist wires the opt-in LLM assist engine the /builder/assist endpoint uses.
func (s *Server) SetAssist(p AssistProvider) {
	s.assist = p
}

func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.httpServer.Addr)
	if err != nil {
		return fmt.Errorf("api: listen: %w", err)
	}
	s.ready = true
	go func() {
		s.logger.Info("API server listening", "addr", s.httpServer.Addr)
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Error("API server error", "error", err)
		}
	}()
	return nil
}

func (s *Server) Stop(ctx context.Context) {
	s.ready = false
	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = s.httpServer.Shutdown(shutdownCtx)
}

func (s *Server) SetReady(ready bool) {
	s.ready = ready
}
