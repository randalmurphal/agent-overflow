package triage

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

func TestQueuedCompletionReceivesFinalSubagentProgressAndClearsLive(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	now := time.UnixMilli(1_700_000_000_000)
	// Start a background Agent launch.
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Agent",
		"is_background": true,
		"task_id":       "task-agent-1",
		"input":         map[string]any{"description": "Audit store"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "launch-1",
		ItemType: "Agent", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("launch: %v", err)
	}

	// Open a main-scope stream so subsequent main-scope completion siblings queue.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "working...", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("stream delta: %v", err)
	}

	// Terminal arrives mid-stream -> completion sibling sits in st.interruptQueue.
	termMeta, _ := json.Marshal(map[string]any{
		"task_id":     "task-agent-1",
		"tool_use_id": "launch-1",
		"status":      "completed",
		"source":      "task_output",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventBackgroundTaskTerminal, ThreadID: "t1", ItemID: "launch-1",
		Meta: termMeta, Content: "Agent finished", Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("terminal: %v", err)
	}

	completionID := ToolCompletionID("launch-1")
	if !router.rowQueued("t1", completionID) {
		t.Fatalf("prerequisite: expected %s to be queued behind open stream", completionID)
	}

	launch, found, err := st.GetThreadItem("t1", "launch-1")
	if err != nil || !found {
		t.Fatalf("lookup launch: found=%v err=%v", found, err)
	}

	// Final progress arrives while the completion sibling is STILL queued.
	finalUsage := provider.SubagentProgressMeta{ToolUses: 7, TotalTokens: 4321, DurationMs: 9000}
	if err := router.persistSubagentFinalProgress(launch, finalUsage, ""); err != nil {
		t.Fatalf("persistSubagentFinalProgress: %v", err)
	}

	// Live progress MUST be cleared so PeekSubagentProgress does not report an ended agent as live.
	if prog, live := router.PeekSubagentProgress("t1", "launch-1"); live {
		t.Fatalf("PeekSubagentProgress still live after queued sibling patch: %+v", prog)
	}

	// Settle the stream -> queued sibling drains with final usage intact.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	persisted, found, err := st.GetThreadItem("t1", completionID)
	if err != nil || !found {
		t.Fatalf("lookup drained completion: found=%v err=%v", found, err)
	}
	got := persistedSubagentProgress(persisted.Meta)
	if got.ToolUses != 7 || got.TotalTokens != 4321 || got.DurationMs != 9000 {
		t.Fatalf("drained completion subagentProgress = %+v, want {ToolUses:7 TotalTokens:4321 DurationMs:9000}", got)
	}
}

func TestQueuedBackgroundCompletionSecondTerminalMergesInPlace(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	now := time.UnixMilli(1_700_000_000_000)
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Bash",
		"is_background": true,
		"task_id":       "task-sh-1",
		"input":         map[string]any{"command": "make test"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "launch-sh",
		ItemType: "Bash", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("launch: %v", err)
	}

	// Open a main-scope stream so completions queue.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "checking...", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("stream delta: %v", err)
	}

	// First terminal: authoritative killed status with rich summary -> queued.
	firstMeta, _ := json.Marshal(map[string]any{
		"task_id":     "task-sh-1",
		"tool_use_id": "launch-sh",
		"status":      "killed",
		"exit_code":   137,
		"source":      "task_updated",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventBackgroundTaskTerminal, ThreadID: "t1", ItemID: "launch-sh",
		Meta: firstMeta, Content: "tests killed in pkg/foo", Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("first terminal: %v", err)
	}

	// Second terminal arrives while the first is STILL queued: lower-precedence source
	// with generic content and completed status must NOT enqueue a duplicate or clobber
	// the authoritative killed/errored status or rich summary.
	secondMeta, _ := json.Marshal(map[string]any{
		"task_id":     "task-sh-1",
		"tool_use_id": "launch-sh",
		"status":      "completed",
		"source":      "task_output",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventBackgroundTaskTerminal, ThreadID: "t1", ItemID: "launch-sh",
		Meta: secondMeta, Content: "", Timestamp: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("second terminal: %v", err)
	}

	// Verify only ONE queued entry exists for this completion sibling.
	completionID := ToolCompletionID("launch-sh")
	router.mu.Lock()
	queuedCount := 0
	if state := router.threadStateIfPresent("t1"); state != nil {
		for _, q := range state.interruptQueue {
			if q.item.ID == completionID {
				queuedCount++
			}
		}
	}
	router.mu.Unlock()
	if queuedCount != 1 {
		t.Fatalf("queued entries for %s = %d, want 1", completionID, queuedCount)
	}

	// Drain by stopping the stream.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(4 * time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	persisted, found, err := st.GetThreadItem("t1", completionID)
	if err != nil || !found {
		t.Fatalf("lookup drained completion: found=%v err=%v", found, err)
	}
	if persisted.Status != statusKilled {
		t.Errorf("status = %q, want %q (second terminal must not clobber authoritative killed status)", persisted.Status, statusKilled)
	}
	if !strings.Contains(persisted.Summary, "exit 137") {
		t.Errorf("summary = %q, want exit 137 summary preserved", persisted.Summary)
	}
}

func TestFindTaskNotificationItemSeesQueuedNotification(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	now := time.UnixMilli(1_700_000_000_000)
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Bash",
		"is_background": true,
		"task_id":       "task-bell-1",
		"input":         map[string]any{"command": "echo hi"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "launch-bell",
		ItemType: "Bash", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("launch: %v", err)
	}

	outPath := filepath.Join(t.TempDir(), "bg-out.txt")
	if err := os.WriteFile(outPath, []byte("hello from queued notification\n"), 0o600); err != nil {
		t.Fatalf("write output file: %v", err)
	}

	// Open a main-scope stream so notification queues.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming...", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("stream delta: %v", err)
	}

	notifMeta, _ := json.Marshal(map[string]any{
		"task_id":     "task-bell-1",
		"tool_use_id": "launch-bell",
		"status":      "completed",
		"output_file": outPath,
		"uuid":        "notif-uuid-1",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventBackgroundTaskNotification, ThreadID: "t1",
		Meta: notifMeta, Content: "Command completed", Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("notification: %v", err)
	}

	foundNotif, foundPayload, found, err := router.findTaskNotificationItem("t1", "task-bell-1")
	if err != nil {
		t.Fatalf("findTaskNotificationItem: %v", err)
	}
	if !found {
		t.Fatalf("expected queued notification to be found by task_id")
	}
	if foundNotif.PayloadID == "" || foundPayload == nil {
		t.Fatalf("expected queued notification to carry payload: PayloadID=%q payload=%v", foundNotif.PayloadID, foundPayload)
	}

	// A subsequent terminal arriving while still streaming must resolve the queued
	// notification's output_file / payload and drain cleanly.
	termMeta, _ := json.Marshal(map[string]any{
		"task_id":     "task-bell-1",
		"tool_use_id": "launch-bell",
		"status":      "completed",
		"source":      "task_output",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventBackgroundTaskTerminal, ThreadID: "t1", ItemID: "launch-bell",
		Meta: termMeta, Content: "", Timestamp: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("terminal: %v", err)
	}

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(4 * time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	completion, ok, err := st.GetThreadItem("t1", ToolCompletionID("launch-bell"))
	if err != nil || !ok {
		t.Fatalf("lookup drained completion: ok=%v err=%v", ok, err)
	}
	if completion.PayloadID != foundNotif.PayloadID {
		t.Errorf("completion PayloadID = %q, want %q from queued notification", completion.PayloadID, foundNotif.PayloadID)
	}
}

func TestTopLevelToolStartDrainsQueuedCompletionInWireOrder(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	now := time.UnixMilli(1_700_000_000_000)
	// Launch a background tool first.
	bgMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Bash",
		"is_background": true,
		"task_id":       "task-order-1",
		"input":         map[string]any{"command": "sleep 1"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "bg-launch",
		ItemType: "Bash", Meta: bgMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("bg launch: %v", err)
	}

	// Stream assistant text in main scope.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "Let me check", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("text delta: %v", err)
	}

	// Background completion arrives while text is streaming -> queued.
	termMeta, _ := json.Marshal(map[string]any{
		"task_id":     "task-order-1",
		"tool_use_id": "bg-launch",
		"status":      "completed",
		"source":      "task_output",
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventBackgroundTaskTerminal, ThreadID: "t1", ItemID: "bg-launch",
		Meta: termMeta, Content: "done", Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("bg terminal: %v", err)
	}
	completionID := ToolCompletionID("bg-launch")
	if !router.rowQueued("t1", completionID) {
		t.Fatalf("prerequisite: completion %s should be queued", completionID)
	}

	// Next top-level tool launch arrives WITHOUT an explicit content_block_stop:
	// Claude settles the stream on tool start, and the earlier completion sibling
	// MUST drain before the later tool launch so item_index reflects wire order.
	nextToolMeta, _ := json.Marshal(map[string]any{
		"toolName": "Read",
		"input":    map[string]any{"file_path": "/tmp/a.go"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "later-tool",
		ItemType: "Read", Meta: nextToolMeta, Timestamp: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("later tool start: %v", err)
	}
	router.WaitForPendingSettles()

	completion, ok, err := st.GetThreadItem("t1", completionID)
	if err != nil || !ok {
		t.Fatalf("lookup completion: ok=%v err=%v", ok, err)
	}
	laterTool, ok, err := st.GetThreadItem("t1", "later-tool")
	if err != nil || !ok {
		t.Fatalf("lookup later-tool: ok=%v err=%v", ok, err)
	}
	if completion.ItemIndex >= laterTool.ItemIndex {
		t.Fatalf("wire order inverted: completion.ItemIndex=%d >= laterTool.ItemIndex=%d",
			completion.ItemIndex, laterTool.ItemIndex)
	}
}

func TestDrainInterruptQueueRetriesTransientFailureAndBoundsPermanentFailure(t *testing.T) {
	router, st, raw, recorder, _ := newUnsavedRowRouter(t)

	// Queue a notification row behind an open stream.
	now := time.UnixMilli(1_700_000_000_000)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming", Timestamp: now,
	}); err != nil {
		t.Fatalf("delta: %v", err)
	}
	queuedItem := store.Item{
		ID:        "queued-transient-1",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Background notice",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	if err := router.maybeDeferOrPersist("t1", queuedItem, nil); err != nil {
		t.Fatalf("queue item: %v", err)
	}
	if !router.rowQueued("t1", queuedItem.ID) {
		t.Fatalf("prerequisite: expected %s in interruptQueue", queuedItem.ID)
	}

	// Inject a transient write failure on the queued item.
	if _, err := raw.Exec(`CREATE TRIGGER fail_queued_transient BEFORE INSERT ON items WHEN NEW.id = 'queued-transient-1' BEGIN SELECT RAISE(ABORT, 'temporary disk busy'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	// Close the stream -> finishSettle runs drainInterruptQueueIfIdle -> fails.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	// Item must NOT have been dropped on transient failure, and unsaved row was reported.
	if !router.rowQueued("t1", queuedItem.ID) {
		t.Fatalf("failed queued item was dropped instead of retained for retry")
	}
	if len(recorder.snapshot()) == 0 {
		t.Fatalf("expected unsaved-row report on failed drain")
	}

	// Remove the injected failure -> next drain persists the retained row.
	if _, err := raw.Exec(`DROP TRIGGER fail_queued_transient`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	router.drainInterruptQueueIfIdle("t1")

	if router.rowQueued("t1", queuedItem.ID) {
		t.Fatalf("item still queued after successful retry drain")
	}
	persisted, found, err := st.GetThreadItem("t1", queuedItem.ID)
	if err != nil || !found {
		t.Fatalf("expected retried item to persist: found=%v err=%v", found, err)
	}
	if persisted.Summary != "Background notice" {
		t.Errorf("summary = %q, want %q", persisted.Summary, "Background notice")
	}

	// Permanent failure must not cause an infinite retry loop: it drops after
	// maxInterruptQueuePersistAttempts drains.
	permItem := store.Item{
		ID:        "queued-perm-1",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Permanent failure notice",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	if _, err := raw.Exec(`CREATE TRIGGER fail_queued_perm BEFORE INSERT ON items WHEN NEW.id = 'queued-perm-1' BEGIN SELECT RAISE(ABORT, 'permanent error'); END`); err != nil {
		t.Fatalf("create permanent trigger: %v", err)
	}
	defer func(db *sql.DB) { _, _ = db.Exec(`DROP TRIGGER IF EXISTS fail_queued_perm`) }(raw)

	router.mu.Lock()
	state := router.state("t1")
	state.interruptQueue = append(state.interruptQueue, queuedPersistence{item: permItem})
	router.mu.Unlock()

	for i := 0; i < maxInterruptQueuePersistAttempts-1; i++ {
		router.drainInterruptQueueIfIdle("t1")
		if !router.rowQueued("t1", permItem.ID) {
			t.Fatalf("attempt %d: expected item retained before retry cap", i+1)
		}
	}
	router.drainInterruptQueueIfIdle("t1")
	if router.rowQueued("t1", permItem.ID) {
		t.Fatalf("permanent failing item still queued after %d attempts", maxInterruptQueuePersistAttempts)
	}
}

func TestDrainInterruptQueueSurfacesShownHistoryRefusal(t *testing.T) {
	router, st, raw, _, _ := newUnsavedRowRouter(t)

	now := time.UnixMilli(1_700_000_000_000)
	// Seed a turn so reportShownHistoryRefusal can read LastTurnIndex.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "hello", Timestamp: now,
	}); err != nil {
		t.Fatalf("delta: %v", err)
	}

	refusedItem := store.Item{
		ID:        "queued-refused-1",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Refused notice",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	if err := router.maybeDeferOrPersist("t1", refusedItem, nil); err != nil {
		t.Fatalf("queue refused item: %v", err)
	}

	// Trigger a shown-history refusal specifically on queued-refused-1.
	if _, err := raw.Exec(`CREATE TRIGGER refuse_shown_queued BEFORE INSERT ON items WHEN NEW.id = 'queued-refused-1' BEGIN SELECT RAISE(ABORT, 'history another thread shows is immutable'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS refuse_shown_queued`) }()

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	// Shown-history refusal is permanent: must NOT remain queued.
	if router.rowQueued("t1", refusedItem.ID) {
		t.Fatalf("shown-history refused item should not be re-queued")
	}

	// And drainInterruptQueueIfIdle must have surfaced the refusal via
	// providerWriteFailed, writing the refusal error row onto the thread.
	items, err := st.ListItems("t1")
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	foundErrorRow := false
	for _, it := range items {
		if it.Kind == ItemKindError && strings.Contains(it.Summary, "would change history a fork of this thread shows") {
			foundErrorRow = true
			break
		}
	}
	if !foundErrorRow {
		t.Fatalf("expected shown-history refusal error row on thread after idle drain, got items: %+v", items)
	}
}
