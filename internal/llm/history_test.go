package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/privatefile"
)

func TestHistorySurvivesClientRestartAndReset(t *testing.T) {
	path := filepath.Join(privateStorageDir(t), "history.json")
	cfg := config.Config{LLMHistoryFile: path, LLMMaxHistory: 4}
	client := New(cfg)
	client.saveHistory(42, "first user", "first assistant")
	client.saveHistory(42, "second user", "second assistant")

	reloaded := New(cfg)
	if len(reloaded.history[42]) != 4 {
		t.Fatalf("loaded %d messages, want 4", len(reloaded.history[42]))
	}
	if reloaded.history[42][0].Content != "first user" || reloaded.history[42][3].Content != "second assistant" {
		t.Fatalf("unexpected loaded history: %#v", reloaded.history[42])
	}
	if !reloaded.Reset(42) {
		t.Fatal("reset did not find persisted history")
	}
	if afterReset := New(cfg); len(afterReset.history[42]) != 0 {
		t.Fatalf("history survived reset: %#v", afterReset.history[42])
	}
}

func TestHistoryLoadAppliesCurrentLimit(t *testing.T) {
	path := filepath.Join(privateStorageDir(t), "history.json")
	writer := New(config.Config{LLMHistoryFile: path, LLMMaxHistory: 10})
	writer.saveHistory(7, "one", "two")
	writer.saveHistory(7, "three", "four")

	reader := New(config.Config{LLMHistoryFile: path, LLMMaxHistory: 2})
	if len(reader.history[7]) != 2 || reader.history[7][0].Content != "three" {
		t.Fatalf("history limit was not applied: %#v", reader.history[7])
	}
}

func TestEncryptedHistoryMigratesAndSurvivesRestartAndReset(t *testing.T) {
	path := filepath.Join(privateStorageDir(t), "state", "history.json")
	cfg := config.Config{LLMHistoryFile: path, LLMMaxHistory: 4}
	New(cfg).saveHistory(42, "private user message", "private assistant reply")
	cfg.StorageEncryptionKey = bytes.Repeat([]byte{17}, 32)
	migrated := New(cfg)
	if migrated.historyErr != nil || len(migrated.history[42]) != 2 {
		t.Fatalf("migration failed: history=%#v err=%v", migrated.history, migrated.historyErr)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(data, []byte(encryptedHistoryPrefix)) || bytes.Contains(data, []byte("private")) {
		t.Fatalf("history was not encrypted: err=%v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := privatefile.Check(file); err != nil {
		t.Fatalf("history file must be private: %v", err)
	}
	_ = file.Close()
	info, err := os.Stat(filepath.Dir(path))
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("new history directory must have mode 0700: %v", err)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatalf("migration left temporary files: %v (%v)", files, err)
	}
	reloaded := New(cfg)
	if reloaded.historyErr != nil || len(reloaded.history[42]) != 2 || reloaded.history[42][0].Content != "private user message" || reloaded.history[42][1].Content != "private assistant reply" {
		t.Fatalf("encrypted history did not survive restart: history=%#v err=%v", reloaded.history, reloaded.historyErr)
	}
	reloaded.saveHistory(42, "another private message", "another private reply")
	if afterSave := New(cfg); afterSave.historyErr != nil || len(afterSave.history[42]) != 4 || afterSave.history[42][3].Content != "another private reply" {
		t.Fatalf("encrypted save failed: history=%#v err=%v", afterSave.history, afterSave.historyErr)
	}
	if !reloaded.Reset(42) {
		t.Fatal("reset did not find encrypted history")
	}
	if afterReset := New(cfg); afterReset.historyErr != nil || len(afterReset.history[42]) != 0 {
		t.Fatalf("encrypted reset failed: history=%#v err=%v", afterReset.history, afterReset.historyErr)
	}
	data, err = os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(data, []byte(encryptedHistoryPrefix)) || bytes.Contains(data, []byte("private")) {
		t.Fatalf("reset removed encryption: %v", err)
	}
}

func TestHistoryLoadFailureCannotOverwriteStoredData(t *testing.T) {
	key := bytes.Repeat([]byte{17}, 32)
	source := filepath.Join(privateStorageDir(t), "history.json")
	New(config.Config{LLMHistoryFile: source, StorageEncryptionKey: key}).saveHistory(42, "original user text", "original answer")
	encrypted, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Clone(encrypted)
	tampered[len(tampered)-1] ^= 1
	for _, test := range []struct {
		name, filename string
		key, data      []byte
	}{
		{name: "wrong key", key: bytes.Repeat([]byte{99}, 32), data: encrypted},
		{name: "missing key", data: encrypted},
		{name: "invalid key", key: []byte("short"), data: encrypted},
		{name: "tampered ciphertext", key: key, data: tampered},
		{name: "truncated ciphertext", key: key, data: []byte(encryptedHistoryPrefix + "short")},
		{name: "swapped history", filename: "another-history.json", key: key, data: encrypted},
		{name: "corrupt legacy JSON", key: key, data: []byte(`{"version":1,"chats":`)},
		{name: "unsupported legacy version", key: key, data: []byte(`{"version":99,"chats":{}}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			filename := test.filename
			if filename == "" {
				filename = "history.json"
			}
			path := filepath.Join(privateStorageDir(t), filename)
			if err := os.WriteFile(path, test.data, 0o600); err != nil {
				t.Fatal(err)
			}
			client := New(config.Config{LLMEnabled: true, LLMHistoryFile: path, StorageEncryptionKey: test.key})
			if client.historyErr == nil {
				t.Fatal("invalid history did not block the client")
			}
			client.http.Transport = tikTokTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("unavailable history must block HTTP requests")
				return nil, nil
			})
			if _, err := client.Ask(context.Background(), Request{ChatID: 42, Text: "new question"}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
				t.Fatalf("Ask did not report protected history: %v", err)
			}
			// Exercise the guards even if a failed migration had populated memory.
			client.history[42] = []chatMessage{{Role: "user", Content: "kept in memory"}}
			if client.Reset(42) {
				t.Fatal("reset accepted unavailable history")
			}
			client.saveHistory(42, "replacement", "replacement")
			if err := client.persistHistoryLocked(); err == nil {
				t.Fatal("persist accepted unavailable history")
			}
			if len(client.history[42]) != 1 || client.history[42][0].Content != "kept in memory" {
				t.Fatal("failed history operation changed in-memory data")
			}
			stored, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(stored, test.data) {
				t.Fatalf("unreadable history was overwritten: %v", err)
			}
		})
	}
}

func privateStorageDir(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private")
	if err := privatefile.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRollingSummaryPersistsInjectsExpiresAndResets(t *testing.T) {
	path := filepath.Join(privateStorageDir(t), "history.json")
	key := bytes.Repeat([]byte{21}, 32)
	summaryPromptSeen := ""
	nextSummary := "Обсуждали переезд бота на Go и выбор SQLite."
	summaryStarted := make(chan struct{}, 1)
	releaseSummary := make(chan struct{})
	blockSummary := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		if len(payload.Messages) > 0 && strings.Contains(payload.Messages[0].Content, "Newly evicted") ||
			(len(payload.Messages) > 1 && strings.Contains(payload.Messages[1].Content, "Newly evicted messages")) {
			if blockSummary {
				select {
				case summaryStarted <- struct{}{}:
				default:
				}
				<-releaseSummary
			}
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, nextSummary)
			return
		}
		if len(payload.Messages) > 0 {
			summaryPromptSeen = payload.Messages[0].Content
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"Ок!"}}]}`)
	}))
	defer server.Close()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := config.Config{
		LLMEnabled:           true,
		LLMBaseURL:           server.URL,
		LLMAPIKey:            "test",
		LLMModel:             "test",
		LLMTimeout:           2 * time.Second,
		LLMMaxTokens:         100,
		LLMMaxHistory:        2,
		LLMHistoryFile:       path,
		LLMRollingSummary:    true,
		StorageEncryptionKey: key,
	}
	client := New(cfg)
	client.now = func() time.Time { return now }

	// 2 turns = 4 messages > LLMMaxHistory(2), so turn 1 is evicted and summarized.
	client.saveHistory(42, "Давай перепишем бота на Go", "Отличная идея, возьмём SQLite.")
	client.saveHistory(42, "Какой тест написать?", "Начнём с тестов памяти.")
	client.WaitSummaries()

	// Reload from encrypted disk and verify the rolling summary survived and injects into Ask.
	reloaded := New(cfg)
	reloaded.now = func() time.Time { return now.Add(time.Hour) }
	if _, err := reloaded.Ask(context.Background(), Request{ChatID: 42, Text: "Продолжай"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summaryPromptSeen, nextSummary) {
		t.Fatalf("summary was not injected into system prompt: %q", summaryPromptSeen)
	}

	// After 25 hours of idle time, the old summary must expire and not be injected.
	summaryPromptSeen = ""
	reloaded.now = func() time.Time { return now.Add(25 * time.Hour) }
	if _, err := reloaded.Ask(context.Background(), Request{ChatID: 42, Text: "Новая тема"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(summaryPromptSeen, nextSummary) {
		t.Fatalf("expired summary was still injected: %q", summaryPromptSeen)
	}

	// Reset during an in-flight rolling summary must discard its stale result.
	blockSummary = true
	nextSummary = "Устаревшая сводка"
	reloaded.now = func() time.Time { return now }
	reloaded.saveHistory(99, "Старое 1", "Ответ 1")
	reloaded.saveHistory(99, "Старое 2", "Ответ 2")
	<-summaryStarted
	if !reloaded.Reset(99) {
		t.Fatal("Reset should report existing history")
	}
	close(releaseSummary)
	reloaded.WaitSummaries()

	reloaded.mu.Lock()
	_, exists := reloaded.summaries[99]
	reloaded.mu.Unlock()
	if exists {
		t.Fatal("in-flight summary wrote back after Reset")
	}
}
