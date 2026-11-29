package jiraprovider

import (
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/harness/trackerfake"
	"agent-overflow/internal/tracker"
)

const boardIssuesRoute = "GET rest/software/1.0/board/{board}/issue"

// frontScenario is the scenario over the site as edit leaves it, with
// the JQL of each board issue list it answered, in order.
func frontScenario(t *testing.T, edit func(*trackerfake.JiraSite)) (*scenario, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	s := newEditedScenario(t, func(r trackerfake.Request) {
		if r.Route != boardIssuesRoute || r.Status == 0 {
			return
		}
		mu.Lock()
		asked = append(asked, r.Query.Get("jql"))
		mu.Unlock()
	}, func(site *trackerfake.JiraSite) {
		site.Tempo = nil
		if edit != nil {
			edit(site)
		}
	})
	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := slices.Clone(asked)
		asked = nil
		return got
	}
}

// A walk with no cursor that asks for the front opens with the rows of
// the board's open sprints, in one request, and the cursor the walk
// starts from: the walk then delivers every row of its window, those of
// the open sprints again. A walk that does not ask, or has a cursor,
// reads no such page.
func TestDeltaOpensWithTheOpenSprintsWhenAsked(t *testing.T) {
	s, asked := frontScenario(t, nil)
	start := s.clock.Now().Add(-30 * 24 * time.Hour)
	front := scenarioMust[tracker.RowPage](t)(s.p.ChangedRows(s.ctx, tracker.DeltaQuery{Board: "1", Start: start, Front: true}))
	if got := rowIDs(front.Rows); !slices.Equal(got, []tracker.IssueID{"10101", "10102"}) || !front.More || !front.Front || len(front.Next) == 0 {
		t.Fatalf("the front page holds %v, more %v, cursor %q; want the open sprint's two issues and the walk to follow", got, front.More, front.Next)
	}
	if got := asked(); !slices.Equal(got, []string{frontJQL}) {
		t.Fatalf("the front page asked %q", got)
	}
	if front.Rows[0].Card.Status == "" || front.Rows[0].Card.Updated.IsZero() {
		t.Errorf("a front row is not a whole row: %+v", front.Rows[0].Card)
	}
	// The walk from the front page's cursor is the walk from the start.
	rows, _ := s.drain(t, front.Next, start)
	if got := rowIDs(rows); !slices.Equal(got, []tracker.IssueID{"10101", "10102", "10103"}) {
		t.Fatalf("the walk after the front page delivered %v", got)
	}
	if got := asked(); len(got) != 1 || got[0] == frontJQL {
		t.Fatalf("the walk after the front page asked %q", got)
	}
	// Asked again with the cursor, and not asked: the walk alone.
	for name, q := range map[string]tracker.DeltaQuery{
		"with a cursor": {Board: "1", From: front.Next, Start: start, Front: true},
		"not asked":     {Board: "1", Start: start},
	} {
		page := scenarioMust[tracker.RowPage](t)(s.p.ChangedRows(s.ctx, q))
		if got := rowIDs(page.Rows); len(got) != 3 || page.Front {
			t.Errorf("%s: the page holds %v, front %v; want the walk's three rows", name, got, page.Front)
		}
		if got := asked(); len(got) != 1 || got[0] == frontJQL {
			t.Errorf("%s: asked %q", name, got)
		}
	}
}

// A board with no front page starts its walk in the same call: a scrum
// board whose open sprints hold nothing (two requests), one whose query
// Jira refuses (two), and a kanban board, which is not asked (one).
func TestDeltaWithNoFrontPageStartsTheWalk(t *testing.T) {
	for _, tc := range []struct {
		name     string
		edit     func(*trackerfake.JiraSite)
		refuse   bool
		requests int
	}{
		{"no issue in an open sprint", func(site *trackerfake.JiraSite) {
			for i := range site.Issues {
				site.Issues[i].Sprints = nil
			}
		}, false, 2},
		{"the query refused", nil, true, 2},
		{"a kanban board", func(site *trackerfake.JiraSite) {
			site.Boards[0].Type = "kanban"
			site.Sprints = nil
			for i := range site.Issues {
				site.Issues[i].Sprints = nil
			}
		}, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, asked := frontScenario(t, tc.edit)
			if tc.refuse {
				err := s.e.AddFault(trackerfake.Fault{
					Origin: trackerfake.Origin{Tracker: trackerfake.TrackerJira, Site: scenarioSite}, Route: boardIssuesRoute,
					Query: map[string]string{"jql": frontJQL}, Kind: trackerfake.FaultRefuse, Status: 400,
					Body: json.RawMessage(`{"errorMessages":["test"],"errors":{}}`),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			start := s.clock.Now().Add(-30 * 24 * time.Hour)
			page := scenarioMust[tracker.RowPage](t)(s.p.ChangedRows(s.ctx, tracker.DeltaQuery{Board: "1", Start: start, Front: true}))
			if got := rowIDs(page.Rows); !slices.Equal(got, []tracker.IssueID{"10101", "10102", "10103"}) || page.More || page.Front {
				t.Fatalf("the page holds %v, more %v; want the walk's three rows and its end", got, page.More)
			}
			got := asked()
			if len(got) != tc.requests || got[len(got)-1] == frontJQL || (tc.requests == 2) != (got[0] == frontJQL) {
				t.Errorf("asked %q, want %d requests, the walk's last", got, tc.requests)
			}
		})
	}
}

// Any other failure of the front page fails the read.
func TestDeltaFrontPageFailureFailsTheRead(t *testing.T) {
	s, _ := frontScenario(t, nil)
	err := s.e.AddFault(trackerfake.Fault{
		Origin: trackerfake.Origin{Tracker: trackerfake.TrackerJira, Site: scenarioSite}, Route: boardIssuesRoute,
		Query: map[string]string{"jql": frontJQL}, Kind: trackerfake.FaultRefuse, Status: 403,
		Body: json.RawMessage(`{"errorMessages":["test"],"errors":{}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	start := s.clock.Now().Add(-30 * 24 * time.Hour)
	if _, err := s.p.ChangedRows(s.ctx, tracker.DeltaQuery{Board: "1", Start: start, Front: true}); err == nil || !isStatus(err, 403) {
		t.Fatalf("got %v, want the front page's failure", err)
	}
}
