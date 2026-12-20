package downloader

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
)

func TestYouTubeStopsUselessQualityRetries(t *testing.T) {
	for _, test := range []struct {
		name, first, later  string
		wantCalls           int
		wantError, tooLarge bool
	}{
		{"fast path succeeds", "success", "success", 1, false, false},
		{"definite unavailable stops on fast path", "video_unavailable", "video_unavailable", 1, true, false},
		{"format unavailable falls back once", "unavailable", "unavailable", 2, true, false},
		{"empty", "empty", "empty", 2, true, false},
		{"network", "network", "network", 2, true, false},
		{"lower quality succeeds", "size", "success", 2, false, false},
		{"no smaller format", "size", "unavailable", 3, true, true},
		{"smaller format empty", "size", "empty", 3, true, true},
		{"all qualities too large", "size", "size", 7, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			replies := []string{test.first, test.later}
			if test.name == "no smaller format" || test.name == "smaller format empty" {
				// Call 1 (fast path) fails with unavailable/size, call 2 (1080p) hits size, call 3 (720p) hits later.
				replies = []string{"unavailable", test.first, test.later}
			}
			script := scriptedYTDLP(t, replies...)
			d := New(config.Config{YTDownloadPath: script, MaxFileSize: 1024, MaxMediaItems: 1})
			value, _ := url.Parse("https://www.youtube.com/watch?v=abcdefghijk")
			result, err := d.downloadYTDLP(context.Background(), value)
			calls, readErr := os.ReadFile(script + ".calls")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if count := strings.Count(string(calls), "\n"); count != test.wantCalls {
				t.Fatalf("extractor calls=%d, want %d; err=%v", count, test.wantCalls, err)
			}
			if (err != nil) != test.wantError || errors.Is(err, errYTDLPMediaTooLarge) != test.tooLarge {
				t.Fatalf("err=%v; wantError=%t tooLarge=%t", err, test.wantError, test.tooLarge)
			}
			if !test.wantError && (len(result.Items) != 1 || result.Source != "youtube") {
				t.Fatalf("unexpected successful download: %+v", result)
			}
		})
	}
}

// The fake records the format and extractor args on each call. Its last reply
// repeats, so an unexpected retry can't turn a terminal failure into success.
func scriptedYTDLP(t *testing.T, replies ...string) string {
	t.Helper()
	requirePOSIXFixture(t)
	script := filepath.Join(t.TempDir(), "yt-dlp")
	contents := `#!/bin/sh
set -eu
output=''
format=''
extractor_args=''
while [ "$#" -gt 0 ]; do
    case "$1" in
        --output) output="$2"; shift ;;
        --format) format="$2"; shift ;;
        --extractor-args) extractor_args="$2"; shift ;;
    esac
    shift
done
printf '%s\t%s\n' "$format" "$extractor_args" >> "$0.calls"
call=$(wc -l < "$0.calls")
set -- ` + strings.Join(replies, " ") + `
while [ "$call" -gt 1 ] && [ "$#" -gt 1 ]; do
    call=$((call - 1))
    shift
done
provider_error="Command '['deno', 'run', '/root/bgutil-ytdlp-pot-provider/server/src/generate_once.ts', '--version']' timed out after 15.0 seconds"
case "$1" in
    provider) echo "ERROR: $provider_error"; exit 1 ;;
    warning) echo "WARNING: $provider_error"; echo 'ERROR: HTTP Error 403: Forbidden'; exit 1 ;;
    video_unavailable) echo 'ERROR: [youtube] abc: Video unavailable'; exit 1 ;;
    unavailable) echo 'ERROR: Requested format is not available'; exit 1 ;;
    network) echo 'ERROR: HTTP Error 503: Service Unavailable'; exit 1 ;;
    size) echo 'File is larger than max-filesize. Aborting'; exit 0 ;;
    empty) exit 0 ;;
    success) printf mp4 > "${output%/*}/clip.mp4" ;;
    *) exit 2 ;;
esac
`
	if err := os.WriteFile(script, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestYouTubeShortsRecoverFromProviderTimeout(t *testing.T) {
	prevPot := potHTTPServerReachable
	potHTTPServerReachable = func() bool { return false }
	t.Cleanup(func() { potHTTPServerReachable = prevPot })
	for _, tc := range []struct {
		name    string
		replies []string
		limits  []int
		wantErr string
	}{
		{"same quality succeeds", []string{"unavailable", "provider", "success"}, []int{0, 1080, 1080}, ""},
		{"smaller format after recovery", []string{"unavailable", "provider", "size", "success"}, []int{0, 1080, 1080, 720}, ""},
		{"warning with unrelated fatal error", []string{"unavailable", "warning"}, []int{0, 1080}, "HTTP Error 403"},
		{"fallback failure", []string{"unavailable", "provider", "unavailable"}, []int{0, 1080, 1080}, "Requested format is not available"},
		{"repeated provider failure", []string{"unavailable", "provider", "provider"}, []int{0, 1080, 1080}, "timed out after 15.0 seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := scriptedYTDLP(t, tc.replies...)
			d := New(config.Config{YTDownloadPath: script, MaxFileSize: 1024, MaxMediaItems: 1, RetryAttempts: 3})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := d.Download(ctx, "https://www.youtube.com/shorts/abcdefghijk?si=test")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want failure containing %q", err, tc.wantErr)
				}
			} else if err != nil || result.Source != "youtube" || len(result.Items) != 1 || string(result.Items[0].Data) != "mp4" {
				t.Fatalf("expected a downloaded YouTube video, got %+v, %v", result, err)
			}
			data, err := os.ReadFile(script + ".calls")
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if len(calls) != len(tc.limits) {
				t.Fatalf("got %d extractor calls, want %d", len(calls), len(tc.limits))
			}
			for i, limit := range tc.limits {
				format, args, ok := strings.Cut(calls[i], "\t")
				wantFormat := youtubeMediaFormat(limit)
				wantArgs := ""
				if limit == 0 {
					wantFormat = youtubeFastMediaFormat(1024)
					wantArgs = youtubeFastExtractorArgs
				} else if i > 1 {
					wantArgs = "youtube:fetch_pot=never"
				}
				if !ok || format != wantFormat || args != wantArgs {
					t.Errorf("call %d: got format %q, extractor args %q; want %q, %q", i+1, format, args, wantFormat, wantArgs)
				}
			}
		})
	}
}

func TestYouTubeFastArgsUseLocalPotProviderWhenAvailable(t *testing.T) {
	prevPot := potHTTPServerReachable
	t.Cleanup(func() { potHTTPServerReachable = prevPot })

	potHTTPServerReachable = func() bool { return false }
	if got := youtubeFastArgs(); got != youtubeFastExtractorArgs {
		t.Fatalf("without pot server: got %q, want %q", got, youtubeFastExtractorArgs)
	}
	potHTTPServerReachable = func() bool { return true }
	if got := youtubeFastArgs(); got != youtubeFastPotHTTPExtractorArgs {
		t.Fatalf("with pot server: got %q, want %q", got, youtubeFastPotHTTPExtractorArgs)
	}
}

func TestYouTubeDurationLimitRejectsLongVideoWithoutFallback(t *testing.T) {
	requirePOSIXFixture(t)
	script := filepath.Join(t.TempDir(), "yt-dlp")
	contents := `#!/bin/sh
set -eu
printf 'CALL\n' >> "$0.calls"
printf '%s\n' "$@" >> "$0.args"
echo '[download] abcdefghijk does not pass filter (!is_live & duration <=? 2400), skipping ..'
exit 0
`
	if err := os.WriteFile(script, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	d := New(config.Config{YTDownloadPath: script, MaxFileSize: 50 * 1024 * 1024, MaxMediaItems: 1, RetryAttempts: 3})
	_, err := d.Download(context.Background(), "https://www.youtube.com/watch?v=abcdefghijk")
	if !errors.Is(err, ErrYouTubeTooLong) || !terminalDownloadError(err) {
		t.Fatalf("expected terminal ErrYouTubeTooLong, got %v", err)
	}
	calls, readErr := os.ReadFile(script + ".calls")
	if readErr != nil || strings.Count(string(calls), "CALL\n") != 1 {
		t.Fatalf("expected exactly 1 call without fallback/retry, got %q (err=%v)", string(calls), readErr)
	}
	args, readErr := os.ReadFile(script + ".args")
	if readErr != nil || !strings.Contains(string(args), "!is_live & duration <=? 2400") {
		t.Fatalf("missing 40-minute YouTube match filter in args: %q", string(args))
	}
}

func TestYouTubeProgressCallbackReceivesPercentFromYTDLP(t *testing.T) {
	requirePOSIXFixture(t)
	script := filepath.Join(t.TempDir(), "yt-dlp")
	contents := `#!/bin/sh
set -eu
output=''
has_progress=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        --output) output="$2"; shift ;;
        --progress) has_progress=1 ;;
    esac
    shift
done
if [ "$has_progress" != "1" ]; then
    echo "missing --progress flag" >&2
    exit 1
fi
echo '[download]  50.0% of   10.00MiB at  2.00MiB/s ETA 00:02'
echo '[download] 100% of   10.00MiB in 00:04'
echo '[Merger] Merging formats into "clip.mp4"'
printf mp4 > "${output%/*}/clip.mp4"
`
	if err := os.WriteFile(script, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	var events []DownloadProgress
	ctx := WithDownloadProgress(context.Background(), func(p DownloadProgress) {
		events = append(events, p)
	})
	d := New(config.Config{YTDownloadPath: script, MaxFileSize: 50 * 1024 * 1024, MaxMediaItems: 1, RetryAttempts: 1})
	res, err := d.Download(ctx, "https://www.youtube.com/watch?v=abcdefghijk")
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(events) < 3 || events[0].Percent != 50 || events[len(events)-1].Phase != "processing" {
		t.Fatalf("unexpected progress events: %+v", events)
	}
}
