package def

import "fmt"

type workflowGraph struct {
	forward    [][]int
	reachable  []bool
	dominators []map[int]bool
}

func buildGraph(workflow Workflow, phaseIndex map[string]int, findings *[]Finding) workflowGraph {
	forward := make([][]int, len(workflow.Phases))
	addTarget := func(from int, routeIndex int, target string, kind string) {
		if target == "done" || target == "failed" || target == "" {
			return
		}
		to, ok := phaseIndex[target]
		if !ok {
			element := fmt.Sprintf("workflow %q phase %q route %d", workflow.ID, workflow.Phases[from].ID, routeIndex)
			*findings = append(*findings, finding("gate.target", element, fmt.Sprintf("%s target %q does not exist", kind, target)))
			return
		}
		forward[from] = append(forward[from], to)
	}
	for i, phase := range workflow.Phases {
		terminalRouteSeen := false
		for routeIndex, route := range phase.Gate.Routes {
			element := fmt.Sprintf("workflow %q phase %q route %d", workflow.ID, phase.ID, routeIndex)
			if terminalRouteSeen {
				*findings = append(*findings, finding("gate.route-order", element, "route is unreachable after an unconditional non-loop route"))
			}
			kinds := 0
			if route.To != "" {
				kinds++
			}
			if route.Loop != "" {
				kinds++
			}
			if route.Park != "" {
				kinds++
			}
			if route.Human != nil {
				kinds++
			}
			if kinds != 1 {
				*findings = append(*findings, finding("gate.route-kind", element, "route must declare exactly one of to, loop, park, or human"))
			}
			if route.Loop == "" && (!route.Max.IsZero() || len(route.Feedback) != 0) {
				*findings = append(*findings, finding("gate.route-fields", element, "max and feedback are valid only on loop routes"))
			}
			if route.Notify && (route.Human != nil || route.Park != "") {
				*findings = append(*findings, finding("gate.notify", element,
					"notify is not valid on a human or park route: parking already wakes the bound thread, and this would promise a second wake for the one event"))
			}
			*findings = append(*findings, loopRouteKnobFindings(workflow, phaseIndex, route, element)...)
			addTarget(i, routeIndex, route.To, "forward")
			if route.Human != nil {
				if route.Human.Approve == "" {
					*findings = append(*findings, finding("gate.human", element, "human route requires a non-empty approve target"))
				}
				addTarget(i, routeIndex, route.Human.Approve, "human approve")
				if route.Human.Reject == nil {
					*findings = append(*findings, finding("gate.human", element, "human route requires reject loop"))
				}
			}
			if route.Loop != "" {
				*findings = append(*findings, loopBoundShapeFindings(route.Max, element, fmt.Sprintf("loop to %q", route.Loop))...)
				if _, ok := phaseIndex[route.Loop]; !ok {
					*findings = append(*findings, finding("gate.target", element, fmt.Sprintf("loop target %q does not exist", route.Loop)))
				}
			}
			if route.Human != nil && route.Human.Reject != nil {
				reject := route.Human.Reject
				*findings = append(*findings, loopBoundShapeFindings(reject.Max, element, fmt.Sprintf("human reject loop to %q", reject.Loop))...)
				if _, ok := phaseIndex[reject.Loop]; !ok {
					*findings = append(*findings, finding("gate.target", element, fmt.Sprintf("human reject loop target %q does not exist", reject.Loop)))
				}
			}
			if route.When == nil && route.Loop == "" {
				terminalRouteSeen = true
			}
		}
	}
	reachable := make([]bool, len(workflow.Phases))
	if len(workflow.Phases) > 0 {
		walk(0, forward, reachable)
	}
	for i, phase := range workflow.Phases {
		if !reachable[i] {
			*findings = append(*findings, finding("graph.unreachable", fmt.Sprintf("workflow %q phase %q", workflow.ID, phase.ID), "phase is unreachable from the first phase"))
		}
	}
	dominators := computeDominators(forward, reachable)
	for i, phase := range workflow.Phases {
		for routeIndex, route := range phase.Gate.Routes {
			if route.To != "" {
				validateUnboundedCycle(workflow, phaseIndex, forward, i, routeIndex, route.To, findings)
			}
			if route.Human != nil {
				validateUnboundedCycle(workflow, phaseIndex, forward, i, routeIndex, route.Human.Approve, findings)
			}
			if route.Loop != "" {
				validateLoopAncestor(workflow, phaseIndex, dominators, i, routeIndex, route.Loop, strictAncestor, findings)
			}
			if route.Human != nil && route.Human.Reject != nil {
				validateLoopAncestor(workflow, phaseIndex, dominators, i, routeIndex, route.Human.Reject.Loop, ancestorOrSelf, findings)
			}
		}
	}
	return workflowGraph{forward: forward, reachable: reachable, dominators: dominators}
}

// loopRouteKnobFindings checks the two per-round knobs a loop route may carry:
// `session:` (continue the target phase's own session instead of starting a
// cold one) and `prompt:` (render a different body for the one attempt this
// route creates).
//
// Both are refused as route-level fields outside a `loop:` route: a forward or
// park route enters a phase from outside its cycle, where there is no previous
// round to continue, and a `human:` route's approve does the same. A human
// route's reject is a loop edge and declares `session:` on the reject itself;
// it takes no `prompt:`, because the operator's note is that round's narrower
// question. Refused rather than ignored, because a knob that silently does
// nothing is one the author only discovers by watching a run behave as though
// it were absent.
//
// Both additionally require a target that runs ONE session of its own
// (Phase.RunsOwnSession); describeSessionlessPhase names which shape it is not.
func loopRouteKnobFindings(workflow Workflow, phaseIndex map[string]int, route Route, element string) []Finding {
	var findings []Finding
	if route.Loop == "" {
		if route.Session != "" {
			findings = append(findings, finding("gate.session", element,
				"session is valid only on a loop route or under a human route's reject: every other edge enters a phase from outside its cycle, where there is no previous round of that phase to continue"))
		}
		if route.Prompt != "" {
			findings = append(findings, finding("gate.prompt", element,
				"prompt is valid only on a loop route: it overrides the body of the phase a round re-enters, and every other route enters a phase for the first time this cycle"))
		}
		if route.Human != nil && route.Human.Reject != nil {
			findings = append(findings, loopSessionFindings(workflow, phaseIndex, route.Human.Reject.Loop, route.Human.Reject.Session, element)...)
		}
		return findings
	}
	findings = append(findings, loopSessionFindings(workflow, phaseIndex, route.Loop, route.Session, element)...)
	if target, ok := sessionlessTarget(workflow, phaseIndex, route.Loop); ok && route.Prompt != "" {
		findings = append(findings, finding("gate.prompt", element,
			fmt.Sprintf("prompt overrides the body of the phase this loop re-enters, and phase %q %s", target.ID, describeSessionlessPhase(target))))
	}
	return findings
}

// loopSessionFindings checks one loop edge's `session:` mode: a closed
// vocabulary, and `continue` only into a target that runs one session of its
// own.
func loopSessionFindings(workflow Workflow, phaseIndex map[string]int, loop string, session RouteSession, element string) []Finding {
	switch session {
	case "", SessionFresh:
		return nil
	case SessionContinue:
	default:
		return []Finding{finding("gate.session", element,
			fmt.Sprintf("session must be %q or %q", SessionFresh, SessionContinue))}
	}
	target, ok := sessionlessTarget(workflow, phaseIndex, loop)
	if !ok {
		return nil
	}
	return []Finding{finding("gate.session", element,
		fmt.Sprintf("session: continue needs a loop target that runs one session of its own; phase %q %s", target.ID, describeSessionlessPhase(target)))}
}

// sessionlessTarget resolves a loop target that runs no session of its own. A
// target that does not exist reports false: `gate.target` already says so, and
// blaming a knob for it would report one mistake twice.
func sessionlessTarget(workflow Workflow, phaseIndex map[string]int, loop string) (Phase, bool) {
	index, ok := phaseIndex[loop]
	if !ok || workflow.Phases[index].RunsOwnSession() {
		return Phase{}, false
	}
	return workflow.Phases[index], true
}

// describeSessionlessPhase completes the sentence "phase %q …" for a target
// neither knob can address, naming which of the three shapes it is so the author
// is not left to work out why.
func describeSessionlessPhase(phase Phase) string {
	switch {
	case phase.IsCall():
		return "delegates to a child workflow and runs no prompt or session of its own"
	case phase.EffectiveShape() == ShapeFanOut:
		return "is a fan-out: its units and its join each carry their own prompt and their own session"
	default:
		return "runs a command rather than a model turn"
	}
}

// gateNotifyReports is the informational half of the `notify:` decoration: a
// route to `done` or `failed` ends the run, and a resting run already wakes its
// bound thread with the fuller message, so the decoration adds nothing there.
//
// It is a Report rather than a Finding because the definition is not wrong —
// the same `to:` route shape carries the decoration legitimately one line
// above — and it is not silence because a declaration nothing acts on is the
// kind of dead line an author only discovers by watching for a wake that never
// arrives.
func gateNotifyReports(workflow Workflow) []Finding {
	var reports []Finding
	for _, phase := range workflow.Phases {
		for routeIndex, route := range phase.Gate.Routes {
			if !route.Notify || (route.To != "done" && route.To != "failed") {
				continue
			}
			reports = append(reports, finding("gate.notify-terminal",
				fmt.Sprintf("workflow %q phase %q route %d", workflow.ID, phase.ID, routeIndex),
				fmt.Sprintf("notify does nothing on a route to %q: the run rests there and its resting wake already reports it", route.To)))
		}
	}
	return reports
}

func validateUnboundedCycle(workflow Workflow, phaseIndex map[string]int, edges [][]int, from, routeIndex int, target string, findings *[]Finding) {
	to, ok := phaseIndex[target]
	if !ok {
		return
	}
	seen := make([]bool, len(edges))
	walk(to, edges, seen)
	if seen[from] {
		element := fmt.Sprintf("workflow %q phase %q route %d", workflow.ID, workflow.Phases[from].ID, routeIndex)
		*findings = append(*findings, finding("gate.unbounded-cycle", element, fmt.Sprintf("forward target %q creates a cycle; use a bounded loop route", target)))
	}
}

// loopTargetRule is the dominance a loop edge's target must have over the
// phase whose gate declares it. Every loop-edge site names its rule.
type loopTargetRule int

const (
	// strictAncestor is the rule for an autonomous `loop:` route. Its target
	// must dominate the source and be a different phase: a gate that re-runs
	// its own phase on its own verdict is a blind self-retry with no
	// independent judge between rounds.
	strictAncestor loopTargetRule = iota + 1
	// ancestorOrSelf is the rule for a `human:` route's reject. The operator is
	// the independent judge, so re-entering the gate's own phase for a revision
	// round is legal, and saves a phase that exists only to host the gate.
	ancestorOrSelf
)

// validateLoopAncestor enforces rule on one loop edge. Both rules keep the
// bound meaningful: every way back into the target is a counted loop edge
// (forward cycles are `gate.unbounded-cycle`), which is what loopCounts in the
// engine relies on to attribute traversals to one entry of the target.
func validateLoopAncestor(workflow Workflow, phaseIndex map[string]int, dominators []map[int]bool, from, routeIndex int, target string, rule loopTargetRule, findings *[]Finding) {
	to, ok := phaseIndex[target]
	if !ok {
		return
	}
	if rule == ancestorOrSelf && to == from {
		return
	}
	if to != from && from < len(dominators) && dominators[from][to] {
		return
	}
	element := fmt.Sprintf("workflow %q phase %q route %d", workflow.ID, workflow.Phases[from].ID, routeIndex)
	message := fmt.Sprintf("loop target %q is not a strict ancestor", target)
	if rule == ancestorOrSelf {
		message = fmt.Sprintf("human reject loop target %q is neither this phase nor an ancestor of it", target)
	}
	*findings = append(*findings, finding("gate.loop-ancestor", element, message))
}

func walk(node int, edges [][]int, seen []bool) {
	if seen[node] {
		return
	}
	seen[node] = true
	for _, next := range edges[node] {
		walk(next, edges, seen)
	}
}

func computeDominators(edges [][]int, reachable []bool) []map[int]bool {
	n := len(edges)
	preds := make([][]int, n)
	for from, targets := range edges {
		for _, to := range targets {
			preds[to] = append(preds[to], from)
		}
	}
	dom := make([]map[int]bool, n)
	for node := 0; node < n; node++ {
		dom[node] = map[int]bool{}
		if node == 0 {
			dom[node][0] = true
			continue
		}
		if reachable[node] {
			for candidate := 0; candidate < n; candidate++ {
				if reachable[candidate] {
					dom[node][candidate] = true
				}
			}
		}
	}
	changed := true
	for changed {
		changed = false
		for node := 1; node < n; node++ {
			if !reachable[node] {
				continue
			}
			next := map[int]bool{node: true}
			reachablePreds := make([]int, 0, len(preds[node]))
			for _, pred := range preds[node] {
				if reachable[pred] {
					reachablePreds = append(reachablePreds, pred)
				}
			}
			if len(reachablePreds) > 0 {
				for candidate := range dom[reachablePreds[0]] {
					inAll := true
					for _, pred := range reachablePreds[1:] {
						if !dom[pred][candidate] {
							inAll = false
							break
						}
					}
					if inAll {
						next[candidate] = true
					}
				}
			}
			if !sameSet(dom[node], next) {
				dom[node] = next
				changed = true
			}
		}
	}
	return dom
}

func sameSet(a, b map[int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if !b[key] {
			return false
		}
	}
	return true
}
