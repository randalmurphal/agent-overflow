package def

import (
	"fmt"
	"strings"

	"agent-overflow/internal/entityid"
)

// Placement: which paired computer runs an executable element.
//
// `computer:` names a paired computer by its stable backend ID. Omitting it
// keeps the element on the computer that owns the run. A fan-out phase's
// `computer:` is the default for its units and join; a call phase's or call
// unit's is the default for every executable element of the run it calls,
// frozen on the child run when the edge is made. The most specific
// declaration wins: an element's own `computer:` over its fan-out's, and
// either over a default the run inherited from its call edge.
//
// Identity is the ID alone. A nickname can be renamed and an OS or host name
// can be shared, so neither is accepted. Whether the computer is paired,
// reachable and willing is decided when execution reaches the element, never
// at load: a definition is checked in where every computer can read it.

// ValidComputerID reports whether value is a computer ID: the canonical
// lowercase backend UUID a pairing records.
func ValidComputerID(value string) bool { return entityid.Valid(value) }

// EffectiveComputer answers which computer runs an element: unit is the work
// unit or join (nil for a single-shape phase), phase is the phase holding it,
// and inherited is the default its run took from the call edge that created
// it. An empty answer is the run's own computer.
func EffectiveComputer(phase Phase, unit *Unit, inherited string) string {
	if unit != nil && strings.TrimSpace(unit.Computer) != "" {
		return strings.TrimSpace(unit.Computer)
	}
	if strings.TrimSpace(phase.Computer) != "" {
		return strings.TrimSpace(phase.Computer)
	}
	return strings.TrimSpace(inherited)
}

// placementFindings checks one element's `computer:` declaration.
func placementFindings(value, element string) []Finding {
	if value == "" {
		return nil
	}
	if !ValidComputerID(value) {
		return []Finding{finding("placement.computer", element, fmt.Sprintf(
			"computer %q is not a computer ID; name the paired computer by its ID, which Settings → Devices → Computers shows and the thread_options tool lists, never by its name or operating system", value))}
	}
	return nil
}

// phasePlacementFindings checks the phase's own declaration and every unit
// declaration it holds, plus the one placement form that is refused outright:
// grants on an element that runs on another computer. A grant is a credential
// scoped to this computer's run, and the element on the other computer has no
// way to present it here.
func phasePlacementFindings(phase Phase, phaseElement string) []Finding {
	findings := placementFindings(phase.Computer, phaseElement)
	for _, unit := range phase.UnitDefinitions() {
		role := unitRoleStatic
		if phase.DynamicFanOut() {
			role = unitRoleTemplate
		}
		findings = append(findings, placementFindings(unit.Computer, fmt.Sprintf("%s %s %q", phaseElement, role, unit.ID))...)
	}
	if phase.Join != nil {
		findings = append(findings, placementFindings(phase.Join.Computer, phaseElement+" "+unitRoleJoin)...)
	}
	if len(phase.Grants) > 0 && phaseRunsRemotely(phase, "") {
		findings = append(findings, finding("placement.grants", phaseElement,
			"grants are not valid on an element placed on another computer: a grant is scoped to the run on this computer; remove computer: or the grants"))
	}
	return findings
}

// phaseRunsRemotely reports whether any executable element of phase is placed
// on a computer, given the default its run inherited.
func phaseRunsRemotely(phase Phase, inherited string) bool {
	if phase.EffectiveShape() != ShapeFanOut {
		return EffectiveComputer(phase, nil, inherited) != ""
	}
	for _, unit := range phase.UnitDefinitions() {
		if !unit.IsCall() && EffectiveComputer(phase, &unit, inherited) != "" {
			return true
		}
	}
	return phase.Join != nil && EffectiveComputer(phase, phase.Join, inherited) != ""
}

// inheritedPlacementFindings refuses a call edge whose placement would put a
// granted element of the called workflow on another computer. The child's own
// validation cannot see it: the default exists only at the edge.
func inheritedPlacementFindings(child Workflow, computer, element string) []Finding {
	if computer == "" {
		return nil
	}
	var findings []Finding
	for _, phase := range child.Phases {
		if len(phase.Grants) > 0 && phaseRunsRemotely(phase, computer) {
			findings = append(findings, finding("placement.grants", element, fmt.Sprintf(
				"computer: places workflow %q on another computer, and its phase %q declares grants scoped to this computer's run; remove computer: from the call or the grants from the phase",
				child.ID, phase.ID)))
		}
	}
	return findings
}
