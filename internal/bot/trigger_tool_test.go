package bot

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/access"
	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/telegram"
)

func newTriggerTestBot(t *testing.T, ownerIDs []int64, memberStatus string) *Bot {
	t.Helper()
	ownerStrings := make([]string, len(ownerIDs))
	for i, id := range ownerIDs {
		ownerStrings[i] = strconv.FormatInt(id, 10)
	}
	accessStore, err := access.Open(filepath.Join(t.TempDir(), "bans.json"), ownerStrings)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := loadLLMChatSettings(filepath.Join(t.TempDir(), "llm.json"))
	if err != nil {
		t.Fatal(err)
	}
	isAdmin := memberStatus == "administrator" || memberStatus == "creator"
	return &Bot{
		cfg: config.Config{
			LLMTriggerWords: []string{"нянде", "nyande"},
		},
		access:    accessStore,
		telegram:  telegram.New("test-token"),
		llmConfig: settings,
		identity:  telegram.User{ID: 999, Username: "nyande_bot"},
		adminCache: map[adminKey]adminEntry{
			{ChatID: -1001, UserID: 42}:  {admin: isAdmin, expires: time.Now().Add(time.Hour)},
			{ChatID: -1001, UserID: 777}: {admin: isAdmin, expires: time.Now().Add(time.Hour)},
		},
	}
}

func TestManageTriggerWordsLifecycleAndGroupMatching(t *testing.T) {
	b := newTriggerTestBot(t, []int64{42}, "member")
	ctx := context.Background()
	ownerMsg := &telegram.Message{
		Chat: telegram.Chat{ID: -1001, Type: "supergroup"},
		From: &telegram.User{ID: 42, Username: "momoka"},
	}
	otherChatMsg := &telegram.Message{
		Chat: telegram.Chat{ID: -2002, Type: "supergroup"},
		From: &telegram.User{ID: 42, Username: "momoka"},
	}
	tool := b.triggerWordsTool(ownerMsg)

	// Default list.
	out, err := tool.Execute(ctx, map[string]string{"action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "default") || !strings.Contains(out, "нянде, nyande") {
		t.Fatalf("unexpected default list output: %s", out)
	}

	// Add new trigger words.
	out, err = tool.Execute(ctx, map[string]string{"action": "add", "words": "Котик, пушистик, котик"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "нянде, nyande, котик, пушистик") {
		t.Fatalf("unexpected add output: %s", out)
	}
	if !b.shouldHandleGroupLLM(&telegram.Message{Chat: ownerMsg.Chat, Text: "эй котик привет"}) {
		t.Fatal("chat should immediately respond to newly added trigger word")
	}
	if b.shouldHandleGroupLLM(&telegram.Message{Chat: otherChatMsg.Chat, Text: "эй котик привет"}) {
		t.Fatal("other chat must stay on default trigger words")
	}

	// Remove a trigger word.
	out, err = tool.Execute(ctx, map[string]string{"action": "remove", "words": "nyande, пушистик"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "нянде, котик") || strings.Contains(out, "nyande") {
		t.Fatalf("unexpected remove output: %s", out)
	}
	if b.shouldHandleGroupLLM(&telegram.Message{Chat: ownerMsg.Chat, Text: "nyande привет"}) {
		t.Fatal("chat should stop responding to removed trigger word")
	}
	if !b.shouldHandleGroupLLM(&telegram.Message{Chat: otherChatMsg.Chat, Text: "nyande привет"}) {
		t.Fatal("other chat should still respond to default trigger word")
	}

	// Replace with set.
	out, err = tool.Execute(ctx, map[string]string{"action": "set", "words": "лиса; барсик"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "лиса, барсик") || strings.Contains(out, "котик") {
		t.Fatalf("unexpected set output: %s", out)
	}
	if !b.shouldHandleGroupLLM(&telegram.Message{Chat: ownerMsg.Chat, Text: "барсик тут?"}) {
		t.Fatal("chat should respond to set trigger word")
	}
	if b.shouldHandleGroupLLM(&telegram.Message{Chat: ownerMsg.Chat, Text: "нянде тут?"}) {
		t.Fatal("chat should not respond to replaced trigger word")
	}

	// List shows custom source.
	out, err = tool.Execute(ctx, map[string]string{"action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "custom") || !strings.Contains(out, "лиса, барсик") {
		t.Fatalf("unexpected custom list output: %s", out)
	}

	// Reset restores defaults.
	out, err = tool.Execute(ctx, map[string]string{"action": "reset"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "нянде, nyande") {
		t.Fatalf("unexpected reset output: %s", out)
	}
	if !b.shouldHandleGroupLLM(&telegram.Message{Chat: ownerMsg.Chat, Text: "нянде привет"}) {
		t.Fatal("reset chat should respond to default trigger word")
	}
	if b.shouldHandleGroupLLM(&telegram.Message{Chat: ownerMsg.Chat, Text: "барсик привет"}) {
		t.Fatal("reset chat should stop responding to old custom trigger word")
	}
}

func TestManageTriggerWordsPermissions(t *testing.T) {
	ctx := context.Background()
	b := newTriggerTestBot(t, []int64{42}, "member")
	regularMsg := &telegram.Message{
		Chat: telegram.Chat{ID: -1001, Type: "supergroup"},
		From: &telegram.User{ID: 777, Username: "guest"},
	}
	tool := b.triggerWordsTool(regularMsg)

	// Non-admin can list.
	out, err := tool.Execute(ctx, map[string]string{"action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "нянде") {
		t.Fatalf("non-admin should be allowed to list triggers: %s", out)
	}

	// Non-admin cannot modify.
	for _, action := range []string{"add", "remove", "set", "reset"} {
		out, err := tool.Execute(ctx, map[string]string{"action": action, "words": "киса"})
		if err != nil {
			t.Fatalf("action %s returned error: %v", action, err)
		}
		if !strings.Contains(strings.ToLower(out), "admin") {
			t.Fatalf("expected admin-only rejection for %s, got: %s", action, out)
		}
	}
	if _, ok := b.llmConfig.TriggerWords(-1001); ok {
		t.Fatal("non-admin modified trigger words")
	}

	// Group administrator can modify even if not bot owner.
	adminBot := newTriggerTestBot(t, []int64{42}, "administrator")
	adminTool := adminBot.triggerWordsTool(regularMsg)
	out, err = adminTool.Execute(ctx, map[string]string{"action": "add", "words": "киса"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "киса") {
		t.Fatalf("group admin should be able to add trigger words: %s", out)
	}
}

func TestManageTriggerWordsValidation(t *testing.T) {
	ctx := context.Background()
	b := newTriggerTestBot(t, []int64{42}, "member")
	ownerMsg := &telegram.Message{
		Chat: telegram.Chat{ID: -1001, Type: "supergroup"},
		From: &telegram.User{ID: 42},
	}
	tool := b.triggerWordsTool(ownerMsg)

	cases := []struct {
		name   string
		action string
		words  string
	}{
		{"invalid action", "clear", "киса"},
		{"empty words", "add", "  , ;  "},
		{"too short", "add", "я"},
		{"punctuation only", "add", "!!!"},
		{"too long", "add", strings.Repeat("а", maxTriggerWordRunes+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tool.Execute(ctx, map[string]string{"action": tc.action, "words": tc.words})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(out, "updated") {
				t.Fatalf("expected validation failure for %s, got: %s", tc.name, out)
			}
		})
	}

	// Exceeding maxTriggerWordsPerChat (20).
	many := make([]string, 0, maxTriggerWordsPerChat+1)
	for i := 0; i <= maxTriggerWordsPerChat; i++ {
		many = append(many, "word"+string(rune('a'+i%26))+string(rune('0'+i/26)))
	}
	out, err := tool.Execute(ctx, map[string]string{"action": "set", "words": strings.Join(many, ", ")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "20") {
		t.Fatalf("expected max-count rejection, got: %s", out)
	}
	if _, ok := b.llmConfig.TriggerWords(-1001); ok {
		t.Fatal("failed validations should not persist changes")
	}
}
