package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/claudetui"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/mockexec"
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
	bindHistoryCopy(t, app, thread.ID)
	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{
		ID: "queue:history", Message: "shown as sent", Payload: json.RawMessage(`{}`),
		EnqueuedAt: 10, StaleUserItemID: "user:0:flush:1",
	})
	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{
		ID: "queue:next", Message: "next message", Payload: json.RawMessage(`{}`),
		EnqueuedAt: 11, NoRow: true,
	})

	app.restoreUnconfirmedQueueOnSessionDeath(thread.ID)
	if rows, err := app.store.ListFlushRecoveryItems(thread.ID); err != nil || len(rows) != 0 {
		t.Fatalf("history copy survived: %+v %v", rows, err)
	}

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
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Cleanup: claude.CleanupDays(0), Binary: writeClaudePassthroughBinary(t), WorkDir: thread.WorkspacePath},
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

	dispatchThroughWorker(t, app, thread.ID, []triage.QueuedFlushItem{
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

	app.beginFlushDispatchVisibility(thread.ID, []triage.QueuedFlushItem{{
		ID: "queue:history", Message: "shown as sent", Payload: json.RawMessage(`{}`), EnqueuedAt: 10, StaleUserItemID: "user:0:flush:1",
	}})
	app.dropUnconfirmedSends(thread.ID, teardownRequests{})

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

// A claude-tui session refuses a send before writing anything while a person
// holds its terminal. The quiet row that dispatch persisted goes back on the
// queue with its message, and a turn the person then starts from the terminal
// must not make that unsent row history: once the terminal is released, the
// retry sends the message rather than settling it as delivered.
func TestARefusedClaudeTUISendIsRetriedAfterATerminalTurn(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)

	thread := testThread("tui-refused-send")
	thread.Provider = string(provider.ClaudeTUI)
	thread.WorkspacePath = initGitRepo(t)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	// An active turn, so the dispatch persists its row quietly before the
	// provider write.
	if err := app.store.InsertTurn(store.Turn{
		TurnID: "turn-1", ThreadID: thread.ID, TurnIndex: 1, StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("InsertTurn: %v", err)
	}
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{
		ID: "queue:held", ThreadID: thread.ID, Message: "queued prompt", Payload: json.RawMessage(`{}`), EnqueuedAt: 10,
	}); err != nil {
		t.Fatalf("InsertFlushQueueItem: %v", err)
	}

	// The stand-in renders the composer bar, so a send does not wait for it,
	// and reads whatever is typed.
	dir := t.TempDir()
	binary := filepath.Join(dir, "mock-claude-tui")
	mockexec.Write(t, binary, "#!/bin/sh\nprintf 'shift+tab to cycle  bypass permissions on\\n'\nwhile IFS= read -r _; do :; done\n")
	sess, err := claudetui.NewSession(context.Background(), thread.ID, claudetui.Config{
		Home:    providertest.Home(),
		Reaper:  procutiltest.Reaper(),
		Cleanup: claude.CleanupDays(0),
		Binary:  binary,
		WorkDir: thread.WorkspacePath,
		Env:     provider.EnvInput{Custom: map[string]string{"HOME": dir}},
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("claudetui.NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	app.sessionManager().put(thread.ID, session{
		Provider:  string(provider.ClaudeTUI),
		Token:     "tok",
		ClaudeTUI: sess,
		Liveness:  newSessionLiveness(time.Now()),
	})
	ctx, conn := connContext()
	t.Cleanup(conn.RunCleanups)
	if _, err := app.ProviderTerminalAttach(ctx, thread.ID); err != nil {
		t.Fatalf("ProviderTerminalAttach: %v", err)
	}
	if err := app.ProviderTerminalSetControl(ctx, thread.ID, true); err != nil {
		t.Fatalf("take control: %v", err)
	}

	dispatchThroughWorker(t, app, thread.ID, []triage.QueuedFlushItem{
		{ID: "queue:held", Message: "queued prompt", Payload: json.RawMessage(`{}`), EnqueuedAt: 10},
	})
	requeued := app.triageRouter().QueuedFlushItems(thread.ID)
	if len(requeued) != 1 || requeued[0].ID != "queue:held" || requeued[0].StaleUserItemID == "" {
		t.Fatalf("after the refused send: queued %+v, want the message back with its quiet row", requeued)
	}
	refusedRow := requeued[0].StaleUserItemID

	// The person, holding the terminal, starts a turn there.
	now := time.Now().UnixMilli()
	if err := app.store.InsertTurn(store.Turn{TurnID: "turn-2", ThreadID: thread.ID, TurnIndex: 2, StartedAt: now}); err != nil {
		t.Fatalf("InsertTurn: %v", err)
	}
	if _, err := app.store.AppendItem(store.Item{
		ID: "user:2", ThreadID: thread.ID, TurnIndex: 2, Kind: "user_text", Role: "user", Status: "completed",
		Summary: "typed in the terminal", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed the terminal turn: %v", err)
	}
	if history, err := app.store.MarkedHistoryUserRows(thread.ID, []string{refusedRow}); err != nil || history[refusedRow] {
		t.Fatalf("the refused send's row reads as history (%v, %v); it was never written", history, err)
	}

	if err := app.ProviderTerminalSetControl(ctx, thread.ID, false); err != nil {
		t.Fatalf("release control: %v", err)
	}
	retry, ok := app.triageRouter().RemoveQueuedFlushItem(thread.ID, "queue:held")
	if !ok {
		t.Fatal("the requeued message is not on the queue")
	}
	dispatchThroughWorker(t, app, thread.ID, []triage.QueuedFlushItem{retry})

	if queued := app.triageRouter().QueuedFlushItems(thread.ID); len(queued) != 0 {
		t.Fatalf("queued after the retry = %+v, want none", queued)
	}
	if _, found, err := app.store.GetThreadItem(thread.ID, refusedRow); err != nil || found {
		t.Fatalf("the refused send's row after the retry: found=%v err=%v; want it replaced by the sent one", found, err)
	}
	if got := userRowsWithSummary(t, app, thread.ID, "queued prompt"); got != 1 {
		t.Fatalf("rows of the queued prompt = %d, want it sent once", got)
	}
}

// A failed Codex resend whose composer restore could not be written puts its
// eager rows back on the queue (requeueEagerPersistedFlushes). The provider
// never ran them, so a later turn leaves each row retirable: the retry sends
// the message instead of settling it as delivered history.
func TestARequeuedEagerRowIsNotHistoryAfterALaterTurn(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)

	thread := testThread("eager-requeue-unrun")
	thread.Provider = string(provider.Codex)
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	now := time.Now().UnixMilli()
	if _, err := app.store.AppendItem(store.Item{
		ID: "user:1:eager:1", ThreadID: thread.ID, TurnIndex: 1, Kind: "user_text", Role: "user", Status: "completed",
		Summary: "interrupted", Meta: `{"pendingFlush":true}`, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed eager row: %v", err)
	}

	app.requeueEagerPersistedFlushes(thread.ID, []triage.EagerPersistedFlush{{
		UserItemID: "user:1:eager:1", Content: "interrupted", QueueItemID: "queue:interrupted", EnqueuedAt: 1,
		QueueMembers: []triage.FlushQueueMember{{QueueItemID: "queue:interrupted", NoRow: true}},
	}})
	if queued := app.triageRouter().QueuedFlushItems(thread.ID); len(queued) != 1 || queued[0].StaleUserItemID != "user:1:eager:1" {
		t.Fatalf("queued = %+v, want the message back naming its eager row", queued)
	}
	if err := app.store.InsertTurn(store.Turn{TurnID: "turn-2", ThreadID: thread.ID, TurnIndex: 2, StartedAt: now}); err != nil {
		t.Fatalf("InsertTurn: %v", err)
	}
	if history, err := app.store.MarkedHistoryUserRows(thread.ID, []string{"user:1:eager:1"}); err != nil || len(history) != 0 {
		t.Fatalf("the unrun eager row reads as history (%v, %v)", history, err)
	}
	if _, err := app.store.RetireUndeliveredUserRow(thread.ID, "user:1:eager:1"); err != nil {
		t.Fatalf("retire the unrun eager row after a later turn: %v", err)
	}
}

func bindHistoryCopy(t *testing.T, app *App, threadID string) {
	t.Helper()
	if err := app.store.InsertFlushQueueItem(store.FlushQueueItem{ID: "queue:history", ThreadID: threadID, Message: "shown as sent"}); err != nil {
		t.Fatal(err)
	}
	if err := app.store.SetFlushDispatch(threadID, []string{"queue:history"}, "user:0:flush:1"); err != nil {
		t.Fatal(err)
	}
}

func TestDeferredHistoryCopyAtBoot(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := newClaudeThreadForProviderCommandTest(t, app, "history-copy")
	seedHistoryFlushRow(t, app, thread.ID)
	bindHistoryCopy(t, app, thread.ID)
	app.restoreDurableFlushQueueAtBoot()
	if rows, err := app.store.ListFlushRecoveryItems(thread.ID); err != nil || len(rows) != 0 {
		t.Fatalf("history copy survived boot: %+v %v", rows, err)
	}
	if draft, _, err := app.store.GetThreadDraft(thread.ID); err != nil || draft.Content != "" {
		t.Fatalf("history came back as a draft: %+v %v", draft, err)
	}
}
