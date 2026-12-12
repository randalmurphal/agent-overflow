package claude

import (
	"encoding/json"
	"fmt"

	"agent-overflow/internal/provider"
)

// MCPToolCaller reads who made an MCP tools/call from its params._meta:
// claudecode/toolUseId, the id of the tool_use the session's stream names
// (wirecaptures/claude/mcp_tool_call_meta_20261211.ndjson). The request
// says nothing else: the stream frame with that id says which agent made
// it. A missing id is provider.ErrNoToolCaller.
func MCPToolCaller(meta json.RawMessage) (provider.ToolCaller, error) {
	var wire struct {
		ToolUseID string `json:"claudecode/toolUseId"`
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &wire); err != nil {
			return provider.ToolCaller{}, fmt.Errorf("read the Claude tool call's metadata: %w", err)
		}
	}
	if wire.ToolUseID == "" {
		return provider.ToolCaller{}, provider.ErrNoToolCaller
	}
	return provider.ToolCaller{ToolUse: wire.ToolUseID}, nil
}
