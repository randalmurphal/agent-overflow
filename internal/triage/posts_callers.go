package triage

import (
	"strings"

	"agent-overflow/internal/provider"
)

// Who ran a turn-end check. A posts session's check counts only when its
// main agent ran it. The router decides that from what the check's input
// says about who ran it (provider.TurnEndAgent) against what the session's
// own stream said:
//   - the conversation the provider named as the session's own at its
//     init (postsRoot): a Codex root thread, an agy ACP session; a check
//     of any other conversation is a child's;
//   - the provider's id of the open turn (postsTurn.providerTurn, Codex),
//     when the check names its turn (enterPostsTurnLocked).
// Nothing is inferred: a check the stream does not place is not the main
// agent's.

// postsMainLocked reports whether agent is the session's main agent in pt,
// the posts turn ending.
func (st *threadState) postsMainLocked(pt *postsTurn, agent provider.TurnEndAgent) bool {
	return agent.Conversation != "" && agent.Conversation == st.postsRoot &&
		(agent.Turn == "" || agent.Turn == pt.providerTurn)
}

// postsChildLocked reports whether agent names another conversation than
// the one the session's init named: a child's.
func (st *threadState) postsChildLocked(agent provider.TurnEndAgent) bool {
	return agent.Conversation != "" && st.postsRoot != "" && agent.Conversation != st.postsRoot
}

// notePostsRoot records conversation, the session's own as its top-level
// init names it, for a posts session of a live frame.
func (r *Router) notePostsRoot(evt provider.ProviderEvent, conversation string) {
	if conversation == "" || strings.TrimSpace(evt.ParentToolUseID) != "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		return
	}
	if st := r.threadStateIfPresent(evt.ThreadID); st != nil && st.postsSession {
		st.postsRoot = conversation
	}
}
