package memory

import (
	"fmt"
	"strings"
	"testing"
)

// A part generated from several places (an assistant's list of projects,
// the maintenance warnings) has no one place on disk a notice could name,
// so over the budget it is cut at a line under it, with a notice that it
// was cut.
func TestOverBudgetCutsAGeneratedPartAtALine(t *testing.T) {
	t.Parallel()
	s := &Session{plan: Plan{Home: "/home/assistant", User: "/memory/user", Records: "/records"}}
	var b strings.Builder
	b.WriteString("## Agent Overflow memory, part 3 of 5\n\n")
	for i := 0; b.Len() < 5000; i++ {
		fmt.Fprintf(&b, "- line %04d\n", i)
	}
	rendered := b.String()
	for _, part := range []Part{PartProject, PartWarnings} {
		text := s.overBudget(&delivery{}, part, rendered, 1000)
		cut := strings.Index(text, "\n[This part is ")
		if len(text) > 1000 || cut < 0 || !strings.HasSuffix(text, Ending) || !strings.Contains(text, "so it is cut here.]") {
			t.Fatalf("%s: %d bytes:\n%s", part, len(text), text)
		}
		if kept := text[:cut]; !strings.HasPrefix(rendered, kept+"\n") || len(kept) < 850 {
			t.Fatalf("%s: kept %d bytes, not the part's start up to a line", part, len(kept))
		}
	}
}
