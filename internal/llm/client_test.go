package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

	var mu sync.Mutex
	var gotAPIKey, gotRevision, gotContentType string
	seenModels := map[string]bool{}
	var gotStore any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}

		mu.Lock()
		gotAPIKey = r.Header.Get("x-goog-api-key")
		gotRevision = r.Header.Get("Api-Revision")
		gotContentType = r.Header.Get("Content-Type")
		if m, ok := body["model"].(string); ok {
			seenModels[m] = true
		}
		gotStore = body["store"]
		mu.Unlock()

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
	if !seenModels[defaultModel] || !seenModels[defaultFallbackModel] {
		t.Fatalf("expected both %s and %s checked, got %v", defaultModel, defaultFallbackModel, seenModels)
	}
	if gotStore != false {
		t.Fatalf("store = %v, want false", gotStore)
	}
	if res.Model != defaultModel {
		t.Fatalf("res.Model = %q, want %q", res.Model, defaultModel)
	}
	if res.Reply != "OK" {
		t.Fatalf("res.Reply = %q, want OK", res.Reply)
	}
	if len(res.Checks) != 2 {
		t.Fatalf("len(res.Checks) = %d, want 2", len(res.Checks))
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

func TestRoundRobinAnd429Failover(t *testing.T) {
	t.Parallel()

	var seenKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.Header.Get("x-goog-api-key")
		seenKeys = append(seenKeys, k)
		if k == "k1" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"{\"ok\":true}"}]}]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKeys:  []string{"k1", "k2", "k3"},
		Endpoint: srv.URL,
	})
	if client.KeyCount() != 3 {
		t.Fatalf("KeyCount() = %d, want 3", client.KeyCount())
	}

	// Call 1 starts at k1 -> gets 429 -> fails over to k2 -> succeeds!
	reply1, err := client.InteractJSON(context.Background(), "", "", "hi", nil, 64, "minimal")
	if err != nil || reply1 != `{"ok":true}` {
		t.Fatalf("call 1 = (%q, %v), want ok", reply1, err)
	}
	// Call 2 round-robins to k2 -> succeeds immediately!
	reply2, err := client.InteractJSON(context.Background(), "", "", "hi", nil, 64, "minimal")
	if err != nil || reply2 != `{"ok":true}` {
		t.Fatalf("call 2 = (%q, %v), want ok", reply2, err)
	}
	// Call 3 round-robins to k3 -> succeeds immediately!
	reply3, err := client.InteractJSON(context.Background(), "", "", "hi", nil, 64, "minimal")
	if err != nil || reply3 != `{"ok":true}` {
		t.Fatalf("call 3 = (%q, %v), want ok", reply3, err)
	}

	wantOrder := "k1,k2,k2,k3"
	if gotOrder := strings.Join(seenKeys, ","); gotOrder != wantOrder {
		t.Fatalf("seen key sequence = %s, want %s", gotOrder, wantOrder)
	}
}

func TestCheckHealthEveryKeyAgainstEveryModel(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	pairs := map[string]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.Header.Get("x-goog-api-key")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mdl, _ := body["model"].(string)

		mu.Lock()
		pairs[k+"|"+mdl] = true
		mu.Unlock()

		if k == "secret-key-2222" && mdl == "gemini-3.1-flash-lite" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"model forbidden","status":"PERMISSION_DENIED"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"OK"}]}]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIKeys:  []string{"secret-key-1111", "secret-key-2222"},
		Models:   []string{"gemini-3.5-flash-lite", "gemini-3.1-flash-lite"},
		Endpoint: srv.URL,
	})

	res, err := client.CheckHealth(context.Background())
	if err == nil {
		t.Fatal("expected partial failure error, got nil")
	}
	if len(res.Checks) != 4 {
		t.Fatalf("len(res.Checks) = %d, want 4", len(res.Checks))
	}
	if len(pairs) != 4 {
		t.Fatalf("tested %d (key, model) pairs, want 4 (%v)", len(pairs), pairs)
	}
	if strings.Contains(err.Error(), "secret-key-2222") {
		t.Fatalf("error leaked full key: %v", err)
	}
	if !strings.Contains(err.Error(), "...2222") || !strings.Contains(err.Error(), "gemini-3.1-flash-lite") {
		t.Fatalf("expected masked key hint and failing model in error, got: %v", err)
	}
}
