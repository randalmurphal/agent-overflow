package provider

import "errors"

// ToolCaller is who made a call the app serves for a session, as the call
// itself says: an MCP tools/call's params._meta, or a hook run's input.
// Each provider package reads its own keys into it. A call names its
// caller in one of two ways:
//   - Codex and agy name the calling conversation (Conversation), and a
//     child's call adds the conversation that spawned it (Parent).
//   - Claude names the tool call (ToolUse), which the session's own stream
//     places: a tool_use frame with no parent is the main agent's.
type ToolCaller struct {
	// Conversation is the provider's id of the calling conversation: a
	// Codex thread, an agy conversation.
	Conversation string
	// Parent is the conversation that spawned the caller; set only on a
	// child's call.
	Parent string
	// Turn is the provider's id of the turn the call ran in (Codex).
	Turn string
	// ToolUse is the provider's id of the tool call (Claude).
	ToolUse string
}

// ErrNoToolCaller is the error of a call whose metadata lacks the key that
// names its caller.
var ErrNoToolCaller = errors.New("the call does not name its caller")
