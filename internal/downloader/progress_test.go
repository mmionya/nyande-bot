package downloader

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestParseYTDLPProgressLine(t *testing.T) {
	t.Run("percent and total MiB", func(t *testing.T) {
		p, ok := parseYTDLPProgressLine("[download]  42.5% of   20.00MiB at  3.21MiB/s ETA 00:04")
		if !ok || p.Phase != "downloading" || p.Percent != 43 || p.Total != 20*1024*1024 || p.Downloaded == 0 {
			t.Fatalf("unexpected progress: %+v ok=%v", p, ok)
		}
	})
	t.Run("estimated total with tilde", func(t *testing.T) {
		p, ok := parseYTDLPProgressLine("[download]  75.0% of ~  10.00MiB at  2.00MiB/s")
		if !ok || p.Phase != "downloading" || p.Percent != 75 || p.Total != 10*1024*1024 {
			t.Fatalf("unexpected progress: %+v ok=%v", p, ok)
		}
	})
	t.Run("percent without size", func(t *testing.T) {
		p, ok := parseYTDLPProgressLine("[download] 100% in 00:05")
		if !ok || p.Phase != "downloading" || p.Percent != 100 || p.Total != 0 {
			t.Fatalf("unexpected progress: %+v ok=%v", p, ok)
		}
	})
	t.Run("processing phases", func(t *testing.T) {
		for _, line := range []string{
			`[Merger] Merging formats into "clip.mp4"`,
			`[ExtractAudio] Destination: track.mp3`,
			`[VideoConvertor] Converting video`,
		} {
			p, ok := parseYTDLPProgressLine(line)
			if !ok || p.Phase != "processing" || p.Percent != 100 {
				t.Fatalf("line=%q got %+v ok=%v", line, p, ok)
			}
		}
	})
	t.Run("ignores unrelated lines", func(t *testing.T) {
		if _, ok := parseYTDLPProgressLine("[youtube] abc: Downloading webpage"); ok {
			t.Fatal("unrelated line parsed as progress")
		}
	})
}

func TestProgressReaderReportsIncrementalPercentages(t *testing.T) {
	var updates []DownloadProgress
	ctx := WithDownloadProgress(context.Background(), func(p DownloadProgress) {
		updates = append(updates, p)
	})
	src := strings.NewReader(strings.Repeat("a", 100))
	wrapped := wrapProgressReader(ctx, src, 100)
	buf := make([]byte, 25)
	for {
		_, err := wrapped.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(updates) != 4 || updates[0].Percent != 25 || updates[3].Percent != 100 || updates[3].Total != 100 {
		t.Fatalf("unexpected progress updates: %+v", updates)
	}
}
