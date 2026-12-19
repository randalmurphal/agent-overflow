package app

import (
	"context"
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// A reconnect must see the same accepted message while triage hands it to
// the worker, while the worker waits for the thread lock, and after dispatch.
func TestLiveQueueSnapshotCoversDispatchHandoff(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := testThread("live-queue-handoff")
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	holdFlushQueue(app)
	queued, err := app.RegisterQueueItem(context.Background(), thread.ID, "keep visible", SendMessageOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A message that waited in triage's queue stays unmarked at every stage
	// until it is sent.
	check := func(stage string, dispatching bool) {
		t.Helper()
		live, err := app.GetThreadLiveState(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(live.QueueItems) != 1 || live.QueueItems[0].ID != queued.ID || live.QueueItems[0].Dispatching != dispatching {
			t.Fatalf("%s: live queue = %+v, want %s with dispatching %v", stage, live.QueueItems, queued.ID, dispatching)
		}
	}
	check("queued", false)
	app.triageRouter().SetFlushDispatcher(func(id string, items []triage.QueuedFlushItem) {
		check("claimed by triage", false)
		app.beginFlushDispatchVisibility(id, items)
	})
	defer app.endFlushDispatchVisibility(thread.ID)
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("queue did not drain")
	}
	check("held by worker", false)
}

func TestLiveQueueSnapshotHasOneHomeAcrossPendingRegistration(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := testThread("live-queue-registration")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	group := []triage.QueuedFlushItem{{ID: "q1", Message: "first"}, {ID: "q2", Message: "second"}}
	app.beginFlushDispatchVisibility(thread.ID, group)
	defer app.endFlushDispatchVisibility(thread.ID)
	app.triageRouter().RegisterPendingFlushSendWithExpectation(thread.ID, "q1", store.Item{
		ID: "user:flush:joined", ThreadID: thread.ID, Kind: "user_text", Summary: "first and second",
	}, 1, triage.PendingSendExpectation{})
	before, err := app.GetThreadLiveState(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.QueueItems) != 2 || len(before.FlushedItems) != 0 {
		t.Fatalf("before publication: %+v", before)
	}
	app.publishFlushDispatch(thread.ID, group, []QueueFlushedItem{{QueueItemID: "q1", UserItemID: "user:flush:joined"}})
	after, err := app.GetThreadLiveState(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.QueueItems) != 0 || len(after.FlushedItems) != 1 {
		t.Fatalf("after publication: %+v", after)
	}
}

// Snapshot publication and removal from dispatch must share the lock. A
// delayed snapshot published outside it could reclaim an already-flushed
// message, which the next empty snapshot would then erase from the preview.
func TestQueuePublicationHoldsDispatchOwnership(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	group := []triage.QueuedFlushItem{{ID: "q", Message: "pending"}}
	app.beginFlushDispatchVisibility("thread", group)
	defer app.endFlushDispatchVisibility("thread")
	var channels []string
	app.setTestEmitHook(func(channel string, _ any) {
		// provider:sends_pending is published by its own worker from an
		// answer read under dispatch ownership; it is not a queue snapshot.
		if channel == string(eventchan.ProviderSendsPending) {
			return
		}
		channels = append(channels, channel)
		if app.flushDispatch.mu.TryLock() {
			app.flushDispatch.mu.Unlock()
			t.Errorf("%s published without dispatch ownership", channel)
		}
	})
	app.emitQueueStateChanged("thread")
	app.publishFlushDispatch("thread", group, []QueueFlushedItem{{QueueItemID: "q", UserItemID: "u"}})
	app.emitQueueStateChanged("thread")
	if len(channels) != 3 {
		t.Fatalf("publications = %v", channels)
	}
}

func TestDispatchReleasesTriageClaimBeforeWorkerCanSettle(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	const threadID = "claim-transfer"
	// Stand in for an already-running worker; this admission only appends.
	app.flushDispatch.mu.Lock()
	app.ensureFlushDispatchMapsLocked()
	app.flushDispatch.running[threadID] = true
	app.flushDispatch.mu.Unlock()
	app.triageRouter().SetFlushDispatcher(func(id string, items []triage.QueuedFlushItem) {
		app.enqueueFlushDispatch(id, items)
		// The callback has not returned yet, so tryFlushQueue's deferred release
		// has not run. App now owns the entire batch and may settle immediately.
		if claimed := app.triageRouter().QueuedFlushItems(id); len(claimed) != 0 {
			t.Fatalf("claim survived transfer to worker: %+v", claimed)
		}
		if queued := app.queueSnapshotForThread(id); len(queued) != 1 || queued[0].ID != "q" {
			t.Fatalf("worker lost the transferred message: %+v", queued)
		}
	})
	app.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{ID: "q", Message: "pending"})
	if !app.triageRouter().FlushQueuedItems(threadID) {
		t.Fatal("queue did not dispatch")
	}
}

// Withdrawal can empty the reserved batch before the worker picks it up.
// The next admission still has to reach the dispatcher.
func TestWithdrawalBeforeFlushWorkerStarts(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	const threadID = "empty-head"
	app.flushDispatch.mu.Lock()
	app.ensureFlushDispatchMapsLocked()
	app.flushDispatch.running[threadID] = true
	app.flushDispatch.mu.Unlock()
	r := app.triageRouter()
	r.DispatchQueueItem(threadID, triage.QueuedFlushItem{ID: "a"})
	if copies := app.forgetUnsentCopies(threadID, "a"); len(copies) != 1 {
		t.Fatalf("withdrawn copies %v", copies)
	}
	var sent []triage.QueuedFlushItem
	r.SetFlushDispatcher(func(_ string, items []triage.QueuedFlushItem) { sent = append(sent, items...) })
	r.DispatchQueueItem(threadID, triage.QueuedFlushItem{ID: "b"})
	app.runFlushDispatchWorker(threadID)
	if len(sent) != 1 || sent[0].ID != "b" {
		t.Fatalf("dispatched %v, want b", sent)
	}
}

// A rollback can keep the session alive. It takes everything already
// admitted to the worker, including work behind a reserved head.
func TestFlushTakeoverIncludesEligibleTail(t *testing.T) {
	t.Parallel()
	for _, boundary := range []bool{false, true} {
		app, _ := newAppForFlushQueueRPC(t)
		const id = "rollback"
		app.flushDispatch.mu.Lock()
		app.ensureFlushDispatchMapsLocked()
		app.flushDispatch.running[id] = true
		app.flushDispatch.mu.Unlock()
		r := app.triageRouter()
		r.DispatchQueueItem(id, triage.QueuedFlushItem{ID: "a"})
		if boundary {
			r.RegisterQueueItem(id, triage.QueuedFlushItem{ID: "b"})
			r.FlushQueuedItems(id)
		} else {
			r.DispatchQueueItem(id, triage.QueuedFlushItem{ID: "b"})
		}
		r.RegisterQueueItem(id, triage.QueuedFlushItem{ID: "held"})
		taken := app.takeFlushDispatch(id, true)
		if len(taken) != 2 || taken[0].ID != "a" || taken[1].ID != "b" {
			t.Fatalf("boundary %v took %v, want a and b", boundary, taken)
		}
		if queued := r.QueuedFlushItems(id); len(queued) != 1 || queued[0].ID != "held" {
			t.Fatalf("left %v, want held", queued)
		}
	}
}
