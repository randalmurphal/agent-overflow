package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"agent-overflow/internal/threadmode"
)

// A read a screen makes stamps through the target it showed and no further:
// news the computer recorded after that target stays unread however late
// the write runs, a flag raised after it keeps its notification, and a
// target past what the computer holds is clamped to what it holds.
func TestMarkThreadReadShownStopsAtWhatTheScreenShowed(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UnixMilli() + 60_000
	newThread := func(t *testing.T, s *Store, id string) {
		t.Helper()
		if err := s.CreateThread(makeThread(id, "claude")); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
	}
	read := func(t *testing.T, s *Store, id string) Thread {
		t.Helper()
		got, err := s.GetThread(id)
		if err != nil {
			t.Fatalf("GetThread: %v", err)
		}
		return got
	}

	t.Run("a flag raised after the shown target stays pending", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-flag-later")
		insertCompletedTurn(t, s, "shown-flag-later", "turn-1", base-1000, base)
		if _, _, err := s.SetThreadAttention("shown-flag-later", AttentionReview, "PR ready", base+500); err != nil {
			t.Fatal(err)
		}
		row, changed, flagRead, err := s.MarkThreadReadShown(ctx, "shown-flag-later", base)
		if err != nil || !changed || flagRead {
			t.Fatalf("MarkThreadReadShown = changed %v, flagRead %v, err %v; want a stamp that reads no flag", changed, flagRead, err)
		}
		if row.LastReadAt == nil || *row.LastReadAt != base {
			t.Fatalf("LastReadAt = %v, want the shown target %d", row.LastReadAt, base)
		}
		if !read(t, s, "shown-flag-later").AttentionPending() {
			t.Fatal("the flag raised after the shown target was read")
		}
	})

	t.Run("a flag the screen showed is read", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-flag")
		if _, _, err := s.SetThreadAttention("shown-flag", AttentionReview, "PR ready", base); err != nil {
			t.Fatal(err)
		}
		_, changed, flagRead, err := s.MarkThreadReadShown(ctx, "shown-flag", base)
		if err != nil || !changed || !flagRead {
			t.Fatalf("MarkThreadReadShown = changed %v, flagRead %v, err %v; want the flag read", changed, flagRead, err)
		}
		if read(t, s, "shown-flag").AttentionPending() {
			t.Fatal("the shown flag is still pending")
		}
	})

	t.Run("a later completion stays unread", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-later-turn")
		insertCompletedTurn(t, s, "shown-later-turn", "turn-1", base-1000, base)
		if err := s.InsertTurn(Turn{TurnID: "turn-2", ThreadID: "shown-later-turn", TurnIndex: 1, StartedAt: base + 100}); err != nil {
			t.Fatalf("InsertTurn: %v", err)
		}
		if err := s.UpdateTurnCompleted("turn-2", base+1000, "end_turn", "", "", ""); err != nil {
			t.Fatalf("UpdateTurnCompleted: %v", err)
		}
		if _, _, _, err := s.MarkThreadReadShown(ctx, "shown-later-turn", base); err != nil {
			t.Fatal(err)
		}
		got := read(t, s, "shown-later-turn")
		if got.LastReadAt == nil || *got.LastReadAt != base {
			t.Fatalf("LastReadAt = %v, want %d, short of the later completion %d", got.LastReadAt, base, base+1000)
		}
	})

	t.Run("a target past what the computer holds is clamped", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-forged")
		insertCompletedTurn(t, s, "shown-forged", "turn-1", base-1000, base)
		row, _, _, err := s.MarkThreadReadShown(ctx, "shown-forged", base+24*time.Hour.Milliseconds())
		if err != nil {
			t.Fatal(err)
		}
		if row.LastReadAt == nil || *row.LastReadAt != base {
			t.Fatalf("LastReadAt = %v, want the newest news the computer holds, %d", row.LastReadAt, base)
		}
	})

	t.Run("the marker never moves back", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-behind")
		insertCompletedTurn(t, s, "shown-behind", "turn-1", base-1000, base)
		setReadMarker(t, s, "shown-behind", int64Ptr(base))
		if _, changed, _, err := s.MarkThreadReadShown(ctx, "shown-behind", base-500); err != nil || changed {
			t.Fatalf("MarkThreadReadShown behind the marker = changed %v, err %v; want no change", changed, err)
		}
		if got := read(t, s, "shown-behind"); got.LastReadAt == nil || *got.LastReadAt != base {
			t.Fatalf("LastReadAt = %v, want %d kept", got.LastReadAt, base)
		}
	})

	t.Run("an error with no turn of its own is read through its time", func(t *testing.T) {
		s := newTestStore(t)
		const id = "shown-orphan-error"
		newImportTargetThread(t, s, id)
		errorAt := base + 2000
		if err := s.ApplyImportBatch(id, ImportBatch{
			Turns: []Turn{{TurnID: id + ":0", ThreadID: id, TurnIndex: 0, StartedAt: errorAt - 100}},
			Rows: []ImportRow{{Item: Item{
				ID: "imp-error", TurnIndex: 0, ItemIndex: 0,
				Kind: "error", Role: "assistant", Status: "completed", Summary: "imported failure",
				CreatedAt: errorAt, UpdatedAt: errorAt,
			}}},
		}); err != nil {
			t.Fatalf("ApplyImportBatch: %v", err)
		}
		before := read(t, s, id)
		if !before.HasFailedTurn || before.NewestTurnErrorAt == nil || *before.NewestTurnErrorAt != errorAt {
			t.Fatalf("row = failed %v, error at %v; want failed with the error's time %d", before.HasFailedTurn, before.NewestTurnErrorAt, errorAt)
		}
		if _, _, _, err := s.MarkThreadReadShown(ctx, id, errorAt-1); err != nil {
			t.Fatal(err)
		}
		if !read(t, s, id).HasFailedTurn {
			t.Fatal("a target short of the error read it")
		}
		if _, _, _, err := s.MarkThreadReadShown(ctx, id, errorAt); err != nil {
			t.Fatal(err)
		}
		if read(t, s, id).HasFailedTurn {
			t.Fatal("the shown error is still unread")
		}
	})

	// A never-tracked row (NULL marker, which reads as read) gets a
	// baseline from the screen's read, so the first news after it is
	// unread. News that landed before the write ran is not news the screen
	// showed: the marker becomes 0, explicit unread.
	t.Run("a never-tracked thread with nothing to read gets a baseline", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-baseline")
		setReadMarker(t, s, "shown-baseline", nil)
		before := nowMillis()
		row, changed, _, err := s.MarkThreadReadShown(ctx, "shown-baseline", 0)
		if err != nil || !changed {
			t.Fatalf("MarkThreadReadShown = changed %v, err %v; want a baseline", changed, err)
		}
		if row.LastReadAt == nil || *row.LastReadAt < before {
			t.Fatalf("LastReadAt = %v, want a baseline at or after %d", row.LastReadAt, before)
		}
		insertCompletedTurn(t, s, "shown-baseline", "turn-1", base-1000, base)
		if got := read(t, s, "shown-baseline"); got.LastReadAt == nil || *got.LastReadAt >= base {
			t.Fatalf("LastReadAt = %v, want the first completion %d unread", got.LastReadAt, base)
		}
	})

	t.Run("a never-tracked thread whose news landed first is unread", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-baseline-late")
		setReadMarker(t, s, "shown-baseline-late", nil)
		insertCompletedTurn(t, s, "shown-baseline-late", "turn-1", base-1000, base)
		if _, _, _, err := s.MarkThreadReadShown(ctx, "shown-baseline-late", 0); err != nil {
			t.Fatal(err)
		}
		if got := read(t, s, "shown-baseline-late"); got.LastReadAt == nil || *got.LastReadAt != 0 {
			t.Fatalf("LastReadAt = %v, want 0: the completion landed after the screen looked", got.LastReadAt)
		}
	})

	t.Run("a thread this computer may not change is refused", func(t *testing.T) {
		s := newTestStore(t)
		newThread(t, s, "shown-holder")
		if _, err := s.db.Exec(`UPDATE threads SET mode = ? WHERE id = ?`, threadmode.ModeHolder, "shown-holder"); err != nil {
			t.Fatalf("make holder: %v", err)
		}
		if _, _, _, err := s.MarkThreadReadShown(ctx, "shown-holder", base); !errors.Is(err, ErrThreadReadRefused) {
			t.Fatalf("MarkThreadReadShown on a holder = %v, want ErrThreadReadRefused", err)
		}
	})
}
