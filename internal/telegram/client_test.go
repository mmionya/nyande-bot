package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type brokenResponse struct{}

func (brokenResponse) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestGetUpdatesIncludesEditedMessages(t *testing.T) {
	client := New("test-token")
	client.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		var request struct {
			AllowedUpdates []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(request.AllowedUpdates, "edited_message") {
			t.Fatal("message edits are not subscribed, so moderation and archive updates never receive them")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":[{"update_id":8,"edited_message":{"message_id":3,"text":"edited","chat":{"id":-1}}}]}`))}, nil
	})
	updates, err := client.GetUpdates(context.Background(), 8)
	if err != nil || len(updates) != 1 || updates[0].EditedMessage == nil || updates[0].EditedMessage.Text != "edited" {
		t.Fatalf("edited message not received: updates=%+v err=%v", updates, err)
	}
}

func TestRetriesDoNotDuplicateUnconfirmedSends(t *testing.T) {
	for _, method := range []string{"sendAudio", "sendDocument", "sendMediaGroup", "sendMessage", "getMe"} {
		for _, failure := range []string{"transport", "read", "invalid JSON", "server error", "rate limited"} {
			t.Run(method+"/"+failure, func(t *testing.T) {
				calls := 0
				client := New("test-token")
				client.http.Transport = testTransport(func(*http.Request) (*http.Response, error) {
					calls++
					status, body := http.StatusOK, `{"ok":true,"result":true}`
					if calls == 1 {
						switch failure {
						case "transport":
							return nil, io.ErrUnexpectedEOF
						case "read":
							return &http.Response{StatusCode: status, Body: io.NopCloser(brokenResponse{})}, nil
						case "invalid JSON":
							status, body = http.StatusBadGateway, "gateway error"
						case "server error":
							status, body = http.StatusInternalServerError, `{"ok":false,"error_code":500,"description":"Internal error"}`
						case "rate limited":
							status, body = http.StatusTooManyRequests, `{"ok":false,"error_code":429,"description":"Too many requests"}`
						}
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				err := client.do(context.Background(), method, "application/json", []byte(`{}`), nil)
				if method == "getMe" || failure == "rate limited" {
					if err != nil || calls != 2 {
						t.Fatalf("safe retry failed: calls=%d err=%v", calls, err)
					}
				} else if err == nil || calls != 1 {
					t.Fatalf("unconfirmed send retried: calls=%d err=%v", calls, err)
				}
			})
		}
	}
}

func TestSendUploadAndMediaGroupIncludeVideoDimensions(t *testing.T) {
	t.Run("multipart video animation and document", func(t *testing.T) {
		for _, tc := range []struct {
			kind          string
			wantStreaming string
			wantDims      bool
		}{
			{"video", "true", true},
			{"animation", "", true},
			{"document", "", false},
		} {
			t.Run(tc.kind, func(t *testing.T) {
				client := New("test-token")
				client.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Fatal(err)
					}
					defer r.MultipartForm.RemoveAll()
					if got := r.FormValue("supports_streaming"); got != tc.wantStreaming {
						t.Fatalf("supports_streaming=%q, want %q", got, tc.wantStreaming)
					}
					if tc.wantDims {
						if r.FormValue("width") != "1080" || r.FormValue("height") != "1920" || r.FormValue("duration") != "15" {
							t.Fatalf("missing dimensions: width=%q height=%q duration=%q", r.FormValue("width"), r.FormValue("height"), r.FormValue("duration"))
						}
					} else if r.FormValue("width") != "" || r.FormValue("height") != "" || r.FormValue("duration") != "" {
						t.Fatalf("document must not send video dimensions: width=%q height=%q duration=%q", r.FormValue("width"), r.FormValue("height"), r.FormValue("duration"))
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
				})
				_, err := client.SendUpload(context.Background(), 1, Upload{
					Kind: tc.kind, Name: "clip.mp4", MIME: "video/mp4", Data: []byte("mp4"),
					Width: 1080, Height: 1920, Duration: 15,
				}, 0)
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	})

	t.Run("url video", func(t *testing.T) {
		client := New("test-token")
		client.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["supports_streaming"] != true || payload["width"] != float64(1080) || payload["height"] != float64(1920) || payload["duration"] != float64(15) {
				t.Fatalf("unexpected URL video payload: %#v", payload)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
		})
		_, err := client.SendUpload(context.Background(), 1, Upload{
			Kind: "video", URL: "https://example.com/clip.mp4", Width: 1080, Height: 1920, Duration: 15,
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("media group video and photo", func(t *testing.T) {
		client := New("test-token")
		client.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Fatal(err)
			}
			defer r.MultipartForm.RemoveAll()
			var media []map[string]any
			if err := json.Unmarshal([]byte(r.FormValue("media")), &media); err != nil || len(media) != 2 {
				t.Fatalf("unexpected media group JSON: %v %v", r.FormValue("media"), err)
			}
			vid, photo := media[0], media[1]
			if vid["type"] != "video" || vid["supports_streaming"] != true || vid["width"] != float64(1080) || vid["height"] != float64(1920) || vid["duration"] != float64(15) {
				t.Fatalf("unexpected media group video entry: %#v", vid)
			}
			if photo["type"] != "photo" || photo["supports_streaming"] != nil || photo["width"] != nil || photo["height"] != nil || photo["duration"] != nil {
				t.Fatalf("photo entry must not carry video metadata: %#v", photo)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":[{"message_id":1},{"message_id":2}]}`))}, nil
		})
		_, err := client.SendMediaGroup(context.Background(), 1, []Upload{
			{Kind: "video", Name: "clip.mp4", MIME: "video/mp4", Data: []byte("mp4"), Width: 1080, Height: 1920, Duration: 15},
			{Kind: "photo", Name: "img.jpg", MIME: "image/jpeg", Data: []byte("jpg"), Width: 1080, Height: 1080},
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	})
}
