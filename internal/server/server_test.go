package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ruet_nightwatch/internal/llm"
)

type stubLLMChecker struct {
	res llm.HealthResult
	err error
}

func (s stubLLMChecker) CheckHealth(ctx context.Context) (llm.HealthResult, error) {
	return s.res, s.err
}

func TestHealthEndpoint(t *testing.T) {
	t.Parallel()

	handler := NewHandler(stubLLMChecker{err: errors.New("llm down")})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health status = %d, want %d", rec.Code, http.StatusOK)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("GET /health Content-Type = %q, want application/json", ct)
	}

	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /health invalid JSON: %v", err)
	}
	if got["status"] != "ok" || len(got) != 1 {
		t.Fatalf("GET /health body = %v, want {\"status\":\"ok\"}", got)
	}
}

func TestHealthMethodNotAllowed(t *testing.T) {
	t.Parallel()

	handler := NewHandler(nil)

	req := httptest.NewRequest(http.MethodPost, "/health", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestLLMHealthEndpointSuccess(t *testing.T) {
	t.Parallel()

	handler := NewHandler(stubLLMChecker{
		res: llm.HealthResult{
			Model:     "gemini-3.5-flash-lite",
			LatencyMS: 120,
			Reply:     "OK",
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/health/llm", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health/llm status = %d, want %d", rec.Code, http.StatusOK)
	}

	var got llmHealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /health/llm invalid JSON: %v", err)
	}
	if got.Status != "ok" || got.LLM != "ok" || got.Model != "gemini-3.5-flash-lite" || got.Reply != "OK" {
		t.Fatalf("unexpected response: %+v", got)
	}
}

func TestLLMHealthEndpointFailure(t *testing.T) {
	t.Parallel()

	handler := NewHandler(stubLLMChecker{
		res: llm.HealthResult{Model: "gemini-3.5-flash-lite", LatencyMS: 45},
		err: errors.New("API key not valid"),
	})

	req := httptest.NewRequest(http.MethodGet, "/health/llm", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /health/llm status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}

	var got llmHealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /health/llm invalid JSON: %v", err)
	}
	if got.Status != "error" || got.LLM != "error" || !strings.Contains(got.Error, "API key not valid") {
		t.Fatalf("unexpected response: %+v", got)
	}
}

func TestLLMHealthMethodNotAllowed(t *testing.T) {
	t.Parallel()

	handler := NewHandler(nil)

	req := httptest.NewRequest(http.MethodPost, "/health/llm", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health/llm status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestDecideStubReturnsJSON(t *testing.T) {
	t.Parallel()

	handler := NewHandler(nil)

	req := httptest.NewRequest(http.MethodPost, "/decide", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /decide stub status = %d, want %d", rec.Code, http.StatusNotImplemented)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("POST /decide Content-Type = %q, want application/json", ct)
	}
}
