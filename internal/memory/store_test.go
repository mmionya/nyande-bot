package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestStore(t *testing.T, maximum int) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "memory.db"), maximum)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestRememberRecallAndScope(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, 10)
	first, created, err := store.Remember(ctx, 1, 7, "Илья", "  Любит   зелёный чай  ")
	if err != nil || !created || first.Content != "Любит зелёный чай" {
		t.Fatalf("unexpected first memory: %#v created=%t err=%v", first, created, err)
	}
	repeated, created, err := store.Remember(ctx, 1, 7, "Илья", "Любит зелёный чай")
	if err != nil || created || repeated.ID != first.ID {
		t.Fatalf("duplicate was not refreshed: %#v created=%t err=%v", repeated, created, err)
	}
	_, _, _ = store.Remember(ctx, 1, 8, "Катя", "Любит кофе")
	_, _, _ = store.Remember(ctx, 2, 7, "Илья", "Любит какао")

	memories, err := store.Recall(ctx, 1, 7, "какой чай я люблю?", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(memories) != 1 || memories[0].ID != first.ID {
		t.Fatalf("scope or FTS recall failed: %#v", memories)
	}
}

func TestMaximumForgetAndPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	store, err := Open(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"first fact", "second fact", "third fact"} {
		if _, _, err := store.Remember(ctx, 3, 9, "User", content); err != nil {
			t.Fatal(err)
		}
	}
	items, err := store.List(ctx, 3, 9, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("maximum was not applied: %#v err=%v", items, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	items, err = reopened.List(ctx, 3, 9, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("memories did not persist: %#v err=%v", items, err)
	}
	if deleted, err := reopened.Forget(ctx, 3, 8, items[0].ID); err != nil || deleted {
		t.Fatalf("another user deleted memory: deleted=%t err=%v", deleted, err)
	}
	if deleted, err := reopened.Forget(ctx, 3, 9, items[0].ID); err != nil || !deleted {
		t.Fatalf("memory was not deleted: deleted=%t err=%v", deleted, err)
	}
	if count, err := reopened.ForgetAll(ctx, 3, 9); err != nil || count != 1 {
		t.Fatalf("forget all removed %d, err=%v", count, err)
	}
}

func TestSensitiveAndOversizedMemoriesAreRejected(t *testing.T) {
	store := openTestStore(t, 10)
	ctx := context.Background()
	for _, test := range []struct {
		content string
		want    error
	}{
		{"", ErrEmpty},
		{strings.Repeat("я", MaxContentRunes+1), ErrTooLong},
		{"мой пароль: hunter2", ErrSensitive},
		{"API key = sk-1234567890abcdefghijkl", ErrSensitive},
	} {
		if _, _, err := store.Remember(ctx, 1, 1, "", test.content); !errors.Is(err, test.want) {
			t.Errorf("Remember(%q) error=%v, want %v", test.content, err, test.want)
		}
	}
}

func TestPinnedLimitAlwaysRecalledAndSurvivesPrune(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, 6)
	for i := 1; i <= MaxPinnedPerScope; i++ {
		item, created, err := store.Save(ctx, Entry{
			ChatID: 1, UserID: 7, AddedBy: 7, UserName: "Илья",
			Content: fmt.Sprintf("Правило #%d", i), Kind: KindPinned,
		})
		if err != nil || !created || item.Kind != KindPinned {
			t.Fatalf("Save pinned #%d failed: item=%#v created=%t err=%v", i, item, created, err)
		}
	}
	if _, _, err := store.Save(ctx, Entry{
		ChatID: 1, UserID: 7, AddedBy: 7, UserName: "Илья",
		Content: "Шестое закреплённое", Kind: KindPinned,
	}); !errors.Is(err, ErrPinnedLimit) {
		t.Fatalf("expected ErrPinnedLimit, got %v", err)
	}
	// Saving more ordinary facts than maxPerScope must not evict pinned items.
	for i := 1; i <= 4; i++ {
		if _, _, err := store.Remember(ctx, 1, 7, "Илья", fmt.Sprintf("Обычный факт %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	recalled, err := store.Recall(ctx, 1, 7, "случайный вопрос", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(recalled) != MaxPinnedPerScope+1 {
		t.Fatalf("expected %d recalled (5 pinned + 1 fact), got %d: %#v", MaxPinnedPerScope+1, len(recalled), recalled)
	}
	for i := 0; i < MaxPinnedPerScope; i++ {
		if recalled[i].Kind != KindPinned {
			t.Fatalf("recalled[%d] is not pinned: %#v", i, recalled[i])
		}
	}
	// Refreshing a pinned memory as an ordinary fact keeps it pinned.
	refreshed, created, err := store.Remember(ctx, 1, 7, "Илья", "Правило #1")
	if err != nil || created || refreshed.Kind != KindPinned {
		t.Fatalf("refreshing pinned fact downgraded it: %#v created=%t err=%v", refreshed, created, err)
	}
}

func TestTemporaryMemoryExpiry(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, 10)
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	item, created, err := store.Save(ctx, Entry{
		ChatID: 1, UserID: 7, AddedBy: 7, UserName: "Илья",
		Content: "Болеет простудой", Kind: KindTemporary, TTL: 3 * 24 * time.Hour,
	})
	if err != nil || !created || item.Kind != KindTemporary || !item.ExpiresAt.Equal(now.Add(3*24*time.Hour)) {
		t.Fatalf("unexpected temporary memory: %#v created=%t err=%v", item, created, err)
	}
	if items, err := store.Recall(ctx, 1, 7, "простуда", 5); err != nil || len(items) != 1 {
		t.Fatalf("active temporary memory not recalled: %#v err=%v", items, err)
	}

	// Advance clock past expiry.
	now = now.Add(4 * 24 * time.Hour)
	if items, err := store.Recall(ctx, 1, 7, "простуда", 5); err != nil || len(items) != 0 {
		t.Fatalf("expired temporary memory still recalled: %#v err=%v", items, err)
	}
	if items, err := store.List(ctx, 1, 7, 10); err != nil || len(items) != 0 {
		t.Fatalf("expired temporary memory still listed: %#v err=%v", items, err)
	}
	if _, err := store.Get(ctx, 1, item.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired memory returned by Get: %v", err)
	}
	// Saving another memory purges expired rows from SQLite.
	if _, _, err := store.Remember(ctx, 1, 7, "Илья", "Пьёт чай"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM memories WHERE id = ?`, item.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired row was not purged: count=%d err=%v", count, err)
	}
}

func TestUpdateSearchUseCountAndChatScope(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, 10)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	city, _, err := store.Remember(ctx, 1, 7, "Илья", "Живёт в Алматы")
	if err != nil {
		t.Fatal(err)
	}
	dup, _, err := store.Remember(ctx, 1, 7, "Илья", "Живёт в Астане")
	if err != nil {
		t.Fatal(err)
	}
	// Rewriting dup to city's content merges them without violating UNIQUE constraint.
	merged, err := store.Update(ctx, 1, 7, dup.ID, Change{
		Content: "Живёт в Алматы",
		Kind:    KindTemporary,
		TTL:     2 * 24 * time.Hour,
	})
	if err != nil || merged.ID != dup.ID || merged.Kind != KindTemporary {
		t.Fatalf("Update merge failed: %#v err=%v", merged, err)
	}
	if _, err := store.Get(ctx, 1, city.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old duplicate was not removed on merge: err=%v", err)
	}
	if _, err := store.Update(ctx, 1, 7, 99999, Change{Content: "Нет такого"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Shared chat memory is isolated from individual users.
	shared, _, err := store.Save(ctx, Entry{
		ChatID: 1, UserID: ChatScope, AddedBy: 8, UserName: "Катя",
		Content: "В субботу киновечер", Kind: KindFact,
	})
	if err != nil || !shared.Shared() || shared.AddedBy != 8 {
		t.Fatalf("unexpected shared memory: %#v err=%v", shared, err)
	}
	if userItems, err := store.List(ctx, 1, 7, 10); err != nil || len(userItems) != 1 || userItems[0].ID != dup.ID {
		t.Fatalf("shared memory leaked into user list: %#v err=%v", userItems, err)
	}

	// Search finds via FTS and substring fallback (LIKE).
	if found, err := store.Search(ctx, 1, 7, "Алматы", 5); err != nil || len(found) != 1 {
		t.Fatalf("FTS Search failed: %#v err=%v", found, err)
	}
	if found, err := store.Search(ctx, 1, 7, "лмат", 5); err != nil || len(found) != 1 {
		t.Fatalf("LIKE fallback Search failed: %#v err=%v", found, err)
	}

	// Recall increments UseCount and LastUsedAt for non-pinned memories.
	now = now.Add(time.Hour)
	recalled, err := store.Recall(ctx, 1, ChatScope, "киновечер", 5)
	if err != nil || len(recalled) != 1 {
		t.Fatalf("chat Recall failed: %#v err=%v", recalled, err)
	}
	loaded, err := store.Get(ctx, 1, shared.ID)
	if err != nil || loaded.UseCount != 1 || !loaded.LastUsedAt.Equal(now) {
		t.Fatalf("UseCount/LastUsedAt not updated: %#v err=%v", loaded, err)
	}
}

func TestLegacySchemaMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE memories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER NOT NULL,
			user_id INTEGER NOT NULL,
			user_name TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL COLLATE NOCASE,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			UNIQUE(chat_id, user_id, content)
		)`,
		`INSERT INTO memories(chat_id, user_id, user_name, content, created_at, updated_at)
		 VALUES (5, 42, 'Саша', 'Любит Go', 1700000000, 1700000000)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	store, err := Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	items, err := store.Recall(ctx, 5, 42, "Go", 5)
	if err != nil || len(items) != 1 {
		t.Fatalf("migrated memory not recalled: %#v err=%v", items, err)
	}
	if items[0].AddedBy != 42 || items[0].Kind != KindFact || !items[0].ExpiresAt.IsZero() {
		t.Fatalf("unexpected migrated fields: %#v", items[0])
	}
	updated, err := store.Update(ctx, 5, 42, items[0].ID, Change{Kind: KindPinned})
	if err != nil || updated.Kind != KindPinned {
		t.Fatalf("failed to update migrated memory: %#v err=%v", updated, err)
	}
}
