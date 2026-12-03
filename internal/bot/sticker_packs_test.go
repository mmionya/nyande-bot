package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func TestParseStickerPackName(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"CuteCats_1", "CuteCats_1"},
		{"https://t.me/addstickers/CuteCats_1", "CuteCats_1"},
		{"http://t.me/addstickers/CuteCats_1/", "CuteCats_1"},
		{"t.me/addstickers/CuteCats_1?foo=bar", "CuteCats_1"},
		{"https://telegram.me/addstickers/Dogs_Pack", "Dogs_Pack"},
		{"https://telegram.dog/addstickers/DogPack", "DogPack"},
		{"https://t.me/addstickers/CuteCats_1).", "CuteCats_1"},
		{"", ""},
		{"bad name", ""},
		{"https://example.com/addstickers/CuteCats", ""},
		{"https://t.me/CuteCats", ""},
		{"https://t.me/addstickers/a/b", ""},
		{strings.Repeat("a", 65), ""},
	}
	for _, tc := range tests {
		if got := parseStickerPackName(tc.raw); got != tc.want {
			t.Errorf("parseStickerPackName(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestStickerPackStorePersistenceAndLimits(t *testing.T) {
	path := filepath.Join(privateStorageDir(t), "sticker-packs.json")
	store, err := loadStickerPackStore(path)
	if err != nil {
		t.Fatal(err)
	}
	added, err := store.Add(-100, "CuteCats")
	if err != nil || !added {
		t.Fatalf("first Add failed: added=%t err=%v", added, err)
	}
	// Case-insensitive duplicate is ignored.
	added, err = store.Add(-100, "cutecats")
	if err != nil || added {
		t.Fatalf("duplicate Add result: added=%t err=%v", added, err)
	}
	for i := 1; i < maxStickerPacksPerChat; i++ {
		if ok, err := store.Add(-100, fmt.Sprintf("Pack_%02d", i)); err != nil || !ok {
			t.Fatalf("Add #%d failed: ok=%t err=%v", i, ok, err)
		}
	}
	if _, err := store.Add(-100, "OverflowPack"); err != errStickerPackLimit {
		t.Fatalf("expected limit error, got %v", err)
	}

	reloaded, err := loadStickerPackStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.List(-100); len(got) != maxStickerPacksPerChat || got[0] != "CuteCats" {
		t.Fatalf("unexpected reloaded list: len=%d list=%#v", len(got), got)
	}

	removed, err := reloaded.Remove(-100, "cutecats")
	if err != nil || !removed {
		t.Fatalf("Remove failed: removed=%t err=%v", removed, err)
	}
	count, err := reloaded.Clear(-100)
	if err != nil || count != maxStickerPacksPerChat-1 {
		t.Fatalf("Clear failed: count=%d err=%v", count, err)
	}
	if got := reloaded.List(-100); len(got) != 0 {
		t.Fatalf("expected empty list after Clear, got %#v", got)
	}
}

func TestStickersCommandFlows(t *testing.T) {
	path := filepath.Join(privateStorageDir(t), "sticker-packs.json")
	store, err := loadStickerPackStore(path)
	if err != nil {
		t.Fatal(err)
	}
	b := concurrentTestBot()
	b.cfg.LLMStickerPacks = []string{"GlobalPack"}
	b.stickerPacks = store
	b.adminCache = map[adminKey]adminEntry{
		{ChatID: -100, UserID: 1}: {admin: true, expires: time.Now().Add(time.Hour)},
		{ChatID: -100, UserID: 2}: {admin: false, expires: time.Now().Add(time.Hour)},
	}

	var sent []string
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			var payload struct{ Name string }
			_ = json.NewDecoder(r.Body).Decode(&payload)
			switch payload.Name {
			case "CatsPack":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"CatsPack","title":"Cats","sticker_type":"regular","stickers":[{"file_id":"f1","type":"regular","emoji":"😺"},{"file_id":"f2","type":"regular","emoji":"😸"}]}}`)),
				}, nil
			case "ReplyPack":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"ReplyPack","title":"Replies","sticker_type":"regular","stickers":[{"file_id":"r1","type":"regular","emoji":"❤️"}]}}`)),
				}, nil
			case "EmojiPack":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"EmojiPack","title":"Emojis","sticker_type":"custom_emoji","stickers":[{"file_id":"e1","type":"custom_emoji","emoji":"😎"}]}}`)),
				}, nil
			default:
				return &http.Response{
					StatusCode: 400,
					Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: STICKERSET_INVALID"}`)),
				}, nil
			}
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var payload struct{ Text string }
			_ = json.NewDecoder(r.Body).Decode(&payload)
			sent = append(sent, payload.Text)
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":55}}`)),
			}, nil
		default:
			t.Fatalf("unexpected HTTP call: %s", r.URL.Path)
			return nil, nil
		}
	})

	ctx := context.Background()
	adminMsg := func(text string, reply *telegram.Message) *telegram.Message {
		return &telegram.Message{
			MessageID: 10, Chat: telegram.Chat{ID: -100, Type: "supergroup"},
			From: &telegram.User{ID: 1}, Text: text, ReplyToMessage: reply,
		}
	}
	userMsg := func(text string) *telegram.Message {
		return &telegram.Message{
			MessageID: 11, Chat: telegram.Chat{ID: -100, Type: "supergroup"},
			From: &telegram.User{ID: 2}, Text: text,
		}
	}

	// Non-admin cannot add, but can list.
	if err := b.stickersCommand(ctx, userMsg("/stickers add CatsPack"), "add CatsPack"); err != nil {
		t.Fatal(err)
	}
	if err := b.stickersCommand(ctx, userMsg("/stickers"), ""); err != nil {
		t.Fatal(err)
	}
	// Admin adds via URL and via reply to a sticker.
	if err := b.stickersCommand(ctx, adminMsg("/stickers add https://t.me/addstickers/CatsPack", nil), "add https://t.me/addstickers/CatsPack"); err != nil {
		t.Fatal(err)
	}
	if err := b.stickersCommand(ctx, adminMsg("/stickers add", &telegram.Message{Sticker: &telegram.Sticker{SetName: "ReplyPack"}}), "add"); err != nil {
		t.Fatal(err)
	}
	// Custom emoji pack is rejected.
	if err := b.stickersCommand(ctx, adminMsg("/stickers add EmojiPack", nil), "add EmojiPack"); err != nil {
		t.Fatal(err)
	}
	// Global pack cannot be removed from chat.
	if err := b.stickersCommand(ctx, adminMsg("/stickers remove GlobalPack", nil), "remove GlobalPack"); err != nil {
		t.Fatal(err)
	}
	// Remove chat pack, list, and clear.
	if err := b.stickersCommand(ctx, adminMsg("/stickers remove CatsPack", nil), "remove CatsPack"); err != nil {
		t.Fatal(err)
	}
	if err := b.stickersCommand(ctx, adminMsg("/stickers", nil), ""); err != nil {
		t.Fatal(err)
	}
	if err := b.stickersCommand(ctx, adminMsg("/stickers clear", nil), "clear"); err != nil {
		t.Fatal(err)
	}
	// Private chat allows any user to add.
	pmMsg := &telegram.Message{MessageID: 12, Chat: telegram.Chat{ID: 555, Type: "private"}, From: &telegram.User{ID: 555}, Text: "/stickers add CatsPack"}
	if err := b.stickersCommand(ctx, pmMsg, "add CatsPack"); err != nil {
		t.Fatal(err)
	}

	wantSubstrings := []string{
		resources.Get("telegram.stickers.admin_only"),
		"GlobalPack",
		"CatsPack",
		"ReplyPack",
		resources.Get("telegram.stickers.unsupported_type"),
		"GlobalPack",
		"CatsPack",
		"ReplyPack",
		"1",
		"CatsPack",
	}
	if len(sent) != len(wantSubstrings) {
		t.Fatalf("got %d messages, want %d: %#v", len(sent), len(wantSubstrings), sent)
	}
	for i, want := range wantSubstrings {
		if !strings.Contains(sent[i], want) {
			t.Errorf("message[%d] = %q, want substring %q", i, sent[i], want)
		}
	}
	if got := b.stickerPacks.List(-100); len(got) != 0 {
		t.Fatalf("chat -100 should be cleared: %#v", got)
	}
	if got := b.stickerPacks.List(555); !reflect.DeepEqual(got, []string{"CatsPack"}) {
		t.Fatalf("private chat packs = %#v, want [CatsPack]", got)
	}
}
