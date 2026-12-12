package claude

import (
	"encoding/json"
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
