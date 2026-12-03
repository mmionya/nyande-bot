package bot

import (
	"context"
	"crypto/rand"
	"log"
	"math/big"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const maxCatalogEmojisPerPack = 40

type loadedStickerSet struct {
	name     string
	title    string
	stickers []telegram.Sticker
}

func (b *Bot) stickerTools(ctx context.Context, message *telegram.Message) []llm.Tool {
	if b == nil || message == nil {
		return nil
	}
	packNames := b.effectiveStickerPacks(message.Chat.ID)
	if len(packNames) == 0 {
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	loaded := make([]loadedStickerSet, 0, len(packNames))
	canonicalNames := make([]string, 0, len(packNames))
	for _, name := range packNames {
		set, err := b.getStickerSetCached(fetchCtx, name)
		if err != nil {
			log.Printf(resources.Get("telegram.log.sticker_set_failed"), name, err)
			continue
		}
		stickers, ok := filterRegularStickers(set)
		if !ok || len(stickers) == 0 {
			continue
		}
		canonical := set.Name
		if canonical == "" {
			canonical = name
		}
		loaded = append(loaded, loadedStickerSet{
			name:     canonical,
			title:    set.Title,
			stickers: stickers,
		})
		canonicalNames = append(canonicalNames, canonical)
	}
	if len(loaded) == 0 {
		return nil
	}

	catalog := formatStickerCatalog(loaded)
	chatID, messageID, replyID := message.Chat.ID, message.MessageID, 0
	targets := []string{"current"}
	if reply := message.ReplyToMessage; reply != nil && (reply.Chat.ID == 0 || reply.Chat.ID == chatID) && reply.MessageID > 0 {
		replyID = reply.MessageID
		targets = append(targets, "reply")
	}

	var mu sync.Mutex
	var outcome string
	return []llm.Tool{{
		Name:        "send_sticker",
		Description: resources.Format("tool.send_sticker.description", map[string]any{"catalog": catalog}),
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"pack": map[string]any{
					"type":        "string",
					"enum":        canonicalNames,
					"description": resources.Get("tool.send_sticker.pack_description"),
				},
				"emoji": map[string]any{
					"type":        "string",
					"description": resources.Get("tool.send_sticker.emoji_description"),
				},
				"target": map[string]any{
					"type":        "string",
					"enum":        targets,
					"description": resources.Get("tool.send_sticker.target_description"),
				},
			},
		},
		Execute: func(ctx context.Context, args map[string]string) (string, error) {
			for key := range args {
				if key != "pack" && key != "emoji" && key != "target" {
					return resources.Get("tool.send_sticker.invalid"), nil
				}
			}
			target := strings.TrimSpace(args["target"])
			if target == "" {
				target = "current"
			}
			if target != "current" && (target != "reply" || replyID <= 0) {
				return resources.Get("tool.send_sticker.invalid"), nil
			}
			packArg := strings.TrimSpace(args["pack"])
			emojiArg := strings.TrimSpace(args["emoji"])
			if packArg == "" && emojiArg == "" {
				return resources.Get("tool.send_sticker.invalid"), nil
			}

			var chosenSet *loadedStickerSet
			if packArg != "" {
				for index := range loaded {
					if strings.EqualFold(loaded[index].name, packArg) {
						chosenSet = &loaded[index]
						break
					}
				}
				if chosenSet == nil {
					return resources.Format("tool.send_sticker.invalid_pack", map[string]any{
						"pack":  packArg,
						"packs": strings.Join(canonicalNames, ", "),
					}), nil
				}
			}

			candidates := selectStickerCandidates(loaded, chosenSet, emojiArg)
			if len(candidates) == 0 {
				var available []string
				if chosenSet != nil {
					available = uniqueStickerEmojis(chosenSet.stickers, maxCatalogEmojisPerPack)
				} else {
					for _, set := range loaded {
						available = append(available, uniqueStickerEmojis(set.stickers, maxCatalogEmojisPerPack)...)
					}
				}
				return resources.Format("tool.send_sticker.no_match", map[string]any{
					"emojis": strings.Join(available, " "),
				}), nil
			}

			mu.Lock()
			defer mu.Unlock()
			if outcome != "" {
				return resources.Format("tool.send_sticker.already_attempted", map[string]any{"outcome": outcome}), nil
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			chosen := candidates[randomIndex(len(candidates))]
			targetID := messageID
			if target == "reply" {
				targetID = replyID
			}
			sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if _, err := b.telegram.SendSticker(sendCtx, chatID, chosen.FileID, targetID); err != nil {
				outcome = resources.Format("tool.send_sticker.failed", map[string]any{"error": err.Error()})
			} else {
				emojiLabel := chosen.Emoji
				if emojiLabel == "" {
					emojiLabel = "-"
				}
				outcome = resources.Format("tool.send_sticker.sent", map[string]any{"emoji": emojiLabel, "target": target})
			}
			return outcome, nil
		},
	}}
}

func selectStickerCandidates(loaded []loadedStickerSet, chosenSet *loadedStickerSet, emoji string) []telegram.Sticker {
	sets := loaded
	if chosenSet != nil {
		sets = []loadedStickerSet{*chosenSet}
	}
	normQuery := normalizeStickerEmoji(emoji)
	if normQuery == "" {
		var all []telegram.Sticker
		for _, set := range sets {
			all = append(all, set.stickers...)
		}
		return all
	}
	var exact []telegram.Sticker
	var partial []telegram.Sticker
	for _, set := range sets {
		for _, sticker := range set.stickers {
			normSticker := normalizeStickerEmoji(sticker.Emoji)
			if normSticker == "" {
				continue
			}
			if normSticker == normQuery {
				exact = append(exact, sticker)
			} else if strings.Contains(normSticker, normQuery) || strings.Contains(normQuery, normSticker) {
				partial = append(partial, sticker)
			}
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return partial
}

func normalizeStickerEmoji(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), "\ufe0f", "")
}

func uniqueStickerEmojis(stickers []telegram.Sticker, limit int) []string {
	seen := make(map[string]struct{}, len(stickers))
	out := make([]string, 0, min(limit, len(stickers)))
	for _, sticker := range stickers {
		trimmed := strings.TrimSpace(sticker.Emoji)
		norm := normalizeStickerEmoji(trimmed)
		if norm == "" {
			continue
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, trimmed)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func sanitizeStickerTitle(title string) string {
	var cleaned strings.Builder
	cleaned.Grow(len(title))
	prevSpace := false
	for _, r := range title {
		if unicode.IsControl(r) || r == '<' || r == '>' || r == '`' || r == '"' || r == '\'' {
			r = ' '
		}
		if unicode.IsSpace(r) {
			if prevSpace {
				continue
			}
			prevSpace = true
			cleaned.WriteByte(' ')
			continue
		}
		prevSpace = false
		cleaned.WriteRune(r)
	}
	runes := []rune(strings.TrimSpace(cleaned.String()))
	if len(runes) > 48 {
		runes = runes[:48]
	}
	return strings.TrimSpace(string(runes))
}

func formatStickerCatalog(sets []loadedStickerSet) string {
	var out strings.Builder
	for i, set := range sets {
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString("- ")
		out.WriteString(set.name)
		if title := sanitizeStickerTitle(set.title); title != "" {
			out.WriteString(" (")
			out.WriteString(title)
			out.WriteByte(')')
		}
		emojis := uniqueStickerEmojis(set.stickers, maxCatalogEmojisPerPack)
		if len(emojis) > 0 {
			out.WriteString(": ")
			out.WriteString(strings.Join(emojis, " "))
		}
	}
	return out.String()
}

func randomIndex(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}
