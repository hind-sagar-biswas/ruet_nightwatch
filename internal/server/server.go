package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"ruet_nightwatch/internal/llm"
)

// LLMHealthChecker verifies live connectivity to the Gemini API.
type LLMHealthChecker interface {
	CheckHealth(ctx context.Context) (llm.HealthResult, error)
}

type healthResponse struct {
	Status string `json:"status"`
}

type llmHealthResponse struct {
	Status    string `json:"status"`
	LLM       string `json:"llm"`
	Model     string `json:"model,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Reply     string `json:"reply,omitempty"`
	Error     string `json:"error,omitempty"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// NewHandler constructs the HTTP router for the Night Watch service.
func NewHandler(llmChecker LLMHealthChecker) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /health/llm", makeLLMHealthHandler(llmChecker))
	mux.HandleFunc("POST /decide", handleDecideStub)
	return mux
}

// NewHTTPServer creates an http.Server configured with safe timeouts for Render and the 8s /decide SLA.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

func makeLLMHealthHandler(checker LLMHealthChecker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if checker == nil {
			writeJSON(w, http.StatusServiceUnavailable, llmHealthResponse{
				Status: "error",
				LLM:    "error",
				Error:  "llm checker is not configured",
			})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()

		res, err := checker.CheckHealth(ctx)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, llmHealthResponse{
				Status:    "error",
				LLM:       "error",
				Model:     res.Model,
				LatencyMS: res.LatencyMS,
				Error:     err.Error(),
			})
			return
		}

		writeJSON(w, http.StatusOK, llmHealthResponse{
			Status:    "ok",
			LLM:       "ok",
			Model:     res.Model,
			LatencyMS: res.LatencyMS,
			Reply:     res.Reply,
		})
	}
}

func handleDecideStub(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, errorResponse{Error: "NOT_IMPLEMENTED"})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
