package triage

import "agent-overflow/internal/store"

// markPostsRow puts item in its posts turn (store.PostsTurn) when it is a
// top-level row of a posts turn of the thread's current process
// (processBound.postsTurns). Every router write that hands the store a
// whole row calls it once the row's parent is final and before the write,
// so the row the store returns, and the upsert emitted from it, carry it.
// The store never lowers a row's value, so a later rewrite by a process
// that does not know the turn's mode keeps it.
// TestWholeRowWritesMarkPostsRows holds every such write to it.
func (r *Router) markPostsRow(item *store.Item) {
	if item.ParentID == "" && r.isPostsTurn(item.ThreadID, item.TurnIndex) {
		item.Posts = max(item.Posts, store.PostsTurn)
	}
}

// postsValue is turnIndex's posts value for a top-level row: store.PostsTurn
// in a posts turn of the thread's current process, store.PostsNone
// otherwise.
func (r *Router) postsValue(threadID string, turnIndex int) int {
	if r.isPostsTurn(threadID, turnIndex) {
		return store.PostsTurn
	}
	return store.PostsNone
}

func (r *Router) isPostsTurn(threadID string, turnIndex int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	_, ok := st.postsTurns[turnIndex]
	return ok
}
