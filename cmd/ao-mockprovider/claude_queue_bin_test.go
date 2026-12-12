package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
)

// Queued-message consumption (claude-wire.md §Queued-message consumption).
// A user envelope that arrives mid-turn is acked `queued` on arrival either
// way. By default its `started`, init and replay echo follow at once. Under
// scenario.ClaudeOptions.HoldQueuedInput a drainQueuedInput step consumes it
// into the running turn (the CLI's mid-loop flavor); undrained, it is picked
// up after the running turn's last frame (the CLI's turn-pickup flavor).

const claudeResultLine = `{"type":"result","subtype":"success","is_error":false}`

// claudeTurnTextLines is one streamed text block keyed by the turn number,
// so the two turns of a scenario never share a message id.
var claudeTurnTextLines = []string{
	`{"type":"stream_event","event":"message_start","data":{"type":"message_start","message":{"id":"msg-${TURN}","role":"assistant"}}}`,
	`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
	`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello turn ${TURN}"}}}`,
	`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
	`{"type":"stream_event","event":"message_stop","data":{"type":"message_stop"}}`,
	`{"type":"assistant","message":{"id":"msg-${TURN}","role":"assistant","content":[{"type":"text","text":"hello turn ${TURN}"}]}}`,
}

func queuedUserLine(uuid, text string) string {
	return `{"type":"user","uuid":"` + uuid + `","message":{"role":"user","content":[{"type":"text","text":"` + text + `"}]}}`
}

// claudeHeldTurnScenario holds turn 1 open at "hold" after its text block;
// turn 2 answers with a text block of its own.
func claudeHeldTurnScenario(hold bool) *scenario.Scenario {
	sc := &scenario.Scenario{
		Version:  scenario.CurrentVersion,
		Name:     "queued-input",
		Provider: scenario.ProviderClaude,
		Turns: []scenario.Turn{
			{Label: "held", Steps: []scenario.Step{
				{Emit: &scenario.EmitStep{Lines: claudeTurnTextLines}},
				{WaitSignal: &scenario.WaitSignalStep{Name: "hold"}},
				{Emit: &scenario.EmitStep{Lines: []string{claudeResultLine}}},
			}},
			{Label: "reply", Steps: []scenario.Step{
				{Emit: &scenario.EmitStep{Lines: append(append([]string(nil), claudeTurnTextLines...), claudeResultLine)}},
			}},
		},
		AfterTurns: "silent",
	}
	if hold {
		sc.Claude = &scenario.ClaudeOptions{HoldQueuedInput: true}
	}
	return sc
}

func expectLifecycle(t *testing.T, line, commandUUID, state string) {
	t.Helper()
	var f struct {
		Type        string `json:"type"`
		CommandUUID string `json:"command_uuid"`
		State       string `json:"state"`
	}
	if err := json.Unmarshal([]byte(line), &f); err != nil {
		t.Fatalf("decode %q: %v", line, err)
	}
	if f.Type != "command_lifecycle" || f.CommandUUID != commandUUID || f.State != state {
		t.Fatalf("want command_lifecycle %s/%s, got %s", commandUUID, state, line)
	}
}

// expectNoLine fails on any stdout line within d: the negative half of a
// hold, which expectLine cannot state.
func (p *mockProc) expectNoLine(d time.Duration) {
	p.t.Helper()
	select {
	case line, ok := <-p.lines:
		if !ok {
			p.t.Fatalf("stdout closed while expecting silence; stderr:\n%s", p.stderr.String())
		}
		p.all = append(p.all, line)
		p.t.Fatalf("unexpected stdout line during a hold: %s", line)
	case <-time.After(d):
	}
}

// startHeldTurn opens turn 1 from a user envelope and drains its frames up
// to the "hold" gate, so the next stdin line arrives mid-turn.
func startHeldTurn(t *testing.T, p *mockProc) {
	t.Helper()
	p.send(queuedUserLine("u1", "first"))
	expectLifecycle(t, p.expectLine(testTimeout), "u1", "queued")
	expectLifecycle(t, p.expectLine(testTimeout), "u1", "started")
	p.expectLineContaining(`"subtype":"init"`, testTimeout)
	p.expectLineContaining(`"isReplay":true`, testTimeout)
	p.expectLineContaining(`"text_delta","text":"hello turn 1"`, testTimeout)
	p.expectLineContaining(`"type":"assistant"`, testTimeout)
}

func expectTurnTwoPickup(t *testing.T, p *mockProc) {
	t.Helper()
	expectLifecycle(t, p.expectLine(testTimeout), "u2", "started")
	p.expectLineContaining(`"subtype":"init"`, testTimeout)
	echo := p.expectLine(testTimeout)
	if !strings.Contains(echo, `"isReplay":true`) || !strings.Contains(echo, `"uuid":"u2"`) {
		t.Fatalf("turn-2 echo = %q", echo)
	}
}

func TestClaudeHeldQueuedInputWaitsForTheRunningTurn(t *testing.T) {
	args := append(append([]string(nil), claudeSessionArgs...), "--resume", "sess-q")
	p, advance := startControlledMock(t, claudeHeldTurnScenario(true), args)
	// No turn running: the option changes nothing about the first pickup.
	startHeldTurn(t, p)

	// Mid-turn: the ack on arrival, then nothing until the turn ends.
	p.send(queuedUserLine("u2", "second"))
	expectLifecycle(t, p.expectLine(testTimeout), "u2", "queued")
	p.expectNoLine(300 * time.Millisecond)

	// The running turn's last frame precedes the held pickup.
	advance("hold")
	if got := p.expectLine(testTimeout); got != claudeResultLine {
		t.Fatalf("line after the hold = %q, want turn-1 result", got)
	}
	expectTurnTwoPickup(t, p)
	p.expectLineContaining(`"text_delta","text":"hello turn 2"`, testTimeout)
	p.expectLineContaining(`"type":"result"`, testTimeout)

	p.closeStdinAndExpectExit(0, testTimeout)
	validateClaudeFrames(t, p.all)
}

func TestClaudeQueuedInputIsPickedUpMidTurnByDefault(t *testing.T) {
	args := append(append([]string(nil), claudeSessionArgs...), "--resume", "sess-q")
	p, advance := startControlledMock(t, claudeHeldTurnScenario(false), args)
	startHeldTurn(t, p)

	// The pickup frames are written while turn 1 still holds; turn 2's
	// steps queue behind it.
	p.send(queuedUserLine("u2", "second"))
	expectLifecycle(t, p.expectLine(testTimeout), "u2", "queued")
	expectTurnTwoPickup(t, p)
	p.expectNoLine(300 * time.Millisecond)

	advance("hold")
	if got := p.expectLine(testTimeout); got != claudeResultLine {
		t.Fatalf("line after the hold = %q, want turn-1 result", got)
	}
	p.expectLineContaining(`"text_delta","text":"hello turn 2"`, testTimeout)
	p.expectLineContaining(`"type":"result"`, testTimeout)

	p.closeStdinAndExpectExit(0, testTimeout)
	validateClaudeFrames(t, p.all)
}

// Once the running turn's model ended (its message_delta named end_turn)
// with no tool iteration left, a prompt that arrives runs as the next turn
// after the result, without the hold option too: the app may send then
// because it settles the turn at the model's end.
func TestClaudeInputAfterTheModelEndedWaitsForTheResult(t *testing.T) {
	sc := claudeHeldTurnScenario(false)
	ended := []string{
		`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}},"parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"message_stop"},"parent_tool_use_id":null}`,
	}
	sc.Turns[0].Steps[0] = scenario.Step{Emit: &scenario.EmitStep{Lines: append(slices.Clone(claudeTurnTextLines), ended...)}}
	// Turn 2 holds before its model ends.
	sc.Turns[1].Steps = []scenario.Step{
		{Emit: &scenario.EmitStep{Lines: claudeTurnTextLines}},
		{WaitSignal: &scenario.WaitSignalStep{Name: "hold-2"}},
		{Emit: &scenario.EmitStep{Lines: []string{claudeResultLine}}},
	}
	args := append(append([]string(nil), claudeSessionArgs...), "--resume", "sess-q")
	p, advance := startControlledMock(t, sc, args)
	startHeldTurn(t, p)
	p.expectLineContaining(`"message_stop"`, testTimeout)

	p.send(queuedUserLine("u2", "second"))
	expectLifecycle(t, p.expectLine(testTimeout), "u2", "queued")
	p.expectNoLine(300 * time.Millisecond)

	advance("hold")
	if got := p.expectLine(testTimeout); got != claudeResultLine {
		t.Fatalf("line after the hold = %q, want turn-1 result", got)
	}
	expectTurnTwoPickup(t, p)
	p.expectLineContaining(`"type":"assistant"`, testTimeout)

	// The ended turn's hold went with it: turn 2's model has not ended, so
	// a prompt now is picked up at once, the default.
	p.send(queuedUserLine("u3", "third"))
	expectLifecycle(t, p.expectLine(testTimeout), "u3", "queued")
	expectLifecycle(t, p.expectLine(testTimeout), "u3", "started")
	advance("hold-2")
	p.expectLineContaining(`"type":"result"`, testTimeout)

	p.closeStdinAndExpectExit(0, testTimeout)
	validateClaudeFrames(t, p.all)
}

// claudeDrainScenario is the held scenario with a drainQueuedInput step
// right after the hold.
func claudeDrainScenario() *scenario.Scenario {
	sc := claudeHeldTurnScenario(true)
	held := sc.Turns[0].Steps
	sc.Turns[0].Steps = []scenario.Step{held[0], held[1], {DrainQueuedInput: true}, held[2]}
	return sc
}

func readClaudeTranscript(t *testing.T, home, sessionID string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".claude", "projects", "mock", sessionID+".jsonl"))
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var rows []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("decode transcript row %q: %v", line, err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestClaudeDrainQueuedInputConsumesHeldInputIntoTheRunningTurn(t *testing.T) {
	home := t.TempDir()
	args := append(append([]string(nil), claudeSessionArgs...), "--resume", "sess-q")
	p, advance := startControlledMock(t, claudeDrainScenario(), args, control.EnvTranscriptHome+"="+home)
	startHeldTurn(t, p)

	for _, id := range []string{"u2", "u3"} {
		p.send(queuedUserLine(id, "held "+id))
		expectLifecycle(t, p.expectLine(testTimeout), id, "queued")
	}
	p.expectNoLine(300 * time.Millisecond)

	// The drain writes the echo and then `started` for each held message,
	// in arrival order, inside turn 1 with no init, and turn 1 then finishes.
	advance("hold")
	for _, id := range []string{"u2", "u3"} {
		echo := p.expectLine(testTimeout)
		if !strings.Contains(echo, `"isReplay":true`) || !strings.Contains(echo, `"uuid":"`+id+`"`) {
			t.Fatalf("drain echo for %s = %q", id, echo)
		}
		expectLifecycle(t, p.expectLine(testTimeout), id, "started")
	}
	if got := p.expectLine(testTimeout); got != claudeResultLine {
		t.Fatalf("line after the drain = %q, want turn-1 result", got)
	}
	// The drained messages open no turn of their own.
	p.expectNoLine(300 * time.Millisecond)

	// The next message is picked up as turn 2.
	p.send(queuedUserLine("u4", "next"))
	expectLifecycle(t, p.expectLine(testTimeout), "u4", "queued")
	expectLifecycle(t, p.expectLine(testTimeout), "u4", "started")
	p.expectLineContaining(`"subtype":"init"`, testTimeout)
	p.expectLineContaining(`"uuid":"u4"`, testTimeout)
	p.expectLineContaining(`"type":"result"`, testTimeout)

	// The transcript records each drained message as the CLI does: a
	// queued_command attachment naming the client uuid, parented to the
	// entry before it, and the next message parents to the last attachment.
	rows := readClaudeTranscript(t, home, "sess-q")
	if len(rows) != 4 || rows[0]["type"] != "user" || rows[0]["uuid"] != "u1" || rows[3]["type"] != "user" || rows[3]["uuid"] != "u4" {
		t.Fatalf("transcript = %+v, want u1, two drained attachments, u4", rows)
	}
	parent := "u1"
	for i, source := range []string{"u2", "u3"} {
		row := rows[i+1]
		attachment, _ := row["attachment"].(map[string]any)
		if row["type"] != "attachment" || row["parentUuid"] != parent || row["uuid"] == "" ||
			attachment["type"] != "queued_command" || attachment["source_uuid"] != source {
			t.Fatalf("drained transcript row for %s = %+v, want parent %s", source, row, parent)
		}
		parent = row["uuid"].(string)
	}
	if rows[3]["parentUuid"] != parent {
		t.Fatalf("u4 parentUuid = %v, want the last attachment %s", rows[3]["parentUuid"], parent)
	}

	p.closeStdinAndExpectExit(0, testTimeout)
	validateClaudeFrames(t, p.all)
}

func TestClaudeDrainQueuedInputWithNothingHeldWritesNothing(t *testing.T) {
	args := append(append([]string(nil), claudeSessionArgs...), "--resume", "sess-q")
	p, advance := startControlledMock(t, claudeDrainScenario(), args)
	startHeldTurn(t, p)

	advance("hold")
	if got := p.expectLine(testTimeout); got != claudeResultLine {
		t.Fatalf("line after an empty drain = %q, want turn-1 result", got)
	}

	p.closeStdinAndExpectExit(0, testTimeout)
	validateClaudeFrames(t, p.all)
}

// A cancelled held message is retired unrun: `cancelled` with no `started`,
// no echo, no transcript entry, and no turn of its own.
func TestClaudeCancelQueuedInputRetiresHeldInputUnrun(t *testing.T) {
	home := t.TempDir()
	sc := claudeHeldTurnScenario(true)
	held := sc.Turns[0].Steps
	sc.Turns[0].Steps = []scenario.Step{held[0], held[1], {CancelQueuedInput: true}, held[2]}
	args := append(append([]string(nil), claudeSessionArgs...), "--resume", "sess-q")
	p, advance := startControlledMock(t, sc, args, control.EnvTranscriptHome+"="+home)
	startHeldTurn(t, p)

	p.send(queuedUserLine("u2", "never run"))
	expectLifecycle(t, p.expectLine(testTimeout), "u2", "queued")
	advance("hold")
	expectLifecycle(t, p.expectLine(testTimeout), "u2", "cancelled")
	if got := p.expectLine(testTimeout); got != claudeResultLine {
		t.Fatalf("line after the cancel = %q, want turn-1 result", got)
	}
	p.expectNoLine(300 * time.Millisecond)

	rows := readClaudeTranscript(t, home, "sess-q")
	if len(rows) != 1 || rows[0]["uuid"] != "u1" {
		t.Fatalf("transcript = %+v, want only u1", rows)
	}
	p.closeStdinAndExpectExit(0, testTimeout)
	validateClaudeFrames(t, p.all)
}
