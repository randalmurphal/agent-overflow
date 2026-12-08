package claude

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

func TestTranscriptMirrorTurnsDirectForkedCommandIntoLiveSkill(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	started := parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	if len(started) != 2 || started[0].Kind != provider.EventToolStart || started[0].ItemType != "Command" || started[1].Kind != provider.EventCommandLifecycle {
		t.Fatalf("command start = %+v, want provisional command + lifecycle", started)
	}
	if events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"agent_metadata","agentType":"general-purpose"}]}`); len(events) != 0 {
		t.Fatalf("fork metadata emitted before classification: %+v", events)
	}

	// The prompt can be mirrored before the first attributed assistant row.
	// The row is already visible. Retain the prompt, then change that same
	// row to Skill when sidechain attribution proves this file is the fork root.
	if events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"user","uuid":"u-root","agentId":"root","timestamp":"2026-08-24T12:00:00Z","message":{"role":"user","content":"review the change"}}]}`); len(events) != 0 {
		t.Fatalf("unattributed mirror emitted beyond the existing command row: %+v", events)
	}
	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"assistant","uuid":"a-tool","agentId":"root","isSidechain":true,"attributionSkill":"code-review","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-root","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}]}`)
	if len(events) != 3 {
		t.Fatalf("attributed mirror batch emitted %d events, want launch + prompt + tool: %+v", len(events), events)
	}
	launchID := "claude-command:cmd-1"
	if events[0].Kind != provider.EventToolStart || events[0].ItemID != launchID || events[0].ItemType != "Skill" {
		t.Fatalf("direct command launch = %+v", events[0])
	}
	var launchMeta map[string]any
	if err := json.Unmarshal(events[0].Meta, &launchMeta); err != nil {
		t.Fatalf("decode launch meta: %v", err)
	}
	if _, ok := launchMeta["skillFork"].(map[string]any); !ok {
		t.Fatalf("live Skill launch has no durable fork proof: %s", events[0].Meta)
	}
	if launchMeta["directCommandFork"] != true {
		t.Fatalf("live Skill launch has no direct-command marker: %s", events[0].Meta)
	}
	if events[1].Kind != provider.EventUserText || events[1].ParentToolUseID != launchID {
		t.Fatalf("mirrored prompt = %+v", events[1])
	}
	if events[2].Kind != provider.EventToolStart || events[2].ParentToolUseID != launchID || events[2].ItemID != "toolu-read" {
		t.Fatalf("mirrored tool = %+v", events[2])
	}

	// Claude's ordinary command result is only the outer synthetic wrapper.
	// Once the mirror proves a fork, the wrapper stays hidden.
	if events := parse(`{"type":"assistant","message":{"id":"synthetic-1","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"review complete"}]}}`); len(events) != 0 {
		t.Fatalf("synthetic fork wrapper leaked: %+v", events)
	}
	if events := parse(`{"type":"assistant","message":{"id":"synthetic-2","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"second page"}]}}`); len(events) != 0 {
		t.Fatalf("second synthetic fork wrapper leaked: %+v", events)
	}
	final := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"assistant","uuid":"a-final","agentId":"root","isSidechain":true,"attributionSkill":"code-review","timestamp":"2026-08-24T12:00:02Z","message":{"id":"msg-final","role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"No findings."}]}}]}`)
	if len(final) != 1 || final[0].Kind != provider.EventTextDelta || final[0].ParentToolUseID != launchID {
		t.Fatalf("mirrored final = %+v", final)
	}

	result := parse(`{"type":"result","subtype":"success","is_error":false,"result":"review complete"}`)
	if len(result) != 3 || result[0].Kind != provider.EventToolComplete || result[0].ItemID != launchID || result[1].Kind != provider.EventCommandResult || result[2].Kind != provider.EventTurnComplete {
		t.Fatalf("result events = %+v", result)
	}
	if result[1].Content != "review complete\n\nsecond page" || result[1].ParentToolUseID != "" {
		t.Fatalf("fork result = %+v, want one combined top-level synthetic answer", result[1])
	}
	var resultMeta provider.CommandResultMeta
	if err := json.Unmarshal(result[1].Meta, &resultMeta); err != nil {
		t.Fatalf("decode result meta: %v", err)
	}
	if resultMeta.AgentResult == nil || resultMeta.AgentResult.LaunchID != launchID || resultMeta.AgentResult.SourceKind != "skill" || resultMeta.AgentResult.SourceName != "code-review" {
		t.Fatalf("fork result source = %+v", resultMeta.AgentResult)
	}
	var meta map[string]any
	if err := json.Unmarshal(result[0].Meta, &meta); err != nil {
		t.Fatalf("decode completion meta: %v", err)
	}
	if _, ok := meta["skillFork"].(map[string]any); !ok {
		t.Fatalf("completion has no skillFork marker: %s", result[0].Meta)
	}
	if meta["directCommandResult"] != true {
		t.Fatalf("completion has no direct-command result marker: %s", result[0].Meta)
	}
	terminal := parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"completed"}`)
	if len(terminal) != 1 || terminal[0].Kind != provider.EventCommandLifecycle {
		t.Fatalf("terminal events = %+v, want bookkeeping only after result settled the command", terminal)
	}
	if len(parser.transcriptMirror.projections) != 0 || len(parser.transcriptMirror.taskScopes) != 0 || len(parser.transcriptMirror.scopeOwners) != 0 {
		t.Fatalf("completed command retained mirror state: %+v", parser.transcriptMirror)
	}
}

func TestTranscriptMirrorDoesNotTurnAttributedMainWorkIntoSkill(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/brainstorm", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	started := parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	if len(started) != 2 || started[0].Kind != provider.EventToolStart || started[0].ItemType != "Command" {
		t.Fatalf("command start = %+v", started)
	}
	if events := parse(`{"type":"transcript_mirror","filePath":"/tmp/session.jsonl","entries":[{"type":"user","uuid":"u-root","attributionSkill":"brainstorm","timestamp":"2026-08-24T12:00:00Z","message":{"role":"user","content":"brainstorm this"}}]}`); len(events) != 0 {
		t.Fatalf("scope-unknown transcript emitted events: %+v", events)
	}
	if got := len(parser.transcriptMirror.pending["/tmp/session.jsonl"]); got != 1 {
		t.Fatalf("scope-unknown transcript buffered %d rows, want 1", got)
	}

	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/session.jsonl","entries":[{"type":"assistant","uuid":"a-agent","isSidechain":false,"attributionSkill":"brainstorm","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-root","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-agent","name":"Agent","input":{"description":"Survey implementation","prompt":"inspect"}}]}}]}`)
	if len(events) != 0 {
		t.Fatalf("attributed main transcript was projected as a fork: %+v", events)
	}
	command := parser.transcriptMirror.commands["cmd-1"]
	if command == nil || command.forked {
		t.Fatalf("main-transcript command classified as forked: %+v", command)
	}
	if len(parser.transcriptMirror.projections) != 0 {
		t.Fatalf("main transcript opened sidechain projections: %+v", parser.transcriptMirror.projections)
	}
	if len(parser.transcriptMirror.pending) != 0 || parser.transcriptMirror.totalPendingBytes != 0 {
		t.Fatalf("classified main transcript retained pending data: %+v", parser.transcriptMirror.pending)
	}
}

func TestTranscriptMirrorAgentMetadataWinsRaceWithTaskStarted(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/brainstorm", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	parent := parse(`{"type":"assistant","message":{"id":"msg-parent","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-agent","name":"Agent","input":{"description":"Survey implementation","prompt":"inspect","run_in_background":true}}]}}`)
	if len(parent) != 1 || parent[0].Kind != provider.EventToolStart || parent[0].ItemID != "toolu-agent" {
		t.Fatalf("parent Agent launch = %+v", parent)
	}
	parse(`{"type":"system","subtype":"task_started","task_id":"child-agent","tool_use_id":"toolu-agent","task_type":"local_agent"}`)
	if binding := parser.transcriptMirror.taskScopes["child-agent"]; binding.scope != "" {
		t.Fatalf("task_started unexpectedly owned an unmirrored launch: %+v", binding)
	}
	if events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"agent_metadata","agentType":"general-purpose","description":"Survey implementation","toolUseId":"toolu-agent","spawnDepth":1}]}`); len(events) != 0 {
		t.Fatalf("ordinary Agent metadata opened a duplicate mirror: %+v", events)
	}

	events := parse(`{"type":"assistant","parent_tool_use_id":"toolu-agent","message":{"id":"msg-child","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}`)
	if len(events) == 0 {
		t.Fatal("ordinary child stdout emitted no events")
	}
	childTool := events[len(events)-1]
	if childTool.Kind != provider.EventToolStart || childTool.ItemID != "toolu-read" || childTool.ParentToolUseID != "toolu-agent" {
		t.Fatalf("ordinary child stdout = %+v, want child tool beneath Agent launch", events)
	}
	if events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"assistant","uuid":"a-child","agentId":"child-agent","isSidechain":true,"attributionSkill":"brainstorm","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-child","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}]}`); len(events) != 0 {
		t.Fatalf("ordinary Agent mirror duplicated stdout: %+v", events)
	}
	command := parser.transcriptMirror.commands["cmd-1"]
	if command == nil || command.forked {
		t.Fatalf("inline command classified as forked Skill: %+v", command)
	}
	if projection := parser.transcriptMirror.projections["/tmp/agent-child-agent.jsonl"]; projection != nil {
		t.Fatalf("ordinary Agent opened mirror projection: %+v", projection)
	}
	parser.noteMirrorTaskScope("child-agent", "toolu-agent", true)
	if binding := parser.transcriptMirror.taskScopes["child-agent"]; binding.needsProjection {
		t.Fatalf("later task_started promoted duplicate mirror: %+v", binding)
	}
	parser.finishMirroredTask(testThread, "child-agent", false)
	if _, exists := parser.transcriptMirror.taskScopes["child-agent"]; exists {
		t.Fatal("terminal ordinary task retained mirror classification")
	}
}

func TestTranscriptMirrorWaitsForForkMetadata(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	if events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"assistant","uuid":"a-root","agentId":"root","isSidechain":true,"attributionSkill":"code-review","message":{"id":"msg-root","role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"reviewing"}]}}]}`); len(events) != 0 {
		t.Fatalf("unproven fork emitted events: %+v", events)
	}
	if parser.transcriptMirror.commands["cmd-1"].forked {
		t.Fatal("sidechain attribution alone classified the command as a Skill")
	}

	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"agent_metadata","agentType":"general-purpose"}]}`)
	if len(events) != 2 || events[0].Kind != provider.EventToolStart || events[0].ItemType != "Skill" || events[1].Kind != provider.EventTextDelta {
		t.Fatalf("confirmed fork events = %+v", events)
	}
}

func TestTranscriptMirrorRejectsChangingAgentMetadataOwner(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/brainstorm", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session
	parse := func(line string) ([]provider.ProviderEvent, error) {
		return parser.ParseLine(testThread, []byte(line))
	}

	if _, err := parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`); err != nil {
		t.Fatalf("start command: %v", err)
	}
	if _, err := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"agent_metadata","toolUseId":"toolu-agent"}]}`); err != nil {
		t.Fatalf("initial metadata: %v", err)
	}
	_, err := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"agent_metadata","toolUseId":"toolu-other"}]}`)
	if err == nil || !strings.Contains(err.Error(), "changed agent_metadata toolUseId") {
		t.Fatalf("changed metadata owner returned %v", err)
	}
}

func TestInspectMirrorEntriesRejectsInconsistentBatches(t *testing.T) {
	cases := []struct {
		name, first, second, wantErr string
	}{
		{"mixed transcript scopes", `{"uuid":"main","isSidechain":false}`, `{"uuid":"child","isSidechain":true}`, "mixes main-transcript and sidechain"},
		{"conflicting agent_metadata owners", `{"type":"agent_metadata","toolUseId":"toolu-one"}`, `{"type":"agent_metadata","toolUseId":"toolu-two"}`, "conflicting agent_metadata"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := inspectMirrorEntries([]json.RawMessage{json.RawMessage(tc.first), json.RawMessage(tc.second)})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s returned %v", tc.name, err)
			}
		})
	}
}

func TestTranscriptMirrorSyntheticAnswerBeatsCancelledLifecycleForStatus(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v", err)
		}
		return events
	}
	parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"agent_metadata","agentType":"general-purpose"}]}`)
	parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"assistant","uuid":"a-tool","agentId":"root","isSidechain":true,"attributionSkill":"code-review","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-root","role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"reviewed"}]}}]}`)
	parse(`{"type":"assistant","message":{"id":"synthetic-1","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"final findings"}]}}`)
	events := parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"cancelled"}`)
	if len(events) < 2 || events[0].Kind != provider.EventToolComplete || events[1].Kind != provider.EventCommandResult {
		t.Fatalf("terminal events = %+v", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil {
		t.Fatalf("decode completion meta: %v", err)
	}
	if meta["is_error"] == true {
		t.Fatalf("synthetic answer rendered as failed: %s", events[0].Meta)
	}
}

func TestTranscriptMirrorEmptySyntheticWrapperDoesNotHideCancelledStatus(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v", err)
		}
		return events
	}
	parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"agent_metadata","agentType":"general-purpose"}]}`)
	parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"assistant","uuid":"a-tool","agentId":"root","isSidechain":true,"attributionSkill":"code-review","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-root","role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"reviewed"}]}}]}`)
	parse(`{"type":"assistant","message":{"id":"synthetic-1","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":""}]}}`)
	events := parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"cancelled"}`)
	if len(events) == 0 || events[0].Kind != provider.EventToolComplete {
		t.Fatalf("terminal events = %+v", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil {
		t.Fatalf("decode completion meta: %v", err)
	}
	if meta["is_error"] != true {
		t.Fatalf("empty wrapper hid cancelled status: %s", events[0].Meta)
	}
}

func TestTranscriptMirrorNestedProjectionInheritsCommandAndIsReleased(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)
	parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"agent_metadata","agentType":"general-purpose"}]}`)
	root := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-root.jsonl","entries":[{"type":"assistant","uuid":"a-launch","agentId":"root","isSidechain":true,"attributionSkill":"code-review","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-root","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-child","name":"Agent","input":{"description":"nested review","prompt":"inspect"}}]}},{"type":"user","uuid":"u-child-result","agentId":"root","isSidechain":true,"timestamp":"2026-08-24T12:00:02Z","toolUseResult":{"agentId":"child-agent"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu-child","content":"spawned"}]}}]}`)
	if len(root) < 2 {
		t.Fatalf("root mirror did not emit nested launch: %+v", root)
	}
	if binding := parser.transcriptMirror.taskScopes["child-agent"]; binding.scope != "toolu-child" {
		t.Fatalf("nested task binding = %+v", binding)
	}

	child := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"assistant","uuid":"a-child","agentId":"child-agent","isSidechain":true,"timestamp":"2026-08-24T12:00:03Z","message":{"id":"msg-child","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}]}`)
	if len(child) < 2 {
		t.Fatalf("child mirror was not projected: %+v", child)
	}
	projection := parser.transcriptMirror.projections["/tmp/agent-child-agent.jsonl"]
	if projection == nil || projection.commandUUID != "cmd-1" {
		t.Fatalf("nested projection did not inherit root command: %+v", projection)
	}
	parser.noteMirrorTaskScope("child-agent", "toolu-child", true)
	if binding := parser.transcriptMirror.taskScopes["child-agent"]; binding.projectionKey != "/tmp/agent-child-agent.jsonl" || !binding.needsProjection {
		t.Fatalf("later task_started discarded nested projection binding: %+v", binding)
	}

	parse(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"completed"}`)
	state := parser.transcriptMirror
	if len(state.projections) != 0 || len(state.taskScopes) != 0 || len(state.scopeOwners) != 0 {
		t.Fatalf("completed nested command retained mirror state: %+v", state)
	}
}

func TestTranscriptMirrorProjectsNestedBatchThatArrivesAfterTaskTerminal(t *testing.T) {
	parser := NewParser()
	state := parser.ensureTranscriptMirrorState()
	if _, err := state.newProjection("/tmp/agent-root.jsonl", "root-launch", "root", "cmd-1"); err != nil {
		t.Fatalf("new root projection: %v", err)
	}
	state.scopeOwners["toolu-child"] = "/tmp/agent-root.jsonl"
	state.taskScopes["child-agent"] = mirrorTaskScope{scope: "toolu-child", needsProjection: true}

	if events := parser.finishMirroredTask(testThread, "child-agent", false); len(events) != 0 {
		t.Fatalf("terminal before projection emitted events: %+v", events)
	}
	if !state.taskScopes["child-agent"].terminal {
		t.Fatal("terminal-before-mirror binding was discarded")
	}

	events, err := parser.ParseLine(testThread, []byte(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"assistant","uuid":"a-child","agentId":"child-agent","timestamp":"2026-08-24T12:00:03Z","message":{"id":"msg-child","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}]}`))
	if err != nil {
		t.Fatalf("late child mirror: %v", err)
	}
	if len(events) < 2 {
		t.Fatalf("late child mirror was not projected: %+v", events)
	}
	later, err := parser.ParseLine(testThread, []byte(`{"type":"transcript_mirror","filePath":"/tmp/agent-child-agent.jsonl","entries":[{"type":"assistant","uuid":"a-child-last","agentId":"child-agent","timestamp":"2026-08-24T12:00:04Z","message":{"id":"msg-child-last","role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"done"}]}}]}`))
	if err != nil {
		t.Fatalf("later child mirror: %v", err)
	}
	if len(later) == 0 {
		t.Fatal("a second batch after the terminal was dropped")
	}
	if state.projections["/tmp/agent-root.jsonl"] == nil {
		t.Fatal("the late child removed its parent projection")
	}
}

func TestDirectNonForkingCommandKeepsItsCommandResult(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-usage", "/usage", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v", err)
		}
		return events
	}
	started := parse(`{"type":"command_lifecycle","command_uuid":"cmd-usage","state":"started"}`)
	if len(started) != 2 || started[0].Kind != provider.EventToolStart || started[0].ItemType != "Command" {
		t.Fatalf("non-fork command start = %+v", started)
	}
	if events := parse(`{"type":"assistant","message":{"id":"synthetic-usage","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"Usage: 42%"}]}}`); len(events) != 0 {
		t.Fatalf("command output was not held until classification: %+v", events)
	}
	events := parse(`{"type":"result","subtype":"success","is_error":false,"result":"Usage: 42%"}`)
	if len(events) != 3 || events[0].Kind != provider.EventCommandResult || events[1].Kind != provider.EventToolComplete || events[1].Content != "Usage: 42%" || events[2].Kind != provider.EventTurnComplete {
		t.Fatalf("non-fork result events = %+v", events)
	}
	var resultMeta provider.CommandResultMeta
	if err := json.Unmarshal(events[0].Meta, &resultMeta); err != nil || !resultMeta.Suppressed {
		t.Fatalf("non-fork command result signal was not row-suppressed: meta=%s err=%v", events[0].Meta, err)
	}
	terminal := parse(`{"type":"command_lifecycle","command_uuid":"cmd-usage","state":"completed"}`)
	if len(terminal) != 1 || terminal[0].Kind != provider.EventCommandLifecycle {
		t.Fatalf("non-fork terminal events = %+v, want bookkeeping only", terminal)
	}
}

func TestDirectCommandWithoutSyntheticOutputSettlesBeforeTurnComplete(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-compact", "/compact", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v", err)
		}
		return events
	}
	parse(`{"type":"command_lifecycle","command_uuid":"cmd-compact","state":"started"}`)
	events := parse(`{"type":"result","subtype":"success","is_error":false,"result":""}`)
	if len(events) != 2 || events[0].Kind != provider.EventToolComplete || events[1].Kind != provider.EventTurnComplete {
		t.Fatalf("compact result events = %+v, want command completion before turn completion", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil {
		t.Fatalf("decode completion meta: %v", err)
	}
	if meta["is_error"] == true {
		t.Fatalf("successful output-free command rendered as failed: %s", events[0].Meta)
	}
	terminal := parse(`{"type":"command_lifecycle","command_uuid":"cmd-compact","state":"completed"}`)
	if len(terminal) != 1 || terminal[0].Kind != provider.EventCommandLifecycle {
		t.Fatalf("compact terminal events = %+v, want bookkeeping only", terminal)
	}
}

func TestFailedDirectCommandSettlesAsErrorBeforeTurnComplete(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-failed", "/compact", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session

	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v", err)
		}
		return events
	}
	parse(`{"type":"command_lifecycle","command_uuid":"cmd-failed","state":"started"}`)
	events := parse(`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["compaction failed"]}`)
	if len(events) != 2 || events[0].Kind != provider.EventToolComplete || events[1].Kind != provider.EventTurnComplete {
		t.Fatalf("failed result events = %+v, want command completion before turn completion", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil {
		t.Fatalf("decode completion meta: %v", err)
	}
	if meta["is_error"] != true {
		t.Fatalf("failed command rendered as successful: %s", events[0].Meta)
	}
	turnComplete, ok := events[1].TurnComplete.(*provider.WireTurnCompleteMeta)
	if !ok || turnComplete.StopReason != "error" {
		t.Fatalf("failed command turn completion = %+v", events[1].TurnComplete)
	}
	terminal := parse(`{"type":"command_lifecycle","command_uuid":"cmd-failed","state":"cancelled"}`)
	if len(terminal) != 1 || terminal[0].Kind != provider.EventCommandLifecycle {
		t.Fatalf("failed command terminal events = %+v, want bookkeeping only", terminal)
	}
}

func TestTranscriptMirrorClassifiesAttributedBatchBeforePendingBounds(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-large", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session
	if _, err := parser.ParseLine(testThread, []byte(`{"type":"command_lifecycle","command_uuid":"cmd-large","state":"started"}`)); err != nil {
		t.Fatalf("start command: %v", err)
	}

	entries := make([]map[string]any, 0, maxPendingMirrorEntries+3)
	entries = append(entries, map[string]any{
		"type": "agent_metadata", "agentType": "general-purpose",
	})
	for i := 0; i <= maxPendingMirrorEntries; i++ {
		entries = append(entries, map[string]any{
			"type":        "user",
			"uuid":        fmt.Sprintf("u-%d", i),
			"agentId":     "root",
			"isSidechain": true,
			"timestamp":   "2026-08-24T12:00:00Z",
			"message": map[string]any{
				"role":    "user",
				"content": fmt.Sprintf("prompt %d", i),
			},
		})
	}
	entries = append(entries, map[string]any{
		"type":             "assistant",
		"uuid":             "a-attributed",
		"agentId":          "root",
		"isSidechain":      true,
		"attributionSkill": "code-review",
		"timestamp":        "2026-08-24T12:00:01Z",
		"message": map[string]any{
			"id": "msg-attributed", "role": "assistant", "model": "claude-opus-4-1",
			"content": []map[string]any{{"type": "text", "text": "reviewing"}},
		},
	})
	line, err := json.Marshal(map[string]any{
		"type": "transcript_mirror", "filePath": "/tmp/agent-root.jsonl", "entries": entries,
	})
	if err != nil {
		t.Fatalf("marshal mirror: %v", err)
	}
	events, err := parser.ParseLine(testThread, line)
	if err != nil {
		t.Fatalf("parse mirror: %v", err)
	}
	if got, want := len(events), len(entries); got != want {
		t.Fatalf("attributed batch emitted %d events, want launch plus %d renderable entries", got, len(entries)-1)
	}
}

func TestTranscriptMirrorPendingBufferHasByteAndCountBounds(t *testing.T) {
	state := (&Parser{}).ensureTranscriptMirrorState()
	entry := json.RawMessage(`{"uuid":"u","content":"` + string(make([]byte, maxPendingMirrorFileBytes)) + `"}`)
	state.bufferPending("large", "cmd", []json.RawMessage{entry})
	if len(state.pending["large"]) != 0 || state.totalPendingBytes != 0 {
		t.Fatalf("oversized pending entry retained: entries=%d bytes=%d", len(state.pending["large"]), state.totalPendingBytes)
	}
	small := json.RawMessage(`{"uuid":"u"}`)
	entries := make([]json.RawMessage, maxPendingMirrorEntries+1)
	for i := range entries {
		entries[i] = small
	}
	state.bufferPending("small", "cmd", entries)
	if got := len(state.pending["small"]); got != maxPendingMirrorEntries {
		t.Fatalf("pending entries = %d, want %d", got, maxPendingMirrorEntries)
	}
	state.clearPending("small")
	if state.totalPendingBytes != 0 {
		t.Fatalf("cleared pending bytes = %d, want 0", state.totalPendingBytes)
	}
}

func TestTranscriptMirrorPendingBoundSurfacesVisibleDegradationOnce(t *testing.T) {
	session := &Session{}
	session.directCommands.note("cmd-1", "/code-review high", provider.SendOptions{})
	parser := NewParser()
	parser.peerTurns = session
	if _, err := parser.ParseLine(testThread, []byte(`{"type":"command_lifecycle","command_uuid":"cmd-1","state":"started"}`)); err != nil {
		t.Fatalf("start command: %v", err)
	}

	entries := make([]map[string]any, maxPendingMirrorEntries+1)
	for i := range entries {
		entries[i] = map[string]any{
			"type": "user", "uuid": fmt.Sprintf("u-%d", i), "agentId": "root",
			"message": map[string]any{"role": "user", "content": fmt.Sprintf("prompt %d", i)},
		}
	}
	line, err := json.Marshal(map[string]any{
		"type": "transcript_mirror", "filePath": "/tmp/agent-root.jsonl", "entries": entries,
	})
	if err != nil {
		t.Fatalf("marshal mirror: %v", err)
	}
	events, err := parser.ParseLine(testThread, line)
	if err != nil {
		t.Fatalf("parse mirror: %v", err)
	}
	if len(events) != 1 || events[0].Kind != provider.EventNotification || events[0].ParentToolUseID != "claude-command:cmd-1" {
		t.Fatalf("degradation events = %+v", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil || meta["kind"] != "transcript_mirror_degraded" {
		t.Fatalf("degradation meta = %s err=%v", events[0].Meta, err)
	}
	if !strings.Contains(events[0].Content, "could not be shown") {
		t.Fatalf("degradation content = %q", events[0].Content)
	}

	replay, err := parser.ParseLine(testThread, line)
	if err != nil {
		t.Fatalf("parse repeated mirror: %v", err)
	}
	if len(replay) != 0 {
		t.Fatalf("repeated degradation emitted again: %+v", replay)
	}
}

func TestTranscriptMirrorContinuesManuallyBackgroundedAgent(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-agent","name":"Agent","input":{"description":"review","subagent_type":"Explore","prompt":"inspect"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"agent-bg","task_type":"local_agent","tool_use_id":"toolu-agent"}`)
	parse(`{"type":"system","subtype":"task_updated","task_id":"agent-bg","patch":{"is_backgrounded":true}}`)

	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-agent-bg.jsonl","entries":[{"type":"user","uuid":"u-bg","agentId":"agent-bg","timestamp":"2026-08-24T12:00:00Z","message":{"role":"user","content":"inspect"}},{"type":"assistant","uuid":"a-bg","agentId":"agent-bg","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-bg","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-bg-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}]}`)
	if len(events) != 3 {
		t.Fatalf("background mirror emitted %d events: %+v", len(events), events)
	}
	if events[0].Kind != provider.EventToolStart || events[0].ItemID != "toolu-agent" {
		t.Fatalf("background mirror marker = %+v", events[0])
	}
	for _, event := range events[1:] {
		if event.ParentToolUseID != "toolu-agent" {
			t.Fatalf("background mirror event escaped launch scope: %+v", event)
		}
	}

	// A cumulative/replayed mirror batch is deduped by transcript uuid.
	if replay := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-agent-bg.jsonl","entries":[{"type":"assistant","uuid":"a-bg","agentId":"agent-bg","timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-bg","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-bg-read","name":"Read","input":{"file_path":"/repo/a.go"}}]}}]}`); len(replay) != 0 {
		t.Fatalf("replayed mirror row emitted twice: %+v", replay)
	}
}

// A mirrored API error happened inside the backgrounded agent. The main
// turn's outcome is stdout's to report, so the error is the agent's own
// row and never a fatal turn error.
func TestTranscriptMirrorAgentErrorIsNeverFatal(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-agent","name":"Agent","input":{"description":"review","subagent_type":"Explore","prompt":"inspect"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"agent-bg","task_type":"local_agent","tool_use_id":"toolu-agent"}`)
	parse(`{"type":"system","subtype":"task_updated","task_id":"agent-bg","patch":{"is_backgrounded":true}}`)

	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-agent-bg.jsonl","entries":[{"type":"assistant","uuid":"a-err","agentId":"agent-bg","isSidechain":true,"isApiErrorMessage":true,"timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-err","role":"assistant","model":"claude-opus-4-1","error":"rate_limit","content":[{"type":"text","text":"API Error: rate_limit"}]}}]}`)
	var found bool
	for _, event := range events {
		if event.Kind != provider.EventError {
			continue
		}
		found = true
		if event.ParentToolUseID != "toolu-agent" {
			t.Fatalf("mirrored error escaped the launch scope: %+v", event)
		}
		var meta map[string]any
		if err := json.Unmarshal(event.Meta, &meta); err != nil {
			t.Fatalf("decode error meta %s: %v", event.Meta, err)
		}
		if meta["fatal"] != false {
			t.Fatalf("mirrored error meta = %s, want fatal false", event.Meta)
		}
	}
	if !found {
		t.Fatalf("mirrored API error row emitted no error event: %+v", events)
	}
}

func TestTranscriptMirrorRateLimitCarriesSubagentFailureMeta(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"toolu-agent","name":"Agent","input":{"description":"review","subagent_type":"Explore","model":"claude-fable-5-2","prompt":"inspect"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"agent-bg","task_type":"local_agent","tool_use_id":"toolu-agent"}`)
	parse(`{"type":"system","subtype":"task_updated","task_id":"agent-bg","patch":{"is_backgrounded":true}}`)

	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-agent-bg.jsonl","entries":[{"type":"assistant","uuid":"a-err","agentId":"agent-bg","isSidechain":true,"isApiErrorMessage":true,"timestamp":"2026-08-24T12:00:01Z","message":{"id":"msg-err","role":"assistant","model":"<synthetic>","error":"rate_limit","content":[{"type":"text","text":"You've hit your limit"}]}}]}`)
	var errEvt *provider.ProviderEvent
	for i := range events {
		if events[i].Kind == provider.EventError {
			errEvt = &events[i]
			break
		}
	}
	if errEvt == nil {
		t.Fatalf("mirrored rate_limit emitted no EventError: %+v", events)
	}
	if errEvt.ParentToolUseID != "toolu-agent" {
		t.Fatalf("ParentToolUseID = %q, want toolu-agent", errEvt.ParentToolUseID)
	}
	var meta map[string]any
	if err := json.Unmarshal(errEvt.Meta, &meta); err != nil {
		t.Fatalf("decode meta %s: %v", errEvt.Meta, err)
	}
	if meta["fatal"] != false {
		t.Fatalf("meta.fatal = %v, want false", meta["fatal"])
	}
	if errEvt.Failure == nil {
		t.Fatalf("expected FailureMeta on mirrored rate_limit EventError")
	}
	if errEvt.Failure.Reason != provider.FailureReasonUsageLimit ||
		errEvt.Failure.Class != provider.FailureTransient ||
		errEvt.Failure.Boundary != provider.FailureBoundaryTurn ||
		errEvt.Failure.Scope != provider.FailureScopeEventTurn ||
		errEvt.Failure.Code != "rate_limit" ||
		errEvt.Failure.Model != "claude-fable-5-2" {
		t.Fatalf("Failure = %+v, want usage_limit transient turn event-scope model=claude-fable-5-2", errEvt.Failure)
	}

	// Non-rate-limit mirrored errors do not synthesize usage-limit FailureMeta.
	other := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-agent-bg.jsonl","entries":[{"type":"assistant","uuid":"a-err-2","agentId":"agent-bg","isSidechain":true,"isApiErrorMessage":true,"timestamp":"2026-08-24T12:00:02Z","message":{"id":"msg-err-2","role":"assistant","model":"<synthetic>","error":"server_error","content":[{"type":"text","text":"API Error: 500"}]}}]}`)
	for _, ev := range other {
		if ev.Kind == provider.EventError && ev.Failure != nil {
			t.Fatalf("non-rate_limit mirrored error unexpectedly set Failure = %+v", ev.Failure)
		}
	}
}

// An ordinary async agent streams on stdout, so its mirror batches are
// dropped — except compaction rows, which stdout never carries. The tap
// forwards exactly those, scoped to the launch, paired with their summary,
// and deduplicated against mirror re-sends.
func TestTranscriptMirrorTapsAsyncAgentCompaction(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-async","name":"Agent","input":{"description":"work","subagent_type":"general-purpose","prompt":"go"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"ag-async","task_type":"local_agent","tool_use_id":"toolu-async"}`)

	// Ordinary sidechain content stays dropped: stdout already carries it.
	if dropped := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-async.jsonl","entries":[{"type":"assistant","uuid":"a-1","agentId":"ag-async","isSidechain":true,"timestamp":"2026-08-24T12:00:00Z","message":{"id":"msg-1","role":"assistant","model":"m","content":[{"type":"text","text":"hi"}]}}]}`); len(dropped) != 0 {
		t.Fatalf("async agent content batch emitted events: %+v", dropped)
	}

	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-async.jsonl","entries":[{"type":"system","subtype":"compact_boundary","uuid":"cb-1","parentUuid":null,"agentId":"ag-async","isSidechain":true,"content":"Conversation compacted","timestamp":"2026-08-24T12:01:00Z","compactMetadata":{"trigger":"auto","preTokens":294445,"durationMs":147213,"preservedSegment":{"headUuid":"x"}}},{"type":"user","uuid":"cs-1","parentUuid":"cb-1","agentId":"ag-async","isSidechain":true,"isCompactSummary":true,"timestamp":"2026-08-24T12:01:00Z","message":{"role":"user","content":"summary of everything"}}]}`)
	if len(events) != 1 {
		t.Fatalf("compaction batch emitted %d events, want 1: %+v", len(events), events)
	}
	boundary := events[0]
	if boundary.Kind != provider.EventCompactBoundary || boundary.ItemID != "cb-1" {
		t.Fatalf("tapped boundary = %+v", boundary)
	}
	if boundary.ParentToolUseID != "toolu-async" {
		t.Fatalf("tapped boundary escaped launch scope: %+v", boundary)
	}
	if boundary.ThreadID != testThread {
		t.Fatalf("tapped boundary thread = %q", boundary.ThreadID)
	}
	var meta map[string]any
	if err := json.Unmarshal(boundary.Meta, &meta); err != nil {
		t.Fatalf("boundary meta: %v", err)
	}
	if meta["trigger"] != "auto" || meta["summary"] != "summary of everything" {
		t.Fatalf("boundary meta = %v", meta)
	}
	if _, leaked := meta["preservedSegment"]; leaked {
		t.Fatalf("heavy preservedSegment leaked into meta: %v", meta)
	}

	// A cumulative/replayed mirror batch is deduped by transcript uuid.
	if replay := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-async.jsonl","entries":[{"type":"system","subtype":"compact_boundary","uuid":"cb-1","agentId":"ag-async","isSidechain":true,"content":"Conversation compacted","timestamp":"2026-08-24T12:01:00Z","compactMetadata":{"trigger":"auto"}}]}`); len(replay) != 0 {
		t.Fatalf("replayed compaction emitted twice: %+v", replay)
	}
}

// The CLI writes the boundary and its summary together, but a mirror flush
// may split them. The tap holds the boundary until the summary arrives so
// one compaction stays one divider with its summary attached.
func TestTranscriptMirrorTapPairsCompactionAcrossBatches(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-split","name":"Agent","input":{"description":"work","subagent_type":"Explore","prompt":"go"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"ag-split","task_type":"local_agent","tool_use_id":"toolu-split"}`)

	if held := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-split.jsonl","entries":[{"type":"system","subtype":"compact_boundary","uuid":"cb-2","agentId":"ag-split","isSidechain":true,"content":"Conversation compacted","timestamp":"2026-08-24T12:01:00Z","compactMetadata":{"trigger":"auto"}}]}`); len(held) != 0 {
		t.Fatalf("bare boundary emitted before its summary: %+v", held)
	}
	events := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-split.jsonl","entries":[{"type":"user","uuid":"cs-2","parentUuid":"cb-2","agentId":"ag-split","isSidechain":true,"isCompactSummary":true,"timestamp":"2026-08-24T12:01:01Z","message":{"role":"user","content":"folded summary"}}]}`)
	if len(events) != 1 || events[0].Kind != provider.EventCompactBoundary || events[0].ItemID != "cb-2" {
		t.Fatalf("split compaction = %+v", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil {
		t.Fatalf("boundary meta: %v", err)
	}
	if meta["summary"] != "folded summary" {
		t.Fatalf("split summary not folded: %v", meta)
	}
}

// autoCompactMirrorEntries is one 2.1.280 auto-compaction as sidechain
// mirror entries: the boundary, the context attachments the CLI re-injects,
// and the summary chained below the last attachment.
func autoCompactMirrorEntries(agentID, prefix string) []string {
	return []string{
		fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":"%[2]s-cb","parentUuid":null,"logicalParentUuid":"%[2]s-leaf","agentId":"%[1]s","isSidechain":true,"content":"Conversation compacted","timestamp":"2026-09-22T17:54:44.882Z","compactMetadata":{"trigger":"auto","preTokens":295973,"durationMs":96503}}`, agentID, prefix),
		fmt.Sprintf(`{"type":"attachment","uuid":"%[2]s-at-1","parentUuid":"%[2]s-cb","agentId":"%[1]s","isSidechain":true,"timestamp":"2026-09-22T17:54:45.066Z","attachment":{"type":"instructions","files":[{"path":"/repo/CLAUDE.md","type":"Project","content":"# Repo"}]}}`, agentID, prefix),
		fmt.Sprintf(`{"type":"attachment","uuid":"%[2]s-at-2","parentUuid":"%[2]s-at-1","agentId":"%[1]s","isSidechain":true,"timestamp":"2026-09-22T17:54:45.066Z","attachment":{"type":"session_context","context":{"userEmail":"someone@example.com"}}}`, agentID, prefix),
		fmt.Sprintf(`{"type":"attachment","uuid":"%[2]s-at-3","parentUuid":"%[2]s-at-2","agentId":"%[1]s","isSidechain":true,"timestamp":"2026-09-22T17:54:45.066Z","attachment":{"type":"date","date":"2026-09-22"}}`, agentID, prefix),
		fmt.Sprintf(`{"type":"user","uuid":"%[2]s-cs","parentUuid":"%[2]s-at-3","agentId":"%[1]s","isSidechain":true,"isCompactSummary":true,"isVisibleInTranscriptOnly":true,"timestamp":"2026-09-22T17:54:44.881Z","message":{"role":"user","content":"summary %[2]s"}}`, agentID, prefix),
	}
}

func mirrorBatch(agentID string, entries ...string) string {
	return fmt.Sprintf(`{"type":"transcript_mirror","filePath":"/tmp/agent-%s.jsonl","entries":[%s]}`, agentID, strings.Join(entries, ","))
}

func assertFoldedMirrorCompaction(t *testing.T, events []provider.ProviderEvent, boundaryID, launchID, summary string) {
	t.Helper()
	var compactions []provider.ProviderEvent
	for _, event := range events {
		if event.Kind == provider.EventCompactBoundary {
			compactions = append(compactions, event)
		}
	}
	if len(compactions) != 1 || compactions[0].ItemID != boundaryID || compactions[0].ParentToolUseID != launchID {
		t.Fatalf("compactions = %+v, want one %s under %s", compactions, boundaryID, launchID)
	}
	var meta map[string]any
	if err := json.Unmarshal(compactions[0].Meta, &meta); err != nil {
		t.Fatalf("boundary meta: %v", err)
	}
	if meta["summary"] != summary || meta["trigger"] != "auto" {
		t.Fatalf("boundary meta = %v, want summary %q", meta, summary)
	}
}

// Claude 2.1.280 chains an auto-compact's summary below the context
// attachments it re-injects. For a stdout-streaming agent the tap forwards
// those attachments while the boundary waits, so the summary still folds
// into one divider, whole or split, including a re-sent attachment. An
// attachment with no boundary waiting never opens a tap.
func TestTranscriptMirrorTapPairsSummaryChainedThroughAttachments(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-chain","name":"Agent","input":{"description":"work","subagent_type":"general-purpose","prompt":"go"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"ag-chain","task_type":"local_agent","tool_use_id":"toolu-chain"}`)

	first := autoCompactMirrorEntries("ag-chain", "c1")
	if dropped := parse(mirrorBatch("ag-chain", first[1])); len(dropped) != 0 {
		t.Fatalf("attachment with no boundary waiting emitted events: %+v", dropped)
	}
	if tap := parser.transcriptMirror.compactionTaps["ag-chain"]; tap != nil {
		t.Fatalf("attachment with no boundary waiting opened a compaction tap")
	}

	assertFoldedMirrorCompaction(t, parse(mirrorBatch("ag-chain", first...)), "c1-cb", "toolu-chain", "summary c1")

	second := autoCompactMirrorEntries("ag-chain", "c2")
	if held := parse(mirrorBatch("ag-chain", second[0], second[1])); len(held) != 0 {
		t.Fatalf("boundary emitted before its summary: %+v", held)
	}
	if held := parse(mirrorBatch("ag-chain", second[1], second[2], second[3])); len(held) != 0 {
		t.Fatalf("attachments emitted events: %+v", held)
	}
	assertFoldedMirrorCompaction(t, parse(mirrorBatch("ag-chain", second[4])), "c2-cb", "toolu-chain", "summary c2")
}

// A backgrounded agent streams through its full mirror projection rather
// than the tap. The 2.1.280 compaction layout folds there too.
func TestTranscriptMirrorProjectionPairsSummaryChainedThroughAttachments(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-bgc","name":"Agent","input":{"description":"work","subagent_type":"Explore","prompt":"go"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"ag-bgc","task_type":"local_agent","tool_use_id":"toolu-bgc"}`)
	parse(`{"type":"system","subtype":"task_updated","task_id":"ag-bgc","patch":{"is_backgrounded":true}}`)

	entries := append([]string{
		`{"type":"user","uuid":"u-bgc","agentId":"ag-bgc","isSidechain":true,"timestamp":"2026-09-22T17:50:00Z","message":{"role":"user","content":"go"}}`,
	}, autoCompactMirrorEntries("ag-bgc", "c3")...)
	events := parse(mirrorBatch("ag-bgc", entries[:3]...))
	events = append(events, parse(mirrorBatch("ag-bgc", entries[3:]...))...)
	assertFoldedMirrorCompaction(t, events, "c3-cb", "toolu-bgc", "summary c3")
}

// A boundary whose summary never arrives flushes at the task terminal,
// ahead of the notification, so triage persists it before the transcript
// replay would re-mint the same uuid.
func TestTranscriptMirrorTapFlushesPendingBoundaryAtTaskTerminal(t *testing.T) {
	parser := NewParser()
	parse := func(line string) []provider.ProviderEvent {
		t.Helper()
		events, err := parser.ParseLine(testThread, []byte(line))
		if err != nil {
			t.Fatalf("ParseLine: %v\n%s", err, line)
		}
		return events
	}

	parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"toolu-term","name":"Agent","input":{"description":"work","subagent_type":"Explore","prompt":"go"}}]}}`)
	parse(`{"type":"system","subtype":"task_started","task_id":"ag-term","task_type":"local_agent","tool_use_id":"toolu-term"}`)
	if held := parse(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-term.jsonl","entries":[{"type":"system","subtype":"compact_boundary","uuid":"cb-3","agentId":"ag-term","isSidechain":true,"content":"Conversation compacted","timestamp":"2026-08-24T12:01:00Z","compactMetadata":{"trigger":"auto"}}]}`); len(held) != 0 {
		t.Fatalf("bare boundary emitted before terminal: %+v", held)
	}

	events := parse(`{"type":"system","subtype":"task_notification","task_id":"ag-term","tool_use_id":"toolu-term","status":"completed","output_file":"/tmp/agent-ag-term.jsonl"}`)
	if len(events) < 2 {
		t.Fatalf("terminal emitted %d events, want boundary + notification: %+v", len(events), events)
	}
	if events[0].Kind != provider.EventCompactBoundary || events[0].ItemID != "cb-3" || events[0].ParentToolUseID != "toolu-term" {
		t.Fatalf("flushed boundary = %+v", events[0])
	}
	if events[len(events)-1].Kind != provider.EventBackgroundTaskNotification {
		t.Fatalf("notification missing after flush: %+v", events)
	}
}

// A compaction for an agent the parser cannot scope is left to the terminal
// replay rather than mis-parented.
func TestTranscriptMirrorTapSkipsUnresolvableAgent(t *testing.T) {
	parser := NewParser()
	events, err := parser.ParseLine(testThread, []byte(`{"type":"transcript_mirror","filePath":"/tmp/agent-ag-unknown.jsonl","entries":[{"type":"system","subtype":"compact_boundary","uuid":"cb-4","agentId":"ag-unknown","isSidechain":true,"content":"Conversation compacted","timestamp":"2026-08-24T12:01:00Z","compactMetadata":{"trigger":"auto"}}]}`))
	if err != nil {
		t.Fatalf("ParseLine: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("unscoped compaction emitted events: %+v", events)
	}
}

// A foreground agent moved to the background streams through its mirror
// projection, and a background agent parks (claude-wire.md §E6b). This is
// a synthetic capture of that combination, which no real capture shows
// yet: the moved agent starts a background shell, stops while it runs,
// is woken when it reports, and stops for good.
type parkedMirrorAgent struct {
	t      *testing.T
	parser *Parser
}

const (
	parkedMirrorLaunch = "toolu-fg-agent"
	parkedMirrorTask   = "agent-moved"
	parkedMirrorShell  = "toolu-bg-shell"
	parkedMirrorFile   = "/tmp/agent-agent-moved.jsonl"
)

func (a parkedMirrorAgent) parse(line string) []provider.ProviderEvent {
	a.t.Helper()
	events, err := a.parser.ParseLine(testThread, []byte(line))
	if err != nil {
		a.t.Fatalf("ParseLine: %v\n%s", err, line)
	}
	return events
}

func (a parkedMirrorAgent) mirror(entries string) []provider.ProviderEvent {
	a.t.Helper()
	return a.parse(`{"type":"transcript_mirror","filePath":"` + parkedMirrorFile + `","entries":[` + entries + `]}`)
}

func (a parkedMirrorAgent) mirrorText(uuid, text string) []provider.ProviderEvent {
	a.t.Helper()
	return a.mirror(`{"type":"assistant","uuid":"` + uuid + `","agentId":"` + parkedMirrorTask + `","isSidechain":true,"timestamp":"2026-09-24T12:00:05Z","message":{"id":"msg-` + uuid + `","role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"` + text + `"}]}}`)
}

func (a parkedMirrorAgent) agentStop(summary string) {
	a.t.Helper()
	a.parse(`{"type":"system","subtype":"task_updated","task_id":"` + parkedMirrorTask + `","patch":{"status":"completed","end_time":1790000000000}}`)
	a.parse(`{"type":"system","subtype":"task_notification","task_id":"` + parkedMirrorTask + `","tool_use_id":"` + parkedMirrorLaunch + `","status":"completed","summary":"` + summary + `"}`)
}

func (a parkedMirrorAgent) projected() bool {
	state := a.parser.transcriptMirror
	return state != nil && state.projections[parkedMirrorFile] != nil
}

// retired reports a binding past its terminal: its projection stays open
// for the agent's last message, which Claude writes after the terminal.
func (a parkedMirrorAgent) retired() bool {
	state := a.parser.transcriptMirror
	return state != nil && a.projected() && state.taskScopes[parkedMirrorTask].terminal
}

func (a parkedMirrorAgent) bound() bool {
	state := a.parser.transcriptMirror
	if state == nil {
		return false
	}
	_, ok := state.taskScopes[parkedMirrorTask]
	return ok
}

// startParkedMirrorAgent drives the moved agent to its first stop with its
// shell still running.
func startParkedMirrorAgent(t *testing.T) parkedMirrorAgent {
	t.Helper()
	a := parkedMirrorAgent{t: t, parser: NewParser()}
	a.parse(`{"type":"assistant","message":{"id":"m-parent","role":"assistant","content":[{"type":"tool_use","id":"` + parkedMirrorLaunch + `","name":"Agent","input":{"description":"gate","subagent_type":"general-purpose","prompt":"run the gate","run_in_background":false}}]}}`)
	a.parse(`{"type":"system","subtype":"task_started","task_id":"` + parkedMirrorTask + `","task_type":"local_agent","tool_use_id":"` + parkedMirrorLaunch + `"}`)
	a.parse(`{"type":"system","subtype":"task_updated","task_id":"` + parkedMirrorTask + `","patch":{"is_backgrounded":true}}`)
	a.mirror(`{"type":"assistant","uuid":"a-shell","agentId":"` + parkedMirrorTask + `","isSidechain":true,"timestamp":"2026-09-24T12:00:01Z","message":{"id":"msg-shell","role":"assistant","model":"claude-opus-4-1","content":[{"type":"tool_use","id":"` + parkedMirrorShell + `","name":"Bash","input":{"command":"make gate","run_in_background":true}}]}}`)
	a.parse(`{"type":"system","subtype":"task_started","task_id":"shell-1","owned_by_subagent":true,"tool_use_id":"` + parkedMirrorShell + `","description":"make gate","is_backgrounded":true,"task_type":"local_bash"}`)
	a.mirror(`{"type":"user","uuid":"u-shell","agentId":"` + parkedMirrorTask + `","isSidechain":true,"timestamp":"2026-09-24T12:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + parkedMirrorShell + `","content":"Command running in background with ID: shell-1."}]}}`)
	a.mirrorText("a-wait", "WAITING")
	a.agentStop("WAITING")
	return a
}

func TestTranscriptMirrorKeepsAParkedBackgroundedAgentProjected(t *testing.T) {
	a := startParkedMirrorAgent(t)
	if !a.projected() || !a.bound() {
		t.Fatal("a stop with the agent's shell still running is a pause: the projection and its binding must stay")
	}

	a.parse(`{"type":"system","subtype":"task_updated","task_id":"shell-1","patch":{"status":"completed","end_time":1790000001000}}`)
	a.parse(`{"type":"system","subtype":"task_notification","task_id":"shell-1","tool_use_id":"` + parkedMirrorShell + `","status":"completed","summary":"Background command \"make gate\" completed (exit code 0)"}`)
	a.parse(`{"type":"system","subtype":"task_started","task_id":"` + parkedMirrorTask + `","description":"gate","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"<task-notification>\n<task-id>shell-1</task-id>\n<tool-use-id>` + parkedMirrorShell + `</tool-use-id>\n<status>completed</status>\n<summary>Background command \"make gate\" completed (exit code 0)</summary>\n</task-notification>"}`)

	woken := a.mirrorText("a-woke", "WOKE")
	var sawText bool
	for _, evt := range woken {
		if evt.ParentToolUseID != parkedMirrorLaunch {
			t.Fatalf("a woken round's row escaped the root: %+v", evt)
		}
		sawText = sawText || evt.Kind == provider.EventTextDelta
	}
	if len(woken) == 0 {
		t.Fatal("the woken round's mirrored row was dropped (FAILS pre-fix: the parked stop closed the projection)")
	}
	if !sawText {
		t.Fatalf("the woken round's text did not project: %+v", woken)
	}

	a.agentStop("WOKE")
	if !a.retired() {
		t.Fatal("the first stop with no live owned shell is final: the binding must be retired")
	}
	if tail := a.mirrorText("a-tail", "DONE"); len(tail) == 0 {
		t.Fatal("the agent's last message, written after its terminal, was dropped")
	}
}

func TestTranscriptMirrorReleasesAParkedProjectionAtSessionEnd(t *testing.T) {
	a := startParkedMirrorAgent(t)
	if !a.projected() {
		t.Fatal("precondition: the parked agent's projection is open")
	}
	a.parser.Close()
	if a.parser.transcriptMirror != nil || a.parser.ownedBackgroundTasks != nil {
		t.Fatal("session end must release a parked agent's projection and the owned-task record")
	}
}

// An interrupt on a later turn kills a parked agent and its shell in one
// burst (claude-wire.md §Background task ownership, spike D on 2.1.280).
// The agent's second terminal names no tool_use_id; it must still reach
// triage keyed to the launch, as must the shell's. A kill is final even
// with the shell still running (§E6b fixture E: the killed agent gets no
// notification and never wakes), so the binding retires at the kill.
func TestInterruptKillOfAParkedAgentKeysBothTerminals(t *testing.T) {
	a := startParkedMirrorAgent(t)
	events := a.parse(`{"type":"system","subtype":"task_updated","task_id":"` + parkedMirrorTask + `","patch":{"status":"killed","end_time":1790000002000}}`)
	if !a.retired() {
		t.Fatal("a killed agent's binding must be retired at the kill")
	}
	for _, line := range []string{
		`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`,
		`{"type":"system","subtype":"task_updated","task_id":"shell-1","patch":{"status":"killed","end_time":1790000002001}}`,
		`{"type":"system","subtype":"task_notification","task_id":"shell-1","tool_use_id":"` + parkedMirrorShell + `","status":"stopped","summary":"make gate"}`,
		`{"type":"control_response","response":{"subtype":"success","request_id":"int-1","response":{"still_queued":[]}}}`,
	} {
		events = append(events, a.parse(line)...)
	}
	terminals := map[string]string{}
	for _, evt := range events {
		if evt.Kind != provider.EventBackgroundTaskTerminal {
			continue
		}
		var meta struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(evt.Meta, &meta); err != nil {
			t.Fatalf("terminal meta %s: %v", evt.Meta, err)
		}
		terminals[evt.ItemID] = meta.Status
	}
	want := map[string]string{parkedMirrorLaunch: "killed", parkedMirrorShell: "killed"}
	if len(terminals) != len(want) || terminals[parkedMirrorLaunch] != "killed" || terminals[parkedMirrorShell] != "killed" {
		t.Fatalf("terminals by item = %v, want %v", terminals, want)
	}
	if !a.retired() {
		t.Fatal("the killed agent's binding must be retired")
	}
}
