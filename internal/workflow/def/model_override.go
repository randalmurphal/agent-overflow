package def

import (
	"fmt"
	"sort"
	"strings"
)

// Model overrides: a run start's replacement of the provider, model and
// effort of individual agent turns, chosen by the starter and resolved by
// the application before the run exists. They are applied to the loaded
// definition before validation, so the run validates and freezes the turns
// it will actually run, and they are reapplied whenever the run re-reads its
// definition from disk.
//
// An override changes those three fields and nothing else. Access, grants,
// capabilities, mcp servers, prompts and placement stay as the definition
// declares them, so a starter can choose which model runs a turn but never
// what that turn may do or where it runs.

// ModelOverride is the provider, exact model and effort one agent turn runs
// with instead of its declared ones. Effort is empty for a model with no
// effort setting.
type ModelOverride struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
}

// Override target suffixes. A target is `<phase>` for a single-shape agent
// phase, `<phase>/<unit>` for a static fan-out unit, and the two reserved
// suffixes below for a dynamic fan-out's template and any fan-out's join.
const (
	OverrideTemplateSuffix = "unit"
	OverrideJoinSuffix     = "join"
)

// OverrideTarget locates the agent turn a target names: the phase holding
// it, and the unit (nil for a single-shape phase). It refuses a target that
// names nothing, names something ambiguously, or names an element that runs
// no agent turn of its own (a tool phase, a command unit or join, a call
// phase or call unit).
func OverrideTarget(workflow Workflow, target string) (Phase, *Unit, error) {
	if target == "" || target != strings.TrimSpace(target) {
		return Phase{}, nil, fmt.Errorf("target %q must be a phase id, or a phase id and a unit id joined by /", target)
	}
	phaseID, unitID, nested := strings.Cut(target, "/")
	if strings.Contains(unitID, "/") || (nested && unitID == "") || phaseID == "" {
		return Phase{}, nil, fmt.Errorf("target %q must be a phase id, or a phase id and a unit id joined by /", target)
	}
	index := -1
	for i, phase := range workflow.Phases {
		if phase.ID == phaseID {
			index = i
			break
		}
	}
	if index < 0 {
		return Phase{}, nil, fmt.Errorf("target %q: workflow %q has no phase %q; its phases are %s",
			target, workflow.ID, phaseID, strings.Join(phaseIDs(workflow), ", "))
	}
	phase := workflow.Phases[index]
	if !nested {
		switch {
		case phase.IsCall():
			return Phase{}, nil, fmt.Errorf("target %q is a call phase, which runs no turn of its own; the called workflow's phases choose their models", target)
		case phase.EffectiveShape() == ShapeFanOut:
			return Phase{}, nil, fmt.Errorf("target %q is a fan-out phase; name one of its elements: %s", target, strings.Join(fanOutTargets(phase), ", "))
		case phase.Driver != DriverAgent:
			return Phase{}, nil, fmt.Errorf("target %q is a %s phase, which runs no agent turn", target, phase.Driver)
		}
		return phase, nil, nil
	}
	if phase.EffectiveShape() != ShapeFanOut {
		return Phase{}, nil, fmt.Errorf("target %q: phase %q is not a fan-out phase, so name it alone", target, phaseID)
	}
	unit, err := fanOutOverrideUnit(phase, target, unitID)
	if err != nil {
		return Phase{}, nil, err
	}
	switch driver, runsWork := unit.EffectiveDriver(); {
	case !runsWork:
		return Phase{}, nil, fmt.Errorf("target %q is a call unit, which runs no turn of its own; the called workflow's phases choose their models", target)
	case driver != DriverAgent:
		return Phase{}, nil, fmt.Errorf("target %q runs a command, not an agent turn", target)
	}
	return phase, unit, nil
}

// fanOutOverrideUnit resolves the unit part of a fan-out target. A static
// unit whose id is a reserved suffix the phase also uses is ambiguous and
// refused rather than resolved by precedence.
func fanOutOverrideUnit(phase Phase, target, unitID string) (*Unit, error) {
	if unitID == OverrideJoinSuffix {
		if phase.Join == nil {
			return nil, fmt.Errorf("target %q: phase %q declares no join", target, phase.ID)
		}
		if !phase.DynamicFanOut() {
			for _, unit := range phase.FanOut {
				if unit.ID == OverrideJoinSuffix {
					return nil, fmt.Errorf("target %q is ambiguous: phase %q has both a join and a unit with id %q", target, phase.ID, OverrideJoinSuffix)
				}
			}
		}
		join := *phase.Join
		return &join, nil
	}
	if phase.DynamicFanOut() {
		if unitID != OverrideTemplateSuffix || phase.Unit == nil {
			return nil, fmt.Errorf("target %q: phase %q stamps its units from one template; name it %q", target, phase.ID, phase.ID+"/"+OverrideTemplateSuffix)
		}
		template := *phase.Unit
		return &template, nil
	}
	for _, unit := range phase.FanOut {
		if unit.ID == unitID {
			return &unit, nil
		}
	}
	return nil, fmt.Errorf("target %q: phase %q has no unit %q; its targets are %s", target, phase.ID, unitID, strings.Join(fanOutTargets(phase), ", "))
}

// fanOutTargets lists the targets a fan-out phase offers, in declaration
// order, for a refusal to name.
func fanOutTargets(phase Phase) []string {
	var out []string
	if phase.DynamicFanOut() {
		out = append(out, phase.ID+"/"+OverrideTemplateSuffix)
	} else {
		for _, unit := range phase.FanOut {
			out = append(out, phase.ID+"/"+unit.ID)
		}
	}
	if phase.Join != nil {
		out = append(out, phase.ID+"/"+OverrideJoinSuffix)
	}
	return out
}

func phaseIDs(workflow Workflow) []string {
	ids := make([]string, 0, len(workflow.Phases))
	for _, phase := range workflow.Phases {
		ids = append(ids, phase.ID)
	}
	return ids
}

// ApplyModelOverrides returns workflow with each target's provider, model
// and effort replaced. The input is not mutated: every phase an override
// touches, and the unit slice or pointer inside it, is copied first. A
// target OverrideTarget refuses, or an override missing its provider or
// model, fails the whole application so no run starts on a partial set.
func ApplyModelOverrides(workflow Workflow, overrides map[string]ModelOverride) (Workflow, error) {
	if len(overrides) == 0 {
		return workflow, nil
	}
	targets := make([]string, 0, len(overrides))
	for target := range overrides {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	out := workflow
	out.Phases = append([]Phase(nil), workflow.Phases...)
	for _, target := range targets {
		override := overrides[target]
		if strings.TrimSpace(override.Provider) == "" || strings.TrimSpace(override.Model) == "" {
			return Workflow{}, fmt.Errorf("model override for %q names no provider or model", target)
		}
		if _, _, err := OverrideTarget(out, target); err != nil {
			return Workflow{}, err
		}
		phaseID, unitID, nested := strings.Cut(target, "/")
		index := phaseIndexOf(out, phaseID)
		phase := &out.Phases[index]
		if !nested {
			phase.Provider, phase.Model, phase.Effort = override.Provider, override.Model, override.Effort
			continue
		}
		switch {
		case unitID == OverrideJoinSuffix:
			join := *phase.Join
			join.Provider, join.Model, join.Effort = override.Provider, override.Model, override.Effort
			phase.Join = &join
		case phase.DynamicFanOut():
			template := *phase.Unit
			template.Provider, template.Model, template.Effort = override.Provider, override.Model, override.Effort
			phase.Unit = &template
		default:
			units := append([]Unit(nil), phase.FanOut...)
			for i := range units {
				if units[i].ID == unitID {
					units[i].Provider, units[i].Model, units[i].Effort = override.Provider, override.Model, override.Effort
				}
			}
			phase.FanOut = units
		}
	}
	return out, nil
}

func phaseIndexOf(workflow Workflow, phaseID string) int {
	for i, phase := range workflow.Phases {
		if phase.ID == phaseID {
			return i
		}
	}
	return -1
}
