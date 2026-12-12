package triage

import (
	"log"

	"agent-overflow/internal/store"
)

// markPostsRow puts item in its posts turn (store.PostsTurn) when it is a
// top-level row of a posts turn (isPostsTurn). Every router write that hands the store a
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
// in a posts turn (isPostsTurn), store.PostsNone otherwise.
func (r *Router) postsValue(threadID string, turnIndex int) int {
	if r.isPostsTurn(threadID, turnIndex) {
		return store.PostsTurn
	}
	return store.PostsNone
}

// isPostsTurn reports whether turnIndex of threadID is a posts turn: one of
// the live process's posts turns, or, when no process is live (the boot's
// sweeps, a session's end after its cleanup), a turn whose rows stand in
// posts (store.TurnInPosts). A live process's map is the whole answer for
// it, so an ordinary session reads nothing more.
func (r *Router) isPostsTurn(threadID string, turnIndex int) bool {
	r.mu.Lock()
	id := r.identityIfPresent(threadID)
	live := id != nil && !id.stopped && id.sessionToken != ""
	posts := false
	if st := r.threadStateIfPresent(threadID); st != nil {
		_, posts = st.postsTurns[turnIndex]
	}
	r.mu.Unlock()
	if posts || live || r.store == nil {
		return posts
	}
	posts, err := r.store.TurnInPosts(threadID, turnIndex)
	if err != nil {
		log.Printf("triage: read whether %s/%d is a posts turn: %v", threadID, turnIndex, err)
		return false
	}
	return posts
}
