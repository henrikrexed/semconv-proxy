package assist

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPProposer is a bring-your-own, OpenAI-compatible chat/completions client.
// The operator points it at any endpoint that speaks the /chat/completions shape
// (OpenAI, Azure OpenAI, a local vLLM/Ollama gateway, …); the API key is injected
// as a bearer token and omitted entirely when empty (local models need none).
//
// It is the only part of the assist feature that performs an outbound network
// call. That call is control-plane, user-triggered, and bounded (one request,
// temperature 0, capped max_tokens, request timeout) — never on the data-plane
// hot path.
type HTTPProposer struct {
	endpoint  string
	model     string
	apiKey    string
	maxTokens int
	client    *http.Client
}

// NewHTTPProposer builds a proposer for the given BYO endpoint. A zero timeout
// leaves the client without its own deadline (the request context still bounds
// the call); a non-positive maxTokens omits the field so the server default
// applies.
func NewHTTPProposer(endpoint, model, apiKey string, timeout time.Duration, maxTokens int) *HTTPProposer {
	return &HTTPProposer{
		endpoint:  endpoint,
		model:     model,
		apiKey:    apiKey,
		maxTokens: maxTokens,
		client:    &http.Client{Timeout: timeout},
	}
}

// Model returns the configured model name for response provenance.
func (h *HTTPProposer) Model() string { return h.model }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Propose sends the prompt to the configured endpoint and returns the model's
// message content. Temperature is pinned to 0 for the most deterministic draft
// we can get; the deterministic validate loop disposes of whatever comes back.
func (h *HTTPProposer) Propose(ctx context.Context, p Prompt) (string, error) {
	payload := chatRequest{
		Model:       h.model,
		Temperature: 0,
		MaxTokens:   h.maxTokens,
		Messages: []chatMessage{
			{Role: "system", Content: p.System},
			{Role: "user", Content: userContent(p)},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("assist: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("assist: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if h.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.apiKey)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("assist: call endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("assist: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("assist: endpoint returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("assist: decode response: %w", err)
	}
	if parsed.Error != nil {
		return "", fmt.Errorf("assist: endpoint error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("assist: endpoint returned no choices")
	}
	return parsed.Choices[0].Message.Content, nil
}

// userContent assembles the user message: the redacted intent followed by the
// metadata-only attribute catalog as JSON. The catalog carries no telemetry
// values, so nothing sensitive crosses the wire here.
func userContent(p Prompt) string {
	cat, _ := json.Marshal(p.Catalog)
	var b strings.Builder
	b.WriteString("Intent:\n")
	b.WriteString(p.Intent)
	b.WriteString("\n\nObserved attributes (metadata only — no values):\n")
	b.Write(cat)
	return b.String()
}
