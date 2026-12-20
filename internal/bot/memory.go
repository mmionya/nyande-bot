package bot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/llm"
	longmemory "github.com/mmionya/nyande-bot/internal/memory"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

var utcOffsetPattern = regexp.MustCompile(`^([+-])(\d{1,2}):?(\d{2})$`)

func isGroupChat(message *telegram.Message) bool {
	return message != nil && (message.Chat.Type == "group" || message.Chat.Type == "supergroup")
}

func (b *Bot) chatMemoryAvailable(message *telegram.Message) bool {
	return b.memories != nil && isGroupChat(message) && b.cfg.LLMChatMemoryRecall > 0
}

func (b *Bot) memoryLocation() *time.Location {
	tz := strings.TrimSpace(b.cfg.LLMTimezone)
	if tz == "" {
		return time.UTC
	}
	if location, err := time.LoadLocation(tz); err == nil {
		return location
	}
	match := utcOffsetPattern.FindStringSubmatch(tz)
	if len(match) != 4 {
		return time.UTC
	}
	hours, _ := strconv.Atoi(match[2])
	minutes, _ := strconv.Atoi(match[3])
	if hours > 23 || minutes > 59 {
		return time.UTC
	}
	seconds := hours*3600 + minutes*60
	if match[1] == "-" {
		seconds = -seconds
	}
	return time.FixedZone(tz, seconds)
}

func (b *Bot) isMemoryAdmin(ctx context.Context, message *telegram.Message) (bool, error) {
	if message == nil {
		return false, nil
	}
	if message.IsPrivate() || b.isBotOwner(message) {
		return true, nil
	}
	if message.SenderChat != nil {
		return isGroupChat(message) && message.SenderChat.ID == message.Chat.ID, nil
	}
	if message.From == nil {
		return false, nil
	}
	if b.telegram == nil {
		key := adminKey{ChatID: message.Chat.ID, UserID: message.From.ID}
		b.adminMu.Lock()
		cached, exists := b.adminCache[key]
		b.adminMu.Unlock()
		return exists && time.Now().Before(cached.expires) && cached.admin, nil
	}
	return b.isAdmin(ctx, message)
}

func parseTTL(raw string) time.Duration {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return 0
	}
	days, err := strconv.ParseFloat(cleaned, 64)
	if err != nil || days <= 0 {
		return 0
	}
	maxDuration := longmemory.MaxTTLDays * 24 * time.Hour
	if days >= float64(longmemory.MaxTTLDays) {
		return maxDuration
	}
	return time.Duration(days * float64(24*time.Hour))
}

func formatMemoryLine(item longmemory.Memory, loc *time.Location, includeAuthor bool) string {
	var line string
	switch item.Kind {
	case longmemory.KindPinned:
		line = resources.Format("memory.list.item_pinned", map[string]any{
			"id":      item.ID,
			"content": item.Content,
		})
	case longmemory.KindTemporary:
		date := ""
		if !item.ExpiresAt.IsZero() {
			date = item.ExpiresAt.In(loc).Format("2006-01-02")
		}
		line = resources.Format("memory.list.item_temporary", map[string]any{
			"id":      item.ID,
			"date":    date,
			"content": item.Content,
		})
	default:
		line = resources.Format("memory.list.item", map[string]any{
			"id":      item.ID,
			"content": item.Content,
		})
	}
	if includeAuthor && strings.TrimSpace(item.UserName) != "" {
		line += resources.Format("memory.list.author", map[string]any{
			"name": strings.TrimSpace(item.UserName),
		})
	}
	return line
}

func (b *Bot) rememberCommand(ctx context.Context, message *telegram.Message, content string) error {
	if !b.memoryAvailable(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	if strings.TrimSpace(content) == "" {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.remember.usage"))
	}
	item, created, err := b.memories.Remember(ctx, message.Chat.ID, message.From.ID, message.From.DisplayName(), content)
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_remember_failed"), message.Chat.ID, message.From.ID, err)
		return b.sendMemoryMessage(ctx, message, memoryCommandError(err))
	}
	key := "memory.remember.exists"
	if created {
		key = "memory.remember.done"
	}
	b.embedAndStore(ctx, item.ID, item.Content)
	return b.sendMemoryMessage(ctx, message, resources.Format(key, map[string]any{"id": item.ID}))
}

func (b *Bot) rememberChatCommand(ctx context.Context, message *telegram.Message, content string) error {
	if !b.memoryAvailable(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	if !isGroupChat(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.chat_only"))
	}
	if b.cfg.LLMChatMemoryRecall <= 0 {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	if strings.TrimSpace(content) == "" {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.remember_chat.usage"))
	}
	item, created, err := b.memories.Save(ctx, longmemory.Entry{
		ChatID:   message.Chat.ID,
		UserID:   longmemory.ChatScope,
		AddedBy:  message.From.ID,
		UserName: message.From.DisplayName(),
		Content:  content,
		Kind:     longmemory.KindFact,
	})
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_remember_failed"), message.Chat.ID, longmemory.ChatScope, err)
		return b.sendMemoryMessage(ctx, message, memoryCommandError(err))
	}
	key := "memory.remember_chat.exists"
	if created {
		key = "memory.remember_chat.done"
	}
	b.embedAndStore(ctx, item.ID, item.Content)
	return b.sendMemoryMessage(ctx, message, resources.Format(key, map[string]any{"id": item.ID}))
}

func (b *Bot) memoryCommand(ctx context.Context, message *telegram.Message) error {
	if !b.memoryAvailable(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	limit := b.cfg.LLMMemoryMax
	if limit <= 0 {
		limit = 100
	}
	items, err := b.memories.List(ctx, message.Chat.ID, message.From.ID, limit)
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_list_failed"), message.Chat.ID, message.From.ID, err)
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
	}
	var chatItems []longmemory.Memory
	if b.chatMemoryAvailable(message) {
		chatItems, err = b.memories.List(ctx, message.Chat.ID, longmemory.ChatScope, limit)
		if err != nil {
			log.Printf(resources.Get("telegram.log.memory_list_failed"), message.Chat.ID, longmemory.ChatScope, err)
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
		}
	}
	if len(items) == 0 && len(chatItems) == 0 {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.list.empty"))
	}
	loc := b.memoryLocation()
	var text strings.Builder
	if len(items) > 0 {
		text.WriteString(resources.Get("memory.list.header"))
		for _, item := range items {
			text.WriteString(formatMemoryLine(item, loc, false))
		}
	}
	if len(chatItems) > 0 {
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(resources.Get("memory.list.chat_header"))
		for _, item := range chatItems {
			text.WriteString(formatMemoryLine(item, loc, true))
		}
	}
	return b.sendPlainAnswer(ctx, message, text.String())
}

func (b *Bot) pinMemoryCommand(ctx context.Context, message *telegram.Message, argument string) error {
	if !b.memoryAvailable(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(argument), "#"), 10, 64)
	if err != nil || id < 1 {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.pin.usage"))
	}
	item, err := b.memories.Get(ctx, message.Chat.ID, id)
	if errors.Is(err, longmemory.ErrNotFound) || (err == nil && !item.Shared() && item.UserID != message.From.ID) {
		return b.sendMemoryMessage(ctx, message, resources.Format("memory.forget.missing", map[string]any{"id": id}))
	}
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_pin_failed"), message.Chat.ID, message.From.ID, id, err)
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
	}
	if item.Shared() {
		admin, err := b.isMemoryAdmin(ctx, message)
		if err != nil {
			log.Printf(resources.Get("telegram.log.memory_pin_failed"), message.Chat.ID, message.From.ID, id, err)
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
		}
		if !admin {
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.pin.not_allowed"))
		}
	}
	nextKind := longmemory.KindPinned
	replyKey := "memory.pin.done"
	if item.Kind == longmemory.KindPinned {
		nextKind = longmemory.KindFact
		replyKey = "memory.unpin.done"
	}
	if _, err := b.memories.Update(ctx, message.Chat.ID, item.UserID, id, longmemory.Change{Kind: nextKind}); err != nil {
		log.Printf(resources.Get("telegram.log.memory_pin_failed"), message.Chat.ID, message.From.ID, id, err)
		return b.sendMemoryMessage(ctx, message, memoryCommandError(err))
	}
	return b.sendMemoryMessage(ctx, message, resources.Format(replyKey, map[string]any{"id": id}))
}

func (b *Bot) forgetCommand(ctx context.Context, message *telegram.Message, argument string) error {
	if !b.memoryAvailable(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(argument), "#"), 10, 64)
	if err != nil || id < 1 {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.forget.usage"))
	}
	item, err := b.memories.Get(ctx, message.Chat.ID, id)
	if errors.Is(err, longmemory.ErrNotFound) || (err == nil && !item.Shared() && item.UserID != message.From.ID) {
		return b.sendMemoryMessage(ctx, message, resources.Format("memory.forget.missing", map[string]any{"id": id}))
	}
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_forget_failed"), message.Chat.ID, message.From.ID, id, err)
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
	}
	if item.Shared() && item.AddedBy != message.From.ID {
		admin, err := b.isMemoryAdmin(ctx, message)
		if err != nil {
			log.Printf(resources.Get("telegram.log.memory_forget_failed"), message.Chat.ID, message.From.ID, id, err)
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
		}
		if !admin {
			return b.sendMemoryMessage(ctx, message, resources.Format("memory.forget.not_allowed", map[string]any{"id": id}))
		}
	}
	deleted, err := b.memories.Forget(ctx, message.Chat.ID, item.UserID, id)
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_forget_failed"), message.Chat.ID, message.From.ID, id, err)
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
	}
	key := "memory.forget.missing"
	if deleted {
		key = "memory.forget.done"
	}
	return b.sendMemoryMessage(ctx, message, resources.Format(key, map[string]any{"id": id}))
}

func (b *Bot) forgetAllCommand(ctx context.Context, message *telegram.Message, argument string) error {
	if !b.memoryAvailable(message) {
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
	}
	if strings.EqualFold(strings.TrimSpace(argument), "chat") {
		if !isGroupChat(message) {
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.chat_only"))
		}
		if b.cfg.LLMChatMemoryRecall <= 0 {
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.unavailable"))
		}
		admin, err := b.isMemoryAdmin(ctx, message)
		if err != nil {
			log.Printf(resources.Get("telegram.log.memory_forget_all_failed"), message.Chat.ID, longmemory.ChatScope, err)
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
		}
		if !admin {
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.forget_all_chat.not_allowed"))
		}
		count, err := b.memories.ForgetAll(ctx, message.Chat.ID, longmemory.ChatScope)
		if err != nil {
			log.Printf(resources.Get("telegram.log.memory_forget_all_failed"), message.Chat.ID, longmemory.ChatScope, err)
			return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
		}
		return b.sendMemoryMessage(ctx, message, resources.Format("memory.forget_all_chat.done", map[string]any{"count": count}))
	}
	count, err := b.memories.ForgetAll(ctx, message.Chat.ID, message.From.ID)
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_forget_all_failed"), message.Chat.ID, message.From.ID, err)
		return b.sendMemoryMessage(ctx, message, resources.Get("memory.error"))
	}
	return b.sendMemoryMessage(ctx, message, resources.Format("memory.forget_all.done", map[string]any{"count": count}))
}

func (b *Bot) embedText(ctx context.Context, text string) ([]float32, string) {
	if b.llm == nil || !b.llm.EmbeddingsEnabled() {
		return nil, ""
	}
	vec, err := b.llm.Embed(ctx, text)
	if err != nil || len(vec) == 0 {
		return nil, ""
	}
	return vec, b.llm.EmbeddingModel()
}

func (b *Bot) embedAndStore(ctx context.Context, memoryID int64, content string) {
	if b.memories == nil || b.llm == nil || !b.llm.EmbeddingsEnabled() {
		return
	}
	vec, model := b.embedText(ctx, content)
	if len(vec) == 0 || model == "" {
		return
	}
	if err := b.memories.SetEmbedding(ctx, memoryID, model, vec); err != nil {
		log.Printf(resources.Get("telegram.log.memory_embed_failed"), memoryID, err)
	}
}

func (b *Bot) recallMemories(ctx context.Context, message *telegram.Message, query string) []llm.Memory {
	return b.recallMemoriesWithVec(ctx, message, query, nil, "")
}

func (b *Bot) recallMemoriesWithVec(ctx context.Context, message *telegram.Message, query string, vec []float32, model string) []llm.Memory {
	if !b.memoryAvailable(message) {
		return nil
	}
	items, err := b.memories.RecallSemantic(ctx, message.Chat.ID, message.From.ID, query, vec, model, b.cfg.LLMMemoryRecall)
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_recall_failed"), message.Chat.ID, message.From.ID, err)
		return nil
	}
	result := make([]llm.Memory, 0, len(items))
	for _, item := range items {
		result = append(result, llm.Memory{
			ID:        item.ID,
			Content:   item.Content,
			Kind:      string(item.Kind),
			ExpiresAt: item.ExpiresAt,
		})
	}
	return result
}

func (b *Bot) recallChatMemories(ctx context.Context, message *telegram.Message, query string) []llm.Memory {
	return b.recallChatMemoriesWithVec(ctx, message, query, nil, "")
}

func (b *Bot) recallChatMemoriesWithVec(ctx context.Context, message *telegram.Message, query string, vec []float32, model string) []llm.Memory {
	if !b.chatMemoryAvailable(message) {
		return nil
	}
	items, err := b.memories.RecallSemantic(ctx, message.Chat.ID, longmemory.ChatScope, query, vec, model, b.cfg.LLMChatMemoryRecall)
	if err != nil {
		log.Printf(resources.Get("telegram.log.memory_recall_failed"), message.Chat.ID, longmemory.ChatScope, err)
		return nil
	}
	result := make([]llm.Memory, 0, len(items))
	for _, item := range items {
		result = append(result, llm.Memory{
			ID:        item.ID,
			Content:   item.Content,
			Kind:      string(item.Kind),
			AddedBy:   item.UserName,
			ExpiresAt: item.ExpiresAt,
		})
	}
	return result
}

func (b *Bot) memoryTools(message *telegram.Message) []llm.Tool {
	if !b.memoryAvailable(message) {
		return nil
	}
	chatID, currentUserID := message.Chat.ID, message.From.ID
	userName := message.From.DisplayName()
	loc := b.memoryLocation()
	return []llm.Tool{
		{
			Name:        "remember_memory",
			Description: resources.Get("tool.remember_fact.description"),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"fact":     map[string]any{"type": "string", "maxLength": longmemory.MaxContentRunes},
					"kind":     map[string]any{"type": "string", "enum": []string{"fact", "pinned", "temporary"}},
					"ttl_days": map[string]any{"type": "integer", "minimum": 1, "maximum": longmemory.MaxTTLDays},
					"scope":    map[string]any{"type": "string", "enum": []string{"user", "chat"}},
				},
				"required": []string{"fact"}, "additionalProperties": false,
			},
			Execute: func(ctx context.Context, arguments map[string]string) (string, error) {
				kind, ok := longmemory.ParseKind(arguments["kind"])
				if !ok {
					return resources.Get("tool.remember_fact.invalid_kind"), nil
				}
				if kind == "" {
					kind = longmemory.KindFact
				}
				scope := strings.ToLower(strings.TrimSpace(arguments["scope"]))
				targetUserID := currentUserID
				pinDowngraded := false
				if scope == "chat" {
					if !b.chatMemoryAvailable(message) {
						return resources.Get("tool.remember_fact.chat_unavailable"), nil
					}
					targetUserID = longmemory.ChatScope
					if kind == longmemory.KindPinned {
						admin, err := b.isMemoryAdmin(ctx, message)
						if err != nil {
							return "", err
						}
						if !admin {
							kind = longmemory.KindFact
							pinDowngraded = true
						}
					}
				}
				item, created, err := b.memories.Save(ctx, longmemory.Entry{
					ChatID:   chatID,
					UserID:   targetUserID,
					AddedBy:  currentUserID,
					UserName: userName,
					Content:  arguments["fact"],
					Kind:     kind,
					TTL:      parseTTL(arguments["ttl_days"]),
				})
				if err != nil {
					return memoryToolError(err), nil
				}
				b.embedAndStore(ctx, item.ID, item.Content)
				var out string
				switch {
				case !created:
					out = fmt.Sprintf(resources.Get("tool.remember_fact.refreshed"), item.ID)
				case targetUserID == longmemory.ChatScope:
					out = fmt.Sprintf(resources.Get("tool.remember_fact.saved_shared"), item.ID)
				default:
					out = fmt.Sprintf(resources.Get("tool.remember_fact.saved"), item.ID)
				}
				if pinDowngraded {
					out += resources.Get("tool.remember_fact.pin_downgraded")
				}
				return out, nil
			},
		},
		{
			Name:        "update_memory",
			Description: resources.Get("tool.update_fact.description"),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"memory_id": map[string]any{"type": "integer", "minimum": 1},
					"fact":      map[string]any{"type": "string", "maxLength": longmemory.MaxContentRunes},
					"kind":      map[string]any{"type": "string", "enum": []string{"fact", "pinned", "temporary"}},
					"ttl_days":  map[string]any{"type": "integer", "minimum": 1, "maximum": longmemory.MaxTTLDays},
				},
				"required": []string{"memory_id"}, "additionalProperties": false,
			},
			Execute: func(ctx context.Context, arguments map[string]string) (string, error) {
				id, err := strconv.ParseInt(strings.TrimSpace(arguments["memory_id"]), 10, 64)
				if err != nil || id < 1 {
					return resources.Get("tool.forget_fact.invalid_id"), nil
				}
				kindRaw := strings.TrimSpace(arguments["kind"])
				kind, ok := longmemory.ParseKind(kindRaw)
				if !ok {
					return resources.Get("tool.remember_fact.invalid_kind"), nil
				}
				fact := strings.TrimSpace(arguments["fact"])
				ttl := parseTTL(arguments["ttl_days"])
				if fact == "" && kind == "" && ttl == 0 {
					return resources.Get("tool.update_fact.nothing"), nil
				}
				item, err := b.memories.Get(ctx, chatID, id)
				if errors.Is(err, longmemory.ErrNotFound) || (err == nil && !item.Shared() && item.UserID != currentUserID) {
					return resources.Get("tool.forget_fact.not_found"), nil
				}
				if err != nil {
					return "", err
				}
				if item.Shared() {
					changingPin := kind == longmemory.KindPinned || (item.Kind == longmemory.KindPinned && kind != "" && kind != longmemory.KindPinned)
					if item.AddedBy != currentUserID || changingPin {
						admin, err := b.isMemoryAdmin(ctx, message)
						if err != nil {
							return "", err
						}
						if !admin {
							return resources.Get("tool.forget_fact.not_allowed"), nil
						}
					}
				}
				updated, err := b.memories.Update(ctx, chatID, item.UserID, id, longmemory.Change{
					Content: fact,
					Kind:    kind,
					TTL:     ttl,
				})
				if errors.Is(err, longmemory.ErrNotFound) {
					return resources.Get("tool.forget_fact.not_found"), nil
				}
				if err != nil {
					return memoryToolError(err), nil
				}
				if fact != "" {
					b.embedAndStore(ctx, updated.ID, updated.Content)
				}
				return fmt.Sprintf(resources.Get("tool.update_fact.updated"), updated.ID), nil
			},
		},
		{
			Name:        "search_memory",
			Description: resources.Get("tool.search_memory.description"),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": resources.Get("tool.search_memory.query_description"),
					},
					"scope": map[string]any{"type": "string", "enum": []string{"all", "user", "chat"}},
				},
				"required": []string{"query"}, "additionalProperties": false,
			},
			Execute: func(ctx context.Context, arguments map[string]string) (string, error) {
				query := strings.TrimSpace(arguments["query"])
				if query == "" {
					return resources.Get("tool.search_memory.empty_query"), nil
				}
				scope := strings.ToLower(strings.TrimSpace(arguments["scope"]))
				if scope == "chat" && !b.chatMemoryAvailable(message) {
					return resources.Get("tool.remember_fact.chat_unavailable"), nil
				}
				queryVec, embedModel := b.embedText(ctx, query)
				var results []longmemory.Memory
				if scope == "" || scope == "all" || scope == "user" {
					userItems, err := b.memories.SearchSemantic(ctx, chatID, currentUserID, query, queryVec, embedModel, 10)
					if err != nil {
						return "", err
					}
					results = append(results, userItems...)
				}
				if b.chatMemoryAvailable(message) && (scope == "" || scope == "all" || scope == "chat") {
					chatItems, err := b.memories.SearchSemantic(ctx, chatID, longmemory.ChatScope, query, queryVec, embedModel, 10)
					if err != nil {
						return "", err
					}
					results = append(results, chatItems...)
				}
				if len(results) == 0 {
					return fmt.Sprintf(resources.Get("tool.search_memory.no_results"), query), nil
				}
				var bld strings.Builder
				fmt.Fprintf(&bld, resources.Get("tool.search_memory.results"), len(results))
				for _, item := range results {
					meta := []string{"user"}
					if item.Shared() {
						meta[0] = "chat"
					}
					meta = append(meta, string(item.Kind))
					if item.Kind == longmemory.KindTemporary && !item.ExpiresAt.IsZero() {
						meta = append(meta, "expires "+item.ExpiresAt.In(loc).Format("2006-01-02"))
					}
					if item.Shared() && strings.TrimSpace(item.UserName) != "" {
						meta = append(meta, "by "+strings.TrimSpace(item.UserName))
					}
					fmt.Fprintf(&bld, "- #%d [%s]: %s\n", item.ID, strings.Join(meta, ", "), item.Content)
				}
				return bld.String(), nil
			},
		},
		{
			Name:        "forget_memory",
			Description: resources.Get("tool.forget_fact.description"),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"memory_id": map[string]any{"type": "integer", "minimum": 1},
				},
				"required": []string{"memory_id"}, "additionalProperties": false,
			},
			Execute: func(ctx context.Context, arguments map[string]string) (string, error) {
				id, err := strconv.ParseInt(strings.TrimSpace(arguments["memory_id"]), 10, 64)
				if err != nil || id < 1 {
					return resources.Get("tool.forget_fact.invalid_id"), nil
				}
				item, err := b.memories.Get(ctx, chatID, id)
				if errors.Is(err, longmemory.ErrNotFound) || (err == nil && !item.Shared() && item.UserID != currentUserID) {
					return resources.Get("tool.forget_fact.not_found"), nil
				}
				if err != nil {
					return "", err
				}
				if item.Shared() && item.AddedBy != currentUserID {
					admin, err := b.isMemoryAdmin(ctx, message)
					if err != nil {
						return "", err
					}
					if !admin {
						return resources.Get("tool.forget_fact.not_allowed"), nil
					}
				}
				deleted, err := b.memories.Forget(ctx, chatID, item.UserID, id)
				if err != nil {
					return "", err
				}
				if !deleted {
					return resources.Get("tool.forget_fact.not_found"), nil
				}
				return fmt.Sprintf(resources.Get("tool.forget_fact.deleted"), id), nil
			},
		},
	}
}

func (b *Bot) memoryAvailable(message *telegram.Message) bool {
	return b.memories != nil && message != nil && message.SenderChat == nil && message.From != nil && message.From.ID != 0
}

func (b *Bot) sendMemoryMessage(ctx context.Context, message *telegram.Message, text string) error {
	_, err := b.telegram.SendMessage(ctx, message.Chat.ID, text, message.MessageID, nil)
	return err
}

func memoryCommandError(err error) string {
	switch {
	case errors.Is(err, longmemory.ErrEmpty):
		return resources.Get("memory.remember.usage")
	case errors.Is(err, longmemory.ErrTooLong):
		return resources.Format("memory.remember.too_long", map[string]any{"maximum": longmemory.MaxContentRunes})
	case errors.Is(err, longmemory.ErrSensitive):
		return resources.Get("memory.remember.sensitive")
	case errors.Is(err, longmemory.ErrPinnedLimit):
		return resources.Format("memory.pin.limit", map[string]any{"maximum": longmemory.MaxPinnedPerScope})
	default:
		return resources.Get("memory.error")
	}
}

func memoryToolError(err error) string {
	switch {
	case errors.Is(err, longmemory.ErrEmpty):
		return resources.Get("tool.remember_fact.empty")
	case errors.Is(err, longmemory.ErrTooLong):
		return fmt.Sprintf(resources.Get("tool.remember_fact.too_long"), longmemory.MaxContentRunes)
	case errors.Is(err, longmemory.ErrSensitive):
		return resources.Get("tool.remember_fact.sensitive")
	case errors.Is(err, longmemory.ErrPinnedLimit):
		return fmt.Sprintf(resources.Get("tool.remember_fact.pinned_limit"), longmemory.MaxPinnedPerScope)
	default:
		return resources.Get("tool.remember_fact.storage_error")
	}
}
