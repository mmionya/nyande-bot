package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/logutil"
	"github.com/mmionya/nyande-bot/resources"
)

func (d *Downloader) downloadYTDLP(ctx context.Context, value *url.URL) (Result, error) {
	return d.downloadYTDLPWithOptions(ctx, value, false)
}

func (d *Downloader) downloadYTDLPWithOptions(ctx context.Context, value *url.URL, allowPlaylist bool) (Result, error) {
	options := []string{"--no-playlist"}
	if allowPlaylist {
		options = []string{"--yes-playlist", "--playlist-end", strconv.Itoa(d.cfg.MaxMediaItems)}
	}
	if IsYouTube(value) && !allowPlaylist && d.cfg.YTDownloadCookies == "" && d.cfg.YTDownloadBrowser == "" {
		fastOpts := append(append([]string(nil), options...), "--extractor-args", youtubeFastArgs())
		result, err := d.downloadYTDLPAttemptWithMode(ctx, value, youtubeFastMediaFormat(d.cfg.MaxFileSize), false, fastOpts, true)
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil || terminalDownloadError(err) || youtubeDefiniteUnavailableError(err) {
			return Result{}, err
		}
		log.Printf(resources.Get("downloader.log.youtube_fast_fallback"), logutil.URL(value.String()), err)
	}
	formats := ytdlpMediaFormats(value)
	canRetryProvider := IsYouTube(value)
	tryFormat := func(format string, allowCompression bool) (Result, error) {
		for {
			result, err := d.downloadYTDLPAttempt(ctx, value, format, allowCompression, options)
			if !canRetryProvider || ctx.Err() != nil || !bgutilVersionProbeTimedOut(err) {
				return result, err
			}
			// An optional provider can abort extraction during its version check.
			// Retry this format, and any smaller ones, using formats available without a token.
			canRetryProvider = false
			options = append(options, "--extractor-args", "youtube:fetch_pot=never")
			log.Printf(resources.Get("downloader.log.youtube_provider_timeout"), logutil.URL(value.String()))
		}
	}
	var lastErr error
	var sizeErr error
	var compressionFormat string
	for index, format := range formats {
		result, err := tryFormat(format, d.cfg.VideoCompressionEnabled && !IsYouTube(value))
		if err == nil {
			return result, nil
		}
		lastErr = err
		if errors.Is(err, errYTDLPMediaTooLarge) {
			sizeErr = err
			compressionFormat = format
		}
		if index == len(formats)-1 || !IsYouTube(value) || ctx.Err() != nil || !youtubeFormatFallbackError(err) {
			break
		}
	}
	// YouTube gets every smaller download first. Only a size failure permits
	// one larger-source attempt using the smallest format known to be available.
	if d.cfg.VideoCompressionEnabled && IsYouTube(value) && sizeErr != nil && ctx.Err() == nil &&
		(errors.Is(lastErr, errYTDLPMediaTooLarge) || errors.Is(lastErr, errYTDLPNoMedia) ||
			strings.Contains(strings.ToLower(lastErr.Error()), "requested format is not available")) {
		return tryFormat(compressionFormat, true)
	}
	if sizeErr != nil && (errors.Is(lastErr, errYTDLPNoMedia) || strings.Contains(strings.ToLower(lastErr.Error()), "requested format is not available")) {
		return Result{}, sizeErr
	}
	return Result{}, lastErr
}

const (
	youtubeFastExtractorArgs        = "youtube:player_client=visionos;skip=hls;fetch_pot=never"
	youtubeFastPotHTTPExtractorArgs = "youtube:player_client=visionos;skip=hls"
	YouTubeMaxDuration              = 40 * time.Minute
	youtubeMaxDurationSeconds       = int(YouTubeMaxDuration / time.Second)
)

// ErrYouTubeTooLong marks a terminal rejection for live streams or videos
// exceeding YouTubeMaxDuration.
var ErrYouTubeTooLong = errors.New("youtube video must be non-live and no longer than 40 minutes")

func ytdlpMatchFilterRejected(output string) bool {
	return strings.Contains(strings.ToLower(output), "does not pass filter")
}

var potHTTPServerReachable = defaultPotHTTPServerReachable

func defaultPotHTTPServerReachable() bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:4416", 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func youtubeFastArgs() string {
	if potHTTPServerReachable() {
		return youtubeFastPotHTTPExtractorArgs
	}
	return youtubeFastExtractorArgs
}

// youtubeDefiniteUnavailableError returns true when YouTube unambiguously reports
// that a video does not exist or cannot be viewed regardless of player client.
func youtubeDefiniteUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	return youtubeDefiniteUnavailableText(err.Error())
}

func youtubeDefiniteUnavailableText(text string) bool {
	if text == "" {
		return false
	}
	for _, diagnostic := range extractErrorLines(text) {
		switch {
		case strings.Contains(diagnostic, "private video"),
			strings.Contains(diagnostic, "video is private"),
			strings.Contains(diagnostic, "video unavailable"),
			strings.Contains(diagnostic, "video is unavailable"),
			strings.Contains(diagnostic, "this video is not available"),
			strings.Contains(diagnostic, "video has been removed"),
			strings.Contains(diagnostic, "account associated with this video has been terminated"),
			strings.Contains(diagnostic, "members-only"),
			strings.Contains(diagnostic, "join this channel"),
			strings.Contains(diagnostic, "premieres in"),
			strings.Contains(diagnostic, "live event will begin"),
			strings.Contains(diagnostic, "not made this video available in your country"),
			strings.Contains(diagnostic, "blocked it in your country"),
			strings.Contains(diagnostic, "copyright claim"),
			strings.Contains(diagnostic, "copyright strike"):
			return true
		}
	}
	return false
}

func bgutilVersionProbeTimedOut(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	index := strings.LastIndex(text, "ERROR: ")
	if index < 0 {
		return false
	}
	line, _, _ := strings.Cut(text[index+len("ERROR: "):], "\n")
	return strings.HasPrefix(line, "Command ") &&
		(strings.Contains(line, "/generate_once.ts'") || strings.Contains(line, "/generate_once.js'")) &&
		strings.Contains(line, "'--version']' timed out after ")
}

func (d *Downloader) downloadYTDLPAttempt(ctx context.Context, value *url.URL, format string, allowCompression bool, options []string) (Result, error) {
	return d.downloadYTDLPAttemptWithMode(ctx, value, format, allowCompression, options, false)
}

func (d *Downloader) downloadYTDLPAttemptWithMode(ctx context.Context, value *url.URL, format string, allowCompression bool, options []string, fastYouTube bool) (Result, error) {
	isYouTube := IsYouTube(value)
	directory, err := os.MkdirTemp("", "nyande-ytdlp-*")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(directory)

	output := filepath.Join(directory, "%(id)s.%(ext)s")
	if IsInstagram(value) {
		output = filepath.Join(directory, "%(playlist_index|0)05d-%(id)s.%(ext)s")
	}
	downloadLimit := d.cfg.MaxFileSize
	if allowCompression {
		downloadLimit = d.videoSourceLimit()
	}
	progressFlag := "--no-progress"
	if hasDownloadProgress(ctx) {
		progressFlag = "--progress"
	}
	arguments := []string{
		"--ignore-config", progressFlag, "--newline",
		"--max-filesize", strconv.FormatInt(downloadLimit, 10),
		"--write-info-json",
		"--output", output,
	}
	if isYouTube {
		arguments = append(arguments, "--match-filters", fmt.Sprintf("!is_live & duration <=? %d", youtubeMaxDurationSeconds))
	}
	if IsInstagram(value) {
		pluginDir := filepath.Join(directory, "plugins")
		plugin := filepath.Join(pluginDir, "nyande", "yt_dlp_plugins", "extractor", "instagram_photos.py")
		if err := os.MkdirAll(filepath.Dir(plugin), 0700); err != nil {
			return Result{}, err
		}
		if err := os.WriteFile(plugin, instagramPhotosPlugin, 0600); err != nil {
			return Result{}, err
		}
		arguments = append(arguments, "--plugin-dirs", pluginDir)
	}
	if fastYouTube {
		arguments = append(arguments, "--merge-output-format", "mp4", "--concurrent-fragments", "4", "--format", format)
	} else {
		arguments = append(arguments, ytdlpMediaOptionsForFormat(value, format)...)
	}
	arguments = append(arguments, options...)
	if d.cfg.YTDownloadCookies != "" {
		arguments = append(arguments, "--cookies", d.cfg.YTDownloadCookies)
	}
	if d.cfg.YTDownloadBrowser != "" {
		arguments = append(arguments, "--cookies-from-browser", d.cfg.YTDownloadBrowser)
	}
	arguments = append(arguments, value.String())
	// Allow room for separate streams plus the merged file, and metadata.
	diskLimit := 2*downloadLimit + 1024*1024
	if !d.cfg.VideoCompressionEnabled {
		diskLimit = 2*downloadLimit*int64(max(1, d.cfg.MaxMediaItems)) + 1024*1024
	}
	outputData, err := runYTDLP(ctx, d.cfg.YTDownloadPath, arguments, directory, diskLimit)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		detail := tail(string(outputData), 3000)
		if isYouTube && ytdlpMatchFilterRejected(detail) {
			return Result{}, ErrYouTubeTooLong
		}
		if errors.Is(err, errYTDLPMediaTooLarge) || ytdlpSizeLimitOutput(detail) {
			if allowCompression {
				return Result{}, compressionRefusal("downloader.error.video_source_too_large", downloadLimit/(1024*1024))
			}
			return Result{}, fmt.Errorf("%w: %s", errYTDLPMediaTooLarge, detail)
		}
		return Result{}, fmt.Errorf(resources.Get("downloader.error.yt_dlp_failed"), err, detail)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return Result{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	items := make([]Media, 0)
	caption := ""
	var metaTitle, metaPerformer, metaAlbum string
	var metaDuration int
	oversizedMedia := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(directory, entry.Name())
		if strings.HasSuffix(entry.Name(), ".info.json") {
			if caption == "" {
				caption = ytdlpCaption(fullPath, isYouTube, IsInstagram(value))
			}
			if isYouTube && metaTitle == "" {
				metaTitle, metaPerformer, metaAlbum, metaDuration = resolveYouTubeInfoMetadata(fullPath)
			}
			continue
		}
		kind := kindFromExtension(entry.Name())
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".heic", ".heif", ".avif":
			kind = "photo"
		}
		if kind == "" {
			continue
		}
		if isYouTube && kind == "video" && !strings.EqualFold(filepath.Ext(entry.Name()), ".mp4") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.Size() > downloadLimit || (info.Size() > d.cfg.MaxFileSize && (kind != "video" || !allowCompression)) {
			if kind == "video" && allowCompression {
				return Result{}, compressionRefusal("downloader.error.video_source_too_large", downloadLimit/(1024*1024))
			}
			oversizedMedia = true
			continue
		}
		if kind == "video" && allowCompression {
			item, err := d.videoMediaFromFile(ctx, fullPath, entry.Name(), mimeForName(entry.Name()))
			if err != nil {
				return Result{}, err
			}
			if isYouTube {
				item.Title, item.Performer, item.Album, item.Duration = metaTitle, metaPerformer, metaAlbum, metaDuration
			}
			items, err = d.appendMedia(items, item)
			if err != nil {
				return Result{}, err
			}
			if len(items) >= d.cfg.MaxMediaItems {
				break
			}
			continue
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return Result{}, err
		}
		name, contentType := entry.Name(), mimeForName(entry.Name())
		if kind == "photo" {
			// Instagram can serve JPEG bytes from a signed URL ending in .heic.
			// Use the actual format without modifying the signed download URL.
			contentType = http.DetectContentType(data)
			extension := map[string]string{
				"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp",
			}[contentType]
			if extension == "" {
				return Result{}, fmt.Errorf(resources.Get("downloader.error.yt_dlp_downloaded_an_unsupported_photo_format"), contentType)
			}
			name = strings.TrimSuffix(name, filepath.Ext(name)) + extension
		}
		item := Media{Kind: kind, Name: name, MIME: contentType, Data: data}
		if isYouTube && kind == "video" {
			item.Title, item.Performer, item.Album, item.Duration = metaTitle, metaPerformer, metaAlbum, metaDuration
		}
		items, err = d.appendMedia(items, item)
		if err != nil {
			return Result{}, err
		}
	}
	if len(items) == 0 {
		if isYouTube && ytdlpMatchFilterRejected(string(outputData)) {
			return Result{}, ErrYouTubeTooLong
		}
		if oversizedMedia || ytdlpSizeLimitOutput(string(outputData)) {
			if allowCompression && !oversizedMedia {
				return Result{}, compressionRefusal("downloader.error.video_source_too_large", downloadLimit/(1024*1024))
			}
			return Result{}, errYTDLPMediaTooLarge
		}
		return Result{}, errYTDLPNoMedia
	}
	source := "ytdlp"
	if isYouTube {
		source = "youtube"
	} else if IsTikTok(value) {
		source = "tiktok"
	} else if IsTwitter(value) {
		source = "twitter"
	} else if IsReddit(value) {
		source = "reddit"
	} else if IsInstagram(value) {
		source = "instagram"
	} else if IsXiaohongshu(value) {
		source = "xiaohongshu"
	} else if IsPinterest(value) {
		source = "pinterest"
	}
	return Result{Items: items, Caption: caption, Source: source}, nil
}

const instagramFormatSort = "hasvid,res,fps,vcodec:h264,acodec:aac,ext:mp4:m4a"
const instagramMediaFormat = "bv*+ba/b"

var nonYouTubeMediaFormat = boundedVideoFormat("bv*", "1080") + "+ba/" + boundedVideoFormat("b", "1080") + "/b"

func boundedVideoFormat(video, limit string) string {
	// Try full-height portrait streams before their lower-resolution renditions.
	// A known width within the limit also suffices when height is missing.
	return "(" + video + "[width<=" + limit + "][height>?" + limit + "]/" + video + "[height<=" + limit + "])"
}

func ytdlpMediaOptions(value *url.URL) []string {
	return ytdlpMediaOptionsForFormat(value, ytdlpMediaFormats(value)[0])
}

func ytdlpMediaOptionsForFormat(value *url.URL, format string) []string {
	options := []string{"--merge-output-format", "mp4"}
	if IsYouTube(value) {
		options = append(options, "--js-runtimes", "deno", "--concurrent-fragments", "4", "--recode-video", "mp4")
	}
	if IsInstagram(value) {
		// Bound stalled requests and retries before trying another source.
		// The socket timeout does not cap the duration of an active download.
		options = append(options, "--socket-timeout", "15", "--extractor-retries", "1",
			"--retries", "2", "--fragment-retries", "2",
			"--format-sort", instagramFormatSort,
			"--postprocessor-args", "Merger:-movflags +faststart")
	}
	return append(options, "--format", format)
}

func ytdlpMediaFormats(value *url.URL) []string {
	if IsInstagram(value) {
		return []string{instagramMediaFormat}
	}
	if !IsYouTube(value) {
		return []string{nonYouTubeMediaFormat}
	}
	heights := []int{1080, 720, 480, 360, 240, 144}
	formats := make([]string, 0, len(heights))
	for _, height := range heights {
		formats = append(formats, youtubeMediaFormat(height))
	}
	return formats
}

func youtubeMediaFormat(shortSide int) string {
	limit := strconv.Itoa(shortSide)
	bounded := func(video string) string {
		return boundedVideoFormat(video, limit)
	}
	return bounded("bestvideo[ext=mp4][vcodec^=av01]") + "+bestaudio[ext=m4a]/" +
		bounded("bestvideo[ext=mp4][vcodec^=hev1]") + "+bestaudio[ext=m4a]/" +
		bounded("bestvideo[ext=mp4][vcodec^=hvc1]") + "+bestaudio[ext=m4a]/" +
		bounded("bestvideo[ext=mp4][vcodec^=avc1]") + "+bestaudio[ext=m4a]/" +
		bounded("best[ext=mp4][vcodec^=avc1]") + "/" +
		bounded("bestvideo") + "+bestaudio/" + bounded("best")
}

// youtubeFastMediaFormat selects the highest-resolution MP4+M4A stream (1080p down to 144p)
// that fits within maxBytes in a single yt-dlp invocation, avoiding repeated cold starts
// when higher-resolution renditions exceed the upload limit.
func youtubeFastMediaFormat(maxBytes int64) string {
	videoMax := maxBytes
	if maxBytes > 0 {
		audioReserve := min(int64(6*1024*1024), maxBytes/8)
		videoMax = max(int64(1), maxBytes-audioReserve)
	}
	heights := []int{1080, 720, 480, 360, 240, 144}
	parts := make([]string, 0, len(heights)*4+1)
	sizeFilter := ""
	progFilter := ""
	if maxBytes > 0 {
		sizeFilter = "[filesize<=" + strconv.FormatInt(videoMax, 10) + "]"
		progFilter = "[filesize<=" + strconv.FormatInt(maxBytes, 10) + "]"
	}
	for _, height := range heights {
		limit := strconv.Itoa(height)
		for _, codec := range []string{"av01", "hev1", "hvc1", "avc1"} {
			parts = append(parts, boundedVideoFormat("bestvideo[ext=mp4][vcodec^="+codec+"]"+sizeFilter, limit)+"+bestaudio[ext=m4a]")
		}
	}
	parts = append(parts, boundedVideoFormat("best[ext=mp4][vcodec^=avc1]"+progFilter, "1080"))
	return strings.Join(parts, "/")
}

func youtubeFormatFallbackError(err error) bool {
	// Lower resolution selectors are subsets of the first: unavailable formats
	// cannot become available by lowering the ceiling.
	return errors.Is(err, errYTDLPMediaTooLarge)
}

func ytdlpSizeLimitOutput(value string) bool {
	text := strings.ToLower(value)
	return strings.Contains(text, "max-filesize") ||
		strings.Contains(text, "larger than max") ||
		strings.Contains(text, "exceeds the maximum")
}

var (
	errYTDLPNoMedia       = errors.New(resources.Get("downloader.error.yt_dlp_produced_no_supported_media"))
	errYTDLPMediaTooLarge = errors.New(resources.Get("downloader.error.yt_dlp_media_is_too_large"))
)

func ytdlpCaption(filename string, titleOnly, isInstagram bool) string {
	data, err := os.ReadFile(filename)
	if err != nil {
		return ""
	}
	var info map[string]any
	if json.Unmarshal(data, &info) != nil {
		return ""
	}
	if isInstagram {
		return instagramYTDLPCaptionFromInfo(info)
	}
	return ytdlpCaptionFromInfo(info, titleOnly)
}

func instagramYTDLPCaptionFromInfo(info map[string]any) string {
	description, _ := info["description"].(string)
	author := instagramAuthor(firstMapString(info, "uploader", "creator"), firstMapString(info, "channel"))
	return formatMediaCaption(description, author)
}

func ytdlpCaptionFromInfo(info map[string]any, titleOnly bool) string {
	title, _ := info["title"].(string)
	title = strings.TrimSpace(title)
	if titleOnly {
		return formatMediaCaption(title, youtubeAuthorFromInfo(info))
	}
	description, _ := info["description"].(string)
	uploader := firstMapString(info, "uploader", "channel", "creator")
	parts := make([]string, 0, 2)
	if title != "" {
		parts = append(parts, title)
	}
	if strings.TrimSpace(description) != "" && strings.TrimSpace(description) != strings.TrimSpace(title) {
		parts = append(parts, strings.TrimSpace(description))
	}
	return formatMediaCaption(strings.Join(parts, "\n\n"), uploader)
}

func youtubeAuthorFromInfo(info map[string]any) string {
	name := cleanTopicChannel(firstMapString(info, "uploader", "channel", "creator"))
	handle := strings.TrimSpace(firstMapString(info, "uploader_id"))
	if strings.HasPrefix(handle, "@") && len(handle) > 1 {
		if name == "" || strings.EqualFold(name, handle) || strings.EqualFold(name, strings.TrimPrefix(handle, "@")) {
			return handle
		}
		return name + " (" + handle + ")"
	}
	return name
}

func mimeForName(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	default:
		return "application/octet-stream"
	}
}

func tail(value string, maximum int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maximum {
		return value
	}
	return value[len(value)-maximum:]
}
