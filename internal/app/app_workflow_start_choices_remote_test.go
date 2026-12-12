package app

import (
	"strings"
	"testing"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/claudecatalog"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/workflow/def"
)

// choicesPair is a paired computer whose Claude lists Opus 4.8 while this
// computer's lists only Opus 4.7, and a roster whose "Opus" profile names
// the family, so where a profile resolves shows in the model it picks. Not
// parallel: the probe catalog is process-wide.
func choicesPair(t *testing.T) *reachPair {
	t.Helper()
	remotetest.Require(t)
	pair := newReachPair(t)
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
		return pair.source.resolveWorkflowProfiles(t.Context(), pair.caller.ID, workflow, runComputer, profiles)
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
