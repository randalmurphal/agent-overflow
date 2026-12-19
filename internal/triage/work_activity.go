package triage

import "time"

// AnyUnfinishedWork is the host-wide admission check. Queue, echo, turn and
// streaming-settlement ownership are read together so a handoff cannot look
// idle between two individually accurate queries. Wakeups and one-shot
// scheduled jobs use the same grace as the session reaper; a stale scheduled
// timestamp cannot block forever. Recurring jobs never count: the update
// restarts the backend, which ends them either way.
func (r *Router) AnyUnfinishedWork(wakeupGrace time.Duration) bool {
	if r == nil {
		return false
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, st := range r.threads {
		if st == nil {
			continue
		}
		if st.openTurnSet || st.currentRoundOpen || st.streamingItemCount > 0 ||
			st.flushHead != nil || len(st.pendingSends) > 0 || len(st.queuedFlushItems) > 0 ||
			len(st.pendingApprovalOrder) > 0 || len(st.pendingUserInputOrder) > 0 ||
			wakePending(st, now, wakeupGrace) {
			return true
		}
	}
	// Echo persistence can outlive a session.
	r.identitiesMu.Lock()
	defer r.identitiesMu.Unlock()
	for _, id := range r.identities {
		if id.pendingEchoes > 0 {
			return true
		}
	}
	return false
}

func wakePending(st *threadState, now int64, grace time.Duration) bool {
	at, ok := st.wakeDeadline(false)
	return ok && now < at+grace.Milliseconds()
}
