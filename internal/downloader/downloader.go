package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/publichttp"
	"github.com/mmionya/nyande-bot/resources"
)

type Media struct {
	Kind      string
	Name      string
	MIME      string
	Data      []byte
	URL       string
	Thumbnail []byte
	Title     string
	Performer string
	Album     string
	Duration  int
}

type Result struct {
	Items   []Media
	Caption string
	Source  string
	Post    *Post
}

// Post retains the complete text and attribution independently of media captions.
type Post struct {
	Text   string
	Author string
	URL    string
}

type Downloader struct {
	cfg        config.Config
	client     *http.Client
	apiMu      sync.Mutex
	lastTikTok time.Time
}

func New(cfg config.Config) *Downloader {
	return &Downloader{
		cfg: cfg,
		client: &http.Client{
			Timeout:   45 * time.Second,
			Transport: publichttp.NewDefaultTransport(),
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) >= 6 {
					return errors.New(resources.Get("telegram.error.too_many_redirects"))
				}
				if request.URL.Scheme != "https" && request.URL.Scheme != "http" {
					return errors.New(resources.Get("downloader.error.redirected_to_unsupported_url_scheme"))
				}
				return publichttp.ValidateTarget(request.URL)
			},
		},
	}
}

func (d *Downloader) Download(ctx context.Context, rawURL string) (Result, error) {
	parsed, err := normalizedURL(rawURL)
	if err != nil {
		return Result{}, err
	}
	var operation func(context.Context, *url.URL) (Result, error)
	switch {
	case IsTikTok(parsed):
		operation = d.downloadTikTok
	case IsInstagram(parsed):
		operation = d.downloadInstagram
	case IsTwitter(parsed):
		operation = d.downloadTwitter
	case IsReddit(parsed):
		operation = d.downloadReddit
	case IsXiaohongshu(parsed):
		operation = d.downloadXiaohongshu
	case IsPinterest(parsed):
		operation = d.downloadPinterest
	case IsYouTubeMusic(parsed):
		operation = d.downloadYouTubeMusic
	case IsSpotify(parsed):
		operation = d.downloadSpotify
	case IsYouTube(parsed):
		operation = d.downloadYTDLP
	case isDirectMedia(parsed):
		operation = d.downloadDirect
	default:
		return Result{}, errors.New(resources.Get("downloader.error.unsupported_media_url"))
	}

	var result Result
	for attempt := 1; attempt <= d.cfg.RetryAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		result, err = operation(ctx, parsed)
		if err == nil {
			if len(result.Items) > d.cfg.MaxMediaItems {
				result.Items = result.Items[:d.cfg.MaxMediaItems]
			}
			result.Caption = truncateCaption(result.Caption)
			return result, nil
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if !retryable(err) {
			break
		}
		if attempt < d.cfg.RetryAttempts {
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(d.cfg.RetryDelay * time.Duration(attempt)):
			}
		}
	}
	return Result{}, err
}

func Supported(raw string) bool {
	parsed, err := normalizedURL(raw)
	if err != nil {
		return false
	}
	return IsTikTok(parsed) || IsInstagram(parsed) || IsTwitter(parsed) ||
		IsReddit(parsed) || IsXiaohongshu(parsed) || IsPinterest(parsed) ||
		IsYouTube(parsed) || IsSpotify(parsed) || isDirectMedia(parsed)
}

func AllowedHost(raw string) bool {
	parsed, err := normalizedURL(raw)
	if err != nil {
		return false
	}
	return Supported(raw) || isKnownMediaHost(parsed.Hostname())
}

func IsTikTok(value *url.URL) bool {
	return hostMatches(value.Hostname(), "tiktok.com", "vm.tiktok.com", "vt.tiktok.com", "tt.site")
}

func IsInstagram(value *url.URL) bool {
	return hostMatches(value.Hostname(), "instagram.com", "instagr.am")
}

func IsTwitter(value *url.URL) bool {
	return hostMatches(value.Hostname(), "twitter.com", "x.com", "mobile.twitter.com")
}

func IsReddit(value *url.URL) bool {
	return hostMatches(value.Hostname(), "reddit.com", "redd.it", "v.redd.it")
}

func IsXiaohongshu(value *url.URL) bool {
	return hostMatches(value.Hostname(), "xiaohongshu.com", "xhslink.com")
}

func IsPinterest(value *url.URL) bool {
	return hostMatches(value.Hostname(), pinterestDomains...)
}

func IsYouTubeMusic(value *url.URL) bool {
	return hostMatches(value.Hostname(), "music.youtube.com")
}

func IsYouTube(value *url.URL) bool {
	return hostMatches(value.Hostname(), "youtube.com", "youtu.be", "youtube-nocookie.com")
}

func extractErrorLines(text string) []string {
	var lines []string
	for _, rawLine := range strings.Split(strings.ToLower(text), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "warning:") {
			continue
		}
		if idx := strings.Index(trimmed, "error: "); idx >= 0 {
			lines = append(lines, trimmed[idx+len("error: "):])
		}
	}
	return lines
}

// YouTubeErrorMessage translates known yt-dlp failures for display in chat.
func YouTubeErrorMessage(rawURL string, err error) string {
	value, parseErr := normalizedURL(rawURL)
	if parseErr != nil || !IsYouTube(value) || err == nil {
		return ""
	}
	diagnostics := extractErrorLines(err.Error())
	for i := len(diagnostics) - 1; i >= 0; i-- {
		diagnostic := diagnostics[i]
		switch {
		case strings.Contains(diagnostic, "too many requests"), strings.Contains(diagnostic, "http error 429"),
			strings.Contains(diagnostic, "rate-limited"), strings.Contains(diagnostic, "rate limit"):
			return resources.Get("downloader.error.youtube_rate_limit")
		case strings.Contains(diagnostic, "private video"), strings.Contains(diagnostic, "video is private"),
			strings.Contains(diagnostic, "video unavailable"), strings.Contains(diagnostic, "video is unavailable"),
			strings.Contains(diagnostic, "this video is not available"),
			strings.Contains(diagnostic, "video has been removed"),
			strings.Contains(diagnostic, "account associated with this video has been terminated"),
			strings.Contains(diagnostic, "members-only"), strings.Contains(diagnostic, "join this channel"),
			strings.Contains(diagnostic, "premieres in"), strings.Contains(diagnostic, "live event will begin"),
			strings.Contains(diagnostic, "not made this video available in your country"),
			strings.Contains(diagnostic, "blocked it in your country"),
			strings.Contains(diagnostic, "copyright claim"), strings.Contains(diagnostic, "copyright strike"):
			return resources.Get("downloader.error.youtube_unavailable")
		case strings.Contains(diagnostic, "sign in to confirm"), strings.Contains(diagnostic, "sign in to verify"),
			strings.Contains(diagnostic, "confirm your age"), strings.Contains(diagnostic, "age-restricted"),
			strings.Contains(diagnostic, "inappropriate for some users"),
			strings.Contains(diagnostic, "account authentication is required"),
			strings.Contains(diagnostic, "login required"), strings.Contains(diagnostic, "use --cookies"):
			return resources.Get("downloader.error.youtube_verification")
		case strings.Contains(diagnostic, "requested format is not available"),
			strings.Contains(diagnostic, "no video formats found"),
			strings.Contains(diagnostic, "only images are available"):
			return resources.Get("downloader.error.youtube_format")
		case strings.Contains(diagnostic, "http error 403"), strings.Contains(diagnostic, "403: forbidden"),
			strings.Contains(diagnostic, "forbidden"):
			return resources.Get("downloader.error.youtube_forbidden")
		}
	}
	return ""
}

func normalizedURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(strings.TrimRight(raw, ".,;:!?)]}"))
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" {
		return nil, errors.New(resources.Get("downloader.error.invalid_http_url"))
	}
	return parsed, nil
}

func hostMatches(host string, allowed ...string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, candidate := range allowed {
		candidate = strings.ToLower(candidate)
		if host == candidate || strings.HasSuffix(host, "."+candidate) {
			return true
		}
	}
	return false
}

func isDirectMedia(value *url.URL) bool {
	extension := strings.ToLower(path.Ext(value.Path))
	switch extension {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".mp4", ".mov", ".webm":
		return true
	default:
		return false
	}
}

func isKnownMediaHost(host string) bool {
	return hostMatches(host,
		"cdninstagram.com", "fbcdn.net", "tiktokcdn.com", "tiktokcdn-us.com",
		"twimg.com", "redditmedia.com", "redd.it", "reddit.com", "googlevideo.com",
		"xhscdn.com", "pinimg.com",
	)
}

func (d *Downloader) downloadDirect(ctx context.Context, value *url.URL) (Result, error) {
	item, err := d.fetchMedia(ctx, value.String(), "")
	if err != nil {
		return Result{}, err
	}
	return Result{Items: []Media{item}, Source: "direct"}, nil
}

func (d *Downloader) fetchMedia(ctx context.Context, rawURL, expectedKind string) (Media, error) {
	return d.fetchMediaWithReferer(ctx, rawURL, expectedKind, "")
}

func (d *Downloader) fetchMediaWithReferer(ctx context.Context, rawURL, expectedKind, referer string) (Media, error) {
	if err := ctx.Err(); err != nil {
		return Media{}, err
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || !isPublicURL(ctx, parsed) {
		return Media{}, errors.New(resources.Get("downloader.error.media_url_does_not_resolve_to_a_public_address"))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Media{}, err
	}
	request.Header.Set("User-Agent", browserUserAgent)
	if referer != "" {
		request.Header.Set("Referer", referer)
	}
	// Check redirect destinations before connecting, not just after receiving
	// their response: media links may originate in untrusted search results.
	client := *d.client
	if d.cfg.VideoCompressionEnabled {
		client.Timeout = max(client.Timeout, 3*time.Minute)
	}
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !isPublicURL(ctx, next.URL) {
			return errors.New(resources.Get("downloader.error.media_redirected_to_a_non_public_address"))
		}
		if d.client.CheckRedirect != nil {
			return d.client.CheckRedirect(next, via)
		}
		if len(via) >= 6 {
			return errors.New(resources.Get("telegram.error.too_many_redirects"))
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return Media{}, err
	}
	defer response.Body.Close()
	if !isPublicURL(ctx, response.Request.URL) {
		return Media{}, errors.New(resources.Get("downloader.error.media_redirected_to_a_non_public_address"))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return Media{}, fmt.Errorf(resources.Get("downloader.error.media_http"), response.StatusCode)
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	kind := kindFromContentType(contentType)
	if kind == "" && (contentType == "" || contentType == "application/octet-stream") {
		kind = kindFromExtension(response.Request.URL.Path)
	}
	if kind == "" {
		return Media{}, fmt.Errorf(resources.Get("downloader.error.unsupported_media_content_type"), contentType)
	}
	if expectedKind != "" && expectedKind != kind {
		return Media{}, fmt.Errorf(resources.Get("downloader.error.expected_received"), expectedKind, kind)
	}
	bodyReader := wrapProgressReadCloser(ctx, response.Body, response.ContentLength)
	if kind == "video" && d.cfg.VideoCompressionEnabled {
		return d.readVideoMedia(ctx, bodyReader, response.ContentLength, filenameFromURL(response.Request.URL, contentType), contentType)
	}
	if response.ContentLength > d.cfg.MaxFileSize {
		return Media{}, fmt.Errorf(resources.Get("downloader.error.media_is_too_large_bytes"), response.ContentLength)
	}
	data, err := io.ReadAll(io.LimitReader(bodyReader, d.cfg.MaxFileSize+1))
	if err != nil {
		return Media{}, err
	}
	if int64(len(data)) > d.cfg.MaxFileSize {
		return Media{}, fmt.Errorf(resources.Get("downloader.error.media_exceeds_bytes"), d.cfg.MaxFileSize)
	}
	name := filenameFromURL(response.Request.URL, contentType)
	return Media{Kind: kind, Name: name, MIME: contentType, Data: data}, nil
}

func kindFromContentType(value string) string {
	switch {
	case strings.HasPrefix(value, "image/gif"):
		return "animation"
	case strings.HasPrefix(value, "image/"):
		return "photo"
	case strings.HasPrefix(value, "video/"):
		return "video"
	default:
		return ""
	}
}

func kindFromExtension(value string) string {
	switch strings.ToLower(path.Ext(value)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return "photo"
	case ".gif":
		return "animation"
	case ".mp4", ".mov", ".webm":
		return "video"
	default:
		return ""
	}
}

func filenameFromURL(value *url.URL, contentType string) string {
	name := path.Base(value.Path)
	if name == "" || name == "." || name == "/" {
		name = "media"
	}
	if path.Ext(name) == "" {
		extensions, _ := mime.ExtensionsByType(contentType)
		extension := ".bin"
		// MP4 has multiple registered extensions; use the conventional one
		// so attachment clients can recognize it as a playable video.
		mediaType, _, _ := mime.ParseMediaType(contentType)
		switch mediaType {
		case "video/mp4":
			extension = ".mp4"
		case "video/webm":
			extension = ".webm"
		case "video/quicktime":
			extension = ".mov"
		default:
			if len(extensions) > 0 {
				extension = extensions[0]
			}
		}
		name += extension
	}
	if len(name) > 120 {
		extension := path.Ext(name)
		name = name[:100] + extension
	}
	return name
}

func isPublicURL(ctx context.Context, value *url.URL) bool {
	return publichttp.ValidateURL(ctx, value) == nil
}

func retryable(err error) bool {
	if err == nil || terminalDownloadError(err) {
		return false
	}
	text := strings.ReplaceAll(strings.ToLower(err.Error()), "http error ", "http ")
	return strings.Contains(text, "timeout") || strings.Contains(text, "temporar") ||
		strings.Contains(text, "connection") || strings.Contains(text, "http 429") ||
		strings.Contains(text, "http 5") ||
		strings.Contains(text, "free api limit") || strings.Contains(text, "rate limit") ||
		strings.Contains(text, "rate-limited") || strings.Contains(text, "too many requests") ||
		strings.Contains(text, "unable to download video data: http 403")
}

var whitespace = regexp.MustCompile(`\s+`)

func cleanText(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(value, "&amp;", "&"), "&#39;", "'"))
	value = strings.ReplaceAll(strings.ReplaceAll(value, "&quot;", `"`), "&lt;", "<")
	value = strings.ReplaceAll(value, "&gt;", ">")
	return whitespace.ReplaceAllString(value, " ")
}

func truncateCaption(value string) string {
	return truncateCaptionTo(value, mediaCaptionLimit)
}

const browserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131 Safari/537.36"
