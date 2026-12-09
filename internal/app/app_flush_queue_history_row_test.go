package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// seedHistoryFlushRow writes a user row still marked pendingFlush that a
// later turn follows: its send was never echoed, and the next turn ran with
// it shown as sent, so the store keeps it as history
// (store.ErrUserRowIsHistory).
func seedHistoryFlushRow(t *testing.T, app *App, threadID string) {
	t.Helper()
	now := time.Now().UnixMilli()
	for _, item := range []store.Item{
		{ID: "user:0:flush:1", TurnIndex: 0, Summary: "shown as sent", Meta: `{"pendingFlush":true}`},
		{ID: "user:1", TurnIndex: 1, Summary: "a later turn"},
	} {
		item.ThreadID, item.Kind, item.Role, item.Status = threadID, "user_text", "user", "completed"
		item.CreatedAt, item.UpdatedAt = now, now
		if _, err := app.store.AppendItem(item); err != nil {
			t.Fatalf("seed %s: %v", item.ID, err)
		}
	}
	if history, err := app.store.MarkedHistoryUserRows(threadID, []string{"user:0:flush:1"}); err != nil || !history["user:0:flush:1"] {
		t.Fatalf("seeded row is not history: %v, %v", history, err)
	}
}

func userRowsWithSummary(t *testing.T, app *App, threadID, summary string) int {
	t.Helper()
	items, err := app.store.ListItems(threadID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	count := 0
	for _, it := range items {
		if it.Kind == "user_text" && it.Summary == summary {
			count++
		}
	}
	return count
}

// A session death whose drain holds a message whose row is history takes
// the others back to the composer: the history message was delivered, so it
// neither refuses the restore nor goes back on the queue with its row, where
// every later dispatch would be refused the same way.
func TestSessionDeathSettlesAMessageWhoseRowIsHistory(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)

	thread := testThread("death-history-row")
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	seedHistoryFlushRow(t, app, thread.ID)
	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{
		ID: "queue:history", Message: "shown as sent", Payload: json.RawMessage(`{}`),
		EnqueuedAt: 10, StaleUserItemID: "user:0:flush:1", NoRow: true,
	})
	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{
		ID: "queue:next", Message: "next message", Payload: json.RawMessage(`{}`),
		EnqueuedAt: 11, NoRow: true,
	})

	app.restoreUnconfirmedQueueOnSessionDeath(thread.ID)

	if queued := app.triageRouter().QueuedFlushItems(thread.ID); len(queued) != 0 {
		t.Fatalf("queued after the restore = %+v, want none", queued)
	}
	draft, _, err := app.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if draft.Content != "next message" {
		t.Fatalf("draft = %q, want only the undelivered message", draft.Content)
	}
	if _, found, err := app.store.GetThreadItem(thread.ID, "user:0:flush:1"); err != nil || !found {
		t.Fatalf("history row after the restore: found=%v err=%v; want kept", found, err)
	}
}

// A requeued message whose earlier row became history (a later turn ran with
// it shown as sent) settles at the dispatch's commit point, and the message
// queued behind it is sent: the row's refusal to be taken back does not hold
// the queue.
func TestDispatchSettlesARequeuedMessageWhoseRowIsHistory(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)

	thread := testThread("dispatch-history-row")
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = initGitRepo(t)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	seedHistoryFlushRow(t, app, thread.ID)
	// An active turn, so the dispatch persists its row quietly before the
	// provider write and the test reads it without an echo.
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-2", ThreadID: thread.ID, TurnIndex: 2, StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("InsertTurn: %v", err)
	}
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
		ID: "queue:history", ThreadID: thread.ID, Message: "shown as sent", Payload: json.RawMessage(`{}`), EnqueuedAt: 10,
	}); err != nil {
		t.Fatalf("InsertFlushQueueItem: %v", err)
	}
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
		ID: "queue:next", ThreadID: thread.ID, Message: "next message", Payload: json.RawMessage(`{}`), EnqueuedAt: 11,
	}); err != nil {
		t.Fatalf("InsertFlushQueueItem: %v", err)
	}

	sess, err := claude.NewSession(
		context.Background(), thread.ID,
		claude.Config{Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeClaudePassthroughBinary(t), WorkDir: thread.WorkspacePath},
		func(provider.ProviderEvent) {},
	)
	if err != nil {
		t.Fatalf("claude.NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude),
		Token:    "tok",
		Claude:   sess,
		Liveness: newSessionLiveness(time.Now()),
	})

	dispatchThroughWorker(app, thread.ID, []triage.QueuedFlushItem{
		{ID: "queue:history", Message: "shown as sent", Payload: json.RawMessage(`{}`), EnqueuedAt: 10, StaleUserItemID: "user:0:flush:1"},
		{ID: "queue:next", Message: "next message", Payload: json.RawMessage(`{}`), EnqueuedAt: 11},
	})

	if queued := app.triageRouter().QueuedFlushItems(thread.ID); len(queued) != 0 {
		t.Fatalf("queued after the dispatch = %+v, want none", queued)
	}
	if present, err := app.store.FlushQueueItemsPresent(thread.ID, []string{"queue:history", "queue:next"}); err != nil || len(present) != 0 {
		t.Fatalf("durable queue rows after the dispatch = %v (%v), want none", present, err)
	}
	if got := userRowsWithSummary(t, app, thread.ID, "next message"); got != 1 {
		t.Fatalf("rows of the queued message = %d, want it dispatched once", got)
	}
	if got := userRowsWithSummary(t, app, thread.ID, "shown as sent"); got != 1 {
		t.Fatalf("rows of the history message = %d, want its history row only", got)
	}
	if _, found, err := app.store.GetThreadItem(thread.ID, "user:0:flush:1"); err != nil || !found {
		t.Fatalf("history row after the dispatch: found=%v err=%v; want kept", found, err)
	}
}

// A Stop's drop leaves a message whose row is history where it is: it was
// delivered, so its row stays, its queue row goes, and the drop reports no
// failure to remove it.
func TestDropLeavesAMessageWhoseRowIsHistory(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)

	thread := testThread("drop-history-row")
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	seedHistoryFlushRow(t, app, thread.ID)
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
		ID: "queue:history", ThreadID: thread.ID, Message: "shown as sent", Payload: json.RawMessage(`{}`), EnqueuedAt: 10,
	}); err != nil {
		t.Fatalf("InsertFlushQueueItem: %v", err)
	}

	app.dropUnconfirmedSends(thread.ID, []triage.QueuedFlushItem{{
		ID: "queue:history", Message: "shown as sent", Payload: json.RawMessage(`{}`), EnqueuedAt: 10, StaleUserItemID: "user:0:flush:1",
	}}, teardownRequests{})

	if _, found, err := app.store.GetThreadItem(thread.ID, "user:0:flush:1"); err != nil || !found {
		t.Fatalf("history row after the drop: found=%v err=%v; want kept", found, err)
	}
	if present, err := app.store.FlushQueueItemsPresent(thread.ID, []string{"queue:history"}); err != nil || len(present) != 0 {
		t.Fatalf("durable queue row after the drop = %v (%v), want none", present, err)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	for _, it := range items {
		if it.Kind == "error" {
			t.Fatalf("the drop reported an error row %+v for a delivered message", it)
		}
	}
}
