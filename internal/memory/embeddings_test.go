package memory

import (
	"context"
	"testing"
	"time"
)

func TestSemanticRecallSearchAndUpdateClearsEmbedding(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, 10)

	pinned, _, err := store.Save(ctx, Entry{
		ChatID: 1, UserID: 7, AddedBy: 7, UserName: "Илья",
		Content: "Отвечай кратко", Kind: KindPinned,
	})
	if err != nil {
		t.Fatal(err)
	}
	goDev, _, err := store.Remember(ctx, 1, 7, "Илья", "Пишет бэкенд на Go")
	if err != nil {
		t.Fatal(err)
	}
	tea, _, err := store.Remember(ctx, 1, 7, "Илья", "Любит зелёный чай")
	if err != nil {
		t.Fatal(err)
	}
	otherModel, _, err := store.Remember(ctx, 1, 7, "Илья", "Играет в шахматы")
	if err != nil {
		t.Fatal(err)
	}

	const model = "openai/text-embedding-3-small"
	if err := store.SetEmbedding(ctx, goDev.ID, model, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmbedding(ctx, tea.ID, model, []float32{0, 1, 0}); err != nil {
		t.Fatal(err)
	}
	// Stored under a different model must be ignored during similarity matching.
	if err := store.SetEmbedding(ctx, otherModel.ID, "other/model", []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}

	missing, err := store.MissingEmbeddings(ctx, model, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 2 {
		t.Fatalf("expected 2 memories missing %s embedding (pinned + otherModel), got %d: %#v", model, len(missing), missing)
	}

	// Query has zero keyword overlap with "Пишет бэкенд на Go", but matches its vector.
	recalled, err := store.RecallSemantic(ctx, 1, 7, "посоветуй ноут для кодинга", []float32{0.98, 0.05, 0}, model, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(recalled) != 2 || recalled[0].ID != pinned.ID || recalled[1].ID != goDev.ID {
		t.Fatalf("semantic recall failed: %#v", recalled)
	}

	// SearchSemantic also finds by vector similarity without keyword overlap.
	found, err := store.SearchSemantic(ctx, 1, 7, "разработка", []float32{0.99, 0.01, 0}, model, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != goDev.ID {
		t.Fatalf("semantic search failed: %#v", found)
	}

	// Updating content clears stale embedding so MissingEmbeddings picks it up again.
	if _, err := store.Update(ctx, 1, 7, goDev.ID, Change{Content: "Пишет бэкенд на Rust"}); err != nil {
		t.Fatal(err)
	}
	missing, err = store.MissingEmbeddings(ctx, model, 10)
	if err != nil {
		t.Fatal(err)
	}
	sawGoDev := false
	for _, m := range missing {
		if m.ID == goDev.ID {
			sawGoDev = true
		}
	}
	if !sawGoDev {
		t.Fatalf("updated memory was not marked for re-embedding: %#v", missing)
	}
}

func TestSleepSettingsCRUD(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, 10)

	def, err := store.GetSleepSettings(ctx, -100)
	if err != nil || def.Enabled || def.LastMessageID != 0 || !def.LastRunAt.IsZero() {
		t.Fatalf("unexpected default sleep settings: %#v err=%v", def, err)
	}

	if err := store.SetSleepEnabled(ctx, -100, true, 50); err != nil {
		t.Fatal(err)
	}
	enabled, err := store.ListSleepEnabledChats(ctx)
	if err != nil || len(enabled) != 1 || enabled[0].ChatID != -100 || !enabled[0].Enabled || enabled[0].LastMessageID != 50 {
		t.Fatalf("unexpected enabled chats: %#v err=%v", enabled, err)
	}

	ranAt := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	if err := store.MarkSleepRan(ctx, -100, 120, ranAt); err != nil {
		t.Fatal(err)
	}
	// Cursor must not move backward even if a smaller message ID is passed.
	if err := store.MarkSleepRan(ctx, -100, 80, ranAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSleepSettings(ctx, -100)
	if err != nil || !got.Enabled || got.LastMessageID != 120 || got.LastRunAt.IsZero() {
		t.Fatalf("unexpected sleep settings after run: %#v err=%v", got, err)
	}

	if err := store.SetSleepEnabled(ctx, -100, false, 0); err != nil {
		t.Fatal(err)
	}
	enabled, err = store.ListSleepEnabledChats(ctx)
	if err != nil || len(enabled) != 0 {
		t.Fatalf("disabled chat still listed: %#v err=%v", enabled, err)
	}
	got, err = store.GetSleepSettings(ctx, -100)
	if err != nil || got.Enabled || got.LastMessageID != 120 {
		t.Fatalf("disabling sleep clobbered cursor: %#v err=%v", got, err)
	}
}
