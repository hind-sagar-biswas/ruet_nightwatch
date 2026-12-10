package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"ruet_nightwatch/internal/llm"
)

// LLMHealthChecker verifies live connectivity to the Gemini API.
type LLMHealthChecker interface {
	CheckHealth(ctx context.Context) (llm.HealthResult, error)
}

// DecideHandler handles a raw JSON POST /decide payload and returns HTTP status and JSON body.
type DecideHandler interface {
	HandleRequest(ctx context.Context, rawBody []byte) (int, []byte)
}

type healthResponse struct {
	Status string `json:"status"`
}

type llmHealthResponse struct {
	Status         string              `json:"status"`
	LLM            string              `json:"llm"`
	Model          string              `json:"model,omitempty"`
	KeysConfigured int                 `json:"keys_configured,omitempty"`
	LatencyMS      int64               `json:"latency_ms,omitempty"`
	Reply          string              `json:"reply,omitempty"`
	Checks         []llm.KeyModelCheck `json:"checks,omitempty"`
	Error          string              `json:"error,omitempty"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// NewHandler constructs the HTTP router for the Night Watch service.
func NewHandler(llmChecker LLMHealthChecker, decideHandler DecideHandler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /health/{$}", handleHealth)
	mux.HandleFunc("GET /health/llm", makeLLMHealthHandler(llmChecker))
	mux.HandleFunc("POST /decide", makeDecideHandler(decideHandler))
	mux.HandleFunc("POST /decide/{$}", makeDecideHandler(decideHandler))
	return mux
}

// NewHTTPServer creates an http.Server configured with safe timeouts for Render and the 8s /decide SLA.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      25 * time.Second,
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

		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()

		res, err := checker.CheckHealth(ctx)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, llmHealthResponse{
				Status:         "error",
				LLM:            "error",
				Model:          res.Model,
				KeysConfigured: res.KeysConfigured,
				LatencyMS:      res.LatencyMS,
				Checks:         res.Checks,
				Error:          err.Error(),
			})
			return
		}

		writeJSON(w, http.StatusOK, llmHealthResponse{
			Status:         "ok",
			LLM:            "ok",
			Model:          res.Model,
			KeysConfigured: res.KeysConfigured,
			LatencyMS:      res.LatencyMS,
			Reply:          res.Reply,
			Checks:         res.Checks,
		})
	}
}

func makeDecideHandler(h DecideHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h == nil {
			writeJSON(w, http.StatusNotImplemented, errorResponse{Error: "NOT_IMPLEMENTED"})
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: "MALFORMED_JSON"})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 7800*time.Millisecond)
		defer cancel()

		status, respBody := h.HandleRequest(ctx, body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(respBody)
		_, _ = w.Write([]byte("\n"))
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
