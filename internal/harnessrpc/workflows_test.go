package harnessrpc

import (
	"encoding/json"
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

func newWorkflowStateSubscriber(t *testing.T, bus *transport.EventBus) *transport.Subscriber {
	t.Helper()
	sub := bus.Subscribe()
	t.Cleanup(sub.Close)
	sub.SetChannels([]string{string(eventchan.WorkflowItemState)})
	return sub
}

func fillWorkflowSubscriber(t *testing.T, bus *transport.EventBus, sub *transport.Subscriber, itemID string) {
	t.Helper()
	fillCount := cap(sub.Events())
	for range fillCount {
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: itemID,
			From:   engine.StateRunning,
			To:     engine.StateRunning,
		})
	}
	if got := len(sub.Events()); got != fillCount {
		t.Fatalf("precondition failed: len(sub.Events()) = %d, want %d", got, fillCount)
	}
}

func TestAwaitSeedWorkflowTarget(t *testing.T) {
	harness, host := newHarnessTestHost(t)

	t.Run("deferred gap reconciles durable state", func(t *testing.T) {
		bus := transport.NewEventBus(transport.DefaultRingCapacity)
		sub := newWorkflowStateSubscriber(t, bus)

		seedTestWorkItem(t, host.store, "item-target", engine.StateRunning, "")
		fillWorkflowSubscriber(t, bus, sub, "item-other")
		if len(sub.DeferredReady()) != 0 {
			t.Fatal("precondition failed: deferred already armed before overflow")
		}

		if err := host.store.UpdateWorkItemState("item-target", string(engine.StateDone), "", time.Now().UnixMilli()); err != nil {
			t.Fatalf("UpdateWorkItemState: %v", err)
		}
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: "item-target",
			From:   engine.StateRunning,
			To:     engine.StateDone,
		})
		if len(sub.DeferredReady()) != 1 {
			t.Fatal("precondition failed: target transition did not overflow into deferred state")
		}

		// Long timeout ensures timeout fallback cannot mask a missed DeferredReady wakeup.
		start := time.Now()
		if err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-target", engine.StateDone, 10*time.Second); err != nil {
			t.Fatalf("awaitSeedWorkflowTarget failed on deferred gap: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("deferred gap reconciliation took %v; expected immediate wakeup", elapsed)
		}
	})

	t.Run("inline gap reports terminal state before target", func(t *testing.T) {
		bus := transport.NewEventBus(transport.DefaultRingCapacity)
		sub := newWorkflowStateSubscriber(t, bus)

		seedTestWorkItem(t, host.store, "item-failed", engine.StateRunning, "")
		fillWorkflowSubscriber(t, bus, sub, "item-other")

		if err := host.store.UpdateWorkItemState("item-failed", string(engine.StateFailed), "agent-error", time.Now().UnixMilli()); err != nil {
			t.Fatalf("UpdateWorkItemState: %v", err)
		}
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: "item-failed",
			From:   engine.StateRunning,
			To:     engine.StateFailed,
			Reason: engine.Reason("agent-error"),
		})
		if len(sub.DeferredReady()) != 1 {
			t.Fatal("precondition failed: item-failed transition did not overflow")
		}
		// Drain the wake signal and one slot so the next event lands inline with Gap=true.
		<-sub.DeferredReady()
		<-sub.Events()
		_, _ = bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
			ItemID: "item-other",
			From:   engine.StateRunning,
			To:     engine.StateRunning,
		})
		if got, want := len(sub.Events()), cap(sub.Events()); got != want {
			t.Fatalf("precondition failed: inline gap event did not fill vacated slot (len=%d, want=%d)", got, want)
		}

		start := time.Now()
		err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-failed", engine.StateDone, 10*time.Second)
		if err == nil || !strings.Contains(err.Error(), `reached terminal/resting state "failed"`) {
			t.Fatalf("expected terminal state error, got: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("inline gap reconciliation took %v; expected immediate wakeup", elapsed)
		}
	})

	t.Run("timeout reconciles reached target and rejects still-running item", func(t *testing.T) {
		bus := transport.NewEventBus(transport.DefaultRingCapacity)
		sub := newWorkflowStateSubscriber(t, bus)

		seedTestWorkItem(t, host.store, "item-already-done", engine.StateDone, "")
		if err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-already-done", engine.StateDone, 5*time.Millisecond); err != nil {
			t.Fatalf("expected timeout reload to succeed when item is already at target, got: %v", err)
		}

		seedTestWorkItem(t, host.store, "item-still-running", engine.StateRunning, "")
		err := harness.awaitSeedWorkflowTargetWithTimeout(sub, "item-still-running", engine.StateDone, 5*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "timed out waiting for target") {
			t.Fatalf("expected timeout error for running item, got: %v", err)
		}
	})

	t.Run("bounded drain stops at initial snapshot", func(t *testing.T) {
		// Deterministic proof: an event enqueued while draining the initial
		// snapshot must remain buffered until the outer loop selects again.
		ch := make(chan transport.Event, 4)
		ch <- transport.Event{Seq: 1}
		handled := 0
		done, err := drainBufferedEvents(ch, func(event transport.Event) (bool, error) {
			handled++
			if event.Seq == 1 {
				ch <- transport.Event{Seq: 2}
			}
			return false, nil
		})
		if done || err != nil {
			t.Fatalf("drainBufferedEvents = (%v, %v), want (false, nil)", done, err)
		}
		if handled != 1 || len(ch) != 1 {
			t.Fatalf("handled=%d remaining=%d, want handled=1 remaining=1", handled, len(ch))
		}
	})

	t.Run("startSeedWorkflowItem narrows subscription to workflow:item-state", func(t *testing.T) {
		bus := transport.NewEventBus(transport.DefaultRingCapacity)
		host.eventBus = bus
		t.Cleanup(func() {
			host.eventBus = nil
			host.onSubscribe = nil
			host.startWorkflowRun = nil
		})

		var observedSub *transport.Subscriber
		host.onSubscribe = func(sub *transport.Subscriber) {
			observedSub = sub
		}
		host.startWorkflowRun = func(projectID, workflow, goal string, seeds json.RawMessage, stepMode bool) (store.WorkItem, error) {
			if observedSub == nil {
				t.Fatal("SubscribeEvents was not called before StartWorkflowRun")
			}
			item := seedTestWorkItem(t, host.store, "item-narrow", engine.StateRunning, "")
			if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]int{"i": 1}); err != nil {
				t.Fatalf("emit unrelated event: %v", err)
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
			if _, err := bus.Emit(eventchan.WorkflowItemState, engine.StateEvent{
				ItemID: item.ID,
				From:   engine.StateRunning,
				To:     engine.StateDone,
			}); err != nil {
				t.Fatalf("emit target state: %v", err)
			}
			// Positive proof: filter must admit workflow:item-state rather than
			// dropping it and relying on the 30s durable timeout fallback.
			if got := len(observedSub.Events()); got != 1 {
				t.Fatalf("narrowed subscriber queued %d target events, want 1", got)
			}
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
	})
}
