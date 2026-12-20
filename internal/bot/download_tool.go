package bot

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mmionya/nyande-bot/internal/downloader"
	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/music"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func (b *Bot) downloadMediaTool(message *telegram.Message) llm.Tool {
	return newDownloadMediaToolWithTimeout(func(ctx context.Context, rawURL string) (int, error) {
		sent, err := b.downloadAndSendMedia(ctx, message, rawURL)
		return len(sent), err
	}, 3*time.Minute+b.downloader.CompressionTimeout())
}

func newDownloadMediaTool(deliver func(context.Context, string) (int, error)) llm.Tool {
	return newDownloadMediaToolWithTimeout(deliver, 3*time.Minute)
}

func newDownloadMediaToolWithTimeout(deliver func(context.Context, string) (int, error), timeout time.Duration) llm.Tool {
	// A new tool is created for each user request. Remember attempts, including
	// ambiguous/partial Telegram failures, to avoid sending the same files twice.
	var mu sync.Mutex
	attempts := make(map[string]string)
	return llm.Tool{
		Name:        "download_media",
		Description: resources.Get("tool.download_media.description"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{"url": map[string]any{
				"type": "string", "description": resources.Get("tool.download_media.url_description"),
			}},
			"required": []string{"url"}, "additionalProperties": false,
		},
		Execute: func(ctx context.Context, args map[string]string) (string, error) {
			rawURL, err := mediaToolURL(args["url"])
			if err != nil {
				return resources.Format("tool.download_media.invalid_url", map[string]any{"error": err.Error()}), nil
			}
			mu.Lock()
			defer mu.Unlock()
			if outcome, exists := attempts[rawURL]; exists {
				return resources.Format("tool.download_media.already_attempted", map[string]any{"outcome": outcome}), nil
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			downloadCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			count, err := deliver(downloadCtx, rawURL)
			var outcome string
			switch {
			case err != nil && count > 0:
				outcome = fmt.Sprintf(resources.Get("tool.download_media.partial"), count)
			case err != nil:
				outcome = resources.Format("tool.download_media.delivery_unconfirmed", map[string]any{"error": humanDownloadError(rawURL, err)})
			case count == 0:
				outcome = resources.Get("tool.download_media.empty")
			default:
				outcome = fmt.Sprintf(resources.Get("tool.download_media.sent"), count)
			}
			attempts[rawURL] = outcome
			return outcome, nil
		},
	}
}

func (b *Bot) youtubeSearchTool() llm.Tool {
	return newYouTubeSearchTool(func(ctx context.Context, query string, limit int) ([]music.Track, error) {
		if b.downloader == nil {
			return nil, errors.New("downloader unavailable")
		}
		return b.downloader.SearchMusic(ctx, "yt:"+query, limit)
	})
}

func newYouTubeSearchTool(search func(context.Context, string, int) ([]music.Track, error)) llm.Tool {
	var mu sync.Mutex
	cache := make(map[string]string)
	return llm.Tool{
		Name:        "search_youtube",
		Description: resources.Get("tool.search_youtube.description"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": resources.Get("tool.search_youtube.query_description"),
				},
				"kind": map[string]any{
					"type":        "string",
					"enum":        []string{"video", "music"},
					"description": resources.Get("tool.search_youtube.kind_description"),
				},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
		Execute: func(ctx context.Context, args map[string]string) (string, error) {
			query := strings.Join(strings.Fields(args["query"]), " ")
			if query == "" {
				return resources.Get("tool.search_youtube.query_required"), nil
			}
			if len([]rune(query)) > 300 {
				return resources.Get("tool.search_youtube.query_too_long"), nil
			}
			kind := strings.ToLower(strings.TrimSpace(args["kind"]))
			if kind != "music" {
				kind = "video"
			}
			key := kind + ":" + strings.ToLower(query)
			mu.Lock()
			if cached, ok := cache[key]; ok {
				mu.Unlock()
				return cached, nil
			}
			mu.Unlock()
			tracks, err := search(ctx, query, 5)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				return resources.Get("tool.search_youtube.failed"), nil
			}
			if len(tracks) == 0 {
				return resources.Get("tool.search_youtube.no_results"), nil
			}
			var out strings.Builder
			out.WriteString(resources.Get("tool.search_youtube.results_intro"))
			for idx, track := range tracks {
				trackURL := track.URL
				if kind == "music" && track.ID != "" {
					trackURL = "https://music.youtube.com/watch?v=" + url.QueryEscape(track.ID)
				}
				duration := ""
				if track.Live {
					duration = " [LIVE]"
				} else if track.Duration > 0 {
					sec := int(track.Duration.Seconds())
					duration = fmt.Sprintf(" (%d:%02d)", sec/60, sec%60)
				}
				author := strings.TrimSpace(track.Author)
				if author != "" {
					fmt.Fprintf(&out, "\n%d. %s — %s%s\n   URL: %s", idx+1, track.Title, author, duration, trackURL)
				} else {
					fmt.Fprintf(&out, "\n%d. %s%s\n   URL: %s", idx+1, track.Title, duration, trackURL)
				}
			}
			result := out.String()
			mu.Lock()
			cache[key] = result
			mu.Unlock()
			return result, nil
		},
	}
}

func mediaToolURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return "", errors.New(resources.Get("tool.download_media.url_required"))
	}
	u.Fragment = ""
	if isPrivateURL(u.String()) {
		return "", errors.New(resources.Get("tool.download_media.private_url"))
	}
	if !downloader.Supported(u.String()) {
		return "", errors.New(resources.Get("tool.download_media.unsupported"))
	}
	return u.String(), nil
}
