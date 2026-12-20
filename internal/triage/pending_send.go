package triage

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/usermessage"
)

// pending_send.go owns the pending-send correlation state used by the
// triage router. The send path registers an entry when an AO-initiated
// user message is dispatched to a provider; the matching wire
// EventUserText pops the FIFO head once Phase E lands the consumer
// path. handleTurnStart also peeks the FIFO head (non-destructively)
// to recover the dispatcher-stamped TurnIndex when the wire init
// carries no turn index (Claude system.init). wireOnlyUserTextSeen
// dedupes replay-or-self-prompt envelopes that don't correspond to
// any pending AO send.
//
// All state lives on Router (router.go). The methods here use r.mu
// (the existing Router mutex) and never introduce a separate lock; the
// pending-send maps share the same critical section as every other
// per-thread correlation map so a CleanupThread sweep is consistent
// across all of them.

// pendingSend records an AO-initiated user message awaiting wire
// confirmation. FIFO per thread; consumed when the matching wire
// EventUserText arrives. Bounded by user attention (typically 0-1
// entries per thread); swept at CleanupThread as a safety net.
//
// Placement is captured at the first consuming echo, never dispatch time.
// Confirmation retains that stable predecessor through failed writes and
// session-death repair. TurnIndex remains the dispatch-decided RESPONSE turn;
// a Claude quiet row can belong to a different display turn. See
// docs/architecture/user-message-ordering.md.
type pendingSend struct {
	AOItemID    string // opaque send-derived ID, or a legacy numeric ID
	QueueItemID string
	// QueueMembers are the queued messages the send carries
	// (PendingSendExpectation.QueueMembers); QueueItemID is the first's.
	QueueMembers []FlushQueueMember
	TurnIndex    int
	EnqueuedAt   int64
	DeferredItem *store.Item
	QuietItem    *store.Item

	// Shape is the send's grammar class, stamped by whichever registrar
	// the send path called. It is the authoritative flush classifier
	// (readers branch on `Shape == sendShapeFlush`) and it is pinned to
	// the App layer's id grammar by the registration-time assertion in
	// send_shape.go.
	Shape sendShape
	// ExpectedProviderItemID is the wire id the send's echo will carry,
	// when the app knows it at dispatch time. Claude-family sends mint a
	// uuidv4 and pass it as the outbound envelope's top-level `uuid`; the
	// CLI echoes it verbatim (verified for direct sends on 2.1.150 and
	// for queued mid-turn sends on 2.1.202; see claude-wire.md
	// §Outbound user message). An entry carrying this id
	// is consumed by ID EQUALITY only, so a provider-injected user
	// envelope (whose uuid the CLI minted) can never pop it: the
	// injection-during-queue-wait collision. Empty for Codex (item ids
	// are provider-assigned, unknowable at send time), which keeps the
	// FIFO head-pop semantics.
	ExpectedProviderItemID string

	// ExpectedClientID is the `clientUserMessageId` this send was
	// dispatched with: always the entry's own AOItemID, so the field is
	// really a flag: "this send's echo names itself". Codex threads it
	// back on the `userMessage` echo as `clientId`
	// (`TurnInput::UserInput{client_id}` → `UserMessageItem.client_id`,
	// rust-v0.149.0), which is the only identity key that works there at
	// all: item ids are provider-assigned, so ExpectedProviderItemID is
	// structurally unavailable.
	//
	// Set means the entry is consumable ONLY by an echo carrying this
	// client id. An echo with NO client id must skip it, head or not:
	// that shape is either another producer's row off the provider's own
	// queue or a pre-identity send, and FIFO-popping an entry that is
	// waiting to name itself lets a direct-send echo pop a queued entry,
	// stamping one message onto the other's row and leaving the real echo
	// to persist as injected context.
	// Empty for Claude-family sends (identity is
	// ExpectedProviderItemID) and for any Codex send predating the
	// stamp, both of which keep the FIFO head-pop.
	ExpectedClientID string

	// ExpectedContentBlockDigest is the per-block fingerprint of the content
	// blocks this send put on the wire, when the provider adapter could
	// supply one (headless Claude flush sends do; everything else leaves it
	// empty and the comparison simply never runs).
	//
	// The echo carries the same fingerprint of what the provider actually
	// acknowledged (provider.MetaUserContentBlockDigestKey), so an echo whose
	// blocks are a strict SUPERSET of this (ending with it, and prefixed by
	// the digests of earlier flush sends on the thread) is the Claude CLI's
	// queue-boundary merge rather than this message's own ack. See
	// claude_merge_fold.go.
	ExpectedContentBlockDigest []string

	// JoinedParts are a joined message's members as they appear in its
	// text, which a session-death restore splits it by.
	JoinedParts []agentmeta.JoinedPart

	// TurnInput marks a flush send that went out as the input of a turn it
	// starts, not as input waiting in a running turn. Codex discards only
	// the latter at turn/interrupt, so the post-interrupt resend skips it.
	TurnInput bool

	// InterruptedTurnIndex is the logical turn that was open when a
	// user interrupt claimed this entry (-1 when none has). Stamped
	// before the interrupt because a provider can echo the input
	// while the interrupt is in flight.
	// Only the predecessor cut by this Stop ends as interrupted.
	InterruptedTurnIndex int

	// EchoConsumed marks an entry that was reinserted after its echo's
	// store write failed: the provider PROVABLY consumed the message
	// (the echo arrived), only AO's write didn't stick. A session-death
	// drain must not hand such an entry back as restorable: restoring
	// it to the draft/queue would re-send a message the resumed
	// transcript already contains, duplicating it in provider context. The
	// drain instead self-heals the timeline row from the retained copy and
	// drops the entry.
	EchoConsumed bool

	// EchoProviderItemID / EchoParentUUID carry the consumed echo's
	// wire identity across a failed write: handleUserText stashes them
	// on the popped entry before dispatching to the fallible handlers,
	// so a reinserted EchoConsumed entry still knows the transcript
	// uuid and parent that the failed stamp lost. The session-death
	// self-heal merges them into the healed row (and its anchor):
	// without them the healed row has no slice anchor and a later
	// revert degrades to the ordinal fallback, or full-clones, while
	// the provider transcript still contains the message.
	EchoProviderItemID string
	EchoParentUUID     string

	// AnchorRecordedAtEcho marks an entry whose confirmed-hook message
	// anchor was recorded on the FIRST echo's failure path (the row
	// existed; only the stamp write failed). That first echo is the
	// true consumption boundary, so a retry's success path must not
	// run the hook again: it only folds the retry's provider ids
	// into the existing anchor via UpdateMessageAnchorProviderIDs.
	AnchorRecordedAtEcho bool

	// OpenedTurn marks an entry whose TurnIndex a provider turn start
	// already used. The entry still awaits confirmation, but it can never
	// open another turn: a later start belongs to a later send or to the
	// provider, and reusing this index would reopen a turn whose rows and
	// counters are already written.
	OpenedTurn bool
	// ReopenTurn marks an entry whose earlier claim was released because the
	// claiming turn closed empty without starting or echoing this send (e.g.,
	// a Claude --resume synthetic dead-session task-notification turn). The
	// next turn that claims or echoes this send reopens the persisted turns
	// row at TurnIndex so the user message and its real reply share one turn.
	ReopenTurn bool

	// Started records Claude's command_lifecycle `started` for this send:
	// the message reached the model. It decides what the send's terminal
	// lifecycle state means (handleCommandLifecycle).
	Started bool
	// StartedAtClaim records whether `started` had arrived when a turn
	// start took this send: the provider opened that turn for it. A turn
	// that took it without one (a provider-started wake, or a provider with
	// no lifecycle frames) is weaker evidence of where it is answered.
	StartedAtClaim bool

	// DeliveryReported records that the app was told which turn this send
	// was delivered into (send_delivery.go). The first delivery signal
	// decides; a later one for the same send changes nothing.
	DeliveryReported bool

	// WrittenDuringTurn is the logical turn open when the send was
	// registered, or -1 when none was. A delivery into that same turn
	// joined a turn someone else started; a delivery into any other turn
	// is one the provider opened for this message (SendDelivery.OwnTurn).
	WrittenDuringTurn int

	// Members is PendingSendExpectation.Members.
	Members []string

	// OpensSession is PendingSendExpectation.OpensSession.
	OpensSession int
	FirstMessage bool

	Confirmation *userMessageConfirmation
}

type PendingFlushItemSnapshot struct {
	QueueItemID string
	UserItemID  string
	Message     string
	// UserMeta is decoded at the app boundary for the send identity.
	UserMeta string
}

// PendingSendSnapshot is the test-visible projection of a pendingSend entry.
type PendingSendSnapshot struct {
	AOItemID    string
	TurnIndex   int
	HasDeferred bool
	// ExpectedProviderItemID is the client-minted uuid the provider echo must
	// carry to consume this entry (empty when the send used FIFO matching).
	// Integration tests fabricate echoes with this value.
	ExpectedProviderItemID string
}

// PeekPendingSendHeadForTest returns a snapshot of the FIFO head for threadID.
// Exported for integration tests in `internal/app` that verify the turn-index
// split between persist and response turns.
func (r *Router) PeekPendingSendHeadForTest(threadID string) (PendingSendSnapshot, bool) {
	head, ok := r.peekPendingSendHead(threadID)
	if !ok {
		return PendingSendSnapshot{}, false
	}
	return PendingSendSnapshot{
		AOItemID:               head.AOItemID,
		TurnIndex:              head.TurnIndex,
		HasDeferred:            head.DeferredItem != nil,
		ExpectedProviderItemID: head.ExpectedProviderItemID,
	}, true
}

// PendingSendsForTest returns snapshots of every FIFO entry for threadID, in
// order. Exported for integration tests in `internal/app` that dispatch
// several sends and drive each one's echo.
func (r *Router) PendingSendsForTest(threadID string) []PendingSendSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	queue := r.pendingSendsLocked(threadID)
	out := make([]PendingSendSnapshot, 0, len(queue))
	for _, send := range queue {
		out = append(out, PendingSendSnapshot{
			AOItemID:               send.AOItemID,
			TurnIndex:              send.TurnIndex,
			HasDeferred:            send.DeferredItem != nil,
			ExpectedProviderItemID: send.ExpectedProviderItemID,
		})
	}
	return out
}

// PendingSendExpectation names the wire identity a send's echo will carry
// back, so the registry can consume the entry by IDENTITY rather than by
// position. The two axes are per-provider and mutually exclusive in
// practice, but the struct does not enforce that: a provider that grows
// both is a stronger match, not a contradiction.
//
// Registering with the zero value is the historical FIFO behaviour and
// stays available for a send whose echo names nothing.
type PendingSendExpectation struct {
	// ProviderItemID is the app-minted uuid the CLI echoes verbatim as
	// the envelope's top-level id (Claude family). See
	// pendingSend.ExpectedProviderItemID.
	ProviderItemID string

	// ByClientID marks a send dispatched with `clientUserMessageId` set
	// to the entry's own AOItemID: every Codex `turn/start` and
	// `turn/steer`. The registrar copies the AOItemID into
	// pendingSend.ExpectedClientID, so the caller never restates it and
	// the two can never disagree. See pendingSend.ExpectedClientID for
	// what it costs an echo that carries no client id.
	ByClientID bool

	// ContentBlockDigest is the per-block fingerprint of the content blocks
	// this send writes to the provider. Supplied only where the provider can
	// acknowledge a message that contains MORE than what was sent under its
	// id: headless Claude's queue-boundary merge. See
	// pendingSend.ExpectedContentBlockDigest.
	ContentBlockDigest []string

	// JoinedParts are the members of a joined message as they appear in its
	// text (agentmeta.JoinedPart). They match no echo: a session-death
	// restore splits the message by them (UnconfirmedFlushItem.JoinedParts).
	JoinedParts []agentmeta.JoinedPart

	// Members is the send id of every message the send carries, in order,
	// "" for one sent without (usermessage.MemberSendIDs). Its delivery
	// names them (SendDelivery.Members).
	Members []string

	// QueueMembers are the queued messages a flush send carries, in order,
	// one per queue row it was dispatched from (FlushQueueMember). Empty
	// for a send of one queued message, which is its queue item's.
	QueueMembers []FlushQueueMember

	// OpensSession is the end turn of the closed session whose switch's
	// opening block the send carries (usermessage.Meta.OpensSession), 0
	// for one that carries none. Its delivery names it
	// (SendDelivery.OpensSession), and while it is registered the opening
	// is in flight (OpeningInFlight).
	OpensSession int
	FirstMessage bool
}

// RegisterPendingSendWithExpectation registers a direct send: the
// turn-opening `user:<turnIndex>` row. The echo
// consumes the entry by the identity `expect` declares: ProviderItemID
// for the Claude family, {ByClientID: true} for every Codex send and
// steer, and the zero value for a send whose echo names nothing
// (claude-tui); that entry falls back to FIFO consumption.
// EnqueuedAt is stamped from time.Now here: Phase E uses it for
// diagnostics on stranded entries and the wall clock at the register
// call is the natural reference.
func (r *Router) RegisterPendingSendWithExpectation(threadID, aoItemID string, turnIndex int, expect PendingSendExpectation) {
	r.registerPendingSend(threadID, aoItemID, turnIndex, "", 0, nil, nil, expect, sendShapeDirect, false)
}

// RegisterPendingSteerSendWithExpectation registers a mid-turn Codex
// steer (`user:<turn>:steer:<n>`). Structurally identical to a direct
// send (the row is already persisted at its intended slot and must
// never be repositioned) but a DISTINCT shape, because "already
// placed" is the only thing the two have in common and a steer is not a
// turn opener.
func (r *Router) RegisterPendingSteerSendWithExpectation(threadID, aoItemID string, turnIndex int, expect PendingSendExpectation) {
	r.registerPendingSend(threadID, aoItemID, turnIndex, "", 0, nil, nil, expect, sendShapeSteer, false)
}

// RegisterPendingDeferredSteerSendWithExpectation registers a mid-turn
// steer whose row does not exist yet: item is persisted when the provider's
// echo confirms it, at the position the echo names, exactly as a deferred
// flush row is. Until then there is no row to show on a reload or to take
// back at boot. It never opens a turn, and a teardown that finds it
// unconfirmed drops it (takeUnconfirmedFlushSendsLocked): the message was
// written by the app, not typed by the person, so it is never handed to the
// composer.
func (r *Router) RegisterPendingDeferredSteerSendWithExpectation(threadID string, item store.Item, expect PendingSendExpectation) {
	r.registerPendingSend(threadID, item.ID, item.TurnIndex, "", 0, &item, nil, expect, sendShapeSteer, false)
}

// RegisterPendingFlushSendWithExpectation registers a deferred user_text
// row whose persistence is gated on the wire echo. The row's item_index
// is recomputed at echo time (persistDeferredUserText) so the queued
// message lands after content the model emitted between dispatch and
// echo: see the pendingSend doc comment.
func (r *Router) RegisterPendingFlushSendWithExpectation(threadID, queueItemID string, item store.Item, enqueuedAt int64, expect PendingSendExpectation) {
	r.registerPendingSend(threadID, item.ID, item.TurnIndex, queueItemID, enqueuedAt, &item, nil, expect, sendShapeFlush, false)
}

// RegisterPendingFlushTurnStartWithExpectation reserves the input of a
// new turn. An interrupt must never resubmit that input as a steer.
func (r *Router) RegisterPendingFlushTurnStartWithExpectation(threadID, queueItemID string, item store.Item, enqueuedAt int64, expect PendingSendExpectation) {
	r.registerPendingSend(threadID, item.ID, item.TurnIndex, queueItemID, enqueuedAt, &item, nil, expect, sendShapeFlush, true)
}

// RegisterPendingQuietFlushSendWithExpectation is the quiet-flush
// registration: the row was already persisted (eager persist) and the
// echo only confirms it, at the caller-chosen turnIndex.
func (r *Router) RegisterPendingQuietFlushSendWithExpectation(threadID, queueItemID string, item store.Item, turnIndex int, enqueuedAt int64, expect PendingSendExpectation) {
	r.registerPendingSend(threadID, item.ID, turnIndex, queueItemID, enqueuedAt, nil, &item, expect, sendShapeFlush, false)
}

// queueMembersOf is the queued messages a send of queue item queueItemID
// carries: members when its dispatch named them, or the one item.
func queueMembersOf(queueItemID string, members []FlushQueueMember) []FlushQueueMember {
	if len(members) > 0 {
		return slices.Clone(members)
	}
	if queueItemID == "" {
		return nil
	}
	return []FlushQueueMember{{QueueItemID: queueItemID}}
}

func (r *Router) registerPendingSend(threadID, aoItemID string, turnIndex int, queueItemID string, enqueuedAt int64, deferredItem, quietItem *store.Item, expect PendingSendExpectation, shape sendShape, turnInput bool) {
	if threadID == "" || aoItemID == "" {
		return
	}
	assertSendShapeMatchesID(threadID, aoItemID, shape)
	if enqueuedAt == 0 {
		enqueuedAt = time.Now().UnixMilli()
	}
	// The expected client id is never a caller-supplied value: it IS the
	// AO row id that went on the wire as `clientUserMessageId`, so
	// deriving it here is what keeps the dispatched id and the expected
	// one from drifting apart.
	expectedClientID := ""
	if expect.ByClientID {
		expectedClientID = aoItemID
	}
	r.mu.Lock()
	st := r.state(threadID)
	writtenDuring := -1
	if st.openTurnSet {
		writtenDuring = st.openTurn
	}
	st.pendingSends = append(st.pendingSends, pendingSend{
		AOItemID:                   aoItemID,
		QueueItemID:                queueItemID,
		TurnIndex:                  turnIndex,
		EnqueuedAt:                 enqueuedAt,
		DeferredItem:               deferredItem,
		QuietItem:                  quietItem,
		ExpectedProviderItemID:     expect.ProviderItemID,
		ExpectedClientID:           expectedClientID,
		ExpectedContentBlockDigest: expect.ContentBlockDigest,
		JoinedParts:                expect.JoinedParts,
		Shape:                      shape,
		TurnInput:                  turnInput,
		InterruptedTurnIndex:       -1,
		WrittenDuringTurn:          writtenDuring,
		Members:                    expect.Members,
		QueueMembers:               queueMembersOf(queueItemID, expect.QueueMembers),
		OpensSession:               expect.OpensSession, FirstMessage: expect.FirstMessage,
	})
	// The ledger outlives the FIFO entry on purpose: a merge is recognised
	// from the SURVIVOR's echo, by which time the earlier members' entries
	// have already been consumed by their own merged-away echoes.
	if shape == sendShapeFlush {
		st.recordFlushSendDigest(aoItemID, expect.ContentBlockDigest)
	}
	r.noteSendsPendingLocked(threadID)
	r.mu.Unlock()
}

// HasPendingSendForThread reports whether the FIFO holds at least one
// entry for threadID. Used by handleInit's Phase F gate to decide
// whether an incoming wire init corresponds to an AO send still
// awaiting confirmation. Read-only: does not mutate state. Exported
// so the send-failure cleanup path in app_send.go (and tests in
// package main) can verify the marker is in the expected state.
func (r *Router) HasPendingSendForThread(threadID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pendingSendsLocked(threadID)) > 0
}

// OpeningInFlight reports whether a send registered on threadID carries the
// opening of the session that starts at endTurn and may still be taken in:
// written, or about to be, neither accepted, which records the opening as
// taken, nor refused, and its turn, if one opened for it, still open or
// still opening (threadState.startClaim). An entry outlives a turn that
// ended without its confirmation, in case a late one arrives
// (canOpenTurn); that turn did not take the message in as far as anything
// shows, so the opening is not in flight.
func (r *Router) OpeningInFlight(threadID string, endTurn int) bool {
	if r == nil || endTurn <= 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	for _, send := range st.pendingSends {
		if send.OpensSession != endTurn {
			continue
		}
		if !send.OpenedTurn || (st.openTurnSet && st.openTurn == send.TurnIndex) ||
			(st.startClaimSet && st.startClaim == send.TurnIndex) {
			return true
		}
	}
	return false
}

// HasPendingSend reports whether aoItemID's send is registered on threadID.
// A session teardown clears the registry, so a send registered against a
// session that was replaced before its provider write registers again.
func (r *Router) HasPendingSend(threadID, aoItemID string) bool {
	_, ok := r.peekPendingSendByItemID(threadID, aoItemID)
	return ok
}

// peekPendingSendHead returns the FIFO head for threadID without
// popping it. Used by resolveTurnIndexOnStart to recover the
// dispatcher-stamped TurnIndex when the wire init carries no turn
// index (Claude system.init). The pop stays owned by handleUserText
// so this read-only peek can't strand the marker before the matching
// wire user_text echo arrives. Returns (zero, false) when no entry
// exists.
func (r *Router) peekPendingSendHead(threadID string) (pendingSend, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	queue := r.pendingSendsLocked(threadID)
	if len(queue) == 0 {
		return pendingSend{}, false
	}
	return queue[0], true
}

// claimTurnOpeningPendingSend returns the dispatcher-stamped TurnIndex of the
// first entry that can still open a turn and marks it OpenedTurn. An entry
// whose confirmation never arrives is then skipped by every later turn start
// instead of handing each one the same stale index. reopen is true when the
// entry was previously unclaimed from an empty provider-initiated turn and
// must reopen its persisted turns row.
func (r *Router) claimTurnOpeningPendingSend(threadID string) (int, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	queue := r.pendingSendsLocked(threadID)
	for i := range queue {
		if queue[i].canOpenTurn() {
			reopen := queue[i].ReopenTurn
			st := r.state(threadID)
			st.startClaim, st.startClaimSet = queue[i].TurnIndex, true
			queue[i].OpenedTurn = true
			queue[i].StartedAtClaim = queue[i].Started
			queue[i].ReopenTurn = false
			return queue[i].TurnIndex, reopen, true
		}
	}
	return 0, false, false
}

// unclaimEmptyTurnPendingSend releases a pending send's claim on turnIndex
// when turnIndex closed with no stop_reason, no error, no assistant message,
// and no provider output, while the send was neither started nor echoed. This
// happens on Claude --resume when the CLI drains a dead-session
// <task-notification> in a 1-3 ms empty turn ahead of stdin: releasing the
// claim prevents premature receipt settlement on the empty turn and lets the
// real turn reclaim the send's TurnIndex cleanly.
func (r *Router) unclaimEmptyTurnPendingSend(threadID string, turnIndex int, sessionToken string) bool {
	r.mu.Lock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		r.mu.Unlock()
		return false
	}
	st := r.threadStateIfPresent(threadID)
	eligible := false
	if st != nil {
		for i := range st.pendingSends {
			entry := &st.pendingSends[i]
			if entry.OpenedTurn && entry.TurnIndex == turnIndex &&
				!entry.Started && !entry.EchoConsumed && !entry.DeliveryReported && entry.ExpectedProviderItemID != "" {
				eligible = true
				break
			}
		}
	}
	r.mu.Unlock()
	if !eligible {
		return false
	}
	if r.store != nil {
		hasOutput, err := r.store.HasTurnNonUserItems(threadID, turnIndex)
		if err != nil {
			log.Printf("triage: check turn %s/%d output before unclaim: %v", threadID, turnIndex, err)
			return false
		}
		if hasOutput {
			return false
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false
	}
	st = r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	unclaimed := false
	for i := range st.pendingSends {
		entry := &st.pendingSends[i]
		if !entry.OpenedTurn || entry.TurnIndex != turnIndex {
			continue
		}
		if entry.Started || entry.EchoConsumed || entry.DeliveryReported || entry.ExpectedProviderItemID == "" {
			continue
		}
		entry.OpenedTurn = false
		entry.StartedAtClaim = false
		entry.ReopenTurn = true
		unclaimed = true
	}
	if unclaimed {
		st.reopenPendingTurn = turnIndex
		st.reopenPendingTurnSet = true
	}
	return unclaimed
}

// IsTurnOpenOrAwaitingReopen reports whether turnIndex of threadID is either
// currently open or unclaimed from an empty provider-initiated turn awaiting
// reopen by the real turn. Both flags are read under one r.mu lock, and
// setOpenTurn / openQueuedEchoTurnWithReopen transfer reopenPendingTurnSet to
// openTurnSet inside one r.mu critical section, so concurrent settlement
// passes cannot observe a gap between claim and open-turn publication.
func (r *Router) IsTurnOpenOrAwaitingReopen(threadID string, turnIndex int) bool {
	if r == nil || threadID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	if st.openTurnSet && st.openTurn == turnIndex {
		return true
	}
	return st.reopenPendingTurnSet && st.reopenPendingTurn == turnIndex
}

// PendingSendState is what the registry holds about a send the provider
// has not confirmed consuming.
type PendingSendState int

const (
	// PendingSendNone: no unconsumed entry. The provider confirmed the send
	// (its delivery, when it has one, was reported) or the entry was
	// dropped.
	PendingSendNone PendingSendState = iota
	// PendingSendWaiting: the provider has the send and no turn start ran
	// it: none took it, or the one that took it was the provider's own
	// (ranInTakingTurn). A turn that ends now did not read it.
	PendingSendWaiting
	// PendingSendClaimed: a turn start took the send as the returned turn
	// and ran it there (ranInTakingTurn).
	PendingSendClaimed
)

// PendingSendTurn reports where the send whose row is aoItemID stands, and
// for a claimed one the turn that took it. It is how a reader learns the
// turn of a send whose delivery was never reported
// (RouterConfig.SendDelivered): a provider that opens the message's turn
// and never echoes the message. It waits out a confirmation in progress.
func (r *Router) PendingSendTurn(threadID, aoItemID string) (int, PendingSendState) {
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return 0, PendingSendNone
	}
	for i := range st.pendingSends {
		entry := &st.pendingSends[i]
		if entry.AOItemID != aoItemID || entry.EchoConsumed {
			continue
		}
		if st.ranInTakingTurn(entry) {
			return entry.TurnIndex, PendingSendClaimed
		}
		return 0, PendingSendWaiting
	}
	return 0, PendingSendNone
}

// PendingSendOpensTurn reports the turn the send whose row is aoItemID
// reserved for itself, written with no turn running. ok is false for a send
// written into a running turn, which only its delivery can place
// (SendDelivery), and for a send this router no longer holds.
func (r *Router) PendingSendOpensTurn(threadID, aoItemID string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return 0, false
	}
	for i := range st.pendingSends {
		entry := &st.pendingSends[i]
		if entry.AOItemID == aoItemID {
			return entry.TurnIndex, entry.WrittenDuringTurn < 0
		}
	}
	return 0, false
}

// turnOpeningPendingSend reads the entry claimTurnOpeningPendingSend would
// claim, without claiming it.
func (r *Router) turnOpeningPendingSend(threadID string) (pendingSend, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.pendingSendsLocked(threadID) {
		if entry.canOpenTurn() {
			return entry, true
		}
	}
	return pendingSend{}, false
}

// canOpenTurn: a steer joins a running turn and never opens one, and an
// entry whose consumption was already observed (a reinsert after a failed
// write) or whose index a turn start already used has no turn left to
// open.
func (p pendingSend) canOpenTurn() bool {
	return p.Shape != sendShapeSteer && !p.OpenedTurn && !p.EchoConsumed
}

// consumePendingSendByProviderID pops the entry registered under the wire id
// providerItemID. Identity only, with none of consumeMatchingPendingSend's
// FIFO fallbacks: the caller's evidence names one send or none.
func (r *Router) consumePendingSendByProviderID(threadID, providerItemID string) (pendingSend, bool) {
	if providerItemID == "" {
		return pendingSend{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	queue := r.pendingSendsLocked(threadID)
	for i := range queue {
		if queue[i].ExpectedProviderItemID == providerItemID {
			return r.popPendingSendAtLocked(threadID, i), true
		}
	}
	return pendingSend{}, false
}

// consumeMatchingPendingSend pops the pending entry that corresponds to
// a top-level wire user echo carrying providerItemID. Two consumption
// modes, decided by how the entry was registered:
//
//   - Identity: an entry with ExpectedProviderItemID set (Claude-family
//     sends; AO mints the uuid and the CLI echoes it verbatim; verified
//     for direct sends on 2.1.150 and queued mid-turn sends on 2.1.202)
//     is consumed ONLY when the echo's id equals it.
//     A provider-injected user envelope carries a CLI-minted uuid that
//     can never equal an AO-minted one, so an injection arriving while a
//     queued send waits out a running turn (the collision window is the
//     whole remaining turn: the CLI echoes queued sends at turn pickup,
//     not enqueue) cannot pop the real send's entry.
//   - FIFO: an entry with no expected id (legacy Codex; item ids are
//     provider-assigned, unknowable at dispatch) pops at the head,
//     preserving the original ordering semantics.
//
// A third mode, client id, is documented below. It also SUBTRACTS from
// both modes above: an entry expecting a client id is invisible to an
// id-less echo, head or not.
//
// Carve-out: an echo with NO providerItemID pops the head even in
// identity mode. Injected envelopes always carry a top-level uuid, so an
// id-less echo cannot be an injection, but it IS the shape both
// downstream branches log loudly about (stuck queue-confirm, parser gap),
// and consuming keeps those diagnostics reachable instead of stranding
// the entry silently. "The head" there means the head of the entries an
// id-less echo can consume at all.
//
// Returns (zero, false) when nothing matches; handleUserText then routes
// the echo to the wire-only paths (subagent prompt / injected context).
//
// The echo's `client_id` is the third and STRONGEST key, and the only one
// that works on Codex.
//
// A Codex entry has no expected provider item id (item ids are
// provider-assigned), so it falls to FIFO, and FIFO is wrong the moment the
// provider's own queue can hold rows this app did not write. `codex queue
// --thread` writes into the same FIFO the app-server drains, so a foreign row
// AHEAD of AO's dispatches first, and its echo would pop AO's entry: the
// foreign message would be stamped onto AO's optimistic row, and AO's own echo
// would arrive later with nothing left to match and persist as injected
// provider context. Both halves of the user's transcript wrong, from one
// mismatched pop.
//
// `clientId` is what upstream threads through for exactly this
// (`TurnInput::UserInput{client_id}` → `UserMessageItem.client_id`,
// rust-v0.149.0): AO passes the optimistic row id on `thread/queue/add`, so an
// echo carrying one names the entry it belongs to. Hence:
//
//   - clientID present and equal to an entry's AOItemID → that entry, wherever
//     it sits in the queue.
//   - clientID present and matching nothing → NO match, deliberately. A client
//     id AO does not hold is not AO's message; `codex queue` mints a v7 uuid
//     and cannot collide with AO's `user:<turn>[:flush:<n>]` grammar. Falling
//     back to FIFO here would reintroduce the exact mispop above.
//   - clientID absent → the provider-item-id / FIFO rules above, over the
//     entries that are NOT waiting to be named. Every non-Codex path and every
//     pre-identity Codex session lands here.
//
// That last clause is the structural half of the fix, and it holds
// independently of how many senders stamp an id. An entry with
// ExpectedClientID set has ANNOUNCED that its echo will name it, so an echo
// carrying no client id is provably not that entry's, and both id-less modes
// must skip it, the FIFO head-pop as well as the ExpectedProviderItemID scan.
// Without the skip a direct-send echo (no `clientId` on the wire) FIFO-pops
// whatever sits at the head, such as a queued entry still
// waiting for its own `clientId` echo: the direct send's text lands on the
// queued row and the queued send's echo arrived with nothing left to match, so
// it persisted as "Injected provider context". Once every Codex send stamps an
// id the mixed case disappears; until then the skip alone already prevents it.
func (r *Router) consumeMatchingPendingSend(threadID, providerItemID, clientID string) (pendingSend, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	queue := r.pendingSendsLocked(threadID)
	if len(queue) == 0 {
		return pendingSend{}, false
	}
	if clientID != "" {
		for i := range queue {
			if queue[i].AOItemID == clientID {
				return r.popPendingSendAtLocked(threadID, i), true
			}
		}
		return pendingSend{}, false
	}
	// The head for an id-less echo is the first entry NOT expecting to be
	// named by one. Everything below reads from that entry, including the
	// identity-vs-FIFO mode decision.
	head := -1
	for i := range queue {
		if queue[i].ExpectedClientID == "" {
			head = i
			break
		}
	}
	if head < 0 {
		return pendingSend{}, false
	}
	// The claude-tui id-less-echo carve-out, and the Codex-shaped FIFO pop.
	if queue[head].ExpectedProviderItemID == "" || providerItemID == "" {
		return r.popPendingSendAtLocked(threadID, head), true
	}
	for i := range queue {
		if queue[i].ExpectedClientID != "" {
			continue
		}
		if queue[i].ExpectedProviderItemID == providerItemID {
			return r.popPendingSendAtLocked(threadID, i), true
		}
	}
	return pendingSend{}, false
}

// popPendingSendAtLocked removes and returns the entry at index i of
// threadID's queue, preserving the relative order of the survivors.
// Caller MUST hold r.mu and guarantee i is in range. Copies into a
// fresh slice so the map doesn't pin the previous backing array (which
// still references the popped entry): queues are tiny, so the
// allocation is cheap and the GC behavior is obvious.
func (r *Router) popPendingSendAtLocked(threadID string, i int) pendingSend {
	st := r.state(threadID)
	queue := st.pendingSends
	entry := queue[i]
	defer r.noteSendsPendingLocked(threadID)
	if len(queue) == 1 {
		st.pendingSends = nil
		return entry
	}
	next := make([]pendingSend, 0, len(queue)-1)
	next = append(next, queue[:i]...)
	next = append(next, queue[i+1:]...)
	st.pendingSends = next
	return entry
}

// peekPendingSendByItemID returns the entry for aoItemID without removing it.
// The queue-boundary merge fold reads a merged-away member's retained row copy
// through this before it has decided to commit; the matching pop is
// popPendingSendByItemIDLocked, run only after the fold's store write lands.
func (r *Router) peekPendingSendByItemID(threadID, aoItemID string) (pendingSend, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.pendingSendsLocked(threadID) {
		if entry.AOItemID == aoItemID {
			return entry, true
		}
	}
	return pendingSend{}, false
}

// popPendingSendByItemIDLocked removes and returns the entry for aoItemID.
// Caller holds r.mu. Unlike ClearPendingSendForFailure this is for an entry
// whose message the provider PROVABLY has (its blocks arrived on another
// message's echo), so the caller marks its wire id seen rather than treating
// it as an unsent message.
func (r *Router) popPendingSendByItemIDLocked(threadID, aoItemID string) (pendingSend, bool) {
	queue := r.pendingSendsLocked(threadID)
	for i := range queue {
		if queue[i].AOItemID == aoItemID {
			return r.popPendingSendAtLocked(threadID, i), true
		}
	}
	return pendingSend{}, false
}

// ClearPendingSendForFailure removes a single matching entry from the
// FIFO. Distinct from consumeMatchingPendingSend because failure recovery
// is not necessarily head-of-queue: a later send may be the one that
// failed (e.g. a provider write returned an error after queueing a
// follow-up). Preserves relative order of surviving entries. Exported
// because the send path in `app_send.go` (package main) calls this
// when sendToProvider fails: without it, the marker stays live and a
// later wire init would mis-route the next AO send onto a dead turn.
func (r *Router) ClearPendingSendForFailure(threadID, aoItemID string) {
	if threadID == "" || aoItemID == "" {
		return
	}
	// Anchor lock so the removal is total against an in-flight echo's
	// failure reinsert.
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return
	}
	queue := st.pendingSends
	if len(queue) == 0 {
		return
	}
	for i, entry := range queue {
		if entry.AOItemID != aoItemID {
			continue
		}
		nextLen := len(queue) - 1
		if nextLen == 0 {
			st.pendingSends = nil
		} else {
			next := make([]pendingSend, 0, nextLen)
			next = append(next, queue[:i]...)
			next = append(next, queue[i+1:]...)
			st.pendingSends = next
		}
		r.noteSendsPendingLocked(threadID)
		return
	}
}

// returnFailedInput takes back only the unacknowledged input of this
// turn. Only Codex ties a terminal to that send. Claude can still replay
// the input after a background turn fails. Steers belong to the interrupt handler.
func (r *Router) returnFailedInput(evt provider.ProviderEvent, turn int, codexOnly bool) {
	var notify func(string)
	r.clearPendingSendsMatching(evt.ThreadID, func(entry pendingSend) bool {
		if !entry.TurnInput || entry.TurnIndex != turn || entry.Started || entry.EchoConsumed ||
			(codexOnly && entry.ExpectedClientID == "") || r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
			return false
		}
		st := r.state(evt.ThreadID)
		st.undeliveredSends = append(st.undeliveredSends, unconfirmedFlushItemFromPending(entry))
		notify = r.sendUndelivered
		return true
	})
	if notify != nil {
		notify(evt.ThreadID)
	}
}

// RetireFailedPendingSendByProviderItemID settles a single unconfirmed pending
// send keyed by ExpectedProviderItemID when an async provider RPC rejects a
// prompt after Send returned nil (e.g. ACP session/prompt JSON-RPC error).
// Unrun flush sends route through retireUnrunSend so their content returns to
// the composer draft and diff review claims release; direct sends (whose row is
// already visible in the timeline above the error) are cleared from pendingSends.
func (r *Router) RetireFailedPendingSendByProviderItemID(threadID, providerItemID string) error {
	if threadID == "" || providerItemID == "" {
		return nil
	}
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	r.mu.Lock()
	st := r.threadStateIfPresent(threadID)
	if st == nil || len(st.pendingSends) == 0 {
		r.mu.Unlock()
		return nil
	}
	var matched pendingSend
	matchedIdx := -1
	for i, entry := range st.pendingSends {
		if entry.ExpectedProviderItemID == providerItemID {
			matched = entry
			matchedIdx = i
			break
		}
	}
	if matchedIdx < 0 {
		r.mu.Unlock()
		return nil
	}
	if matched.Shape == sendShapeFlush && !matched.Started && !matched.EchoConsumed {
		r.mu.Unlock()
		return r.retireUnrunSend(threadID, matched, provider.CommandCancelled)
	}
	queue := st.pendingSends
	nextLen := len(queue) - 1
	if nextLen == 0 {
		st.pendingSends = nil
	} else {
		next := make([]pendingSend, 0, nextLen)
		next = append(next, queue[:matchedIdx]...)
		next = append(next, queue[matchedIdx+1:]...)
		st.pendingSends = next
	}
	r.noteSendsPendingLocked(threadID)
	r.mu.Unlock()
	return nil
}

// ClearCancelledACPDirectSends leaves deferred input for the interrupt
// handler, which distinguishes a cancelled prompt from discarded steers.
func (r *Router) ClearCancelledACPDirectSends(threadID string, tok FlushStampToken) {
	if threadID == "" {
		return
	}
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.identity(threadID).epoch != tok.threadEpoch {
		return
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil || len(st.pendingSends) == 0 {
		return
	}
	filtered := make([]pendingSend, 0, len(st.pendingSends))
	for _, entry := range st.pendingSends {
		// TakeInterruptedFlushSends settles deferred inputs and steers.
		if entry.Shape == sendShapeFlush && entry.DeferredItem != nil {
			filtered = append(filtered, entry)
			continue
		}
	}
	if len(filtered) == 0 {
		st.pendingSends = nil
	} else {
		st.pendingSends = filtered
	}
	r.noteSendsPendingLocked(threadID)
}

// MaxPendingSendTurnIndex returns the highest TurnIndex across all
// pending send entries for threadID. Returns (0, false) when no entries
// exist. Used by the flush dispatch turn allocator to avoid assigning
// the same turn index to two messages queued during the same active
// turn: deferred items don't land in the items/turns tables until
// echo, so store.LastTurnIndex alone can't see them.
func (r *Router) MaxPendingSendTurnIndex(threadID string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pendingSendsLocked(threadID)
	if len(pending) == 0 {
		return 0, false
	}
	maxTurn := pending[0].TurnIndex
	for _, p := range pending[1:] {
		if p.TurnIndex > maxTurn {
			maxTurn = p.TurnIndex
		}
	}
	return maxTurn, true
}

// markWireOnlyUserTextSeen records a wire EventUserText whose
// providerItemID has no pending AO send to match. Returns true on the
// first sighting (caller may persist a "wire-only" timeline row),
// false on duplicates so a session-resume replay doesn't double-write.
func (r *Router) markWireOnlyUserTextSeen(threadID, providerItemID string) bool {
	if threadID == "" || providerItemID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	seen := st.wireOnlyUserTextSeen
	if seen == nil {
		seen = make(map[string]struct{})
		st.wireOnlyUserTextSeen = seen
	}
	if _, dup := seen[providerItemID]; dup {
		return false
	}
	seen[providerItemID] = struct{}{}
	return true
}

// flushAnchor returns threadID's anchor mutex, creating its identity
// record on first use. Identity records are never deleted (see the
// threadIdentity.anchorLock doc for why replacing this mutex would split
// the serialization domain).
func (r *Router) flushAnchor(threadID string) *sync.Mutex {
	return &r.identity(threadID).anchorLock
}

// isWireOnlyUserTextSeen reports whether providerItemID was already
// recorded by markWireOnlyUserTextSeen. Both echo-handling paths mark
// exactly at their durability point (row persisted / stamp committed),
// so a false here after an error means no durable write happened for
// the envelope: the caller can safely reinsert the popped pending
// entry for retry or death-drain recovery.
func (r *Router) isWireOnlyUserTextSeen(threadID, providerItemID string) bool {
	if threadID == "" || providerItemID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	_, seen := st.wireOnlyUserTextSeen[providerItemID]
	return seen
}

// reinsertPendingSendHead puts a popped pending-send entry back at the
// FIFO head after its echo handling failed before reaching a durable
// write. Head position restores the FIFO-pop semantics (the entry was
// at or ahead of the head when consumed); identity-matched entries
// don't care about position. Keeping the entry live means a
// re-delivered echo can retry instead of persisting an injected-context
// duplicate.
//
// The reinserted entry is marked EchoConsumed: the arrival of the echo
// proved the provider transcript contains the message even though AO's
// write failed, so a session-death drain must self-heal the timeline
// row from the retained copy instead of restoring the message to the
// draft; a restore would re-send content the provider context already
// has.
func (r *Router) reinsertPendingSendHead(threadID string, entry pendingSend) {
	entry.EchoConsumed = true
	r.mu.Lock()
	st := r.state(threadID)
	st.pendingSends = append([]pendingSend{entry}, st.pendingSends...)
	r.noteSendsPendingLocked(threadID)
	r.mu.Unlock()
}

// InterruptedFlush carries the pending input claimed at Stop.
type InterruptedFlush struct {
	UserItemID string
	TurnIndex  int
	Content    string
	Meta       string
	// QueueItemID and EnqueuedAt carry the original queue identity so a
	// failed Codex resend can return the message to the flush queue
	// with its Zone 1 identity and FIFO position intact.
	QueueItemID string
	EnqueuedAt  int64
	// QueueMembers are the pending send's (pendingSend.QueueMembers).
	QueueMembers []FlushQueueMember
	JoinedParts  []agentmeta.JoinedPart
}

// TakeInterruptedFlushSends claims only input discarded by this interrupt.
// The flush anchor serializes this with confirmation. An echo that won, even
// one still retrying its store write, must never cause a second delivery.
func (r *Router) TakeInterruptedFlushSends(threadID string, tok FlushStampToken, cancelTurnInput bool) (steers, cancelled []InterruptedFlush) {
	r.clearPendingSendsMatching(threadID, func(entry pendingSend) bool {
		id := r.identity(threadID)
		if id.epoch != tok.threadEpoch || id.flushStampEpoch != tok.stampEpoch || entry.Shape != sendShapeFlush || entry.DeferredItem == nil || entry.EchoConsumed || (entry.TurnInput && !cancelTurnInput) {
			return false
		}
		item := entry.DeferredItem
		flush := InterruptedFlush{UserItemID: item.ID, TurnIndex: item.TurnIndex, Content: item.Summary, Meta: item.Meta, QueueItemID: entry.QueueItemID, EnqueuedAt: entry.EnqueuedAt, QueueMembers: entry.QueueMembers, JoinedParts: entry.JoinedParts}
		if entry.TurnInput {
			cancelled = append(cancelled, flush)
		} else {
			steers = append(steers, flush)
		}
		return true
	})
	return steers, cancelled
}

// sendIDs names the messages a flush send carries, from its retained copy:
// all of a joined message's, in order. A send that retains no copy names
// none; a copy whose meta does not decode is an error, because its owners
// can then be neither confirmed nor named.
func (p pendingSend) sendIDs() ([]string, error) {
	for _, row := range []*store.Item{p.DeferredItem, p.QuietItem} {
		if row == nil {
			continue
		}
		meta, err := usermessage.FromItem(*row)
		if err != nil {
			return nil, fmt.Errorf("decode the send ids of %s: %w", row.ID, err)
		}
		if ids := sendIDsOf(meta); len(ids) > 0 {
			return ids, nil
		}
	}
	var ids []string
	for _, member := range p.Members {
		if member != "" {
			ids = append(ids, member)
		}
	}
	return ids, nil
}

// sendIDsOf is the send ids one user row's meta carries: every member's for
// a joined message.
func sendIDsOf(meta usermessage.Meta) []string {
	if len(meta.JoinedSendIDs) > 0 {
		return meta.JoinedSendIDs
	}
	if meta.SendID != "" {
		return []string{meta.SendID}
	}
	return nil
}

// FlushStampToken fences one MarkFlushSendsInterrupted call's
// follow-ups (RestoreFlushSendsInterrupted on a failed interrupt and
// taking pending steers) against concurrent interrupts and session
// replacement. Recovery drains the FIFO and deterministic IDs let a
// replacement session re-register same-ID entries that a stale
// follow-up must not touch.
type FlushStampToken struct {
	prev        map[string]int
	stampEpoch  uint64
	threadEpoch uint64
	// seq keys this Mark's interruptMarks entry so a failed interrupt's
	// restore removes exactly its own entry in any order.
	seq uint64
	// applied is a shared consumed bit (guarded by Router.mu) across copies
	// of this token, including parked unwinds, so duplicate restores are
	// rejected without keeping a router-lifetime map of every failed interrupt.
	applied *bool
}

// interruptMark is one live MarkFlushSendsInterrupted call in a
// thread's interruptMarks list: the turn it named as interrupted,
// keyed by the call's token seq so a failed interrupt's restore can
// remove exactly its own entry regardless of restore order.
type interruptMark struct {
	seq  uint64
	turn int
}

// When the interrupt request itself fails, the caller passes the
// returned token to RestoreFlushSendsInterrupted: restore, not a flat
// -1 clear: entries re-stamped by this call may carry a PRIOR
// interrupt's still-valid stamp that a wipe would destroy. The token's
// stamp epoch (bumped only when at least one entry was stamped) fences
// the restore against interrupts that are not serialized with each
// other: a stop press racing the revert path's interrupt.
func (r *Router) MarkFlushSendsInterrupted(threadID string, interruptedTurnIndex int) FlushStampToken {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pendingSendsLocked(threadID)
	var prev map[string]int
	for i := range pending {
		if pending[i].QueueItemID == "" {
			continue
		}
		if prev == nil {
			prev = make(map[string]int)
		}
		prev[pending[i].AOItemID] = pending[i].InterruptedTurnIndex
		pending[i].InterruptedTurnIndex = interruptedTurnIndex
	}
	id := r.identity(threadID)
	if prev != nil {
		id.flushStampEpoch++
	}
	r.flushStampSeq++
	// The thread-level mark list gets an entry even when nothing was
	// stamped: an entry the CLI's queue drain popped just before this
	// call is mid-persist with a -1 stamp retained, and the list is the
	// only way its openQueuedEchoTurn can still learn which turn the
	// interrupt cut.
	id.interruptMarks = append(id.interruptMarks, interruptMark{
		seq:  r.flushStampSeq,
		turn: interruptedTurnIndex,
	})
	return FlushStampToken{
		prev:        prev,
		stampEpoch:  id.flushStampEpoch,
		threadEpoch: id.epoch,
		seq:         r.flushStampSeq,
		applied:     new(bool),
	}
}

// RestoreFlushSendsInterrupted reverts MarkFlushSendsInterrupted after
// a failed interrupt request, writing back each entry's previous stamp.
// Entries consumed in the meantime are gone from the FIFO and skipped:
// their echo already settled under the tentative stamp, the safe side
// of that race (the provider provably drained them mid-interrupt).
//
// The restore applies only while the token's stamp epoch is still the
// thread's current one: a concurrent interrupt that Marked after this
// call re-stamped every surviving entry, and its stamp is live; a
// succeeded later interrupt's provenance must not be reverted by an
// earlier call's failure. A restore arriving under a newer epoch is
// PARKED instead of dropped, and an applied restore steps the epoch
// back and chains through parked epochs: overlapping interrupts that
// all fail unwind fully regardless of failure order, while an unwind
// parked under a succeeded interrupt's epoch stays (correctly)
// unreachable. A token from before a session
// replacement (thread reactivation epoch moved) no-ops entirely, and
// stale-generation parked unwinds are dropped when the chain reaches
// them.
func (r *Router) RestoreFlushSendsInterrupted(threadID string, tok FlushStampToken) {
	if tok.seq == 0 {
		// Zero-value token: no Mark ever ran for it.
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := r.identity(threadID)
	if id.epoch != tok.threadEpoch {
		return
	}
	if tok.applied != nil && *tok.applied {
		// Duplicate restore of a token that already applied: parking it
		// would let a recycled epoch chain-apply it over a fresh mark's
		// live stamp.
		return
	}
	// The thread-level mark list unwinds independently of the stamp
	// epochs: Mark appends even when it stamped no entries, so this
	// must run before every stamp-path early return.
	// Removal is seq-keyed, so overlapping failed interrupts unwind
	// correctly in any restore order.
	r.removeInterruptMarkLocked(threadID, tok.seq)
	if len(tok.prev) == 0 {
		return
	}
	if id.flushStampEpoch != tok.stampEpoch {
		if id.flushStampUnwinds == nil {
			id.flushStampUnwinds = make(map[uint64]FlushStampToken)
		}
		id.flushStampUnwinds[tok.stampEpoch] = tok
		return
	}
	r.applyFlushStampRestoreLocked(threadID, tok)
	for {
		parked, ok := id.flushStampUnwinds[id.flushStampEpoch]
		if !ok {
			return
		}
		delete(id.flushStampUnwinds, id.flushStampEpoch)
		if parked.threadEpoch != id.epoch {
			return
		}
		if parked.applied != nil && *parked.applied {
			return
		}
		r.applyFlushStampRestoreLocked(threadID, parked)
	}
}

// applyFlushStampRestoreLocked writes back one Mark call's previous
// stamps, steps the thread's stamp epoch below it, records the token as
// consumed, and removes the Mark's interrupt-mark entry (chained parked
// tokens reach here without passing the direct path's removal). Caller
// holds r.mu and has verified the epoch is current and the token
// unapplied.
func (r *Router) applyFlushStampRestoreLocked(threadID string, tok FlushStampToken) {
	pending := r.pendingSendsLocked(threadID)
	for i := range pending {
		if value, ok := tok.prev[pending[i].AOItemID]; ok {
			pending[i].InterruptedTurnIndex = value
		}
	}
	r.identity(threadID).flushStampEpoch = tok.stampEpoch - 1
	if tok.applied != nil {
		*tok.applied = true
	}
	r.removeInterruptMarkLocked(threadID, tok.seq)
}

// removeInterruptMarkLocked deletes seq's entry from the thread's
// interrupt-mark list, wherever it sits: a failed interrupt withdraws
// exactly its own claim, leaving every other live mark in place, so
// overlapping failures unwind correctly in any restore order.
// Idempotent: a duplicate removal finds nothing. Caller holds r.mu.
func (r *Router) removeInterruptMarkLocked(threadID string, seq uint64) {
	id := r.identity(threadID)
	for i := range id.interruptMarks {
		if id.interruptMarks[i].seq == seq {
			id.interruptMarks = append(id.interruptMarks[:i], id.interruptMarks[i+1:]...)
			return
		}
	}
}

// ClearPendingSendsByItemIDs removes pending send entries whose
// AOItemID matches one of the provided ids. Used by the Codex
// interrupt path to remove stranded entries whose echo will never
// arrive (Codex discards steered pending_input on turn/interrupt).
func (r *Router) ClearPendingSendsByItemIDs(threadID string, ids []string) {
	if threadID == "" || len(ids) == 0 {
		return
	}
	remove := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		remove[id] = struct{}{}
	}
	r.clearPendingSendsMatching(threadID, func(entry pendingSend) bool {
		_, drop := remove[entry.AOItemID]
		return drop
	})
}

func (r *Router) clearPendingSendsMatching(threadID string, drop func(pendingSend) bool) {
	// Serialize removal with an in-flight echo's failed-write reinsert.
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return
	}
	queue := st.pendingSends
	if len(queue) == 0 {
		return
	}
	filtered := make([]pendingSend, 0, len(queue))
	for _, entry := range queue {
		if !drop(entry) {
			filtered = append(filtered, entry)
		}
	}
	if len(filtered) == 0 {
		st.pendingSends = nil
	} else {
		st.pendingSends = filtered
	}
	r.noteSendsPendingLocked(threadID)
}

// pendingSendsLocked returns the thread's pending-send FIFO, or nil when
// the thread has none. Caller holds r.mu. In-place mutation through the
// returned slice is intentional and unchanged from the map days: the
// header shares the backing array with the stored one.
func (r *Router) pendingSendsLocked(threadID string) []pendingSend {
	if st := r.threadStateIfPresent(threadID); st != nil {
		return st.pendingSends
	}
	return nil
}
