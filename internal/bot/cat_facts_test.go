package bot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/downloader"
)

func TestCatFactCachePrefetchesAndFallsBackGracefully(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":["Факт 1","Факт 2","Факт 3","Факт 4"]}`))
	}))
	defer server.Close()

	cache := newCatFactCache(server.URL)
	f1 := cache.Next(context.Background())
	f2 := cache.Next(context.Background())
	if f1 != "Факт 1" || f2 != "Факт 2" {
		t.Fatalf("unexpected facts: %q, %q", f1, f2)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 batch HTTP fetch for first 2 facts, got %d", hits.Load())
	}

	// Failed endpoint returns empty string without error.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	if got := newCatFactCache(bad.URL).Next(context.Background()); got != "" {
		t.Fatalf("expected empty fact on HTTP 500, got %q", got)
	}
}

func TestDownloadProgressStatusWithCatFactFooter(t *testing.T) {
	got := formatDownloadProgressStatusWithFooter(
		"Скачиваю… :3",
		"Обрабатываю… :3",
		downloader.DownloadProgress{Phase: "downloading", Percent: 50},
		"Кошки спят 70% жизни",
	)
	want := "Скачиваю… :3\n[█████░░░░░] 50%\n\n=^. .^= Кошки спят 70% жизни"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	plain := formatDownloadProgressStatusWithFooter(
		"Скачиваю… :3",
		"Обрабатываю… :3",
		downloader.DownloadProgress{Phase: "downloading", Percent: 50},
		"",
	)
	if strings.Contains(plain, "=^. .^=") {
		t.Fatalf("empty footer should not append cat prefix: %q", plain)
	}
}

func TestCatFactsSettingPersistsAndOverridesGlobalDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm.json")
	settings, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	b := &Bot{
		cfg:       config.Config{DownloadCatFactsEnabled: true},
		llmConfig: settings,
	}
	if !b.catFactsEnabled(-100) {
		t.Fatal("should inherit global enabled default")
	}
	if err := settings.SetCatFactsEnabled(-100, false); err != nil {
		t.Fatal(err)
	}
	if b.catFactsEnabled(-100) || !b.catFactsEnabled(-200) {
		t.Fatal("per-chat override did not isolate chat -100")
	}

	reloaded, err := loadLLMChatSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.CatFactsEnabled(-100, true) {
		t.Fatal("disabled cat facts did not survive reload")
	}
	if !reloaded.CatFactsEnabled(-200, true) {
		t.Fatal("unset chat should keep fallback=true after reload")
	}
}

func TestCatFactToolReturnsFetchedFact(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":["У кошек 32 мышцы в каждом ухе"]}`))
	}))
	defer server.Close()

	b := &Bot{catFacts: newCatFactCache(server.URL)}
	tool := b.catFactTool()
	out, err := tool.Execute(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if out != "У кошек 32 мышцы в каждом ухе" {
		t.Fatalf("unexpected tool output: %q", out)
	}
}
