package triage

import (
	"bytes"
	"encoding/json"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/threadtools"
)

// Who called. Only a posts session's main agent may end its turn with a
// post or quietly, and its turn-end check counts only when the main agent
// ran it. The router decides that from what the call says about its
// caller (provider.ToolCaller) against what the session's own stream said:
//   - the output tool starts the router handled in the open turn
//     (postsTurn.outputToolUses), for a call that names its tool call
//     (Claude, Codex): the call is placed once the frame that writes its
//     tool row has been handled, that frame says whether the main agent
//     made the call, and when the row was written, the post that answers
//     the call sorts below it;
//   - the conversation the provider named as the session's own at its
//     init (postsRoot): a Codex root thread, an agy ACP session; a call from
//     any other conversation, or one naming a parent, is a child's;
//   - the provider's id of the open turn (postsTurn.providerTurn, Codex),
//     when the call names its turn (enterPostsTurnLocked).
// Nothing is inferred: a call the stream has not placed is unconfirmed, and
// waits until the stream places it (admitPostsOutputLocked).

// callerVerdict is what the stream says about a call's caller.
type callerVerdict uint8

const (
	// callerUnconfirmed: nothing the session's stream said places the
	// call: no init named the session's conversation, no turn start named
	// the turn, or the frame that writes the call's tool row has not been
	// handled yet.
	callerUnconfirmed callerVerdict = iota
	// callerMain: the session's main agent made the call.
	callerMain
	// callerNotMain: a child, a subagent, another conversation, or
	// another turn made the call.
	callerNotMain
)

// postsCallerLocked is the verdict on caller, a call made in pt, the open
// posts turn of st. What the call says against what the stream already
// said refuses it at once; a call that names its tool call is then placed
// by that tool's row alone.
func (st *threadState) postsCallerLocked(pt *postsTurn, caller provider.ToolCaller) callerVerdict {
	if st.postsChildLocked(caller) || (caller.Turn != "" && pt.providerTurn != "" && caller.Turn != pt.providerTurn) {
		return callerNotMain
	}
	if caller.ToolUse != "" {
		main, seen := pt.outputToolUses[caller.ToolUse]
		switch {
		case !seen:
			return callerUnconfirmed
		case main:
			return callerMain
		}
		return callerNotMain
	}
	// A call that names neither its tool call nor its conversation is
	// one no frame can place.
	if caller.Conversation == "" {
		return callerNotMain
	}
	if st.postsRoot == "" || (caller.Turn != "" && pt.providerTurn == "") {
		return callerUnconfirmed
	}
	return callerMain
}

// postsChildLocked reports whether caller names itself another
// conversation than the session's own: a child's, which names a parent,
// or one whose conversation is not the one the session's init named.
func (st *threadState) postsChildLocked(caller provider.ToolCaller) bool {
	return caller.Parent != "" || (caller.Conversation != "" && st.postsRoot != "" && caller.Conversation != st.postsRoot)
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
		r.wakePostsCallersLocked()
	}
}

// notePostsToolUse records the output tool call evt, a tool start the
// router has handled, names in the open posts turn, by the id its row's
// write uses, and whether the main agent made the call: a start with no
// parent is the main agent's. Called once the start is handled, after its
// row's write, so a call it places is answered below a written row.
func (r *Router) notePostsToolUse(evt provider.ProviderEvent) {
	if !bytes.Contains(evt.Meta, []byte(threadtools.MCPServerName)) {
		return
	}
	var meta struct {
		MCP struct {
			Server string `json:"server"`
			Tool   string `json:"tool"`
		} `json:"mcp"`
	}
	if json.Unmarshal(evt.Meta, &meta) != nil || meta.MCP.Server != threadtools.MCPServerName || !threadtools.IsPostsTool(meta.MCP.Tool) {
		return
	}
	id := eventItemID(evt)
	if id == "" {
		return
	}
	main := strings.TrimSpace(evt.ParentToolUseID) == ""
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		return
	}
	st := r.threadStateIfPresent(evt.ThreadID)
	if st == nil || !st.openTurnSet {
		return
	}
	pt := st.postsTurns[st.openTurn]
	if pt == nil {
		return
	}
	if pt.outputToolUses == nil {
		pt.outputToolUses = map[string]bool{}
	}
	if wasMain, ok := pt.outputToolUses[id]; ok && !wasMain {
		return
	}
	pt.outputToolUses[id] = main
	r.wakePostsCallersLocked()
}
