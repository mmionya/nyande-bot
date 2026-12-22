package bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/mmionya/nyande-bot/internal/access"
	"github.com/mmionya/nyande-bot/internal/chatlog"
	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/telegram"
)

func TestBuildMentionChunksAndUTF16Offsets(t *testing.T) {
	targets := []mentionTarget{
		{UserID: 1, Username: "alice", DisplayName: "Alice"},
		{UserID: 2, Username: "", DisplayName: "Кот 😺"},
		{UserID: 3, Username: "bob", DisplayName: "Bob"},
		{UserID: 4, Username: "", DisplayName: ""},
		{UserID: 5, Username: "eve", DisplayName: "Eve"},
		{UserID: 6, Username: "", DisplayName: "Саша"},
	}

	chunks := buildMentionChunks("🔥 Сбор!", targets, 5)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks for 6 users with chunkSize=5, got %d", len(chunks))
	}
	if !strings.HasPrefix(chunks[0].Text, "🔥 Сбор!\n\n@alice ") {
		t.Fatalf("unexpected chunk 0 text: %q", chunks[0].Text)
	}
	if len(chunks[0].Entities) != 2 {
		t.Fatalf("expected 2 text_mention entities in chunk 0, got %+v", chunks[0].Entities)
	}
	units0 := utf16.Encode([]rune(chunks[0].Text))
	gotLabel1 := string(utf16.Decode(units0[chunks[0].Entities[0].Offset : chunks[0].Entities[0].Offset+chunks[0].Entities[0].Length]))
	if gotLabel1 != "Кот 😺" || chunks[0].Entities[0].Type != "text_mention" || chunks[0].Entities[0].User.ID != 2 {
		t.Fatalf("bad first text_mention: label=%q entity=%+v", gotLabel1, chunks[0].Entities[0])
	}
	gotLabel2 := string(utf16.Decode(units0[chunks[0].Entities[1].Offset : chunks[0].Entities[1].Offset+chunks[0].Entities[1].Length]))
	if gotLabel2 != "участник" || chunks[0].Entities[1].User.ID != 4 {
		t.Fatalf("bad fallback text_mention: label=%q entity=%+v", gotLabel2, chunks[0].Entities[1])
	}

	if strings.Contains(chunks[1].Text, "Сбор") || chunks[1].Text != "Саша" {
		t.Fatalf("unexpected chunk 1 text: %q", chunks[1].Text)
	}
	if len(chunks[1].Entities) != 1 || chunks[1].Entities[0].Offset != 0 || chunks[1].Entities[0].User.ID != 6 {
		t.Fatalf("unexpected chunk 1 entities: %+v", chunks[1].Entities)
	}
}

func TestMentionAllCommandAndTool(t *testing.T) {
	ctx := context.Background()
	type sentMsg struct {
		ChatID   int64                    `json:"chat_id"`
		Text     string                   `json:"text"`
		Entities []telegram.MessageEntity `json:"entities"`
	}
	var sent []sentMsg
	memberStatus := "member"

	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			body = `{"ok":true,"result":[
				{"status":"creator","user":{"id":10,"is_bot":false,"first_name":"Admin","username":"fresh_admin"}},
				{"status":"administrator","user":{"id":999,"is_bot":true,"first_name":"Nyande","username":"nyande_bot"}},
				{"status":"administrator","user":{"id":30,"is_bot":false,"first_name":"QuietAdmin"}}
			]}`
		case strings.HasSuffix(r.URL.Path, "/getChatMember"):
			body = `{"ok":true,"result":{"status":"` + memberStatus + `"}}`
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var req sentMsg
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			sent = append(sent, req)
			body = `{"ok":true,"result":{"message_id":101,"chat":{"id":-1001,"type":"supergroup"}}}`
		default:
			body = `{"ok":true,"result":true}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	store, err := chatlog.Open(filepath.Join(t.TempDir(), "chatlog.db"), 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	accessStore, err := access.Open(filepath.Join(t.TempDir(), "bans.json"), []string{"10"})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	for _, msg := range []chatlog.Message{
		{ChatID: -1001, MessageID: 1, UserID: 10, Username: "stale_admin", DisplayName: "Admin", Text: "hi", Date: now},
		{ChatID: -1001, MessageID: 2, UserID: 20, Username: "", DisplayName: "Вася", Text: "hello", Date: now.Add(time.Second)},
		{ChatID: -1001, MessageID: 3, UserID: 42, Username: "caller", DisplayName: "Caller", Text: "yo", Date: now.Add(2 * time.Second)},
		{ChatID: -1001, MessageID: 4, UserID: 777000, Username: "", DisplayName: "Telegram", Text: "fwd", Date: now.Add(3 * time.Second)},
	} {
		if err := store.Save(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}

	b := &Bot{
		cfg:        config.Config{},
		access:     accessStore,
		telegram:   telegram.New("test-token"),
		chatlog:    store,
		identity:   telegram.User{ID: 999, Username: "nyande_bot"},
		adminCache: make(map[adminKey]adminEntry),
	}

	// Private chat rejected.
	if err := b.mentionAllCommand(ctx, &telegram.Message{
		MessageID: 1, Chat: telegram.Chat{ID: 42, Type: "private"}, From: &telegram.User{ID: 42},
	}, ""); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "групп") {
		t.Fatalf("expected private-chat rejection, got %+v", sent)
	}
	sent = nil

	// Group /all command by regular member mentions Вася (text_mention), @fresh_admin (refreshed), QuietAdmin (text_mention),
	// excluding caller (42), bot (999), and Telegram service account (777000).
	callerMsg := &telegram.Message{
		MessageID: 55, Chat: telegram.Chat{ID: -1001, Type: "supergroup"}, From: &telegram.User{ID: 42},
	}
	if err := b.mentionAllCommand(ctx, callerMsg, "Погнали!"); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatalf("expected 1 message for 3 targets, got %d: %+v", len(sent), sent)
	}
	if !strings.Contains(sent[0].Text, "Погнали!") ||
		!strings.Contains(sent[0].Text, "@fresh_admin") ||
		!strings.Contains(sent[0].Text, "Вася") ||
		!strings.Contains(sent[0].Text, "QuietAdmin") ||
		strings.Contains(sent[0].Text, "caller") ||
		strings.Contains(sent[0].Text, "nyande_bot") ||
		strings.Contains(sent[0].Text, "Telegram") {
		t.Fatalf("unexpected mention text: %q", sent[0].Text)
	}
	if len(sent[0].Entities) != 2 {
		t.Fatalf("expected 2 text_mention entities (Вася and QuietAdmin), got %+v", sent[0].Entities)
	}

	// Immediate second call by regular member hits cooldown.
	sent = nil
	if err := b.mentionAllCommand(ctx, callerMsg, ""); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "Подожди") {
		t.Fatalf("expected cooldown message for non-admin, got %+v", sent)
	}

	// Owner/admin bypasses cooldown via LLM tool, and second tool call in same request is blocked.
	sent = nil
	ownerMsg := &telegram.Message{
		MessageID: 56, Chat: telegram.Chat{ID: -1001, Type: "supergroup"}, From: &telegram.User{ID: 10},
	}
	tool := b.mentionAllTool(ownerMsg)
	out, err := tool.Execute(ctx, map[string]string{"message": "Сбор!"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "3 chat members") || len(sent) != 1 {
		t.Fatalf("unexpected tool output=%q sent=%+v", out, sent)
	}
	out2, err := tool.Execute(ctx, map[string]string{"message": "Ещё раз"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2, "already attempted") || len(sent) != 1 {
		t.Fatalf("second tool call should be blocked: out=%q sent=%d", out2, len(sent))
	}
}
