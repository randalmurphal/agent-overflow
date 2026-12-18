package app

import (
	"context"
	"errors"
	"time"

	"agent-overflow/internal/chatmodel"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// markThreadReadTimeout bounds a read-state stamp's wait for the single
// writer connection. It matches the busy_timeout PRAGMA on purpose: past
// five seconds the writer isn't contended, it's wedged.
const markThreadReadTimeout = 5 * time.Second

// beginThreadSend derives a send context from a.lifeCtx() and registers it so
// StopSession can cancel an actively blocked Send/Steer on threadID. If a
// StopSession is already waiting for threadID's action lock, the returned
// context is already cancelled so the send fails immediately instead of
// blocking on a wedged pipe.
func (a *App) beginThreadSend(threadID string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(a.lifeCtx())
	if a == nil || threadID == "" {
		return ctx, cancel
	}
	a.activeSends.mu.Lock()
	if a.activeSends.stopPending[threadID] > 0 {
		a.activeSends.mu.Unlock()
		cancel()
		return ctx, func() {}
	}
	if a.activeSends.cancels == nil {
		a.activeSends.cancels = make(map[string]activeThreadSend)
	}
	a.activeSends.nextID++
	id := a.activeSends.nextID
	prev, hadPrev := a.activeSends.cancels[threadID]
	a.activeSends.cancels[threadID] = activeThreadSend{id: id, cancel: cancel}
	a.activeSends.mu.Unlock()
	if hadPrev {
		prev.cancel()
	}
	return ctx, func() {
		a.activeSends.mu.Lock()
		if cur, ok := a.activeSends.cancels[threadID]; ok && cur.id == id {
			delete(a.activeSends.cancels, threadID)
		}
		a.activeSends.mu.Unlock()
		cancel()
	}
}

func (a *App) hasActiveSend(threadID string) bool {
	a.activeSends.mu.Lock()
	defer a.activeSends.mu.Unlock()
	_, ok := a.activeSends.cancels[threadID]
	return ok
}

// lockThreadForStop acquires the per-thread action lock for StopSession.
// If a provider Send/Steer is actively in flight on threadID, it marks ONLY
// threadID's session intentionally closing and cancels that thread's active
// send context so a blocked stdin write (Claude, pooled Codex, or ACP) wakes
// immediately and releases the lock without triggering an unexpected crash or
// auto-reconnect on threadID. Unrelated lock holders (e.g. git/config/start)
// are never disturbed: StopSession waits cleanly for the lock.
func (a *App) lockThreadForStop(threadID string) func() {
	a.activeSends.mu.Lock()
	if a.activeSends.stopPending == nil {
		a.activeSends.stopPending = make(map[string]int)
	}
	a.activeSends.stopPending[threadID]++
	active, hasActiveSend := a.activeSends.cancels[threadID]
	a.activeSends.mu.Unlock()

	if hasActiveSend {
		if sess, ok := a.sessionManager().get(threadID); ok {
			markSessionClosing(sess)
		}
		active.cancel()
	}

	unlock := a.threadLocks().Lock(threadID)

	a.activeSends.mu.Lock()
	if a.activeSends.stopPending[threadID] <= 1 {
		delete(a.activeSends.stopPending, threadID)
	} else {
		a.activeSends.stopPending[threadID]--
	}
	a.activeSends.mu.Unlock()

	return unlock
}

func markSessionClosing(sess session) {
	if sess.Claude != nil {
		sess.Claude.MarkClosing()
	}
	if sess.ClaudeTUI != nil {
		sess.ClaudeTUI.MarkClosing()
	}
	if sess.Codex != nil {
		sess.Codex.MarkClosing()
	}
	if sess.ACP != nil {
		sess.ACP.MarkClosing()
	}
}

// StopSession tears down the thread's provider session. Idempotent: a thread
// with no active session still runs triage cleanup so stale state doesn't leak.
//
//ao:scope threads:operate
func (a *App) StopSession(threadID string) error {
	unlock := a.lockThreadForStop(threadID)
	defer unlock()
	sess, _ := a.sessionManager().take(threadID)
	// teardownAndCloseSession tolerates the zero-value session — when
	// no entry was registered, closeProviderSession returns nil and
	// only triage state is reset.
	return a.teardownAndCloseSession(threadID, sess)
}

// SendMessageWithOptions applies send-time composer settings and dispatches the
// user turn. RuntimeMode is staged in the composer and persisted here, under
// the same per-thread action lock as provider session start/send.
//
//ao:scope threads:operate
func (a *App) SendMessageWithOptions(ctx context.Context, threadID string, content string, opts SendMessageOptions) (store.Thread, error) {
	if _, err := a.sendClientMessage(ctx, threadID, content, opts, admitPerson, nil); err != nil {
		return store.Thread{}, err
	}
	return a.store.GetThread(threadID)
}

// sendClientMessage is the send of a message a client typed or wrote:
// the page's composer through SendMessageWithOptions, and the harness's
// HarnessSend. It answers the user row, or the zero item when the message
// was queued. onPlaced is sendMessageOptions.onPlaced.
func (a *App) sendClientMessage(ctx context.Context, threadID string, content string, opts SendMessageOptions, admission sendAdmission, onPlaced func()) (store.Item, error) {
	if a.shuttingDown.Load() {
		return store.Item{}, ErrShuttingDown
	}
	if err := a.requireAutonomyForThread(ctx, threadID, opts.RuntimeMode); err != nil {
		return store.Item{}, err
	}
	if err := refusePRDraftSource(opts); err != nil {
		return store.Item{}, err
	}
	unlockAdmission, err := a.lockClientSendAdmission(ctx, threadID, opts.SendID)
	if err != nil {
		return store.Item{}, err
	}
	defer unlockAdmission()

	// The send runs on ctx's VALUES and not its cancel. ctx belongs to the
	// caller's connection, and a client that drops mid-send must not cancel
	// a turn the provider has already been told about; but the connection's
	// client identity has to reach the draft delete inside, or the sending
	// screen's own draft:updated frame comes back anonymous and it re-reads
	// a row it just consumed.
	return a.sendMessageWithOptions(context.WithoutCancel(ctx), threadID, content, sendMessageOptions{
		AttachmentIDs:                opts.AttachmentIDs,
		RuntimeMode:                  opts.RuntimeMode,
		SourceProposedPlan:           opts.SourceProposedPlan,
		RevisionSourceProposedPlan:   opts.RevisionSourceProposedPlan,
		RevisionSourceCommentIDs:     opts.RevisionSourceCommentIDs,
		RevisionSourceDiffReview:     opts.RevisionSourceDiffReview,
		RevisionSourceDiffCommentIDs: opts.RevisionSourceDiffCommentIDs,
		SendID:                       opts.SendID,
		ConsumeDraft:                 opts.ConsumeDraft,
		KillRunningBackgroundTasks:   opts.KillRunningBackgroundTasks,
		Admission:                    admission,
		onPlaced:                     onPlaced,
		// Wire entry: this text was typed into a composer (D31).
		ExpandComposerCommands: true,
	})
}

// InterruptTurn fires a provider-level interrupt on the thread's active
// session. Returns nil when no session is active — the subprocess is
// already gone, there is nothing to interrupt, and surfacing an error
// banner here would just paper over the more useful "Reconnect" path.
// Other failure modes (the provider's Interrupt call failed, the CLI
// never acked the control_request) DO surface as errors so a wedged
// Claude Code CLI is visible to the user.
//
// Spec: on user interrupt, any streaming items on the current turn are
// flipped to errored with a " — stopped" suffix, and a system `error`
// row with Summary triage.StoppedByUser is appended. This happens AFTER
// the provider interrupt signal is sent so the UI gets a consistent
// "signal sent, now here's the record" ordering. If the triage
// bookkeeping fails we log — the provider interrupt already fired, so
// the session state is correct even if the timeline marker is missing.
//
// A Claude interrupt also kills the thread's live background agents
// (app_background_kill.go). confirmedAgents names, by transcriptRootId,
// the agents the person confirmed the Stop may kill. While a live agent is
// not among them the call refuses with background_agents_running and every
// live agent instead, before anything is cancelled, interrupted or written.
//
//ao:scope threads:operate
//ao:budget 90s
func (a *App) InterruptTurn(threadID string, confirmedAgents []string) error {
	_, err := a.interruptTurnAtIndex(a.lifeCtx(), threadID, anyOpenTurn, stopByUser(confirmedAgents))
	return err
}

// TerminateStoppingSession ends only the session still running the round
// whose interrupt was acknowledged. Never cancel a send while acquiring the
// lock: it may already belong to the next round.
//
//ao:scope threads:operate
func (a *App) TerminateStoppingSession(ctx context.Context, threadID, turnID string, confirmedAgents []string) error {
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	sess, ok := a.sessionManager().get(threadID)
	router := a.triageRouter()
	if !ok || router == nil || !router.IsStoppingRound(threadID, sess.Token, turnID) {
		return nil
	}
	if err := a.refuseBackgroundKill(threadID, sess, personalStop(confirmedAgents)); err != nil {
		return err
	}
	a.drainProviderEvents(threadID, "terminate stopping session")
	if !router.IsStoppingRound(threadID, sess.Token, turnID) {
		return nil
	}
	retired, ok := a.sessionManager().unregister(threadID, sess.Token)
	if !ok {
		return nil
	}
	return a.teardownAndCloseSessionRestoringQueue(threadID, retired)
}

// SwitchThread returns the requested thread. Provider sessions are
// started lazily on first send, not on focus.
//
// Loading a thread acknowledges nothing: a pane restored at boot, behind
// another app or unfocused loads its thread too. The frontend marks a
// thread read through MarkThreadReadShown, never past the newest time the
// pane held, once the person can see it (docs/decisions.md, "Sidebar,
// threads, drafts").
//
//ao:scope threads:operate
func (a *App) SwitchThread(threadID string) (store.Thread, error) {
	return a.loadThreadForFocus(threadID)
}

// AutoResumeThread is a no-op retained for wire compatibility. Provider
// sessions are now started lazily on first send (app_send.go) rather than
// eagerly on thread focus. Eager resume was spawning ~240 MB Claude CLI
// processes (plus MCP servers) for every thread the user clicked on,
// accumulating gigabytes of resident memory across a handful of navigations
// before the 30-minute idle reaper could reclaim them.
//
//ao:scope threads:operate
func (a *App) AutoResumeThread(threadID string) error {
	return nil
}

func (a *App) loadThreadForFocus(threadID string) (store.Thread, error) {
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	sanitized := chatmodel.SanitizeThread(thread)
	if chatmodel.SameModelFields(thread, sanitized) {
		return thread, nil
	}
	if err := a.store.UpdateThreadModelSettings(threadID, thread.Provider, sanitized.ModelSettings()); err != nil {
		return store.Thread{}, err
	}
	// The model fields changed (SameModelFields above), and clients show them.
	a.announceThread(triage.ThreadActionFull, threadID)
	return sanitized, nil
}

// ReconnectSession tears down the current session and starts a fresh one using
// the thread's stored resume cursor.
//
// Two guards compose here, in order:
//
//  1. Single-flight across the stop-then-start pair: a second concurrent
//     caller returns nil without doing any work. Without the gate, a
//     second call's stopSession can yank the new session out from under
//     the first call's in-flight startSession (runRegisteredSessionStart
//     serialises starts but not stops). This matters for the auto-reconnect path
//     racing a manual click on the banner Reconnect button, and it runs
//     BEFORE the lock so the no-op answer stays immediate.
//  2. The per-thread action lock, so the stop-then-start pair cannot
//     interleave with a revert's stop-and-repoint sequence (a reconnect
//     landing mid-revert would resume the pre-revert cursor and clear the
//     stopped-thread gate). Callers already holding the lock (workspace-
//     change restarts) use reconnectSessionLocked instead.
//
//ao:scope threads:operate
func (a *App) ReconnectSession(threadID string) error {
	if a.shuttingDown.Load() {
		return ErrShuttingDown
	}
	if !a.acquireReconnect(threadID) {
		return nil
	}
	defer a.releaseReconnect(threadID)
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	if err := a.stopSessionForRestart(threadID); err != nil {
		return err
	}
	return a.startSession(a.lifeCtx(), threadID)
}

// reconnectSessionLocked is the reconnect body for callers that already
// hold the per-thread action lock. Same single-flight gate as
// ReconnectSession; when an unlocked reconnect holds the gate while
// waiting on this caller's lock, the no-op answer here matches the old
// ReconnectSession-vs-ReconnectSession behavior.
func (a *App) reconnectSessionLocked(ctx context.Context, threadID string) error {
	return a.reconnectSessionHolding(ctx, threadID, nil)
}

// reconnectSessionHolding is reconnectSessionLocked for a caller that holds
// held, a use of the thread's dedicated account, across the reconnect
// (startSessionNowHolding).
func (a *App) reconnectSessionHolding(ctx context.Context, threadID string, held *provideraccountapp.DedicatedUse) error {
	if a.shuttingDown.Load() {
		return ErrShuttingDown
	}
	if !a.acquireReconnect(threadID) {
		return nil
	}
	defer a.releaseReconnect(threadID)
	// Bound the stop half by ctx when a shutdown-aware caller (such as
	// reconnectDeadSession) passes a cancellable ctx, so a contended mutation
	// lock unblocks before SQLite closes. Manual ReconnectSession's stop
	// (stopSessionForRestart) runs detached, uncancellable as before.
	if err := a.stopSessionForRestartCtx(ctx, threadID); err != nil {
		return err
	}
	_, err := a.startRegisteredSessionHolding(ctx, threadID, held)
	return err
}

// reconnectSessionPreservingQueueLocked replaces the thread's session without
// restoring or discarding its flush queue. Used by the pre-send account switch
// gate, which can run inside dispatchFlushGroup while a multi-item batch is
// actively dispatching on this thread: stopSessionForRestart would bump the
// dispatch generation, restore the in-flight batch into the composer draft,
// still send the current item, and drop the remaining items.
func (a *App) reconnectSessionPreservingQueueLocked(ctx context.Context, threadID string) error {
	if a.shuttingDown.Load() {
		return ErrShuttingDown
	}
	if !a.acquireReconnect(threadID) {
		return nil
	}
	defer a.releaseReconnect(threadID)
	if a.stopSessionFn != nil {
		if err := a.stopSessionFn(threadID); err != nil {
			return err
		}
	} else if err := a.stopExistingSessionLocked(threadID); err != nil {
		return err
	}
	return a.startSession(ctx, threadID)
}

func (a *App) acquireReconnect(threadID string) bool {
	return a.sessionManager().runtime.BeginReconnect(threadID)
}

func (a *App) releaseReconnect(threadID string) {
	a.sessionManager().runtime.FinishReconnect(threadID)
}

// startSession brings the thread's provider subprocess up, sharing an
// in-flight start with any concurrent caller. ctx bounds only the JOIN — the
// wait for somebody else's start — never the spawn itself; see
// runRegisteredSessionStart. Callers with no cancellation of their own pass
// the app context.
func (a *App) startSession(ctx context.Context, threadID string) error {
	_, err := a.startRegisteredSession(ctx, threadID)
	return err
}

// startRegisteredSession is startSession that also returns the session the
// start registered.
func (a *App) startRegisteredSession(ctx context.Context, threadID string) (session, error) {
	return a.startRegisteredSessionHolding(ctx, threadID, nil)
}

// startRegisteredSessionHolding is startRegisteredSession for a caller that
// holds held, a use of the thread's dedicated account, across the start
// (startSessionNowHolding).
func (a *App) startRegisteredSessionHolding(ctx context.Context, threadID string, held *provideraccountapp.DedicatedUse) (session, error) {
	if a.shuttingDown.Load() {
		return session{}, ErrShuttingDown
	}
	// No door starts a paused assistant's thread (app_assistants_switch.go),
	// except a person's operation admitted before the pause, which the pause
	// stops once it has the action lock.
	if !personAdmitted(ctx, threadID) {
		if err := a.refusePausedAssistantThread(threadID); err != nil {
			return session{}, err
		}
	}
	return a.runRegisteredSessionStart(ctx, threadID, func() error {
		start := func(threadID string) error { return a.startSessionNowHolding(ctx, threadID, held) }
		if fn := a.loadStartSessionFn(); fn != nil {
			start = fn
		}
		if err := start(threadID); err != nil {
			if errors.Is(err, errAssistantSessionGone) && !a.shuttingDown.Load() {
				if doneStore, ok := a.beginActiveStoreRestore(a.lifeCtx(), true); ok {
					a.recoverAssistantSessionLoss(threadID)
					doneStore()
				}
			}
			return err
		}
		if !a.shuttingDown.Load() {
			if doneStore, ok := a.beginActiveStoreRestore(a.lifeCtx(), true); ok {
				a.noteSessionStarted(threadID)
				doneStore()
			}
		}
		return nil
	})
}

// stopSession tears down the thread's provider session for an internal caller
// that does not hold the per-thread action lock, honoring stopSessionFn.
func (a *App) stopSession(threadID string) error {
	unlock := a.lockThreadForStop(threadID)
	defer unlock()
	return a.stopSessionLocked(threadID)
}

// stopSessionLocked tears down the thread's provider session for a caller that
// already holds the per-thread action lock, honoring stopSessionFn.
func (a *App) stopSessionLocked(threadID string) error {
	if a.stopSessionFn != nil {
		return a.stopSessionFn(threadID)
	}
	sess, _ := a.sessionManager().take(threadID)
	return a.teardownAndCloseSession(threadID, sess)
}

// stopSessionUnasked tears down the thread's provider session for an
// internal caller that does not hold the per-thread action lock and that
// nobody asked to stop the thread, returning its queue to the composer
// (stopSessionForRestart).
func (a *App) stopSessionUnasked(threadID string) error {
	unlock := a.lockThreadForStop(threadID)
	defer unlock()
	return a.stopSessionForRestart(threadID)
}

// stopSessionForRestart is the stop half of a reconnect. Nobody asked for
// the thread's queue to go, so it returns to the composer, as it does when
// a session dies (teardownAndCloseSessionRestoringQueue). Caller holds the
// thread action lock.
func (a *App) stopSessionForRestart(threadID string) error {
	return a.stopSessionForRestartCtx(context.WithoutCancel(a.lifeCtx()), threadID)
}

func (a *App) stopSessionForRestartCtx(ctx context.Context, threadID string) error {
	if a.stopSessionFn != nil {
		return a.stopSessionFn(threadID)
	}
	sess, _ := a.sessionManager().take(threadID)
	return a.teardownAndCloseSessionRestoringQueueCtx(ctx, threadID, sess)
}

func (a *App) setStartSessionFn(fn func(string) error) {
	if fn == nil {
		a.startSessionFn.Store(nil)
		return
	}
	a.startSessionFn.Store(&fn)
}

func (a *App) loadStartSessionFn() func(string) error {
	if p := a.startSessionFn.Load(); p != nil {
		return *p
	}
	return nil
}
