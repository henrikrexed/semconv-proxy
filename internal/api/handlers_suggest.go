package api

import (
	"net/http"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/suggest"
)

// handleSuggestions serves the heuristic pipeline-suggestion cards derived from
// the observed telemetry (dictionary + cardinality profile + registry).
//
//	GET /api/v1/suggestions?action=&rule=&limit=
//
// action filters to a single recommended action (drop|aggregate|redact|flag|
// rename). rule filters to a single rule id (high-cardinality|pii-shaped|
// deprecated|type-mismatch|not-in-registry). limit caps the returned cards
// (already ordered most-severe first); the summary tally always reflects the
// full, unfiltered set so the GUI header stays stable as filters change.
func (s *Server) handleSuggestions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	if s.suggest == nil {
		writeError(w, http.StatusServiceUnavailable, "suggestion engine unavailable", "SUGGEST_UNAVAILABLE")
		return
	}

	report := s.suggest.Suggest(time.Now())

	q := r.URL.Query()
	action := q.Get("action")
	rule := q.Get("rule")
	limit := parseIntDefault(q.Get("limit"), 200, 1000)

	cards := make([]suggest.Suggestion, 0, len(report.Suggestions))
	for _, c := range report.Suggestions {
		if action != "" && string(c.Action) != action {
			continue
		}
		if rule != "" && c.Rule != rule {
			continue
		}
		if len(cards) >= limit {
			break
		}
		cards = append(cards, c)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"generated_at": report.GeneratedAt,
		"total":        report.Total,
		"returned":     len(cards),
		"limit":        limit,
		"summary":      report.Summary,
		"suggestions":  cards,
	})
}
