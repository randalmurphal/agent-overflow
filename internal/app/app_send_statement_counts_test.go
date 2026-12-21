package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

// TestWhatAPersonsSendReadsOnAThreadThatNeverStaged counts the reads a
// person's send runs on a thread whose draft stages nothing, on each path
// the staged send reads on: a queued message, a send while a queued message
// waits, a send while a turn runs, and a direct send to a live session. The
// live session is a Claude process that records what it is written and
// answers nothing. Only the send's own reads count: the work it sets off on
// the app's queues coalesces, so its reads vary from run to run.
//
// Before staging the counts were 9, 23, 23, and 24. Each admission of a
// draft snapshot adds one read of the draft's next_session column
// (StagedNextSession); a send that resolves to queue is admitted twice, by
// the send and by the queue, as the moved-draft check already was. A
// person's send that finds a message waiting also reads the live session's
// start (LiveSessionStart), to learn whether it opens a session a switch
// started.
func TestWhatAPersonsSendReadsOnAThreadThatNeverStaged(t *testing.T) {
	t.Parallel()
	a := newTestAppWithStore(t)
	a.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: a.store, Emit: func(eventchan.Event) {}}))
	holdFlushQueue(a)
	newThread := func(id string, settled bool) store.Thread {
		t.Helper()
		thread := testThread(id)
		thread.Provider = string(provider.Claude)
		thread.WorkspacePath = t.TempDir()
		if err := a.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UnixMilli()
		if err := a.store.InsertTurn(store.Turn{TurnID: id + ":0", ThreadID: id, TurnIndex: 0, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
		if settled {
			if err := a.store.UpdateTurnCompleted(id+":0", now, "end_turn", "", "", ""); err != nil {
				t.Fatal(err)
			}
		}
		insertUserItem(t, a.store, id, id+":user:0", 0, "hi")
		return thread
	}
	// count is the reads the send runs on its own goroutine, under entry:
	// work it sets off on the app's queues, which coalesce, is not counted.
	count := func(threadID, text, entry string, send func(threadID string, opts SendMessageOptions) error) (int, map[string]int) {
		t.Helper()
		if err := a.SaveDraft(context.Background(), threadID, text, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		opts := pageSendOptions(uuid.NewString())
		opts.ConsumeDraft = &DraftSnapshot{Content: text, AttachmentIDs: []string{}, TerminalChips: []TerminalChip{}}
		stop := readsUnder(a.store, entry)
		err := send(threadID, opts)
		total, by := stop()
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		return total, by
	}
	queue := func(threadID string, opts SendMessageOptions) error {
		_, err := a.RegisterQueueItem(context.Background(), threadID, opts.ConsumeDraft.Content, opts)
		return err
	}
	send := func(threadID string, opts SendMessageOptions) error {
		_, err := a.SendMessageWithOptions(context.Background(), threadID, opts.ConsumeDraft.Content, opts)
		return err
	}
	const queueEntry, sendEntry = "app.(*App).RegisterQueueItem", "app.(*App).SendMessageWithOptions"
	idle := newThread("idle", true).ID
	queued, queuedBy := count(idle, "queued", queueEntry, queue)
	waiting, waitingBy := count(idle, "while a message waits", sendEntry, send)
	working, workingBy := count(newThread("working", false).ID, "while a turn runs", sendEntry, send)
	direct := newThread("direct", true)
	sess, err := claude.NewSession(context.Background(), direct.ID,
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Cleanup: claude.CleanupDays(0), Binary: writeClaudeStdinRecorderBinary(t, filepath.Join(t.TempDir(), "stdin.jsonl")), WorkDir: direct.WorkspacePath},
		func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	a.sessionManager().put(direct.ID, session{Provider: string(provider.Claude), Token: "direct-tok", Claude: sess, Liveness: newSessionLiveness(time.Now())})

	directly, directBy := count(direct.ID, "direct", sendEntry, send)
	for _, path := range []struct {
		name          string
		total, want   int
		by            map[string]int
		staged, start int
	}{
		{"queued", queued, 10, queuedBy, 1, 0},
		{"while a message waits", waiting, 26, waitingBy, 2, 1},
		{"while a turn runs", working, 25, workingBy, 2, 0},
		{"direct", directly, 23, directBy, 1, 0},
	} {
		if path.total != path.want || path.by["store.(*Store).StagedNextSession"] != path.staged || path.by["store.(*Store).LiveSessionStart"] != path.start {
			t.Errorf("%s: %d reads %v; want %d, %d of the staged session and %d of the live session's start", path.name, path.total, path.by, path.want, path.staged, path.start)
		}
	}
}
