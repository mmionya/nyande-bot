package bot

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const (
	mentionAllChunkSize = 5
	mentionAllMaxUsers  = 50
	mentionAllCooldown  = 60 * time.Second
)

type mentionTarget struct {
	UserID      int64
	Username    string
	DisplayName string
}

type mentionChunk struct {
	Text     string
	Entities []telegram.MessageEntity
}

func isTelegramServiceAccount(id int64) bool {
	switch id {
	case 777000, // Telegram system notifications / linked channel forwards
		1087968824, // GroupAnonymousBot
		136817688:  // Channel_Bot
		return true
	default:
		return false
	}
}

func (b *Bot) mentionAllCommand(ctx context.Context, message *telegram.Message, arguments string) error {
	if message.IsPrivate() {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("telegram.mention_all.group_only"), message.MessageID, nil)
		return err
	}
	if wait, blocked := b.checkMentionAllCooldown(ctx, message); blocked {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID,
			fmt.Sprintf(resources.Get("telegram.mention_all.cooldown"), wait), message.MessageID, nil)
		return err
	}
	targets := b.collectMentionTargets(ctx, message)
	if len(targets) == 0 {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("telegram.mention_all.empty"), message.MessageID, nil)
		return err
	}
	chunks := buildMentionChunks(strings.TrimSpace(arguments), targets, mentionAllChunkSize)
	if err := b.sendMentionChunks(ctx, message.Chat.ID, message.MessageID, chunks); err != nil {
		return err
	}
	b.recordMentionAll(message.Chat.ID)
	log.Printf("[bot] mention_all chat=%d by=%d count=%d chunks=%d", message.Chat.ID, userID(message), len(targets), len(chunks))
	return nil
}

func (b *Bot) mentionAllTool(message *telegram.Message) llm.Tool {
	attempted := false
	return llm.Tool{
		Name:        "mention_all",
		Description: resources.Get("tool.mention_all.description"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{
					"type":        "string",
					"description": resources.Get("tool.mention_all.message_description"),
				},
			},
			"additionalProperties": false,
		},
		Execute: func(ctx context.Context, args map[string]string) (string, error) {
			if message == nil || message.IsPrivate() {
				return resources.Get("tool.mention_all.group_only"), nil
			}
			if attempted {
				return resources.Get("tool.mention_all.already_attempted"), nil
			}
			if wait, blocked := b.checkMentionAllCooldown(ctx, message); blocked {
				return fmt.Sprintf(resources.Get("tool.mention_all.cooldown"), wait), nil
			}
			attempted = true
			targets := b.collectMentionTargets(ctx, message)
			if len(targets) == 0 {
				return resources.Get("tool.mention_all.empty"), nil
			}
			note := strings.TrimSpace(args["message"])
			chunks := buildMentionChunks(note, targets, mentionAllChunkSize)
			if err := b.sendMentionChunks(ctx, message.Chat.ID, message.MessageID, chunks); err != nil {
				return "", err
			}
			b.recordMentionAll(message.Chat.ID)
			log.Printf("[bot] mention_all tool chat=%d by=%d count=%d chunks=%d", message.Chat.ID, userID(message), len(targets), len(chunks))
			return fmt.Sprintf(resources.Get("tool.mention_all.done"), len(targets), len(chunks)), nil
		},
	}
}

func (b *Bot) checkMentionAllCooldown(ctx context.Context, message *telegram.Message) (int, bool) {
	if admin, err := b.isAdmin(ctx, message); err == nil && admin {
		return 0, false
	}
	b.mentionAllMu.Lock()
	defer b.mentionAllMu.Unlock()
	if b.mentionAllLast == nil {
		return 0, false
	}
	last, ok := b.mentionAllLast[message.Chat.ID]
	if !ok {
		return 0, false
	}
	remaining := mentionAllCooldown - time.Since(last)
	if remaining <= 0 {
		return 0, false
	}
	seconds := int((remaining + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds, true
}

func (b *Bot) recordMentionAll(chatID int64) {
	b.mentionAllMu.Lock()
	defer b.mentionAllMu.Unlock()
	if b.mentionAllLast == nil {
		b.mentionAllLast = make(map[int64]time.Time)
	}
	b.mentionAllLast[chatID] = time.Now()
}

func (b *Bot) collectMentionTargets(ctx context.Context, message *telegram.Message) []mentionTarget {
	callerID := int64(0)
	if message.From != nil {
		callerID = message.From.ID
	}
	skip := func(id int64, isBot bool) bool {
		return id <= 0 || isBot || id == callerID || id == b.identity.ID || isTelegramServiceAccount(id)
	}

	adminProfiles := make(map[int64]mentionTarget)
	var adminOrder []int64
	if b.telegram != nil {
		admins, err := b.telegram.GetChatAdministrators(ctx, message.Chat.ID)
		if err != nil {
			log.Printf("[bot] mention_all getChatAdministrators chat=%d failed: %v", message.Chat.ID, err)
		} else {
			for _, member := range admins {
				u := member.User
				if skip(u.ID, u.IsBot) {
					continue
				}
				if _, exists := adminProfiles[u.ID]; !exists {
					adminOrder = append(adminOrder, u.ID)
				}
				adminProfiles[u.ID] = mentionTarget{
					UserID:      u.ID,
					Username:    strings.TrimPrefix(strings.TrimSpace(u.Username), "@"),
					DisplayName: strings.TrimSpace(u.DisplayName()),
				}
			}
		}
	}

	seen := make(map[int64]struct{}, mentionAllMaxUsers)
	targets := make([]mentionTarget, 0, mentionAllMaxUsers)

	if b.chatlog != nil {
		participants, err := b.chatlog.Participants(ctx, message.Chat.ID, mentionAllMaxUsers+10)
		if err != nil {
			log.Printf("[bot] mention_all chatlog.Participants chat=%d failed: %v", message.Chat.ID, err)
		} else {
			for _, p := range participants {
				if skip(p.UserID, false) {
					continue
				}
				if _, exists := seen[p.UserID]; exists {
					continue
				}
				seen[p.UserID] = struct{}{}
				target := mentionTarget{
					UserID:      p.UserID,
					Username:    strings.TrimPrefix(strings.TrimSpace(p.Username), "@"),
					DisplayName: strings.TrimSpace(p.DisplayName),
				}
				if fresh, ok := adminProfiles[p.UserID]; ok {
					target = fresh
				}
				targets = append(targets, target)
				if len(targets) >= mentionAllMaxUsers {
					return targets
				}
			}
		}
	}

	for _, id := range adminOrder {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		targets = append(targets, adminProfiles[id])
		if len(targets) >= mentionAllMaxUsers {
			break
		}
	}
	return targets
}

func buildMentionChunks(note string, targets []mentionTarget, chunkSize int) []mentionChunk {
	if chunkSize < 1 {
		chunkSize = mentionAllChunkSize
	}
	fallbackName := resources.Get("telegram.mention_all.fallback_name")
	if fallbackName == "" {
		fallbackName = "участник"
	}
	var chunks []mentionChunk
	for start := 0; start < len(targets); start += chunkSize {
		end := start + chunkSize
		if end > len(targets) {
			end = len(targets)
		}
		var sb strings.Builder
		var entities []telegram.MessageEntity
		offset := 0
		write := func(s string) {
			sb.WriteString(s)
			offset += utf16Length(s)
		}
		if start == 0 && note != "" {
			write(note)
			write("\n\n")
		}
		for i, target := range targets[start:end] {
			if i > 0 {
				write(" ")
			}
			if target.Username != "" {
				write("@" + target.Username)
				continue
			}
			label := strings.TrimSpace(target.DisplayName)
			if label == "" {
				label = fallbackName
			}
			length := utf16Length(label)
			entities = append(entities, telegram.MessageEntity{
				Type:   "text_mention",
				Offset: offset,
				Length: length,
				User:   &telegram.User{ID: target.UserID},
			})
			sb.WriteString(label)
			offset += length
		}
		chunks = append(chunks, mentionChunk{
			Text:     sb.String(),
			Entities: entities,
		})
	}
	return chunks
}

func (b *Bot) sendMentionChunks(ctx context.Context, chatID int64, replyTo int, chunks []mentionChunk) error {
	for i, chunk := range chunks {
		reply := 0
		if i == 0 {
			reply = replyTo
		}
		if _, err := b.telegram.SendMessageWithEntities(ctx, chatID, chunk.Text, chunk.Entities, reply, nil); err != nil {
			return err
		}
	}
	return nil
}

func utf16Length(s string) int {
	return len(utf16.Encode([]rune(s)))
}
