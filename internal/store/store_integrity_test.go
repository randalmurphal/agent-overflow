package store

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/threadmode"

	"github.com/google/uuid"
)

// TestPayloadReadsSeeConsistentSnapshotUnderConcurrentReplaceAndAppend pins C9:
// GetPayloadData and GetPayloadChunk run inside readSnapshot so base blob,
// payloadLengths, and appended chunks always reflect one SQLite WAL snapshot.
func TestPayloadReadsSeeConsistentSnapshotUnderConcurrentReplaceAndAppend(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustCreateThread(t, s, "t1")

	const payloadID = "p-stream"
	initial := bytes.Repeat([]byte("A"), 2048)
	if _, err := s.UpsertItem(Item{
		ID: "i1", ThreadID: "t1", TurnIndex: 0, ItemIndex: 0,
		Kind: "command_result", Role: "assistant", Status: "running",
		Summary: "cmd", PayloadID: payloadID, CreatedAt: 1, UpdatedAt: 1,
	}, &Payload{
		ID: payloadID, Kind: "command_output", Meta: `{}`, Data: initial, CreatedAt: 1,
	}); err != nil {
		t.Fatalf("seed payload: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Writer alternates full replacements (varying sizes and fill bytes) with
	// chunk appends carrying the same generation fill byte. Any torn read
	// mixing base from generation N with chunks or lengths from generation M
	// will contain mixed bytes or mismatched chunk/total bounds.
	wg.Add(1)
	go func() {
		defer wg.Done()
		gens := []struct {
			ch       byte
			baseSize int
			chunks   int
		}{
			{'A', 4096, 3},
			{'B', 64, 1},
			{'C', 8192, 2},
			{'D', 32, 4},
		}
		for i := 0; i < 60; i++ {
			g := gens[i%len(gens)]
			base := bytes.Repeat([]byte{g.ch}, g.baseSize)
			if err := s.ReplacePayloadData("t1", payloadID, base, `{}`, int64(i+2)); err != nil {
				errCh <- err
				stop.Store(true)
				return
			}
			chunk := bytes.Repeat([]byte{g.ch}, 256)
			for c := 0; c < g.chunks; c++ {
				if err := s.AppendPayloadData("t1", payloadID, chunk, `{}`, int64(i+2)); err != nil {
					errCh <- err
					stop.Store(true)
					return
				}
			}
		}
		stop.Store(true)
	}()

	checkUniform := func(label string, b []byte) {
		if len(b) == 0 {
			return
		}
		first := b[0]
		for idx, c := range b {
			if c != first {
				t.Errorf("%s saw torn payload at byte %d: got %q after %q (len=%d)", label, idx, c, first, len(b))
				stop.Store(true)
				return
			}
		}
	}

	// Reader 1: GetPayloadData
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			data, err := s.GetPayloadData("t1", payloadID)
			if err != nil {
				errCh <- err
				stop.Store(true)
				return
			}
			if len(data) == 0 {
				t.Errorf("GetPayloadData returned empty payload")
				stop.Store(true)
				return
			}
			checkUniform("GetPayloadData", data)
		}
	}()

	// Reader 2: GetPayloadChunk spanning base + chunk boundaries
	wg.Add(1)
	go func() {
		defer wg.Done()
		offsets := []int{0, 16, 48, 2000, 4000}
		for iter := 0; !stop.Load(); iter++ {
			off := offsets[iter%len(offsets)]
			const maxBytes = 1024
			chunk, total, eof, err := s.GetPayloadChunk("t1", payloadID, off, maxBytes)
			if err != nil {
				errCh <- err
				stop.Store(true)
				return
			}
			if off >= total {
				if len(chunk) != 0 || !eof {
					t.Errorf("GetPayloadChunk(off=%d) >= total=%d returned len=%d eof=%v", off, total, len(chunk), eof)
					stop.Store(true)
					return
				}
				continue
			}
			wantLen := total - off
			if wantLen > maxBytes {
				wantLen = maxBytes
			}
			if len(chunk) != wantLen {
				t.Errorf("GetPayloadChunk(off=%d, max=%d) total=%d returned len=%d, want %d (torn length vs data)", off, maxBytes, total, len(chunk), wantLen)
				stop.Store(true)
				return
			}
			if eof != (off+len(chunk) >= total) {
				t.Errorf("GetPayloadChunk eof=%v inconsistent with off=%d len=%d total=%d", eof, off, len(chunk), total)
				stop.Store(true)
				return
			}
			checkUniform("GetPayloadChunk", chunk)
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent payload read/write error: %v", err)
	}
}

// TestRollbackImportedThreadDrainsPostCutRowsBeforeRetiringToHolder pins C8:
// rolling back an imported thread read by a pointer fork drains items (plus
// their payloads and thread_search_rows) at/after maxReaderCutTx before
// retiring the thread to a holder.
func TestRollbackImportedThreadDrainsPostCutRowsBeforeRetiringToHolder(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	src := makeThread("imp-src", "claude")
	src.ImportSource = "claude"
	if err := s.CreateThread(src); err != nil {
		t.Fatalf("create imported thread: %v", err)
	}

	// Pre-cut turn 0 (shown by fork) and post-cut turns 1..2 (must be drained).
	for turn := 0; turn < 3; turn++ {
		doneAt := int64(turn + 10)
		if err := s.InsertTurn(Turn{
			TurnID:      "imp-turn-" + string(rune('0'+turn)),
			ThreadID:    "imp-src",
			TurnIndex:   turn,
			StartedAt:   int64(turn + 1),
			CompletedAt: &doneAt,
		}); err != nil {
			t.Fatalf("InsertTurn %d: %v", turn, err)
		}
		itemID := "item-" + string(rune('0'+turn))
		payloadID := "pay-" + string(rune('0'+turn))
		if _, err := s.UpsertItem(Item{
			ID: itemID, ThreadID: "imp-src", TurnIndex: turn, ItemIndex: 0,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: "turn summary " + itemID, PayloadID: payloadID,
			CreatedAt: int64(turn + 1), UpdatedAt: int64(turn + 1),
		}, &Payload{
			ID: payloadID, Kind: "assistant_text", Meta: `{}`, Data: []byte("body " + itemID), CreatedAt: int64(turn + 1),
		}); err != nil {
			t.Fatalf("insert turn %d item: %v", turn, err)
		}
	}

	if err := s.BuildSearchIndex(context.Background()); err != nil {
		t.Fatalf("BuildSearchIndex: %v", err)
	}

	// Fork reads only turn 0 (ThroughTurn=0 -> cut at turn=1, item=0).
	cutTurn := 0
	mustPointerFork(t, s, "imp-src", "imp-fork", ForkCut{ThroughTurn: &cutTurn})

	if err := s.RollbackImportedThread("imp-src"); err != nil {
		t.Fatalf("RollbackImportedThread: %v", err)
	}

	// Source must now be a holder.
	var mode string
	if err := s.db.QueryRow(`SELECT mode FROM threads WHERE id = 'imp-src'`).Scan(&mode); err != nil {
		t.Fatalf("inspect retired source mode: %v", err)
	}
	if mode != threadmode.ModeHolder {
		t.Fatalf("source mode = %q, want %q", mode, threadmode.ModeHolder)
	}

	// No post-cut items may remain on the holder.
	var postCutItems int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM items WHERE thread_id = 'imp-src' AND (turn_index, item_index) >= (1, 0)`).Scan(&postCutItems); err != nil {
		t.Fatalf("count post-cut items: %v", err)
	}
	if postCutItems != 0 {
		t.Fatalf("post-cut orphan items remaining = %d, want 0", postCutItems)
	}

	// No post-cut payloads may remain on the holder.
	var postCutPayloads int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM payloads WHERE thread_id = 'imp-src' AND id IN ('pay-1', 'pay-2')`).Scan(&postCutPayloads); err != nil {
		t.Fatalf("count post-cut payloads: %v", err)
	}
	if postCutPayloads != 0 {
		t.Fatalf("post-cut orphan payloads remaining = %d, want 0", postCutPayloads)
	}

	// No post-cut thread_search_rows may remain on the holder.
	var postCutSearch int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_search_rows WHERE thread_id = 'imp-src' AND item_id IN ('item-1', 'item-2')`).Scan(&postCutSearch); err != nil {
		t.Fatalf("count post-cut search rows: %v", err)
	}
	if postCutSearch != 0 {
		t.Fatalf("post-cut orphan search rows remaining = %d, want 0", postCutSearch)
	}

	// Pre-cut item and payload remain intact and readable through the fork.
	forkItems, err := s.ListItems("imp-fork")
	if err != nil {
		t.Fatalf("ListItems(imp-fork): %v", err)
	}
	if len(forkItems) != 1 || forkItems[0].ID != "item-0" {
		t.Fatalf("fork items = %+v, want [item-0]", forkItems)
	}
	if data, err := s.GetPayloadData("imp-fork", "pay-0"); err != nil || string(data) != "body item-0" {
		t.Fatalf("fork pre-cut payload = %q err=%v, want %q", string(data), err, "body item-0")
	}
}

// TestDeleteThreadEvictsPendingSubagentCardsAndHolderStampsStayFrozen pins C11-e:
//  1. Deleting a thread with pending subagent card accumulators evicts its
//     *cardThread entry so nothing leaks in s.cards.threads.
//  2. Retiring a thread to a holder evicts its card entry AND direct flush /
//     flushSubagentStampSQL cannot mutate frozen holder stamps.
func TestDeleteThreadEvictsPendingSubagentCardsAndHolderStampsStayFrozen(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	// Case 1: Delete a thread with pending accumulators and an open card handle.
	mustCreateThread(t, s, "del-cards")
	if err := s.InsertItem(Item{
		ID: "launch-1", ThreadID: "del-cards", TurnIndex: 0, ItemIndex: 0,
		Kind: "tool_call", Role: "assistant", Status: "running",
		ToolName: "Agent", Summary: "Agent: work", Meta: `{"toolName":"Agent"}`,
		CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("insert launch: %v", err)
	}
	card, err := s.OpenSubagentCard("del-cards", "launch-1")
	if err != nil {
		t.Fatalf("OpenSubagentCard: %v", err)
	}
	if err := s.InsertItem(Item{
		ID: "child-1", ThreadID: "del-cards", TurnIndex: 0, ItemIndex: 1,
		Kind: "tool_call", Role: "assistant", Status: "completed",
		ParentID: "launch-1", ToolName: "Read", Summary: "Read a.go", Meta: `{"toolName":"Read"}`,
		SubagentCard: card, CreatedAt: 2, UpdatedAt: 2,
	}); err != nil {
		t.Fatalf("insert child: %v", err)
	}
	if !s.SubagentCardPending("del-cards", "launch-1") {
		t.Fatalf("prerequisite: expected pending subagent card accumulator before delete")
	}
	if err := s.DeleteThread("del-cards"); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if s.cards.holds("del-cards") {
		t.Fatalf("s.cards still holds leaked *cardThread for deleted thread")
	}
	// Closing the stale handle afterward must be a clean no-op and leave no entry.
	if err := card.Close(); err != nil {
		t.Fatalf("closing stale card after thread delete: %v", err)
	}
	if s.cards.holds("del-cards") {
		t.Fatalf("s.cards leaked entry after closing stale card")
	}

	// Case 2: Retiring a thread to a holder freezes its clean stamps; neither
	// FlushSubagentCards nor flushSubagentStampSQL may mutate them.
	mustCreateThread(t, s, "holder-src")
	if err := s.InsertItem(Item{
		ID: "launch-h", ThreadID: "holder-src", TurnIndex: 0, ItemIndex: 0,
		Kind: "tool_call", Role: "assistant", Status: "running",
		ToolName: "Agent", Summary: "Agent: research", Meta: `{"toolName":"Agent"}`,
		CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("insert holder launch: %v", err)
	}
	if err := s.WithSubagentCard("holder-src", "launch-h", func(c *SubagentCard) error {
		return s.InsertItem(Item{
			ID: "child-h", ThreadID: "holder-src", TurnIndex: 0, ItemIndex: 1,
			Kind: "tool_call", Role: "assistant", Status: "completed",
			ParentID: "launch-h", ToolName: "Bash", Summary: "Bash: ls", Meta: `{"toolName":"Bash"}`,
			SubagentCard: c, CreatedAt: 2, UpdatedAt: 2,
		})
	}); err != nil {
		t.Fatalf("insert holder child: %v", err)
	}
	// Fork reads everything in turn 0.
	mustPointerFork(t, s, "holder-src", "holder-fork", ForkCut{})

	// Capture the clean stamp before retirement.
	var genBefore, countBefore int64
	if err := s.db.QueryRow(`SELECT gen, descendant_count FROM subagent_aggregates WHERE thread_id = 'holder-src' AND item_id = 'launch-h'`).Scan(&genBefore, &countBefore); err != nil {
		t.Fatalf("read clean stamp before retire: %v", err)
	}
	if countBefore != 1 {
		t.Fatalf("prerequisite: count = %d, want 1", countBefore)
	}

	// Retire holder-src via DeleteThread.
	if err := s.DeleteThread("holder-src"); err != nil {
		t.Fatalf("DeleteThread(holder-src): %v", err)
	}
	if s.cards.holds("holder-src") {
		t.Fatalf("s.cards still holds entry for retired holder")
	}

	// 2a. Direct flushSubagentStampSQL must update 0 rows on a holder.
	bogusValues := subagentStampValues{Count: sql.NullInt64{Int64: 999, Valid: true}}
	res, err := s.db.Exec(flushSubagentStampSQL, append(bogusValues.args(), "holder-src", "launch-h", genBefore)...)
	if err != nil {
		t.Fatalf("exec flushSubagentStampSQL on holder: %v", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 0 {
		t.Fatalf("flushSubagentStampSQL mutated holder stamp: rows=%d err=%v, want 0", n, err)
	}

	// 2b. Even if an accumulator is staged in memory for the holder,
	// FlushSubagentCards must NOT mutate the frozen stamp or bump history_rev.
	var revBefore int64
	if err := s.db.QueryRow(`SELECT history_rev FROM threads WHERE id = 'holder-src'`).Scan(&revBefore); err != nil {
		t.Fatalf("read holder history_rev: %v", err)
	}
	ct := s.cards.acquire("holder-src", true)
	ct.mu.Lock()
	ct.stamps = map[string]*cardStamp{
		"launch-h": {
			id:     "launch-h",
			exists: true,
			gen:    genBefore,
			state:  cardLive,
			stored: subagentStampValues{Count: sql.NullInt64{Int64: countBefore, Valid: true}},
			values: subagentStampValues{Count: sql.NullInt64{Int64: 777, Valid: true}},
		},
	}
	s.cards.release(ct)
	ct.mu.Unlock()

	if _, err := s.FlushSubagentCards("holder-src"); err != nil {
		t.Fatalf("FlushSubagentCards(holder-src): %v", err)
	}
	var countAfter, revAfter int64
	if err := s.db.QueryRow(`SELECT descendant_count FROM subagent_aggregates WHERE thread_id = 'holder-src' AND item_id = 'launch-h'`).Scan(&countAfter); err != nil {
		t.Fatalf("read holder stamp after flush: %v", err)
	}
	if err := s.db.QueryRow(`SELECT history_rev FROM threads WHERE id = 'holder-src'`).Scan(&revAfter); err != nil {
		t.Fatalf("read holder history_rev after flush: %v", err)
	}
	if countAfter != countBefore {
		t.Fatalf("holder stamp mutated: got %d, want %d", countAfter, countBefore)
	}
	if revAfter != revBefore {
		t.Fatalf("holder history_rev bumped: got %d, want %d", revAfter, revBefore)
	}
	if s.cards.holds("holder-src") {
		t.Fatalf("holder card entry not collected after no-op flush")
	}
}

// TestRefusedRestoreNeverExposesDisabledForeignKeys pins C1: refusal checks run
// before PRAGMA foreign_keys=OFF on a pinned connection, so concurrent pool
// writers never observe foreign_keys=0 during or after a refused RestoreFrom.
func TestRefusedRestoreNeverExposesDisabledForeignKeys(t *testing.T) {
	t.Parallel()
	st := snapshotTestStore(t)
	seedSnapshotFixture(t, st, "t1", "initial")

	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := st.SnapshotTo(snap); err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}

	// Stage a pending draft recovery so RestoreFrom is refused.
	if err := st.StageThreadDraftRecovery(ThreadDraftRecovery{
		ThreadID: "t1", SendID: "edit-1", Content: "pending", Attachments: "[]",
	}); err != nil {
		t.Fatalf("StageThreadDraftRecovery: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		now := time.Now().UnixMilli()
		for i := 0; !stop.Load(); i++ {
			var fk int
			if err := st.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
				t.Errorf("probe PRAGMA foreign_keys: %v", err)
				return
			}
			if fk != 1 {
				t.Errorf("observed foreign_keys=%d on pool during refused RestoreFrom, want 1", fk)
				return
			}
			// An invalid FK insert must ALWAYS be rejected.
			err := st.CreateThread(Thread{
				ID: "bad-fk", ProjectID: "missing-project", Title: "x", Provider: "claude",
				Model: "m", WorkspacePath: "/w", Mode: "chat",
				RuntimeMode: "approval-required", ContextWindow: 200000,
				CreatedAt: now, UpdatedAt: now,
			})
			if err == nil {
				t.Errorf("FK-violating CreateThread succeeded during refused RestoreFrom (iter %d)", i)
				return
			}
		}
	}()

	for i := 0; i < 5; i++ {
		if _, err := st.RestoreFrom(snap); err == nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("attempt %d: RestoreFrom succeeded despite pending draft recovery", i)
		}
	}
	stop.Store(true)
	wg.Wait()

	// Final check after all refused restores finished.
	var fk int
	if err := st.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("post-refusal PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys after refused restore = %d, want 1", fk)
	}
}

// TestRestoreFromDoesNotDeadlockWithConcurrentBeginMirrorRead pins Must-Fix #1:
// RestoreFrom must release its pinned writer connection (DETACH, PRAGMA
// foreign_keys=ON verify, conn.Close) BEFORE calling forgetMirrorReads, so a
// concurrent BeginMirrorRead holding mirrorReads.mu while waiting for s.db
// cannot deadlock against it.
func TestRestoreFromDoesNotDeadlockWithConcurrentBeginMirrorRead(t *testing.T) {
	t.Parallel()
	s, _, root := newMirror(t)
	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := s.SnapshotTo(snap); err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); !stop.Load(); i++ {
			// Unseeded root IDs force BeginMirrorRead to query s.db while
			// holding mirrorReads.mu on every call.
			_, _ = s.BeginMirrorRead(root+i, 1_000+i)
			_, _ = s.BeginMirrorRead(root, 1_000+i)
		}
	}()

	done := make(chan error, 1)
	go func() {
		for i := 0; i < 6; i++ {
			if _, err := s.RestoreFrom(snap); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	select {
	case err := <-done:
		stop.Store(true)
		wg.Wait()
		if err != nil {
			t.Fatalf("RestoreFrom under concurrent BeginMirrorRead: %v", err)
		}
	case <-time.After(30 * time.Second):
		stop.Store(true)
		t.Fatal("RestoreFrom deadlocked against concurrent BeginMirrorRead")
	}
}

// TestRestoreFromRollsBackOnPostCopyFKViolation pins Worth-Fixing #2:
// when a snapshot introduces a disallowed post-copy FK violation, RestoreFrom
// refuses and rolls back cleanly, leaving existing live rows and identity
// untouched and PRAGMA foreign_keys=1.
func TestRestoreFromRollsBackOnPostCopyFKViolation(t *testing.T) {
	t.Parallel()
	st := snapshotTestStore(t)
	seedSnapshotFixture(t, st, "t1", "live original")

	snap := filepath.Join(t.TempDir(), "corrupt-snap.db")
	if err := st.SnapshotTo(snap); err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}

	// Corrupt the snapshot so threads.project_id references a missing project.
	raw, err := sql.Open("sqlite", snap)
	if err != nil {
		t.Fatalf("open snapshot raw: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		_ = raw.Close()
		t.Fatalf("disable fk on snapshot: %v", err)
	}
	if _, err := raw.Exec(`UPDATE threads SET project_id = 'ghost-project' WHERE id = 't1'`); err != nil {
		_ = raw.Close()
		t.Fatalf("corrupt snapshot thread project_id: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close corrupt snapshot: %v", err)
	}

	// Mutate live DB after snapshot so we can verify rollback keeps live state.
	if err := st.UpdateTitle("t1", "live kept title"); err != nil {
		t.Fatalf("UpdateTitle: %v", err)
	}
	idBefore, err := st.Identity()
	if err != nil {
		t.Fatalf("Identity before restore: %v", err)
	}

	if _, err := st.RestoreFrom(snap); err == nil {
		t.Fatal("RestoreFrom accepted a snapshot with broken foreign keys")
	}

	// Live row and identity must be untouched.
	gotThread, err := st.GetThread("t1")
	if err != nil {
		t.Fatalf("GetThread after failed restore: %v", err)
	}
	if gotThread.Title != "live kept title" {
		t.Errorf("live title = %q, want %q", gotThread.Title, "live kept title")
	}
	idAfter, err := st.Identity()
	if err != nil {
		t.Fatalf("Identity after failed restore: %v", err)
	}
	if idAfter != idBefore {
		t.Errorf("identity changed after rolled-back restore: before=%+v after=%+v", idBefore, idAfter)
	}
	// PRAGMA foreign_keys must remain enabled (1).
	var fk int
	if err := st.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("read PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys after rolled-back restore = %d, want 1", fk)
	}
}

// TestRollbackImportedThreadDrainsChunkBackedPostCutHistory pins Must-Fix #4:
// ApplyImportBatch writes chunk-backed history (thread_import_chunks /
// import_history_items). Rolling back a fork-read imported thread must drain
// post-cut chunk-backed rows (mid-chunk overrides, wholly post-cut chunk
// detach/GC, search rows) without disturbing shared chunks referenced by
// another thread.
func TestRollbackImportedThreadDrainsChunkBackedPostCutHistory(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	src := makeThread("chunk-src", "claude")
	src.ImportSource = "claude"
	if err := s.CreateThread(src); err != nil {
		t.Fatalf("create chunk-src: %v", err)
	}
	peer := makeThread("chunk-peer", "claude")
	peer.ImportSource = "claude"
	if err := s.CreateThread(peer); err != nil {
		t.Fatalf("create chunk-peer: %v", err)
	}

	makeBatch := func(threadID string, turns []int) ImportBatch {
		var b ImportBatch
		for _, turn := range turns {
			doneAt := int64(turn + 100)
			id := "c-item-" + string(rune('0'+turn))
			pid := "c-pay-" + string(rune('0'+turn))
			b.Turns = append(b.Turns, Turn{
				TurnID:      threadID + "-turn-" + string(rune('0'+turn)),
				ThreadID:    threadID,
				TurnIndex:   turn,
				StartedAt:   int64(turn + 1),
				CompletedAt: &doneAt,
			})
			b.Rows = append(b.Rows, ImportRow{
				Item: Item{
					ID: id, ThreadID: threadID, TurnIndex: turn, ItemIndex: 0,
					Kind: "assistant_text", Role: "assistant", Status: "completed",
					Summary: "chunk summary " + id, PayloadID: pid,
					CreatedAt: int64(turn + 1), UpdatedAt: int64(turn + 1),
				},
				Payload: &Payload{
					ID: pid, Kind: "assistant_text", Meta: `{}`,
					Data: []byte("chunk body " + id), CreatedAt: int64(turn + 1),
				},
			})
		}
		return b
	}

	// Chunk 1 (mid-chunk cut): turns 0 and 1 in one ApplyImportBatch chunk.
	if err := s.ApplyImportBatch("chunk-src", makeBatch("chunk-src", []int{0, 1})); err != nil {
		t.Fatalf("ApplyImportBatch chunk 1: %v", err)
	}
	// Chunk 2 (wholly post-cut, unshared): turn 2 in its own chunk.
	if err := s.ApplyImportBatch("chunk-src", makeBatch("chunk-src", []int{2})); err != nil {
		t.Fatalf("ApplyImportBatch chunk 2: %v", err)
	}
	// Chunk 3 (wholly post-cut, shared with peer): turn 3 imported into both
	// chunk-src and chunk-peer (identical content deduplicates to one shared chunk).
	if err := s.ApplyImportBatch("chunk-src", makeBatch("chunk-src", []int{3})); err != nil {
		t.Fatalf("ApplyImportBatch chunk 3 (src): %v", err)
	}
	if err := s.ApplyImportBatch("chunk-peer", makeBatch("chunk-peer", []int{3})); err != nil {
		t.Fatalf("ApplyImportBatch chunk 3 (peer): %v", err)
	}

	// Verify chunk 2 and chunk 3 exist and chunk 3 is shared across both threads.
	var chunk2ID, chunk3ID string
	if err := s.db.QueryRow(`SELECT chunk_id FROM thread_import_chunks WHERE thread_id = 'chunk-src' AND min_turn_index = 2`).Scan(&chunk2ID); err != nil {
		t.Fatalf("lookup chunk 2: %v", err)
	}
	if err := s.db.QueryRow(`SELECT chunk_id FROM thread_import_chunks WHERE thread_id = 'chunk-src' AND min_turn_index = 3`).Scan(&chunk3ID); err != nil {
		t.Fatalf("lookup chunk 3: %v", err)
	}
	var sharedRefs int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_import_chunks WHERE chunk_id = ?`, chunk3ID).Scan(&sharedRefs); err != nil || sharedRefs != 2 {
		t.Fatalf("prerequisite: chunk 3 refs = %d err=%v, want 2", sharedRefs, err)
	}

	if err := s.BuildSearchIndex(context.Background()); err != nil {
		t.Fatalf("BuildSearchIndex: %v", err)
	}

	// Pointer fork cuts mid-chunk-1 (keeps turn 0 only; turns 1, 2, 3 are post-cut).
	cutTurn := 0
	mustPointerFork(t, s, "chunk-src", "chunk-fork", ForkCut{ThroughTurn: &cutTurn})

	// Localize the single-row post-cut unshared chunk (chunk 2) via UpdateItemFields
	// before rollback so every row in chunk 2 is already in thread_import_item_overrides.
	// RollbackImportedThread must STILL detach and GC chunk 2 (not leave its chunk ref
	// and original payload pinned on the holder).
	localizedSummary := "localized post-cut summary"
	if _, err := s.UpdateItemFields("chunk-src", "c-item-2", ItemPartialUpdate{Summary: &localizedSummary}); err != nil {
		t.Fatalf("UpdateItemFields(c-item-2): %v", err)
	}
	var chunk2StillAttached int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_import_chunks WHERE thread_id = 'chunk-src' AND chunk_id = ?`, chunk2ID).Scan(&chunk2StillAttached); err != nil || chunk2StillAttached != 1 {
		t.Fatalf("prerequisite: localized chunk 2 ref count = %d err=%v, want 1", chunk2StillAttached, err)
	}

	if err := s.RollbackImportedThread("chunk-src"); err != nil {
		t.Fatalf("RollbackImportedThread(chunk-src): %v", err)
	}

	// Source became a holder with only turn 0 visible.
	var srcChunks int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_import_chunks WHERE thread_id = 'chunk-src'`).Scan(&srcChunks); err != nil {
		t.Fatalf("count src chunks: %v", err)
	}
	if srcChunks != 1 {
		t.Fatalf("chunk-src remaining chunk refs = %d, want 1 (only chunk 1 with mid-chunk override)", srcChunks)
	}

	// Wholly post-cut unshared chunk 2 (even though localized) must be detached
	// AND garbage-collected, and its localized item/payload must be removed.
	var chunk2Alive int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM import_history_chunks WHERE id = ?`, chunk2ID).Scan(&chunk2Alive); err != nil {
		t.Fatalf("check chunk 2 GC: %v", err)
	}
	if chunk2Alive != 0 {
		t.Fatalf("unshared localized post-cut chunk 2 still exists in import_history_chunks")
	}
	var localItem2 int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM items WHERE thread_id = 'chunk-src' AND id = 'c-item-2'`).Scan(&localItem2); err != nil || localItem2 != 0 {
		t.Fatalf("localized post-cut item c-item-2 still in items: count=%d err=%v", localItem2, err)
	}

	// Shared post-cut chunk 3 must be detached from chunk-src, while STILL
	// alive and readable from chunk-peer.
	var chunk3PeerRefs int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_import_chunks WHERE chunk_id = ? AND thread_id = 'chunk-peer'`, chunk3ID).Scan(&chunk3PeerRefs); err != nil || chunk3PeerRefs != 1 {
		t.Fatalf("peer reference to shared chunk 3 = %d err=%v, want 1", chunk3PeerRefs, err)
	}
	peerItems, err := s.ListItems("chunk-peer")
	if err != nil || len(peerItems) != 1 || peerItems[0].ID != "c-item-3" {
		t.Fatalf("peer items after src rollback = %+v err=%v, want [c-item-3]", peerItems, err)
	}
	if data, err := s.GetPayloadData("chunk-peer", "c-pay-3"); err != nil || string(data) != "chunk body c-item-3" {
		t.Fatalf("peer shared payload = %q err=%v, want %q", string(data), err, "chunk body c-item-3")
	}

	// No post-cut search rows may remain on chunk-src.
	var postCutSearch int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_search_rows WHERE thread_id = 'chunk-src' AND item_id IN ('c-item-1', 'c-item-2', 'c-item-3')`).Scan(&postCutSearch); err != nil {
		t.Fatalf("count post-cut search rows: %v", err)
	}
	if postCutSearch != 0 {
		t.Fatalf("post-cut search rows remaining on chunk-src = %d, want 0", postCutSearch)
	}

	// Fork still reads turn 0 and its payload cleanly, and never sees turn 1..3.
	forkItems, err := s.ListItems("chunk-fork")
	if err != nil || len(forkItems) != 1 || forkItems[0].ID != "c-item-0" {
		t.Fatalf("fork items = %+v err=%v, want [c-item-0]", forkItems, err)
	}
	if data, err := s.GetPayloadData("chunk-fork", "c-pay-0"); err != nil || string(data) != "chunk body c-item-0" {
		t.Fatalf("fork pre-cut payload = %q err=%v, want %q", string(data), err, "chunk body c-item-0")
	}
}

// TestRestorePreservesRemoteWatchesForPostSnapshotThread verifies RestoreFrom
// succeeds when restoring a snapshot that predates a thread with a preserved
// remote_watches row (since restoreSkipsTable intentionally retains local
// remote_watches rows across history restores).
func TestRestorePreservesRemoteWatchesForPostSnapshotThread(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustCreateThread(t, s, "pre-snap")

	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := s.SnapshotTo(snap); err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}

	postThreadID := uuid.NewString()
	mustCreateThread(t, s, postThreadID)
	compID := uuid.NewString()
	reqID := uuid.NewString()
	const fp = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := s.RegisterRemoteWatch(RemoteWatch{
		ComputerID:  compID,
		RequestID:   reqID,
		ThreadID:    postThreadID,
		Fingerprint: fp,
		Label:       "build",
		Command:     "make test",
	}); err != nil {
		t.Fatalf("RegisterRemoteWatch: %v", err)
	}

	if _, err := s.RestoreFrom(snap); err != nil {
		t.Fatalf("RestoreFrom failed with post-snapshot remote_watches row: %v", err)
	}

	got, err := s.GetRemoteWatch(compID, reqID)
	if err != nil {
		t.Fatalf("GetRemoteWatch after restore: %v", err)
	}
	if got.ThreadID != postThreadID || got.Label != "build" {
		t.Fatalf("preserved remote watch = %+v, want thread %s label build", got, postThreadID)
	}
}
