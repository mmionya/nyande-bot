package downloader

import (
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/music"
)

func TestIsSpotifyURL(t *testing.T) {
	supported := []string{
		"https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT",
		"https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT?si=abc123",
		"https://open.spotify.com/intl-ru/track/4cOdK2wGLETKBW3PvgPWqT",
		"https://open.spotify.com/embed/track/4cOdK2wGLETKBW3PvgPWqT",
		"https://play.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT",
		"https://spotify.link/abc123XYZ",
		"https://spoti.fi/3abcXYZ",
	}
	for _, raw := range supported {
		if !IsSpotifyURL(raw) || !Supported(raw) {
			t.Errorf("expected supported Spotify URL: %s", raw)
		}
	}

	unsupported := []string{
		"https://open.spotify.com/album/1234567890abcdef",
		"https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M",
		"https://open.spotify.com/artist/0gxyHStUsqpMadRV0Di1Qt",
		"https://open.spotify.com/",
		"https://spotify.link/",
		"https://example.com/track/4cOdK2wGLETKBW3PvgPWqT",
	}
	for _, raw := range unsupported {
		if IsSpotifyURL(raw) {
			t.Errorf("expected unsupported Spotify URL: %s", raw)
		}
	}
}

func TestParseSpotifyEmbedHTML(t *testing.T) {
	html := []byte(`<!doctype html><html><body><script id="__NEXT_DATA__" type="application/json">{
		"props":{"pageProps":{"state":{"data":{"entity":{
			"type":"track",
			"name":"Never Gonna Give You Up",
			"title":"Never Gonna Give You Up",
			"duration":213560,
			"artists":[{"name":"Rick Astley"},{"name":"Guest"}],
			"visualIdentity":{"image":[
				{"url":"https://image-cdn.spotifycdn.com/small.jpg","maxWidth":64,"maxHeight":64},
				{"url":"https://image-cdn.spotifycdn.com/large.jpg","maxWidth":640,"maxHeight":640},
				{"url":"https://image-cdn.spotifycdn.com/med.jpg","maxWidth":300,"maxHeight":300}
			]}
		}}}}}
	}</script></body></html>`)

	info, err := parseSpotifyEmbedHTML(html, "4cOdK2wGLETKBW3PvgPWqT")
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "Never Gonna Give You Up" {
		t.Fatalf("Title = %q", info.Title)
	}
	if info.Artist != "Rick Astley, Guest" {
		t.Fatalf("Artist = %q", info.Artist)
	}
	if info.Duration != 213560*time.Millisecond {
		t.Fatalf("Duration = %v", info.Duration)
	}
	if info.CoverURL != "https://image-cdn.spotifycdn.com/large.jpg" {
		t.Fatalf("CoverURL = %q", info.CoverURL)
	}
}

func TestPickBestSpotifyMatch(t *testing.T) {
	candidates := []music.Track{
		{Title: "Live stream", URL: "https://youtube.com/watch?v=live", Live: true, Duration: 214 * time.Second},
		{Title: "1 hour loop", URL: "https://youtube.com/watch?v=loop", Duration: time.Hour},
		{Title: "Short clip", URL: "https://youtube.com/watch?v=short", Duration: 45 * time.Second},
		{Title: "Exact match", URL: "https://music.youtube.com/watch?v=good", Duration: 214 * time.Second},
		{Title: "Extended remix", URL: "https://youtube.com/watch?v=remix", Duration: 320 * time.Second},
	}

	got, ok := pickBestSpotifyMatch(candidates, 213560*time.Millisecond)
	if !ok || got.URL != "https://music.youtube.com/watch?v=good" {
		t.Fatalf("unexpected match: ok=%t track=%+v", ok, got)
	}
}

func TestResolveMusicMetadataPreferFallback(t *testing.T) {
	meta := music.Metadata{
		Title:    "Rick Astley - Never Gonna Give You Up (Official 4K Video)",
		Uploader: "Rick Astley - Topic",
		Album:    "Whenever You Need Somebody",
		Duration: 214,
	}
	spTrack := music.Track{
		Title:  "Never Gonna Give You Up",
		Author: "Rick Astley",
	}

	title, performer, album, duration := resolveMusicMetadataWithPriority(meta, spTrack, true)
	if title != "Never Gonna Give You Up" || performer != "Rick Astley" || album != "Whenever You Need Somebody" || duration != 214 {
		t.Fatalf("unexpected metadata: title=%q performer=%q album=%q duration=%d", title, performer, album, duration)
	}
}
