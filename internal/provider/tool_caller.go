package provider

import "errors"

// ToolCaller is who made a call the app serves for a session, as the call
// itself says: an MCP tools/call's params._meta, or a hook run's input.
// Each provider package reads its own keys into it. A call names its
// caller in one or both of two ways:
//   - Codex and agy name the calling conversation (Conversation), and a
//     child's call adds the conversation that spawned it (Parent).
//   - Claude's and Codex's MCP calls name their tool call (ToolUse), which
//     the session's own stream places: the frame that writes its tool row
//     says whether the main agent made it.
type ToolCaller struct {
	// Conversation is the provider's id of the calling conversation: a
	// Codex thread, an agy conversation.
	Conversation string
	// Parent is the conversation that spawned the caller; set only on a
	// child's call.
	Parent string
	// Turn is the provider's id of the turn the call ran in (Codex).
	Turn string
	// ToolUse is the provider's id of the tool call: a Claude tool_use id,
	// a Codex mcpToolCall item id.
	ToolUse string
}

// ErrNoToolCaller is the error of a call whose metadata lacks the key that
// names its caller.
var ErrNoToolCaller = errors.New("the call does not name its caller")

// ErrTurnEndNotChecked is the error of a turn-end hook input that is not
// an end the posts turn-end check decides: another event's, a subagent's,
// or one a system error caused. The app lets that end happen and records
// nothing for it.
var ErrTurnEndNotChecked = errors.New("the hook input is not an end the turn-end check decides")

// TurnEnd is what a turn-end hook input says about the end it is for:
// who ran the check, and the background work the main agent leaves
// running, whose end wakes it again.
type TurnEnd struct {
	// Caller is who ran the check (ToolCaller); nil when the input names
	// nothing the session's stream places (Claude).
	Caller *ToolCaller
	// Pending is the background work the input says is running.
	Pending TurnEndPending
}

// TurnEndPending is the background work a turn-end hook input says is
// running at the end.
type TurnEndPending int

const (
	// PendingNone is an input that says nothing runs, or does not say.
	PendingNone TurnEndPending = iota
	// PendingAgents is a background subagent running, whose end wakes
	// the session in a later invocation (Claude).
	PendingAgents
	// PendingBackground is background work running whose kind the input
	// does not say: a command, a subagent or both (agy). Only a subagent
	// the session's stream shows running makes it a pause, and the wake
	// runs inside the same prompt.
	PendingBackground
)
