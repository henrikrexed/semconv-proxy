package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/henrikrexed/semconv-proxy/internal/export"
)

func postJSON(t *testing.T, s *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, req)
	return w
}

func TestBuilderPipelineOK(t *testing.T) {
	s := newTestServer(t)
	body := `{"steps":[
		{"attribute":"enduser.id","action":"redact","signal_types":["trace"]},
		{"attribute":"k8s.pod.name","action":"aggregate","signal_types":["metric"]}
	]}`
	w := postJSON(t, s, "/api/v1/builder/pipeline", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Config   string `json:"config"`
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Filename != "semconv-pipeline.yaml" {
		t.Errorf("filename = %q", resp.Filename)
	}
	if !strings.Contains(resp.Config, "transform/semconv") {
		t.Errorf("config missing processor:\n%s", resp.Config)
	}
	if !strings.Contains(resp.Config, `set(attributes["enduser.id"], "REDACTED")`) {
		t.Errorf("config missing redact statement:\n%s", resp.Config)
	}
}

func TestBuilderPipelineEmptyIsOK(t *testing.T) {
	s := newTestServer(t)
	w := postJSON(t, s, "/api/v1/builder/pipeline", `{"steps":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "No transforms selected") {
		t.Errorf("expected empty marker; body=%s", w.Body.String())
	}
}

func TestBuilderPipelineBadJSON(t *testing.T) {
	s := newTestServer(t)
	w := postJSON(t, s, "/api/v1/builder/pipeline", `{not json`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestBuilderPipelineMethodNotAllowed(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/builder/pipeline", nil)
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
}

func TestBuilderValidateGatedOff(t *testing.T) {
	s := newTestServer(t)
	// Force the weaver resolution to "unavailable" without touching the filesystem.
	s.weaverOnce.Do(func() { s.weaverBin = "" })

	body := `{"manifest":{"schema_url":"https://acme.com/schemas/0.1.0"}}`
	w := postJSON(t, s, "/api/v1/builder/validate", body)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "WEAVER_UNAVAILABLE") {
		t.Errorf("expected WEAVER_UNAVAILABLE code; body=%s", w.Body.String())
	}
}

func TestBuilderValidateMethodNotAllowed(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/builder/validate", nil)
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
}

func TestBuilderValidateBadSchemaURL(t *testing.T) {
	s := newTestServer(t)
	// Pretend the binary is available so decoding/validation is reached; a bogus
	// path is fine because validation rejects the body before the binary runs.
	s.weaverOnce.Do(func() { s.weaverBin = "/nonexistent/weaver" })

	w := postJSON(t, s, "/api/v1/builder/validate", `{"manifest":{"schema_url":"not-a-url"}}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestBuilderValidateIntegration(t *testing.T) {
	if export.LocateWeaver() == "" {
		t.Skip("weaver binary unavailable; skipping validate integration")
	}
	s := newTestServer(t)
	body := `{"manifest":{"schema_url":"https://acme.com/schemas/0.1.0"},
		"groups":[{"namespace":"acme","attributes":[
			{"id":"acme.user.id","type":"string","brief":"user id","stability":"development","examples":["u-1"]}
		]}]}`
	w := postJSON(t, s, "/api/v1/builder/validate", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var res export.ValidationResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	t.Logf("validate: ok=%v exit=%d findings=%d", res.OK, res.ExitCode, len(res.Findings))
}
