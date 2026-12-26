package receiver

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/analysis"
	"github.com/henrikrexed/semconv-proxy/internal/enforcement"
	"github.com/henrikrexed/semconv-proxy/internal/exporter"
	"github.com/henrikrexed/semconv-proxy/internal/metrics"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc"
)

type OTLPReceiver struct {
	httpServer *http.Server
	grpcServer *grpc.Server
	forwarder  *exporter.Forwarder
	buffer     *analysis.RingBuffer
	enforcer   *enforcement.Engine
	logger     *slog.Logger
	m          *metrics.Metrics
	httpPort   int
	grpcPort   int
}

// SetEnforcer installs the opt-in enforcement engine. When unset (the default)
// the receiver forwards every signal transparently. Call before Start.
func (r *OTLPReceiver) SetEnforcer(e *enforcement.Engine) {
	r.enforcer = e
}

// applyEnforcement evaluates the signal and returns whether to forward it and
// the bytes to forward. When forward is false the receiver withholds the signal
// (drop/sample). When a policy redacts, out is the rewritten payload; otherwise
// out is the original body. Transparent (forward=true, out=body) when no engine
// is installed or enforcement is disabled. Fail-open is guaranteed by the
// engine: any error/timeout/panic yields a forwarding decision.
func (r *OTLPReceiver) applyEnforcement(ctx context.Context, sig enforcement.SignalType, body []byte) (forward bool, out []byte) {
	if !r.enforcer.Enabled() {
		return true, body
	}
	dec := r.enforcer.Evaluate(ctx, sig, body)
	if dec.DropsSignal() {
		return false, nil
	}
	if dec.Verdict == enforcement.VerdictRedact && dec.Payload != nil {
		return true, dec.Payload
	}
	return true, body
}

func New(httpPort, grpcPort int, fwd *exporter.Forwarder, buf *analysis.RingBuffer, logger *slog.Logger) *OTLPReceiver {
	return NewWithMetrics(httpPort, grpcPort, fwd, buf, logger, nil)
}

func NewWithMetrics(httpPort, grpcPort int, fwd *exporter.Forwarder, buf *analysis.RingBuffer, logger *slog.Logger, m *metrics.Metrics) *OTLPReceiver {
	return &OTLPReceiver{
		forwarder: fwd,
		buffer:    buf,
		logger:    logger,
		m:         m,
		httpPort:  httpPort,
		grpcPort:  grpcPort,
	}
}

func (r *OTLPReceiver) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/metrics", r.handleHTTPMetrics)
	mux.HandleFunc("/v1/traces", r.handleHTTPTraces)
	mux.HandleFunc("/v1/logs", r.handleHTTPLogs)

	r.httpServer = &http.Server{
		Addr:    fmt.Sprintf(":%d", r.httpPort),
		Handler: mux,
	}

	ln, err := net.Listen("tcp", r.httpServer.Addr)
	if err != nil {
		return fmt.Errorf("receiver: http listen: %w", err)
	}

	go func() {
		r.logger.Info("OTLP/HTTP receiver listening", "addr", r.httpServer.Addr)
		if serveErr := r.httpServer.Serve(ln); serveErr != nil && serveErr != http.ErrServerClosed {
			r.logger.Error("HTTP server error", "error", serveErr)
		}
	}()

	grpcLn, err := net.Listen("tcp", fmt.Sprintf(":%d", r.grpcPort))
	if err != nil {
		return fmt.Errorf("receiver: grpc listen: %w", err)
	}
	r.grpcServer = grpc.NewServer()

	pmetricotlp.RegisterGRPCServer(r.grpcServer, &metricGRPCServer{r: r})
	ptraceotlp.RegisterGRPCServer(r.grpcServer, &traceGRPCServer{r: r})
	plogotlp.RegisterGRPCServer(r.grpcServer, &logGRPCServer{r: r})

	go func() {
		r.logger.Info("OTLP/gRPC receiver listening", "addr", grpcLn.Addr())
		if err := r.grpcServer.Serve(grpcLn); err != nil {
			r.logger.Error("gRPC server error", "error", err)
		}
	}()

	return nil
}

func (r *OTLPReceiver) Stop(ctx context.Context) error {
	if r.httpServer != nil {
		shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = r.httpServer.Shutdown(shutdownCtx)
	}
	if r.grpcServer != nil {
		r.grpcServer.GracefulStop()
	}
	return nil
}

func (r *OTLPReceiver) handleHTTPMetrics(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if r.m != nil {
		r.m.SignalsReceived.WithLabelValues("metric", "http").Inc()
	}

	// Enforcement withholds a signal only on an explicit, healthy policy
	// decision. On a drop we still observe the original and ack 200 OK so the
	// client sees success — the proxy intentionally absorbs the signal. Analysis
	// always sees the ORIGINAL body, never a redacted rewrite (WS0 design §2).
	forward, out := r.applyEnforcement(req.Context(), enforcement.SignalMetric, body)
	if !forward {
		r.enqueueAnalysis("metric", body)
		writeOTLPResponse(w, metricExportResponseBytes())
		return
	}

	if r.forwarder != nil {
		if fwdErr := r.forwarder.ForwardMetrics(req.Context(), out); fwdErr != nil {
			r.logger.Error("failed to forward metrics", "error", fwdErr)
		}
	}

	r.enqueueAnalysis("metric", body)

	respBytes, _ := pmetricotlp.NewExportResponse().MarshalProto()
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func (r *OTLPReceiver) handleHTTPTraces(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if r.m != nil {
		r.m.SignalsReceived.WithLabelValues("trace", "http").Inc()
	}

	forward, out := r.applyEnforcement(req.Context(), enforcement.SignalTrace, body)
	if !forward {
		r.enqueueAnalysis("trace", body)
		writeOTLPResponse(w, traceExportResponseBytes())
		return
	}

	if r.forwarder != nil {
		if fwdErr := r.forwarder.ForwardTraces(req.Context(), out); fwdErr != nil {
			r.logger.Error("failed to forward traces", "error", fwdErr)
		}
	}

	r.enqueueAnalysis("trace", body)

	respBytes, _ := ptraceotlp.NewExportResponse().MarshalProto()
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func (r *OTLPReceiver) handleHTTPLogs(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if r.m != nil {
		r.m.SignalsReceived.WithLabelValues("log", "http").Inc()
	}

	forward, out := r.applyEnforcement(req.Context(), enforcement.SignalLog, body)
	if !forward {
		r.enqueueAnalysis("log", body)
		writeOTLPResponse(w, logExportResponseBytes())
		return
	}

	if r.forwarder != nil {
		if fwdErr := r.forwarder.ForwardLogs(req.Context(), out); fwdErr != nil {
			r.logger.Error("failed to forward logs", "error", fwdErr)
		}
	}

	r.enqueueAnalysis("log", body)

	respBytes, _ := plogotlp.NewExportResponse().MarshalProto()
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func writeOTLPResponse(w http.ResponseWriter, respBytes []byte) {
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func metricExportResponseBytes() []byte {
	b, _ := pmetricotlp.NewExportResponse().MarshalProto()
	return b
}

func traceExportResponseBytes() []byte {
	b, _ := ptraceotlp.NewExportResponse().MarshalProto()
	return b
}

func logExportResponseBytes() []byte {
	b, _ := plogotlp.NewExportResponse().MarshalProto()
	return b
}

func (r *OTLPReceiver) enqueueAnalysis(signalType string, data []byte) {
	if r.buffer != nil {
		r.buffer.Write(&analysis.AnalysisTask{
			SignalType: analysis.SignalType(signalType),
			Timestamp:  time.Now(),
			Data:       data,
		})
	}
}

type metricGRPCServer struct {
	pmetricotlp.UnimplementedGRPCServer
	r *OTLPReceiver
}

func (s *metricGRPCServer) Export(ctx context.Context, req pmetricotlp.ExportRequest) (pmetricotlp.ExportResponse, error) {
	protoBytes, err := req.MarshalProto()
	if err == nil {
		if s.r.m != nil {
			s.r.m.SignalsReceived.WithLabelValues("metric", "grpc").Inc()
		}
		forward, out := s.r.applyEnforcement(ctx, enforcement.SignalMetric, protoBytes)
		if !forward {
			s.r.enqueueAnalysis("metric", protoBytes)
			return pmetricotlp.NewExportResponse(), nil
		}
		if s.r.forwarder != nil {
			if fwdErr := s.r.forwarder.ForwardMetrics(ctx, out); fwdErr != nil {
				s.r.logger.Error("gRPC: failed to forward metrics", "error", fwdErr)
			}
		}
		s.r.enqueueAnalysis("metric", protoBytes)
	}
	return pmetricotlp.NewExportResponse(), nil
}

type traceGRPCServer struct {
	ptraceotlp.UnimplementedGRPCServer
	r *OTLPReceiver
}

func (s *traceGRPCServer) Export(ctx context.Context, req ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	protoBytes, err := req.MarshalProto()
	if err == nil {
		if s.r.m != nil {
			s.r.m.SignalsReceived.WithLabelValues("trace", "grpc").Inc()
		}
		forward, out := s.r.applyEnforcement(ctx, enforcement.SignalTrace, protoBytes)
		if !forward {
			s.r.enqueueAnalysis("trace", protoBytes)
			return ptraceotlp.NewExportResponse(), nil
		}
		if s.r.forwarder != nil {
			if fwdErr := s.r.forwarder.ForwardTraces(ctx, out); fwdErr != nil {
				s.r.logger.Error("gRPC: failed to forward traces", "error", fwdErr)
			}
		}
		s.r.enqueueAnalysis("trace", protoBytes)
	}
	return ptraceotlp.NewExportResponse(), nil
}

type logGRPCServer struct {
	plogotlp.UnimplementedGRPCServer
	r *OTLPReceiver
}

func (s *logGRPCServer) Export(ctx context.Context, req plogotlp.ExportRequest) (plogotlp.ExportResponse, error) {
	protoBytes, err := req.MarshalProto()
	if err == nil {
		if s.r.m != nil {
			s.r.m.SignalsReceived.WithLabelValues("log", "grpc").Inc()
		}
		forward, out := s.r.applyEnforcement(ctx, enforcement.SignalLog, protoBytes)
		if !forward {
			s.r.enqueueAnalysis("log", protoBytes)
			return plogotlp.NewExportResponse(), nil
		}
		if s.r.forwarder != nil {
			if fwdErr := s.r.forwarder.ForwardLogs(ctx, out); fwdErr != nil {
				s.r.logger.Error("gRPC: failed to forward logs", "error", fwdErr)
			}
		}
		s.r.enqueueAnalysis("log", protoBytes)
	}
	return plogotlp.NewExportResponse(), nil
}
