package bot

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/downloader"
	"github.com/mmionya/nyande-bot/resources"
)

func TestFormatDownloadProgressBar(t *testing.T) {
	got := formatDownloadProgressBar(downloader.DownloadProgress{
		Phase: "downloading", Percent: 40, Downloaded: 4 * 1024 * 1024, Total: 10 * 1024 * 1024,
	})
	if !strings.HasPrefix(got, "[████░░░░░░] 40% (") || !strings.Contains(got, "/") {
		t.Fatalf("unexpected progress bar: %q", got)
	}
	proc := formatDownloadProgressStatus("Скачиваю… :3", "Обрабатываю… :3", downloader.DownloadProgress{
		Phase: "processing", Percent: 100,
	})
	if proc != "Обрабатываю… :3\n[██████████] 100%" {
		t.Fatalf("unexpected processing status: %q", proc)
	}
}

func TestDownloadProgressUpdaterThrottlesAndStopsCleanly(t *testing.T) {
	prev := downloadProgressInterval
	downloadProgressInterval = 15 * time.Millisecond
	t.Cleanup(func() { downloadProgressInterval = prev })

	var mu sync.Mutex
	var edits []string
	onProgress, pause, stop := startDownloadProgressUpdater(
		context.Background(),
		func(_ context.Context, text string) {
			mu.Lock()
			edits = append(edits, text)
			mu.Unlock()
		},
		"Скачиваю… :3",
		"Обрабатываю… :3",
	)
	onProgress(downloader.DownloadProgress{Phase: "downloading", Percent: 20})
	onProgress(downloader.DownloadProgress{Phase: "downloading", Percent: 50})
	time.Sleep(35 * time.Millisecond)
	onProgress(downloader.DownloadProgress{Phase: "processing", Percent: 100})
	time.Sleep(35 * time.Millisecond)
	pause()
	onProgress(downloader.DownloadProgress{Phase: "downloading", Percent: 10})
	stop()

	mu.Lock()
	defer mu.Unlock()
	if len(edits) < 2 {
		t.Fatalf("expected progress edits, got %v", edits)
	}
	if !strings.Contains(edits[0], "50%") || !strings.Contains(edits[len(edits)-1], "Обрабатываю… :3") {
		t.Fatalf("unexpected edit sequence: %v", edits)
	}
}

func TestHumanDownloadErrorMapsYouTubeTooLong(t *testing.T) {
	got := humanDownloadError("https://youtu.be/longvideo", downloader.ErrYouTubeTooLong)
	want := resources.Get("downloader.error.youtube_too_long")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
