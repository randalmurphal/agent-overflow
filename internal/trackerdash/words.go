package trackerdash

import "strings"

// planning is how a board plans, which picks its ranges and the word its
// sentences use: sprints is whether it plans sprints, and cycles whether
// its tracker calls a sprint a cycle (Linear).
type planning struct{ sprints, cycles bool }

func (k Kind) planning() planning { return planning{sprints: k.PlansSprints, cycles: k.Cycles} }

var cycleWords = strings.NewReplacer("Sprints", "Cycles", "Sprint", "Cycle", "sprints", "cycles", "sprint", "cycle")

// say is s, one of this package's own sentences, with "cycle" for
// "sprint" on a board of cycles. s holds no name a tracker or a person
// gave: a cycle named "Sprint 12" keeps its name.
func (p planning) say(s string) string {
	if !p.cycles {
		return s
	}
	return cycleWords.Replace(s)
}

func (p planning) sayAll(s []string) []string {
	if !p.cycles {
		return s
	}
	out := make([]string, len(s))
	for i := range s {
		out[i] = p.say(s[i])
	}
	return out
}
