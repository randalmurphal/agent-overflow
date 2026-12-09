package triage

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// TestAgentEndPostCommitAncillaryErrorDoesNotRequeueOrResettleResumedWork pins
// Must-Fix #5: once UpsertAgentEnd commits the agent-end sibling, an ancillary
// error (such as a failed nested queue drain for an agent-scoped row) must be
// reported without re-queueing the committed agent-end sibling, so later
// resumed work under the same transcript root is not re-settled on the next drain.
func TestAgentEndPostCommitAncillaryErrorDoesNotRequeueOrResettleResumedWork(t *testing.T) {
	router, st, raw, recorder, _ := newUnsavedRowRouter(t)

	now := time.UnixMilli(1_700_000_000_000)
	rootID := "agent-root-1"
	endID := ToolCompletionID(rootID)

	// Launch the background Agent card so child rows under rootID are valid.
	launchMeta, _ := json.Marshal(map[string]any{
		"toolName":      "Agent",
		"is_background": true,
		"task_id":       "task-ancillary-1",
		"input":         map[string]any{"description": "Resumable agent"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: rootID,
		ItemType: "Agent", Meta: launchMeta, Timestamp: now,
	}); err != nil {
		t.Fatalf("agent launch: %v", err)
	}

	// Open an agent-scoped stream so ancillaryRow stays queued behind it while
	// the main-scope endSibling is popped into the outer drain batch; then
	// persistAgentEndLocked settles the agent stream, drains ancillaryRow inside
	// persistAgentEndLocked (producing queueErr), and still commits UpsertAgentEnd.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", ParentToolUseID: rootID, Content: "agent streaming", Timestamp: now.Add(500 * time.Millisecond),
	}); err != nil {
		t.Fatalf("agent text delta: %v", err)
	}

	// Open a main-scope stream so the agent-end sibling queues.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "main streaming", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("main text delta: %v", err)
	}

	// Queue an agent-scoped item that will fail to insert (triggering an
	// ancillary queueErr inside persistAgentEndLocked), plus the main-scope
	// agent-end completion sibling whose UpsertAgentEnd itself succeeds.
	ancillaryRow := store.Item{
		ID:        "ancillary-agent-row",
		ThreadID:  "t1",
		ParentID:  rootID,
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Agent ancillary notice",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	endSibling := store.Item{
		ID:           endID,
		ThreadID:     "t1",
		TurnIndex:    1,
		Kind:         itemKindBackgroundDone,
		CompletionOf: rootID,
		Role:         "assistant",
		ToolName:     "Agent",
		Status:       statusCompleted,
		Summary:      "Agent completed",
		CreatedAt:    now.UnixMilli(),
		UpdatedAt:    now.UnixMilli(),
	}
	endSpec := newAgentEnd(rootID, statusCompleted, "task_output")

	router.mu.Lock()
	state := router.state("t1")
	state.interruptQueue = append(state.interruptQueue,
		queuedPersistence{item: endSibling, end: &endSpec},
		queuedPersistence{item: ancillaryRow},
	)
	router.mu.Unlock()

	if _, err := raw.Exec(`CREATE TRIGGER fail_ancillary_agent_row BEFORE INSERT ON items WHEN NEW.id = 'ancillary-agent-row' BEGIN SELECT RAISE(ABORT, 'ancillary write busy'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_ancillary_agent_row`) }()

	// Stop the main stream -> drain runs persistAgentEndLocked.
	// UpsertAgentEnd commits endSibling, while nested drain fails on ancillary-agent-row.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	// The committed agent-end sibling must be persisted and MUST NOT be re-queued.
	if _, found, err := st.GetThreadItem("t1", endID); err != nil || !found {
		t.Fatalf("expected agent-end sibling to be committed: found=%v err=%v", found, err)
	}
	if router.rowQueued("t1", endID) {
		t.Fatalf("committed agent-end sibling %s was re-queued after ancillary error", endID)
	}
	reports := recorder.snapshot()
	foundAncillaryErr := false
	for _, rep := range reports {
		if rep.row.ItemID == "ancillary-agent-row" && rep.err != nil {
			foundAncillaryErr = true
			break
		}
	}
	if !foundAncillaryErr {
		t.Fatalf("expected ancillary write failure to be reported, got %+v", reports)
	}

	// Simulate resumed work under the same transcript root: a new running tool call.
	resumedMeta, _ := json.Marshal(map[string]any{
		"toolName": "Bash",
		"input":    map[string]any{"command": "echo resumed"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:            provider.EventToolStart,
		ThreadID:        "t1",
		ItemID:          "resumed-child-tool",
		ParentToolUseID: rootID,
		ItemType:        "Bash",
		Meta:            resumedMeta,
		Timestamp:       now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("start resumed child tool: %v", err)
	}

	// Drop trigger and trigger another idle drain. Because endSibling was NOT
	// re-queued, resumed-child-tool must remain running (not forcibly settled).
	if _, err := raw.Exec(`DROP TRIGGER fail_ancillary_agent_row`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	router.drainInterruptQueueIfIdle("t1")

	got, found, err := st.GetThreadItem("t1", "resumed-child-tool")
	if err != nil || !found {
		t.Fatalf("lookup resumed child tool: found=%v err=%v", found, err)
	}
	if got.Status != statusRunning {
		t.Fatalf("resumed child tool status = %q, want %q (committed agent end must not replay and re-settle resumed work)", got.Status, statusRunning)
	}
}

// TestDrainInterruptQueuePreservesFIFOOrderAcrossTransientFailure pins
// Worth-Fixing #1: when an earlier queued row in a scope fails transiently,
// later queued rows in the same scope stay behind it so item_index order is
// preserved when the transient failure clears.
func TestDrainInterruptQueuePreservesFIFOOrderAcrossTransientFailure(t *testing.T) {
	router, st, raw, _, _ := newUnsavedRowRouter(t)

	now := time.UnixMilli(1_700_000_000_000)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming", Timestamp: now,
	}); err != nil {
		t.Fatalf("delta: %v", err)
	}

	rowA := store.Item{
		ID:        "fifo-row-a",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "First queued notice",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	rowB := store.Item{
		ID:        "fifo-row-b",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Second queued notice",
		CreatedAt: now.Add(time.Millisecond).UnixMilli(),
		UpdatedAt: now.Add(time.Millisecond).UnixMilli(),
	}
	if err := router.maybeDeferOrPersist("t1", rowA, nil); err != nil {
		t.Fatalf("queue rowA: %v", err)
	}
	if err := router.maybeDeferOrPersist("t1", rowB, nil); err != nil {
		t.Fatalf("queue rowB: %v", err)
	}

	// Fail ONLY rowA transiently.
	if _, err := raw.Exec(`CREATE TRIGGER fail_fifo_a BEFORE INSERT ON items WHEN NEW.id = 'fifo-row-a' BEGIN SELECT RAISE(ABORT, 'temporary busy'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_fifo_a`) }()

	// Close stream -> drain hits transient failure on rowA.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()

	// Both A and B must remain queued so B does not leapfrog A's item_index.
	if !router.rowQueued("t1", rowA.ID) || !router.rowQueued("t1", rowB.ID) {
		t.Fatalf("expected both %s and %s to remain queued after transient failure on %s", rowA.ID, rowB.ID, rowA.ID)
	}
	if _, found, err := st.GetThreadItem("t1", rowB.ID); err != nil || found {
		t.Fatalf("rowB persisted ahead of failed rowA: found=%v err=%v", found, err)
	}

	// Clear transient failure and drain -> both persist in original FIFO order.
	if _, err := raw.Exec(`DROP TRIGGER fail_fifo_a`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	router.drainInterruptQueueIfIdle("t1")

	gotA, foundA, err := st.GetThreadItem("t1", rowA.ID)
	if err != nil || !foundA {
		t.Fatalf("lookup rowA: found=%v err=%v", foundA, err)
	}
	gotB, foundB, err := st.GetThreadItem("t1", rowB.ID)
	if err != nil || !foundB {
		t.Fatalf("lookup rowB: found=%v err=%v", foundB, err)
	}
	if gotA.ItemIndex >= gotB.ItemIndex {
		t.Fatalf("FIFO order inverted across retry: rowA.ItemIndex=%d >= rowB.ItemIndex=%d", gotA.ItemIndex, gotB.ItemIndex)
	}
}

// TestCleanupThreadDrainAllPersistsHealthyRowBehindFailingRow pins Must-Fix #2:
// during final session cleanup (CleanupThread), drainAll runs once before the
// threadState is discarded, so a failing row A must NOT block healthy row B
// behind it from persisting.
func TestCleanupThreadDrainAllPersistsHealthyRowBehindFailingRow(t *testing.T) {
	router, st, raw, recorder, _ := newUnsavedRowRouter(t)

	now := time.UnixMilli(1_700_000_000_000)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming", Timestamp: now,
	}); err != nil {
		t.Fatalf("delta: %v", err)
	}

	rowA := store.Item{
		ID:        "cleanup-fail-a",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Failing notice A",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	rowB := store.Item{
		ID:        "cleanup-ok-b",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Healthy notice B",
		CreatedAt: now.Add(time.Millisecond).UnixMilli(),
		UpdatedAt: now.Add(time.Millisecond).UnixMilli(),
	}
	if err := router.maybeDeferOrPersist("t1", rowA, nil); err != nil {
		t.Fatalf("queue rowA: %v", err)
	}
	if err := router.maybeDeferOrPersist("t1", rowB, nil); err != nil {
		t.Fatalf("queue rowB: %v", err)
	}

	// Fail ONLY rowA (non-constraint transient-style error).
	if _, err := raw.Exec(`CREATE TRIGGER fail_cleanup_a BEFORE INSERT ON items WHEN NEW.id = 'cleanup-fail-a' BEGIN SELECT RAISE(ABORT, 'disk busy during cleanup'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_cleanup_a`) }()

	router.CleanupThread("t1")

	// Healthy row B MUST have persisted despite row A failing ahead of it.
	persistedB, foundB, err := st.GetThreadItem("t1", rowB.ID)
	if err != nil || !foundB {
		t.Fatalf("healthy row B was lost behind failing row A during CleanupThread: found=%v err=%v", foundB, err)
	}
	if persistedB.Summary != "Healthy notice B" {
		t.Errorf("row B summary = %q, want %q", persistedB.Summary, "Healthy notice B")
	}

	// Row A's write failure must still have been reported.
	foundReportA := false
	for _, rep := range recorder.snapshot() {
		if rep.row.ItemID == rowA.ID && rep.err != nil {
			foundReportA = true
			break
		}
	}
	if !foundReportA {
		t.Fatalf("expected failure report for %s during CleanupThread", rowA.ID)
	}
}

type gatingUnsavedObserver struct {
	*unsavedRowRecorder
	targetID string
	once     sync.Once
	entered  chan struct{}
	release  chan struct{}
}

func (g *gatingUnsavedObserver) RowRefused(row UnsavedRow, err error) {
	g.unsavedRowRecorder.RowRefused(row, err)
	if row.ItemID == g.targetID {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
}

// TestDeferOrPersistSerializesWithInProgressDrainAndRespectsBacklog pins
// Must-Fix #3: a same-scope notification arriving via deferOrPersist while
// drainQueueLocked has popped its batch and is writing/requeueing waits on
// drainLock instead of bypassing onto the direct write path, and notifications
// arriving after a stream closes behind a retained retry backlog stay in FIFO
// order while permanent failures drop at maxInterruptQueuePersistAttempts.
func TestDeferOrPersistSerializesWithInProgressDrainAndRespectsBacklog(t *testing.T) {
	t.Run("interleaved_with_in_progress_drain", func(t *testing.T) {
		var gate *gatingUnsavedObserver
		router, st, raw, _, _ := newUnsavedRowRouterObserved(t, func(recorder *unsavedRowRecorder, _ *sql.DB) UnsavedRowObserver {
			gate = &gatingUnsavedObserver{
				unsavedRowRecorder: recorder,
				targetID:           "gate-row-a",
				entered:            make(chan struct{}),
				release:            make(chan struct{}),
			}
			return gate
		})

		now := time.UnixMilli(1_700_000_000_000)
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming", Timestamp: now,
		}); err != nil {
			t.Fatalf("delta: %v", err)
		}
		rowA := store.Item{
			ID:        "gate-row-a",
			ThreadID:  "t1",
			TurnIndex: 1,
			Kind:      itemKindNotification,
			Role:      "system",
			Status:    statusCompleted,
			Summary:   "Earlier gated notice A",
			CreatedAt: now.UnixMilli(),
			UpdatedAt: now.UnixMilli(),
		}
		if err := router.maybeDeferOrPersist("t1", rowA, nil); err != nil {
			t.Fatalf("queue rowA: %v", err)
		}
		if _, err := raw.Exec(`CREATE TRIGGER fail_gate_row_a BEFORE INSERT ON items WHEN NEW.id = 'gate-row-a' BEGIN SELECT RAISE(ABORT, 'temporary busy'); END`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_gate_row_a`) }()

		// Close the stream in the background; drainQueueLocked pops rowA (leaving
		// st.interruptQueue temporarily empty), hits the trigger, and pauses at gate.
		stopDone := make(chan error, 1)
		go func() {
			err := router.Handle(provider.ProviderEvent{
				Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
			})
			router.WaitForPendingSettles()
			stopDone <- err
		}()

		select {
		case <-gate.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("drain did not reach RowRefused gate for gate-row-a")
		}

		// While drainQueueLocked is mid-flight with st.interruptQueue empty and
		// rowA not yet re-prepended, send same-scope rowB via maybeDeferOrPersist.
		rowB := store.Item{
			ID:        "gate-row-b",
			ThreadID:  "t1",
			TurnIndex: 1,
			Kind:      itemKindNotification,
			Role:      "system",
			Status:    statusCompleted,
			Summary:   "Later notice B",
			CreatedAt: now.Add(2 * time.Second).UnixMilli(),
			UpdatedAt: now.Add(2 * time.Second).UnixMilli(),
		}
		deferDone := make(chan error, 1)
		go func() {
			deferDone <- router.maybeDeferOrPersist("t1", rowB, nil)
		}()

		// rowB must block behind drainLock rather than bypassing onto the direct path.
		select {
		case err := <-deferDone:
			t.Fatalf("maybeDeferOrPersist(rowB) returned early during active drain (err=%v); must serialize with drainLock", err)
		case <-time.After(50 * time.Millisecond):
		}
		if _, found, err := st.GetThreadItem("t1", rowB.ID); err != nil || found {
			t.Fatalf("rowB bypassed active drain into SQLite: found=%v err=%v", found, err)
		}

		// Release the drain -> rowA is re-queued (attempt 1), then rowB acquires
		// drainLock, sees rowA in st.interruptQueue, appends behind rowA, and
		// runs idle drain (attempt 2, keeping [rowA, rowB] in FIFO order).
		close(gate.release)
		if err := <-stopDone; err != nil {
			t.Fatalf("block stop: %v", err)
		}
		if err := <-deferDone; err != nil {
			t.Fatalf("maybeDeferOrPersist(rowB): %v", err)
		}

		if _, found, err := st.GetThreadItem("t1", rowB.ID); err != nil || found {
			t.Fatalf("rowB persisted ahead of failed rowA: found=%v err=%v", found, err)
		}
		if !router.rowQueued("t1", rowA.ID) || !router.rowQueued("t1", rowB.ID) {
			t.Fatalf("expected both %s and %s queued in FIFO order", rowA.ID, rowB.ID)
		}

		// Drop trigger and drain -> rowA persists strictly before rowB.
		if _, err := raw.Exec(`DROP TRIGGER fail_gate_row_a`); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
		router.drainInterruptQueueIfIdle("t1")

		gotA, foundA, err := st.GetThreadItem("t1", rowA.ID)
		if err != nil || !foundA {
			t.Fatalf("lookup rowA after drain: found=%v err=%v", foundA, err)
		}
		gotB, foundB, err := st.GetThreadItem("t1", rowB.ID)
		if err != nil || !foundB {
			t.Fatalf("lookup rowB after drain: found=%v err=%v", foundB, err)
		}
		if gotA.ItemIndex >= gotB.ItemIndex {
			t.Fatalf("FIFO order inverted across concurrent drain/defer: rowA.ItemIndex=%d >= rowB.ItemIndex=%d", gotA.ItemIndex, gotB.ItemIndex)
		}
	})

	t.Run("later_notification_and_permanent_cap", func(t *testing.T) {
		router, st, raw, _, _ := newUnsavedRowRouter(t)
		now := time.UnixMilli(1_700_000_000_000)

		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming", Timestamp: now,
		}); err != nil {
			t.Fatalf("delta: %v", err)
		}
		rowA := store.Item{
			ID:        "backlog-a-notif",
			ThreadID:  "t1",
			TurnIndex: 1,
			Kind:      itemKindNotification,
			Role:      "system",
			Status:    statusCompleted,
			Summary:   "Earlier notice A",
			CreatedAt: now.UnixMilli(),
			UpdatedAt: now.UnixMilli(),
		}
		if err := router.maybeDeferOrPersist("t1", rowA, nil); err != nil {
			t.Fatalf("queue rowA: %v", err)
		}
		if _, err := raw.Exec(`CREATE TRIGGER fail_backlog_a_notif BEFORE INSERT ON items WHEN NEW.id = 'backlog-a-notif' BEGIN SELECT RAISE(ABORT, 'still busy'); END`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_backlog_a_notif`) }()

		// Stream closes -> attempt 1 fails transiently -> rowA retained with stream count 0.
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
		}); err != nil {
			t.Fatalf("block stop: %v", err)
		}
		router.WaitForPendingSettles()

		// New same-scope notification arrives with stream count 0 while rowA is retained.
		// Must queue behind rowA (not bypass directly to store). Attempt 2 still retains both.
		rowB := store.Item{
			ID:        "backlog-b-notif",
			ThreadID:  "t1",
			TurnIndex: 1,
			Kind:      itemKindNotification,
			Role:      "system",
			Status:    statusCompleted,
			Summary:   "Later notice B",
			CreatedAt: now.Add(2 * time.Second).UnixMilli(),
			UpdatedAt: now.Add(2 * time.Second).UnixMilli(),
		}
		if err := router.maybeDeferOrPersist("t1", rowB, nil); err != nil {
			t.Fatalf("defer/persist rowB: %v", err)
		}
		if _, found, err := st.GetThreadItem("t1", rowB.ID); err != nil || found {
			t.Fatalf("later notification rowB bypassed retained backlog rowA: found=%v err=%v", found, err)
		}

		// One more drain hits maxInterruptQueuePersistAttempts (3) on rowA, dropping
		// rowA and unblocking rowB so permanent failures never wedge the queue.
		router.drainInterruptQueueIfIdle("t1")
		if router.rowQueued("t1", rowA.ID) {
			t.Fatalf("rowA still queued after reaching retry cap")
		}
		if _, found, err := st.GetThreadItem("t1", rowB.ID); err != nil || !found {
			t.Fatalf("expected rowB to persist once rowA exhausted retry cap: found=%v err=%v", found, err)
		}
	})
}

type dropTriggerAfterNFailuresObserver struct {
	*unsavedRowRecorder
	raw   *sql.DB
	rules map[string]struct {
		dropSQL   string
		dropAfter int
	}
	mu       sync.Mutex
	failures map[string]int
	dropErr  error
}

func (o *dropTriggerAfterNFailuresObserver) RowRefused(row UnsavedRow, err error) {
	o.unsavedRowRecorder.RowRefused(row, err)
	rule, ok := o.rules[row.ItemID]
	if !ok {
		return
	}
	o.mu.Lock()
	o.failures[row.ItemID]++
	shouldDrop := o.failures[row.ItemID] == rule.dropAfter
	o.mu.Unlock()
	if shouldDrop {
		_, dropErr := o.raw.Exec(rule.dropSQL)
		o.mu.Lock()
		if o.dropErr == nil {
			o.dropErr = dropErr
		}
		o.mu.Unlock()
	}
}

// TestToolStartExhaustsScopeRetriesBeforeAllocatingItemIndex pins Must-Fix #1:
// when multiple queued rows (A and B) in the same scope each fail twice before
// recovering on their 3rd write attempt, drainScopeBeforeDirectPersist gives
// EVERY row in that scope its full per-row retry budget before handleToolStart
// allocates the incoming tool launch's item_index, preserving
// A.ItemIndex < B.ItemIndex < tool.ItemIndex.
func TestToolStartExhaustsScopeRetriesBeforeAllocatingItemIndex(t *testing.T) {
	var obs *dropTriggerAfterNFailuresObserver
	router, st, raw, _, _ := newUnsavedRowRouterObserved(t, func(recorder *unsavedRowRecorder, raw *sql.DB) UnsavedRowObserver {
		obs = &dropTriggerAfterNFailuresObserver{
			unsavedRowRecorder: recorder,
			raw:                raw,
			rules: map[string]struct {
				dropSQL   string
				dropAfter int
			}{
				"retry-twice-a": {dropSQL: `DROP TRIGGER IF EXISTS fail_retry_twice_a`, dropAfter: 2},
				"retry-twice-b": {dropSQL: `DROP TRIGGER IF EXISTS fail_retry_twice_b`, dropAfter: 2},
			},
			failures: make(map[string]int),
		}
		return obs
	})

	now := time.UnixMilli(1_700_000_000_000)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "streaming", Timestamp: now,
	}); err != nil {
		t.Fatalf("delta: %v", err)
	}
	rowA := store.Item{
		ID:        "retry-twice-a",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Earlier notice A",
		CreatedAt: now.UnixMilli(),
		UpdatedAt: now.UnixMilli(),
	}
	rowB := store.Item{
		ID:        "retry-twice-b",
		ThreadID:  "t1",
		TurnIndex: 1,
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   "Earlier notice B",
		CreatedAt: now.Add(time.Millisecond).UnixMilli(),
		UpdatedAt: now.Add(time.Millisecond).UnixMilli(),
	}
	if err := router.maybeDeferOrPersist("t1", rowA, nil); err != nil {
		t.Fatalf("queue rowA: %v", err)
	}
	if err := router.maybeDeferOrPersist("t1", rowB, nil); err != nil {
		t.Fatalf("queue rowB: %v", err)
	}
	if _, err := raw.Exec(`CREATE TRIGGER fail_retry_twice_a BEFORE INSERT ON items WHEN NEW.id = 'retry-twice-a' BEGIN SELECT RAISE(ABORT, 'transient busy a'); END`); err != nil {
		t.Fatalf("create trigger a: %v", err)
	}
	defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_retry_twice_a`) }()
	if _, err := raw.Exec(`CREATE TRIGGER fail_retry_twice_b BEFORE INSERT ON items WHEN NEW.id = 'retry-twice-b' BEGIN SELECT RAISE(ABORT, 'transient busy b'); END`); err != nil {
		t.Fatalf("create trigger b: %v", err)
	}
	defer func() { _, _ = raw.Exec(`DROP TRIGGER IF EXISTS fail_retry_twice_b`) }()

	// Stream close triggers attempt 1 on A -> fails transiently -> [A, B] retained.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", Timestamp: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()
	if !router.rowQueued("t1", rowA.ID) || !router.rowQueued("t1", rowB.ID) {
		t.Fatalf("prerequisite: expected %s and %s retained after attempt 1", rowA.ID, rowB.ID)
	}

	// Next top-level tool launch arrives: drainScopeBeforeDirectPersist must
	// retry A until it commits on attempt 3 AND retry B until it commits on
	// attempt 3 (4 passes total) before allocating tool-c's item_index.
	toolMeta, _ := json.Marshal(map[string]any{
		"toolName": "Read",
		"input":    map[string]any{"file_path": "/tmp/after.go"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "tool-c",
		ItemType: "Read", Meta: toolMeta, Timestamp: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("tool start: %v", err)
	}

	obs.mu.Lock()
	failA, failB, dropErr := obs.failures[rowA.ID], obs.failures[rowB.ID], obs.dropErr
	obs.mu.Unlock()
	if dropErr != nil {
		t.Fatalf("drop trigger: %v", dropErr)
	}
	if failA != 2 || failB != 2 {
		t.Fatalf("expected 2 failures each before 3rd-attempt recovery, got A=%d B=%d", failA, failB)
	}

	gotA, foundA, err := st.GetThreadItem("t1", rowA.ID)
	if err != nil || !foundA {
		t.Fatalf("lookup rowA: found=%v err=%v", foundA, err)
	}
	gotB, foundB, err := st.GetThreadItem("t1", rowB.ID)
	if err != nil || !foundB {
		t.Fatalf("lookup rowB: found=%v err=%v", foundB, err)
	}
	gotTool, foundTool, err := st.GetThreadItem("t1", "tool-c")
	if err != nil || !foundTool {
		t.Fatalf("lookup tool-c: found=%v err=%v", foundTool, err)
	}
	if gotA.ItemIndex >= gotB.ItemIndex || gotB.ItemIndex >= gotTool.ItemIndex {
		t.Fatalf("wire order inverted: A=%d B=%d tool-c=%d", gotA.ItemIndex, gotB.ItemIndex, gotTool.ItemIndex)
	}
}
