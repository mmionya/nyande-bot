package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/publichttp"
	"github.com/mmionya/nyande-bot/resources"
)

const fxTwitterAttemptTimeout = 10 * time.Second
const vxTwitterAttemptTimeout = 8 * time.Second

var twitterPathPattern = regexp.MustCompile(`(?i)^/([a-z0-9_]+|i/web)/status/([1-9][0-9]*)(?:/(?:photo|video)/[1-9][0-9]*)?/?$`)

type twitterTweet struct {
	ID     string          `json:"id"`
	Text   string          `json:"text"`
	Media  json.RawMessage `json:"media"`
	Author struct {
		Name       string `json:"name"`
		ScreenName string `json:"screen_name"`
	} `json:"author"`
}

type vxTwitterTweet struct {
	TweetID        string           `json:"tweetID"`
	Text           string           `json:"text"`
	UserName       string           `json:"user_name"`
	UserScreenName string           `json:"user_screen_name"`
	HasMedia       bool             `json:"hasMedia"`
	MediaURLs      []string         `json:"mediaURLs"`
	MediaExtended  []vxTwitterMedia `json:"media_extended"`
	Message        string           `json:"message"`
	Error          string           `json:"error"`
}

type vxTwitterMedia struct {
	URL  string `json:"url"`
	Type string `json:"type"`
}

type twitterMedia struct {
	URL  string `json:"url"`
	Type string `json:"type"`
}

type twitterPostMedia struct {
	urls     []twitterMedia
	declared bool
}

func twitterPostURL(value *url.URL) (canonical, id string, err error) {
	if !IsTwitter(value) || value.User != nil || value.Port() != "" {
		return "", "", errors.New(resources.Get("downloader.error.unsupported_twitter_x_post_url"))
	}
	match := twitterPathPattern.FindStringSubmatch(value.Path)
	if len(match) != 3 {
		return "", "", errors.New(resources.Get("downloader.error.unsupported_twitter_x_post_url"))
	}
	if _, err := strconv.ParseUint(match[2], 10, 64); err != nil {
		return "", "", errors.New(resources.Get("downloader.error.unsupported_twitter_x_post_url"))
	}
	user := match[1]
	if strings.EqualFold(user, "i/web") {
		user = "i"
	}
	return "https://x.com/" + user + "/status/" + match[2], match[2], nil
}

// TwitterPost fetches the post text and attribution without downloading media.
func (d *Downloader) TwitterPost(ctx context.Context, rawURL string) (Post, error) {
	value, err := normalizedURL(rawURL)
	if err != nil {
		return Post{}, err
	}
	canonical, id, err := twitterPostURL(value)
	if err != nil {
		return Post{}, err
	}
	attempts := max(1, d.cfg.RetryAttempts)
	for attempt := 1; attempt <= attempts; attempt++ {
		var post Post
		post, _, err = d.fetchTwitterPost(ctx, canonical, id)
		if err == nil {
			return post, nil
		}
		if ctx.Err() != nil {
			return Post{}, ctx.Err()
		}
		if !retryable(err) || attempt == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return Post{}, ctx.Err()
		case <-time.After(d.cfg.RetryDelay * time.Duration(attempt)):
		}
	}
	return Post{}, err
}

func (d *Downloader) fetchTwitterPost(ctx context.Context, canonical, id string) (Post, twitterPostMedia, error) {
	if err := ctx.Err(); err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	vxCtx, cancel := context.WithTimeout(ctx, vxTwitterAttemptTimeout)
	vxPost, vxMedia, vxErr := d.fetchVxTwitterPost(vxCtx, canonical, id)
	cancel()
	if vxErr == nil {
		return vxPost, vxMedia, nil
	}
	if ctx.Err() != nil {
		return Post{}, twitterPostMedia{}, ctx.Err()
	}
	if errors.Is(vxErr, publichttp.ErrUnsafeAddress) {
		return Post{}, twitterPostMedia{}, vxErr
	}
	log.Printf(resources.Get("downloader.log.twitter_fallback"), id, vxErr)
	fxCtx, fxCancel := context.WithTimeout(ctx, fxTwitterAttemptTimeout)
	fxPost, fxMedia, fxErr := d.fetchFxTwitterPost(fxCtx, canonical, id)
	fxCancel()
	if fxErr == nil {
		return fxPost, fxMedia, nil
	}
	if ctx.Err() != nil {
		return Post{}, twitterPostMedia{}, ctx.Err()
	}
	if errors.Is(fxErr, publichttp.ErrUnsafeAddress) {
		return Post{}, twitterPostMedia{}, fxErr
	}
	return Post{}, twitterPostMedia{}, errors.Join(vxErr, fxErr)
}

func (d *Downloader) fetchFxTwitterPost(ctx context.Context, canonical, id string) (Post, twitterPostMedia, error) {
	if err := ctx.Err(); err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.fxtwitter.com/status/"+id, nil)
	if err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	request.Header.Set("User-Agent", "nyande-bot/2.0")
	response, err := d.client.Do(request)
	if err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		msg := extractTwitterAPIErrorMessage(response.Body)
		base := fmt.Sprintf(resources.Get("downloader.error.fxtwitter_http"), response.StatusCode)
		if msg != "" {
			return Post{}, twitterPostMedia{}, fmt.Errorf("%s (%s)", base, msg)
		}
		return Post{}, twitterPostMedia{}, errors.New(base)
	}
	var payload struct {
		Code    int           `json:"code"`
		Message string        `json:"message"`
		Tweet   *twitterTweet `json:"tweet"`
	}
	if err := decodeLimitedJSON(response.Body, 2*1024*1024, &payload); err != nil {
		return Post{}, twitterPostMedia{}, fmt.Errorf(resources.Get("downloader.error.fxtwitter_invalid_json"), err)
	}
	if payload.Code != http.StatusOK {
		base := fmt.Sprintf(resources.Get("downloader.error.fxtwitter_http"), payload.Code)
		if msg := strings.TrimSpace(payload.Message); msg != "" {
			return Post{}, twitterPostMedia{}, fmt.Errorf("%s (%s)", base, msg)
		}
		return Post{}, twitterPostMedia{}, errors.New(base)
	}
	if payload.Tweet == nil || payload.Tweet.ID != id {
		return Post{}, twitterPostMedia{}, errors.New(resources.Get("twitter.error.invalid_json"))
	}
	urls, declared, err := twitterMediaURLs(payload.Tweet.Media)
	if err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	tweet := payload.Tweet
	author := strings.TrimSpace(tweet.Author.Name)
	if tweet.Author.ScreenName != "" {
		author = strings.TrimSpace(author + " (@" + tweet.Author.ScreenName + ")")
	}
	post := Post{
		Text:   strings.TrimSpace(html.UnescapeString(strings.ReplaceAll(tweet.Text, "\r\n", "\n"))),
		Author: cleanText(author),
		URL:    canonical,
	}
	return post, twitterPostMedia{urls: urls, declared: declared}, nil
}

func (d *Downloader) fetchVxTwitterPost(ctx context.Context, canonical, id string) (Post, twitterPostMedia, error) {
	if err := ctx.Err(); err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.vxtwitter.com/Twitter/status/"+id, nil)
	if err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	request.Header.Set("User-Agent", "nyande-bot/2.0")
	response, err := d.client.Do(request)
	if err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		msg := extractTwitterAPIErrorMessage(response.Body)
		base := fmt.Sprintf(resources.Get("downloader.error.vxtwitter_http"), response.StatusCode)
		if msg != "" {
			return Post{}, twitterPostMedia{}, fmt.Errorf("%s (%s)", base, msg)
		}
		return Post{}, twitterPostMedia{}, errors.New(base)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 2*1024*1024+1))
	if err != nil {
		return Post{}, twitterPostMedia{}, err
	}
	if len(raw) > 2*1024*1024 {
		return Post{}, twitterPostMedia{}, fmt.Errorf(resources.Get("downloader.error.vxtwitter_invalid_json"), errors.New("JSON response exceeds limit"))
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "<") {
		// VxTwitter returns an HTTP 200 HTML redirect page when a tweet cannot be fetched.
		return Post{}, twitterPostMedia{}, fmt.Errorf(resources.Get("downloader.error.vxtwitter_http"), http.StatusNotFound)
	}
	var payload vxTwitterTweet
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Post{}, twitterPostMedia{}, fmt.Errorf(resources.Get("downloader.error.vxtwitter_invalid_json"), err)
	}
	if payload.TweetID != id {
		if msg := firstNonEmpty(payload.Error, payload.Message); msg != "" {
			return Post{}, twitterPostMedia{}, fmt.Errorf("%s (%s)", fmt.Sprintf(resources.Get("downloader.error.vxtwitter_http"), http.StatusNotFound), msg)
		}
		return Post{}, twitterPostMedia{}, errors.New(resources.Get("twitter.error.invalid_json"))
	}
	author := strings.TrimSpace(payload.UserName)
	if payload.UserScreenName != "" {
		author = strings.TrimSpace(author + " (@" + payload.UserScreenName + ")")
	}
	post := Post{
		Text:   strings.TrimSpace(html.UnescapeString(strings.ReplaceAll(payload.Text, "\r\n", "\n"))),
		Author: cleanText(author),
		URL:    canonical,
	}
	urls, declared := vxTwitterMediaURLs(payload)
	return post, twitterPostMedia{urls: urls, declared: declared}, nil
}

func extractTwitterAPIErrorMessage(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, 64*1024))
	if err != nil || len(data) == 0 {
		return ""
	}
	var payload struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return ""
	}
	return firstNonEmpty(payload.Error, payload.Message)
}

func vxTwitterMediaURLs(payload vxTwitterTweet) ([]twitterMedia, bool) {
	declared := payload.HasMedia || len(payload.MediaExtended) > 0 || len(payload.MediaURLs) > 0
	if !declared {
		return nil, false
	}
	urls := make([]twitterMedia, 0, max(len(payload.MediaExtended), len(payload.MediaURLs)))
	indices := make(map[string]int)
	appendMedia := func(item twitterMedia) {
		if item.URL == "" {
			return
		}
		if index, exists := indices[item.URL]; exists {
			if urls[index].Type == "video" && item.Type == "animation" {
				urls[index].Type = "animation"
			}
			return
		}
		indices[item.URL] = len(urls)
		urls = append(urls, item)
	}
	for _, item := range payload.MediaExtended {
		switch strings.ToLower(strings.TrimSpace(item.Type)) {
		case "image", "photo":
			appendMedia(twitterMedia{URL: item.URL, Type: "photo"})
		case "video":
			appendMedia(twitterMedia{URL: item.URL, Type: "video"})
		case "gif", "animated_gif":
			appendMedia(twitterMedia{URL: item.URL, Type: "animation"})
		}
	}
	if len(urls) == 0 {
		for _, raw := range payload.MediaURLs {
			parsed, err := url.Parse(raw)
			if err != nil {
				continue
			}
			kind := kindFromExtension(parsed.Path)
			switch {
			case strings.Contains(parsed.Path, "/tweet_video/"):
				kind = "animation"
			case kind == "" && hostMatches(parsed.Hostname(), "pbs.twimg.com"):
				kind = "photo"
			case kind == "" && hostMatches(parsed.Hostname(), "video.twimg.com"):
				kind = "video"
			}
			if kind != "" {
				appendMedia(twitterMedia{URL: raw, Type: kind})
			}
		}
	}
	return urls, declared
}

func (d *Downloader) downloadTwitter(ctx context.Context, value *url.URL) (Result, error) {
	canonical, id, err := twitterPostURL(value)
	if err != nil {
		return Result{}, err
	}
	post, media, err := d.fetchTwitterPost(ctx, canonical, id)
	if err != nil {
		return Result{}, err
	}
	result := Result{Post: &post, Caption: formatMediaCaption(post.Text, post.Author), Source: "twitter"}
	if !media.declared {
		if post.Text == "" {
			return Result{}, errors.New(resources.Get("twitter.error.no_media"))
		}
		return result, nil
	}
	seen := map[string]bool{}
	for _, candidate := range media.urls {
		if seen[candidate.URL] {
			continue
		}
		seen[candidate.URL] = true
		parsed, err := url.Parse(candidate.URL)
		if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Port() != "" || !hostMatches(parsed.Hostname(), "twimg.com") {
			continue
		}
		fetchKind := candidate.Type
		if fetchKind == "animation" {
			// X serves animated GIFs as MP4, so retain video validation and compression.
			fetchKind = "video"
		}
		item, err := d.fetchMedia(ctx, parsed.String(), fetchKind)
		if err != nil {
			return Result{}, err
		}
		if candidate.Type == "animation" {
			item.Kind = "animation"
		}
		result.Items, err = d.appendMedia(result.Items, item)
		if err != nil {
			return Result{}, err
		}
		if len(result.Items) >= d.cfg.MaxMediaItems {
			break
		}
	}
	if len(result.Items) == 0 {
		return Result{}, errors.New(resources.Get("downloader.error.fxtwitter_returned_no_trusted_media"))
	}
	return result, nil
}

func twitterMediaURLs(raw json.RawMessage) ([]twitterMedia, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false, nil
	}
	var media struct {
		Videos []twitterMedia `json:"videos"`
		Photos []twitterMedia `json:"photos"`
		All    []twitterMedia `json:"all"`
	}
	if err := json.Unmarshal(raw, &media); err != nil {
		return nil, false, fmt.Errorf(resources.Get("downloader.error.fxtwitter_invalid_json"), err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false, fmt.Errorf(resources.Get("downloader.error.fxtwitter_invalid_json"), err)
	}
	declared := len(media.Videos)+len(media.Photos)+len(media.All) > 0
	for key, value := range fields {
		if key != "videos" && key != "photos" && key != "all" && string(value) != "null" {
			declared = true
		}
	}
	urls := make([]twitterMedia, 0, len(media.Videos)+len(media.Photos)+len(media.All))
	indices := make(map[string]int)
	appendMedia := func(item twitterMedia) {
		if index, exists := indices[item.URL]; exists {
			// The same URL can have a generic video type in one array and a GIF
			// type in another. Keep the more specific animation classification.
			if urls[index].Type == "video" && item.Type == "animation" {
				urls[index].Type = "animation"
			}
			return
		}
		indices[item.URL] = len(urls)
		urls = append(urls, item)
	}
	for _, video := range media.Videos {
		kind := "video"
		if video.Type == "gif" || video.Type == "animated_gif" {
			kind = "animation"
		}
		appendMedia(twitterMedia{URL: video.URL, Type: kind})
	}
	for _, photo := range media.Photos {
		appendMedia(twitterMedia{URL: photo.URL, Type: "photo"})
	}
	for _, item := range media.All {
		switch item.Type {
		case "photo", "video":
			appendMedia(item)
		case "gif", "animated_gif":
			appendMedia(twitterMedia{URL: item.URL, Type: "animation"})
		}
	}
	return urls, declared, nil
}
