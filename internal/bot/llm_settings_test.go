package bot

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/mmionya/nyande-bot/internal/privatefile"
)

func TestLLMChatSettingsPersistenceAndIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	var absent *llmChatSettings
	if absent.Disabled(-10) || s.Disabled(-10) || s.Disabled(10) {
		t.Fatal("new chats must use the enabled default")
	}
	if err := s.SetDisabled(-10, true); err != nil {
		t.Fatal(err)
	}
	if !s.Disabled(-10) || s.Disabled(-20) || s.Disabled(10) {
		t.Fatal("disabling one chat changed another chat")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := privatefile.Check(file); err != nil {
		t.Fatalf("settings file permissions: %v", err)
	}
	_ = file.Close()
	if info, err := os.Stat(filepath.Dir(path)); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o750 {
		t.Fatalf("settings directory permissions: %v, %v", info, err)
	}
	s, err = loadLLMChatSettings(path)
	if err != nil || !s.Disabled(-10) || s.Disabled(-20) {
		t.Fatalf("disabled setting did not survive reload: %v", err)
	}
	if err := s.SetDisabled(-20, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(-10, false); err != nil {
		t.Fatal(err)
	}
	s, err = loadLLMChatSettings(path)
	if err != nil || s.Disabled(-10) || !s.Disabled(-20) {
		t.Fatalf("reenabled setting did not survive reload: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored storedLLMChatSettings
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.DisabledChats) != 1 || stored.DisabledChats[0] != -20 {
		t.Fatalf("expected only disabled chats on disk: %s", data)
	}
	if err := s.SetDisabled(-20, false); err != nil {
		t.Fatal(err)
	}
	s, err = loadLLMChatSettings(path)
	if err != nil || s.Disabled(-20) {
		t.Fatalf("all-enabled setting did not survive reload: %v", err)
	}
}

func TestLLMChatSettingsRejectsInvalidFile(t *testing.T) {
	for name, data := range map[string]string{
		"empty": "", "invalid": `{`, "null": `null`, "array": `[]`,
		"wrong type":     `{"disabled_chats":["-10"]}`,
		"unknown field":  `{"disable_chats":[-10]}`,
		"trailing value": `{"disabled_chats":[]} {}`,
		"trailing junk":  `{"disabled_chats":[]} unexpected`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "llm.json")
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadLLMChatSettings(path); err == nil {
				t.Fatal("invalid file silently used enabled defaults")
			}
		})
	}
	if _, err := loadLLMChatSettings(t.TempDir()); err == nil {
		t.Fatal("read failure silently used enabled defaults")
	}
}

func TestLLMChatSettingsFailedWriteKeepsPreviousState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(-10, true); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.path = filepath.Join(blocker, "llm.json")
	if err := s.SetDisabled(-10, false); err == nil {
		t.Fatal("expected save error")
	}
	if err := s.SetDisabled(-20, true); err == nil {
		t.Fatal("expected save error")
	}
	if !s.Disabled(-10) || s.Disabled(-20) {
		t.Fatal("failed save changed the live state")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("failed save changed previous settings on disk: %v", err)
	}
	reloaded, err := loadLLMChatSettings(path)
	if err != nil || !reloaded.Disabled(-10) || reloaded.Disabled(-20) {
		t.Fatalf("failed save changed persisted state: %v", err)
	}
}

func TestLLMChatSettingsFailedRenameCleansTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(-10, true); err == nil {
		t.Fatal("expected rename error")
	}
	if s.Disabled(-10) {
		t.Fatal("failed rename changed the live state")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "llm.json" || !entries[0].IsDir() {
		t.Fatalf("temporary settings file was left behind: %v", entries)
	}
}

func TestLLMChatSettingsConcurrentUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := int64(1); i <= 12; i++ {
		workers.Add(1)
		go func(chatID int64) {
			defer workers.Done()
			for j := 0; j < 5; j++ {
				if err := s.SetDisabled(chatID, true); err != nil {
					t.Error(err)
					return
				}
				if !s.Disabled(chatID) {
					t.Errorf("chat %d lost its setting", chatID)
				}
				if err := s.SetDisabled(chatID, false); err != nil {
					t.Error(err)
					return
				}
			}
			if err := s.SetDisabled(chatID, chatID%2 == 0); err != nil {
				t.Error(err)
			}
		}(i)
	}
	workers.Wait()
	reloaded, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 12; i++ {
		if want := i%2 == 0; s.Disabled(i) != want || reloaded.Disabled(i) != want {
			t.Errorf("chat %d: live=%t persisted=%t want=%t", i, s.Disabled(i), reloaded.Disabled(i), want)
		}
	}
}

func TestLLMChatSettingsRPChatsCoexistWithDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(-10, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRPEnabled(-20, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(-30, true); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Disabled(-10) || !reloaded.Disabled(-30) || reloaded.Disabled(-20) {
		t.Fatalf("disabled chats altered: -10=%t -20=%t -30=%t", reloaded.Disabled(-10), reloaded.Disabled(-20), reloaded.Disabled(-30))
	}
	if !reloaded.RPEnabled(-20) || reloaded.RPEnabled(-10) {
		t.Fatalf("rp chats altered: -10=%t -20=%t", reloaded.RPEnabled(-10), reloaded.RPEnabled(-20))
	}
	if err := reloaded.SetRPEnabled(-20, false); err != nil {
		t.Fatal(err)
	}
	reloaded2, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded2.RPEnabled(-20) || !reloaded2.Disabled(-10) {
		t.Fatalf("toggling RP off clobbered state: rp=%t disabled=%t", reloaded2.RPEnabled(-20), reloaded2.Disabled(-10))
	}
}

func TestLLMChatSettingsChannelRepliesCoexistAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	var absent *llmChatSettings
	if !absent.ChannelRepliesEnabled(-10) || !s.ChannelRepliesEnabled(-10) {
		t.Fatal("channel replies must be enabled by default")
	}
	if err := s.SetDisabled(-10, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRPEnabled(-20, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelRepliesEnabled(-30, false); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ChannelRepliesEnabled(-30) || !reloaded.ChannelRepliesEnabled(-10) || !reloaded.Disabled(-10) || !reloaded.RPEnabled(-20) {
		t.Fatalf("channel replies did not persist cleanly alongside other settings")
	}
	if err := reloaded.SetChannelRepliesEnabled(-30, true); err != nil {
		t.Fatal(err)
	}
	reloaded2, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded2.ChannelRepliesEnabled(-30) || !reloaded2.Disabled(-10) || !reloaded2.RPEnabled(-20) {
		t.Fatalf("toggling channel replies on clobbered state")
	}
}

func TestLLMChatSettingsTriggerWordsPersistAndReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm.json")
	s, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	var absent *llmChatSettings
	if _, ok := absent.TriggerWords(-10); ok {
		t.Fatal("nil settings must not report custom trigger words")
	}
	if _, ok := s.TriggerWords(-10); ok {
		t.Fatal("fresh chat must not have custom trigger words")
	}
	if err := s.SetDisabled(-10, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRPEnabled(-20, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelRepliesEnabled(-30, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTriggerWords(-10, []string{"няша", "котик"}); err != nil {
		t.Fatal(err)
	}
	words, ok := s.TriggerWords(-10)
	if !ok || len(words) != 2 || words[0] != "няша" || words[1] != "котик" {
		t.Fatalf("unexpected live trigger words: %v (ok=%t)", words, ok)
	}
	// Mutating returned slice must not affect internal state.
	words[0] = "changed"
	if check, _ := s.TriggerWords(-10); check[0] != "няша" {
		t.Fatalf("returned slice aliased internal state: %v", check)
	}
	if _, ok := s.TriggerWords(-20); ok {
		t.Fatal("setting trigger words on one chat affected another chat")
	}

	reloaded, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reloaded.TriggerWords(-10)
	if !ok || len(got) != 2 || got[0] != "няша" || got[1] != "котик" {
		t.Fatalf("trigger words did not survive reload: %v (ok=%t)", got, ok)
	}
	if !reloaded.Disabled(-10) || !reloaded.RPEnabled(-20) || reloaded.ChannelRepliesEnabled(-30) {
		t.Fatal("setting trigger words clobbered other chat settings")
	}

	// Empty custom list is valid and distinct from unset (reset).
	if err := reloaded.SetTriggerWords(-10, nil); err != nil {
		t.Fatal(err)
	}
	reloadedEmpty, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloadedEmpty.TriggerWords(-10); !ok || len(got) != 0 {
		t.Fatalf("empty custom trigger list did not survive reload: %v (ok=%t)", got, ok)
	}

	if err := reloadedEmpty.ResetTriggerWords(-10); err != nil {
		t.Fatal(err)
	}
	reloadedReset, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloadedReset.TriggerWords(-10); ok {
		t.Fatal("reset trigger words still present after reload")
	}
	if !reloadedReset.Disabled(-10) || !reloadedReset.RPEnabled(-20) || reloadedReset.ChannelRepliesEnabled(-30) {
		t.Fatal("resetting trigger words clobbered other chat settings")
	}
}
