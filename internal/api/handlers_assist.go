package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/henrikrexed/semconv-proxy/internal/assist"
)

// handleBuilderAssist runs the opt-in WS2-ML assist loop: it turns a
// natural-language intent into a validated draft Collector pipeline. The LLM
// proposes; the deterministic validate loop disposes — every proposed step is
// checked against the observed conventions before any config is emitted, and the
// intent is PII-redacted before it ever reaches the model (ISI-8517).
//
//	POST /api/v1/builder/assist
//
// Body is an assist.Request ({intent, signal_types?}). The feature is off by
// default: when no assist engine is wired the endpoint returns 503
// ASSIST_UNAVAILABLE, the same posture as /suggestions and /collapse-candidates.
// A blank intent is 400; a model whose output cannot be parsed into the pipeline
// schema is 502 (the dispose side refusing to trust blind); a transport failure
// to the BYO endpoint is 502.
func (s *Server) handleBuilderAssist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED")
		return
	}
	if s.assist == nil {
		writeError(w, http.StatusServiceUnavailable, "LLM assist is not enabled; set assist.enabled and a BYO endpoint to use it", "ASSIST_UNAVAILABLE")
		return
	}

	var req assist.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "BAD_REQUEST")
		return
	}

	resp, err := s.assist.Assist(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, assist.ErrEmptyIntent):
			writeError(w, http.StatusBadRequest, "intent is required", "BAD_REQUEST")
		case errors.Is(err, assist.ErrUnparseable):
			writeError(w, http.StatusBadGateway, "the model returned output that is not a valid pipeline draft", "ASSIST_UNPARSEABLE")
		default:
			s.logger.Error("assist request failed", "error", err)
			writeError(w, http.StatusBadGateway, "assist request failed", "ASSIST_ERROR")
		}
		return
	}

	writeJSON(w, http.StatusOK, resp)
}
