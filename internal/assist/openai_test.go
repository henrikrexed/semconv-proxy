package assist

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPProposer_RoundTrip(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"steps\":[]}"}}]}`))
	}))
	defer srv.Close()

	p := NewHTTPProposer(srv.URL, "my-model", "tok-123", 5*time.Second, 256)
	out, err := p.Propose(context.Background(), Prompt{
		System:  "sys",
		Intent:  "drop user.id",
		Catalog: []CatalogAttr{{Name: "user.id", Type: "string", SignalTypes: []string{"log"}, Cardinality: 9}},
	})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if out != `{"steps":[]}` {
		t.Errorf("content = %q", out)
	}
	if gotAuth != "Bearer tok-123" {
		t.Errorf("auth = %q, want Bearer tok-123", gotAuth)
	}
	// The request body must carry model + messages, and must NOT contain raw
	// telemetry values — only the metadata catalog (names/types/cardinality).
	var req chatRequest
	if err := json.Unmarshal([]byte(gotBody), &req); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	if req.Model != "my-model" || req.MaxTokens != 256 || req.Temperature != 0 {
		t.Errorf("req meta = %+v", req)
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != "system" || req.Messages[1].Role != "user" {
		t.Fatalf("messages = %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[1].Content, "user.id") {
		t.Errorf("user message missing catalog: %q", req.Messages[1].Content)
	}
}

func TestHTTPProposer_OmitsAuthWhenNoKey(t *testing.T) {
	var sawAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawAuth = r.Header["Authorization"]
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer srv.Close()

	p := NewHTTPProposer(srv.URL, "m", "", time.Second, 0)
	if _, err := p.Propose(context.Background(), Prompt{}); err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if sawAuth {
		t.Error("Authorization header sent despite empty key")
	}
}

func TestHTTPProposer_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	p := NewHTTPProposer(srv.URL, "m", "", time.Second, 0)
	_, err := p.Propose(context.Background(), Prompt{})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v, want 429", err)
	}
}

func TestHTTPProposer_APIErrorField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"message":"bad model"}}`))
	}))
	defer srv.Close()

	p := NewHTTPProposer(srv.URL, "m", "", time.Second, 0)
	_, err := p.Propose(context.Background(), Prompt{})
	if err == nil || !strings.Contains(err.Error(), "bad model") {
		t.Fatalf("err = %v, want bad model", err)
	}
}
