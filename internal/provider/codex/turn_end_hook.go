package codex

import "encoding/json"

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
