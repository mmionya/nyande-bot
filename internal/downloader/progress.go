package downloader

import (
	"context"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// DownloadProgress describes incremental progress during a media download.
type DownloadProgress struct {
	Phase      string // "downloading" or "processing"
	Percent    int    // 0..100, or -1 if indeterminate
	Downloaded int64  // bytes, 0 if unknown
	Total      int64  // bytes, 0 if unknown
}

type downloadProgressKey struct{}

// WithDownloadProgress attaches a best-effort progress observer to ctx.
func WithDownloadProgress(ctx context.Context, fn func(DownloadProgress)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, downloadProgressKey{}, fn)
}

func downloadProgressCallback(ctx context.Context) func(DownloadProgress) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(downloadProgressKey{}).(func(DownloadProgress))
	return fn
}

func hasDownloadProgress(ctx context.Context) bool {
	return downloadProgressCallback(ctx) != nil
}

func reportDownloadProgress(ctx context.Context, progress DownloadProgress) {
	if fn := downloadProgressCallback(ctx); fn != nil {
		fn(progress)
	}
}

var ytdlpDownloadPercentPattern = regexp.MustCompile(`^\[download\]\s+(\d+(?:\.\d+)?)%\s+of\s+~?\s*([0-9]+(?:\.[0-9]+)?)\s*([KMG]?i?B)\b`)
var ytdlpDownloadPercentOnlyPattern = regexp.MustCompile(`^\[download\]\s+(\d+(?:\.\d+)?)%`)

func parseYTDLPProgressLine(line string) (DownloadProgress, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return DownloadProgress{}, false
	}
	if match := ytdlpDownloadPercentPattern.FindStringSubmatch(trimmed); len(match) == 4 {
		pct, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			return DownloadProgress{}, false
		}
		percent := clampPercent(pct)
		total := parseSizeBytes(match[2], match[3])
		var downloaded int64
		if total > 0 {
			downloaded = int64(math.Round(float64(total) * math.Min(100, math.Max(0, pct)) / 100.0))
		}
		return DownloadProgress{
			Phase:      "downloading",
			Percent:    percent,
			Downloaded: downloaded,
			Total:      total,
		}, true
	}
	if match := ytdlpDownloadPercentOnlyPattern.FindStringSubmatch(trimmed); len(match) == 2 {
		pct, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			return DownloadProgress{}, false
		}
		return DownloadProgress{
			Phase:   "downloading",
			Percent: clampPercent(pct),
		}, true
	}
	for _, prefix := range []string{"[Merger]", "[ExtractAudio]", "[VideoConvertor]", "[FixupM4a]", "[FixupM3u8]"} {
		if strings.HasPrefix(trimmed, prefix) {
			return DownloadProgress{Phase: "processing", Percent: 100}, true
		}
	}
	return DownloadProgress{}, false
}

func isYTDLPDownloadProgressLine(line string) bool {
	return ytdlpDownloadPercentOnlyPattern.MatchString(strings.TrimSpace(line))
}

func clampPercent(value float64) int {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return -1
	}
	rounded := int(math.Round(value))
	if rounded < 0 {
		return 0
	}
	if rounded > 100 {
		return 100
	}
	return rounded
}

func parseSizeBytes(number, unit string) int64 {
	val, err := strconv.ParseFloat(number, 64)
	if err != nil || val <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0
	}
	var mult float64
	switch unit {
	case "B":
		mult = 1
	case "KB":
		mult = 1000
	case "KiB":
		mult = 1024
	case "MB":
		mult = 1000 * 1000
	case "MiB":
		mult = 1024 * 1024
	case "GB":
		mult = 1000 * 1000 * 1000
	case "GiB":
		mult = 1024 * 1024 * 1024
	default:
		return 0
	}
	return int64(math.Round(val * mult))
}

type progressReader struct {
	reader     io.Reader
	total      int64
	downloaded int64
	lastPct    int
	notify     func(DownloadProgress)
}

type progressReadCloser struct {
	*progressReader
	closer io.Closer
}

func (p *progressReadCloser) Close() error {
	return p.closer.Close()
}

func wrapProgressReadCloser(ctx context.Context, rc io.ReadCloser, total int64) io.ReadCloser {
	notify := downloadProgressCallback(ctx)
	if notify == nil || total <= 0 {
		return rc
	}
	return &progressReadCloser{
		progressReader: &progressReader{
			reader:  rc,
			total:   total,
			lastPct: -1,
			notify:  notify,
		},
		closer: rc,
	}
}

func wrapProgressReader(ctx context.Context, reader io.Reader, total int64) io.Reader {
	notify := downloadProgressCallback(ctx)
	if notify == nil || total <= 0 {
		return reader
	}
	return &progressReader{
		reader:  reader,
		total:   total,
		lastPct: -1,
		notify:  notify,
	}
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.reader.Read(buf)
	if n > 0 {
		p.downloaded += int64(n)
		pct := int((p.downloaded * 100) / p.total)
		if pct > 100 {
			pct = 100
		}
		if pct != p.lastPct {
			p.lastPct = pct
			p.notify(DownloadProgress{
				Phase:      "downloading",
				Percent:    pct,
				Downloaded: min(p.downloaded, p.total),
				Total:      p.total,
			})
		}
	}
	return n, err
}
