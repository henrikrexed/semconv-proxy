package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/henrikrexed/semconv-proxy/internal/collapse"
)

// fakeCollapse is a static CollapseProvider — it lets the handler + GUI ship and
// be tested without the live FD tracker (ISI-8571) wired in.
type fakeCollapse struct {
	recs []collapse.ClusterRecommendation
}

func (f fakeCollapse) CollapseRecommendations() []collapse.ClusterRecommendation { return f.recs }

type collapseResp struct {
	Total           int                              `json:"total"`
	Returned        int                              `json:"returned"`
	Limit           int                              `json:"limit"`
	Summary         map[string]int                   `json:"summary"`
	DropTotal       int                              `json:"drop_total"`
	Recommendations []collapse.ClusterRecommendation `json:"recommendations"`
}

func sampleRecs() []collapse.ClusterRecommendation {
	return []collapse.ClusterRecommendation{
		{
			Scope:      collapse.Scope{Signal: "trace", Scope: "k8s"},
			Kind:       "equivalent-cluster",
			Keep:       "k8s.pod.uid",
			Drop:       []string{"k8s.pod.ip", "k8s.pod.name"},
			Members:    []string{"k8s.pod.ip", "k8s.pod.name", "k8s.pod.uid"},
			Confidence: 0.99,
			Samples:    4200,
		},
		{
			Scope:      collapse.Scope{Signal: "metric", Scope: "host"},
			Kind:       "determined",
			Keep:       "host.id",
			Drop:       []string{"host.name"},
			Members:    []string{"host.id", "host.name"},
			Confidence: 0.91,
			Samples:    900,
		},
	}
}

func doCollapse(t *testing.T, s *Server, query string) (*httptest.ResponseRecorder, collapseResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/collapse-candidates"+query, nil)
	rec := httptest.NewRecorder()
	s.handleCollapseCandidates(rec, req)
	var res collapseResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return rec, res
}

func TestCollapseUnavailableWhenNil(t *testing.T) {
	s := &Server{}
	rec, _ := doCollapse(t, s, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestCollapseMethodNotAllowed(t *testing.T) {
	s := &Server{collapse: fakeCollapse{sampleRecs()}}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/collapse-candidates", nil)
	rec := httptest.NewRecorder()
	s.handleCollapseCandidates(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestCollapseReturnsGroupedCards(t *testing.T) {
	s := &Server{collapse: fakeCollapse{sampleRecs()}}
	rec, res := doCollapse(t, s, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if res.Total != 2 || res.Returned != 2 {
		t.Fatalf("total/returned = %d/%d, want 2/2", res.Total, res.Returned)
	}
	// Grouped, not pairwise: the 3-member equivalence cluster is ONE card.
	if got := len(res.Recommendations[0].Members); got != 3 {
		t.Errorf("equivalence cluster members = %d, want 3 (one card, not C(3,2) rows)", got)
	}
	if res.Summary["equivalent-cluster"] != 1 || res.Summary["determined"] != 1 {
		t.Errorf("summary = %v, want 1 of each kind", res.Summary)
	}
	// drop_total = 2 (cluster) + 1 (determined).
	if res.DropTotal != 3 {
		t.Errorf("drop_total = %d, want 3", res.DropTotal)
	}
}

func TestCollapseFilters(t *testing.T) {
	s := &Server{collapse: fakeCollapse{sampleRecs()}}

	_, byKind := doCollapse(t, s, "?kind=determined")
	if byKind.Returned != 1 || byKind.Recommendations[0].Kind != "determined" {
		t.Errorf("kind filter leaked: %+v", byKind.Recommendations)
	}
	// Summary still tallies the full set, not the filtered view.
	if byKind.Summary["equivalent-cluster"] != 1 {
		t.Error("summary should reflect the full set under an active filter")
	}

	_, bySignal := doCollapse(t, s, "?signal=trace")
	if bySignal.Returned != 1 || bySignal.Recommendations[0].Scope.Signal != "trace" {
		t.Errorf("signal filter leaked: %+v", bySignal.Recommendations)
	}

	_, limited := doCollapse(t, s, "?limit=1")
	if limited.Returned != 1 || limited.Total != 2 {
		t.Errorf("limit: returned=%d total=%d, want 1/2", limited.Returned, limited.Total)
	}
}
