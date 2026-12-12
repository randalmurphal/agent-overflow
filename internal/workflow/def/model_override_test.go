package def

import (
	"reflect"
	"strings"
	"testing"
)

// overrideWorkflow holds one of every element kind a target can name: a
// single agent phase, a tool phase, a call phase, a static fan-out with an
// agent unit, a command unit, a call unit and a join, and a dynamic fan-out
// with its template and join.
func overrideWorkflow() Workflow {
	dynamic := dynamicFanOutWorkflow()
	static := staticFanOutWorkflow().Phases[1]
	static.ID = "lanes"
	static.FanOut = append(static.FanOut,
		Unit{ID: "lint", Command: "report"},
		Unit{ID: "audit", Call: "child-audit"},
	)
	return Workflow{
		ID: "overrides", Name: "Overrides",
		Phases: []Phase{
			dynamic.Phases[0],
			checkPhase("verify", nil, Route{To: "port"}),
			callPhase("delegate", "child-audit", nil, Route{To: "done"}),
			dynamic.Phases[1],
			static,
		},
	}
}

func TestOverrideTargetNamesOnlyAgentTurns(t *testing.T) {
	workflow := overrideWorkflow()
	accepted := map[string]string{
		"plan":        "plan",
		"port/unit":   "port-section",
		"port/join":   "merge",
		"lanes/alpha": "alpha",
		"lanes/beta":  "beta",
		"lanes/join":  "merge",
	}
	for target, unitID := range accepted {
		t.Run(target, func(t *testing.T) {
			phase, unit, err := OverrideTarget(workflow, target)
			if err != nil {
				t.Fatalf("OverrideTarget(%q): %v", target, err)
			}
			got := phase.ID
			if unit != nil {
				got = unit.ID
			}
			if got != unitID {
				t.Fatalf("OverrideTarget(%q) named %q, want %q", target, got, unitID)
			}
		})
	}
	refused := map[string]string{
		"":              "must be a phase id",
		" plan":         "must be a phase id",
		"plan/":         "must be a phase id",
		"lanes/alpha/x": "must be a phase id",
		"missing":       `has no phase "missing"`,
		"verify":        "runs no agent turn",
		"delegate":      "is a call phase",
		"port":          "is a fan-out phase; name one of its elements: port/unit, port/join",
		"plan/unit":     "is not a fan-out phase",
		"port/section":  `name it "port/unit"`,
		"lanes/unit":    `has no unit "unit"`,
		"lanes/lint":    "runs a command",
		"lanes/audit":   "is a call unit",
	}
	for target, want := range refused {
		t.Run("refuses "+target, func(t *testing.T) {
			_, _, err := OverrideTarget(workflow, target)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("OverrideTarget(%q) = %v, want an error containing %q", target, err, want)
			}
		})
	}
}

func TestOverrideTargetRefusesAJoinTargetAStaticUnitAlsoNames(t *testing.T) {
	workflow := overrideWorkflow()
	lanes := &workflow.Phases[4]
	lanes.FanOut = append(lanes.FanOut, Unit{ID: OverrideJoinSuffix, Provider: "claude", Model: "sonnet", Prompt: "unit.md"})
	if _, _, err := OverrideTarget(workflow, "lanes/join"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("OverrideTarget(lanes/join) = %v, want an ambiguity refusal", err)
	}
}

// An override changes provider, model and effort and nothing else: every
// other field of every phase, unit and join is exactly what was declared,
// so a profile cannot widen access, add grants, swap prompts or move work.
func TestApplyModelOverridesChangesOnlyProviderModelAndEffort(t *testing.T) {
	workflow := overrideWorkflow()
	plan := &workflow.Phases[0]
	plan.Access, plan.Grants = AccessReadOnly, []string{string(GrantIntrospect)}
	plan.Capabilities, plan.MCP, plan.Computer = []string{"web"}, []string{"docs"}, computerA
	port := &workflow.Phases[3]
	port.Unit.Access, port.Unit.Computer = AccessReadOnly, computerB
	before := cloneWorkflow(t, workflow)

	override := ModelOverride{Provider: "codex", Model: "gpt-6.3-astra", Effort: "xhigh"}
	got, err := ApplyModelOverrides(workflow, map[string]ModelOverride{
		"plan": override, "port/unit": override, "port/join": override, "lanes/beta": override,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(workflow, before) {
		t.Fatal("ApplyModelOverrides mutated its input")
	}
	check := func(name string, provider, model, effort *string) {
		t.Helper()
		if *provider != override.Provider || *model != override.Model || *effort != override.Effort {
			t.Fatalf("%s runs %s/%s/%s, want the override", name, *provider, *model, *effort)
		}
		*provider, *model, *effort = "", "", ""
	}
	check("plan", &got.Phases[0].Provider, &got.Phases[0].Model, &got.Phases[0].Effort)
	check("port/unit", &got.Phases[3].Unit.Provider, &got.Phases[3].Unit.Model, &got.Phases[3].Unit.Effort)
	check("port/join", &got.Phases[3].Join.Provider, &got.Phases[3].Join.Model, &got.Phases[3].Join.Effort)
	check("lanes/beta", &got.Phases[4].FanOut[1].Provider, &got.Phases[4].FanOut[1].Model, &got.Phases[4].FanOut[1].Effort)
	// With the three fields cleared on both sides, nothing else may differ.
	clear := func(provider, model, effort *string) { *provider, *model, *effort = "", "", "" }
	clear(&before.Phases[0].Provider, &before.Phases[0].Model, &before.Phases[0].Effort)
	clear(&before.Phases[3].Unit.Provider, &before.Phases[3].Unit.Model, &before.Phases[3].Unit.Effort)
	clear(&before.Phases[3].Join.Provider, &before.Phases[3].Join.Model, &before.Phases[3].Join.Effort)
	clear(&before.Phases[4].FanOut[1].Provider, &before.Phases[4].FanOut[1].Model, &before.Phases[4].FanOut[1].Effort)
	if !reflect.DeepEqual(got, before) {
		t.Fatalf("an override changed more than provider, model and effort:\n got %+v\nwant %+v", got, before)
	}
}

func TestApplyModelOverridesRefusesABadSetWhole(t *testing.T) {
	workflow := overrideWorkflow()
	good := ModelOverride{Provider: "codex", Model: "gpt-6.3-astra"}
	for name, overrides := range map[string]map[string]ModelOverride{
		"unknown target": {"plan": good, "missing": good},
		"tool phase":     {"verify": good},
		"no model":       {"plan": {Provider: "codex"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ApplyModelOverrides(workflow, overrides); err == nil {
				t.Fatal("ApplyModelOverrides accepted the set")
			}
		})
	}
	if got, err := ApplyModelOverrides(workflow, nil); err != nil || !reflect.DeepEqual(got, workflow) {
		t.Fatalf("no overrides changed the workflow: %v", err)
	}
}

func cloneWorkflow(t *testing.T, workflow Workflow) Workflow {
	t.Helper()
	clone := workflow
	clone.Phases = append([]Phase(nil), workflow.Phases...)
	for i := range clone.Phases {
		phase := &clone.Phases[i]
		phase.FanOut = append([]Unit(nil), phase.FanOut...)
		phase.Grants = append([]string(nil), phase.Grants...)
		if phase.Unit != nil {
			unit := *phase.Unit
			phase.Unit = &unit
		}
		if phase.Join != nil {
			join := *phase.Join
			phase.Join = &join
		}
	}
	return clone
}

// A run placed on another computer passes that default to every element
// that declares none, including the phases of workflows it calls through
// edges that declare none; a granted one among them refuses the start.
func TestRunPlacementFindingsFollowInheritingCallEdges(t *testing.T) {
	granted := func(id string) Workflow {
		return Workflow{ID: id, Phases: []Phase{{
			ID: "inspect", Driver: DriverAgent, Provider: "codex", Model: "m", Prompt: "p",
			Grants: []string{string(GrantIntrospect)}, Gate: Gate{Routes: []Route{{To: "done"}}},
		}}}
	}
	plain := Workflow{ID: "root", Phases: []Phase{checkPhase("build", nil, Route{To: "done"})}}
	if got := RunPlacementFindings(plain, computerA, nil); len(got) != 0 {
		t.Fatalf("an ungranted run reported %+v", got)
	}
	if got := RunPlacementFindings(granted("root"), "", nil); len(got) != 0 {
		t.Fatalf("a run on this computer reported %+v", got)
	}
	direct := RunPlacementFindings(granted("root"), computerA, nil)
	if len(direct) != 1 || !strings.Contains(direct[0].Message, `phase "inspect" declares grants`) {
		t.Fatalf("a granted phase of the placed run = %+v, want one placement.grants finding", direct)
	}

	middle := Workflow{ID: "middle", Phases: []Phase{callPhase("deeper", "leaf", nil, Route{To: "done"})}}
	root := Workflow{ID: "root", Phases: []Phase{callPhase("delegate", "middle", nil, Route{To: "done"})}}
	calls := callsFor(middle, granted("leaf"))
	nested := RunPlacementFindings(root, computerA, calls)
	if len(nested) != 1 || !strings.Contains(nested[0].Message, `workflow "leaf"`) {
		t.Fatalf("a granted phase two call edges down = %+v, want one finding naming leaf", nested)
	}

	// An edge that names its own computer moves the work there instead; the
	// workflow holding that edge validates it.
	pinned := middle
	pinned.Phases = []Phase{callPhase("deeper", "leaf", nil, Route{To: "done"})}
	pinned.Phases[0].Computer = computerB
	if got := RunPlacementFindings(root, computerA, callsFor(pinned, granted("leaf"))); len(got) != 0 {
		t.Fatalf("an edge with its own computer was followed: %+v", got)
	}

	// A cycle ends.
	loop := Workflow{ID: "root", Phases: []Phase{callPhase("again", "root", nil, Route{To: "done"})}}
	if got := RunPlacementFindings(loop, computerA, callsFor(loop)); len(got) != 0 {
		t.Fatalf("an ungranted cycle reported %+v", got)
	}
}

// A run started on a shared workflow that calls its own ID reaches the
// project workflow shadowing it, which is a different definition: its
// grants are found, not skipped as the workflow already walked.
func TestRunPlacementFindingsTellASharedRootFromTheProjectWorkflowItCalls(t *testing.T) {
	shared := Workflow{ID: "campaign", Phases: []Phase{callPhase("again", "campaign", nil, Route{To: "done"})}}
	project := Workflow{ID: "campaign", Phases: []Phase{{
		ID: "inspect", Driver: DriverAgent, Provider: "codex", Model: "m", Prompt: "p",
		Grants: []string{string(GrantIntrospect)}, Gate: Gate{Routes: []Route{{To: "done"}}},
	}}}
	got := RunPlacementFindings(shared, computerA, callsFor(project))
	if len(got) != 1 || !strings.Contains(got[0].Message, `phase "inspect" declares grants`) {
		t.Fatalf("the shadowing project workflow's grants = %+v, want one finding", got)
	}
}

// A placed call edge refuses a grant in any workflow its child calls on
// with the same default, not only in the child itself.
func TestValidatePlacementFollowsTheCallEdgeThroughGrandchildren(t *testing.T) {
	leaf := auditChild()
	leaf.ID = "leaf-audit"
	leaf.Phases[0] = Phase{
		ID: "inspect", Driver: DriverAgent, Provider: "codex", Model: "test-model", Prompt: "inline prompt",
		Grants: []string{string(GrantIntrospect)}, Outputs: leaf.Phases[0].Outputs,
		Gate: Gate{Routes: []Route{{To: "done"}}},
	}
	child := auditChild()
	child.Outputs = nil
	child.Phases = []Phase{callPhase("deeper", "leaf-audit", map[string]string{"subject": "subject"}, Route{To: "done"})}
	caller := callerOf("child-audit", map[string]string{"subject": "prepare.target"}, nil)
	caller.Phases[1].Computer = computerA
	result := Validate(resolvedFor(caller), nil, callsFor(child, leaf))
	requireFinding(t, result, "placement.grants", `workflow "leaf-audit"`)
}
