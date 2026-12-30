package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"agent-overflow/internal/errorsx"
)

// Shutdown timeouts. Each subsystem gets its own budget so a slow telemetry
// flush can't eat the replay writer's window. The top-level ServiceShutdown
// wrapper does NOT sum these: it calls Shutdown(context.Background()) and
// lets each subsystem enforce its own deadline below. Callers (tests) that
// want a ceiling on total shutdown latency can pass their own ctx.
// defaultSessionShutdownTimeout caps how long Shutdown will wait for every
// provider session and deferred reconnect watcher to close before giving up
// and moving on to the rest of teardown.
const defaultSessionShutdownTimeout = 5 * time.Second

// sessionShutdownTimeout is defaultSessionShutdownTimeout unless a test set
// sessionShutdownTimeoutForTest to drive a timeout path without sleeping.
func (a *App) sessionShutdownTimeout() time.Duration {
	if a.sessionShutdownTimeoutForTest > 0 {
		return a.sessionShutdownTimeoutForTest
	}
	return defaultSessionShutdownTimeout
}

const (
	// reactorDrainTimeout caps how long we wait for in-flight triage
	// Handle calls to return before continuing shutdown. Triage work is
	// short-lived in practice (SQLite writes over the local FS), so 2s is
	// generous; the guard is there to stop a stuck goroutine from
	// blocking user-perceived Quit latency.
	reactorDrainTimeout = 2 * time.Second

	// replayShutdownTimeout bounds the replay manager's queue drain.
	replayShutdownTimeout = 2 * time.Second

	// telemetryShutdownTimeout bounds the OTLP exporter flush. The otel
	// package applies its own internal cap on top of this.
	telemetryShutdownTimeout = 5 * time.Second

	// transportShutdownDrainTimeout caps how long Shutdown waits for the
	// embedded HTTP+WS server to drain in-flight RPCs before continuing
	// with subsystem teardown. Short by design: once subsystems start
	// closing, any RPC still running would observe closed-store errors
	// anyway, so we pay a bounded delay to let the polite ones finish.
	transportShutdownDrainTimeout = 3 * time.Second

	// workflowPauseAllTimeout bounds the graceful-quit pause of active workflow
	// runs. Pausing interrupts each in-flight turn and parks its run
	// `needs-human(paused)`; it deliberately does NOT wait for turns to finish,
	// so the budget only has to cover interrupt + park + SQLite writes. A run
	// that misses the window is not lost: its session dies with the process
	// and the next startup sweep parks it `needs-human(interrupted)`, which
	// resume treats identically. Quit latency is the thing worth protecting.
	workflowPauseAllTimeout = 3 * time.Second
)

// Shutdown tears the App down in a documented order. See the numbered steps
// inline for the rationale. Shutdown is idempotent and safe to call on a
// zero-value App: every guard is nil-safe so tests can wire a subset of
// subsystems without threading nil-checks through the call sites.
//
// Errors from individual subsystems are collected and joined: Shutdown
// never aborts on the first failure because every caller is mid-quit and
// we want every subsystem to flush before the process exits.
//
// `//wails:ignore` keeps this method out of the auto-generated TS bindings.
// Shutdown is a process-local lifecycle hook; the frontend has no business
// calling it.
//
//wails:ignore
func (a *App) Shutdown(ctx context.Context) error {
	a.workAdmission.stopWaiting()
	a.stopRestartUpdate()
	a.stopComputerPairing()
	// A trial's deferred boot steps run on the activation gate's goroutine
	// and use everything below, the transport included. Stop them first: no
	// further step begins, and the one running finishes before anything it
	// uses is torn down.
	a.activation.stop()
	a.stopPeerNotifications()
	// The attached computers' network waits end before the drain, so a call
	// waiting on one (an introduction's redemption or rotation, a pairing's
	// first steps) returns inside it. A person's pairing whose redemption has
	// been sent still finishes (attachedbackends.Manager.BeginClose).
	if a.backends != nil {
		a.backends.BeginClose()
	}
	// Cancel any in-flight release check, release-list lookup, download, or WSL
	// staging copy before draining the transport server so a stalled release
	// feed cannot hold transport.Server.Shutdown open for the full check timeout.
	if a.updater != nil {
		a.updater.CancelActiveOps()
	}
	// Step 0 (pre-shutdown): drain the transport server while every
	// subsystem is still alive. Without this, a webview WS client that
	// fires an RPC during the window between the App's subsystem-close
	// (Step 9 closes SQLite, Step 6 closes terminals, etc) and the
	// post-Run internal/boot call to srv.Shutdown would hit closed subsystems
	// and race teardown. transport.Server.Shutdown is idempotent (stopOnce),
	// so a later boot call lands as a no-op.
	if srv := a.transportServer.Load(); srv != nil {
		drainCtx, cancel := context.WithTimeout(ctx, transportShutdownDrainTimeout)
		// Note: we call this BEFORE flipping shuttingDown so any RPCs
		// already mid-flight finish through the existing handlers; new
		// RPCs that arrive after Shutdown is wired bounce off the
		// rootCtx cancellation that Server.Shutdown triggers.
		if err := srv.Shutdown(drainCtx); err != nil {
			log.Printf("transport: drain on app shutdown: %v", err)
		}
		cancel()
	}

	// Step 1: stop accepting new work. Binding entry points check this
	// atomic on every call, so any concurrent RPC after this line fails
	// fast with ErrShuttingDown instead of starting a session we'd have
	// to tear right back down.
	if !a.shuttingDown.CompareAndSwap(false, true) {
		// Already shut down. Return nil so double-invocation (test
		// harness + Wails both calling us) stays a no-op.
		return nil
	}

	a.withdrawLocalControl()
	a.sshSetup.close()

	var errs []error
	record := func(step string, err error) {
		if a.shutdownInjectErrFn != nil {
			err = a.shutdownInjectErrFn(step, err)
		}
		errs = errorsx.Append(errs, errorsx.WrapLifecycle(step, err))
		if a.shutdownStepFn != nil {
			a.shutdownStepFn(step, err)
		}
	}

	// Step 1a0: stop the self-resume timers before anything else
	// workflow-side. A schedule firing into the pause sweep below would resume
	// a run this shutdown is parking. The schedules are durable, so the next
	// boot re-arms every one of them.
	a.workflowApplication().StopAutoResumes()

	// Step 1a: pause every active workflow run. This runs while provider
	// sessions, the engine's ctx, and SQLite are all still alive, because
	// pausing is real work: it interrupts each in-flight turn, releases the
	// run's resource locks, writes the partial envelope, and parks the run
	// `needs-human(paused)`; a state the next launch resumes from on the same
	// provider session. Doing it after Step 1b (or after Step 4) would leave
	// every active run to the crash sweep instead.
	if a.workflowApplication().Engine() != nil {
		record("pause active workflow runs", a.pauseWorkflowRunsForShutdown())
	}

	// Step 1b: cancel the App-lifetime ctx so fire-and-forget goroutines
	// (rate-limit probe loop, Claude OAuth poller, MCP live-reconcile
	// callbacks) unblock their I/O and exit BEFORE drainTriage runs.
	// Ordering matters: cancelling after the drain would let in-flight
	// goroutines issue triage.Handle calls past the barrier; cancelling
	// here lets them observe ctx.Done() and return without filing more
	// work. Routed through record() so the existing
	// shutdownStepFn/shutdownInjectErrFn hooks observe it: the order
	// test (TestShutdownWalksDocumentedOrder) pins the BEFORE-drainTriage
	// placement. CancelFunc itself can't fail, so the recorded error is
	// always nil in production; shutdownInjectErrFn could synthesise one
	// for aggregation-test purposes. appCancel is nil-safe for tests that
	// construct *App without ServiceStartup.
	record("cancel app context", func() error {
		a.cancelLifeCtx()
		a.cancelFlushDispatch()
		return nil
	}())
	// The boot's unattended loops end with the app context. Joined before
	// the worktree watcher closes, because the watch's first read feeds it,
	// and before the stores close, because each loop reads settings or rows.
	a.unattendedLoops.Close()
	// Join long-lived App background loops (system stats sampler) and the
	// dev-server scan loop before closing preview gateways, provider
	// sessions, or SQLite.
	a.bgLoops.Close()
	a.previewApplication().Stop()
	a.stopThreadAgentActivityTimers()
	// Cancel and join any in-flight app-update download and discard abandoned
	// staging on both desktop and WSL backends.
	if a.updater != nil {
		a.updater.Shutdown()
	}
	a.codexThreadService().Close()
	// MCP OAuth polls, Codex reloads and workspace sign-ins, and thread
	// title generations, end on the app context cancelled above; each
	// writes rows or emits, so they are joined here.
	a.mcpService().Close()
	a.threadTitleApplication().Close()
	// The auto-switch worker switches accounts, reads usage and queues
	// continues into threads; appCtx is cancelled, so it is returning or
	// finishing one bounded step.
	a.accountSwitch().Stop()
	a.transfers.close()
	// The preview listeners come down with the app context, and for the
	// same reason: they are network-facing, and every request they carry
	// is proxied into a dev server owned by a session the steps below are
	// about to close. Recorded only when one was ever built.
	if a.previewGatewayBuilt() {
		record("close preview gateway", a.closePreviewGateway())
	}
	if a.workflowApplication().HasDefinitionsWatcher() {
		record("close workflow definitions watcher", a.workflowApplication().CloseDefinitionsWatcher())
	}
	if a.deviceNameWatcher != nil {
		record("close device name watcher", a.deviceNameWatcher.Close())
	}
	if a.assetLibraryService().Watching() {
		record("close asset library watchers", a.assetLibraryService().Close())
	}
	if a.promptWatcher != nil {
		record("close prompt watcher", a.promptWatcher.Close())
	}
	// Joins the reattach sweeps in flight. They take thread locks with the
	// app context, cancelled above, so a sweep waiting on a lock returns
	// here rather than after the sessions it would restart are gone. Bound the
	// wait by sessionShutdownTimeout so a sweep stuck inside a hung provider
	// Close() cannot hang Shutdown indefinitely.
	if a.worktreeWatch != nil {
		watchCtx, cancelWatch := context.WithTimeout(ctx, a.sessionShutdownTimeout())
		record("close worktree registry watcher", a.closeWorktreeWatch(watchCtx))
		cancelWatch()
	}
	// Review diff pins run git in the background; stop and join them.
	a.reviewDiffService().ClosePins()
	record("stop review diff pins", nil)
	// An open review diff holds a git process and a snapshot directory.
	record("close review diffs", a.reviewDiffService().CloseDiffs())
	// A tool command is stopped with SIGTERM first, so its reaper is joined
	// here: before the engine it reports to closes, and so the process does
	// not outlive the app inside the grace.
	// Starts of elements paired computers sent here are joined before the
	// runner that runs them stops.
	a.stopWorkflowRemoteHosting()
	record("join hosted workflow element starts", nil)
	if runner := a.workflowApplication().Runner(); runner != nil {
		runner.StopTools()
		record("stop workflow tool commands", nil)
		runner.StopRemotes()
		record("join workflow remote dispatch work", nil)
	}
	if a.workflowApplication().Engine() != nil {
		engineErr := a.workflowApplication().CloseEngine()
		// No new lifecycle events can arrive after the engine closes. Let the
		// app-side reaction workers finish before SQLite closes, so a landed
		// branch cannot lose its durable receipt and a composed wake cannot
		// lose its delivery during shutdown.
		record("close workflow engine", engineErr)
	}

	// Step 2: drain the triage reactor. Any Handle() calls currently
	// running (dispatched from provider sessionEventHandlers) get to
	// finish. We use a short timeout so a stuck goroutine can't block
	// the rest of teardown.
	record("drain triage", a.drainTriage(ctx, reactorDrainTimeout))
	// Notification jobs read the thread title out of SQLite, so they drain
	// with the other reactors rather than after the database closes.
	record("drain notifications", a.drainNotifications(ctx, notificationDrainTimeout))
	// Worker prompt deliveries and async question reconciles are fed by
	// triage too, and read SQLite. The queue is closed here: what the
	// session closes below and later events would queue runs nowhere, and
	// the next boot routes the open questions again.
	record("drain worker prompts", a.closeWorkerPrompts(ctx, notificationDrainTimeout))
	// The push fan-out reads registrations out of the same database, so it
	// drains here too: and after the notification queue, because that is
	// what feeds it.
	record("drain push", a.drainPush(ctx, pushDrainTimeout))

	// Step 3: flush observability writers BEFORE closing provider
	// sessions. Provider close events pass through the replay log; if
	// we close the log first we drop the last few frames of every
	// in-flight session. OTEL flush goes here too because traces
	// attached to in-flight turns should land before the sessions
	// holding those turns go away.
	if a.replay != nil {
		replayCtx, cancel := context.WithTimeout(ctx, replayShutdownTimeout)
		record("close replay manager", a.replay.Shutdown(replayCtx))
		cancel()
	}
	if a.telemetry != nil {
		otelCtx, cancel := context.WithTimeout(ctx, telemetryShutdownTimeout)
		record("shutdown telemetry", a.telemetry.Shutdown(otelCtx))
		cancel()
	}

	// Step 3b: stop the idle-session reaper before snapshotting
	// sessions for Step 4. Otherwise the reaper could fire between the
	// snapshot and the close, see entries the snapshot already moved
	// out, and either close nothing (harmless) or (if a fresh entry
	// is racing in) close a session the Shutdown closer doesn't know
	// about. stopIdleSessionReaper is idempotent and blocks until the
	// goroutine returns.
	a.remoteWatchWG.Close()
	// Before the request work is joined: an idle close hands the requests
	// it took back to a settlement goroutine.
	a.stopIdleSessionReaper()
	record("stop idle session reaper", nil)
	// The request sweep writes rows and can queue a wake, so it is joined
	// beside the remote watches and before the store is closed. Closing
	// it refuses the settlements a later session close would start.
	a.ownerUpdates.workers.Close()
	a.threadRequestsWG.Close()
	// After every producer of a notice: a session start a notice began
	// registers its session, and Step 4 must see it to close it.
	a.stopAgentNoticeWork()
	// A memory report writes warning rows, so it is joined before the
	// store is closed; the session starts that begin them are done.
	a.stopMemoryReports()
	// appCtx is cancelled, so a hook folder watch returns at once and leaves
	// its folder to the next boot's sweep; a session stop after a breach
	// ends with its teardown.
	a.stopAgyProcessWork()
	// The project identity refresh writes project rows. appCtx is already
	// cancelled, which kills its git read and stops the pass unrecorded.
	a.projectIdentityWG.Close()
	// The startup probe's retry loop adopts accounts and writes the catalog
	// record; appCtx is cancelled, so it is waking to exit or finishing one
	// bounded probe. Close also refuses a probe a late boot step starts.
	a.startupProbeWG.Close()
	// The usage poll loops, requested readings and trailing gate runs persist
	// readings; appCtx is cancelled, so each is exiting or finishing one probe.
	a.providerLifecycleService().Close()
	// The passive release check emits status frames. It has its own
	// lifetime, which this cancels before joining it.
	a.stopServiceUpdateChecks()
	// The provider update checks and a running update command emit status
	// frames and spawn provider CLIs. Stop cancels the command (SIGTERM)
	// and joins every one.
	a.providerUpdateService().Stop()
	// A permission-mode follow writes the thread row; appCtx is cancelled,
	// so it is returning or finishing one bounded write.
	a.permissionModeFollowWG.Wait()

	// Step 3c: stop the retention TTL sweep. The sweep writes to
	// SQLite (cascading thread deletes) and deletes threads (deleteThreadPaced),
	// which mutates a.sessions via stopSession: running it concurrently
	// with Step 4's snapshotAndClear would race the session map, and
	// running it past Step 9's store close would write to a torn-down
	// store. stopRetentionCleanup is idempotent and blocks until the
	// goroutine returns.
	a.stopRetentionCleanup()
	record("stop retention cleanup", nil)
	// The merged-PR worktree cleanup removes worktrees and stops the
	// sessions in them, so it is joined for the sweep's reasons too.
	a.stopMergedPRCleanup()
	record("stop merged PR worktree cleanup", nil)
	// The boot-time completion of interrupted deletes takes the same
	// path as the sweep, and is joined beside it for the same reasons.
	a.waitPendingThreadDeletes()
	record("stop pending thread deletes", nil)
	// Terminal thread ends delete through the same path and are joined
	// for the same reasons. Stopping them before Step 6 closes the PTYs
	// also keeps a quit from deleting terminal threads; the next boot
	// ends them instead.
	a.stopTerminalThreadEnds()
	record("stop terminal thread ends", nil)

	// Step 3c2: stop the deferred migration run. It writes to SQLite and
	// its auto_vacuum conversion replaces the database file under both
	// pools, so it must be joined before Step 9's store close. The run
	// stops at the next transaction boundary, or interrupts the
	// conversion's snapshot, and the next launch resumes it. Idempotent
	// and blocks until the goroutine returns.
	a.stopDeferredMigrations()
	record("stop deferred migrations", nil)

	// Step 3d: stop the background `git fetch` cadence. Each pass reads
	// the project list from SQLite, so it must be joined before Step 9's
	// store close; it spawns git subprocesses, so leaving it running
	// during teardown would also outlive the window in which their
	// output means anything. Idempotent and blocks until the goroutine
	// returns.
	a.stopBackgroundGitFetch()
	record("stop background git fetch", nil)

	// Step 3e: stop in-flight chat-thread worktree setup runs. Same two
	// reasons as 3d: each run owns a subprocess group whose output stops
	// meaning anything past this point, and settling one writes the thread's
	// durable setup state, so it must join before Step 9's store close.
	// Deliberately leaves those threads' rows at 'running': the recipe was
	// interrupted mid-flight and the worktree's state is genuinely unknown,
	// which is exactly what the next boot's sweep turns into a visible
	// failure. Idempotent and blocks until every goroutine returns.
	a.stopThreadWorktreeSetups()
	record("stop worktree setups", nil)

	// A composer shell command that settles saves its output and writes a
	// message row, so the runs are stopped and joined before the stores
	// close. A stopped run sends nothing.
	a.stopShellCommands()
	record("stop composer shell commands", nil)

	// Step 3f: stop an in-flight session import. It writes threads, items and
	// turns straight into SQLite, so it must join before Step 9's store close.
	// Cancelling mid-session is safe: ImportOne rolls the whole session back,
	// so an interrupted run leaves only the sessions it fully finished; and
	// the dedup set keys on the source session id, so the next scan offers the
	// rest again. Idempotent and blocks until the goroutine returns.
	a.stopSessionImports()
	record("stop session imports", nil)

	// Step 3h: end any provider sign-in still waiting on a person. It holds a
	// provider CLI open and a temporary credential home on disk, and joining
	// here is what removes the home: a login abandoned by process exit leaves
	// one for the next boot's sweep instead. Bounded by the cancelled app
	// context above, which is what each run is already unblocking from.
	if a.providerAccounts != nil {
		a.providerAccounts.ShutdownProviderLogins()
	}
	record("stop provider logins", nil)

	// Step 4: stop deferred config-reconnect watchers (bounded by
	// sessionShutdownTimeout), close the session registry to late registrations
	// while snapshotting active sessions, then close sessions and idle pooled
	// provider connections.
	var sessionErrs []error
	a.configReconnectLoops.Stop()
	// Detached from ctx: these watchers get their whole budget whatever
	// is left of the caller's.
	reconnectCtx, cancelReconnect := context.WithTimeout(context.WithoutCancel(ctx), a.sessionShutdownTimeout())
	if a.configReconnectLoops.WaitContext(reconnectCtx) != nil {
		sessionErrs = append(sessionErrs, fmt.Errorf("config reconnect watchers did not finish within %s", a.sessionShutdownTimeout()))
	}
	cancelReconnect()
	sessions := a.sessionManager().closeAndSnapshot()
	sessionErrs = append(sessionErrs, closeSessionsParallel(a, sessions, a.sessionShutdownTimeout())...)
	if a.sessionRuntime != nil {
		if poolErr := a.sessionRuntime.Connections().CloseAllWithTimeout(a.sessionShutdownTimeout()); poolErr != nil {
			sessionErrs = append(sessionErrs, poolErr)
		}
	}
	record("close provider sessions", errors.Join(sessionErrs...))

	// Step 4a: every provider event already read is handled before the
	// store closes. Each close above drained its own thread; this covers a
	// session that exited on its own and whose final events are still
	// queued (app_provider_event_queue.go).
	record("drain provider events", a.providerEvents.drainAll())

	// Step 4a2: close the flush-dispatch stop gate and join every in-flight
	// flush worker and undelivered-send restore.
	// Placed after Step 4 and Step 4a so turn-boundary events from closing
	// sessions cannot spawn new flush workers after the drain, and before
	// Step 9 closes SQLite.
	record("drain flush dispatch", a.drainFlushDispatch(ctx, reactorDrainTimeout))
	// Fed by triage and the flush dispatcher, both drained above.
	a.stopSendsPending()

	// Step 4b: stop the orphan-reaper sidecar. Sessions whose process exited
	// above each released their group; any whose Close was abandoned
	// on the parallel timeout stay watched and get reaped as we close the
	// control pipe here: exactly what we want for a still-alive straggler.
	// Placed after Step 4 so the sidecar stays armed for the whole
	// session-teardown window. No-op when inactive.
	a.stopOrphanReaper()
	record("stop orphan reaper", nil)

	// Every process a dedicated account hold waits on has ended by now: a
	// registered session's close waited for its process, and stopping the
	// reaper ended every group still watched, among them a process that
	// closed its output, left the registry, and still ran.
	a.sessionAccountHolds.Stop()
	holdsCtx, cancelHolds := context.WithTimeout(context.WithoutCancel(ctx), a.sessionShutdownTimeout())
	holdsErr := a.sessionAccountHolds.WaitContext(holdsCtx)
	cancelHolds()
	if holdsErr != nil {
		holdsErr = fmt.Errorf("a dedicated account hold outlived its process's end: %w", holdsErr)
	}
	record("join dedicated account holds", holdsErr)

	// Step 5b: stop gitwatch subscriptions. Connection-tied subs were
	// already drained at Step 0 (transport drain runs ConnState
	// cleanups via runConnHandler's defer, which call our internal
	// unsubscribeGitWatch). Manager.Close tears down any leftover
	// watchers: primarily the case when shutdown is initiated
	// without an open WS client (tests, headless quit). Pump
	// goroutines exit when their Subscription channels close
	// (Manager.Close blocks on watcher run-loops exiting, which fires
	// broadcastClose, which closes Updates() channels). The pump
	// WaitGroup adds a hard guarantee that no pump can still emit on
	// the wire after this step returns.
	if a.gitWatch != nil {
		a.gitApplication().CloseStatus()
		record("close gitwatch manager", nil)
	}

	a.forgeService().Close()
	record("close PR update subscriptions", nil)
	a.closeBackgroundTaskTailer()
	record("close background task output tails", nil)

	// The forge API transport outlives every caller above: the PR pumps
	// and gitwatch are joined. Close zeroes its tokens and idle
	// connections; it has no failure to report. Only the Core Start built
	// carries one (gitCore).
	if a.git != nil && a.git.ForgeAPI() != nil {
		a.git.ForgeAPI().Close()
		record("close forge API transport", nil)
	}
	// The tracker service closes its clients, which ends their calls in
	// flight, and joins its calls before the store closes.
	if a.trackers != nil {
		a.trackers.Stop()
		record("stop tracker connections", nil)
	}
	// Fed by the tracker service, stopped above; its announces read rows.
	record("drain thread link announces", drainSerialQueue(ctx, &a.threadLinkAnnounces, notificationDrainTimeout))

	// Step 6: close PTYs. Must happen after provider sessions because
	// a provider close might emit terminal output events; terminating
	// the terminal manager first would drop those final frames. Their
	// exits end no terminal thread: Step 3c stopped the ends.
	if a.terminals != nil {
		record("close terminal sessions", a.terminals.Shutdown())
	}
	if a.remoteJobs != nil {
		a.remoteJobs.Close()
		record("close remote commands", nil)
	}
	a.remoteMCP.wg.Close()
	record("close remote MCP server", a.remoteMCPServer().Close())
	// The boot-time thread search index writes FTS rows straight into
	// SQLite, so it joins before Step 9's store close. The build is
	// cancellable and resumable: an interrupted pass leaves its progress
	// row behind and the next boot continues from it.
	a.waitThreadSearchIndex()
	record("stop thread search index", nil)
	record("close thread MCP server", a.threadMCPServer().Close())
	record("close workflow MCP server", a.workflowMCPServer().Close())
	record("close tracker MCP server", a.trackerMCPServer().Close())
	record("close read-only tools MCP server", a.readonlyMCPServer().Close())
	// The recorder writes its open spans; no screen reports after the
	// transport closed, and the tracker tools that read it closed above.
	if a.activity != nil {
		record("close activity recorder", a.activity.Close())
	}
	// A workflow tool call's wait hold releases on the wake queue once its
	// response is written, which can follow the engine's close and the drain
	// there. Closing the server joins those calls, so their wake work is
	// queued by now; it finishes before SQLite closes.
	a.workflowApplication().WaitWake()
	record("drain workflow wakes", nil)
	if a.backends != nil {
		a.backends.WaitOwnDevices()
		// Session renewals write profile files and call the other
		// computers; they stop here, after the last peer caller above.
		a.backends.Close()
		record("stop attached computer renewals", nil)
	}

	a.browser.applyWG.Wait()
	if a.browser.manager != nil {
		record("close built-in browser manager", a.browser.manager.Close())
	}
	if a.browser.mcp != nil {
		record("close built-in browser MCP server", a.browser.mcp.Close())
	}
	// The CDP relay outlives the engine on purpose: the manager's close
	// tears pages down over CDP, and that traffic rides this tunnel.
	// Non-nil (and an io.Closer) only on the WSL deployment.
	if closer, ok := a.browser.cdpRelay.(io.Closer); ok {
		record("close browser pane CDP relay", closer.Close())
	}

	// Step 8: close the provider event logger. After providers are
	// gone, nothing else writes to it: close it before SQLite so its
	// final flush isn't racing any other persistence sink.
	if a.logger != nil {
		record("close logger", a.logger.Close())
	}
	// The engine stopped at step 1b, so nothing is still appending here
	// either.
	if a.engineLogger != nil {
		record("close workflow engine logger", a.engineLogger.Close())
	}

	// Step 8b: final settle-goroutine drain. Provider session close at
	// Step 4 may have emitted session_died / EventTurnComplete events
	// that ran through triage AFTER Step 2's drainTriage barrier. Those
	// post-drain Handle calls can spawn async settle goroutines
	// (settleStreamingTextAsync / settleStreamingThinkingAsync) that
	// would otherwise call into SQLite after Step 9 closes it. The
	// 5-second cap matches the busy_timeout PRAGMA: if a settle is
	// genuinely stuck behind a SQL lock, no amount of extra waiting will
	// help and shutdown should proceed.
	if a.triageRouter() != nil {
		settleCtx, settleCancel := context.WithTimeout(ctx, 5*time.Second)
		drained := make(chan struct{})
		// A root, not joined: a settle stuck past the cap is abandoned so
		// shutdown proceeds, and this waiter with it.
		go func() {
			a.triageRouter().WaitForPendingSettles()
			a.triageRouter().DrainWireItemRefresh()
			close(drained)
		}()
		select {
		case <-drained:
		case <-settleCtx.Done():
			log.Printf("app: drain settles timed out after 5s — proceeding with close")
		}
		settleCancel()
	}
	// Triage has stopped feeding streaming text, so the live highlighter's
	// row goroutines can stop and release their parse trees.
	a.highlightService().Close()
	// Transport, background loops, and sessions have all drained: release
	// initialized caches and stop their lazy expiry timers without invoking
	// sync.Once getters on unused subsystems. Atomic loads synchronize with
	// any HTTP image handler still finishing past the HTTP shutdown timeout.
	if a.workspaceFiles != nil {
		a.workspaceFiles.Close()
	}
	a.reviewDiffService().CloseImages()
	if cache := a.forgeAttachCache.Load(); cache != nil {
		cache.Close()
	}
	if svc := a.localImageService.Load(); svc != nil {
		svc.Close()
	}

	// Step 9: close SQLite last. Close the store-restore/settlement gate and
	// join any admitted post-send settlement or restore before closing SQLite
	// so accepted sends always retire their durable queue rows before close.
	a.closeStoreRestoreGate(ctx)
	if a.store != nil {
		record("close store", a.store.Close())
	}

	return errors.Join(errs...)
}

// drainTriage blocks until every in-flight triage Handle() call returns
// or the timeout fires. Shutdown runs this before flushing observability
// + SQLite so no event is persisted after the store is closed. The
// timeout caps Quit latency: a stuck goroutine can delay the rest of
// teardown by at most `timeout`.
//
// A DeadlineExceeded error is returned rather than swallowed so the
// caller (Shutdown) records it in the step sequence; the rest of
// teardown continues regardless.
func (a *App) drainTriage(ctx context.Context, timeout time.Duration) error {
	if a.triageRouter() == nil {
		return nil
	}
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := a.triageRouter().Wait(drainCtx); err != nil {
		return fmt.Errorf("drain triage (timeout %s): %w", timeout, err)
	}
	return nil
}

// ErrShutdownNotOwned refuses ShutdownBackend on a boot that owns its own
// quit path. Distinct prose rather than a generic failure because the two
// causes are different facts: a desktop shell quits through its window,
// and a backend that should have installed a path and did not is a boot
// wiring bug.
var ErrShutdownNotOwned = errors.New("this backend does not own a shutdown path; quit it through its own shell")

// ShutdownBackend is how the process that SPAWNED this backend asks it to
// stop gracefully: the Windows launcher calls it over its authenticated
// bridge when the window closes, and waits for the backend to disappear
// before falling back to the Job Object.
//
// That fallback is a kill. Without this door every window close took the
// backend down mid-flight: no App.Shutdown, so every in-flight turn was
// settled as interrupted by the NEXT boot's crash sweep, and no store
// close, so the WAL never took its checkpoint. HarnessShutdown is the same
// door for the isolated boots, but it exists only on a receiver the
// harness registers, which is why an ordinary backend had none.
//
// Asynchronous, like HarnessShutdown and for the same reason: the caller
// is waiting on this response over the very transport the shutdown is
// about to drain, so the answer has to be written before the teardown
// starts. The connection's in-flight RPC accounting is what keeps the
// ordering honest: the drain waits for this handler to return.
//
// Scoped host: it ends the process serving this machine's app, and no
// remote session can hold a grant for that.
//
//ao:scope host
//ao:route home
func (a *App) ShutdownBackend() error {
	request := a.backendShutdown
	if request == nil {
		return ErrShutdownNotOwned
	}
	// A root, not joined: it runs the shutdown that would join it.
	go func() {
		if err := request(); err != nil {
			log.Printf("app: authenticated backend shutdown: %v", err)
		}
	}()
	return nil
}

// ServiceShutdown is the Wails v3 lifecycle hook. We keep it as a thin
// wrapper around Shutdown so the Wails runtime drives the same code path
// tests exercise directly. A desktop Start still running is canceled and
// joined first, so Shutdown never tears down beside it.
func (a *App) ServiceShutdown() error {
	a.stopAsyncStart()
	// A root: the Wails hook has no caller context, and each step bounds
	// itself.
	return a.Shutdown(context.Background())
}

// setLifeCtx installs the App-lifetime context and its cancel function.
func (a *App) setLifeCtx(ctx context.Context, cancel context.CancelFunc) {
	a.appCtxMu.Lock()
	a.appCtx = ctx
	a.appCancel = cancel
	a.appCtxMu.Unlock()
}

// ensureLifeCtx installs a cancellable App-lifetime context if none is set.
func (a *App) ensureLifeCtx() {
	a.appCtxMu.Lock()
	if a.appCtx == nil {
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
	}
	a.appCtxMu.Unlock()
}

// cancelLifeCtx cancels the current App-lifetime context, if one was installed.
func (a *App) cancelLifeCtx() {
	a.appCtxMu.RLock()
	cancel := a.appCancel
	a.appCtxMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

// liveCallContext is the context of a live call that may wait: ctx, ended
// after limit at the latest, and with the cause ErrShuttingDown when the
// app shuts down. A call that arrives after the shutdown began gets a
// context that has already ended.
func (a *App) liveCallContext(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	life := a.lifeCtx()
	ctx, end := context.WithCancelCause(ctx)
	stop := context.AfterFunc(life, func() { end(ErrShuttingDown) })
	// AfterFunc runs its function on another goroutine, even at once.
	if life.Err() != nil {
		end(ErrShuttingDown)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	return ctx, func() {
		stop()
		cancel()
		end(nil)
	}
}

// lifeCtx returns the App-lifetime ctx fire-and-forget goroutines should
// derive from. Returns context.Background when appCtx is unset, which
// happens for tests that build *App as a struct literal without calling
// ServiceStartup: they get a never-cancelled ctx (matching the
// pre-appCtx behaviour) instead of a nil-parent panic.
func (a *App) lifeCtx() context.Context {
	a.appCtxMu.RLock()
	ctx := a.appCtx
	a.appCtxMu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}
