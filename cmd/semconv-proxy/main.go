package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/analysis"
	"github.com/henrikrexed/semconv-proxy/internal/api"
	"github.com/henrikrexed/semconv-proxy/internal/assist"
	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/collapse"
	"github.com/henrikrexed/semconv-proxy/internal/config"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/drift"
	"github.com/henrikrexed/semconv-proxy/internal/enforcement"
	"github.com/henrikrexed/semconv-proxy/internal/export"
	"github.com/henrikrexed/semconv-proxy/internal/exporter"
	"github.com/henrikrexed/semconv-proxy/internal/health"
	"github.com/henrikrexed/semconv-proxy/internal/lifecycle"
	"github.com/henrikrexed/semconv-proxy/internal/metrics"
	"github.com/henrikrexed/semconv-proxy/internal/receiver"
	"github.com/henrikrexed/semconv-proxy/internal/storage"
	"github.com/henrikrexed/semconv-proxy/internal/suggest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

var cfg *config.Config

func main() {
	cmd := &cobra.Command{
		Use:     "semconv-proxy",
		Short:   "Collector Semantic Convention Proxy",
		RunE:    run,
		Version: fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date),
	}

	cfg = config.Default()

	cmd.Flags().StringVar(&cfg.ConfigFile, "config", "", "path to YAML config file")
	cmd.Flags().StringVarP(&cfg.BackendEndpoint, "backend-endpoint", "", cfg.BackendEndpoint, "OTLP backend endpoint (host:port)")
	cmd.Flags().IntVar(&cfg.OTLPHTTPPort, "otlp-http-port", cfg.OTLPHTTPPort, "OTLP/HTTP listen port")
	cmd.Flags().IntVar(&cfg.OTLPGRPCPort, "otlp-grpc-port", cfg.OTLPGRPCPort, "OTLP/gRPC listen port")
	cmd.Flags().IntVar(&cfg.APIPort, "api-port", cfg.APIPort, "REST API listen port")
	cmd.Flags().StringVarP(&cfg.LogLevel, "log-level", "l", cfg.LogLevel, "log level (debug/info/warn/error)")
	cmd.Flags().StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "data directory for Pebble storage")
	cmd.Flags().IntVar(&cfg.RingBufferSize, "ring-buffer-size", cfg.RingBufferSize, "ring buffer capacity")
	cmd.Flags().IntVar(&cfg.WorkerCount, "worker-count", cfg.WorkerCount, "analysis worker count")
	cmd.Flags().IntVar(&cfg.ShardCount, "shard-count", cfg.ShardCount, "dictionary shard count")
	cmd.Flags().IntVar(&cfg.GlobalBudget, "global-budget", cfg.GlobalBudget, "global attribute budget")
	cmd.Flags().IntVar(&cfg.PerAttrCap, "per-attr-cap", cfg.PerAttrCap, "per-attribute cardinality cap")
	cmd.Flags().DurationVar(&cfg.DriftInterval, "drift-interval", cfg.DriftInterval, "drift engine scan interval")
	cmd.Flags().IntVar(&cfg.DriftBufferSize, "drift-buffer-size", cfg.DriftBufferSize, "drift event ring buffer capacity")
	cmd.Flags().Int64Var(&cfg.SuggestHighCardThreshold, "suggest-high-card-threshold", cfg.SuggestHighCardThreshold, "absolute cardinality at which the suggestion engine flags an attribute as high-cardinality")
	cmd.Flags().Float64Var(&cfg.SuggestHighCardUtil, "suggest-high-card-util", cfg.SuggestHighCardUtil, "fraction (0..1) of the per-attribute cap at which the suggestion engine flags high cardinality")
	cmd.Flags().BoolVar(&cfg.CollapseTracking, "collapse-tracking", cfg.CollapseTracking, "enable the observe-only live FD/collapse candidate tracker")
	cmd.Flags().IntVar(&cfg.CollapseSampleEvery, "collapse-sample-every", cfg.CollapseSampleEvery, "feed 1 of every N tasks to the collapse tracker (>=1)")
	cmd.Flags().Int64Var(&cfg.CollapseHighCardThreshold, "collapse-high-card-threshold", cfg.CollapseHighCardThreshold, "cardinality at which an attribute is eligible for collapse pairing")
	cmd.Flags().IntVar(&cfg.CollapseMaxScopes, "collapse-max-scopes", cfg.CollapseMaxScopes, "max distinct (signal,scope) buckets the collapse tracker holds")
	cmd.Flags().IntVar(&cfg.CollapseMaxPairs, "collapse-max-pairs", cfg.CollapseMaxPairs, "global cap on attribute pairs the collapse tracker sketches")
	cmd.Flags().BoolVar(&cfg.BackendInsecure, "backend-insecure", cfg.BackendInsecure, "use insecure connection for backend")
	cmd.Flags().BoolVar(&cfg.Assist.Enabled, "assist-enabled", cfg.Assist.Enabled, "enable the opt-in LLM-assisted pipeline draft endpoint (POST /api/v1/builder/assist)")
	cmd.Flags().StringVar(&cfg.Assist.Endpoint, "assist-endpoint", cfg.Assist.Endpoint, "BYO OpenAI-compatible chat/completions endpoint for assist")
	cmd.Flags().StringVar(&cfg.Assist.Model, "assist-model", cfg.Assist.Model, "model name passed to the assist endpoint")
	cmd.Flags().StringVar(&cfg.Assist.APIKeyEnv, "assist-api-key-env", cfg.Assist.APIKeyEnv, "name of the env var holding the assist endpoint API key")
	cmd.Flags().DurationVar(&cfg.Assist.Timeout, "assist-timeout", cfg.Assist.Timeout, "per-request timeout for an assist LLM call")
	cmd.Flags().IntVar(&cfg.Assist.MaxContextAttrs, "assist-max-context-attrs", cfg.Assist.MaxContextAttrs, "max observed attributes (metadata only) included in an assist prompt")

	// Precedence (lowest to highest): defaults < config file < env < explicit flags,
	// matching docs/getting-started/configuration.md. cobra has already written flag
	// values (incl. defaults) into cfg; the overlays below re-establish that order.
	cobra.OnInitialize(func() {
		if cfg.ConfigFile != "" {
			if err := config.ApplyFile(cfg, cfg.ConfigFile); err != nil {
				fmt.Fprintf(os.Stderr, "warning: error reading config file: %v\n", err)
			}
		}
		if err := config.ApplyEnv(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "warning: error applying environment: %v\n", err)
		}
		if err := config.ApplyFlags(cfg, cmd.Flags()); err != nil {
			fmt.Fprintf(os.Stderr, "warning: error applying flags: %v\n", err)
		}
	})

	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func run(cmd *cobra.Command, args []string) error {
	if err := cfg.Validate(); err != nil {
		return err
	}

	var level slog.Level
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	slog.Info("starting semconv-proxy",
		"backend_endpoint", cfg.BackendEndpoint,
		"http_port", cfg.OTLPHTTPPort,
		"grpc_port", cfg.OTLPGRPCPort,
		"api_port", cfg.APIPort,
	)

	if err := config.EnsureDataDir(cfg.DataDir); err != nil {
		return fmt.Errorf("failed to create data directory: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	registry := prometheus.NewRegistry()
	m := metrics.New(registry)

	healthAgg := health.NewAggregator(logger)
	healthAgg.Register("dictionary")
	healthAgg.Register("receiver")
	healthAgg.Register("api")
	healthAgg.Register("storage")

	dict, err := dictionary.New(&dictionary.Config{
		ShardCount:   cfg.ShardCount,
		GlobalBudget: cfg.GlobalBudget,
		PerAttrCap:   cfg.PerAttrCap,
	}, logger)
	if err != nil {
		return fmt.Errorf("failed to create dictionary: %w", err)
	}

	tracker := cardinality.NewTracker(cfg.GlobalBudget, cfg.PerAttrCap, logger)
	weaverExporter := export.NewWeaverExporter()

	persister, err := storage.NewPersister(
		cfg.DataDir+"/pebble",
		cfg.PersistInterval,
		cfg.PersistBatchSize,
		logger,
	)
	if err != nil {
		return fmt.Errorf("failed to create persister: %w", err)
	}
	persister.Start(ctx)
	persister.SetMetrics(m)

	entries, err := persister.LoadAll()
	if err != nil {
		slog.Warn("failed to load persisted dictionary, starting fresh", "error", err)
	} else {
		for _, entry := range entries {
			dict.Upsert(entry)
		}
		slog.Info("loaded dictionary from storage", "entries", len(entries))
	}
	healthAgg.Update("dictionary", health.StatusOK)
	healthAgg.Update("storage", health.StatusOK)

	ringBuf := analysis.NewRingBuffer(cfg.RingBufferSize)
	extractor := analysis.NewExtractor()
	workerPool := analysis.NewWorkerPoolWithMetrics(cfg.WorkerCount, ringBuf.Channel(), dict, tracker, m, extractor)

	// Observe-only live FD/collapse candidate tracker (ISI-8570). Off unless
	// enabled; when on it feeds sampled records from the hot path and serves the
	// advisory cluster-grouped recommendations at /api/v1/collapse-candidates.
	var collapseTracker *collapse.Tracker
	if cfg.CollapseTracking {
		collapseTracker = collapse.NewTracker(collapse.Config{
			HighCardinalityThreshold: cfg.CollapseHighCardThreshold,
		}, cfg.CollapseMaxScopes, cfg.CollapseMaxPairs)
		workerPool.SetCollapseTracker(collapseTracker, cfg.CollapseSampleEvery)
		logger.Info("collapse tracking enabled",
			"sample_every", cfg.CollapseSampleEvery,
			"high_card_threshold", cfg.CollapseHighCardThreshold,
			"max_scopes", cfg.CollapseMaxScopes,
			"max_pairs", cfg.CollapseMaxPairs)
	}

	workerPool.Start(ctx)

	fwd := exporter.NewWithMetrics(cfg.BackendEndpoint, cfg.BackendInsecure, logger, m)
	recv := receiver.NewWithMetrics(cfg.OTLPHTTPPort, cfg.OTLPGRPCPort, fwd, ringBuf, logger, m)

	// Opt-in enforcement stage (WS4a). When disabled (default) the receiver
	// keeps its transparent raw-bytes fast path and the engine is never built.
	if cfg.Enforcement.Enabled {
		cardPolicy := enforcement.NewCardinalityPolicy(tracker, enforcement.CardinalityPolicyConfig{
			Budgets:       cfg.Enforcement.Cardinality.Budgets,
			DefaultBudget: cfg.Enforcement.Cardinality.DefaultBudget,
			Action:        enforcement.CardinalityAction(cfg.Enforcement.Cardinality.Action),
			SampleRate:    cfg.Enforcement.Cardinality.SampleRate,
		})
		// Cardinality first (drop/sample short-circuits a rogue signal); then the
		// WS4b sensitive-data policy redacts/drops PII/secret/token matches in any
		// signal cardinality lets through.
		policies := []enforcement.Policy{cardPolicy}
		sensitiveEnabled := cfg.Enforcement.SensitiveData.Enabled
		if sensitiveEnabled {
			rules, err := enforcement.BuildRules(cfg.Enforcement.SensitiveData.Actions, cfg.Enforcement.SensitiveData.Disabled)
			if err != nil {
				return fmt.Errorf("enforcement: sensitive-data rules: %w", err)
			}
			policies = append(policies, enforcement.NewSensitivePolicy(rules, m))
		}
		engine := enforcement.NewEngine(enforcement.Options{
			Enabled:      true,
			Mode:         enforcement.Mode(cfg.Enforcement.Mode),
			FailOpen:     cfg.Enforcement.FailOpen,
			Timeout:      cfg.Enforcement.Timeout,
			MaxBodyBytes: cfg.Enforcement.MaxBodyBytes,
		}, enforcementExtractor{extractor}, policies, m, logger)
		recv.SetEnforcer(engine)
		logger.Info("enforcement stage enabled",
			"mode", cfg.Enforcement.Mode,
			"fail_open", cfg.Enforcement.FailOpen,
			"cardinality_action", cfg.Enforcement.Cardinality.Action,
			"sensitive_data", sensitiveEnabled,
			"healthy", engine.Healthy(),
		)
	}

	apiServer := api.NewServer(cfg.APIPort, dict, tracker, weaverExporter, logger, healthAgg, registry, m)
	if collapseTracker != nil {
		apiServer.SetCollapse(collapseTracker)
	}

	// The drift engine reuses the API server's loaded registry so the embedded
	// snapshot isn't parsed twice. It is nil-safe when the registry failed to load.
	driftEngine := drift.NewEngine(dict, apiServer.Registry(), drift.NewEventStore(cfg.DriftBufferSize), logger, m)
	apiServer.SetDrift(driftEngine)

	// The suggestion engine recommends pipeline actions (drop/aggregate/redact/
	// flag/rename) from the same observed telemetry: the dictionary, the live
	// cardinality profile and the shared registry. It is read-only and evaluated
	// on demand by the /api/v1/suggestions endpoint.
	suggestEngine := suggest.NewEngine(dict, apiServer.Registry(), tracker, suggest.Config{
		HighCardinalityThreshold: cfg.SuggestHighCardThreshold,
		HighCardinalityUtilPct:   cfg.SuggestHighCardUtil,
		PerAttrCap:               cfg.PerAttrCap,
	})
	apiServer.SetSuggest(suggestEngine)

	// WS2-ML LLM-assisted pipeline drafts (ISI-8517). Off by default: only wired
	// when an operator opts in and points it at a bring-your-own endpoint. The
	// intent is PII-redacted through the same WS4b sensitive-data ruleset before it
	// leaves the process; prompts carry metadata-only attribute context (no values);
	// the draft is validated against the observed conventions before any config is
	// emitted. Control-plane only — never on the data-plane hot path.
	if cfg.Assist.Enabled {
		redactRules, err := enforcement.BuildRules(nil, nil)
		if err != nil {
			return fmt.Errorf("assist: build redaction rules: %w", err)
		}
		apiKey := os.Getenv(cfg.Assist.APIKeyEnv)
		proposer := assist.NewHTTPProposer(cfg.Assist.Endpoint, cfg.Assist.Model, apiKey, cfg.Assist.Timeout, cfg.Assist.MaxTokens)
		assistEngine := assist.NewEngine(assist.Options{
			Dict:            dict,
			Tracker:         tracker,
			Proposer:        proposer,
			Redactor:        assist.NewDetectorRedactor(enforcement.NewDetector(redactRules)),
			MaxContextAttrs: cfg.Assist.MaxContextAttrs,
			MaxSteps:        cfg.Assist.MaxSteps,
		})
		apiServer.SetAssist(assistEngine)
		logger.Info("LLM assist enabled",
			"endpoint", cfg.Assist.Endpoint,
			"model", cfg.Assist.Model,
			"api_key_present", apiKey != "",
			"max_context_attrs", cfg.Assist.MaxContextAttrs,
		)
	}

	coordinator := lifecycle.NewCoordinator(logger, cfg.ShutdownTimeout)

	coordinator.Add(&lifecycleFunc{
		startFn: func(ctx context.Context) error { return nil },
		stopFn: func(ctx context.Context) error {
			entries := dict.List(nil)
			for _, e := range entries {
				persister.Enqueue(e)
			}
			persister.Stop()
			return nil
		},
	})

	coordinator.Add(&lifecycleFunc{
		startFn: func(ctx context.Context) error {
			err := recv.Start(ctx)
			if err != nil {
				return err
			}
			healthAgg.Update("receiver", health.StatusOK)
			return nil
		},
		stopFn: func(ctx context.Context) error {
			healthAgg.Update("receiver", health.StatusDegraded)
			return recv.Stop(ctx)
		},
	})

	coordinator.Add(&lifecycleFunc{
		startFn: func(ctx context.Context) error { return nil },
		stopFn: func(ctx context.Context) error {
			workerPool.Stop()
			return nil
		},
	})

	coordinator.Add(&lifecycleFunc{
		startFn: func(ctx context.Context) error {
			err := apiServer.Start(ctx)
			if err != nil {
				return err
			}
			healthAgg.Update("api", health.StatusOK)
			return nil
		},
		stopFn: func(ctx context.Context) error {
			healthAgg.Update("api", health.StatusDegraded)
			apiServer.Stop(ctx)
			return nil
		},
	})

	if err := coordinator.StartAll(ctx); err != nil {
		slog.Error("failed to start components", "error", err)
		cancel()
		coordinator.StopAll(context.Background())
		return err
	}

	go startTTLSweeper(ctx, dict, persister, cfg, m)
	go startMetricsUpdater(ctx, dict, tracker, ringBuf, m)
	go startDriftScanner(ctx, driftEngine, cfg)

	slog.Info("semconv-proxy started successfully")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	for {
		select {
		case <-ctx.Done():
			goto shutdown
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				slog.Info("received SIGHUP, reloading config")
				if cfg.ConfigFile != "" {
					reloaded := *cfg
					if err := config.ApplyFile(&reloaded, cfg.ConfigFile); err != nil {
						slog.Error("failed to reload config", "error", err)
					} else {
						_ = config.ApplyEnv(&reloaded)
						_ = config.ApplyFlags(&reloaded, cmd.Flags())
						applyMutableConfig(&reloaded)
					}
				}
				continue
			}
			slog.Info("received signal, shutting down", "signal", sig)
			goto shutdown
		}
	}

shutdown:
	cancel()
	coordinator.StopAll(context.Background())

	slog.Info("semconv-proxy stopped")
	return nil
}

// enforcementExtractor adapts the analysis extractor to the enforcement
// Extractor interface, reusing the same OTLP decode the analysis path uses so
// enforcement sees exactly the attributes the proxy observes.
type enforcementExtractor struct {
	e *analysis.Extractor
}

func (a enforcementExtractor) Attributes(sig enforcement.SignalType, data []byte) ([]enforcement.Attribute, error) {
	res, err := a.e.ExtractFromData(string(sig), data)
	if err != nil {
		return nil, err
	}
	attrs := make([]enforcement.Attribute, 0, len(res.CardinalityAttrs))
	for _, ea := range res.CardinalityAttrs {
		attrs = append(attrs, enforcement.Attribute{Name: ea.Name, Value: ea.Value, Type: ea.Type})
	}
	return attrs, nil
}

type lifecycleFunc struct {
	startFn func(ctx context.Context) error
	stopFn  func(ctx context.Context) error
}

func (l lifecycleFunc) Start(ctx context.Context) error {
	return l.startFn(ctx)
}

func (l lifecycleFunc) Stop(ctx context.Context) error {
	return l.stopFn(ctx)
}

func applyMutableConfig(reloaded *config.Config) {
	if lvl := reloaded.LogLevel; lvl != "" && lvl != cfg.LogLevel {
		var level slog.Level
		switch lvl {
		case "debug":
			level = slog.LevelDebug
		case "info":
			level = slog.LevelInfo
		case "warn":
			level = slog.LevelWarn
		case "error":
			level = slog.LevelError
		default:
			return
		}
		cfg.LogLevel = lvl
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
		slog.Info("applied config reload", "log_level", lvl)
	}

	if d := reloaded.TTLStale; d > 0 && d != cfg.TTLStale {
		slog.Info("applied config reload", "ttl_stale", d)
		cfg.TTLStale = d
	}
	if d := reloaded.TTLPurge; d > 0 && d != cfg.TTLPurge {
		slog.Info("applied config reload", "ttl_purge", d)
		cfg.TTLPurge = d
	}
}

func startTTLSweeper(ctx context.Context, dict *dictionary.Dictionary, persister *storage.Persister, cfg *config.Config, m *metrics.Metrics) {
	sweepInterval := cfg.TTLStale / 2
	if sweepInterval < time.Minute {
		sweepInterval = time.Minute
	}
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			staleCount := dict.MarkStale(now, cfg.TTLStale)
			purgedCount, purgedNames := dict.PurgeExpired(now, cfg.TTLPurge)
			if staleCount > 0 || purgedCount > 0 {
				slog.Info("ttl sweep completed", "stale", staleCount, "purged", purgedCount)
				if m != nil {
					m.DictionaryAttributesRemoved.Add(float64(purgedCount))
				}
			}
			if len(purgedNames) > 0 && persister != nil {
				for _, name := range purgedNames {
					persister.DeleteByName(name)
				}
			}
		}
	}
}

// startDriftScanner seeds the drift baseline from whatever the dictionary holds
// at startup (restored from disk or already observed), then rescans on each
// interval. The seed scan classifies and records state silently so the first
// interval reports genuine change rather than the startup snapshot.
func startDriftScanner(ctx context.Context, engine *drift.Engine, cfg *config.Config) {
	interval := cfg.DriftInterval
	if interval <= 0 {
		interval = time.Minute
	}

	engine.Scan(time.Now())

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			engine.Scan(now)
		}
	}
}

func startMetricsUpdater(ctx context.Context, dict *dictionary.Dictionary, tracker *cardinality.Tracker, rb *analysis.RingBuffer, m *metrics.Metrics) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	var prevDropped int64

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.DictionaryEntries.Set(float64(dict.Count()))
			m.PipelineRingBufferSize.Set(float64(rb.Len()))
			m.PipelineLag.Set(float64(rb.Len()))

			curDropped := rb.Dropped()
			if delta := curDropped - prevDropped; delta > 0 {
				m.PipelineDrops.Add(float64(delta))
			}
			prevDropped = curDropped

			used, _, pct := tracker.GlobalUtilization()
			m.CardinalityBudgetUtil.Set(pct)
			m.CardinalityHighAttrs.Set(float64(len(tracker.HighCardinality(int64(cfg.PerAttrCap)))))
			slog.Debug("cardinality budget", "used", used, "utilization_pct", pct)
		}
	}
}
