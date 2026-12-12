package triage

import (
	"fmt"
	"time"

	"agent-overflow/internal/store"
)

// Posts sessions and their turns. The app decides once, at a session's
// registration, whether it is a posts session (App.postsAdmission) and
// tells the router before the process can emit (AdmitPostsSession). Every
// turn that process opens then enters posts mode at its start
// (enterPostsTurnLocked), the one step that puts a turn in posts mode. The
// rows the turn already holds when it opens, such as the user row a send
// persisted before its session or turn started, are marked in the same
// step (stampPostsTurnRows); every row written into the turn after it
// carries the marker from its own write (markPostsRow).

// AdmitPostsSession records that sessionToken's session of threadID is a
// posts session. The host calls it after MarkThreadActive committed the
// thread to that session and before the session's process starts, so no
// frame of the process precedes it. A retired token records nothing; the
// record goes with the process (processBound).
func (r *Router) AdmitPostsSession(threadID, sessionToken string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return
	}
	r.state(threadID).postsSession = true
}

// enterPostsTurnLocked puts turnIndex in posts mode when the thread's
// process is a posts session. True when it did: the caller then stamps
// the rows the turn already holds (stampPostsTurnRows) once it has
// released r.mu.
func (st *threadState) enterPostsTurnLocked(turnIndex int) bool {
	if !st.postsSession {
		return false
	}
	if st.postsTurns == nil {
		st.postsTurns = map[int]struct{}{}
	}
	st.postsTurns[turnIndex] = struct{}{}
	return true
}

// stampPostsTurnRows raises the top-level rows turnIndex held when it
// entered posts mode to store.PostsTurn, and emits each changed row. A row
// written after the turn entered posts mode stands in it from its own write
// (markPostsRow), so the rows raised here are the ones written before it: a
// send persists its user row before the turn it opens starts, and before
// its session starts when the send starts it; a queued echo's row is
// committed before its turn opens; a direct send drained into a running
// turn opens its turn without a confirmation write.
func (r *Router) stampPostsTurnRows(threadID string, turnIndex int) error {
	rows, err := r.store.RaiseTurnPosts(threadID, turnIndex, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("triage: mark posts turn %s/%d: %w", threadID, turnIndex, err)
	}
	for _, row := range rows {
		r.emitItemUpsert(row)
	}
	return nil
}
