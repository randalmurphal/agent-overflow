package agy

import (
	"encoding/json"
	"fmt"

	"agent-overflow/internal/provider"
)

// MCPToolCaller reads who made an MCP tools/call from its params._meta
// (wirecaptures/agy/mcp_tool_call_meta_20261211.ndjson):
// antigravity.google/conversation_id is the calling conversation, the ACP
// session id for the main agent, and a subagent's call adds
// antigravity.google/parent_conversation_id. A missing conversation id is
// provider.ErrNoToolCaller.
func MCPToolCaller(meta json.RawMessage) (provider.ToolCaller, error) {
	var wire struct {
		Conversation string `json:"antigravity.google/conversation_id"`
		Parent       string `json:"antigravity.google/parent_conversation_id"`
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &wire); err != nil {
			return provider.ToolCaller{}, fmt.Errorf("read the agy tool call's metadata: %w", err)
		}
	}
	if wire.Conversation == "" {
		return provider.ToolCaller{}, provider.ErrNoToolCaller
	}
	return provider.ToolCaller{Conversation: wire.Conversation, Parent: wire.Parent}, nil
}
