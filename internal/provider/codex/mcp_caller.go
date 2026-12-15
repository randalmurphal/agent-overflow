package codex

import (
	"encoding/json"
	"fmt"

	"agent-overflow/internal/provider"
)

// MCPToolCaller reads who made an MCP tools/call from its params._meta
// (wirecaptures/codex/mcp_tool_call_meta_20261211.ndjson): callId is the
// id of the call's mcpToolCall item (codex-wire.md, MCP tool calls),
// threadId the calling thread, and x-codex-turn-metadata names its turn
// and, on a spawned child's call, the parent thread. A missing callId or
// threadId is provider.ErrNoToolCaller.
func MCPToolCaller(meta json.RawMessage) (provider.ToolCaller, error) {
	var wire struct {
		CallID   string `json:"callId"`
		ThreadID string `json:"threadId"`
		Turn     struct {
			TurnID       string `json:"turn_id"`
			ParentThread string `json:"parent_thread_id"`
		} `json:"x-codex-turn-metadata"`
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &wire); err != nil {
			return provider.ToolCaller{}, fmt.Errorf("read the Codex tool call's metadata: %w", err)
		}
	}
	if wire.CallID == "" || wire.ThreadID == "" {
		return provider.ToolCaller{}, provider.ErrNoToolCaller
	}
	return provider.ToolCaller{
		Conversation: wire.ThreadID,
		Parent:       wire.Turn.ParentThread,
		Turn:         wire.Turn.TurnID,
		ToolUse:      wire.CallID,
	}, nil
}

// TurnEndCaller reads who ran the turn-end check from the Stop hook's input
// (codex-wire.md, Stop hook): session_id, the thread, and turn_id, the turn
// that is ending. A child's check names the root thread too, so an input
// missing either is provider.ErrNoToolCaller.
func TurnEndCaller(input []byte) (provider.ToolCaller, error) {
	var stop struct {
		SessionID string `json:"session_id"`
		TurnID    string `json:"turn_id"`
	}
	if err := json.Unmarshal(input, &stop); err != nil {
		return provider.ToolCaller{}, fmt.Errorf("read the Codex Stop hook input: %w", err)
	}
	if stop.SessionID == "" || stop.TurnID == "" {
		return provider.ToolCaller{}, provider.ErrNoToolCaller
	}
	return provider.ToolCaller{Conversation: stop.SessionID, Turn: stop.TurnID}, nil
}
