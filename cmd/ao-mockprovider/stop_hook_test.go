package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/stringsx"
)

// blockOnceHook is a Stop hook command that blocks its first run with
// reason "Post or end quiet." and allows every later one, saving the input
// of run n as input-n.json in the scripts' folder.
func blockOnceHook(scripts hookScripts) string {
	dir := stringsx.ShellQuote(scripts.dir)
	return `n=$(cat ` + dir + `/count 2>/dev/null || echo 0); n=$((n+1)); echo $n > ` + dir + `/count; ` +
		`cat > ` + dir + `/input-$n.json; ` +
		`if [ $n -eq 1 ]; then printf '%s' '{"decision":"block","reason":"Post or end quiet."}'; fi`
}

// stopHookInput is the input the blockOnceHook command's run n received.
func stopHookInput(t *testing.T, scripts hookScripts, n int) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(scripts.dir, "input-"+strconv.Itoa(n)+".json"))
	if err != nil {
		t.Fatalf("run %d: %v", n, err)
	}
	var input map[string]any
	if err := json.Unmarshal(data, &input); err != nil {
		t.Fatalf("run %d input %q: %v", n, data, err)
	}
	return input
}

// claudeStopSettings is the --settings value declaring command as a Stop hook.
func claudeStopSettings(command string) string {
	return mustJSON(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": []any{
		map[string]any{"type": "command", "command": command, "timeout": 60},
	}}}}})
}

// claudeModelMessage is a main-agent message the model ended, streamed in
// the CLI's order (wirecaptures/claude/local_agent_outlives.ndjson): its
// `message_delta` names stop_reason end_turn.
func claudeModelMessage(id, text string) []string {
	stream := func(event string) string {
		return `{"type":"stream_event","event":` + event + `,"parent_tool_use_id":null}`
	}
	return []string{
		stream(`{"type":"message_start","message":{"id":"` + id + `","role":"assistant"}}`),
		stream(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		stream(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}`),
		`{"type":"assistant","message":{"id":"` + id + `","role":"assistant","content":[{"type":"text","text":"` + text + `"}]},"parent_tool_use_id":null}`,
		stream(`{"type":"content_block_stop","index":0}`),
		stream(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`),
		stream(`{"type":"message_stop"}`),
	}
}

const claudeModelEndResult = `{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}`

// claudeTurnEnds parses lines with the app's parser and names each turn
// end it reads, in order: "soft" for a message_delta's soft round close,
// "model end" for a `result` that is an ordinary model end, "other" for any
// other result.
func claudeTurnEnds(t *testing.T, lines []string) []string {
	t.Helper()
	parser := claude.NewParser()
	defer parser.Close()
	var ends []string
	for _, line := range lines {
		events, err := parser.ParseLine("thread-1", []byte(line))
		if err != nil {
			t.Fatalf("parser rejected %s: %v", line, err)
		}
		for _, evt := range events {
			switch end := evt.TurnComplete.(type) {
			case *provider.SoftRoundCloseMeta:
				ends = append(ends, "soft")
			case *provider.WireTurnCompleteMeta:
				if end.OrdinaryModelEnd {
					ends = append(ends, "model end")
				} else {
					ends = append(ends, "other")
				}
			}
		}
	}
	return ends
}

// A Claude process runs its Stop hooks where the CLI does: after the main
// agent's message_delta with stop_reason end_turn and before `result`. A
// block writes the CLI's feedback frame and notification, which the app's
// parser renders nothing for, and runs the hooks again with
// stop_hook_active true; the result follows the allow and reads as an
// ordinary model end. Each run is reported as stop_hook before its frames.
// A command's result, which no model message precedes, runs no hook and
// does not read as a model end; neither does a failed turn's.
func TestClaudeRunsStopHooksAfterTheModelEndsAndBeforeTheResult(t *testing.T) {
	scripts := newHookScripts(t)
	var buf bytes.Buffer
	e := newUnitEngine(t, &buf)
	e.cwd = t.TempDir()
	var reports []control.Report
	e.rep.observe = func(rep control.Report) {
		if rep.Kind != control.ReportStopHook {
			return
		}
		// The block's report precedes its frames; the allow's precedes the result.
		if strings.Contains(buf.String(), `"type":"result"`) || (rep.Detail == "block" && strings.Contains(buf.String(), "Stop hook feedback")) {
			t.Errorf("report %v posted after its frames; the wire so far:\n%s", rep, buf.String())
		}
		reports = append(reports, rep)
	}
	a := newClaudeAdapter(e, e.w, []string{"--settings", claudeStopSettings(blockOnceHook(scripts))})
	e.adapter = a
	vars := e.varsForTurn(1)

	message := claudeModelMessage("msg-1", "Looked at the board.")
	e.writeScenarioLines(vars, append(slices.Clone(message), claudeModelEndResult), false, 0, 0, 0)

	want := []control.Report{
		{Kind: control.ReportStopHook, SessionRef: "s1", Detail: "block", Input: "Post or end quiet."},
		{Kind: control.ReportStopHook, SessionRef: "s1", Detail: "allow"},
	}
	if !reflect.DeepEqual(reports, want) {
		t.Fatalf("reports = %s, want %s", mustJSON(reports), mustJSON(want))
	}
	lines := outputLines(&buf)
	if len(lines) != len(message)+3 || !slices.Equal(lines[:len(message)], message) || lines[len(lines)-1] != claudeModelEndResult {
		t.Fatalf("wire = %q, want the message through its message_stop, the feedback, the notification, then the result", lines)
	}
	feedback := frameFields(t, lines[len(message)])
	content, _ := feedback["message"].(map[string]any)["content"].([]any)
	if feedback["type"] != "user" || feedback["isSynthetic"] != true || len(content) != 1 ||
		content[0].(map[string]any)["text"] != "Stop hook feedback:\nPost or end quiet." {
		t.Fatalf("feedback frame = %s", lines[len(message)])
	}
	if notification := frameFields(t, lines[len(message)+1]); notification["subtype"] != "notification" || notification["key"] != "stop-hook-error" {
		t.Fatalf("notification frame = %s", lines[len(message)+1])
	}
	for n, active := range map[int]bool{1: false, 2: true} {
		if input := stopHookInput(t, scripts, n); input["hook_event_name"] != "Stop" || input["session_id"] != "s1" ||
			input["cwd"] != e.cwd || input["stop_hook_active"] != active {
			t.Fatalf("run %d input = %v", n, input)
		}
	}
	// The block's frames parse to nothing, and the result is the model's end.
	if ends := claudeTurnEnds(t, lines); !slices.Equal(ends, []string{"soft", "model end"}) {
		t.Fatalf("turn ends = %v, want the message's soft close, then the result's model end", ends)
	}

	// A command's result (a local command's synthetic output, replay echo
	// and result) runs no hook and is no model end.
	fixture, err := os.ReadFile(filepath.Join("..", "..", "internal", "provider", "wirecaptures", "claude", "local_command_20260803.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	command := strings.Split(strings.TrimSpace(string(fixture)), "\n")[3:6]
	buf.Reset()
	reports = nil
	e.writeScenarioLines(vars, command, false, 0, 0, 0)
	if lines := outputLines(&buf); len(reports) != 0 || !slices.Equal(lines, command) {
		t.Fatalf("command result: reports %v, wire %q", reports, lines)
	}
	if ends := claudeTurnEnds(t, command); !slices.Equal(ends, []string{"other"}) {
		t.Fatalf("the command's turn ends = %v, want one result that is no model end", ends)
	}

	// A failed turn's result runs no hook.
	buf.Reset()
	failed := `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["boom"]}`
	e.writeScenarioLines(vars, []string{failed}, false, 0, 0, 0)
	if lines := outputLines(&buf); len(reports) != 0 || len(lines) != 1 || lines[0] != failed {
		t.Fatalf("failed turn: reports %v, wire %q", reports, lines)
	}
}

// A turn's continuation is the model's answer to a block: it runs after
// the block's frames, its own end runs the hooks again with
// stop_hook_active true, and the turn's result follows their allow.
func TestClaudeRunsTheContinuationAfterABlock(t *testing.T) {
	scripts := newHookScripts(t)
	var buf bytes.Buffer
	e := newUnitEngine(t, &buf)
	e.cwd = t.TempDir()
	first := claudeModelMessage("msg-1", "Looked at the board.")
	continuation := claudeModelMessage("msg-2", "Posted it.")
	e.sc.Turns = []scenario.Turn{{
		Steps:        []scenario.Step{{Emit: &scenario.EmitStep{Lines: append(slices.Clone(first), claudeModelEndResult)}}},
		Continuation: []scenario.Step{{Emit: &scenario.EmitStep{Lines: continuation}}},
	}}
	var reports []string
	e.rep.observe = func(rep control.Report) {
		if rep.Kind == control.ReportStopHook {
			reports = append(reports, rep.Detail)
		}
	}
	e.adapter = newClaudeAdapter(e, e.w, []string{"--settings", claudeStopSettings(blockOnceHook(scripts))})

	e.runTurn(1)

	if !slices.Equal(reports, []string{"block", "allow"}) {
		t.Fatalf("stop hook runs = %v, want a block, then an allow", reports)
	}
	lines := outputLines(&buf)
	want := slices.Concat(first, []string{stopHookFeedback("Post or end quiet."), stopHookNotification}, continuation, []string{claudeModelEndResult})
	if !slices.Equal(lines, want) {
		t.Fatalf("wire = %q\nwant %q", lines, want)
	}
	if input := stopHookInput(t, scripts, 2); input["stop_hook_active"] != true {
		t.Fatalf("the run after the continuation: input = %v", input)
	}
	if ends := claudeTurnEnds(t, lines); !slices.Equal(ends, []string{"soft", "soft", "model end"}) {
		t.Fatalf("turn ends = %v, want each message's soft close, then one result's model end", ends)
	}

	// The continuation's end was the one the last runs answered: a later
	// result no model message precedes runs none.
	reports = nil
	e.writeScenarioLines(e.varsForTurn(2), []string{claudeModelEndResult}, false, 0, 0, 0)
	if len(reports) != 0 {
		t.Fatalf("a later result ran the hooks: %v", reports)
	}
}

// A Codex thread runs its trusted Stop hooks before the turn/completed of a
// turn the model ended, for the turn that frame completes, each reported as
// hook/started and hook/completed of the session-flags layer with scope
// turn, the run the app renders no row for (observeTurnEndHookRun). A block
// completes its run blocked and runs the hooks again with stop_hook_active
// true. A failed turn, and a completed one that carries an error, run none,
// and an untrusted Stop hook never runs. A turn start coalesced with its
// completion is written before the hooks run.
func TestCodexRunsTrustedStopHooksBeforeAModelEndedTurnCompletes(t *testing.T) {
	scripts := newHookScripts(t)
	command := blockOnceHook(scripts)
	var buf bytes.Buffer
	a := newCodexUnitAdapter(t, &buf, nil)
	a.e.cwd = t.TempDir()
	var reports []control.Report
	a.e.rep.observe = func(rep control.Report) {
		if rep.Kind == control.ReportStopHook {
			reports = append(reports, rep)
		}
	}
	start := func(hash string) {
		codexRequest(t, a, &buf, "thread/start", codexStopConfig(command, hash))
	}
	// The vars are the latest turn's; the frame completes an earlier one.
	vars := scenario.Vars{"THREAD_ID": "th-unit", "TURN_ID": "turn-2"}
	completed := `{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"th-unit","turn":{"id":"turn-1","status":"completed","error":null}}}`

	start(codexHookHash("stop", "", command, 60, nil))
	buf.Reset()
	a.e.writeScenarioLines(vars, []string{completed}, false, 0, 0, 0)
	want := []control.Report{
		{Kind: control.ReportStopHook, SessionRef: "th-unit", Detail: "block", Input: "Post or end quiet."},
		{Kind: control.ReportStopHook, SessionRef: "th-unit", Detail: "allow"},
	}
	if !reflect.DeepEqual(reports, want) {
		t.Fatalf("reports = %s, want %s", mustJSON(reports), mustJSON(want))
	}
	lines := outputLines(&buf)
	if len(lines) != 5 || lines[4] != completed {
		t.Fatalf("wire = %q, want two runs' started and completed, then turn/completed", lines)
	}
	expectCodexStopRuns(t, lines[:4], "turn-1", "running", "blocked", "running", "completed")
	for n, active := range map[int]bool{1: false, 2: true} {
		if input := stopHookInput(t, scripts, n); input["hook_event_name"] != "Stop" || input["session_id"] != "th-unit" ||
			input["turn_id"] != "turn-1" || input["cwd"] != a.e.cwd || input["stop_hook_active"] != active {
			t.Fatalf("run %d input = %v", n, input)
		}
	}

	// A turn start coalesced with its completion is written first.
	buf.Reset()
	reports = nil
	started := `{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"th-unit","turn":{"id":"turn-1"}}}`
	a.e.writeScenarioLines(vars, []string{started, completed}, true, 0, 0, 0)
	if lines := outputLines(&buf); len(reports) != 1 || len(lines) != 4 || lines[0] != started || lines[3] != completed {
		t.Fatalf("coalesced start and completion: reports %v, wire %q", reports, lines)
	} else {
		expectCodexStopRuns(t, lines[1:3], "turn-1", "running", "completed")
	}

	// A failed turn, and a completed one with an error, run no hook.
	for _, ended := range []string{
		`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"th-unit","turn":{"id":"turn-1","status":"failed","error":{"message":"boom"}}}}`,
		`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"th-unit","turn":{"id":"turn-1","status":"completed","error":{"message":"boom"}}}}`,
	} {
		buf.Reset()
		reports = nil
		a.e.writeScenarioLines(vars, []string{ended}, false, 0, 0, 0)
		if lines := outputLines(&buf); len(reports) != 0 || len(lines) != 1 {
			t.Fatalf("%s: reports %v, wire %q", ended, reports, lines)
		}
	}

	// An untrusted Stop hook never runs.
	start(codexHookHash("stop", "", "echo other", 60, nil))
	buf.Reset()
	a.e.writeScenarioLines(vars, []string{completed}, false, 0, 0, 0)
	if lines := outputLines(&buf); len(reports) != 0 || len(lines) != 1 {
		t.Fatalf("untrusted hook: reports %v, wire %q", reports, lines)
	}
}

// A turn's continuation is the model's answer to a block: its items run in
// the same turn after the blocked run, the hooks run again with
// stop_hook_active true, and the turn completes after their allow.
func TestCodexRunsTheContinuationAfterABlock(t *testing.T) {
	scripts := newHookScripts(t)
	command := blockOnceHook(scripts)
	var buf bytes.Buffer
	a := newCodexUnitAdapter(t, &buf, nil)
	a.e.cwd = t.TempDir()
	codexRequest(t, a, &buf, "thread/start", codexStopConfig(command, codexHookHash("stop", "", command, 60, nil)))
	item := func(id, text string) string {
		return `{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"${THREAD_ID}","turnId":"${TURN_ID}","item":{"type":"agentMessage","id":"` + id + `","text":"` + text + `"}}}`
	}
	a.e.sc.Turns = []scenario.Turn{{
		Steps: []scenario.Step{{Emit: &scenario.EmitStep{Lines: []string{
			`{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"${THREAD_ID}","turn":{"id":"${TURN_ID}"}}}`,
			item("msg-1", "Looked at the board."),
			`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"${THREAD_ID}","turn":{"id":"${TURN_ID}","status":"completed"}}}`,
		}}}},
		Continuation: []scenario.Step{{Emit: &scenario.EmitStep{Lines: []string{item("msg-2", "Posted it.")}}}},
	}}
	buf.Reset()

	a.e.runTurn(1)

	lines := outputLines(&buf)
	var methods []string
	for _, line := range lines {
		methods = append(methods, frameFields(t, line)["method"].(string))
	}
	wantMethods := []string{"turn/started", "item/completed", "hook/started", "hook/completed", "item/completed", "hook/started", "hook/completed", "turn/completed"}
	if !slices.Equal(methods, wantMethods) || !strings.Contains(lines[4], "Posted it.") {
		t.Fatalf("wire = %q\nwant %v with the continuation's item after the block", lines, wantMethods)
	}
	expectCodexStopRuns(t, []string{lines[2], lines[3], lines[5], lines[6]}, "turn-1", "running", "blocked", "running", "completed")
	if input := stopHookInput(t, scripts, 2); input["stop_hook_active"] != true {
		t.Fatalf("the run after the continuation: input = %v", input)
	}
}

// codexStopConfig is thread/start params declaring command as a
// session-flags Stop hook trusted with hash.
func codexStopConfig(command, hash string) string {
	return mustJSON(map[string]any{"config": map[string]any{"hooks": map[string]any{
		"Stop":  []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 60}}}},
		"state": map[string]any{codexSessionFlagsSource + ":stop:0:0": map[string]any{"trusted_hash": hash}},
	}}})
}

// expectCodexStopRuns checks that lines alternate hook/started and
// hook/completed of the session-flags Stop hook for turnID, with statuses.
func expectCodexStopRuns(t *testing.T, lines []string, turnID string, statuses ...string) {
	t.Helper()
	if len(lines) != len(statuses) {
		t.Fatalf("hook frames = %q, want %d", lines, len(statuses))
	}
	for i, line := range lines {
		var frame struct {
			Method string `json:"method"`
			Params struct {
				ThreadID string         `json:"threadId"`
				TurnID   string         `json:"turnId"`
				Run      map[string]any `json:"run"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("frame %d %q: %v", i, line, err)
		}
		method := "hook/started"
		if i%2 == 1 {
			method = "hook/completed"
		}
		run := frame.Params.Run
		if frame.Method != method || frame.Params.ThreadID != "th-unit" || frame.Params.TurnID != turnID ||
			run["eventName"] != "stop" || run["source"] != "sessionFlags" || run["scope"] != "turn" ||
			run["id"] != "stop:0:"+codexSessionFlagsSource || run["status"] != statuses[i] {
			t.Fatalf("frame %d = %s, want %s %s for %s", i, line, method, statuses[i], turnID)
		}
	}
}

// interruptAtGate runs turn 1 of e's scenario, interrupts it once it waits
// at gate, and returns when the turn has ended.
func interruptAtGate(t *testing.T, e *engine, gate string) {
	t.Helper()
	waiting := make(chan struct{})
	var once sync.Once
	observe := e.rep.observe
	e.rep.observe = func(rep control.Report) {
		if observe != nil {
			observe(rep)
		}
		if rep.Kind == control.ReportWaitingSignal && rep.Detail == gate {
			once.Do(func() { close(waiting) })
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.runTurn(1)
	}()
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatalf("turn never waited at %s", gate)
	}
	if !e.interruptTurn("") {
		t.Fatal("the turn was not interrupted")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupted turn never ended")
	}
}

// An interrupt during a block's continuation ends the turn interrupted:
// the turn's pending success `result` is discarded with the rest of the
// turn, and only the interrupted result is written.
func TestClaudeAnInterruptDuringTheContinuationEndsTheTurnInterrupted(t *testing.T) {
	scripts := newHookScripts(t)
	var buf bytes.Buffer
	e := newUnitEngine(t, &buf)
	e.cwd = t.TempDir()
	first := claudeModelMessage("msg-1", "Looked at the board.")
	e.sc.Turns = []scenario.Turn{{
		Steps: []scenario.Step{{Emit: &scenario.EmitStep{Lines: append(slices.Clone(first), claudeModelEndResult)}}},
		Continuation: []scenario.Step{
			{WaitSignal: &scenario.WaitSignalStep{Name: "continuing"}},
			{Emit: &scenario.EmitStep{Lines: claudeModelMessage("msg-2", "Posted it.")}},
		},
	}}
	e.adapter = newClaudeAdapter(e, e.w, []string{"--settings", claudeStopSettings(blockOnceHook(scripts))})

	interruptAtGate(t, e, "continuing")

	lines := outputLines(&buf)
	want := slices.Concat(first, []string{stopHookFeedback("Post or end quiet."), stopHookNotification})
	if len(lines) != len(want)+1 || !slices.Equal(lines[:len(want)], want) {
		t.Fatalf("wire = %q\nwant the message, the block's frames, then the interrupted result", lines)
	}
	if end := frameFields(t, lines[len(want)]); end["type"] != "result" || end["subtype"] != "error_during_execution" {
		t.Fatalf("the turn ended with %s, want the interrupted result alone", lines[len(want)])
	}
}

// A turn an interrupt ends between its model's end and its `result` takes
// that end with it: a later result no model end precedes, a command's,
// runs no Stop hook.
func TestClaudeAnInterruptedModelEndRunsNoLaterStop(t *testing.T) {
	scripts := newHookScripts(t)
	var buf bytes.Buffer
	e := newUnitEngine(t, &buf)
	e.cwd = t.TempDir()
	e.sc.Turns = []scenario.Turn{{Steps: []scenario.Step{
		{Emit: &scenario.EmitStep{Lines: claudeModelMessage("msg-1", "Looked at the board.")}},
		{WaitSignal: &scenario.WaitSignalStep{Name: "before-result"}},
		{Emit: &scenario.EmitStep{Lines: []string{claudeModelEndResult}}},
	}}}
	var runs []string
	e.rep.observe = func(rep control.Report) {
		if rep.Kind == control.ReportStopHook {
			runs = append(runs, rep.Detail)
		}
	}
	e.adapter = newClaudeAdapter(e, e.w, []string{"--settings", claudeStopSettings(blockOnceHook(scripts))})

	interruptAtGate(t, e, "before-result")
	command := `{"type":"result","subtype":"success","is_error":false,"num_turns":0,"result":"Current session"}`
	e.writeScenarioLines(e.varsForTurn(2), []string{command}, false, 0, 0, 0)

	if len(runs) != 0 {
		t.Fatalf("stop hook runs = %v, want none: the interrupted turn's model end ran them at a command's result", runs)
	}
}

// An interrupt during a block's continuation ends the Codex turn
// interrupted: its pending completed `turn/completed` is discarded with
// the rest of the turn.
func TestCodexAnInterruptDuringTheContinuationEndsTheTurnInterrupted(t *testing.T) {
	scripts := newHookScripts(t)
	command := blockOnceHook(scripts)
	var buf bytes.Buffer
	a := newCodexUnitAdapter(t, &buf, nil)
	a.e.cwd = t.TempDir()
	codexRequest(t, a, &buf, "thread/start", codexStopConfig(command, codexHookHash("stop", "", command, 60, nil)))
	a.e.sc.Turns = []scenario.Turn{{
		Steps: []scenario.Step{{Emit: &scenario.EmitStep{Lines: []string{
			`{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"${THREAD_ID}","turn":{"id":"${TURN_ID}"}}}`,
			`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"${THREAD_ID}","turn":{"id":"${TURN_ID}","status":"completed"}}}`,
		}}}},
		Continuation: []scenario.Step{
			{WaitSignal: &scenario.WaitSignalStep{Name: "continuing"}},
			{Emit: &scenario.EmitStep{Lines: []string{`{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"${THREAD_ID}","turnId":"${TURN_ID}","item":{"type":"agentMessage","id":"msg-2","text":"Posted it."}}}`}}},
		},
	}}
	buf.Reset()

	interruptAtGate(t, a.e, "continuing")

	lines := outputLines(&buf)
	var ends []string
	for _, line := range lines {
		var frame struct {
			Method string `json:"method"`
			Params struct {
				Turn struct {
					Status string `json:"status"`
				} `json:"turn"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &frame) == nil && frame.Method == "turn/completed" {
			ends = append(ends, frame.Params.Turn.Status)
		}
	}
	if !slices.Equal(ends, []string{"interrupted"}) {
		t.Fatalf("turn/completed statuses = %v, want the interrupted one alone; wire %q", ends, lines)
	}
}
