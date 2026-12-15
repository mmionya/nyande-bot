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

	"github.com/mmionya/nyande-bot/internal/access"
	"github.com/mmionya/nyande-bot/internal/chatlog"
	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/llm"
	longmemory "github.com/mmionya/nyande-bot/internal/memory"
	"github.com/mmionya/nyande-bot/internal/privatefile"
	"github.com/mmionya/nyande-bot/internal/telegram"
)

func TestMemorySleepCommandAndConsolidation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	privateDir := filepath.Join(dir, "private")
	if err := privatefile.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	memStore, err := longmemory.Open(filepath.Join(dir, "memory.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer memStore.Close()

	logStore, err := chatlog.Open(filepath.Join(privateDir, "chatlog.db"), 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer logStore.Close()

	accessStore, err := access.Open(filepath.Join(dir, "bans.json"), nil)
	if err != nil {
		t.Fatal(err)
	}

	const chatID int64 = -2002
	// Seed existing shared chat memories: one pinned (must stay untouched),
	// one outdated fact (to be updated), and one duplicate (to be deleted).
	pinned, _, err := memStore.Save(ctx, longmemory.Entry{
		ChatID: chatID, UserID: longmemory.ChatScope, AddedBy: 10, UserName: "Админ",
		Content: "В чате не спойлерят фильмы", Kind: longmemory.KindPinned,
	})
	if err != nil {
		t.Fatal(err)
	}
	outdated, _, err := memStore.Save(ctx, longmemory.Entry{
		ChatID: chatID, UserID: longmemory.ChatScope, AddedBy: 7, UserName: "Илья",
		Content: "Киновечер по пятницам", Kind: longmemory.KindFact,
	})
	if err != nil {
		t.Fatal(err)
	}
	duplicate, _, err := memStore.Save(ctx, longmemory.Entry{
		ChatID: chatID, UserID: longmemory.ChatScope, AddedBy: 8, UserName: "Катя",
		Content: "Смотрим кино каждую пятницу", Kind: longmemory.KindFact,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC)
	for _, m := range []chatlog.Message{
		{ChatID: chatID, MessageID: 10, UserID: 7, DisplayName: "Илья", Text: "Старое сообщение", Date: now.Add(-2 * time.Hour)},
		{ChatID: chatID, MessageID: 11, UserID: 7, DisplayName: "Илья", Text: "/memory_sleep on", Date: now.Add(-time.Minute)},
		{ChatID: chatID, MessageID: 12, UserID: 7, DisplayName: "Илья", Text: "Давайте перенесём киновечер на субботу", Date: now},
		{ChatID: chatID, MessageID: 13, UserID: 8, DisplayName: "Катя", Text: "Ок, и назовём кота конфы Бубликом", Date: now.Add(time.Minute)},
	} {
		if err := logStore.Save(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	var sent []string
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Host, "api.telegram.org") {
			return previous.RoundTrip(r)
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

	embedCalls := 0
	sleepServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			embedCalls++
			_, _ = fmt.Fprint(w, `{"data":[{"embedding":[0.6,0.8,0]}]}`)
			return
		}
		// LLM attempts to: delete pinned (must be ignored), delete duplicate,
		// update outdated, add a normal fact, and add a secret (must be rejected).
		plan := fmt.Sprintf(`{
			"add": [
				{"content": "Кота конфы зовут Бублик", "kind": "fact", "ttl_days": 0},
				{"content": "мой пароль: hunter2", "kind": "fact", "ttl_days": 0}
			],
			"update": [
				{"id": %d, "content": "Киновечер перенесли на субботу", "kind": "temporary", "ttl_days": 7},
				{"id": %d, "content": "Сломал закреплённое", "kind": "fact", "ttl_days": 0}
			],
			"delete": [%d, %d]
		}`, outdated.ID, pinned.ID, pinned.ID, duplicate.ID)
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, "```json\n"+plan+"\n```")
	}))
	defer sleepServer.Close()

	cfg := config.Config{
		LLMEnabled:          true,
		LLMBaseURL:          sleepServer.URL,
		LLMAPIKey:           "test",
		LLMModel:            "test",
		LLMEmbeddingModel:   "openai/text-embedding-3-small",
		LLMTimeout:          2 * time.Second,
		LLMMemoryMax:        100,
		LLMMemoryRecall:     5,
		LLMChatMemoryRecall: 5,
		LLMTimezone:         "UTC",
	}
	b := &Bot{
		cfg:         cfg,
		access:      accessStore,
		telegram:    telegram.New("test"),
		llm:         llm.New(cfg),
		memories:    memStore,
		chatlog:     logStore,
		state:       NewState(),
		sleepActive: make(map[int64]bool),
		adminCache: map[adminKey]adminEntry{
			{ChatID: chatID, UserID: 7}:  {admin: false, expires: time.Now().Add(time.Hour)},
			{ChatID: chatID, UserID: 10}: {admin: true, expires: time.Now().Add(time.Hour)},
		},
	}

	group := telegram.Chat{ID: chatID, Type: "supergroup"}
	nonAdmin := &telegram.Message{Chat: group, From: &telegram.User{ID: 7, FirstName: "Илья"}}
	admin := &telegram.Message{Chat: group, From: &telegram.User{ID: 10, FirstName: "Админ"}}
	dm := &telegram.Message{Chat: telegram.Chat{ID: 7, Type: "private"}, From: &telegram.User{ID: 7}}

	if err := b.memorySleepCommand(ctx, dm, "on"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только в группах") {
		t.Fatalf("expected DM rejection, got %q", sent[len(sent)-1])
	}
	if err := b.memorySleepCommand(ctx, nonAdmin, "on"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только администраторы") {
		t.Fatalf("expected non-admin rejection, got %q", sent[len(sent)-1])
	}

	// Admin checks status (off), turns on (which starts cursor at LatestMessageID=13),
	// then manually runs (fallback recent messages) or processes new messages.
	if err := b.memorySleepCommand(ctx, admin, "status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "выключена") {
		t.Fatalf("expected status off, got %q", sent[len(sent)-1])
	}
	if err := b.memorySleepCommand(ctx, admin, "on"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "включена") {
		t.Fatalf("expected enabled confirmation, got %q", sent[len(sent)-1])
	}
	// Reset cursor to 10 to simulate new messages arriving after enabling.
	if err := memStore.MarkSleepRan(ctx, chatID, 10, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Manually rewind via SQL so LastMessageID=10 for testing Since(10) cleanly.
	// Note: MarkSleepRan keeps max(last_message_id, 10), so let's add message 14 & 15 after LatestMessageID=13.
	for _, m := range []chatlog.Message{
		{ChatID: chatID, MessageID: 14, UserID: 7, DisplayName: "Илья", Text: "Давайте перенесём киновечер на субботу", Date: now.Add(2 * time.Minute)},
		{ChatID: chatID, MessageID: 15, UserID: 8, DisplayName: "Катя", Text: "Ок, и назовём кота конфы Бубликом", Date: now.Add(3 * time.Minute)},
	} {
		if err := logStore.Save(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	if err := b.memorySleepCommand(ctx, admin, "run"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "добавлено 1, обновлено 1, удалено 1") {
		t.Fatalf("unexpected /memory_sleep run reply: %q", sent[len(sent)-1])
	}

	items, err := memStore.List(ctx, chatID, longmemory.ChatScope, 20)
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string]longmemory.Memory{}
	for _, item := range items {
		contents[item.Content] = item
	}
	if _, ok := contents[pinned.Content]; !ok {
		t.Fatalf("pinned memory was altered or deleted: %#v", items)
	}
	if _, ok := contents[duplicate.Content]; ok {
		t.Fatalf("duplicate memory was not deleted: %#v", items)
	}
	if upd, ok := contents["Киновечер перенесли на субботу"]; !ok || upd.Kind != longmemory.KindTemporary {
		t.Fatalf("updated memory missing or wrong kind: %#v", items)
	}
	if _, ok := contents["Кота конфы зовут Бублик"]; !ok {
		t.Fatalf("new lore was not added: %#v", items)
	}
	if _, ok := contents["мой пароль: hunter2"]; ok {
		t.Fatalf("sensitive data leaked into memory: %#v", items)
	}
	if embedCalls < 2 {
		t.Fatalf("expected embeddings to be generated for added/updated memories, got %d calls", embedCalls)
	}

	settings, err := memStore.GetSleepSettings(ctx, chatID)
	if err != nil || settings.LastMessageID != 15 || settings.LastRunAt.IsZero() {
		t.Fatalf("sleep cursor/timestamp not updated: %#v err=%v", settings, err)
	}
	if err := b.memorySleepCommand(ctx, admin, "off"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "отключена") {
		t.Fatalf("expected disabled confirmation, got %q", sent[len(sent)-1])
	}
}
