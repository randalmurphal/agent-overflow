package triage

import "strings"

// SendsPending reports whether threadID holds a user message triage has
// accepted but the provider has not yet echoed: a waiting or reserved flush
// item, or a flush-shaped pending send whose row is still the composer's
// marker (the FlushedItems rule in LiveStateSnapshotForThread). Direct
// sends are not counted; their sender shows its own optimistic state and
// every other client learns of them from the round they open.
//
// The app gates this on a live or starting session and publishes the
// answer on provider:sends_pending, so a client with no pane
// on the thread knows the same thing a pane's send queue shows.
func (r *Router) SendsPending(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sendsPendingLocked(threadID)
}

func (r *Router) sendsPendingLocked(threadID string) bool {
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	if st.queueLength() > 0 {
		return true
	}
	for _, pending := range st.pendingSends {
		if pending.Shape == sendShapeFlush && !pending.anchoredInTimeline() &&
			(pending.DeferredItem != nil || pending.QuietItem != nil) {
			return true
		}
	}
	return false
}

// noteSendsPendingLocked reports a mutation of an input SendsPending
// reads: the flush queue, the reserved head, or the pending-send list.
// Every writer of those fields calls it while still holding r.mu.
func (r *Router) noteSendsPendingLocked(threadID string) {
	if r.sendsPendingChanged != nil {
		r.sendsPendingChanged(threadID)
	}
}
