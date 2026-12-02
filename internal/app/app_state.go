package app

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	appbrowser "agent-overflow/internal/browser"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/sessionimport"
	"agent-overflow/internal/triage"
)

// The App struct's concern groups.
//
// Most of App's fields are single-owner: 70% are referenced by exactly one
// `app_*.go` besides `app.go` (docs/architecture/root-decomposition.md §(a)).
// Collapsing each such run into a named struct is what lets the struct be read
// as a list of concerns instead of a wall of 200 names, and it makes the cut
// line visible if a concern is ever promoted to its own package.
//
// Rules these groups follow, and any new one must:
//
//   - Plain named struct types stored as NAMED fields (`flushDispatch
//     appFlushDispatchState`), never embedded — an embedded group would promote its
//     field names back onto App and undo the whole point.
//   - A mutex moves into a group only WITH EVERY FIELD IT GUARDS. A group is
//     never a reason to separate a lock from its wards.
//   - Session lifecycle state is owned atomically by
//     `sessionruntime.Manager`; no compatibility session mutex or maps live in
//     these groups. Ambient dependencies (store, settings, configDir, triage,
//     logger, transportServer, telemetry, shuttingDown, ...) stay on App.
//   - Only genuinely single-cluster runs group. A field two clusters touch
//     stays top-level.

// appFlushDispatchState is the queued-message flush concern
// (`app_flush_queue*.go`): the per-thread dispatch batches and the two mutexes
// whose hierarchy RegisterQueueItem documents.
type appFlushDispatchState struct {
	// mu guards the per-thread dispatch bookkeeping below. Triage decides
	// whether a drain is boundary or immediate; App owns the asynchronous
	// provider writes so sequence allocation and Send/Steer locking stay in
	// the same layer.
	mu      sync.Mutex
	queues  map[string][]flushDispatchBatch
	current map[string]flushDispatchBatch
	// dispatching is the not-yet-delivered REMAINDER of the batch a
	// dispatch call is working through, in order. It exists for the wire
	// snapshot (`emitQueueStateChanged` / `GetQueueState`): an item that
	// has left the triage queue but has not reached its `queue_flushed`
	// yet must still read as queued, or a snapshot published in that
	// window (a concurrent RegisterQueueItem raises one) tells the client
	// to drop a message that is in no zone at all. Entries leave it the
	// instant their `queue_flushed` is emitted, so the two events cannot
	// both claim the same message, and on requeue the triage queue has
	// taken the item back before it does.
	//
	// Deliberately NOT `current`: that one is the batch as the worker and
	// a session-death drain see it, the messages it has not finished
	// writing, whose groups leave it as they settle or go back to the queue.
	dispatching   map[string][]triage.QueuedFlushItem
	running       map[string]bool
	inflightItems map[string]int
	// stopped is set by drainFlushDispatch during shutdown; once set,
	// enqueueFlushDispatch refuses new dispatches and releases triage claims
	// so no worker can start after shutdown drains flush dispatch.
	stopped bool
	// dispatchCtx/dispatchCancel bound flush dispatch and stale-handoff workers
	// on thread/mutation lock waits. Cancelled at Shutdown Step 1b (and by
	// drainFlushDispatch) even when appCancel is nil (e.g. unit tests).
	dispatchCtx    context.Context
	dispatchCancel context.CancelFunc
	// restoreCtx/restoreCancel stay alive through Shutdown Steps 4..4a2's
	// restore grace so uncontended restoreUndeliveredSends triggered by closing
	// sessions can persist cancelled direct sends to the composer draft before
	// SQLite closes. Cancelled once the grace expires (with restoreAborted set)
	// so workers parked behind contended locks wake and exit before store.Close().
	restoreCtx     context.Context
	restoreCancel  context.CancelFunc
	restoreAborted atomic.Bool
	// activeStoreWG tracks flush-restore workers and accepted post-send
	// settlements executing SQLite read/write work. drainFlushDispatch and
	// Shutdown Step 9 (via closeStoreRestoreGate) join activeStoreWG before
	// SQLite closes so admitted work never runs against a closed store even
	// when Shutdown's ctx expires.
	activeStoreWG    sync.WaitGroup
	activeStoreCount atomic.Int64
	// storeClosing is set under mu right before Shutdown Step 9 closes SQLite,
	// preventing any post-send settlement from entering activeStoreWG once the
	// final pre-close join has started.
	storeClosing bool
	// testBeforeRestoreDraftRead is an optional test-only hook invoked right
	// before restoreQueuedDraft reads the composer draft from SQLite.
	testBeforeRestoreDraftRead func(threadID string)
	// testBeforeSettleFlushGroup is an optional test-only hook invoked right
	// before settleFlushGroup deletes dispatched durable queue rows from SQLite.
	testBeforeSettleFlushGroup func(threadID string)
	// testOnJoinActiveStoreWait is an optional test-only hook invoked when
	// joinActiveStoreRestores enters its post-deadline wait for active store
	// restores before store.Close().
	testOnJoinActiveStoreWait func()
	// flushUnsettled holds each thread with a `queue_flushed` that no
	// provider:sends_pending frame reading nothing pending has covered yet.
	// publishSendsPending emits that frame for a listed thread even when
	// the published answer did not change.
	flushUnsettled map[string]struct{}
	// wg tracks dispatch workers, stale-handoff restores, and undelivered-send
	// restores. Closed by drainFlushDispatch during shutdown after provider
	// sessions and their event queues drain, before SQLite closes.
	wg workGroup
	// handoffMu serializes RegisterQueueItem's enqueue→flush handoff
	// against pendingFlushWorkCount's read of the queued / in-flight
	// counters. tryFlushQueue deletes a batch from the triage queue before
	// the dispatcher records it as in-flight; in that window the item is
	// invisible to every counter the read consults. Holding this mutex
	// across both the handoff (RegisterQueueItem) and the counter read
	// makes the queued message observable to idle eviction and transfer
	// reservation as either still-queued or already-in-flight, never
	// neither. Deliberately NOT the per-thread action lock: that lock is held
	// for seconds by git / worktree ops, and queueing a message
	// must stay responsive while those run. See RegisterQueueItem for the full
	// lock hierarchy and deadlock-freedom argument.
	handoffMu sync.Mutex
}

// appActiveSendState tracks active provider Send/Steer calls by thread so
// StopSession can cancel ONLY an actively blocked send (and mark that
// thread's session intentionally closing before cancelling) without touching
// unrelated holders of the per-thread action lock.
type appActiveSendState struct {
	mu          sync.Mutex
	nextID      uint64
	cancels     map[string]activeThreadSend
	stopPending map[string]int
}

type activeThreadSend struct {
	id     uint64
	cancel context.CancelFunc
}

// appPRUpdateState is the PR-scope review-pane polling concern
// (`app_forge_review.go`).
type appPRUpdateState struct {
	// pumps index active PR-scope polling by PR key
	// ("<forge>:<namespace>/<repo>:<number>"). Each PR owns ONE
	// low-cadence poller and one change-detection state however many
	// callers watch it, and emits only when the normalized snapshot (or
	// its failure) changes. handles maps each caller's wire-visible
	// SubscribePRUpdates id to its reference on that pump, which is what
	// UnsubscribePRUpdates, SetPRUpdatesActive, and the per-connection
	// cleanup act on. Both maps are guarded by mu; wg tracks pump goroutines
	// so Shutdown drains them before returning. A pump starts from any
	// goroutine (a subscribe, a CI action) while that drain or a test waits,
	// so wg is a workGroup; it is never closed, so Go always starts its
	// member. seq stamps every stored pump
	// state so a subscriber can order the frames it sees against the state
	// its subscribe returned; it is GLOBAL rather than per-pump because a
	// pump can be replaced under its key (a dead pump's successor), and a
	// per-pump counter would restart at zero — letting the dead one's late
	// frames outrank the replacement's fresh state.
	mu        sync.Mutex
	pumps     map[string]*prUpdatePump
	handles   map[string]*prUpdateHandle
	seq       uint64
	wg        workGroup
	interval  time.Duration
	retryBase time.Duration
	// ciLiveInterval, ciFollowInterval and ciLogWaitInterval are the CI
	// phase cadences (see prCIInterval); zero keeps the defaults.
	ciLiveInterval    time.Duration
	ciFollowInterval  time.Duration
	ciLogWaitInterval time.Duration
	fetchFn           func(context.Context, gitops.PRReference) (prUpdateSnapshot, error)
	// ciFetchFn and ciLogStreamFn stand in for the forge in tests, like
	// fetchFn; ciLogStreams overrides the forge's answer when set.
	ciFetchFn     func(ctx context.Context, pr gitops.PRReference, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	ciLogStreamFn func(ctx context.Context, repo gitops.RepoReference, req gitops.CIJobLogRequest, begin func(gitops.CIJobLogStart) (io.Writer, error)) (bool, error)
	ciLogStreams  *bool
	// staggerFn replaces the random delay added to a rate limit's resume
	// time (prUpdateStagger), for tests.
	staggerFn func() time.Duration

	// pipelines index the pipeline pumps (app_pipeline_pump.go) by
	// pipelineKey, and pipelineHandles each SubscribePipeline caller's
	// reference, as pumps and handles do for PRs. pipelineFetchFn stands
	// in for the forge's ReadPipeline in tests.
	pipelines       map[string]*pipelinePump
	pipelineHandles map[string]*pipelineHandle
	pipelineFetchFn func(ctx context.Context, repo gitops.RepoReference, id string, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	// ciActions holds the pipelines a CI action is running on, by
	// ciActionKey (app_ci_actions.go): one at a time per pipeline.
	ciActions map[string]bool

	// list is this backend's PR list pump (app_pr_list.go), nil while no
	// page subscribes, and listHandles its subscribers. The list fetch
	// hooks stand in for the forge in tests.
	list           *prListPump
	listHandles    map[string]*prListHandle
	listProjectsFn func(ctx context.Context) ([]ForgeProject, error)
	listFetchFn    func(ctx context.Context, repo gitops.RepoReference) ([]gitops.PRListRow, error)
	// listGen counts the writers of the PR list's stored copy started (each
	// list pump and the boot prefetch), under mu: the latest owns the copy
	// (commitPRListStore). listStore serializes that copy's writes and
	// prunes with their ownership checks. listStoreHook, for tests, runs at
	// each change's stages: "enter" before listStore is taken, "owned"
	// once the writer is found to own the copy.
	listGen       uint64
	listStore     sync.Mutex
	listStoreHook func(stage string)
}

// appSessionImportState is the session-import concern
// (`app_session_import*.go`): the provider-home scan cache and the single
// in-flight import run.
type appSessionImportState struct {
	// Manager owns the provider-home scan cache and the one active import
	// run. Lazy initialization keeps bare App test fixtures valid.
	once    sync.Once
	manager *sessionimport.Manager
}

// appBrowserState is the provider-neutral arbitrary-web browser concern. The
// MCP listener is cheap and per-session-tokened; Manager owns the engine — the
// launcher-hosted controllers, the in-process views this app's own window
// holds, or the headless Chromium the serve boot asks for — and every page in
// it. A deployment with neither a window nor that request has no engine at
// all, and browser tools are not offered there.
type appBrowserState struct {
	manager *appbrowser.Manager
	mcp     *appbrowser.MCPServer
	// accelerators is the effective bound-chord set a page's native view
	// hands back to AO (spec §7). Read on the UI thread per keypress, so it
	// is a swap, not a keybindings file read; refreshBrowserAccelerators
	// replaces it whenever the keybindings change.
	accelerators atomic.Pointer[keybindings.AcceleratorSet]
	// cdpRelay is the backend end of the Windows launcher's CDP tunnel,
	// handed in by the executable before startup (bootstrap.go) and non-nil
	// only on the WSL deployment. Its presence selects the hosted engine.
	cdpRelay appbrowser.CDPRelay
	// nativeWindow answers the desktop window an in-process browser engine
	// hosts its views inside, or nil where there is no window at all
	// (--connect, harness, tests) — which is what leaves those with no engine
	// and no browser tools. Set once before Start by the desktop entry point.
	nativeWindow func() unsafe.Pointer
	// mockEngine pins the Manager to the fake engine (spec §10). It is one of
	// the mocked-boot isolation pins (bootstrap.go), so the harness and soak
	// render the pane's chrome and host rect with no browser behind them and
	// no display to need.
	mockEngine bool
	// headlessChromium asks for the headless Chromium engine: a browser this
	// process launches, one per workspace, because there is no window to host
	// a view in. Set once before Start by the serve boot alone
	// (UseHeadlessBrowserEngine), and NEVER inferred from nativeWindow being
	// nil — that nil is what every test and every `--connect` backend has.
	headlessChromium bool
	applyMu          sync.Mutex
	// applyWG is the settings applies, which start from any settings save
	// while shutdown or a test waits on them. It is never closed, so Go
	// always starts its member.
	applyWG            workGroup
	settingsGeneration atomic.Uint64
	liveEnabled        atomic.Bool
}

// appTurnObserverState fans provider events out to internal App features after
// triage handling has been attempted.
type appTurnObserverState struct {
	// Each registration lives until its returned unsubscribe function runs.
	// mu is deliberately independent of sessionruntime so callbacks can
	// safely enter other App coordination paths.
	mu       sync.RWMutex
	byThread map[string]map[uint64]turnObserver
	nextID   uint64
}

// appMarkThreadReadState joins the background thread read-state stamps
// (`app_session_bindings.go`).
type appMarkThreadReadState struct {
	// SwitchThread starts one stamp per focus so the RPC the UI blocks on
	// doesn't queue behind the store's single writer connection. Stamps
	// start from any focus while shutdown or a test waits on them; Close is
	// shutdown's refusal, and joins them before the store closes.
	wg workGroup
}

// appMemoryReportsState joins the reads of a thread's memory for its
// warning rows that run off a session start or the provider event worker
// (goMemoryReport), which start while shutdown or a test waits on them.
// Close is shutdown's refusal.
type appMemoryReportsState struct {
	wg workGroup
}

// appAgentNoticeWorkState joins what a notice runs after it is accepted
// (`app_agent_notice.go`).
type appAgentNoticeWorkState struct {
	mu sync.Mutex
	// wg is the work notices start from any goroutine while shutdown, the
	// harness or a test waits on it; Close is shutdown's refusal.
	wg workGroup
	// failing is the threads whose last notice start failed and that have
	// not started since, with when that start was tried. Each holds the
	// start-failure notification. The store keeps the same set
	// (session_start_failures), and boot loads it, so a start after a
	// restart withdraws a notification raised before it.
	failing map[string]time.Time
	// running counts the work in flight, which a test tells apart from the
	// work waiting at a delete's gate (deleteDecisions.waiting).
	running int
}
