package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
)

func TestRPCommandPermissionsProbingAndSwitch(t *testing.T) {
	ctx := context.Background()
	settings, err := loadLLMChatSettings(filepath.Join(privateStorageDir(t), "llm.json"))
	if err != nil {
		t.Fatal(err)
	}

	var sent []string
	var cloudRequests, rpChatRequests, rpModelProbes int
	rpOnline := true
	rpModelLoaded := true
	var rpRequestModel string
	var rpRequestTools int

	cloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudRequests++
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"Облачная модель!"}}]}`)
	}))
	defer cloudServer.Close()

	rpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rpOnline {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			rpModelProbes++
			if !rpModelLoaded {
				_, _ = fmt.Fprint(w, `{"data":[]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"data":[{"id":"text-embedding-nomic"},{"id":"my-rp-llama-8b"}]}`)
			return
		}
		rpChatRequests++
		var payload struct {
			Model string           `json:"model"`
			Tools []map[string]any `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		rpRequestModel = payload.Model
		rpRequestTools = len(payload.Tools)
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"Локальная RP-модель на связи!"}}]}`)
	}))
	defer rpServer.Close()

	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Host, "api.telegram.org") {
			return previous.RoundTrip(r)
		}
		if strings.HasSuffix(r.URL.Path, "/sendChatAction") {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.Text != "" {
			sent = append(sent, body.Text)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	const chatID int64 = -3003
	cfg := config.Config{
		LLMEnabled:       true,
		LLMBaseURL:       cloudServer.URL,
		LLMAPIKey:        "cloud-key",
		LLMModel:         "cloud-model",
		LLMTimeout:       2 * time.Second,
		LLMMaxTokens:     200,
		LLMTriggerWords:  []string{"мяу"},
		LLMWebSearch:     true,
		LLMRPBaseURL:     rpServer.URL,
		LLMRPAPIKey:      "lm-studio",
		LLMRPTemperature: 0.85,
		LLMRPTimeout:     5 * time.Second,
	}
	b := &Bot{
		cfg:       cfg,
		telegram:  telegram.New("test"),
		llm:       llm.New(cfg),
		llmConfig: settings,
		state:     NewState(),
		adminCache: map[adminKey]adminEntry{
			{ChatID: chatID, UserID: 1}: {admin: true, expires: time.Now().Add(time.Hour)},
			{ChatID: chatID, UserID: 2}: {admin: false, expires: time.Now().Add(time.Hour)},
		},
	}

	group := telegram.Chat{ID: chatID, Type: "supergroup"}
	adminMsg := &telegram.Message{MessageID: 10, Chat: group, From: &telegram.User{ID: 1, FirstName: "Admin"}, Text: "мяу привет"}
	nonAdminMsg := &telegram.Message{MessageID: 11, Chat: group, From: &telegram.User{ID: 2, FirstName: "User"}}

	// Non-admin cannot toggle /rp in a group.
	if err := b.configureRP(ctx, nonAdminMsg, "on"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только администраторы") {
		t.Fatalf("non-admin /rp on was not rejected: %q", sent[len(sent)-1])
	}

	// Admin turns on /rp -> probes /models and skips embedding model.
	if err := b.configureRP(ctx, adminMsg, "on"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "my-rp-llama-8b") {
		t.Fatalf("expected detected model in /rp on reply, got %q", sent[len(sent)-1])
	}

	// Normal chat message in RP mode routes to rpServer with auto-detected model and full tools.
	if err := b.handleLLM(ctx, adminMsg); err != nil {
		t.Fatal(err)
	}
	if rpChatRequests != 1 || cloudRequests != 0 || rpRequestModel != "my-rp-llama-8b" || rpRequestTools == 0 {
		t.Fatalf("RP routing failed: rp=%d cloud=%d model=%q tools=%d", rpChatRequests, cloudRequests, rpRequestModel, rpRequestTools)
	}
	if !strings.Contains(sent[len(sent)-1], "Локальная RP-модель") {
		t.Fatalf("expected RP reply, got %q", sent[len(sent)-1])
	}

	// If no model is loaded in LM Studio, bot reports clearly without falling back to cloud.
	rpModelLoaded = false
	if err := b.handleLLM(ctx, adminMsg); err != nil {
		t.Fatal(err)
	}
	if cloudRequests != 0 || !strings.Contains(sent[len(sent)-1], "не загружена") {
		t.Fatalf("expected no-model error without cloud fallback: cloud=%d reply=%q", cloudRequests, sent[len(sent)-1])
	}

	// If LM Studio goes offline, /rp status and chat report offline cleanly without falling back to cloud.
	rpOnline = false
	if err := b.configureRP(ctx, adminMsg, "status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "офлайн") {
		t.Fatalf("expected offline status, got %q", sent[len(sent)-1])
	}
	if err := b.handleLLM(ctx, adminMsg); err != nil {
		t.Fatal(err)
	}
	if cloudRequests != 0 || !strings.Contains(sent[len(sent)-1], "/rp off") {
		t.Fatalf("expected offline error with /rp off hint: cloud=%d reply=%q", cloudRequests, sent[len(sent)-1])
	}

	// Turning /rp off restores default cloud model.
	if err := b.configureRP(ctx, adminMsg, "off"); err != nil {
		t.Fatal(err)
	}
	if err := b.handleLLM(ctx, adminMsg); err != nil {
		t.Fatal(err)
	}
	if cloudRequests != 1 || !strings.Contains(sent[len(sent)-1], "Облачная модель") {
		t.Fatalf("expected cloud fallback after /rp off: cloud=%d reply=%q", cloudRequests, sent[len(sent)-1])
	}
	if rpModelProbes == 0 {
		t.Fatal("expected /models probe calls")
	}
}
