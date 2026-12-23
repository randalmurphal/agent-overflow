package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"agent-overflow/internal/provider"
)

// The turn-end check is one Stop group of the inline --settings, in the
// shape Claude 2.1.335 ran (claude-wire.md, Stop hook), beside the
// SessionStart hook's groups. A session that is not a posts session
// carries no Stop group.
func TestSettingsCarryTheTurnEndCheck(t *testing.T) {
	t.Parallel()
	const command = "'/opt/a o/ao' __posts-turn-end '/c/posts-hooks/t.json'"
	turnEnd := &provider.TurnEndHook{Command: command, TimeoutSeconds: 5}
	stopOf := func(cfg Config) string {
		hooks, _ := settingsArg(t, buildArgs(cfg, "", ""))["hooks"].(map[string]any)
		if hooks["Stop"] == nil {
			return ""
		}
		raw, err := json.Marshal(hooks["Stop"])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	want := `[{"hooks":[{"command":"'/opt/a o/ao' __posts-turn-end '/c/posts-hooks/t.json'","timeout":5,"type":"command"}]}]`
	if got := stopOf(Config{Model: "claude-opus-4-7", TurnEndHook: turnEnd}); got != want {
		t.Fatalf("Stop = %s\nwant   %s", got, want)
	}
	if got := stopOf(Config{Model: "claude-opus-4-7", SessionStartHook: testHook(), TurnEndHook: turnEnd}); got != want {
		t.Fatalf("Stop beside the SessionStart hook = %s\nwant   %s", got, want)
	}
	with, _ := settingsArg(t, buildArgs(Config{Model: "claude-opus-4-7", SessionStartHook: testHook(), TurnEndHook: turnEnd}, "", ""))["hooks"].(map[string]any)
	alone, _ := settingsArg(t, buildArgs(Config{Model: "claude-opus-4-7", SessionStartHook: testHook()}, "", ""))["hooks"].(map[string]any)
	for key, value := range alone {
		got, _ := json.Marshal(with[key])
		was, _ := json.Marshal(value)
		if string(got) != string(was) {
			t.Errorf("the check changed %s: %s, was %s", key, got, was)
		}
	}
	if got := stopOf(Config{Model: "claude-opus-4-7", SessionStartHook: testHook()}); got != "" {
		t.Fatalf("a session without the check carries Stop %s", got)
	}
}

// A block's frames render nothing: the synthetic feedback frame that
// carries the reminder and the stop-hook-error notification Claude 2.1.335
// sends even when the block succeeds (claude-wire.md, Stop hook). The
// frames are the captured shapes with synthetic text.
func TestATurnEndBlockRendersNothing(t *testing.T) {
	t.Parallel()
	parser := NewParser()
	for _, line := range []string{
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Stop hook feedback:\n[Agent Overflow] post it"}]},"parent_tool_use_id":null,"isSynthetic":true}`,
		`{"type":"system","subtype":"notification","key":"stop-hook-error","text":"stop hook problem · ctrl+o to see","priority":"immediate"}`,
	} {
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("parse %s: %v", line, err)
		}
		if len(events) != 0 {
			t.Fatalf("%s rendered %+v", line, events)
		}
	}
}

// The reminder is the block output Claude reads from a Stop hook.
func TestClaudeTurnEndReminder(t *testing.T) {
	t.Parallel()
	got, err := TurnEndReminder("post it")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"decision":"block","reason":"post it"}`; string(got) != want {
		t.Fatalf("reminder = %s, want %s", got, want)
	}
}

// The turn-end check is the main agent's when its Stop input says Stop
// and names no agent (claude-wire.md, Stop hook); a SubagentStop, another
// event, or an input naming the subagent or teammate it fired in is not
// an end the check decides (code.claude.com/docs/en/hooks). An input
// without its event or session is one that names no agent.
func TestReadTurnEndReadsTheMainAgentsStop(t *testing.T) {
	t.Parallel()
	const main = `{"session_id":"s-1","transcript_path":"/t.jsonl","cwd":"/w","prompt_id":"p-1","permission_mode":"default","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"done"}`
	if end, err := ReadTurnEnd([]byte(main)); err != nil || end != (provider.TurnEnd{}) {
		t.Fatalf("the main agent's Stop read as %+v, %v", end, err)
	}
	for name, input := range map[string]string{
		"a subagent's end":  `{"session_id":"s-1","hook_event_name":"SubagentStop","agent_id":"def456","agent_type":"Explore","stop_hook_active":false,"background_tasks":[{"id":"a1","type":"subagent","status":"running","description":"d"}]}`,
		"another event":     `{"session_id":"s-1","hook_event_name":"StopFailure"}`,
		"a teammate's Stop": `{"session_id":"s-1","hook_event_name":"Stop","agent_id":"teammate-1"}`,
	} {
		if _, err := ReadTurnEnd([]byte(input)); !errors.Is(err, provider.ErrTurnEndNotChecked) {
			t.Errorf("%s: %v, want ErrTurnEndNotChecked", name, err)
		}
	}
	for name, input := range map[string]string{
		"no event":   `{"session_id":"s-1"}`,
		"no session": `{"hook_event_name":"Stop"}`,
	} {
		if _, err := ReadTurnEnd([]byte(input)); !errors.Is(err, provider.ErrNoTurnEndAgent) {
			t.Errorf("%s: %v, want ErrNoTurnEndAgent", name, err)
		}
	}
	if _, err := ReadTurnEnd([]byte(`not json`)); err == nil || errors.Is(err, provider.ErrTurnEndNotChecked) {
		t.Fatalf("unreadable input: %v", err)
	}
}

// The main agent's Stop pauses for background work only when a subagent
// is among the tasks in flight (background_tasks, claude 2.1.335's Stop
// hook input schema); a shell, monitor or workflow task, a session cron,
// stop_hook_active or an empty list ends it.
func TestReadTurnEndReadsABackgroundSubagent(t *testing.T) {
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
		end, err := ReadTurnEnd([]byte(fmt.Sprintf(stop, tc.active, tc.tasks, tc.crons)))
		if err != nil || end.Agent != nil || end.Pending != tc.want {
			t.Errorf("%s: %+v, %v; want pending %d", name, end, err, tc.want)
		}
	}
}
