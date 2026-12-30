package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/push"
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

func TestPushHoldOSLockOverridesStaleInPageActiveBit(t *testing.T) {
	t.Parallel()
	app, sender, bus, clock := pushHoldTestApp(t)

	var osActive atomic.Bool
	osActive.Store(true)
	SetOSIdleProbe(app, osActive.Load)

	// Local embedded webview reported in-page active=true.
	localSub := bus.Subscribe()
	defer localSub.Close()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)
	localSub.SetPresenceState(true, true, nil)

	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages while OS active = %d, want 0", got)
	}

	// User locks screen (OS probe flips false) while the page's stale active bit
	// is still true -> OS probe wins and held alert flushes promptly.
	osActive.Store(false)
	clock.Advance(localIdlePollInterval)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages after OS lock despite stale page active bit = %d, want 1", got)
	}
}

func TestPushHoldRepeatedUrgentReplacementPreservesOriginal60sDeadline(t *testing.T) {
	t.Parallel()
	app, sender, bus, clock := pushHoldTestApp(t)

	desktopSub := bus.Subscribe()
	defer desktopSub.Close()
	desktopSub.SetPersonalDesktop(true)
	desktopSub.SetPresenceState(false, true, nil)

	first := approvalSend()
	first.Title = "First flag"
	firedPush(t, app, first)

	// At 45s, a replacement with the same ID arrives -> must NOT reset the 60s timer.
	clock.Advance(45 * time.Second)
	app.push.queue.Wait()
	replacement := approvalSend()
	replacement.Title = "Updated flag"
	firedPush(t, app, replacement)

	// 15s later (60s total from the original hold): escalates with updated content!
	clock.Advance(15 * time.Second)
	app.push.queue.Wait()
	msgs := sender.messages()
	if len(msgs) != 1 {
		t.Fatalf("messages at 60s total = %d, want 1", len(msgs))
	}
	env, err := push.DecryptEnvelope("grant-phone", testPushKeyBytes(1), msgs[0].Payload)
	if err != nil {
		t.Fatalf("DecryptEnvelope: %v", err)
	}
	if env.Title != "Updated flag" {
		t.Fatalf("escalated title = %q, want Updated flag", env.Title)
	}
}

func TestPushHoldImmediateSendSupersedesStaleHeldSameID(t *testing.T) {
	t.Parallel()
	app, sender, bus, clock := pushHoldTestApp(t)

	var osActive atomic.Bool
	osActive.Store(true)
	SetOSIdleProbe(app, osActive.Load)

	localSub := bus.Subscribe()
	defer localSub.Close()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)

	stale := turnCompleteSend()
	stale.Title = "Old completion"
	firedPush(t, app, stale)

	// OS goes idle BEFORE the poll tick fires, and a newer send with the same ID arrives.
	osActive.Store(false)
	newer := turnCompleteSend()
	newer.Title = "New failure"
	firedPush(t, app, newer)

	// When the poll tick runs later, the superseded stale entry must NOT flush.
	clock.Advance(localIdlePollInterval)
	app.push.queue.Wait()

	msgs := sender.messages()
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1 (stale held entry must not flush after newer send)", len(msgs))
	}
	env, err := push.DecryptEnvelope("grant-phone", testPushKeyBytes(1), msgs[0].Payload)
	if err != nil {
		t.Fatalf("DecryptEnvelope: %v", err)
	}
	if env.Title != "New failure" {
		t.Fatalf("delivered title = %q, want New failure", env.Title)
	}
}

func TestPushHoldShutdownDrainFlushesHeldAlerts(t *testing.T) {
	t.Parallel()
	app, sender, bus, _ := pushHoldTestApp(t)

	var osActive atomic.Bool
	osActive.Store(true)
	SetOSIdleProbe(app, osActive.Load)

	localSub := bus.Subscribe()
	defer localSub.Close()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)

	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages before drain = %d, want 0", got)
	}

	if err := app.drainPush(context.Background(), time.Second); err != nil {
		t.Fatalf("drainPush: %v", err)
	}
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages after shutdown drain = %d, want 1 flushed alert", got)
	}
}

func pairOwnDeviceOverTLS(t *testing.T, app *App, class, label string) string {
	t.Helper()
	invite, err := app.mintDevicePairingPurpose(class, "full", "", "own-device", false)
	if err != nil {
		t.Fatalf("mintDevicePairingPurpose(%s): %v", class, err)
	}
	payload, err := deviceclient.DecodeLink(invite.URL)
	if err != nil {
		t.Fatalf("DecodeLink: %v", err)
	}
	client, _, err := pairTestDevice(t, t.TempDir(), payload, label, "darwin")
	if err != nil {
		t.Fatalf("pairTestDevice(%s): %v", class, err)
	}
	t.Cleanup(client.Retire)
	if err := app.ConfirmDevicePairing(context.Background(), invite.LinkID); err != nil {
		t.Fatalf("ConfirmDevicePairing: %v", err)
	}
	if err := client.AwaitActivation(context.Background()); err != nil {
		t.Fatalf("AwaitActivation: %v", err)
	}
	return client.Session().SessionID
}

func TestPersonalDesktopAuthorityExcludesSharedBrowsersAndPhones(t *testing.T) {
	t.Parallel()
	if !buildvariant.RemoteAccess {
		t.Skip("own-device pairing requires remote access")
	}
	b := newPairedBackend(t)
	manager, err := newTestBackends(t, t.TempDir(), "Host", "test")
	if err != nil {
		t.Fatalf("newTestBackends: %v", err)
	}
	SetAttachedBackends(b.app, manager)
	if err := b.app.enableOwnDevices(); err != nil {
		t.Fatalf("enableOwnDevices: %v", err)
	}
	auth := SessionAuthority(b.app).(transport.PersonalDesktopAuthority)

	// A shared/invited browser minted under the owner user WITHOUT own_devices
	// membership must NOT qualify as PersonalDesktop.
	_, guestBrowserSess := pairDeviceOfClass(t, b.app, identity.DeviceBrowser, "Friend browser", "thumb-guest-browser")
	if auth.IsPersonalDesktop(guestBrowserSess.ID) {
		t.Fatal("shared browser without own-device membership qualified as PersonalDesktop")
	}

	// An own-device desktop DOES qualify.
	ownDeskSessID := pairOwnDeviceOverTLS(t, b.app, "desktop", "My MacBook")
	if !auth.IsPersonalDesktop(ownDeskSessID) {
		t.Fatal("own-device desktop did not qualify as PersonalDesktop")
	}

	// An own-device phone must NOT qualify (phones never hold phone pushes).
	ownPhoneSessID := pairOwnDeviceOverTLS(t, b.app, "phone", "My Phone")
	if auth.IsPersonalDesktop(ownPhoneSessID) {
		t.Fatal("own-device phone qualified as PersonalDesktop")
	}
}

func TestPushHoldSkipsWhenNoPhonePaired(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	bus := transport.NewEventBus(32)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	clock := newFakePushClock()
	app.push.mu.Lock()
	app.push.clock = clock
	app.push.mu.Unlock()

	desktopSub := bus.Subscribe()
	defer desktopSub.Close()
	desktopSub.SetPersonalDesktop(true)
	desktopSub.SetPresenceState(false, true, nil)

	firedPush(t, app, approvalSend())

	if got := len(app.push.held); got != 0 {
		t.Fatalf("held notifications with no paired phone = %d, want 0", got)
	}
	if app.push.idlePoll != nil {
		t.Fatal("idle poll timer started when no phone is paired")
	}
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages sent with no paired phone = %d, want 0", got)
	}
}

func TestNativeLoopbackPresenceOverridesStaleSPAActivity(t *testing.T) {
	t.Parallel()
	app, sender, bus, _ := pushHoldTestApp(t)

	// Simulate WSL: no in-process OS probe, WebView2 SPA reports active=true
	// over loopback, Windows launcher reports active=true with nativeActive=true.
	spaSub := bus.Subscribe()
	defer spaSub.Close()
	spaSub.SetOriginLoopback(true)
	spaSub.SetPersonalDesktop(true)
	spaSub.SetPresenceState(true, true, nil)

	launcherSub := bus.Subscribe()
	defer launcherSub.Close()
	launcherSub.SetOriginLoopback(true)
	launcherSub.SetPersonalDesktop(true)
	launcherSub.SetPresenceStateWithSource(false, true, true, nil)

	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages while Windows desktop active = %d, want 0", got)
	}

	// Windows screen locks: launcher sends active=false with nativeActive=true
	// while the suspended WebView2 SPA still has active=true. Holds must flush
	// immediately instead of waiting 2 minutes for SPA timeout.
	launcherSub.SetPresenceStateWithSource(false, false, true, nil)
	app.push.queue.Wait()
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages after Windows lock with stale SPA active = %d, want 1", got)
	}

	// Independent active remote personal browser still holds even when local
	// Windows launcher is locked.
	remoteBrowser := bus.Subscribe()
	defer remoteBrowser.Close()
	remoteBrowser.SetOriginLoopback(false)
	remoteBrowser.SetPersonalDesktop(true)
	remoteBrowser.SetPresenceState(true, true, nil)

	firedPush(t, app, notify.Send{
		ID:     "thread:t-remote-hold",
		Kind:   notify.KindTurnComplete,
		Title:  "Second thread",
		Body:   "Completed",
		Target: notify.Target{Kind: notify.TargetThread, ThreadID: "t-remote-hold"},
	})
	if got := len(sender.messages()); got != 1 {
		t.Fatalf("messages while remote personal browser active = %d, want 1", got)
	}
}

type gatedPushSender struct {
	fn func(ctx context.Context, msg push.Message) error
}

func (g *gatedPushSender) Send(ctx context.Context, msg push.Message) error {
	return g.fn(ctx, msg)
}

func TestFullShutdownFlushesHeldPushesAcrossLifeCtxCancel(t *testing.T) {
	t.Parallel()
	app, _, bus, _ := pushHoldTestApp(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var delivered atomic.Int32
	gatedSender := &gatedPushSender{fn: func(ctx context.Context, msg push.Message) error {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			delivered.Add(1)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	app.installPushSender(gatedSender, "relay.test")

	localSub := bus.Subscribe()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)
	localSub.SetPresenceState(true, true, nil)

	app.pushFanout(turnCompleteSend())
	app.push.queue.Wait()
	if delivered.Load() != 0 {
		t.Fatal("alert delivered before shutdown")
	}

	// Simulate real App.Shutdown order:
	// 1. Transport closes last subscriber -> queues checkHeldPushActivity flush.
	// 2. App cancels lifeCtx while the flush HTTP call is still in flight.
	// 3. drainPush runs and waits for the flush to finish cleanly.
	localSub.Close()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect flush did not start")
	}
	app.cancelLifeCtx()
	close(release)
	if err := app.drainPush(context.Background(), 2*time.Second); err != nil {
		t.Fatalf("drainPush: %v", err)
	}
	if got := delivered.Load(); got != 1 {
		t.Fatalf("delivered after shutdown across lifeCtx cancel = %d, want 1", got)
	}
}

func TestShutdownQueuedRetractionCancelsHeldPushAfterLifeCtxCancel(t *testing.T) {
	t.Parallel()
	app, sender, bus, _ := pushHoldTestApp(t)

	localSub := bus.Subscribe()
	defer localSub.Close()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)
	localSub.SetPresenceState(true, true, nil)

	// Hold an alert on the active desktop.
	firedPush(t, app, turnCompleteSend())
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("messages before retract = %d, want 0", got)
	}

	// Gate the push queue behind a blocker, enqueue a retraction, then cancel
	// lifeCtx (simulating Step 1b of App.Shutdown) BEFORE releasing the queue.
	gateStarted := make(chan struct{})
	releaseGate := make(chan struct{})
	app.push.queue.Go(func() {
		close(gateStarted)
		<-releaseGate
	})
	<-gateStarted

	app.pushFanout(notify.Send{
		ID:      turnCompleteSend().ID,
		Kind:    notify.KindTurnComplete,
		Retract: true,
	})
	app.cancelLifeCtx()
	close(releaseGate)

	if err := app.drainPush(context.Background(), 2*time.Second); err != nil {
		t.Fatalf("drainPush: %v", err)
	}
	// The queued retraction must have cancelled the held alert so drainPush
	// does NOT flush an obsolete alert to the phone.
	if got := len(sender.messages()); got != 0 {
		t.Fatalf("obsolete held alert flushed despite queued retraction before shutdown: got %d messages", got)
	}
}
