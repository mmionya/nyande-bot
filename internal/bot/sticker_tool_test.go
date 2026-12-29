package bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func TestSendStickerToolNotAdvertisedWithoutPacks(t *testing.T) {
	b := concurrentTestBot()
	getStickerSetCalls := 0
	requests := 0
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"ok":true,"result":{"message_id":99}}`
		switch {
		case r.URL.Hostname() == "llm.test":
			requests++
			var payload struct {
				Tools []struct{ Function struct{ Name string } }
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			for _, tool := range payload.Tools {
				if tool.Function.Name == "send_sticker" || tool.Function.Name == "manage_sticker_packs" {
					t.Errorf("%s must not be advertised without packs/store", tool.Function.Name)
				}
			}
			body = `{"choices":[{"message":{"content":"Привет!"}}]}`
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			getStickerSetCalls++
		case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
			body = `{"ok":true,"result":true}`
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	msg := &telegram.Message{MessageID: 1, Chat: telegram.Chat{ID: 10, Type: "private"}, Text: "Привет"}
	if err := b.handleLLM(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || getStickerSetCalls != 0 {
		t.Fatalf("unexpected calls: requests=%d getStickerSet=%d", requests, getStickerSetCalls)
	}
}

func TestSendStickerToolEndToEndAndCaching(t *testing.T) {
	for _, target := range []string{"current", "reply"} {
		t.Run(target, func(t *testing.T) {
			b := concurrentTestBot()
			store, err := loadStickerPackStore(filepath.Join(privateStorageDir(t), "packs.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Add(1, "CuteCats"); err != nil {
				t.Fatal(err)
			}
			b.stickerPacks = store

			msg := &telegram.Message{MessageID: 17, Chat: telegram.Chat{ID: 1, Type: "private"}, Text: "Отправь стикер"}
			wantReplyID := 16
			if target == "reply" {
				msg.ReplyToMessage = &telegram.Message{MessageID: 16, Chat: telegram.Chat{ID: 1}, Text: "Смотри"}
			}

			requests, getSetCalls, sendStickerCalls, answers := 0, 0, 0, 0
			var events []string
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
				status, body := 200, `{"ok":true,"result":{"message_id":99}}`
				switch {
				case r.URL.Hostname() == "llm.test":
					requests++
					var payload struct {
						Tools []struct {
							Function struct {
								Name        string
								Description string
							}
						}
						Messages []struct{ Role, Content string }
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					if requests == 1 || requests == 3 {
						foundSend, foundManage := false, false
						for _, tool := range payload.Tools {
							if tool.Function.Name == "send_sticker" {
								foundSend = true
								if !strings.Contains(tool.Function.Description, "CuteCats") || !strings.Contains(tool.Function.Description, "❤️") {
									t.Errorf("catalog missing pack or emoji: %s", tool.Function.Description)
								}
								if strings.Contains(tool.Function.Description, "<inject>") {
									t.Errorf("title was not sanitized: %s", tool.Function.Description)
								}
							}
							if tool.Function.Name == "manage_sticker_packs" {
								foundManage = true
							}
						}
						if !foundSend || !foundManage {
							t.Errorf("missing expected tools: send=%t manage=%t", foundSend, foundManage)
						}
						if requests == 1 {
							args, _ := json.Marshal(map[string]string{"pack": "CuteCats", "emoji": "❤", "target": target})
							call := map[string]any{"id": "stk-1", "type": "function", "function": map[string]any{"name": "send_sticker", "arguments": string(args)}}
							encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{call}}}}})
							body = string(encoded)
						} else {
							body = `{"choices":[{"message":{"content":"Второй ответ"}}]}`
						}
					} else {
						observations := 0
						for _, m := range payload.Messages {
							if m.Role == "tool" {
								observations++
							}
						}
						if observations != 1 || sendStickerCalls != 0 {
							t.Errorf("expected 1 tool observation and 0 premature sendSticker calls, got obs=%d sends=%d", observations, sendStickerCalls)
						}
						body = `{"choices":[{"message":{"content":"Мяу!"}}]}`
					}
				case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
					getSetCalls++
					body = `{"ok":true,"result":{"name":"CuteCats","title":"Cute <inject> Cats","sticker_type":"regular","stickers":[{"file_id":"file-heart","type":"regular","emoji":"❤️"},{"file_id":"file-laugh","type":"regular","emoji":"😂"}]}}`
				case strings.HasSuffix(r.URL.Path, "/sendSticker"):
					sendStickerCalls++
					events = append(events, "sendSticker")
					var payload struct {
						ChatID          int64  `json:"chat_id"`
						Sticker         string `json:"sticker"`
						ReplyParameters *struct {
							MessageID int `json:"message_id"`
						} `json:"reply_parameters"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					if payload.ChatID != 1 || payload.Sticker != "file-heart" {
						t.Errorf("unexpected sendSticker payload: %#v", payload)
					}
					if target == "current" && payload.ReplyParameters != nil {
						t.Errorf("current target sticker sent after text should omit reply_parameters, got %#v", payload.ReplyParameters)
					}
					if target == "reply" && (payload.ReplyParameters == nil || payload.ReplyParameters.MessageID != wantReplyID) {
						t.Errorf("reply target sticker should reply to %d, got %#v", wantReplyID, payload.ReplyParameters)
					}
				case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
					body = `{"ok":true,"result":true}`
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					answers++
					events = append(events, "sendMessage")
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})

			if err := b.handleLLM(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			// Second turn should reuse cached sticker set without calling getStickerSet again.
			if err := b.handleLLM(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			if getSetCalls != 1 || sendStickerCalls != 1 || answers != 2 {
				t.Fatalf("getSet=%d sendSticker=%d answers=%d", getSetCalls, sendStickerCalls, answers)
			}
			wantEvents := []string{"sendMessage", "sendSticker", "sendMessage"}
			if !reflect.DeepEqual(events, wantEvents) {
				t.Fatalf("event order = %#v, want %#v", events, wantEvents)
			}
		})
	}
}

func TestSendStickerMultiBurstAndLimits(t *testing.T) {
	b := concurrentTestBot()
	b.cfg.LLMStickerPacks = []string{"CatsPack"}

	type sentRecord struct {
		sticker string
		replyTo int
	}
	var sent []sentRecord
	failOnSend := 0
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"CatsPack","title":"Cats","sticker_type":"regular","stickers":[{"file_id":"f1","type":"regular","emoji":"😺"},{"file_id":"f2","type":"regular","emoji":"😸"},{"file_id":"f3","type":"regular","emoji":"😹"},{"file_id":"f4","type":"regular","emoji":"😻"},{"file_id":"f5","type":"regular","emoji":"😼"},{"file_id":"f6","type":"regular","emoji":"😽"}]}}`)),
			}, nil
		case strings.HasSuffix(r.URL.Path, "/sendSticker"):
			if failOnSend > 0 && len(sent)+1 == failOnSend {
				return &http.Response{
					StatusCode: 403,
					Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`)),
				}, nil
			}
			var payload struct {
				Sticker         string `json:"sticker"`
				ReplyParameters *struct {
					MessageID int `json:"message_id"`
				} `json:"reply_parameters"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			replyID := 0
			if payload.ReplyParameters != nil {
				replyID = payload.ReplyParameters.MessageID
			}
			sent = append(sent, sentRecord{sticker: payload.Sticker, replyTo: replyID})
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":55}}`)),
			}, nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
			return nil, nil
		}
	})

	msg := &telegram.Message{
		MessageID:      20,
		Chat:           telegram.Chat{ID: 1, Type: "private"},
		ReplyToMessage: &telegram.Message{MessageID: 19, Chat: telegram.Chat{ID: 1}},
	}
	tool, _, flush, ok := b.sendStickerTool(context.Background(), msg, nil)
	if !ok {
		t.Fatal("expected send_sticker tool")
	}

	// Invalid counts do not consume budget.
	for _, badCount := range []string{"0", "6", "abc", "2.5"} {
		res, err := tool.Execute(context.Background(), map[string]string{"pack": "CatsPack", "count": badCount})
		if err != nil || !strings.Contains(res, "No sticker was sent") {
			t.Fatalf("invalid count %q accepted: %q %v", badCount, res, err)
		}
	}
	if len(sent) != 0 {
		t.Fatalf("expected 0 sends after invalid counts, got %d", len(sent))
	}

	// Burst of 3 distinct stickers queued, then 2 more (total 5).
	res, err := tool.Execute(context.Background(), map[string]string{"pack": "CatsPack", "count": "3"})
	if err != nil || !strings.Contains(res, "Queued 3 stickers") || !strings.Contains(res, "3/5") {
		t.Fatalf("unexpected burst result: %q %v", res, err)
	}
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CatsPack", "count": "4", "target": "reply"})
	if err != nil || !strings.Contains(res, "Queued 2 stickers") || !strings.Contains(res, "5/5") {
		t.Fatalf("unexpected clamped result: %q %v", res, err)
	}
	// 6th sticker in same turn is rejected with limit_reached before flush.
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CatsPack"})
	if err != nil || !strings.Contains(res, "limit of 5") {
		t.Fatalf("expected limit_reached, got res=%q err=%v", res, err)
	}
	if len(sent) != 0 {
		t.Fatalf("stickers should not be sent before flush, got %d", len(sent))
	}

	if err := flush(context.Background(), false); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	if len(sent) != 5 || sent[0].replyTo != 20 || sent[1].replyTo != 0 || sent[2].replyTo != 0 || sent[3].replyTo != 19 || sent[4].replyTo != 0 {
		t.Fatalf("unexpected flushed sends: %#v", sent)
	}
	seen := make(map[string]bool)
	for _, item := range sent {
		if seen[item.sticker] {
			t.Fatalf("duplicate sticker sent across 5 unique candidates: %#v", sent)
		}
		seen[item.sticker] = true
	}
	// Second flush is a no-op.
	if err := flush(context.Background(), false); err != nil || len(sent) != 5 {
		t.Fatalf("second flush sent duplicates: len=%d err=%v", len(sent), err)
	}

	// Partial failure mid-burst during flush stops further sends.
	sent = nil
	failOnSend = 2
	tool2, _, flush2, ok := b.sendStickerTool(context.Background(), msg, nil)
	if !ok {
		t.Fatal("expected second send_sticker tool")
	}
	if _, err := tool2.Execute(context.Background(), map[string]string{"pack": "CatsPack", "count": "3"}); err != nil {
		t.Fatal(err)
	}
	if err := flush2(context.Background(), false); err == nil || len(sent) != 1 {
		t.Fatalf("expected mid-burst error with 1 sent, got len=%d err=%v", len(sent), err)
	}
}

func TestSendStickerToolEdgeCasesAndAgentExclusion(t *testing.T) {
	b := concurrentTestBot()
	b.cfg.LLMStickerPacks = []string{"CuteCats"}

	sendCalls := 0
	failSend := false
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"CuteCats","title":"Cute Cats","sticker_type":"regular","stickers":[{"file_id":"file-cat","type":"regular","emoji":"😺"}]}}`)),
			}, nil
		case strings.HasSuffix(r.URL.Path, "/sendSticker"):
			sendCalls++
			if failSend {
				return &http.Response{
					StatusCode: 403,
					Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":55}}`)),
			}, nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
			return nil, nil
		}
	})

	// Cross-chat reply must be rejected; missing emoji returns available emojis without consuming attempt.
	msg := &telegram.Message{
		MessageID: 1,
		Chat:      telegram.Chat{ID: 1, Type: "group"},
		ReplyToMessage: &telegram.Message{
			MessageID: 2,
			Chat:      telegram.Chat{ID: 999},
		},
	}
	tools, _, flush := b.stickerTools(context.Background(), msg)
	if len(tools) != 1 {
		t.Fatalf("expected 1 sticker tool, got %d", len(tools))
	}
	tool := tools[0]

	res, err := tool.Execute(context.Background(), map[string]string{"target": "reply", "pack": "CuteCats", "emoji": "😺"})
	if err != nil || !strings.Contains(res, "No sticker was sent") {
		t.Fatalf("cross-chat reply accepted: %q %v", res, err)
	}
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CuteCats", "emoji": "🛸"})
	if err != nil || !strings.Contains(res, "😺") {
		t.Fatalf("no_match did not list available emojis: %q %v", res, err)
	}
	if err := flush(context.Background(), false); err != nil || sendCalls != 0 {
		t.Fatalf("expected 0 sends after validation errors, got %d err=%v", sendCalls, err)
	}

	// API failure during flush returns error.
	failSend = true
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CuteCats", "emoji": "😺"})
	if err != nil || !strings.Contains(res, "queued") {
		t.Fatalf("expected queued observation, got %q %v", res, err)
	}
	if err := flush(context.Background(), false); err == nil || sendCalls != 1 {
		t.Fatalf("expected flush failure after 1 attempt, got sends=%d err=%v", sendCalls, err)
	}

	// If LLM fails after queueing a sticker, handleLLM must NOT flush it.
	b3 := concurrentTestBot()
	b3.cfg.LLMStickerPacks = []string{"CuteCats"}
	sendCalls = 0
	llmStep := 0
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Hostname() == "llm.test":
			llmStep++
			if llmStep == 1 {
				call := map[string]any{"id": "stk-fail", "type": "function", "function": map[string]any{"name": "send_sticker", "arguments": `{"pack":"CuteCats","emoji":"😺"}`}}
				encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{call}}}}})
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(encoded)))}, nil
			}
			return &http.Response{StatusCode: 500, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"boom"}}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"CuteCats","title":"Cute Cats","sticker_type":"regular","stickers":[{"file_id":"file-cat","type":"regular","emoji":"😺"}]}}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendSticker"):
			sendCalls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":55}}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":88}}`))}, nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
			return nil, nil
		}
	})
	if err := b3.handleLLM(context.Background(), &telegram.Message{MessageID: 9, Chat: telegram.Chat{ID: 1, Type: "private"}, Text: "скинь стикер"}); err != nil {
		t.Fatal(err)
	}
	if sendCalls != 0 {
		t.Fatalf("queued sticker was sent despite LLM error: %d", sendCalls)
	}

	// Verify /agent mode excludes both send_sticker and manage_sticker_packs.
	b2 := concurrentTestBot()
	b2.cfg.LLMStickerPacks = []string{"CuteCats"}
	store, err := loadStickerPackStore(filepath.Join(privateStorageDir(t), "agent-packs.json"))
	if err != nil {
		t.Fatal(err)
	}
	b2.stickerPacks = store
	agentRequests := 0
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Hostname() == "llm.test":
			agentRequests++
			var payload struct {
				Tools []struct{ Function struct{ Name string } }
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			for _, advertised := range payload.Tools {
				if advertised.Function.Name == "send_sticker" || advertised.Function.Name == "manage_sticker_packs" {
					t.Fatalf("%s must not be advertised in /agent mode", advertised.Function.Name)
				}
			}
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"Готово"}}]}`)),
			}, nil
		case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":77}}`))}, nil
		default:
			t.Fatalf("unexpected request in agent mode: %s", r.URL.Path)
			return nil, nil
		}
	})
	if err := b2.handleLLMRequest(context.Background(), &telegram.Message{MessageID: 5, Chat: telegram.Chat{ID: 1, Type: "private"}, Text: "Сделай отчёт"}, &llm.AgentOptions{}); err != nil {
		t.Fatal(err)
	}
	if agentRequests != 1 {
		t.Fatalf("expected 1 LLM request in agent mode, got %d", agentRequests)
	}
}

func TestManageStickerPacksToolPermissionsAndFlow(t *testing.T) {
	store, err := loadStickerPackStore(filepath.Join(privateStorageDir(t), "manage-packs.json"))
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

	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/getStickerSet") {
			var payload struct{ Name string }
			_ = json.NewDecoder(r.Body).Decode(&payload)
			switch payload.Name {
			case "GlobalPack":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"GlobalPack","title":"Global","sticker_type":"regular","stickers":[{"file_id":"g1","type":"regular","emoji":"😎"}]}}`)),
				}, nil
			case "CatsPack":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"CatsPack","title":"Cats","sticker_type":"regular","stickers":[{"file_id":"f1","type":"regular","emoji":"😺"}]}}`)),
				}, nil
			case "ReplyPack":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"ReplyPack","title":"Replies","sticker_type":"regular","stickers":[{"file_id":"r1","type":"regular","emoji":"❤️"}]}}`)),
				}, nil
			}
		}
		t.Fatalf("unexpected HTTP call: %s", r.URL.Path)
		return nil, nil
	})

	ctx := context.Background()
	nonAdminMsg := &telegram.Message{MessageID: 10, Chat: telegram.Chat{ID: -100, Type: "supergroup"}, From: &telegram.User{ID: 2}}
	nonAdminTools, _, _ := b.stickerTools(ctx, nonAdminMsg)
	var nonAdminTool llm.Tool
	for _, tool := range nonAdminTools {
		if tool.Name == "manage_sticker_packs" {
			nonAdminTool = tool
		}
	}
	if nonAdminTool.Name == "" {
		t.Fatal("manage_sticker_packs must be available even with only global packs")
	}

	// Non-admin can list, cannot add/remove/clear.
	res, err := nonAdminTool.Execute(ctx, map[string]string{"action": "list"})
	if err != nil || !strings.Contains(res, "GlobalPack") {
		t.Fatalf("non-admin list failed: %q %v", res, err)
	}
	for _, action := range []string{"add", "remove", "clear"} {
		res, err = nonAdminTool.Execute(ctx, map[string]string{"action": action, "pack": "CatsPack"})
		if err != nil || res != resources.Get("telegram.stickers.admin_only") {
			t.Fatalf("non-admin %s = %q, want admin_only (%v)", action, res, err)
		}
	}

	// Admin can add via URL and via replied sticker, remove, reject global removal, and clear.
	adminMsg := &telegram.Message{
		MessageID:      11,
		Chat:           telegram.Chat{ID: -100, Type: "supergroup"},
		From:           &telegram.User{ID: 1},
		ReplyToMessage: &telegram.Message{Sticker: &telegram.Sticker{SetName: "ReplyPack"}},
	}
	adminTool := b.manageStickerPacksTool(adminMsg)

	res, err = adminTool.Execute(ctx, map[string]string{"action": "add", "pack": "https://t.me/addstickers/CatsPack"})
	if err != nil || !strings.Contains(res, "CatsPack") {
		t.Fatalf("admin add by URL failed: %q %v", res, err)
	}
	res, err = adminTool.Execute(ctx, map[string]string{"action": "add"})
	if err != nil || !strings.Contains(res, "ReplyPack") {
		t.Fatalf("admin add by reply failed: %q %v", res, err)
	}
	if got := store.List(-100); !reflect.DeepEqual(got, []string{"CatsPack", "ReplyPack"}) {
		t.Fatalf("stored packs = %#v", got)
	}

	res, err = adminTool.Execute(ctx, map[string]string{"action": "remove", "pack": "GlobalPack"})
	if err != nil || !strings.Contains(res, "GlobalPack") {
		t.Fatalf("global pack removal response = %q %v", res, err)
	}
	res, err = adminTool.Execute(ctx, map[string]string{"action": "remove", "pack": "CatsPack"})
	if err != nil || !strings.Contains(res, "CatsPack") {
		t.Fatalf("admin remove failed: %q %v", res, err)
	}
	res, err = adminTool.Execute(ctx, map[string]string{"action": "clear"})
	if err != nil || !strings.Contains(res, "1") {
		t.Fatalf("admin clear failed: %q %v", res, err)
	}
	if got := store.List(-100); len(got) != 0 {
		t.Fatalf("expected empty store after clear, got %#v", got)
	}
}

func TestUngroundedStickerClaimTriggersRetryAndDeliversSticker(t *testing.T) {
	for _, tc := range []struct {
		name     string
		userText string
		draft    string
	}{
		{"explicit sticker claim", "привет", "Держи пару стикеров! :3"},
		{"follow-up without repeating word sticker", "скинь ещё стикеров", "Держи! :3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := concurrentTestBot()
			b.cfg.LLMStickerPacks = []string{"CuteCats"}
			requests, sends, answers := 0, 0, 0
			var events []string
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"ok":true,"result":{"message_id":99}}`
				switch {
				case r.URL.Hostname() == "llm.test":
					requests++
					var payload struct {
						Tools []struct{ Function struct{ Name string } }
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					switch requests {
					case 1:
						// Model pretends it sent stickers without calling send_sticker.
						encoded, _ := json.Marshal(map[string]any{
							"choices": []any{map[string]any{"message": map[string]any{"content": tc.draft}}},
						})
						body = string(encoded)
					case 2:
						// After CheckAnswer correction, model actually calls send_sticker (with null & float args too).
						call := map[string]any{
							"id":   "stk-fix",
							"type": "function",
							"function": map[string]any{
								"name":      "send_sticker",
								"arguments": `{"pack":"CuteCats","emoji":null,"target":null,"count":1.0}`,
							},
						}
						encoded, _ := json.Marshal(map[string]any{
							"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{call}}}},
						})
						body = string(encoded)
					case 3:
						body = `{"choices":[{"message":{"content":"Вот теперь точно скинул! :3"}}]}`
					default:
						t.Fatalf("unexpected LLM request #%d", requests)
					}
				case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
					body = `{"ok":true,"result":{"name":"CuteCats","title":"Cute Cats","sticker_type":"regular","stickers":[{"file_id":"cat-1","type":"regular","emoji":"😺"}]}}`
				case strings.HasSuffix(r.URL.Path, "/sendSticker"):
					sends++
					events = append(events, "sendSticker")
				case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
					body = `{"ok":true,"result":true}`
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					answers++
					events = append(events, "sendMessage")
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})

			msg := &telegram.Message{MessageID: 1, Chat: telegram.Chat{ID: 1, Type: "private"}, Text: tc.userText}
			if err := b.handleLLM(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			if requests != 3 || sends != 1 || answers != 1 {
				t.Fatalf("unexpected counts: requests=%d sends=%d answers=%d", requests, sends, answers)
			}
			if !reflect.DeepEqual(events, []string{"sendMessage", "sendSticker"}) {
				t.Fatalf("event order = %#v, want [sendMessage sendSticker]", events)
			}
		})
	}
}

func TestStickerGuardDoesNotTriggerOnNormalOrHonestRepliesOrPackManagement(t *testing.T) {
	if shouldRetryUnconfirmedStickerAnswer("привет", "Привет! Как дела?") {
		t.Fatal("normal greeting should not trigger sticker retry")
	}
	if shouldRetryUnconfirmedStickerAnswer("скинь стикер", "Не получилось отправить стикер, извини") {
		t.Fatal("honest failure message should not trigger sticker retry")
	}
	if shouldRetryUnconfirmedStickerAnswer("добавь стикерпак CatsPack", "Готово, добавил!") {
		t.Fatal("sticker pack management reply should not trigger sticker-delivery retry")
	}

	b := concurrentTestBot()
	b.cfg.LLMStickerPacks = []string{"CuteCats"}
	sends := 0
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"CuteCats","title":"Cute Cats","sticker_type":"regular","stickers":[{"file_id":"cat-1","type":"regular","emoji":"😺"}]}}`)),
			}, nil
		case strings.HasSuffix(r.URL.Path, "/sendSticker"):
			sends++
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":55}}`)),
			}, nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
			return nil, nil
		}
	})

	store, err := loadStickerPackStore(filepath.Join(privateStorageDir(t), "guard-packs.json"))
	if err != nil {
		t.Fatal(err)
	}
	b.stickerPacks = store
	if _, err := store.Add(1, "CuteCats"); err != nil {
		t.Fatal(err)
	}

	// Verify pack matching by title, URL, and float count (2.0).
	msg := &telegram.Message{MessageID: 1, Chat: telegram.Chat{ID: 1, Type: "private"}, Text: "скинь стикер"}
	tools, check, flush := b.stickerTools(context.Background(), msg)
	var sendTool, manageTool llm.Tool
	for _, tl := range tools {
		switch tl.Name {
		case "send_sticker":
			sendTool = tl
		case "manage_sticker_packs":
			manageTool = tl
		}
	}
	if check("Держи стикер!") == "" {
		t.Fatal("expected check to trigger when nothing sent yet")
	}
	if res, err := sendTool.Execute(context.Background(), map[string]string{
		"pack": "Cute Cats", "count": "2.0",
	}); err != nil || (!strings.Contains(res, "CuteCats") && !strings.Contains(res, "Sticker") && !strings.Contains(res, "queued")) {
		t.Fatalf("title pack match failed: %q %v", res, err)
	}
	if err := flush(context.Background(), false); err != nil || sends != 1 {
		t.Fatalf("expected 1 send on flush, got %d err=%v", sends, err)
	}
	if check("Держи стикер!") != "" {
		t.Fatal("expected check to allow answer after sticker was sent")
	}

	// Verify manage_sticker_packs suppresses check in a separate turn.
	tools2, check2, _ := b.stickerTools(context.Background(), msg)
	for _, tl := range tools2 {
		if tl.Name == "manage_sticker_packs" {
			manageTool = tl
		}
	}
	if _, err := manageTool.Execute(context.Background(), map[string]string{"action": "add", "pack": "CuteCats"}); err != nil {
		t.Fatal(err)
	}
	if check2("Готово!") != "" {
		t.Fatal("expected check to be suppressed after manage_sticker_packs mutation")
	}

	// Verify present-tense / RP sticker delivery claims and negations.
	if !shouldRetryUnconfirmedStickerAnswer("скинь стикер", "*радостно кивает и отправляет стикер* :3с Взгляни-ка сюда!") {
		t.Fatal("RP present-tense sticker claim should trigger retry")
	}
	if shouldRetryUnconfirmedStickerAnswer("скинь стикер", "Я сейчас не отправляю стикеры") {
		t.Fatal("present-tense negation should not trigger sticker retry")
	}
	if shouldRetryUnconfirmedStickerAnswer("привет", "*отправляет воздушный поцелуй*") {
		t.Fatal("non-sticker RP action on greeting should not trigger sticker retry")
	}
}

func TestSendStickerMultiCountWithSingleMatchingEmoji(t *testing.T) {
	var sent []string
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moderationTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			body := `{"ok":true,"result":{"name":"LoneySoul","title":"Loney Soul","sticker_type":"regular","stickers":[
				{"file_id":"s1","emoji":"😈","type":"regular"},
				{"file_id":"s2","emoji":"😭","type":"regular"},
				{"file_id":"s3","emoji":"🔥","type":"regular"},
				{"file_id":"s4","emoji":"💀","type":"regular"},
				{"file_id":"s5","emoji":"😺","type":"regular"}
			]}}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendSticker"):
			var req struct {
				Sticker string `json:"sticker"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sent = append(sent, req.Sticker)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
		default:
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		}
	})

	b := &Bot{
		cfg:      config.Config{LLMStickerPacks: []string{"LoneySoul"}},
		telegram: telegram.New("test-token"),
	}
	msg := &telegram.Message{MessageID: 1, Chat: telegram.Chat{ID: -1001, Type: "supergroup"}, Text: "насри стикерами"}

	// Case 1: count=5 with emoji matching only 1 sticker -> sends all 5 distinct stickers, starting with s1.
	tool, _, flush, ok := b.sendStickerTool(context.Background(), msg, nil)
	if !ok {
		t.Fatal("expected send_sticker tool")
	}
	res, err := tool.Execute(context.Background(), map[string]string{"pack": "LoneySoul", "emoji": "😈", "count": "5"})
	if err != nil || !strings.Contains(res, "5 stickers") {
		t.Fatalf("expected 5 stickers queued, got res=%q err=%v", res, err)
	}
	if err := flush(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 5 || sent[0] != "s1" {
		t.Fatalf("expected 5 stickers starting with s1, got %v", sent)
	}

	// Case 2: count=5 with non-matching emoji -> falls back to pack and sends 5 stickers instead of no_match.
	sent = nil
	tool2, _, flush2, ok := b.sendStickerTool(context.Background(), msg, nil)
	if !ok {
		t.Fatal("expected send_sticker tool")
	}
	res2, err := tool2.Execute(context.Background(), map[string]string{"pack": "LoneySoul", "emoji": "🤡", "count": "5"})
	if err != nil || !strings.Contains(res2, "5 stickers") {
		t.Fatalf("expected 5 stickers queued on unmatched emoji with count=5, got res=%q err=%v", res2, err)
	}
	if err := flush2(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 5 {
		t.Fatalf("expected 5 stickers sent, got %v", sent)
	}
}
