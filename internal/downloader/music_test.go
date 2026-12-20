package downloader

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/music"
)

func TestMusicMetadataLimitCannotBeBypassedByCopy(t *testing.T) {
	var output musicMetadataOutput
	// Hide WriterTo to exercise io.Copy's ReaderFrom optimization, too.
	input := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", (4<<20)+1))}
	if _, err := io.Copy(&output, input); err == nil || output.buffer.Len() > 4<<20 {
		t.Fatal("metadata output exceeded its cap")
	}
}

func TestMusicSearchExtractsSupportedTracks(t *testing.T) {
	path := fakeYTDLPProcess(t, `printf '%s\n' "$@" > "$0.args"
printf '%s' '{"entries":[{"id":"abc","url":"abc","title":"Song","artist":"Artist","duration":123.5},{"url":"https://localhost/private","title":"Reject me"}]}'
`)
	d := New(config.Config{YTDownloadPath: path})
	tracks, err := d.SearchMusic(context.Background(), "yt: song & artist", 20)
	if err != nil || len(tracks) != 1 || tracks[0].URL != "https://www.youtube.com/watch?v=abc" || tracks[0].Duration != 123500*time.Millisecond {
		t.Fatalf("tracks=%+v err=%v", tracks, err)
	}
	args, _ := os.ReadFile(path + ".args")
	for _, arg := range []string{"--ignore-config\n", "--flat-playlist\n", "--playlist-end\n20\n", "--\nytsearch20:song & artist\n"} {
		if !strings.Contains(string(args), arg) {
			t.Fatalf("missing %q in args", arg)
		}
	}
}

func TestMusicSearchBoundedAndCancelled(t *testing.T) {
	for _, mode := range []string{"too much metadata", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			script := "head -c 4194305 /dev/zero"
			if mode == "cancelled" {
				script = "exec sleep 30"
			}
			d := New(config.Config{YTDownloadPath: fakeYTDLPProcess(t, script)})
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			started := time.Now()
			if _, err := d.SearchMusic(ctx, "song", 20); err == nil {
				t.Fatal("unbounded search succeeded")
			}
			if time.Since(started) > 3*time.Second {
				t.Fatal("search ignored cancellation")
			}
			// A failure must release the shared gate for the next request.
			check, done := context.WithTimeout(context.Background(), time.Second)
			defer done()
			release, err := music.Acquire(check)
			if err != nil {
				t.Fatal(err)
			}
			release()
		})
	}
}

func TestMusicDownloadAudioBoundsAndCleanup(t *testing.T) {
	for _, mode := range []string{"ok", "oversized", "missing", "failure", "live", "long", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			script := `printf '%s\n' "$@" > "$0.args"
output=''
while [ "$#" -gt 0 ]; do
 if [ "$1" = --output ]; then output="$2"; break; fi
 shift
done
printf '%s' "${output%/*}" > "$0.directory"
`
			switch mode {
			case "missing":
			case "failure":
				script += "printf 'private signed url secret-token' >&2\nexit 1\n"
			case "oversized":
				script += "printf '123456789012345678901234567890' > \"${output%.*}.mp3\"\n"
			default:
				script += "printf 'MP3 data' > \"${output%.*}.mp3\"\n"
			}
			path := fakeYTDLPProcess(t, script)
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			d := New(config.Config{YTDownloadPath: path, FFmpegPath: ffmpeg, MaxFileSize: 16})
			track := music.Track{URL: "https://soundcloud.com/artist/song", Duration: time.Minute}
			if mode == "live" {
				track.Live = true
			}
			if mode == "long" {
				track.Duration = 31 * time.Minute
			}
			if mode == "unsupported" {
				track.URL = "https://127.0.0.1/secret"
			}
			media, err := d.DownloadMusic(context.Background(), track)
			if mode == "ok" {
				if err != nil || media.Kind != "audio" || media.MIME != "audio/mpeg" || string(media.Data) != "MP3 data" {
					t.Fatalf("media=%+v err=%v", media, err)
				}
				args, _ := os.ReadFile(path + ".args")
				for _, arg := range []string{"--extract-audio\n", "--audio-format\nmp3\n", "--audio-quality\n128K\n", "--ffmpeg-location\n" + ffmpeg + "\n", "--max-filesize\n16\n", "--\nhttps://soundcloud.com/artist/song\n"} {
					if !strings.Contains(string(args), arg) {
						t.Fatalf("missing option %q", arg)
					}
				}
			} else if err == nil {
				t.Fatal("invalid download accepted")
			}
			if mode == "oversized" && !errors.Is(err, ErrMusicTooLarge) {
				t.Fatalf("size limit not reported: %v", err)
			}
			if (mode == "long" || mode == "live") && !errors.Is(err, ErrMusicTooLong) {
				t.Fatalf("duration not rejected: %v", err)
			}
			if mode == "failure" && strings.Contains(err.Error(), "secret-token") {
				t.Fatal("private diagnostics leaked")
			}
			if directory, readErr := os.ReadFile(path + ".directory"); readErr == nil {
				if _, statErr := os.Stat(filepath.Clean(string(directory))); !os.IsNotExist(statErr) {
					t.Fatal("temporary audio was not removed")
				}
			} else if mode != "live" && mode != "long" && mode != "unsupported" {
				t.Fatal(readErr)
			}
		})
	}
}

func TestMusicDownloadYouTubeFastPathAndFallback(t *testing.T) {
	prevPot := potHTTPServerReachable
	potHTTPServerReachable = func() bool { return false }
	t.Cleanup(func() { potHTTPServerReachable = prevPot })
	for _, mode := range []string{"fast-ok", "fallback-ok", "cookies-skip-fast"} {
		t.Run(mode, func(t *testing.T) {
			script := `printf 'CALL\n' >> "$0.calls"
printf '%s\n' "$@" >> "$0.calls"
output=''
has_fast=0
while [ "$#" -gt 0 ]; do
 if [ "$1" = --output ]; then output="$2"; fi
 if [ "$1" = --extractor-args ]; then has_fast=1; fi
 shift
done
`
			if mode == "fallback-ok" {
				script += `if [ "$has_fast" = 1 ]; then
 printf 'ERROR: HTTP Error 403: Forbidden\n' >&2
 exit 1
fi
`
			}
			script += `printf 'MP3 data' > "${output%.*}.mp3"
`
			path := fakeYTDLPProcess(t, script)
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{YTDownloadPath: path, FFmpegPath: ffmpeg, MaxFileSize: 1024}
			if mode == "cookies-skip-fast" {
				cfg.YTDownloadCookies = "/tmp/cookies.txt"
			}
			d := New(cfg)
			media, err := d.DownloadMusic(context.Background(), music.Track{
				URL:      "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
				Duration: time.Minute,
			})
			if err != nil || media.Kind != "audio" || string(media.Data) != "MP3 data" {
				t.Fatalf("media=%+v err=%v", media, err)
			}
			callsRaw, err := os.ReadFile(path + ".calls")
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(string(callsRaw), "CALL\n")[1:]
			switch mode {
			case "fast-ok":
				if len(calls) != 1 || !strings.Contains(calls[0], youtubeFastExtractorArgs) || !strings.Contains(calls[0], "bestaudio[ext=webm]/bestaudio/best") {
					t.Fatalf("expected single fast YouTube call, got %d: %q", len(calls), string(callsRaw))
				}
			case "fallback-ok":
				if len(calls) != 2 || !strings.Contains(calls[0], youtubeFastExtractorArgs) || strings.Contains(calls[1], youtubeFastExtractorArgs) || !strings.Contains(calls[1], "bestaudio/best") {
					t.Fatalf("expected fast call followed by default fallback, got %d: %q", len(calls), string(callsRaw))
				}
			case "cookies-skip-fast":
				if len(calls) != 1 || strings.Contains(calls[0], youtubeFastExtractorArgs) {
					t.Fatalf("expected cookies mode to skip fast YouTube client, got %d: %q", len(calls), string(callsRaw))
				}
			}
		})
	}
}

func TestResolveMusicMetadataAndFilename(t *testing.T) {
	t.Run("art track metadata", func(t *testing.T) {
		meta := music.Metadata{
			Title:    "あの世行きのバスに乗ってさらば。",
			Track:    "あの世行きのバスに乗ってさらば。",
			Artist:   "TUYU",
			Uploader: "ツユ - Topic",
			Album:    "やっぱり雨は降るんだね",
			Duration: 194.7,
		}
		title, performer, album, duration := resolveMusicMetadata(meta, music.Track{})
		if title != "あの世行きのバスに乗ってさらば。" || performer != "TUYU" || album != "やっぱり雨は降るんだね" || duration != 195 {
			t.Fatalf("got title=%q performer=%q album=%q duration=%d", title, performer, album, duration)
		}
		if got := MusicFilename(performer, title); got != "TUYU - あの世行きのバスに乗ってさらば。.mp3" {
			t.Fatalf("filename=%q", got)
		}
	})

	t.Run("strips duplicate artist prefix and topic suffix", func(t *testing.T) {
		meta := music.Metadata{
			Title:    "Rick Astley - Never Gonna Give You Up (Official Video)",
			Uploader: "Rick Astley - Topic",
			Duration: 213,
		}
		title, performer, _, _ := resolveMusicMetadata(meta, music.Track{})
		if title != "Never Gonna Give You Up (Official Video)" || performer != "Rick Astley" {
			t.Fatalf("got title=%q performer=%q", title, performer)
		}
	})

	t.Run("preserves non-matching hyphenated title", func(t *testing.T) {
		meta := music.Metadata{
			Title:    "SOLOMON - DEADLOCK EDIT",
			Uploader: "Restrained",
		}
		title, performer, _, _ := resolveMusicMetadata(meta, music.Track{})
		if title != "SOLOMON - DEADLOCK EDIT" || performer != "Restrained" {
			t.Fatalf("got title=%q performer=%q", title, performer)
		}
	})

	t.Run("sanitizes unsafe filename characters", func(t *testing.T) {
		if got := MusicFilename(`AC/DC`, `Song: "Test"?*<>|`); got != "AC DC - Song Test.mp3" {
			t.Fatalf("filename=%q", got)
		}
		if got := MusicFilename("", ""); got != "track.mp3" {
			t.Fatalf("empty filename=%q", got)
		}
	})
}

func TestDownloadYouTubeMusicRoutesToAudioWithMetadata(t *testing.T) {
	script := `output=''
while [ "$#" -gt 0 ]; do
 if [ "$1" = --output ]; then output="$2"; break; fi
 shift
done
printf 'MP3 data' > "${output%.*}.mp3"
printf '%s' '{"title":"あの世行きのバスに乗ってさらば。","track":"あの世行きのバスに乗ってさらば。","artist":"TUYU","album":"やっぱり雨は降るんだね","duration":195,"thumbnail":"https://8.8.8.8/cover.png"}' > "${output%.*}.info.json"
`
	path := fakeYTDLPProcess(t, script)
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	d := New(config.Config{YTDownloadPath: path, FFmpegPath: ffmpeg, MaxFileSize: 1024 * 1024, MaxMediaItems: 10, RetryAttempts: 1})
	cover := coverPNG(t, 64, 64)
	d.client.Transport = mediaRedirectTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": {"image/png"}},
			ContentLength: int64(len(cover)),
			Body:          io.NopCloser(strings.NewReader(string(cover))),
			Request:       r,
		}, nil
	})
	result, err := d.Download(context.Background(), "https://music.youtube.com/watch?v=9V4EOblFuRk&si=test")
	if err != nil {
		t.Fatal(err)
	}
	if result.Source != "youtube_music" || len(result.Items) != 1 {
		t.Fatalf("unexpected result: source=%q items=%d", result.Source, len(result.Items))
	}
	item := result.Items[0]
	if item.Kind != "audio" || item.MIME != "audio/mpeg" || item.Title != "あの世行きのバスに乗ってさらば。" ||
		item.Performer != "TUYU" || item.Album != "やっぱり雨は降るんだね" || item.Duration != 195 ||
		item.Name != "TUYU - あの世行きのバスに乗ってさらば。.mp3" || len(item.Thumbnail) == 0 {
		t.Fatalf("unexpected audio metadata: %+v", item)
	}
}

func TestMusicDownloadMatchFilterReturnsTooLong(t *testing.T) {
	path := fakeYTDLPProcess(t, `printf '[download] 9V4EOblFuRk does not pass filter (!is_live & duration <=? 1800), skipping ..\n'
exit 0
`)
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	d := New(config.Config{YTDownloadPath: path, FFmpegPath: ffmpeg, MaxFileSize: 1024 * 1024})
	_, err := d.DownloadMusic(context.Background(), music.Track{URL: "https://music.youtube.com/watch?v=9V4EOblFuRk"})
	if !errors.Is(err, ErrMusicTooLong) {
		t.Fatalf("expected ErrMusicTooLong, got %v", err)
	}
}
