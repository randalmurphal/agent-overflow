package app

import (
	"testing"

	"agent-overflow/internal/triage"
)

// A blocked worker notification cannot hide a reservation or prevent
// a transfer or reaper from reading the count.
func TestPendingFlushWorkSeesReservedHead(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	r := app.triageRouter()
	hook, at, proceed := holdOnce()
	app.flushHandoffForTest = hook
	done := make(chan struct{})
	go func() { defer close(done); r.DispatchQueueItem("t", triage.QueuedFlushItem{ID: "a"}) }()
	within(t, "reserved", at)
	if !r.HasPendingWork("t") {
		t.Error("reserved head missing from pending work")
	}
	taken := app.takeFlushDispatch("t")
	close(proceed)
	within(t, "notification", done)
	app.flushDispatch.wg.Wait()
	if len(taken) != 1 || taken[0].ID != "a" || r.HasPendingWork("t") {
		t.Fatalf("take %v did not retire head", taken)
	}
}
