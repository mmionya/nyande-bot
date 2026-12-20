package downloader

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmionya/nyande-bot/internal/config"
)

func TestDownloadTikTokShareLinks(t *testing.T) {
	for _, test := range []struct {
		source, wantURL string
	}{
		{"https://www.tt.site/t/ZSgRvMXNu/", "https://www.tiktok.com/t/ZSgRvMXNu/"},
		{"https://tt.site/t/ZSgRvMXNu/", "https://www.tiktok.com/t/ZSgRvMXNu/"},
		{"www.tt.site/t/ZSgRvMXNu/", "https://www.tiktok.com/t/ZSgRvMXNu/"},
		{"https://WWW.TT.SITE/t/ZSgRvMXNu/?_r=1&_t=share", "https://www.tiktok.com/t/ZSgRvMXNu/?_r=1&_t=share"},
		{"https://www.tiktok.com/@cat/video/123", "https://www.tiktok.com/@cat/video/123"},
		{"https://vm.tiktok.com/ZSgRvMXNu/", "https://vm.tiktok.com/ZSgRvMXNu/"},
		{"https://vt.tiktok.com/ZSgRvMXNu/", "https://vt.tiktok.com/ZSgRvMXNu/"},
	} {
		t.Run(test.source, func(t *testing.T) {
			d := New(config.Config{RetryAttempts: 1, MaxMediaItems: 1, MaxFileSize: 1024})
			apiCalls, mediaCalls := 0, 0
			d.client.Transport = mediaRedirectTransport(func(request *http.Request) (*http.Response, error) {
				var body, contentType string
				switch request.URL.String() {
				case "https://www.tikwm.com/api/":
					apiCalls++
					if request.Method != http.MethodPost {
						t.Fatalf("TikWM method = %s, want POST", request.Method)
					}
					if err := request.ParseForm(); err != nil {
						t.Fatal(err)
					}
					if got := request.PostForm.Get("url"); got != test.wantURL {
						t.Fatalf("TikWM URL = %q, want %q", got, test.wantURL)
					}
					body = `{"code":0,"data":{"title":"Video caption","author":{"nickname":"Cat author","unique_id":"cat"},"hdplay":"https://8.8.8.8/video.mp4"}}`
					contentType = "application/json"
				case "https://8.8.8.8/video.mp4":
					mediaCalls++
					body, contentType = "video", "video/mp4"
				default:
					t.Fatalf("unexpected request: %s", request.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
					Body: io.NopCloser(strings.NewReader(body)), Request: request,
				}, nil
			})
			result, err := d.Download(context.Background(), test.source)
			if err != nil {
				t.Fatal(err)
			}
			if apiCalls != 1 || mediaCalls != 1 {
				t.Fatalf("requests: TikWM = %d, media = %d; want one each", apiCalls, mediaCalls)
			}
			if result.Source != "tiktok" || len(result.Items) != 1 || result.Items[0].Kind != "video" || string(result.Items[0].Data) != "video" {
				t.Fatalf("unexpected download result: %#v", result)
			}
			if result.Caption != "Video caption\n\nCat author (@cat)" {
				t.Fatalf("author must be a separate paragraph: %q", result.Caption)
			}
		})
	}
}

func TestDownloadTikTokFallbacksQualityAndRetriesRateLimit(t *testing.T) {
	t.Run("HDPlay fails and Play succeeds", func(t *testing.T) {
		d := New(config.Config{RetryAttempts: 1, MaxMediaItems: 1, MaxFileSize: 1024, YTDownloadPath: filepath.Join(t.TempDir(), "missing-yt-dlp")})
		var mediaRequests []string
		d.client.Transport = mediaRedirectTransport(func(request *http.Request) (*http.Response, error) {
			switch request.URL.String() {
			case "https://www.tikwm.com/api/":
				body := `{"code":0,"data":{"title":"Fallback video","hdplay":"https://8.8.8.8/hd.mp4","play":"https://8.8.8.8/sd.mp4"}}`
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			case "https://8.8.8.8/hd.mp4":
				mediaRequests = append(mediaRequests, "hd")
				return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
			case "https://8.8.8.8/sd.mp4":
				mediaRequests = append(mediaRequests, "sd")
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(strings.NewReader("sd-bytes")), Request: request}, nil
			default:
				t.Fatalf("unexpected request: %s", request.URL)
				return nil, nil
			}
		})
		result, err := d.Download(context.Background(), "https://vt.tiktok.com/ZSGbHWGBt/")
		if err != nil {
			t.Fatal(err)
		}
		if len(mediaRequests) != 2 || mediaRequests[0] != "hd" || mediaRequests[1] != "sd" {
			t.Fatalf("expected hd -> sd fallback, got %v", mediaRequests)
		}
		if len(result.Items) != 1 || string(result.Items[0].Data) != "sd-bytes" {
			t.Fatalf("unexpected result: %+v", result)
		}
	})

	t.Run("oversized HDPlay prefers Play without compression", func(t *testing.T) {
		d := New(config.Config{
			RetryAttempts:           1,
			MaxMediaItems:           1,
			MaxFileSize:             16,
			VideoCompressionEnabled: true,
			VideoMaxSourceSize:      1024,
			FFprobePath:             filepath.Join(t.TempDir(), "missing-ffprobe"),
			YTDownloadPath:          filepath.Join(t.TempDir(), "missing-yt-dlp"),
		})
		d.client.Transport = mediaRedirectTransport(func(request *http.Request) (*http.Response, error) {
			switch request.URL.String() {
			case "https://www.tikwm.com/api/":
				body := `{"code":0,"data":{"title":"Large HD","hdplay":"https://8.8.8.8/hd.mp4","play":"https://8.8.8.8/sd.mp4"}}`
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			case "https://8.8.8.8/hd.mp4":
				oversized := strings.Repeat("x", 64)
				return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(oversized)), Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(strings.NewReader(oversized)), Request: request}, nil
			case "https://8.8.8.8/sd.mp4":
				return &http.Response{StatusCode: http.StatusOK, ContentLength: 8, Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(strings.NewReader("sd-video")), Request: request}, nil
			default:
				t.Fatalf("unexpected request: %s", request.URL)
				return nil, nil
			}
		})
		result, err := d.Download(context.Background(), "https://vt.tiktok.com/ZSGbHWGBt/")
		if err != nil {
			t.Fatalf("expected SD Play without touching compression/ffprobe, got %v", err)
		}
		if len(result.Items) != 1 || string(result.Items[0].Data) != "sd-video" {
			t.Fatalf("unexpected result: %+v", result)
		}
	})

	t.Run("Free Api Limit is retried and preserves error when yt-dlp unavailable", func(t *testing.T) {
		d := New(config.Config{RetryAttempts: 1, MaxMediaItems: 1, MaxFileSize: 1024, YTDownloadPath: filepath.Join(t.TempDir(), "missing-yt-dlp")})
		apiCalls := 0
		d.client.Transport = mediaRedirectTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() == "https://www.tikwm.com/api/" {
				apiCalls++
				if apiCalls == 1 {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":-1,"msg":"Free Api Limit: 1 request/second."}`)), Request: request}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"title":"Recovered","play":"https://8.8.8.8/ok.mp4"}}`)), Request: request}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(strings.NewReader("ok")), Request: request}, nil
		})
		result, err := d.Download(context.Background(), "https://vt.tiktok.com/ZSGbHWGBt/")
		if err != nil || apiCalls != 2 || len(result.Items) != 1 || string(result.Items[0].Data) != "ok" {
			t.Fatalf("rate limit retry failed: apiCalls=%d result=%+v err=%v", apiCalls, result, err)
		}

		// When TikWM always returns rate limit and yt-dlp is missing, preserve TikWM's rate limit error.
		dFail := New(config.Config{RetryAttempts: 1, MaxMediaItems: 1, MaxFileSize: 1024, YTDownloadPath: filepath.Join(t.TempDir(), "missing-yt-dlp")})
		dFail.client.Transport = mediaRedirectTransport(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":-1,"msg":"Free Api Limit: 1 request/second."}`)), Request: request}, nil
		})
		_, err = dFail.Download(context.Background(), "https://vt.tiktok.com/ZSGbHWGBt/")
		if err == nil || !strings.Contains(err.Error(), "Free Api Limit") || !retryable(err) {
			t.Fatalf("expected retryable TikWM rate limit error, got %v", err)
		}
	})
}
