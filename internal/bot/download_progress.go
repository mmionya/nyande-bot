package bot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mmionya/nyande-bot/internal/downloader"
)

var downloadProgressInterval = 1500 * time.Millisecond

func formatDownloadProgressBar(p downloader.DownloadProgress) string {
	pct := p.Percent
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	const width = 10
	filled := (pct * width) / 100
	bar := "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
	if p.Phase != "processing" && p.Total > 0 {
		return fmt.Sprintf("%s %d%% (%s / %s)", bar, pct, formatFileSize(p.Downloaded), formatFileSize(p.Total))
	}
	return fmt.Sprintf("%s %d%%", bar, pct)
}

func formatDownloadProgressStatus(downloadingLabel, processingLabel string, p downloader.DownloadProgress) string {
	return formatDownloadProgressStatusWithFooter(downloadingLabel, processingLabel, p, "")
}

func formatDownloadProgressStatusWithFooter(downloadingLabel, processingLabel string, p downloader.DownloadProgress, footer string) string {
	label := downloadingLabel
	if p.Phase == "processing" && processingLabel != "" {
		label = processingLabel
	}
	return appendDownloadFact(label+"\n"+formatDownloadProgressBar(p), footer)
}

// startDownloadProgressUpdater throttles Telegram status message edits on a
// dedicated goroutine so download I/O never blocks and no edit can race after stop().
func startDownloadProgressUpdater(
	ctx context.Context,
	edit func(context.Context, string),
	downloadingLabel, processingLabel string,
) (onProgress func(downloader.DownloadProgress), pause func(), stop func()) {
	return startDownloadProgressUpdaterWithFooter(ctx, edit, downloadingLabel, processingLabel, "")
}

func startDownloadProgressUpdaterWithFooter(
	ctx context.Context,
	edit func(context.Context, string),
	downloadingLabel, processingLabel, footer string,
) (onProgress func(downloader.DownloadProgress), pause func(), stop func()) {
	var mu sync.Mutex
	var editMu sync.Mutex
	var latest downloader.DownloadProgress
	var hasLatest bool
	var paused bool
	var lastText string
	lastEdit := time.Now()
	notify := make(chan struct{}, 1)
	done := make(chan struct{})
	exited := make(chan struct{})

	go func() {
		defer close(exited)
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-notify:
				mu.Lock()
				if paused || !hasLatest {
					mu.Unlock()
					continue
				}
				current := latest
				elapsed := time.Since(lastEdit)
				mu.Unlock()

				if wait := downloadProgressInterval - elapsed; wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-done:
						timer.Stop()
						return
					case <-ctx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
					mu.Lock()
					if paused || !hasLatest {
						mu.Unlock()
						continue
					}
					current = latest
					mu.Unlock()
				}

				text := formatDownloadProgressStatusWithFooter(downloadingLabel, processingLabel, current, footer)
				editMu.Lock()
				mu.Lock()
				if paused || text == lastText {
					mu.Unlock()
					editMu.Unlock()
					continue
				}
				lastText = text
				lastEdit = time.Now()
				mu.Unlock()

				editCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				edit(editCtx, text)
				cancel()
				editMu.Unlock()
			}
		}
	}()

	onProgress = func(p downloader.DownloadProgress) {
		mu.Lock()
		if paused {
			mu.Unlock()
			return
		}
		latest = p
		hasLatest = true
		mu.Unlock()
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	pause = func() {
		editMu.Lock()
		mu.Lock()
		paused = true
		mu.Unlock()
		editMu.Unlock()
	}

	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			mu.Lock()
			paused = true
			mu.Unlock()
			close(done)
			<-exited
		})
	}
	return onProgress, pause, stop
}
