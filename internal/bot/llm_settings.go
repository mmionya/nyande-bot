package bot

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/mmionya/nyande-bot/internal/privatefile"
)

// llmChatSettings stores only chats which explicitly disabled the LLM. Chats
// absent from the file retain the normal globally configured behavior.
type llmChatSettings struct {
	mu                          sync.RWMutex
	path                        string
	disabledChats               map[int64]struct{}
	rpChats                     map[int64]struct{}
	channelRepliesDisabledChats map[int64]struct{}
	triggerWords                map[int64][]string
	catFactsChats               map[int64]bool
}

type storedLLMChatSettings struct {
	DisabledChats               []int64            `json:"disabled_chats"`
	RPChats                     []int64            `json:"rp_chats,omitempty"`
	ChannelRepliesChats         []int64            `json:"channel_replies_chats,omitempty"`
	ChannelRepliesDisabledChats []int64            `json:"channel_replies_disabled_chats,omitempty"`
	TriggerWords                map[int64][]string `json:"trigger_words,omitempty"`
	CatFactsChats               map[int64]bool     `json:"cat_facts_chats,omitempty"`
}

func loadLLMChatSettings(path string) (*llmChatSettings, error) {
	settings := &llmChatSettings{
		path:                        path,
		disabledChats:               make(map[int64]struct{}),
		rpChats:                     make(map[int64]struct{}),
		channelRepliesDisabledChats: make(map[int64]struct{}),
		triggerWords:                make(map[int64][]string),
		catFactsChats:               make(map[int64]bool),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return settings, nil
		}
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var stored *storedLLMChatSettings
	if err := decoder.Decode(&stored); err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, errors.New("LLM chat settings must be a JSON object")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return nil, errors.New("multiple JSON values in LLM chat settings")
		}
		return nil, err
	}
	for _, chatID := range stored.DisabledChats {
		settings.disabledChats[chatID] = struct{}{}
	}
	for _, chatID := range stored.RPChats {
		settings.rpChats[chatID] = struct{}{}
	}
	for _, chatID := range stored.ChannelRepliesDisabledChats {
		settings.channelRepliesDisabledChats[chatID] = struct{}{}
	}
	for chatID, words := range stored.TriggerWords {
		copied := make([]string, len(words))
		copy(copied, words)
		settings.triggerWords[chatID] = copied
	}
	for chatID, enabled := range stored.CatFactsChats {
		settings.catFactsChats[chatID] = enabled
	}
	return settings, nil
}

func (s *llmChatSettings) Disabled(chatID int64) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, disabled := s.disabledChats[chatID]
	return disabled
}

func (s *llmChatSettings) RPEnabled(chatID int64) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, enabled := s.rpChats[chatID]
	return enabled
}

func (s *llmChatSettings) ChannelRepliesEnabled(chatID int64) bool {
	if s == nil {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, disabled := s.channelRepliesDisabledChats[chatID]
	return !disabled
}

func (s *llmChatSettings) TriggerWords(chatID int64) ([]string, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	words, ok := s.triggerWords[chatID]
	if !ok {
		return nil, false
	}
	copied := make([]string, len(words))
	copy(copied, words)
	return copied, true
}

func (s *llmChatSettings) CatFactsEnabled(chatID int64, fallback bool) bool {
	if s == nil {
		return fallback
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if enabled, ok := s.catFactsChats[chatID]; ok {
		return enabled
	}
	return fallback
}

func (s *llmChatSettings) SetCatFactsEnabled(chatID int64, enabled bool) error {
	if s == nil {
		return errors.New("LLM chat settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.catFactsChats[chatID]; ok && cur == enabled {
		return nil
	}
	next := copyBoolMap(s.catFactsChats)
	next[chatID] = enabled
	if err := persistLLMChatSettings(s.path, s.disabledChats, s.rpChats, s.channelRepliesDisabledChats, s.triggerWords, next); err != nil {
		return err
	}
	s.catFactsChats = next
	return nil
}

func (s *llmChatSettings) SetTriggerWords(chatID int64, words []string) error {
	if s == nil {
		return errors.New("LLM chat settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := copyTriggerWordsMap(s.triggerWords)
	copied := make([]string, len(words))
	copy(copied, words)
	next[chatID] = copied
	if err := persistLLMChatSettings(s.path, s.disabledChats, s.rpChats, s.channelRepliesDisabledChats, next, s.catFactsChats); err != nil {
		return err
	}
	s.triggerWords = next
	return nil
}

func (s *llmChatSettings) ResetTriggerWords(chatID int64) error {
	if s == nil {
		return errors.New("LLM chat settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.triggerWords[chatID]; !exists {
		return nil
	}
	next := copyTriggerWordsMap(s.triggerWords)
	delete(next, chatID)
	if err := persistLLMChatSettings(s.path, s.disabledChats, s.rpChats, s.channelRepliesDisabledChats, next, s.catFactsChats); err != nil {
		return err
	}
	s.triggerWords = next
	return nil
}

func (s *llmChatSettings) SetDisabled(chatID int64, disabled bool) error {
	if s == nil {
		return errors.New("LLM chat settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, wasDisabled := s.disabledChats[chatID]
	if wasDisabled == disabled {
		return nil
	}

	// Build and persist the replacement before changing the live state. A failed
	// write therefore leaves both the previous file and in-memory setting intact.
	next := copyChatSet(s.disabledChats)
	if disabled {
		next[chatID] = struct{}{}
	} else {
		delete(next, chatID)
	}
	if err := persistLLMChatSettings(s.path, next, s.rpChats, s.channelRepliesDisabledChats, s.triggerWords, s.catFactsChats); err != nil {
		return err
	}
	s.disabledChats = next
	return nil
}

func (s *llmChatSettings) SetRPEnabled(chatID int64, enabled bool) error {
	if s == nil {
		return errors.New("LLM chat settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, wasEnabled := s.rpChats[chatID]
	if wasEnabled == enabled {
		return nil
	}
	next := copyChatSet(s.rpChats)
	if enabled {
		next[chatID] = struct{}{}
	} else {
		delete(next, chatID)
	}
	if err := persistLLMChatSettings(s.path, s.disabledChats, next, s.channelRepliesDisabledChats, s.triggerWords, s.catFactsChats); err != nil {
		return err
	}
	s.rpChats = next
	return nil
}

func (s *llmChatSettings) SetChannelRepliesEnabled(chatID int64, enabled bool) error {
	if s == nil {
		return errors.New("LLM chat settings unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, wasDisabled := s.channelRepliesDisabledChats[chatID]
	disabled := !enabled
	if wasDisabled == disabled {
		return nil
	}
	next := copyChatSet(s.channelRepliesDisabledChats)
	if disabled {
		next[chatID] = struct{}{}
	} else {
		delete(next, chatID)
	}
	if err := persistLLMChatSettings(s.path, s.disabledChats, s.rpChats, next, s.triggerWords, s.catFactsChats); err != nil {
		return err
	}
	s.channelRepliesDisabledChats = next
	return nil
}

func copyBoolMap(src map[int64]bool) map[int64]bool {
	next := make(map[int64]bool, len(src)+1)
	for k, v := range src {
		next[k] = v
	}
	return next
}

func copyTriggerWordsMap(src map[int64][]string) map[int64][]string {
	next := make(map[int64][]string, len(src)+1)
	for chatID, words := range src {
		copied := make([]string, len(words))
		copy(copied, words)
		next[chatID] = copied
	}
	return next
}

func copyChatSet(src map[int64]struct{}) map[int64]struct{} {
	next := make(map[int64]struct{}, len(src)+1)
	for id := range src {
		next[id] = struct{}{}
	}
	return next
}

func sortedChatIDs(set map[int64]struct{}) []int64 {
	chatIDs := make([]int64, 0, len(set))
	for id := range set {
		chatIDs = append(chatIDs, id)
	}
	sort.Slice(chatIDs, func(i, j int) bool { return chatIDs[i] < chatIDs[j] })
	return chatIDs
}

func persistLLMChatSettings(path string, disabledChats, rpChats, channelRepliesDisabledChats map[int64]struct{}, triggerWords map[int64][]string, catFactsChats map[int64]bool) error {
	var storedTriggers map[int64][]string
	if len(triggerWords) > 0 {
		storedTriggers = triggerWords
	}
	var storedCatFacts map[int64]bool
	if len(catFactsChats) > 0 {
		storedCatFacts = catFactsChats
	}
	data, err := json.MarshalIndent(storedLLMChatSettings{
		DisabledChats:               sortedChatIDs(disabledChats),
		RPChats:                     sortedChatIDs(rpChats),
		ChannelRepliesDisabledChats: sortedChatIDs(channelRepliesDisabledChats),
		TriggerWords:                storedTriggers,
		CatFactsChats:               storedCatFacts,
	}, "", "  ")
	if err != nil {
		return err
	}
	return writeLLMChatSettings(path, append(data, '\n'))
}

func writeLLMChatSettings(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	temporary, err := privatefile.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	if _, err := temporary.Write(data); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return privatefile.Replace(temporary.Name(), path)
}
