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
	"ruet_nightwatch/internal/session"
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

	handler := NewHandler(stubLLMChecker{err: errors.New("llm down")}, nil)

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

	handler := NewHandler(nil, nil)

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
	}, nil)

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
	}, nil)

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

	handler := NewHandler(nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/health/llm", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health/llm status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestDecideWithSessionManager(t *testing.T) {
	t.Parallel()

	mgr := session.NewManager(nil)
	handler := NewHandler(nil, mgr)

	// Invalid JSON -> 400 MALFORMED_JSON.
	req := httptest.NewRequest(http.MethodPost, "/decide", strings.NewReader(`{`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /decide malformed status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rec.Body.String(), `"MALFORMED_JSON"`) {
		t.Fatalf("expected MALFORMED_JSON, got %s", rec.Body.String())
	}

	// Valid SESSION_START -> 200 ACK.
	startPayload := `{
		"session_id":"S-1","seq":1,"type":"SESSION_START",
		"ts":"2026-12-10T22:00:00+06:00","received_at":"2026-12-10T22:00:00+06:00",
		"config":{
			"night_start":"2026-12-10T22:00:00+06:00","night_end":"2026-12-11T04:00:00+06:00",
			"hold_capacity_per_hour":5,"gap_timeout_ms":1500,
			"accounts":[{"account_id":"A-1","customer_id":"C-1","balance":1000}],
			"rules":{"version":"R-1","default":{"decision":"APPROVE","reason":"NONE"},"rules":[]}
		}
	}`
	req2 := httptest.NewRequest(http.MethodPost, "/decide", strings.NewReader(startPayload))
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /decide SESSION_START status = %d, want %d (%s)", rec2.Code, http.StatusOK, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"decision":"ACK"`) {
		t.Fatalf("expected ACK body, got %s", rec2.Body.String())
	}
}

func TestTrailingSlashRoutes(t *testing.T) {
	t.Parallel()

	mgr := session.NewManager(nil)
	handler := NewHandler(nil, mgr)

	// GET /health/ should return 200 {"status":"ok"}
	reqHealth := httptest.NewRequest(http.MethodGet, "/health/", nil)
	recHealth := httptest.NewRecorder()
	handler.ServeHTTP(recHealth, reqHealth)
	if recHealth.Code != http.StatusOK {
		t.Fatalf("GET /health/ status = %d, want %d", recHealth.Code, http.StatusOK)
	}

	// GET /health/unknown should still return 404 (not matched as subtree)
	reqUnknown := httptest.NewRequest(http.MethodGet, "/health/unknown", nil)
	recUnknown := httptest.NewRecorder()
	handler.ServeHTTP(recUnknown, reqUnknown)
	if recUnknown.Code != http.StatusNotFound {
		t.Fatalf("GET /health/unknown status = %d, want %d", recUnknown.Code, http.StatusNotFound)
	}

	// POST /decide/ should route to decide handler
	reqDecide := httptest.NewRequest(http.MethodPost, "/decide/", strings.NewReader(`{`))
	recDecide := httptest.NewRecorder()
	handler.ServeHTTP(recDecide, reqDecide)
	if recDecide.Code != http.StatusBadRequest {
		t.Fatalf("POST /decide/ status = %d, want %d", recDecide.Code, http.StatusBadRequest)
	}
}
