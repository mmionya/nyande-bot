package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/resources"
)

type videoProbe struct {
	HasVideo    bool
	HasAudio    bool
	VideoCodec  string
	AudioCodec  string
	PixelFormat string
	FormatName  string
	Width       int
	Height      int
	Duration    int
}

var errVideoTooLarge = errors.New(resources.Get("telegram.video.too_large"))

func (b *Bot) videoFileLimit() int64 {
	const telegramLimit = 50 * 1024 * 1024
	if b.cfg.MaxFileSize > 0 && b.cfg.MaxFileSize < telegramLimit {
		return b.cfg.MaxFileSize
	}
	return telegramLimit
}

// Restrict input demuxers as well as protocols: downloaded bytes must never
// cause ffprobe/ffmpeg to follow playlist URLs or read playlist file references.
const mediaInputFormats = videoInputFormats + ",mp3,wav,aac,flac,aiff,amr,ape,ac3,eac3,wv,au"

const videoInputFormats = "mov,matroska,webm,gif,avi,mpegts,mpegvideo,mpeg,ogg,flv,apng,asf"

func (b *Bot) probeVideo(ctx context.Context, data []byte, name string) (videoProbe, error) {
	if err := ctx.Err(); err != nil {
		return videoProbe{}, err
	}
	if int64(len(data)) > b.videoFileLimit() {
		return videoProbe{}, errVideoTooLarge
	}
	directory, err := os.MkdirTemp("", "nyande-video-probe-*")
	if err != nil {
		return videoProbe{}, err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "input"+safeExtension(name, ".bin"))
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return videoProbe{}, err
	}
	return b.probeVideoFile(ctx, input)
}

func (b *Bot) probeVideoFile(ctx context.Context, input string) (videoProbe, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(probeCtx, firstString(b.cfg.FFprobePath, "ffprobe"),
		"-v", "error", "-protocol_whitelist", "file,pipe", "-format_whitelist", videoInputFormats,
		"-show_entries", "stream=codec_type,codec_name,pix_fmt,width,height,duration:stream_tags=rotate:stream_side_data=rotation:stream_disposition=attached_pic:format=format_name,duration",
		"-of", "json", input,
	)
	output, err := command.CombinedOutput()
	if err != nil {
		if probeCtx.Err() != nil {
			return videoProbe{}, probeCtx.Err()
		}
		return videoProbe{}, formatCommandError(resources.Get("telegram.error.video_probe"), err, output)
	}
	return parseVideoProbeJSON(output)
}

func formatCommandError(template string, err error, output []byte) error {
	detail := strings.TrimSpace(string(output))
	if detail == "" {
		trimmed := strings.TrimSuffix(template, ": %s")
		if trimmed != template {
			return fmt.Errorf(trimmed, err)
		}
	}
	return fmt.Errorf(template, err, detail)
}

func parseVideoProbeJSON(data []byte) (videoProbe, error) {
	var result struct {
		Streams []struct {
			CodecType   string `json:"codec_type"`
			CodecName   string `json:"codec_name"`
			PixelFormat string `json:"pix_fmt"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			Duration    string `json:"duration"`
			Tags        struct {
				Rotate string `json:"rotate"`
			} `json:"tags"`
			SideDataList []struct {
				Rotation *float64 `json:"rotation"`
			} `json:"side_data_list"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return videoProbe{}, fmt.Errorf(resources.Get("telegram.error.video_probe"), err, "")
	}
	info := videoProbe{FormatName: result.Format.Name}
	videoDuration := ""
	for _, stream := range result.Streams {
		switch stream.CodecType {
		case "video":
			if !info.HasVideo && stream.Disposition.AttachedPicture == 0 {
				info.HasVideo, info.VideoCodec, info.PixelFormat = true, stream.CodecName, stream.PixelFormat
				width, height := stream.Width, stream.Height
				if rot, ok := streamRotation(stream.SideDataList, stream.Tags.Rotate); ok {
					if int(math.Round(math.Abs(rot)))%180 == 90 {
						width, height = height, width
					}
				}
				info.Width, info.Height = width, height
				videoDuration = stream.Duration
			}
		case "audio":
			if !info.HasAudio {
				info.HasAudio, info.AudioCodec = true, stream.CodecName
			}
		}
	}
	info.Duration = parseRoundedSeconds(result.Format.Duration, videoDuration)
	return info, nil
}

func streamRotation(sideData []struct {
	Rotation *float64 `json:"rotation"`
}, tagRotate string) (float64, bool) {
	for _, entry := range sideData {
		if entry.Rotation != nil && !math.IsNaN(*entry.Rotation) && !math.IsInf(*entry.Rotation, 0) {
			return *entry.Rotation, true
		}
	}
	if raw := strings.TrimSpace(tagRotate); raw != "" {
		if rot, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(rot) && !math.IsInf(rot, 0) {
			return rot, true
		}
	}
	return 0, false
}

func parseRoundedSeconds(candidates ...string) int {
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(seconds) && !math.IsInf(seconds, 0) && seconds > 0 {
			return int(math.Round(seconds))
		}
	}
	return 0
}

// prepareVideoMP4 preserves the entire video and copies compatible streams.
// silent is used only for Telegram animations; ordinary video retains audio.
func (b *Bot) prepareVideoMP4(ctx context.Context, data []byte, name string, silent bool) ([]byte, error) {
	output, _, err := b.prepareVideoMP4WithInfo(ctx, data, name, silent)
	return output, err
}

func (b *Bot) prepareVideoMP4WithInfo(ctx context.Context, data []byte, name string, silent bool) ([]byte, videoProbe, error) {
	if err := ctx.Err(); err != nil {
		return nil, videoProbe{}, err
	}
	limit := b.videoFileLimit()
	if int64(len(data)) > limit {
		return nil, videoProbe{}, errVideoTooLarge
	}
	directory, err := os.MkdirTemp("", "nyande-video-*")
	if err != nil {
		return nil, videoProbe{}, err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "input"+safeExtension(name, ".bin"))
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return nil, videoProbe{}, err
	}
	info, err := b.probeVideoFile(ctx, input)
	if err != nil {
		return nil, videoProbe{}, err
	}
	if !info.HasVideo {
		return nil, videoProbe{}, errors.New(resources.Get("telegram.error.video_missing"))
	}
	// Already a silent H.264 MP4 animation: skip ffmpeg completely.
	if silent && !info.HasAudio && info.VideoCodec == "h264" && info.PixelFormat == "yuv420p" && strings.Contains(info.FormatName, "mp4") {
		return data, info, nil
	}
	output := filepath.Join(directory, "video.mp4")
	arguments := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", videoInputFormats,
		"-i", input, "-map", "0:V:0",
	}
	reencodeVideo := info.VideoCodec != "h264" || info.PixelFormat != "yuv420p"
	if !reencodeVideo {
		arguments = append(arguments, "-c:v", "copy")
	} else {
		arguments = append(arguments, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-threads", "1",
			"-pix_fmt", "yuv420p", "-vf", "pad=ceil(iw/2)*2:ceil(ih/2)*2")
	}
	if silent || !info.HasAudio {
		arguments = append(arguments, "-an")
	} else {
		arguments = append(arguments, "-map", "0:a:0")
		if info.AudioCodec == "aac" {
			arguments = append(arguments, "-c:a", "copy")
		} else {
			arguments = append(arguments, "-c:a", "aac", "-b:a", "192k")
		}
	}
	arguments = append(arguments, "-movflags", "+faststart", "-y", output)
	execCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(execCtx, firstString(b.cfg.FFmpegPath, "ffmpeg"), arguments...)
	type commandResult struct {
		output []byte
		err    error
	}
	done := make(chan commandResult, 1)
	go func() {
		output, err := command.CombinedOutput()
		done <- commandResult{output: output, err: err}
	}()
	// Do not use ffmpeg -fs: it can return success with a truncated video.
	// Cancel oversized output and reject it instead of delivering part of it.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if stat, err := os.Stat(output); err == nil && stat.Size() > limit {
				cancel()
				<-done
				return nil, videoProbe{}, errVideoTooLarge
			}
		case result := <-done:
			if result.err != nil {
				if execCtx.Err() != nil {
					return nil, videoProbe{}, execCtx.Err()
				}
				return nil, videoProbe{}, formatCommandError(resources.Get("telegram.error.video_conversion"), result.err, result.output)
			}
			if err := ctx.Err(); err != nil {
				return nil, videoProbe{}, err
			}
			stat, err := os.Stat(output)
			if err != nil {
				return nil, videoProbe{}, err
			}
			if stat.Size() > limit {
				return nil, videoProbe{}, errVideoTooLarge
			}
			converted, err := os.ReadFile(output)
			if err != nil {
				return nil, videoProbe{}, err
			}
			if reencodeVideo {
				info.Width += info.Width % 2
				info.Height += info.Height % 2
			}
			return converted, info, nil
		}
	}
}
