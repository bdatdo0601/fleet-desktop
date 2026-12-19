// Package llm implements a zero-dependency OpenRouter HTTP client supporting text chat,
// vision chat (base64 JPEG), and typed Jev Decisions API calls.
package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the OpenRouter API v1 base URL.
	DefaultBaseURL = "https://openrouter.ai/api/v1"
	// DefaultPlannerModel is the fast text model for Branch C sequence planning.
	DefaultPlannerModel = "anthropic/claude-haiku-4.5"
	// DefaultVisionModel is the low-latency vision model for Branch A coarse triage.
	DefaultVisionModel = "google/gemini-2.5-flash"
	// DefaultDecisionModel is the typed Jev decision backend.
	DefaultDecisionModel = "typesafe/jev-1.16"
	httpTimeout          = 45 * time.Second
)

// Usage tracks token counts returned by an LLM call.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// DecisionQuestion defines one typed question for the /api/alpha/decisions endpoint.
type DecisionQuestion struct {
	ID           string            `json:"id"`
	Type         string            `json:"type"` // "noul" | "choice" | "score" | "box"
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

// DecisionResult holds one answer returned by /api/alpha/decisions.
type DecisionResult struct {
	Value       any     `json:"value"`
	Probability float64 `json:"probability,omitempty"`
	Choice      string  `json:"choice,omitempty"`
}

// Provider abstracts LLM and Decision calls so the Brain is unit-testable offline.
type Provider interface {
	ChatText(ctx context.Context, model, system, user string) (string, Usage, error)
	ChatVision(ctx context.Context, model, system, user string, jpegBytes []byte) (string, Usage, error)
	Decide(ctx context.Context, model string, state map[string]any, questions []DecisionQuestion) (map[string]DecisionResult, error)
}

// Client is a pure-Go HTTP client for OpenRouter-compatible APIs.
type Client struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
}

// NewClient constructs a Client from an API key and optional base URL.
func NewClient(apiKey, baseURL string) *Client {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	return &Client{
		APIKey:     strings.TrimSpace(apiKey),
		BaseURL:    base,
		HTTPClient: &http.Client{Timeout: httpTimeout},
	}
}

// Configured reports whether an API key is available.
func (c *Client) Configured() bool {
	return c != nil && strings.TrimSpace(c.APIKey) != ""
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: httpTimeout}
}

// ChatText sends a text-only chat completion request.
func (c *Client) ChatText(ctx context.Context, model, system, user string) (string, Usage, error) {
	if strings.TrimSpace(model) == "" {
		model = DefaultPlannerModel
	}
	messages := []map[string]any{
		{"role": "system", "content": system},
		{"role": "user", "content": user},
	}
	return c.chat(ctx, model, messages)
}

// ChatVision sends a multimodal chat completion request with an inline base64 JPEG.
func (c *Client) ChatVision(ctx context.Context, model, system, user string, jpegBytes []byte) (string, Usage, error) {
	if strings.TrimSpace(model) == "" {
		model = DefaultVisionModel
	}
	dataURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes)
	messages := []map[string]any{
		{"role": "system", "content": system},
		{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": user},
				{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
			},
		},
	}
	return c.chat(ctx, model, messages)
}

func (c *Client) chat(ctx context.Context, model string, messages []map[string]any) (string, Usage, error) {
	if !c.Configured() {
		return "", Usage{}, errors.New("OPENROUTER_API_KEY is not configured")
	}
	payload := map[string]any{
		"model":       model,
		"messages":    messages,
		"temperature": 0,
	}
	if strings.Contains(strings.ToLower(c.BaseURL), "openrouter.ai") {
		payload["provider"] = map[string]any{"zdr": true}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", Usage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return "", Usage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Title", "fleet-desktop")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", Usage{}, c.scrubErr(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", Usage{}, fmt.Errorf("llm HTTP %d: %s", resp.StatusCode, c.scrub(strings.TrimSpace(string(body))))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", Usage{}, fmt.Errorf("decode llm response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", parsed.Usage, errors.New("llm returned no choices")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), parsed.Usage, nil
}

func (c *Client) decisionsURL() string {
	trimmed := strings.TrimRight(c.BaseURL, "/")
	if base, ok := strings.CutSuffix(trimmed, "/api/v1"); ok {
		return base + "/api/alpha/decisions"
	}
	return trimmed + "/api/alpha/decisions"
}

// Decide evaluates typed questions via OpenRouter /api/alpha/decisions (Jev).
func (c *Client) Decide(ctx context.Context, model string, state map[string]any, questions []DecisionQuestion) (map[string]DecisionResult, error) {
	if !c.Configured() {
		return nil, errors.New("OPENROUTER_API_KEY is not configured")
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultDecisionModel
	}
	qMap := make(map[string]any, len(questions))
	for _, q := range questions {
		entry := map[string]any{
			"type":         q.Type,
			"instructions": q.Instructions,
		}
		if len(q.Criteria) > 0 {
			entry["criteria"] = q.Criteria
		}
		qMap[q.ID] = entry
	}
	payload := map[string]any{
		"model":     model,
		"state":     state,
		"questions": qMap,
	}
	if strings.Contains(strings.ToLower(c.BaseURL), "openrouter.ai") {
		payload["provider"] = map[string]any{"zdr": true}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.decisionsURL(), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, c.scrubErr(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("decisions HTTP %d: %s", resp.StatusCode, c.scrub(strings.TrimSpace(string(body))))
	}

	var parsed struct {
		Decisions map[string]DecisionResult `json:"decisions"`
		Answers   map[string]DecisionResult `json:"answers"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode decisions response: %w", err)
	}
	if len(parsed.Decisions) > 0 {
		return parsed.Decisions, nil
	}
	return parsed.Answers, nil
}

func (c *Client) scrub(s string) string {
	if c.APIKey != "" {
		return strings.ReplaceAll(s, c.APIKey, "[REDACTED]")
	}
	return s
}

func (c *Client) scrubErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(c.scrub(err.Error()))
}
