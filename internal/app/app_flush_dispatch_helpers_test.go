package app

import (
	"slices"
	"testing"

	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/triage"
)

// dispatchThroughWorker hands items to threadID's dispatch worker, as
// triage's flush does (enqueueFlushDispatch), and returns once the worker
// has finished every batch it holds for the thread.
func dispatchThroughWorker(t *testing.T, a *App, threadID string, items []triage.QueuedFlushItem) {
	t.Helper()
	items = handedOut(a, threadID, items)
	a.enqueueFlushDispatch(threadID, items)
	waitfor.Until(t, "the thread's dispatch worker to finish its batches", func() bool {
		a.flushDispatch.mu.Lock()
		defer a.flushDispatch.mu.Unlock()
		return !a.flushDispatch.running[threadID]
	})
}

// handedOut is items as triage's flush hands them out: stamped with the
// thread's dispatch generation, and those a test made without a durable row
// marked so (triage.QueuedFlushItem.NoRow), as the dispatch sends only
// messages whose rows stand.
func handedOut(a *App, threadID string, items []triage.QueuedFlushItem) []triage.QueuedFlushItem {
	out := slices.Clone(items)
	ids := make([]string, 0, len(out))
	for _, item := range out {
		ids = append(ids, item.ID)
	}
	present, err := a.store.FlushQueueItemsPresent(threadID, ids)
	if err != nil {
		panic(err)
	}
	generation := a.currentFlushDispatchGeneration(threadID)
	for i := range out {
		out[i].DispatchGeneration = generation
		out[i].NoRow = out[i].NoRow || !present[out[i].ID]
	}
	return out
}

// beginFlushDispatchVisibility shows items as the batch threadID's worker
// is dispatching, as the worker records it, for a test that reads the queue
// snapshot mid-dispatch.
func (a *App) beginFlushDispatchVisibility(threadID string, items []triage.QueuedFlushItem) {
	a.flushDispatch.mu.Lock()
	a.ensureFlushDispatchMapsLocked()
	a.flushDispatch.dispatching[threadID] = items
	a.markSendsPendingDirty(threadID)
	a.flushDispatch.mu.Unlock()
}

// endFlushDispatchVisibility clears what beginFlushDispatchVisibility showed.
func (a *App) endFlushDispatchVisibility(threadID string) {
	a.flushDispatch.mu.Lock()
	delete(a.flushDispatch.dispatching, threadID)
	a.markSendsPendingDirty(threadID)
	a.flushDispatch.mu.Unlock()
}
