package scenario

import (
	"strings"
	"testing"
)

func validScenarioJSON() string {
	return `{
		"version": 1,
		"name": "test",
		"provider": "claude",
		"onStart": [
			{"emit": {"lines": ["{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"${SESSION_ID}\"}"]}}
		],
		"turns": [
			{"label": "greeting", "steps": [
				{"emit": {"lines": ["{\"type\":\"result\"}"], "delayBetweenMs": 5}},
				{"delayMs": 10},
				{"writeFile": {"path": "src/a.txt", "content": "hello"}},
				{"approval": {"toolName": "Bash", "onAllow": [{"emit": {"lines": ["ok"]}}], "onDeny": [{"exit": {"code": 0}}]}}
			]}
		]
	}`
}

func TestParseValidScenario(t *testing.T) {
	s, err := Parse([]byte(validScenarioJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if s.Name != "test" || len(s.Turns) != 1 || len(s.Turns[0].Steps) != 4 {
		t.Fatalf("unexpected scenario shape: %+v", s)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		"wrong version":     `{"version": 2, "name": "x", "provider": "claude", "turns": [{"steps":[{"delayMs":1}]}]}`,
		"bad provider":      `{"version": 1, "name": "x", "provider": "gemini", "turns": [{"steps":[{"delayMs":1}]}]}`,
		"empty name":        `{"version": 1, "name": "", "provider": "claude", "turns": [{"steps":[{"delayMs":1}]}]}`,
		"no turns/onStart":  `{"version": 1, "name": "x", "provider": "claude", "turns": []}`,
		"empty turn":        `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps": []}]}`,
		"two actions":       `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps":[{"delayMs":1,"exit":{"code":0}}]}]}`,
		"zero actions":      `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps":[{}]}]}`,
		"empty emit":        `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps":[{"emit":{"lines":[]}}]}]}`,
		"fixture no path":   `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps":[{"fixture":{"path":""}}]}]}`,
		"fixture bad range": `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps":[{"fixture":{"path":"f","fromLine":5,"toLine":2}}]}]}`,
		"bad afterTurns":    `{"version": 1, "name": "x", "provider": "claude", "afterTurns": "loop", "turns": [{"steps":[{"delayMs":1}]}]}`,
		"unknown field":     `{"version": 1, "name": "x", "provider": "claude", "turnz": [], "turns": [{"steps":[{"delayMs":1}]}]}`,
		"bad approval sub":  `{"version": 1, "name": "x", "provider": "claude", "turns": [{"steps":[{"approval":{"toolName":"Bash","onAllow":[{}]}}]}]}`,
	}
	for label, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: Parse accepted invalid scenario", label)
		}
	}
}

func TestVarsSubstitute(t *testing.T) {
	vars := Vars{"SESSION_ID": "s-1", "TURN": "3"}
	got := vars.Substitute(`{"id":"${SESSION_ID}","turn":${TURN},"keep":"${UNKNOWN}"}`)
	want := `{"id":"s-1","turn":3,"keep":"${UNKNOWN}"}`
	if got != want {
		t.Fatalf("Substitute = %q, want %q", got, want)
	}
	// No-op fast path must not mangle plain lines.
	plain := `{"type":"result"}`
	if vars.Substitute(plain) != plain {
		t.Fatal("Substitute changed a var-free line")
	}
}

func TestValidateErrorsNameTheLocation(t *testing.T) {
	doc := `{"version": 1, "name": "loc", "provider": "claude", "turns": [
		{"steps":[{"delayMs":1}]},
		{"steps":[{"delayMs":1},{"emit":{"lines":[]}}]}
	]}`
	_, err := Parse([]byte(doc))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "turn 2 step 2") {
		t.Fatalf("error %q does not locate the bad step", err)
	}
}

// TestRepeatStepValidation covers the repeat step's three refusals. The
// pacing rule is the load-bearing one: an unbounded loop with no waiting
// child is an unthrottled writer, and a soak scenario is exactly where
// nobody would notice for hours.
func TestRepeatStepValidation(t *testing.T) {
	emit := Step{Emit: &EmitStep{Lines: []string{`{"a":1}`}}}
	cases := []struct {
		name    string
		step    Step
		wantErr string
	}{
		{"empty body", Step{Repeat: &RepeatStep{Count: 2}}, "steps must be non-empty"},
		{"invalid child", Step{Repeat: &RepeatStep{Count: 2, Steps: []Step{{}}}}, "repeat step 1"},
		{"unpaced infinite", Step{Repeat: &RepeatStep{Count: 0, Steps: []Step{emit}}}, "pacing step"},
		{"two actions", Step{DelayMs: 5, Repeat: &RepeatStep{Count: 1, Steps: []Step{emit}}}, "exactly one action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := tc.step
			err := step.validate(stepRules{})
			if err == nil {
				t.Fatalf("validate accepted %+v", tc.step)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}

	paced := Step{Repeat: &RepeatStep{Count: 0, Steps: []Step{{DelayMs: 100}, emit}}}
	if err := paced.validate(stepRules{}); err != nil {
		t.Fatalf("paced infinite repeat rejected: %v", err)
	}
	bounded := Step{Repeat: &RepeatStep{Count: 3, Steps: []Step{emit}}}
	if err := bounded.validate(stepRules{}); err != nil {
		t.Fatalf("bounded repeat without pacing rejected: %v", err)
	}
	// An emit that paces itself between lines counts.
	selfPaced := Step{Repeat: &RepeatStep{Count: 0, Steps: []Step{
		{Emit: &EmitStep{Lines: []string{`{"a":1}`, `{"b":2}`}, DelayBetweenMs: 50}},
	}}}
	if err := selfPaced.validate(stepRules{}); err != nil {
		t.Fatalf("self-paced infinite repeat rejected: %v", err)
	}
}

// TestRepeatFixturePathsAreCollected keeps the fail-at-set-time contract
// working through a loop body: a missing fixture inside a repeat must be
// caught by HarnessSetScenario, not by a mock skipping frames for hours.
func TestRepeatFixturePathsAreCollected(t *testing.T) {
	s := &Scenario{
		Version: CurrentVersion, Name: "repeat-fixtures", Provider: ProviderClaude,
		Turns: []Turn{{Steps: []Step{{Repeat: &RepeatStep{Count: 2, Steps: []Step{
			{Fixture: &FixtureStep{Path: "nested/inside-repeat.ndjson"}},
		}}}}}},
	}
	paths := s.FixturePaths()
	if len(paths) != 1 || paths[0] != "nested/inside-repeat.ndjson" {
		t.Fatalf("FixturePaths = %v, want the path nested inside the repeat", paths)
	}
}

// A turn's continuation is validated and searched for fixtures like its
// steps.
func TestContinuationValidation(t *testing.T) {
	doc := func(provider, continuation string) []byte {
		return []byte(`{"version":1,"name":"cont","provider":"` + provider + `","turns":[` +
			`{"steps":[{"delayMs":1}],"continuation":` + continuation + `}]}`)
	}
	sc, err := Parse(doc(ProviderClaude, `[{"fixture":{"path":"after-block.ndjson"}},{"emit":{"lines":["{}"]}}]`))
	if err != nil {
		t.Fatalf("a claude continuation was refused: %v", err)
	}
	if paths := sc.FixturePaths(); len(paths) != 1 || paths[0] != "after-block.ndjson" {
		t.Fatalf("FixturePaths = %v, want the continuation's fixture", paths)
	}
	if _, err := Parse(doc(ProviderCodex, `[{"delayMs":1}]`)); err != nil {
		t.Fatalf("a codex continuation was refused: %v", err)
	}
	if _, err := Parse(doc(ProviderClaude, `[{"delayMs":1},{"emit":{"lines":[]}}]`)); err == nil ||
		!strings.Contains(err.Error(), "turn 1 continuation step 2") {
		t.Fatalf("an invalid continuation step: err = %v, want it located", err)
	}
}

// TestStartupGateValidation: a gate named with stray space could never be
// released by the advance a spec sends.
func TestStartupGateValidation(t *testing.T) {
	doc := func(gate string) string {
		return `{"version":1,"name":"x","provider":"claude","startupGate":"` + gate +
			`","turns":[{"steps":[{"delayMs":1}]}]}`
	}
	for _, gate := range []string{"", "held-start"} {
		if _, err := Parse([]byte(doc(gate))); err != nil {
			t.Errorf("startupGate %q was rejected: %v", gate, err)
		}
	}
	if _, err := Parse([]byte(doc(" held"))); err == nil {
		t.Errorf("startupGate with surrounding space was accepted")
	}
	// An advance naming the startup gate releases only the startup gate, so
	// a waitSignal of that name, at any depth, could never be released.
	for where, steps := range map[string]string{
		"turn":   `"turns":[{"steps":[{"waitSignal":{"name":"held-start"}}]}]`,
		"repeat": `"onStart":[{"repeat":{"count":1,"steps":[{"waitSignal":{"name":"held-start"}}]}}]`,
	} {
		_, err := Parse([]byte(`{"version":1,"name":"x","provider":"claude","startupGate":"held-start",` + steps + `}`))
		if err == nil || !strings.Contains(err.Error(), `"held-start" is the startupGate's name`) {
			t.Errorf("a %s waitSignal named like the startupGate: err = %v", where, err)
		}
	}
}

// TestTheRetiredStartupDelayNamesItsReplacement: no compatibility for the
// old field, and the refusal says what holds a start now.
func TestTheRetiredStartupDelayNamesItsReplacement(t *testing.T) {
	_, err := Parse([]byte(`{"version":1,"name":"x","provider":"claude","startupDelayMs":500,"turns":[{"steps":[{"delayMs":1}]}]}`))
	if err == nil || !strings.Contains(err.Error(), "startupGate") {
		t.Fatalf("Parse(startupDelayMs) = %v, want a refusal naming startupGate", err)
	}
}

// TestFieldValuesAcceptedAndRefused: each field below parses its valid values and
// refuses the rest. The document is the row's value between before and
// after.
func TestFieldValuesAcceptedAndRefused(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		accept, refuse      []string
	}{
		// The delay must stay below the app's stdin-close grace, or the
		// scenario tests the kill instead of the shutdown window.
		{
			name:   "exitDelayMs",
			before: `{"version":1,"name":"x","provider":"claude","exitDelayMs":`,
			after:  `,"turns":[{"steps":[{"delayMs":1}]}]}`,
			accept: []string{"0", "1", "2500"},
			refuse: []string{"-1", "2501", "30000"},
		},
		// Coalesce says "one write", the pacing knobs say "several writes,
		// spread out". A scenario asking for both has no meaning, and
		// silently honouring one of them is how a test ends up asserting
		// against delivery it never actually got.
		{
			name:   "coalesce with pacing",
			before: `{"version":1,"name":"x","provider":"claude","turns":[{"steps":[{"emit":{"lines":["a","b"],"coalesce":true`,
			after:  `}}]}]}`,
			accept: []string{""},
			refuse: []string{`,"delayBetweenMs":5`, `,"chunkBytes":8`, `,"chunkIntervalMs":5`},
		},
		// The value is pasted into a userAgent string and into Claude's
		// system/init, both of which are PARSED on the other side. Anything
		// that is not a dotted number would read as an unparseable version
		// rather than as the downgrade the author meant.
		{
			name:   "providerVersion",
			before: `{"version":1,"name":"x","provider":"codex","providerVersion":`,
			after:  `,"turns":[{"steps":[{"delayMs":1}]}]}`,
			accept: []string{`""`, `"0.147.0"`, `"99"`, `"1.2.3.4"`},
			refuse: []string{`"v0.147.0"`, `" 0.147.0"`, `"0.147.0-beta"`, `"latest"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, v := range tc.accept {
				if _, err := Parse([]byte(tc.before + v + tc.after)); err != nil {
					t.Errorf("%s %s was rejected: %v", tc.name, v, err)
				}
			}
			for _, v := range tc.refuse {
				if _, err := Parse([]byte(tc.before + v + tc.after)); err == nil {
					t.Errorf("%s %s was accepted", tc.name, v)
				}
			}
		})
	}
}

// TestNewFieldsDefaultToOff: every field added here is opt-in, and the
// library scenarios (plus every scenario anyone has already written)
// carry none of them.
func TestNewFieldsDefaultToOff(t *testing.T) {
	s, err := Parse([]byte(validScenarioJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if s.StartupGate != "" || s.ProviderVersion != "" {
		t.Fatalf("scenario defaults changed: startupGate=%q providerVersion=%q", s.StartupGate, s.ProviderVersion)
	}
	for _, turn := range s.Turns {
		for _, st := range turn.Steps {
			if st.Emit != nil && st.Emit.Coalesce {
				t.Fatal("emit defaulted to coalesce")
			}
		}
	}
}

// TestMcpCallStepValidation pins the step's refusals and its defaults. A
// scenario that names no server or tool would spawn a mock that calls
// nothing, which is the failure this catches at set time.
func TestMcpCallStepValidation(t *testing.T) {
	cases := []struct {
		name    string
		step    Step
		wantErr string
	}{
		{"no server", Step{McpCall: &McpCallStep{Tool: "thread_note"}}, "server must be non-empty"},
		{"blank server", Step{McpCall: &McpCallStep{Server: "  ", Tool: "thread_note"}}, "server must be non-empty"},
		{"no tool", Step{McpCall: &McpCallStep{Server: "ao-thread-tools"}}, "tool must be non-empty"},
		{"args array", Step{McpCall: &McpCallStep{Server: "s", Tool: "t", Args: []byte(`["a"]`)}}, "args must be a JSON object"},
		{"args null", Step{McpCall: &McpCallStep{Server: "s", Tool: "t", Args: []byte(`null`)}}, "args must be a JSON object"},
		{"args broken", Step{McpCall: &McpCallStep{Server: "s", Tool: "t", Args: []byte(`{"a":}`)}}, "args must be a JSON object"},
		{"negative timeout", Step{McpCall: &McpCallStep{Server: "s", Tool: "t", TimeoutMs: -1}}, "timeoutMs must be >= 0"},
		{"two actions", Step{DelayMs: 5, McpCall: &McpCallStep{Server: "s", Tool: "t"}}, "exactly one action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := tc.step
			err := step.validate(stepRules{})
			if err == nil {
				t.Fatalf("validate accepted %+v", tc.step)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}

	// Args are optional, and a ${VAR} token inside a JSON string keeps
	// the object valid before substitution.
	ok := Step{McpCall: &McpCallStep{Server: "ao-thread-tools", Tool: "thread_note", Args: []byte(`{"text":"${USER_INPUT}"}`)}}
	if err := ok.validate(stepRules{}); err != nil {
		t.Fatalf("valid mcpCall rejected: %v", err)
	}
	bare := Step{McpCall: &McpCallStep{Server: "ao-thread-tools", Tool: "thread_note"}}
	if err := bare.validate(stepRules{}); err != nil {
		t.Fatalf("mcpCall without args rejected: %v", err)
	}
}

// TestParseMcpCallStep drives the step through the JSON schema the
// harness actually installs, including the positional error style.
func TestParseMcpCallStep(t *testing.T) {
	doc := `{"version": 1, "name": "mcp", "provider": "claude", "turns": [{"steps": [
		{"mcpCall": {"server": "ao-thread-tools", "tool": "thread_note", "args": {"text": "${USER_INPUT}"}, "toolUseId": "tu-1", "timeoutMs": 1200000}}
	]}]}`
	s, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	step := s.Turns[0].Steps[0].McpCall
	if step == nil || step.Server != "ao-thread-tools" || step.Tool != "thread_note" ||
		step.ToolUseID != "tu-1" || step.TimeoutMs != 1_200_000 {
		t.Fatalf("parsed mcpCall = %+v", step)
	}
	if got := string(step.Args); got != `{"text": "${USER_INPUT}"}` {
		t.Fatalf("args = %s, want the raw object", got)
	}

	bad := `{"version": 1, "name": "mcp", "provider": "claude", "turns": [
		{"steps":[{"delayMs":1}]},
		{"steps":[{"delayMs":1},{"mcpCall":{"server":"s"}}]}
	]}`
	_, err = Parse([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "turn 2 step 2") {
		t.Fatalf("error %v does not locate the bad mcpCall step", err)
	}
}

// TestMcpCallDoesNotPaceARepeat keeps the unbounded-repeat rule honest: an
// MCP call answers as fast as the server does, so it is not a wait.
func TestMcpCallDoesNotPaceARepeat(t *testing.T) {
	loop := Step{Repeat: &RepeatStep{Count: 0, Steps: []Step{
		{McpCall: &McpCallStep{Server: "ao-thread-tools", Tool: "thread_note"}},
	}}}
	err := loop.validate(stepRules{})
	if err == nil || !strings.Contains(err.Error(), "pacing step") {
		t.Fatalf("unbounded repeat of mcpCall accepted: %v", err)
	}
}

// TestDrainQueuedInputValidation refuses a drain step in a scenario that
// holds no queued input, wherever the step is nested.
func TestDrainQueuedInputValidation(t *testing.T) {
	drain := Step{DrainQueuedInput: true}
	emit := Step{Emit: &EmitStep{Lines: []string{`{"a":1}`}}}
	scenarioWith := func(provider string, opts *ClaudeOptions, steps ...Step) *Scenario {
		return &Scenario{
			Version: CurrentVersion, Name: "drain", Provider: provider,
			Claude: opts, Turns: []Turn{{Steps: steps}},
		}
	}
	hold := &ClaudeOptions{HoldQueuedInput: true}
	cases := []struct {
		name    string
		sc      *Scenario
		wantErr string
	}{
		{"no hold", scenarioWith(ProviderClaude, nil, emit, drain), "drainQueuedInput: needs provider"},
		{"codex provider", scenarioWith(ProviderCodex, hold, emit, drain), "drainQueuedInput: needs provider"},
		{"in a repeat", scenarioWith(ProviderClaude, nil, Step{Repeat: &RepeatStep{Count: 2, Steps: []Step{emit, drain}}}), "repeat step 2: drainQueuedInput"},
		{"in an approval branch", scenarioWith(ProviderClaude, nil, Step{Approval: &ApprovalStep{
			ToolName: "Bash", OnAllow: []Step{emit}, OnDeny: []Step{drain},
		}}), "approval onDeny step 1: drainQueuedInput"},
		{"with another action", scenarioWith(ProviderClaude, hold, Step{DelayMs: 5, DrainQueuedInput: true}), "exactly one action"},
		{"cancel with no hold", scenarioWith(ProviderClaude, nil, emit, Step{CancelQueuedInput: true}), "cancelQueuedInput: needs provider"},
		{"cancel on codex", scenarioWith(ProviderCodex, hold, emit, Step{CancelQueuedInput: true}), "cancelQueuedInput: needs provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.sc.Validate()
			if err == nil {
				t.Fatalf("Validate accepted %+v", tc.sc)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}

	ok := scenarioWith(ProviderClaude, hold, emit, drain, Step{CancelQueuedInput: true}, Step{Repeat: &RepeatStep{Count: 2, Steps: []Step{emit, drain}}})
	if err := ok.Validate(); err != nil {
		t.Fatalf("held drain rejected: %v", err)
	}
	doc := `{"version": 1, "name": "json", "provider": "claude", "claude": {"holdQueuedInput": true},
		"turns": [{"steps":[{"drainQueuedInput": true}]}]}`
	parsed, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !parsed.Claude.HoldQueuedInput || !parsed.Turns[0].Steps[0].DrainQueuedInput {
		t.Fatalf("parsed %+v lost the hold fields", parsed)
	}
}
