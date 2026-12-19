package triage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/store"
)

// flush_queue.go owns the per-thread "queued user message awaiting provider
// dispatch" state. The Composer surfaces these items above the chat box until
// provider echo confirms the message is visible to the agent.
//
// Why a backend-owned queue rather than a frontend-owned one:
//
//   1. Core Principle 1: provider-facing dispatch decisions stay in the
//      backend. Putting them in the frontend would re-derive provider state in
//      JS, which is exactly the in-memory read model we forbid.
//   2. Race window correctness: AO writes the user message to the provider's
//      stdin (Claude) or via JSON-RPC (Codex) from the same process that owns
//      provider/session state, so the above-composer pending row and the
//      eventual provider echo share one correlation path.
//   3. Remote-client survivability: an `agent-overflow --connect`
//      client that attaches mid-round still observes the same flush
//      behaviour because the queue lives in the backend, not the
//      attached UI.
//
// All state lives on Router (router.go). The methods here use r.mu
// (the existing Router mutex) and never introduce a separate lock; the
// flush-queue maps share the same critical section as every other
// per-thread correlation map so a CleanupThread sweep is consistent
// across all of them.

// QueuedFlushItem is one user message awaiting provider dispatch. THIS copy
// lives only in router memory, drained when the app dispatch worker accepts
// it and cleared on session teardown; the app layer keeps a durable row of
// its own (`flush_queue_items`, migration v85) so a crash between the send
// and the provider write does not lose a message the composer has already
// cleared. Triage neither writes nor reads that row.
//
// The FlushSettlement is the seam between the two. "Queued" is not
// "durable", so an app-layer record that outlives the process (the durable
// row itself, and any injector's bookkeeping) waits here for either a
// provider write or a successful recovery into the durable composer draft,
// which are the only two moments a queued message is safely somewhere else.
//
// The Payload is opaque to triage: the app layer (app_flush_queue.go)
// owns the wire shape (attachments, source-plan refs, revision
// metadata) and decodes it when the dispatcher fires. Keeping the
// payload opaque preserves the responsibility boundary: triage
// classifies events and dispatches a batch; everything else stays in
// the app layer where attachment / plan types already live.
type QueuedFlushItem struct {
	// ID is the frontend-allocated identifier (e.g. "queue:<uuid>")
	// used to correlate the pending preview row with its dispatched
	// user_text item.
	ID string
	// Message is the user-typed text. Held at the top level so a
	// remote-client snapshot RPC can render the queue overlay without
	// having to deserialise Payload first.
	Message string
	// Payload is the app-layer opaque payload that the dispatcher
	// decodes when firing: typically a JSON encoding of attachments,
	// source-plan refs, and revision metadata.
	Payload json.RawMessage
	// EnqueuedAt is the wall clock at register time. Diagnostic only:
	// the dispatcher does not key off it.
	EnqueuedAt int64
	// StaleUserItemID names a quiet user_text row from a PREVIOUS
	// dispatch of this message whose session-death cleanup failed
	// (app-layer requeue). The dispatcher must retry
	// that cleanup before persisting a fresh row: dispatching over
	// the stale row would show the message twice in the timeline. A
	// joined row's cleanup is one item's, and a copy dropped as withdrawn
	// retires the row it names. Empty for normal queue items.
	StaleUserItemID string
	// Settlement is opaque app-layer bookkeeping whose lifetime is the
	// message's. The app settles it when the message reaches either durable
	// endpoint: the provider, or the composer draft used to recover a dead
	// session. Failed dispatches and failed draft restores keep the same
	// settlement on the requeued item.
	//
	// Nil for user-typed messages. Workflow wakes use it for the durable wake
	// signature and provider-usage attention claim that suppress duplicates.
	Settlement *FlushSettlement
	// NoRow marks a message with no durable queue row: a recovery that could
	// not restore a message the provider was already handed queued it again
	// (the app's requeue fallbacks), its row having gone at that write, and
	// its durable copy is the timeline row it still has (StaleUserItemID) or
	// none, when writing its queue row again failed. Every other queued
	// message has a row, and the app sends or restores it only while the row
	// stands; this one passes those checks, and a withdrawal finds nothing of
	// it to take back.
	NoRow bool
	// DispatchGeneration is the thread's dispatch generation when the queue
	// handed the message out (tryFlushQueue): a handoff that outlived a
	// teardown or a recovery carries an older one than the thread's.
	DispatchGeneration uint64
	// Waited marks a message that has been in the thread's queue, where a
	// snapshot can list it as waiting: RegisterQueueItem sets it, for a
	// message queued to wait and one a dispatch puts back. It stays listed
	// as waiting until it is sent. A message DispatchQueueItem hands over as
	// it is queued never waited.
	Waited bool
}

// FlushQueueMember is one queued message a flush send carries: the queue row
// it was dispatched from, its send id, and whether it is known to have no
// row: its write retired the row (Router.NoteFlushRowRetired), or it had none
// (QueuedFlushItem.NoRow). Any other member keeps its row while it is wanted,
// as an async answer does until its echo, and was withdrawn once the row is
// gone. A joined message has one per queued message it joined, each deciding
// for itself whether it is still wanted.
type FlushQueueMember struct {
	QueueItemID string
	SendID      string
	NoRow       bool
}

// KeepsRow reports whether the member has a durable row for as long as it is
// wanted.
func (m FlushQueueMember) KeepsRow() bool { return m.QueueItemID != "" && !m.NoRow }

type UnconfirmedFlushItem struct {
	// Uncertain survives a failed composer restore. Only a provider
	// cancellation or discard proves that the send did not run.
	Uncertain    bool
	QueueItemID  string
	UserItemID   string
	Message      string
	Payload      json.RawMessage
	EnqueuedAt   int64
	DeferredItem *store.Item
	QuietItem    *store.Item
	Settlement   *FlushSettlement
	// JoinedParts are the members of a joined message as they appear in its
	// text, when the dispatch that joined it recorded them
	// (PendingSendExpectation.JoinedParts).
	JoinedParts []agentmeta.JoinedPart
	// StaleUserItemID carries a requeued item's failed-cleanup row id
	// (QueuedFlushItem.StaleUserItemID) through a session-death drain
	// that catches the item still queued, so the obligation survives
	// repeated deaths. Entries drained from the pending-send FIFO
	// never carry it: their dispatch already ran the cleanup before
	// persisting.
	StaleUserItemID string
	// Discarded marks a send the provider dropped unrun because its session
	// ended (provider.CommandDiscarded), as against one it cancelled while
	// the session lives on.
	Discarded bool
	// Queued marks a message drained from a queue, never handed to the
	// provider.
	Queued bool
	// QueueMembers are the queued messages the item carries: the one a
	// queued message or a message sent alone is, or every member of a
	// joined one, from its pending send (pendingSend.QueueMembers).
	QueueMembers []FlushQueueMember
}

// FlushSettlement owns the one durable-delivery transition for an injected
// queue item. A provider write and session-death recovery can race over the
// same item, so the exactly-once guarantee belongs to the value both paths
// carry rather than to caller ordering.
//
// It is process-local by design. If the process dies before settlement, the
// workflow's durable pending records are what re-surface the wake on boot.
type FlushSettlement struct {
	once sync.Once
	fn   func(session string)
}

// NewFlushSettlement binds one injected queue item's durable bookkeeping.
func NewFlushSettlement(fn func(session string)) *FlushSettlement {
	if fn == nil {
		return nil
	}
	return &FlushSettlement{fn: fn}
}

// Settle runs the durable bookkeeping at most once. session is the token of
// the session the message was written to, empty when it was restored
// instead. Nil and zero values are no-ops so ordinary user-authored queue
// items need no conditional path.
func (s *FlushSettlement) Settle(session string) {
	if s == nil || s.fn == nil {
		return
	}
	s.once.Do(func() { s.fn(session) })
}

// CombineFlushSettlements preserves every obligation when two in-memory
// representations of the same queue item meet during session-death recovery.
// Normally both carry the same pointer; accepting distinct values prevents a
// future producer from being silently dropped by deduplication.
func CombineFlushSettlements(left, right *FlushSettlement) *FlushSettlement {
	switch {
	case left == nil:
		return right
	case right == nil || left == right:
		return left
	default:
		return NewFlushSettlement(func(session string) {
			left.Settle(session)
			right.Settle(session)
		})
	}
}

// FlushDispatcher is the app-layer callback invoked when triage drains
// queued user messages.
// Triage hands ownership of the consumed batch over; the dispatcher is
// responsible for allocating AO item ids, persisting user rows,
// registering pending-send markers, and writing to the provider.
//
// Invoked after r.mu is released so the dispatcher can call back into the
// router (RegisterPendingSend, PersistItem, etc) without re-entrancy. The
// callback must return quickly; provider writes belong behind the app-layer
// async/FIFO dispatcher.
type FlushDispatcher func(threadID string, items []QueuedFlushItem)

// SetFlushDispatcher replaces the dispatcher RouterConfig.FlushDispatcher
// set, nil keeping queued messages in triage. It is the one queue callback
// a running router takes: a test holds a thread's queue in triage, stands
// in for the app's dispatch worker, or resumes it, around queue state the
// router already holds. Production wires the dispatcher only through
// RouterConfig.
func (r *Router) SetFlushDispatcher(fn FlushDispatcher) {
	r.mu.Lock()
	r.dispatchFlush = fn
	r.mu.Unlock()
}

// ConsumedSend is a flush send the provider consumed: the timeline row that
// carries it and the send ids it carries (all of a joined message's).
type ConsumedSend struct {
	ItemID  string
	SendIDs []string
}

// FlushQueuedItems offers the waiting queue to the dispatcher. It reports
// whether this call started a handoff. A busy head records the opportunity.
func (r *Router) FlushQueuedItems(threadID string) bool {
	return r.tryFlushQueue(threadID, "")
}

// RegisterQueueItem appends a queued user message to the per-thread
// flush queue. Returns the resolved EnqueuedAt timestamp so callers
// can surface it on the wire (provider:queue_added). No-op when
// threadID or item.ID is empty: both are required for provider echo
// correlation.
//
// EnqueuedAt is stamped from time.Now here when zero so callers don't
// have to keep a clock around; passing a non-zero value preserves it
// (used by tests that need deterministic timestamps).
func (r *Router) RegisterQueueItem(threadID string, item QueuedFlushItem) int64 {
	if threadID == "" || item.ID == "" {
		return 0
	}
	if item.EnqueuedAt == 0 {
		item.EnqueuedAt = time.Now().UnixMilli()
	}
	r.mu.Lock()
	r.queueToWaitLocked(threadID, item)
	r.mu.Unlock()
	return item.EnqueuedAt
}

// queueToWaitLocked appends item to the thread's queue, the one place a
// message is queued to wait (QueuedFlushItem.Waited).
func (r *Router) queueToWaitLocked(threadID string, item QueuedFlushItem) {
	item.Waited = true
	st := r.state(threadID)
	st.queuedFlushItems = append(st.queuedFlushItems, item)
	r.noteSendsPendingLocked(threadID)
}

// A handoff reserves the head until the worker has settled or returned
// every member. Admissions survive a session change. A completion only
// authorizes a retry in the session that produced it.
type flushHead struct {
	adopted bool
	// The eligible prefix of the waiting tail ends at the last admission
	// or completion. A held message added later needs its own opportunity.
	admitted, completed int
	retry               bool
	epoch               uint64
}

// ReturnFlushItems puts the refused prefix ahead of arrivals during the write.
func (r *Router) ReturnFlushItems(threadID string, items []QueuedFlushItem) {
	if len(items) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if h := st.flushHead; h != nil {
		if h.admitted > 0 {
			h.admitted += len(items)
		}
		if h.retry {
			h.completed += len(items)
		} else {
			h.completed = 0
		}
	}
	st.queuedFlushItems = slices.Concat(items, st.queuedFlushItems)
	for i := range items {
		st.queuedFlushItems[i].Waited = true
	}
	r.noteSendsPendingLocked(threadID)
}

// DispatchQueueItem sends behind any earlier work, including a head
// whose provider write has yet to resolve.
func (r *Router) DispatchQueueItem(threadID string, item QueuedFlushItem) {
	if threadID == "" || item.ID == "" {
		return
	}
	if item.EnqueuedAt == 0 {
		item.EnqueuedAt = time.Now().UnixMilli()
	}
	r.mu.Lock()
	if r.dispatchFlush == nil {
		r.queueToWaitLocked(threadID, item)
		r.mu.Unlock()
		return
	}
	st := r.state(threadID)
	st.queuedFlushItems = append(st.queuedFlushItems, item)
	if st.flushHead != nil {
		st.flushHead.admitted = len(st.queuedFlushItems)
		r.noteSendsPendingLocked(threadID)
		r.mu.Unlock()
		return
	}
	r.dispatchHeadLocked(threadID, st, len(st.queuedFlushItems), 0)
}

// FlushDispatchGeneration is the thread's dispatch generation, which the
// app advances when a teardown or a recovery takes the thread's queued
// work (AdvanceFlushDispatchGeneration). It lives on the never-deleted
// identity, read under the lock the queue hands messages out under, so
// every handoff carries the generation it was made in.
func (r *Router) FlushDispatchGeneration(threadID string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if identity := r.identityIfPresent(threadID); identity != nil {
		return identity.dispatchGeneration
	}
	return 0
}

// AdvanceFlushDispatchGeneration starts the thread's next dispatch
// generation and returns it: every handoff and batch of an earlier one is
// stale from now on. dropped says the generation ends because its queued
// work was thrown away (a Stop's teardown, a revert), as against taken by a
// recovery: a stale handoff of it, or of any earlier one, is then thrown away
// too (FlushGenerationDropped).
func (r *Router) AdvanceFlushDispatchGeneration(threadID string, dropped bool) uint64 {
	if threadID == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	identity := r.identity(threadID)
	if dropped {
		identity.flushDroppedBelow = identity.dispatchGeneration + 1
	}
	if st := r.threadStateIfPresent(threadID); st != nil {
		st.flushHead = nil
	}
	identity.dispatchGeneration++
	return identity.dispatchGeneration
}

// FlushGenerationDropped reports whether the thread's queued work was
// thrown away at or after generation's end (AdvanceFlushDispatchGeneration).
func (r *Router) FlushGenerationDropped(threadID string, generation uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	identity := r.identityIfPresent(threadID)
	return identity != nil && generation < identity.flushDroppedBelow
}

// RemoveQueuedFlushItem drops one still-queued message by id and returns it,
// so a caller that owns the message (a cancelled agent request) can take it
// back before the provider ever sees it.
//
// It refuses (false, nothing removed) once the message has left the queue,
// a batch claimed for dispatch included: the dispatcher holds that copy, and
// drops it at its commit point once the message's durable row is gone. The
// claim is checked on the never-deleted identity, the same place
// QueuedFlushItemCount reads it from, so the handoff window is covered.
//
// The removed item's settlement is NOT run here: the durable row belongs to
// the caller, which deletes it with whatever bookkeeping the message carried.
func (r *Router) RemoveQueuedFlushItem(threadID, id string) (QueuedFlushItem, bool) {
	if threadID == "" || id == "" {
		return QueuedFlushItem{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if identity := r.identityIfPresent(threadID); identity != nil {
		for _, claimed := range identity.claimedFlushItems {
			if claimed.ID == id {
				return QueuedFlushItem{}, false
			}
		}
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return QueuedFlushItem{}, false
	}
	for index, item := range st.queuedFlushItems {
		if item.ID != id {
			continue
		}
		if h := st.flushHead; h != nil {
			if index < h.admitted {
				h.admitted--
			}
			if index < h.completed {
				h.completed--
			}
		}
		st.queuedFlushItems = append(st.queuedFlushItems[:index:index], st.queuedFlushItems[index+1:]...)
		r.noteSendsPendingLocked(threadID)
		return item, true
	}
	return QueuedFlushItem{}, false
}

// HasQueuedFlushItems reports whether the per-thread flush queue
// contains at least one entry. Read-only: callers may use it as a
// short-circuit before the more expensive snapshot path.
func (r *Router) HasQueuedFlushItems(threadID string) bool {
	if threadID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	return st != nil && len(st.queuedFlushItems) > 0
}

// QueuedFlushItemCount returns the number of pending queue entries
// for threadID. Used by the App-level RegisterQueueItem RPC to
// enforce a per-thread length cap before appending: bounded
// router-memory consumption is a security concern (DoS resistance)
// and the cap lives at the App boundary, not in triage.
func (r *Router) QueuedFlushItemCount(threadID string) int {
	if threadID == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// claimedFlushItems keeps a batch mid-handoff (deleted from the
	// queue, not yet recorded in-flight by the App dispatcher) visible
	// to the revert predicate: see tryFlushQueue. It lives on the
	// never-deleted identity, so it stays visible even when the thread
	// state was swept mid-handoff.
	queued := 0
	if st := r.threadStateIfPresent(threadID); st != nil {
		queued = len(st.queuedFlushItems)
	}
	claimed := 0
	if id := r.identityIfPresent(threadID); id != nil {
		claimed = len(id.claimedFlushItems)
	}
	return queued + claimed
}

func (r *Router) DeferredPendingFlushItemCount(threadID string) int {
	if threadID == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, pending := range r.pendingSendsLocked(threadID) {
		if pending.DeferredItem != nil && pending.Shape == sendShapeFlush {
			count++
		}
	}
	return count
}

// NextFlushSequence returns the next free flush sequence for
// (threadID, turnIndex): 1 past the highest `user:<turn>:flush:<n>`
// visible in EITHER the persisted rows or the deferred pending-send
// registry. Both reads run under the thread's flush anchor lock, and
// that is the whole point: a deferred flush row is in NEITHER source
// while its echo is being consumed; handleUserText pops the registry
// entry and commits the row inside one anchored section
// (handle_user_text.go), so an unanchored reader landing between the
// pop and the commit re-issues that message's sequence, and the next
// echo upserts its own text over the consumed message's row. The App's dispatch path
// (nextFlushUserItemID) is the one caller and the one allocator of
// flush ids; it must not hold the anchor already.
func (r *Router) NextFlushSequence(threadID string, turnIndex int) (int, error) {
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	maxSeq := 0
	if r.store != nil {
		prefix := fmt.Sprintf("user:%d:flush:", turnIndex)
		ids, err := r.store.TurnItemIDsWithPrefix(threadID, turnIndex, prefix)
		if err != nil {
			return 0, err
		}
		for _, id := range ids {
			seq, err := strconv.Atoi(strings.TrimPrefix(id, prefix))
			if err == nil && seq > maxSeq {
				maxSeq = seq
			}
		}
	}
	if pending := r.maxPendingFlushSequence(threadID, turnIndex); pending > maxSeq {
		maxSeq = pending
	}
	return maxSeq + 1, nil
}

// maxPendingFlushSequence is the registry half of NextFlushSequence:
// the highest sequence among deferred flush entries still awaiting
// their echo. Takes r.mu itself; safe to call while holding the flush
// anchor (anchor -> r.mu is the package-wide lock order).
func (r *Router) maxPendingFlushSequence(threadID string, turnIndex int) int {
	if threadID == "" {
		return 0
	}
	prefix := fmt.Sprintf("user:%d:flush:", turnIndex)
	r.mu.Lock()
	defer r.mu.Unlock()
	maxSeq := 0
	for _, pending := range r.pendingSendsLocked(threadID) {
		if pending.DeferredItem == nil || !strings.HasPrefix(pending.AOItemID, prefix) {
			continue
		}
		seq, err := strconv.Atoi(strings.TrimPrefix(pending.AOItemID, prefix))
		if err == nil && seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq
}

// QueuedFlushItems returns a copy of the per-thread flush queue, in
// dispatch order: items a tryFlushQueue handoff has CLAIMED but not yet
// handed to the dispatcher come first, then the items still queued.
// Callers receive a fresh slice they may mutate without affecting
// router state; the underlying QueuedFlushItem values share their
// json.RawMessage backing with the originals (Payload bytes are
// treated as immutable). Returns nil when no items are queued.
//
// The claimed prefix is what makes the wire snapshot safe to publish at
// any moment: tryFlushQueue empties the queue before the app worker has
// recorded the batch, and a `provider:queue_state_changed` emitted in
// that window (a concurrent RegisterQueueItem raises one) would
// otherwise tell the client to drop a message whose `queue_flushed`
// does not exist yet. The app dedupes this prefix against its own
// in-flight batch, which takes over the moment the dispatcher returns.
//
// Used by the App layer to surface initial queue state on bootstrap
// (a remote `--connect` client that attaches mid-session) and to
// replay queue state to the active webview after a reload.
func (r *Router) QueuedFlushItems(threadID string) []QueuedFlushItem {
	if threadID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var claimed []QueuedFlushItem
	if id := r.identityIfPresent(threadID); id != nil {
		claimed = id.claimedFlushItems
	}
	var queued []QueuedFlushItem
	if st := r.threadStateIfPresent(threadID); st != nil {
		queued = st.queuedFlushItems
	}
	if len(claimed)+len(queued) == 0 {
		return nil
	}
	out := make([]QueuedFlushItem, 0, len(claimed)+len(queued))
	out = append(out, claimed...)
	out = append(out, queued...)
	return out
}

// tryFlushQueue records a boundary even when the only message is in a
// provider write. Completion and put-back can occur in either order.
func (r *Router) tryFlushQueue(threadID, sessionToken string) bool {
	if threadID == "" {
		return false
	}
	r.mu.Lock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		r.mu.Unlock()
		return false
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil || r.dispatchFlush == nil {
		r.mu.Unlock()
		return false
	}
	if head := st.flushHead; head != nil {
		head.retry = true
		head.completed = len(st.queuedFlushItems)
		head.epoch = r.identity(threadID).epoch
		r.mu.Unlock()
		return false
	}
	if len(st.queuedFlushItems) == 0 {
		r.mu.Unlock()
		return false
	}
	r.dispatchHeadLocked(threadID, st, 0, len(st.queuedFlushItems))
	return true
}

// dispatchHeadLocked takes the queue and releases r.mu before calling out.
func (r *Router) dispatchHeadLocked(threadID string, st *threadState, admitted, completed int) {
	dispatcher := r.dispatchFlush
	id := r.identity(threadID)
	// Each immediate admission ends a drain. Joining two such drains
	// would give their messages one Claude envelope and revert anchor.
	n := max(admitted, completed)
	for i, item := range st.queuedFlushItems[:n] {
		if !item.Waited {
			n = i + 1
			break
		}
	}
	batch := st.queuedFlushItems[:n:n]
	st.queuedFlushItems = st.queuedFlushItems[n:]
	if len(st.queuedFlushItems) == 0 {
		st.queuedFlushItems = nil
	}
	head := &flushHead{admitted: max(0, admitted-n), completed: max(0, completed-n), epoch: id.epoch}
	for i := range batch {
		batch[i].DispatchGeneration = id.dispatchGeneration
	}
	st.flushHead = head
	id.claimedFlushItems = append(id.claimedFlushItems, batch...)
	r.noteSendsPendingLocked(threadID)
	r.mu.Unlock()

	dispatcher(threadID, batch)
	r.mu.Lock()
	if head.adopted {
		r.mu.Unlock()
		return
	}
	id.claimedFlushItems = releaseClaimedFlushItems(id.claimedFlushItems, batch)
	r.noteSendsPendingLocked(threadID)
	r.finishHeadLocked(threadID, head)
}

// AdoptFlushClaim transfers the claim to the app before the worker can
// settle. Call the returned function outside dispatch locks after put-back.
func (r *Router) AdoptFlushClaim(threadID string, items []QueuedFlushItem) func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil || st.flushHead == nil || st.flushHead.adopted {
		return nil
	}
	id := r.identity(threadID)
	head := st.flushHead
	head.adopted = true
	id.claimedFlushItems = releaseClaimedFlushItems(id.claimedFlushItems, items)
	r.noteSendsPendingLocked(threadID)
	return func() {
		r.mu.Lock()
		r.finishHeadLocked(threadID, head)
	}
}

// BeginFlushAttempt consumes earlier boundaries. A completion for one
// successful group cannot justify retrying the next group's refusal.
func (r *Router) BeginFlushAttempt(threadID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.threadStateIfPresent(threadID); st != nil && st.flushHead != nil {
		st.flushHead.retry = false
	}
}

func (r *Router) finishHeadLocked(threadID string, head *flushHead) {
	st := r.threadStateIfPresent(threadID)
	if st != nil && st.flushHead == head {
		st.flushHead = nil
		if head.epoch != r.identity(threadID).epoch {
			head.completed = 0
		}
		if (head.admitted > 0 || head.completed > 0) && r.dispatchFlush != nil {
			r.dispatchHeadLocked(threadID, st, head.admitted, head.completed)
			return
		}
	}
	r.mu.Unlock()
}

// releaseClaimedFlushItems drops this handoff's own entries and nothing
// else. Two dispatches for one thread can overlap (a boundary drain and a
// RegisterQueueItem trigger), and an earlier one that is still blocked
// inside its dispatcher must keep its claim when a later one settles:
// release by ID, never by count.
func releaseClaimedFlushItems(claimed, released []QueuedFlushItem) []QueuedFlushItem {
	if len(claimed) == 0 || len(released) == 0 {
		return claimed
	}
	remaining := make(map[string]int, len(released))
	for _, item := range released {
		remaining[item.ID]++
	}
	kept := claimed[:0]
	for _, item := range claimed {
		if remaining[item.ID] > 0 {
			remaining[item.ID]--
			continue
		}
		kept = append(kept, item)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func (r *Router) DrainUnconfirmedFlushItems(threadID string) []UnconfirmedFlushItem {
	if threadID == "" {
		return nil
	}

	// Serialize with the interrupt anchor transitions and the echo
	// pop+write (lock order: flush anchor before r.mu, always). Without
	// this a session-death drain could slip between an eager persist's
	// claim (DeferredItem moved to QuietItem under r.mu) and its store
	// write: the drain would restore the message to the draft and try to
	// delete a row that doesn't exist yet, then the persist would commit
	// AFTER teardown; the next session shows the message in both the
	// draft and the timeline. Under the mutex an
	// in-flight transition fully commits (or unclaims) before the drain
	// snapshots, so a returned QuietItem always reflects the store.
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()

	r.mu.Lock()
	var drained []UnconfirmedFlushItem
	// Read path: a session-death drain for a thread with no state must not
	// mint one (thread_state.go; a read path that mints leaks an entry per
	// idle thread queried).
	drainState := r.threadStateIfPresent(threadID)
	if drainState == nil {
		r.mu.Unlock()
		return nil
	}
	for _, item := range drainState.queuedFlushItems {
		payload := append(json.RawMessage(nil), item.Payload...)
		drained = append(drained, UnconfirmedFlushItem{
			QueueItemID:     item.ID,
			Message:         item.Message,
			Payload:         payload,
			EnqueuedAt:      item.EnqueuedAt,
			StaleUserItemID: item.StaleUserItemID,
			Settlement:      item.Settlement,
			Queued:          true,
			QueueMembers:    []FlushQueueMember{{QueueItemID: item.ID, NoRow: item.NoRow}},
		})
	}
	drainState.queuedFlushItems = nil
	if h := drainState.flushHead; h != nil {
		h.admitted, h.completed = 0, 0
	}
	r.noteSendsPendingLocked(threadID)

	// The registry owns which entries a death drain takes, and which of
	// those the provider provably consumed: an echoConsumed entry is NOT
	// restorable; a draft restore would re-send content the provider
	// context already has, duplicating it on the next session, and is
	// self-healed below instead.
	restorable, echoConsumed := r.takeUnconfirmedFlushSendsLocked(threadID)
	for _, entry := range restorable {
		drained = append(drained, unconfirmedFlushItemFromPending(entry))
	}
	drained = append(drained, drainState.undeliveredSends...)
	drainState.undeliveredSends = nil
	r.mu.Unlock()

	// Still under the anchor lock: a re-delivered echo retrying one of
	// these entries cannot interleave with the heal.
	for _, entry := range echoConsumed {
		r.selfHealEchoConsumedFlushRow(threadID, entry)
	}
	return drained
}

// UnconfirmedFlushSends returns the sends the provider was handed and has
// not confirmed, from the pending-send FIFO and the provider's cancelled
// sends, as DrainUnconfirmedFlushItems would hand them back, without taking
// them. A teardown reads them before CleanupThread drops them.
func (r *Router) UnconfirmedFlushSends(threadID string) []UnconfirmedFlushItem {
	if threadID == "" {
		return nil
	}
	// Under the anchor lock, as the drain is: an interrupt transition in
	// flight commits before the snapshot.
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	var sends []UnconfirmedFlushItem
	for _, entry := range st.pendingSends {
		if entry.QueueItemID == "" || entry.Shape != sendShapeFlush || entry.EchoConsumed {
			continue
		}
		sends = append(sends, unconfirmedFlushItemFromPending(entry))
	}
	return append(sends, st.undeliveredSends...)
}

// NoteFlushRowRetired records on the flush send that carries queue item
// queueItemID, pending or retired unrun, that its write retired the item's
// durable row (FlushQueueMember.NoRow).
func (r *Router) NoteFlushRowRetired(threadID, queueItemID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return
	}
	for i := range st.pendingSends {
		if st.pendingSends[i].Shape == sendShapeFlush {
			markFlushMemberRowless(st.pendingSends[i].QueueMembers, queueItemID)
		}
	}
	for i := range st.undeliveredSends {
		markFlushMemberRowless(st.undeliveredSends[i].QueueMembers, queueItemID)
	}
}

func markFlushMemberRowless(members []FlushQueueMember, queueItemID string) {
	for i := range members {
		if members[i].QueueItemID == queueItemID {
			members[i].NoRow = true
		}
	}
}

// unconfirmedFlushItemFromPending is the restore form of a pending send the
// provider never consumed: its identity and whichever retained copy it holds.
// A direct send retains none; its row is in the store under UserItemID.
func unconfirmedFlushItemFromPending(entry pendingSend) UnconfirmedFlushItem {
	restored := UnconfirmedFlushItem{
		Uncertain:    true,
		QueueItemID:  entry.QueueItemID,
		UserItemID:   entry.AOItemID,
		EnqueuedAt:   entry.EnqueuedAt,
		JoinedParts:  entry.JoinedParts,
		QueueMembers: slices.Clone(entry.QueueMembers),
	}
	if entry.DeferredItem != nil {
		item := *entry.DeferredItem
		restored.DeferredItem = &item
		restored.Message = item.Summary
	}
	if entry.QuietItem != nil {
		item := *entry.QuietItem
		restored.QuietItem = &item
		restored.Message = item.Summary
	}
	return restored
}

// selfHealEchoConsumedFlushRow retries the original confirmation, including
// placement and provider identity. Caller holds flushAnchor after teardown has
// claimed every pending entry; a consumed message never returns to the queue.
func (r *Router) selfHealEchoConsumedFlushRow(threadID string, entry pendingSend) {
	if err := r.healUserConfirmation(threadID, &entry); err != nil {
		r.providerWriteFailed(threadID, fmt.Sprintf("self-heal confirmation %s/%s", threadID, entry.AOItemID), err)
	}
}
