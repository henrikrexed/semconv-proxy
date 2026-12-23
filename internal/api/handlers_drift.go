package api

import (
	"net/http"
	"strconv"

	"github.com/henrikrexed/semconv-proxy/internal/drift"
)

// handleDriftEvents serves the drift engine's event history.
//
//	GET /api/v1/drift/events?type=&limit=&since_seq=
//
// type filters by event type (attribute_added|type_changed|deprecated|
// naming_variant). since_seq returns only events newer than the given sequence
// number, so a UI can poll incrementally. limit caps the returned events
// (newest first); counts always reflect the cumulative per-type totals since
// start, unaffected by ring eviction.
func (s *Server) handleDriftEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	if s.drift == nil {
		writeError(w, http.StatusServiceUnavailable, "drift engine unavailable", "DRIFT_UNAVAILABLE")
		return
	}

	q := r.URL.Query()
	limit := parseIntDefault(q.Get("limit"), 200, 1000)
	var sinceSeq uint64
	if v := q.Get("since_seq"); v != "" {
		if parsed, err := strconv.ParseUint(v, 10, 64); err == nil {
			sinceSeq = parsed
		}
	}

	store := s.drift.Store()
	events := store.Recent(drift.Query{
		Type:     drift.EventType(q.Get("type")),
		SinceSeq: sinceSeq,
		Limit:    limit,
	})
	if events == nil {
		events = []drift.Event{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"events":   events,
		"counts":   store.Counts(),
		"last_seq": store.LastSeq(),
		"limit":    limit,
	})
}
