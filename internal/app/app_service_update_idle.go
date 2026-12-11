package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"agent-overflow/internal/terminal"
	"agent-overflow/internal/transport"
)

// updateWaitTerminals is the kind of a restart to update that waits for
// open terminals and nothing else, so closing them lets it proceed
// (CloseTerminalsForUpdate). Carried as WaitingKind beside the WaitingFor
// sentence, on updater:restart and service:update-status.
const updateWaitTerminals = "terminals"

// updateWait is what a restart to update waits for: reason in words, ""
// when nothing runs, and kind when the person can end the wait from the
// update surface.
type updateWait struct {
	reason string
	kind   string
}

// updateWork says what running work the restart to update waits for. It
// runs under workAdmission.mu, so it must never acquire a thread action
// lock or call the workflow actor; the computer scope of runningWorkIn only
// reads existing owners.
//
// Open terminals are asked about last: any other running work names
// itself first, so the terminals kind means closing them unblocks the
// restart.
func (a *App) updateWork() (updateWait, error) {
	work, err := a.runningWorkIn(workScope{computer: true}, workTerminal)
	if err != nil {
		return updateWait{}, err
	}
	if !work.running() {
		terminals, err := a.probeComputerWork(workTerminal)
		if err != nil || terminals == 0 {
			return updateWait{}, err
		}
		return updateWait{reason: "Close this computer’s terminals to finish the update.", kind: updateWaitTerminals}, nil
	}
	switch work.kind {
	case workTurn, workAwaitingAnswer:
		return updateWait{reason: "Waiting for turns and queued work to finish…"}, nil
	case workQueuedMessages:
		return updateWait{reason: "Waiting for queued messages to finish…"}, nil
	case workBackgroundTasks:
		return updateWait{reason: "Waiting for background agents and commands to finish…"}, nil
	case workShellCommand:
		return updateWait{reason: "Waiting for shell commands to finish…"}, nil
	case workRemoteJob:
		return updateWait{reason: "Waiting for remote commands to finish…"}, nil
	case workWorkflow:
		return updateWait{reason: "Waiting for workflows to finish…"}, nil
	case workProviderUpdate:
		return updateWait{reason: "Waiting for a provider CLI update to finish…"}, nil
	case workTerminal, workWorktreeSetup, workRemoteWatch, workAgentWatch:
		fallthrough
	default:
		return updateWait{reason: fmt.Sprintf("Waiting to finish: %s…", work.kind)}, nil
	}
}

// quiesceForUpdate closes work admission when nothing runs, or says what
// the update waits for. Leases still being admitted are reported in the
// admission's own words, with no kind.
func (a *App) quiesceForUpdate() (updateWait, error) {
	var wait updateWait
	reason, err := a.workAdmission.quiesce(func() (string, error) {
		var err error
		wait, err = a.updateWork()
		return wait.reason, err
	})
	if err != nil {
		return updateWait{}, err
	}
	if reason != wait.reason {
		wait = updateWait{reason: reason}
	}
	return wait, nil
}

// updateIdleWake lets an action that ended running work, such as
// CloseTerminalsForUpdate, cut short the idle wait's poll interval. Zero
// value ready.
type updateIdleWake struct {
	mu sync.Mutex
	ch chan struct{}
}

// next returns a channel the next wake closes. A waiter takes it before
// it checks for work, so a wake between the check and its sleep is kept.
func (w *updateIdleWake) next() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch == nil {
		w.ch = make(chan struct{})
	}
	return w.ch
}

// wake ends every current waiter's sleep.
func (w *updateIdleWake) wake() {
	w.mu.Lock()
	if w.ch != nil {
		close(w.ch)
		w.ch = nil
	}
	w.mu.Unlock()
}

// waitForUpdateIdle returns once work admission is closed with nothing
// running, or with ctx's error. onWaiting receives each new wait while the
// host is not idle yet; published is a wait the caller has already
// announced. It checks again every second, or at once when woken.
func (a *App) waitForUpdateIdle(ctx context.Context, published updateWait, onWaiting func(wait updateWait)) error {
	previous := published
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		woken := a.updateIdleWake.next()
		wait, err := a.quiesceForUpdate()
		if err != nil || wait.reason == "" {
			return err
		}
		if wait != previous {
			onWaiting(wait)
			previous = wait
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-woken:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ErrNoTerminalWait refuses CloseTerminalsForUpdate unless an update waits
// for this computer's open terminals and nothing else.
var ErrNoTerminalWait = errors.New("the update is not waiting for this computer’s terminals alone")

// lockTerminalsWait locks the update flow that waits for open terminals
// alone, not canceled and not handing off, and returns its unlock; ok is
// false when no flow does. Cancellation and the handoff decide under the
// same lock, so what the caller does before it unlocks precedes them.
func (a *App) lockTerminalsWait() (unlock func(), ok bool) {
	a.restartUpdate.mu.Lock()
	if a.restartUpdate.cancel != nil && !a.restartUpdate.canceled &&
		a.restartUpdate.waiting.kind == updateWaitTerminals {
		return a.restartUpdate.mu.Unlock, true
	}
	a.restartUpdate.mu.Unlock()
	a.serviceUpdate.mu.Lock()
	if a.serviceUpdate.busy && !a.serviceUpdate.committing && !a.serviceUpdate.cancelRequested &&
		a.serviceUpdate.status.Phase == serviceUpdatePhaseWaiting &&
		a.serviceUpdate.status.WaitingKind == updateWaitTerminals {
		return a.serviceUpdate.mu.Unlock, true
	}
	a.serviceUpdate.mu.Unlock()
	return nil, false
}

// claimTerminalsForUpdate takes every open terminal out of the terminal
// manager, unsignaled, if an update still waits for them alone, and holds
// a work admission lease for the caller to end once they have closed.
//
// The published wait can be a second old, so the claim asks again under
// the admission mutex, which no new work and no handoff pass while it is
// held: no lease being admitted, no other running work, and the flow still
// waiting for terminals, checked and claimed under the flow's own lock so
// a cancel lands wholly before or after it. Lock order: admission, then
// the flow's lock, then the terminal manager's; no process is signaled or
// waited for under any of them. Until the lease ends, the update's wait
// reads a lease being admitted rather than an idle host, so it does not
// hand off while the claimed shells are still closing.
func (a *App) claimTerminalsForUpdate() (terminal.Batch, func(), error) {
	var batch terminal.Batch
	end, err := a.workAdmission.leaseWhenQuiet(func() error {
		work, err := a.runningWorkIn(workScope{computer: true}, workTerminal)
		if err != nil {
			return err
		}
		if work.running() {
			return ErrNoTerminalWait
		}
		unlock, ok := a.lockTerminalsWait()
		if !ok {
			return ErrNoTerminalWait
		}
		defer unlock()
		batch = a.terminals.TakeMatching(func(terminal.SessionSummary) bool { return true })
		return nil
	})
	if errors.Is(err, errAdmissionBusy) {
		err = ErrNoTerminalWait
	}
	return batch, end, err
}

// CloseTerminalsForUpdate closes every open terminal on this computer while
// an update waits for them alone (WaitingKind "terminals"), then wakes that
// wait so the restart proceeds without waiting for its next check. It
// answers how many terminals it closed, once all have. Turns, shell
// commands, background tasks, workflows and remote commands are not
// terminals and are never touched; while any of them runs, or work is being
// admitted, the call is refused, as it is when no update waits, so it is
// not a way to close every terminal at another time. It takes
// `access:admin` like every update action, and `terminal:operate`, checked
// here, because it ends the terminals' processes.
//
//ao:scope access:admin
//ao:route selected
//ao:bridge
func (a *App) CloseTerminalsForUpdate(ctx context.Context) (int, error) {
	if err := a.requireScope(ctx, transport.ScopeTerminalOperate, "close terminals for an update"); err != nil {
		return 0, err
	}
	if a.terminals == nil {
		return 0, ErrNoTerminalWait
	}
	batch, endLease, err := a.claimTerminalsForUpdate()
	if err != nil {
		return 0, err
	}
	closed, err := batch.Close()
	endLease()
	a.updateIdleWake.wake()
	if err != nil {
		return len(closed), fmt.Errorf("closing terminals: %w", err)
	}
	return len(closed), nil
}
