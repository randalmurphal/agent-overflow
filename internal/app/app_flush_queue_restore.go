package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/composerdraft"
	"agent-overflow/internal/flushqueue"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
)

// This file is the RECOVERY half of the flush queue: everything that runs
// when a queued message could not complete its trip to the provider — a
// session death mid-dispatch, a definite Codex resend failure — and has to
// end up somewhere durable instead. The two destinations are the composer
// draft (restore) and the queue itself (requeue); the dispatch half lives in
// app_flush_queue.go and what remains of the PROVIDER's own queue — the legacy
// sunset and the rollback purge — in app_codex_provider_queue.go.

// restoreUnconfirmedQueueOnSessionDeathIf drains queued and unconfirmed
// flush state after a session death, restoring what it can to the composer
// draft. Items it REQUEUES instead (failed stale-row cleanup, failed draft
// restore) are also returned: a caller that runs a triage CleanupThread
// afterwards wipes the queue those items just re-entered and must
// re-register them once the cleanup has run. Callers with no subsequent
// cleanup may ignore the return.
//
// The provider event handler passes a guard. The guard runs after the thread
// action lock is held and before any queue state is drained. That makes a session token plus triage
// epoch check atomic with respect to a replacement start or send on the same
// thread.
func (a *App) restoreUnconfirmedQueueOnSessionDeathIf(
	threadID string,
	guard func() bool,
) []triage.UnconfirmedFlushItem {
	if a.triageRouter() == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		return nil
	}

	dispatchCtx := a.flushDispatchCancelContext()
	unlock, err := a.threadLocks().LockCtx(dispatchCtx, threadID)
	if err != nil {
		return nil
	}
	defer unlock()
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		return nil
	}
	if guard != nil && !guard() {
		return nil
	}
	requeued, _ := a.restoreUnconfirmedQueueLockedCtx(dispatchCtx, threadID)
	return requeued
}

// restoreUnconfirmedQueueLocked is the restore itself, for a caller that
// already holds the thread action lock: a session the app is about to stop
// for a reason other than the person's own Stop hands its queued messages
// back to the composer the same way a death does. Returns both requeued items
// and any doubly-failed untransferred items so callers running CleanupThread
// afterwards can preserve both.
func (a *App) restoreUnconfirmedQueueLocked(threadID string) (requeued, untransferred []triage.UnconfirmedFlushItem) {
	return a.restoreUnconfirmedQueueLockedCtx(context.WithoutCancel(a.lifeCtx()), threadID)
}

// restoreQueueWithSentLocked is restoreUnconfirmedQueueLocked for a send
// whose start found the session gone before its row landed: its message,
// sent, goes back to the composer with the queue, after what waited.
func (a *App) restoreQueueWithSentLocked(threadID string, sent triage.UnconfirmedFlushItem) {
	a.restoreQueueLockedCtx(context.WithoutCancel(a.lifeCtx()), threadID, &sent)
}

func (a *App) restoreUnconfirmedQueueLockedCtx(ctx context.Context, threadID string) (requeued, untransferred []triage.UnconfirmedFlushItem) {
	return a.restoreQueueLockedCtx(ctx, threadID, nil)
}

// restoreQueueLockedCtx is the restore under the thread's mutation lock.
// sent, when set, is a send's own message, restored after what waited.
func (a *App) restoreQueueLockedCtx(ctx context.Context, threadID string, sent *triage.UnconfirmedFlushItem) (requeued, untransferred []triage.UnconfirmedFlushItem) {
	unlock, err := a.threadApplication().LockMutationsCtx(ctx, threadID)
	if err != nil {
		return nil, nil
	}
	doneStore, ok := a.beginActiveStoreRestore(ctx, true)
	if !ok {
		unlock()
		return nil, nil
	}
	defer doneStore()
	restore := a.restoreQueueOwing(threadID, queueRestoredReasonSessionDied, sent)
	unlock()
	a.finishFlushRestore(threadID, restore)
	return restore.requeued, restore.requeueFailed.untransferred
}

// restoreQueueOwing is restoreUnconfirmedQueueLocked leaving the settlement
// of what the app wrote and the announcement to the caller
// (finishFlushRestore), for a caller that holds the thread's mutation lock
// (restoreFlushItemsToDraftOwing) and releases it before it settles: settling
// requeues other threads' requests, a queue write that takes that lock.
// reason is why the session ended: a session's death, or a Stop from outside
// the thread (queueRestoredReasonStopped). sent, when set, is a send's own
// message, restored after what waited.
func (a *App) restoreQueueOwing(threadID, reason string, sent *triage.UnconfirmedFlushItem) flushRestore {
	a.forgetAgentWakeTurns(threadID)
	if a.triageRouter() == nil {
		return flushRestore{}
	}
	// threadLock -> a.flushDispatch.mu is the established lock order documented
	// by RegisterQueueItem. Draining here, rather than before the thread lock,
	// keeps the guard and the destructive operation in one critical section.
	dispatchItems := a.takeFlushDispatch(threadID, false)

	drained := a.triageRouter().DrainUnconfirmedFlushItems(threadID)
	for _, item := range dispatchItems {
		drained = append(drained, unconfirmedFromQueued(item))
	}
	if sent != nil {
		drained = append(drained, *sent)
	}
	drained = dedupeUnconfirmedFlushItems(drained)
	sortByEnqueuedAt(drained)
	if len(drained) == 0 {
		return flushRestore{}
	}
	restore := a.restoreFlushItemsToDraftOwing(threadID, drained, reason)
	if len(restore.requeueFailed.untransferred) > 0 {
		a.triageRouter().ReaddUndeliveredSends(threadID, restore.requeueFailed.untransferred)
	}
	return restore
}

// restoreUndeliveredSends returns the sends Claude cancelled without running
// (command_lifecycle `cancelled` with no `started`, triage retireUnrunSend)
// to the composer in one batch, oldest first. A row one already has in the
// timeline is removed exactly as an unconsumed quiet row is.
//
// Deliberately uses flushRestoreContext() rather than a.lifeCtx() or
// a.shuttingDown: during App.Shutdown Steps 4..4a2, a.lifeCtx() is already
// cancelled while closing sessions can still emit a final command_lifecycle
// `cancelled` for a direct send (which has no durable queue row). Uncontended
// restores therefore complete and persist the composer draft before SQLite
// closes, while restores parked behind a held thread or mutation lock wake and
// exit when drainFlushDispatch cancels restoreCtx.
func (a *App) restoreUndeliveredSends(threadID string) {
	if a.flushDispatch.restoreAborted.Load() {
		return
	}
	restoreCtx := a.flushRestoreContext()
	unlock, err := a.threadLocks().LockCtx(restoreCtx, threadID)
	if err != nil {
		return
	}
	defer unlock()
	if a.flushDispatch.restoreAborted.Load() {
		return
	}
	a.restoreUndeliveredSendsLockedCtx(restoreCtx, threadID)
}

func (a *App) restoreUndeliveredSendsLockedCtx(ctx context.Context, threadID string) {
	if a.triageRouter() == nil || a.flushDispatch.restoreAborted.Load() {
		return
	}
	pending := a.triageRouter().PeekUndeliveredSends(threadID)
	if len(pending) == 0 {
		return
	}
	sortByEnqueuedAt(pending)
	a.restoreFlushItemsToDraftLockedCtxWithCommit(ctx, threadID, pending, queueRestoredReasonNotDelivered, func(restore flushRestore) {
		if restore.failed == nil {
			a.triageRouter().RemoveUndeliveredSends(threadID, pending)
			return
		}
		transferred := excludeUndeliveredItems(pending, restore.requeueFailed.untransferred)
		if len(transferred) > 0 {
			a.triageRouter().RemoveUndeliveredSends(threadID, transferred)
		}
	})
}

func excludeUndeliveredItems(all, excluded []triage.UnconfirmedFlushItem) []triage.UnconfirmedFlushItem {
	if len(excluded) == 0 {
		return all
	}
	used := make([]bool, len(excluded))
	kept := make([]triage.UnconfirmedFlushItem, 0, len(all))
	for _, item := range all {
		skip := false
		for i, ex := range excluded {
			if !used[i] && sameUnconfirmedItem(item, ex) {
				used[i] = true
				skip = true
				break
			}
		}
		if !skip {
			kept = append(kept, item)
		}
	}
	return kept
}

func sameUnconfirmedItem(a, b triage.UnconfirmedFlushItem) bool {
	if a.QuietItem != nil || b.QuietItem != nil {
		if a.QuietItem == nil || b.QuietItem == nil {
			return false
		}
		if a.QuietItem.ID != "" || b.QuietItem.ID != "" {
			return a.QuietItem.ID == b.QuietItem.ID
		}
	}
	if a.QueueItemID != "" || b.QueueItemID != "" {
		return a.QueueItemID == b.QueueItemID
	}
	if a.UserItemID != "" || b.UserItemID != "" {
		return a.UserItemID == b.UserItemID
	}
	return a.Message == b.Message && a.EnqueuedAt == b.EnqueuedAt
}

// sortByEnqueuedAt orders restored messages oldest first; an item with no
// enqueue time goes last.
func sortByEnqueuedAt(items []triage.UnconfirmedFlushItem) {
	sort.SliceStable(items, func(i, j int) bool {
		left := items[i].EnqueuedAt
		right := items[j].EnqueuedAt
		if left == 0 || right == 0 {
			return left != 0
		}
		return left < right
	})
}

// restoreFlushItemsToDraftLocked returns unconsumed messages to the composer
// draft, removing any row one already has in the timeline. Caller holds the
// thread action lock. Returns the items it requeued instead.
//
// What the app wrote is not the person's and never enters the composer
// (agentPartsNotTakenIn): a person's text joined with it goes back alone, and
// the app's messages are settled (settleNotTakenIn) once the restore of the
// rest has committed. A restore that fails requeues the items whole, the
// app's messages included, and they are still queued.
//
// A message drained from a queue goes back only while its durable row stands
// (unless it never had one, triage.QueuedFlushItem.NoRow): a withdrawal
// deleted the row of one it took back, whatever copy of it the drain found.
// The rows are read and the draft written, or the messages queued again,
// under the thread's mutation lock, which a withdrawal takes, so a message is
// withdrawn before the read or finds its row retired with the restore.
func (a *App) restoreFlushItemsToDraftLocked(threadID string, drained []triage.UnconfirmedFlushItem, reason string) []triage.UnconfirmedFlushItem {
	requeued, _ := a.restoreFlushItemsToDraftLockedCtx(context.WithoutCancel(a.lifeCtx()), threadID, drained, reason)
	return requeued
}

func (a *App) restoreFlushItemsToDraftLockedCtx(ctx context.Context, threadID string, drained []triage.UnconfirmedFlushItem, reason string) ([]triage.UnconfirmedFlushItem, bool) {
	return a.restoreFlushItemsToDraftLockedCtxWithCommit(ctx, threadID, drained, reason, nil)
}

func (a *App) restoreFlushItemsToDraftLockedCtxWithCommit(ctx context.Context, threadID string, drained []triage.UnconfirmedFlushItem, reason string, onCommitted func(flushRestore)) ([]triage.UnconfirmedFlushItem, bool) {
	unlock, err := a.lockForQueuedRowsCtx(ctx, threadID, drained)
	if err != nil {
		return nil, true
	}
	doneStore, ok := a.beginActiveStoreRestore(ctx, false)
	if !ok {
		unlock()
		return nil, true
	}
	defer doneStore()

	restore := a.restoreFlushItemsToDraftOwing(threadID, drained, reason)
	if onCommitted != nil {
		onCommitted(restore)
	}
	unlock()
	a.finishFlushRestore(threadID, restore)
	return restore.requeued, false
}

// flushRestore is a restore whose composer write, or whose requeue when that
// write failed, is done, and whose settlement of what the app wrote and
// announcement are owed (finishFlushRestore).
type flushRestore struct {
	// requeued are the items a failed restore queued again instead, as they
	// were queued; nothing else is owed then but the announcement.
	requeued []triage.UnconfirmedFlushItem
	// failed is why the composer write failed; requeueFailed is what the
	// requeue that replaced it could not write.
	failed        error
	requeueFailed requeueOutcome
	// restored is set when the composer write committed.
	restored bool
	owed     []notTakenIn
	event    QueueRestoredEvent
}

// finishFlushRestore settles what the app wrote among a committed restore's
// messages (settleNotTakenIn) and tells clients what the restore changed, or
// tells the thread why a failed one queued them again. The caller holds the
// thread action lock and not its mutation lock.
func (a *App) finishFlushRestore(threadID string, restore flushRestore) {
	a.finishFlushRestoreWithMutationsHeld(threadID, restore, false)
}

func (a *App) finishFlushRestoreWithMutationsHeld(threadID string, restore flushRestore, mutationsHeld bool) {
	a.finishRequeue(threadID, restore.requeueFailed)
	if restore.failed != nil {
		a.emitWireErrorToThread(threadID, "Could not restore queued messages: "+restore.failed.Error())
		a.emitQueueStateChanged(threadID)
		return
	}
	if !restore.restored {
		return
	}
	a.settleNotTakenInWithLock(threadID, restore.owed, mutationsHeld)
	a.emit(triage.AsyncQuestionsChangedChannel.With(triage.AsyncQuestionsChangedEvent{ThreadID: threadID}))
	a.emitQueueStateChanged(threadID)
	a.emit(providerQueueRestoredChannel.With(restore.event))
}

// restoreFlushItemsToDraftOwing is restoreFlushItemsToDraftLocked leaving
// the settlement and the announcement to finishFlushRestore. The caller holds
// the thread's mutation lock when drained holds a queued message with a
// durable row (lockForQueuedRows).
func (a *App) restoreFlushItemsToDraftOwing(threadID string, drained []triage.UnconfirmedFlushItem, reason string) flushRestore {
	drained, withdrawnRows := a.withoutWithdrawnQueued(threadID, drained)
	drained = a.withoutDeliveredHistory(threadID, drained)
	if len(drained) == 0 {
		// The rows of messages wholly withdrawn leave the timeline even so.
		return flushRestore{requeueFailed: requeueOutcome{retire: a.retireWithdrawnRows(threadID, withdrawnRows)}}
	}
	// The composer write, the queue rows' removal and the retire of every
	// row the messages have (a quiet row, a stale row a requeue carries, or
	// the id a deferred message's review drafts were claimed for) are one
	// store transaction (restoreQueuedDraft): a message is never in the
	// composer while its row still sits in the timeline, where a send of
	// the draft would mint a second one (round-10, R10-5), nor in neither
	// after a crash. When the write fails nothing changed, so every message
	// is requeued as it was, carrying its row's id so the redispatch retires
	// the row before persisting a fresh one (round-11, R11-1). Requeued
	// items caught still-queued by a LATER death re-enter here through
	// StaleUserItemID.
	restore, err := a.writeFlushDraft(threadID, drained, withdrawnRows, reason)
	if err != nil {
		log.Printf("flush queue: restore draft (%s) for %s: %v — requeueing the messages", reason, threadID, err)
		// Queued again under the same hold of the mutation lock as the rows
		// were read, so a withdrawal is either seen by that read or finds
		// them queued.
		requeued, outcome := a.requeueUnconfirmedFlushItemsLocked(threadID, drained, reason)
		outcome.retire = errors.Join(outcome.retire, a.retireWithdrawnRows(threadID, withdrawnRows))
		return flushRestore{requeued: requeued, failed: err, requeueFailed: outcome}
	}
	return restore
}

// writeFlushDraft is a restore's composer write: the messages' text, less
// what the app wrote (agentPartsNotTakenIn), goes to the composer, and their
// queue rows and timeline rows, with retire, go, in one store transaction
// (restoreQueuedDraft). It returns the restore owed once it committed, or
// the write's error, with nothing changed. It stamps each message with the
// timeline row its restore retires (StaleUserItemID), for a requeue that
// replaces a failed write.
func (a *App) writeFlushDraft(threadID string, drained []triage.UnconfirmedFlushItem, retire []string, reason string) (flushRestore, error) {
	retire = slices.Clone(retire)
	var queueItemIDs, userItemIDs []string
	uncertain := false
	parts := make([]composerdraft.Part, 0, len(drained))
	settlements := make([]*triage.FlushSettlement, 0, len(drained))
	var owed []notTakenIn
	for i, item := range drained {
		staleID := unconfirmedRowID(item)
		drained[i].StaleUserItemID = staleID
		if staleID != "" {
			retire = append(retire, staleID)
		}
		if item.QueueItemID != "" {
			queueItemIDs = append(queueItemIDs, item.QueueItemID)
			for _, member := range item.QueueMembers {
				if member.KeepsRow() && member.QueueItemID != item.QueueItemID {
					queueItemIDs = append(queueItemIDs, member.QueueItemID)
				}
			}
		}
		if item.UserItemID != "" {
			userItemIDs = append(userItemIDs, item.UserItemID)
		}
		part, restore, itemOwed := a.agentPartsNotTakenIn(threadID, item, a.restoredFlushDraftPart(threadID, item), reason)
		owed = append(owed, itemOwed)
		settlement := item.Settlement
		if itemOwed.dropped {
			// Nothing is told a message the Stop dropped reached the agent
			// or the composer.
			settlement = nil
		}
		if !restore {
			settlements = append(settlements, settlement)
			continue
		}
		if !emptyDraftPart(part) {
			uncertain = uncertain || (!item.Queued && !item.Discarded && reason != queueRestoredReasonNotDelivered)
			parts = append(parts, part)
			settlements = append(settlements, settlement)
		}
	}
	if len(parts) > 0 || len(retire) > 0 || len(queueItemIDs) > 0 {
		if err := a.restoreQueuedDraft(threadID, parts, store.QueueDraftRestore{
			QueueItemIDs: queueItemIDs, RetireItemIDs: retire, UnconfirmedSend: uncertain,
		}); err != nil {
			return flushRestore{}, err
		}
	}
	for _, settlement := range settlements {
		settlement.Settle("")
	}
	return flushRestore{restored: true, owed: owed, event: QueueRestoredEvent{
		ThreadID:     threadID,
		Reason:       reason,
		QueueItemIDs: queueItemIDs,
		UserItemIDs:  userItemIDs,
	}}, nil
}

// lockForQueuedRows takes the thread's mutation lock when drained holds a
// message with a durable row (hasQueueRow), whose withdrawal the restore
// must order against, and returns its release; with none it takes nothing.
func (a *App) lockForQueuedRows(threadID string, drained []triage.UnconfirmedFlushItem) func() {
	if !slices.ContainsFunc(drained, hasQueueRow) {
		return func() {}
	}
	return a.threadApplication().LockMutations(threadID)
}

func (a *App) lockForQueuedRowsCtx(ctx context.Context, threadID string, drained []triage.UnconfirmedFlushItem) (func(), error) {
	if !slices.ContainsFunc(drained, hasQueueRow) {
		return func() {}, nil
	}
	return a.threadApplication().LockMutationsCtx(ctx, threadID)
}

// hasQueueRow reports whether one of the queued messages item carries has a
// durable row for as long as it is wanted: a queued message with one, or one
// the provider was handed whose write kept it (an answer awaiting its echo).
func hasQueueRow(item triage.UnconfirmedFlushItem) bool {
	return slices.ContainsFunc(item.QueueMembers, triage.FlushQueueMember.KeepsRow)
}

// queueRowIDs are the rows the queued messages of items keep while they are
// wanted (triage.FlushQueueMember.KeepsRow).
func queueRowIDs(items []triage.UnconfirmedFlushItem) []string {
	var ids []string
	for _, item := range items {
		for _, member := range item.QueueMembers {
			if member.KeepsRow() {
				ids = append(ids, member.QueueItemID)
			}
		}
	}
	return ids
}

// withdrawnMembers names, by queue id, the queued messages of item whose rows
// a withdrawal took: one that keeps its row while it is wanted and has none.
func withdrawnMembers(item triage.UnconfirmedFlushItem, present func(string) bool) map[string]bool {
	var gone map[string]bool
	for _, member := range item.QueueMembers {
		if member.KeepsRow() && !present(member.QueueItemID) {
			if gone == nil {
				gone = make(map[string]bool)
			}
			gone[member.QueueItemID] = true
		}
	}
	return gone
}

// withoutWithdrawnQueued is drained less the queued messages whose rows are
// gone, decided for each message a joined one carries (withoutQueueMembers),
// and the timeline rows of the items nothing of which is left, which go with
// the restore. A failed read keeps every message: a message the person queued
// is not lost to a store error. The caller holds the thread's mutation lock.
func (a *App) withoutWithdrawnQueued(threadID string, drained []triage.UnconfirmedFlushItem) ([]triage.UnconfirmedFlushItem, []string) {
	ids := queueRowIDs(drained)
	if len(ids) == 0 {
		return drained, nil
	}
	present, err := a.store.FlushRecoveryRowsPresent(threadID, ids)
	if err != nil {
		log.Printf("flush queue: read which drained messages of %s are wanted: %v", threadID, err)
		return drained, nil
	}
	kept := make([]triage.UnconfirmedFlushItem, 0, len(drained))
	var withdrawnRows []string
	for _, item := range drained {
		// A message that does not split by message goes to the composer
		// whole, as the restore takes any such join (agentPartsNotTakenIn).
		rest, cut := withoutQueueMembers(threadID, item, withdrawnMembers(item, func(id string) bool { return present[id] }))
		if cut != cutGone {
			kept = append(kept, rest)
		} else if row := unconfirmedRowID(item); row != "" {
			withdrawnRows = append(withdrawnRows, row)
		}
	}
	return kept, withdrawnRows
}

// retireWithdrawnRows takes the timeline rows of messages wholly withdrawn
// out of the timeline (cleanupStaleFlushRow), joining what it could not. A
// row the store keeps as history stays with its message, which was
// delivered (store.ErrUserRowIsHistory).
func (a *App) retireWithdrawnRows(threadID string, rows []string) error {
	var failed []error
	for _, row := range rows {
		if _, err := a.cleanupStaleFlushRow(threadID, row); err != nil && !errors.Is(err, store.ErrUserRowIsHistory) {
			failed = append(failed, fmt.Errorf("%s: %w", row, err))
		}
	}
	return errors.Join(failed...)
}

// historyRows reads which of rows, timeline rows of threadID, the store keeps
// as history (store.MarkedHistoryUserRows). A failed read reports none: the
// store still refuses to take one back (store.ErrUserRowIsHistory), and the
// caller's next pass reads again.
func (a *App) historyRows(threadID string, rows []string) map[string]bool {
	if len(rows) == 0 {
		return nil
	}
	history, err := a.store.MarkedHistoryUserRows(threadID, rows)
	if err != nil {
		log.Printf("flush queue: read which rows of %s are history: %v", threadID, err)
		return nil
	}
	return history
}

// withoutDeliveredHistory is drained less the messages whose row the store
// keeps as history (store.ErrUserRowIsHistory): a later turn ran with the row
// shown as sent, so the message was delivered. It is neither taken back to
// the composer nor queued again; it settles as a dispatched message does,
// its queue rows retired with its injector's bookkeeping
// (settleDeliveredHistory).
func (a *App) withoutDeliveredHistory(threadID string, drained []triage.UnconfirmedFlushItem) []triage.UnconfirmedFlushItem {
	var rows []string
	for _, item := range drained {
		if row := unconfirmedRowID(item); row != "" {
			rows = append(rows, row)
		}
	}
	history := a.historyRows(threadID, rows)
	if len(history) == 0 {
		return drained
	}
	kept := make([]triage.UnconfirmedFlushItem, 0, len(drained))
	var delivered []triage.UnconfirmedFlushItem
	for _, item := range drained {
		if history[unconfirmedRowID(item)] {
			delivered = append(delivered, item)
		} else {
			kept = append(kept, item)
		}
	}
	a.settleDeliveredHistory(threadID, delivered)
	return kept
}

// settleDeliveredHistory settles messages whose rows are history as
// settleFlushGroup settles a dispatched group: their queue rows go in one
// statement, then each injector's bookkeeping runs, which reads from the row
// that the message was delivered.
func (a *App) settleDeliveredHistory(threadID string, delivered []triage.UnconfirmedFlushItem) {
	if len(delivered) == 0 {
		return
	}
	ids := queueRowIDs(delivered)
	for _, item := range delivered {
		if item.QueueItemID != "" && !slices.Contains(ids, item.QueueItemID) {
			ids = append(ids, item.QueueItemID)
		}
	}
	if _, err := a.store.DeleteDispatchedFlushQueueItems(ids); err != nil {
		log.Printf("flush queue: delete durable rows [%s] of %s, delivered as history: %v", strings.Join(ids, " "), threadID, err)
	}
	for _, item := range delivered {
		item.Settlement.Settle("")
	}
}

// memberCut is what withoutQueueMembers left of an item.
type memberCut int

const (
	// cutKept: the item, less the messages withdrawn.
	cutKept memberCut = iota
	// cutGone: nothing; every message it carries was withdrawn.
	cutGone
	// cutWhole: a joined message that does not split by message, which goes
	// to the composer whole (wholeToComposer).
	cutWhole
)

// withoutQueueMembers is item less the queued messages gone names by queue
// id, which were withdrawn. A joined message keeps the rest, its text, parts
// and send ids rebuilt from theirs, wherever the item holds them (its row,
// its payload, its pending send's parts); the row keeps its id, which a
// restore retires. One whose parts do not describe its text, or whose row
// does not decode, cannot be told apart by message and goes to the composer
// whole (cutWhole).
func withoutQueueMembers(threadID string, item triage.UnconfirmedFlushItem, gone map[string]bool) (triage.UnconfirmedFlushItem, memberCut) {
	if len(gone) == 0 {
		return item, cutKept
	}
	var survivors []triage.FlushQueueMember
	var goneSendIDs []string
	for _, member := range item.QueueMembers {
		if gone[member.QueueItemID] {
			goneSendIDs = append(goneSendIDs, member.SendID)
			continue
		}
		survivors = append(survivors, member)
	}
	if len(goneSendIDs) == 0 {
		return item, cutKept
	}
	if len(survivors) == 0 {
		return item, cutGone
	}
	row := unconfirmedRow(&item)
	text := item.Message
	if row != nil {
		text = row.Summary
	}
	cut, ok := cutJoinedParts(text, unconfirmedMembersOf(item).parts, goneSendIDs)
	if !ok {
		log.Printf("flush queue: a joined message of %s does not split into the messages it carries; it goes to the composer whole", threadID)
		return wholeToComposer(item, goneSendIDs), cutWhole
	}
	if row != nil {
		meta, err := usermessage.FromItem(*row)
		if err != nil {
			log.Printf("flush queue: decode the row of a joined message of %s: %v; it goes to the composer whole", threadID, err)
			return wholeToComposer(item, goneSendIDs), cutWhole
		}
		cut.apply(&meta.SendID, &meta.JoinedSendIDs, &meta.JoinedParts, &meta.Origin, &meta.OriginThread, &meta.OriginWake, &meta.TextBeforeReviewComments)
		encoded, err := usermessage.MarshalMeta(meta)
		if err != nil {
			log.Printf("flush queue: encode the row of a joined message of %s: %v; it goes to the composer whole", threadID, err)
			return wholeToComposer(item, goneSendIDs), cutWhole
		}
		rebuilt := *row
		rebuilt.Summary, rebuilt.Meta = cut.text, encoded
		*row = rebuilt
	}
	var payload flushQueuePayload
	if len(item.Payload) > 0 && json.Unmarshal(item.Payload, &payload) == nil && (len(payload.JoinedSendIDs) > 0 || len(payload.JoinedParts) > 0) {
		cut.apply(&payload.SendID, &payload.JoinedSendIDs, &payload.JoinedParts, &payload.Origin, &payload.OriginThread, &payload.OriginWake, &payload.TextBeforeReviewComments)
		if encoded, err := json.Marshal(payload); err == nil {
			item.Payload = encoded
		}
	}
	if len(item.JoinedParts) > 0 {
		item.JoinedParts = cut.joinedParts()
	}
	item.Message = cut.text
	item.QueueMembers = survivors
	if gone[item.QueueItemID] {
		item.QueueItemID = survivors[0].QueueItemID
	}
	return item, cutKept
}

// wholeToComposer is a joined message that does not split by message, as
// the composer takes it: its text whole, the withdrawn messages' included,
// for the person to read, since none of it can be told apart; it is never
// sent or queued again. Like any join that does not split
// (agentPartsNotTakenIn), what the app wrote among the rest is owed what it
// is owed, so the send ids it names lose the withdrawn ones, which their
// withdrawal answered already.
func wholeToComposer(item triage.UnconfirmedFlushItem, goneSendIDs []string) triage.UnconfirmedFlushItem {
	withdrawn := func(id string) bool { return slices.Contains(goneSendIDs, id) }
	if row := unconfirmedRow(&item); row != nil {
		if meta, err := usermessage.FromItem(*row); err == nil {
			meta.JoinedSendIDs = slices.DeleteFunc(slices.Clone(meta.JoinedSendIDs), withdrawn)
			if withdrawn(meta.SendID) {
				meta.SendID = ""
			}
			if encoded, err := usermessage.MarshalMeta(meta); err == nil {
				row.Meta = encoded
			}
		}
	}
	var payload flushQueuePayload
	if len(item.Payload) > 0 && json.Unmarshal(item.Payload, &payload) == nil {
		payload.JoinedSendIDs = slices.DeleteFunc(payload.JoinedSendIDs, withdrawn)
		if withdrawn(payload.SendID) {
			payload.SendID = ""
		}
		if encoded, err := json.Marshal(payload); err == nil {
			item.Payload = encoded
		}
	}
	return item
}

// unconfirmedRow is the timeline row an unconfirmed item holds, a copy the
// item owns: its quiet row or its deferred one, nil when it has neither.
func unconfirmedRow(item *triage.UnconfirmedFlushItem) *store.Item {
	switch {
	case item.QuietItem != nil:
		row := *item.QuietItem
		item.QuietItem = &row
		return item.QuietItem
	case item.DeferredItem != nil:
		row := *item.DeferredItem
		item.DeferredItem = &row
		return item.DeferredItem
	}
	return nil
}

// joinedCut is a joined message less some of the messages it carries: the
// text and parts of the rest, and the texts it cut.
type joinedCut struct {
	text  string
	parts []agentmeta.JoinedPart
	// cut are the texts cut, each with whether it was first or last of the
	// message at the time, for the text before review comments
	// (withoutJoinedTexts).
	cut []cutText
}

type cutText struct {
	text        string
	first, last bool
}

// cutJoinedParts cuts the members whose send ids sendIDs names out of text,
// which parts describe (agentmeta.SplitJoinedParts). ok is false when parts
// do not describe text, or a send id names no part, as one that is empty
// does.
func cutJoinedParts(text string, parts []agentmeta.JoinedPart, sendIDs []string) (joinedCut, bool) {
	texts, fits := agentmeta.SplitJoinedParts(text, parts)
	if !fits {
		return joinedCut{}, false
	}
	keep := slices.Repeat([]bool{true}, len(parts))
	for _, sendID := range sendIDs {
		at := slices.IndexFunc(parts, func(part agentmeta.JoinedPart) bool { return sendID != "" && part.SendID == sendID })
		if at < 0 || !keep[at] {
			return joinedCut{}, false
		}
		keep[at] = false
	}
	var cut joinedCut
	var kept []string
	remaining := len(parts)
	for i, part := range parts {
		if keep[i] {
			cut.parts = append(cut.parts, part)
			kept = append(kept, texts[i])
			continue
		}
		cut.cut = append(cut.cut, cutText{text: texts[i], first: len(kept) == 0, last: i == len(parts)-1 || !slices.Contains(keep[i+1:], true)})
		remaining--
	}
	if remaining == 0 {
		return joinedCut{}, false
	}
	cut.text = strings.Join(kept, agentmeta.JoinSeparator)
	return cut, true
}

// joinedParts are the parts a message of the rest records: none for one
// message, which is no longer joined.
func (c joinedCut) joinedParts() []agentmeta.JoinedPart {
	if len(c.parts) < 2 {
		return nil
	}
	return c.parts
}

// apply rewrites a row's or a payload's record of the joined message as the
// rest's: its send ids, its parts, its attribution, which a joined message
// takes from its first member, and its text before review comments.
func (c joinedCut) apply(sendID *string, joinedSendIDs *[]string, parts *[]agentmeta.JoinedPart, origin *string, originThread **agentmeta.OriginThread, originWake **agentmeta.OriginWake, textBefore **string) {
	first := c.parts[0]
	*sendID, *origin, *originThread, *originWake = first.SendID, first.Origin, first.OriginThread, first.OriginWake
	*parts = c.joinedParts()
	*joinedSendIDs = nil
	if len(c.parts) > 1 {
		for _, part := range c.parts {
			if part.SendID != "" {
				*joinedSendIDs = append(*joinedSendIDs, part.SendID)
			}
		}
	}
	if *textBefore != nil {
		if text, ok := withoutJoinedTexts(**textBefore, c.cut); ok {
			*textBefore = &text
		} else {
			*textBefore = nil
		}
	}
}

// withoutJoinedTexts cuts texts out of a joined message's text before review
// comments, in which the parts' lengths do not hold: a cut message renders
// none, so its text is there as it is, found by its place and separators.
// Leading texts come off the front in order and trailing ones off the back
// in reverse order, so each is at the end when its turn comes.
func withoutJoinedTexts(text string, cut []cutText) (string, bool) {
	sep := agentmeta.JoinSeparator
	for _, c := range cut {
		if c.first {
			if !strings.HasPrefix(text, c.text+sep) {
				return "", false
			}
			text = text[len(c.text+sep):]
		}
	}
	for i := len(cut) - 1; i >= 0; i-- {
		if c := cut[i]; c.last && !c.first {
			if !strings.HasSuffix(text, sep+c.text) {
				return "", false
			}
			text = text[:len(text)-len(sep+c.text)]
		}
	}
	for _, c := range cut {
		if !c.first && !c.last {
			if strings.Count(text, sep+c.text+sep) != 1 {
				return "", false
			}
			text = strings.Replace(text, sep+c.text+sep, sep, 1)
		}
	}
	return text, true
}

// queueRowsPresent reads which of ids are rows of threadID's queue, for a
// requeue that marks a message without one (triage.QueuedFlushItem.NoRow).
// ok is false when the read failed.
func (a *App) queueRowsPresent(threadID string, ids []string) (map[string]bool, bool) {
	present, err := a.store.FlushRecoveryRowsPresent(threadID, ids)
	if err != nil {
		log.Printf("flush queue: read which requeued messages of %s have rows: %v", threadID, err)
		return nil, false
	}
	return present, true
}

// cleanupStaleFlushRow takes back a message the provider never consumed,
// whose text is being redispatched: it removes the row the
// message has (a quietly-persisted flush row, a direct send's row) and
// returns the review drafts the message claimed to drafts, in one
// transaction (store.RetireUndeliveredUserRow), and reports them with the
// bodies the message carries. The FK cascade on message_anchors takes any
// anchor row with it. A row already gone (an earlier retry finished the
// job, or a deferred message never had one) is success.
func (a *App) cleanupStaleFlushRow(threadID, userItemID string) ([]store.DiffReviewReturnedComments, error) {
	returned, err := a.store.RetireUndeliveredUserRow(threadID, userItemID)
	if err != nil {
		return nil, err
	}
	a.announceReturnedReviewComments(returned)
	return returned, nil
}

// promoteStaleFlushRowToQueue atomically retires staleUserItemID and inserts
// queued's durable flush_queue_items row in one SQLite transaction, then
// announces any returned diff-review comments.
func (a *App) promoteStaleFlushRowToQueue(threadID string, queued triage.QueuedFlushItem, staleUserItemID string) ([]store.DiffReviewReturnedComments, error) {
	var payload flushQueuePayload
	if len(queued.Payload) > 0 {
		if err := json.Unmarshal(queued.Payload, &payload); err != nil {
			log.Printf("flush queue: decode promoted payload %s/%s for its send id: %v", threadID, queued.ID, err)
		}
	}
	returned, err := a.store.PromoteStaleUserRowToFlushQueueItem(store.FlushQueueItem{
		ID:         queued.ID,
		ThreadID:   threadID,
		SendID:     payload.SendID,
		Message:    queued.Message,
		Payload:    queued.Payload,
		EnqueuedAt: queued.EnqueuedAt,
	}, staleUserItemID)
	if err != nil {
		return nil, err
	}
	a.announceReturnedReviewComments(returned)
	return returned, nil
}

// announceReturnedReviewComments announces the review comments a retire
// returned to drafts on their threads. A PR's drafts have no thread to
// announce on; the page re-reads them itself.
func (a *App) announceReturnedReviewComments(returned []store.DiffReviewReturnedComments) {
	for _, source := range returned {
		if source.Owner.ThreadID != "" {
			a.announceDiffCommentsChanged(source.Owner.ThreadID, source.Scope, source.SourceKey)
		}
	}
}

// unconfirmedRowID is the row a message taken back from the provider has in
// the store, which its cleanup retires (cleanupStaleFlushRow): its quiet row,
// the row an earlier failed cleanup left (StaleUserItemID), or, for a
// deferred message with no row, the id its review drafts were claimed for.
// Empty for a message with neither.
func unconfirmedRowID(item triage.UnconfirmedFlushItem) string {
	if item.QuietItem != nil {
		return item.QuietItem.ID
	}
	if item.StaleUserItemID != "" {
		return item.StaleUserItemID
	}
	if item.DeferredItem != nil {
		return item.DeferredItem.ID
	}
	return ""
}

// dropUnconfirmedSends is a dropped queue's other half: the messages the
// session was sent and never confirmed, and the queued ones that still have
// a row from an earlier dispatch (dispatched, the batches dropFlushQueueLocked
// took from the worker, and triage's own queue). They go with the queue, so
// each row leaves the timeline with the review drafts its message claimed,
// and a connected client drops it (queue_restored, reason dropped). A message
// the provider did consume is confirmed instead (DrainUnconfirmedFlushItems).
// A row whose retire fails stays, and the thread shows the error.
//
// The app's messages among them are not the person's. The answers,
// reminders and completions go back to their owners through the teardown's
// held list (unconfirmedOwnedMessages), which the caller read before this
// drain; the requests wholly in one went back to their queue
// (returnRequestsAtTeardown); a loop or watch wake, an outside send or a
// worker's prompt is recorded as dropped, as a queued one is
// (noteUnconfirmedAppMessagesDropped).
//
// A send wholly other threads' requests, or wakes going on to an assistant's
// current thread, is not dropped: the teardown took it back (taken), and its
// give-back removes its row before it queues them again
// (giveBackTeardownRequests), or leaves the row for the boot when it is
// refused.
func (a *App) dropUnconfirmedSends(threadID string, dispatched []triage.QueuedFlushItem, taken teardownRequests) {
	if a.triageRouter() == nil {
		return
	}
	drained := a.triageRouter().DrainUnconfirmedFlushItems(threadID)
	for _, item := range dispatched {
		if item.StaleUserItemID != "" {
			drained = append(drained, triage.UnconfirmedFlushItem{QueueItemID: item.ID, Payload: item.Payload, StaleUserItemID: item.StaleUserItemID})
		}
	}
	// A message whose row is history was delivered: the drop leaves it.
	drained = a.withoutDeliveredHistory(threadID, drained)
	var queueItemIDs, userItemIDs []string
	var failed []error
	for _, item := range drained {
		rowID := unconfirmedRowID(item)
		if rowID == "" || taken.tookSend(item) {
			continue
		}
		a.noteUnconfirmedAppMessagesDropped(threadID, item)
		returned, err := a.store.RetireUndeliveredUserRow(threadID, rowID)
		if errors.Is(err, store.ErrUserRowIsHistory) {
			// It became history after the read above: delivered, and kept.
			continue
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", rowID, err))
			continue
		}
		a.announceReturnedReviewComments(returned)
		if item.QuietItem == nil && item.StaleUserItemID == "" {
			// A deferred message never had a row to remove.
			continue
		}
		if item.QueueItemID != "" {
			queueItemIDs = append(queueItemIDs, item.QueueItemID)
		}
		userItemIDs = append(userItemIDs, rowID)
	}
	if len(failed) > 0 {
		err := errors.Join(failed...)
		log.Printf("flush queue: drop unconfirmed sends of %s: %v", threadID, err)
		a.emitErrorToThread(threadID, "A message the stopped session never confirmed could not be removed from the timeline: "+err.Error())
	}
	if len(userItemIDs) == 0 {
		return
	}
	a.emit(providerQueueRestoredChannel.With(QueueRestoredEvent{
		ThreadID:     threadID,
		Reason:       queueRestoredReasonDropped,
		QueueItemIDs: queueItemIDs,
		UserItemIDs:  userItemIDs,
	}))
}

// noteUnconfirmedAppMessagesDropped records the loop and watch wakes, outside
// sends and workers' prompts an unconfirmed message carries as a wholesale
// drop records queued ones (noteAgentWakesDropped): a wake's row records
// `not delivered` and a watch keeps its text, a worker's prompt goes back to
// the user in the worker, and an outside send leaves its thread a notice.
// An assistant's opening goes with the drop, as a queued one does. Answers,
// reminders, completions and requests are the teardown's to give back; a
// person's text goes with the drop.
func (a *App) noteUnconfirmedAppMessagesDropped(threadID string, item triage.UnconfirmedFlushItem) {
	members := unconfirmedMembersOf(item)
	if !slices.ContainsFunc(members.ids, func(id string) bool { return agentAppPartRoot(id) != "" }) {
		return
	}
	messages, _, _ := splitSessionEndParts(members)
	for _, id := range members.ids {
		switch {
		case agentAppPartRoot(id) == "":
		case a.handBackWorkerPromptWake(id):
		case strings.HasPrefix(id, agentSendIDRoot):
			a.noteAgentSendNotDelivered(threadID, "the thread's queue was cleared before the agent took it in")
		default:
			if wakeID, _, ok := agentWakeFromSendID(id); ok {
				a.noteAgentWakeUndelivered(threadID, wakeID, agentWakeOutcomeDropped, messages[id].Text())
			}
		}
	}
}

// restoreEagerPersistedFlushesToDraft returns eagerly-persisted
// interrupt rows to the composer draft after a definite Codex resend
// failure: the store rows are deleted and
// the content lands back in the composer, merged ahead of any draft
// text the user already typed. This mirrors the Codex TUI, whose
// recovery posture for input the model never consumed is
// restore-to-composer, not leave-as-history (input_restore.rs
// drain_pending_messages_for_restore).
//
// The composer write and the retire of the rows are one store transaction
// (restoreQueuedDraft), as in the session-death restore: a message is never
// in the draft while its row still sits in the timeline (round-10 R10-5),
// nor in neither after a crash. When the write fails nothing changed, and
// the messages fall back to the stale-marker requeue so the redispatch
// retires the rows.
func (a *App) restoreEagerPersistedFlushesToDraft(threadID string, persisted []triage.EagerPersistedFlush) {
	a.restoreEagerPersistedFlushesForReason(threadID, persisted, queueRestoredReasonResendFailed)
}

// The three `provider:queue_restored` reasons this restore emits.
//
// They are not interchangeable labels for one event. The first says a send AO
// attempted came back as a definite failure; the second says nothing will
// ever run the message — a legacy row an older build left with the Codex
// queue, which a session start has now taken back out (or which that queue
// never had); the third says the provider DID have it and a
// rollback took it back out before refusing, so the message the user typed
// exists nowhere else. The frontend does the same thing with all three today,
// but a user asking "why is this back in my composer" has different answers,
// and folding them would make the others indistinguishable from a provider
// that refused the message.
const (
	queueRestoredReasonSessionDied  = "session_died"
	queueRestoredReasonNotDelivered = "not_delivered"
	// A Stop from outside the thread ended its session: a spawner's Agents
	// tray or thread_cancel. Only the person's text goes back to the
	// composer; what the app wrote goes back to its owner, or, with none to
	// go back to, is dropped (agentPartsNotTakenIn).
	queueRestoredReasonStopped = "stopped"
	// The thread had no session for a message queued on it, and starting
	// one failed.
	queueRestoredReasonSessionStartFailed = "session_start_failed"
	queueRestoredReasonResendFailed       = "resend_failed"
	queueRestoredReasonNeverQueued        = "provider_queue_never_taken"
	queueRestoredReasonPurgeAborted       = "provider_queue_purge_aborted"
	// A Stop dropped the queue: the rows named left the timeline and their
	// text went nowhere (dropUnconfirmedSends).
	queueRestoredReasonDropped = "dropped"
	// queueRestoredReasonRequestRequeued removes the rows of other threads'
	// requests a teardown took back before the agent took them in; their
	// messages are queued again rather than restored to the composer
	// (giveBackTeardownRequests).
	queueRestoredReasonRequestRequeued = "request_requeued"
)

// restoreEagerPersistedFlushesForReason is the body, parameterised by the
// reason that reaches the frontend. What the app wrote is settled as a
// session end settles it (agentPartsNotTakenIn), once the draft has
// committed.
func (a *App) restoreEagerPersistedFlushesForReason(
	threadID string, persisted []triage.EagerPersistedFlush, reason string,
) {
	if len(persisted) == 0 {
		return
	}
	queueItemIDs := make([]string, 0, len(persisted))
	userItemIDs := make([]string, 0, len(persisted))
	parts := make([]composerdraft.Part, 0, len(persisted))
	var owed []notTakenIn
	for _, p := range persisted {
		if p.QueueItemID != "" {
			queueItemIDs = append(queueItemIDs, p.QueueItemID)
		}
		userItemIDs = append(userItemIDs, p.UserItemID)
		row := store.Item{ThreadID: threadID, ID: p.UserItemID, Summary: p.Content, Meta: p.Meta}
		part, restore, itemOwed := a.agentPartsNotTakenIn(threadID, triage.UnconfirmedFlushItem{
			QueueItemID: p.QueueItemID, UserItemID: p.UserItemID, EnqueuedAt: p.EnqueuedAt, QuietItem: &row,
		}, draftPartFromUserItem(row), reason)
		owed = append(owed, itemOwed)
		if restore && !emptyDraftPart(part) {
			parts = append(parts, part)
		}
	}
	if err := a.restoreQueuedDraft(threadID, parts, store.QueueDraftRestore{
		QueueItemIDs: queueItemIDs, RetireItemIDs: userItemIDs,
		UnconfirmedSend: reason == queueRestoredReasonSessionDied && len(parts) > 0,
	}); err != nil {
		if reason == queueRestoredReasonSessionDied {
			// The recovery rows remain for boot. Never retry a possible delivery.
			a.finishFlushRestore(threadID, flushRestore{failed: err})
			return
		}
		// Nothing was written: every row and its review comments are as
		// they were, so the messages go back on the queue naming their rows.
		log.Printf("flush queue: restore draft after failed resend for %s: %v — requeueing the messages", threadID, err)
		a.requeueEagerPersistedFlushes(threadID, persisted)
		return
	}
	a.settleNotTakenIn(threadID, owed)
	a.emit(providerQueueRestoredChannel.With(QueueRestoredEvent{
		ThreadID:     threadID,
		Reason:       reason,
		QueueItemIDs: queueItemIDs,
		UserItemIDs:  userItemIDs,
	}))
}

// requeueEagerPersistedFlushes returns eagerly-persisted interrupt
// rows to the flush queue. Since the composer-restore became the
// primary recovery for a failed Codex resend
// (restoreEagerPersistedFlushesToDraft), this is its fallback: rows
// whose restore failed keep a delivery vehicle here (round-13, CT13-2).
// Each item carries StaleUserItemID = its persisted row id so the
// redispatch's cleanup removes the eager row, and returns the review
// comments it claimed for the resend to claim again, before persisting
// again — the timeline never shows the message twice — and the payload is
// rebuilt from the row's usermessage meta so attachments and plan/diff
// provenance survive the round trip. Queue identity (QueueItemID,
// EnqueuedAt) is preserved so the Zone 1 entry reappears as the same
// message the user queued.
func (a *App) requeueEagerPersistedFlushes(threadID string, persisted []triage.EagerPersistedFlush) {
	if a.triageRouter() == nil || len(persisted) == 0 {
		return
	}
	// The provider was handed these. One whose write kept its row (an
	// answer awaiting its echo) is withdrawn once the row is gone, and is
	// read under the mutation lock a withdrawal takes; the rest have none.
	// A withdrawn one's eager row leaves the timeline. Codex sends each
	// queued message alone, so each carries one.
	rowKept := func(p triage.EagerPersistedFlush) bool {
		return slices.ContainsFunc(p.QueueMembers, triage.FlushQueueMember.KeepsRow)
	}
	var ids []string
	for _, p := range persisted {
		if rowKept(p) {
			ids = append(ids, p.QueueItemID)
		}
	}
	unlock := func() {}
	if len(ids) > 0 {
		unlock = a.threadApplication().LockMutations(threadID)
	}
	if err := a.store.SetFlushDispatch(threadID, ids, ""); err != nil {
		unlock()
		a.finishRequeue(threadID, requeueOutcome{persist: err})
		return
	}
	present, read := a.queueRowsPresent(threadID, ids)
	var withdrawnRows []string
	for _, p := range persisted {
		if rowKept(p) && read && !present[p.QueueItemID] {
			withdrawnRows = append(withdrawnRows, p.UserItemID)
			continue
		}
		payload, err := flushPayloadFromUserMeta(p.Meta)
		if err != nil {
			// Requeue anyway: the message text survives; only the
			// attachment/provenance refs on this corrupt meta are lost.
			log.Printf("flush queue: rebuild payload for requeue %s/%s: %v", threadID, p.UserItemID, err)
		}
		queueID := p.QueueItemID
		if queueID == "" {
			queueID = flushqueue.NewItemID()
		}
		// The provider never ran it, so a later turn must not make its row
		// history the retry would settle as delivered.
		if err := a.markUserRowConfirmedUnrun(threadID, p.UserItemID); err != nil {
			log.Printf("flush queue: mark requeued row %s/%s unrun: %v", threadID, p.UserItemID, err)
		}
		a.triageRouter().RegisterQueueItem(threadID, triage.QueuedFlushItem{
			ID:              queueID,
			Message:         p.Content,
			Payload:         payload,
			EnqueuedAt:      p.EnqueuedAt,
			StaleUserItemID: p.UserItemID,
			NoRow:           !rowKept(p),
		})
	}
	retireFailed := a.retireWithdrawnRows(threadID, withdrawnRows)
	unlock()
	a.finishRequeue(threadID, requeueOutcome{retire: retireFailed})
	a.emitQueueStateChanged(threadID)
}

// flushPayloadFromUserMeta rebuilds a flush-queue payload from a
// persisted user row's usermessage meta (requeuePayloadFromMeta).
func flushPayloadFromUserMeta(meta string) (json.RawMessage, error) {
	if meta == "" {
		return nil, nil
	}
	if strings.TrimSpace(meta) == "null" {
		// json.Unmarshal accepts a literal null without touching the
		// struct — corrupt meta must fail loudly, not decode as empty.
		return nil, fmt.Errorf("user meta is JSON null")
	}
	var m usermessage.Meta
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return nil, err
	}
	return json.Marshal(requeuePayloadFromMeta(m))
}

// requeuePayloadFromMeta is the payload that sends a message again from the
// row an earlier dispatch of it landed as, the inverse of the
// resolveUserMessageEnvelope -> Marshal step that dispatch ran; its text is
// the row's summary. The summary renders the revision comments the message
// carried, with what only that dispatch had (a PR's hunk excerpts, every
// joined member's comments), so the resend sends it as it is and renders
// none of them again. Plan comments stay sent with that dispatch, so their
// ids drop out: carrying them would append the excerpts a second time
// (round-14, CT14-4). The diff review comments go back to drafts with the
// row (store.RetireUndeliveredUserRow); the resend claims again the ones the
// retire returns (addReturnedReviewComments), so a comment edited since
// stays a draft, and a restore of the requeued message gives the composer
// the text before them. The source refs and diff comment ids stay so
// provenance survives on the re-persisted row.
func requeuePayloadFromMeta(m usermessage.Meta) flushQueuePayload {
	payload := flushQueuePayload{
		SourceProposedPlan:         m.SourceProposedPlan,
		RevisionSourceProposedPlan: m.RevisionSourceProposedPlan,
		RevisionSourceDiffReview:   m.RevisionSourceDiffReview,
		// Composer provenance survives the requeue. It controls both AO
		// command expansion and whether an otherwise-unexpanded leading slash
		// reaches Claude's native command router.
		ExpandComposerCommands: m.ExpandComposerCommands,
		// The send id travels with the message, not with the row it happened
		// to be in: a requeued message that is dispatched again persists a
		// fresh row, and that row is the idempotency record from then on.
		// A joined row answers for several sends, so all of them travel.
		SendID:                   m.SendID,
		JoinedSendIDs:            m.JoinedSendIDs,
		TextBeforeReviewComments: m.TextBeforeReviewComments,
		// An agent's message requeued stays the agent's, so its next row
		// is an agent row and never the person's to take back.
		Origin:       m.Origin,
		OriginThread: m.OriginThread,
		OriginWake:   m.OriginWake,
	}
	if m.TextBeforeReviewComments != nil {
		payload.RevisionSourceDiffCommentIDs = m.RevisionSourceDiffCommentIDs
	}
	for _, att := range m.Attachments {
		if id := strings.TrimSpace(att.ID); id != "" {
			payload.AttachmentIDs = append(payload.AttachmentIDs, id)
		}
	}
	return payload
}

// addReturnedReviewComments adds to the payload of a message whose text
// renders its review comments (flushQueuePayload.TextBeforeReviewComments)
// the ones a retire of its row returned, for its dispatch to claim again,
// and reports whether it added any. A payload that renders its comments at
// dispatch reads them from the drafts itself.
func addReturnedReviewComments(payload *flushQueuePayload, returned []store.DiffReviewReturnedComments) bool {
	if payload.TextBeforeReviewComments == nil {
		return false
	}
	added := false
	for _, source := range returned {
		ref := store.DiffReviewSourceRef{ThreadID: source.Owner.ThreadID, PRKey: source.Owner.PRKey, Scope: source.Scope, SourceKey: source.SourceKey}
		index := slices.IndexFunc(payload.RenderedReviewComments, func(r flushqueue.RenderedReviewComments) bool {
			return r.Source.ThreadID == ref.ThreadID && r.Source.PRKey == ref.PRKey && r.Source.Scope == ref.Scope && r.Source.SourceKey == ref.SourceKey
		})
		if index < 0 {
			index = len(payload.RenderedReviewComments)
			payload.RenderedReviewComments = append(payload.RenderedReviewComments, flushqueue.RenderedReviewComments{Source: ref})
		}
		entry := &payload.RenderedReviewComments[index]
		for _, comment := range source.Comments {
			if slices.ContainsFunc(entry.Comments, func(c store.DiffReviewCommentSnapshot) bool { return c.ID == comment.ID }) {
				continue
			}
			entry.Comments = append(entry.Comments, comment)
			added = true
		}
	}
	return added
}

// rowTextWithoutReviewComments is the text of the user row whose summary
// and meta are given, without the diff review comments rendered into it
// (usermessage.Meta.TextWithoutReviewComments): what the composer gets back
// when the message is taken back undelivered and its comments return to
// drafts.
func rowTextWithoutReviewComments(summary, meta string) string {
	decoded, err := usermessage.FromItem(store.Item{Summary: summary, Meta: meta})
	if err != nil {
		return summary
	}
	return decoded.TextWithoutReviewComments(summary)
}

// attachmentIDsFromUserMeta extracts the attachment ids recorded on a
// persisted user row's usermessage meta, for re-resolving provider
// attachments on the Codex interrupt resend (round-14, CT14-2).
func attachmentIDsFromUserMeta(meta string) ([]string, error) {
	if meta == "" {
		return nil, nil
	}
	if strings.TrimSpace(meta) == "null" {
		return nil, fmt.Errorf("user meta is JSON null")
	}
	var m usermessage.Meta
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(m.Attachments))
	for _, att := range m.Attachments {
		ids = append(ids, att.ID)
	}
	return ids, nil
}

func (a *App) restoredFlushDraftPart(threadID string, item triage.UnconfirmedFlushItem) composerdraft.Part {
	switch {
	case item.DeferredItem != nil:
		return draftPartFromUserItem(*item.DeferredItem)
	case item.QuietItem != nil:
		return draftPartFromUserItem(*item.QuietItem)
	default:
		return a.restoredDraftPartFromQueuedPayload(threadID, item)
	}
}

func dedupeUnconfirmedFlushItems(items []triage.UnconfirmedFlushItem) []triage.UnconfirmedFlushItem {
	out := make([]triage.UnconfirmedFlushItem, 0, len(items))
	indexByKey := make(map[string]int, len(items))
	for _, item := range items {
		key := item.QueueItemID
		if key == "" {
			key = item.UserItemID
		}
		if key == "" {
			out = append(out, item)
			continue
		}
		index, exists := indexByKey[key]
		if !exists {
			indexByKey[key] = len(out)
			out = append(out, item)
			continue
		}
		existing := out[index]
		settlement := triage.CombineFlushSettlements(existing.Settlement, item.Settlement)
		if unconfirmedFlushRestoreScore(item) > unconfirmedFlushRestoreScore(existing) {
			item.Settlement = settlement
			out[index] = item
		} else {
			existing.Settlement = settlement
			out[index] = existing
		}
	}
	return out
}

func unconfirmedFlushRestoreScore(item triage.UnconfirmedFlushItem) int {
	score := 0
	if item.UserItemID != "" {
		score++
	}
	if item.DeferredItem != nil {
		score += 2
	}
	if item.QuietItem != nil {
		score += 2
	}
	return score
}

// userRowSendIDs is every send id a user row answers for: a joined row's
// members, or its one send id.
func userRowSendIDs(item store.Item) []string {
	meta, err := usermessage.FromItem(item)
	if err != nil {
		return nil
	}
	if len(meta.JoinedSendIDs) > 0 {
		return meta.JoinedSendIDs
	}
	if meta.SendID != "" {
		return []string{meta.SendID}
	}
	return nil
}

// emptyDraftPart reports whether a restored part carries nothing for the
// composer to hold.
func emptyDraftPart(part composerdraft.Part) bool {
	return strings.TrimSpace(part.Content) == "" && len(part.AttachmentIDs) == 0 && part.SourceProposedPlan == nil
}

// draftPartFromQueueRow projects one durable queue row into a composer part.
// A payload that no longer decodes costs the attachment and plan references
// and NOT the message: the text is the part a person typed, and it is stored
// in its own column precisely so nothing about the payload can take it away.
func draftPartFromQueueRow(row store.FlushQueueItem) composerdraft.Part {
	var payload flushQueuePayload
	if len(row.Payload) > 0 {
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			log.Printf("flush queue: decode queued row payload %s/%s: %v", row.ThreadID, row.ID, err)
			return composerdraft.Part{Content: row.Message}
		}
	}
	return composerdraft.Part{
		Content:            row.Message,
		AttachmentIDs:      payload.AttachmentIDs,
		SourceProposedPlan: payload.SourceProposedPlan,
	}
}
