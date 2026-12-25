package collapse

import (
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// The converters below flatten OTLP pdata into per-record attribute tuples —
// one collapse.Record per span / metric datapoint / log record — merging the
// resource, scope, and record-level attributes. Co-occurrence of values within
// a single record is exactly what the FD test needs, which is why this is a
// record-level walk (unlike internal/analysis, which flattens to a per-name
// dictionary and loses co-occurrence).

// mergeAttrs builds a fresh attribute map seeded with base (resource+scope)
// and overlaid with the record's own attributes.
func mergeAttrs(base map[string]string, recordAttrs pcommon.Map) map[string]string {
	out := make(map[string]string, len(base)+recordAttrs.Len())
	for k, v := range base {
		out[k] = v
	}
	recordAttrs.Range(func(k string, v pcommon.Value) bool {
		out[k] = v.AsString()
		return true
	})
	return out
}

func asStringMap(m pcommon.Map) map[string]string {
	out := make(map[string]string, m.Len())
	m.Range(func(k string, v pcommon.Value) bool {
		out[k] = v.AsString()
		return true
	})
	return out
}

// RecordsFromTraces yields one Record per span, scoped by the scope name.
func RecordsFromTraces(td ptrace.Traces) []Record {
	var recs []Record
	rss := td.ResourceSpans()
	for i := 0; i < rss.Len(); i++ {
		rs := rss.At(i)
		res := asStringMap(rs.Resource().Attributes())
		sss := rs.ScopeSpans()
		for j := 0; j < sss.Len(); j++ {
			ss := sss.At(j)
			base := mergeAttrs(res, ss.Scope().Attributes())
			scope := Scope{Signal: "trace", Scope: ss.Scope().Name()}
			spans := ss.Spans()
			for k := 0; k < spans.Len(); k++ {
				recs = append(recs, Record{
					Scope: scope,
					Attrs: mergeAttrs(base, spans.At(k).Attributes()),
				})
			}
		}
	}
	return recs
}

// RecordsFromLogs yields one Record per log record, scoped by the scope name.
func RecordsFromLogs(ld plog.Logs) []Record {
	var recs []Record
	rls := ld.ResourceLogs()
	for i := 0; i < rls.Len(); i++ {
		rl := rls.At(i)
		res := asStringMap(rl.Resource().Attributes())
		sls := rl.ScopeLogs()
		for j := 0; j < sls.Len(); j++ {
			sl := sls.At(j)
			base := mergeAttrs(res, sl.Scope().Attributes())
			scope := Scope{Signal: "log", Scope: sl.Scope().Name()}
			lrs := sl.LogRecords()
			for k := 0; k < lrs.Len(); k++ {
				recs = append(recs, Record{
					Scope: scope,
					Attrs: mergeAttrs(base, lrs.At(k).Attributes()),
				})
			}
		}
	}
	return recs
}

// RecordsFromMetrics yields one Record per metric datapoint. The metric name is
// injected as a synthetic attribute (metric.name) so the FD test can see that
// e.g. a label is 1:1 with the series within a scope. Only datapoint-bearing
// metric types contribute attribute tuples.
func RecordsFromMetrics(md pmetric.Metrics) []Record {
	var recs []Record
	rms := md.ResourceMetrics()
	for i := 0; i < rms.Len(); i++ {
		rm := rms.At(i)
		res := asStringMap(rm.Resource().Attributes())
		sms := rm.ScopeMetrics()
		for j := 0; j < sms.Len(); j++ {
			sm := sms.At(j)
			base := mergeAttrs(res, sm.Scope().Attributes())
			scope := Scope{Signal: "metric", Scope: sm.Scope().Name()}
			metrics := sm.Metrics()
			for k := 0; k < metrics.Len(); k++ {
				m := metrics.At(k)
				emit := func(dpAttrs pcommon.Map) {
					attrs := mergeAttrs(base, dpAttrs)
					attrs["metric.name"] = m.Name()
					recs = append(recs, Record{Scope: scope, Attrs: attrs})
				}
				switch m.Type() {
				case pmetric.MetricTypeGauge:
					dps := m.Gauge().DataPoints()
					for d := 0; d < dps.Len(); d++ {
						emit(dps.At(d).Attributes())
					}
				case pmetric.MetricTypeSum:
					dps := m.Sum().DataPoints()
					for d := 0; d < dps.Len(); d++ {
						emit(dps.At(d).Attributes())
					}
				case pmetric.MetricTypeHistogram:
					dps := m.Histogram().DataPoints()
					for d := 0; d < dps.Len(); d++ {
						emit(dps.At(d).Attributes())
					}
				case pmetric.MetricTypeExponentialHistogram:
					dps := m.ExponentialHistogram().DataPoints()
					for d := 0; d < dps.Len(); d++ {
						emit(dps.At(d).Attributes())
					}
				case pmetric.MetricTypeSummary:
					dps := m.Summary().DataPoints()
					for d := 0; d < dps.Len(); d++ {
						emit(dps.At(d).Attributes())
					}
				}
			}
		}
	}
	return recs
}
