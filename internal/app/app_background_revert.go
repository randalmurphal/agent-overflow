package app

import (
	"fmt"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

//ao:scope threads:read
func (a *App) CountRunningBackgroundTasks(threadID string) (int, error) {
	return a.countRunningBackgroundTasks(threadID)
}

// countRunningBackgroundTasks counts the background work ending the
// thread's session would lose: the store's live launches and the Codex
// agents and commands only the router holds. Every gate on ending a
// session reads it, so a source added here reaches all of them.
func (a *App) countRunningBackgroundTasks(threadID string) (int, error) {
	total, err := a.store.CountLiveRunningBackgroundToolCalls(threadID)
	if err != nil {
		return 0, err
	}

	if a.triageRouter() != nil {
		total += a.triageRouter().CountLiveCodexBackgroundTasks(threadID)
	}
	return total, nil
}

func (a *App) hasRunningBackgroundTasks(threadID string) (bool, error) {
	count, err := a.countRunningBackgroundTasks(threadID)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// killRunningBackgroundTasks ends the thread's running background work for
// a caller that ends its session with the person's consent: provider-owned
// work that the session's close would not reach is terminated while the
// session is live, then every running row flips inactive, so the close
// writes no session_died sibling for them and killed work never stays
// advertised as running if a later step fails. Caller holds the thread
// action lock and has not closed the session.
func (a *App) killRunningBackgroundTasks(thread store.Thread, errorPrefix string) error {
	if err := a.cleanRunningBackgroundTasksBeforeProviderRevert(thread, errorPrefix); err != nil {
		return err
	}
	return a.markConfirmedBackgroundTasksInactiveAfterProviderCleanup(thread.ID, errorPrefix)
}

// cleanRunningBackgroundTasksBeforeProviderRevert terminates
// provider-owned background work that a session stop alone would not
// reach cleanly. Only Codex needs it: background terminals belong to
// the app-server, and cleaning each Codex thread that runs one
// (cleanCodexBackgroundTerminals) requires the session to still be LIVE,
// so this must run before the rollback stops it. Claude background tasks
// die with stopSession's process-group close; no pre-stop step exists for
// them.
func (a *App) cleanRunningBackgroundTasksBeforeProviderRevert(thread store.Thread, errorPrefix string) error {
	caps := provider.CapabilitiesForProvider(thread.Provider)
	if caps.BackgroundTerminalCleaner != provider.CodexBackgroundTerminalCleaner {
		return nil
	}
	if _, hasSession := a.activeCodexSession(thread.ID); !hasSession {
		return nil
	}
	if err := a.cleanCodexBackgroundTerminals(thread.ID); err != nil {
		return fmt.Errorf("%s: clean Codex background terminals: %w", errorPrefix, err)
	}
	return nil
}

// markConfirmedBackgroundTasksInactiveAfterProviderCleanup flips every
// persisted "running" background row (tool calls + Codex subagent
// launches) to inactive and drops the triage-side transient trackers,
// then notifies the tray. Runs immediately after provider-owned work is
// terminated and BEFORE the destructive truncation, so killed work does
// not stay advertised as running if a later rollback step fails.
//
// The work is already dead by the time this runs, so a failed row flip
// must not short-circuit the rest: both flips are attempted, the tray
// notification fires regardless (the triage-side clear above already
// changed the live counts, and a partial flip changed persisted state),
// and the errors surface joined.
func (a *App) markConfirmedBackgroundTasksInactiveAfterProviderCleanup(threadID string, errorPrefix string) error {
	if a.triageRouter() != nil {
		a.triageRouter().ClearLiveCodexBackgroundTasks(threadID)
	}
	now := time.Now().UnixMilli()
	_, toolCallErr := a.store.MarkLiveBackgroundToolCallsInactive(threadID, now)
	a.emitBackgroundChanged(threadID)
	if toolCallErr != nil {
		toolCallErr = fmt.Errorf("%s: clear running background tasks: %w", errorPrefix, toolCallErr)
	}
	return toolCallErr
}

// emitBackgroundChanged announces a change to a thread's live background
// work that no tray delta carries (a remote job, a teardown's inactive
// mark): the provider:background_tasks_changed nudge, and a tray refresh.
func (a *App) emitBackgroundChanged(threadID string) {
	a.emit(triage.BackgroundTasksChangedChannel.With(triage.BackgroundTasksChangedEvent{ThreadID: threadID}))
	a.emit(triage.BackgroundTrayChannel.With(triage.BackgroundTrayEvent{ThreadID: threadID, Refresh: true}))
}
