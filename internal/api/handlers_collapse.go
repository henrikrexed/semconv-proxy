package api

import (
	"net/http"

	"github.com/henrikrexed/semconv-proxy/internal/collapse"
)

// handleCollapseCandidates serves the advisory cluster-grouped collapse
// recommendations produced by the live FD candidate tracker. Each card is one
// scope-cluster — "keep one of {members}, drop the rest" — NOT the C(n,2)
// pairwise expansion. The recommendations are advisory only: the operator opts
// in from the GUI, nothing here enforces a collapse.
//
//	GET /api/v1/collapse-candidates?kind=&signal=&limit=
//
// kind filters to one card kind (equivalent-cluster|determined). signal filters
// to one telemetry signal (trace|metric|log). limit caps the returned cards
// (already ordered most-confident first); the summary tally always reflects the
// full, unfiltered set so the GUI header stays stable as filters change.
func (s *Server) handleCollapseCandidates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	if s.collapse == nil {
		writeError(w, http.StatusServiceUnavailable, "collapse detector unavailable", "COLLAPSE_UNAVAILABLE")
		return
	}

	all := s.collapse.CollapseRecommendations()

	q := r.URL.Query()
	kind := q.Get("kind")
	signal := q.Get("signal")
	limit := parseIntDefault(q.Get("limit"), 200, 1000)

	// Summary tallies over the full set (stable regardless of active filters):
	// cards per kind and the total number of attributes advised for collapse.
	summary := map[string]int{}
	dropTotal := 0
	for _, c := range all {
		summary[c.Kind]++
		dropTotal += len(c.Drop)
	}

	cards := make([]collapse.ClusterRecommendation, 0, len(all))
	for _, c := range all {
		if kind != "" && c.Kind != kind {
			continue
		}
		if signal != "" && c.Scope.Signal != signal {
			continue
		}
		if len(cards) >= limit {
			break
		}
		cards = append(cards, c)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"total":           len(all),
		"returned":        len(cards),
		"limit":           limit,
		"summary":         summary,
		"drop_total":      dropTotal,
		"recommendations": cards,
	})
}
