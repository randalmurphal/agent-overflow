package app

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
)

// sendsPendingFrames returns the provider:sends_pending answers published
// for threadID, in order, once the publisher has nothing left to do.
func sendsPendingFrames(t *testing.T, app *App, rec *emitRecorder, threadID string) []bool {
	t.Helper()
	waitSendsPendingIdle(t, app)
	var out []bool
	for _, call := range rec.snapshot() {
		if call.Channel != string(eventchan.ProviderSendsPending) {
			continue
		}
		evt := call.Data.(SendsPendingEvent)
		if evt.ThreadID == threadID {
			out = append(out, evt.Pending)
		}
	}
	return out
}

// waitSendsPendingIdle waits until the publisher has nothing left to read.
// A test that replaces app.triage waits first: the worker reads the router.
func waitSendsPendingIdle(t *testing.T, app *App) {
	t.Helper()
	waitfor.Until(t, "sends-pending publisher to go idle", func() bool {
		s := &app.sendsPending
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.running && len(s.dirty) == 0
	})
}

// sessionStarting holds a session start open for each thread, so a queued
// message counts as pending without a provider to flush it to.
func sessionStarting(t *testing.T, app *App, threadIDs ...string) {
	t.Helper()
	for _, threadID := range threadIDs {
		start, leader := app.sessionManager().beginStart(threadID)
		if !leader {
			t.Fatalf("a start of %s was already open", threadID)
		}
		t.Cleanup(func() { app.sessionManager().finishStart(threadID, start) })
	}
}

func assertSendsPendingFrames(t *testing.T, app *App, rec *emitRecorder, threadID, stage string, want ...bool) {
	t.Helper()
	if got := sendsPendingFrames(t, app, rec, threadID); !slices.Equal(got, want) {
		t.Fatalf("%s: sends_pending frames = %v, want %v", stage, got, want)
	}
}

// One frame per change of answer, however many mutations led to it.
func TestSendsPendingPublishesChangesOnly(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	const threadID = "sends-pending-changes"
	sessionStarting(t, app, threadID)

	app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{ID: "q1", Message: "first"})
	app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{ID: "q2", Message: "second"})
	assertSendsPendingFrames(t, app, rec, threadID, "queued", true)

	if _, ok := app.triageRouter().RemoveQueuedFlushItem(threadID, "q1"); !ok {
		t.Fatal("q1 not removed")
	}
	assertSendsPendingFrames(t, app, rec, threadID, "one still queued", true)

	if _, ok := app.triageRouter().RemoveQueuedFlushItem(threadID, "q2"); !ok {
		t.Fatal("q2 not removed")
	}
	assertSendsPendingFrames(t, app, rec, threadID, "queue emptied", true, false)
	if _, listed := app.sendsPendingThreads()[threadID]; listed {
		t.Fatal("snapshot set still names the thread")
	}
}

// A queued message counts as pending only while its thread has a session
// live or starting: one waiting for the next start is not being worked on.
// The registry reports every change, a start that fails among them.
func TestSendsPendingCountsAQueueOnlyWithASessionLiveOrStarting(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	const threadID = "sends-pending-sessionless"
	app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{ID: "q1", Message: "owed"})
	assertSendsPendingFrames(t, app, rec, threadID, "queued with no session")
	if _, listed := app.sendsPendingThreads()[threadID]; listed {
		t.Fatal("snapshot set names a thread with no session")
	}

	start, _ := app.sessionManager().beginStart(threadID)
	assertSendsPendingFrames(t, app, rec, threadID, "starting", true)
	app.sessionManager().finishStart(threadID, start)
	assertSendsPendingFrames(t, app, rec, threadID, "the start failed", true, false)

	app.sessionManager().put(threadID, session{Provider: string(provider.Claude), Token: "sessionless"})
	assertSendsPendingFrames(t, app, rec, threadID, "registered", true, false, true)
	app.sessionManager().unregister(threadID, "sessionless")
	assertSendsPendingFrames(t, app, rec, threadID, "unregistered", true, false, true, false)
}

// The reserved head counts while the app worker holds it.
func TestSendsPendingCoversDispatcherHeldBatch(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	const threadID = "sends-pending-dispatch"
	sessionStarting(t, app, threadID)

	app.beginFlushDispatchVisibility(threadID, []triage.QueuedFlushItem{{ID: "q1", Message: "held"}})
	assertSendsPendingFrames(t, app, rec, threadID, "held by the dispatcher", true)
	app.endFlushDispatchVisibility(threadID)
	assertSendsPendingFrames(t, app, rec, threadID, "released", true, false)
}

// The whole handoff chain, from the triage queue through the App
// dispatcher and the Codex steer to the provider's echo, reads as one
// pending stretch: no idle frame until the echo lands.
func TestSendsPendingSpansTheFlushToItsEcho(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	thread := testThread("sends-pending-echo")
	thread.Provider = string(provider.Codex)
	thread.WorkspacePath = initGitRepo(t)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := app.store.InsertTurn(store.Turn{TurnID: "turn-3", ThreadID: thread.ID, TurnIndex: 3, StartedAt: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex),
		Token:    "flush-token",
		Codex:    installSteerTestSession(t, app, thread, "ok"),
	})

	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{ID: "queue:abc", Message: "drained", Payload: json.RawMessage(`{}`), NoRow: true})
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("queue did not drain")
	}
	waitfor.Until(t, "the steer to register its pending send", func() bool {
		return app.triageRouter().HasPendingSendForThread(thread.ID) && rec.hasEvent(string(eventchan.ProviderQueueFlushed))
	})
	assertSendsPendingFrames(t, app, rec, thread.ID, "flushed, awaiting the echo", true)

	echoMeta, _ := json.Marshal(map[string]any{"provider_item_id": "wire-user-1", "client_id": "user:3:flush:1"})
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: thread.ID, TurnIndex: 3, ItemID: "user:3:flush:1",
		Content: "drained", Meta: echoMeta, Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	assertSendsPendingFrames(t, app, rec, thread.ID, "echoed", true, false)
}

// The snapshot names a thread whose only activity is a pending send, and
// folds the flag into the row of a thread that has other activity.
func TestListThreadLiveActivityReportsSendsPending(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	running := seedLiveStateTodoThread(t, app, "pending-running")
	queuedOnly := seedLiveStateTodoThread(t, app, "pending-queued-only")
	idle := seedLiveStateTodoThread(t, app, "pending-idle")
	sessionStarting(t, app, running.ID, queuedOnly.ID)

	if err := app.triageRouter().Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: running.ID, TurnID: "turn-1", Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	app.triageRouter().RegisterQueueItem(running.ID, triage.QueuedFlushItem{ID: "q1", Message: "next"})
	app.triageRouter().RegisterQueueItem(queuedOnly.ID, triage.QueuedFlushItem{ID: "q2", Message: "waiting"})
	assertSendsPendingFrames(t, app, rec, queuedOnly.ID, "queued", true)
	assertSendsPendingFrames(t, app, rec, running.ID, "queued behind the turn", true)

	rows, err := app.ListThreadLiveActivity()
	if err != nil {
		t.Fatal(err)
	}
	byThread := map[string]ThreadLiveActivity{}
	for _, row := range rows {
		if _, dup := byThread[row.ThreadID]; dup {
			t.Fatalf("thread %s listed twice: %+v", row.ThreadID, rows)
		}
		byThread[row.ThreadID] = row
	}
	if _, listed := byThread[idle.ID]; listed || len(rows) != 2 {
		t.Fatalf("rows = %+v, want the running and queued threads", rows)
	}
	if got := byThread[running.ID]; got.ActiveTurn == nil || !got.SendsPending {
		t.Fatalf("running row = %+v, want its turn and sends pending", got)
	}
	got := byThread[queuedOnly.ID]
	if got.ActiveTurn != nil || !got.SendsPending || got.ApprovalRequestIDs == nil || got.UserInputRequestIDs == nil {
		t.Fatalf("queued-only row = %+v, want only sends pending, with empty request lists", got)
	}
}

// Once stopped, the publisher joins its worker and publishes nothing more.
func TestSendsPendingStopsPublishing(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	const threadID = "sends-pending-stop"

	app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{ID: "q1", Message: "queued"})
	app.stopSendsPending()
	before := sendsPendingFrames(t, app, rec, threadID)
	app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{ID: "q2", Message: "late"})
	if _, ok := app.triageRouter().RemoveQueuedFlushItem(threadID, "q1"); !ok {
		t.Fatal("q1 not removed")
	}
	if _, ok := app.triageRouter().RemoveQueuedFlushItem(threadID, "q2"); !ok {
		t.Fatal("q2 not removed")
	}
	if got := sendsPendingFrames(t, app, rec, threadID); !slices.Equal(got, before) {
		t.Fatalf("frames after stop = %v, want unchanged %v", got, before)
	}
}

// The dispatcher's own exits end the pending stretch: a revert that throws
// the batches away, a session end that drains them, and a dispatch that
// leaves nothing behind.
func TestSendsPendingClearsOnDispatcherExits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		exit func(*App, string)
	}{
		{"rollback", func(app *App, threadID string) { app.dropFlushQueue(threadID) }},
		{"session end", func(app *App, threadID string) { app.takeFlushDispatch(threadID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, rec := newAppForFlushQueueRPC(t)
			threadID := "sends-pending-" + tc.name
			sessionStarting(t, app, threadID)
			// Stand in for a running worker so the batch stays queued.
			app.flushDispatch.mu.Lock()
			app.ensureFlushDispatchMapsLocked()
			app.flushDispatch.running[threadID] = true
			app.flushDispatch.mu.Unlock()
			app.queueTestBatch(threadID, []triage.QueuedFlushItem{{ID: "q1", Message: "queued"}})
			assertSendsPendingFrames(t, app, rec, threadID, "queued in the dispatcher", true)
			tc.exit(app, threadID)
			assertSendsPendingFrames(t, app, rec, threadID, "exited", true, false)
		})
	}
	t.Run("dispatch that drops its message", func(t *testing.T) {
		t.Parallel()
		app, rec := newAppForFlushQueueRPC(t)
		thread := testThread("sends-pending-dropped")
		thread.Provider = string(provider.Codex)
		thread.WorkspacePath = t.TempDir()
		if err := app.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		// An empty message (admitted by older clients) is settled and
		// dropped rather than delivered or requeued.
		app.queueTestBatch(thread.ID, []triage.QueuedFlushItem{{ID: "q1", Payload: json.RawMessage(`{}`), NoRow: true}})
		waitfor.Until(t, "the dispatch worker to finish", func() bool {
			app.flushDispatch.mu.Lock()
			defer app.flushDispatch.mu.Unlock()
			return !app.flushDispatch.running[thread.ID]
		})
		// The publisher may read only after the drop and publish nothing;
		// either way the last answer published is idle.
		frames := sendsPendingFrames(t, app, rec, thread.ID)
		if (len(frames) > 0 && frames[len(frames)-1]) || app.triageRouter().SendsPending(thread.ID) {
			t.Fatalf("frames = %v, want none or the last one idle", frames)
		}
		if _, listed := app.sendsPendingThreads()[thread.ID]; listed {
			t.Fatal("snapshot set still names the thread")
		}
	})
}

// RegisterQueueItem answers with the thread's sends-pending state once the
// message is queued, as of the newest frame on the channel: the frame that
// reported it is at or below the answer's sequence, every later change above.
func TestRegisterQueueItemAnswersSendsPendingAtItsFrameSequence(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	bus := transport.NewEventBus(64)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	sub := bus.Subscribe()
	t.Cleanup(sub.Close)
	thread := testThread("sends-pending-order")
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	sessionStarting(t, app, thread.ID, "sends-pending-other")
	type frame struct {
		SendsPendingEvent
		seq uint64
	}
	var frames []frame
	// collect reads the bus until n sends-pending frames have arrived.
	collect := func(n int) {
		t.Helper()
		waitSendsPendingIdle(t, app)
		deadline := time.After(2 * time.Second)
		for len(frames) < n {
			select {
			case e := <-sub.Events():
				if e.Channel != string(eventchan.ProviderSendsPending) {
					continue
				}
				var evt SendsPendingEvent
				if err := json.Unmarshal(e.Data, &evt); err != nil {
					t.Fatalf("decode %s: %v", e.Data, err)
				}
				frames = append(frames, frame{evt, e.Seq})
			case <-deadline:
				t.Fatalf("frames %+v, want %d", frames, n)
			}
		}
	}
	register := func(message, sendID string) SendsPendingAnswer {
		t.Helper()
		item, err := app.RegisterQueueItem(context.Background(), thread.ID, message, SendMessageOptions{SendID: sendID})
		if err != nil {
			t.Fatalf("RegisterQueueItem(%q): %v", sendID, err)
		}
		if item.ID == "" {
			t.Fatalf("RegisterQueueItem(%q) = %+v", sendID, item)
		}
		return item.SendsPending
	}

	// The worker is stopped so the reply's own publish emits each frame;
	// the test publishes the other changes itself.
	app.stopSendsPending()
	holdFlushQueue(app)

	// Another thread's frame comes first: the sequence is the channel's.
	app.triageRouter().RegisterQueueItem("sends-pending-other", triage.QueuedFlushItem{ID: "other", Message: "other"})
	app.publishSendsPending("sends-pending-other")
	collect(1)

	first := register("first", "send-1")
	collect(2)
	reported := frames[1]
	if reported.ThreadID != thread.ID || !reported.Pending || !first.Pending || first.Sequence != reported.seq {
		t.Fatalf("answer %+v, frames %+v: want pending as of the frame that reported it", first, frames)
	}
	// The answer did not change, so neither did its sequence.
	if second := register("second", "send-2"); second != first {
		t.Fatalf("second answer = %+v, want %+v", second, first)
	}

	for _, item := range app.triageRouter().QueuedFlushItems(thread.ID) {
		if _, ok := app.triageRouter().RemoveQueuedFlushItem(thread.ID, item.ID); !ok {
			t.Fatalf("%s not removed", item.ID)
		}
	}
	cleared := app.publishSendsPending(thread.ID)
	collect(3)
	if got := frames[2]; got.ThreadID != thread.ID || got.Pending || cleared.Pending || cleared.Sequence != got.seq || got.seq <= first.Sequence {
		t.Fatalf("cleared answer %+v, frames %+v: want the clear as of its own frame, after %d", cleared, frames, first.Sequence)
	}
}

// A frame that reads nothing pending names the newest queue_flushed it saw,
// and one follows every flush, even when pending was never published.
func TestSendsPendingFrameCoversTheFlushesItSaw(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	bus := transport.NewEventBus(64)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	sub := bus.Subscribe()
	t.Cleanup(sub.Close)
	thread := testThread("sends-pending-covers")
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	// The test publishes every answer itself.
	app.stopSendsPending()
	// A message is pending only while the thread has a session to take it.
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "live"})

	// next returns the next frame on either channel: a queue_flushed
	// sequence, or a sends_pending frame.
	next := func() (flushed uint64, pending *SendsPendingEvent) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case e := <-sub.Events():
				switch e.Channel {
				case string(eventchan.ProviderQueueFlushed):
					return e.Seq, nil
				case string(eventchan.ProviderSendsPending):
					var evt SendsPendingEvent
					if err := json.Unmarshal(e.Data, &evt); err != nil {
						t.Fatalf("decode %s: %v", e.Data, err)
					}
					return 0, &evt
				}
			case <-deadline:
				t.Fatal("no frame")
			}
		}
	}
	noFrame := func(stage string) {
		t.Helper()
		select {
		case e := <-sub.Events():
			t.Fatalf("%s: unexpected %s frame %s", stage, e.Channel, e.Data)
		case <-time.After(50 * time.Millisecond):
		}
	}
	flush := func(threadID, itemID string) uint64 {
		t.Helper()
		group := []triage.QueuedFlushItem{{ID: itemID, Message: itemID}}
		app.beginFlushDispatchVisibility(threadID, group)
		defer app.endFlushDispatchVisibility(threadID)
		app.publishFlushDispatch(threadID, group, []QueueFlushedItem{{QueueItemID: itemID, UserItemID: "user-" + itemID, Message: itemID}})
		seq, _ := next()
		if seq == 0 {
			t.Fatalf("flush %s: want a queue_flushed frame", itemID)
		}
		return seq
	}
	settled := func(stage string, want uint64) {
		t.Helper()
		_, evt := next()
		if evt == nil || evt.ThreadID != thread.ID || evt.Pending || evt.FlushedThrough != want {
			t.Fatalf("%s: frame %+v, want nothing pending through %d", stage, evt, want)
		}
	}

	unsettled := func(stage string, through uint64, want ...string) {
		t.Helper()
		got, err := app.ListUnsettledFlushes()
		if err != nil {
			t.Fatalf("%s: ListUnsettledFlushes: %v", stage, err)
		}
		if got.FlushedThrough != through || !slices.Equal(got.UnsettledThreadIDs, want) {
			t.Fatalf("%s: settlement = %+v, want through %d unsettled %v", stage, got, through, want)
		}
	}
	unsettled("before any flush", 0)

	// The echo beat every publish: the answer never read pending, and the
	// flush is still owed its frame.
	first := flush(thread.ID, "first")
	unsettled("flush with no frame yet", first, thread.ID)
	app.publishSendsPending(thread.ID)
	settled("flush never published as pending", first)
	unsettled("flush covered by its frame", first)
	app.publishSendsPending(thread.ID)
	noFrame("answer unchanged and no flush owed")

	// Another thread's flush moves the sequence and owes this thread nothing.
	other := flush("sends-pending-covers-other", "other")
	app.publishSendsPending(thread.ID)
	noFrame("another thread's flush")

	// A flush whose echo is still out reads pending; the frame that clears
	// it names every flush up to its own read.
	second := flush(thread.ID, "second")
	app.triageRouter().RegisterQueueItem(thread.ID, triage.QueuedFlushItem{ID: "waiting", Message: "waiting"})
	app.publishSendsPending(thread.ID)
	if _, evt := next(); evt == nil || !evt.Pending || evt.FlushedThrough != second {
		t.Fatalf("pending frame %+v, want pending through %d", evt, second)
	}
	third := flush("sends-pending-covers-other", "third")
	// Both threads hold a flush no frame has covered: this one still reads
	// pending, the other has not been published.
	unsettled("pending and unpublished", third, "sends-pending-covers", "sends-pending-covers-other")
	if _, ok := app.triageRouter().RemoveQueuedFlushItem(thread.ID, "waiting"); !ok {
		t.Fatal("waiting not removed")
	}
	app.publishSendsPending(thread.ID)
	settled("cleared after a later flush", third)
	unsettled("this thread covered", third, "sends-pending-covers-other")
	if first >= other || other >= second || second >= third {
		t.Fatalf("flush sequences %d %d %d %d, want increasing", first, other, second, third)
	}

	state, err := app.GetThreadLiveState(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadLiveState: %v", err)
	}
	if state.FlushedThrough != third {
		t.Fatalf("live state flushedThrough = %d, want %d", state.FlushedThrough, third)
	}
}

// A flush whose batch a rollback already cleared from the dispatch
// bookkeeping still gets the frame that covers it.
func TestSendsPendingCoversAFlushWithNoDispatchRecord(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	const threadID = "sends-pending-no-record"
	group := []triage.QueuedFlushItem{{ID: "orphan", Message: "orphan"}}
	app.publishFlushDispatch(threadID, group, []QueueFlushedItem{{QueueItemID: "orphan", UserItemID: "user-orphan", Message: "orphan"}})

	assertSendsPendingFrames(t, app, rec, threadID, "flush with no dispatch record", false)
}
