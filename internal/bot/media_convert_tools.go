package bot

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mmionya/nyande-bot/internal/downloader"
	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func (b *Bot) roundTool(message *telegram.Message, attachments []cachedAttachment, attachmentErr error) llm.Tool {
	var mu sync.Mutex
	var outcome string
	return llm.Tool{
		Name:        "convert_to_round",
		Description: resources.Get("tool.convert_to_round.description"),
		Parameters: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		},
		Execute: func(ctx context.Context, _ map[string]string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if outcome != "" {
				return resources.Format("tool.convert_to_round.already_attempted", map[string]any{"outcome": outcome}), nil
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if err := b.sendRound(ctx, message, attachments, attachmentErr); err != nil {
				outcome = resources.Format("tool.convert_to_round.failed", map[string]any{"error": err.Error()})
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
			} else {
				outcome = resources.Get("tool.convert_to_round.sent")
			}
			return outcome, nil
		},
	}
}

func (b *Bot) voiceTool(message *telegram.Message, attachments []cachedAttachment, attachmentErr error) llm.Tool {
	var mu sync.Mutex
	var outcome string
	return llm.Tool{
		Name:        "convert_to_voice",
		Description: resources.Get("tool.convert_to_voice.description"),
		Parameters: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		},
		Execute: func(ctx context.Context, _ map[string]string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if outcome != "" {
				return resources.Format("tool.convert_to_voice.already_attempted", map[string]any{"outcome": outcome}), nil
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if err := b.sendVoice(ctx, message, attachments, attachmentErr); err != nil {
				outcome = resources.Format("tool.convert_to_voice.failed", map[string]any{"error": err.Error()})
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
			} else {
				outcome = resources.Get("tool.convert_to_voice.sent")
			}
			return outcome, nil
		},
	}
}

func (b *Bot) audioTool(message *telegram.Message, attachments []cachedAttachment, attachmentErr error) llm.Tool {
	var mu sync.Mutex
	var outcome string
	return llm.Tool{
		Name:        "convert_to_audio",
		Description: resources.Get("tool.convert_to_audio.description"),
		Parameters: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		},
		Execute: func(ctx context.Context, _ map[string]string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if outcome != "" {
				return resources.Format("tool.convert_to_audio.already_attempted", map[string]any{"outcome": outcome}), nil
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if err := b.sendAudio(ctx, message, attachments, attachmentErr); err != nil {
				outcome = resources.Format("tool.convert_to_audio.failed", map[string]any{"error": err.Error()})
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
			} else {
				outcome = resources.Get("tool.convert_to_audio.sent")
			}
			return outcome, nil
		},
	}
}

func (b *Bot) sendRound(ctx context.Context, message *telegram.Message, attachments []cachedAttachment, attachmentErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if attachmentErr != nil {
		logError(resources.Get("telegram.log_context.round_attachments"), attachmentErr)
	}
	var target *cachedAttachment
	for i := range attachments {
		if attachments[i].Kind == "video" || attachments[i].Kind == "animation" || attachments[i].Kind == "video_note" {
			target = &attachments[i]
			break
		}
	}
	if target == nil {
		if attachmentErr != nil && isFileTooBig(attachmentErr) {
			return errors.New(resources.Get("telegram.media.video_too_large"))
		}
		return errors.New(resources.Get("telegram.round.usage"))
	}
	roundData, err := convertVideoToRound(ctx, target.Data, target.Name, b.cfg.FFmpegPath)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf(resources.Get("telegram.round.convert_failed"), humanConversionError(err))
	}
	if _, err := b.telegram.SendVideoNote(ctx, message.Chat.ID, roundData, message.MessageID); err != nil {
		return fmt.Errorf(resources.Get("telegram.round.send_failed"), err)
	}
	return nil
}

func (b *Bot) sendVoice(ctx context.Context, message *telegram.Message, attachments []cachedAttachment, attachmentErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if attachmentErr != nil {
		logError(resources.Get("telegram.log_context.voice_attachments"), attachmentErr)
	}
	var target *cachedAttachment
	for i := range attachments {
		switch attachments[i].Kind {
		case "audio", "voice", "video", "animation", "video_note":
			target = &attachments[i]
		}
		if target != nil {
			break
		}
	}
	if target == nil {
		if attachmentErr != nil && isFileTooBig(attachmentErr) {
			return errors.New(resources.Get("telegram.media.attachment_too_large"))
		}
		return errors.New(resources.Get("telegram.voice.usage"))
	}
	voiceData, err := convertAudioToVoice(ctx, target.Data, target.Name, b.cfg.FFmpegPath)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf(resources.Get("telegram.voice.convert_failed"), humanConversionError(err))
	}
	if _, err := b.telegram.SendVoice(ctx, message.Chat.ID, voiceData, "", message.MessageID); err != nil {
		return fmt.Errorf(resources.Get("telegram.voice.send_failed"), err)
	}
	return nil
}

func (b *Bot) sendAudio(ctx context.Context, message *telegram.Message, attachments []cachedAttachment, attachmentErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if attachmentErr != nil {
		logError(resources.Get("telegram.log_context.audio_attachments"), attachmentErr)
	}
	var target *cachedAttachment
	for i := range attachments {
		switch attachments[i].Kind {
		case "audio", "voice", "video", "animation", "video_note":
			target = &attachments[i]
		}
		if target != nil {
			break
		}
	}
	if target == nil {
		if attachmentErr != nil {
			if isFileTooBig(attachmentErr) {
				return errors.New(resources.Get("telegram.media.attachment_too_large"))
			}
			return errors.New(resources.Get("telegram.media.download_failed"))
		}
		return errors.New(resources.Get("telegram.audio.usage"))
	}
	audio, err := b.convertMediaToAudioWithMetadata(ctx, target.Data, target.Name, target.Title, target.Performer, target.Album)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errAudioTooLarge) {
			return errAudioTooLarge
		}
		return fmt.Errorf(resources.Get("telegram.audio.convert_failed"), err)
	}
	uploadName := ""
	if target.Title != "" || target.Performer != "" {
		uploadName = downloader.MusicFilename(target.Performer, target.Title)
	} else {
		name := filepath.Base(strings.ReplaceAll(target.Name, "\\", "/"))
		stem := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
		if stem == "" || stem == "." || stem == ".." {
			stem = "audio"
		}
		uploadName = stem + ".mp3"
	}
	if _, err := b.telegram.SendUpload(ctx, message.Chat.ID, telegram.Upload{
		Kind:      "audio",
		Name:      uploadName,
		MIME:      "audio/mpeg",
		Data:      audio,
		Title:     target.Title,
		Performer: target.Performer,
		Duration:  target.Duration,
		Thumbnail: target.Thumbnail,
	}, message.MessageID); err != nil {
		return fmt.Errorf(resources.Get("telegram.audio.send_failed"), err)
	}
	return nil
}
