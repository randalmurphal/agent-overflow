package triage

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/store"
)

// The interrupt queue (invariant 11). A row created while a stream in its
// own scope is open waits here until that scope's streams settle, so it
// cannot take an item_index below the still-streaming tail. Each scope
// drains on its own: a main-scope row does not wait behind an agent's
// stream, and an agent's rows neither wait for nor end with a turn
// (docs/architecture/turn-lifecycle.md, §Agent-owned rows).
//
// Every drain holds the thread's drain lock across its pop and persist.
// Persisting an agent's end settles that agent's streams and drains the
// rows queued behind them inside the same hold (persistAgentEndLocked),
// so it never takes the lock again.

type queuedPersistence struct {
	item    store.Item
	payload *store.Payload
	// end is set on an agent's completion sibling: persisting it ends the
	// agent.
	end *agentEnd
	// persistAttempts counts failed drain attempts for this queued entry so
	// transient errors retry on later drains without causing infinite loops
	// on permanent write failures.
	persistAttempts int
}

const maxInterruptQueuePersistAttempts = 3

func isImmutableSettledQueuedItem(item store.Item) bool {
	return item.ToolName == "collab_agent" &&
		(item.Kind == itemKindToolCall || item.Kind == itemKindBackgroundDone) &&
		item.Status != "" && item.Status != statusRunning
}

// hasQueuedForScopeLocked reports whether st.interruptQueue currently holds
// any row in scope. Caller holds r.mu.
func hasQueuedForScopeLocked(st *threadState, scope string) bool {
	if st == nil {
		return false
	}
	for _, queued := range st.interruptQueue {
		if queued.item.ParentID == scope {
			return true
		}
	}
	return false
}

// replaceOrAppendQueued updates an existing queued entry for the same item ID
// in place or appends a new entry. An already-settled immutable Codex
// collab_agent row keeps its first outcome (matching UpsertUnsettledItem).
// Caller holds r.mu.
func replaceOrAppendQueued(st *threadState, queued queuedPersistence) {
	if queued.payload != nil && queued.item.PayloadID == "" {
		queued.item.PayloadID = queued.payload.ID
	}
	for i := len(st.interruptQueue) - 1; i >= 0; i-- {
		if st.interruptQueue[i].item.ID == queued.item.ID {
			if isImmutableSettledQueuedItem(st.interruptQueue[i].item) {
				return
			}
			if queued.payload == nil && st.interruptQueue[i].payload != nil && queued.item.PayloadID == st.interruptQueue[i].payload.ID {
				queued.payload = st.interruptQueue[i].payload
			}
			if queued.end == nil && st.interruptQueue[i].end != nil {
				queued.end = st.interruptQueue[i].end
			}
			queued.persistAttempts = 0
			st.interruptQueue[i] = queued
			return
		}
	}
	st.interruptQueue = append(st.interruptQueue, queued)
}

// removeQueuedByID drops any queued entry with the given item ID. Caller holds r.mu.
func removeQueuedByID(st *threadState, id string) {
	if len(st.interruptQueue) == 0 {
		return
	}
	kept := st.interruptQueue[:0]
	for _, q := range st.interruptQueue {
		if q.item.ID != id {
			kept = append(kept, q)
		}
	}
	for i := len(kept); i < len(st.interruptQueue); i++ {
		st.interruptQueue[i] = queuedPersistence{}
	}
	st.interruptQueue = kept
}

// maybeDeferOrPersist enforces invariant 11: a NEW row created mid-stream
// must defer its item_index until the stream it interrupts settles, so it
// can't render above the still-streaming tail (which took its lower index
// at segment start). The defer is SAME-scope only, keyed on the item's
// ParentID: a main-scope completion that deferred behind a concurrent
// subagent-scope stream drained past later main text.
func (r *Router) maybeDeferOrPersist(threadID string, item store.Item, payload *store.Payload) error {
	return r.deferOrPersist(threadID, queuedPersistence{item: item, payload: payload})
}

// deferOrPersist queues queued behind its scope's open stream or any
// same-scope retry backlog, or persists it now. Holding drainLock across the
// queue-vs-direct check and write serializes with drainQueueLocked so a row
// arriving while a drain has popped its batch and is writing/requeueing never
// overtakes that batch onto the direct write path. When the scope has no open
// stream but already holds a retry backlog, queueing behind it and kicking an
// idle drain preserves FIFO order without stranding rows once the transient
// error clears.
func (r *Router) deferOrPersist(threadID string, queued queuedPersistence) error {
	lock := r.drainLock(threadID)
	lock.Lock()
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		streamOpen := st.streamingScopeCounts[queued.item.ParentID] > 0
		backlog := hasQueuedForScopeLocked(st, queued.item.ParentID)
		if streamOpen || backlog {
			replaceOrAppendQueued(st, queued)
			r.mu.Unlock()
			if !streamOpen {
				err := r.drainQueueLocked(threadID, false, idleScopeRow)
				lock.Unlock()
				if err != nil {
					r.providerWriteFailed(threadID, "drain interrupt queue for thread "+threadID, err)
				}
				return nil
			}
			lock.Unlock()
			return nil
		}
		removeQueuedByID(st, queued.item.ID)
	}
	r.mu.Unlock()
	if queued.end == nil {
		err := r.persistItem(queued.item, queued.payload)
		lock.Unlock()
		return err
	}
	defer lock.Unlock()
	_, err := r.persistAgentEndLocked(queued.item, queued.payload, *queued.end)
	return err
}

// writtenOrQueuedItemForWrite returns row id of threadID where its latest
// write waits: queued behind an open stream, else in the store for write.
// The drain lock keeps a drain from moving the row between the two reads.
func (r *Router) writtenOrQueuedItemForWrite(threadID, id string) (store.Item, *store.Payload, bool, error) {
	lock := r.drainLock(threadID)
	lock.Lock()
	defer lock.Unlock()
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		for i := len(st.interruptQueue) - 1; i >= 0; i-- {
			if queued := st.interruptQueue[i]; queued.item.ID == id {
				item := queued.item
				if queued.payload != nil && item.PayloadID == "" {
					item.PayloadID = queued.payload.ID
				}
				r.mu.Unlock()
				return item, queued.payload, true, nil
			}
		}
	}
	r.mu.Unlock()
	persisted, found, err := r.store.GetThreadItemForWrite(threadID, id)
	if err != nil {
		return store.Item{}, nil, false, err
	}
	return persisted, nil, found, nil
}

// rowWrittenOrQueued reports whether row id of threadID is persisted or
// queued behind an open stream (deferOrPersist). The drain lock keeps a
// drain from holding the row between the two reads.
func (r *Router) rowWrittenOrQueued(threadID, id string) (bool, error) {
	lock := r.drainLock(threadID)
	lock.Lock()
	defer lock.Unlock()
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		for _, queued := range st.interruptQueue {
			if queued.item.ID == id {
				r.mu.Unlock()
				return true, nil
			}
		}
	}
	r.mu.Unlock()
	_, found, err := r.store.GetThreadItem(threadID, id)
	if err != nil {
		return false, fmt.Errorf("triage: row lookup %s/%s: %w", threadID, id, err)
	}
	return found, nil
}

// rowQueued reports whether row id waits in the thread's queue behind an
// open stream.
func (r *Router) rowQueued(threadID, id string) bool {
	lock := r.drainLock(threadID)
	lock.Lock()
	defer lock.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		for _, queued := range st.interruptQueue {
			if queued.item.ID == id {
				return true
			}
		}
	}
	return false
}

// newestStopRow is the newest completion-shaped sibling of launchID,
// parked or ending, where its write waits: queued behind an open stream,
// else in the store (Store.NewestAgentStop). A queued row is newer than
// every stored one. The drain lock keeps a drain from moving the row
// from the queue to the store between the two lookups.
func (r *Router) newestStopRow(threadID, launchID string) (store.Item, bool, error) {
	lock := r.drainLock(threadID)
	lock.Lock()
	defer lock.Unlock()
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		for i := len(st.interruptQueue) - 1; i >= 0; i-- {
			if queued := st.interruptQueue[i].item; queued.CompletionOf == launchID && queued.Kind == itemKindBackgroundDone {
				r.mu.Unlock()
				return queued, true, nil
			}
		}
	}
	r.mu.Unlock()
	stop, found, err := r.store.NewestAgentStop(threadID, launchID)
	if err != nil {
		return store.Item{}, false, fmt.Errorf("triage: newest stop of %s/%s: %w", threadID, launchID, err)
	}
	return stop, found, nil
}

// patchWrittenRow applies patch to row id of threadID where its latest
// write waits: queued behind an open stream, where the row then lands
// patched in its one write, or in the store, where it is written again.
// patch gets the row and the payload that write carries (nil for a
// stored row, whose payload meta rides on the item), and reports whether
// it changed them. Reports whether the row exists. The drain lock keeps
// a drain from moving the row from the queue to the store between the
// two lookups.
func (r *Router) patchWrittenRow(threadID, id string, patch func(item *store.Item, payload **store.Payload) bool) (bool, error) {
	lock := r.drainLock(threadID)
	lock.Lock()
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		for i := len(st.interruptQueue) - 1; i >= 0; i-- {
			if queued := &st.interruptQueue[i]; queued.item.ID == id {
				patch(&queued.item, &queued.payload)
				r.mu.Unlock()
				lock.Unlock()
				return true, nil
			}
		}
	}
	r.mu.Unlock()
	item, found, err := r.store.GetThreadItemForWrite(threadID, id)
	lock.Unlock()
	if err != nil {
		return false, fmt.Errorf("triage: row lookup %s/%s: %w", threadID, id, err)
	}
	if !found {
		return false, nil
	}
	var payload *store.Payload
	if !patch(&item, &payload) {
		return true, nil
	}
	return true, r.maybeDeferOrPersist(threadID, item, payload)
}

// hasQueuedInterruptItems reports whether any deferred persists are
// queued for threadID. The promoted-echo boundary path uses it to
// decide whether a drain (and a re-bump of the promoted row) is needed
// before sampling the turn's max item_index (round-6, R6-2).
func (r *Router) hasQueuedInterruptItems(threadID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	return st != nil && len(st.interruptQueue) > 0
}

// hasQueuedOrDrainingInterruptItemsForScope reports whether any deferred
// persists wait for scope or a drain batch is currently persisting for threadID.
func (r *Router) hasQueuedOrDrainingInterruptItemsForScope(threadID, scope string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	if st.drainingInterruptCount > 0 {
		return true
	}
	for _, queued := range st.interruptQueue {
		if queued.item.ParentID == scope {
			return true
		}
	}
	return false
}

// drainInterruptQueueIfIdle persists, in order, the queued rows whose
// scope has no open stream. Persistence failures are surfaced through
// providerWriteFailed outside drainLock.
func (r *Router) drainInterruptQueueIfIdle(threadID string) {
	lock := r.drainLock(threadID)
	lock.Lock()
	err := r.drainQueueLocked(threadID, false, idleScopeRow)
	lock.Unlock()
	if err != nil {
		r.providerWriteFailed(threadID, "drain interrupt queue for thread "+threadID, err)
	}
}

// drainScopeBeforeDirectPersist drains every ready queued row in scope
// before a synchronous write (such as handleToolStart) allocates a new
// item_index in that scope. Each pass targets only scope and strictly
// advances (committing at least one row, dropping a row that exhausted
// maxInterruptQueuePersistAttempts, or incrementing the head row's attempt
// count) while drainLock prevents new enqueues, so every row in scope gets
// its full per-row retry budget before the incoming launch persists.
func (r *Router) drainScopeBeforeDirectPersist(threadID, scope string) {
	lock := r.drainLock(threadID)
	lock.Lock()
	var errs []error
	scopeIdleRow := func(st *threadState, queued queuedPersistence) (bool, bool) {
		return queued.item.ParentID == scope && st.streamingScopeCounts[scope] == 0, false
	}
	for {
		r.mu.Lock()
		st := r.threadStateIfPresent(threadID)
		shouldDrain := st != nil && st.streamingScopeCounts[scope] == 0 && hasQueuedForScopeLocked(st, scope)
		r.mu.Unlock()
		if !shouldDrain {
			break
		}
		if err := r.drainQueueLocked(threadID, false, scopeIdleRow); err != nil {
			errs = append(errs, err)
		}
	}
	lock.Unlock()
	if err := errors.Join(errs...); err != nil {
		r.providerWriteFailed(threadID, "drain interrupt queue for thread "+threadID, err)
	}
}

// idleScopeRow drains a row once its scope has no open stream.
func idleScopeRow(st *threadState, queued queuedPersistence) (bool, bool) {
	return st.streamingScopeCounts[queued.item.ParentID] == 0, false
}

// drainLock returns threadID's drain mutex, creating its identity record
// on first use. Identity records are never deleted (see the
// threadIdentity.drainLock doc).
func (r *Router) drainLock(threadID string) *sync.Mutex {
	return &r.identity(threadID).drainLock
}

// drainTurnQueue persists the queued rows of a turn that is ending: every
// row no agent owns, whatever still streams, since the turn's streams end
// with it. A truncated turn's rows are errored with the interrupted
// suffix (interruptedSummary), except a row that reports background work
// (reportsBackgroundOutcome), whose status is the work's own. A row an agent owns is the agent's, not the
// turn's: it waits for its own scope and is never errored here.
// agentScopes is agentOwnedOpenScopes' answer for the turn's end.
func (r *Router) drainTurnQueue(threadID string, agentScopes map[string]bool, truncated bool) error {
	lock := r.drainLock(threadID)
	lock.Lock()
	defer lock.Unlock()
	return r.drainQueueLocked(threadID, false, func(st *threadState, queued queuedPersistence) (bool, bool) {
		if agentScopes[queued.item.ParentID] {
			return st.streamingScopeCounts[queued.item.ParentID] == 0, false
		}
		return true, truncated && !reportsBackgroundOutcome(queued.item)
	})
}

// drainAllLocked persists every queued row as it was queued; the caller
// holds the drain lock. The promoted-echo boundary uses it to commit every
// row queued before the boundary it samples.
func (r *Router) drainAllLocked(threadID string) error {
	return r.drainQueueLocked(threadID, false, func(*threadState, queuedPersistence) (bool, bool) {
		return true, false
	})
}

// drainAll persists every queued row as it was queued before the session's
// threadState is discarded. Because no later drain can run after cleanup,
// finalCleanup=true attempts every remaining row even if an earlier row in
// the same scope fails, reporting all failures instead of dropping healthy
// later rows with the state.
func (r *Router) drainAll(threadID string) error {
	lock := r.drainLock(threadID)
	lock.Lock()
	defer lock.Unlock()
	return r.drainQueueLocked(threadID, true, func(*threadState, queuedPersistence) (bool, bool) {
		return true, false
	})
}

// reportsBackgroundOutcome reports a row that records background work
// (a completion sibling or its notification) rather than the turn's own
// output, so a turn's interruption does not rewrite it.
func reportsBackgroundOutcome(item store.Item) bool {
	return item.Kind == itemKindBackgroundDone || item.Kind == itemKindNotification
}

// isPermanentInterruptQueueError reports write errors that cannot succeed on
// retry and should not be re-queued.
func isPermanentInterruptQueueError(err error) bool {
	if err == nil {
		return false
	}
	if store.IsShownHistoryRefusal(err) ||
		errors.Is(err, store.ErrThreadDeleting) ||
		errors.Is(err, store.ErrThreadGone) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "CHECK constraint failed") ||
		strings.Contains(msg, "NOT NULL constraint failed") ||
		strings.Contains(msg, "FOREIGN KEY constraint failed") ||
		strings.Contains(msg, "UNIQUE constraint failed")
}

// drainQueueLocked persists, in queue order, the rows decide marks ready
// (erroring the ones it marks errored) and keeps the rest queued in
// order. It repeats until a pass finds nothing ready: persisting an
// agent's end settles streams, which can make more rows ready. The caller
// holds the drain lock. During mid-session drains (finalCleanup=false),
// retryable failures are re-queued after the pass (bounded by
// maxInterruptQueuePersistAttempts so permanent errors never spin) and block
// later rows in the same scope so FIFO item_index order is preserved across
// retries. During final session cleanup (finalCleanup=true), no later drain
// will run, so every remaining row is attempted rather than leaving healthy
// later rows unwritten behind a failing one. Already-committed agent ends
// that report post-commit ancillary errors are reported without re-queueing.
func (r *Router) drainQueueLocked(threadID string, finalCleanup bool, decide func(*threadState, queuedPersistence) (ready, errored bool)) error {
	type drained struct {
		queued  queuedPersistence
		errored bool
	}
	var errs []error
	var requeue []queuedPersistence
	blockedScopes := make(map[string]bool)
	var drainingState *threadState
	defer func() {
		if drainingState != nil {
			r.mu.Lock()
			drainingState.drainingInterruptCount--
			r.mu.Unlock()
		}
	}()
	for {
		var batch []drained
		r.mu.Lock()
		if st := r.threadStateIfPresent(threadID); st != nil && len(st.interruptQueue) > 0 {
			var kept []queuedPersistence
			for _, queued := range st.interruptQueue {
				if !finalCleanup && blockedScopes[queued.item.ParentID] {
					kept = append(kept, queued)
					continue
				}
				ready, errored := decide(st, queued)
				if ready {
					batch = append(batch, drained{queued: queued, errored: errored})
				} else {
					kept = append(kept, queued)
				}
			}
			st.interruptQueue = kept
			if len(batch) > 0 && drainingState == nil {
				st.drainingInterruptCount++
				drainingState = st
			}
		}
		r.mu.Unlock()
		if len(batch) == 0 {
			break
		}
		for _, next := range batch {
			item := next.queued.item
			if next.errored {
				item.Status = statusErrored
				item.Summary = interruptedSummary(item.Summary)
				item.UpdatedAt = time.Now().UnixMilli()
			}
			if !finalCleanup && blockedScopes[item.ParentID] {
				deferred := next.queued
				deferred.item = item
				requeue = append(requeue, deferred)
				continue
			}
			var committed bool
			var err error
			if next.queued.end != nil {
				committed, err = r.persistAgentEndLocked(item, next.queued.payload, *next.queued.end)
			} else {
				err = r.persistItem(item, next.queued.payload)
			}
			if err != nil {
				log.Printf("triage: drain persist failed for item %s on thread %s: %v", item.ID, threadID, err)
				errs = append(errs, fmt.Errorf("persist queued item %s: %w", item.ID, err))
				if !finalCleanup && !committed && !isPermanentInterruptQueueError(err) && next.queued.persistAttempts+1 < maxInterruptQueuePersistAttempts {
					blockedScopes[item.ParentID] = true
					retry := next.queued
					retry.item = item
					retry.persistAttempts++
					requeue = append(requeue, retry)
				}
			}
		}
	}
	if len(requeue) > 0 || drainingState != nil {
		r.mu.Lock()
		if len(requeue) > 0 {
			if st := r.threadStateIfPresent(threadID); st != nil {
				existingIDs := make(map[string]struct{}, len(st.interruptQueue))
				for _, q := range st.interruptQueue {
					existingIDs[q.item.ID] = struct{}{}
				}
				var prefix []queuedPersistence
				for _, retry := range requeue {
					if _, superseded := existingIDs[retry.item.ID]; !superseded {
						prefix = append(prefix, retry)
					}
				}
				if len(prefix) > 0 {
					st.interruptQueue = append(prefix, st.interruptQueue...)
				}
			}
		}
		if drainingState != nil {
			drainingState.drainingInterruptCount--
			drainingState = nil
		}
		r.mu.Unlock()
	}
	return errors.Join(errs...)
}
