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

// The turn-end check is the main agent's when its Stop input says Stop
// and names no agent (claude-wire.md, Stop hook); a SubagentStop, another
// event, or an input naming the subagent or teammate it fired in is not
// an end the check decides (code.claude.com/docs/en/hooks). An input
// without its event or session is one that names no caller.
func TestTurnEndCallerReadsTheMainAgentsStop(t *testing.T) {
	t.Parallel()
	const main = `{"session_id":"s-1","transcript_path":"/t.jsonl","cwd":"/w","prompt_id":"p-1","permission_mode":"default","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"done"}`
	if caller, err := TurnEndCaller([]byte(main)); err != nil || caller != nil {
		t.Fatalf("the main agent's Stop read as %+v, %v", caller, err)
	}
	for name, input := range map[string]string{
		"a subagent's end":  `{"session_id":"s-1","hook_event_name":"SubagentStop","agent_id":"def456","agent_type":"Explore","stop_hook_active":false}`,
		"another event":     `{"session_id":"s-1","hook_event_name":"StopFailure"}`,
		"a teammate's Stop": `{"session_id":"s-1","hook_event_name":"Stop","agent_id":"teammate-1"}`,
	} {
		if _, err := TurnEndCaller([]byte(input)); !errors.Is(err, provider.ErrTurnEndNotChecked) {
			t.Errorf("%s: %v, want ErrTurnEndNotChecked", name, err)
		}
	}
	for name, input := range map[string]string{
		"no event":   `{"session_id":"s-1"}`,
		"no session": `{"hook_event_name":"Stop"}`,
	} {
		if _, err := TurnEndCaller([]byte(input)); !errors.Is(err, provider.ErrNoToolCaller) {
			t.Errorf("%s: %v, want ErrNoToolCaller", name, err)
		}
	}
	if _, err := TurnEndCaller([]byte(`not json`)); err == nil || errors.Is(err, provider.ErrTurnEndNotChecked) {
		t.Fatalf("unreadable input: %v", err)
	}
}
