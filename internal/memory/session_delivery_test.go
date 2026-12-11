package memory

import (
	"fmt"
	"strings"
	"testing"
)

// An assistant's list of projects, generated from several folders, is cut
// over the budget at a line under it, with a notice that it was cut.
func TestOverBudgetCutsTheProjectListAtALine(t *testing.T) {
	t.Parallel()
	plan := Plan{Home: "/home/assistant", User: "/memory/user", Records: "/records",
		Projects: []Project{{Name: "a", Path: "/a", Dir: "/memory/a"}, {Name: "b", Path: "/b", Dir: "/memory/b"}}}
	s := &Session{plan: plan}
	d := &delivery{plan: plan, projects: &projectList{}}
	for i := range 200 {
		path := fmt.Sprintf("/work/project-%03d", i)
		d.projects.lines = append(d.projects.lines, projectLine{path, "- project (" + path + "): /memory/project/, 3 facts"})
	}
	rendered := d.render(PartProject)
	text, basis := s.overBudget(d, PartProject, rendered, 1000)
	cut := strings.Index(text, "\n[This part is ")
	if len(text) > 1000 || cut < 0 || text != basis || !strings.HasSuffix(text, "so it is cut here.]\n\n"+Ending) {
		t.Fatalf("%d bytes:\n%s", len(text), text)
	}
	if kept := text[:cut]; !strings.HasPrefix(rendered, kept+"\n") || len(kept) < 850 {
		t.Fatalf("kept %d bytes, not the list's start up to a line", len(kept))
	}
}
