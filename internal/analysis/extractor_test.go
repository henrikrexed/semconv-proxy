package analysis

import (
	"testing"

	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
)

func names(res *ExtractionResult) map[string]bool {
	m := make(map[string]bool, len(res.DictionaryAttrs))
	for _, a := range res.DictionaryAttrs {
		m[a.Name] = true
	}
	return m
}

func TestExtractTraceEventAndLinkAttributes(t *testing.T) {
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName("GET /")
	span.Attributes().PutStr("http.request.method", "GET")

	ev := span.Events().AppendEmpty()
	ev.SetName("exception")
	ev.Attributes().PutStr("exception.type", "RuntimeError")

	link := span.Links().AppendEmpty()
	link.Attributes().PutStr("link.role", "follows_from")

	req := ptraceotlp.NewExportRequestFromTraces(td)
	data, err := req.MarshalProto()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	res, err := NewExtractor().ExtractFromData("trace", data)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	got := names(res)
	for _, want := range []string{"http.request.method", "exception.type", "link.role"} {
		if !got[want] {
			t.Errorf("missing %q from trace extraction; got %v", want, got)
		}
	}
}

func TestExtractLogMapBodyFields(t *testing.T) {
	ld := plog.NewLogs()
	rec := ld.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
	rec.Attributes().PutStr("log.source", "stdout")
	body := rec.Body().SetEmptyMap()
	body.PutStr("user.id", "u-123")
	body.PutInt("retry.count", 3)

	req := plogotlp.NewExportRequestFromLogs(ld)
	data, err := req.MarshalProto()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	res, err := NewExtractor().ExtractFromData("log", data)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	got := names(res)
	for _, want := range []string{"log.source", "user.id", "retry.count"} {
		if !got[want] {
			t.Errorf("missing %q from log extraction; got %v", want, got)
		}
	}
}

func TestExtractMetricExemplarAttributes(t *testing.T) {
	md := pmetric.NewMetrics()
	m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	m.SetName("http.server.request.duration")
	dp := m.SetEmptySum().DataPoints().AppendEmpty()
	dp.Attributes().PutStr("http.response.status_code", "200")
	ex := dp.Exemplars().AppendEmpty()
	ex.FilteredAttributes().PutStr("trace.sampled", "true")

	req := pmetricotlp.NewExportRequestFromMetrics(md)
	data, err := req.MarshalProto()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	res, err := NewExtractor().ExtractFromData("metric", data)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	got := names(res)
	for _, want := range []string{"http.server.request.duration", "http.response.status_code", "trace.sampled"} {
		if !got[want] {
			t.Errorf("missing %q from metric extraction; got %v", want, got)
		}
	}
}
