//go:build !docker

// Package integration — WS5 acceptance suite (ISI-8518).
//
// This file is the end-to-end acceptance demo that proves the whole SemConv
// Proxy phase as a single, hermetic, CI-runnable Go test. It wires the real
// stack — OTLP receiver -> opt-in enforcement engine -> forwarder -> backend —
// with the REAL policies (cardinality + sensitive-data) and the REAL analysis
// extractor, then asserts each of the five acceptance criteria from the issue:
//
//	AC1  The live convention dictionary the GUI renders is populated from traffic
//	     (GET /api/v1/dictionary surfaces attributes as signals flow).
//	AC2  A Weaver pipeline is configured in the builder (POST /api/v1/builder/
//	     pipeline) and validated in-proxy (POST /api/v1/builder/validate) — with
//	     the documented degraded contract when the weaver binary is absent.
//	AC3  A high-cardinality attribute is caught (dropped) before the backend and
//	     the enforcement_actions_total metric records it.
//	AC4  A PII-bearing log is redacted before the backend (the email never
//	     reaches it) and sensitive_detections_total records it.
//	AC5  The transparent default still forwards every signal unmodified — PII and
//	     high-cardinality attributes included — proving fail-open by default.
//
// A hot-path load test (TestAcceptance_EnforcementBudget) guards the enforcement
// evaluation budget from the WS0 design (pass p99 ≤ 1ms target).
package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/analysis"
	"github.com/henrikrexed/semconv-proxy/internal/api"
	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/enforcement"
	"github.com/henrikrexed/semconv-proxy/internal/export"
	"github.com/henrikrexed/semconv-proxy/internal/exporter"
	"github.com/henrikrexed/semconv-proxy/internal/health"
	"github.com/henrikrexed/semconv-proxy/internal/metrics"
	"github.com/henrikrexed/semconv-proxy/internal/receiver"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
)

// rogueAttr is the attribute the acceptance scenario pushes over its cardinality
// budget so the cardinality policy flags any signal carrying it.
const rogueAttr = "http.target"

// piiEmail is the PII token embedded in the log-redaction scenario. It must
// never appear in a payload forwarded to the backend when enforcement is on.
const piiEmail = "alice@secret.example.com"

// --- capturing backend -------------------------------------------------------

// captureBackend is the mock OTLP backend. It records every forwarded body per
// signal path so the acceptance assertions can inspect exactly what crossed the
// proxy boundary.
type captureBackend struct {
	mu     sync.Mutex
	bodies map[string][][]byte
}

func newCaptureBackend() *captureBackend {
	return &captureBackend{bodies: make(map[string][][]byte)}
}

func (c *captureBackend) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies[r.URL.Path] = append(c.bodies[r.URL.Path], body)
		c.mu.Unlock()
		switch r.URL.Path {
		case "/v1/metrics":
			resp, _ := pmetricotlp.NewExportResponse().MarshalProto()
			_, _ = w.Write(resp)
		case "/v1/traces":
			resp, _ := ptraceotlp.NewExportResponse().MarshalProto()
			_, _ = w.Write(resp)
		case "/v1/logs":
			resp, _ := plogotlp.NewExportResponse().MarshalProto()
			_, _ = w.Write(resp)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}
}

func (c *captureBackend) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies[path])
}

func (c *captureBackend) bodiesFor(path string) [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]byte, len(c.bodies[path]))
	copy(out, c.bodies[path])
	return out
}

// --- real extractor adapter --------------------------------------------------

// acceptExtractor adapts the production analysis extractor to the enforcement
// Extractor interface, exactly as cmd/semconv-proxy/main.go does, so the
// acceptance test enforces over the same attributes the proxy observes.
type acceptExtractor struct{ e *analysis.Extractor }

func (a acceptExtractor) Attributes(sig enforcement.SignalType, data []byte) ([]enforcement.Attribute, error) {
	res, err := a.e.ExtractFromData(string(sig), data)
	if err != nil {
		return nil, err
	}
	out := make([]enforcement.Attribute, 0, len(res.CardinalityAttrs))
	for _, ea := range res.CardinalityAttrs {
		out = append(out, enforcement.Attribute{Name: ea.Name, Value: ea.Value, Type: ea.Type})
	}
	return out, nil
}

// --- environment -------------------------------------------------------------

type acceptEnv struct {
	httpBase string // http://127.0.0.1:<otlp-http-port>
	apiBase  string // http://127.0.0.1:<api-port>
	backend  *captureBackend
	dict     *dictionary.Dictionary
	tracker  *cardinality.Tracker
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("freePort: unexpected addr type %T", l.Addr())
	}
	_ = l.Close()
	return addr.Port
}

// setupAcceptance builds the full stack. When enforce is true the opt-in
// enforcement engine is installed with the real cardinality + sensitive
// policies in enforce mode; when false the proxy runs in its transparent
// default (no enforcer), which is what AC5 exercises.
func setupAcceptance(t *testing.T, enforce bool) *acceptEnv {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	backend := newCaptureBackend()
	ts := httptest.NewServer(backend.handler())
	t.Cleanup(ts.Close)

	registry := prometheus.NewRegistry()
	m := metrics.New(registry)
	fwd := exporter.NewWithMetrics(ts.URL[len("http://"):], true, logger, m)

	dict, _ := dictionary.New(&dictionary.Config{
		ShardCount:   4,
		GlobalBudget: 100000,
		PerAttrCap:   100000,
	}, logger)
	tracker := cardinality.NewTracker(100000, 100000, logger)
	extractor := analysis.NewExtractor()

	buf := analysis.NewRingBuffer(10000)
	wp := analysis.NewWorkerPoolWithMetrics(4, buf.Channel(), dict, tracker, m, extractor)
	ctx, cancel := context.WithCancel(context.Background())
	wp.Start(ctx)

	httpPort := freePort(t)
	grpcPort := freePort(t)
	apiPort := freePort(t)

	recv := receiver.NewWithMetrics(httpPort, grpcPort, fwd, buf, logger, m)

	if enforce {
		// Push rogueAttr well past its budget so any signal carrying it is rogue
		// deterministically — no warmup race.
		for i := 0; i < 2000; i++ {
			tracker.TrackValue(rogueAttr, fmt.Sprintf("value-%d", i))
		}
		cardPolicy := enforcement.NewCardinalityPolicy(tracker, enforcement.CardinalityPolicyConfig{
			Budgets: map[string]int64{rogueAttr: 500},
			Action:  enforcement.CardinalityDrop,
		})
		rules, err := enforcement.BuildRules(map[string]string{"pii.email": "redact"}, nil)
		if err != nil {
			t.Fatalf("BuildRules: %v", err)
		}
		sensPolicy := enforcement.NewSensitivePolicy(rules, m)
		engine := enforcement.NewEngine(
			enforcement.Options{Enabled: true, Mode: enforcement.ModeEnforce, FailOpen: true},
			acceptExtractor{extractor},
			[]enforcement.Policy{cardPolicy, sensPolicy},
			m, logger,
		)
		recv.SetEnforcer(engine)
	}

	healthAgg := health.NewAggregator(logger)
	healthAgg.Register("receiver")
	healthAgg.Update("receiver", health.StatusOK)
	weaverExporter := export.NewWeaverExporter()
	apiServer := api.NewServer(apiPort, dict, tracker, weaverExporter, logger, healthAgg, registry, m)

	if err := recv.Start(ctx); err != nil {
		t.Fatalf("receiver start: %v", err)
	}
	if err := apiServer.Start(ctx); err != nil {
		t.Fatalf("api start: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		wp.Stop()
		_ = recv.Stop(context.Background())
		apiServer.Stop(context.Background())
	})

	return &acceptEnv{
		httpBase: fmt.Sprintf("http://127.0.0.1:%d", httpPort),
		apiBase:  fmt.Sprintf("http://127.0.0.1:%d", apiPort),
		backend:  backend,
		dict:     dict,
		tracker:  tracker,
	}
}

// --- OTLP payload builders ---------------------------------------------------

func traceWithAttr(name, val string) []byte {
	tr := ptrace.NewTraces()
	span := tr.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName("GET /checkout")
	if name != "" {
		span.Attributes().PutStr(name, val)
	}
	b, _ := ptraceotlp.NewExportRequestFromTraces(tr).MarshalProto()
	return b
}

func metricWithAttr(metricName, attr, val string) []byte {
	md := pmetric.NewMetrics()
	met := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	met.SetName(metricName)
	dp := met.SetEmptySum().DataPoints().AppendEmpty()
	dp.SetIntValue(1)
	if attr != "" {
		dp.Attributes().PutStr(attr, val)
	}
	b, _ := pmetricotlp.NewExportRequestFromMetrics(md).MarshalProto()
	return b
}

func logWithBody(body string, attrs map[string]string) []byte {
	lg := plog.NewLogs()
	rec := lg.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
	rec.Body().SetStr(body)
	for k, v := range attrs {
		rec.Attributes().PutStr(k, v)
	}
	b, _ := plogotlp.NewExportRequestFromLogs(lg).MarshalProto()
	return b
}

// --- HTTP helpers ------------------------------------------------------------

func postOTLP(t *testing.T, base, path string, body []byte) int {
	t.Helper()
	resp, err := http.Post(base+path, "application/x-protobuf", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func getBody(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func postJSON(t *testing.T, url, jsonBody string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(jsonBody))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func logBodyContainsEmail(data []byte) bool {
	req := plogotlp.NewExportRequest()
	if err := req.UnmarshalProto(data); err != nil {
		return false
	}
	logs := req.Logs()
	rls := logs.ResourceLogs()
	for i := 0; i < rls.Len(); i++ {
		sls := rls.At(i).ScopeLogs()
		for j := 0; j < sls.Len(); j++ {
			lrs := sls.At(j).LogRecords()
			for k := 0; k < lrs.Len(); k++ {
				rec := lrs.At(k)
				if strings.Contains(rec.Body().AsString(), piiEmail) {
					return true
				}
				leak := false
				rec.Attributes().Range(func(_ string, v pcommon.Value) bool {
					if strings.Contains(v.AsString(), piiEmail) {
						leak = true
						return false
					}
					return true
				})
				if leak {
					return true
				}
			}
		}
	}
	return false
}

// --- AC1: live convention dictionary -----------------------------------------

// TestAcceptance_AC1_LiveDictionary proves the dictionary the GUI renders is
// populated from live traffic: an attribute carried on a forwarded signal shows
// up in GET /api/v1/dictionary.
func TestAcceptance_AC1_LiveDictionary(t *testing.T) {
	env := setupAcceptance(t, false)

	if code := postOTLP(t, env.httpBase, "/v1/traces", traceWithAttr("http.request.method", "GET")); code != http.StatusOK {
		t.Fatalf("send trace: status %d", code)
	}

	deadline := time.Now().Add(3 * time.Second)
	var code int
	var body string
	for time.Now().Before(deadline) {
		code, body = getBody(t, env.apiBase+"/api/v1/dictionary")
		if code == http.StatusOK && strings.Contains(body, "http.request.method") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/dictionary status = %d", code)
	}
	if !strings.Contains(body, "http.request.method") {
		t.Errorf("live dictionary missing observed attribute; body=%s", body)
	}
}

// --- AC2: Weaver pipeline configured + validated in-proxy ---------------------

// TestAcceptance_AC2_PipelineConfigureAndValidate proves a Weaver pipeline can
// be configured in the builder and validated in-proxy. Generation is native
// (no external binary). Validation is gated on the weaver binary: when present
// it runs and returns diagnostics; when absent the endpoint returns the
// documented 503 WEAVER_UNAVAILABLE contract. Both are accepted outcomes.
func TestAcceptance_AC2_PipelineConfigureAndValidate(t *testing.T) {
	env := setupAcceptance(t, false)

	spec := `{"steps":[{"attribute":"http.request.method","action":"rename","rename_to":"http.method","signal_types":["trace"]}]}`
	code, body := postJSON(t, env.apiBase+"/api/v1/builder/pipeline", spec)
	if code != http.StatusOK {
		t.Fatalf("configure pipeline status = %d; body=%s", code, body)
	}
	if !strings.Contains(body, "transform/semconv") {
		t.Errorf("generated pipeline missing transform processor; body=%s", body)
	}
	if !strings.Contains(body, "http.method") {
		t.Errorf("generated pipeline missing the configured rename target; body=%s", body)
	}

	// Native cross-check: the same spec renders deterministically off the hot path.
	cfg, err := export.EmitCollectorPipeline(export.PipelineSpec{
		Steps: []export.PipelineStep{{Attribute: "http.request.method", Action: "rename", RenameTo: "http.method", SignalTypes: []string{"trace"}}},
	})
	if err != nil {
		t.Fatalf("EmitCollectorPipeline: %v", err)
	}
	if !strings.Contains(cfg, "transform/semconv") {
		t.Errorf("native pipeline render missing processor")
	}

	// A valid builder state: manifest.schema_url is required (and must be a
	// versioned OTel schema URL) before the handler reaches the weaver run, so
	// the weaver-present branch exercises real in-proxy validation rather than
	// tripping a 400 on a malformed body (ISI-8576).
	validateBody := `{"manifest":{"schema_url":"https://acme.com/schemas/0.1.0"},"groups":[]}`
	vcode, vbody := postJSON(t, env.apiBase+"/api/v1/builder/validate", validateBody)
	if export.LocateWeaver() == "" {
		if vcode != http.StatusServiceUnavailable || !strings.Contains(vbody, "WEAVER_UNAVAILABLE") {
			t.Errorf("validate without weaver: want 503 WEAVER_UNAVAILABLE, got %d %s", vcode, vbody)
		}
		t.Logf("AC2: weaver binary absent — verified documented 503 degraded contract")
	} else {
		if vcode != http.StatusOK {
			t.Errorf("validate with weaver present: want 200, got %d %s", vcode, vbody)
		}
		t.Logf("AC2: weaver binary present — in-proxy validation ran (200)")
	}
}

// --- AC3: high-cardinality attribute blocked before the backend --------------

// TestAcceptance_AC3_HighCardinalityBlocked proves a signal carrying an
// over-budget attribute is dropped before the backend and recorded in
// enforcement_actions_total, while a benign signal still flows.
func TestAcceptance_AC3_HighCardinalityBlocked(t *testing.T) {
	env := setupAcceptance(t, true)

	// Rogue trace: carries the over-budget attribute -> must be dropped.
	if code := postOTLP(t, env.httpBase, "/v1/traces", traceWithAttr(rogueAttr, "/orders/abc-123")); code != http.StatusOK {
		t.Fatalf("rogue trace status = %d (client must still get 200 on a governance drop)", code)
	}
	// Benign metric: no rogue attribute -> must be forwarded.
	if code := postOTLP(t, env.httpBase, "/v1/metrics", metricWithAttr("request.count", "service.name", "checkout")); code != http.StatusOK {
		t.Fatalf("benign metric status = %d", code)
	}

	time.Sleep(200 * time.Millisecond)

	if n := env.backend.count("/v1/traces"); n != 0 {
		t.Errorf("rogue trace reached backend: traces=%d, want 0 (dropped before backend)", n)
	}
	if n := env.backend.count("/v1/metrics"); n != 1 {
		t.Errorf("benign metric not forwarded: metrics=%d, want 1", n)
	}

	_, mbody := getBody(t, env.apiBase+"/metrics")
	if !strings.Contains(mbody, "enforcement_actions_total") {
		t.Fatalf("/metrics missing enforcement_actions_total")
	}
	if !metricSeriesPositive(mbody, "enforcement_actions_total", `action="dropped"`, `policy="cardinality"`) {
		t.Errorf("no cardinality drop recorded in enforcement_actions_total; /metrics:\n%s", grepLines(mbody, "enforcement_actions_total"))
	}
}

// --- AC4: PII log redacted before the backend --------------------------------

// TestAcceptance_AC4_PIIRedacted proves a PII-bearing log is forwarded with the
// email redacted (the backend never sees it) and the detection is recorded.
func TestAcceptance_AC4_PIIRedacted(t *testing.T) {
	env := setupAcceptance(t, true)

	body := logWithBody("user login from "+piiEmail+" succeeded", map[string]string{"enduser.email": piiEmail})
	if code := postOTLP(t, env.httpBase, "/v1/logs", body); code != http.StatusOK {
		t.Fatalf("PII log status = %d", code)
	}
	// Sanity: the email is present in what we SENT.
	if !logBodyContainsEmail(body) {
		t.Fatal("test bug: sent log does not contain the PII email")
	}

	time.Sleep(200 * time.Millisecond)

	got := env.backend.bodiesFor("/v1/logs")
	if len(got) != 1 {
		t.Fatalf("redacted log forwarding: logs=%d, want 1 (redact forwards a rewritten payload)", len(got))
	}
	if logBodyContainsEmail(got[0]) {
		t.Errorf("PII email leaked to backend after redaction")
	}

	_, mbody := getBody(t, env.apiBase+"/metrics")
	if !strings.Contains(mbody, "sensitive_detections_total") {
		t.Errorf("/metrics missing sensitive_detections_total")
	}
}

// --- AC5: transparent default forwards unmodified (fail-open) -----------------

// TestAcceptance_AC5_TransparentDefault proves that with no enforcement engine
// installed (the shipping default) every signal is forwarded unmodified — PII
// and high-cardinality attributes included — i.e. the proxy is fail-open by
// construction and never silently drops telemetry.
func TestAcceptance_AC5_TransparentDefault(t *testing.T) {
	env := setupAcceptance(t, false)

	piiLog := logWithBody("user login from "+piiEmail+" succeeded", map[string]string{"enduser.email": piiEmail})
	if code := postOTLP(t, env.httpBase, "/v1/logs", piiLog); code != http.StatusOK {
		t.Fatalf("log status = %d", code)
	}
	if code := postOTLP(t, env.httpBase, "/v1/traces", traceWithAttr(rogueAttr, "/orders/abc-123")); code != http.StatusOK {
		t.Fatalf("trace status = %d", code)
	}
	if code := postOTLP(t, env.httpBase, "/v1/metrics", metricWithAttr("request.count", rogueAttr, "/orders/xyz")); code != http.StatusOK {
		t.Fatalf("metric status = %d", code)
	}

	time.Sleep(200 * time.Millisecond)

	if n := env.backend.count("/v1/logs"); n != 1 {
		t.Errorf("transparent default dropped a log: logs=%d, want 1", n)
	}
	if n := env.backend.count("/v1/traces"); n != 1 {
		t.Errorf("transparent default dropped a trace: traces=%d, want 1", n)
	}
	if n := env.backend.count("/v1/metrics"); n != 1 {
		t.Errorf("transparent default dropped a metric: metrics=%d, want 1", n)
	}
	// The PII must still be present — transparent means unmodified, not redacted.
	logs := env.backend.bodiesFor("/v1/logs")
	if len(logs) == 1 && !logBodyContainsEmail(logs[0]) {
		t.Errorf("transparent default modified a log (PII missing) — proxy must forward unmodified by default")
	}
}

// --- hot-path enforcement budget ---------------------------------------------

// TestAcceptance_EnforcementBudget is the hot-path load test for the enforcement
// evaluation budget (WS0 design: pass p99 ≤ 1ms). It drives the real engine with
// both policies across many goroutines and asserts the measured pass-path p99
// stays within a CI-safe ceiling, logging the actual number for devrel.
func TestAcceptance_EnforcementBudget(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	extractor := analysis.NewExtractor()
	tracker := cardinality.NewTracker(100000, 100000, logger)

	cardPolicy := enforcement.NewCardinalityPolicy(tracker, enforcement.CardinalityPolicyConfig{
		Budgets: map[string]int64{rogueAttr: 500},
		Action:  enforcement.CardinalityDrop,
	})
	rules, err := enforcement.BuildRules(map[string]string{"pii.email": "redact"}, nil)
	if err != nil {
		t.Fatalf("BuildRules: %v", err)
	}
	sensPolicy := enforcement.NewSensitivePolicy(rules, nil)
	engine := enforcement.NewEngine(
		enforcement.Options{Enabled: true, Mode: enforcement.ModeEnforce, FailOpen: true},
		acceptExtractor{extractor},
		[]enforcement.Policy{cardPolicy, sensPolicy},
		nil, logger,
	)

	// Pass-path signal: a benign trace that no policy acts on.
	benign := traceWithAttr("service.name", "checkout")

	const (
		workers = 8
		perW    = 2000
	)
	// Warmup (JIT-less Go, but prime caches/allocs and the extractor path).
	for i := 0; i < 1000; i++ {
		engine.Evaluate(context.Background(), enforcement.SignalTrace, benign)
	}

	durs := make([][]time.Duration, workers)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, perW)
			for i := 0; i < perW; i++ {
				t0 := time.Now()
				dec := engine.Evaluate(context.Background(), enforcement.SignalTrace, benign)
				local[i] = time.Since(t0)
				if dec.DropsSignal() {
					panic("benign signal must not be dropped")
				}
			}
			durs[w] = local
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	all := make([]time.Duration, 0, workers*perW)
	for _, d := range durs {
		all = append(all, d...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	p50 := all[len(all)*50/100]
	p99 := all[len(all)*99/100]
	throughput := float64(len(all)) / elapsed.Seconds()

	t.Logf("enforcement pass-path budget: n=%d p50=%s p99=%s throughput=%.0f eval/s (target p99 ≤ 1ms)",
		len(all), p50, p99, throughput)

	// CI-safe ceiling: generous headroom over the 1ms design target to avoid
	// flakiness on shared runners while still catching a gross regression.
	const ceiling = 3 * time.Millisecond
	if p99 > ceiling {
		t.Errorf("enforcement pass-path p99 = %s exceeds CI ceiling %s (design target 1ms)", p99, ceiling)
	}
}

// BenchmarkEnforcePass measures the pass-path enforcement cost precisely for
// devrel/regression tracking.
func BenchmarkEnforcePass(b *testing.B) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	extractor := analysis.NewExtractor()
	tracker := cardinality.NewTracker(100000, 100000, logger)
	cardPolicy := enforcement.NewCardinalityPolicy(tracker, enforcement.CardinalityPolicyConfig{
		Budgets: map[string]int64{rogueAttr: 500},
	})
	rules, _ := enforcement.BuildRules(map[string]string{"pii.email": "redact"}, nil)
	engine := enforcement.NewEngine(
		enforcement.Options{Enabled: true, Mode: enforcement.ModeEnforce, FailOpen: true},
		acceptExtractor{extractor},
		[]enforcement.Policy{cardPolicy, enforcement.NewSensitivePolicy(rules, nil)},
		nil, logger,
	)
	benign := traceWithAttr("service.name", "checkout")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		engine.Evaluate(context.Background(), enforcement.SignalTrace, benign)
	}
}

// --- metric-text helpers -----------------------------------------------------

// metricSeriesPositive reports whether a Prometheus exposition line names the
// given metric, contains every required label fragment, and has a value > 0.
func metricSeriesPositive(exposition, metric string, labelFragments ...string) bool {
	for _, line := range strings.Split(exposition, "\n") {
		if strings.HasPrefix(line, "#") || !strings.Contains(line, metric+"{") {
			continue
		}
		ok := true
		for _, f := range labelFragments {
			if !strings.Contains(line, f) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if v := fields[len(fields)-1]; v != "0" && v != "0.0" {
			return true
		}
	}
	return false
}

func grepLines(s, substr string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, substr) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
