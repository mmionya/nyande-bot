package downloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mmionya/nyande-bot/internal/music"
)

var ErrMusicTooLong = errors.New("music must be a non-live track no longer than 30 minutes")
var ErrMusicTooLarge = errors.New("music exceeds the upload size limit")

func (d *Downloader) musicArgs() []string {
	args := []string{"--ignore-config", "--no-warnings", "--no-progress", "--no-playlist", "--socket-timeout", "10", "--retries", "1", "--extractor-retries", "1", "--no-cache-dir"}
	if d.cfg.YTDownloadCookies != "" {
		args = append(args, "--cookies", d.cfg.YTDownloadCookies)
	}
	if d.cfg.YTDownloadBrowser != "" {
		args = append(args, "--cookies-from-browser", d.cfg.YTDownloadBrowser)
	}
	return args
}

func (d *Downloader) musicExecutable() string {
	if d.cfg.YTDownloadPath != "" {
		return d.cfg.YTDownloadPath
	}
	return "yt-dlp"
}

type musicMetadataOutput struct{ buffer bytes.Buffer }

func (b *musicMetadataOutput) Write(p []byte) (int, error) {
	if len(p) > (4<<20)-b.buffer.Len() {
		return 0, errors.New("music metadata exceeds 4 MiB")
	}
	return b.buffer.Write(p)
}

func (d *Downloader) SearchMusic(ctx context.Context, query string, limit int) ([]music.Track, error) {
	identifier, err := music.Identifier(query)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	release, err := music.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, d.musicExecutable(), append(d.musicArgs(), args...)...)
		configureYTDLPProcess(cmd)
		cmd.WaitDelay = time.Second
		var output musicMetadataOutput
		cmd.Stdout, cmd.Stderr = &output, io.Discard
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
				_ = cmd.Cancel()
			}
			return nil, fmt.Errorf("music search: %w", err)
		}
		return output.buffer.Bytes(), nil
	}
	return music.Search(ctx, identifier, limit, run, d.client)
}

func (d *Downloader) downloadYouTubeMusic(ctx context.Context, value *url.URL) (Result, error) {
	target := *value
	if target.Scheme == "http" {
		target.Scheme = "https"
	}
	item, err := d.DownloadMusic(ctx, music.Track{URL: target.String()})
	if err != nil {
		return Result{}, err
	}
	return Result{Items: []Media{item}, Source: "youtube_music"}, nil
}

// DownloadMusic produces one bounded MP3; temporary downloads and conversion
// share the extractor gate with searches so small servers do not run them in parallel.
func (d *Downloader) DownloadMusic(ctx context.Context, track music.Track) (Media, error) {
	if IsSpotifyURL(track.URL) {
		return d.DownloadSpotifyTrack(ctx, track.URL)
	}
	return d.downloadMusic(ctx, track, false)
}

func (d *Downloader) downloadMusic(ctx context.Context, track music.Track, preferTrackMeta bool) (Media, error) {
	page, err := music.Identifier(track.URL)
	if err != nil || !strings.HasPrefix(page, "https://") {
		return Media{}, errors.New("invalid music track URL")
	}
	if track.Live || track.Duration > 30*time.Minute {
		return Media{}, ErrMusicTooLong
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	release, err := music.Acquire(ctx)
	if err != nil {
		return Media{}, err
	}
	defer release()
	limit := d.cfg.MaxFileSize
	if limit <= 0 || limit > 50*1024*1024 {
		limit = 50 * 1024 * 1024
	}
	ffmpeg := d.cfg.FFmpegPath
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	ffmpeg, err = exec.LookPath(ffmpeg)
	if err != nil {
		return Media{}, fmt.Errorf("music converter: %w", err)
	}
	ffmpeg, err = filepath.Abs(ffmpeg)
	if err != nil {
		return Media{}, err
	}
	dir, err := os.MkdirTemp("", "nyande-music-*")
	if err != nil {
		return Media{}, err
	}
	defer os.RemoveAll(dir)
	baseArgs := append(d.musicArgs(), "--extract-audio", "--audio-format", "mp3", "--audio-quality", "128K",
		"--postprocessor-args", "ExtractAudio+ffmpeg_o:-threads 1", "--match-filters", "!is_live & duration <=? 1800",
		"--max-filesize", strconv.FormatInt(limit, 10), "--write-info-json", "--output", filepath.Join(dir, "track.%(ext)s"),
		"--ffmpeg-location", ffmpeg)
	if hasDownloadProgress(ctx) {
		baseArgs = append(baseArgs, "--progress", "--newline")
	}

	parsedPage, _ := url.Parse(page)
	useFastYouTube := parsedPage != nil && IsYouTube(parsedPage) && d.cfg.YTDownloadCookies == "" && d.cfg.YTDownloadBrowser == ""
	var output []byte
	if useFastYouTube {
		fastArgs := append(append([]string(nil), baseArgs...),
			"--extractor-args", youtubeFastArgs(),
			"--format", "bestaudio[ext=webm]/bestaudio/best",
			"--", page)
		output, err = runYTDLP(ctx, d.musicExecutable(), fastArgs, dir, 2*limit+1024*1024)
		if err != nil && ctx.Err() == nil && !errors.Is(err, errYTDLPMediaTooLarge) && !ytdlpSizeLimitOutput(string(output)) && !youtubeDefiniteUnavailableText(string(output)) {
			// Fall back to the default yt-dlp client if visionos cannot fetch this track.
			clearDirectory(dir)
			args := append(append([]string(nil), baseArgs...), "--format", "bestaudio/best", "--", page)
			output, err = runYTDLP(ctx, d.musicExecutable(), args, dir, 2*limit+1024*1024)
		}
	} else {
		args := append(append([]string(nil), baseArgs...), "--format", "bestaudio/best", "--", page)
		output, err = runYTDLP(ctx, d.musicExecutable(), args, dir, 2*limit+1024*1024)
	}
	if errors.Is(err, errYTDLPMediaTooLarge) || ytdlpSizeLimitOutput(string(output)) {
		return Media{}, ErrMusicTooLarge
	}
	if err != nil {
		// Do not include signed stream URLs or cookie diagnostics in logs/replies.
		return Media{}, fmt.Errorf("music download: %w", err)
	}
	path := filepath.Join(dir, "track.mp3")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		if ytdlpMatchFilterRejected(string(output)) {
			return Media{}, ErrMusicTooLong
		}
		return Media{}, errors.New("extractor did not produce an MP3 track")
	}
	if info.Size() > limit {
		return Media{}, ErrMusicTooLarge
	}
	metadata := readMusicInfoJSON(filepath.Join(dir, "track.info.json"))
	title, performer, album, duration := resolveMusicMetadataWithPriority(metadata, track, preferTrackMeta)
	cover, thumbnail := d.musicCoverFromMetadata(ctx, metadata, track.ArtworkURL, preferTrackMeta)
	if len(cover) > 0 || title != "" || performer != "" || album != "" {
		if tagged, err := embedMusicMetadata(ctx, ffmpeg, dir, path, cover, title, performer, album, limit); err == nil {
			path = tagged
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Media{}, err
	}
	return Media{
		Kind:      "audio",
		Name:      MusicFilename(performer, title),
		MIME:      "audio/mpeg",
		Data:      data,
		Thumbnail: thumbnail,
		Title:     title,
		Performer: performer,
		Album:     album,
		Duration:  duration,
	}, nil
}

func clearDirectory(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
	}
}

func resolveYouTubeInfoMetadata(infoPath string) (title, performer, album string, duration int) {
	metadata := readMusicInfoJSON(infoPath)
	return resolveMusicMetadata(metadata, music.Track{})
}

func resolveMusicMetadata(metadata music.Metadata, fallback music.Track) (title, performer, album string, duration int) {
	return resolveMusicMetadataWithPriority(metadata, fallback, false)
}

func resolveMusicMetadataWithPriority(metadata music.Metadata, fallback music.Track, preferFallback bool) (title, performer, album string, duration int) {
	if preferFallback {
		performer = firstNonEmpty(cleanTopicChannel(fallback.Author), metadata.ResolvedAuthor())
		if t := strings.TrimSpace(fallback.Title); t != "" {
			title = t
		} else if t := strings.TrimSpace(metadata.Track); t != "" {
			title = t
		} else {
			title = stripDuplicatePerformerPrefix(strings.TrimSpace(metadata.Title), performer)
		}
	} else {
		performer = firstNonEmpty(metadata.ResolvedAuthor(), cleanTopicChannel(fallback.Author))
		if t := strings.TrimSpace(metadata.Track); t != "" {
			title = t
		} else {
			rawTitle := firstNonEmpty(strings.TrimSpace(metadata.Title), strings.TrimSpace(fallback.Title))
			title = stripDuplicatePerformerPrefix(rawTitle, performer)
		}
	}
	title = clipRunes(cleanMetadataText(title), 200)
	performer = clipRunes(cleanMetadataText(performer), 120)
	album = clipRunes(cleanMetadataText(metadata.Album), 150)
	if metadata.Duration > 0 && metadata.Duration < 7*24*3600 {
		duration = int(math.Round(metadata.Duration))
	} else if fallback.Duration > 0 {
		duration = int(fallback.Duration.Seconds())
	}
	return title, performer, album, duration
}

func cleanTopicChannel(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > len(" - Topic") && strings.EqualFold(name[len(name)-len(" - Topic"):], " - Topic") {
		return strings.TrimSpace(name[:len(name)-len(" - Topic")])
	}
	return name
}

func stripDuplicatePerformerPrefix(title, performer string) string {
	title = strings.TrimSpace(title)
	performer = strings.TrimSpace(performer)
	if title == "" || performer == "" {
		return title
	}
	for _, sep := range []string{" - ", " – ", " — "} {
		prefix := performer + sep
		if len(title) > len(prefix) && strings.EqualFold(title[:len(prefix)], prefix) {
			if trimmed := strings.TrimSpace(title[len(prefix):]); trimmed != "" {
				return trimmed
			}
		}
	}
	return title
}

func cleanMetadataText(value string) string {
	value = strings.ReplaceAll(value, "\x00", "")
	return strings.Join(strings.Fields(value), " ")
}

func clipRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) > limit {
		return strings.TrimSpace(string(runes[:limit]))
	}
	return value
}

// MusicFilename formats a safe MP3 filename from performer and track title.
func MusicFilename(performer, title string) string {
	performer = sanitizeFilenamePart(performer)
	title = sanitizeFilenamePart(title)
	var base string
	switch {
	case performer != "" && title != "":
		base = performer + " - " + title
	case title != "":
		base = title
	case performer != "":
		base = performer
	default:
		return "track.mp3"
	}
	base = strings.Trim(clipRunes(base, 110), " .")
	if base == "" {
		return "track.mp3"
	}
	return base + ".mp3"
}

func sanitizeFilenamePart(value string) string {
	var b strings.Builder
	for _, r := range value {
		if unicode.IsControl(r) {
			continue
		}
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Trim(strings.Join(strings.Fields(b.String()), " "), " .")
}
