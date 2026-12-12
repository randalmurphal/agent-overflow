package app

import (
	"errors"
	"fmt"
	"log"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// Read-only agy sessions (docs/references/agy-wire.md, "Read-only
// sessions"). agy's file tools never ask before they write, so a read-only
// session runs on an agy process of its own whose PreToolUse hook refuses
// every call the read-only policy does not allow (agy.ReadOnlyVerdictFor).
// agy runs the hooks of a process for every session on it, so a read-only
// process hosts read-only sessions only; the catalog probe and imports
// borrow the other processes. A change of a thread's access into or out of
// read-only moves its session to the other kind of process.

// readOnlyAgySession reports whether a session in mode runs on a read-only
// agy process.
func readOnlyAgySession(providerName string, mode provider.RuntimeMode) bool {
	return mode == provider.RuntimeReadOnly && provider.CapabilitiesForProvider(providerName).ReadOnlyOnOwnProcess
}

// agyReadOnlyCrossing reports whether a change of an agy session from mode
// from to mode to moves it to the other kind of agy process.
func agyReadOnlyCrossing(providerName string, from, to provider.RuntimeMode) bool {
	return readOnlyAgySession(providerName, from) != readOnlyAgySession(providerName, to)
}

// stopAgySessionForReadOnly stops threadID's live agy session when its
// access is about to become read-only, so nothing sent after the change runs
// on the unrestricted process: the next send starts a read-only session.
// The turn in flight stops and the queue returns to the composer, as at any
// restart nobody asked for. Caller holds the thread action lock, which every
// send takes.
func (a *App) stopAgySessionForReadOnly(threadID string, mode provider.RuntimeMode) error {
	live, ok := a.sessionManager().get(threadID)
	if !ok || mode != provider.RuntimeReadOnly || !agyReadOnlyCrossing(live.Provider, live.LaunchOptions.RuntimeMode, mode) {
		return nil
	}
	if err := a.stopSessionForRestart(threadID); err != nil {
		return fmt.Errorf("stop the session before it becomes read-only: %w", err)
	}
	return nil
}

// moveAgySessionForAccessLocked moves thread's live agy session to the kind
// of agy process the thread's mode asks for, before a fresh prompt is sent
// from a direct send, a queue flush, or a Stop's resend of a steered message,
// when the two disagree and the thread
// is quiet: no turn or round open and no prompt written and waiting for its
// turn row. A change out of read-only waits for that moment. The session is
// replaced without touching the queue, so a batch being dispatched stays
// claimed and nothing queued returns to the composer. A message that joins a
// running turn keeps that turn's access. Caller holds the thread action lock.
func (a *App) moveAgySessionForAccessLocked(thread store.Thread) error {
	mode := provider.NormalizeRuntimeMode(thread.RuntimeMode)
	live, ok := a.sessionManager().get(thread.ID)
	if !ok || !agyReadOnlyCrossing(live.Provider, live.LaunchOptions.RuntimeMode, mode) {
		return nil
	}
	if err := a.providerEvents.drain(thread.ID); err != nil {
		return fmt.Errorf("move the agy session for its access mode: its provider events are still being handled: %w", err)
	}
	if (live.Liveness != nil && live.Liveness.ActiveTurns.Load() > 0) ||
		(a.triageRouter() != nil && a.triageRouter().HasInFlightTurnOrRound(thread.ID)) {
		return nil
	}
	if awaiting, err := a.userMessageAwaitingStart(thread.ID); err != nil {
		return fmt.Errorf("move the agy session for its access mode: %w", err)
	} else if awaiting {
		return nil
	}
	if err := a.reconnectSessionPreservingQueueLocked(a.lifeCtx(), thread.ID); err != nil {
		return fmt.Errorf("move the agy session for its access mode: %w", err)
	}
	if moved, ok := a.sessionManager().get(thread.ID); ok && agyReadOnlyCrossing(moved.Provider, moved.LaunchOptions.RuntimeMode, mode) {
		return errors.New("the agy session did not move for its access mode; retry after its reconnect finishes")
	}
	return nil
}

// errAgyProcessGuardFailed refuses a session that opened on an agy process
// whose read-only guard failed while it opened.
var errAgyProcessGuardFailed = errors.New("the agy process this session opened on ran a call its read-only guard did not stop; send again to start on a new process")

// retireBreachedAgyProcess answers a call agy ran although a read-only
// session's policy refuses it: the guard of the process conn failed. It runs
// on the session's read loop when the breach is found
// (acp.AccessGuard.Breached), bound to the process itself, so a Stop or a
// reconnect that already took threadID's session from the registry still
// retires the process and the thread still hears of it. The pool hands the
// process to no new session, a session opening on it is not published (the
// check in startSessionNow), and every session on it stops, threadID's and
// any other read-only thread's, so no further turn runs behind the failed
// guard. Sessions on other processes run on.
func (a *App) retireBreachedAgyProcess(threadID string, conn provider.Connection, meta provider.AccessBreachMeta) {
	a.sessionManager().runtime.Connections().DrainConn(conn)
	// A stop waits for its thread's provider events to drain, and this read
	// loop is what feeds them.
	if !a.agyProcesses.work.Go(func() {
		a.reportAccessBreach(threadID, meta)
		a.stopSessionsOnBreachedProcess(threadID, conn)
	}) {
		log.Printf("thread %s: the sessions on an agy process whose read-only guard failed were not stopped: the app is shutting down", threadID)
	}
}

// reportAccessBreach tells threadID's thread what agy ran although the
// session's read-only policy refuses it. The row is the app's own, not the
// session's frame: it is saved even when a Stop already ended the session.
func (a *App) reportAccessBreach(threadID string, meta provider.AccessBreachMeta) {
	what := meta.Tool
	if meta.Target != "" {
		what += " on " + meta.Target
	}
	log.Printf("thread %s: agy reported %s as %s in a read-only session without the guard's refusal", threadID, what, meta.Status)
	ran := fmt.Sprintf("agy reports it ran %s although this conversation is read-only: Agent Overflow's read-only guard did not stop it, so the change may have been made.", what)
	if !meta.Confirmed {
		ran = fmt.Sprintf("agy reported %s as %s although this conversation is read-only, and Agent Overflow's read-only guard did not refuse it, so it may have run before it ended.", what, meta.Status)
	}
	a.emitErrorToThread(threadID, ran+" The turn was stopped, and the next message starts a new agy process.")
}

// stopSessionsOnBreachedProcess stops every live session on conn. threadID's
// thread says what ran (reportAccessBreach); every other thread says why its
// session stopped.
func (a *App) stopSessionsOnBreachedProcess(threadID string, conn provider.Connection) {
	for sessionThreadID, live := range a.sessionManager().snapshot() {
		if live.Conn == conn {
			a.stopSessionOnBreachedProcess(sessionThreadID, conn, sessionThreadID != threadID)
		}
	}
}

func (a *App) stopSessionOnBreachedProcess(threadID string, conn provider.Connection, sibling bool) {
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	if live, ok := a.sessionManager().get(threadID); !ok || live.Conn != conn {
		return
	}
	err := a.stopSessionForRestart(threadID)
	if sibling {
		a.emitErrorToThread(threadID, "Another read-only conversation on this conversation's agy process reported a call that Agent Overflow's read-only guard did not stop, so this session was stopped too. The next message starts a new agy process.")
	}
	if err != nil {
		log.Printf("thread %s: stop the session on an agy process whose read-only guard failed: %v", threadID, err)
		a.emitErrorToThread(threadID, "Agent Overflow could not stop this conversation's agy session after its process's read-only guard failed: "+err.Error())
	}
}
