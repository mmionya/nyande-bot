package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const (
	maxStickerPacksPerChat   = 20
	maxEffectiveStickerPacks = 25
	stickerSetCacheTTL       = 30 * time.Minute
	stickerSetNegativeTTL    = 2 * time.Minute
)

var (
	stickerPackNamePattern  = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	errStickerPackLimit     = errors.New("sticker pack limit reached")
	errUnsupportedStickerSet = errors.New("unsupported sticker set type")
	errEmptyStickerSet       = errors.New("sticker set is empty")
)

type stickerPackStore struct {
	mu        sync.RWMutex
	path      string
	chatPacks map[int64][]string
}

type storedStickerPacks struct {
	ChatPacks map[int64][]string `json:"chat_packs"`
}

func loadStickerPackStore(path string) (*stickerPackStore, error) {
	store := &stickerPackStore{path: path, chatPacks: make(map[int64][]string)}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return store, nil
		}
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var stored *storedStickerPacks
	if err := decoder.Decode(&stored); err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, errors.New("sticker pack settings must be a JSON object")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return nil, errors.New("multiple JSON values in sticker pack settings")
		}
		return nil, err
	}
	for chatID, packs := range stored.ChatPacks {
		if chatID == 0 {
			continue
		}
		normalized := dedupeStickerPackNames(packs)
		if len(normalized) > maxStickerPacksPerChat {
			normalized = normalized[:maxStickerPacksPerChat]
		}
		if len(normalized) > 0 {
			store.chatPacks[chatID] = normalized
		}
	}
	return store, nil
}

func (s *stickerPackStore) List(chatID int64) []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	packs := s.chatPacks[chatID]
	if len(packs) == 0 {
		return nil
	}
	out := make([]string, len(packs))
	copy(out, packs)
	return out
}

func (s *stickerPackStore) Add(chatID int64, packName string) (bool, error) {
	if s == nil {
		return false, errors.New("sticker pack settings unavailable")
	}
	canonical := parseStickerPackName(packName)
	if canonical == "" {
		return false, errors.New("invalid sticker pack name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.chatPacks[chatID]
	for _, item := range existing {
		if strings.EqualFold(item, canonical) {
			return false, nil
		}
	}
	if len(existing) >= maxStickerPacksPerChat {
		return false, errStickerPackLimit
	}
	next := copyStickerPacksMap(s.chatPacks)
	updated := make([]string, len(existing)+1)
	copy(updated, existing)
	updated[len(existing)] = canonical
	next[chatID] = updated
	if err := persistStickerPacks(s.path, next); err != nil {
		return false, err
	}
	s.chatPacks = next
	return true, nil
}

func (s *stickerPackStore) Remove(chatID int64, packName string) (bool, error) {
	if s == nil {
		return false, errors.New("sticker pack settings unavailable")
	}
	canonical := parseStickerPackName(packName)
	if canonical == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.chatPacks[chatID]
	if len(existing) == 0 {
		return false, nil
	}
	updated := make([]string, 0, len(existing))
	removed := false
	for _, item := range existing {
		if strings.EqualFold(item, canonical) {
			removed = true
			continue
		}
		updated = append(updated, item)
	}
	if !removed {
		return false, nil
	}
	next := copyStickerPacksMap(s.chatPacks)
	if len(updated) == 0 {
		delete(next, chatID)
	} else {
		next[chatID] = updated
	}
	if err := persistStickerPacks(s.path, next); err != nil {
		return false, err
	}
	s.chatPacks = next
	return true, nil
}

func (s *stickerPackStore) Clear(chatID int64) (int, error) {
	if s == nil {
		return 0, errors.New("sticker pack settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.chatPacks[chatID]
	if len(existing) == 0 {
		return 0, nil
	}
	next := copyStickerPacksMap(s.chatPacks)
	delete(next, chatID)
	if err := persistStickerPacks(s.path, next); err != nil {
		return 0, err
	}
	s.chatPacks = next
	return len(existing), nil
}

func copyStickerPacksMap(source map[int64][]string) map[int64][]string {
	cloned := make(map[int64][]string, len(source))
	for chatID, packs := range source {
		if len(packs) == 0 {
			continue
		}
		item := make([]string, len(packs))
		copy(item, packs)
		cloned[chatID] = item
	}
	return cloned
}

func persistStickerPacks(path string, packs map[int64][]string) error {
	keys := make([]int64, 0, len(packs))
	for chatID := range packs {
		keys = append(keys, chatID)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	ordered := make(map[int64][]string, len(keys))
	for _, chatID := range keys {
		ordered[chatID] = packs[chatID]
	}
	data, err := json.MarshalIndent(storedStickerPacks{ChatPacks: ordered}, "", "  ")
	if err != nil {
		return err
	}
	return writeLLMChatSettings(path, append(data, '\n'))
}

func parseStickerPackName(raw string) string {
	value := strings.TrimSpace(raw)
	value = strings.TrimRight(value, ".,;:!?)]}")
	if value == "" {
		return ""
	}
	lower := strings.ToLower(value)
	isURL := strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "t.me/") ||
		strings.HasPrefix(lower, "telegram.me/") ||
		strings.HasPrefix(lower, "telegram.dog/")
	if isURL {
		if !strings.Contains(value, "://") {
			value = "https://" + value
		}
		parsed, err := url.Parse(value)
		if err != nil {
			return ""
		}
		host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		if host != "t.me" && host != "telegram.me" && host != "telegram.dog" {
			return ""
		}
		path := strings.TrimSuffix(parsed.Path, "/")
		const prefix = "/addstickers/"
		if !strings.HasPrefix(strings.ToLower(path), prefix) {
			return ""
		}
		name := path[len(prefix):]
		if strings.Contains(name, "/") || !stickerPackNamePattern.MatchString(name) {
			return ""
		}
		return name
	}
	value = strings.TrimSuffix(value, "/")
	if !stickerPackNamePattern.MatchString(value) {
		return ""
	}
	return value
}

func dedupeStickerPackNames(packs []string) []string {
	seen := make(map[string]struct{}, len(packs))
	out := make([]string, 0, len(packs))
	for _, raw := range packs {
		name := parseStickerPackName(raw)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	return out
}

type cachedStickerSet struct {
	set     telegram.StickerSet
	err     error
	expires time.Time
}

type stickerSetCache struct {
	mu      sync.Mutex
	entries map[string]cachedStickerSet
}

func (c *stickerSetCache) get(key string, now time.Time) (telegram.StickerSet, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return telegram.StickerSet{}, nil, false
	}
	k := strings.ToLower(key)
	entry, ok := c.entries[k]
	if !ok {
		return telegram.StickerSet{}, nil, false
	}
	if !now.Before(entry.expires) {
		delete(c.entries, k)
		return telegram.StickerSet{}, nil, false
	}
	return entry.set, entry.err, true
}

func (c *stickerSetCache) put(key string, set telegram.StickerSet, err error, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]cachedStickerSet)
	}
	c.entries[strings.ToLower(key)] = cachedStickerSet{
		set:     set,
		err:     err,
		expires: time.Now().Add(ttl),
	}
}

func (b *Bot) globalStickerPacks() []string {
	return dedupeStickerPackNames(b.cfg.LLMStickerPacks)
}

func (b *Bot) effectiveStickerPacks(chatID int64) []string {
	chatPacks := b.stickerPacks.List(chatID)
	globalPacks := b.globalStickerPacks()
	if len(chatPacks) == 0 && len(globalPacks) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(chatPacks)+len(globalPacks))
	merged := make([]string, 0, min(maxEffectiveStickerPacks, len(chatPacks)+len(globalPacks)))
	for _, list := range [][]string{chatPacks, globalPacks} {
		for _, name := range list {
			key := strings.ToLower(name)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, name)
			if len(merged) >= maxEffectiveStickerPacks {
				return merged
			}
		}
	}
	return merged
}

func filterRegularStickers(set telegram.StickerSet) ([]telegram.Sticker, bool) {
	if set.StickerType != "" && set.StickerType != "regular" {
		return nil, false
	}
	regular := make([]telegram.Sticker, 0, len(set.Stickers))
	for _, sticker := range set.Stickers {
		if sticker.FileID == "" {
			continue
		}
		if sticker.Type != "" && sticker.Type != "regular" {
			continue
		}
		regular = append(regular, sticker)
	}
	return regular, true
}

func (b *Bot) fetchAndCacheStickerSet(ctx context.Context, packName string) (telegram.StickerSet, error) {
	set, err := b.telegram.GetStickerSet(ctx, packName)
	if err != nil {
		b.stickerCache.put(packName, telegram.StickerSet{}, err, stickerSetNegativeTTL)
		return telegram.StickerSet{}, err
	}
	regular, ok := filterRegularStickers(set)
	if !ok {
		b.stickerCache.put(packName, telegram.StickerSet{}, errUnsupportedStickerSet, stickerSetNegativeTTL)
		return telegram.StickerSet{}, errUnsupportedStickerSet
	}
	if len(regular) == 0 {
		b.stickerCache.put(packName, telegram.StickerSet{}, errEmptyStickerSet, stickerSetNegativeTTL)
		return telegram.StickerSet{}, errEmptyStickerSet
	}
	set.Stickers = regular
	if set.Name == "" {
		set.Name = packName
	}
	b.stickerCache.put(packName, set, nil, stickerSetCacheTTL)
	if !strings.EqualFold(set.Name, packName) {
		b.stickerCache.put(set.Name, set, nil, stickerSetCacheTTL)
	}
	return set, nil
}

func (b *Bot) getStickerSetCached(ctx context.Context, packName string) (telegram.StickerSet, error) {
	if set, err, hit := b.stickerCache.get(packName, time.Now()); hit {
		return set, err
	}
	return b.fetchAndCacheStickerSet(ctx, packName)
}

func (b *Bot) stickersCommand(ctx context.Context, message *telegram.Message, arguments string) error {
	say := func(text string) error {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, text, message.MessageID, nil)
		return err
	}
	fields := strings.Fields(arguments)
	subcommand := "list"
	if len(fields) > 0 {
		subcommand = strings.ToLower(fields[0])
	}

	switch subcommand {
	case "list":
		if len(fields) > 1 {
			return say(resources.Get("telegram.stickers.usage"))
		}
		return say(b.formatStickerPackList(message.Chat.ID))

	case "add":
		admin, err := b.isAdmin(ctx, message)
		if err != nil {
			return err
		}
		if !admin {
			return say(resources.Get("telegram.stickers.admin_only"))
		}
		if len(fields) > 2 {
			return say(resources.Get("telegram.stickers.add_usage"))
		}
		rawPack := ""
		if len(fields) == 2 {
			rawPack = fields[1]
		}
		text, persistErr := b.addChatStickerPack(ctx, message.Chat.ID, rawPack, message.ReplyToMessage)
		if persistErr != nil {
			return errors.Join(persistErr, say(text))
		}
		return say(text)

	case "remove", "del", "rm", "delete":
		admin, err := b.isAdmin(ctx, message)
		if err != nil {
			return err
		}
		if !admin {
			return say(resources.Get("telegram.stickers.admin_only"))
		}
		if len(fields) > 2 {
			return say(resources.Get("telegram.stickers.remove_usage"))
		}
		rawPack := ""
		if len(fields) == 2 {
			rawPack = fields[1]
		}
		text, persistErr := b.removeChatStickerPack(message.Chat.ID, rawPack, message.ReplyToMessage)
		if persistErr != nil {
			return errors.Join(persistErr, say(text))
		}
		return say(text)

	case "clear":
		admin, err := b.isAdmin(ctx, message)
		if err != nil {
			return err
		}
		if !admin {
			return say(resources.Get("telegram.stickers.admin_only"))
		}
		if len(fields) > 1 {
			return say(resources.Get("telegram.stickers.usage"))
		}
		text, persistErr := b.clearChatStickerPacks(message.Chat.ID)
		if persistErr != nil {
			return errors.Join(persistErr, say(text))
		}
		return say(text)

	default:
		return say(resources.Get("telegram.stickers.usage"))
	}
}

func (b *Bot) addChatStickerPack(ctx context.Context, chatID int64, rawPack string, reply *telegram.Message) (string, error) {
	packName, missingReplyName, hasInput := resolveStickerPackArg(rawPack, reply)
	if !hasInput {
		return resources.Get("telegram.stickers.add_usage"), nil
	}
	if missingReplyName {
		return resources.Get("telegram.stickers.no_set_name"), nil
	}
	if packName == "" {
		return resources.Get("telegram.stickers.invalid_name"), nil
	}
	if b.stickerPacks == nil {
		return resources.Get("telegram.stickers.save_failed"), nil
	}
	set, err := b.fetchAndCacheStickerSet(ctx, packName)
	if err != nil {
		switch {
		case errors.Is(err, errUnsupportedStickerSet):
			return resources.Get("telegram.stickers.unsupported_type"), nil
		case errors.Is(err, errEmptyStickerSet):
			return resources.Get("telegram.stickers.empty_pack"), nil
		default:
			return resources.Format("telegram.stickers.not_found", map[string]any{"name": packName}), nil
		}
	}
	canonical := parseStickerPackName(set.Name)
	if canonical == "" {
		canonical = packName
	}
	added, err := b.stickerPacks.Add(chatID, canonical)
	if err != nil {
		if errors.Is(err, errStickerPackLimit) {
			return resources.Format("telegram.stickers.limit_reached", map[string]any{"limit": maxStickerPacksPerChat}), nil
		}
		return resources.Get("telegram.stickers.save_failed"), err
	}
	if !added {
		return resources.Format("telegram.stickers.already_added", map[string]any{"name": canonical}), nil
	}
	return resources.Format("telegram.stickers.added", map[string]any{"name": canonical, "count": len(set.Stickers)}), nil
}

func (b *Bot) removeChatStickerPack(chatID int64, rawPack string, reply *telegram.Message) (string, error) {
	packName, missingReplyName, hasInput := resolveStickerPackArg(rawPack, reply)
	if !hasInput {
		return resources.Get("telegram.stickers.remove_usage"), nil
	}
	if missingReplyName {
		return resources.Get("telegram.stickers.no_set_name"), nil
	}
	if packName == "" {
		return resources.Get("telegram.stickers.invalid_name"), nil
	}
	if b.stickerPacks == nil {
		return resources.Get("telegram.stickers.save_failed"), nil
	}
	removed, err := b.stickerPacks.Remove(chatID, packName)
	if err != nil {
		return resources.Get("telegram.stickers.save_failed"), err
	}
	if !removed {
		for _, global := range b.globalStickerPacks() {
			if strings.EqualFold(global, packName) {
				return resources.Format("telegram.stickers.global_cannot_remove", map[string]any{"name": global}), nil
			}
		}
		return resources.Format("telegram.stickers.not_in_chat", map[string]any{"name": packName}), nil
	}
	return resources.Format("telegram.stickers.removed", map[string]any{"name": packName}), nil
}

func (b *Bot) clearChatStickerPacks(chatID int64) (string, error) {
	if b.stickerPacks == nil {
		return resources.Get("telegram.stickers.save_failed"), nil
	}
	count, err := b.stickerPacks.Clear(chatID)
	if err != nil {
		return resources.Get("telegram.stickers.save_failed"), err
	}
	if count == 0 {
		return resources.Get("telegram.stickers.chat_empty"), nil
	}
	return resources.Format("telegram.stickers.cleared", map[string]any{"count": count}), nil
}

func resolveStickerPackArg(rawPack string, reply *telegram.Message) (packName string, missingReplyName bool, hasInput bool) {
	if trimmed := strings.TrimSpace(rawPack); trimmed != "" {
		return parseStickerPackName(trimmed), false, true
	}
	if reply != nil && reply.Sticker != nil {
		if strings.TrimSpace(reply.Sticker.SetName) == "" {
			return "", true, true
		}
		return parseStickerPackName(reply.Sticker.SetName), false, true
	}
	return "", false, false
}

func (b *Bot) formatStickerPackList(chatID int64) string {
	chatPacks := b.stickerPacks.List(chatID)
	globalPacks := b.globalStickerPacks()
	if len(chatPacks) == 0 && len(globalPacks) == 0 {
		return resources.Get("telegram.stickers.empty")
	}
	var out strings.Builder
	out.WriteString(resources.Get("telegram.stickers.list_header"))
	if len(chatPacks) > 0 {
		out.WriteString("\n\n")
		out.WriteString(resources.Get("telegram.stickers.list_chat_section"))
		for _, pack := range chatPacks {
			fmt.Fprintf(&out, "\n• %s", pack)
		}
	}
	if len(globalPacks) > 0 {
		out.WriteString("\n\n")
		out.WriteString(resources.Get("telegram.stickers.list_global_section"))
		for _, pack := range globalPacks {
			fmt.Fprintf(&out, "\n• %s", pack)
		}
	}
	return out.String()
}
