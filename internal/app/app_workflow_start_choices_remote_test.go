package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/claudecatalog"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

// choicesPair is a paired computer whose Claude lists Opus 4.8 while this
// computer's lists only Opus 4.7, and a roster whose "Opus" profile names
// the family, so where a profile resolves shows in the model it picks. Not
// parallel: the probe catalog is process-wide.
func choicesPair(t *testing.T) *reachPair {
	t.Helper()
	return choicesPairServedBy(t, func(t *testing.T, app *App) *pairedBackend { return servePairedApp(t, app) })
}

// choicesPairServedBy is choicesPair with the paired computer's listener
// built by the caller, as newReachPairServedBy takes it.
func choicesPairServedBy(t *testing.T, serve func(*testing.T, *App) *pairedBackend) *reachPair {
	t.Helper()
	remotetest.Require(t)
	pair := newReachPairServedBy(t, serve)
	installMockClaudeTurns(t, pair.dest, [][]string{{mockClaudeInitLine}})
	installMockClaudeTurns(t, pair.source, [][]string{{mockClaudeInitLine}})
	listing := func(model string) []claude.WireModel {
		efforts := []string{"low", "medium", "high"}
		return []claude.WireModel{
			{Value: "default", ResolvedModel: model, SupportsEffort: true, SupportedEffortLevels: efforts},
			{Value: "opus", ResolvedModel: model, SupportsEffort: true, SupportedEffortLevels: efforts},
		}
	}
	seedClaudeWire(t, pair.dest, listing("claude-opus-4-8"))
	here := claudecatalog.ModelCapture{}
	here.Capture(listing("claude-opus-4-7"), nil)
	here.Store(pair.source.claudeProbeModelKey())
	if _, err := pair.source.settings.Update(map[string]any{"agentProfiles": []any{
		map[string]any{"name": "Opus", "useFor": "Implementation.", "provider": "claude", "model": "claude-opus", "effort": "high"},
	}}); err != nil {
		t.Fatal(err)
	}
	return pair
}

func choicesTurns() def.Workflow {
	return def.Workflow{ID: "turns", Phases: []def.Phase{
		{ID: "plan", Driver: def.DriverAgent, Provider: "claude", Model: "claude-opus-4-7", Prompt: "plan.md"},
		{ID: "check", Driver: def.DriverTool, Check: "verify"},
	}}
}

// A run_start computer resolves by exact ID or by name in any case, as
// thread_spawn's computer_id does, and this computer's own ID is this
// computer. A name or ID no pairing has is refused.
func TestRunStartComputerResolvesAPairedComputerByIDOrName(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	pair := newReachPair(t)
	self, _ := pair.source.backendIdentity()
	selfName := pair.source.backendDisplayName()
	if selfName == "" {
		t.Fatal("this computer has no name to resolve by")
	}
	// Both fixture computers run on one host and call themselves by its
	// name, so the name names two computers until the pairing is renamed.
	if _, err := pair.source.resolveWorkflowStartComputer(t.Context(), selfName); err == nil || !strings.Contains(err.Error(), "matches 2 computers") {
		t.Fatalf("a name two computers share = %v, want an ambiguity refusal", err)
	}
	const name = "Build Box"
	if err := pair.manager.Rename(pair.computer, name); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{
		"": "", "local": "", "Local": "", self: "", selfName: "",
		pair.computer: pair.computer, name: pair.computer, strings.ToUpper(name): pair.computer,
	} {
		got, err := pair.source.resolveWorkflowStartComputer(t.Context(), ref)
		if err != nil || got != want {
			t.Fatalf("computer %q = %q, %v; want %q", ref, got, err, want)
		}
	}
	for _, ref := range []string{"not-a-computer", placedComputer} {
		if _, err := pair.source.resolveWorkflowStartComputer(t.Context(), ref); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("computer %q = %v, want a refusal listing %q", ref, err, name)
		}
	}
}

// A profile resolves against the catalog of the computer each turn runs on:
// the run's placement, a phase's own computer: over the run's, and this
// computer otherwise. An unreachable computer refuses rather than resolving
// against this one.
func TestRunStartProfilesResolveOnTheComputerTheTurnRunsOn(t *testing.T) {
	pair := choicesPair(t)
	resolve := func(workflow def.Workflow, runComputer string, profiles map[string]string) (map[string]def.ModelOverride, error) {
		choices, err := pair.source.chooseWorkflowProfiles(t.Context(), workflow, profiles)
		if err != nil {
			return nil, err
		}
		return pair.source.resolveWorkflowProfiles(t.Context(), pair.caller.ID, runComputer, choices)
	}
	requireModel := func(what string, overrides map[string]def.ModelOverride, err error, model string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := overrides["plan"]; got.Provider != "claude" || got.Model != model || got.Effort != "high" {
			t.Fatalf("%s: plan runs %+v, want claude/%s/high", what, got, model)
		}
	}

	overrides, err := resolve(choicesTurns(), "", map[string]string{"plan": "opus"})
	requireModel("a run here", overrides, err, "claude-opus-4-7")
	overrides, err = resolve(choicesTurns(), pair.computer, map[string]string{"plan": "OPUS"})
	requireModel("a run placed there", overrides, err, "claude-opus-4-8")
	placed := choicesTurns()
	placed.Phases[0].Computer = pair.computer
	overrides, err = resolve(placed, "", map[string]string{"plan": "Opus"})
	requireModel("a phase placed there in a run here", overrides, err, "claude-opus-4-8")

	if _, err := resolve(choicesTurns(), "", map[string]string{"plan": "Sonnet"}); err == nil || !strings.Contains(err.Error(), "the profiles are Opus") {
		t.Fatalf("an unknown profile = %v, want a refusal listing the roster", err)
	}
	if _, err := resolve(choicesTurns(), "", map[string]string{"check": "Opus"}); err == nil || !strings.Contains(err.Error(), "runs no agent turn") {
		t.Fatalf("a tool phase target = %v, want a refusal", err)
	}

	shutdownReachDestination(t, pair)
	overrides, err = resolve(choicesTurns(), pair.computer, map[string]string{"plan": "Opus"})
	if err == nil || overrides != nil {
		t.Fatalf("a profile for an unreachable computer = %+v, %v; want a refusal and no overrides", overrides, err)
	}
	if _, message, _ := errorsx.PublicDetails(err); !strings.Contains(message, `profiles["plan"]`) || !strings.Contains(message, pair.computer) {
		t.Fatalf("the refusal %q does not name the target and the computer", message)
	}
}

// A phase that replays a start whose profile resolved on a paired computer
// finds the run it started while that computer is offline: the start's
// identity needs nothing from it. Not parallel: the probe catalog is
// process-wide.
func TestAPhaseReplayFindsItsRunWhileThePairedComputerIsOffline(t *testing.T) {
	pair := choicesPair(t)
	fixture := placedReviewFixture(t, pair)

	scope := phaseScope(fixture, "caller-item", def.GrantStartRun)
	scope.ThreadID = pair.caller.ID
	ctx := transport.WithCallerScope(context.Background(), scope)
	input := WorkflowAgentStartInput{WorkflowID: "tool-flow", Goal: "placed review", Profiles: map[string]string{"review": "Opus"}}
	first, err := pair.source.workflowAgentStartRun(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	item := waitForWorkflowItem(t, pair.source, first.ItemID, engine.StateNeedsHuman, engine.ReasonSetupFailed)
	if !strings.Contains(string(item.ModelOverrides), `"claude-opus-4-8"`) {
		t.Fatalf("the placed turn's profile resolved to %s, want the paired computer's claude-opus-4-8", item.ModelOverrides)
	}

	shutdownReachDestination(t, pair)
	replay, err := pair.source.workflowAgentStartRun(ctx, input)
	if err != nil {
		t.Fatalf("a replay while the paired computer is offline failed: %v", err)
	}
	if !replay.Skipped || replay.ItemID != first.ItemID {
		t.Fatalf("replay = %+v, want the first run %s skipped", replay, first.ItemID)
	}
	// A start that is new still needs that computer's catalog, and says so.
	input.Goal = "another placed review"
	if _, err := pair.source.workflowAgentStartRun(ctx, input); err == nil {
		t.Fatal("a new start resolved a profile on a computer that is offline")
	}
}

// A Stop of the calling thread does not wait for a profile resolving on a
// slow paired computer, and the start that was waiting starts nothing once
// that computer answers: its session ended. Not parallel: the probe catalog
// is process-wide.
func TestAStopDoesNotWaitForAProfileResolvingOnASlowComputer(t *testing.T) {
	var faults *peerFaults
	pair := choicesPairServedBy(t, func(t *testing.T, app *App) *pairedBackend {
		wire, served := serveFaultyApp(t, app)
		faults = served
		return wire
	})
	fixture := placedReviewFixture(t, pair)
	if err := pair.source.startSessionTakingLock(context.Background(), pair.caller.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	live, ok := pair.source.sessionManager().get(pair.caller.ID)
	if !ok {
		t.Fatal("the caller has no session")
	}
	gate := newPeerGate()
	faults.queryGate.Store(gate)
	released := false
	release := func() {
		if !released {
			released = true
			close(gate.release)
		}
	}
	t.Cleanup(release)

	scope := interactiveScope(fixture, pair.caller.ID)
	scope.Session = live.Token
	started := make(chan error, 1)
	go func() {
		_, err := pair.source.workflowAgentStartRun(transport.WithCallerScope(context.Background(), scope),
			WorkflowAgentStartInput{WorkflowID: "tool-flow", Goal: "slow profile", Profiles: map[string]string{"review": "Opus"}})
		started <- err
	}()
	awaitClosed(t, gate.held, "the profile's catalog read reaching the paired computer")

	stopped := make(chan struct{})
	go func() {
		var stop ThreadAgentStop
		pair.source.restThreadHere(context.Background(), pair.caller.ID, userRestStop(), map[string]bool{}, &stop)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		release()
		t.Fatal("the Stop waited for a catalog read on another computer")
	}
	release()
	select {
	case err := <-started:
		if err == nil {
			t.Fatal("the start waiting on the catalog read started a run after its session ended")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the start never returned after the paired computer answered")
	}
	if runs, err := pair.source.store.ListWorkItems(store.WorkItemListFilter{}); err != nil || len(runs) != 0 {
		t.Fatalf("runs after the stopped start = %d, %v; want none", len(runs), err)
	}
}

// placedReviewFixture installs, on the pair's calling computer, the choices
// workflow with its review turn placed on the paired computer, a check
// binding that parks the run at its first phase, and a started engine.
func placedReviewFixture(t *testing.T, pair *reachPair) *toolWorkflowFixture {
	t.Helper()
	configRoot := t.TempDir()
	dir := filepath.Join(configRoot, "workflows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	placed := strings.Replace(choicesWorkflow(false), "    access: read-only", "    access: read-only\n    computer: "+pair.computer, 1)
	if err := os.WriteFile(filepath.Join(dir, "tool-flow.yaml"), []byte("id: tool-flow\nname: Tool flow\nphases:"+placed+"\ncleanup: manual\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := &toolWorkflowFixture{
		app: pair.source, configRoot: configRoot,
		project: mustReloadProject(t, pair.source.store, testutil.EnsureProject(t, pair.source.store, t.TempDir()).ID),
	}
	writeReviewPrompt(t, fixture, "Review the change.")
	fixture.writeProfile(t, map[string][]string{"verify": {filepath.Join(t.TempDir(), "missing-check")}}, nil, "")
	return fixture
}
