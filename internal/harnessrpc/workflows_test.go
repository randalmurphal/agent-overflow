package harnessrpc

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/engine"
)

func seedTestWorkItem(t *testing.T, database *store.Store, id string, state engine.State, reason string) store.WorkItem {
	t.Helper()
	item := store.WorkItem{
		ID:            id,
		ProjectID:     "proj-wf",
		Goal:          "test goal",
		WorkflowID:    "wf-1",
		WorkflowScope: "project",
		State:         string(state),
		Reason:        reason,
		Source:        "manual",
		CreatedAt:     time.Now().UnixMilli(),
	}
	if err := database.CreateWorkItem(item); err != nil {
		t.Fatalf("CreateWorkItem(%s): %v", id, err)
	}
	return item
}

func TestAwaitSeedWorkflowTarget_DeferredGapReconcilesDurableState(t *testing.T) {
	harness, host := newHarnessTestHost(t)
	bus := transport.NewEventBus(transport.DefaultRingCapacity)
	sub := bus.Subscribe()
	defer sub.Close()
	sub.SetChannels([]string{string(eventchan.WorkflowItemState)})

	seedTestWorkItem(t, host.store, "item-target", engine.StateRunning, "")

	// Fill sub.Events() completely to cap(sub.Events()) with transitions for
	// another item so the final transition for item-target genuinely overflows
	// into sub's deferred gap state and must drain via DeferredReady/TakeDeferred
	// with no subsequent events.
	fillCount := cap(sub.Events())
	for range fillCount {
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: "item-other",
			From:   engine.StateRunning,
			To:     engine.StateRunning,
		})
	}
	if got := len(sub.Events()); got != fillCount {
		t.Fatalf("precondition failed: len(sub.Events()) = %d, want %d", got, fillCount)
	}
	if got := len(sub.DeferredReady()); got != 0 {
		t.Fatalf("precondition failed: deferred already armed before overflow")
	}

	if err := host.store.UpdateWorkItemState("item-target", string(engine.StateDone), "", time.Now().UnixMilli()); err != nil {
		t.Fatalf("UpdateWorkItemState: %v", err)
	}
	_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
		ItemID: "item-target",
		From:   engine.StateRunning,
		To:     engine.StateDone,
	})
	if got := len(sub.DeferredReady()); got != 1 {
		t.Fatalf("precondition failed: target transition did not overflow into deferred state")
	}

	// Use a 10s timeout and assert fast completion so the timeout fallback
	// cannot mask a failure to wake on DeferredReady.
	start := time.Now()
	if err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-target", engine.StateDone, 10*time.Second); err != nil {
		t.Fatalf("awaitSeedWorkflowTarget failed on deferred gap: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("deferred gap reconciliation took %v; expected immediate wakeup well before timeout", elapsed)
	}
}

func TestAwaitSeedWorkflowTarget_InlineGapReportsTerminalBeforeTarget(t *testing.T) {
	harness, host := newHarnessTestHost(t)
	bus := transport.NewEventBus(transport.DefaultRingCapacity)
	sub := bus.Subscribe()
	defer sub.Close()
	sub.SetChannels([]string{string(eventchan.WorkflowItemState)})

	seedTestWorkItem(t, host.store, "item-failed", engine.StateRunning, "")
	fillCount := cap(sub.Events())
	for range fillCount {
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: "item-other",
			From:   engine.StateRunning,
			To:     engine.StateRunning,
		})
	}
	if got := len(sub.Events()); got != fillCount {
		t.Fatalf("precondition failed: len(sub.Events()) = %d, want %d", got, fillCount)
	}

	if err := host.store.UpdateWorkItemState("item-failed", string(engine.StateFailed), "agent-error", time.Now().UnixMilli()); err != nil {
		t.Fatalf("UpdateWorkItemState: %v", err)
	}
	_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
		ItemID: "item-failed",
		From:   engine.StateRunning,
		To:     engine.StateFailed,
		Reason: engine.Reason("agent-error"),
	})
	if got := len(sub.DeferredReady()); got != 1 {
		t.Fatalf("precondition failed: item-failed transition did not overflow")
	}
	// Drain the wake signal and free one slot so the subsequent item-other event
	// enters sub.Events() carrying Gap=true inline rather than using TakeDeferred.
	<-sub.DeferredReady()
	<-sub.Events()
	_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
		ItemID: "item-other",
		From:   engine.StateRunning,
		To:     engine.StateRunning,
	})
	if got := len(sub.Events()); got != fillCount {
		t.Fatalf("precondition failed: inline gap event did not fill vacated slot (len=%d, want=%d)", got, fillCount)
	}

	start := time.Now()
	err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-failed", engine.StateDone, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), `reached terminal/resting state "failed"`) {
		t.Fatalf("expected terminal state error, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("inline gap reconciliation took %v; expected immediate wakeup well before timeout", elapsed)
	}
}

func TestAwaitSeedWorkflowTarget_TimeoutReconcilesTargetReached(t *testing.T) {
	harness, host := newHarnessTestHost(t)
	bus := transport.NewEventBus(transport.DefaultRingCapacity)
	sub := bus.Subscribe()
	defer sub.Close()

	seedTestWorkItem(t, host.store, "item-already-done", engine.StateDone, "")
	if err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-already-done", engine.StateDone, 10*time.Millisecond); err != nil {
		t.Fatalf("expected timeout reload to succeed when item is already at target, got: %v", err)
	}

	seedTestWorkItem(t, host.store, "item-still-running", engine.StateRunning, "")
	err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-still-running", engine.StateDone, 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for target") {
		t.Fatalf("expected timeout error for running item, got: %v", err)
	}
}

func TestAwaitSeedWorkflowTarget_BoundedDrainDoesNotStarveTimeout(t *testing.T) {
	harness, host := newHarnessTestHost(t)
	bus := transport.NewEventBus(transport.DefaultRingCapacity)
	sub := bus.Subscribe()
	defer sub.Close()
	sub.SetChannels([]string{string(eventchan.WorkflowItemState)})

	seedTestWorkItem(t, host.store, "item-busy-wait", engine.StateRunning, "")

	// Saturate and overflow with unrelated item transitions so DeferredReady is
	// armed, then keep replenishing continuously while the waiter runs. Bounded
	// draining must return to the outer select and honor the 50ms timeout.
	for range cap(sub.Events()) + 8 {
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: "item-noise",
			From:   engine.StateRunning,
			To:     engine.StateRunning,
		})
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
					ItemID: "item-noise",
					From:   engine.StateRunning,
					To:     engine.StateRunning,
				})
				runtime.Gosched()
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()

	start := time.Now()
	err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-busy-wait", engine.StateDone, 50*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for target") {
		t.Fatalf("expected timeout error under busy stream, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("busy stream starved timeout: took %v", elapsed)
	}
}

func TestStartSeedWorkflowItem_NarrowsSubscriptionToWorkflowItemState(t *testing.T) {
	harness, host := newHarnessTestHost(t)
	bus := transport.NewEventBus(transport.DefaultRingCapacity)
	host.eventBus = bus

	var observedSub *transport.Subscriber
	host.onSubscribe = func(sub *transport.Subscriber) {
		observedSub = sub
	}

	host.startWorkflowRun = func(projectID, workflow, goal string, seeds json.RawMessage, stepMode bool) (store.WorkItem, error) {
		if observedSub == nil {
			t.Fatal("SubscribeEvents was not called before StartWorkflowRun")
		}
		item := seedTestWorkItem(t, host.store, "item-narrow", engine.StateRunning, "")
		// Flood more unrelated events than cap(observedSub.Events()) so an
		// unnarrowed subscriber would both queue frames and overflow.
		for i := range cap(observedSub.Events()) + 200 {
			_, _ = bus.Emit(eventchan.ProviderItemEvent, map[string]int{"i": i})
		}
		if got := len(observedSub.Events()); got != 0 {
			t.Fatalf("unnarrowed subscriber accepted %d unrelated events", got)
		}
		if got := len(observedSub.DeferredReady()); got != 0 {
			t.Fatalf("unnarrowed subscriber armed deferred state on unrelated events")
		}
		if err := host.store.UpdateWorkItemState(item.ID, string(engine.StateDone), "", time.Now().UnixMilli()); err != nil {
			t.Fatalf("UpdateWorkItemState: %v", err)
		}
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: item.ID,
			From:   engine.StateRunning,
			To:     engine.StateDone,
		})
		return item, nil
	}

	itemID, err := harness.startSeedWorkflowItem("proj-wf", HarnessSeedWorkflowItem{
		Workflow: "wf-1",
		Goal:     "verify channel narrowing",
	}, json.RawMessage(`{}`), engine.StateDone)
	if err != nil {
		t.Fatalf("startSeedWorkflowItem: %v", err)
	}
	if itemID != "item-narrow" {
		t.Fatalf("itemID = %q, want item-narrow", itemID)
	}
}
