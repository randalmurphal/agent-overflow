package triage

import (
	"slices"

	"agent-overflow/internal/store"
	"agent-overflow/internal/usermessage"
)

// FindAcceptedUserMessageBySendID spans persisted history and the bounded
// correlation entries for dispatched input. A pending row that JOINED several
// queued messages into one provider message answers for every member id it
// carries, so a retry of any member resolves to the joined row instead of
// starting a second copy. A pending write takes precedence over
// its recovery rows. Hold the echo anchor across lookup so a confirmation
// cannot move the send to history between reads.
func (r *Router) FindAcceptedUserMessageBySendID(threadID, sendID string) (store.Item, store.FlushQueueItem, bool, error) {
	if sendID == "" {
		return store.Item{}, store.FlushQueueItem{}, false, nil
	}
	anchor := r.flushAnchor(threadID)
	anchor.Lock()
	defer anchor.Unlock()
	item, found, err := r.store.FindUserTextItemBySendID(threadID, sendID)
	if err != nil || found {
		return item, store.FlushQueueItem{}, found, err
	}
	queued, found, err := r.store.FindFlushQueueItemBySendID(threadID, sendID)
	if err != nil || (found && queued.DispatchItemID == "") {
		return store.Item{}, queued, found, err
	}
	r.mu.Lock()
	var retained []store.Item
	for _, pending := range r.pendingSendsLocked(threadID) {
		candidate := pending.DeferredItem
		if candidate == nil {
			candidate = pending.QuietItem
		}
		if candidate != nil {
			retained = append(retained, *candidate)
		}
	}
	r.mu.Unlock()
	for _, candidate := range retained {
		meta, err := usermessage.FromItem(candidate)
		if err != nil {
			return store.Item{}, store.FlushQueueItem{}, false, err
		}
		if meta.SendID == sendID || slices.Contains(meta.JoinedSendIDs, sendID) {
			return candidate, store.FlushQueueItem{}, true, nil
		}
	}
	// A crash or a write still being prepared can leave only the durable
	// member. Its identity still prevents a second admission.
	return store.Item{}, queued, found, nil
}
