package app

import (
	"context"
	"log"
	"reflect"
	"sync"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
)

// This file owns applying thread-config changes (model, effort, fast mode,
// runtime mode, context window, ...) to a live provider session.
//
// The old policy was "any session-affecting change kills and respawns the
// provider process", which aborted in-flight turns and reaped backgrounded
// tasks. The current policy:
//
//  1. Live-apply when the provider supports it: Claude via the set_model /
//     set_permission_mode control_requests (verified on claude 2.1.205) plus
//     the /effort and /fast provider-executed commands (verified 2.1.219;
//     confirmed asynchronously, see app_claude_live_config.go), Codex via
//     the per-turn turn/start overrides it re-reads every Send. No process
//     restart, in-flight work untouched.
//  2. Otherwise restart: but never while the thread is busy. A restart
//     kills the working turn AND any live backgrounded tasks, so it is
//     deferred until the thread is fully quiet (no active turn, no queued
//     or in-flight sends, no running background tasks) and then fired by
//     a per-thread watcher.
//
// The reconciler is convergence-based rather than delta-based: it diffs the
// live session's launch options (session.LaunchOptions) against the thread
// row's current options, so stacked changes and changes that landed while a
// restart was pending all settle in one pass.

const (
	// defaultConfigReconnectPollInterval is how often the deferred-restart
	// watcher re-checks a busy thread.
	defaultConfigReconnectPollInterval = time.Second
	// defaultConfigReconnectQuietWindow is the minimum session inactivity
	// before a deferred restart may fire. It closes the gap where a send
	// was just written but the wire hasn't opened the turn yet (triage's
	// ActiveTurn is still nil for a few ms), mirroring the idle reaper's
	// activity-floor technique.
	defaultConfigReconnectQuietWindow = 3 * time.Second
)

func (a *App) configReconnectPollInterval() time.Duration {
	poll, _ := a.sessionManager().runtime.ConfigReconnectOverrides()
	if poll > 0 {
		return poll
	}
	return defaultConfigReconnectPollInterval
}

func (a *App) configReconnectQuietWindow() time.Duration {
	_, quiet := a.sessionManager().runtime.ConfigReconnectOverrides()
	if quiet > 0 {
		return quiet
	}
	return defaultConfigReconnectQuietWindow
}

// reconcileSessionConfig converges the thread's live session (if any) onto
// the thread row's current config: live-apply when possible, deferred
// restart otherwise. Safe to call with or without the per-thread action
// lock held: it never takes it; restarts happen on the watcher goroutine,
// which does. reassertModel is used when the user retries the same selected
// model after a provider fallback; launch options alone cannot see that delta.
func (a *App) reconcileSessionConfig(threadID string, reassertModel bool) {
	if a.liveApplySessionConfig(threadID, reassertModel) {
		return
	}
	a.schedulePendingConfigReconnect(threadID)
}

// liveApplySessionConfig attempts to bring the live session in line with
// the thread row without a restart. Returns true when the session now
// matches the row (or there is no session to reconcile: the next lazy
// start reads the row directly); false when only a restart can converge.
// A change can apply live and still return false: a Codex session missing
// ao-remote-tools the thread may now use (remoteToolsMatchSession), and an
// agy session whose tools are no longer the ones the thread gets
// (agyMCPMatchesSession), converge by a restart once the thread is quiet.
//
// One apply at a time per thread (configApplyLocks): the body is a
// read-modify-write over session.LaunchOptions, and two concurrent reconciles
// would both plan against the same snapshot and both send the same change;
// a duplicate zero-cost command at best, an out-of-order launchOpts
// commit at worst. Serialization also fixes the commit order: whoever
// sends last also commits last.
func (a *App) liveApplySessionConfig(threadID string, reassertModel bool) bool {
	return a.liveApplySessionConfigCtx(a.lifeCtx(), threadID, reassertModel)
}

func (a *App) liveApplySessionConfigCtx(ctx context.Context, threadID string, reassertModel bool) bool {
	unlock, err := a.configApplyLocks().LockCtx(ctx, threadID)
	if err != nil {
		return true
	}
	defer unlock()
	if ctx.Err() != nil || a.shuttingDown.Load() {
		return true
	}
	// A start already in flight read the thread row at some point before
	// this change persisted; wait for it so we diff against the session
	// that actually exists.
	if _, err := a.waitForStartingSessionCtx(ctx, threadID); err != nil {
		// The in-flight start failed (or ctx cancelled on shutdown); there is
		// no session to reconcile and a failed start already surfaced its error.
		return true
	}
	if ctx.Err() != nil || a.shuttingDown.Load() {
		return true
	}
	sess, ok := a.sessionManager().get(threadID)
	if !ok {
		return true
	}

	thread, err := a.store.GetThread(threadID)
	if err != nil {
		log.Printf("thread %s: config reconcile: load thread: %v", threadID, err)
		return true
	}
	// Mirror startSessionNow's sanitize step (without persisting) so the
	// comparison sees the same coerced view a spawn would.
	models := a.poolModels()
	opts, err := a.buildSessionOptions(models, models.sanitizeThreadModelSettings(thread))
	if err != nil {
		log.Printf("thread %s: config reconcile: build options: %v", threadID, err)
		a.emitErrorToThread(threadID, "config change could not be applied: "+err.Error())
		return true
	}

	// Pin the settings-owned axes the session cannot change while it runs
	// (the tool lists, the todo-reminder switch, the settings-level system
	// prompt) to what it launched with, and resolve the Claude thinking and
	// peer-inbox axes. See reconcileSettingsOwnedAxes for the rule and
	// applySettingsOwnedAxes for the spawn half of the pair.
	a.reconcileSettingsOwnedAxes(thread, &opts, sess.LaunchOptions)

	_, fallbackRevision := a.triageRouter().EffectiveModelSnapshot(threadID)
	switch {
	case sess.Claude != nil:
		update, ok := claude.PlanLiveUpdate(sess.LaunchOptions, opts)
		if !ok {
			return false
		}
		if reassertModel {
			update.Model = claude.ConfigFromOptions(opts).Model
		}
		// A session that already answered a live-config command with
		// something other than the expected state change is not asked
		// again: the watcher would otherwise re-send the same command
		// on every poll. See app_claude_live_config.go.
		if a.claudeLiveApplyIsDegraded(sess.Token, update) {
			return false
		}
		// The command-channel axes (effort, fast mode) confirm
		// asynchronously via their EventCommandResult. The preSend hook
		// fires after validation and before any wire write: registration
		// and the optimistic launchOpts write must both precede the send,
		// or a fast confirmation could arrive unmatched; and a fast
		// REJECTION's revert could then be clobbered by the optimistic
		// write, leaving launchOpts claiming a config the session refused
		// (which would also make the restart fallback see "already
		// converged" and skip the restart).
		var unwind func(claude.LiveApplyOutcome)
		applied, err := sess.Claude.ApplyLiveUpdate(a.lifeCtx(), update, func(receipt claude.LiveApplyReceipt) {
			a.registerClaudeLiveConfigApplies(threadID, sess.Token, sess.LaunchOptions, update, receipt)
			a.sessionManager().updateLaunchOpts(threadID, sess.Token, opts)
			unwind = func(applied claude.LiveApplyOutcome) {
				// NOT the pre-apply snapshot: a mid-sequence failure leaves
				// the axes ahead of it genuinely applied on the wire, and
				// the restart that converges the rest is deferred until the
				// thread is quiet. Recording what the session is actually
				// running keeps the live-first retry aimed at the axis that
				// failed instead of re-sending the ones that landed.
				a.rollbackClaudeLiveConfigApplies(threadID, sess.Token,
					claude.CommitLiveUpdate(sess.LaunchOptions, opts, applied), receipt)
			}
		})
		if applied.Model {
			a.clearAppliedModelFallback(threadID, sess.Token, fallbackRevision)
		}
		if err != nil {
			if unwind != nil {
				unwind(applied)
			}
			// ErrLiveUpdateRequiresRestart is the expected "can't do this
			// one live" signal (bypassPermissions escalation, fast-mode
			// enable without the spawn opt-in, /effort or /fast not
			// advertised, transcript pending the resume-at repair);
			// anything else is a wire failure. Either way the restart path
			// is the convergence fallback: surface unexpected failures
			// first.
			if err != claude.ErrLiveUpdateRequiresRestart && !a.shuttingDown.Load() && a.lifeCtx().Err() == nil {
				log.Printf("thread %s: claude live config update failed: %v", threadID, err)
				if doneStore, ok := a.beginActiveStoreRestore(a.lifeCtx(), true); ok {
					a.emitErrorToThread(threadID, "live config change failed, restarting session to apply: "+err.Error())
					doneStore()
				}
			}
			return false
		}
		if update.Model != "" {
			// set_model acked, but its success payload is bare: it does not
			// state the model the CLI resolved, and a family alias can step
			// down to a different concrete model and still answer ok.
			// get_settings is the only channel that does. Read it back off
			// the reconciler's goroutine: the round-trip is out of band and
			// nothing here waits on it.
			token := sess.Token
			a.configReconnectLoops.Go(func() { a.readBackClaudeAppliedModel(threadID, token, update.Model) })
		}
		return true
	case sess.Codex != nil:
		update, ok := codex.PlanLiveUpdate(sess.LaunchOptions, opts)
		if !ok {
			return false
		}
		push := codex.PlanThreadSettingsPush(sess.LaunchOptions, opts)
		push.Model = push.Model || reassertModel
		sess.Codex.ApplyLiveUpdate(update)
		a.pushCodexThreadSettings(threadID, sess.Codex, push)
		if push.Model {
			a.clearAppliedModelFallback(threadID, sess.Token, fallbackRevision)
		}
	case sess.ACP != nil:
		update, ok := acp.PlanLiveUpdate(sess.LaunchOptions, opts)
		if !ok {
			return false
		}
		// Read-only agy sessions run on read-only processes: a change into
		// or out of read-only moves the session, so nothing applies live.
		if agyReadOnlyCrossing(sess.Provider, sess.LaunchOptions.RuntimeMode, opts.RuntimeMode) {
			return false
		}
		if reassertModel {
			update.Model = opts.Model
			update.HasModel = true
		}
		if err := sess.ACP.ApplyLiveUpdate(a.lifeCtx(), update); err != nil {
			if !a.shuttingDown.Load() && a.lifeCtx().Err() == nil {
				log.Printf("thread %s: acp live config update failed: %v", threadID, err)
				if doneStore, ok := a.beginActiveStoreRestore(a.lifeCtx(), true); ok {
					a.emitErrorToThread(threadID, "live config change failed, restarting session to apply: "+err.Error())
					doneStore()
				}
			}
			return false
		}
		if update.HasModel {
			a.clearAppliedModelFallback(threadID, sess.Token, fallbackRevision)
		}
	case sess.ClaudeTUI != nil:
		return reflect.DeepEqual(opts, sess.LaunchOptions)
	default:
		return false
	}

	a.sessionManager().updateLaunchOpts(threadID, sess.Token, opts)
	if provider.CapabilitiesForProvider(sess.Provider).SharesMCPConnections {
		return a.agyMCPMatchesSession(thread, sess, opts.RuntimeMode)
	}
	return a.remoteToolsMatchSession(threadID, sess)
}

// liveClaudeReconcileConcurrency bounds one settings-driven sweep. Each
// per-thread reconcile can block for the full ApplyLiveUpdate control-request
// timeout (10s) against a wedged process, so a sequential sweep over N live
// threads is N × that: long enough for a second save to stack behind the
// first. The bound exists because the opposite extreme is just as bad:
// unbounded fan-out would put one goroutine and one in-flight control request
// on every live Claude process at once.
const liveClaudeReconcileConcurrency = 8

// scheduleLiveClaudeReconcile runs the settings fan-out off the caller's
// goroutine, coalescing saves: while a sweep is in flight, further requests
// set a dirty flag and the running sweep re-runs ONCE when it lands. Two
// properties matter, and coalescing has both: every request is followed by a
// sweep that starts after it (so no save is lost), and N rapid saves cost at
// most 2 sweeps rather than N.
//
// The re-run reads settings fresh, so the coalesced sweep converges to the
// LAST saved value, which is the only value the user is looking at.
func (a *App) scheduleLiveClaudeReconcile() {
	if !a.sessionManager().runtime.BeginLiveClaudeReconcile() {
		return
	}
	if !a.configReconnectLoops.Go(a.runLiveClaudeReconcileSweeps) {
		// Shutdown refused the sweep; clear the in-flight mark it took.
		a.sessionManager().runtime.FinishLiveClaudeReconcileSweep(true)
	}
}

func (a *App) runLiveClaudeReconcileSweeps() {
	for {
		a.reconcileLiveClaudeSessions()
		if a.sessionManager().runtime.FinishLiveClaudeReconcileSweep(a.shuttingDown.Load()) {
			continue
		}
		return
	}
}

// reconcileLiveClaudeSessions converges every live HEADLESS Claude session
// onto the current settings + thread row. The fan-out behind a settings save
// that owns a LIVE session axis (see liveClaudeSettingsAxes).
//
// Per-thread and independent by construction: reconcileSessionConfig takes
// the per-thread config-apply lock itself, so one wedged process delays only
// its own thread. That independence is what lets the sweep run threads
// CONCURRENTLY (bounded by liveClaudeReconcileConcurrency): sequentially, one
// unresponsive process would hold every other thread's settings change behind
// its 10s control-request timeout.
//
// A thread whose delta is not live-appliable arms its deferred-restart
// watcher exactly as any other config change would, which is what makes the
// return to "Claude Code decides" converge at all.
//
// claude-tui is deliberately excluded: it has no live-update surface, so
// reconciling it could only queue a restart for a setting it never received.
//
// A session still STARTING is swept too (threadIDsForProviderOrStarting).
// Its spawn snapshotted Settings before this save landed, and it is not in
// the session map yet: so a sweep over live sessions alone would miss it
// and nothing would reconcile it again for the life of the session. The
// per-thread reconcile waits the start out (waitForStartingSession) and then
// diffs the session that actually registered.
func (a *App) reconcileLiveClaudeSessions() {
	threadIDs := a.sessionManager().threadIDsForProviderOrStarting(string(provider.Claude))
	if len(threadIDs) == 0 {
		return
	}
	slots := make(chan struct{}, liveClaudeReconcileConcurrency)
	var wg sync.WaitGroup
	for _, threadID := range threadIDs {
		if a.shuttingDown.Load() {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			a.reconcileSessionConfigStep(threadID)
		})
	}
	wg.Wait()
}

// reconcileSessionConfigStep is one thread's share of a sweep. The seam
// exists so a test can observe a sweep without standing up a provider
// process; production always runs reconcileSessionConfig.
func (a *App) reconcileSessionConfigStep(threadID string) {
	step := a.sessionManager().runtime.ReconcileSessionConfigStep()
	if step != nil {
		step(threadID)
		return
	}
	a.reconcileSessionConfig(threadID, false)
}

// pushCodexThreadSettings schedules optional provider synchronization. The local
// turn configuration is already updated, so UI writes need not await its response.
func (a *App) pushCodexThreadSettings(threadID string, sess *codex.Session, push codex.ThreadSettingsPush) {
	if sess == nil || push.Empty() || a.threadTurnInFlight(threadID) {
		return
	}
	sess.QueueThreadSettings(push)
}

// threadTurnInFlight reports whether a provider turn is currently running on
// the thread. Narrower than threadConfigBusy on purpose: that one answers
// "would restarting the session destroy live work" (and so also weighs
// background tasks, queued sends, and a quiet window), while this answers
// only "is a turn running right now", which is the sole thing a settings
// push must not land beside.
func (a *App) threadTurnInFlight(threadID string) bool {
	if a.triageRouter() != nil {
		if live := a.triageRouter().LiveStateSnapshotForThread(threadID); live.ActiveTurn != nil {
			return true
		}
	}
	if sess, ok := a.sessionManager().get(threadID); ok && sess.Liveness != nil {
		return sess.Liveness.ActiveTurns.Load() > 0
	}
	return false
}

// schedulePendingConfigReconnect arms the per-thread deferred-restart
// watcher. Idempotent: a second config change while one is pending folds
// into the same watcher, which reconciles against the latest thread row
// when it fires, and again when the change came during that.
func (a *App) schedulePendingConfigReconnect(threadID string) {
	if a.shuttingDown.Load() {
		return
	}
	if !a.sessionManager().runtime.BeginPendingConfigReconnect(threadID) {
		return
	}
	if !a.configReconnectLoops.Go(func() { a.pendingConfigReconnectWatcher(threadID) }) {
		a.clearPendingConfigReconnect(threadID)
	}
}

func (a *App) clearPendingConfigReconnect(threadID string) {
	a.sessionManager().runtime.ClearPendingConfigReconnect(threadID)
}

// pendingConfigReconnectWatcher waits for the thread to go fully quiet and
// then restarts its session so the pending config takes effect. It re-runs
// the live-apply check right before restarting: if the session died and a
// fresh one spawned from the new row (or a newer change became
// live-appliable), the restart is skipped. Messages that wait for the
// restart themselves keep the thread busy, so while it is, the watcher sends
// them once the restart is safe (flushHeldForReplyTools).
func (a *App) pendingConfigReconnectWatcher(threadID string) {
	runtime := a.sessionManager().runtime
	finished := false
	defer func() {
		// Once finished, the mark and the banner are the next watcher's.
		if !finished {
			a.clearContextPending(threadID)
			a.clearPendingConfigReconnect(threadID)
		}
	}()
	ctx := a.lifeCtx()
	// A settings write can arrive after spawn read its options and before
	// registration. Diff the registered session once startup settles.
	if _, err := a.waitForStartingSessionCtx(ctx, threadID); err != nil {
		return // Failed starts report their own errors.
	}
	ticker := time.NewTicker(a.configReconnectPollInterval())
	defer ticker.Stop()
	for {
		if ctx.Err() != nil || a.shuttingDown.Load() {
			return
		}
		runtime.CheckPendingConfigReconnect(threadID)
		// No live session: the next lazy start reads the thread row with
		// the new config. Nothing to restart.
		done := !a.hasActiveSession(threadID)
		switch {
		case done:
		case !a.threadConfigBusy(threadID):
			if a.pendingConfigReconnectLockForTest != nil {
				a.pendingConfigReconnectLockForTest(threadID)
			}
			unlock, err := a.threadLocks().LockCtx(ctx, threadID)
			if err != nil {
				return
			}
			done = ctx.Err() != nil || a.shuttingDown.Load() || a.fireDeferredConfigReconnectLockedCtx(ctx, threadID)
			unlock()
		default:
			a.showContextPending(threadID, !a.threadTurnInFlight(threadID))
			a.flushHeldForReplyTools(threadID)
		}
		if done {
			// Before Finish: after it, the next watcher may show its own.
			a.clearContextPending(threadID)
			finished = !runtime.FinishPendingConfigReconnect(threadID)
		}
		if finished {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// fireDeferredConfigReconnectLocked performs the deferred restart under the
// per-thread action lock (serializing against sends, steers, and other
// thread mutations). Returns false when the thread turned busy again
// between the watcher's check and lock acquisition: the watcher keeps
// waiting.
func (a *App) fireDeferredConfigReconnectLocked(threadID string) bool {
	return a.fireDeferredConfigReconnectLockedCtx(a.lifeCtx(), threadID)
}

func (a *App) fireDeferredConfigReconnectLockedCtx(ctx context.Context, threadID string) bool {
	if ctx.Err() != nil || a.shuttingDown.Load() {
		return true
	}
	if a.threadConfigBusy(threadID) {
		return false
	}
	// The world may have moved while we waited: the session may have been
	// replaced (new launch config already matches) or the remaining delta
	// may have become live-appliable. Re-check before killing anything.
	if a.liveApplySessionConfigCtx(ctx, threadID, a.hasModelFallback(threadID)) {
		return true
	}
	if ctx.Err() != nil || a.shuttingDown.Load() {
		return true
	}
	// Provider I/O above can take seconds. A background notification or turn
	// may have arrived meanwhile without acquiring the thread action lock.
	if a.threadConfigBusy(threadID) {
		return false
	}
	if err := a.startSession(ctx, threadID); err != nil {
		if ctx.Err() != nil || a.shuttingDown.Load() {
			return true
		}
		log.Printf("thread %s: deferred config reconnect failed: %v", threadID, err)
		if doneStore, ok := a.beginActiveStoreRestore(ctx, true); ok {
			a.emitErrorToThread(threadID, "config change failed to apply on session restart: "+err.Error())
			doneStore()
		}
	}
	return true
}

// threadConfigBusy reports whether restarting the thread's session now
// would destroy live work: an active turn, queued or in-flight sends,
// recent wire activity (a just-written send whose turn hasn't opened yet),
// or running backgrounded tasks (a restart reaps their processes).
func (a *App) threadConfigBusy(threadID string) bool {
	if a.triageRouter() != nil {
		live := a.triageRouter().LiveStateSnapshotForThread(threadID)
		if live.ActiveTurn != nil || len(live.QueueItems) > 0 || len(live.FlushedItems) > 0 {
			return true
		}
	}

	if sess, ok := a.sessionManager().get(threadID); ok && sess.Liveness != nil {
		if sess.Liveness.ActiveTurns.Load() > 0 {
			return true
		}
		last := time.Unix(0, sess.Liveness.LastActivityUnixNano.Load())
		if time.Since(last) < a.configReconnectQuietWindow() {
			return true
		}
	}

	running, err := a.hasRunningBackgroundTasks(threadID)
	if err != nil {
		// Can't verify: err on the side of not killing anything.
		log.Printf("thread %s: config reconcile busy check: %v", threadID, err)
		return true
	}
	return running
}

// A fallback does not change the durable selection or launch options. Explicit
// re-selection must therefore reassert the model even when the config diff is
// empty. Keep its projection until an apply succeeds so a deferred retry still
// sees the request; never use session teardown to clear a model override.
func (a *App) hasModelFallback(threadID string) bool {
	model, _ := a.triageRouter().EffectiveModelSnapshot(threadID)
	return model != ""
}

func (a *App) clearAppliedModelFallback(threadID, token string, revision uint64) {
	if a.triageRouter() == nil {
		return
	}
	if current, ok := a.sessionManager().get(threadID); ok && current.Token == token {
		a.triageRouter().ClearEffectiveModelAtRevision(threadID, revision)
	}
}
