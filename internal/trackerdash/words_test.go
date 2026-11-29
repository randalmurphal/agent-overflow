package trackerdash

import (
	"context"
	"strings"
	"testing"

	"agent-overflow/internal/store"
)

// A board of cycles (Linear) says "cycle" in every sentence of the app's
// that says "sprint" on a board of sprints: its ranges, its built-in
// titles and How this is counted, and its range's notes. A name the
// tracker gave keeps its words.
func TestABoardOfCyclesSaysCycle(t *testing.T) {
	t.Parallel()
	// The fixture's sprints are named "WEB Sprint N", which is the tracker's.
	said := func(s string) bool {
		return strings.Contains(strings.ToLower(strings.ReplaceAll(s, "WEB Sprint", "")), "sprint")
	}
	for _, cycles := range []bool{false, true} {
		k := Kind{PlansSprints: true, Cycles: cycles, Credit: true}
		list, err := evaluator().Dashboards(context.Background(), k, store.MirrorEstimatePoints, Own{})
		if err != nil {
			t.Fatal(err)
		}
		var words []string
		d := list.Dashboards[0]
		for _, r := range d.Ranges {
			words = append(words, r.Label)
		}
		for _, w := range d.Widgets {
			words = append(words, w.Title, w.How.Counts, w.How.Range, w.How.Rules)
			words = append(words, w.How.Words...)
		}
		b := sprintBoard().board()
		b.Cycles = cycles
		a := mustEvaluate(t, evaluator(), b, utcSprints3)
		words = append(words, a.Range.Label, a.Range.Previous, a.Range.PreviousGap, a.Range.Note)
		for _, w := range a.Widgets {
			words = append(words, w.Note, w.RangeWords, w.Error)
		}
		n := 0
		for _, s := range words {
			if said(s) {
				n++
				if cycles {
					t.Errorf("a board of cycles says %q", s)
				}
			}
		}
		if !cycles && n < 8 {
			t.Fatalf("a board of sprints says sprint in %d of its sentences; the check reads too few", n)
		}
		if got := a.Range.Periods[0].Label; got != "WEB Sprint 4" {
			t.Fatalf("cycles %v: the first period is named %q, want the tracker's name WEB Sprint 4", cycles, got)
		}
		if cycles && (d.Ranges[0].Label != "This cycle" || d.ID != builtinSprintsID || d.Ranges[0].ID != RangeThisSprint) {
			t.Fatalf("ranges = %+v of dashboard %s", d.Ranges, d.ID)
		}
	}
	// No active cycle: the notes say so in the board's word.
	b := newFixture(true, "points").board()
	b.Cycles = true
	a := mustEvaluate(t, evaluator(), b, Request{Dashboard: builtinSprintsID, Range: RangeThisSprint, TimeZone: "UTC"})
	if a.Range.Note != "No cycle is active on this board. Pick a range of finished cycles." {
		t.Fatalf("note = %q", a.Range.Note)
	}
	if w := widgetOf(t, a, "burndown"); w.Note != "No cycle is active on this board." {
		t.Fatalf("burndown note = %q", w.Note)
	}
}
