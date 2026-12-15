package codex

import (
	"encoding/json"
	"errors"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// A Codex tool call names its mcpToolCall item, thread and turn, and a
// spawned child's call names its parent thread (codex-cli 0.177.1 capture).
func TestMCPToolCallerReadsTheThreadAndParent(t *testing.T) {
	metas := providertest.MCPCallMetas(t, "../wirecaptures/codex/mcp_tool_call_meta_20261211.ndjson")
	want := []provider.ToolCaller{
		{Conversation: "019a0000-0000-7000-8000-00000000a001", Turn: "019a0000-0000-7000-8000-00000000b001", ToolUse: "exec-00000000-0000-4000-8000-000000000001"},
		{Conversation: "019a0000-0000-7000-8000-00000000a002", Parent: "019a0000-0000-7000-8000-00000000a001", Turn: "019a0000-0000-7000-8000-00000000b002", ToolUse: "exec-00000000-0000-4000-8000-000000000002"},
	}
	if len(metas) != len(want) {
		t.Fatalf("%d calls, want %d", len(metas), len(want))
	}
	for i, meta := range metas {
		if got, err := MCPToolCaller(meta); err != nil || got != want[i] {
			t.Errorf("call %d: %+v, %v; want %+v", i, got, err, want[i])
		}
	}
	for _, meta := range []string{``, `{}`, `{"sessionId":"s","x-codex-turn-metadata":{"thread_id":"t"}}`, `{"callId":"c"}`, `{"threadId":"t"}`} {
		if _, err := MCPToolCaller(json.RawMessage(meta)); !errors.Is(err, provider.ErrNoToolCaller) {
			t.Errorf("meta %q: %v, want ErrNoToolCaller", meta, err)
		}
	}
}

// The turn-end check's caller is the Stop hook input's thread and turn
// (codex-wire.md, Stop hook).
func TestTurnEndCallerReadsTheThreadAndTurn(t *testing.T) {
	got, err := TurnEndCaller([]byte(`{"session_id":"thread-1","turn_id":"turn-1","hook_event_name":"Stop","stop_hook_active":false}`))
	if err != nil || got != (provider.ToolCaller{Conversation: "thread-1", Turn: "turn-1"}) {
		t.Fatalf("caller %+v, %v", got, err)
	}
	if _, err := TurnEndCaller([]byte(`{"turn_id":"turn-1"}`)); !errors.Is(err, provider.ErrNoToolCaller) {
		t.Fatalf("no session_id: %v, want ErrNoToolCaller", err)
	}
	if _, err := TurnEndCaller([]byte(`{"session_id":"thread-1"}`)); !errors.Is(err, provider.ErrNoToolCaller) {
		t.Fatalf("no turn_id: %v, want ErrNoToolCaller", err)
	}
	if _, err := TurnEndCaller([]byte(`not json`)); err == nil {
		t.Fatal("unreadable input read as a caller")
	}
}
