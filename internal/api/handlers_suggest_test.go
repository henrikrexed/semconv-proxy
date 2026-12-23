package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/suggest"
)

type suggestResp struct {
	Total       int                  `json:"total"`
	Returned    int                  `json:"returned"`
	Limit       int                  `json:"limit"`
	Summary     map[string]int       `json:"summary"`
	Suggestions []suggest.Suggestion `json:"suggestions"`
}

func newSuggestServer(t *testing.T) (*Server, *dictionary.Dictionary, *cardinality.Tracker) {
	t.Helper()
	dict, err := dictionary.New(&dictionary.Config{ShardCount: 4, GlobalBudget: 10000, PerAttrCap: 100}, slog.Default())
	if err != nil {
		t.Fatalf("new dict: %v", err)
	}
	tracker := cardinality.NewTracker(10000, 100, slog.Default())
	// nil registry: classification rules fall back to entry classification (none
	// set here), so cards come from the cardinality and PII rules.
	engine := suggest.NewEngine(dict, nil, tracker, suggest.Config{HighCardinalityThreshold: 50, PerAttrCap: 100})
	s := &Server{dict: dict, tracker: tracker, suggest: engine}
	return s, dict, tracker
}

func doSuggest(t *testing.T, s *Server, query string) (*httptest.ResponseRecorder, suggestResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/suggestions"+query, nil)
	rec := httptest.NewRecorder()
	s.handleSuggestions(rec, req)
	var res suggestResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return rec, res
}

func TestSuggestUnavailableWhenNil(t *testing.T) {
	s := &Server{}
	rec, _ := doSuggest(t, s, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestSuggestMethodNotAllowed(t *testing.T) {
	s, _, _ := newSuggestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/suggestions", nil)
	rec := httptest.NewRecorder()
	s.handleSuggestions(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestSuggestReturnsCards(t *testing.T) {
	s, dict, tracker := newSuggestServer(t)

	// A high-cardinality attribute (60 > threshold 50).
	dict.Upsert(&dictionary.AttributeEntry{Name: "http.target", Type: "string", SignalTypes: []dictionary.SignalType{dictionary.SignalTypeTrace}, Status: dictionary.StatusActive})
	for i := 0; i < 60; i++ {
		tracker.TrackValue("http.target", "/p/"+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	// A PII-shaped attribute by name.
	dict.Upsert(&dictionary.AttributeEntry{Name: "user.email", Type: "string", SignalTypes: []dictionary.SignalType{dictionary.SignalTypeLog}, Status: dictionary.StatusActive})

	rec, res := doSuggest(t, s, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if res.Total == 0 {
		t.Fatal("expected some suggestions")
	}

	var sawRedact, sawDrop bool
	for _, c := range res.Suggestions {
		if c.Rule == suggest.RulePIIShaped && c.Action == suggest.ActionRedact {
			sawRedact = true
		}
		if c.Rule == suggest.RuleHighCardinality && c.Action == suggest.ActionDrop {
			sawDrop = true
		}
	}
	if !sawRedact {
		t.Error("expected a redact card for user.email")
	}
	if !sawDrop {
		t.Error("expected a drop card for http.target")
	}
}

func TestSuggestFilterByAction(t *testing.T) {
	s, dict, _ := newSuggestServer(t)
	dict.Upsert(&dictionary.AttributeEntry{Name: "user.password", Type: "string", SignalTypes: []dictionary.SignalType{dictionary.SignalTypeLog}, Status: dictionary.StatusActive})

	_, res := doSuggest(t, s, "?action=redact")
	if res.Returned == 0 {
		t.Fatal("expected redact cards")
	}
	for _, c := range res.Suggestions {
		if c.Action != suggest.ActionRedact {
			t.Errorf("filter leaked action %q", c.Action)
		}
	}
	// Summary always reflects the full set, not the filtered view.
	if res.Summary[string(suggest.ActionRedact)] == 0 {
		t.Error("summary should tally redact across the full set")
	}
}
