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
	a.queueTestBatch(threadID, items)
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

// queueTestBatch offers one drain to the actual worker. Fixtures may
// already have queued the same messages while dispatch was disabled.
func (a *App) queueTestBatch(threadID string, items []triage.QueuedFlushItem) {
	a.ensureTriageRouter()
	r := a.triageRouter()
	previous := r.SetFlushDispatcher(a.enqueueFlushDispatch)
	defer func() { r.SetFlushDispatcher(previous) }()
	for _, item := range items {
		r.RemoveQueuedFlushItem(threadID, item.ID)
		r.RegisterQueueItem(threadID, item)
	}
	r.FlushQueuedItems(threadID)
}

// Reserve a head without starting the worker for a mid-dispatch snapshot.
func (a *App) beginFlushDispatchVisibility(threadID string, items []triage.QueuedFlushItem) {
	a.ensureTriageRouter()
	r := a.triageRouter()
	if r.ScheduleFlush(threadID, items[0].DispatchGeneration) {
		return
	}
	previous := r.SetFlushDispatcher(func(id string, batch []triage.QueuedFlushItem) {
		r.ScheduleFlush(id, batch[0].DispatchGeneration)
	})
	defer func() { r.SetFlushDispatcher(previous) }()
	for _, item := range items {
		r.RegisterQueueItem(threadID, item)
	}
	r.FlushQueuedItems(threadID)
}

func (a *App) endFlushDispatchVisibility(threadID string) {
	r := a.triageRouter()
	r.FinishFlushBatch(threadID, r.FlushDispatchGeneration(threadID))
}
