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
//   - the conversation the provider named as the session's own at its
//     init (postsRoot): a Codex root thread, an agy ACP session; a call from
//     any other conversation, or one naming a parent, is a child's;
//   - the provider's id of the open turn (postsTurn.providerTurn, Codex),
//     when the call names its turn (enterPostsTurnLocked);
//   - the output tool calls the stream opened in the open turn, top-level
//     or a subagent's (postsTurn.outputToolUses, Claude).
// Nothing is inferred: a call the stream has not placed is unconfirmed, and
// waits until the stream places it (admitPostsOutputLocked).

// callerVerdict is what the stream says about a call's caller.
type callerVerdict uint8

const (
	// callerUnconfirmed: nothing the session's stream said places the
	// call: no init named the session's conversation, or no frame named
	// the tool call yet.
	callerUnconfirmed callerVerdict = iota
	// callerMain: the session's main agent made the call.
	callerMain
	// callerNotMain: a child, a subagent, another conversation, or
	// another turn made the call.
	callerNotMain
)

// postsCallerLocked is the verdict on caller, a call made in pt, the open
// posts turn of st.
func (st *threadState) postsCallerLocked(pt *postsTurn, caller provider.ToolCaller) callerVerdict {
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
	if st.postsRoot == "" {
		return callerUnconfirmed
	}
	if caller.Parent != "" || caller.Conversation != st.postsRoot {
		return callerNotMain
	}
	if caller.Turn != "" {
		if pt.providerTurn == "" {
			return callerUnconfirmed
		}
		if caller.Turn != pt.providerTurn {
			return callerNotMain
		}
	}
	return callerMain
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

// notePostsToolUse records an output tool call evt opens in the open posts
// turn: a tool_use block's stream start, which is top-level, or the whole
// message's tool start, which names its parent. A call any frame names a
// subagent's stays a subagent's.
func (r *Router) notePostsToolUse(evt provider.ProviderEvent) {
	if !bytes.Contains(evt.Meta, []byte(threadtools.MCPServerName)) {
		return
	}
	var meta struct {
		ToolUseID string `json:"toolUseId"`
		MCP       struct {
			Server string `json:"server"`
			Tool   string `json:"tool"`
		} `json:"mcp"`
	}
	if json.Unmarshal(evt.Meta, &meta) != nil || meta.MCP.Server != threadtools.MCPServerName || !threadtools.IsPostsTool(meta.MCP.Tool) {
		return
	}
	id := meta.ToolUseID
	if evt.Kind == provider.EventToolStart {
		id = evt.ItemID
	}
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
