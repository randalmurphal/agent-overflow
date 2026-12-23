package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

const turnEndCommand = "'/opt/a o/ao' __posts-turn-end '/c/posts-hooks/t.json'"

// The turn-end check is the session-flags layer's one Stop handler, beside
// the SessionStart hook's groups, and Codex trusts it by the hash of the
// identity codex-cli 0.177.1 gives a Stop handler (codex-wire.md, Stop
// hook): no matcher, the handler's timeout, under key stop:0:0. A thread
// that is not a posts session carries no Stop group.
func TestThreadParamsCarryTheTurnEndCheck(t *testing.T) {
	t.Parallel()
	turnEnd := &provider.TurnEndHook{Command: turnEndCommand, TimeoutSeconds: 5}
	config := buildThreadParams(Config{SessionStartHook: partsHook(), TurnEndHook: turnEnd}, newerCodex)["config"].(map[string]any)
	hooks := config["hooks"].(map[string]any)
	stop, err := json.Marshal(hooks["Stop"])
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"hooks":[{"command":` + string(mustJSON(t, turnEndCommand)) + `,"timeout":5,"type":"command"}]}]`; string(stop) != want {
		t.Fatalf("Stop = %s\nwant   %s", stop, want)
	}
	identity := `{"event_name":"stop","hooks":[{"async":false,"command":` + string(mustJSON(t, turnEndCommand)) + `,"timeout":5,"type":"command"}]}`
	sum := sha256.Sum256([]byte(identity))
	state := hooks["state"].(map[string]any)
	if got, want := state["/<session-flags>/config.toml:stop:0:0"], map[string]any{"trusted_hash": "sha256:" + hex.EncodeToString(sum[:])}; !maps.Equal(got.(map[string]any), want) {
		t.Fatalf("Stop trust = %v, want %v", got, want)
	}

	// The SessionStart hook's groups and trust are what they are without
	// the check.
	alone := buildThreadParams(Config{SessionStartHook: partsHook()}, newerCodex)["config"].(map[string]any)["hooks"].(map[string]any)
	for key, value := range alone {
		if key == "state" {
			for stateKey, trust := range value.(map[string]any) {
				if sessionStartHooksJSON(t, state[stateKey]) != sessionStartHooksJSON(t, trust) {
					t.Errorf("trust %s = %v, was %v", stateKey, state[stateKey], trust)
				}
			}
			continue
		}
		if sessionStartHooksJSON(t, hooks[key]) != sessionStartHooksJSON(t, value) {
			t.Errorf("the check changed %s: %v, was %v", key, hooks[key], value)
		}
	}
	if _, ok := alone["Stop"]; ok {
		t.Fatalf("a thread without the check carries a Stop group: %v", alone["Stop"])
	}

	// The check alone registers only itself.
	only := buildThreadParams(Config{TurnEndHook: turnEnd}, newerCodex)["config"].(map[string]any)["hooks"].(map[string]any)
	if len(only) != 2 || only["Stop"] == nil || len(only["state"].(map[string]any)) != 1 {
		t.Fatalf("hooks with the check alone = %v", only)
	}
}

// stopRun reports a Stop hook run from source on the session's root
// thread, as codex-cli 0.177.1 does around a turn's end.
func stopRun(t *testing.T, s *Session, turn, source, status string) {
	t.Helper()
	run := map[string]any{
		"id": "stop:0:/<session-flags>/config.toml", "eventName": "stop", "handlerType": "command", "executionMode": "sync",
		"scope": "turn", "sourcePath": "/<session-flags>/config.toml", "source": source, "displayOrder": 0,
		"status": "running", "startedAt": 1, "entries": []any{},
	}
	notify(t, s, "hook/started", map[string]any{"turnId": turn, "run": run})
	completed := maps.Clone(run)
	completed["status"] = status
	notify(t, s, "hook/completed", map[string]any{"turnId": turn, "run": completed})
}

// The runs of a posts session's check render no row, blocked or not; a
// Stop hook of the user's own renders as every hook run does, and so does
// a session-flags Stop run on a session without the check.
func TestTheTurnEndCheckRendersNoRow(t *testing.T) {
	t.Parallel()
	hookRows := func(s *Session, rec *sessionStartEvents) int {
		rows := 0
		for _, event := range rec.take() {
			if event.Kind == provider.EventNotification && strings.Contains(strings.ToLower(event.Content), "stop hook") {
				rows++
			}
		}
		return rows
	}
	rec := &sessionStartEvents{}
	s := &Session{threadID: testThread, onEvent: rec.record, turnEndHook: &provider.TurnEndHook{Command: turnEndCommand}}
	s.setRootThreadID(sessionStartRootThread)
	turnStarted(t, s, "t1")
	stopRun(t, s, "t1", "sessionFlags", "blocked")
	stopRun(t, s, "t1", "sessionFlags", "completed")
	if rows := hookRows(s, rec); rows != 0 {
		t.Fatalf("rows of the check's runs = %d, want 0", rows)
	}
	stopRun(t, s, "t1", "user", "completed")
	if rows := hookRows(s, rec); rows != 2 {
		t.Fatalf("rows of the user's Stop hook = %d, want 2", rows)
	}

	plain := &sessionStartEvents{}
	without := &Session{threadID: testThread, onEvent: plain.record}
	without.setRootThreadID(sessionStartRootThread)
	turnStarted(t, without, "t1")
	stopRun(t, without, "t1", "sessionFlags", "completed")
	if rows := hookRows(without, plain); rows != 2 {
		t.Fatalf("rows of a session-flags Stop run without the check = %d, want 2", rows)
	}
}

// The reminder is the block output Codex reads from a Stop hook.
func TestCodexTurnEndReminder(t *testing.T) {
	t.Parallel()
	got, err := TurnEndReminder("post it")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"decision":"block","reason":"post it"}`; string(got) != want {
		t.Fatalf("reminder = %s, want %s", got, want)
	}
}

// A posts session's Codex registers the check at its thread's load and
// again at a cold reload (Session.Resume, which the reopen reconciler runs
// when the thread was unloaded), beside the memory hook: an unloaded
// thread comes back with only what the resume carries.
func TestAColdReloadRegistersTheTurnEndCheckAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	requestLog := filepath.Join(dir, "requests.jsonl")
	binary := writeInjectAppServer(t, dir, requestLog, "configured", "")
	recorder := &errorRecorder{}
	sess, err := NewSession(t.Context(), "thread-1", Config{
		Home: providertest.Home(), Reaper: procutiltest.Reaper(),
		Binary: binary, WorkDir: dir, SessionStartHook: partsHook(),
		TurnEndHook: &provider.TurnEndHook{Command: turnEndCommand, TimeoutSeconds: 5},
	}, recorder.onEvent)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	if err := sess.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	want := `[{"hooks":[{"command":` + string(mustJSON(t, turnEndCommand)) + `,"timeout":5,"type":"command"}]}]`
	for _, method := range []string{"thread/start", "thread/resume"} {
		config, _ := findRequestParams(t, requestLog, method)["config"].(map[string]any)
		hooks, _ := config["hooks"].(map[string]any)
		stop, err := json.Marshal(hooks["Stop"])
		if err != nil {
			t.Fatal(err)
		}
		if string(stop) != want {
			t.Errorf("%s Stop = %s\nwant %s", method, stop, want)
		}
		if hooks["SessionStart"] == nil {
			t.Errorf("%s dropped the memory hook: %v", method, hooks)
		}
	}
	if errs := recorder.take(); len(errs) > 0 {
		t.Fatalf("errors %v", errs)
	}
}

// The turn-end check's caller is the Stop hook input's thread and turn
// (codex-wire.md, Stop hook). A SubagentStop, which names the parent's
// session and the child's own turn and agent, or any other event, is not
// an end the check decides (codex-rs/hooks/src/schema.rs at rust-v0.178.0).
func TestReadTurnEndReadsTheThreadAndTurn(t *testing.T) {
	got, err := ReadTurnEnd([]byte(`{"session_id":"thread-1","turn_id":"turn-1","hook_event_name":"Stop","stop_hook_active":false}`))
	if err != nil || got.Agent == nil || *got.Agent != (provider.TurnEndAgent{Conversation: "thread-1", Turn: "turn-1"}) || got.Pending != provider.PendingNone {
		t.Fatalf("turn end %+v, %v", got, err)
	}
	for name, input := range map[string]string{
		"a subagent's end": `{"session_id":"thread-1","turn_id":"turn-c","hook_event_name":"SubagentStop","agent_id":"thread-c","agent_type":"worker"}`,
		"another event":    `{"session_id":"thread-1","turn_id":"turn-1","hook_event_name":"PostToolUse"}`,
	} {
		if _, err := ReadTurnEnd([]byte(input)); !errors.Is(err, provider.ErrTurnEndNotChecked) {
			t.Errorf("%s: %v, want ErrTurnEndNotChecked", name, err)
		}
	}
	for name, input := range map[string]string{
		"no session_id": `{"turn_id":"turn-1","hook_event_name":"Stop"}`,
		"no turn_id":    `{"session_id":"thread-1","hook_event_name":"Stop"}`,
		"no event":      `{"session_id":"thread-1","turn_id":"turn-1"}`,
	} {
		if _, err := ReadTurnEnd([]byte(input)); !errors.Is(err, provider.ErrNoTurnEndAgent) {
			t.Errorf("%s: %v, want ErrNoTurnEndAgent", name, err)
		}
	}
	if _, err := ReadTurnEnd([]byte(`not json`)); err == nil || errors.Is(err, provider.ErrTurnEndNotChecked) {
		t.Fatalf("unreadable input: %v", err)
	}
}
