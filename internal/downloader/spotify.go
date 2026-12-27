package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/music"
)

var (
	ErrSpotifyTrackOnly = errors.New("spotify: only single track links are supported")
	spotifyTrackPattern = regexp.MustCompile(`(?i)^/(?:intl-[a-z0-9-]+/|embed/)?track/([A-Za-z0-9]{10,32})(?:/|$)`)
	spotifyNextData     = regexp.MustCompile(`(?is)<script\s+id=["']__NEXT_DATA__["'][^>]*>(.*?)</script>`)
)

type spotifyTrackInfo struct {
	ID       string
	Title    string
	Artist   string
	CoverURL string
	Duration time.Duration
}

// IsSpotify reports whether value is a supported Spotify track or share link.
func IsSpotify(value *url.URL) bool {
	if value == nil {
		return false
	}
	host := value.Hostname()
	if hostMatches(host, "spotify.link", "spoti.fi") {
		return strings.Trim(value.Path, "/") != ""
	}
	if hostMatches(host, "open.spotify.com", "play.spotify.com") {
		return spotifyTrackPattern.MatchString(value.Path)
	}
	return false
}

// IsSpotifyURL reports whether raw parses as a supported Spotify track link.
func IsSpotifyURL(raw string) bool {
	parsed, err := normalizedURL(raw)
	if err != nil {
		return false
	}
	return IsSpotify(parsed)
}

func (d *Downloader) downloadSpotify(ctx context.Context, value *url.URL) (Result, error) {
	item, err := d.DownloadSpotifyTrack(ctx, value.String())
	if err != nil {
		return Result{}, err
	}
	return Result{Items: []Media{item}, Source: "spotify"}, nil
}

// DownloadSpotifyTrack resolves Spotify track metadata and downloads the
// matching audio from YouTube Music, tagged with Spotify's title, artist, and cover art.
func (d *Downloader) DownloadSpotifyTrack(ctx context.Context, rawURL string) (Media, error) {
	parsed, err := normalizedURL(rawURL)
	if err != nil {
		return Media{}, err
	}
	trackID, err := d.resolveSpotifyTrackID(ctx, parsed)
	if err != nil {
		return Media{}, err
	}
	info, err := d.fetchSpotifyTrack(ctx, trackID)
	if err != nil {
		return Media{}, err
	}
	if info.Duration > 30*time.Minute {
		return Media{}, ErrMusicTooLong
	}

	query := info.Title
	if info.Artist != "" {
		query = info.Artist + " - " + info.Title
	}
	candidates, err := d.SearchMusic(ctx, "ytm: "+query, 5)
	if err != nil || len(candidates) == 0 {
		if fallback, fallbackErr := d.SearchMusic(ctx, "yt: "+query+" audio", 5); fallbackErr == nil && len(fallback) > 0 {
			candidates = fallback
			err = nil
		}
	}
	if err != nil {
		return Media{}, fmt.Errorf("spotify audio search failed: %w", err)
	}
	matched, ok := pickBestSpotifyMatch(candidates, info.Duration)
	if !ok {
		return Media{}, errors.New("spotify: no matching audio track found")
	}
	matched.Title = firstNonEmpty(info.Title, matched.Title)
	matched.Author = firstNonEmpty(info.Artist, matched.Author)
	matched.ArtworkURL = firstNonEmpty(info.CoverURL, matched.ArtworkURL)
	if info.Duration > 0 {
		matched.Duration = info.Duration
	}
	return d.downloadMusic(ctx, matched, true)
}

func (d *Downloader) resolveSpotifyTrackID(ctx context.Context, value *url.URL) (string, error) {
	if match := spotifyTrackPattern.FindStringSubmatch(value.Path); len(match) == 2 {
		return match[1], nil
	}
	if !hostMatches(value.Hostname(), "spotify.link", "spoti.fi") {
		return "", ErrSpotifyTrackOnly
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, value.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", browserUserAgent)
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	finalURL := resp.Request.URL
	if finalURL == nil || !hostMatches(finalURL.Hostname(), "open.spotify.com", "play.spotify.com") {
		return "", ErrSpotifyTrackOnly
	}
	match := spotifyTrackPattern.FindStringSubmatch(finalURL.Path)
	if len(match) != 2 {
		return "", ErrSpotifyTrackOnly
	}
	return match[1], nil
}

func (d *Downloader) fetchSpotifyTrack(ctx context.Context, trackID string) (spotifyTrackInfo, error) {
	embedURL := "https://open.spotify.com/embed/track/" + url.PathEscape(trackID)
	info, embedErr := d.fetchSpotifyEmbed(ctx, embedURL, trackID)
	if embedErr == nil && info.Title != "" {
		return info, nil
	}
	oembedURL := "https://open.spotify.com/oembed?url=" + url.QueryEscape("https://open.spotify.com/track/"+trackID)
	oembedInfo, oembedErr := d.fetchSpotifyOEmbed(ctx, oembedURL, trackID)
	if oembedErr == nil && oembedInfo.Title != "" {
		return oembedInfo, nil
	}
	if embedErr != nil {
		return spotifyTrackInfo{}, fmt.Errorf("spotify metadata failed: %w", embedErr)
	}
	return spotifyTrackInfo{}, fmt.Errorf("spotify metadata failed: %w", oembedErr)
}

func (d *Downloader) fetchSpotifyEmbed(ctx context.Context, embedURL, trackID string) (spotifyTrackInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, embedURL, nil)
	if err != nil {
		return spotifyTrackInfo{}, err
	}
	req.Header.Set("User-Agent", browserUserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := d.client.Do(req)
	if err != nil {
		return spotifyTrackInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return spotifyTrackInfo{}, errors.New("spotify track not found (HTTP 404)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return spotifyTrackInfo{}, fmt.Errorf("spotify embed HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return spotifyTrackInfo{}, err
	}
	return parseSpotifyEmbedHTML(body, trackID)
}

func parseSpotifyEmbedHTML(body []byte, trackID string) (spotifyTrackInfo, error) {
	match := spotifyNextData.FindSubmatch(body)
	if len(match) != 2 {
		return spotifyTrackInfo{}, errors.New("spotify embed payload missing __NEXT_DATA__")
	}
	var payload struct {
		Props struct {
			PageProps struct {
				State struct {
					Data struct {
						Entity struct {
							Type     string `json:"type"`
							Name     string `json:"name"`
							Title    string `json:"title"`
							Duration int64  `json:"duration"`
							Artists  []struct {
								Name string `json:"name"`
							} `json:"artists"`
							VisualIdentity struct {
								Image []struct {
									URL       string `json:"url"`
									MaxHeight int    `json:"maxHeight"`
									MaxWidth  int    `json:"maxWidth"`
								} `json:"image"`
							} `json:"visualIdentity"`
						} `json:"entity"`
					} `json:"data"`
				} `json:"state"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if err := json.Unmarshal(match[1], &payload); err != nil {
		return spotifyTrackInfo{}, err
	}
	entity := payload.Props.PageProps.State.Data.Entity
	title := strings.TrimSpace(firstNonEmpty(entity.Title, entity.Name))
	if title == "" {
		return spotifyTrackInfo{}, errors.New("spotify embed missing track title")
	}
	artists := make([]string, 0, len(entity.Artists))
	for _, a := range entity.Artists {
		if name := strings.TrimSpace(a.Name); name != "" {
			artists = append(artists, name)
		}
	}
	coverURL := ""
	bestSize := -1
	for _, img := range entity.VisualIdentity.Image {
		if strings.TrimSpace(img.URL) == "" {
			continue
		}
		size := max(img.MaxWidth, img.MaxHeight)
		if size > bestSize {
			bestSize = size
			coverURL = strings.TrimSpace(img.URL)
		}
	}
	return spotifyTrackInfo{
		ID:       trackID,
		Title:    title,
		Artist:   strings.Join(artists, ", "),
		CoverURL: coverURL,
		Duration: time.Duration(entity.Duration) * time.Millisecond,
	}, nil
}

func (d *Downloader) fetchSpotifyOEmbed(ctx context.Context, oembedURL, trackID string) (spotifyTrackInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, oembedURL, nil)
	if err != nil {
		return spotifyTrackInfo{}, err
	}
	req.Header.Set("User-Agent", browserUserAgent)
	resp, err := d.client.Do(req)
	if err != nil {
		return spotifyTrackInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return spotifyTrackInfo{}, fmt.Errorf("spotify oembed HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Title        string `json:"title"`
		ThumbnailURL string `json:"thumbnail_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil {
		return spotifyTrackInfo{}, err
	}
	title := strings.TrimSpace(payload.Title)
	if title == "" {
		return spotifyTrackInfo{}, errors.New("spotify oembed missing title")
	}
	return spotifyTrackInfo{
		ID:       trackID,
		Title:    title,
		CoverURL: strings.TrimSpace(payload.ThumbnailURL),
	}, nil
}

func pickBestSpotifyMatch(candidates []music.Track, targetDuration time.Duration) (music.Track, bool) {
	var best music.Track
	bestFound := false
	bestDiff := time.Duration(math.MaxInt64)
	for _, candidate := range candidates {
		if candidate.Live || candidate.Duration > 30*time.Minute || strings.TrimSpace(candidate.URL) == "" {
			continue
		}
		if targetDuration <= 0 {
			return candidate, true
		}
		if candidate.Duration <= 0 {
			if !bestFound {
				best = candidate
				bestFound = true
			}
			continue
		}
		diff := candidate.Duration - targetDuration
		if diff < 0 {
			diff = -diff
		}
		if !bestFound || diff < bestDiff {
			best = candidate
			bestDiff = diff
			bestFound = true
		}
	}
	return best, bestFound
}
