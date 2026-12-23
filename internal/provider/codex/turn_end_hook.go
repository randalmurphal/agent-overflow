package codex

import (
	"encoding/json"
	"fmt"

	"agent-overflow/internal/provider"
)

// A posts session's turn-end check (Config.TurnEndHook) is the thread's
// Stop hook in the session-flags layer, registered beside the SessionStart
// hook by sessionFlagsHookConfig. Codex reports each run on hook/started
// and hook/completed with run.eventName "stop" and run.source
// "sessionFlags"; a block adds a hookPrompt item, which this package
// drops for every hook (protocol_item.go). The run is the app's own check,
// so it renders no row; a Stop hook from any other layer, the user's own,
// renders as every hook run does.

// observeTurnEndHookRun reports whether a root notification is a run of
// the session's turn-end check, which renders no row.
func (s *Session) observeTurnEndHookRun(method string, params json.RawMessage) bool {
	if s.turnEndHook == nil || (method != "hook/started" && method != "hook/completed") {
		return false
	}
	var wire struct {
		Run struct {
			EventName string `json:"eventName"`
			Source    string `json:"source"`
		} `json:"run"`
	}
	return json.Unmarshal(params, &wire) == nil && wire.Run.EventName == "stop" && wire.Run.Source == "sessionFlags"
}

// TurnEndReminder is the Stop hook output that keeps the turn going with
// reason as the model's next input (codex-wire.md, Stop hook).
func TurnEndReminder(reason string) ([]byte, error) {
	return json.Marshal(map[string]string{"decision": "block", "reason": reason})
}

// ReadTurnEnd reads who ran the turn-end check from the Stop hook's input
// (codex-wire.md, Stop hook; codex-rs/hooks/src/schema.rs StopCommandInput
// at rust-v0.178.0): session_id, the thread, and turn_id, the turn that is
// ending. hook_event_name is "Stop"; a subagent's end is SubagentStop,
// which names the parent's session_id and the child's own turn_id, and is
// provider.ErrTurnEndNotChecked, as is any other event. An input missing
// one of the three is provider.ErrNoTurnEndAgent. The input does not say
// whether background work runs.
func ReadTurnEnd(input []byte) (provider.TurnEnd, error) {
	var stop struct {
		Event     string `json:"hook_event_name"`
		SessionID string `json:"session_id"`
		TurnID    string `json:"turn_id"`
	}
	if err := json.Unmarshal(input, &stop); err != nil {
		return provider.TurnEnd{}, fmt.Errorf("read the Codex Stop hook input: %w", err)
	}
	if stop.Event == "" || stop.SessionID == "" || stop.TurnID == "" {
		return provider.TurnEnd{}, provider.ErrNoTurnEndAgent
	}
	if stop.Event != "Stop" {
		return provider.TurnEnd{}, provider.ErrTurnEndNotChecked
	}
	return provider.TurnEnd{Agent: &provider.TurnEndAgent{Conversation: stop.SessionID, Turn: stop.TurnID}}, nil
}
