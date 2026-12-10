package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultInteractionsURL = "https://generativelanguage.googleapis.com/v1beta/interactions"
	defaultModel           = "gemini-3.5-flash-lite"
	defaultFallbackModel   = "gemini-4-hydrogen"
	apiRevision            = "2026-05-20"
)

// ErrMissingAPIKey is returned when neither GEMINI_API_KEYS nor GEMINI_API_KEY is configured.
var ErrMissingAPIKey = errors.New("GEMINI_API_KEY is not set")

// Client calls the Gemini Interactions REST API with optional multi-key round-robin and 429/503 failover.
type Client struct {
	apiKeys        []string
	rrCounter      atomic.Uint64
	model          string
	models         []string
	explicitModels bool
	endpoint       string
	httpClient     *http.Client
}

// KeyModelCheck reports the health check result for one (API key, model) pair.
type KeyModelCheck struct {
	KeyIndex  int    `json:"key_index"`
	KeyHint   string `json:"key_hint"`
	Model     string `json:"model"`
	Status    string `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Reply     string `json:"reply,omitempty"`
	Error     string `json:"error,omitempty"`
}

// HealthResult reports the outcome of an LLM connectivity check across all keys and models.
type HealthResult struct {
	Model          string          `json:"model"`
	KeysConfigured int             `json:"keys_configured,omitempty"`
	LatencyMS      int64           `json:"latency_ms"`
	Reply          string          `json:"reply,omitempty"`
	Checks         []KeyModelCheck `json:"checks,omitempty"`
}

// Config configures a Client. Zero values fall back to safe defaults.
type Config struct {
	APIKey        string
	APIKeys       []string
	Model         string
	FallbackModel string
	Models        []string
	Endpoint      string
	HTTPClient    *http.Client
}

// NewClient constructs a Gemini Interactions API client.
func NewClient(cfg Config) *Client {
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultModel
	}
	fallback := strings.TrimSpace(cfg.FallbackModel)
	if fallback == "" {
		fallback = defaultFallbackModel
	}
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = defaultInteractionsURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		tr := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   3 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   3 * time.Second,
			ResponseHeaderTimeout: 4500 * time.Millisecond,
			IdleConnTimeout:       60 * time.Second,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
		}
		httpClient = &http.Client{
			Timeout:   15 * time.Second,
			Transport: tr,
		}
	}

	keys := collectStrings(cfg.APIKeys, cfg.APIKey)
	var models []string
	if len(cfg.Models) > 0 {
		models = collectStrings(cfg.Models)
	} else {
		models = collectStrings(nil, model, fallback)
	}

	return &Client{
		apiKeys:        keys,
		model:          model,
		models:         models,
		explicitModels: len(cfg.Models) > 0,
		endpoint:       endpoint,
		httpClient:     httpClient,
	}
}

func collectStrings(list []string, extra ...string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		k := strings.TrimSpace(raw)
		if k == "" {
			return
		}
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, k := range list {
		add(k)
	}
	for _, k := range extra {
		add(k)
	}
	return out
}

// NewClientFromEnv builds a Client using GEMINI_API_KEYS (comma-separated) or GEMINI_API_KEY,
// plus GEMINI_MODEL, GEMINI_FALLBACK_MODEL, GEMINI_MODELS, and GEMINI_INTERACTIONS_URL.
func NewClientFromEnv() *Client {
	var keys []string
	if multi := os.Getenv("GEMINI_API_KEYS"); multi != "" {
		keys = strings.Split(multi, ",")
	}
	var models []string
	if multiModels := os.Getenv("GEMINI_MODELS"); multiModels != "" {
		models = strings.Split(multiModels, ",")
	}
	return NewClient(Config{
		APIKey:        os.Getenv("GEMINI_API_KEY"),
		APIKeys:       keys,
		Model:         os.Getenv("GEMINI_MODEL"),
		FallbackModel: os.Getenv("GEMINI_FALLBACK_MODEL"),
		Models:        models,
		Endpoint:      os.Getenv("GEMINI_INTERACTIONS_URL"),
	})
}

// Configured reports whether at least one API key is present.
func (c *Client) Configured() bool {
	return c != nil && len(c.apiKeys) > 0
}

// KeyCount returns the number of configured API keys.
func (c *Client) KeyCount() int {
	if c == nil {
		return 0
	}
	return len(c.apiKeys)
}

// Model returns the active model name.
func (c *Client) Model() string {
	if c == nil || c.model == "" {
		return defaultModel
	}
	return c.model
}

func (c *Client) nextKeyStart() int {
	if len(c.apiKeys) <= 1 {
		return 0
	}
	n := c.rrCounter.Add(1) - 1
	return int(n % uint64(len(c.apiKeys)))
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

// CheckHealth verifies every configured API key against every configured model via the Interactions API.
func (c *Client) CheckHealth(ctx context.Context) (HealthResult, error) {
	start := time.Now()
	res := HealthResult{
		Model:          c.Model(),
		KeysConfigured: c.KeyCount(),
	}

	if !c.Configured() {
		return res, ErrMissingAPIKey
	}

	models := c.models
	if len(models) == 0 {
		models = []string{c.Model()}
	}

	total := len(c.apiKeys) * len(models)
	checks := make([]KeyModelCheck, total)

	// Run each key concurrently, probing its models sequentially so no single key
	// receives simultaneous back-to-back requests at the exact same millisecond.
	var wg sync.WaitGroup
	for ki, key := range c.apiKeys {
		wg.Add(1)
		go func(keyIdx int, apiKey string) {
			defer wg.Done()
			for mi, mdl := range models {
				slot := keyIdx*len(models) + mi
				if ctx.Err() != nil {
					checks[slot] = KeyModelCheck{
						KeyIndex: keyIdx,
						KeyHint:  maskKey(apiKey),
						Model:    mdl,
						Status:   "error",
						Error:    ctx.Err().Error(),
					}
					continue
				}
				cStart := time.Now()
				store := false
				reqBody := interactionRequest{
					Model: mdl,
					Input: "Reply with OK.",
					Store: &store,
					GenerationConfig: &generationConfig{
						MaxOutputTokens: 16,
						ThinkingLevel:   thinkingLevelForModel(mdl),
					},
				}
				payload, err := json.Marshal(reqBody)
				if err != nil {
					checks[slot] = KeyModelCheck{
						KeyIndex:  keyIdx,
						KeyHint:   maskKey(apiKey),
						Model:     mdl,
						Status:    "error",
						LatencyMS: time.Since(cStart).Milliseconds(),
						Error:     err.Error(),
					}
					continue
				}
				parsed, err := c.probeKeyModelWithRetry(ctx, payload, apiKey)
				lat := time.Since(cStart).Milliseconds()
				if err != nil {
					checks[slot] = KeyModelCheck{
						KeyIndex:  keyIdx,
						KeyHint:   maskKey(apiKey),
						Model:     mdl,
						Status:    "error",
						LatencyMS: lat,
						Error:     err.Error(),
					}
					continue
				}
				checks[slot] = KeyModelCheck{
					KeyIndex:  keyIdx,
					KeyHint:   maskKey(apiKey),
					Model:     mdl,
					Status:    "ok",
					LatencyMS: lat,
					Reply:     extractReplyText(parsed.Steps),
				}
			}
		}(ki, key)
	}
	wg.Wait()

	res.LatencyMS = time.Since(start).Milliseconds()
	res.Checks = checks

	var errs []string
	for _, ch := range checks {
		if ch.Status == "ok" {
			if res.Reply == "" && ch.Reply != "" {
				res.Reply = ch.Reply
			}
		} else if c.explicitModels || ch.Model == c.Model() {
			errs = append(errs, fmt.Sprintf("key[%d](%s)/%s: %s", ch.KeyIndex, ch.KeyHint, ch.Model, ch.Error))
		}
	}
	if len(errs) > 0 {
		return res, errors.New(strings.Join(errs, "; "))
	}
	return res, nil
}

func thinkingLevelForModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(m, "gemini-4") || strings.HasPrefix(m, "gemini-3.8") {
		return "low"
	}
	return "minimal"
}

func (c *Client) probeKeyModelWithRetry(ctx context.Context, payload []byte, apiKey string) (interactionResponse, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				return interactionResponse{}, lastErr
			}
			return interactionResponse{}, ctx.Err()
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		parsed, retryable, err := c.doSingleInteraction(probeCtx, payload, apiKey, 1<<20)
		cancel()
		if err == nil {
			return parsed, nil
		}
		lastErr = err
		if !retryable {
			return interactionResponse{}, err
		}
	}
	return interactionResponse{}, lastErr
}

func maskKey(key string) string {
	if len(key) <= 6 {
		return "***"
	}
	return "..." + key[len(key)-4:]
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

	parsed, err := c.doInteractionWithFailover(ctx, reqBody, 2<<20)
	if err != nil {
		return "", err
	}

	reply := extractReplyText(parsed.Steps)
	if reply == "" {
		return "", errors.New("empty model_output in interaction response")
	}
	return reply, nil
}

func (c *Client) doInteractionWithFailover(ctx context.Context, reqBody interactionRequest, maxBytes int64) (interactionResponse, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return interactionResponse{}, fmt.Errorf("marshal request: %w", err)
	}

	startIdx := c.nextKeyStart()
	attempts := len(c.apiKeys)
	var lastErr error

	for offset := 0; offset < attempts; offset++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				return interactionResponse{}, lastErr
			}
			return interactionResponse{}, fmt.Errorf("gemini request failed: %w", ctx.Err())
		}

		apiKey := c.apiKeys[(startIdx+offset)%len(c.apiKeys)]
		parsed, retryable, callErr := c.doSingleInteraction(ctx, payload, apiKey, maxBytes)
		if callErr == nil {
			return parsed, nil
		}
		lastErr = callErr
		if !retryable {
			return interactionResponse{}, callErr
		}
	}

	return interactionResponse{}, lastErr
}

func (c *Client) doSingleInteraction(ctx context.Context, payload []byte, apiKey string, maxBytes int64) (interactionResponse, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return interactionResponse{}, false, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)
	req.Header.Set("Api-Revision", apiRevision)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return interactionResponse{}, ctx.Err() == nil, fmt.Errorf("gemini request failed: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return interactionResponse{}, false, fmt.Errorf("read gemini response: %w", err)
	}

	var parsed interactionResponse
	_ = json.Unmarshal(bodyBytes, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if parsed.Error != nil && parsed.Error.Message != "" {
			return interactionResponse{}, retryable, fmt.Errorf("gemini api %d (%s): %s", resp.StatusCode, parsed.Error.Status, parsed.Error.Message)
		}
		return interactionResponse{}, retryable, fmt.Errorf("gemini api returned status %d", resp.StatusCode)
	}

	if len(parsed.Errors) > 0 && parsed.Errors[0].Message != "" {
		return interactionResponse{}, false, fmt.Errorf("interaction error: %s", parsed.Errors[0].Message)
	}
	if parsed.Status != "" && parsed.Status != "completed" {
		return interactionResponse{}, false, fmt.Errorf("unexpected interaction status: %s", parsed.Status)
	}
	return parsed, false, nil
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
