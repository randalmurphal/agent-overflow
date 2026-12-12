package workflowtools

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/workflow/catalog"
	"agent-overflow/internal/workflow/def"
)

// fakeApp records what each tool asked of the app and answers from fields.
type fakeApp struct {
	mu sync.Mutex
	// calls names every App method in call order.
	calls []string
	// bound is what RunBoundThread answers.
	bound string
	// watches answers successive WatchRun calls; the last repeats.
	watches []Watched
	// watchInputs records every WatchRun request.
	watchInputs []WatchInput
	// status is what RunStatus reads; its document is built from it.
	status  Observed
	control ControlInput
	resolve ResolveInput
	steer   SteerInput
	err     error
	// fail answers the named method with an error, after the calls before it
	// succeeded.
	fail map[string]error
	// holds records every wake hold, in the order taken.
	holds []*fakeHold
	// armedAt is what ControlRun reports for a scheduled resume.
	armedAt string
	// started is the last StartRun request.
	started StartInput
}

func (f *fakeApp) record(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

// errFor is the error the named method answers with.
func (f *fakeApp) errFor(name string) error {
	if err := f.fail[name]; err != nil {
		return err
	}
	return f.err
}

// fakeHold records how a wake hold ended.
type fakeHold struct {
	runID    string
	releases int
	returned *Rest
}

func (h *fakeHold) Release(returned *Rest) {
	h.releases++
	h.returned = returned
}

// delivered says the call handed back a rest.
func (h *fakeHold) delivered() bool { return h.returned != nil }

func (f *fakeApp) HoldWake(_ context.Context, runID string) WakeHold {
	f.record("HoldWake")
	hold := &fakeHold{runID: runID}
	f.holds = append(f.holds, hold)
	return hold
}

func (f *fakeApp) ListWorkflows(context.Context) (catalog.Listing, error) {
	f.record("ListWorkflows")
	return catalog.Listing{Workflows: []catalog.Entry{}}, f.err
}

func (f *fakeApp) ValidateWorkflow(_ context.Context, id, path string) (def.ValidationResult, error) {
	f.record("ValidateWorkflow:" + id + path)
	return def.ValidationResult{}, f.err
}

func (f *fakeApp) ScaffoldWorkflow(_ context.Context, starter, id string, project bool) (catalog.ScaffoldResult, error) {
	f.record("ScaffoldWorkflow")
	return catalog.ScaffoldResult{}, f.err
}

func (f *fakeApp) StartRun(_ context.Context, input StartInput) (Started, error) {
	f.record("StartRun")
	f.mu.Lock()
	f.started = input
	f.mu.Unlock()
	if err := f.errFor("StartRun"); err != nil {
		return Started{}, err
	}
	started := Started{RunID: "run-1", Result: map[string]any{"itemId": "run-1"}}
	if input.HoldWake {
		hold := &fakeHold{runID: started.RunID}
		f.holds = append(f.holds, hold)
		started.Hold = hold
	}
	return started, nil
}

func (f *fakeApp) RunStatus(_ context.Context, runID string) (Observed, error) {
	f.record("RunStatus")
	if err := f.errFor("RunStatus"); err != nil {
		return Observed{}, err
	}
	observed := f.status
	observed.Result = map[string]any{"itemId": runID, "resting": observed.Resting, "state": observed.State}
	return observed, nil
}

func (f *fakeApp) WatchRun(_ context.Context, input WatchInput) (Watched, error) {
	f.record("WatchRun")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watchInputs = append(f.watchInputs, input)
	if len(f.watches) == 0 {
		return Watched{}, f.errFor("WatchRun")
	}
	next := f.watches[0]
	if len(f.watches) > 1 {
		f.watches = f.watches[1:]
	}
	return next, f.errFor("WatchRun")
}

func (f *fakeApp) RunBoundThread(context.Context, string) (string, error) {
	f.record("RunBoundThread")
	return f.bound, f.errFor("RunBoundThread")
}

func (f *fakeApp) RunOutput(context.Context, string) (any, error) {
	f.record("RunOutput")
	return map[string]any{}, f.err
}

func (f *fakeApp) InspectRun(context.Context, InspectInput) (any, error) {
	f.record("InspectRun")
	return map[string]any{}, f.err
}

func (f *fakeApp) RunNarrative(context.Context, NarrativeInput) (any, error) {
	f.record("RunNarrative")
	return map[string]any{}, f.err
}

func (f *fakeApp) ListRuns(context.Context, bool) (any, error) {
	f.record("ListRuns")
	return []any{}, f.err
}

func (f *fakeApp) ControlRun(_ context.Context, input ControlInput) (ControlDone, error) {
	f.record("ControlRun")
	f.control = input
	done := ControlDone{ArmedAt: f.armedAt}
	if input.Action == ControlActionCleanup {
		done.Cleanup = &Cleanup{
			Removed:  []string{"/wt/root"},
			Retained: []KeptCheckout{{Path: "/wt/unit", Branch: "workflow/unit", Reason: "1 uncommitted or untracked file"}},
		}
	}
	return done, f.errFor("ControlRun")
}

func (f *fakeApp) AmendSeeds(context.Context, string, json.RawMessage) (any, error) {
	f.record("AmendSeeds")
	return map[string]any{}, f.err
}

func (f *fakeApp) GuideRun(context.Context, string, string) (any, error) {
	f.record("GuideRun")
	return map[string]any{}, f.err
}

func (f *fakeApp) SteerRun(_ context.Context, input SteerInput) (any, error) {
	f.record("SteerRun")
	f.steer = input
	return map[string]any{"outcome": "delivered_live"}, f.errFor("SteerRun")
}

func (f *fakeApp) ResolveRun(_ context.Context, input ResolveInput) error {
	f.record("ResolveRun")
	f.resolve = input
	return f.errFor("ResolveRun")
}

func (f *fakeApp) AddMemory(context.Context, MemoryInput) (any, error) {
	f.record("AddMemory")
	return map[string]any{}, f.err
}

func (f *fakeApp) ListMemory(context.Context, string, string) (any, error) {
	f.record("ListMemory")
	return map[string]any{}, f.err
}

var interactive = Caller{ThreadID: "thread-1"}

func phase(readOnly bool, grants ...def.Grant) Caller {
	names := make([]string, 0, len(grants))
	for _, grant := range grants {
		names = append(names, string(grant))
	}
	return Caller{ThreadID: "phase-thread", Phase: true, Grants: names, ReadOnly: readOnly}
}

func toolNames(tools []map[string]any) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool["name"].(string))
	}
	return names
}

func publicCode(t *testing.T, err error) (string, string) {
	t.Helper()
	code, message, ok := errorsx.PublicDetails(err)
	if !ok {
		t.Fatalf("error %v is not public", err)
	}
	return code, message
}

// D24's invariant, moved with the grant table: every enforceable grant except
// remote-commands (which the `remote` command and ao-remote-tools carry)
// admits at least one tool, and every tool names only grants the system can
// enforce.
func TestEveryGrantAdmitsATool(t *testing.T) {
	admitted := map[string]bool{}
	for _, spec := range toolTable {
		for _, grant := range spec.grants {
			if !def.KnownGrant(string(grant)) {
				t.Fatalf("%s names unknown grant %q", spec.name, grant)
			}
			admitted[string(grant)] = true
		}
	}
	for _, grant := range def.GrantNames() {
		if grant == string(def.GrantRemoteCommands) {
			continue
		}
		if !admitted[grant] {
			t.Errorf("grant %q admits no workflow tool", grant)
		}
	}
}

func TestToolListFollowsTheCallersGrants(t *testing.T) {
	server := New(&fakeApp{})
	grantFreeReads := []string{"workflow_list", "workflow_validate", "workflow_schema", "memory_list"}
	cases := []struct {
		name   string
		caller Caller
		want   []string
	}{
		{"interactive", interactive, ToolNames()},
		{"phase with no grants", phase(false), []string{"workflow_list", "workflow_validate", "workflow_schema", "workflow_new", "memory_add", "memory_list"}},
		{"read-only phase with no grants", phase(true), grantFreeReads},
		{"read-only phase granted start-run", phase(true, def.GrantStartRun), []string{
			"workflow_list", "workflow_validate", "workflow_schema",
			"run_start", "run_status", "run_watch", "run_output", "run_inspect", "run_narrative",
			"run_control", "run_amend", "run_guide", "run_steer", "memory_list",
		}},
		{"phase granted introspect", phase(true, def.GrantIntrospect), []string{
			"workflow_list", "workflow_validate", "workflow_schema",
			"run_status", "run_watch", "run_output", "run_inspect", "run_narrative", "run_list", "memory_list",
		}},
		{"phase granted resolve", phase(true, def.GrantResolve), append(slices.Clone(grantFreeReads[:3]), "run_resolve", "memory_list")},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := toolNames(server.Tools(test.caller)); !slices.Equal(got, test.want) {
				t.Fatalf("tools = %v\nwant    %v", got, test.want)
			}
			for _, name := range ToolNames() {
				if test.caller.Allows(name) != slices.Contains(test.want, name) {
					t.Errorf("Allows(%s) disagrees with the tool list", name)
				}
			}
		})
	}
}

// A call outside the caller's grants is refused by name before the app sees
// it, never narrowed to something else.
func TestCallsOutsideTheGrantsAreRefusedByName(t *testing.T) {
	app := &fakeApp{}
	server := New(app)
	_, err := server.Call(context.Background(), phase(false, def.GrantStartRun), "run_resolve", json.RawMessage(`{"run_id":"r","decision":"answer","answer":"yes"}`))
	code, message := publicCode(t, err)
	if code != CodeGrantRequired || !strings.Contains(message, `"resolve"`) || !strings.Contains(message, "run_resolve") {
		t.Fatalf("refusal = %s: %s", code, message)
	}
	_, err = server.Call(context.Background(), phase(false, def.GrantStartRun), "run_list", nil)
	if code, message := publicCode(t, err); code != CodeGrantRequired || !strings.Contains(message, `"introspect"`) {
		t.Fatalf("refusal = %s: %s", code, message)
	}
	if len(app.calls) != 0 {
		t.Fatalf("a refused call reached the app: %v", app.calls)
	}
}

// The read-only rule: a read-only phase granted start-run can start a run;
// the two tools that write are refused with a reason naming the access level;
// the same phase with write access calls both.
func TestReadOnlyPhasesKeepTheirEnvelopeMemoryChannel(t *testing.T) {
	ctx := context.Background()
	memoryArgs := json.RawMessage(`{"kind":"learning","text":"note"}`)
	newArgs := json.RawMessage(`{"starter":"blank","id":"x","scope":"project"}`)

	app := &fakeApp{}
	server := New(app)
	readOnly := phase(true, def.GrantStartRun)
	if _, err := server.Call(ctx, readOnly, "run_start", json.RawMessage(`{"workflow_id":"flow"}`)); err != nil {
		t.Fatalf("a read-only phase granted start-run could not start a run: %v", err)
	}
	for name, args := range map[string]json.RawMessage{"memory_add": memoryArgs, "workflow_new": newArgs} {
		_, err := server.Call(ctx, readOnly, name, args)
		code, message := publicCode(t, err)
		if code != CodeReadOnly || !strings.Contains(message, "read-only") {
			t.Fatalf("%s from a read-only phase = %s: %s", name, code, message)
		}
	}
	if !slices.Equal(app.calls, []string{"StartRun"}) {
		t.Fatalf("app calls = %v", app.calls)
	}

	writing := phase(false, def.GrantStartRun)
	for name, args := range map[string]json.RawMessage{"memory_add": memoryArgs, "workflow_new": newArgs} {
		if _, err := server.Call(ctx, writing, name, args); err != nil {
			t.Fatalf("%s from a write phase: %v", name, err)
		}
	}
}

// Every tool the guide names is one the caller has, for every caller shape.
func TestInstructionsNameOnlyTheCallersTools(t *testing.T) {
	server := New(&fakeApp{})
	named := regexp.MustCompile("`((?:run|workflow|memory)_[a-z_]+)`")
	for _, caller := range []Caller{
		interactive, phase(false), phase(true), phase(true, def.GrantStartRun),
		phase(true, def.GrantIntrospect), phase(false, def.GrantResolve),
	} {
		guide := server.Instructions(caller)
		for _, match := range named.FindAllStringSubmatch(guide, -1) {
			if !caller.Allows(match[1]) {
				t.Errorf("guide for %+v names %s, which the caller does not have", caller, match[1])
			}
		}
	}
	if guide := server.Instructions(phase(true)); !strings.Contains(guide, "envelope's `memory` field") {
		t.Errorf("a read-only phase's guide does not name its memory channel:\n%s", guide)
	}
}

func TestStatusWithoutAWaitReadsOnce(t *testing.T) {
	app := &fakeApp{status: Observed{Resting: true}}
	result, err := New(app).Call(context.Background(), interactive, "run_status", json.RawMessage(`{"run_id":"run-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	wait := result.(Wait)
	if wait.Outcome != OutcomeResting || wait.Notify != nil || !slices.Equal(app.calls, []string{"RunStatus"}) {
		t.Fatalf("wait = %+v, calls = %v", wait, app.calls)
	}
}

func TestWaitReturnsWhenTheRunRests(t *testing.T) {
	app := &fakeApp{
		watches: []Watched{{Cursor: 4}, {Cursor: 6, Transitions: 1}, {Cursor: 7, Transitions: 1, Resting: true}},
		status:  Observed{Cursor: 7, Resting: true, State: "needs-human", Reason: "gate", PhaseID: "review"},
	}
	result, err := New(app).Call(context.Background(), interactive, "run_status", json.RawMessage(`{"run_id":"run-1","wait_seconds":600}`))
	if err != nil {
		t.Fatal(err)
	}
	wait := result.(Wait)
	if wait.Outcome != OutcomeResting || wait.Notify != nil || wait.Run.(map[string]any)["resting"] != true {
		t.Fatalf("wait = %+v", wait)
	}
	// Each hold continues from the cursor the previous one returned.
	if len(app.watchInputs) != 3 || app.watchInputs[0].Cursor != 0 || app.watchInputs[1].Cursor != 4 || app.watchInputs[2].Cursor != 6 {
		t.Fatalf("watch inputs = %+v", app.watchInputs)
	}
	// The run's wake is held before the wait begins and released once, with
	// the rest the status read shows, at its cursor.
	want := Rest{Cursor: 7, State: "needs-human", Reason: "gate", PhaseID: "review"}
	if len(app.holds) != 1 || app.holds[0].runID != "run-1" || app.holds[0].releases != 1 ||
		app.holds[0].returned == nil || *app.holds[0].returned != want {
		t.Fatalf("holds = %+v, want one on run-1 released once with %+v", app.holds, want)
	}
	if app.calls[0] != "HoldWake" {
		t.Fatalf("the hold was taken after the wait began: %v", app.calls)
	}
}

// The outcome, the document and the rest handed back come from one status
// read, whatever the watch before it saw: a gate resumed after the watch
// read the rest is reported backgrounded and hands back nothing, and a run
// that came to rest after the last watch timed out is reported resting with
// that rest.
func TestWaitAnswersFromTheStatusItReturns(t *testing.T) {
	for _, test := range []struct {
		name    string
		watched Watched
		status  Observed
		outcome string
		rest    *Rest
	}{
		{"resumed after the watch", Watched{Cursor: 7, Resting: true}, Observed{Cursor: 9, State: "running"}, OutcomeBackgrounded, nil},
		{"rested after the watch", Watched{Cursor: 7}, Observed{Cursor: 8, Resting: true, State: "needs-human", Reason: "gate", PhaseID: "review"},
			OutcomeResting, &Rest{Cursor: 8, State: "needs-human", Reason: "gate", PhaseID: "review"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			app := &fakeApp{watches: []Watched{test.watched}, status: test.status}
			server := New(app)
			server.now = func() time.Time { now = now.Add(31 * time.Second); return now }
			result, err := server.Call(context.Background(), interactive, "run_status", json.RawMessage(`{"run_id":"run-1","wait_seconds":30}`))
			if err != nil {
				t.Fatal(err)
			}
			wait := result.(Wait)
			if wait.Outcome != test.outcome || wait.Run.(map[string]any)["resting"] != test.status.Resting {
				t.Fatalf("wait = %+v, want outcome %s with the status document", wait, test.outcome)
			}
			if len(app.holds) != 1 || app.holds[0].releases != 1 {
				t.Fatalf("holds = %+v", app.holds)
			}
			if got := app.holds[0].returned; (got == nil) != (test.rest == nil) || (got != nil && *got != *test.rest) {
				t.Fatalf("returned rest %+v, want %+v", got, test.rest)
			}
		})
	}
}

// A wait that ends first is backgrounded and always says whether the rest
// will reach the caller, in each of the four cases.
func TestBackgroundedWaitStatesNotify(t *testing.T) {
	cases := []struct {
		name   string
		caller Caller
		bound  string
		armed  bool
		detail string
	}{
		{"bound to the caller", interactive, interactive.ThreadID, true, notifyBound},
		{"unbound", interactive, "", false, notifyUnbound},
		{"bound elsewhere", interactive, "other-thread", false, "This run reports to thread other-thread, not to yours; poll run_status again."},
		{"phase caller", phase(true, def.GrantStartRun), "", false, notifyPhase},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			app := &fakeApp{bound: test.bound, watches: []Watched{{Cursor: 1}}}
			server := New(app)
			// Every hold spends the whole wait, so the first one ends it.
			server.now = func() time.Time { now = now.Add(31 * time.Second); return now }
			result, err := server.Call(context.Background(), test.caller, "run_status", json.RawMessage(`{"run_id":"run-1","wait_seconds":30}`))
			if err != nil {
				t.Fatal(err)
			}
			wait := result.(Wait)
			if wait.Outcome != OutcomeBackgrounded || wait.Notify == nil {
				t.Fatalf("wait = %+v", wait)
			}
			if wait.Notify.Armed != test.armed || wait.Notify.Detail != test.detail {
				t.Fatalf("notify = %+v, want armed=%t %q", wait.Notify, test.armed, test.detail)
			}
		})
	}
}

// notify with no wait answers for a run that is still going, and not for one
// that is already resting.
func TestNotifyWithoutAWait(t *testing.T) {
	app := &fakeApp{bound: interactive.ThreadID}
	result, err := New(app).Call(context.Background(), interactive, "run_status", json.RawMessage(`{"run_id":"run-1","notify":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if wait := result.(Wait); wait.Outcome != OutcomeRunning || wait.Notify == nil || !wait.Notify.Armed {
		t.Fatalf("wait = %+v", wait)
	}
	app = &fakeApp{status: Observed{Resting: true}}
	result, err = New(app).Call(context.Background(), interactive, "run_status", json.RawMessage(`{"run_id":"run-1","notify":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if wait := result.(Wait); wait.Outcome != OutcomeResting || wait.Notify != nil {
		t.Fatalf("wait = %+v", wait)
	}
}

func TestStartWithoutAWaitReturnsTheStartDocument(t *testing.T) {
	app := &fakeApp{}
	result, err := New(app).Call(context.Background(), interactive, "run_start", json.RawMessage(`{"workflow_id":"flow","seeds":{"goal":"x"}}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(result)
	if string(encoded) != `{"start":{"itemId":"run-1"}}` || !slices.Equal(app.calls, []string{"StartRun"}) {
		t.Fatalf("result = %s, calls = %v", encoded, app.calls)
	}
	_, err = New(app).Call(context.Background(), interactive, "run_start", json.RawMessage(`{"workflow_id":"flow","seeds":[1]}`))
	if code, _ := publicCode(t, err); code != CodeInvalidRequest {
		t.Fatalf("array seeds = %s", code)
	}
}

// run_start passes computer and profiles to the app as given, and refuses a
// profiles value that is not one object of non-empty strings with each
// target named once, before anything starts.
func TestStartPassesComputerAndProfiles(t *testing.T) {
	app := &fakeApp{}
	_, err := New(app).Call(context.Background(), interactive, "run_start", json.RawMessage(
		`{"workflow_id":"flow","computer":" ryzen-shine ","profiles":{"plan":"Astra","port/unit":"sol"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if app.started.Computer != "ryzen-shine" || len(app.started.Profiles) != 2 ||
		app.started.Profiles["plan"] != "Astra" || app.started.Profiles["port/unit"] != "sol" {
		t.Fatalf("started = %+v", app.started)
	}
	for name, profiles := range map[string]string{
		"array":          `["Astra"]`,
		"number value":   `{"plan":3}`,
		"empty target":   `{"":"Astra"}`,
		"empty name":     `{"plan":" "}`,
		"repeated":       `{"plan":"Astra","plan":"Sol"}`,
		"nested objects": `{"plan":{"profile":"Astra"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			app := &fakeApp{}
			_, err := New(app).Call(context.Background(), interactive, "run_start", json.RawMessage(
				`{"workflow_id":"flow","profiles":`+profiles+`}`))
			if code, _ := publicCode(t, err); code != CodeInvalidRequest {
				t.Fatalf("profiles %s = %s", profiles, code)
			}
			if len(app.calls) != 0 {
				t.Fatalf("a refused start reached the app: %v", app.calls)
			}
		})
	}
}

func TestWaitsAreBounded(t *testing.T) {
	server := New(&fakeApp{})
	// A clock that jumps past any deadline, so a wait wrongly admitted ends at
	// once and fails below instead of holding the test for fifteen minutes.
	now := time.Unix(1_700_000_000, 0)
	server.now = func() time.Time { now = now.Add(time.Hour); return now }
	for tool, args := range map[string]string{
		"run_status": `{"run_id":"r","wait_seconds":901}`,
		"run_watch":  `{"run_id":"r","wait_seconds":901}`,
		"run_start":  `{"workflow_id":"w","wait_seconds":901}`,
	} {
		_, err := server.Call(context.Background(), interactive, tool, json.RawMessage(args))
		if code, _ := publicCode(t, err); code != CodeInvalidRequest {
			t.Errorf("%s accepted a wait past %d: %v", tool, MaxWaitSeconds, err)
		}
	}
	// The refusal comes before the start: a run started and then refused
	// would be one the caller never hears of.
	app := &fakeApp{}
	_, err := New(app).Call(context.Background(), interactive, "run_start", json.RawMessage(`{"workflow_id":"w","wait_seconds":901}`))
	if err == nil || len(app.calls) != 0 {
		t.Fatalf("an over-limit wait reached the app: err=%v calls=%v", err, app.calls)
	}

	// Provider-imposed MCP ceiling (e.g. agy's 150s cap below its 180s client timeout)
	// caps schemas, instructions, and accepted wait_seconds.
	capped := interactive
	capped.MaxWaitSeconds = 150
	for _, tool := range server.Tools(capped) {
		name, _ := tool["name"].(string)
		if name != "run_start" && name != "run_status" && name != "run_watch" {
			continue
		}
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if got := props["wait_seconds"].(map[string]any)["maximum"]; got != 150 {
			t.Errorf("%s wait_seconds maximum = %v, want 150", name, got)
		}
	}
	if guide := server.Instructions(capped); !strings.Contains(guide, "(max 150)") {
		t.Errorf("instructions missing 150s cap: %q", guide)
	}
	for tool, args := range map[string]string{
		"run_status": `{"run_id":"r","wait_seconds":151}`,
		"run_watch":  `{"run_id":"r","wait_seconds":151}`,
		"run_start":  `{"workflow_id":"w","wait_seconds":151}`,
	} {
		_, err := server.Call(context.Background(), capped, tool, json.RawMessage(args))
		if code, _ := publicCode(t, err); code != CodeInvalidRequest {
			t.Errorf("%s accepted a wait past capped 150s: %v", tool, err)
		}
	}
}

// Once StartRun commits, run_start answers with the run whatever fails after:
// a failed read reported as a failed start would have the caller start it
// again, and an interactive start has no surface-and-skip to stop that.
func TestStartKeepsTheRunWhenReadingItBackFails(t *testing.T) {
	broken := errors.New("store unavailable")
	for _, method := range []string{"WatchRun", "RunStatus"} {
		t.Run(method, func(t *testing.T) {
			app := &fakeApp{fail: map[string]error{method: broken}, watches: []Watched{{Cursor: 1, Resting: true}}}
			result, err := New(app).Call(context.Background(), interactive, "run_start", json.RawMessage(`{"workflow_id":"flow","wait_seconds":60}`))
			if err != nil {
				t.Fatalf("a %s failure after the start failed the call: %v", method, err)
			}
			started := result.(StartResult)
			if started.Start.(map[string]any)["itemId"] != "run-1" || started.Outcome != OutcomeUnknown || started.Run != nil {
				t.Fatalf("result = %+v", started)
			}
			if !strings.Contains(started.ReadError, "store unavailable") {
				t.Fatalf("readError = %q", started.ReadError)
			}
			if len(app.holds) != 1 || app.holds[0].releases != 1 || app.holds[0].delivered() {
				t.Fatalf("hold = %+v, want released once, not delivered", app.holds)
			}
		})
	}
}

// The binding lookup comes after the status read: its failure costs the
// caller the notify answer, never the run it started or the status it read.
func TestNotifyLookupFailureKeepsTheRunAndItsStatus(t *testing.T) {
	broken := errors.New("binding unreadable")
	now := time.Unix(1000, 0)
	app := &fakeApp{fail: map[string]error{"RunBoundThread": broken}, watches: []Watched{{Cursor: 1}}}
	server := New(app)
	server.now = func() time.Time { now = now.Add(31 * time.Second); return now }
	result, err := server.Call(context.Background(), interactive, "run_start", json.RawMessage(`{"workflow_id":"flow","wait_seconds":30}`))
	if err != nil {
		t.Fatalf("a notify failure after the start failed the call: %v", err)
	}
	started := result.(StartResult)
	if started.Start == nil || started.Outcome != OutcomeBackgrounded || started.Run == nil {
		t.Fatalf("result = %+v", started)
	}
	if started.Notify == nil || started.Notify.Armed || !strings.Contains(started.Notify.Detail, "binding unreadable") {
		t.Fatalf("notify = %+v", started.Notify)
	}

	app = &fakeApp{fail: map[string]error{"RunBoundThread": broken}, watches: []Watched{{Cursor: 1}}}
	server = New(app)
	server.now = func() time.Time { now = now.Add(31 * time.Second); return now }
	status, err := server.Call(context.Background(), interactive, "run_status", json.RawMessage(`{"run_id":"run-1","wait_seconds":30}`))
	if err != nil {
		t.Fatalf("a notify failure discarded the status: %v", err)
	}
	if wait := status.(Wait); wait.Run == nil || wait.Notify == nil || !strings.Contains(wait.Notify.Detail, "binding unreadable") {
		t.Fatalf("status = %+v", wait)
	}
}

// An action that took effect is reported as done when reading the run back
// fails, so the caller does not act twice.
func TestActionsReportDoneWhenReadingTheRunBackFails(t *testing.T) {
	broken := errors.New("store unavailable")
	cases := []struct {
		tool, args, method, action, armedAt string
	}{
		{"run_control", `{"run_id":"run-1","action":"pause"}`, "ControlRun", "pause", ""},
		{"run_control", `{"run_id":"run-1","action":"resume","at":"+1h"}`, "ControlRun", "resume", "2030-01-01T00:00:00Z"},
		{"run_resolve", `{"run_id":"run-1","decision":"approve"}`, "ResolveRun", "approve", ""},
	}
	for _, test := range cases {
		t.Run(test.tool+" "+test.action, func(t *testing.T) {
			app := &fakeApp{fail: map[string]error{"RunStatus": broken}, armedAt: test.armedAt}
			result, err := New(app).Call(context.Background(), interactive, test.tool, json.RawMessage(test.args))
			if err != nil {
				t.Fatalf("a read failure after %s failed the call: %v", test.method, err)
			}
			done := result.(ActionDone)
			if !done.Done || done.RunID != "run-1" || done.Action != test.action || done.ArmedAt != test.armedAt || !strings.Contains(done.ReadError, "store unavailable") {
				t.Fatalf("result = %+v", done)
			}
			if !slices.Equal(app.calls, []string{test.method, "RunStatus"}) {
				t.Fatalf("calls = %v", app.calls)
			}
		})
	}
	// An action the app refused is still a failure.
	app := &fakeApp{fail: map[string]error{"ControlRun": broken}}
	if _, err := New(app).Call(context.Background(), interactive, "run_control", json.RawMessage(`{"run_id":"run-1","action":"pause"}`)); err == nil {
		t.Fatal("a refused action reported success")
	}
}

// A call that waits holds the run's wake to its thread and says, when it ends,
// whether it returned the rest; a call that does not wait, or a phase caller
// that is never woken, holds nothing.
func TestWaitingCallsHoldTheWake(t *testing.T) {
	ctx := context.Background()
	t.Run("start that returns the rest", func(t *testing.T) {
		app := &fakeApp{watches: []Watched{{Cursor: 1, Resting: true}}, status: Observed{Cursor: 1, Resting: true}}
		if _, err := New(app).Call(ctx, interactive, "run_start", json.RawMessage(`{"workflow_id":"flow","wait_seconds":60}`)); err != nil {
			t.Fatal(err)
		}
		if len(app.holds) != 1 || app.holds[0].releases != 1 || !app.holds[0].delivered() {
			t.Fatalf("holds = %+v, want one released as delivered", app.holds)
		}
	})
	t.Run("start that backgrounds", func(t *testing.T) {
		now := time.Unix(1000, 0)
		app := &fakeApp{watches: []Watched{{Cursor: 1}}}
		server := New(app)
		server.now = func() time.Time { now = now.Add(31 * time.Second); return now }
		if _, err := server.Call(ctx, interactive, "run_start", json.RawMessage(`{"workflow_id":"flow","wait_seconds":30}`)); err != nil {
			t.Fatal(err)
		}
		if len(app.holds) != 1 || app.holds[0].releases != 1 || app.holds[0].delivered() {
			t.Fatalf("holds = %+v, want one released as not delivered", app.holds)
		}
	})
	t.Run("status whose wait fails", func(t *testing.T) {
		app := &fakeApp{fail: map[string]error{"WatchRun": errors.New("gone")}}
		if _, err := New(app).Call(ctx, interactive, "run_status", json.RawMessage(`{"run_id":"run-1","wait_seconds":60}`)); err == nil {
			t.Fatal("a failed wait answered")
		}
		if len(app.holds) != 1 || app.holds[0].releases != 1 || app.holds[0].delivered() {
			t.Fatalf("holds = %+v", app.holds)
		}
	})
	for name, test := range map[string]struct {
		caller Caller
		tool   string
		args   string
	}{
		"start without a wait":   {interactive, "run_start", `{"workflow_id":"flow"}`},
		"status without a wait":  {interactive, "run_status", `{"run_id":"run-1","notify":true}`},
		"phase that waits":       {phase(false, def.GrantStartRun), "run_status", `{"run_id":"run-1","wait_seconds":60}`},
		"phase start that waits": {phase(false, def.GrantStartRun), "run_start", `{"workflow_id":"flow","wait_seconds":60}`},
	} {
		t.Run(name, func(t *testing.T) {
			app := &fakeApp{watches: []Watched{{Cursor: 1, Resting: true}}}
			if _, err := New(app).Call(ctx, test.caller, test.tool, json.RawMessage(test.args)); err != nil {
				t.Fatal(err)
			}
			if len(app.holds) != 0 {
				t.Fatalf("holds = %+v, want none", app.holds)
			}
		})
	}
}

func TestWatchReturnsOnTheFirstTransition(t *testing.T) {
	app := &fakeApp{watches: []Watched{{Cursor: 3}, {Cursor: 3}, {Cursor: 5, Transitions: 2, Result: "moved"}}}
	result, err := New(app).Call(context.Background(), interactive, "run_watch", json.RawMessage(`{"run_id":"r","cursor":3,"wait_seconds":600}`))
	if err != nil || result != "moved" {
		t.Fatalf("result = %v, err = %v", result, err)
	}
	app = &fakeApp{watches: []Watched{{Cursor: 9, Result: "now"}}}
	result, err = New(app).Call(context.Background(), interactive, "run_watch", json.RawMessage(`{"run_id":"r"}`))
	if err != nil || result != "now" || len(app.watchInputs) != 1 {
		t.Fatalf("a first watch did not answer at once: %v, %v, %+v", result, err, app.watchInputs)
	}
}

func TestControlTakesOnlyItsActionsFields(t *testing.T) {
	server := New(&fakeApp{})
	for _, args := range []string{
		`{"run_id":"r","action":"pause","note":"x"}`,
		`{"run_id":"r","action":"cancel","phase_id":"p"}`,
		`{"run_id":"r","action":"resume","at":"+1h","phase_id":"p"}`,
		`{"run_id":"r","action":"retry_unit"}`,
		`{"run_id":"r","action":"rerun","clear":true}`,
		`{"run_id":"r","action":"explode"}`,
	} {
		if _, err := server.Call(context.Background(), interactive, "run_control", json.RawMessage(args)); err == nil {
			t.Errorf("%s was accepted", args)
		} else if code, _ := publicCode(t, err); code != CodeInvalidRequest {
			t.Errorf("%s refused as %s", args, code)
		}
	}
	app := &fakeApp{}
	if _, err := New(app).Call(context.Background(), interactive, "run_control", json.RawMessage(`{"run_id":"r","action":"resume","phase_id":"p","refresh_def":true}`)); err != nil {
		t.Fatal(err)
	}
	if app.control.Action != ControlActionResume || app.control.PhaseID != "p" || !app.control.RefreshDef {
		t.Fatalf("control = %+v", app.control)
	}
}

// cleanup changes files on disk: a read-only phase holding start-run may
// steer the runs it started but not remove their checkouts. Every caller that
// may write gets what was removed and kept, with the run read back after.
func TestControlCleanupIsAWriteAndReportsWhatItKept(t *testing.T) {
	ctx := context.Background()
	args := json.RawMessage(`{"run_id":"run-1","action":"cleanup"}`)
	readOnly := &fakeApp{}
	if _, err := New(readOnly).Call(ctx, phase(true, def.GrantStartRun), "run_control", args); err == nil {
		t.Fatal("a read-only phase cleaned up a run")
	} else if code, message := publicCode(t, err); code != CodeReadOnly || !strings.Contains(message, "cleanup") {
		t.Fatalf("read-only refusal = %s %q", code, message)
	}
	if len(readOnly.calls) != 0 {
		t.Fatalf("calls = %v, want none before the refusal", readOnly.calls)
	}
	if _, err := New(&fakeApp{}).Call(ctx, phase(true, def.GrantStartRun), "run_control", json.RawMessage(`{"run_id":"run-1","action":"pause"}`)); err != nil {
		t.Fatalf("a read-only phase was refused a pause: %v", err)
	}
	if _, err := New(&fakeApp{}).Call(ctx, interactive, "run_control", json.RawMessage(`{"run_id":"run-1","action":"cleanup","note":"x"}`)); err == nil {
		t.Fatal("cleanup accepted a note")
	}

	for name, caller := range map[string]Caller{"interactive": interactive, "write phase": phase(false, def.GrantStartRun)} {
		t.Run(name, func(t *testing.T) {
			app := &fakeApp{status: Observed{State: "done"}}
			result, err := New(app).Call(ctx, caller, "run_control", args)
			if err != nil {
				t.Fatal(err)
			}
			cleaned := result.(CleanedUp)
			if app.control.Action != ControlActionCleanup || !slices.Equal(cleaned.Removed, []string{"/wt/root"}) ||
				len(cleaned.Retained) != 1 || cleaned.Retained[0].Reason == "" || cleaned.Run == nil || cleaned.ReadError != "" {
				t.Fatalf("result = %+v", cleaned)
			}
			encoded, err := json.Marshal(cleaned)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{`"removed":`, `"retained":`, `"run":`, `"reason":`} {
				if !strings.Contains(string(encoded), field) {
					t.Fatalf("%s lacks %s", encoded, field)
				}
			}
		})
	}

	app := &fakeApp{fail: map[string]error{"RunStatus": errors.New("store unavailable")}}
	result, err := New(app).Call(ctx, interactive, "run_control", args)
	if err != nil {
		t.Fatalf("a read failure after the cleanup failed the call: %v", err)
	}
	if cleaned := result.(CleanedUp); len(cleaned.Removed) != 1 || cleaned.Run != nil || !strings.Contains(cleaned.ReadError, "store unavailable") {
		t.Fatalf("result = %+v, want what was removed and the read error", cleaned)
	}
}

func TestResolveDecisions(t *testing.T) {
	server := New(&fakeApp{})
	for _, args := range []string{
		`{"run_id":"r","decision":"answer"}`,
		`{"run_id":"r","decision":"approve","answer":"x"}`,
		`{"run_id":"r","decision":"answer","answer":"x","note":"y"}`,
		`{"run_id":"r","decision":"maybe"}`,
	} {
		if _, err := server.Call(context.Background(), interactive, "run_resolve", json.RawMessage(args)); err == nil {
			t.Errorf("%s was accepted", args)
		}
	}
}

func TestArgumentsAreClosedAndValidated(t *testing.T) {
	server := New(&fakeApp{})
	for tool, args := range map[string]string{
		"workflow_validate": `{}`,
		"workflow_new":      `{"starter":"blank","id":"x","scope":"elsewhere"}`,
		"run_status":        `{"run_id":"r","surprise":true}`,
		"run_narrative":     `{"run_id":"r"}`,
		"run_inspect":       `{"run_id":"r","attempt":2}`,
		"memory_add":        `{"kind":"learning"}`,
		"run_amend":         `{"run_id":"r"}`,
	} {
		if _, err := server.Call(context.Background(), interactive, tool, json.RawMessage(args)); err == nil {
			t.Errorf("%s %s was accepted", tool, args)
		}
	}
	if _, err := server.Call(context.Background(), interactive, "workflow_validate", json.RawMessage(`{"path":"relative.yaml"}`)); err == nil {
		t.Error("a relative path was accepted")
	}
	if _, err := server.Call(context.Background(), interactive, "nope", nil); err == nil {
		t.Error("an unknown tool was accepted")
	}
	if _, err := server.Call(context.Background(), Caller{}, "workflow_list", nil); err == nil {
		t.Error("a call with no calling thread was accepted")
	}
}

// An app refusal reaches the model as a public error carrying the app's prose.
func TestAppRefusalsAreReported(t *testing.T) {
	app := &fakeApp{err: errorsx.Public("x", "run r belongs to another project", nil)}
	_, err := New(app).Call(context.Background(), interactive, "run_output", json.RawMessage(`{"run_id":"r"}`))
	if _, message := publicCode(t, err); message != "run r belongs to another project" {
		t.Fatalf("message = %q", message)
	}
	app = &fakeApp{err: context.DeadlineExceeded}
	_, err = New(app).Call(context.Background(), interactive, "run_list", nil)
	if code, _ := publicCode(t, err); code != CodeFailed {
		t.Fatalf("code = %q", code)
	}
}

func TestSchemaReturnsTheAuthoringSchema(t *testing.T) {
	result, err := New(&fakeApp{}).Call(context.Background(), interactive, "workflow_schema", nil)
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(result.(json.RawMessage), &schema); err != nil || schema["$schema"] == nil {
		t.Fatalf("schema = %v, err = %v", schema, err)
	}
}

// Every tool is classified, so none fails closed by accident, and the tools
// a read-only session may call are pinned: widening them takes an edit here.
func TestEveryToolIsClassifiedAndReadOnlyIsPinned(t *testing.T) {
	readOnly := []string{"workflow_list", "workflow_validate", "workflow_schema", "run_status", "run_watch", "run_output", "run_inspect", "run_narrative", "run_list", "memory_list"}
	for _, spec := range toolTable {
		if spec.effect == effectUnset {
			t.Errorf("%s has no effect", spec.name)
		}
		if !IsKnownTool(spec.name) {
			t.Errorf("%s is not known", spec.name)
		}
		if got, want := RunsReadOnly(spec.name), slices.Contains(readOnly, spec.name); got != want {
			t.Errorf("RunsReadOnly(%s) = %v, want %v", spec.name, got, want)
		}
	}
	for _, name := range []string{"", "run_delete", "mcp_ao-workflow-tools_run_list"} {
		if IsKnownTool(name) || RunsReadOnly(name) {
			t.Errorf("unknown tool %q is known or read-only", name)
		}
	}
	// An unclassified tool is withheld from a read-only phase.
	phase := Caller{ThreadID: "phase", Phase: true, ReadOnly: true}
	if phase.refusal(toolSpec{name: "unclassified"}) == nil {
		t.Fatal("a read-only phase may call an unclassified tool")
	}
}
