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

// TurnEndReminder is the Stop hook output that keeps the prompt going with
// reason injected as a system message. agy blocks only on "continue"; an
// exit status of 2 does not block it.
func TurnEndReminder(reason string) ([]byte, error) {
	return json.Marshal(map[string]string{"decision": "continue", "reason": reason})
}
