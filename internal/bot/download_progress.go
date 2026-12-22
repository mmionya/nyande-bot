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
	const (
		width = 16
		mower = `\o=o`
	)
	var bar string
	if pct >= 100 {
		bar = strings.Repeat(".", width)
	} else {
		maxPos := width - len(mower)
		pos := (pct * maxPos) / 100
		mowed := strings.Repeat(".", pos)
		if pos > 0 && pos%2 == 1 {
			mowed = strings.Repeat(".", pos-1) + "'"
		}
		grass := strings.Repeat(`"`, maxPos-pos)
		bar = mowed + mower + grass
	}
	if p.Phase != "processing" && p.Total > 0 {
		return fmt.Sprintf("%s %d%% (%s / %s)", bar, pct, formatFileSize(p.Downloaded), formatFileSize(p.Total))
	}
	return fmt.Sprintf("%s %d%%", bar, pct)
}

func formatDownloadProgressStatus(downloadingLabel, processingLabel string, p downloader.DownloadProgress) string {
	label := downloadingLabel
	if p.Phase == "processing" && processingLabel != "" {
		label = processingLabel
	}
	return label + "\n" + formatDownloadProgressBar(p)
}

// startDownloadProgressUpdater throttles Telegram status message edits on a
// dedicated goroutine so download I/O never blocks and no edit can race after stop().
func startDownloadProgressUpdater(
	ctx context.Context,
	edit func(context.Context, string),
	downloadingLabel, processingLabel string,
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

				text := formatDownloadProgressStatus(downloadingLabel, processingLabel, current)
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
