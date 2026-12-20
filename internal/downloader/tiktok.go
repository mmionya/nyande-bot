package downloader

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/publichttp"
	"github.com/mmionya/nyande-bot/resources"
)

type tikWMResponse struct {
	Code int       `json:"code"`
	Msg  string    `json:"msg"`
	Data tikWMData `json:"data"`
}

type tikWMData struct {
	Title  string   `json:"title"`
	Play   string   `json:"play"`
	HDPlay string   `json:"hdplay"`
	WMPlay string   `json:"wmplay"`
	Images []string `json:"images"`
	Author struct {
		Nickname string `json:"nickname"`
		UniqueID string `json:"unique_id"`
	} `json:"author"`
}

func (d *Downloader) downloadTikTok(ctx context.Context, value *url.URL) (Result, error) {
	if hostMatches(value.Hostname(), "tt.site") {
		// TikWM does not recognize tt.site, but TikTok accepts the same share path.
		canonical := *value
		canonical.Host = "www.tiktok.com"
		value = &canonical
	}
	result, err := d.downloadTikWM(ctx, value)
	if err == nil {
		return result, nil
	}
	if ctx.Err() != nil || errors.Is(err, publichttp.ErrUnsafeAddress) || terminalDownloadError(err) {
		return Result{}, err
	}
	// Shared-IP callers can collide with TikWM's 1 req/s free API limit.
	// Retry once after waiting a full interval before falling back to yt-dlp
	// (which also keeps TikTok photo slideshows working).
	if isTikWMRateLimit(err) {
		retryResult, retryErr := d.downloadTikWM(ctx, value)
		if retryErr == nil {
			return retryResult, nil
		}
		if ctx.Err() != nil || errors.Is(retryErr, publichttp.ErrUnsafeAddress) || terminalDownloadError(retryErr) {
			return Result{}, retryErr
		}
		err = retryErr
	}
	log.Printf(resources.Get("downloader.log.tiktok_fallback"), err)
	ytResult, ytErr := d.downloadYTDLP(ctx, value)
	if ytErr == nil {
		ytResult.Source = "tiktok"
		return ytResult, nil
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if terminalDownloadError(ytErr) {
		return Result{}, ytErr
	}
	if errors.Is(ytErr, exec.ErrNotFound) || errors.Is(ytErr, os.ErrNotExist) {
		return Result{}, err
	}
	return Result{}, errors.Join(err, ytErr)
}

func (d *Downloader) downloadTikWM(ctx context.Context, value *url.URL) (Result, error) {
	if err := d.waitTikTok(ctx); err != nil {
		return Result{}, err
	}
	form := url.Values{"url": {value.String()}, "hd": {"1"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.tikwm.com/api/", strings.NewReader(form.Encode()))
	if err != nil {
		return Result{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", browserUserAgent)
	request.Header.Set("Origin", "https://www.tikwm.com")
	response, err := d.client.Do(request)
	if err != nil {
		return Result{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return Result{}, fmt.Errorf(resources.Get("downloader.error.tikwm_http"), response.StatusCode)
	}
	var payload tikWMResponse
	if err := decodeLimitedJSON(response.Body, 2*1024*1024, &payload); err != nil {
		return Result{}, fmt.Errorf(resources.Get("downloader.error.tikwm_invalid_response"), err)
	}
	if payload.Code != 0 {
		if isTikWMRateLimitMessage(payload.Msg) {
			d.markTikTokRateLimit()
		}
		return Result{}, fmt.Errorf(resources.Get("downloader.error.tikwm_could_not_process_post"), payload.Msg)
	}

	var items []Media
	if len(payload.Data.Images) > 0 {
		items = make([]Media, 0, len(payload.Data.Images))
		for _, raw := range payload.Data.Images {
			parsed, ok := parseTikWMURL(raw)
			if !ok {
				continue
			}
			item, err := d.fetchMedia(ctx, parsed.String(), "photo")
			if err != nil {
				return Result{}, err
			}
			items, err = d.appendMedia(items, item)
			if err != nil {
				return Result{}, err
			}
			if len(items) >= d.cfg.MaxMediaItems {
				break
			}
		}
		if len(items) == 0 {
			return Result{}, errors.New(resources.Get("downloader.error.tikwm_returned_no_valid_media_urls"))
		}
	} else {
		candidates := uniqueNonEmpty(payload.Data.HDPlay, payload.Data.Play, payload.Data.WMPlay)
		if len(candidates) == 0 {
			return Result{}, errors.New(resources.Get("tiktok.error.no_media"))
		}
		parsedCandidates := make([]string, 0, len(candidates))
		for _, raw := range candidates {
			if parsed, ok := parseTikWMURL(raw); ok {
				parsedCandidates = append(parsedCandidates, parsed.String())
			}
		}
		if len(parsedCandidates) == 0 {
			return Result{}, errors.New(resources.Get("downloader.error.tikwm_returned_no_valid_media_urls"))
		}
		// Prefer a lower-bitrate rendition that fits MaxFileSize directly over
		// spending minutes compressing an oversized HD rendition on a small CPU.
		var videoErr error
		compressCandidates := parsedCandidates
		if d.cfg.VideoCompressionEnabled && len(parsedCandidates) > 1 {
			noCompressCfg := d.cfg
			noCompressCfg.VideoCompressionEnabled = false
			noCompress := &Downloader{cfg: noCompressCfg, client: d.client}
			compressCandidates = nil
			for _, candidate := range parsedCandidates {
				item, err := noCompress.fetchMedia(ctx, candidate, "video")
				if err != nil {
					if ctx.Err() != nil || errors.Is(err, publichttp.ErrUnsafeAddress) {
						return Result{}, err
					}
					lower := strings.ToLower(err.Error())
					if strings.Contains(lower, "too large") || strings.Contains(lower, "exceeds") {
						compressCandidates = append(compressCandidates, candidate)
					}
					videoErr = errors.Join(videoErr, err)
					continue
				}
				items, err = d.appendMedia(items, item)
				if err != nil {
					return Result{}, err
				}
				break
			}
		}
		if len(items) == 0 && len(compressCandidates) > 0 {
			videoErr = nil
			for _, candidate := range compressCandidates {
				item, err := d.fetchMedia(ctx, candidate, "video")
				if err != nil {
					if ctx.Err() != nil || errors.Is(err, publichttp.ErrUnsafeAddress) {
						return Result{}, err
					}
					videoErr = errors.Join(videoErr, err)
					continue
				}
				items, err = d.appendMedia(items, item)
				if err != nil {
					return Result{}, err
				}
				break
			}
		}
		if len(items) == 0 {
			return Result{}, videoErr
		}
	}

	author := strings.TrimSpace(payload.Data.Author.Nickname)
	if handle := strings.TrimSpace(payload.Data.Author.UniqueID); handle != "" {
		author = strings.TrimSpace(author + " (@" + handle + ")")
	}
	caption := formatMediaCaption(cleanText(payload.Data.Title), cleanText(author))
	return Result{Items: items, Caption: caption, Source: "tiktok"}, nil
}

func parseTikWMURL(raw string) (*url.URL, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	if strings.HasPrefix(raw, "/") {
		raw = "https://www.tikwm.com" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" {
		return nil, false
	}
	return parsed, true
}

func uniqueNonEmpty(values ...string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		result = append(result, trimmed)
	}
	return result
}

func isTikWMRateLimit(err error) bool {
	if err == nil {
		return false
	}
	return isTikWMRateLimitMessage(err.Error())
}

func isTikWMRateLimitMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "free api limit") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "http 429")
}

func (d *Downloader) markTikTokRateLimit() {
	d.apiMu.Lock()
	d.lastTikTok = time.Now()
	d.apiMu.Unlock()
}

func (d *Downloader) waitTikTok(ctx context.Context) error {
	d.apiMu.Lock()
	defer d.apiMu.Unlock()
	delay := 1100*time.Millisecond - time.Since(d.lastTikTok)
	if delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	d.lastTikTok = time.Now()
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
