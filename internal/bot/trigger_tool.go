package bot

import (
	"context"
	"fmt"
	"log"
	"strings"
	"unicode"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const (
	maxTriggerWordsPerChat = 20
	minTriggerWordRunes    = 2
	maxTriggerWordRunes    = 40
)

func (b *Bot) triggerWords(chatID int64) []string {
	if b.llmConfig != nil {
		if custom, ok := b.llmConfig.TriggerWords(chatID); ok {
			return custom
		}
	}
	return b.cfg.LLMTriggerWords
}

func (b *Bot) triggerWordsTool(message *telegram.Message) llm.Tool {
	return llm.Tool{
		Name:        "manage_trigger_words",
		Description: resources.Get("tool.trigger_words.description"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list", "add", "remove", "set", "reset"},
					"description": resources.Get("tool.trigger_words.action_description"),
				},
				"words": map[string]any{
					"type":        "string",
					"description": resources.Get("tool.trigger_words.words_description"),
				},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
		Execute: func(ctx context.Context, args map[string]string) (string, error) {
			if message == nil {
				return resources.Get("tool.trigger_words.unavailable"), nil
			}
			action := strings.ToLower(strings.TrimSpace(args["action"]))
			chatID := message.Chat.ID
			switch action {
			case "list":
				current := b.triggerWords(chatID)
				_, custom := b.llmConfig.TriggerWords(chatID)
				return formatTriggerWordsList(current, custom), nil
			case "add", "remove", "set", "reset":
			default:
				return resources.Get("tool.trigger_words.invalid_action"), nil
			}
			admin, err := b.isAdmin(ctx, message)
			if err != nil {
				return "", err
			}
			if !admin {
				return resources.Get("tool.trigger_words.admin_only"), nil
			}
			if b.llmConfig == nil {
				return resources.Get("tool.trigger_words.unavailable"), nil
			}
			if action == "reset" {
				if err := b.llmConfig.ResetTriggerWords(chatID); err != nil {
					return "", err
				}
				log.Printf("[bot] trigger words reset chat=%d", chatID)
				return fmt.Sprintf(resources.Get("tool.trigger_words.reset_done"), formatTriggerList(b.triggerWords(chatID))), nil
			}
			parsed, validationErr := parseTriggerWordsInput(args["words"])
			if validationErr != "" {
				return validationErr, nil
			}
			current := normalizeTriggerList(b.triggerWords(chatID))
			var updated []string
			switch action {
			case "add":
				updated = mergeTriggerWords(current, parsed)
			case "remove":
				updated = removeTriggerWords(current, parsed)
			case "set":
				updated = parsed
			}
			if len(updated) > maxTriggerWordsPerChat {
				return fmt.Sprintf(resources.Get("tool.trigger_words.too_many"), maxTriggerWordsPerChat), nil
			}
			if err := b.llmConfig.SetTriggerWords(chatID, updated); err != nil {
				return "", err
			}
			log.Printf("[bot] trigger words updated chat=%d action=%s count=%d", chatID, action, len(updated))
			return fmt.Sprintf(resources.Get("tool.trigger_words.updated"), formatTriggerList(updated)), nil
		},
	}
}

func parseTriggerWordsInput(raw string) ([]string, string) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	seen := make(map[string]struct{}, len(parts))
	words := make([]string, 0, len(parts))
	for _, part := range parts {
		word := strings.ToLower(strings.Join(strings.Fields(part), " "))
		if word == "" {
			continue
		}
		runes := []rune(word)
		if len(runes) < minTriggerWordRunes {
			return nil, fmt.Sprintf(resources.Get("tool.trigger_words.too_short"), word, minTriggerWordRunes)
		}
		if len(runes) > maxTriggerWordRunes {
			return nil, fmt.Sprintf(resources.Get("tool.trigger_words.too_long"), maxTriggerWordRunes)
		}
		if !containsLetterOrDigit(word) {
			return nil, fmt.Sprintf(resources.Get("tool.trigger_words.invalid_word"), word)
		}
		if _, dup := seen[word]; dup {
			continue
		}
		seen[word] = struct{}{}
		words = append(words, word)
	}
	if len(words) == 0 {
		return nil, resources.Get("tool.trigger_words.words_required")
	}
	if len(words) > maxTriggerWordsPerChat {
		return nil, fmt.Sprintf(resources.Get("tool.trigger_words.too_many"), maxTriggerWordsPerChat)
	}
	return words, ""
}

func containsLetterOrDigit(value string) bool {
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func normalizeTriggerList(words []string) []string {
	seen := make(map[string]struct{}, len(words))
	out := make([]string, 0, len(words))
	for _, raw := range words {
		word := strings.ToLower(strings.Join(strings.Fields(raw), " "))
		if word == "" {
			continue
		}
		if _, dup := seen[word]; dup {
			continue
		}
		seen[word] = struct{}{}
		out = append(out, word)
	}
	return out
}

func mergeTriggerWords(current, added []string) []string {
	seen := make(map[string]struct{}, len(current)+len(added))
	out := make([]string, 0, len(current)+len(added))
	for _, word := range current {
		seen[word] = struct{}{}
		out = append(out, word)
	}
	for _, word := range added {
		if _, exists := seen[word]; exists {
			continue
		}
		seen[word] = struct{}{}
		out = append(out, word)
	}
	return out
}

func removeTriggerWords(current, removed []string) []string {
	drop := make(map[string]struct{}, len(removed))
	for _, word := range removed {
		drop[word] = struct{}{}
	}
	out := make([]string, 0, len(current))
	for _, word := range current {
		if _, ok := drop[word]; !ok {
			out = append(out, word)
		}
	}
	return out
}

func formatTriggerList(words []string) string {
	if len(words) == 0 {
		return "(none — only @mentions and replies)"
	}
	return strings.Join(words, ", ")
}

func formatTriggerWordsList(words []string, custom bool) string {
	source := "default"
	if custom {
		source = "custom for this chat"
	}
	return fmt.Sprintf("Current trigger words (%s): %s", source, formatTriggerList(words))
}
