package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/henrikrexed/semconv-proxy/internal/assist"
	"github.com/henrikrexed/semconv-proxy/internal/export"
)

// fakeAssist is a static AssistProvider for handler tests.
type fakeAssist struct {
	resp assist.Response
	err  error
	got  assist.Request
}

func (f *fakeAssist) Assist(_ context.Context, req assist.Request) (assist.Response, error) {
	f.got = req
	return f.resp, f.err
}

func TestHandleAssist_UnavailableWhenUnset(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builder/assist", strings.NewReader(`{"intent":"x"}`))
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["code"] != "ASSIST_UNAVAILABLE" {
		t.Errorf("code = %v, want ASSIST_UNAVAILABLE", body["code"])
	}
}

func TestHandleAssist_MethodNotAllowed(t *testing.T) {
	s := newTestServer(t)
	s.SetAssist(&fakeAssist{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/builder/assist", nil)
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
}

func TestHandleAssist_OK(t *testing.T) {
	s := newTestServer(t)
	fa := &fakeAssist{resp: assist.Response{
		SafeIntent:   "drop [REDACTED]",
		Model:        "m",
		ContextAttrs: 3,
		Accepted:     []export.PipelineStep{{Attribute: "user.id", Action: "drop"}},
		Config:       "processors:\n  transform/semconv: {}\n",
	}}
	s.SetAssist(fa)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/builder/assist", strings.NewReader(`{"intent":"drop the secret","signal_types":["log"]}`))
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	if fa.got.Intent != "drop the secret" || len(fa.got.SignalTypes) != 1 {
		t.Errorf("request not forwarded: %+v", fa.got)
	}
	var resp assist.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Accepted) != 1 || resp.Accepted[0].Attribute != "user.id" {
		t.Errorf("accepted = %+v", resp.Accepted)
	}
}

func TestHandleAssist_BadJSON(t *testing.T) {
	s := newTestServer(t)
	s.SetAssist(&fakeAssist{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builder/assist", strings.NewReader(`{not json`))
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestHandleAssist_EmptyIntentIs400(t *testing.T) {
	s := newTestServer(t)
	s.SetAssist(&fakeAssist{err: assist.ErrEmptyIntent})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builder/assist", strings.NewReader(`{"intent":""}`))
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestHandleAssist_UnparseableIs502(t *testing.T) {
	s := newTestServer(t)
	s.SetAssist(&fakeAssist{err: assist.ErrUnparseable})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builder/assist", strings.NewReader(`{"intent":"x"}`))
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["code"] != "ASSIST_UNPARSEABLE" {
		t.Errorf("code = %v", body["code"])
	}
}

func TestHandleAssist_TransportErrorIs502(t *testing.T) {
	s := newTestServer(t)
	s.SetAssist(&fakeAssist{err: errors.New("connection refused")})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builder/assist", strings.NewReader(`{"intent":"x"}`))
	w := httptest.NewRecorder()
	s.handleBuilderAssist(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
}
