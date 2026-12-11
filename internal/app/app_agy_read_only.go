package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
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

// agyReadOnlyRegisterTimeout bounds the session that registers the gate on
// a new read-only process.
const agyReadOnlyRegisterTimeout = 30 * time.Second

// readOnlyAgySession reports whether a session in mode runs on a read-only
// agy process.
func readOnlyAgySession(providerName string, mode provider.RuntimeMode) bool {
	return mode == provider.RuntimeReadOnly && provider.CapabilitiesForProvider(providerName).ReadOnlyOnOwnProcess
}

// prepareAgyReadOnlyGate makes the gate folder a new read-only process
// starts in.
func (a *App) prepareAgyReadOnlyGate() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate this executable for the read-only guard: %w", err)
	}
	return agy.CreateReadOnlyGate(agy.ReadOnlyGatesRoot(a.configDir), exe)
}

// registerAgyReadOnlyGate registers the gate folder's hooks on a new
// read-only process before any thread uses it: agy registers the hooks of a
// session's working directory when it opens the session, for every session
// the process opens after, and keeps them when the session closes. It
// then removes the folder once the process exits.
func (a *App) registerAgyReadOnlyGate(ctx context.Context, conn *acp.Conn, gate string) error {
	ctx, cancel := context.WithTimeout(ctx, agyReadOnlyRegisterTimeout)
	defer cancel()
	opened, err := conn.NewRawSession(ctx, acp.SessionNewParams{CWD: gate})
	if err != nil {
		return fmt.Errorf("register the read-only guard with agy: %w", err)
	}
	if strings.TrimSpace(opened.SessionID) == "" {
		return errors.New("register the read-only guard with agy: agy opened the guard's session without an id")
	}
	if err := conn.CloseRawSession(ctx, opened.SessionID); err != nil {
		return fmt.Errorf("register the read-only guard with agy: close its session: %w", err)
	}
	life := a.lifeCtx()
	if !a.agyReadOnly.work.Go(func() {
		select {
		case <-conn.Done():
			if err := agy.RemoveReadOnlyGate(gate); err != nil {
				log.Printf("agy: %v", err)
			}
		case <-life.Done():
			// The next boot sweeps the folder (agy.SweepReadOnlyGates).
		}
	}) {
		return errors.New("register the read-only guard with agy: the app is shutting down")
	}
	return nil
}

// stopAgyReadOnlyGates joins the watches that remove gate folders.
func (a *App) stopAgyReadOnlyGates() {
	a.agyReadOnly.work.Close()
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

// handleAccessBreach answers a call agy ran although the session's read-only
// policy refuses it: the process's guard failed. The process takes no new
// session, the thread says what ran, and the thread's session stops, its
// turn with it, so the next message starts on a new process. Other sessions
// on the process run on. The breach event carries what the session noted at
// the call's start.
func (a *App) handleAccessBreach(threadID, sessionToken string, evt provider.ProviderEvent) {
	if live, ok := a.sessionManager().get(threadID); ok && live.Token == sessionToken && live.Conn != nil {
		a.sessionManager().runtime.Connections().DrainConn(live.Conn)
	}
	var meta provider.AccessBreachMeta
	if err := json.Unmarshal(evt.Meta, &meta); err != nil {
		log.Printf("thread %s: access breach meta: %v", threadID, err)
	}
	what := meta.Tool
	if meta.Target != "" {
		what += " on " + meta.Target
	}
	log.Printf("thread %s: agy reported %s as %s in a read-only session without the guard's refusal", threadID, what, meta.Status)
	ran := fmt.Sprintf("agy reports it ran %s although this conversation is read-only: Agent Overflow's read-only guard did not stop it, so the change may have been made.", what)
	if !meta.Confirmed {
		ran = fmt.Sprintf("agy reported %s as %s although this conversation is read-only, and Agent Overflow's read-only guard did not refuse it, so it may have run before it ended.", what, meta.Status)
	}
	a.emitWireErrorToThread(threadID, ran+" The turn was stopped, and the next message starts a new agy process.")
	// The stop waits for this handler's events to drain, so it runs off it.
	if !a.agyReadOnly.work.Go(func() { a.stopSessionAfterBreach(threadID, sessionToken) }) {
		log.Printf("thread %s: the session after an access breach was not stopped: the app is shutting down", threadID)
	}
}

// stopSessionAfterBreach stops threadID's session if it is still the one
// whose guard failed.
func (a *App) stopSessionAfterBreach(threadID, sessionToken string) {
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	if live, ok := a.sessionManager().get(threadID); !ok || live.Token != sessionToken {
		return
	}
	if err := a.stopSessionForRestart(threadID); err != nil {
		log.Printf("thread %s: stop the session after an access breach: %v", threadID, err)
		a.emitErrorToThread(threadID, "Agent Overflow could not stop this conversation's agy session after its read-only guard failed: "+err.Error())
	}
}
