package claude

import (
	"encoding/json"
	"fmt"

	"agent-overflow/internal/provider"
)

// ReadTurnEnd reads the turn-end check's Stop hook input (claude-wire.md,
// Stop hook; code.claude.com/docs/en/hooks). hook_event_name is "Stop" for
// the main agent's end; agent_id names the subagent or in-process teammate
// a hook fires in, and the main agent's Stop carries none. Either one
// otherwise is provider.ErrTurnEndNotChecked. An input with no
// hook_event_name or session_id is provider.ErrNoTurnEndAgent. The input
// names nothing the session's stream places, so the main agent's check
// has no agent to place (nil). background_tasks lists the work in flight
// that wakes the session when it ends; a "subagent" among it is
// provider.PendingAgents. A shell, monitor or workflow task, or a session
// cron, is not: the main agent does not wait on it to post.
func ReadTurnEnd(input []byte) (provider.TurnEnd, error) {
	var stop struct {
		Event      string `json:"hook_event_name"`
		SessionID  string `json:"session_id"`
		AgentID    string `json:"agent_id"`
		Background []struct {
			Type string `json:"type"`
		} `json:"background_tasks"`
	}
	if err := json.Unmarshal(input, &stop); err != nil {
		return provider.TurnEnd{}, fmt.Errorf("read the Claude Stop hook input: %w", err)
	}
	if stop.Event == "" || stop.SessionID == "" {
		return provider.TurnEnd{}, provider.ErrNoTurnEndAgent
	}
	if stop.Event != "Stop" || stop.AgentID != "" {
		return provider.TurnEnd{}, provider.ErrTurnEndNotChecked
	}
	for _, task := range stop.Background {
		if task.Type == "subagent" {
			return provider.TurnEnd{Pending: provider.PendingAgents}, nil
		}
	}
	return provider.TurnEnd{}, nil
}
