package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

// TestWhatAPersonsSendReadsOnAThreadThatNeverStaged counts the statements
// a person's send runs on a thread whose draft stages nothing, on each path
// the staged send reads on: a queued message, a send while a queued message
// waits, a send while a turn runs, and a direct send whose session start
// fails, since the fixture runs no provider. Before staging the
// counts were 15, 31, 31, and 75. Each admission of a draft snapshot adds
// one read of the draft's next_session column
// (requireSnapshotStagesTheDraftsSession); a send that resolves to queue is
// admitted twice, by the send and by the queue, as the moved-draft check
// already was. A person's send that finds a message waiting also reads the
// live session's start, to learn whether it opens a session a switch
// started. The direct path writes the thread's turn time tally once more
// when its failed start's synthetic turn spans a millisecond boundary.
func TestWhatAPersonsSendReadsOnAThreadThatNeverStaged(t *testing.T) {
	t.Parallel()
	a := newTestAppWithStore(t)
	a.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: a.store, Emit: func(eventchan.Event) {}}))
	holdFlushQueue(a)
	noProvider := errors.New("no provider in this test")
	a.setStartSessionFn(func(string) error { return noProvider })
	statements := func() uint64 {
		stats := a.store.PoolStats()
		return stats.Reader.StatementHits + stats.Reader.StatementMisses + stats.Writer.StatementHits + stats.Writer.StatementMisses
	}
	newThread := func(id string, settled bool) string {
		t.Helper()
		thread := testThread(id)
		thread.WorkspacePath = ""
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
		return id
	}
	count := func(threadID, text string, send func(threadID string, opts SendMessageOptions) error, wantErr error) uint64 {
		t.Helper()
		if err := a.SaveDraft(context.Background(), threadID, text, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		opts := pageSendOptions(uuid.NewString())
		opts.ConsumeDraft = &DraftSnapshot{Content: text, AttachmentIDs: []string{}, TerminalChips: []TerminalChip{}}
		before := statements()
		err := send(threadID, opts)
		n := statements() - before
		if wantErr == nil && err != nil || wantErr != nil && !errors.Is(err, wantErr) {
			t.Fatalf("%s: %v, want %v", text, err, wantErr)
		}
		return n
	}
	queue := func(threadID string, opts SendMessageOptions) error {
		_, err := a.RegisterQueueItem(context.Background(), threadID, opts.ConsumeDraft.Content, opts)
		return err
	}
	send := func(threadID string, opts SendMessageOptions) error {
		_, err := a.SendMessageWithOptions(context.Background(), threadID, opts.ConsumeDraft.Content, opts)
		return err
	}
	idle := newThread("idle", true)
	queued := count(idle, "queued", queue, nil)
	waiting := count(idle, "while a message waits", send, nil)
	working := count(newThread("working", false), "while a turn runs", send, nil)
	direct := count(newThread("direct", true), "direct, its start failing", send, noProvider)
	if queued != 16 || waiting != 34 || working != 33 || (direct != 76 && direct != 77) {
		t.Fatalf("queued %d, while a message waits %d, while a turn runs %d, direct %d; want 16, 34, 33, and 76 or 77", queued, waiting, working, direct)
	}
}
