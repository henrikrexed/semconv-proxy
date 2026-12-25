package collapse

import (
	"testing"

	"go.opentelemetry.io/collector/pdata/ptrace"
)

func TestRecordsFromTraces_MergesResourceScopeSpanAttrs(t *testing.T) {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "checkout")
	ss := rs.ScopeSpans().AppendEmpty()
	ss.Scope().SetName("io.otel.http")
	ss.Scope().Attributes().PutStr("scope.attr", "v")

	sp := ss.Spans().AppendEmpty()
	sp.Attributes().PutStr("http.route", "/cart")
	sp.Attributes().PutInt("http.status_code", 200)

	recs := RecordsFromTraces(td)
	if len(recs) != 1 {
		t.Fatalf("want 1 record, got %d", len(recs))
	}
	r := recs[0]
	if r.Scope.Signal != "trace" || r.Scope.Scope != "io.otel.http" {
		t.Errorf("scope = %+v", r.Scope)
	}
	want := map[string]string{
		"service.name":     "checkout",
		"scope.attr":       "v",
		"http.route":       "/cart",
		"http.status_code": "200",
	}
	for k, v := range want {
		if r.Attrs[k] != v {
			t.Errorf("attr %q = %q, want %q", k, r.Attrs[k], v)
		}
	}
	if len(r.Attrs) != len(want) {
		t.Errorf("attr count = %d, want %d (%v)", len(r.Attrs), len(want), r.Attrs)
	}
}

func TestRecordsFromTraces_IndependentRecords(t *testing.T) {
	// Two spans must not share the same backing map (resource attrs copied).
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "a")
	ss := rs.ScopeSpans().AppendEmpty()
	ss.Spans().AppendEmpty().Attributes().PutStr("k", "1")
	ss.Spans().AppendEmpty().Attributes().PutStr("k", "2")

	recs := RecordsFromTraces(td)
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %d", len(recs))
	}
	if recs[0].Attrs["k"] == recs[1].Attrs["k"] {
		t.Errorf("records share state: %v vs %v", recs[0].Attrs, recs[1].Attrs)
	}
}
