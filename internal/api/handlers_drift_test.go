package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/drift"
)

type driftResp struct {
	Events  []drift.Event     `json:"events"`
	Counts  map[string]uint64 `json:"counts"`
	LastSeq uint64            `json:"last_seq"`
	Limit   int               `json:"limit"`
}

func newDriftServer(t *testing.T) (*Server, *dictionary.Dictionary, *drift.Engine) {
	t.Helper()
	dict, err := dictionary.New(&dictionary.Config{ShardCount: 4, PerAttrCap: 100}, slog.Default())
	if err != nil {
		t.Fatalf("new dict: %v", err)
	}
	engine := drift.NewEngine(dict, nil, drift.NewEventStore(100), slog.Default(), nil)
	s := &Server{dict: dict, drift: engine}
	return s, dict, engine
}

func doDrift(t *testing.T, s *Server, query string) (*httptest.ResponseRecorder, driftResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/drift/events"+query, nil)
	rec := httptest.NewRecorder()
	s.handleDriftEvents(rec, req)
	var res driftResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return rec, res
}

func TestDriftEventsUnavailableWhenNil(t *testing.T) {
	s := &Server{}
	rec, _ := doDrift(t, s, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestDriftEventsReturnsHistory(t *testing.T) {
	s, dict, engine := newDriftServer(t)
	engine.Scan(time.Now()) // baseline, empty

	dict.Upsert(&dictionary.AttributeEntry{Name: "custom.a", Type: "int", SignalTypes: []dictionary.SignalType{dictionary.SignalTypeMetric}, Status: dictionary.StatusActive})
	engine.Scan(time.Now())

	rec, res := doDrift(t, s, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(res.Events) != 1 || res.Events[0].Attribute != "custom.a" {
		t.Fatalf("events = %+v, want 1 for custom.a", res.Events)
	}
	if res.Counts[string(drift.EventAttributeAdded)] != 1 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if res.LastSeq == 0 {
		t.Fatal("last_seq should be set")
	}
}

func TestDriftEventsFilterByType(t *testing.T) {
	s, dict, engine := newDriftServer(t)
	engine.Scan(time.Now())
	dict.Upsert(&dictionary.AttributeEntry{Name: "custom.b", Type: "int", Status: dictionary.StatusActive})
	engine.Scan(time.Now())

	_, res := doDrift(t, s, "?type=type_changed")
	if len(res.Events) != 0 {
		t.Fatalf("type_changed events = %d, want 0", len(res.Events))
	}
	_, res = doDrift(t, s, "?type=attribute_added")
	if len(res.Events) != 1 {
		t.Fatalf("attribute_added events = %d, want 1", len(res.Events))
	}
}

func TestDriftEventsMethodNotAllowed(t *testing.T) {
	s, _, _ := newDriftServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/drift/events", nil)
	rec := httptest.NewRecorder()
	s.handleDriftEvents(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}
