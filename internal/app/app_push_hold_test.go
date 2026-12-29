package app

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/notify"
	"agent-overflow/internal/transport"
)

type fakePushClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakePushTimer
}

type fakePushTimer struct {
	clock   *fakePushClock
	fireAt  time.Time
	fn      func()
	stopped bool
	fired   bool
}

func newFakePushClock() *fakePushClock {
	return &fakePushClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakePushClock) AfterFunc(d time.Duration, f func()) pushTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakePushTimer{clock: c, fireAt: c.now.Add(d), fn: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakePushTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	return true
}

func (c *fakePushClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakePushTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.fireAt.After(c.now) {
			t.fired = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.fn()
	}
}

func pushHoldTestApp(t *testing.T) (*App, *fakePushSender, *transport.EventBus, *fakePushClock) {
	t.Helper()
	app, sender := pushApp(t)
	bus := transport.NewEventBus(32)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	clock := newFakePushClock()
	app.push.mu.Lock()
	app.push.clock = clock
	app.push.mu.Unlock()
	pairPhone(t, app, "thumb-phone", "grant-phone")
	return app, sender, bus, clock
}

func approvalSend() notify.Send {
	return notify.Send{
		ID:     "approval:req-1",
		Kind:   notify.KindApprovalNeeded,
		Title:  "Run rm -rf",
		Body:   "Approval needed",
		Target: notify.Target{Kind: notify.TargetThread, ThreadID: mappingThreadID},
	}
}

func TestPushHoldAwaySendsImmediatelyAndNonDesktopCannotHold(t *testing.T) {
	t.Parallel()
	app, sender, bus, _ := pushHoldTestApp(t)

	// A phone subscriber (personalDesktop=false) reporting active=true must
	// NEVER hold phone pushes.
	phoneSub := bus.Subscribe()
	defer phoneSub.Close()
	phoneSub.SetPersonalDesktop(false)
	phoneSub.SetPresenceState(true, true, nil)

	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages = %d, want 1 immediate push", got)
	}
}

func TestPushHoldActiveDesktopCancelsOnRetractionWithZeroRelayTraffic(t *testing.T) {
	t.Parallel()
	app, sender, bus, _ := pushHoldTestApp(t)

	desktopSub := bus.Subscribe()
	defer desktopSub.Close()
	desktopSub.SetPersonalDesktop(true)
	desktopSub.SetPresenceState(true, true, nil)

	// Turn completes while user is active at a personal desktop -> held.
	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages while active = %d, want 0 (held)", got)
	}

	// User reads or resumes the thread -> retraction cancels held entry, 0 pushes sent.
	firedPush(t, app, retractSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages after read-retraction of held alert = %d, want 0", got)
	}

	// Even when desktop later goes idle, nothing stale flushes.
	desktopSub.SetPresenceState(false, false, nil)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages after idle = %d, want 0", got)
	}
}

func TestPushHoldFlushesWhenLastPersonalDesktopGoesIdleOrDisconnects(t *testing.T) {
	t.Parallel()
	app, sender, bus, _ := pushHoldTestApp(t)

	desk1 := bus.Subscribe()
	desk1.SetPersonalDesktop(true)
	desk1.SetPresenceState(false, true, nil)
	desk2 := bus.Subscribe()
	desk2.SetPersonalDesktop(true)
	desk2.SetPresenceState(false, true, nil)

	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages while 2 desktops active = %d, want 0", got)
	}

	// First desktop goes idle: second is still active, so still held.
	desk1.SetPresenceState(false, false, nil)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages while 1 desktop still active = %d, want 0", got)
	}

	// Second desktop disconnects (e.g. lid closed): held alert flushes immediately.
	desk2.Close()
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages after last desktop disconnect = %d, want 1", got)
	}
	desk1.Close()
}

func TestPushHoldUrgentEscalatesAt60SecondsUnlessRetracted(t *testing.T) {
	t.Parallel()
	app, sender, bus, clock := pushHoldTestApp(t)

	desktopSub := bus.Subscribe()
	defer desktopSub.Close()
	desktopSub.SetPersonalDesktop(true)
	desktopSub.SetPresenceState(false, true, nil)

	// Urgent approval held while active.
	firedPush(t, app, approvalSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages at 0s = %d, want 0", got)
	}

	// At 59s: still held.
	clock.Advance(59 * time.Second)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages at 59s = %d, want 0", got)
	}

	// At 60s: escalates to phone automatically even while desktop stays active!
	clock.Advance(1 * time.Second)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 1 || sender.messages()[0].Tag != "approval:req-1" {
		t.Fatalf("messages at 60s = %+v, want 1 escalated approval", sender.messages())
	}

	// A second urgent alert retracted before 60s never escalates.
	second := approvalSend()
	second.ID = "approval:req-2"
	firedPush(t, app, second)
	clock.Advance(30 * time.Second)
	app.push.queue.Wait()
	firedPush(t, app, notify.Send{ID: "approval:req-2", Kind: notify.KindApprovalNeeded, Retract: true})
	clock.Advance(60 * time.Second)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages after cancelled second approval = %d, want 1", got)
	}
}

func TestPushHoldLocalOSIdleProbeFlushesOnLockOrIdle(t *testing.T) {
	t.Parallel()
	app, sender, bus, clock := pushHoldTestApp(t)

	var localActive atomic.Bool
	localActive.Store(true)
	SetOSIdleProbe(app, localActive.Load)

	localSub := bus.Subscribe()
	defer localSub.Close()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)
	// Note: SPA did not send active=true (e.g. user is reading Jira in another app),
	// so OS idle probe is what keeps this desktop active.

	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages while local OS active = %d, want 0", got)
	}

	// Screen locks or OS idle crosses 2m -> next idle poll tick flushes held alert.
	localActive.Store(false)
	clock.Advance(localIdlePollInterval)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages after local OS idle = %d, want 1", got)
	}
}
