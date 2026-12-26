package analysis

import (
	"log/slog"

	"github.com/henrikrexed/semconv-proxy/internal/collapse"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
)

// observeCollapse feeds one task's per-record attribute tuples to the live
// FD/collapse tracker. It re-parses the OTLP payload (the per-name extraction
// in processTask flattens away the per-record co-occurrence the FD test needs)
// and gates pairing to currently-high-cardinality attributes via the global
// cardinality tracker. Observe-only — it never touches the forwarded telemetry.
func (wp *WorkerPool) observeCollapse(task *AnalysisTask) {
	recs := recordsFromTask(task)
	if len(recs) == 0 {
		return
	}
	threshold := wp.collapse.HighCardThreshold()
	highCard := func(name string) bool {
		return wp.tracker.Cardinality(name) >= threshold
	}
	for _, rec := range recs {
		wp.collapse.Observe(rec, highCard)
	}
}

// recordsFromTask unmarshals an OTLP task payload into collapse records, reusing
// the record-level converters in internal/collapse. Unmarshal errors are logged
// and yield no records (the primary extraction path already reported hard parse
// failures for this payload).
func recordsFromTask(task *AnalysisTask) []collapse.Record {
	switch task.SignalType {
	case SignalTrace:
		req := ptraceotlp.NewExportRequest()
		if err := req.UnmarshalProto(task.Data); err != nil {
			slog.Debug("collapse: unmarshal traces", "error", err)
			return nil
		}
		return collapse.RecordsFromTraces(req.Traces())
	case SignalMetric:
		req := pmetricotlp.NewExportRequest()
		if err := req.UnmarshalProto(task.Data); err != nil {
			slog.Debug("collapse: unmarshal metrics", "error", err)
			return nil
		}
		return collapse.RecordsFromMetrics(req.Metrics())
	case SignalLog:
		req := plogotlp.NewExportRequest()
		if err := req.UnmarshalProto(task.Data); err != nil {
			slog.Debug("collapse: unmarshal logs", "error", err)
			return nil
		}
		return collapse.RecordsFromLogs(req.Logs())
	default:
		return nil
	}
}
