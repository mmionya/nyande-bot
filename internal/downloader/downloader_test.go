package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mmionya/nyande-bot/internal/config"
)

func TestDownloadRetriesOnlyTemporaryFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		cancelled bool
		wantCalls int
	}{
		{"forbidden", http.StatusForbidden, false, 1},
		{"not found", http.StatusNotFound, false, 1},
		{"rate limited", http.StatusTooManyRequests, false, 3},
		{"server error", http.StatusServiceUnavailable, false, 3},
		{"cancelled", http.StatusServiceUnavailable, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			d := New(config.Config{RetryAttempts: 3})
			d.client.Transport = mediaRedirectTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			_, err := d.Download(ctx, "https://8.8.8.8/video.mp4")
			if err == nil || calls != tc.wantCalls {
				t.Fatalf("Download() calls = %d, err = %v; want %d calls and an error", calls, err, tc.wantCalls)
			}
		})
	}
}

func TestRetryableYTDLPFailures(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    bool
	}{
		{"yt-dlp failed: exit status 1: ERROR: unable to download video data: HTTP Error 403: Forbidden", true},
		{"ERROR: Unable to download webpage: HTTP Error 403: Forbidden", false},
		{"ERROR: Unable to download API page: HTTP Error 403: Forbidden", false},
		{"ERROR: Sign in to confirm you're not a bot", false},
		{"ERROR: unable to download video data: HTTP Error 404: Not Found", false},
		{"ERROR: Unable to download webpage: HTTP Error 429: Too Many Requests", true},
		{"ERROR: unable to download video data: HTTP Error 503: Service Unavailable", true},
		{"ERROR: Requested format is not available", false},
	} {
		if got := retryable(errors.New(tc.message)); got != tc.want {
			t.Errorf("retryable(%q) = %v; want %v", tc.message, got, tc.want)
		}
	}
}

func TestSupportedPlatformsAndDirectMedia(t *testing.T) {
	valid := []string{
		"https://www.tiktok.com/@cat/video/123",
		"https://www.tt.site/t/ZSgRvMXNu/",
		"https://tt.site/t/ZSgRvMXNu/",
		"https://www.instagram.com/reel/ABC123/",
		"https://x.com/user/status/123",
		"https://www.reddit.com/r/cats/comments/abc/title/",
		"https://www.xiaohongshu.com/explore/6411cf99000000001300b6d9",
		"https://xhslink.com/a/qsoHVeD0Liw1",
		"https://www.pinterest.com/pin/664281013778109217/",
		"https://pin.it/4AbCdEf",
		"https://youtu.be/abcdefghijk",
		"https://cdn.example.com/cat.png",
	}
	for _, value := range valid {
		if !Supported(value) {
			t.Errorf("expected supported URL: %s", value)
		}
		if !AllowedHost(value) {
			t.Errorf("expected allowed URL: %s", value)
		}
	}
	for _, value := range []string{"https://tt.site.example.com/t/ZSgRvMXNu/", "https://nottt.site/t/ZSgRvMXNu/"} {
		if Supported(value) || AllowedHost(value) {
			t.Errorf("lookalike TikTok host must not be supported or allowed: %s", value)
		}
	}
	if Supported("https://example.com/article") {
		t.Fatal("ordinary article URL must not be treated as downloadable media")
	}
	if Supported("https://xiaohongshu.com.example.com/explore/6411cf99000000001300b6d9") {
		t.Fatal("lookalike Xiaohongshu host must not be supported")
	}
	if Supported("https://pinterest.com.example.com/pin/664281013778109217/") {
		t.Fatal("lookalike Pinterest host must not be supported")
	}
}

func TestCaptionTruncatesByRunes(t *testing.T) {
	value := truncateCaption(string(make([]rune, 0)))
	if value != "" {
		t.Fatalf("unexpected empty caption result: %q", value)
	}
	long := ""
	for range 1100 {
		long += "я"
	}
	result := truncateCaption(long)
	if len([]rune(result)) != 1024 {
		t.Fatalf("expected 1024 runes, got %d", len([]rune(result)))
	}
}

func TestYouTubeYTDLPOptionsAlwaysProduceMP4(t *testing.T) {
	value, err := url.Parse("https://www.youtube.com/watch?v=abcdefghijk")
	if err != nil {
		t.Fatal(err)
	}
	options := ytdlpMediaOptions(value)
	if !slices.Contains(options, "--recode-video") {
		t.Fatal("YouTube options must force final conversion to MP4")
	}
	if !containsAdjacent(options, "--recode-video", "mp4") {
		t.Fatalf("expected --recode-video mp4, got %#v", options)
	}
	if !containsAdjacent(options, "--js-runtimes", "deno") {
		t.Fatalf("expected the Deno JavaScript runtime for YouTube, got %#v", options)
	}
	formatIndex := slices.Index(options, "--format")
	if formatIndex < 0 || formatIndex+1 >= len(options) {
		t.Fatalf("missing format selection in %#v", options)
	}
	format := options[formatIndex+1]
	if !strings.Contains(format, "[ext=mp4]") || !strings.Contains(format, "[ext=m4a]") {
		t.Fatalf("YouTube format must prefer MP4 video and M4A audio, got %q", format)
	}
	av1Index := strings.Index(format, "[vcodec^=av01]")
	hevcIndex := strings.Index(format, "[vcodec^=hev1]")
	h264Index := strings.Index(format, "[vcodec^=avc1]")
	if av1Index < 0 || hevcIndex < 0 || h264Index < 0 || !(av1Index < hevcIndex && hevcIndex < h264Index) {
		t.Fatalf("expected codec preference AV1, HEVC, H.264, got %q", format)
	}
}

func TestInstagramYTDLPBoundsNetworkRetriesOnlyForInstagram(t *testing.T) {
	limits := map[string]string{
		"--socket-timeout": "15", "--extractor-retries": "1",
		"--retries": "2", "--fragment-retries": "2",
	}
	for _, rawURL := range []string{
		"https://www.instagram.com/p/ABC123/",
		"https://www.instagram.com/reel/ABC123/",
		"https://instagr.am/p/ABC123/",
		"https://www.youtube.com/watch?v=abcdefghijk",
		"https://www.reddit.com/r/cats/comments/abc/title/",
		"https://www.pinterest.com/pin/123/",
	} {
		t.Run(rawURL, func(t *testing.T) {
			value, err := url.Parse(rawURL)
			if err != nil {
				t.Fatal(err)
			}
			options := ytdlpMediaOptions(value)
			for option, limit := range limits {
				if IsInstagram(value) {
					if !containsAdjacent(options, option, limit) {
						t.Errorf("expected %s %s, got %v", option, limit, options)
					}
				} else if slices.Contains(options, option) {
					t.Errorf("Instagram retry limits must not affect other sources: %v", options)
				}
			}
		})
	}
}

func TestInstagramYTDLPOptionsAndPortraitFormat(t *testing.T) {
	instaURL, _ := url.Parse("https://www.instagram.com/reel/ABC123/")
	instaOpts := ytdlpMediaOptions(instaURL)
	if !containsAdjacent(instaOpts, "--format-sort", instagramFormatSort) {
		t.Fatalf("expected Instagram --format-sort %q, got %v", instagramFormatSort, instaOpts)
	}
	if !containsAdjacent(instaOpts, "--postprocessor-args", "Merger:-movflags +faststart") {
		t.Fatalf("expected Instagram faststart merger args, got %v", instaOpts)
	}
	for _, other := range []string{
		"https://www.youtube.com/watch?v=abcdefghijk",
		"https://www.reddit.com/r/cats/comments/abc/title/",
		"https://www.pinterest.com/pin/123/",
	} {
		value, _ := url.Parse(other)
		opts := ytdlpMediaOptions(value)
		if slices.Contains(opts, "--format-sort") || slices.Contains(opts, "--postprocessor-args") {
			t.Fatalf("Instagram sorting/faststart leaked to %s: %v", other, opts)
		}
	}
	formats := ytdlpMediaFormats(instaURL)
	if len(formats) != 1 || formats[0] != "bv*+ba/b" {
		t.Fatalf("unexpected Instagram format selector: %v", formats)
	}
	redditURL, _ := url.Parse("https://www.reddit.com/r/cats/comments/abc/title/")
	redditFormats := ytdlpMediaFormats(redditURL)
	if len(redditFormats) != 1 || !strings.Contains(redditFormats[0], "[width<=1080][height>?1080]") || !strings.Contains(redditFormats[0], "[height<=1080]") {
		t.Fatalf("unexpected non-YouTube format selector: %v", redditFormats)
	}

	ytdlp, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("yt-dlp is not installed")
	}
	type format = map[string]any
	stream := func(id string, width, height int, vcodec, acodec, ext string) format {
		return format{
			"format_id": id, "url": "https://example.com/" + id + "." + ext, "ext": ext,
			"vcodec": vcodec, "acodec": acodec, "width": width, "height": height,
		}
	}
	audio := stream("aud", 0, 0, "none", "mp4a.40.2", "m4a")
	for _, tc := range []struct {
		name    string
		formats []format
		want    string
	}{
		{
			name: "portrait reel 1080x1920 over 540x960",
			formats: []format{
				audio,
				stream("p540", 540, 960, "avc1.64001f", "none", "mp4"),
				stream("p1080", 1080, 1920, "avc1.64002a", "none", "mp4"),
			},
			want: "p1080+aud",
		},
		{
			name: "portrait post 1080x1350",
			formats: []format{
				audio,
				stream("p720", 720, 900, "avc1.64001f", "none", "mp4"),
				stream("p1080_45", 1080, 1350, "avc1.64002a", "none", "mp4"),
			},
			want: "p1080_45+aud",
		},
		{
			name: "equal resolution prefers avc1 over vp09",
			formats: []format{
				audio,
				stream("vp9_1080", 1080, 1920, "vp09.00.40.08", "none", "mp4"),
				stream("h264_1080", 1080, 1920, "avc1.64002a", "none", "mp4"),
			},
			want: "h264_1080+aud",
		},
		{
			name: "higher resolution vp09 beats lower resolution avc1",
			formats: []format{
				audio,
				stream("h264_720", 720, 1280, "avc1.64001f", "none", "mp4"),
				stream("vp9_1080", 1080, 1920, "vp09.00.40.08", "none", "mp4"),
			},
			want: "vp9_1080+aud",
		},
		{
			name: "progressive portrait stream",
			formats: []format{
				stream("prog540", 540, 960, "avc1", "mp4a", "mp4"),
				stream("prog1080", 1080, 1920, "avc1", "mp4a", "mp4"),
			},
			want: "prog1080",
		},
		{
			name: "landscape 1080p",
			formats: []format{
				audio,
				stream("l720", 1280, 720, "avc1", "none", "mp4"),
				stream("l1080", 1920, 1080, "avc1", "none", "mp4"),
			},
			want: "l1080+aud",
		},
		{
			name: "4k portrait selects highest source",
			formats: []format{
				audio,
				stream("p1080", 1080, 1920, "avc1", "none", "mp4"),
				stream("p2160", 2160, 3840, "avc1", "none", "mp4"),
			},
			want: "p2160+aud",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := map[string]any{
				"id": "reel", "title": "reel", "extractor": "Instagram", "webpage_url": instaURL.String(),
				"formats": tc.formats,
			}
			data, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			infoPath := filepath.Join(t.TempDir(), "reel.info.json")
			if err := os.WriteFile(infoPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			output, err := exec.Command(ytdlp, "--ignore-config", "--simulate", "--no-warnings",
				"--load-info-json", infoPath, "--format", formats[0], "--format-sort", instagramFormatSort,
				"--print", "format_id").CombinedOutput()
			if err != nil || strings.TrimSpace(string(output)) != tc.want {
				t.Fatalf("expected %s, got %s (%v)", tc.want, output, err)
			}
		})
	}
}

func TestYouTubeYTDLPFormatsFallBackToLowerResolutions(t *testing.T) {
	value, err := url.Parse("https://www.youtube.com/watch?v=abcdefghijk")
	if err != nil {
		t.Fatal(err)
	}
	formats := ytdlpMediaFormats(value)
	wantLimits := []string{"1080", "720", "480", "360", "240", "144"}
	if len(formats) != len(wantLimits) {
		t.Fatalf("expected %d YouTube format attempts, got %d", len(wantLimits), len(formats))
	}
	for index, limit := range wantLimits {
		for _, axis := range []string{"width", "height"} {
			if !strings.Contains(formats[index], "["+axis+"<="+limit+"]") {
				t.Fatalf("format attempt %d is missing %s limit %s: %q", index, axis, limit, formats[index])
			}
		}
	}
}

// Exercise yt-dlp's actual selector offline: /best used to bypass the height
// limit, retrying the same oversized video at every lower resolution.
func TestYouTubeFormatDoesNotExceedHeight(t *testing.T) {
	ytdlp, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("yt-dlp is not installed")
	}
	infoPath := filepath.Join(t.TempDir(), "video.info.json")
	info := `{"id":"clip","title":"clip","extractor":"test","webpage_url":"https://example.com/clip","formats":[
		{"format_id":"high","url":"https://example.com/high.mp4","ext":"mp4","height":1080,"vcodec":"avc1","acodec":"mp4a"}]}`
	if err := os.WriteFile(infoPath, []byte(info), 0600); err != nil {
		t.Fatal(err)
	}
	for _, height := range []int{1080, 720} {
		output, err := exec.Command(ytdlp, "--ignore-config", "--simulate", "--no-warnings",
			"--load-info-json", infoPath, "--format", youtubeMediaFormat(height), "--print", "format_id").CombinedOutput()
		if height == 1080 {
			if err != nil || strings.TrimSpace(string(output)) != "high" {
				t.Fatalf("1080p format must remain available: %s, %v", output, err)
			}
		} else if err == nil || !strings.Contains(string(output), "Requested format is not available") {
			t.Fatalf("720p limit must reject 1080p: %s, %v", output, err)
		}
	}
}

func TestYouTubeFormatUsesShortSide(t *testing.T) {
	ytdlp, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("yt-dlp is not installed")
	}
	type format = map[string]any
	video := func(id string, width, height int) format {
		return format{
			"format_id": id, "url": "https://example.com/" + id + ".mp4", "ext": "mp4",
			"vcodec": "avc1", "acodec": "none", "width": width, "height": height,
		}
	}
	audio := format{"format_id": "a", "url": "https://example.com/a.m4a", "ext": "m4a", "vcodec": "none", "acodec": "mp4a"}
	portrait := []format{video("p480", 480, 854), video("p720", 720, 1280), video("p1080", 1080, 1920)}
	landscape := []format{video("l480", 854, 480), video("l720", 1280, 720), video("l1080", 1920, 1080)}

	for _, tc := range []struct {
		name   string
		videos []format
		limit  int
		want   string
	}{
		{"only portrait stream", []format{video("short", 720, 1280)}, 1080, "short+a"},
		{"best portrait", portrait, 1080, "p1080+a"},
		{"smaller portrait", portrait, 720, "p720+a"},
		{"best landscape", landscape, 1080, "l1080+a"},
		{"smaller landscape", landscape, 720, "l720+a"},
		{"all streams over cap", portrait, 360, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := map[string]any{
				"id": "clip", "title": "clip", "extractor": "test", "webpage_url": "https://example.com/clip",
				"formats": append([]format{audio}, tc.videos...),
			}
			data, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			infoPath := filepath.Join(t.TempDir(), "clip.info.json")
			if err := os.WriteFile(infoPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			output, err := exec.Command(ytdlp, "--ignore-config", "--simulate", "--no-warnings",
				"--load-info-json", infoPath, "--format", youtubeMediaFormat(tc.limit), "--print", "format_id").CombinedOutput()
			if tc.want == "" {
				if err == nil || !strings.Contains(string(output), "Requested format is not available") {
					t.Fatalf("expected unavailable format, got %s (%v)", output, err)
				}
			} else if err != nil || strings.TrimSpace(string(output)) != tc.want {
				t.Fatalf("expected %s, got %s (%v)", tc.want, output, err)
			}
		})
	}
}

func TestYouTubeFormatFallbackOnlyHandlesSizeFailures(t *testing.T) {
	if !youtubeFormatFallbackError(errYTDLPMediaTooLarge) {
		t.Fatal("oversized videos must fall back to a lower resolution")
	}
	for _, err := range []error{
		errYTDLPNoMedia,
		errors.New("yt-dlp failed: requested format is not available"),
		errors.New("yt-dlp failed: video unavailable"),
	} {
		if youtubeFormatFallbackError(err) {
			t.Fatalf("unavailable formats must not retry with a stricter selector: %v", err)
		}
	}
}

func TestYTDLPSizeLimitOutput(t *testing.T) {
	if !ytdlpSizeLimitOutput("File is larger than max-filesize. Aborting") {
		t.Fatal("expected yt-dlp max-filesize output to be recognized")
	}
	if ytdlpSizeLimitOutput("HTTP Error 403: Forbidden") {
		t.Fatal("unrelated errors must not be classified as size limits")
	}
}

func TestNonYouTubeYTDLPOptionsDoNotForceReencode(t *testing.T) {
	value, err := url.Parse("https://www.reddit.com/r/cats/comments/example")
	if err != nil {
		t.Fatal(err)
	}
	options := ytdlpMediaOptions(value)
	if slices.Contains(options, "--recode-video") {
		t.Fatalf("non-YouTube downloads must not be needlessly re-encoded: %#v", options)
	}
}

func TestYouTubeCaptionIncludesTitleAndAuthor(t *testing.T) {
	for _, tc := range []struct {
		name string
		info map[string]any
		want string
	}{
		{
			name: "title and channel with handle omits description",
			info: map[string]any{
				"title":       "  1 Minute Timer  ",
				"description": "Long video description",
				"uploader":    "Alarm Timer",
				"uploader_id": "@AlarmTimer",
			},
			want: "1 Minute Timer\n\nAlarm Timer (@AlarmTimer)",
		},
		{
			name: "title and channel without handle",
			info: map[string]any{
				"title":       "  Video title  ",
				"description": "Long video description",
				"uploader":    "Channel name",
				"uploader_id": "UC1234567890",
			},
			want: "Video title\n\nChannel name",
		},
		{
			name: "duplicate name and handle",
			info: map[string]any{
				"title":       "Video title",
				"uploader":    "cool_channel",
				"uploader_id": "@cool_channel",
			},
			want: "Video title\n\n@cool_channel",
		},
		{
			name: "title without author",
			info: map[string]any{
				"title": "Video title",
			},
			want: "Video title",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if caption := ytdlpCaptionFromInfo(tc.info, true); caption != tc.want {
				t.Fatalf("caption = %q, want %q", caption, tc.want)
			}
		})
	}
}

func containsAdjacent(values []string, first, second string) bool {
	for index := 0; index+1 < len(values); index++ {
		if values[index] == first && values[index+1] == second {
			return true
		}
	}
	return false
}

func TestFilenameFromURLAddsMissingMediaExtension(t *testing.T) {
	for _, tc := range []struct{ name, path, mime, want string }{
		{"extensionless CDN video", "/video/tos/oYBZJKBER", "video/mp4", "oYBZJKBER.mp4"},
		{"MP4 with parameters", "/opaque-id", "video/mp4; charset=binary", "opaque-id.mp4"},
		{"empty path", "", "video/mp4", "media.mp4"},
		{"root path", "/", "video/mp4", "media.mp4"},
		{"existing extension", "/clip.mp4", "video/mp4", "clip.mp4"},
		{"preserve existing video format", "/clip.webm", "video/webm", "clip.webm"},
		{"extensionless WebM", "/clip", "video/webm", "clip.webm"},
		{"extensionless image", "/photo", "image/png", "photo.png"},
		{"unknown type", "/download", "application/x-nyande-unknown", "download.bin"},
		{"long name", "/" + strings.Repeat("v", 150), "video/mp4", strings.Repeat("v", 100) + ".mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := filenameFromURL(&url.URL{Path: tc.path}, tc.mime); got != tc.want {
				t.Fatalf("filenameFromURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestYouTubeFastFormatAndDefiniteUnavailable(t *testing.T) {
	format := youtubeFastMediaFormat(50 * 1024 * 1024)
	if !strings.Contains(format, "[filesize<=46137344]") || !strings.Contains(format, "[filesize<=52428800]") {
		t.Fatalf("unexpected size filter in fast YouTube format: %q", format)
	}
	pos1080 := strings.Index(format, "[height<=1080]")
	pos720 := strings.Index(format, "[height<=720]")
	pos144 := strings.Index(format, "[height<=144]")
	if pos1080 < 0 || pos720 <= pos1080 || pos144 <= pos720 {
		t.Fatalf("fast YouTube format must order resolutions 1080 -> 720 -> ... -> 144: %q", format)
	}
	if !youtubeDefiniteUnavailableError(errors.New("yt-dlp failed: ERROR: [youtube] abc: Video unavailable")) {
		t.Fatal("expected Video unavailable to stop fast-path fallback")
	}
	if youtubeDefiniteUnavailableError(errors.New("yt-dlp failed: ERROR: [youtube] abc: HTTP Error 403: Forbidden")) {
		t.Fatal("HTTP 403 must still allow fallback to default YouTube client")
	}
	if youtubeDefiniteUnavailableError(errors.New("yt-dlp failed: ERROR: [youtube] abc: Requested format is not available")) {
		t.Fatal("format unavailability on visionos must still allow fallback to default YouTube client")
	}
}
