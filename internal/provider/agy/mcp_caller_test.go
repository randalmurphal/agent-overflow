package agy

import (
	"encoding/json"
	"errors"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// An agy tool call names its conversation, and a subagent's call names
// its parent conversation (agy 1.5.29 capture).
func TestMCPToolCallerReadsTheConversationAndParent(t *testing.T) {
	metas := providertest.MCPCallMetas(t, "../wirecaptures/agy/mcp_tool_call_meta_20261211.ndjson")
	want := []provider.ToolCaller{
		{Conversation: "00000000-0000-4000-8000-0000000000c1"},
		{Conversation: "00000000-0000-4000-8000-0000000000c3", Parent: "00000000-0000-4000-8000-0000000000c2"},
	}
	if len(metas) != len(want) {
		t.Fatalf("%d calls, want %d", len(metas), len(want))
	}
	for i, meta := range metas {
		if got, err := MCPToolCaller(meta); err != nil || got != want[i] {
			t.Errorf("call %d: %+v, %v; want %+v", i, got, err, want[i])
		}
	}
	for _, meta := range []string{``, `{}`, `{"antigravity.google/root_conversation_id":"r"}`} {
		if _, err := MCPToolCaller(json.RawMessage(meta)); !errors.Is(err, provider.ErrNoToolCaller) {
			t.Errorf("meta %q: %v, want ErrNoToolCaller", meta, err)
		}
	}
}
