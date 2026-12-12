package app

import (
	"context"

	"agent-overflow/internal/provider"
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
