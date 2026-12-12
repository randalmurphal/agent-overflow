package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

const placedComputer = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"

// choicesWorkflow is a tool phase, then an agent phase that holds grants unless granted is false. Nothing in
// it reaches a provider: the run rests at its first phase.
func choicesWorkflow(granted bool) string {
	grants := ""
	if granted {
		grants = "\n    grants: [introspect]"
	}
	return `
  - id: check
    driver: tool
    check: verify
    gate:
      routes:
        - to: review
  - id: review
    driver: agent
    provider: claude
    model: claude-sonnet-5
    prompt: review.md
    access: read-only` + grants + `
    gate:
      routes:
        - to: done`
}

func newChoicesFixture(t *testing.T, granted bool, checks map[string][]string) *toolWorkflowFixture {
	t.Helper()
	fixture := newToolWorkflowFixture(t, choicesWorkflow(granted))
	writeReviewPrompt(t, fixture, "Review the change.")
	fixture.writeProfile(t, checks, nil, "")
	return fixture
}

func writeReviewPrompt(t *testing.T, fixture *toolWorkflowFixture, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "workflows", "review.md"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func frozenPhase(t *testing.T, fixture *toolWorkflowFixture, itemID, phaseID string) def.Phase {
	t.Helper()
	item, err := fixture.app.store.GetWorkItem(itemID)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot engine.Snapshot
	if err := json.Unmarshal(item.Snapshot, &snapshot); err != nil {
		t.Fatalf("decode snapshot of %s: %v", itemID, err)
	}
	for _, phase := range snapshot.Workflow.Phases {
		if phase.ID == phaseID {
			return phase
		}
	}
	t.Fatalf("snapshot of %s has no phase %q", itemID, phaseID)
	return def.Phase{}
}

func requireNoRuns(t *testing.T, fixture *toolWorkflowFixture) {
	t.Helper()
	items, err := fixture.app.WorkflowListItems(fixture.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("a refused start left %d runs: %+v", len(items), items)
	}
}

// A computer run_start cannot resolve refuses the start, and "local" in any
// case is this computer: nothing falls back to running here.
func TestRunStartRefusesAComputerItCannotResolve(t *testing.T) {
	t.Parallel()
	fixture := newCLIFixture(t)
	ctx := transport.WithCallerScope(context.Background(), interactiveScope(fixture, "caller-thread"))
	for _, ref := range []string{"nowhere", placedComputer} {
		_, err := fixture.app.workflowAgentStartRun(ctx, WorkflowAgentStartInput{WorkflowID: "tool-flow", Goal: "placed", Computer: ref})
		if err == nil || !strings.Contains(err.Error(), "no computer matches") {
			t.Fatalf("computer %q = %v, want a refusal naming no computer", ref, err)
		}
	}
	requireNoRuns(t, fixture)

	started, err := fixture.app.workflowAgentStartRun(ctx, WorkflowAgentStartInput{WorkflowID: "tool-flow", Goal: "here", Computer: "LOCAL"})
	if err != nil {
		t.Fatal(err)
	}
	item := waitForWorkflowItem(t, fixture.app, started.ItemID, engine.StateDone, "")
	if item.Computer != "" {
		t.Fatalf("a local start was placed on %q", item.Computer)
	}
}

// A run placed on another computer whose phase holds grants is refused at the
// start, before any row exists; the same workflow without the grant starts,
// carries the placement, and its first element goes to that computer rather
// than running here.
func TestRunStartRefusesAPlacementThatPutsGrantsElsewhere(t *testing.T) {
	t.Parallel()
	checks := map[string][]string{"verify": {"/usr/bin/true"}}
	granted := newChoicesFixture(t, true, checks)
	_, err := granted.app.startWorkflowRun(granted.project.ID, "tool-flow", "shared", "placed", json.RawMessage(`{}`), nil, "", false,
		workflowSourceAgent, "", workflowStartChoices{Computer: placedComputer})
	if err == nil || !strings.Contains(err.Error(), `phase "review" declares grants`) {
		t.Fatalf("a granted placed start = %v, want a placement.grants refusal", err)
	}
	requireNoRuns(t, granted)

	plain := newChoicesFixture(t, false, checks)
	item, err := plain.app.startWorkflowRun(plain.project.ID, "tool-flow", "shared", "placed", json.RawMessage(`{}`), nil, "", false,
		workflowSourceAgent, "", workflowStartChoices{Computer: placedComputer})
	if err != nil {
		t.Fatal(err)
	}
	if item.Computer != placedComputer {
		t.Fatalf("the run's computer = %q, want %q", item.Computer, placedComputer)
	}
	// The check would pass here. It parks instead because the runner took the
	// remote path, which needs the committed input this fixture's project
	// (not a repository) cannot give: proof the root's placement reached it.
	waitForWorkflowItem(t, plain.app, item.ID, engine.StateNeedsHuman, engine.ReasonSetupFailed)
	phases := listWorkflowPhases(t, plain.app, item.ID)
	if len(phases) != 1 || !strings.Contains(phases[0].ParkCause, `read the commit phase "check" starts at`) {
		t.Fatalf("the placed check did not take the remote path: %+v", phases)
	}
}

// A run's model overrides are frozen into its snapshot at the start and
// survive a refresh that re-reads the definition and its prompts from disk.
// Access stays what the definition declares.
func TestRefreshKeepsTheRunsModelOverrides(t *testing.T) {
	t.Parallel()
	// The check binding names a file that does not exist, so the run parks at
	// its first phase and never reaches the agent turn.
	fixture := newChoicesFixture(t, false, map[string][]string{"verify": {filepath.Join(t.TempDir(), "missing-check")}})
	override := def.ModelOverride{Provider: "codex", Model: "gpt-6.3-astra", Effort: "high"}
	item, err := fixture.app.startWorkflowRun(fixture.project.ID, "tool-flow", "shared", "overridden", json.RawMessage(`{}`), nil, "", false,
		workflowSourceAgent, "", workflowStartChoices{ModelOverrides: map[string]def.ModelOverride{"review": override}})
	if err != nil {
		t.Fatal(err)
	}
	parked := waitForWorkflowItem(t, fixture.app, item.ID, engine.StateNeedsHuman, engine.ReasonSetupFailed)
	if !strings.Contains(string(parked.ModelOverrides), `"gpt-6.3-astra"`) {
		t.Fatalf("persisted overrides = %s", parked.ModelOverrides)
	}
	requireOverridden := func(when string) def.Phase {
		t.Helper()
		review := frozenPhase(t, fixture, item.ID, "review")
		if review.Provider != override.Provider || review.Model != override.Model || review.Effort != override.Effort {
			t.Fatalf("%s: review runs %s/%s/%s, want the override", when, review.Provider, review.Model, review.Effort)
		}
		if review.Access != def.AccessReadOnly || len(review.Grants) != 0 {
			t.Fatalf("%s: the override changed access %q or grants %v", when, review.Access, review.Grants)
		}
		return review
	}
	requireOverridden("at start")

	writeReviewPrompt(t, fixture, "Review the change again, more carefully.")
	// The refreshed entry parks again on the same missing check binding, and
	// the resume reports that park; what matters is the definition it froze.
	if err := fixture.app.WorkflowResumeItem(context.Background(), item.ID, "", true); err != nil && !strings.Contains(err.Error(), "missing-check") {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, fixture.app, item.ID, engine.StateNeedsHuman, engine.ReasonSetupFailed)
	if phases := listWorkflowPhases(t, fixture.app, item.ID); len(phases) != 2 {
		t.Fatalf("the resume made %d attempts, want a second entry: %+v", len(phases), phases)
	}
	review := requireOverridden("after refresh")
	if !strings.Contains(review.Prompt, "more carefully") {
		t.Fatalf("the refresh did not re-read the prompt: %q", review.Prompt)
	}
}

// The effect hash covers the resolved choices, and only when they are set:
// a start without them hashes exactly as before they existed.
func TestWorkflowStartEffectArgsCoverTheResolvedChoices(t *testing.T) {
	t.Parallel()
	resolved := def.ResolvedWorkflow{Workflow: def.Workflow{ID: "flow"}, Scope: def.ScopeShared}
	seeds := map[string]any{"depth": 1}
	hash := func(choices workflowStartChoices) string {
		t.Helper()
		sum, err := effectPayloadHash(workflowStartEffectArgs(resolved, "goal", seeds, "main", false, choices))
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	legacy, err := effectPayloadHash(map[string]any{
		"workflow": "flow", "scope": "shared", "goal": "goal", "seeds": seeds, "baseBranch": "main", "stepMode": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	plain := hash(workflowStartChoices{})
	if plain != legacy {
		t.Fatal("a start without choices no longer hashes as it did before them")
	}
	astra := map[string]def.ModelOverride{"plan": {Provider: "codex", Model: "gpt-6.3-astra", Effort: "high"}}
	placedA := hash(workflowStartChoices{Computer: placedComputer})
	distinct := map[string]string{
		"no choices":     plain,
		"computer A":     placedA,
		"computer B":     hash(workflowStartChoices{Computer: "0b8e7d6c-5a4b-4f3e-8d2c-1b0a9f8e7d6c"}),
		"overrides":      hash(workflowStartChoices{ModelOverrides: astra}),
		"other effort":   hash(workflowStartChoices{ModelOverrides: map[string]def.ModelOverride{"plan": {Provider: "codex", Model: "gpt-6.3-astra", Effort: "xhigh"}}}),
		"both":           hash(workflowStartChoices{Computer: placedComputer, ModelOverrides: astra}),
		"other override": hash(workflowStartChoices{ModelOverrides: map[string]def.ModelOverride{"port/unit": astra["plan"]}}),
	}
	seen := map[string]string{}
	for name, sum := range distinct {
		if other, clash := seen[sum]; clash {
			t.Fatalf("%s and %s hash the same", name, other)
		}
		seen[sum] = name
	}
	if again := hash(workflowStartChoices{Computer: placedComputer}); again != placedA {
		t.Fatal("the same resolved computer hashed differently")
	}
}

// run_start's profiles reach the run: the roster profile a target names is
// resolved on this computer, persisted on the run and frozen into its
// snapshot. A target the workflow does not have refuses the start. Not
// parallel: the probe catalog is process-wide.
func TestRunStartProfilesAreResolvedPersistedAndFrozen(t *testing.T) {
	fixture := newChoicesFixture(t, false, map[string][]string{"verify": {filepath.Join(t.TempDir(), "missing-check")}})
	installMockClaudeTurns(t, fixture.app, [][]string{{mockClaudeInitLine}})
	efforts := []string{"low", "medium", "high"}
	seedClaudeWire(t, fixture.app, []claude.WireModel{
		{Value: "default", ResolvedModel: "claude-opus-4-7", SupportsEffort: true, SupportedEffortLevels: efforts},
		{Value: "opus", ResolvedModel: "claude-opus-4-7", SupportsEffort: true, SupportedEffortLevels: efforts},
		{Value: "sonnet", ResolvedModel: "claude-sonnet-5", SupportsEffort: true, SupportedEffortLevels: efforts},
	})
	if _, err := fixture.app.settings.Update(map[string]any{"agentProfiles": []any{
		map[string]any{"name": "Opus", "useFor": "Implementation.", "provider": "claude", "model": "claude-opus", "effort": "medium"},
	}}); err != nil {
		t.Fatal(err)
	}
	ctx := transport.WithCallerScope(context.Background(), interactiveScope(fixture, "caller-thread"))

	if _, err := fixture.app.workflowAgentStartRun(ctx, WorkflowAgentStartInput{
		WorkflowID: "tool-flow", Goal: "unknown target", Profiles: map[string]string{"reviewer": "Opus"},
	}); err == nil || !strings.Contains(err.Error(), `has no phase "reviewer"`) {
		t.Fatalf("an unknown target = %v", err)
	}
	requireNoRuns(t, fixture)

	started, err := fixture.app.workflowAgentStartRun(ctx, WorkflowAgentStartInput{
		WorkflowID: "tool-flow", Goal: "with a profile", Profiles: map[string]string{"review": "opus"},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := waitForWorkflowItem(t, fixture.app, started.ItemID, engine.StateNeedsHuman, engine.ReasonSetupFailed)
	if want := `{"review":{"provider":"claude","model":"claude-opus-4-7","effort":"medium"}}`; string(item.ModelOverrides) != want {
		t.Fatalf("persisted overrides = %s, want %s", item.ModelOverrides, want)
	}
	review := frozenPhase(t, fixture, item.ID, "review")
	if review.Provider != "claude" || review.Model != "claude-opus-4-7" || review.Effort != "medium" || review.Access != def.AccessReadOnly {
		t.Fatalf("frozen review = %s/%s/%s access %q", review.Provider, review.Model, review.Effort, review.Access)
	}
}
