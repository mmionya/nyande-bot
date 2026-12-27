package bot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

var errAudioTooLarge = errors.New(resources.Get("telegram.audio.too_large"))

func (b *Bot) audioFileLimit() int64 {
	const telegramLimit = 50 * 1024 * 1024
	if b.cfg.MaxFileSize > 0 && b.cfg.MaxFileSize < telegramLimit {
		return b.cfg.MaxFileSize
	}
	return telegramLimit
}

func (b *Bot) convertMediaToAudio(ctx context.Context, data []byte, name string) ([]byte, error) {
	return b.convertMediaToAudioWithMetadata(ctx, data, name, "", "", "")
}

func (b *Bot) convertMediaToAudioWithMetadata(ctx context.Context, data []byte, name, title, performer, album string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := b.audioFileLimit()
	if int64(len(data)) > limit {
		return nil, errAudioTooLarge
	}
	tempDir, err := os.MkdirTemp("", "nyande-audio-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tempDir)

	input := filepath.Join(tempDir, "input"+safeExtension(name, ".bin"))
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return nil, err
	}

	execCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	output := filepath.Join(tempDir, "audio.mp3")
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", mediaInputFormats,
		"-i", input, "-map", "0:a:0", "-vn",
		"-c:a", "libmp3lame", "-b:a", "192k", "-ar", "44100", "-ac", "2",
		"-id3v2_version", "3",
	}
	if title != "" {
		args = append(args, "-metadata", "title="+title)
	}
	if performer != "" {
		args = append(args, "-metadata", "artist="+performer)
	}
	if album != "" {
		args = append(args, "-metadata", "album="+album)
	}
	args = append(args, "-fs", fmt.Sprint(limit+1), "-y", output)
	cmd := exec.CommandContext(execCtx, firstString(b.cfg.FFmpegPath, "ffmpeg"), args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if execCtx.Err() != nil {
			return nil, execCtx.Err()
		}
		return nil, fmt.Errorf(resources.Get("telegram.error.audio_conversion"), err, strings.TrimSpace(string(out)))
	}
	info, err := os.Stat(output)
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, errAudioTooLarge
	}
	return os.ReadFile(output)
}

func (b *Bot) audioCommand(ctx context.Context, message *telegram.Message) error {
	attachments, collectionErr := b.collectLLMAttachments(ctx, message)
	if err := b.sendAudio(ctx, message, attachments, collectionErr); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, sendErr := b.telegram.SendMessage(ctx, message.Chat.ID, err.Error(), message.MessageID, nil)
		return sendErr
	}
	return nil
}
