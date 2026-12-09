package app

import (
	"context"
	"errors"
	"runtime"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/terminal"
	"agent-overflow/internal/transport"
)

// withTerminals gives app a terminal manager, closed at cleanup.
func withTerminals(t *testing.T, app *App) {
	t.Helper()
	app.terminals = terminal.NewManager(app.terminalOutputCallback, app.terminalExitCallback)
	t.Cleanup(func() { _ = app.terminals.Shutdown() })
}

// openUpdateTestTerminal opens a shell on app's manager directly, for an
// App with no store for OpenTerminal's thread checks. The shell ignores
// SIGTERM, as an interactive one does, so its close takes the whole kill
// grace.
func openUpdateTestTerminal(t *testing.T, app *App) terminal.SessionSummary {
	t.Helper()
	summary, err := app.terminals.Open("draft:update-test", terminal.SessionOptions{
		Shell: "/bin/sh", Args: []string{"-c", "trap '' TERM; exec sleep 60"},
		Cwd: t.TempDir(), Reaper: procutiltest.Reaper(),
	})
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	return summary
}

func requireUpdateWait(t *testing.T, app *App, want updateWait) {
	t.Helper()
	got, err := app.quiesceForUpdate()
	if err != nil {
		t.Fatalf("quiesceForUpdate: %v", err)
	}
	if got != want {
		t.Fatalf("update wait = %+v, want %+v", got, want)
	}
}

func woken(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

var terminalsWait = updateWait{reason: "Close this computer’s terminals to finish the update.", kind: updateWaitTerminals}

// The terminals kind means closing terminals unblocks the update: any other
// running work names itself, without the kind, while terminals are open
// too, and so does work still being admitted.
func TestTheUpdateWaitsOnTerminalsOnlyWhenTheyAloneRemain(t *testing.T) {
	t.Parallel()
	app := &App{version: "1.0.0"}
	withTerminals(t, app)
	openUpdateTestTerminal(t, app)
	requireUpdateWait(t, app, terminalsWait)

	threadID := "thread-update-wait"
	startTestShellCommand(t, app, threadID, t.TempDir())
	requireUpdateWait(t, app, updateWait{reason: "Waiting for shell commands to finish…"})
	stopTestShellCommand(t, app, threadID)
	requireUpdateWait(t, app, terminalsWait)

	release, err := app.workAdmission.begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireUpdateWait(t, app, updateWait{reason: "Finishing current operations…"})
	release()

	if _, err := app.terminals.CloseMatching(func(terminal.SessionSummary) bool { return true }); err != nil {
		t.Fatal(err)
	}
	// Idle: the check closes admission.
	requireUpdateWait(t, app, updateWait{})
	app.workAdmission.reopen()
}

// A wake ends the wait's sleep at once, so the work that ended is seen
// without waiting for the next check.
func TestAWakeEndsTheUpdateWaitsSleep(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		app := &App{version: "1.0.0"}
		release, err := app.workAdmission.begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- app.waitForUpdateIdle(t.Context(), updateWait{}, func(updateWait) {}) }()
		synctest.Wait() // The first check found the lease and sleeps.
		release()
		start := time.Now()
		app.updateIdleWake.wake()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("waitForUpdateIdle: %v", err)
			}
		default:
			t.Fatal("the woken wait is still asleep")
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("the wait returned after %v, want at once", elapsed)
		}
		app.workAdmission.reopen()
	})
}

// No update waiting, or one waiting on other work beside the terminals:
// the call closes nothing.
func TestCloseTerminalsForUpdateRefusesWithoutATerminalWait(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	withTerminals(t, rig.app)
	open := openUpdateTestTerminal(t, rig.app)
	requireOpen := func() {
		t.Helper()
		if got := rig.app.terminals.Matching(func(s terminal.SessionSummary) bool { return s.TerminalID == open.TerminalID }); len(got) != 1 {
			t.Fatal("a refused call closed the terminal")
		}
	}

	if n, err := rig.app.CloseTerminalsForUpdate(context.Background()); !errors.Is(err, ErrNoTerminalWait) || n != 0 {
		t.Fatalf("with no update = %d, %v; want ErrNoTerminalWait", n, err)
	}
	requireOpen()

	threadID := "thread-update-refused"
	startTestShellCommand(t, rig.app, threadID, t.TempDir())
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	frames := rig.await(restartPhaseWaiting)
	if last := frames[len(frames)-1]; last.WaitingKind != "" {
		t.Fatalf("a wait on a shell command has kind %q", last.WaitingKind)
	}
	if n, err := rig.app.CloseTerminalsForUpdate(context.Background()); !errors.Is(err, ErrNoTerminalWait) || n != 0 {
		t.Fatalf("while a shell command runs = %d, %v; want ErrNoTerminalWait", n, err)
	}
	requireOpen()
	if rig.app.shellCommands.ActiveRunID(threadID) == "" {
		t.Fatal("the refused call stopped the shell command")
	}
	if err := rig.app.CancelRestartToUpdate(); err != nil {
		t.Fatal(err)
	}
	rig.await(restartPhaseCanceled)
	stopTestShellCommand(t, rig.app, threadID)
}

// Closing terminals is terminal:operate's, beside the update surface's
// access:admin: a session without it is refused and nothing closes.
func TestCloseTerminalsForUpdateNeedsTerminalOperate(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	if err := app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	withTerminals(t, app)
	openUpdateTestTerminal(t, app)
	adminOnly := pairSessionWithScopes(t, app, "thumb-update-admin", []identity.Scope{identity.ScopeAccessAdmin})
	both := pairSessionWithScopes(t, app, "thumb-update-both", []identity.Scope{
		identity.ScopeAccessAdmin, identity.ScopeTerminalOperate,
	})
	// Admitted past the scope check only if one waits.
	app.restartUpdate.mu.Lock()
	app.restartUpdate.cancel = func() {}
	app.restartUpdate.waiting = terminalsWait
	app.restartUpdate.mu.Unlock()

	_, err := app.CloseTerminalsForUpdate(callFrom(adminOnly.ID, false))
	wantScopeRefusal(t, err, transport.ScopeTerminalOperate)
	if got := app.terminals.Matching(func(terminal.SessionSummary) bool { return true }); len(got) != 1 {
		t.Fatalf("a refused session closed terminals: %d open", len(got))
	}
	if n, err := app.CloseTerminalsForUpdate(callFrom(both.ID, false)); err != nil || n != 1 {
		t.Fatalf("a session holding both = %d, %v; want 1 closed", n, err)
	}
}

// A restart waiting on terminals alone says so on updater:restart and to a
// reloaded page; closing them wakes the wait and the restart hands off.
func TestCloseTerminalsForUpdateLetsAWaitingRestartProceed(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	withTerminals(t, rig.app)
	openUpdateTestTerminal(t, rig.app)
	openUpdateTestTerminal(t, rig.app)

	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	frames := rig.await(restartPhaseWaiting)
	if last := frames[len(frames)-1]; last.WaitingKind != updateWaitTerminals || last.WaitingFor != terminalsWait.reason {
		t.Fatalf("waiting frame = %+v, want the terminals kind", last)
	}
	if status, _ := rig.app.GetUpdaterStatus(); status.WaitingKind != updateWaitTerminals {
		t.Fatalf("GetUpdaterStatus.WaitingKind = %q", status.WaitingKind)
	}
	if availability, err := rig.app.CheckForUpdate(); err != nil || availability.RestartWaitingKind != updateWaitTerminals {
		t.Fatalf("CheckForUpdate = %+v, %v; want RestartWaitingKind terminals", availability, err)
	}

	wake := rig.app.updateIdleWake.next()
	n, err := rig.app.CloseTerminalsForUpdate(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("CloseTerminalsForUpdate = %d, %v; want 2 closed", n, err)
	}
	if !woken(wake) {
		t.Fatal("closing the terminals did not wake the wait")
	}
	rig.await(restartPhaseRestarting)
	if handoffs := rig.handoff.restartCount(); handoffs != 1 {
		t.Fatalf("handoffs = %d, want 1", handoffs)
	}
	if n, err := rig.app.CloseTerminalsForUpdate(context.Background()); !errors.Is(err, ErrNoTerminalWait) || n != 0 {
		t.Fatalf("after the handoff = %d, %v; want ErrNoTerminalWait", n, err)
	}
}

// A desktop's remote card sees the kind on its status, and the call from
// that card lets the remote request restart.
func TestADesktopRemoteRequestWaitingOnTerminalsCanCloseThem(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	withTerminals(t, rig.app)
	openUpdateTestTerminal(t, rig.app)
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	status := rig.awaitPhase(serviceUpdatePhaseWaiting)
	if status.WaitingKind != updateWaitTerminals || status.WaitingFor != terminalsWait.reason {
		t.Fatalf("waiting status = %+v, want the terminals kind", status)
	}
	if n, err := rig.app.CloseTerminalsForUpdate(context.Background()); err != nil || n != 1 {
		t.Fatalf("CloseTerminalsForUpdate = %d, %v; want 1 closed", n, err)
	}
	if status := rig.awaitPhase(serviceUpdatePhaseRequested); status.WaitingKind != "" || status.WaitingFor != "" {
		t.Fatalf("requested status still waits: %+v", status)
	}
	waitForCondition(t, "the handoff", func() bool { return len(rig.trial.handedOff()) == 1 })
}

// A supervised host's wait carries the kind, and closing the terminals
// lets it ask its supervisor to restart.
func TestASupervisedUpdateWaitingOnTerminalsCanCloseThem(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{configure: true, supervised: true})
	withTerminals(t, rig.app)
	openUpdateTestTerminal(t, rig.app)
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	waitForCondition(t, "the terminals wait", func() bool {
		status, _ := rig.app.GetServiceUpdateStatus()
		return status.Phase == serviceUpdatePhaseWaiting && status.WaitingKind == updateWaitTerminals
	})
	if n, err := rig.app.CloseTerminalsForUpdate(context.Background()); err != nil || n != 1 {
		t.Fatalf("CloseTerminalsForUpdate = %d, %v; want 1 closed", n, err)
	}
	status := rig.settled()
	if status.Phase != serviceUpdatePhaseRequested || status.WaitingKind != "" || status.WaitingFor != "" {
		t.Fatalf("settled status = %+v, want requested with no wait", status)
	}
	if calls := rig.supervisorCalls(); len(calls) != 1 {
		t.Fatalf("supervisor calls = %v, want one", calls)
	}
}

// A canceled supervised wait no longer admits the call.
func TestCloseTerminalsForUpdateRefusesACanceledSupervisedWait(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{configure: true, supervised: true})
	withTerminals(t, rig.app)
	openUpdateTestTerminal(t, rig.app)
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	waitForCondition(t, "the terminals wait", func() bool {
		status, _ := rig.app.GetServiceUpdateStatus()
		return status.WaitingKind == updateWaitTerminals
	})
	if err := rig.app.CancelServiceUpdate(); err != nil {
		t.Fatal(err)
	}
	if n, err := rig.app.CloseTerminalsForUpdate(context.Background()); !errors.Is(err, ErrNoTerminalWait) || n != 0 {
		t.Fatalf("after cancel = %d, %v; want ErrNoTerminalWait", n, err)
	}
	if status := rig.settled(); status.Phase != serviceUpdatePhaseCanceled || status.WaitingKind != "" {
		t.Fatalf("settled status = %+v, want canceled with no kind", status)
	}
}

// A wait its person canceled, or one past its handoff, admits no close.
func TestACanceledTerminalsWaitAdmitsNoClose(t *testing.T) {
	t.Parallel()
	admits := func(app *App) bool {
		unlock, ok := app.lockTerminalsWait()
		if ok {
			unlock()
		}
		return ok
	}
	restart := &App{}
	restart.restartUpdate.cancel = func() {}
	restart.restartUpdate.waiting = terminalsWait
	if !admits(restart) {
		t.Fatal("a waiting restart is not admitted")
	}
	restart.restartUpdate.canceled = true
	if admits(restart) {
		t.Fatal("a canceled restart is admitted")
	}

	supervised := &App{}
	supervised.serviceUpdate.busy = true
	supervised.serviceUpdate.status = ServiceUpdateStatus{Phase: serviceUpdatePhaseWaiting, WaitingKind: updateWaitTerminals}
	if !admits(supervised) {
		t.Fatal("a waiting supervised update is not admitted")
	}
	supervised.serviceUpdate.cancelRequested = true
	if admits(supervised) {
		t.Fatal("a canceled supervised update is admitted")
	}
	supervised.serviceUpdate.cancelRequested = false
	supervised.serviceUpdate.committing = true
	if admits(supervised) {
		t.Fatal("a supervised update past its handoff is admitted")
	}
}

// staticTerminalsWait is an App whose restart waits for terminals with no
// wait loop to republish it, so the published kind stays "terminals"
// whatever starts later, as it does for up to a second between checks.
func staticTerminalsWait(t *testing.T) *App {
	t.Helper()
	app := &App{version: "1.0.0"}
	withTerminals(t, app)
	app.restartUpdate.cancel = func() {}
	app.restartUpdate.waiting = terminalsWait
	return app
}

func requireTerminalsOpen(t *testing.T, app *App, want int) {
	t.Helper()
	if got := app.terminals.Matching(func(terminal.SessionSummary) bool { return true }); len(got) != want {
		t.Fatalf("%d terminals open, want %d", len(got), want)
	}
}

// The published kind can be a second old: work that started since, or is
// being admitted, refuses the close, which asks again when it claims.
func TestCloseTerminalsForUpdateAsksAgainWhenItClaims(t *testing.T) {
	t.Parallel()
	app := staticTerminalsWait(t)
	openUpdateTestTerminal(t, app)

	threadID := "thread-started-later"
	startTestShellCommand(t, app, threadID, t.TempDir())
	if n, err := app.CloseTerminalsForUpdate(context.Background()); !errors.Is(err, ErrNoTerminalWait) || n != 0 {
		t.Fatalf("with a shell command started since = %d, %v; want ErrNoTerminalWait", n, err)
	}
	requireTerminalsOpen(t, app, 1)
	if app.shellCommands.ActiveRunID(threadID) == "" {
		t.Fatal("the refused close stopped the shell command")
	}
	stopTestShellCommand(t, app, threadID)

	release, err := app.workAdmission.begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := app.CloseTerminalsForUpdate(context.Background()); !errors.Is(err, ErrNoTerminalWait) || n != 0 {
		t.Fatalf("with work being admitted = %d, %v; want ErrNoTerminalWait", n, err)
	}
	requireTerminalsOpen(t, app, 1)
	release()

	if n, err := app.CloseTerminalsForUpdate(context.Background()); err != nil || n != 1 {
		t.Fatalf("once nothing else runs = %d, %v; want 1 closed", n, err)
	}
	requireTerminalsOpen(t, app, 0)
}

// A cancel that lands after the close has asked about running work, and
// before it claims the terminals, is seen by the claim.
func TestACancelJustBeforeTheClaimIsSeen(t *testing.T) {
	t.Parallel()
	app := staticTerminalsWait(t)
	openUpdateTestTerminal(t, app)

	app.restartUpdate.mu.Lock()
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := app.CloseTerminalsForUpdate(context.Background())
		done <- result{n, err}
	}()
	// The close holds the admission mutex from its check for running work
	// through its claim, and now waits for the flow's lock this test holds.
	deadline := time.Now().Add(10 * time.Second)
	for app.workAdmission.mu.TryLock() {
		app.workAdmission.mu.Unlock()
		if time.Now().After(deadline) {
			app.restartUpdate.mu.Unlock()
			t.Fatal("the close never reached its claim")
		}
		runtime.Gosched()
	}
	// CancelRestartToUpdate's effect, under the lock it takes.
	app.restartUpdate.canceled = true
	app.restartUpdate.mu.Unlock()

	got := <-done
	if !errors.Is(got.err, ErrNoTerminalWait) || got.n != 0 {
		t.Fatalf("close after the cancel = %d, %v; want ErrNoTerminalWait", got.n, got.err)
	}
	requireTerminalsOpen(t, app, 1)
}

// The restart does not hand off while the claimed shells are still
// closing, however often its wait is woken (its own poll, or a second
// close), and hands off once they have.
func TestTheRestartWaitsForTheTerminalsToFinishClosing(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	withTerminals(t, rig.app)
	shells := []terminal.SessionSummary{openUpdateTestTerminal(t, rig.app), openUpdateTestTerminal(t, rig.app)}
	var alive []int
	rig.handoff.onRestart = func() {
		for _, shell := range shells {
			if syscall.Kill(shell.PID, 0) == nil {
				alive = append(alive, shell.PID)
			}
		}
	}
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	if frames := rig.await(restartPhaseWaiting); frames[len(frames)-1].WaitingKind != updateWaitTerminals {
		t.Fatalf("waiting frame = %+v, want the terminals kind", frames[len(frames)-1])
	}

	done := make(chan error, 1)
	go func() {
		_, err := rig.app.CloseTerminalsForUpdate(context.Background())
		done <- err
	}()
	woken := 0
	for closing := true; closing; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("CloseTerminalsForUpdate: %v", err)
			}
			closing = false
		case <-time.After(time.Millisecond):
			rig.app.updateIdleWake.wake()
			woken++
		}
	}
	rig.await(restartPhaseRestarting)
	rig.handoff.mu.Lock()
	defer rig.handoff.mu.Unlock()
	if len(alive) != 0 {
		t.Fatalf("the restart handed off while shells %v were still closing (woken %d times)", alive, woken)
	}
	if rig.handoff.restarts != 1 {
		t.Fatalf("handoffs = %d, want 1", rig.handoff.restarts)
	}
}
