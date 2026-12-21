package triage

import (
	"fmt"
	"time"

	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/store"
	"agent-overflow/internal/usermessage"
)

// PersistAndRegisterPendingQuietFlushSendWithExpectation publishes the quiet
// row and its correlation record under the same lock used to capture echo
// placement. An unconfirmed row must never look like a stable predecessor
// merely because the echo arrived between its persist and registration.
func (r *Router) PersistAndRegisterPendingQuietFlushSendWithExpectation(
	threadID, queueItemID string,
	item store.Item,
	responseTurnIndex int,
	enqueuedAt int64,
	expect PendingSendExpectation,
) error {
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	meta, err := itemmeta.SetPendingFlush(item.Meta, true)
	if err != nil {
		return fmt.Errorf("mark pending flush: %w", err)
	}
	item.Meta = meta
	if err := r.PersistItemQuiet(item, nil); err != nil {
		return err
	}
	r.RegisterPendingQuietFlushSendWithExpectation(threadID, queueItemID, item, responseTurnIndex, enqueuedAt, expect)
	return nil
}

// userMessageConfirmation retains first-echo facts only while its write is
// pending. Retries and teardown replay this decision, never the current tail.
type userMessageConfirmation struct {
	Row          store.Item
	Placement    bool
	BoundaryID   string
	CaptureError error
}

// Caller holds flushAnchor. The drain lock fences handed-off async settles
// through predecessor capture; unconfirmed rows are never stable predecessors.
func (r *Router) captureUserConfirmation(threadID string, pending *pendingSend, now int64) {
	if pending.Confirmation != nil {
		return
	}
	plan := &userMessageConfirmation{Row: store.Item{ID: pending.AOItemID, ThreadID: threadID, TurnIndex: pending.TurnIndex}}
	pending.Confirmation = plan
	deferred := pending.DeferredItem != nil
	if deferred {
		plan.Row = *pending.DeferredItem
		plan.Row.CreatedAt = now
	} else if pending.QuietItem != nil {
		plan.Row = *pending.QuietItem
	}
	if plan.Row.CreatedAt == 0 {
		plan.Row.CreatedAt = now
	}
	plan.Row.UpdatedAt = now
	plan.Placement = deferred || pending.Shape == sendShapeFlush
	if !plan.Placement {
		return
	}
	drain := r.drainLock(threadID)
	drain.Lock()
	defer drain.Unlock()
	queued := r.hasQueuedInterruptItems(threadID)
	if queued {
		if err := r.drainAllLocked(threadID); err != nil {
			plan.CaptureError = err
			return
		}
	}
	exclude := []string{pending.AOItemID}
	r.mu.Lock()
	for _, entry := range r.pendingSendsLocked(threadID) {
		exclude = append(exclude, entry.AOItemID)
	}
	r.mu.Unlock()
	plan.BoundaryID, plan.CaptureError = r.store.CaptureUserPlacementBoundary(threadID, plan.Row.TurnIndex, exclude)

}

// commitUserConfirmation is shared by the echo and the session-death heal.
// Provider consumption is already proven; failure never makes this resendable.
func (r *Router) commitUserConfirmation(threadID string, pending *pendingSend, now int64) (store.Item, error) {
	plan := pending.Confirmation
	if plan == nil {
		return store.Item{}, fmt.Errorf("triage: missing first-echo confirmation for %s", pending.AOItemID)
	}
	if plan.CaptureError != nil {
		return store.Item{}, fmt.Errorf("triage: first-echo boundary unavailable: %w", plan.CaptureError)
	}
	// The confirmed rows land in plan.Row's turn. A row persisted before
	// that turn's mode was known (a queued wake or message) takes the
	// turn's posts value here, so an agent message in a posts turn joins a
	// posts run.
	posts := r.postsValue(threadID, plan.Row.TurnIndex)
	transform := func(meta string, boundary int) (string, error) {
		merged, err := usermessage.MergeProviderIDs(meta, pending.EchoProviderItemID, pending.EchoParentUUID)
		if err != nil {
			return "", err
		}
		return itemmeta.SetPendingFlush(merged, false)
	}
	var rows []store.Item
	if plan.Placement {
		var err error
		group := []store.Item{plan.Row}
		rows, err = r.store.PlaceUserItemsAfterBoundary(threadID, plan.Row.TurnIndex, plan.BoundaryID, group, transform, posts, now)
		if err != nil {
			return store.Item{}, err
		}
	} else {
		row, err := r.store.UpdateItemMetaAtBoundary(threadID, pending.AOItemID, plan.BoundaryID, transform, posts, now)
		if err != nil {
			return store.Item{}, err
		}
		rows = []store.Item{row}
	}
	for _, row := range rows {
		r.emitItemUpsert(row)
	}
	if pending.FirstMessage {
		r.announcer.AnnouncePlaced(r.emit, threadID)
	}
	if pending.DeferredItem != nil {
		r.telemetry.itemPersisted(rows[0].Kind)
	}
	if plan.Placement && userTextCountsAsThreadActivity(rows[0]) {
		r.bumpThreadActivityForUserText(threadID, now)
	}
	return rows[0], nil
}

func (r *Router) healUserConfirmation(threadID string, pending *pendingSend) error {
	row, err := r.commitUserConfirmation(threadID, pending, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if pending.QueueItemID != "" && !pending.AnchorRecordedAtEcho {
		if hook := r.flushUserTextConfirmed; hook != nil {
			hook(threadID, row)
		}
	}
	return r.store.UpdateMessageAnchorProviderIDs(threadID, pending.AOItemID, pending.EchoProviderItemID, pending.EchoParentUUID)
}
