package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	defaultInteractionsURL = "https://generativelanguage.googleapis.com/v1beta/interactions"
	defaultModel           = "gemini-3.5-flash-lite"
	apiRevision            = "2026-05-20"
)

// ErrMissingAPIKey is returned when GEMINI_API_KEY is not configured.
var ErrMissingAPIKey = errors.New("GEMINI_API_KEY is not set")

// Client calls the Gemini Interactions REST API.
type Client struct {
	apiKey     string
	model      string
	endpoint   string
	httpClient *http.Client
}

// HealthResult reports the outcome of an LLM connectivity check.
type HealthResult struct {
	Model     string `json:"model"`
	LatencyMS int64  `json:"latency_ms"`
	Reply     string `json:"reply,omitempty"`
}

// Config configures a Client. Zero values fall back to safe defaults.
type Config struct {
	APIKey     string
	Model      string
	Endpoint   string
	HTTPClient *http.Client
}

// NewClient constructs a Gemini Interactions API client.
func NewClient(cfg Config) *Client {
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultModel
	}
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = defaultInteractionsURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{
		apiKey:     strings.TrimSpace(cfg.APIKey),
		model:      model,
		endpoint:   endpoint,
		httpClient: httpClient,
	}
}

// NewClientFromEnv builds a Client using GEMINI_API_KEY, GEMINI_MODEL, and GEMINI_INTERACTIONS_URL.
func NewClientFromEnv() *Client {
	return NewClient(Config{
		APIKey:   os.Getenv("GEMINI_API_KEY"),
		Model:    os.Getenv("GEMINI_MODEL"),
		Endpoint: os.Getenv("GEMINI_INTERACTIONS_URL"),
	})
}

// Configured reports whether an API key is present.
func (c *Client) Configured() bool {
	return c != nil && c.apiKey != ""
}

// Model returns the active model name.
func (c *Client) Model() string {
	if c == nil || c.model == "" {
		return defaultModel
	}
	return c.model
}

type ResponseFormat struct {
	Type     string `json:"type"`
	MimeType string `json:"mime_type"`
	Schema   any    `json:"schema,omitempty"`
}

type interactionRequest struct {
	Model             string            `json:"model"`
	Input             string            `json:"input"`
	SystemInstruction string            `json:"system_instruction,omitempty"`
	Store             *bool             `json:"store,omitempty"`
	ResponseFormat    *ResponseFormat   `json:"response_format,omitempty"`
	GenerationConfig  *generationConfig `json:"generation_config,omitempty"`
}

type generationConfig struct {
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	ThinkingLevel   string `json:"thinking_level,omitempty"`
}

type interactionResponse struct {
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Model  string            `json:"model"`
	Steps  []interactionStep `json:"steps"`
	Errors []apiErrorDetail  `json:"errors"`
	Error  *apiErrorEnvelope `json:"error"`
}

type interactionStep struct {
	Type    string               `json:"type"`
	Content []interactionContent `json:"content"`
}

type interactionContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type apiErrorEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

type apiErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// CheckHealth verifies that GEMINI_API_KEY and the configured model work via the Interactions API.
func (c *Client) CheckHealth(ctx context.Context) (HealthResult, error) {
	start := time.Now()
	res := HealthResult{Model: c.Model()}

	if !c.Configured() {
		return res, ErrMissingAPIKey
	}

	store := false
	reqBody := interactionRequest{
		Model: c.Model(),
		Input: "Reply with OK.",
		Store: &store,
		GenerationConfig: &generationConfig{
			MaxOutputTokens: 16,
			ThinkingLevel:   "minimal",
		},
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		res.LatencyMS = time.Since(start).Milliseconds()
		return res, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		res.LatencyMS = time.Since(start).Milliseconds()
		return res, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)
	req.Header.Set("Api-Revision", apiRevision)

	resp, err := c.httpClient.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		return res, fmt.Errorf("gemini request failed: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return res, fmt.Errorf("read gemini response: %w", err)
	}

	var parsed interactionResponse
	_ = json.Unmarshal(bodyBytes, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if parsed.Error != nil && parsed.Error.Message != "" {
			return res, fmt.Errorf("gemini api %d (%s): %s", resp.StatusCode, parsed.Error.Status, parsed.Error.Message)
		}
		return res, fmt.Errorf("gemini api returned status %d", resp.StatusCode)
	}

	if len(parsed.Errors) > 0 && parsed.Errors[0].Message != "" {
		return res, fmt.Errorf("interaction error: %s", parsed.Errors[0].Message)
	}
	if parsed.Status != "" && parsed.Status != "completed" {
		return res, fmt.Errorf("unexpected interaction status: %s", parsed.Status)
	}

	res.Reply = extractReplyText(parsed.Steps)
	if res.Model == "" && parsed.Model != "" {
		res.Model = parsed.Model
	}
	return res, nil
}

// InteractJSON sends a structured JSON-output request to the Gemini Interactions API.
// If modelOverride is empty, c.Model() is used.
func (c *Client) InteractJSON(
	ctx context.Context,
	modelOverride string,
	systemInstruction string,
	input string,
	schema any,
	maxOutputTokens int,
	thinkingLevel string,
) (string, error) {
	if !c.Configured() {
		return "", ErrMissingAPIKey
	}

	model := strings.TrimSpace(modelOverride)
	if model == "" {
		model = c.Model()
	}

	store := false
	reqBody := interactionRequest{
		Model:             model,
		Input:             input,
		SystemInstruction: systemInstruction,
		Store:             &store,
		ResponseFormat: &ResponseFormat{
			Type:     "text",
			MimeType: "application/json",
			Schema:   schema,
		},
	}
	if maxOutputTokens > 0 || thinkingLevel != "" {
		reqBody.GenerationConfig = &generationConfig{
			MaxOutputTokens: maxOutputTokens,
			ThinkingLevel:   thinkingLevel,
		}
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)
	req.Header.Set("Api-Revision", apiRevision)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gemini request failed: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("read gemini response: %w", err)
	}

	var parsed interactionResponse
	_ = json.Unmarshal(bodyBytes, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if parsed.Error != nil && parsed.Error.Message != "" {
			return "", fmt.Errorf("gemini api %d (%s): %s", resp.StatusCode, parsed.Error.Status, parsed.Error.Message)
		}
		return "", fmt.Errorf("gemini api returned status %d", resp.StatusCode)
	}
	if len(parsed.Errors) > 0 && parsed.Errors[0].Message != "" {
		return "", fmt.Errorf("interaction error: %s", parsed.Errors[0].Message)
	}
	if parsed.Status != "" && parsed.Status != "completed" {
		return "", fmt.Errorf("unexpected interaction status: %s", parsed.Status)
	}

	reply := extractReplyText(parsed.Steps)
	if reply == "" {
		return "", errors.New("empty model_output in interaction response")
	}
	return reply, nil
}

func extractReplyText(steps []interactionStep) string {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Type != "model_output" {
			continue
		}
		var parts []string
		for _, c := range steps[i].Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				parts = append(parts, strings.TrimSpace(c.Text))
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	return ""
}
