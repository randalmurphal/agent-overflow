// Package triage classifies provider events and routes them to the frontend
// (small/inline) or SQLite (heavy payloads like diffs and command output).
package triage

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/usermessage"
	"agent-overflow/internal/workgroup"

	"go.opentelemetry.io/otel/metric"
)

// ErrUnhandledEventKind is returned by Handle when the switch lands in its
// default branch, i.e. a new EventKind was added to the provider package
// without a matching case here. The exhaustiveness test flags this so new
// provider event kinds can't slip through without an explicit routing
// decision.
var ErrUnhandledEventKind = errors.New("triage: unhandled event kind")

// TurnMetrics is the subset of OTel counters the router records. A nil
// instrument records nothing.
type TurnMetrics struct {
	TurnsStarted      metric.Int64Counter
	TurnsCompleted    metric.Int64Counter
	TurnsErrored      metric.Int64Counter
	ItemsPersisted    metric.Int64Counter
	PayloadsPersisted metric.Int64Counter
}

// Router classifies provider events and routes them.
type Router struct {
	store *store.Store
	emit  func(eventchan.Event) // wraps app.emit
	// announcer builds the router's thread:updated row frames
	// (RouterConfig.Announcer).
	announcer *ThreadAnnouncer
	// usageWorkItemResolver attributes phase-thread usage rows to a
	// workflow run at append time. It is the one dependency set on a
	// running router: the workflow engine that owns it starts after the
	// router serves events (SetUsageWorkItemResolver).
	usageEmitMu           sync.Mutex
	usageResolverMu       sync.RWMutex
	usageWorkItemResolver func(threadID string) string
	// generatedImageImporter copies a provider-written image into the
	// thread's attachments (RouterConfig.GeneratedImages).
	generatedImageImporter GeneratedImageImporter
	// promptRouter names the spawner a thread's approval and user-input
	// prompts go to instead of the user (RouterConfig.PromptRoute).
	promptRouter func(threadID string) *provider.PromptRoute
	// promptOccurrences numbers every prompt this router registers
	// (provider.ApprovalRequest.Occurrence), increasing, never reused.
	promptOccurrences atomic.Uint64
	// telemetry is RouterConfig.Telemetry, nil while telemetry is off.
	telemetry *turnTelemetry
	// deferredPersistGate is a test-only hook (same-package tests set it
	// directly) called inside the anchored echo section AFTER the pending
	// entry is popped and BEFORE its row persists: the window
	// NextFlushSequence's anchor exists to close. Nil in production.
	deferredPersistGate func()
	// turnRowWrittenGate is a test-only hook (SetTurnRowWrittenGate)
	// called in handleTurnStart AFTER the turns row is written and
	// BEFORE the open turn is set: the window SampleInterrupt waits
	// out. Read under mu. Nil in production.
	turnRowWrittenGate func(threadID string)
	// scopedWriteGate is a test-only hook (SetScopedWriteGate) called by
	// persistCodexAgentRow right before the store write, so a test can
	// cut the conversation between the router's work and the write. Read
	// under mu. Nil in production.
	scopedWriteGate func(itemID string)
	// interruptWaitHook is a test-only hook (SetInterruptWaitHook) called
	// by SampleInterrupt right before it waits on a turn start in
	// progress (woke false) and right after that start ends, before the
	// state is read again (woke true). Read under mu. Nil in production.
	interruptWaitHook func(threadID string, woke bool)
	// turnSettleGate is a test-only hook (SetTurnSettleGate) called right
	// before settleTurnRow writes a turn's end, after the round is taken:
	// the window in which the turn has ended on the wire and not in the
	// store. Read under mu. Nil in production.
	turnSettleGate func(threadID string)
	// postWriteGate is a test-only hook (same-package tests set it under
	// mu) called by PublishPost after it admitted a post and before it
	// writes it: the window the settlement claim waits out
	// (waitPostsPublishedLocked). Nil in production.
	postWriteGate func(threadID string)
	// postsClaimWaitHook is a test-only hook (same-package tests set it
	// under mu) called, holding mu, each time a settlement claim is about
	// to wait for a post in flight. Nil in production.
	postsClaimWaitHook func(threadID string)
	// postsPublished is broadcast on mu whenever a post admitted into a
	// posts turn is written or has failed (PublishPost).
	postsPublished *sync.Cond
	// postsCallerPlaced is broadcast on mu whenever something an output
	// call waiting to be placed depends on changes
	// (wakePostsCallersLocked).
	postsCallerPlaced *sync.Cond
	// postsCallerWaitHook is a test-only hook (same-package tests set it
	// under mu) called, holding mu, each time an output call is about to
	// wait for the stream to place it. Nil in production.
	postsCallerWaitHook func(threadID string)
	// delays holds the router's debounce and throttle intervals, the
	// production values from NewRouter. A same-package test lengthens
	// one so its timer cannot fire inside a window that asserts what a
	// call emitted or read; the deferred work then runs at the test's
	// explicit flush.
	delays routerDelays
	mu     sync.Mutex
	// threads holds the per-thread correlation state, one entry per
	// thread with a live (or recently torn-down) session. Guarded by
	// r.mu. cleanupThread drops the whole entry, which is what makes the
	// per-thread sweep complete BY CONSTRUCTION: see thread_state.go.
	threads map[string]*threadState
	// identities holds the per-thread state that must SURVIVE cleanup:
	// monotonic epochs/generations and the two per-thread locks. Entries
	// are never deleted. Guarded by identitiesMu, a LEAF lock, because
	// the anchor/drain lookups must run before r.mu is taken (see the
	// lock order on threadIdentity.anchorLock).
	identities   map[string]*threadIdentity
	identitiesMu sync.RWMutex
	// flushStampSeq (guarded by r.mu) gives each stamping
	// MarkFlushSendsInterrupted call a router-unique identity for its
	// interruptMarks entry so overlapping failed interrupts remove only
	// their own mark in any restore order.
	flushStampSeq uint64
	// openAPIRetryCount counts threads whose threadState.openAPIRetryRow is
	// currently true. Checked lock-free on every forward-progress event so
	// the common case (0 open retry rows) skips r.mu completely.
	openAPIRetryCount atomic.Int32
	// unknownSessionStatusLogged throttles the "unknown session-status
	// content" log to one line per distinct value. EventSessionStatus
	// carries provider-specific Content strings ("disconnected",
	// "retrying", "session_state_changed", "error"); the triage router
	// only cares about persistent failures, so unknown values are
	// expected but the first sighting is worth flagging so a new
	// provider subtype doesn't silently disappear.
	unknownSessionStatusLogged map[string]struct{}
	// eventHook is a test-only seam: when set, the Router invokes it for
	// every Handle call AFTER the routing switch runs. Stored atomically
	// so the production path pays only one atomic load with no mutex lock.
	eventHook atomic.Pointer[func(provider.ProviderEvent)]
	// inflight joins the Handle calls in progress. Wait drains it so app
	// shutdown flushes observability and persistence only after every
	// event mid-persist has been written.
	inflight workgroup.Group
	// settleGroup joins every settle goroutine (goSettle). Block-stop and
	// stream-item settles run off the provider read loop so it does not pay
	// the SQLite write mid-turn. It is the shutdown drain (Wait,
	// WaitForPendingSettles), so SQLite is not closed under a settle;
	// in-turn paths wait only on their own thread's settles
	// (threadIdentity.settles).
	settleGroup workgroup.Group
	// refreshGroup joins the armed anchor refresh timers and their running
	// flushes; DrainWireItemRefresh is its drain. wire_items.go says why it
	// is not settleGroup.
	refreshGroup workgroup.Group
	// wireRefresh holds each thread's pending anchor refresh: the rows
	// pushed since the last one and the timer that will run it. Guarded
	// by r.mu. An entry exists only while a refresh is pending, and it is
	// keyed by thread rather than hung off threadState because a thread
	// with no live state still pushes rows (wire_items.go).
	wireRefresh map[string]*wireItemRefresh
	// dispatchFlush is RouterConfig.FlushDispatcher, or what
	// SetFlushDispatcher swapped in. Guarded by r.mu; triage releases r.mu
	// before invoking it (flush_queue.go).
	dispatchFlush FlushDispatcher
	// The app-layer observers and hooks below are set from RouterConfig by
	// NewRouter; their contracts are on its fields. They never change, so
	// they are read without synchronization.
	flushUserTextConfirmed func(threadID string, item store.Item)
	flushSendConsumed      func(threadID string, sends []ConsumedSend)
	sendDelivered          func(threadID string, delivery SendDelivery)
	sendUndelivered        func(threadID string)
	sendsPendingChanged    func(threadID string)
	turnOpening            func(threadID string)
	backgroundWakeChanged  func(threadID string)
	sessionScheduleChanged func(threadID string)
	assistantTextDelta     func(threadID, itemID, parentID, delta string)
	assistantTextEnd       func(threadID, itemID, text string)
	diffPayloadPersisted   func(threadID, payloadID string, previews []string, patch string)
	commandSettled         func(threadID, command string)
	unsavedRows            UnsavedRowObserver
	codeSpanEnricher       func(text string) json.RawMessage
	// turnEndMu orders each write of a turn's end with the report of its
	// outcome to unsavedRows (writeTurnEnd), so the last report is the last
	// write's. Taken only there.
	turnEndMu sync.Mutex
}

// endAssistantText ends a row's observed stream.
func (r *Router) endAssistantText(threadID, itemID, text string) {
	if r.assistantTextEnd != nil {
		r.assistantTextEnd(threadID, itemID, text)
	}
}

// notifyCommandSettled reports a persisted shell command row that has
// reached a terminal status.
func (r *Router) notifyCommandSettled(item store.Item) {
	if r.commandSettled == nil || item.Kind != itemKindToolCall || !store.IsCommandOutputToolName(item.ToolName) {
		return
	}
	switch item.Status {
	case statusCompleted, statusErrored:
	default:
		return
	}
	r.commandSettled(item.ThreadID, CommandFromLaunch(item))
}

// notifyDiffPayloadPersisted forwards a just-persisted diff-bearing
// payload to the observer: the per-file preview patches from meta (the
// exact strings the frontend's diff cards parse and render) plus the
// full unified patch that landed in the payload's data blob. Callers
// must pass complete content, never a streaming delta, whose spans
// would key to text no reader ever holds.
func (r *Router) notifyDiffPayloadPersisted(threadID, payloadID string, meta ToolResultMeta, patch string) {
	if r.diffPayloadPersisted == nil || payloadID == "" {
		return
	}
	var previews []string
	if meta.InlineDiff != nil {
		for _, file := range meta.InlineDiff.Files {
			if file.PreviewPatch != "" {
				previews = append(previews, file.PreviewPatch)
			}
		}
	}
	if len(previews) == 0 && patch == "" {
		return
	}
	r.diffPayloadPersisted(threadID, payloadID, previews, patch)
}

// SetUsageWorkItemResolver wires live workflow thread attribution, or
// clears it with nil. Unlike RouterConfig's dependencies it is set on a
// running router: the workflow engine whose runner owns the bounded
// registration lifecycle starts after triage, and a failed engine start
// clears it. Triage only consults it at the usage-ledger persistence
// boundary.
func (r *Router) SetUsageWorkItemResolver(resolve func(threadID string) string) {
	r.usageResolverMu.Lock()
	r.usageWorkItemResolver = resolve
	r.usageResolverMu.Unlock()
}

// routePrompt answers where a new prompt of threadID goes. Whatever the
// provider's meta carried is replaced, so only the app can route a prompt.
func (r *Router) routePrompt(threadID string) *provider.PromptRoute {
	if r.promptRouter == nil {
		return nil
	}
	return r.promptRouter(threadID)
}

// RouterConfig is everything a Router is built with. A router never
// changes these after NewRouter, so it is wired completely before it
// handles its first event. Every field but Store and Emit is optional; a
// nil one disables what it names.
type RouterConfig struct {
	Store *store.Store
	// Emit publishes the router's events (app.emit's funnel).
	Emit func(eventchan.Event)
	// Announcer builds the router's thread:updated row frames. The App
	// passes the process's shared one, so the router's frames are ordered
	// with everyone else's (see ThreadAnnouncer). Nil gives the router an
	// announcer of its own over Store.
	Announcer *ThreadAnnouncer
	// Telemetry turns on turn spans and counters. Nil leaves them off.
	Telemetry *RouterTelemetry

	// FlushDispatcher is invoked when a thread's flush queue drains
	// (flush_queue.go). Nil keeps queued messages in triage.
	FlushDispatcher FlushDispatcher
	// FlushUserTextConfirmed runs after a flush-queued user_text row is
	// confirmed: by its provider echo (the deferred persist,
	// persistDeferredUserText, and the eager quiet row's stamp,
	// attachProviderItemIDToUserRow, non-interrupt-anchored only) or by
	// the interrupt paths that anchor a row at its final position
	// (PromoteQuietFlushSends, EagerPersistDeferredFlushSends). It is for side effects that need
	// the row at its final position with provider ids stamped, such as
	// message anchor recording. Direct sends never fire it: their anchor
	// is recorded at send time in app_send.go.
	//
	// CONTRACT: it runs outside r.mu but UNDER the thread's flush anchor
	// lock, often on the provider read loop. The in-lock invocation is
	// load-bearing: the anchor it records must exist before the lock
	// releases, or an echo in the gap stamps ids onto an anchor that is
	// not there yet. It must not call back into any Router method (the
	// anchor lock is not reentrant; DrainUnconfirmedFlushItems,
	// PromoteQuietFlushSends and the like would deadlock) and must not
	// block indefinitely. Store and emit work is fine.
	FlushUserTextConfirmed func(threadID string, item store.Item)
	// FlushSendConsumed is told that the provider consumed flush sends,
	// by the row and the send ids each carries: on every confirmation
	// source (confirmConsumedSend), whether or not the row's write then
	// succeeds, and on a queue-boundary merge, for every member it folds
	// into the survivor (foldMergedFlushRows), whether or not they were
	// reported before; never on an interrupt's anchoring. Same calling
	// contract as FlushUserTextConfirmed.
	FlushSendConsumed func(threadID string, sends []ConsumedSend)
	// SendDelivered is told of the delivery of every registered send,
	// direct, steered or queued, at its first delivery signal (Claude's
	// `started` or a confirmation), and which turn it was delivered into
	// (send_delivery.go): once with the turn, or, when the turn has not
	// opened yet, once with AwaitingTurn and again with the turn when it
	// opens. It runs on the provider read loop, at times under the
	// thread's flush anchor lock, so it must not take that lock or wait on
	// the thread's event worker.
	SendDelivered func(threadID string, delivery SendDelivery)
	// SendUndelivered is told that a thread has sends the provider
	// cancelled without running (retireUnrunSend); the app drains them
	// (DrainUndeliveredSends) and returns them to the composer. Called
	// under the thread's flush anchor lock, so it must hand the work off.
	// With none they wait for the session-end drain.
	SendUndelivered func(threadID string)
	// SendsPendingChanged is told that threadID's SendsPending answer may
	// have changed. It runs under r.mu, after the change, so it must not
	// block or call back into the router; reading SendsPending once the
	// lock is free observes the change (sends_pending.go).
	SendsPendingChanged func(threadID string)
	// TurnOpening is told that threadID marked a turn opening
	// (markTurnOpeningLocked), before the turn's row is written. It runs
	// under r.mu, so it must not block or call back into the router.
	TurnOpening func(threadID string)
	// BackgroundWakeChanged is told when a thread's background-completion
	// wake handoff lease arms or expires (background_wake_handoff.go). It runs
	// outside r.mu so the app can bump rest revisions and reassess worker
	// liveness.
	BackgroundWakeChanged func(threadID string)
	// SessionScheduleChanged is told when a thread's in-process session timers
	// change (armed, updated, fired on turn open, lapsed, cleared on session
	// end, or dropped on session replacement). It runs outside r.mu.
	SessionScheduleChanged func(threadID string)

	// AssistantTextDelta and AssistantTextEnd observe a streaming
	// assistant_text row. Delta receives every piece of text the row
	// emits, in order, just before it is emitted (possibly on the provider
	// read loop; it must not block), with the row's parentId (its
	// transcript scope, "" for a root row), so an event it emits reaches
	// clients ahead of the text. End is called when the row leaves
	// streaming: from the settle path with the row's final model text,
	// from an error flip with its text before the stopped or interrupted
	// suffix, and with empty text from a settle that finds no streaming
	// row, which only ends the stream. They back live code highlighting.
	AssistantTextDelta func(threadID, itemID, parentID, delta string)
	AssistantTextEnd   func(threadID, itemID, text string)
	// DiffPayloadPersisted observes a just-persisted diff-bearing payload
	// with COMPLETE content: tool results (persistToolResult and the
	// summary_only to exact upgrade) carry their per-file preview patches
	// plus the full unified patch; diff-kind payload full writes carry the
	// patch alone. payloadID is the persisted payloads row, so the
	// observer can write derived span blobs back against it. It may run
	// on the provider read loop and must not block. It backs highlight
	// span persistence and the remote diff seed push.
	DiffPayloadPersisted func(threadID, payloadID string, previews []string, patch string)
	// CommandSettled observes a shell command's tool_call row persisted
	// in a terminal status, with the command it ran. Every write of such
	// a row reports it, so a row re-persisted after settling reports
	// again. It may run on the provider read loop and must not block.
	CommandSettled func(threadID, command string)
	// UnsavedRows observes error and notification rows the store refused
	// or later saved (unsaved_rows.go). It may run on the provider read
	// loop and must not block.
	UnsavedRows UnsavedRowObserver
	// CodeSpans builds the persisted `codeSpans` meta value for a settled
	// assistant text (code_spans.go).
	CodeSpans func(text string) json.RawMessage
	// GeneratedImages copies a provider-written image into the thread's
	// attachments (codex_generated_image.go); the provider home it reads
	// is an app-layer resolution.
	GeneratedImages GeneratedImageImporter
	// PromptRoute names the spawner a thread's approval and user-input
	// prompts go to instead of the user, stamping a prompt's RoutedTo. It
	// runs on the provider event worker once per prompt and must not block
	// on anything but a store read.
	PromptRoute func(threadID string) *provider.PromptRoute
}

// NewRouter creates a triage router wired with cfg.
func NewRouter(cfg RouterConfig) *Router {
	r := &Router{
		store:                      cfg.Store,
		emit:                       cfg.Emit,
		announcer:                  cfg.Announcer,
		telemetry:                  newTurnTelemetry(cfg.Telemetry),
		dispatchFlush:              cfg.FlushDispatcher,
		flushUserTextConfirmed:     cfg.FlushUserTextConfirmed,
		flushSendConsumed:          cfg.FlushSendConsumed,
		sendDelivered:              cfg.SendDelivered,
		sendUndelivered:            cfg.SendUndelivered,
		sendsPendingChanged:        cfg.SendsPendingChanged,
		turnOpening:                cfg.TurnOpening,
		backgroundWakeChanged:      cfg.BackgroundWakeChanged,
		sessionScheduleChanged:     cfg.SessionScheduleChanged,
		assistantTextDelta:         cfg.AssistantTextDelta,
		assistantTextEnd:           cfg.AssistantTextEnd,
		diffPayloadPersisted:       cfg.DiffPayloadPersisted,
		commandSettled:             cfg.CommandSettled,
		unsavedRows:                cfg.UnsavedRows,
		codeSpanEnricher:           cfg.CodeSpans,
		generatedImageImporter:     cfg.GeneratedImages,
		promptRouter:               cfg.PromptRoute,
		threads:                    make(map[string]*threadState),
		identities:                 make(map[string]*threadIdentity),
		wireRefresh:                make(map[string]*wireItemRefresh),
		unknownSessionStatusLogged: make(map[string]struct{}),
		delays: routerDelays{
			wireRefreshQuiet:      wireRefreshQuiet,
			wireRefreshMaxWait:    wireRefreshMaxWait,
			streamPersist:         streamPersistInterval,
			commandOutputPersist:  commandOutputPersistInterval,
			usageEmit:             usageEmitMinInterval,
			backgroundWakeHandoff: defaultBackgroundWakeHandoffDelay,
		},
	}
	r.postsPublished = sync.NewCond(&r.mu)
	r.postsCallerPlaced = sync.NewCond(&r.mu)
	if r.announcer == nil {
		r.announcer = NewThreadAnnouncer(
			func(threadID string) (store.Thread, error) { return r.store.GetThread(threadID) },
			func(threadID string) (bool, error) { return r.store.ThreadListed(threadID) })
	}
	return r
}

// routerDelays are the intervals of the router's timers: the deferred
// wire refresh (wire_items.go), the stream persistence flush
// (stream_buffers.go) and the usage emit throttle (usage_compaction.go).
type routerDelays struct {
	wireRefreshQuiet      time.Duration
	wireRefreshMaxWait    time.Duration
	streamPersist         time.Duration
	commandOutputPersist  time.Duration
	usageEmit             time.Duration
	backgroundWakeHandoff time.Duration
}

// SetEventHook installs a test-only observer that fires after every
// Handle call. Production code must leave this nil: the hook exists so
// tests can synchronize on the routing pipeline without depending on a
// wire-level emission. Pass nil to clear.
func (r *Router) SetEventHook(hook func(provider.ProviderEvent)) {
	if hook == nil {
		r.eventHook.Store(nil)
		return
	}
	r.eventHook.Store(&hook)
}

// SetScopedWriteGate installs a test-only hook persistCodexAgentRow calls
// right before its store write. Production code must leave this nil. Pass
// nil to clear.
func (r *Router) SetScopedWriteGate(gate func(itemID string)) {
	r.mu.Lock()
	r.scopedWriteGate = gate
	r.mu.Unlock()
}

// SetTurnRowWrittenGate installs a test-only hook that handleTurnStart
// calls between writing the turns row and setting the open turn, so a
// test can hold a turn start in that window. Production code must leave
// this nil. Pass nil to clear.
func (r *Router) SetTurnRowWrittenGate(gate func(threadID string)) {
	r.mu.Lock()
	r.turnRowWrittenGate = gate
	r.mu.Unlock()
}

// SetTurnSettleGate installs a test-only hook called right before
// settleTurnRow writes a turn's end, so a test can hold a completion in the
// window between the round's end and the row's. Production code must leave
// this nil. Pass nil to clear.
func (r *Router) SetTurnSettleGate(gate func(threadID string)) {
	r.mu.Lock()
	r.turnSettleGate = gate
	r.mu.Unlock()
}

// SetPostsCallerWaitHook installs a test-only hook that an output call
// (PublishPost, EndTurnQuiet) calls, holding r.mu, each time it is about
// to wait for the stream to place it. A test makes the call, waits for
// the hook, and only then delivers the frame. Nil in production.
func (r *Router) SetPostsCallerWaitHook(hook func(threadID string)) {
	r.mu.Lock()
	r.postsCallerWaitHook = hook
	r.mu.Unlock()
}

// SetInterruptWaitHook installs a test-only hook that SampleInterrupt
// calls right before it waits on a turn start in progress (woke false)
// and right after that start ends, before it reads the state again
// (woke true). A test can release a held start only once the interrupt
// is waiting on it, and hold the woken interrupt while the event worker
// moves on. Production code must leave this nil. Pass nil to clear.
func (r *Router) SetInterruptWaitHook(hook func(threadID string, woke bool)) {
	r.mu.Lock()
	r.interruptWaitHook = hook
	r.mu.Unlock()
}

// Handle processes a provider event: persists heavy payloads, forwards inline events.
func (r *Router) Handle(evt provider.ProviderEvent) error {
	_, err := r.HandleSessionFrame(evt)
	return err
}

// FrameResult is what the host needs to know about a frame triage handled.
type FrameResult struct {
	// Current reports whether the frame's session still owned the thread
	// once its handling finished.
	Current bool
	// TurnEndDeferred reports a turn end triage deferred: a Claude soft
	// round close of a posts turn that has not resolved its output
	// (deferPostsSoftClose). The turn stays open and its round running,
	// so the host runs none of a turn end's work for it.
	TurnEndDeferred bool
}

// HandleSessionFrame is Handle for a provider frame the host acts on after
// triage (FrameResult). Current reports whether the frame's session still owned the
// thread once its handling finished: false for a frame of a session a
// replacement retired before or while it was handled, which the host must
// not act on either. The writers of process-bound state refuse such a frame
// themselves (frameRetiredLocked); current carries the same answer to the
// host. A stop alone does not retire a session, so a stopped thread's own
// trailing frames still report true, as the host's teardown needs them.
func (r *Router) HandleSessionFrame(evt provider.ProviderEvent) (result FrameResult, err error) {
	defer mustEnter(&r.inflight)()
	// Deferred before the hook so it runs after it: the final check sees
	// every replacement committed while the frame was being handled.
	defer func() {
		result.Current = evt.SessionToken == "" || r.SessionCurrent(evt.ThreadID, evt.SessionToken)
	}()
	defer r.fireEventHook(evt)

	if refusal := r.frameRefusal(evt); refusal != "" {
		// Drop, including EventInit. The readLoop could still be
		// draining in-flight lines after StopSession returned, and a
		// host drain that stalled can leave a dead session's frames
		// queued behind a replacement start; persisting them would
		// pollute the timeline or hand the replacement the dead
		// process's state. Only the host's session-start path
		// (MarkThreadActive) re-admits a thread, and only for the session
		// it names, so no frame can re-admit itself.
		if evt.Kind != provider.EventSessionStatus || evt.Content != "disconnected" {
			log.Printf("triage: dropping %s event for thread %s: %s", evt.Kind, evt.ThreadID, refusal)
		}
		return FrameResult{}, nil
	}
	// A §E6 resume carrier is a LIFECYCLE row, not a transcript root:
	// the agent's own rows stay parented to the original launch across
	// every resumed round (claude-wire.md §E6). This is the chokepoint
	// that makes "a row parented to a carrier" unrepresentable, whatever
	// parser path emitted the event. See transcript_root.go.
	if root := r.carrierRootRewrite(evt.ThreadID, evt.ParentToolUseID); root != "" {
		evt.ParentToolUseID = root
	}
	return result, r.dispatchReportingRefusals(evt, &result)
}

// HandleSynthetic routes a host-synthesized event exactly like Handle
// but bypasses the stopped-thread gate. Host events are not stale wire
// frames from a torn-down subprocess (the gate's target), and several
// fire precisely while the thread is stopped: the send-failure settle
// in app_send.go and reconnect-failure errors via emitErrorToThread.
// Wire events from provider read loops must keep going through Handle.
func (r *Router) HandleSynthetic(evt provider.ProviderEvent) error {
	defer mustEnter(&r.inflight)()
	defer r.fireEventHook(evt)
	return r.dispatchReportingRefusals(evt, nil)
}

// dispatchReportingRefusals routes evt and gives its thread the error row
// of a write the store refused (reportShownHistoryRefusal). result, when
// set, takes what the host needs of the frame (dispatch).
func (r *Router) dispatchReportingRefusals(evt provider.ProviderEvent, result *FrameResult) error {
	err := r.dispatch(evt, result)
	if _, reportErr := r.reportShownHistoryRefusal(evt.ThreadID, err); reportErr != nil {
		err = errors.Join(err, reportErr)
	}
	return err
}

// dispatch routes evt. result, when set, takes what the host needs of the
// frame: a turn end triage deferred.
func (r *Router) dispatch(evt provider.ProviderEvent, result *FrameResult) error {
	// Forward-progress for the api_retry row: any wire event that
	// proves the provider went through with the next API call flips an
	// open retry row from running to completed. The list excludes
	// EventAPIRetry (would close the row it just opened) and
	// EventError (the error closes the turn: the retry row's running
	// state is correct context for the failure that followed). See
	// api_retry.go:maybeMarkAPIRetryCompleted.
	if isAPIRetryForwardProgress(evt.Kind) {
		r.maybeMarkAPIRetryCompleted(evt.ThreadID)
	}
	switch evt.Kind {
	case provider.EventTextDelta:
		return r.handleTextDelta(evt)
	case provider.EventToolStart:
		return r.handleToolStart(evt)
	case provider.EventToolComplete:
		return r.handleToolComplete(evt)
	case provider.EventTurnStart:
		return r.handleTurnStart(evt)
	case provider.EventApprovalRequest:
		return r.handleApprovalRequest(evt)
	case provider.EventApprovalResolved:
		return r.handleApprovalResolved(evt)
	case provider.EventUserInputRequest:
		return r.handleUserInputRequest(evt)
	case provider.EventUserInputResolved:
		return r.handleUserInputResolved(evt)
	case provider.EventCompactBoundary:
		return r.handleCompaction(evt)
	case provider.EventContentBlockStart:
		return r.handleContentBlockStart(evt)
	case provider.EventContentBlockStop:
		if eventParentID(evt) == provider.CompactionReasoningScope {
			return r.settleCompactionReasoning(evt)
		}
		return r.handleContentBlockStop(evt)
	case provider.EventBlocksAbandoned:
		return r.handleBlocksAbandoned(evt)
	case provider.EventSessionStatus:
		return r.handleSessionStatus(evt)
	case provider.EventRateLimits:
		return r.handleRateLimits(evt)
	case provider.EventError:
		return r.handleError(evt)
	case provider.EventTodoUpdate:
		return r.handleTodoUpdate(evt)
	case provider.EventTaskCreate:
		return r.handleTaskCreate(evt)
	case provider.EventTaskUpdate:
		return r.handleTaskUpdate(evt)
	case provider.EventNotification:
		return r.handleTimelineNotification(evt)
	case provider.EventAPIRetry:
		return r.handleAPIRetry(evt)
	case provider.EventUsageProgress:
		return r.handleUsageProgress(evt)
	case provider.EventSubagentUsage:
		return r.handleSubagentUsage(evt)
	case provider.EventTokenUsage:
		return r.handleTokenUsage(evt)
	case provider.EventInit:
		return r.handleInit(evt)
	case provider.EventModelRerouted:
		return r.handleThreadModelUpdate(evt)
	case provider.EventModelFallback:
		return r.handleModelFallback(evt)
	case provider.EventThreadRenamed:
		return r.handleThreadRename(evt)
	case provider.EventTurnComplete:
		deferred, err := r.handleTurnComplete(evt)
		if result != nil {
			result.TurnEndDeferred = deferred
		}
		return err
	case provider.EventBackgroundTaskTerminal:
		if err := r.handleBackgroundTaskTerminal(evt); err != nil {
			return err
		}
		r.maybeFlushQueueAtBoundary(evt.ThreadID, evt.SessionToken)
		return nil
	case provider.EventBackgroundTaskNotification:
		if err := r.handleBackgroundTaskNotification(evt); err != nil {
			return err
		}
		r.maybeFlushQueueAtBoundary(evt.ThreadID, evt.SessionToken)
		return nil
	case provider.EventAgentWakeDropped:
		return r.handleAgentWakeDropped(evt)
	case provider.EventBackgroundTaskStopAcked:
		return r.handleBackgroundTaskStopAcked(evt)
	case provider.EventCompactionStatus:
		return r.handleCompactionStatus(evt)
	case provider.EventSessionWakeup:
		return r.handleSessionWakeup(evt)
	case provider.EventScheduledJobs:
		return r.handleScheduledJobs(evt)
	case provider.EventSubagentNotification:
		return r.handleSubagentNotification(evt)
	case provider.EventSubagentStatus:
		return r.handleSubagentStatus(evt)
	case provider.EventCodexExecResult:
		return r.handleCodexExecResult(evt)
	case provider.EventSubagentProgress:
		return r.handleSubagentProgress(evt)
	case provider.EventSubagentBackgrounded:
		return r.handleSubagentBackgrounded(evt)
	case provider.EventBackgroundTasksChanged:
		return r.handleBackgroundTasksChanged(evt)
	case provider.EventTerminalInteraction:
		return r.handleTerminalInteraction(evt)
	case provider.EventUserText:
		return r.handleUserText(evt)
	case provider.EventCommandLifecycle:
		return r.handleCommandLifecycle(evt)
	case provider.EventCommandsChanged:
		return r.handleCommandsChanged(evt)
	case provider.EventCommandResult:
		return r.handleCommandResult(evt)
	case provider.EventDiff:
		return r.handleDiff(evt)
	case provider.EventCommandOutput:
		return r.handleCommandOutput(evt)
	case provider.EventThinking:
		if eventParentID(evt) == provider.CompactionReasoningScope {
			return r.handleCompactionReasoning(evt)
		}
		return r.handleThinking(evt)
	case provider.EventProposedPlan:
		return r.handleProposedPlan(evt)
	case provider.EventWorkspaceChanged:
		// A provider-initiated workspace move. The tool row is already the
		// timeline record; the thread's workspace columns are owned by the
		// app's worktree transactions (app_worktree_follow.go), which the
		// session event handler dispatches to. Nothing to persist here;
		// the rows that settle from now on were written in the new directory.
		r.followWorkspaceChange(evt)
		return nil
	case provider.EventPermissionModeChanged:
		// The thread's runtime mode is a thread-row column the app owns
		// (app_claude_permission_mode.go), and the app posts the notice
		// row. Nothing to persist here.
		return nil
	case provider.EventAccessBreach:
		// The app reports the breach on the thread and retires the provider
		// process when the session finds it (acp.AccessGuard.Breached,
		// app_agy_read_only.go). Nothing to persist here.
		return nil
	default:
		// No-op: the event has no routing decision. Return the sentinel so
		// the exhaustiveness test in router_test.go can flag the drift.
		return fmt.Errorf("%w: %s", ErrUnhandledEventKind, evt.Kind)
	}
}

// fireEventHook runs the installed test-only observer. Deferred from
// Handle so the hook fires after the routing switch: callers can rely
// on persistence and emissions having completed before the hook runs.
func (r *Router) fireEventHook(evt provider.ProviderEvent) {
	if hook := r.eventHook.Load(); hook != nil {
		(*hook)(evt)
	}
}

// settleBreadth decides how broadly settleStreamingBeforeTimelineBoundary
// settles in-flight streaming when the boundary event is UNSCOPED (scope "").
// A scoped boundary (parent_tool_use_id set) always settles just that scope;
// this choice only changes the unscoped case. Callers must pick deliberately:
// the two semantics are genuinely different, not interchangeable.
type settleBreadth int

const (
	// settleBoundaryScopeOnly settles only the boundary's own scope. An
	// unscoped main-loop tool start runs in PARALLEL with a backgrounded
	// subagent's stream: settling the whole turn would chop the subagent's
	// live text mid-stream and fragment its message into separate rows. Tool
	// starts use this (TestSubagentTextSurvivesMainLoopToolStart).
	settleBoundaryScopeOnly settleBreadth = iota
	// settleAllScopesIfUnscoped settles every scope's streaming at the turn
	// when the boundary is UNSCOPED (a scoped boundary still settles just its
	// own scope: breadth only changes the unscoped case). An unscoped error is
	// a turn-wide row that DELIBERATELY splits scoped subagent text around it
	// (TestUnscopedErrorSplitsScopedAssistantTextAroundVisibleErrorRow). The
	// error uses this breadth because it applies to the entire turn.
	settleAllScopesIfUnscoped
)

// settleStreamingBeforeTimelineBoundary settles in-flight streaming
// text/thinking at a provider boundary, such as a Claude tool start or error.
// A scoped boundary settles just its own scope; an unscoped boundary settles
// per breadth (see settleBreadth). settleStreamingScope resolves the scope's
// turn: turnIndexForScope falls through to the current turn for scope "".
// Settling every scope unconditionally is reserved for handleTurnComplete,
// where the turn is actually ending.
func (r *Router) settleStreamingBeforeTimelineBoundary(evt provider.ProviderEvent, boundary string, breadth settleBreadth) {
	if !r.hasActiveStreamingItem(evt.ThreadID) {
		return
	}
	scope := eventParentID(evt)
	if scope == "" && breadth == settleAllScopesIfUnscoped {
		turnIndex, err := r.currentTurnIndex(evt.ThreadID)
		if err != nil {
			log.Printf("triage: settle streaming before %s: %v", boundary, err)
			return
		}
		if err := r.settleTurnStreaming(evt.ThreadID, turnIndex, statusCompleted, nil); err != nil {
			r.providerWriteFailed(evt.ThreadID, "settle streaming before "+boundary, err)
		}
		return
	}
	if err := r.settleStreamingScope(evt.ThreadID, scope); err != nil {
		r.providerWriteFailed(evt.ThreadID, "settle streaming before "+boundary, err)
	}
}

// handleToolStart handles a tool start, then places the output call it
// names, by whichever path the start left: on the path that writes the
// call's tool row, a post that answers the call sorts below that row, and
// a start that failed before or at the write does not leave the call
// waiting for a row that will not come. A meta-update-only start names no
// output tool, so it places nothing.
func (r *Router) handleToolStart(evt provider.ProviderEvent) error {
	err := r.writeToolStart(evt)
	r.notePostsToolUse(evt)
	return err
}

func (r *Router) writeToolStart(evt provider.ProviderEvent) error {
	if isToolStartMetaUpdateOnly(evt.Meta) {
		_, err := r.persistToolCallLaunch(evt)
		return err
	}
	var err error
	evt, err = r.snapshotCodexWaitStartReceivers(evt)
	if err != nil {
		return err
	}
	if r.hasActiveStreamingItem(evt.ThreadID) {
		codexThread, err := r.isCodexThread(evt.ThreadID)
		if err != nil {
			return err
		}
		// Codex item completion, not concurrent runtime activity, ends its streams.
		if !codexThread {
			r.settleStreamingBeforeTimelineBoundary(evt, "tool start", settleBoundaryScopeOnly)
		}
	}
	if r.observeCodexToolStart(evt) {
		return r.emitInline(evt)
	}
	// Preserve wire order: if earlier same-scope rows (such as background
	// completion siblings) were deferred behind the stream just settled
	// above or are mid-drain, wait for pending settles and exhaust ready
	// same-scope retries before allocating this launch's item_index.
	if scope := eventParentID(evt); r.hasQueuedOrDrainingInterruptItemsForScope(evt.ThreadID, scope) {
		r.waitThreadSettles(evt.ThreadID)
		r.drainScopeBeforeDirectPersist(evt.ThreadID, scope)
	}
	// Lifecycle row first so the file-change / command-mutation helpers
	// below find an existing item to attach their rich payload onto via
	// UpsertItem, otherwise they'd race to AppendItem with the same
	// evt.ItemID and trip the UNIQUE id constraint. The launch row is
	// carried to them rather than read again.
	launch, err := r.persistToolCallLaunch(evt)
	if err != nil {
		return err
	}
	// Completed history is immutable: a duplicate EventToolStart for an
	// already-settled row must not overwrite its file-change diff payload,
	// summary, or timestamp, nor stage a fresh command inline diff.
	if launch.alreadySettled {
		return r.emitInline(evt)
	}
	if _, _, err := r.persistFileChangeToolResult(evt, launch.item, launch.found); err != nil {
		return err
	}
	if err := r.capturePendingCommandInlineDiff(evt); err != nil {
		return err
	}
	return r.emitInline(evt)
}

func (r *Router) handleToolComplete(evt provider.ProviderEvent) error {
	itemID := eventItemID(evt)
	// Streamed command output may still sit in the persistence buffer.
	// Flush it before completion runs: persistToolCallCompletion rebuilds
	// command_output meta from the cumulative payload, and a buffered
	// tail flushing after that rebuild would clobber the converged meta
	// with delta-derived jitter (and the rebuild would miss the tail).
	// Normally a no-op (Codex ships the aggregated-output Replace right
	// before completion, which discards the buffer) this covers
	// completions whose aggregatedOutput is absent.
	if itemID != "" {
		if err := r.flushAndDropStreamingItem(evt.ThreadID, itemID); err != nil {
			return fmt.Errorf("flush streamed output before completion %s: %w", itemID, err)
		}
	}
	if handled, err := r.observeCodexUnifiedExecComplete(evt); handled || err != nil {
		if handled && err == nil {
			r.maybeFlushQueueAtBoundary(evt.ThreadID, evt.SessionToken)
		}
		return err
	}
	// The launch row is read once here and carried: the result helpers
	// return it as they leave it, and the completion settles that row.
	var launch store.Item
	launchFound := false
	if itemID != "" {
		var err error
		launch, launchFound, err = r.store.GetThreadItemForWrite(evt.ThreadID, itemID)
		if err != nil {
			return fmt.Errorf("tool completion lookup %s: %w", itemID, err)
		}
	}
	// Same ordering rationale as handleToolStart: keep the lifecycle row
	// authoritative on id ownership, let the rich-payload helpers update
	// it in place, then flip status last so the final summary reflects
	// any payload-derived label (e.g. file-change preview) rather than
	// the generic "Bash: ls" we wrote at start.
	launch, launchFound, err := r.persistFileChangeToolResult(evt, launch, launchFound)
	if err != nil {
		return err
	}
	launch, launchFound, err = r.persistCommandInlineDiffToolResult(evt, launch, launchFound)
	if err != nil {
		return err
	}
	if err := r.persistToolCallCompletion(evt, launch, launchFound); err != nil {
		return err
	}
	// The picture Codex's image-generation tool just saved becomes its own
	// top-level assistant row, written after the tool row it follows so
	// provider order is preserved. A no-op for every other tool.
	if err := r.persistCodexGeneratedImage(evt); err != nil {
		return err
	}
	// Codex background projector handles persisted spawn_agent / wait_agent
	// completion state. Unified exec completion is handled above by
	// observeCodexUnifiedExecComplete because those commands are transient
	// tray state, not persisted launch rows.
	if err := r.observeCodexToolComplete(evt); err != nil {
		return err
	}
	r.maybeFlushQueueAtBoundary(evt.ThreadID, evt.SessionToken)
	return r.emitInline(evt)
}

// handleInit reacts to a wire `system/init` envelope (Claude only: Codex
// has no equivalent). The init announces the CLI acting on new input: a
// CLI turn's start, or, after the model's message ended while the CLI
// withholds its `result` behind a running local_agent, a new invocation in
// the same CLI turn. Each is a logical turn of its own
// (docs/architecture/turn-lifecycle.md §Turns the provider starts):
//
//  1. **AO send**: a pending send that has not opened a turn yet is the
//     message this turn was started for. handleTurnStart opens it at the
//     send's dispatcher-stamped index and claims the entry (OpenedTurn)
//     without consuming it; its confirmation pops it. A self-wake that
//     races a send already on stdin takes the send's turn (§Stdin race).
//
//  2. **Provider-started turn**: no AO message started it; the CLI woke
//     itself (a background-task notification, a scheduled wakeup) or a
//     peer session's message started it. openProviderStartedTurn opens a
//     new logical turn.
//
//  3. **No turn**: an init while a round is open (a repeated init), an
//     AO internal command (`/effort`, `/fast`, `/rename`), or an idle
//     session attaching. Nothing opens.
func (r *Router) handleInit(evt provider.ProviderEvent) error {
	var info provider.SessionInfo
	if evt.Meta != nil {
		if json.Unmarshal(evt.Meta, &info) == nil {
			if info.SessionID != "" {
				r.notePostsRoot(evt, info.SessionID)
				changed, err := r.store.UpdateSessionRef(evt.ThreadID, info.SessionID)
				if err != nil {
					log.Printf("triage: update session ref: %v", err)
				} else if changed {
					// This write is the only place a thread gains its resume
					// cursor during a session, and the sidebar's fork
					// affordance gates on it: without a push, a thread
					// created mid-run never shows Fork until the next full
					// thread-list load.
					r.emitThreadPatch(evt.ThreadID, ThreadUpdateEvent{SessionRef: &info.SessionID})
				}
			}
			// `system/init` is the only fast-mode report a thread gets
			// before its first turn ends, and the one that reflects a
			// fresh session's spawn flags after a resume.
			r.emitFastModeState(evt.ThreadID, info.FastMode)
			// Same shape for the command list: init restates the whole set
			// at every session / resume boundary, and it is the only
			// discovery surface carrying MCP prompt commands. Emitted only
			// when the envelope carried one: see provider_commands.go.
			r.emitSessionSlashCommands(evt.ThreadID, info.SlashCommands)
		}
	}

	// An AO internal command's turn is AO's bookkeeping: it opens no turn
	// and claims no message waiting for one.
	if info.TurnOpener == provider.TurnOpenerInternalCommand {
		return nil
	}
	unlock := r.LockTurnAllocation(evt.ThreadID)
	defer unlock()
	if _, ok := r.turnOpeningPendingSend(evt.ThreadID); ok {
		return r.handleTurnStart(evt)
	}
	if r.openRoundID(evt.ThreadID) != "" {
		return nil
	}
	if info.TurnOpener == provider.TurnOpenerCommand {
		return r.openProviderStartedTurn(evt)
	}
	// No message opened it. Background work does not survive a CLI
	// restart, so a self-wake follows a turn this session settled.
	// Otherwise the session is attaching.
	if !r.sessionSettledATurn(evt.ThreadID) {
		return nil
	}
	return r.openProviderStartedTurn(evt)
}

// handleParentContentResume keeps a turn and a round under every parent
// message. After a soft round close, before the CLI turn's result, the
// model is continuing its turn (a ToolSearch or ExitPlanMode
// continuation): the turn reopens (reopenSoftClosedTurn). Parent content
// after a result with no init, which the CLI does not send, opens the
// turn of a pending send waiting for one, as an init would, or else a
// turn of its own, rather than writing into a settled one. Subagent content never reaches
// here (handleContentBlockStart gates on the parent scope), so a subagent
// that outlives its parent's soft close streams without re-arming the
// parent's round.
func (r *Router) handleParentContentResume(evt provider.ProviderEvent) error {
	if _, open := r.openTurnIndex(evt.ThreadID); open {
		return nil
	}
	unlock := r.LockTurnAllocation(evt.ThreadID)
	defer unlock()
	if reopened, err := r.reopenSoftClosedTurn(evt); reopened || err != nil {
		return err
	}
	if _, ok := r.turnOpeningPendingSend(evt.ThreadID); ok {
		return r.handleTurnStart(evt)
	}
	if !r.sessionSettledATurn(evt.ThreadID) {
		return nil
	}
	return r.openProviderStartedTurn(evt)
}

// openProviderStartedTurn opens a logical turn for a CLI turn no pending AO
// send started. It takes the next index past every persisted turn and row.
// Opening is handleTurnStart's: a turns row, the open-turn state with fresh
// counters, the turn span, a round and `provider:turn_started`. No-op while
// a round is open. The caller holds the turn allocation lock and found no
// pending send waiting for a turn, so no send holds or is choosing the
// index.
func (r *Router) openProviderStartedTurn(evt provider.ProviderEvent) error {
	if r.openRoundID(evt.ThreadID) != "" {
		return nil
	}
	return r.startTurn(evt, func() (int, error) {
		turnIndex, err := r.store.NextTurnIndex(evt.ThreadID)
		if err != nil {
			return 0, fmt.Errorf("provider-started turn index: %w", err)
		}
		return turnIndex, nil
	})
}

// LockTurnAllocation holds threadID's turn allocation lock and returns its
// release. Choosing a new turn's index and making it visible to the next
// chooser (a turns row, a persisted user row, a registered pending send)
// happen under it: on the App's send paths, and here when a system/init
// or parent content decides what turn opens. So a send never takes an
// index a provider-started turn already took, and a provider-started turn
// never starts while a send that will claim it is being placed. Hold it
// only across store writes and router calls, never across anything that
// waits for the thread's provider event worker.
func (r *Router) LockTurnAllocation(threadID string) func() {
	mu := &r.identity(threadID).allocLock
	mu.Lock()
	return mu.Unlock
}

// sessionSettledATurn reports whether the live session has settled a turn.
// MarkThreadActive clears the settlement state for a new session.
func (r *Router) sessionSettledATurn(threadID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	return st != nil && len(st.settledTurns) > 0
}

func (r *Router) handleThreadModelUpdate(evt provider.ProviderEvent) error {
	if evt.Content == "" {
		return nil
	}
	if err := r.store.UpdateModel(evt.ThreadID, evt.Content); err != nil {
		return fmt.Errorf("update thread model: %w", err)
	}
	r.emitThreadPatch(evt.ThreadID, ThreadUpdateEvent{Model: &evt.Content})
	return nil
}

func (r *Router) handleThreadRename(evt provider.ProviderEvent) error {
	if evt.Content == "" {
		return nil
	}
	// An assistant's title is its name, which only the user renames.
	renamed, err := r.store.UpdateProviderTitle(evt.ThreadID, evt.Content)
	if err != nil {
		return fmt.Errorf("update thread title: %w", err)
	}
	if !renamed {
		return nil
	}
	r.emitThreadPatch(evt.ThreadID, ThreadUpdateEvent{Title: &evt.Content})
	return nil
}

// handleTokenUsage accepts provider-normalized context-window snapshots only.
// Per-turn token/cost accounting lives on turn-complete metadata; summing those
// totals here would over-count multi-call turns and subagent work.
//
// Subagent-emitted token usage (ParentToolUseID set) is dropped: subagent
// context tracking is private to the subagent; surfacing it on the parent
// meter would conflate two unrelated context windows. Mirrors the Claude
// pattern in `internal/provider/claude/parse_assistant.go:appendContextUsageEvent`.
// The provider parser already filters child-thread tokenUsage notifications;
// this is defense-in-depth for any future regression in the classifier.
func (r *Router) handleTokenUsage(evt provider.ProviderEvent) error {
	if strings.TrimSpace(evt.ParentToolUseID) != "" {
		return nil
	}
	window, ok := decodeContextWindow(evt.Meta)
	if !ok {
		return nil
	}
	return r.persistAndEmitContextWindow(evt.ThreadID, window)
}

// handleRateLimits folds EventRateLimits onto the provider:usage channel so
// the context-meter popover can surface rate-limit state alongside token
// usage (chat-rewrite spec, Channels section). The snapshot lives in the
// event Meta; a missing / malformed snapshot is tolerated (the frontend
// just renders nothing for the rate-limits row).
func (r *Router) handleRateLimits(evt provider.ProviderEvent) error {
	usage := provider.UsageEvent{
		Action:   "rate_limits",
		ThreadID: evt.ThreadID,
	}
	if len(evt.Meta) > 0 {
		var snap provider.RateLimitsSnapshot
		if err := json.Unmarshal(evt.Meta, &snap); err != nil {
			log.Printf("triage: unmarshal rate limits: %v", err)
		} else {
			usage.RateLimits = &snap
		}
	}
	r.emit(provider.UsageChannel.With(usage))
	return nil
}

func (r *Router) handleError(evt provider.ProviderEvent) error {
	if failedID := failedProviderItemID(evt.Meta); failedID != "" {
		if err := r.RetireFailedPendingSendByProviderItemID(evt.ThreadID, failedID); err != nil {
			log.Printf("triage: retire failed pending send %s/%s: %v", evt.ThreadID, failedID, err)
		}
	}
	now := eventTimestampMillis(evt)
	// A subagent's error lands on its LAUNCH's turn (invariant 10), which
	// is the thread's current turn while the agent streams live but not
	// when its transcript is replayed after the turn moved on.
	turnIndex, err := r.turnIndexForEvent(evt)
	if err != nil {
		turnIndex, err = r.store.LiveTurnIndex(evt.ThreadID)
		if err != nil {
			turnIndex = 0
		}
	}

	fatal := isFatalProviderError(evt.Meta)

	// Fatal ordering, per chat-rewrite spec §"Live provider-crash flip":
	//   1. flip every streaming/running item in the active turn → errored
	//   2. create the error row
	//   3. drain the turn's queued rows as errored (drainTurnQueue; a
	//      background task's outcome row keeps the outcome it reported)
	//   4. synthesize EventTurnComplete with TruncatedTurnCompleteMeta if no wire
	//      TurnComplete is expected (subprocess exit case), not needed
	//      for a fatal EventError on an otherwise-alive session.
	//
	// The order matters for the frontend: by the time the error row
	// emits, every streaming/running item is already visibly flipped
	// to errored, so no "still-streaming text next to an error item"
	// visual state appears in the timeline.
	//
	// A failed flip still writes the error row, or reports it unsaved: on
	// a full disk the flip is the first write to fail, and the error the
	// provider reported is what the user needs to see.
	scope := strings.TrimSpace(evt.ParentToolUseID)
	summary := stringsx.FirstNonEmptyTrimmed(evt.Content, "Provider error")
	if fatal {
		if err := r.markTurnItemsErrored(evt.ThreadID, turnIndex, now); err != nil {
			return errors.Join(err, r.persistProviderErrorItem(evt.ThreadID, turnIndex, summary, evt.Meta, scope, eventParentID(evt), now))
		}
	} else if r.hasActiveStreamingItem(evt.ThreadID) {
		r.settleStreamingBeforeTimelineBoundary(evt, "error item", settleAllScopesIfUnscoped)
	}

	if err := r.persistProviderErrorItem(evt.ThreadID, turnIndex, summary, evt.Meta, scope, eventParentID(evt), now); err != nil {
		return err
	}

	if fatal {
		if err := r.finishFatalProviderError(evt.ThreadID, now, summary, evt.Meta); err != nil {
			return err
		}
	}

	return nil
}

func failedProviderItemID(meta json.RawMessage) string {
	if len(meta) == 0 {
		return ""
	}
	var m struct {
		FailedProviderItemID string `json:"failed_provider_item_id"`
	}
	if json.Unmarshal(meta, &m) != nil {
		return ""
	}
	return strings.TrimSpace(m.FailedProviderItemID)
}

// persistProviderErrorItem builds and persists a system error item
// through the shared per-turn error-id counter and the same
// already-persisted dedup handleError applies, so error rows from any
// source (wire EventError, orphan error results in handleTurnComplete)
// slot together without id collisions or duplicate rows.
//
// `assistant.error` from Claude carries the SDK enum on `meta.error`
// (rate_limit, authentication_failed, ...). Those persist as
// `api_error` kind so the frontend can render the actionable copy /
// link branch by enum (Add credits, Run /login, ...). Generic provider
// errors stay as the `error` kind. scope/parentID attribute subagent
// errors; pass "" for thread-level ones.
func (r *Router) persistProviderErrorItem(threadID string, turnIndex int, summary string, meta json.RawMessage, scope, parentID string, now int64) error {
	// Provider error strings are unbounded boundary input (wire
	// ErrorMessage / EventError content can carry whole stack traces);
	// items.summary is a preview surface shipped with every thread
	// emit. Clamp before the dedup probe so a re-fired long error
	// compares equal to its already-clamped row.
	summary = ClampErrorSummary(summary)
	itemKind := ItemKindError
	itemMeta := ""
	if enum := APIErrorEnum(meta); enum != "" {
		itemKind = itemKindAPIError
		itemMeta = string(meta)
	}
	if r.hasMatchingErrorItem(threadID, turnIndex, itemKind, summary, parentID) {
		return nil
	}
	itemID, release, idErr := r.reserveErrorItemID(threadID, turnIndex, scope)
	defer release()
	errorItem := store.Item{
		ID:        itemID,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		Kind:      itemKind,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   summary,
		Meta:      itemMeta,
		ParentID:  parentID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if idErr != nil {
		r.reportUnsavedRow(errorItem, idErr)
		return idErr
	}
	return r.persistItem(errorItem, nil)
}

// maxErrorSummaryRunes bounds persisted error summaries. 1000 runes
// keeps any realistic CLI diagnostic intact while capping pathological
// payloads (full stack traces, embedded request bodies) that would
// otherwise ride along on every thread-list emit.
const maxErrorSummaryRunes = 1000

// ClampErrorSummary truncates at a rune boundary with an ellipsis so a
// multi-byte character is never split mid-sequence. Byte length bounds
// rune count, so the common short summary returns without allocating.
func ClampErrorSummary(summary string) string {
	if len(summary) <= maxErrorSummaryRunes {
		return summary
	}
	runes := []rune(summary)
	if len(runes) <= maxErrorSummaryRunes {
		return summary
	}
	return string(runes[:maxErrorSummaryRunes-1]) + "…"
}

func (r *Router) finishFatalProviderError(threadID string, now int64, summary string, meta json.RawMessage) error {
	// A failed ownership read leaves every stream and queued row to the
	// turn, as before agents outlived turns, and is reported.
	agentScopes, scopeErr := r.agentOwnedOpenScopes(threadID)
	if err := r.drainTurnQueue(threadID, agentScopes, true); err != nil {
		return errors.Join(scopeErr, err)
	}
	r.clearOpenTurn(threadID, agentScopes)
	r.finishTurnSpan(threadID, providerErrorTurnOutcome(summary))

	// Synthesize a truncated TurnComplete only when no wire
	// TurnComplete is expected downstream. `meta.expect_turn_complete`
	// opts in to "the subprocess is still alive, a real wire
	// TurnComplete will still arrive": the common case for a fatal
	// EventError that represents a mid-turn refusal. Absent that
	// opt-in we assume the subprocess exited (stdout EOF, crash)
	// and emit the synthetic TurnComplete so the frontend working
	// indicator flips off even without a wire event.
	if !fatalExpectsWireTurnComplete(meta) {
		if err := r.synthesizeTruncatedTurnComplete(threadID, now); err != nil {
			return errors.Join(scopeErr, err)
		}
	}
	return scopeErr
}

// APIErrorEnum extracts the Claude `assistant.error` enum string from
// an EventError's Meta. The enum is the wire-typed signal that this
// error came from the SDK's documented closed set (rate_limit,
// authentication_failed, billing_error, ...) and warrants the
// `api_error` row kind. An empty return means the error came from a
// generic source (read-loop EOF, Codex willRetry:false) and should
// persist as the catch-all `error` kind.
func APIErrorEnum(meta json.RawMessage) string {
	if len(meta) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(meta, &m) != nil {
		return ""
	}
	enum, _ := m["api_error_enum"].(string)
	if enum = strings.TrimSpace(enum); enum != "" {
		return enum
	}

	enum, _ = m["error"].(string)
	enum = strings.TrimSpace(enum)
	if enum == "" || !isLegacyAssistantErrorMeta(m, enum) {
		return ""
	}
	return enum
}

func isLegacyAssistantErrorMeta(meta map[string]any, enum string) bool {
	// Backwards-compatible with older live Claude assistant.error events:
	// they carried the enum in meta.error and were tagged as expecting a
	// real result envelope. Codex fatal notifications also used
	// meta.error for raw human text, but do not carry this opt-in.
	expectTurnComplete, _ := meta["expect_turn_complete"].(bool)
	return expectTurnComplete && isLegacyAssistantErrorEnum(enum)
}

func isLegacyAssistantErrorEnum(enum string) bool {
	switch enum {
	case "authentication_failed",
		"billing_error",
		"rate_limit",
		"invalid_request",
		"server_error",
		"unknown",
		"max_output_tokens":
		return true
	default:
		return false
	}
}

func (r *Router) hasMatchingErrorItem(threadID string, turnIndex int, kind string, summary string, parentID string) bool {
	found, err := r.store.HasMatchingSystemItem(threadID, turnIndex, kind, parentID, summary)
	if err != nil {
		log.Printf("triage: matching error row duplicate check: %v", err)
		return false
	}
	return found
}

// fatalExpectsWireTurnComplete reports whether a fatal error carries
// the opt-in `expect_turn_complete: true` flag, signalling that the
// provider process is still alive and a real TurnComplete will follow.
// When absent (the common case: subprocess exit, stream EOF), the
// router synthesizes a TurnComplete with TruncatedTurnCompleteMeta so the frontend
// working indicator flips off without needing the wire event.
func fatalExpectsWireTurnComplete(meta json.RawMessage) bool {
	if len(meta) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(meta, &m) != nil {
		return false
	}
	v, _ := m["expect_turn_complete"].(bool)
	return v
}

// synthesizeTruncatedTurnComplete emits a synthetic
// EventTurnComplete with TruncatedTurnCompleteMeta onto the routing pipeline so the
// frontend observes the turn's termination even when no wire
// TurnComplete arrives (subprocess exit, stream EOF). The synthetic
// event reuses the turn-complete handler's idempotent plumbing: it
// closes the span, clears the open turn, and emits any final
// thread-updated the UI needs to settle state. The handler reads the
// turn it should close from the router's openTurns map, so callers do
// not pass a turnIndex; if no turn is open the handler is a no-op.
//
// Dispatched through the handler directly (not through Handle) to
// avoid re-entering routing-layer guards such as the stopped-thread
// marker check: the fatal path has already committed to closing the
// turn. The test-only event hook is fired manually so synthesis
// observers still see the event.
func (r *Router) synthesizeTruncatedTurnComplete(threadID string, now int64) error {
	synth := provider.ProviderEvent{
		Kind:         provider.EventTurnComplete,
		ThreadID:     threadID,
		TurnComplete: &provider.TruncatedTurnCompleteMeta{Synthetic: true},
		Timestamp:    time.UnixMilli(now),
	}
	_, err := r.handleTurnComplete(synth)
	r.fireEventHook(synth)
	return err
}

// emitInline is a no-op kept as an explicit marker at handler exit for
// events that triage routes through typed channels instead of a generic
// provider-event passthrough. The router exposes an eventHook observer (see
// SetEventHook) for tests that need to synchronize on the routing
// pipeline; wire-level passthroughs are intentionally absent so the
// frontend can rely on a single typed contract per channel.
func (r *Router) emitInline(evt provider.ProviderEvent) error {
	_ = evt
	return nil
}

// handleSubagentNotification routes Codex `<subagent_notification>` tags.
// The Codex background projector uses the signal to stamp terminal child
// state and, when every child for a spawn_agent launch is terminal,
// synthesize the transcript `tool_completion` sibling (via
// maybeDeferOrPersist, same stream-safety as the unifiedExec path). The
// raw notification is not forwarded to the frontend: the sibling row
// upsert is the only UI-visible consequence.
//
// See docs/architecture/turn-lifecycle.md.
func (r *Router) handleSubagentNotification(evt provider.ProviderEvent) error {
	return r.observeCodexSubagentNotification(evt)
}

// A thread Codex unloaded ended its commands. A queued message that waited
// on the last of them is rechecked once the agent's own status is settled;
// a status that ended no command is no boundary.
func (r *Router) handleSubagentStatus(evt provider.ProviderEvent) error {
	signal := decodeCodexSubagentSignalMeta(evt.Meta)
	endedCommands := strings.TrimSpace(signal.Status) == "notLoaded" &&
		r.endCodexAgentCommands(evt.ThreadID, evt.SessionToken, strings.TrimSpace(signal.AgentPath))
	if err := r.observeCodexSubagentStatus(evt); err != nil {
		return err
	}
	if endedCommands {
		r.maybeFlushQueueAtBoundary(evt.ThreadID, evt.SessionToken)
	}
	return nil
}

// ThreadUpdateEvent is the wire shape for thread:updated. Every persisted
// thread-row mutation broadcasts one, so a second attached client converges
// on the change without a refresh; a write that changed nothing broadcasts
// nothing.
//
// Action names what the receiver must do with the row, not which RPC ran,
// because membership of the active sidebar is not derivable from the row
// alone (listing also depends on whether the thread has items or draft
// content, which only the backend knows; store.sidebarListedClause):
//
//   - "full"     the row's current state: converge a row the client already
//     has. Says nothing about membership, so a client that does
//     not have the row ignores it. A row whose placement is owned
//     has no sidebar row, so a client drops it from its sidebar
//     and keeps any pane that shows it.
//   - "patch"    changed fields only, keyed by ID.
//   - "listed"   the row belongs in the active sidebar now: insert it if
//     absent (creation of a listed row, fork, terminal start, unarchive,
//     the first item, draft content or worktree of a never-sent thread,
//     and a placement or group move that gives an owned thread a row).
//     An owned row is still kept out of the sidebar.
//   - "unlisted" the row has left the active sidebar but still exists
//     (archive). Carries the row so open panes converge too, then close.
//   - "emptied"  a never-sent thread lost what listed it (its draft text,
//     its worktree). It leaves the sidebar; panes showing it keep it.
//   - "deleted"  the row is gone from SQLite. ID only; one per row of a
//     deleted tree, children included.
type ThreadUpdateEvent struct {
	Action     string        `json:"action"`
	Thread     *store.Thread `json:"thread,omitempty"`
	ID         string        `json:"id,omitempty"`
	Title      *string       `json:"title,omitempty"`
	Model      *string       `json:"model,omitempty"`
	SessionRef *string       `json:"sessionRef,omitempty"`
	// UpdatedAt carries a sidebar-activity bump, and ONLY the one an
	// activity-counting user_text persist produced, never a turn
	// completion or an approval request, which reach the client on their
	// own channels. It is the one patch field a receiver applies without a
	// cached row: the bump lands in the per-thread live-activity box, not
	// in the row array (see eventsThreadRows.syncThreadActivity).
	UpdatedAt *int64 `json:"updatedAt,omitempty"`
	// HandOffTo, on the frame of an assistant's old thread, names the thread
	// New Thread, Same Assistant replaced it with: a client moves what showed
	// the old thread there, whether the frame unlists the row (archived, as
	// the handoff leaves it) or is `full` (unarchived since). Any other
	// unlisting closes it.
	HandOffTo string `json:"handOffTo,omitempty"`
}

// The Action vocabulary, spelled once so an emit site cannot invent a value
// the frontend's applier does not handle.
const (
	ThreadActionFull     = "full"
	ThreadActionPatch    = "patch"
	ThreadActionListed   = "listed"
	ThreadActionUnlisted = "unlisted"
	ThreadActionEmptied  = "emptied"
	ThreadActionDeleted  = "deleted"
)

// emitThreadPatch announces fields of a write already committed, through
// the process's one ThreadAnnouncer so it is ordered with every row frame.
func (r *Router) emitThreadPatch(threadID string, patch ThreadUpdateEvent) {
	r.announcer.AnnouncePatch(r.emit, threadID, patch)
}

// emitThreadRow announces the thread's row as a `full` frame, through the
// process's one ThreadAnnouncer.
//
// It exists because `threadColumns` computes derived sidebar state
// (hasActionableProposedPlan, hasIncompleteTurn, hasFailedTurn) that a turn can change
// from inside triage, and `provider:item_event` is narrowed to the threads
// a connection is watching, so a client with no pane on this thread would
// otherwise never learn the plan is sitting there.
//
// The projection's subqueries make this heavier than emitThreadPatch's
// field patch, which is why it is reserved for settle-frequency moments (a
// plan landing) and never called per streaming chunk.
func (r *Router) emitThreadRow(threadID string) {
	if r.store == nil || threadID == "" {
		return
	}
	r.announcer.Announce(r.emit, ThreadActionFull, threadID)
}

// ThreadErrorNoticeEvent announces that a row of kind `error` was
// persisted and emitted for a thread. The prose is on the item itself,
// which the panes that want it already receive. ErrorAt is the row's
// stored created_at, the time the thread's newest_turn_error_at takes from
// it: a client lights Failed with it, so a read that clears the pill can
// carry a time that covers the error.
type ThreadErrorNoticeEvent struct {
	ThreadID string `json:"threadId"`
	ItemID   string `json:"itemId"`
	ErrorAt  int64  `json:"errorAt,omitempty"`
}

// emitErrorNotice fires the wildcard companion to an emitted `error`
// upsert, so the sidebar's Failed pill reaches threads this client is not
// watching. Called from the ONE persist funnel that carries error rows:
// every no-turn_completed error class (non-fatal wire errors, orphan error
// results, ambiguous-turn-start timeout, flush-dispatch failure, steer
// failure) reaches the store through PersistItem.
//
// Two exclusions are behavior, not omission:
//
//   - `api_error` rows do NOT notify. The pill has always matched kind
//     `error` alone; `api_error` renders its own actionable copy in the
//     transcript (Add credits, Run /login) and never coloured the sidebar.
//   - Quiet persists do not notify, for the same reason they emit no item
//     upsert: the row is reserving a timeline position, not reporting.
func (r *Router) emitErrorNotice(item store.Item) {
	if item.Kind != ItemKindError || item.ThreadID == "" {
		return
	}
	r.emit(ThreadErrorNoticeChannel.With(ThreadErrorNoticeEvent{
		ThreadID: item.ThreadID,
		ItemID:   item.ID,
		ErrorAt:  item.CreatedAt,
	}))
}

// bumpThreadActivity is the single chokepoint for advancing
// threads.updated_at at the three sidebar-bump boundaries (user_text
// persist, turn settle, approval / user-input request). Logs and
// continues on error: the underlying turn/approval/persist write
// already succeeded; sidebar ordering is best-effort. The nil-store
// short-circuit supports tests that construct a Router with no store
// (e.g. interactive_requests_test.go).
//
// The user_text boundary goes through bumpThreadActivityForUserText,
// which adds the wire announcement; turn settle and approval / user-input
// call this one directly because their own channels already carry it.
func (r *Router) bumpThreadActivity(threadID string, at int64, reason string) {
	if r.store == nil || threadID == "" {
		return
	}
	if err := r.store.MarkThreadActivity(threadID, at); err != nil {
		log.Printf("triage: mark thread activity on %s for %s: %v", reason, threadID, err)
	}
}

// bumpThreadActivityForUserText is the user_text half of that chokepoint:
// the bump plus the `thread:updated` patch that tells the sidebar about it.
//
// The patch is tied to the BUMP rather than added inside bumpThreadActivity
// because the other two bump boundaries already announce themselves:
// `provider:turn_completed` and the approval / user-input request channels
// are wildcard, and their handlers do the same sidebar reordering. Only the
// user_text bump had no carrier of its own: it rode `countsAsActivity` on
// the item upsert, which a client that is not watching this thread no
// longer receives.
//
// Failures do not suppress the patch. `MarkThreadActivity` is best-effort
// (log and continue), and the item upsert is emitted regardless, so
// suppressing here would leave the sidebar quiet on exactly the write that
// went wrong.
func (r *Router) bumpThreadActivityForUserText(threadID string, at int64) {
	if threadID == "" {
		return
	}
	r.bumpThreadActivity(threadID, at, "user_text persist")
	r.emitThreadPatch(threadID, ThreadUpdateEvent{UpdatedAt: &at})
}

func userTextCountsAsThreadActivity(item store.Item) bool {
	if item.Kind != itemKindUserText {
		return false
	}
	if item.ParentID != "" {
		return false
	}
	if strings.TrimSpace(item.Meta) == "" {
		return true
	}
	var meta struct {
		itemmeta.WireOnlyFields
		usermessage.Meta
	}
	if err := json.Unmarshal([]byte(item.Meta), &meta); err != nil {
		return true
	}
	// A loop's or watch's wake, or a one-shot reminder's, is not the
	// thread's activity either: a turn it starts moves the thread when it
	// ends, unless it ends quiet.
	return !meta.WireOnly && !usermessage.AllScheduled(usermessage.MemberSendIDs(meta.Meta))
}

func (r *Router) persistItem(item store.Item, payload *store.Payload) error {
	_, err := r.persistItemWithEmit(item, payload, nil, true)
	return err
}

func (r *Router) persistItemQuiet(item store.Item, payload *store.Payload) error {
	_, err := r.persistItemWithEmit(item, payload, nil, false)
	return err
}

// persistItemQuietReturning persists without emitting and returns the stored
// row, which carries store-assigned fields (notably item_index from
// nextItemIndexTx). Callers that need to emit a tailored upsert, e.g. a
// streaming row whose first chunk ships as a delta rather than being baked
// into the creation summary: must emit THIS, not the hand-built pre-persist
// struct, or the emitted row would carry item_index 0 and mis-sort.
func (r *Router) persistItemQuietReturning(item store.Item, payload *store.Payload) (store.Item, error) {
	return r.persistItemWithEmit(item, payload, nil, false)
}

// persistItemWithInputPayload is the two-payload variant of persistItem used
// by the tool-call lifecycle when applyToolMetaRule has promoted heavy
// inputs out of items.meta into a sibling tool_call_input payload row.
// resultPayload and inputPayload may each be nil independently.
func (r *Router) persistItemWithInputPayload(item store.Item, resultPayload, inputPayload *store.Payload) error {
	_, err := r.persistItemWithEmit(item, resultPayload, inputPayload, true)
	return err
}

func (r *Router) persistItemWithEmit(item store.Item, payload *store.Payload, inputPayload *store.Payload, emit bool) (store.Item, error) {
	countsAsActivity := userTextCountsAsThreadActivity(item)

	// parent_id invariant (spec invariant 7): items.parent_id must point
	// to an existing tool_call row. Drop invalid / cyclic refs here rather
	// than rejecting the whole persistence: a dangling parent would only
	// hide the row from the UI, not corrupt the thread.
	if item.ParentID != "" {
		if dropped, reason := r.shouldDropParentID(item.ThreadID, item.ID, item.ParentID); dropped {
			log.Printf("triage: dropping parent_id %q on item %s: %s", item.ParentID, item.ID, reason)
			item.ParentID = ""
		}
	}

	r.markPostsRow(&item)

	// Codex spawn events and completed executions cannot acquire later data,
	// including when duplicate completions arrive through the deferred queue.
	write := r.store.UpsertItemWithInputPayload
	if item.ToolName == "collab_agent" && (item.Kind == itemKindToolCall || item.Kind == itemKindBackgroundDone) {
		write = r.store.UpsertUnsettledItem
	}
	var persisted store.Item
	err := r.withSubagentCard(item.ThreadID, item.ParentID, func(card *store.SubagentCard) error {
		item.SubagentCard = card
		var err error
		persisted, err = write(item, payload, inputPayload)
		return err
	})
	if err != nil {
		r.reportUnsavedRow(item, err)
		return store.Item{}, err
	}
	r.afterItemPersisted(persisted, payload, inputPayload, countsAsActivity, emit)
	return persisted, nil
}

// persistCodexAgentRow appends a Codex agent's command or stdin interaction
// row only while its agent's row is in history, in the agent's turn
// (store.AppendCodexAgentRow); an agent a conversation cut removed, or a row
// the store refuses (store.ErrItemNotAppended), writes nothing, which is
// logged. Each caller writes its row once under a fresh id: the command's
// completion takes the command's tracker before it writes, and the
// interaction reserves its id (reserveItemID). These are the rows that can
// still arrive from a Codex agent that finished before an in-place revert
// cut its spawn: the revert gate counts a running agent and kills it with
// consent, but not a finished agent's terminal.
func (r *Router) persistCodexAgentRow(row store.CodexAgentRow) (persisted store.Item, written bool, err error) {
	err = r.withSubagentCard(row.ThreadID, row.ParentID, func(card *store.SubagentCard) error {
		row.Card = card
		r.mu.Lock()
		gate := r.scopedWriteGate
		r.mu.Unlock()
		if gate != nil {
			gate(row.ID)
		}
		var err error
		persisted, written, err = r.store.AppendCodexAgentRow(row)
		return err
	})
	if errors.Is(err, store.ErrItemNotAppended) {
		log.Printf("triage: refusing %s on thread %s: %v", row.ID, row.ThreadID, err)
		return store.Item{}, false, nil
	}
	if err != nil {
		return store.Item{}, false, err
	}
	if !written {
		log.Printf("triage: dropping %s on thread %s: scope %s is no longer in history", row.ID, row.ThreadID, row.ParentID)
		return store.Item{}, false, nil
	}
	var payload *store.Payload
	if row.Output != nil {
		payload = &store.Payload{ID: persisted.PayloadID, Kind: "command_output"}
	}
	r.afterItemPersisted(persisted, payload, nil, false, true)
	return persisted, true, nil
}

// afterItemPersisted runs what every saved row owes once it is written: the
// saved-row report, link and command bookkeeping, the activity bump, the
// upsert emission, and the metrics.
func (r *Router) afterItemPersisted(persisted store.Item, payload, inputPayload *store.Payload, countsAsActivity, emit bool) {
	r.reportSavedRow(persisted)
	r.noteToolCallLink(persisted)
	r.notifyCommandSettled(persisted)
	r.countCodexExecutionToolCall(persisted)
	// Bump sidebar activity only for user-authored user_text rows.
	// Provider-injected wire-only context and subagent-internal prompts
	// are timeline history, not activity that should reshuffle the
	// sidebar.
	if countsAsActivity {
		r.bumpThreadActivityForUserText(persisted.ThreadID, persisted.UpdatedAt)
	}
	if emit {
		r.emitItemUpsert(persisted)
		r.emitErrorNotice(persisted)
	}
	r.telemetry.itemPersisted(persisted.Kind)
	if payload != nil {
		r.telemetry.payloadPersisted(payload.Kind)
	}
	if inputPayload != nil {
		r.telemetry.payloadPersisted(inputPayload.Kind)
	}
}

// persistItemWithPayloadAppend is persistItemWithEmit's sibling for the
// streaming linked-append path: the payload chunk append and the item
// upsert land in one store transaction (store.UpsertItemWithPayloadAppend)
// instead of two. Same parent_id guard, activity bump, emission, and
// metrics as persistItemWithEmit; no PayloadsPersisted increment because
// the append branch has never counted one (the payload row already
// existed).
func (r *Router) persistItemWithPayloadAppend(item store.Item, payloadID string, delta []byte, payloadMeta string, emit bool) error {
	countsAsActivity := userTextCountsAsThreadActivity(item)

	if item.ParentID != "" {
		if dropped, reason := r.shouldDropParentID(item.ThreadID, item.ID, item.ParentID); dropped {
			log.Printf("triage: dropping parent_id %q on item %s: %s", item.ParentID, item.ID, reason)
			item.ParentID = ""
		}
	}
	r.markPostsRow(&item)

	var persisted store.Item
	err := r.withSubagentCard(item.ThreadID, item.ParentID, func(card *store.SubagentCard) error {
		item.SubagentCard = card
		var err error
		persisted, err = r.store.UpsertItemWithPayloadAppend(item, payloadID, delta, payloadMeta, item.UpdatedAt)
		return err
	})
	if err != nil {
		return err
	}
	r.noteToolCallLink(persisted)
	r.notifyCommandSettled(persisted)
	r.countCodexExecutionToolCall(persisted)
	if countsAsActivity {
		r.bumpThreadActivityForUserText(persisted.ThreadID, persisted.UpdatedAt)
	}
	if emit {
		r.emitItemUpsert(persisted)
	}
	r.telemetry.itemPersisted(persisted.Kind)
	return nil
}

// PersistItem is the public chokepoint for non-provider callers that
// need the same UpsertItem-then-emit semantics the router uses
// internally (user-typed messages, send-failure errors). Routing every
// persistence through this guarantees parent_id validation, emit order,
// and metrics stay consistent regardless of source.
func (r *Router) PersistItem(item store.Item, payload *store.Payload) error {
	return r.persistItem(item, payload)
}

// PersistItemForPublication returns the assigned position for an app-owned atomic
// publication, such as a conversation cut and its replacement user message.
func (r *Router) PersistItemForPublication(item store.Item, payload *store.Payload) (store.Item, error) {
	return r.persistItemWithEmit(item, payload, nil, false)
}

// PersistItemQuiet persists the item to the store without emitting
// provider:item_event. Used by the eager-persist flush path to reserve
// timeline position in SQLite while the frontend keeps showing the
// item as a Zone 2 queued marker until the provider echo confirms it.
func (r *Router) PersistItemQuiet(item store.Item, payload *store.Payload) error {
	return r.persistItemQuiet(item, payload)
}

// PersistTurnError writes an error row on turnIndex for a failure the
// provider did not report (a send, steer or queued dispatch that failed),
// under the turn's next free error id.
func (r *Router) PersistTurnError(threadID string, turnIndex int, summary string) error {
	_, err := r.persistTurnError(threadID, turnIndex, summary, time.Now().UnixMilli())
	return err
}

// persistTurnError writes a thread-level error row on turnIndex and returns
// its id. A row whose id could not be checked is not written; it reaches
// the unsaved row observer with the lookup error.
func (r *Router) persistTurnError(threadID string, turnIndex int, summary string, now int64) (string, error) {
	id, release, err := r.reserveErrorItemID(threadID, turnIndex, "")
	defer release()
	item := store.Item{
		ID:        id,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		Kind:      ItemKindError,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   summary,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err != nil {
		r.reportUnsavedRow(item, err)
		return "", err
	}
	if err := r.persistItem(item, nil); err != nil {
		return "", err
	}
	return id, nil
}
