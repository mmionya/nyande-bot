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

	"github.com/mmionya/nyande-bot/internal/access"
	"github.com/mmionya/nyande-bot/internal/reminders"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func TestBannedTelegramUserCannotUseBot(t *testing.T) {
	store, err := access.Open(filepath.Join(t.TempDir(), "bans.json"), []string{"1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetBanned("2", true); err != nil {
		t.Fatal(err)
	}
	// No service dependencies: any accidental dispatch to downloads/LLM/games fails.
	b := &Bot{access: store, telegram: telegram.New("test")}
	ctx := context.Background()
	for _, chat := range []telegram.Chat{{ID: 2, Type: "private"}, {ID: -1, Type: "group"}, {ID: -2, Type: "supergroup"}} {
		for _, text := range []string{"/start", "/ping", "/botunban 2", "/quote", "/gif", "/donate", "мяу привет", "apple", "https://youtube.com/watch?v=abc"} {
			message := &telegram.Message{Chat: chat, From: &telegram.User{ID: 2}, Text: text, Voice: &telegram.Voice{FileID: "voice"}}
			for _, update := range []telegram.Update{{Message: message}, {EditedMessage: message}} {
				if err := b.HandleUpdate(ctx, update); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, automatic := range []bool{false, true} {
		// Channel identities cannot be used to evade a user ban, even with a fake owner From.
		message := &telegram.Message{Chat: telegram.Chat{ID: -1}, From: &telegram.User{ID: 1}, SenderChat: &telegram.Chat{ID: -3}, IsAutomaticForward: automatic, Text: "https://youtube.com/watch?v=abc"}
		if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
			t.Fatal(err)
		}
	}
	requests := []string{}
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		method := filepath.Base(r.URL.Path)
		requests = append(requests, method)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if method == "answerPreCheckoutQuery" && body["ok"] != false {
			t.Fatal("approved payment from a banned user")
		}
		if method != "answerCallbackQuery" && method != "answerPreCheckoutQuery" {
			t.Errorf("banned user triggered %s", method)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`)), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	for _, data := range []string{"donate:10", "ttt_accept:1", "chk_accept:1"} {
		query := &telegram.CallbackQuery{ID: "callback", From: telegram.User{ID: 2}, Data: data, Message: &telegram.Message{Chat: telegram.Chat{ID: -1}, From: &telegram.User{ID: 99}}}
		if err := b.HandleUpdate(ctx, telegram.Update{CallbackQuery: query}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.HandleUpdate(ctx, telegram.Update{PreCheckoutQuery: &telegram.PreCheckoutQuery{ID: "payment", From: telegram.User{ID: 2}, Currency: "XTR", TotalAmount: 10, InvoicePayload: "nyande_donation:10:2:nonce"}}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 4 {
		t.Fatalf("expected 4 rejected interactions, got %v", requests)
	}
	reminderStore, err := reminders.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer reminderStore.Close()
	b.reminders = reminderStore
	r := reminders.Reminder{UserID: 2, ChatID: -3, Text: "reminder", TriggerAt: time.Now().Add(-time.Minute)}
	r.ID, err = reminderStore.Save(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	b.deliverReminder(ctx, r)
	if due, err := reminderStore.GetDue(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Fatalf("banned user's reminder was not discarded: %v, %v", due, err)
	}
}

func TestBotBanCommandsRequireOwnerAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bans.json")
	store, err := access.Open(path, []string{"1"})
	if err != nil {
		t.Fatal(err)
	}
	b := &Bot{access: store, telegram: telegram.New("test"), state: NewState(), identity: telegram.User{ID: 99, Username: "nyande_bot"}}
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`)), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	ctx := context.Background()
	for _, tc := range []struct {
		text      string
		from      int64
		forwarded bool
	}{
		{"/botban 2", 3, false}, // A private-chat user is not an owner.
		{"/botban 2", 1, true},
		{"/botban@other_bot 2", 1, false},
		{"/botban @someone", 1, false},
		{"/botban -2", 1, false},
		{"/botban 1", 1, false},
		{"/botban 99", 1, false},
	} {
		message := &telegram.Message{Chat: telegram.Chat{ID: tc.from, Type: "private"}, From: &telegram.User{ID: tc.from}, Text: tc.text}
		if tc.forwarded {
			message.ForwardOrigin = &telegram.MessageOrigin{Type: "user"}
		}
		if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
			t.Fatal(err)
		}
		if store.IsBanned("2") || store.IsBanned("99") {
			t.Fatalf("invalid ban accepted: %q", tc.text)
		}
	}
	message := &telegram.Message{Chat: telegram.Chat{ID: -1, Type: "group"}, From: &telegram.User{ID: 1}, Text: "/botban@nyande_bot", ReplyToMessage: &telegram.Message{Chat: telegram.Chat{ID: -1}, From: &telegram.User{ID: 2}}}
	if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
		t.Fatal(err)
	}
	store, err = access.Open(path, []string{"1"})
	if err != nil || !store.IsBanned("2") {
		t.Fatalf("ban not persisted: %v", err)
	}
	b.access = store
	message.Text, message.ReplyToMessage = "/botunban 2", nil
	if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
		t.Fatal(err)
	}
	store, err = access.Open(path, []string{"1"})
	if err != nil || store.IsBanned("2") {
		t.Fatalf("unban not persisted: %v", err)
	}
	// Access resumes immediately after unban, including in another chat.
	message.Chat, message.From, message.Text = telegram.Chat{ID: 2, Type: "private"}, &telegram.User{ID: 2}, "/ping"
	if err := b.HandleUpdate(ctx, telegram.Update{Message: message}); err != nil {
		t.Fatal(err)
	}
}

func TestBannedUserStillSubjectToLinkModeration(t *testing.T) {
	b, deleted := permissionTestBot(t)
	var err error
	b.access, err = access.Open(filepath.Join(t.TempDir(), "bans.json"), []string{"1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.access.SetBanned("2", true); err != nil {
		t.Fatal(err)
	}
	for _, edited := range []bool{false, true} {
		permissionUpdate(t, b, permissionMessage(10, 2, "https://youtube.com/watch?v=abc"), edited)
	}
	// Silent groups stay silent even when a banned user clicks an old button.
	if err := b.HandleUpdate(context.Background(), telegram.Update{CallbackQuery: &telegram.CallbackQuery{
		ID: "old-button", From: telegram.User{ID: 2}, Message: permissionMessage(11, 99, ""), Data: "donate:10",
	}}); err != nil {
		t.Fatal(err)
	}
	if len(*deleted) != 2 {
		t.Fatalf("banned user's links escaped moderation: %v", *deleted)
	}
}

func TestBotOwnerHasAdminRightsInAnyGroup(t *testing.T) {
	store, err := access.Open(filepath.Join(t.TempDir(), "bans.json"), []string{"1"})
	if err != nil {
		t.Fatal(err)
	}
	b := &Bot{
		access:   store,
		telegram: telegram.New("test"),
		adminCache: map[adminKey]adminEntry{
			// Even a cached non-admin entry must not block a configured bot owner.
			{ChatID: -100, UserID: 1}: {admin: false, expires: time.Now().Add(time.Hour)},
			{ChatID: -100, UserID: 2}: {admin: false, expires: time.Now().Add(time.Hour)},
			{ChatID: -100, UserID: 3}: {admin: true, expires: time.Now().Add(time.Hour)},
		},
		agentJobs: make(map[int64]*agentJob),
	}
	var messages []string
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/getChatMember") {
			t.Fatalf("unexpected getChatMember call for cached/owner check")
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.Text != "" {
			messages = append(messages, body.Text)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`)), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	ctx := context.Background()
	groupChat := telegram.Chat{ID: -100, Type: "supergroup"}
	for _, tc := range []struct {
		name string
		msg  *telegram.Message
		want bool
	}{
		{
			name: "bot owner in group",
			msg:  &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 1}},
			want: true,
		},
		{
			name: "spoofed channel with owner From",
			msg:  &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 1}, SenderChat: &telegram.Chat{ID: -999}},
			want: false,
		},
		{
			name: "bot-flagged owner",
			msg:  &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 1, IsBot: true}},
			want: false,
		},
		{
			name: "regular group admin",
			msg:  &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 3}},
			want: true,
		},
		{
			name: "regular non-admin",
			msg:  &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 2}},
			want: false,
		},
	} {
		got, err := b.isAdmin(ctx, tc.msg)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: isAdmin() = %v, want %v", tc.name, got, tc.want)
		}
	}

	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.agentJobs[-100] = &agentJob{
		message: telegram.Message{Chat: groupChat, From: &telegram.User{ID: 2}},
		ownerID: 2,
		cancel:  cancel,
	}
	if err := b.agentControlCommand(ctx, &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 4}}, "agentstop"); err != nil {
		t.Fatal(err)
	}
	if jobCtx.Err() != nil {
		t.Fatal("non-owner unrelated user stopped someone else's agent job")
	}
	if err := b.agentControlCommand(ctx, &telegram.Message{Chat: groupChat, From: &telegram.User{ID: 1}}, "agentstop"); err != nil {
		t.Fatal(err)
	}
	if jobCtx.Err() == nil {
		t.Fatal("bot owner could not stop someone else's agent job")
	}
	if len(messages) < 2 || !strings.Contains(messages[0], "только тот") || !strings.Contains(messages[1], "Останавливаю") {
		t.Fatalf("unexpected /agentstop replies: %v", messages)
	}
}

func TestBotOwnerGetsFeminineOwnerPromptInLLM(t *testing.T) {
	store, err := access.Open(filepath.Join(t.TempDir(), "bans.json"), []string{"777"})
	if err != nil {
		t.Fatal(err)
	}
	b := concurrentTestBot()
	b.access = store
	b.cfg.LLMTriggerWords = []string{"мяу"}

	var lastSystem string
	previous := http.DefaultTransport
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Hostname() == "llm.test":
			var payload struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if len(payload.Messages) > 0 {
				lastSystem, _ = payload.Messages[0].Content.(string)
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"мяу :3"}}]}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		default:
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
		}
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	ownerInstr := resources.Get("llm.prompt.owner_instruction")
	group := telegram.Chat{ID: -1001, Type: "supergroup"}

	// Owner speaking in a group chat gets the feminine owner instruction.
	lastSystem = ""
	if err := b.handleLLM(context.Background(), &telegram.Message{
		MessageID: 1, Chat: group, From: &telegram.User{ID: 777, FirstName: "momoka"}, Text: "мяу привет",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lastSystem, ownerInstr) {
		t.Fatalf("owner system prompt missing owner instruction: %q", lastSystem)
	}

	// Non-owner even with the same display name must NOT get the owner instruction.
	lastSystem = ""
	if err := b.handleLLM(context.Background(), &telegram.Message{
		MessageID: 2, Chat: group, From: &telegram.User{ID: 888, FirstName: "momoka"}, Text: "мяу привет",
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lastSystem, ownerInstr) {
		t.Fatalf("non-owner unexpectedly received owner instruction: %q", lastSystem)
	}
}
