package agy

import (
	"encoding/json"
	"fmt"

	"agent-overflow/internal/provider"
)

// A posts session's turn-end check runs as a Stop handler in its agy
// process's hooks.json (agy-wire.md, Stop hook). Hooks are the process's,
// so every process the app dials while posts sessions can be admitted runs
// it, for each turn end of every session on the process; the app answers
// one that is not a posts session's turn by letting it end. agy sends
// nothing on the ACP wire for a run.

// turnEndHookName names the handler in hooks.json.
const turnEndHookName = "agent-overflow-turn-end"

// TurnEndHook is the turn-end check's handler in an agy process's
// hooks.json.
func TurnEndHook(hook provider.TurnEndHook) HookHandler {
	return HookHandler{
		Name:    turnEndHookName,
		Event:   "Stop",
		Command: hook.Command,
		Timeout: hook.TimeoutSeconds,
	}
}

// TurnEndConversation is the conversation a Stop hook input is for: the
// ACP session id of the session whose turn ended.
func TurnEndConversation(input []byte) (string, error) {
	var stop struct {
		ConversationID string `json:"conversationId"`
	}
	if err := json.Unmarshal(input, &stop); err != nil {
		return "", fmt.Errorf("read the agy Stop hook input: %w", err)
	}
	if stop.ConversationID == "" {
		return "", fmt.Errorf("the agy Stop hook input names no conversation")
	}
	return stop.ConversationID, nil
}

// ReadTurnEnd reads who ran the turn-end check from the Stop hook input
// (agy-wire.md, Stop hook; antigravity.google/docs/hooks):
// conversationId, the conversation whose turn ended, and
// rootConversationId, its top-level conversation, which is the same id
// for a top-level conversation and the parent's for a subagent's. A
// subagent's input, or one whose error says a system error ended the
// turn, is provider.ErrTurnEndNotChecked. An input missing either id is
// provider.ErrNoTurnEndAgent. terminationReason is not read: which of its
// values end a turn ordinarily is not documented, and only NO_TOOL_CALL
// was captured. fullyIdle false says background work still runs, a
// command or a subagent (provider.PendingBackground); true, a null or a
// missing value is provider.PendingNone.
func ReadTurnEnd(input []byte) (provider.TurnEnd, error) {
	var stop struct {
		ConversationID string `json:"conversationId"`
		Root           string `json:"rootConversationId"`
		Error          string `json:"error"`
		FullyIdle      *bool  `json:"fullyIdle"`
	}
	if err := json.Unmarshal(input, &stop); err != nil {
		return provider.TurnEnd{}, fmt.Errorf("read the agy Stop hook input: %w", err)
	}
	if stop.ConversationID == "" || stop.Root == "" {
		return provider.TurnEnd{}, provider.ErrNoTurnEndAgent
	}
	if stop.Root != stop.ConversationID || stop.Error != "" {
		return provider.TurnEnd{}, provider.ErrTurnEndNotChecked
	}
	end := provider.TurnEnd{Agent: &provider.TurnEndAgent{Conversation: stop.ConversationID}}
	if stop.FullyIdle != nil && !*stop.FullyIdle {
		end.Pending = provider.PendingBackground
	}
	return end, nil
}

// TurnEndReminder is the Stop hook output that keeps the prompt going with
// reason injected as a system message. agy blocks only on "continue"; an
// exit status of 2 does not block it.
func TurnEndReminder(reason string) ([]byte, error) {
	return json.Marshal(map[string]string{"decision": "continue", "reason": reason})
}
