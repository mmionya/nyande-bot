package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestStickerUpdateDecoding(t *testing.T) {
	var update Update
	err := json.Unmarshal([]byte(`{"update_id":1,"message":{"message_id":2,"chat":{"id":3,"type":"private"},"sticker":{"file_id":"original","file_unique_id":"unique","type":"regular","width":512,"height":256,"is_animated":true,"is_video":false,"emoji":"😂","set_name":"FunnyCats","thumbnail":{"file_id":"preview"},"file_size":123}}}`), &update)
	if err != nil || update.Message == nil || update.Message.Sticker == nil {
		t.Fatalf("sticker lost: %#v %v", update, err)
	}
	s := update.Message.Sticker
	if s.FileID != "original" || s.Type != "regular" || s.SetName != "FunnyCats" || s.Thumbnail == nil || s.Thumbnail.FileID != "preview" || !s.IsAnimated || s.IsVideo || s.FileSize != 123 {
		t.Fatalf("incorrect sticker fields: %#v", s)
	}
}

func TestGetStickerSetAndSendSticker(t *testing.T) {
	client := New("test-token")
	var methods []string
	client.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getStickerSet"):
			methods = append(methods, "getStickerSet")
			var payload struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload.Name != "FunnyCats" {
				t.Fatalf("unexpected set name: %q", payload.Name)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"name":"FunnyCats","title":"Funny Cats","sticker_type":"regular","stickers":[{"file_id":"stk-1","type":"regular","emoji":"😺","width":512,"height":512}]}}`)),
			}, nil
		case strings.HasSuffix(r.URL.Path, "/sendSticker"):
			methods = append(methods, "sendSticker")
			var payload struct {
				ChatID          int64  `json:"chat_id"`
				Sticker         string `json:"sticker"`
				ReplyParameters *struct {
					MessageID                int  `json:"message_id"`
					AllowSendingWithoutReply bool `json:"allow_sending_without_reply"`
				} `json:"reply_parameters"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload.ChatID != 42 || payload.Sticker != "stk-1" {
				t.Fatalf("unexpected sendSticker payload: %#v", payload)
			}
			if len(methods) == 2 && payload.ReplyParameters != nil {
				t.Fatalf("unexpected reply_parameters when replyTo=0: %#v", payload.ReplyParameters)
			}
			if len(methods) == 3 && (payload.ReplyParameters == nil || payload.ReplyParameters.MessageID != 77 || !payload.ReplyParameters.AllowSendingWithoutReply) {
				t.Fatalf("missing reply_parameters when replyTo=77: %#v", payload.ReplyParameters)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":101,"chat":{"id":42,"type":"private"}}}`)),
			}, nil
		default:
			t.Fatalf("unexpected method: %s", r.URL.Path)
			return nil, nil
		}
	})

	set, err := client.GetStickerSet(context.Background(), "FunnyCats")
	if err != nil {
		t.Fatal(err)
	}
	if set.Name != "FunnyCats" || set.Title != "Funny Cats" || set.StickerType != "regular" || len(set.Stickers) != 1 || set.Stickers[0].FileID != "stk-1" {
		t.Fatalf("unexpected sticker set: %#v", set)
	}

	msg, err := client.SendSticker(context.Background(), 42, "stk-1", 0)
	if err != nil || msg.MessageID != 101 {
		t.Fatalf("sendSticker without reply failed: msg=%#v err=%v", msg, err)
	}

	msg, err = client.SendSticker(context.Background(), 42, "stk-1", 77)
	if err != nil || msg.MessageID != 101 {
		t.Fatalf("sendSticker with reply failed: msg=%#v err=%v", msg, err)
	}
}
