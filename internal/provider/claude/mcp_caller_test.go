package claude

import (
	"encoding/json"
	"errors"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// Every Claude tool call names its tool_use and nothing else: a
// subagent's reads as the main agent's does (claude 2.1.335 capture).
func TestMCPToolCallerReadsTheToolUse(t *testing.T) {
	metas := providertest.MCPCallMetas(t, "../wirecaptures/claude/mcp_tool_call_meta_20261211.ndjson")
	want := []string{"toolu_01SubagentFgCallAAAAAAAA", "toolu_01MainAgentCallBBBBBBBBBB", "toolu_01SubagentBgCallCCCCCCCC"}
	if len(metas) != len(want) {
		t.Fatalf("%d calls, want %d", len(metas), len(want))
	}
	for i, meta := range metas {
		got, err := MCPToolCaller(meta)
		if err != nil || got != (provider.ToolCaller{ToolUse: want[i]}) {
			t.Errorf("call %d: %+v, %v", i, got, err)
		}
	}
	for _, meta := range []string{``, `{}`, `{"progressToken":2}`} {
		if _, err := MCPToolCaller(json.RawMessage(meta)); !errors.Is(err, provider.ErrNoToolCaller) {
			t.Errorf("meta %q: %v, want ErrNoToolCaller", meta, err)
		}
	}
}
