package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

type Metrics struct {
	SignalsReceived  *prometheus.CounterVec
	SignalsForwarded *prometheus.CounterVec
	SignalsDropped   *prometheus.CounterVec

	DictionaryEntries           prometheus.Gauge
	DictionaryAttributesAdded   prometheus.Counter
	DictionaryAttributesChanged prometheus.Counter
	DictionaryAttributesRemoved prometheus.Counter

	PipelineRingBufferSize prometheus.Gauge
	PipelineLag            prometheus.Gauge
	PipelineDrops          prometheus.Counter
	PipelineProcessingTime *prometheus.HistogramVec

	StoragePersistDuration *prometheus.HistogramVec
	StorageDiskSize        prometheus.Gauge

	APIRequests        *prometheus.CounterVec
	APIRequestDuration *prometheus.HistogramVec

	CardinalityHighAttrs  prometheus.Gauge
	CardinalityBudgetUtil prometheus.Gauge

	DriftEvents     *prometheus.CounterVec
	DriftScansTotal prometheus.Counter

	EnforcementActions      *prometheus.CounterVec
	EnforcementEvalDuration *prometheus.HistogramVec
	EnforcementHealthy      prometheus.Gauge

	SensitiveDetections *prometheus.CounterVec
}

// RecordDriftEvent increments the per-type drift event counter. Safe on a nil
// receiver so callers need not guard.
func (m *Metrics) RecordDriftEvent(eventType string) {
	if m == nil || m.DriftEvents == nil {
		return
	}
	m.DriftEvents.WithLabelValues(eventType).Inc()
}

// RecordDriftScan increments the drift scan counter. Safe on a nil receiver.
func (m *Metrics) RecordDriftScan() {
	if m == nil || m.DriftScansTotal == nil {
		return
	}
	m.DriftScansTotal.Inc()
}

// RecordEnforcementAction increments the enforcement action counter. The mode
// label distinguishes dry-run (observe) from applied (enforce). Safe on a nil
// receiver so hot-path callers need not guard.
func (m *Metrics) RecordEnforcementAction(signalType, action, policy, mode string) {
	if m == nil || m.EnforcementActions == nil {
		return
	}
	if policy == "" {
		policy = "none"
	}
	m.EnforcementActions.WithLabelValues(signalType, action, policy, mode).Inc()
}

// RecordSensitiveDetection increments the sensitive-data detection counter for
// one match, labeled by sensitivity class (pii/secret/token) and the rule-level
// action taken. Safe on a nil receiver so the hot-path policy need not guard.
func (m *Metrics) RecordSensitiveDetection(sensitivity, action string) {
	if m == nil || m.SensitiveDetections == nil {
		return
	}
	m.SensitiveDetections.WithLabelValues(sensitivity, action).Inc()
}

// ObserveEnforcementEval records the per-signal enforcement evaluation latency,
// the data source for the WS0 latency budget guard. Safe on a nil receiver.
func (m *Metrics) ObserveEnforcementEval(signalType string, seconds float64) {
	if m == nil || m.EnforcementEvalDuration == nil {
		return
	}
	m.EnforcementEvalDuration.WithLabelValues(signalType).Observe(seconds)
}

// SetEnforcementHealthy sets the health gauge to 1 (policy set loaded and
// evaluable) or 0 (degraded — governance blind, delivery unaffected). Safe on a
// nil receiver.
func (m *Metrics) SetEnforcementHealthy(healthy bool) {
	if m == nil || m.EnforcementHealthy == nil {
		return
	}
	v := 0.0
	if healthy {
		v = 1.0
	}
	m.EnforcementHealthy.Set(v)
}

func New(registry *prometheus.Registry) *Metrics {
	factory := promauto.With(registry)
	ns := "semconv_proxy"

	return &Metrics{
		SignalsReceived: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "signals_received_total",
			Help:      "Total OTLP signals received",
		}, []string{"signal_type", "protocol"}),
		SignalsForwarded: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "signals_forwarded_total",
			Help:      "Total OTLP signals forwarded to backend",
		}, []string{"signal_type", "protocol"}),
		SignalsDropped: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "signals_dropped_total",
			Help:      "Total OTLP signals dropped",
		}, []string{"signal_type", "protocol"}),

		DictionaryEntries: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "dictionary_entries",
			Help:      "Current number of dictionary entries",
		}),
		DictionaryAttributesAdded: factory.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "dictionary_attributes_added_total",
			Help:      "Total attributes added to dictionary",
		}),
		DictionaryAttributesChanged: factory.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "dictionary_attributes_changed_total",
			Help:      "Total attributes changed in dictionary",
		}),
		DictionaryAttributesRemoved: factory.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "dictionary_attributes_removed_total",
			Help:      "Total attributes removed from dictionary",
		}),

		PipelineRingBufferSize: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "pipeline_ring_buffer_size",
			Help:      "Current ring buffer size",
		}),
		PipelineLag: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "pipeline_lag",
			Help:      "Analysis pipeline lag",
		}),
		PipelineDrops: factory.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "pipeline_drops_total",
			Help:      "Total dropped analysis tasks",
		}),
		PipelineProcessingTime: factory.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: ns,
			Name:      "pipeline_processing_duration_seconds",
			Help:      "Analysis pipeline processing duration",
		}, []string{"stage"}),

		StoragePersistDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: ns,
			Name:      "storage_persist_duration_seconds",
			Help:      "Pebble persist duration",
		}, []string{"operation"}),
		StorageDiskSize: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "storage_disk_size_bytes",
			Help:      "Pebble disk size in bytes",
		}),

		APIRequests: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "api_request_total",
			Help:      "Total API requests",
		}, []string{"path", "method", "status"}),
		APIRequestDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: ns,
			Name:      "api_request_duration_seconds",
			Help:      "API request duration",
		}, []string{"path"}),

		CardinalityHighAttrs: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "cardinality_high_attributes",
			Help:      "Number of high-cardinality attributes",
		}),
		CardinalityBudgetUtil: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "cardinality_budget_utilization",
			Help:      "Cardinality budget utilization percentage",
		}),

		DriftEvents: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "drift_events_total",
			Help:      "Total convention-drift events emitted, by type",
		}, []string{"type"}),
		DriftScansTotal: factory.NewCounter(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "drift_scans_total",
			Help:      "Total drift-engine scans performed",
		}),

		EnforcementActions: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "enforcement_actions_total",
			Help:      "Enforcement actions taken, by signal type, action (pass/dropped/sampled/redacted/fail_open/error), policy, and mode (observe/enforce)",
		}, []string{"signal_type", "action", "policy", "mode"}),
		EnforcementEvalDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: ns,
			Name:      "enforcement_eval_duration_seconds",
			Help:      "Enforcement evaluation duration on the hot path, by signal type",
			Buckets:   []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05},
		}, []string{"signal_type"}),
		EnforcementHealthy: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: ns,
			Name:      "enforcement_healthy",
			Help:      "1 when the enforcement policy set is loaded and evaluable, 0 when degraded (governance blind; delivery unaffected)",
		}),

		SensitiveDetections: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns,
			Name:      "sensitive_detections_total",
			Help:      "Sensitive-data (PII/secret/token) detections by the WS4b policy, by sensitivity class and the rule-level action taken (report/redact/block)",
		}, []string{"sensitivity", "action"}),
	}
}
