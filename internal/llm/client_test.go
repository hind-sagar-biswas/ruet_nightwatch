package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCheckHealthMissingAPIKey(t *testing.T) {
	t.Parallel()

	client := NewClient(Config{})
	_, err := client.CheckHealth(context.Background())
	if !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("CheckHealth() error = %v, want %v", err, ErrMissingAPIKey)
	}
}

func TestCheckHealthSuccess(t *testing.T) {
	t.Parallel()

	var gotAPIKey, gotRevision, gotContentType string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("x-goog-api-key")
		gotRevision = r.Header.Get("Api-Revision")
		gotContentType = r.Header.Get("Content-Type")

		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "v1_test",
			"status": "completed",
			"model": "gemini-3.5-flash-lite",
			"steps": [
				{"type": "thought"},
				{"type": "model_output", "content": [{"type": "text", "text": "OK"}]}
			]
		}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKey:   "test-secret-key",
		Endpoint: srv.URL,
	})

	res, err := client.CheckHealth(context.Background())
	if err != nil {
		t.Fatalf("CheckHealth() unexpected error: %v", err)
	}
	if gotAPIKey != "test-secret-key" {
		t.Fatalf("x-goog-api-key = %q, want test-secret-key", gotAPIKey)
	}
	if gotRevision != apiRevision {
		t.Fatalf("Api-Revision = %q, want %q", gotRevision, apiRevision)
	}
	if gotContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotContentType)
	}
	if gotBody["model"] != defaultModel {
		t.Fatalf("model = %v, want %q", gotBody["model"], defaultModel)
	}
	if gotBody["store"] != false {
		t.Fatalf("store = %v, want false", gotBody["store"])
	}
	if res.Model != defaultModel {
		t.Fatalf("res.Model = %q, want %q", res.Model, defaultModel)
	}
	if res.Reply != "OK" {
		t.Fatalf("res.Reply = %q, want OK", res.Reply)
	}
}

func TestCheckHealthAPIErrorDoesNotLeakKey(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"API key not valid.","status":"UNAUTHENTICATED"}}`))
	}))
	defer srv.Close()

	secret := "super-secret-api-key-123"
	client := NewClient(Config{
		APIKey:   secret,
		Endpoint: srv.URL,
	})

	_, err := client.CheckHealth(context.Background())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
	if !strings.Contains(err.Error(), "UNAUTHENTICATED") {
		t.Fatalf("expected UNAUTHENTICATED in error, got: %v", err)
	}
}

func TestCheckHealthTimeout(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	defer close(done)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		HTTPClient: &http.Client{Timeout: 50 * time.Millisecond},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := client.CheckHealth(ctx)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}
