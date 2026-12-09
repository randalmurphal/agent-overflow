package app

import (
	"context"
	"errors"
	"log"
	"sync"
)

// A restart to update does not stop running work (docs/specs/app-update.md,
// Interlocks). RestartToUpdate uses serve's quiescence: it waits until
// nothing runs, closes work admission, and hands off to the updater with
// admission closed. The wait is cancelable until the handoff begins. A
// handoff that fails, or that the WSL launcher later abandons, reopens
// admission.
//
// The restart claim (restartUpdateState.active) is this host's one update
// flow. A remote RequestServiceUpdate on a desktop takes it before its
// download (desktopServiceUpdates.request), and RestartToUpdate takes it
// before it asks whether a download is ready, so a local restart or
// download and a remote request each refuse while another holds it, and no
// download replaces the release a claimed flow restarts into.

// ErrRestartUnderway refuses CancelRestartToUpdate once the handoff began.
var ErrRestartUnderway = errors.New("the update is already restarting")

// The phases of updater:restart.
const (
	// restartPhaseWaiting names the running work the restart waits for.
	restartPhaseWaiting = "waiting"
	// restartPhaseRestarting is the handoff: the updater owns the restart.
	restartPhaseRestarting = "restarting"
	// restartPhaseCanceled ends a wait the user canceled. The update stays
	// ready.
	restartPhaseCanceled = "canceled"
	// restartPhaseFailed ends a restart whose handoff failed, with Error.
	restartPhaseFailed = "failed"
	// restartPhaseIdle ends a restart the WSL launcher abandoned after the
	// handoff. updater:error carries why.
	restartPhaseIdle = "idle"
)

// RestartUpdateStatus is the payload of updater:restart.
type RestartUpdateStatus struct {
	Phase      string `json:"phase"`
	WaitingFor string `json:"waitingFor,omitempty"`
	// WaitingKind is "terminals" when open terminals are all the restart
	// waits for, "" otherwise (updateWaitTerminals).
	WaitingKind string `json:"waitingKind,omitempty"`
	Error       string `json:"error,omitempty"`
}

// restartHandoff is the updater's half of a restart: *appupdate.Service.
type restartHandoff interface {
	RestartReady() error
	RestartToUpdate(onAbandoned func()) error
}

type restartUpdateState struct {
	mu sync.Mutex
	// active runs from RestartToUpdate's or desktopServiceUpdates.request's
	// claim until the flow is canceled, fails or is abandoned. A successful
	// handoff keeps it: the process is quitting, or the launcher is about
	// to stop it.
	active bool
	// downloadsStarting counts DownloadUpdate calls between their check of
	// the claim and the updater taking its own download fence. A claim
	// waits for none: it refuses while one starts, and the download refuses
	// once a claim is held.
	downloadsStarting int
	// downloading is set while a claimed flow downloads its release, before
	// it waits for running work.
	downloading bool
	// target is the tag a remote request asked for, kept after the flow
	// ends so its status names it. Cleared by the next flow.
	target string
	// cancel ends the wait. nil once the handoff has begun.
	cancel context.CancelFunc
	// canceled is set by CancelRestartToUpdate.
	canceled bool
	// waiting is what the restart waits for, zero when it does not.
	waiting updateWait
	// waitDone closes when the waiting goroutine stops waiting.
	waitDone chan struct{}
	// handoff overrides a.updater in tests.
	handoff restartHandoff
	// lastStatus mirrors the most recent updater:restart event for gap recovery.
	lastStatus RestartUpdateStatus
}

func (a *App) emitRestartStatus(status RestartUpdateStatus) {
	a.restartUpdate.mu.Lock()
	a.restartUpdate.lastStatus = status
	a.restartUpdate.mu.Unlock()
	a.emit(updaterRestartChannel.With(status))
	a.publishDesktopServiceUpdate()
}

func (a *App) clearRestartStatus() {
	a.restartUpdate.mu.Lock()
	a.restartUpdate.lastStatus = RestartUpdateStatus{}
	a.restartUpdate.target = ""
	a.restartUpdate.mu.Unlock()
}

// updateClaim is a flow's hold on the restart claim. done closes when the
// flow stops waiting (stopRestartUpdate joins it). previous is what the
// claim replaced, which a refused flow puts back.
type updateClaim struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	previous struct {
		target string
		last   RestartUpdateStatus
	}
}

// claimUpdateFlow takes the restart claim for a new flow, or refuses with
// ErrUpdateBusy while another holds it or a download is starting. target is
// a remote request's tag, "" for a local restart; downloading says the flow
// downloads first.
func (a *App) claimUpdateFlow(target string, downloading bool) (updateClaim, error) {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	if a.restartUpdate.active || a.restartUpdate.downloadsStarting > 0 {
		return updateClaim{}, ErrUpdateBusy
	}
	claim := updateClaim{done: make(chan struct{})}
	claim.ctx, claim.cancel = context.WithCancel(a.lifeCtx())
	claim.previous.target, claim.previous.last = a.restartUpdate.target, a.restartUpdate.lastStatus
	a.restartUpdate.active = true
	a.restartUpdate.cancel = claim.cancel
	a.restartUpdate.canceled = false
	a.restartUpdate.waiting = updateWait{}
	a.restartUpdate.waitDone = claim.done
	a.restartUpdate.downloading = downloading
	a.restartUpdate.target = target
	a.restartUpdate.lastStatus = RestartUpdateStatus{}
	return claim, nil
}

// abandonUpdateClaim releases a claim whose flow was refused before it
// began, and puts back what the claim replaced, so the refusal leaves the
// status as it found it.
func (a *App) abandonUpdateClaim(claim updateClaim) {
	claim.cancel()
	close(claim.done)
	a.restartUpdate.mu.Lock()
	a.endRestartUpdateLocked()
	a.restartUpdate.target, a.restartUpdate.lastStatus = claim.previous.target, claim.previous.last
	a.restartUpdate.mu.Unlock()
	a.publishDesktopServiceUpdate()
}

// beginDownloadStart admits a DownloadUpdate while no flow holds the
// restart claim, or refuses with ErrUpdateBusy. The caller ends it with
// endDownloadStart once the updater has taken or refused the download.
func (a *App) beginDownloadStart() error {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	if a.restartUpdate.active {
		return ErrUpdateBusy
	}
	a.restartUpdate.downloadsStarting++
	return nil
}

func (a *App) endDownloadStart() {
	a.restartUpdate.mu.Lock()
	a.restartUpdate.downloadsStarting--
	a.restartUpdate.mu.Unlock()
}

// updateFlowActive reports whether a flow holds the restart claim.
func (a *App) updateFlowActive() bool {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	return a.restartUpdate.active
}

func (a *App) lastRestartStatus() RestartUpdateStatus {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	return a.restartUpdate.lastStatus
}

func (a *App) restartHandoff() restartHandoff {
	if a.restartUpdate.handoff != nil {
		return a.restartUpdate.handoff
	}
	return a.updater
}

// RestartToUpdate swaps in the staged update and relaunches. It spawns the
// detached swap helper and asks Wails to begin its normal shutdown, so the
// transport drains and stores flush before the process exits; the helper then
// replaces the binary (or .app bundle) and starts the new version. This quits
// the running app, so it is only ever wired to an explicit button.
//
// The WSL backend cannot do any of that: the executable being replaced is the
// Windows launcher's, on a filesystem this process only sees through /mnt/c.
// It hands the staged artifact to the launcher instead and lets the launcher
// kill it. See restartToUpdateWSL.
//
// Running work is never stopped for the restart. When the host is busy the
// call returns at once and the restart waits, publishing what it waits for
// on updater:restart; CancelRestartToUpdate ends the wait. When the host is
// idle the handoff runs in this call and its error is the call's.
//
//ao:scope host
//ao:route home
func (a *App) RestartToUpdate() error {
	if a.updater == nil {
		return ErrUpdatesUnsupported
	}
	if a.shuttingDown.Load() {
		return ErrShuttingDown
	}
	handoff := a.restartHandoff()
	claim, err := a.claimUpdateFlow("", false)
	if err != nil {
		return err
	}
	// Refuse before waiting: a restart with nothing to install, or one the
	// updater is busy with, must not hold admission or show a wait. Asked
	// under the claim, so no download replaces the release it answers for.
	if err := handoff.RestartReady(); err != nil {
		a.abandonUpdateClaim(claim)
		return err
	}
	return a.restartWhenIdle(claim.ctx, claim.cancel, handoff, claim.done)
}

// restartWhenIdle runs a claimed flow's restart: the handoff in this call
// when nothing runs, otherwise a wait on its own goroutine. Its error is a
// handoff or quiescence failure in this call.
func (a *App) restartWhenIdle(ctx context.Context, cancel context.CancelFunc, handoff restartHandoff, done chan struct{}) error {
	wait, err := a.quiesceForUpdate()
	if err != nil {
		close(done)
		cancel()
		a.endRestartUpdate()
		return err
	}
	if wait.reason == "" {
		close(done)
		return a.handOffRestartToUpdate(ctx, cancel, handoff)
	}
	a.publishRestartWaiting(wait)
	// A root: stopRestartUpdate joins its wait through done, and the
	// handoff after it quits this process, so nothing joins the rest.
	go a.waitThenRestartToUpdate(ctx, cancel, handoff, wait, done)
	return nil
}

// waitThenRestartToUpdate owns a restart that waits for running work.
func (a *App) waitThenRestartToUpdate(ctx context.Context, cancel context.CancelFunc, handoff restartHandoff, published updateWait, done chan struct{}) {
	err := a.waitForUpdateIdle(ctx, published, a.publishRestartWaiting)
	close(done)
	if err == nil {
		// The error already reached updater:restart; this call has no
		// caller to return it to.
		_ = a.handOffRestartToUpdate(ctx, cancel, handoff)
		return
	}
	cancel()
	a.restartUpdate.mu.Lock()
	canceled := a.restartUpdate.canceled
	a.restartUpdate.mu.Unlock()
	a.endRestartUpdate()
	switch {
	case canceled:
		a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseCanceled})
	case errors.Is(err, context.Canceled):
		// Shutdown ended the wait; nothing is left to tell.
	default:
		log.Printf("updater: waiting to restart: %v", err)
		a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseFailed, Error: err.Error()})
	}
}

// handOffRestartToUpdate runs with work admission closed. It claims the
// handoff under the same lock cancellation takes, so a canceled wait never
// restarts, then hands off.
func (a *App) handOffRestartToUpdate(ctx context.Context, cancel context.CancelFunc, handoff restartHandoff) error {
	defer cancel()
	a.restartUpdate.mu.Lock()
	if err := ctx.Err(); err != nil {
		canceled := a.restartUpdate.canceled
		a.restartUpdate.mu.Unlock()
		a.workAdmission.reopen()
		a.endRestartUpdate()
		if canceled {
			a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseCanceled})
			return nil
		}
		return err
	}
	a.restartUpdate.cancel = nil
	a.restartUpdate.waiting = updateWait{}
	a.restartUpdate.mu.Unlock()

	a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseRestarting})
	if err := handoff.RestartToUpdate(a.restartToUpdateAbandoned); err != nil {
		log.Printf("updater: restart to update: %v", err)
		a.workAdmission.reopen()
		a.endRestartUpdate()
		a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseFailed, Error: err.Error()})
		return err
	}
	return nil
}

// restartToUpdateAbandoned is the updater's callback for a WSL handoff the
// launcher failed, refused or went silent on.
func (a *App) restartToUpdateAbandoned() {
	a.restartUpdate.mu.Lock()
	active := a.restartUpdate.active
	a.restartUpdate.mu.Unlock()
	if !active {
		return
	}
	a.workAdmission.reopen()
	a.endRestartUpdate()
	a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseIdle})
}

// endRestartUpdate releases the restart claim.
func (a *App) endRestartUpdate() {
	a.restartUpdate.mu.Lock()
	a.endRestartUpdateLocked()
	a.restartUpdate.mu.Unlock()
}

// endRestartUpdateLocked is endRestartUpdate. Caller holds
// a.restartUpdate.mu.
func (a *App) endRestartUpdateLocked() {
	a.restartUpdate.active = false
	a.restartUpdate.downloading = false
	a.restartUpdate.cancel = nil
	a.restartUpdate.waiting = updateWait{}
	a.restartUpdate.waitDone = nil
}

func (a *App) publishRestartWaiting(wait updateWait) {
	status := RestartUpdateStatus{Phase: restartPhaseWaiting, WaitingFor: wait.reason, WaitingKind: wait.kind}
	a.restartUpdate.mu.Lock()
	a.restartUpdate.waiting = wait
	a.restartUpdate.lastStatus = status
	a.restartUpdate.mu.Unlock()
	a.emit(updaterRestartChannel.With(status))
	a.publishDesktopServiceUpdate()
}

// restartWaiting is what a waiting restart waits for, zero when none waits.
func (a *App) restartWaiting() updateWait {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	if a.restartUpdate.cancel == nil {
		return updateWait{}
	}
	return a.restartUpdate.waiting
}

// CancelRestartToUpdate ends a restart that is waiting for running work,
// or a remote request's download before it. A restart's update stays
// ready. It is a no-op when no restart waits, and refused once the handoff
// began.
//
//ao:scope host
//ao:route home
func (a *App) CancelRestartToUpdate() error {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	if !a.restartUpdate.active {
		return nil
	}
	if a.restartUpdate.cancel == nil {
		return ErrRestartUnderway
	}
	a.restartUpdate.canceled = true
	a.restartUpdate.cancel()
	return nil
}

// stopRestartUpdate ends a waiting restart and joins its goroutine, which
// reads the stores, before shutdown closes them. A restart past its wait
// has handed off and is not joined: the handoff may be what is shutting
// the process down.
func (a *App) stopRestartUpdate() {
	a.restartUpdate.mu.Lock()
	cancel, done := a.restartUpdate.cancel, a.restartUpdate.waitDone
	a.restartUpdate.mu.Unlock()
	if cancel == nil || done == nil {
		return
	}
	cancel()
	<-done
}
