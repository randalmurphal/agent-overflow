package provider

import "errors"

// TurnEndHook is a posts session's turn-end check: the command the provider
// runs as its Stop hook when the model ends a turn, and the time limit the
// provider gives one run (internal/postshook).
type TurnEndHook struct {
	Command        string
	TimeoutSeconds int
}

// TurnEndAgent is who ran a turn-end check, as the hook's input says.
type TurnEndAgent struct {
	// Conversation is the provider's id of the conversation that ended: a
	// Codex thread, an agy conversation.
	Conversation string
	// Turn is the provider's id of the turn that ended (Codex).
	Turn string
}

// ErrNoTurnEndAgent is the error of a turn-end hook input that does not say
// who ran the check.
var ErrNoTurnEndAgent = errors.New("the hook input does not say who ran the check")

// ErrTurnEndNotChecked is the error of a turn-end hook input that is not
// an end the posts turn-end check decides: another event's, a subagent's,
// or one a system error caused. The app lets that end happen and records
// nothing for it.
var ErrTurnEndNotChecked = errors.New("the hook input is not an end the turn-end check decides")

// TurnEnd is what a turn-end hook input says about the end it is for:
// who ran the check, and the background work the main agent leaves
// running, whose end wakes it again.
type TurnEnd struct {
	// Agent is who ran the check; nil when the input names nothing the
	// session's stream places (Claude).
	Agent *TurnEndAgent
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
