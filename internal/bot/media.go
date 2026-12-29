package bot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mmionya/nyande-bot/internal/documents"
	"github.com/mmionya/nyande-bot/internal/downloader"
	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/logutil"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func (b *Bot) handleMediaURL(ctx context.Context, message *telegram.Message, mediaURL string) error {
	_, err := b.downloadAndSendMedia(ctx, message, mediaURL)
	return err
}

// Return confirmed deliveries so application tools can report failures and
// partial sends accurately instead of treating a displayed error as success.
func (b *Bot) downloadAndSendMedia(ctx context.Context, message *telegram.Message, mediaURL string) ([]telegram.Message, error) {
	started := time.Now()
	log.Printf(resources.Get("telegram.log.download_started"), message.Chat.ID, userID(message), message.MessageID, logutil.URL(mediaURL))
	b.state.MediaTotal.Add(1)
	smileys := [...]string{":3", "<3", ">:3", ":3c", ";3", "^w^", "owo", "uwu"}
	statusFields := map[string]any{"smiley": smileys[rand.IntN(len(smileys))]}
	downloadingLabel := resources.Format("downloader.status.downloading", statusFields)
	processingLabel := resources.Format("downloader.status.processing", statusFields)
	catFact := b.nextDownloadCatFact(ctx, message.Chat.ID)
	status, err := b.telegram.SendMessage(ctx, message.Chat.ID, appendDownloadFact(downloadingLabel, catFact), message.MessageID, nil)
	if err != nil {
		log.Printf(resources.Get("telegram.log.media_status_failed"), message.Chat.ID, message.MessageID, time.Since(started).Milliseconds())
		return nil, err
	}
	downloadCtx, cancel := context.WithTimeout(ctx, 3*time.Minute+b.downloader.CompressionTimeout())
	defer cancel()

	queued := false
	releaseSlot, slotErr := b.acquireDownloadSlot(downloadCtx, func() {
		queued = true
		statusCtx, statusCancel := context.WithTimeout(downloadCtx, 3*time.Second)
		defer statusCancel()
		_ = b.telegram.EditMessageText(statusCtx, message.Chat.ID, status.MessageID,
			appendDownloadFact(resources.Format("downloader.status.queued", statusFields), catFact), nil)
	})
	if slotErr != nil {
		b.state.MediaErrors.Add(1)
		_ = b.telegram.EditMessageText(ctx, message.Chat.ID, status.MessageID,
			resources.Format("downloader.error.failed", map[string]any{"error": humanDownloadError(mediaURL, slotErr)}), nil)
		return nil, slotErr
	}
	if queued {
		statusCtx, statusCancel := context.WithTimeout(downloadCtx, 3*time.Second)
		_ = b.telegram.EditMessageText(statusCtx, message.Chat.ID, status.MessageID, appendDownloadFact(downloadingLabel, catFact), nil)
		statusCancel()
	}

	onProgress, pauseProgress, stopProgress := startDownloadProgressUpdaterWithFooter(
		downloadCtx,
		func(editCtx context.Context, text string) {
			_ = b.telegram.EditMessageText(editCtx, message.Chat.ID, status.MessageID, text, nil)
		},
		downloadingLabel,
		processingLabel,
		catFact,
	)
	downloadCtx = downloader.WithDownloadProgress(downloadCtx, onProgress)
	downloadCtx = downloader.WithVideoCompressionStatus(downloadCtx, func(statusCtx context.Context) {
		pauseProgress()
		statusCtx, cancel := context.WithTimeout(statusCtx, 5*time.Second)
		defer cancel()
		_ = b.telegram.EditMessageText(statusCtx, message.Chat.ID, status.MessageID, appendDownloadFact(resources.Get("downloader.status.compressing"), catFact), nil)
	})
	result, err := b.downloader.Download(downloadCtx, mediaURL)
	stopProgress()
	releaseSlot()
	if err == nil && len(result.Items) == 0 && (result.Post == nil || strings.TrimSpace(result.Post.Text) == "") {
		err = errors.New(resources.Get("telegram.error.download_empty"))
	}
	if err != nil {
		b.state.MediaErrors.Add(1)
		log.Printf(resources.Get("telegram.log.download_failed"), message.Chat.ID, message.MessageID, logutil.URL(mediaURL), time.Since(started).Milliseconds(), err)
		_ = b.telegram.EditMessageText(ctx, message.Chat.ID, status.MessageID,
			resources.Format("downloader.error.failed", map[string]any{"error": humanDownloadError(mediaURL, err)}), nil)
		return nil, err
	}
	log.Printf(resources.Get("telegram.log.download_completed"), message.Chat.ID, message.MessageID, result.Source, len(result.Items), time.Since(started).Milliseconds())
	for index, item := range result.Items {
		log.Printf(resources.Get("telegram.log.download_file"), message.Chat.ID, message.MessageID, index+1, item.Kind, item.Name, len(item.Data))
	}
	switch result.Source {
	case "tiktok":
		b.state.TikTokDownloads.Add(1)
	case "instagram":
		b.state.InstagramDownloads.Add(1)
	case "twitter":
		b.state.TwitterDownloads.Add(1)
	case "reddit":
		b.state.RedditDownloads.Add(1)
	case "youtube", "youtube_music":
		b.state.YouTubeDownloads.Add(1)
	case "xiaohongshu":
		b.state.XiaohongshuDownloads.Add(1)
	case "pinterest":
		b.state.PinterestDownloads.Add(1)
	}

	lock := b.state.ChatLock(message.Chat.ID)
	lock.Lock()
	defer lock.Unlock()
	sendStarted := time.Now()
	log.Printf(resources.Get("telegram.log.media_send_started"), message.Chat.ID, message.MessageID, len(result.Items))
	_ = b.telegram.EditMessageText(ctx, message.Chat.ID, status.MessageID, resources.Format("downloader.status.sending", statusFields), nil)
	sent, sendErr := b.sendDownloadedMedia(ctx, message, result)
	if sendErr != nil {
		b.state.MediaErrors.Add(1)
		log.Printf(resources.Get("telegram.log.media_send_failed"), message.Chat.ID, message.MessageID, len(sent), len(result.Items), time.Since(sendStarted).Milliseconds(), sendErr)
		_ = b.telegram.EditMessageText(ctx, message.Chat.ID, status.MessageID,
			resources.Get("downloader.error.telegram_send"), nil)
		return sent, sendErr
	}
	_ = b.telegram.DeleteMessage(ctx, message.Chat.ID, status.MessageID)
	log.Printf(resources.Get("telegram.log.media_sent"), message.Chat.ID, message.MessageID, len(sent), time.Since(sendStarted).Milliseconds(), time.Since(started).Milliseconds())
	return sent, nil
}

func (b *Bot) sendDownloadedMedia(ctx context.Context, message *telegram.Message, result downloader.Result) ([]telegram.Message, error) {
	if len(result.Items) == 0 && result.Post != nil {
		return b.sendTwitterTextPost(ctx, message, *result.Post)
	}
	uploads := make([]telegram.Upload, 0, len(result.Items))
	attachments := make([]cachedAttachment, len(result.Items))
	for index, item := range result.Items {
		attachments[index] = cachedAttachment{
			Kind:      item.Kind,
			Name:      item.Name,
			MIME:      item.MIME,
			Data:      item.Data,
			Thumbnail: item.Thumbnail,
			Title:     item.Title,
			Performer: item.Performer,
			Album:     item.Album,
			Duration:  item.Duration,
		}
		upload, err := b.downloadedUpload(ctx, item)
		if err != nil {
			return nil, err
		}
		if index == 0 {
			upload.Caption = result.Caption
		}
		uploads = append(uploads, upload)
	}
	var sent []telegram.Message
	for start := 0; start < len(uploads); {
		end := start + 1
		if uploads[start].Kind != "animation" && uploads[start].Kind != "audio" {
			for end < len(uploads) && end-start < 10 && uploads[end].Kind != "animation" && uploads[end].Kind != "audio" {
				end++
			}
		}
		chunk := uploads[start:end]
		canAlbum := len(chunk) >= 2
		if canAlbum {
			messages, err := b.telegram.SendMediaGroup(ctx, message.Chat.ID, chunk, message.MessageID)
			if err == nil {
				sent = append(sent, messages...)
				// Replies can arrive while later batches are still uploading.
				if b.media != nil {
					b.media.Put(message.Chat.ID, messages, attachments[start:end])
				}
				start = end
				continue
			}
			if !mediaUploadRejected(err) {
				return sent, err
			}
			log.Printf(resources.Get("telegram.log.album_fallback"), message.Chat.ID, message.MessageID, len(chunk), err)
		}
		upload := uploads[start]
		wasAnimation := upload.Kind == "animation"
		sentMessage, err := b.telegram.SendUpload(ctx, message.Chat.ID, upload, message.MessageID)
		if err != nil && wasAnimation && mediaUploadRejected(err) && strings.HasPrefix(upload.MIME, "video/") {
			upload.Kind = "video"
			sentMessage, err = b.telegram.SendUpload(ctx, message.Chat.ID, upload, message.MessageID)
		}
		if err != nil && upload.Kind != "document" && mediaUploadRejected(err) {
			upload.Kind = "document"
			sentMessage, err = b.telegram.SendUpload(ctx, message.Chat.ID, upload, message.MessageID)
		}
		if err != nil {
			return sent, err
		}
		sent = append(sent, sentMessage)
		if b.media != nil {
			b.media.Put(message.Chat.ID, []telegram.Message{sentMessage}, attachments[start:start+1])
		}
		start++
	}
	return sent, nil
}

func downloadErrorDiagnostic(full string) string {
	var errorLines []string
	var contextLines []string
	var nonWarningLines []string
	for _, rawLine := range strings.Split(full, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "warning:") || strings.Contains(trimmed, ": warning:") {
			continue
		}
		if idx := strings.Index(trimmed, "error: "); idx >= 0 {
			errorLines = append(errorLines, trimmed[idx+len("error: "):])
		} else if !strings.HasPrefix(trimmed, "yt-dlp failed:") && !strings.HasPrefix(trimmed, "[") {
			contextLines = append(contextLines, trimmed)
		}
		nonWarningLines = append(nonWarningLines, trimmed)
	}
	if len(errorLines) > 0 {
		return strings.Join(append(contextLines, errorLines...), "\n")
	}
	return strings.Join(nonWarningLines, "\n")
}

func humanDownloadError(rawURL string, err error) string {
	if errors.Is(err, downloader.ErrSpotifyTrackOnly) {
		return resources.Get("downloader.error.spotify_track_only")
	}
	if errors.Is(err, downloader.ErrYouTubeTooLong) {
		return resources.Get("downloader.error.youtube_too_long")
	}
	if errors.Is(err, downloader.ErrMusicTooLong) {
		return resources.Get("downloader.error.music_too_long")
	}
	if errors.Is(err, downloader.ErrMusicTooLarge) {
		return resources.Get("downloader.error.too_large")
	}
	if message := downloader.VideoCompressionMessage(err); message != "" {
		return message
	}
	if message := downloader.YouTubeErrorMessage(rawURL, err); message != "" {
		return message
	}
	full := strings.ToLower(err.Error())
	diag := downloadErrorDiagnostic(full)
	containsAny := func(haystack string, needles ...string) bool {
		for _, needle := range needles {
			if strings.Contains(haystack, needle) {
				return true
			}
		}
		return false
	}
	switch {
	case containsAny(full, "too large", "exceeds"):
		return resources.Get("downloader.error.too_large")
	case containsAny(full, "apify_token", "apify token"):
		return resources.Get("downloader.error.apify_missing")
	case containsAny(full, "traceback (most recent call last)", "modulenotfounderror", "executable file not found"):
		return resources.Get("downloader.error.downloader_internal")
	case containsAny(diag, "timeout", "deadline", "timed out"):
		return resources.Get("downloader.error.timeout")
	case containsAny(diag, "http error 429", "http 429", "too many requests", "rate-limited", "rate limit", "free api limit"):
		return resources.Get("downloader.error.rate_limit")
	case containsAny(diag, "account authentication is required", "login required", "sign in to",
		"requires authentication", "private post", "private account", "private video", "video is private",
		"protected tweet", "private_tweet", "private tweet", "login to view", "log in to view",
		"age-restricted", "only available for registered users"):
		return resources.Get("downloader.error.auth_required")
	case containsAny(diag, "http error 403", "http 403", "403: forbidden", "403: blocked", "access denied"):
		return resources.Get("downloader.error.forbidden")
	case containsAny(diag, "404", "not found", "has been deleted", "has been removed", "does not exist", "url parsing is failed"):
		return resources.Get("downloader.error.not_found")
	case containsAny(diag, "returned no media", "no downloadable media", "no valid media urls",
		"no trusted media", "no public pin data", "no public note data", "no public video url",
		"produced no supported media", "unsupported photo format"):
		return resources.Get("downloader.error.no_media")
	case containsAny(diag, "http error 500", "http error 502", "http error 503", "http error 504",
		"http 500", "http 502", "http 503", "http 504", "invalid response", "invalid json",
		"connection reset", "connection refused", "unexpected eof"):
		return resources.Get("downloader.error.upstream_unavailable")
	case strings.Contains(full, "instagram download failed"):
		return resources.Get("downloader.error.instagram_failed")
	default:
		return resources.Get("downloader.error.generic")
	}
}

func (b *Bot) handleLLM(ctx context.Context, message *telegram.Message) error {
	return b.handleLLMRequest(ctx, message, nil)
}

// Agent requests share attachment decoding and final-answer formatting with
// normal replies, but use an isolated tool set and their own task lifecycle.
func (b *Bot) handleLLMRequest(ctx context.Context, message *telegram.Message, agent *llm.AgentOptions) error {
	if b.llmDisabled(message.Chat.ID) || b.llm == nil || !b.llm.Enabled() {
		if agent != nil {
			return errors.New(resources.Get("bot.agent.disabled"))
		}
		return nil
	}
	text := strings.TrimSpace(message.ContentText())
	hasMedia := messageHasMedia(message)
	if text == "" && !hasMedia {
		return nil
	}
	if agent == nil && !message.IsPrivate() && !b.shouldHandleGroupLLM(message) {
		return nil
	}
	report := func(text string) error {
		if agent != nil {
			return errors.New(text)
		}
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, text, message.MessageID, nil)
		return err
	}

	stopTyping := make(chan struct{})
	typingCtx, cancelTyping := context.WithCancel(ctx)
	typingDone := make(chan struct{})
	go func() {
		defer close(typingDone)
		b.typingLoop(typingCtx, message.Chat.ID, stopTyping)
	}()
	defer func() {
		close(stopTyping)
		cancelTyping()
		<-typingDone
	}()

	attachments, err := b.collectLLMAttachments(ctx, message)
	if err != nil {
		log.Printf(resources.Get("telegram.log.media_collection_failed"), err)
		if hasDocument(message) {
			return report(resources.Get("documents.error.download"))
		}
		if source := llmMediaSource(message); source != nil && (source.Sticker != nil || source.Voice != nil || source.Audio != nil) {
			return report(resources.Get("telegram.media.download_failed"))
		}
	}
	images := make([]llm.Image, 0)
	transcripts := make([]string, 0)
	stickerContext := ""
	var docs []documents.Document
	for _, attachment := range attachments {
		switch attachment.Kind {
		case "sticker", "sticker_preview":
			if !b.cfg.LLMVision {
				return report(resources.Get("telegram.sticker.vision_disabled"))
			}
			frames, contextText, stickerErr := b.readSticker(ctx, attachment)
			if stickerErr != nil {
				log.Printf(resources.Get("telegram.log.sticker_failed"), stickerErr)
				return report(resources.Get("telegram.sticker.failed"))
			}
			images = append(images, frames...)
			stickerContext = contextText
		case "document":
			imageLimit := 0
			if b.cfg.LLMVision {
				imageLimit = 6
			}
			doc, docErr := documents.Read(ctx, attachment.Name, attachment.MIME, attachment.Data, imageLimit)
			if docErr != nil {
				return report(resources.Format("documents.error.read", map[string]any{"name": attachment.Name, "error": docErr}))
			}
			docs = append(docs, doc)
		case "photo":
			if b.cfg.LLMVision {
				images = append(images, llm.Image{MIME: attachment.MIME, Data: attachment.Data})
			}
		case "video", "animation", "video_note":
			if b.cfg.LLMVision {
				frames, frameErr := b.extractVideoFrames(ctx, attachment.Data, attachment.Name, b.cfg.LLMVideoFrames)
				if frameErr != nil {
					log.Printf(resources.Get("telegram.log.video_frames_failed"), frameErr)
				} else {
					images = append(images, frames...)
				}
			}
			if b.cfg.WhisperEnabled {
				transcript, transcriptErr := b.transcribe(ctx, attachment, true)
				if transcriptErr != nil {
					log.Printf(resources.Get("telegram.log.video_transcription_failed"), transcriptErr)
				} else if transcript != "" {
					transcripts = append(transcripts, transcript)
				}
			}
		case "audio", "voice":
			if !b.cfg.WhisperEnabled {
				return report(resources.Get("telegram.voice.disabled"))
			}
			transcript, transcriptErr := b.transcribe(ctx, attachment, false)
			if transcriptErr != nil {
				log.Printf(resources.Get("telegram.log.audio_transcription_failed"), transcriptErr)
				return report(resources.Get("telegram.voice.failed"))
			}
			transcripts = append(transcripts, transcript)
		}
	}
	if len(images) > 12 {
		images = images[:12]
	}
	if text == "" && len(images) == 0 && len(transcripts) == 0 && len(docs) == 0 {
		if err != nil && isFileTooBig(err) {
			return report(resources.Get("telegram.media.file_too_large"))
		}
		return nil
	}
	if err != nil && isFileTooBig(err) {
		text += resources.Get("telegram.prompt.media_too_large")
	}
	var mediaSpecs []string
	for _, att := range attachments {
		if att.Kind == "document" || att.Kind == "sticker" || att.Kind == "sticker_preview" {
			continue
		}
		if spec, err := inspectMedia(ctx, att, b.cfg.FFprobePath); err == nil && spec != "" {
			mediaSpecs = append(mediaSpecs, spec)
		}
	}
	if len(mediaSpecs) > 0 {
		text += resources.Format("telegram.prompt.media_specs", map[string]any{"specs": strings.Join(mediaSpecs, "\n\n")})
	}

	b.state.LLMCalls.Add(1)
	userName := ""
	if message.SenderChat != nil && strings.TrimSpace(message.SenderChat.Title) != "" {
		userName = strings.TrimSpace(message.SenderChat.Title)
	} else if message.From != nil {
		userName = message.From.FirstName
	}
	tools := []llm.Tool{b.downloadMediaTool(message), b.youtubeSearchTool(), b.triggerWordsTool(message), b.mentionAllTool(message), b.catFactTool(), b.translationTool(message), b.createFileTool(message), b.gifTool(message, attachments, err), b.videoTool(message, attachments, err), b.roundTool(message, attachments, err), b.voiceTool(message, attachments, err), b.audioTool(message, attachments, err), b.reactionTool(message)}
	tools = append(tools, b.llm.MediaSearchTools()...)
	tools = append(tools, b.memoryTools(message)...)
	tools = append(tools, b.chatlogTools(message)...)
	tools = append(tools, b.reminderTools(message)...)
	var stickerCheck func(string) string
	var stickerFlush func(context.Context, bool) error
	if agent == nil {
		var stickerTools []llm.Tool
		stickerTools, stickerCheck, stickerFlush = b.stickerTools(ctx, message)
		tools = append(tools, stickerTools...)
	}
	var memories []llm.Memory
	var chatMemories []llm.Memory
	if agent == nil {
		queryVec, embedModel := b.embedText(ctx, text)
		memories = b.recallMemoriesWithVec(ctx, message, text, queryVec, embedModel)
		chatMemories = b.recallChatMemoriesWithVec(ctx, message, text, queryVec, embedModel)
	} else {
		allowed := make([]llm.Tool, 0, 4)
		for _, tool := range tools {
			switch tool.Name {
			case "read_webpage", "create_file", "search_chat_messages", "get_recent_messages", "translate_text":
				execute := tool.Execute
				tool.Execute = func(ctx context.Context, arguments map[string]string) (string, error) {
					if err := ctx.Err(); err != nil {
						return "", err
					}
					if !b.agentOutputAllowed(message) {
						return "", context.Canceled
					}
					return execute(ctx, arguments)
				}
				allowed = append(allowed, tool)
			}
		}
		tools = allowed
	}
	var rpEndpoint *llm.EndpointOverride
	if agent == nil && b.rpEnabled(message.Chat.ID) {
		rpEndpoint = b.rpEndpoint()
	}
	answer, err := b.llm.Ask(ctx, llm.Request{
		ChatID: message.Chat.ID, UserName: userName, IsOwner: b.isBotOwner(message), Text: text,
		ReplyContext:   replyContext(message),
		StickerContext: stickerContext,
		Images:         images, Transcripts: transcripts, Memories: memories, ChatMemories: chatMemories, Tools: tools,
		CheckAnswer:    stickerCheck,
		Documents:      docs, Agent: agent, Endpoint: rpEndpoint,
	})
	if err != nil {
		b.state.LLMErrors.Add(1)
		log.Printf(resources.Get("telegram.log.llm_failed"), message.Chat.ID, err)
		if agent != nil {
			return err
		}
		replyText := resources.Format("llm.error.request_failed", map[string]any{"error": err})
		switch {
		case errors.Is(err, llm.ErrEndpointOffline):
			replyText = resources.Get("rp.error.offline")
		case errors.Is(err, llm.ErrNoModelLoaded):
			replyText = resources.Get("rp.error.no_model")
		}
		_, sendErr := b.telegram.SendMessage(ctx, message.Chat.ID, replyText, message.MessageID, nil)
		return sendErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if agent != nil && !b.agentOutputAllowed(message) {
		return context.Canceled
	}
	if err := b.sendLLMAnswer(ctx, message, answer); err != nil {
		return err
	}
	if stickerFlush != nil {
		_ = stickerFlush(ctx, true)
	}
	return nil
}

func (b *Bot) shouldHandleGroupLLM(message *telegram.Message) bool {
	reply := message.ReplyToMessage
	triggered := containsTriggerWord(message.ContentText(), b.triggerWords(message.Chat.ID))
	// Voice replies can contain a spoken request, including replies to media.
	// Sticker replies follow the same trigger rules as text replies.
	if message.Voice != nil && reply != nil && reply.From != nil && reply.From.ID == b.identity.ID {
		return true
	}
	if b.isQuoteCard(reply) || b.isBotMediaReply(reply) || (reply != nil && b.media != nil && b.media.Seen(message.Chat.ID, reply.MessageID)) {
		return triggered
	}
	if triggered {
		return true
	}
	addressed := b.isMentioned(message) || (reply != nil && reply.From != nil && reply.From.ID == b.identity.ID)
	return addressed
}

func (b *Bot) isBotMediaReply(reply *telegram.Message) bool {
	if reply == nil || reply.From == nil || b.identity.ID == 0 || reply.From.ID != b.identity.ID {
		return false
	}
	return reply.Video != nil ||
		reply.Animation != nil ||
		reply.VideoNote != nil ||
		reply.Audio != nil ||
		(len(reply.Photo) > 0 && reply.MediaGroupID != "")
}

func containsTriggerWord(text string, triggers []string) bool {
	text = strings.ToLower(text)
	for _, trigger := range triggers {
		trigger = strings.ToLower(strings.TrimSpace(trigger))
		if trigger == "" {
			continue
		}
		for offset := 0; offset < len(text); {
			index := strings.Index(text[offset:], trigger)
			if index < 0 {
				break
			}
			start := offset + index
			end := start + len(trigger)
			if triggerBoundaryBefore(text, start) && triggerBoundaryAfter(text, end) {
				return true
			}
			offset = start + 1
		}
	}
	return false
}

func triggerBoundaryBefore(text string, index int) bool {
	if index == 0 {
		return true
	}
	character, _ := utf8.DecodeLastRuneInString(text[:index])
	return !isTriggerWordCharacter(character)
}

func triggerBoundaryAfter(text string, index int) bool {
	if index == len(text) {
		return true
	}
	character, _ := utf8.DecodeRuneInString(text[index:])
	return !isTriggerWordCharacter(character)
}

func isTriggerWordCharacter(character rune) bool {
	return unicode.IsLetter(character) || unicode.IsNumber(character) || character == '_'
}

func (b *Bot) collectLLMAttachments(ctx context.Context, message *telegram.Message) ([]cachedAttachment, error) {
	if !messageHasMedia(message) && message.ReplyToMessage != nil {
		if b.media != nil {
			if cached := b.media.Get(message.Chat.ID, message.ReplyToMessage.MessageID); len(cached) > 0 {
				return cached, nil
			}
		}
		message = message.ReplyToMessage
	}
	if !messageHasMedia(message) {
		return nil, nil
	}
	if message.Sticker != nil {
		return b.collectSticker(ctx, message.Sticker)
	}
	var descriptors []struct {
		kind     string
		name     string
		mime     string
		fileID   string
		fileSize int64
	}
	if len(message.Photo) > 0 {
		photo := message.Photo[len(message.Photo)-1]
		descriptors = append(descriptors, struct {
			kind     string
			name     string
			mime     string
			fileID   string
			fileSize int64
		}{"photo", "photo.jpg", "image/jpeg", photo.FileID, photo.FileSize})
	}
	if message.Video != nil {
		descriptors = append(descriptors, struct {
			kind     string
			name     string
			mime     string
			fileID   string
			fileSize int64
		}{"video", firstString(message.Video.FileName, "video.mp4"), firstString(message.Video.MimeType, "video/mp4"), message.Video.FileID, message.Video.FileSize})
	}
	if message.Animation != nil {
		descriptors = append(descriptors, struct {
			kind     string
			name     string
			mime     string
			fileID   string
			fileSize int64
		}{"animation", firstString(message.Animation.FileName, "animation.mp4"), firstString(message.Animation.MimeType, "video/mp4"), message.Animation.FileID, message.Animation.FileSize})
	}
	if message.Voice != nil {
		descriptors = append(descriptors, struct {
			kind     string
			name     string
			mime     string
			fileID   string
			fileSize int64
		}{"voice", "voice.ogg", firstString(message.Voice.MimeType, "audio/ogg"), message.Voice.FileID, message.Voice.FileSize})
	}
	if message.Audio != nil {
		descriptors = append(descriptors, struct {
			kind     string
			name     string
			mime     string
			fileID   string
			fileSize int64
		}{"audio", firstString(message.Audio.FileName, "audio.mp3"), firstString(message.Audio.MimeType, "audio/mpeg"), message.Audio.FileID, message.Audio.FileSize})
	}
	if message.VideoNote != nil {
		descriptors = append(descriptors, struct {
			kind     string
			name     string
			mime     string
			fileID   string
			fileSize int64
		}{"video_note", "video_note.mp4", "video/mp4", message.VideoNote.FileID, message.VideoNote.FileSize})
	}
	if message.Document != nil {
		mime := strings.ToLower(firstString(message.Document.MimeType, "application/octet-stream"))
		kind := ""
		switch {
		case documents.Supported(message.Document.FileName, mime):
			kind = "document"
		case strings.HasPrefix(mime, "image/"):
			kind = "photo"
		case strings.HasPrefix(mime, "video/"):
			kind = "video"
		case strings.HasPrefix(mime, "audio/"):
			kind = "audio"
		}
		if kind != "" {
			descriptors = append(descriptors, struct {
				kind     string
				name     string
				mime     string
				fileID   string
				fileSize int64
			}{kind, firstString(message.Document.FileName, "document.bin"), mime, message.Document.FileID, message.Document.FileSize})
		}
	}
	attachments := make([]cachedAttachment, 0, len(descriptors))
	var combined error
	for _, descriptor := range descriptors {
		if descriptor.fileSize > 20*1024*1024 {
			combined = errors.Join(combined, fmt.Errorf(resources.Get("telegram.error.media_too_large"), descriptor.name, formatFileSize(descriptor.fileSize)))
			continue
		}
		maxSize := b.cfg.MaxFileSize
		if (descriptor.kind == "document" || descriptor.kind == "voice" || descriptor.kind == "audio") && (maxSize <= 0 || maxSize > documents.MaxFileSize) {
			maxSize = documents.MaxFileSize
		}
		data, filePath, err := b.telegram.DownloadFile(ctx, descriptor.fileID, maxSize)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "file is too big") {
				err = fmt.Errorf(resources.Get("telegram.error.download_too_large"), descriptor.name, err)
			}
			combined = errors.Join(combined, err)
			continue
		}
		name := descriptor.name
		if name == "" && filePath != "" {
			name = filepath.Base(filePath)
		}
		attachments = append(attachments, cachedAttachment{
			Kind: descriptor.kind, Name: name, MIME: descriptor.mime, Data: data,
		})
	}
	return attachments, combined
}

func messageHasMedia(message *telegram.Message) bool {
	if message == nil {
		return false
	}
	if len(message.Photo) > 0 || message.Video != nil || message.Animation != nil || message.Sticker != nil ||
		message.Audio != nil || message.Voice != nil || message.VideoNote != nil {
		return true
	}
	if message.Document != nil {
		mime := strings.ToLower(message.Document.MimeType)
		return documents.Supported(message.Document.FileName, mime) || strings.HasPrefix(mime, "image/") || strings.HasPrefix(mime, "video/") || strings.HasPrefix(mime, "audio/")
	}
	return false
}

func llmMediaSource(message *telegram.Message) *telegram.Message {
	if message != nil && !messageHasMedia(message) && message.ReplyToMessage != nil {
		return message.ReplyToMessage
	}
	return message
}

func hasDocument(message *telegram.Message) bool {
	if message == nil {
		return false
	}
	if !messageHasMedia(message) {
		message = message.ReplyToMessage
	}
	return message != nil && message.Document != nil && documents.Supported(message.Document.FileName, message.Document.MimeType)
}

func (b *Bot) isMentioned(message *telegram.Message) bool {
	expected := "@" + strings.ToLower(b.identity.Username)
	text := message.ContentText()
	for _, entity := range message.ContentEntities() {
		if entity.Type == "mention" && strings.ToLower(sliceUTF16(text, entity.Offset, entity.Length)) == expected {
			return true
		}
	}
	return false
}

func (b *Bot) typingLoop(ctx context.Context, chatID int64, stop <-chan struct{}) {
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	_ = b.telegram.SendChatAction(ctx, chatID, "typing")
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			_ = b.telegram.SendChatAction(ctx, chatID, "typing")
		}
	}
}

func (b *Bot) extractVideoFrames(ctx context.Context, data []byte, name string, count int) ([]llm.Image, error) {
	return b.extractVideoFramesWithFormat(ctx, data, name, count, false)
}

func (b *Bot) extractVideoFramesWithFormat(ctx context.Context, data []byte, name string, count int, sticker bool) ([]llm.Image, error) {
	directory, err := os.MkdirTemp("", "nyande-frames-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "input"+safeExtension(name, ".mp4"))
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return nil, err
	}
	probe := exec.CommandContext(ctx, firstString(b.cfg.FFprobePath, "ffprobe"), "-v", "error", "-protocol_whitelist", "file,pipe", "-format_whitelist", videoInputFormats, "-show_entries", "format=duration", "-of", "default=nw=1:nk=1", input)
	probeOutput, err := probe.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf(resources.Get("telegram.error.ffprobe_failed"), err, strings.TrimSpace(string(probeOutput)))
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(probeOutput)), 64)
	if err != nil || duration <= 0 {
		return nil, errors.New(resources.Get("telegram.error.video_duration"))
	}
	frames := make([]llm.Image, 0, count)
	for index := 0; index < count; index++ {
		position := duration * float64(index+1) / float64(count+1)
		extension, mimeType := ".jpg", "image/jpeg"
		if sticker {
			extension, mimeType = ".png", "image/png"
		}
		output := filepath.Join(directory, fmt.Sprintf("frame-%02d%s", index, extension))
		arguments := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-ss", fmt.Sprintf("%.3f", position)}
		if sticker {
			arguments = append(arguments, "-c:v", "libvpx-vp9")
		}
		arguments = append(arguments, "-protocol_whitelist", "file,pipe", "-format_whitelist", videoInputFormats, "-i", input, "-frames:v", "1", "-vf", `scale=min(1280\,iw):-2`, "-q:v", "3", "-y", output)
		command := exec.CommandContext(ctx, firstString(b.cfg.FFmpegPath, "ffmpeg"), arguments...)
		commandOutput, commandErr := command.CombinedOutput()
		if commandErr != nil {
			log.Printf(resources.Get("telegram.log.frame_failed"), index, commandErr, strings.TrimSpace(string(commandOutput)))
			continue
		}
		frame, readErr := os.ReadFile(output)
		if readErr == nil {
			frames = append(frames, llm.Image{MIME: mimeType, Data: frame})
		}
	}
	if len(frames) == 0 {
		return nil, errors.New(resources.Get("telegram.error.video_frames_empty"))
	}
	return frames, nil
}

func (b *Bot) transcribe(ctx context.Context, attachment cachedAttachment, _ bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	directory, err := os.MkdirTemp("", "nyande-whisper-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "input"+safeExtension(attachment.Name, extensionForMIME(attachment.MIME)))
	if err := os.WriteFile(input, attachment.Data, 0o600); err != nil {
		return "", err
	}
	// Normalize every input before Whisper: its own decoder must never receive
	// an untrusted playlist masquerading as an audio attachment.
	{
		const maxAudioBytes = 100 << 20
		audio := filepath.Join(directory, "audio.wav")
		command := exec.CommandContext(ctx, firstString(b.cfg.FFmpegPath, "ffmpeg"), "-hide_banner", "-loglevel", "error", "-nostdin",
			"-protocol_whitelist", "file,pipe", "-format_whitelist", mediaInputFormats,
			"-i", input, "-vn", "-ac", "1", "-ar", "16000", "-fs", strconv.Itoa(maxAudioBytes+1), "-y", audio)
		output, err := command.CombinedOutput()
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf(resources.Get("telegram.error.audio_extraction"), err, strings.TrimSpace(string(output)))
		}
		info, err := os.Stat(audio)
		if err != nil {
			return "", err
		}
		if info.Size() > maxAudioBytes {
			return "", errors.New("normalized audio exceeds 100 MiB")
		}
		input = audio
	}
	arguments := []string{input, "--model", firstString(b.cfg.WhisperModel, "base"), "--output_dir", directory,
		"--output_format", "txt", "--task", "transcribe", "--fp16", "False", "--verbose", "False"}
	if language := strings.TrimSpace(b.cfg.WhisperLanguage); language != "" && !strings.EqualFold(language, "auto") {
		arguments = append(arguments, "--language", language)
	}
	command := exec.CommandContext(ctx, firstString(b.cfg.WhisperPath, "whisper"), arguments...)
	// Whisper may print recognized speech. Do not retain or log that output.
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf(resources.Get("telegram.error.whisper_failed"), err, "")
	}
	textFiles, _ := filepath.Glob(filepath.Join(directory, "*.txt"))
	if len(textFiles) == 0 {
		return "", errors.New(resources.Get("telegram.error.transcript_empty"))
	}
	transcript, err := os.ReadFile(textFiles[0])
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(transcript))
	if text == "" {
		return "", errors.New(resources.Get("telegram.error.transcript_empty"))
	}
	return text, nil
}

func safeExtension(name, fallback string) string {
	extension := strings.ToLower(filepath.Ext(name))
	if len(extension) < 2 || len(extension) > 8 {
		return fallback
	}
	for _, character := range extension[1:] {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') {
			return fallback
		}
	}
	return extension
}

func extensionForMIME(mimeType string) string {
	extensions, _ := mime.ExtensionsByType(strings.Split(mimeType, ";")[0])
	if len(extensions) > 0 {
		return extensions[0]
	}
	switch {
	case strings.HasPrefix(mimeType, "audio/"):
		return ".ogg"
	case strings.HasPrefix(mimeType, "video/"):
		return ".mp4"
	default:
		return ".bin"
	}
}

func firstString(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}
