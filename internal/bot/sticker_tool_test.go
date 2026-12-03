package bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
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
				if tool.Function.Name == "send_sticker" {
					t.Errorf("send_sticker must not be advertised when no packs are configured")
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
			wantReplyID := 17
			if target == "reply" {
				wantReplyID = 16
				msg.ReplyToMessage = &telegram.Message{MessageID: 16, Chat: telegram.Chat{ID: 1}, Text: "Смотри"}
			}

			requests, getSetCalls, sendStickerCalls, answers := 0, 0, 0, 0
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
						found := false
						for _, tool := range payload.Tools {
							if tool.Function.Name == "send_sticker" {
								found = true
								if !strings.Contains(tool.Function.Description, "CuteCats") || !strings.Contains(tool.Function.Description, "❤️") {
									t.Errorf("catalog missing pack or emoji: %s", tool.Function.Description)
								}
								if strings.Contains(tool.Function.Description, "<inject>") {
									t.Errorf("title was not sanitized: %s", tool.Function.Description)
								}
							}
						}
						if !found {
							t.Error("send_sticker not advertised")
						}
						if requests == 1 {
							// Also include a duplicate call in the same turn to verify single-send guard.
							args, _ := json.Marshal(map[string]string{"pack": "CuteCats", "emoji": "❤", "target": target})
							call := map[string]any{"id": "stk-1", "type": "function", "function": map[string]any{"name": "send_sticker", "arguments": string(args)}}
							call2 := map[string]any{"id": "stk-2", "type": "function", "function": map[string]any{"name": "send_sticker", "arguments": string(args)}}
							encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{call, call2}}}}})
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
						if observations != 2 || sendStickerCalls != 1 {
							t.Errorf("expected 2 tool observations and 1 sendSticker, got obs=%d sends=%d", observations, sendStickerCalls)
						}
						body = `{"choices":[{"message":{"content":"Мяу!"}}]}`
					}
				case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
					getSetCalls++
					body = `{"ok":true,"result":{"name":"CuteCats","title":"Cute <inject> Cats","sticker_type":"regular","stickers":[{"file_id":"file-heart","type":"regular","emoji":"❤️"},{"file_id":"file-laugh","type":"regular","emoji":"😂"}]}}`
				case strings.HasSuffix(r.URL.Path, "/sendSticker"):
					sendStickerCalls++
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
					if payload.ChatID != 1 || payload.Sticker != "file-heart" || payload.ReplyParameters == nil || payload.ReplyParameters.MessageID != wantReplyID {
						t.Errorf("unexpected sendSticker payload: %#v", payload)
					}
				case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
					body = `{"ok":true,"result":true}`
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					answers++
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
		})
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
	tools := b.stickerTools(context.Background(), msg)
	if len(tools) != 1 {
		t.Fatalf("expected 1 sticker tool, got %d", len(tools))
	}
	tool := tools[0]

	res, err := tool.Execute(context.Background(), map[string]string{"target": "reply", "pack": "CuteCats", "emoji": "😺"})
	if err != nil || !strings.Contains(res, "not sent") {
		t.Fatalf("cross-chat reply accepted: %q %v", res, err)
	}
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CuteCats", "emoji": "🛸"})
	if err != nil || !strings.Contains(res, "😺") {
		t.Fatalf("no_match did not list available emojis: %q %v", res, err)
	}
	if sendCalls != 0 {
		t.Fatalf("expected 0 sends after validation errors, got %d", sendCalls)
	}

	// API failure is recorded so subsequent call does not retry sending.
	failSend = true
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CuteCats", "emoji": "😺"})
	if err != nil || !strings.Contains(res, "could not be sent") {
		t.Fatalf("expected failure observation, got %q %v", res, err)
	}
	res, err = tool.Execute(context.Background(), map[string]string{"pack": "CuteCats", "emoji": "😺"})
	if err != nil || !strings.Contains(res, "already attempted") {
		t.Fatalf("expected already_attempted after failed send, got %q %v", res, err)
	}
	if sendCalls != 1 {
		t.Fatalf("expected exactly 1 send attempt, got %d", sendCalls)
	}

	// Verify /agent mode excludes send_sticker even when packs are configured.
	b2 := concurrentTestBot()
	b2.cfg.LLMStickerPacks = []string{"CuteCats"}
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
				if advertised.Function.Name == "send_sticker" {
					t.Fatal("send_sticker must not be advertised in /agent mode")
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
