package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workgroup"
)

// The App's groups whose members start from whatever goroutine does the
// work: an emit, a send, a queued message's handoff, a subscribe or a
// provider event, while shutdown, the harness or a test waits on the
// group. The listing stops compiling when one of them is anything but a
// workgroup.Group, whose Wait allows that.
var _ = func(a *App) []*workgroup.Group {
	return []*workgroup.Group{
		&a.threadRequestsWG,
		&a.agentNoticeWork.wg,
		&a.flushDispatch.wg,
		&a.flushDispatch.activeStoreWG,
		&a.flushDispatch.postSendWG,
		&a.prUpdates.wg,
		&a.terminalThreads.wg,
		&a.reviewDiffFiles.pins,
		&a.browser.applyWG,
		&a.permissionModeFollowWG,
		&a.markThreadRead.wg,
		&a.memoryReports.wg,
		&a.sendsPending.wg,
	}
}

// Once threadRequestsWG is closed, each path that starts request work
// starts nothing and undoes what it claimed for the start. Only the
// group's refusal stops them here: the app's lifetime is not cancelled.
func TestRequestWorkAfterTheGroupClosesStartsNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// start attempts the work and reports what the refusal left wrong.
		start func(a *App) string
	}{
		{"sweeps", func(a *App) string {
			a.startThreadRequestSweeps()
			return ""
		}},
		{"poll", func(a *App) string {
			if !a.beginThreadRequestPoll() {
				return "the poll slot was taken"
			}
			a.startThreadRequestPoll(time.Now(), []store.ThreadRequest{{Token: "t"}}, nil)
			if !a.beginThreadRequestPoll() {
				return "the refused poll kept the poll slot"
			}
			return ""
		}},
		{"wake run", func(a *App) string {
			ran := false
			if a.startAgentWakeRun(store.AgentWake{ID: "w", ThreadID: "th"}, func(context.Context, *agentWakeRun) { ran = true }) {
				return "startAgentWakeRun reported a start"
			}
			if _, registered := a.agentWakes.runs["w"]; registered || ran {
				return "the refused run stayed registered or ran"
			}
			return ""
		}},
		{"peer rows", func(a *App) string {
			c := &a.threadAgentPeers
			c.mu.Lock()
			defer c.mu.Unlock()
			c.queued, c.running, c.perComputer = map[string]bool{"s": true}, map[string]bool{}, map[string]int{}
			c.waiting = []store.ThreadRequest{{Token: "s", TargetComputerID: "c"}}
			a.startPeerAgentRowsLocked()
			if c.inFlight != 0 || len(c.running) != 0 || c.perComputer["c"] != 0 {
				return fmt.Sprintf("the refused call is counted: inFlight %d running %v", c.inFlight, c.running)
			}
			return ""
		}},
		{"agent row emits", func(a *App) string {
			a.queueThreadAgentEmit(func(e *threadAgentEmits) { e.callers["caller"] = struct{}{} })
			e := &a.threadAgentEmits
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.draining {
				return "the refused drain left the emits marked draining"
			}
			return ""
		}},
		{"settlement", func(a *App) string {
			ran := false
			if a.goThreadRequestSettling(func() { ran = true }) || ran {
				return "the settlement started"
			}
			if n := a.threadRequestSettling.Members(); n != 0 {
				return fmt.Sprintf("the refused settlement is still counted in threadRequestSettling (%d)", n)
			}
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := &App{}
			a.appCtx, a.appCancel = context.WithCancel(context.Background())
			t.Cleanup(a.appCancel)
			a.threadRequestsWG.Close()
			if problem := tc.start(a); problem != "" {
				t.Fatal(problem)
			}
			if n := a.threadRequestsWG.Members(); n != 0 {
				t.Fatalf("%d members started after Close", n)
			}
		})
	}
}

// Between shutdown's cancel and its Close of threadRequestsWG, a
// settlement is refused by the app's lifetime alone.
func TestASettlementAfterTheAppIsCancelledIsRefused(t *testing.T) {
	t.Parallel()
	a := &App{}
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	a.appCancel()
	ran := false
	if a.goThreadRequestSettling(func() { ran = true }) {
		t.Fatal("goThreadRequestSettling started work after the app was cancelled")
	}
	a.threadRequestsWG.Wait()
	if ran || a.threadRequestsWG.Members() != 0 {
		t.Fatal("work ran after the app was cancelled")
	}
}

// A wake whose delivery slot is free but whose settlement is refused gives
// the slot back and is dropped. The app is not cancelled, so the slot is
// the select's only ready case and the refusal is the group's.
func TestARefusedWakeGivesBackItsSlotAndIsDropped(t *testing.T) {
	t.Parallel()
	a := &App{}
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	t.Cleanup(a.appCancel)
	a.threadRequestsWG.Close()
	slots := a.threadWakeDeliverySlots()
	dropped, delivered := false, false
	a.runThreadWakeDetached(func() { delivered = true }, func() { dropped = true })
	if delivered || !dropped {
		t.Fatalf("delivered %v dropped %v; want the wake dropped", delivered, dropped)
	}
	if len(slots) != 0 {
		t.Fatalf("%d delivery slots held after the refusal", len(slots))
	}

	// Cancelled first, it is dropped before it takes a slot.
	cancelled := &App{}
	cancelled.appCtx, cancelled.appCancel = context.WithCancel(context.Background())
	cancelled.appCancel()
	dropped = false
	cancelled.runThreadWakeDetached(func() { delivered = true }, func() { dropped = true })
	if delivered || !dropped || len(cancelled.threadWakeDeliverySlots()) != 0 {
		t.Fatalf("cancelled: delivered %v dropped %v slots %d", delivered, dropped, len(cancelled.threadWakeDeliverySlots()))
	}
}
