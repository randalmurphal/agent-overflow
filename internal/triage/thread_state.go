package triage

import (
	"sync"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/workgroup"
	"go.opentelemetry.io/otel/trace"
)

// threadState is the Router's per-thread correlation state: everything
// cleanupThread sweeps. The whole struct is dropped at once
// (dropThreadStateLocked), which is what makes the sweep complete BY
// CONSTRUCTION: a new field added here cannot be forgotten by a cleanup
// path, because there is no per-field cleanup path left to forget it in.
// A sweep that keeps the thread's own part (threadOwned) keeps exactly
// that embedded struct.
//
// Every field's comment says why the state exists and when it may be
// dropped; the comment moves with the field.
//
// Lock: r.mu guards every field. There is deliberately no per-thread
// mutex here: the two per-thread LOCKS the router does own (flush
// anchor, drain) live on threadIdentity, because losing them at cleanup
// would split their serialization domain.
//
// Keys: maps are keyed on the per-thread key only (scope, itemID, ...),
// never on a composite with the thread id. The thread
// dimension is the map this struct hangs off, so a per-thread sweep is a
// single delete instead of a full-map prefix scan.
type threadState struct {
	// processBound is the state of the provider process the thread runs
	// in, replaced whole when a new session commits (process_state.go).
	processBound

	// threadOwned is the state that belongs to the thread rather than to
	// the provider session running it. Every other field is the session's.
	threadOwned

	// openTurn is the turn index currently open on the thread;
	// openTurnSet distinguishes "turn 0 is open" from "no open turn"
	// (the map's comma-ok).
	openTurn    int
	openTurnSet bool
	// waitingStop is a Stop of a send whose turn had not opened, held until
	// that turn settles (stop_waiting_send.go). The host writes it, so it
	// is not process state: a session commit drops it by name
	// (MarkThreadActive), because the replacement reuses turn indexes. How
	// the latest settlement ended is the process's (processBound.lastSettled).
	waitingStop    waitingStop
	waitingStopSet bool
	// turnStarting is non-nil while handleTurnStart runs, from before it
	// writes the turns row until the open turn is set, and is closed
	// when it returns. SampleInterrupt waits on it so an interrupt
	// never samples the turn between its row and its open turn.
	turnStarting chan struct{}
	// startClaim is the turn index of the pending send the start under way
	// claimed (claimTurnOpeningPendingSend), until that start sets its open
	// turn or ends, so a read between the claim and the open turn finds
	// the send's turn opening, not ended (OpeningInFlight).
	startClaim    int
	startClaimSet bool
	// turnOpenings counts the turn opens under way (markTurnOpeningLocked),
	// each from before it claims the send its turn opens, or settles the
	// round before it, until its round is published, so a live read finds
	// the turn owed throughout (LiveStateSnapshot.TurnOwed).
	turnOpenings int
	// openingsDone releases cleanup once every previously admitted turn is published.
	openingsDone chan struct{}

	// interruptQueue holds persistence work deferred behind an active
	// stream (invariant 11), drained once the thread stops streaming.
	interruptQueue []queuedPersistence
	// drainingInterruptCount tracks in-flight drainQueueLocked batches
	// whose rows have been popped from interruptQueue and are being
	// persisted under drainLock, so boundary callers wait for them to land.
	drainingInterruptCount int

	// streamingItemCount is the thread-wide count of streaming rows that
	// have not finished settling; it gates the interrupt-queue DRAIN.
	streamingItemCount int
	// streamingScopeCounts mirrors streamingItemCount at SCOPE
	// granularity (key: scope). The thread-wide counter gates the
	// interrupt-queue DRAIN (drain once the whole thread is idle); the
	// scoped counter gates the QUEUE decision so a new row defers
	// (invariant 11) only behind a SAME-scope stream. A main-scope
	// completion must not queue behind a concurrent subagent-scope stream.
	streamingScopeCounts map[string]int

	// Id-allocating counters, keyed by scopeCounterKey(turnIndex, scope).
	// These allocate thread-lifetime `items.id` values, so they are
	// cleaned at session teardown, not at turn boundaries. The rows
	// outlive them: ids built from the sequence counters are checked
	// against the store (reserveItemID).
	segmentIndexByScope  map[string]int
	blockIndexByScope    map[string]int
	errorSeqByScope      map[string]int
	compactionSeqByScope map[string]int
	// timelineSeqByScope allocates per-(turn, label) ids for the timeline
	// rows whose wire envelope carries no usable provider id of its own:
	// notifications, and command results whose synthetic envelope omitted
	// `message.id`. The label dimension keeps those namespaces apart; go
	// through nextScopeSequence rather than indexing it directly.
	timelineSeqByScope map[string]int

	// Active streaming block bookkeeping, keyed by streamBlockKey.
	activeTextBlocks     map[streamBlockKey]*activeStreamBlock
	activeThinkingBlocks map[streamBlockKey]*activeStreamBlock

	// openStreamBlock is, per scope, the content block a
	// content_block_start opened whose first delta has not yet created its
	// row (abandoned_blocks.go). streamBlockRows maps each API response a
	// turn streamed (streamBlockRowsKey) to the rows its blocks created, so
	// an abandoned_blocks message_stop can name the rows it discards. Both
	// are turn-scoped: dropped with the turn's streams
	// (dropTurnStreamsLocked), agent-owned scopes excepted.
	openStreamBlock map[string]streamBlockIdentity
	streamBlockRows map[string]*streamBlockRowSet

	// streamPersistBuffers decouple the live UI stream from durable
	// history writes. Text/thinking deltas emit immediately on ordered
	// provider:item_event deltas, then flush to SQLite by interval, byte
	// threshold, or lifecycle boundary. Codex command-output deltas
	// buffer BOTH the SQLite append and the wire-visible item upsert
	// (no per-chunk delta channel exists for command rows). Keyed by
	// itemID.
	//
	// Lock order for the buffers: threadIdentity.streamFlushMu is taken FIRST
	// and r.mu nested inside it (every flush funnel does exactly this;
	// flushStreamPersistenceKey, flushStreamingItem,
	// flushStreamingThread, flushAllStreamPersistence, and the
	// replaceCommandOutput rewrite). Never acquire streamFlushMu while
	// holding r.mu.
	//
	// The per-thread drain lock (threadIdentity.drainLock) is taken
	// BEFORE streamFlushMu: persisting an agent's end under the drain
	// lock settles the agent's streams, which flushes them
	// (persistAgentEndLocked). Never take the drain lock while holding
	// streamFlushMu. doSettleStreamingText flushes this buffer under
	// streamFlushMu and then drains the interrupt queue, but the drain
	// is a `defer r.finishSettle(...)`, so it runs after
	// flushStreamingItem has released streamFlushMu. cleanupThread calls
	// flushStreamingThread (streamFlushMu, released on return) before it
	// takes the flush anchor and the drain lock.
	streamPersistBuffers map[string]*streamPersistBuffer
	// streamingPathRefsLast carries the live-stream pathRefs state per
	// streaming assistant_text row: the incremental pathlinks scanner
	// (regex only over each flush's appended tail; stat re-validation
	// of all known candidates per tick; a full rescan would make
	// total scan work quadratic in message length) plus the dedupe
	// snapshot that lets unchanged windows skip the meta JSON
	// round-trip, the SQLite UPDATE, and the action:"meta" emission.
	// Keyed by itemID; cleared at doSettleStreamingText and
	// dropTurnStreamsLocked so a torn-down streaming row
	// can't leak its last-seen state into the next turn.
	streamingPathRefsLast map[string]*streamingPathRefsState

	// currentRound names the active round for the thread. Frontend
	// `provider:turn_started` / `provider:turn_completed` emissions are
	// gated per round via this slot: every turn start and reopenSoftClosedTurn
	// allocate a fresh round id; handleTurnComplete reads-and-clears it
	// via takeOpenRound. A round ends at a Claude soft close or `result`
	// (or a Codex `turn/completed`), so a turn spans several when the
	// model continues after a soft close. The per-round cadence drives
	// the working indicator, Stop button, and composer-block state, all
	// of which want "model is engaged right now" semantics rather than
	// "user-typed prompt is in flight."
	currentRound     ActiveTurnSnapshot
	currentRoundOpen bool
	// endingRound is the round handleTurnComplete took (takeOpenRound)
	// while it writes the turn's end: provider:turn_completed follows the
	// settle writes. The live-state snapshots report it as the active
	// round (liveRoundLocked), so a snapshot taken while the turn's end is
	// written reads the turn running, as the push stream does. endRound
	// clears it right before the announcement. The claim of the round
	// stays takeOpenRound's.
	endingRound    ActiveTurnSnapshot
	endingRoundSet bool

	// tasks is the per-thread mirror of the Claude Task* family task
	// list. Survives any number of Parser recreations within the process
	// lifetime so a TaskUpdate against an id created before session
	// resume still routes correctly. Bounded by maxTasksPerThread on
	// insert (cap-and-reject).
	tasks *threadTasks

	// turnSpan holds the active span for the in-flight turn so we can
	// close it when the matching EventTurnComplete arrives. Its
	// generation counter lives on threadIdentity: resetting one would let
	// an old in-flight generation match a later session that reused the
	// thread id.
	turnSpan trace.Span

	// codexBackground is the Codex-specific background-terminal projector
	// state. Tracks inProgress unifiedExec items + spawn_agent rows with
	// running children so we can stamp is_background=true on the first
	// wire-typed yield signal (text / reasoning delta) or at
	// turn/completed (the catchall). See codex_background.go for the
	// lifecycle details and invariant 25 for the wire-typed-signal rule
	// this implements. A restarted session never inherits trackers from a
	// prior session: the wire replays item/started for still-inProgress
	// items and the projector re-observes them fresh.
	codexBackground *codexBackgroundState

	// terminalInteractionSeq counts terminal interaction carriers per
	// (turn, processID). Empty wait polls may reuse the latest carrier
	// for that process; forwarded-stdin interactions always take the next
	// id. Bounded the same way other id-allocating counters are: retained
	// across clearOpenTurn to avoid multi-result id collisions and swept
	// at session teardown. See terminal_interaction.go for the handler.
	terminalInteractionSeq map[string]int

	// openAPIRetryRow flags a thread whose current api_retry row is in
	// status=running and therefore eligible to flip on the next
	// forward-progress event. The hot streaming path
	// (maybeMarkAPIRetryCompleted, called per text/thinking/tool event)
	// short-circuits when the flag is unset so the common case avoids
	// a SQLite GetThreadItem on every text delta. Set in handleAPIRetry
	// when persisting a running row; cleared after the flip completes
	// or when the turn closes via clearOpenTurn.
	openAPIRetryRow bool

	// pendingSends is the FIFO of AO-initiated user sends awaiting wire
	// confirmation. Triage's send path appends an entry when it dispatches
	// a user message; the matching wire EventUserText pops the head.
	// Bounded by user attention (typically 0-1 entries per thread).
	// Lifecycle: user-send-time carry-over; swept at cleanup as a safety
	// net. See pending_send.go.
	pendingSends []pendingSend
	// recentFlushDigests is the ordered ledger of this thread's flush sends
	// whose boundary is unresolved and the content-block fingerprints they
	// put on the wire. It outlives the pendingSends entry because the
	// evidence for a provider queue-boundary merge arrives on the LAST
	// member's echo, after the earlier members' entries have already been
	// consumed. Lifecycle: retired by the confirmation that resolves it
	// (retireResolvedFlushDigests), bounded by MaxOutstandingFlushSends, and
	// swept with the rest of threadState at cleanup. See
	// claude_merge_digest.go.
	recentFlushDigests []flushSendDigest
	// wireOnlyUserTextSeen dedupes wire EventUserText events that don't
	// match any pending AO send (the "agent prompted itself" or
	// session-resume replay case). Set of providerItemIDs already seen.
	wireOnlyUserTextSeen map[string]struct{}

	// subagentWorkItems snapshots the workflow work_item_id active when each
	// subagent launch or resume carrier started (keyed by itemID) so late
	// EventSubagentUsage deliveries keep their originating workflow attribution
	// even if the live runner map later clears or reassigns the thread.
	subagentWorkItems     map[string]string
	subagentWorkItemOrder []string

	// seenSubagentUsageKeys records EventSubagentUsage BatchKeys already
	// persisted for idempotent replay protection.
	seenSubagentUsageKeys  map[string]struct{}
	seenSubagentUsageOrder []string

	// pendingToolCorrelations holds correlation metadata (task_id /
	// subagent_model / parent_tool_use_id) from a metaUpdateOnly
	// EventToolStart that arrived BEFORE its tool_call row was persisted,
	// keyed by tool_use_id. Claude emits `system/task_started` on the
	// main wire the moment ANY agent (including a nested async
	// subagent) backgrounds a shell, but the launch row for a
	// subagent-owned Bash only lands later, when the subagent transcript
	// projection catches up. Dropping the update there permanently
	// strips the row of its task_id: no Stop button, no terminal
	// correlation, a tray zombie. Held entries are applied and cleared
	// by persistToolCallLaunch's create/update path. Bounded by
	// maxPendingToolCorrelationsPerThread; swept with the threadState.
	pendingToolCorrelations map[string]itemMetaCorrelationFields

	// carrierRoots maps a §E6 resume CARRIER's tool_use id to the
	// transcript ROOT it is a lifecycle row for, so Handle can rewrite a
	// carrier-parented live event onto the root before any handler sees
	// it. Populated wherever transcriptRoot resolves (the keep-running
	// flip, the parked-children check, the resume prompt row). Session-scoped:
	// the durable answer is the carrier row's own `transcript_root_id`
	// stamp, so losing this map costs a lookup, never correctness.
	// Bounded by maxCarrierRootsPerThread; swept with the threadState.
	carrierRoots map[string]string

	// usageEmitThrottle rate-limits provider:usage emissions to at most
	// one per usageEmitMinInterval. The context-window meter changes
	// gradually during streaming; Claude can fire 10-50 token usage
	// events/second but the UI doesn't benefit from updates faster than
	// ~2/sec. The pending window is flushed on turn-complete and at
	// teardown so the final reading always reaches the frontend.
	usageEmitThrottle     *usageEmitThrottle
	usageProgressThrottle *usageEmitThrottle

	// pendingCommandDiffs holds command-execution inline-diff capture
	// state awaiting its matching tool result, keyed by itemID.
	pendingCommandDiffs map[string]pendingCommandInlineDiff

	// Interactive-request state, keyed by requestID, plus the display
	// order each family renders in; pendingApprovalItems is keyed by the
	// tool row a decision waits for. Cleaned at the correlated resolver,
	// at a turn's end for the turn's prompts, at an agent's end for the
	// agent's (agent_requests.go), and at session teardown.
	pendingApprovals      map[string]pendingApprovalState
	pendingApprovalOrder  []string
	pendingApprovalItems  map[string]approvalDecision
	pendingUserInputs     map[string]provider.UserInputRequest
	pendingUserInputOrder []string
	// answeredRequests holds, by request id, the prompt occurrence this
	// router has forwarded an answer for (zero for a request it held no
	// prompt for). Several clients render the same prompt, so two of them
	// can answer it; this is what makes the second one a loser rather than
	// a duplicate write to the provider. Bounded like its siblings: an
	// answered prompt's record is swept at the turn boundary, an open
	// one's goes with its prompt. See interactive_claim.go.
	answeredRequests map[string]provider.PromptOccurrence

	// toolCalls caches the placement (parent, turn) of tool_call rows the
	// session persisted or asked about, so parent validation and scope
	// placement do not re-read them per event. Bounded by
	// maxToolCallLinksPerThread; swept with the threadState and dropped
	// by ForgetCutHistory when a live cut deletes rows. See
	// tool_call_links.go.
	toolCalls toolCallLinks

	// firstChildProbed holds the parents whose first-child probe ran in
	// this session (emitFirstChildAnchors). Bounded by
	// maxToolCallLinksPerThread; swept with the threadState and dropped
	// with the links when a live cut deletes rows, since a cut can empty
	// a card that a later child opens again.
	firstChildProbed map[string]struct{}

	// subagentCards holds the open store card of each parent the session
	// writes rows under. Bounded by maxSubagentCardsPerThread; a card is
	// a store handle, so cleanupThread closes the thread's cards before
	// the state is dropped. See subagent_cards.go.
	subagentCards map[string]*subagentCardEntry
}

// threadOwned is the part of threadState that the thread owns: work
// waiting for whichever session runs the thread next. Everything else on
// threadState belongs to the session, so a sweep that drops the state and
// keeps this part (dropThreadStateLocked) is complete by construction for
// the session too.
type threadOwned struct {
	// queuedFlushItems is the "queued user message awaiting provider
	// boundary" state. Populated when the user types into the composer
	// mid-turn and submits; drained when no top-level foreground tool or
	// queue-blocking background task remains (watch tasks such as Monitor
	// or meta.watch_task never block the drain; see
	// HasQueueBlockingBackgroundToolCall). Lifecycle: spans turn
	// boundaries by design, so NOT swept by clearOpenTurn, only at
	// session teardown. See flush_queue.go.
	queuedFlushItems []QueuedFlushItem
	// undeliveredSends holds sends the provider retired without running
	// (command_lifecycle terminal with no `started`), in retirement order,
	// until the app returns them to the composer. Bounded by pendingSends,
	// which feeds it. They are the thread's: a session's end that keeps
	// the thread's part (EndSession) keeps them for the restore that waits
	// on the thread. Lifecycle: drained by DrainUndeliveredSends (after a
	// cancel, or when a replacement session starts) or the session-end
	// DrainUnconfirmedFlushItems, which a Stop's drop runs too.
	undeliveredSends []UnconfirmedFlushItem
}

func (o threadOwned) ownsNothing() bool {
	return len(o.queuedFlushItems) == 0 && len(o.undeliveredSends) == 0
}

// dropThreadStateLocked drops threadID's state. keepThreadOwned keeps the
// thread's own part for the next session; the session's part goes either
// way. Caller holds r.mu.
func (r *Router) dropThreadStateLocked(threadID string, keepThreadOwned bool) {
	st := r.threads[threadID]
	delete(r.threads, threadID)
	if keepThreadOwned && st != nil && !st.ownsNothing() {
		r.threads[threadID] = &threadState{threadOwned: st.threadOwned}
	}
}

// seedStreamIndexes starts turnIndex's text and thinking block indexes
// unless the turn already has them. A turn start that repeats (a queued
// echo and the wire start, a provider retry) keeps counting, so the blocks
// that follow do not take the ids of the turn's saved blocks. Caller holds
// r.mu.
func (st *threadState) seedStreamIndexes(turnIndex int) {
	key := scopeCounterKey(turnIndex, "")
	if st.segmentIndexByScope == nil {
		st.segmentIndexByScope = make(map[string]int)
	}
	if st.blockIndexByScope == nil {
		st.blockIndexByScope = make(map[string]int)
	}
	if _, ok := st.segmentIndexByScope[key]; !ok {
		st.segmentIndexByScope[key] = -1
	}
	if _, ok := st.blockIndexByScope[key]; !ok {
		st.blockIndexByScope[key] = -1
	}
}

// threadIdentity is per-thread state that survives cleanupThread: monotonic
// epoch/generation counters whose reset would let a stale value match a fresh
// session, and per-thread locks whose replacement would split a serialization
// domain. Entries are never deleted, so identities live in their own map rather
// than on threadState.
//
// Locking: r.identitiesMu is a leaf lock (it acquires no other lock). The two
// mutexes below guard themselves. Every other field is guarded by r.mu.
type threadIdentity struct {
	// Pending echoes survive cleanup until their handler finishes (under r.mu).
	pendingEchoes int

	// anchorLock serializes, per thread, every pending-send mutation paired
	// with a store write: echo-time pop and attach/deferred-persist
	// (handleUserText), interrupt-time bump-and-mark or transition-and-persist
	// (PromoteQuietFlushSends, EagerPersistDeferredFlushSends), session-death
	// drain (DrainUnconfirmedFlushItems), and pending-send sweeps
	// (cleanupThread, ClearPendingSendsByItemIDs, ClearPendingSendForFailure).
	// r.mu alone is insufficient because interrupt paths release it before
	// store writes; without anchorLock, a concurrent echo can read an
	// unpersisted AnchoredAtInterrupt claim, and a sweep can race an
	// echo-failure reinsert.
	//
	// Kept per thread rather than router-wide because the confirmed hook
	// records message anchors inside the lock and one slow thread must not
	// block others. Lock order: acquire anchorLock before r.mu, never while
	// holding r.mu. Kept on the never-deleted identity so dropping a thread
	// cannot hand a fresh acquirer a second mutex while a waiter holds the
	// original.
	anchorLock sync.Mutex
	// allocLock is the thread's turn allocation lock (LockTurnAllocation).
	// On the never-deleted identity for the same reason as anchorLock.
	allocLock sync.Mutex
	// drainLock serializes, PER THREAD, an interrupt-queue drain's full
	// pop + persist span. r.mu alone covers only the map pop: a
	// settle-goroutine drain releases it before persisting the handed-off
	// rows, and the promoted-echo boundary path checking
	// hasQueuedInterruptItems in that window sees an empty queue while
	// rows are still uncommitted; they then land above the sampled
	// boundary and a revert cuts them as "response" although the session
	// slice keeps them. Queue APPENDS need no covering:
	// they happen only on the serial provider read loop, which is busy
	// running the echo. Lock order: taken after the thread's flush anchor
	// (echo path), before streamFlushMu and r.mu; never replaced (same
	// reasoning as anchorLock).
	drainLock sync.Mutex
	// itemIDLock serializes, PER THREAD, choosing a row id from a sequence
	// counter with the write of its row (reserveItemID). Taken after the
	// anchor and drain locks and before r.mu; the row write is the only
	// work done under it. Never replaced (same reasoning as anchorLock):
	// the counters it covers are swept by cleanupThread, which is the
	// case it exists for.
	itemIDLock sync.Mutex
	// trayLock serializes, PER THREAD, a background tray delta's read and
	// emit (background_tray.go), so the thread's frames reach the bus in
	// the order of the reads they carry. A leaf: nothing else is taken
	// while it is held. Never replaced (same reasoning as anchorLock).
	trayLock sync.Mutex
	// streamFlushMu serializes, PER THREAD, stream-persist flush critical
	// sections (extract buffer + SQLite write) against each other and
	// against the command-output Replace rewrite. Per-thread so one
	// thread's flush never blocks another thread's flush or FlushThread.
	// Lock order: after anchorLock and drainLock, before r.mu. Never
	// replaced (same reasoning as anchorLock).
	streamFlushMu sync.Mutex
	// settles joins the thread's settle goroutines (goSettle), so its
	// in-turn barrier (waitThreadSettles) waits on its own settles and not
	// on every thread's. A leaf. Never replaced (same reasoning as
	// anchorLock).
	settles workgroup.Group

	// claimedFlushItems holds batch items mid-handoff between the
	// queue delete in tryFlushQueue and the dispatcher's synchronous
	// in-flight record. Folded into QueuedFlushItemCount so the App's
	// pending-work count sees a draining batch as queued →
	// claimed → in-flight, never invisible,
	// and into QueuedFlushItems so the same handoff cannot publish a
	// queue_state_changed snapshot that omits the item: Zone 1 dropped
	// it before its queue_flushed existed, leaving the message in no
	// zone at all. Held only across the dispatcher callback;
	// tryFlushQueue's deferred release always runs and removes exactly
	// the ids it claimed, so overlapping claims cannot eat each other.
	//
	// On the never-deleted identity, NOT threadState, because the claim
	// must survive cleanupThread: the dispatcher callback runs outside
	// r.mu, so a session teardown can sweep the thread mid-handoff. On
	// deletable state that sweep would vanish the claim (the count would
	// lie to the revert predicate) and a successor session's fresh claim
	// could then be eaten by the old dispatch's deferred decrement.
	// Guarded by r.mu.
	claimedFlushItems []QueuedFlushItem

	// dispatchGeneration is the app's dispatch generation for the thread
	// (FlushDispatchGeneration). On the identity so a cleanup keeps it, and
	// under r.mu so tryFlushQueue stamps a handoff with the generation it
	// was made in.
	dispatchGeneration uint64
	// flushDroppedBelow is one past the last generation whose queued work
	// was thrown away, 0 when none was (AdvanceFlushDispatchGeneration).
	flushDroppedBelow uint64

	// epoch counts MarkThreadActive calls. An asynchronous teardown
	// captures the epoch before unregistering a dead session and hands it
	// to CleanupThreadIfEpoch, which no-ops when the epoch has moved,
	// i.e. the host committed to a replacement session while the teardown
	// goroutine was still in flight. Never reset (a reset to 0 would let a
	// stale captured 0 match); growth is bounded by the number of distinct
	// threads that start a session in this process's lifetime.
	epoch uint64

	// stopped remembers that CleanupThread explicitly stopped the thread.
	// While set, Handle drops events that would persist to the store so
	// late-arriving readLoop lines from the torn-down subprocess do not
	// leave orphan rows on the stopped thread. Cleared ONLY by
	// the host's session-start path via MarkThreadActive, never by a wire
	// event. A session that dies before emitting anything recognizable
	// (e.g. Claude failing a fork start's --resume-session-at validation pre-init)
	// must still have its error results routed, so the host declares the
	// thread active when it commits to a replacement session rather than
	// waiting for proof of life from the wire. Host-synthesized events
	// bypass the flag via HandleSynthetic. It is set BY cleanup, which is
	// exactly why it cannot live on threadState.
	stopped bool
	// closing fences new frames while previously admitted turn opens finish.
	closing bool

	// sessionToken is the host session MarkThreadActive last committed the
	// thread to. Handle admits a provider frame only when the frame carries
	// this token, so a dead session's frames handled after a replacement
	// start are refused whatever the host's drain managed. Tokens are never
	// reused, so a retired token cannot match again.
	sessionToken string

	// turnSpanGeneration prevents a slow or reentrant span start from
	// registering after a newer start or terminal cleanup won the thread.
	// Monotonic for the process lifetime and never reset: resetting it
	// would let an old in-flight generation match a later session that
	// reused the thread id.
	turnSpanGeneration uint64

	// effectiveModelRevision is monotonic for the process lifetime. Set /
	// clear emissions can cross between provider and teardown goroutines;
	// the revision lets the frontend reject stale delivery, which only
	// works if it outlives the session whose teardown emitted the clear.
	effectiveModelRevision uint64

	// flushStampEpoch counts the MarkFlushSendsInterrupted calls that
	// stamped at least one entry. Interrupt paths are not serialized
	// against each other (a stop press can race the revert path's
	// interrupt), so a failed interrupt's RestoreFlushSendsInterrupted
	// only applies while its own epoch is still current: a newer Mark's
	// live stamp must not be clobbered by an older call's failure. Never
	// reset: a cleanup reset would let a stale pre-cleanup token match a
	// fresh epoch.
	flushStampEpoch uint64
	// flushStampUnwinds parks, by epoch, a restore token that arrived
	// while a newer Mark's stamp was live. An applied restore chains down
	// through parked epochs so overlapping interrupts that ALL fail unwind
	// fully regardless of failure order; an unwind parked under an epoch
	// whose interrupt succeeded is permanently unreachable (the succeeded
	// stamp stays, which is correct) and its entry is the map's only
	// (negligible) growth. Parked tokens from before a session replacement
	// are dropped when the chain reaches them (thread epoch mismatch).
	flushStampUnwinds map[uint64]FlushStampToken

	// interruptMarks records every live MarkFlushSendsInterrupted call as
	// {seq, interrupted turn} in call order. The per-entry stamp cannot
	// cover an echo whose pending entry was POPPED before the mark ran but
	// is still persisting: openQueuedEchoTurn reads the newest entry's
	// turn so that in-flight echo still settles the cut turn "interrupted".
	// Appended even when the mark stamped no FIFO entries (the popped entry
	// is exactly why the FIFO can be empty). A failed interrupt's restore
	// removes ITS entry wherever it sits (seq-keyed, so overlapping failures
	// unwind correctly in any order); a succeeded interrupt's entry lingers
	// until MarkThreadActive clears the list: an in-flight echo cannot
	// survive session replacement, and a replacement after revert REUSES turn
	// indexes, so a cross-session record would mislabel a reused index.
	//
	// It lives HERE, not on threadState, because cleanupThread
	// deliberately does not drop it: a teardown's own synthesized
	// truncated turn-complete runs before the sweep and an echo still
	// persisting must keep reading the mark. MarkThreadActive is the one
	// clear, and it is explicit for that reason.
	interruptMarks []interruptMark

	// stopRow is the newest turn of this session whose stop row is
	// written (claimStopRow), so a turn carries one however many writers
	// resolve its stop. Host state on the identity for the reason
	// interruptMarks is: a stop can be written after cleanupThread. Guarded
	// by r.mu; MarkThreadActive clears it, because a replacement after
	// revert reuses turn indexes.
	stopRow stopRowClaim
}

// state returns the thread's mutable correlation state, creating it on
// first use. Callers must hold r.mu. Use this on WRITE paths only:
// a read path must not mint state for a thread that has none, or every
// live-state query for an idle thread would leak an entry (see
// threadStateIfPresent).
func (r *Router) state(threadID string) *threadState {
	if st := r.threads[threadID]; st != nil {
		return st
	}
	st := &threadState{}
	r.threads[threadID] = st
	return st
}

// threadStateIfPresent returns the thread's correlation state, or nil
// when the thread has none. Callers must hold r.mu. Read paths use this
// so that querying an unknown thread stays allocation-free and cannot
// grow the map: a nil result reads as the zero value of every field.
func (r *Router) threadStateIfPresent(threadID string) *threadState {
	return r.threads[threadID]
}

// identity returns the thread's never-deleted identity record, creating
// it on first use. r.identitiesMu is a leaf lock: it may be taken while
// holding r.mu (the epoch/generation readers do) and also with no lock
// held at all (the anchor/drain lock lookups, which must run BEFORE r.mu
// per the documented lock order).
func (r *Router) identity(threadID string) *threadIdentity {
	r.identitiesMu.RLock()
	if id := r.identities[threadID]; id != nil {
		r.identitiesMu.RUnlock()
		return id
	}
	r.identitiesMu.RUnlock()

	r.identitiesMu.Lock()
	defer r.identitiesMu.Unlock()
	if id := r.identities[threadID]; id != nil {
		return id
	}
	id := &threadIdentity{}
	r.identities[threadID] = id
	return id
}

// identityIfPresent returns the thread's identity record or nil. Same
// leaf-lock rules as identity; used by the read-only probes (is the
// thread stopped, what is its epoch) so a query never mints a record.
func (r *Router) identityIfPresent(threadID string) *threadIdentity {
	r.identitiesMu.RLock()
	id := r.identities[threadID]
	r.identitiesMu.RUnlock()
	return id
}
