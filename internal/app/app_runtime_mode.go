package app

import (
	"context"
	"errors"
	"fmt"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
)

// ThreadRuntimeModeChangedEvent is the payload emitted after the runtime
// mode for a thread is updated. Runtime-mode changes apply live (Claude
// set_permission_mode, Codex per-turn approval/sandbox overrides) or via a
// reconciler-owned restart, so needsReconnect is always false on success.
type ThreadRuntimeModeChangedEvent struct {
	ThreadID       string `json:"threadId"`
	RuntimeMode    string `json:"runtimeMode"`
	NeedsReconnect bool   `json:"needsReconnect"`
}

func (a *App) emitRuntimeModeChanged(threadID string, mode provider.RuntimeMode) {
	a.emitEvent(threadRuntimeModeChangedChannel.With(ThreadRuntimeModeChangedEvent{
		ThreadID:       threadID,
		RuntimeMode:    string(mode),
		NeedsReconnect: false,
	}))
}

func (a *App) applyRuntimeMode(threadID string, mode provider.RuntimeMode) error {
	if a.runtimeModeLockAttemptedForTest != nil {
		a.runtimeModeLockAttemptedForTest(threadID)
	}
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	return a.applyRuntimeModeLocked(threadID, mode)
}

func (a *App) applyRuntimeModeLocked(threadID string, mode provider.RuntimeMode) error {
	if err := a.threadApplication().CheckMutable(threadID); err != nil {
		return err
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return err
	}
	previous := provider.NormalizeRuntimeMode(thread.RuntimeMode)
	if previous == mode {
		return nil
	}
	// Before the row changes: a send after this returns must not reach an
	// agy session that is not read-only.
	if err := a.stopAgySessionForReadOnly(threadID, mode); err != nil {
		return err
	}
	if err := a.noteAccessNarrowing(threadID, previous, mode); err != nil {
		return err
	}

	if err := a.store.UpdateRuntimeMode(threadID, string(mode)); err != nil {
		return err
	}

	// Live on both providers except escalating a Claude session to full
	// access (the CLI refuses bypassPermissions on a process spawned
	// without --allow-dangerously-skip-permissions); that case restarts,
	// deferred while the thread is busy. The reconciler never takes the
	// per-thread action lock this caller holds: its deferred restarts run
	// on a watcher goroutine that acquires the lock itself.
	a.reconcileSessionConfig(threadID, false)
	a.emitRuntimeModeChanged(threadID, mode)
	return nil
}

func (a *App) waitForStartingSessionCtx(ctx context.Context, threadID string) (bool, error) {
	startState, _ := a.sessionManager().startState(threadID)
	if startState == nil {
		return false, nil
	}
	select {
	case <-startState.Done:
		return true, startState.Err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// sessionMustMoveForAccess reports whether a fresh prompt may not run on a
// live session in mode running for a thread in mode want: an agy session on
// the other kind of agy process, or any session whose access is wider than
// the thread's, which a narrowing it could not apply live left behind (a
// Claude session into read-only needs a restart, deferred until the thread
// is quiet).
func sessionMustMoveForAccess(providerName string, running, want provider.RuntimeMode) bool {
	running, want = provider.NormalizeRuntimeMode(string(running)), provider.NormalizeRuntimeMode(string(want))
	if agyReadOnlyCrossing(providerName, running, want) {
		return true
	}
	if running == want {
		return false
	}
	return want == provider.RuntimeReadOnly ||
		(threadmode.RuntimeNeedsAutonomy(running) && !threadmode.RuntimeNeedsAutonomy(want))
}

// moveSessionForAccessLocked restarts thread's live session in the thread's
// mode before a fresh prompt is sent, from a direct send, a queue flush, or a
// Stop's resend of a steered message, when the session must move for it
// (sessionMustMoveForAccess) and the thread is quiet: no turn or round open
// and no prompt written and waiting for its turn row. The session is
// replaced without touching the queue, so a batch being dispatched stays
// claimed and nothing queued returns to the composer. A message that joins a
// running turn keeps that turn's access. Caller holds the thread action lock.
func (a *App) moveSessionForAccessLocked(thread store.Thread) error {
	mode := provider.NormalizeRuntimeMode(thread.RuntimeMode)
	live, ok := a.sessionManager().get(thread.ID)
	if !ok || !sessionMustMoveForAccess(live.Provider, live.LaunchOptions.RuntimeMode, mode) {
		return nil
	}
	if quiet, err := a.threadQuietForSessionMove(thread.ID, live); err != nil {
		return fmt.Errorf("move the session for its access mode: %w", err)
	} else if !quiet {
		return nil
	}
	if err := a.reconnectSessionPreservingQueueLocked(a.lifeCtx(), thread.ID); err != nil {
		return fmt.Errorf("move the session for its access mode: %w", err)
	}
	if moved, ok := a.sessionManager().get(thread.ID); ok && sessionMustMoveForAccess(moved.Provider, moved.LaunchOptions.RuntimeMode, mode) {
		return errors.New("the session did not move for its access mode; retry after its reconnect finishes")
	}
	return nil
}

// threadQuietForSessionMove reports whether threadID, its provider events
// handled, has no turn or round open on live and no prompt written and
// waiting for its turn row: a session restart would cut nothing.
func (a *App) threadQuietForSessionMove(threadID string, live session) (bool, error) {
	if err := a.providerEvents.drain(threadID); err != nil {
		return false, fmt.Errorf("its provider events are still being handled: %w", err)
	}
	if (live.Liveness != nil && live.Liveness.ActiveTurns.Load() > 0) ||
		(a.triageRouter() != nil && a.triageRouter().HasInFlightTurnOrRound(threadID)) {
		return false, nil
	}
	awaiting, err := a.userMessageAwaitingStart(threadID)
	if err != nil {
		return false, err
	}
	return !awaiting, nil
}
