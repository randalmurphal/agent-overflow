package claude

import (
	"encoding/json"
	"errors"
	"fmt"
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
	if end, err := TurnEndCaller([]byte(main)); err != nil || end != (provider.TurnEnd{}) {
		t.Fatalf("the main agent's Stop read as %+v, %v", end, err)
	}
	for name, input := range map[string]string{
		"a subagent's end":  `{"session_id":"s-1","hook_event_name":"SubagentStop","agent_id":"def456","agent_type":"Explore","stop_hook_active":false,"background_tasks":[{"id":"a1","type":"subagent","status":"running","description":"d"}]}`,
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

// The main agent's Stop pauses for background work only when a subagent
// is among the tasks in flight (background_tasks, claude 2.1.335's Stop
// hook input schema); a shell, monitor or workflow task, a session cron,
// stop_hook_active or an empty list ends it.
func TestTurnEndCallerReadsABackgroundSubagent(t *testing.T) {
	t.Parallel()
	const stop = `{"session_id":"s-1","hook_event_name":"Stop","stop_hook_active":%s,"background_tasks":%s,"session_crons":%s}`
	for name, tc := range map[string]struct {
		active, tasks, crons string
		want                 provider.TurnEndPending
	}{
		"a subagent":           {"false", `[{"id":"b1","type":"shell","status":"running","description":"d","command":"sleep 9"},{"id":"a1","type":"subagent","status":"running","description":"d","agent_type":"general-purpose"}]`, `[]`, provider.PendingAgents},
		"a subagent, reminded": {"true", `[{"id":"a1","type":"subagent","status":"pending","description":"d"}]`, `[]`, provider.PendingAgents},
		"a shell only":         {"false", `[{"id":"b1","type":"shell","status":"running","description":"d","command":"sleep 9"}]`, `[]`, provider.PendingNone},
		"a monitor and a flow": {"false", `[{"id":"m1","type":"monitor","status":"running","description":"d"},{"id":"w1","type":"workflow","status":"running","description":"d"}]`, `[]`, provider.PendingNone},
		"a cron only":          {"false", `[]`, `[{"id":"c1","schedule":"0 9 * * *","recurring":true,"prompt":"p"}]`, provider.PendingNone},
		"nothing, reminded":    {"true", `[]`, `[]`, provider.PendingNone},
		"no background_tasks":  {"false", `null`, `null`, provider.PendingNone},
	} {
		end, err := TurnEndCaller([]byte(fmt.Sprintf(stop, tc.active, tc.tasks, tc.crons)))
		if err != nil || end.Caller != nil || end.Pending != tc.want {
			t.Errorf("%s: %+v, %v; want pending %d", name, end, err, tc.want)
		}
	}
}
