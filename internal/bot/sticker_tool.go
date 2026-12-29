package bot

import (
	"context"
	"crypto/rand"
	"log"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const (
	maxCatalogEmojisPerPack = 40
	maxStickersPerRequest   = 5
)

type loadedStickerSet struct {
	name     string
	title    string
	stickers []telegram.Sticker
}

type queuedSticker struct {
	fileID    string
	emoji     string
	target    string
	packLabel string
	replyTo   int
}

func (b *Bot) stickerTools(ctx context.Context, message *telegram.Message) ([]llm.Tool, func(string) string, func(context.Context, bool) error) {
	if b == nil || message == nil {
		return nil, nil, nil
	}
	var managePackUsed atomic.Bool
	var tools []llm.Tool
	if b.stickerPacks != nil {
		tools = append(tools, b.manageStickerPacksToolWithFlag(message, &managePackUsed))
	}
	var checkAnswer func(string) string
	var flush func(context.Context, bool) error
	if sendTool, check, flushFn, ok := b.sendStickerTool(ctx, message, &managePackUsed); ok {
		tools = append(tools, sendTool)
		checkAnswer = check
		flush = flushFn
	}
	return tools, checkAnswer, flush
}

func (b *Bot) sendStickerTool(ctx context.Context, message *telegram.Message, managePackUsed *atomic.Bool) (llm.Tool, func(string) string, func(context.Context, bool) error, bool) {
	packNames := b.effectiveStickerPacks(message.Chat.ID)
	if len(packNames) == 0 {
		return llm.Tool{}, nil, nil, false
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
		return llm.Tool{}, nil, nil, false
	}

	catalog := formatStickerCatalog(loaded)
	chatID, messageID, replyID := message.Chat.ID, message.MessageID, 0
	targets := []string{"current"}
	if reply := message.ReplyToMessage; reply != nil && (reply.Chat.ID == 0 || reply.Chat.ID == chatID) && reply.MessageID > 0 {
		replyID = reply.MessageID
		targets = append(targets, "reply")
	}

	var mu sync.Mutex
	queuedCount := 0
	queuedFileIDs := make(map[string]struct{})
	var pending []queuedSticker

	logOutcome := func(status string, sentInCall int, pack string) {
		log.Printf(resources.Get("telegram.log.send_sticker_outcome"), chatID, status, sentInCall, pack)
	}

	checkAnswer := func(answer string) string {
		if managePackUsed != nil && managePackUsed.Load() {
			return ""
		}
		mu.Lock()
		queued := queuedCount
		mu.Unlock()
		if queued > 0 {
			return ""
		}
		if !shouldRetryUnconfirmedStickerAnswer(message.ContentText(), answer) {
			return ""
		}
		return resources.Get("tool.send_sticker.retry_uncalled")
	}

	flush := func(flushCtx context.Context, afterText bool) error {
		mu.Lock()
		items := pending
		pending = nil
		mu.Unlock()
		if len(items) == 0 {
			return nil
		}
		for idx, item := range items {
			if err := flushCtx.Err(); err != nil {
				return err
			}
			replyTo := item.replyTo
			if afterText && item.target == "current" {
				replyTo = 0
			}
			sendCtx, cancel := context.WithTimeout(flushCtx, 10*time.Second)
			_, err := b.telegram.SendSticker(sendCtx, chatID, item.fileID, replyTo)
			cancel()
			if err != nil {
				if idx > 0 {
					logOutcome("partial_failed", idx, item.packLabel)
				} else {
					logOutcome("failed", 0, item.packLabel)
				}
				return err
			}
		}
		logOutcome("sent", len(items), items[len(items)-1].packLabel)
		return nil
	}

	tool := llm.Tool{
		Name: "send_sticker",
		Description: resources.Format("tool.send_sticker.description", map[string]any{
			"catalog": catalog,
			"limit":   maxStickersPerRequest,
		}),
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
				"count": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     maxStickersPerRequest,
					"description": resources.Format("tool.send_sticker.count_description", map[string]any{"limit": maxStickersPerRequest}),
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
				if key != "pack" && key != "emoji" && key != "count" && key != "target" {
					logOutcome("invalid_arg", 0, "")
					return resources.Get("tool.send_sticker.invalid"), nil
				}
			}
			target := strings.TrimSpace(args["target"])
			if target == "" {
				target = "current"
			}
			if target != "current" && (target != "reply" || replyID <= 0) {
				logOutcome("invalid_target", 0, "")
				return resources.Get("tool.send_sticker.invalid"), nil
			}
			count := 1
			if rawCount := strings.TrimSpace(args["count"]); rawCount != "" {
				parsed, ok := parseStickerCount(rawCount)
				if !ok {
					logOutcome("invalid_count", 0, "")
					return resources.Get("tool.send_sticker.invalid"), nil
				}
				count = parsed
			}
			packArg := strings.TrimSpace(args["pack"])
			emojiArg := strings.TrimSpace(args["emoji"])

			var chosenSet *loadedStickerSet
			if packArg != "" {
				chosenSet = resolveLoadedStickerSet(loaded, packArg)
				if chosenSet == nil {
					logOutcome("invalid_pack", 0, packArg)
					return resources.Format("tool.send_sticker.invalid_pack", map[string]any{
						"pack":  packArg,
						"packs": strings.Join(canonicalNames, ", "),
					}), nil
				}
			}

			candidates := selectStickerCandidates(loaded, chosenSet, emojiArg)
			if len(candidates) == 0 && count > 1 && emojiArg != "" {
				candidates = selectStickerCandidates(loaded, chosenSet, "")
			}
			if len(candidates) == 0 {
				var available []string
				if chosenSet != nil {
					available = uniqueStickerEmojis(chosenSet.stickers, maxCatalogEmojisPerPack)
				} else {
					for _, set := range loaded {
						available = append(available, uniqueStickerEmojis(set.stickers, maxCatalogEmojisPerPack)...)
					}
				}
				logOutcome("no_match", 0, packArg)
				return resources.Format("tool.send_sticker.no_match", map[string]any{
					"emojis": strings.Join(available, " "),
				}), nil
			}

			mu.Lock()
			defer mu.Unlock()
			remaining := maxStickersPerRequest - queuedCount
			if remaining <= 0 {
				logOutcome("limit_reached", 0, packArg)
				return resources.Format("tool.send_sticker.limit_reached", map[string]any{"limit": maxStickersPerRequest}), nil
			}
			desired := min(count, remaining)
			picked := pickDistinctStickers(candidates, queuedFileIDs, desired)
			if len(picked) < desired && emojiArg != "" {
				exclude := make(map[string]struct{}, len(queuedFileIDs)+len(picked))
				for id := range queuedFileIDs {
					exclude[id] = struct{}{}
				}
				for _, s := range picked {
					exclude[s.FileID] = struct{}{}
				}
				fallbackPool := selectStickerCandidates(loaded, chosenSet, "")
				extra := pickDistinctStickers(fallbackPool, exclude, desired-len(picked))
				for _, s := range extra {
					if _, dup := exclude[s.FileID]; dup {
						continue
					}
					picked = append(picked, s)
					exclude[s.FileID] = struct{}{}
				}
				if len(picked) < desired && chosenSet != nil && len(loaded) > 1 {
					allPool := selectStickerCandidates(loaded, nil, "")
					more := pickDistinctStickers(allPool, exclude, desired-len(picked))
					for _, s := range more {
						if _, dup := exclude[s.FileID]; dup {
							continue
						}
						picked = append(picked, s)
						exclude[s.FileID] = struct{}{}
					}
				}
			}
			targetID := messageID
			if target == "reply" {
				targetID = replyID
			}

			packLabel := packArg
			if chosenSet != nil {
				packLabel = chosenSet.name
			}
			queuedLabels := make([]string, 0, len(picked))
			for idx, chosen := range picked {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				replyTo := 0
				if queuedCount == 0 || (target == "reply" && idx == 0) {
					replyTo = targetID
				}
				emojiLabel := chosen.Emoji
				if emojiLabel == "" {
					emojiLabel = "-"
				}
				pending = append(pending, queuedSticker{
					fileID:    chosen.FileID,
					emoji:     emojiLabel,
					target:    target,
					packLabel: packLabel,
					replyTo:   replyTo,
				})
				queuedCount++
				queuedFileIDs[chosen.FileID] = struct{}{}
				queuedLabels = append(queuedLabels, emojiLabel)
			}

			logOutcome("queued", len(queuedLabels), packLabel)
			if len(queuedLabels) == 1 {
				return resources.Format("tool.send_sticker.sent", map[string]any{
					"emoji":  queuedLabels[0],
					"target": target,
					"total":  queuedCount,
					"limit":  maxStickersPerRequest,
				}), nil
			}
			return resources.Format("tool.send_sticker.sent_many", map[string]any{
				"count":  len(queuedLabels),
				"emojis": strings.Join(queuedLabels, " "),
				"target": target,
				"total":  queuedCount,
				"limit":  maxStickersPerRequest,
			}), nil
		},
	}
	return tool, checkAnswer, flush, true
}

func (b *Bot) manageStickerPacksTool(message *telegram.Message) llm.Tool {
	return b.manageStickerPacksToolWithFlag(message, nil)
}

func (b *Bot) manageStickerPacksToolWithFlag(message *telegram.Message, managePackUsed *atomic.Bool) llm.Tool {
	chatID := message.Chat.ID
	return llm.Tool{
		Name:        "manage_sticker_packs",
		Description: resources.Get("tool.manage_sticker_packs.description"),
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"action"},
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list", "add", "remove", "clear"},
					"description": resources.Get("tool.manage_sticker_packs.action_description"),
				},
				"pack": map[string]any{
					"type":        "string",
					"description": resources.Get("tool.manage_sticker_packs.pack_description"),
				},
			},
		},
		Execute: func(ctx context.Context, args map[string]string) (string, error) {
			for key := range args {
				if key != "action" && key != "pack" {
					return resources.Get("tool.manage_sticker_packs.invalid"), nil
				}
			}
			action := strings.ToLower(strings.TrimSpace(args["action"]))
			switch action {
			case "list":
				return b.formatStickerPackList(chatID), nil
			case "add", "remove", "clear":
				admin, err := b.isAdmin(ctx, message)
				if err != nil {
					return resources.Get("tool.manage_sticker_packs.admin_check_failed"), nil
				}
				if !admin {
					return resources.Get("telegram.stickers.admin_only"), nil
				}
				if managePackUsed != nil {
					managePackUsed.Store(true)
				}
				var text string
				var persistErr error
				switch action {
				case "add":
					text, persistErr = b.addChatStickerPack(ctx, chatID, args["pack"], message.ReplyToMessage)
				case "remove":
					text, persistErr = b.removeChatStickerPack(chatID, args["pack"], message.ReplyToMessage)
				case "clear":
					text, persistErr = b.clearChatStickerPacks(chatID)
				}
				if persistErr != nil {
					log.Printf(resources.Get("telegram.log.sticker_pack_save_failed"), chatID, action, persistErr)
				}
				return text, nil
			default:
				return resources.Get("tool.manage_sticker_packs.invalid"), nil
			}
		},
	}
}

func shouldRetryUnconfirmedStickerAnswer(userText, answer string) bool {
	if !claimsGenericDelivery(answer) {
		return false
	}
	if mentionsSticker(answer) {
		return true
	}
	return mentionsSticker(userText) && !mentionsStickerPack(userText)
}

func mentionsSticker(value string) bool {
	lower := strings.ToLower(value)
	return strings.Contains(lower, "стикер") || strings.Contains(lower, "sticker")
}

func mentionsStickerPack(value string) bool {
	lower := strings.ToLower(value)
	for _, needle := range []string{"стикерпак", "стикер пак", "sticker pack", "stickerpack", "addstickers"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func claimsGenericDelivery(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}
	for _, negation := range []string{
		"не скинул", "не кинул", "не отправил", "не прислал",
		"не отправля", "не скидыва", "не кида", "не присыла", "не высыла", "не посыла", "не шлёт", "не шлю",
		"не смог", "не получилось", "не удалось", "не вышло", "не могу", "нет стикер",
		"couldn't send", "failed to send", "didn't send", "not sent", "not sending", "won't send", "cannot send", "can't send", "no sticker",
	} {
		if strings.Contains(lower, negation) {
			return false
		}
	}
	if strings.HasPrefix(lower, "вот") {
		return true
	}
	for _, indicator := range []string{
		"скинул", "кинул", "отправил", "прислал", "выслал", "послал",
		"отправля", "скидыва", "кида", "присыла", "высыла", "посыла", "шлёт", "шлю",
		"держи", "лови", "готово", "улетел", "вот ",
		"sent", "sending", "sends", "here you go", "here's", "here are",
	} {
		if strings.Contains(lower, indicator) {
			return true
		}
	}
	return false
}

func resolveLoadedStickerSet(loaded []loadedStickerSet, packArg string) *loadedStickerSet {
	for index := range loaded {
		if strings.EqualFold(loaded[index].name, packArg) {
			return &loaded[index]
		}
	}
	if parsed := parseStickerPackName(packArg); parsed != "" {
		for index := range loaded {
			if strings.EqualFold(loaded[index].name, parsed) {
				return &loaded[index]
			}
		}
	}
	if cleanArg := sanitizeStickerTitle(packArg); cleanArg != "" {
		for index := range loaded {
			if strings.EqualFold(sanitizeStickerTitle(loaded[index].title), cleanArg) {
				return &loaded[index]
			}
		}
	}
	return nil
}

func parseStickerCount(raw string) (int, bool) {
	if n, err := strconv.Atoi(raw); err == nil {
		return n, n >= 1 && n <= maxStickersPerRequest
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, false
	}
	n := int(f)
	return n, n >= 1 && n <= maxStickersPerRequest
}

func pickDistinctStickers(candidates []telegram.Sticker, sentFileIDs map[string]struct{}, limit int) []telegram.Sticker {
	if limit <= 0 || len(candidates) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(candidates))
	unused := make([]telegram.Sticker, 0, len(candidates))
	used := make([]telegram.Sticker, 0, len(candidates))
	for _, sticker := range candidates {
		if sticker.FileID == "" {
			continue
		}
		if _, dup := seen[sticker.FileID]; dup {
			continue
		}
		seen[sticker.FileID] = struct{}{}
		if _, alreadySent := sentFileIDs[sticker.FileID]; alreadySent {
			used = append(used, sticker)
		} else {
			unused = append(unused, sticker)
		}
	}
	picked := make([]telegram.Sticker, 0, min(limit, len(unused)+len(used)))
	for len(picked) < limit && len(unused) > 0 {
		idx := randomIndex(len(unused))
		picked = append(picked, unused[idx])
		unused = append(unused[:idx], unused[idx+1:]...)
	}
	for len(picked) < limit && len(used) > 0 {
		idx := randomIndex(len(used))
		picked = append(picked, used[idx])
		used = append(used[:idx], used[idx+1:]...)
	}
	return picked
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
