package uiwindow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type fakeTrimActions struct {
	mu             sync.Mutex
	calls          []string
	setErrQueue    []error
	focused        bool
	minimised      bool
	declineSuspend bool
	// Native WebView2 state model: a successful Resume resets memory target to
	// NORMAL per WebView2 IDL, whereas a declined TrySuspend leaves the
	// webview unsuspended at its previous memory target level.
	nativeSuspended bool
	nativeLow       bool
	notifyC         chan string
	onLowEnter      chan struct{}
	lowReleaseC     chan struct{}
}

func (f *fakeTrimActions) setFocused(v bool) {
	f.mu.Lock()
	f.focused = v
	f.mu.Unlock()
}

func (f *fakeTrimActions) setMinimised(v bool) {
	f.mu.Lock()
	f.minimised = v
	f.mu.Unlock()
}

func (f *fakeTrimActions) IsFocused() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.focused
}

func (f *fakeTrimActions) IsMinimised() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.minimised
}

func (f *fakeTrimActions) record(op string) {
	f.mu.Lock()
	f.calls = append(f.calls, op)
	f.mu.Unlock()
	if f.notifyC != nil {
		f.notifyC <- op
	}
}

func (f *fakeTrimActions) SuspendWebview() {
	f.mu.Lock()
	if !f.declineSuspend {
		f.nativeSuspended = true
	}
	f.mu.Unlock()
	f.record("suspend")
}

func (f *fakeTrimActions) ResumeWebview() {
	f.mu.Lock()
	if f.nativeSuspended {
		f.nativeSuspended = false
		// Per WebView2 IDL, Resume resets MemoryUsageTargetLevel to NORMAL.
		f.nativeLow = false
	}
	f.mu.Unlock()
	f.record("resume")
}

func (f *fakeTrimActions) SetMemoryUsageTargetLevel(low bool) error {
	if low && f.onLowEnter != nil {
		f.onLowEnter <- struct{}{}
		<-f.lowReleaseC
	}
	f.mu.Lock()
	var err error
	if len(f.setErrQueue) > 0 {
		err = f.setErrQueue[0]
		f.setErrQueue = f.setErrQueue[1:]
	}
	if err == nil {
		f.nativeLow = low
	}
	f.mu.Unlock()
	if low {
		f.record("low")
	} else {
		f.record("normal")
	}
	return err
}

func (f *fakeTrimActions) isNativeLow() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nativeLow
}

func (f *fakeTrimActions) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

// trimLog records every line the controller logs. The controller writes lines
// after it releases applyMu, so readers first wait for every goroutine in the
// bubble to block or exit.
type trimLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *trimLog) logf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func assertTrimLog(t *testing.T, l *trimLog, want ...string) {
	t.Helper()
	synctest.Wait()
	l.mu.Lock()
	got := slices.Clone(l.lines)
	l.mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("log lines = %q, want %q", got, want)
	}
}

func waitForTrimCall(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got action %q, want %q", got, want)
		}
		// Let the controller step that made the call finish, its log lines
		// included, before the test drives the next step.
		synctest.Wait()
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for action %q", want)
	}
}

func assertTimers(t *testing.T, c *TrimController, wantSuspend, wantLow bool) {
	t.Helper()
	c.mu.Lock()
	gotSuspend := c.suspendTimer != nil
	gotLow := c.lowMemTimer != nil
	c.mu.Unlock()
	if gotSuspend != wantSuspend || gotLow != wantLow {
		t.Fatalf("timers (suspend=%v, low=%v), want (suspend=%v, low=%v)", gotSuspend, gotLow, wantSuspend, wantLow)
	}
}

func TestTrimControllerUnfocusedLowAndRestoreNormal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8)}
		log := &trimLog{}
		c := NewTrimController(actions, 50*time.Millisecond, 15*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		// Repeated Reconcile calls while unfocused keep the single LOW timer armed.
		c.Reconcile()
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")

		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "normal")

		// Second activation when already NORMAL must not issue a redundant COM call.
		c.Reconcile()
		assertTimers(t, c, false, false)
		if got := actions.snapshot(); len(got) != 2 {
			t.Fatalf("actions = %v, want [low normal]", got)
		}
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.015Z",
			"webview trim: #2 asked for NORMAL memory target at 2000-01-01T00:00:00.015Z",
		)
	})
}

func TestTrimControllerLogsOneLinePerRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8)}
		log := &trimLog{}
		var c *TrimController
		c = NewTrimController(actions, 30*time.Millisecond, 15*time.Millisecond, func(format string, args ...any) {
			if !c.applyMu.TryLock() {
				t.Errorf("logged while applyMu is held: %s", fmt.Sprintf(format, args...))
			} else {
				c.applyMu.Unlock()
			}
			log.logf(format, args...)
		})
		t.Cleanup(c.Stop)

		// LOW at 15 ms; minimising then arms the 30 ms suspend timer.
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")
		actions.setMinimised(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "suspend")
		// Further minimised notifications while suspended change nothing.
		c.Reconcile()
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.015Z",
			"webview trim: #2 asked to suspend at 2000-01-01T00:00:00.045Z",
		)

		// Suspending from LOW leaves the native target unknown, so a focused
		// restore asks to resume and then for NORMAL.
		actions.setMinimised(false)
		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "resume")
		waitForTrimCall(t, actions.notifyC, "normal")
		// A repeated activation that is already NORMAL logs nothing.
		c.Reconcile()
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.015Z",
			"webview trim: #2 asked to suspend at 2000-01-01T00:00:00.045Z",
			"webview trim: #3 asked to resume at 2000-01-01T00:00:00.045Z",
			"webview trim: #4 asked for NORMAL memory target at 2000-01-01T00:00:00.045Z",
		)
		if got := actions.snapshot(); !slices.Equal(got, []string{"low", "suspend", "resume", "normal"}) {
			t.Fatalf("actions = %v, want [low suspend resume normal]", got)
		}
	})
}

func TestTrimControllerSequenceNumbersOrderInterleavedLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8)}
		log := &trimLog{}
		entered := make(chan struct{})
		release := make(chan struct{})
		var heldMu sync.Mutex
		held := false
		c := NewTrimController(actions, 30*time.Millisecond, 15*time.Millisecond, func(format string, args ...any) {
			line := fmt.Sprintf(format, args...)
			heldMu.Lock()
			hold := !held && strings.Contains(line, "asked to resume")
			held = held || hold
			heldMu.Unlock()
			if hold {
				close(entered)
				<-release
			}
			log.logf("%s", line)
		})
		t.Cleanup(c.Stop)

		// LOW at 15 ms, then suspend at 45 ms.
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")
		actions.setMinimised(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "suspend")

		// A focused restore asks to resume and then for NORMAL, and blocks in
		// the sink writing its first line after releasing applyMu.
		actions.setMinimised(false)
		actions.setFocused(true)
		restored := make(chan struct{})
		go func() {
			c.Reconcile()
			close(restored)
		}()
		<-entered
		waitForTrimCall(t, actions.notifyC, "resume")
		waitForTrimCall(t, actions.notifyC, "normal")

		// While it is held, the window loses focus and a later LOW request is
		// made and written.
		actions.setFocused(false)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")
		close(release)
		<-restored

		// The later LOW reaches the log first; the numbers keep the request
		// order, so NORMAL (#4) precedes LOW (#5).
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.015Z",
			"webview trim: #2 asked to suspend at 2000-01-01T00:00:00.045Z",
			"webview trim: #5 asked for LOW memory target at 2000-01-01T00:00:00.060Z",
			"webview trim: #3 asked to resume at 2000-01-01T00:00:00.045Z",
			"webview trim: #4 asked for NORMAL memory target at 2000-01-01T00:00:00.045Z",
		)
	})
}

func TestTrimControllerNilLoggerDiscardsLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8)}
		c := NewTrimController(actions, 80*time.Millisecond, 10*time.Millisecond, nil)
		t.Cleanup(c.Stop)

		// LOW logs from the timer callback, NORMAL from Reconcile.
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")
		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "normal")
	})
}

func TestTrimControllerBriefAltTabCancelsLowMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8)}
		log := &trimLog{}
		c := NewTrimController(actions, 50*time.Millisecond, 40*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		assertTimers(t, c, false, true)
		actions.setFocused(true)
		c.Reconcile()
		assertTimers(t, c, false, false)

		if got := actions.snapshot(); len(got) != 0 {
			t.Fatalf("brief inactive/active produced actions %v, want none", got)
		}
		assertTrimLog(t, log)
	})
}

func TestTrimControllerMinimiseSupersedesLowMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8), minimised: true}
		log := &trimLog{}
		c := NewTrimController(actions, 25*time.Millisecond, 10*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		// Windows sends WM_ACTIVATE(WA_INACTIVE) and WM_SIZE(SIZE_MINIMIZED) together;
		// only the suspend timer may be armed while minimised (never LOW).
		c.Reconcile()
		c.Reconcile()
		assertTimers(t, c, true, false)
		waitForTrimCall(t, actions.notifyC, "suspend")

		if got := actions.snapshot(); len(got) != 1 || got[0] != "suspend" {
			t.Fatalf("actions = %v, want [suspend]", got)
		}

		actions.setMinimised(false)
		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "resume")
		assertTimers(t, c, false, false)
		assertTrimLog(t, log,
			"webview trim: #1 asked to suspend at 2000-01-01T00:00:00.025Z",
			"webview trim: #2 asked to resume at 2000-01-01T00:00:00.025Z",
		)
	})
}

func TestTrimControllerUnminimiseBeforeSuspendRestoresNormalWithoutSpuriousResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8)}
		log := &trimLog{}
		c := NewTrimController(actions, 80*time.Millisecond, 10*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")

		actions.setMinimised(true)
		c.Reconcile()
		actions.setMinimised(false)
		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "normal")

		if got := actions.snapshot(); len(got) != 2 || got[0] != "low" || got[1] != "normal" {
			t.Fatalf("actions = %v, want [low normal]", got)
		}
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.010Z",
			"webview trim: #2 asked for NORMAL memory target at 2000-01-01T00:00:00.010Z",
		)
	})
}

func TestTrimControllerLowMemoryErrorClearsActiveFlag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{
			notifyC:     make(chan string, 8),
			setErrQueue: []error{errors.New("too old")},
		}
		log := &trimLog{}
		c := NewTrimController(actions, 80*time.Millisecond, 10*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")

		actions.setFocused(true)
		c.Reconcile()
		if got := actions.snapshot(); len(got) != 1 || got[0] != "low" {
			t.Fatalf("actions = %v, want only failed [low] without redundant normal", got)
		}
		// The failed LOW is logged once, as failed.
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.010Z, failed: too old",
		)
	})
}

func TestTrimControllerDeclinedSuspendStillRestoresNormalOnUnminimise(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8), declineSuspend: true}
		log := &trimLog{}
		c := NewTrimController(actions, 15*time.Millisecond, 10*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")

		// Even after SuspendWebview fires (declined by WebView2 with S_OK),
		// restoring the window to foreground must explicitly reconcile NORMAL.
		actions.setMinimised(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "suspend")

		actions.setMinimised(false)
		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "resume")
		waitForTrimCall(t, actions.notifyC, "normal")
		if actions.isNativeLow() {
			t.Fatal("native target remained LOW after foreground restore following declined suspend")
		}
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.010Z",
			"webview trim: #2 asked to suspend at 2000-01-01T00:00:00.025Z",
			"webview trim: #3 asked to resume at 2000-01-01T00:00:00.025Z",
			"webview trim: #4 asked for NORMAL memory target at 2000-01-01T00:00:00.025Z",
		)
	})
}

func TestTrimControllerBackgroundRestoreAfterSuspendReconcilesBothSuccessfulAndDeclined(t *testing.T) {
	t.Run("successful suspend resets native target on Resume and controller rearms LOW", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			actions := &fakeTrimActions{notifyC: make(chan string, 8)}
			log := &trimLog{}
			c := NewTrimController(actions, 15*time.Millisecond, 15*time.Millisecond, log.logf)
			t.Cleanup(c.Stop)

			// Unfocused -> LOW -> minimise -> suspend.
			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "low")

			actions.setMinimised(true)
			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "suspend")

			// Restore in the background (unfocused): ResumeWebview resets native
			// target to NORMAL, so controller must rearm and re-apply LOW.
			actions.setMinimised(false)
			actions.setFocused(false)
			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "resume")
			waitForTrimCall(t, actions.notifyC, "low")
			if !actions.isNativeLow() {
				t.Fatal("native target remained NORMAL after background restore from suspend")
			}
		})
	})

	t.Run("declined suspend followed by background restore then focus restores NORMAL", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			actions := &fakeTrimActions{notifyC: make(chan string, 8), declineSuspend: true}
			log := &trimLog{}
			c := NewTrimController(actions, 15*time.Millisecond, 200*time.Millisecond, log.logf)
			t.Cleanup(c.Stop)

			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "low")

			actions.setMinimised(true)
			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "suspend")

			// Background restore where TrySuspend had been declined leaves native at LOW.
			actions.setMinimised(false)
			actions.setFocused(false)
			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "resume")
			if !actions.isNativeLow() {
				t.Fatal("precondition failed: declined suspend should leave native target at LOW")
			}

			// User activates the window before the LOW timer fires: must restore NORMAL.
			actions.setFocused(true)
			c.Reconcile()
			waitForTrimCall(t, actions.notifyC, "normal")
			if actions.isNativeLow() {
				t.Fatal("native target remained LOW after focusing background-restored window")
			}
		})
	})
}

func TestTrimControllerActivationRacingLowTimerNeverEndsAtLow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{
			notifyC:     make(chan string, 8),
			onLowEnter:  make(chan struct{}, 1),
			lowReleaseC: make(chan struct{}),
		}
		log := &trimLog{}
		c := NewTrimController(actions, 100*time.Millisecond, 5*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		select {
		case <-actions.onLowEnter:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for LOW dispatch to begin")
		}

		// Activate while the LOW timer is mid-dispatch; concurrent Reconcile calls
		// must read live focused=true and restore NORMAL.
		actions.setFocused(true)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.Reconcile()
		}()
		go func() {
			defer wg.Done()
			c.Reconcile()
		}()
		close(actions.lowReleaseC)

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("concurrent activation callbacks did not complete")
		}

		got := actions.snapshot()
		if len(got) != 2 || got[0] != "low" || got[1] != "normal" {
			t.Fatalf("actions = %v, want [low normal]", got)
		}
		// Two concurrent activations ask for NORMAL once. The timer goroutine
		// and the activation each log after releasing applyMu, so their lines
		// can land in either order; the numbers keep the request order.
		synctest.Wait()
		log.mu.Lock()
		lines := slices.Sorted(slices.Values(log.lines))
		log.mu.Unlock()
		want := []string{
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.005Z",
			"webview trim: #2 asked for NORMAL memory target at 2000-01-01T00:00:00.005Z",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("log lines = %q, want %q in any order", lines, want)
		}
	})
}

func TestTrimControllerFocusedVisibleWindowArmsNoTimers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8), focused: true, minimised: false}
		log := &trimLog{}
		c := NewTrimController(actions, 15*time.Millisecond, 15*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		c.Reconcile()
		assertTimers(t, c, false, false)
		if got := actions.snapshot(); len(got) != 0 {
			t.Fatalf("focused visible window produced %v, want none", got)
		}
		assertTrimLog(t, log)
	})
}

func TestTrimControllerFailedNormalRestoreRetriesOnNextActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Script per-call results up front so call 1 (LOW) succeeds, call 2 (first
		// NORMAL) fails transiently, and call 3 (retry NORMAL) succeeds without any
		// shared mutable error race.
		actions := &fakeTrimActions{
			notifyC:     make(chan string, 8),
			setErrQueue: []error{nil, errors.New("transient COM failure"), nil},
		}
		log := &trimLog{}
		c := NewTrimController(actions, 80*time.Millisecond, 10*time.Millisecond, log.logf)
		t.Cleanup(c.Stop)

		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "low")

		actions.setFocused(true)
		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "normal")

		c.Reconcile()
		waitForTrimCall(t, actions.notifyC, "normal")

		// Once NORMAL succeeded, another activation is a no-op.
		c.Reconcile()
		if got := actions.snapshot(); len(got) != 3 {
			t.Fatalf("actions = %v, want [low normal normal]", got)
		}
		assertTrimLog(t, log,
			"webview trim: #1 asked for LOW memory target at 2000-01-01T00:00:00.010Z",
			"webview trim: #2 asked for NORMAL memory target at 2000-01-01T00:00:00.010Z, failed: transient COM failure",
			"webview trim: #3 asked for NORMAL memory target at 2000-01-01T00:00:00.010Z",
		)
	})
}

func TestTrimControllerStopIsTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions := &fakeTrimActions{notifyC: make(chan string, 8), minimised: true}
		log := &trimLog{}
		c := NewTrimController(actions, 10*time.Millisecond, 10*time.Millisecond, log.logf)

		c.Stop()
		// Late Wails listener goroutines after Stop must not rearm timers or call actions.
		c.Reconcile()
		c.Reconcile()
		assertTimers(t, c, false, false)

		if got := actions.snapshot(); len(got) != 0 {
			t.Fatalf("events after Stop produced actions %v, want none", got)
		}
		assertTrimLog(t, log)
	})
}
