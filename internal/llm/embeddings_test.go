package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
)

func TestEmbeddingsSuccessAndBackoff(t *testing.T) {
	disabled := New(config.Config{LLMEnabled: true, LLMModel: "test"})
	if disabled.EmbeddingsEnabled() {
		t.Fatal("embeddings should be disabled when model is empty")
	}
	if vec, err := disabled.Embed(context.Background(), "hello"); err != nil || vec != nil {
		t.Fatalf("disabled Embed returned vec=%v err=%v", vec, err)
	}

	calls := 0
	failNext := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if !strings.HasSuffix(r.URL.Path, "/embeddings") {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var payload struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Model != "openai/text-embedding-3-small" || payload.Input != "hello world" {
			t.Fatalf("unexpected payload: %#v", payload)
		}
		if failNext {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, `{"error":{"message":"upstream error"}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"embedding":[0.5,-0.25,0.75]}]}`)
	}))
	defer server.Close()

	client := New(config.Config{
		LLMEnabled:        true,
		LLMBaseURL:        server.URL,
		LLMAPIKey:         "test-key",
		LLMModel:          "test-model",
		LLMEmbeddingModel: "openai/text-embedding-3-small",
		LLMTimeout:        time.Second,
	})
	vec, err := client.Embed(context.Background(), "hello world")
	if err != nil || len(vec) != 3 || vec[0] != 0.5 || vec[1] != -0.25 || vec[2] != 0.75 {
		t.Fatalf("Embed failed: vec=%v err=%v", vec, err)
	}

	failNext = true
	if vec, err := client.Embed(context.Background(), "hello world"); err == nil || vec != nil {
		t.Fatalf("expected error on HTTP 502, got vec=%v err=%v", vec, err)
	}
	beforeBackoffCalls := calls
	// During backoff, Embed must short-circuit without calling the server.
	if vec, err := client.Embed(context.Background(), "hello world"); err != nil || vec != nil || calls != beforeBackoffCalls {
		t.Fatalf("expected backoff skip, got vec=%v err=%v calls=%d/%d", vec, err, calls, beforeBackoffCalls)
	}
}
