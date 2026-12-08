package workflowhost

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/memory"
	"agent-overflow/internal/workflow/profile"
	workflowrunner "agent-overflow/internal/workflow/runner"
)

type hostedFixture struct {
	runner   *Runner
	store    *store.Store
	host     *fakeHost
	project  store.Project
	repo     string
	mu       sync.Mutex
	prompts  []string
	threads  []string
	memory   int
	acks     int
	rendered int
	outcomes chan engine.Outcome
}

func newHostedFixture(t *testing.T) *hostedFixture {
	t.Helper()
	dataStore := newTestStore(t)
	repo := testutil.InitGitRepo(t)
	fixture := &hostedFixture{store: dataStore, repo: repo, project: testutil.EnsureProject(t, dataStore, repo),
		outcomes: make(chan engine.Outcome, 2)}
	fixture.host = &fakeHost{
		send: func(_ context.Context, _, content string, _ json.RawMessage, _ func(DispatchIdentity)) error {
			fixture.mu.Lock()
			fixture.prompts = append(fixture.prompts, content)
			fixture.mu.Unlock()
			return nil
		},
		recordMemory: func(engine.RunKey, []memory.Draft) {
			fixture.mu.Lock()
			fixture.memory++
			fixture.mu.Unlock()
		},
		requireEngine: func() (*engine.Engine, error) {
			fixture.mu.Lock()
			fixture.acks++
			fixture.mu.Unlock()
			return nil, errNoEngineInTest
		},
		promptAncestry: func(string, def.Workflow) workflowrunner.PromptContext {
			t.Error("a hosted element read this computer's run ancestry")
			return workflowrunner.PromptContext{}
		},
	}
	fixture.runner = newTestRunner(t, fixture.host, dataStore, staticWorkflowProfileSource{value: &profile.Profile{}})
	return fixture
}

func (f *hostedFixture) element(element RemoteElement) HostedElement {
	return f.elementFrom("device-a", element)
}

func (f *hostedFixture) elementFrom(caller string, element RemoteElement) HostedElement {
	return HostedElement{
		CallerDeviceID: caller, DispatchID: "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f", ProjectID: f.project.ID, Element: element,
		Workspace: PreparedWorkspace{Path: f.repo, Project: f.project},
		OnThread: func(threadID string) error {
			f.mu.Lock()
			f.threads = append(f.threads, threadID)
			f.mu.Unlock()
			return nil
		},
		OnRendered: func() {
			f.mu.Lock()
			f.rendered++
			f.mu.Unlock()
		},
	}
}

func (f *hostedFixture) complete(t *testing.T, envelope string) engine.Outcome {
	t.Helper()
	f.mu.Lock()
	threadID := f.threads[len(f.threads)-1]
	f.mu.Unlock()
	f.host.dispatchTurnObservers(threadID, provider.ProviderEvent{
		Kind: provider.EventTurnComplete, StructuredOutput: json.RawMessage(envelope),
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"},
	})
	select {
	case outcome := <-f.outcomes:
		return outcome
	case <-time.After(10 * time.Second):
		t.Fatal("hosted element reported no outcome")
		return engine.Outcome{}
	}
}

func hostedPhase() def.Phase {
	return def.Phase{
		ID: "build", Driver: def.DriverAgent, Provider: string(provider.Claude), Model: "sonnet",
		Prompt: "Build the thing for {{goal}}.", Access: def.AccessWrite,
		Inputs:  map[string]def.Variable{"goal": {Schema: def.JSONSchema{Type: "string"}}},
		Outputs: map[string]def.Variable{"report": {Schema: def.JSONSchema{Type: "string"}}},
		Gate:    def.Gate{Routes: []def.Route{{To: "done"}}},
	}
}

func TestHostedPhaseRunsHereWithoutTheRunsSideEffects(t *testing.T) {
	f := newHostedFixture(t)
	element := RemoteElement{
		Kind: RemoteElementPhase, WorkflowID: "wf", Phase: hostedPhase(),
		Vars:   map[string]any{"goal": "ship remote placement"},
		Goals:  RemoteGoals{Links: []RemoteGoalLink{{RunID: "run-1", WorkflowID: "wf", Goal: "Ship it everywhere", Root: true, Current: true}}},
		Memory: "<campaign-memory>prior note</campaign-memory>",
	}
	hosted := f.element(element)
	if err := f.runner.StartHosted(context.Background(), hosted, func(outcome engine.Outcome) { f.outcomes <- outcome }); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	prompt := f.prompts[0]
	f.mu.Unlock()
	for _, want := range []string{"ship remote placement", "Ship it everywhere", "prior note", "different computer", "Leave your work committed"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("hosted prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "memory_add(") {
		t.Fatalf("hosted prompt offers memory_add:\n%s", prompt)
	}
	narrative, err := f.runner.HostedNarrativePath(hosted.CallerDeviceID, hosted.DispatchID, element)
	if err != nil || !strings.Contains(prompt, narrative) {
		t.Fatalf("hosted prompt does not name its own narrative path %q (err %v)", narrative, err)
	}

	outcome := f.complete(t, `{"status":"done","outputs":{"report":"r"},"question":null,"reason":null,"memory":[{"kind":"learning","text":"note","files":[]}]}`)
	if outcome.Kind != engine.OutcomeDone || !strings.Contains(string(outcome.Envelope), `"memory"`) {
		t.Fatalf("hosted outcome = %+v; the sender records memory, so it must still be in the envelope", outcome)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.memory != 0 || f.acks != 0 {
		t.Fatalf("a hosted element applied run-side effects here: memory=%d acks=%d", f.memory, f.acks)
	}
	// The receipt records, once, that the prompt reached a provider.
	if f.rendered != 1 {
		t.Fatalf("rendered reports = %d, want 1", f.rendered)
	}
	if _, err := f.store.GetWorkItem(HostedItemID(hosted.CallerDeviceID, hosted.DispatchID)); err == nil {
		t.Fatal("a hosted element created a work item")
	}
	if len(f.runner.hosted) != 0 {
		t.Fatal("the hosted registration outlived its start")
	}
}

func TestHostedUnitRunsInTheReceiptWorktreeWithItsOwnContract(t *testing.T) {
	f := newHostedFixture(t)
	fan := def.Phase{
		ID: "fan", Shape: def.ShapeFanOut,
		FanOut: []def.Unit{{ID: "alpha", Provider: string(provider.Claude), Model: "sonnet", Prompt: "unit work",
			Access: def.AccessWrite, Outputs: map[string]def.Variable{"value": {Schema: def.JSONSchema{Type: "string"}}}}},
		Join: &def.Unit{ID: "merge", Provider: string(provider.Claude), Model: "sonnet", Prompt: "merge"},
		Gate: def.Gate{Routes: []def.Route{{To: "done"}}},
	}
	unit := fan.FanOut[0]
	element := RemoteElement{Kind: RemoteElementUnit, WorkflowID: "wf", Phase: fan, Unit: &unit}
	hosted := f.element(element)
	if err := f.runner.StartHosted(context.Background(), hosted, func(outcome engine.Outcome) { f.outcomes <- outcome }); err != nil {
		t.Fatal(err)
	}
	worktrees, err := f.host.GitCore().ListWorktrees(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(worktrees) != 1 {
		t.Fatalf("a hosted unit cut a sub-worktree: %+v", worktrees)
	}
	// The unit answers its own declaration, not the phase's.
	if outcome := f.complete(t, `{"status":"done","outputs":{"value":"v"},"question":null,"reason":null}`); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("hosted unit outcome = %+v", outcome)
	}
}

func TestHostedElementRefusesGrants(t *testing.T) {
	f := newHostedFixture(t)
	phase := hostedPhase()
	phase.Grants = []string{string(def.GrantIntrospect)}
	err := f.runner.StartHosted(context.Background(), f.element(RemoteElement{Kind: RemoteElementPhase, WorkflowID: "wf", Phase: phase}),
		func(engine.Outcome) {})
	if err == nil || !strings.Contains(err.Error(), "grants") {
		t.Fatalf("granted hosted start err = %v", err)
	}
}

// Two callers may choose the same dispatch ID: their elements run under
// different keys, so attempt files, narrative, artifacts and usage never mix.
func TestHostedElementsOfTwoCallersNeverShareAKey(t *testing.T) {
	element := RemoteElement{Kind: RemoteElementPhase, WorkflowID: "wf", Phase: hostedPhase()}
	const dispatch = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
	first, err := HostedKey("device-a", dispatch, element)
	if err != nil {
		t.Fatal(err)
	}
	second, err := HostedKey("device-b", dispatch, element)
	if err != nil {
		t.Fatal(err)
	}
	if first.ItemID == second.ItemID || !strings.HasSuffix(first.ItemID, dispatch) || !strings.HasPrefix(first.ItemID, HostedItemPrefix) {
		t.Fatalf("keys = %q and %q", first.ItemID, second.ItemID)
	}
	if _, err := HostedKey("", dispatch, element); err == nil {
		t.Fatal("a hosted key without a caller was made")
	}
	f := newHostedFixture(t)
	a, err := f.runner.HostedNarrativePath("device-a", dispatch, element)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.runner.HostedNarrativePath("device-b", dispatch, element)
	if err != nil || a == b {
		t.Fatalf("narrative paths %q and %q err=%v", a, b, err)
	}
	if ArtifactDir(f.runner.dataRoot, first.ItemID) == ArtifactDir(f.runner.dataRoot, second.ItemID) {
		t.Fatal("two callers share an artifact directory")
	}
}
