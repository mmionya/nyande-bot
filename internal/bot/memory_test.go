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
	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/llm"
	longmemory "github.com/mmionya/nyande-bot/internal/memory"
	"github.com/mmionya/nyande-bot/internal/telegram"
)

func TestCommandsForAnotherBotCannotDeleteMemories(t *testing.T) {
	ctx := context.Background()
	store, err := longmemory.Open(filepath.Join(t.TempDir(), "memory.db"), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	b := &Bot{memories: store, telegram: telegram.New("test"), state: NewState(), identity: telegram.User{Username: "nyande_bot"}}
	requests := 0
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	for _, chat := range []telegram.Chat{{ID: 7, Type: "private"}, {ID: -1, Type: "supergroup"}} {
		if _, _, err := store.Remember(ctx, chat.ID, 7, "Илья", "Предпочитает короткие ответы"); err != nil {
			t.Fatal(err)
		}
		message := &telegram.Message{Chat: chat, From: &telegram.User{ID: 7}}
		before := requests
		for _, text := range []string{"/forget_all@other_bot", "/ping@other_bot мяу https://example.com"} {
			message.Text = text
			if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
				t.Fatal(err)
			}
		}
		if items, err := store.List(ctx, chat.ID, 7, 10); err != nil || len(items) != 1 {
			t.Fatalf("another bot's command deleted memory: items=%v err=%v", items, err)
		}
		if requests != before {
			t.Fatal("another bot's command caused a Telegram request")
		}
		message.Text = "/forget_all@NYANDE_BOT"
		if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
			t.Fatal(err)
		}
		if items, err := store.List(ctx, chat.ID, 7, 10); err != nil || len(items) != 0 || requests != before+1 {
			t.Fatalf("own command did not delete memory and confirm it: items=%v requests=%d err=%v", items, requests-before, err)
		}
	}
}

func TestMemoryToolsRememberRecallAndForget(t *testing.T) {
	store, err := longmemory.Open(filepath.Join(t.TempDir(), "memory.db"), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	application := &Bot{
		cfg: config.Config{LLMMemoryRecall: 5}, memories: store,
	}
	message := &telegram.Message{
		Chat: telegram.Chat{ID: 100, Type: "private"},
		From: &telegram.User{ID: 7, FirstName: "Илья"},
	}
	tools := application.memoryTools(message)
	if len(tools) != 4 {
		t.Fatalf("got %d memory tools, want 4", len(tools))
	}
	toolByName := map[string]llm.Tool{}
	for _, tool := range tools {
		toolByName[tool.Name] = tool
	}
	observation, err := toolByName["remember_memory"].Execute(context.Background(), map[string]string{
		"fact": "Предпочитает короткие ответы",
	})
	if err != nil || !strings.Contains(observation, "Saved long-term memory") {
		t.Fatalf("remember tool result=%q err=%v", observation, err)
	}
	observation, err = toolByName["search_memory"].Execute(context.Background(), map[string]string{
		"query": "ответы",
	})
	if err != nil || !strings.Contains(observation, "Предпочитает короткие ответы") {
		t.Fatalf("search tool result=%q err=%v", observation, err)
	}
	observation, err = toolByName["update_memory"].Execute(context.Background(), map[string]string{
		"memory_id": "1",
		"fact":      "Отвечай очень кратко",
		"kind":      "pinned",
	})
	if err != nil || !strings.Contains(observation, "Updated long-term memory") {
		t.Fatalf("update tool result=%q err=%v", observation, err)
	}
	items := application.recallMemories(context.Background(), message, "погода")
	if len(items) != 1 || items[0].Content != "Отвечай очень кратко" || items[0].Kind != "pinned" {
		t.Fatalf("unexpected recalled pinned memories: %#v", items)
	}
	observation, err = toolByName["forget_memory"].Execute(context.Background(), map[string]string{
		"memory_id": " 1\n",
	})
	if err != nil || !strings.Contains(observation, "Deleted long-term memory") {
		t.Fatalf("forget tool result=%q err=%v", observation, err)
	}
	if items := application.recallMemories(context.Background(), message, "кратко"); len(items) != 0 {
		t.Fatalf("memory survived deletion: %#v", items)
	}
}

func TestLLMSavesUserFactWithoutRememberCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	store, err := longmemory.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	application := &Bot{cfg: config.Config{LLMMemoryRecall: 5}, memories: store}
	message := &telegram.Message{Chat: telegram.Chat{ID: 100, Type: "private"}, From: &telegram.User{ID: 7, FirstName: "Илья"}}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var payload struct {
			Messages []struct{ Role, Content string }
			Tools    []struct {
				Function struct{ Name, Description string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		if len(payload.Messages) < 2 {
			t.Error("missing system and user messages")
			return
		}
		last := payload.Messages[len(payload.Messages)-1]
		if requests == 1 {
			system := payload.Messages[0]
			if system.Role != "system" || !strings.Contains(system.Content, "Отвечай кратко.") || !strings.Contains(system.Content, "without an explicit request") {
				t.Error("custom system prompt lost the proactive memory instruction")
			}
			advertised := false
			for _, tool := range payload.Tools {
				advertised = advertised || tool.Function.Name == "remember_memory" && strings.Contains(tool.Function.Description, "without an explicit request")
			}
			if !advertised || last.Role != "user" || last.Content != "Илья: Я живу в Алматы." {
				t.Error("memory tool or ordinary user statement missing")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"memory-1","type":"function","function":{"name":"remember_memory","arguments":"{\"fact\":\"Живёт в Алматы\"}"}}]}}]}`)
			return
		}
		if last.Role != "tool" || !strings.Contains(last.Content, "Saved long-term memory") {
			t.Errorf("missing memory observation: %#v", last)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"Понятно."}}]}`)
	}))
	defer server.Close()
	client := llm.New(config.Config{LLMEnabled: true, LLMBaseURL: server.URL, LLMModel: "test", LLMTimeout: time.Second, LLMSystemPrompt: "Отвечай кратко."})
	answer, err := client.Ask(context.Background(), llm.Request{ChatID: 100, UserName: "Илья", Text: "Я живу в Алматы.", Tools: application.memoryTools(message)})
	if err != nil || answer != "Понятно." || requests != 2 {
		t.Fatalf("answer=%q err=%v requests=%d", answer, err, requests)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := longmemory.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	application.memories = reopened
	if items := application.recallMemories(context.Background(), message, "Алматы"); len(items) != 1 || items[0].Content != "Живёт в Алматы" {
		t.Fatalf("fact did not survive reopening: %#v", items)
	}
	message.From = &telegram.User{ID: 8, FirstName: "Другой"}
	if items := application.recallMemories(context.Background(), message, "Алматы"); len(items) != 0 {
		t.Fatalf("another user can recall the fact: %#v", items)
	}
}

func TestSharedChatMemoryCommandsToolsAndPermissions(t *testing.T) {
	ctx := context.Background()
	store, err := longmemory.Open(filepath.Join(t.TempDir(), "memory.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	accessStore, err := access.Open(filepath.Join(t.TempDir(), "bans.json"), []string{"99"})
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.Text != "" {
			sent = append(sent, body.Text)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	const chatID int64 = -1001
	b := &Bot{
		cfg: config.Config{
			LLMMemoryRecall:     5,
			LLMChatMemoryRecall: 5,
			LLMMemoryMax:        100,
			LLMTimezone:         "UTC",
		},
		memories: store,
		telegram: telegram.New("test"),
		state:    NewState(),
		access:   accessStore,
		adminCache: map[adminKey]adminEntry{
			{ChatID: chatID, UserID: 7}:  {admin: false, expires: time.Now().Add(time.Hour)},
			{ChatID: chatID, UserID: 8}:  {admin: false, expires: time.Now().Add(time.Hour)},
			{ChatID: chatID, UserID: 10}: {admin: true, expires: time.Now().Add(time.Hour)},
		},
	}

	group := telegram.Chat{ID: chatID, Type: "supergroup"}
	user7 := &telegram.Message{Chat: group, From: &telegram.User{ID: 7, FirstName: "Илья"}}
	user8 := &telegram.Message{Chat: group, From: &telegram.User{ID: 8, FirstName: "Катя"}}
	admin10 := &telegram.Message{Chat: group, From: &telegram.User{ID: 10, FirstName: "Админ"}}

	// Personal memory + shared chat memory via commands.
	if err := b.rememberCommand(ctx, user7, "Любит Go"); err != nil {
		t.Fatal(err)
	}
	if err := b.rememberChatCommand(ctx, user7, "По пятницам киновечер"); err != nil {
		t.Fatal(err)
	}
	// Shared chat memory is recalled for another participant in the group.
	recalled := b.recallChatMemories(ctx, user8, "киновечер")
	if len(recalled) != 1 || recalled[0].Content != "По пятницам киновечер" || recalled[0].AddedBy != "Илья" {
		t.Fatalf("unexpected shared chat recall: %#v", recalled)
	}
	// /memory lists both personal and shared chat sections.
	if err := b.memoryCommand(ctx, user7); err != nil {
		t.Fatal(err)
	}
	lastSent := sent[len(sent)-1]
	if !strings.Contains(lastSent, "Я помню о тебе") || !strings.Contains(lastSent, "Общая память этого чата") || !strings.Contains(lastSent, "— Илья") {
		t.Fatalf("/memory output missing sections: %q", lastSent)
	}

	// Non-admin tool attempt to pin a shared chat memory is downgraded to fact.
	tools7 := map[string]llm.Tool{}
	for _, tool := range b.memoryTools(user7) {
		tools7[tool.Name] = tool
	}
	obs, err := tools7["remember_memory"].Execute(ctx, map[string]string{
		"fact": "Мем конфы про кота", "kind": "pinned", "scope": "chat",
	})
	if err != nil || !strings.Contains(obs, "Only chat administrators can pin") {
		t.Fatalf("expected pin downgrade message, got %q err=%v", obs, err)
	}
	sharedItems, err := store.List(ctx, chatID, longmemory.ChatScope, 10)
	if err != nil || len(sharedItems) != 2 {
		t.Fatalf("unexpected shared items: %#v err=%v", sharedItems, err)
	}
	var catID int64
	for _, item := range sharedItems {
		if strings.Contains(item.Content, "Мем конфы") {
			catID = item.ID
			if item.Kind != longmemory.KindFact {
				t.Fatalf("non-admin shared memory should be downgraded to fact, got %q", item.Kind)
			}
		}
	}

	// Non-author non-admin cannot delete or update another user's shared memory.
	tools8 := map[string]llm.Tool{}
	for _, tool := range b.memoryTools(user8) {
		tools8[tool.Name] = tool
	}
	if obs, err := tools8["forget_memory"].Execute(ctx, map[string]string{"memory_id": fmt.Sprint(catID)}); err != nil || !strings.Contains(obs, "only the author or a chat administrator") {
		t.Fatalf("non-author deleted shared memory: %q err=%v", obs, err)
	}
	if obs, err := tools8["update_memory"].Execute(ctx, map[string]string{"memory_id": fmt.Sprint(catID), "fact": "Подмена"}); err != nil || !strings.Contains(obs, "only the author or a chat administrator") {
		t.Fatalf("non-author updated shared memory: %q err=%v", obs, err)
	}
	if err := b.forgetCommand(ctx, user8, fmt.Sprint(catID)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только его автор или администратор") {
		t.Fatalf("non-author /forget was not rejected: %q", sent[len(sent)-1])
	}

	// Non-admin cannot /pin_memory shared memory, even their own; admin can toggle pin.
	if err := b.pinMemoryCommand(ctx, user7, fmt.Sprint(catID)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только администраторы") {
		t.Fatalf("non-admin /pin_memory on shared memory was not rejected: %q", sent[len(sent)-1])
	}
	if err := b.pinMemoryCommand(ctx, admin10, fmt.Sprint(catID)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "Закрепил") {
		t.Fatalf("admin /pin_memory failed: %q", sent[len(sent)-1])
	}
	if err := b.pinMemoryCommand(ctx, admin10, fmt.Sprint(catID)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "Открепил") {
		t.Fatalf("admin /pin_memory unpin failed: %q", sent[len(sent)-1])
	}

	// Author can delete their own shared memory.
	if obs, err := tools7["forget_memory"].Execute(ctx, map[string]string{"memory_id": fmt.Sprint(catID)}); err != nil || !strings.Contains(obs, "Deleted long-term memory") {
		t.Fatalf("author could not delete own shared memory: %q err=%v", obs, err)
	}

	// Non-admin cannot /forget_all chat; admin can.
	if err := b.forgetAllCommand(ctx, user7, "chat"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только администратор") {
		t.Fatalf("non-admin /forget_all chat was not rejected: %q", sent[len(sent)-1])
	}
	if err := b.forgetAllCommand(ctx, admin10, "chat"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "Общая память чата очищена") {
		t.Fatalf("admin /forget_all chat failed: %q", sent[len(sent)-1])
	}
	if left, err := store.List(ctx, chatID, longmemory.ChatScope, 10); err != nil || len(left) != 0 {
		t.Fatalf("shared memories survived /forget_all chat: %#v err=%v", left, err)
	}

	// Setting LLMChatMemoryRecall = 0 disables shared chat memory.
	_, _, _ = store.Save(ctx, longmemory.Entry{ChatID: chatID, UserID: longmemory.ChatScope, AddedBy: 7, Content: "Скрытый лор"})
	b.cfg.LLMChatMemoryRecall = 0
	if items := b.recallChatMemories(ctx, user8, "лор"); len(items) != 0 {
		t.Fatalf("shared chat memory recalled when disabled: %#v", items)
	}

	// Private chat rejects /remember_chat.
	priv := &telegram.Message{Chat: telegram.Chat{ID: 7, Type: "private"}, From: &telegram.User{ID: 7}}
	if err := b.rememberChatCommand(ctx, priv, "тест"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "только в группах") {
		t.Fatalf("private /remember_chat was not rejected: %q", sent[len(sent)-1])
	}
}

func TestPersonalPinMemoryToggleAndLimit(t *testing.T) {
	ctx := context.Background()
	store, err := longmemory.Open(filepath.Join(t.TempDir(), "memory.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var sent []string
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.Text != "" {
			sent = append(sent, body.Text)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	b := &Bot{memories: store, telegram: telegram.New("test"), state: NewState()}
	msg := &telegram.Message{Chat: telegram.Chat{ID: 7, Type: "private"}, From: &telegram.User{ID: 7, FirstName: "Илья"}}

	for i := 1; i <= longmemory.MaxPinnedPerScope+1; i++ {
		if _, _, err := store.Remember(ctx, 7, 7, "Илья", fmt.Sprintf("Факт %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= longmemory.MaxPinnedPerScope; i++ {
		if err := b.pinMemoryCommand(ctx, msg, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sent[len(sent)-1], "Закрепил") {
			t.Fatalf("pin #%d failed: %q", i, sent[len(sent)-1])
		}
	}
	if err := b.pinMemoryCommand(ctx, msg, fmt.Sprint(longmemory.MaxPinnedPerScope+1)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "не больше") {
		t.Fatalf("expected pin limit message, got %q", sent[len(sent)-1])
	}
	if err := b.pinMemoryCommand(ctx, msg, "#1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[len(sent)-1], "Открепил") {
		t.Fatalf("expected unpin message, got %q", sent[len(sent)-1])
	}
}
