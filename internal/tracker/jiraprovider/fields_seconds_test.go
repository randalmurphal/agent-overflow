package jiraprovider

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/tracker"
	"agent-overflow/internal/tracker/jira"
)

func TestSpentText(t *testing.T) {
	t.Parallel()
	for seconds, want := range map[float64]string{0: "0m", 59: "1m", 2700: "45m", 3600: "1h", 5400: "1h 30m", 28800: "8h", 360000: "100h"} {
		if got := spentText(seconds); got != want {
			t.Errorf("spentText(%v) = %q; want %q", seconds, got, want)
		}
	}
}

// A time tracking number reads as hours and minutes, as a value the app
// does not edit.
func TestValueOfReadsSecondsAsHoursAndMinutes(t *testing.T) {
	t.Parallel()
	is := &jira.Issue{Raw: map[string]json.RawMessage{
		"timeoriginalestimate": json.RawMessage(`28800`),
		"timespent":            json.RawMessage(`5400`),
		"timeestimate":         json.RawMessage(`null`),
		"aggregatetimespent":   json.RawMessage(`"soon"`),
	}}
	for id, want := range map[string]tracker.Value{
		"timeoriginalestimate": tracker.ReadOnlyValue("8h"),
		"timespent":            tracker.ReadOnlyValue("1h 30m"),
		"timeestimate":         {},
	} {
		kind, list := kindOf(jira.Schema{Type: "number", System: id})
		got, ok := valueOf(is, id, kind, list, newCatalog())
		if !ok || got.Kind() != want.Kind() || !slices.Equal(got.Texts(), want.Texts()) {
			t.Errorf("%s = %v, %v; want %v", id, got, ok, want)
		}
	}
	if _, ok := valueOf(is, "aggregatetimespent", tracker.KindReadOnly, false, newCatalog()); ok {
		t.Error("a seconds field that holds no number read as one")
	}
}

// A change of a time tracking number reads as hours and minutes on both
// sides, under the field's name, and a side with no value stays empty.
func TestEventsReadSecondsAsHoursAndMinutes(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	log := jira.Changelog{Entries: []jira.ChangeEntry{{Created: at, Items: []jira.ChangeItem{
		{FieldID: "timeestimate", Field: "timeestimate", FromText: "28800", ToText: "5400"},
		{FieldID: "timespent", Field: "timespent", ToText: "2700"},
	}}}}
	want := []tracker.Event{
		{At: at, Field: "remaining estimate", From: "8h", To: "1h 30m"},
		{At: at, Field: "time spent", To: "45m"},
	}
	s := site{fields: jira.NewCatalog([]jira.Field{{ID: "timeestimate", Name: "Remaining Estimate"}, {ID: "timespent", Name: "Time Spent"}})}
	got := events(log, s, newCatalog())
	if len(got) != len(want) {
		t.Fatalf("events = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %+v; want %+v", i, got[i], want[i])
		}
	}
}

// Text an integration wrote an object out as shows as no value, alone or
// in a list; any other text shows as it is.
func TestDisplayDropsAnObjectWrittenOutAsText(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		`"{pullrequest={dataType=pullrequest, state=OPEN}, json={\"cachedValue\":{}}}"`: "",
		`"{}"`:                   "",
		`["{a=b}", "Kept"]`:      "Kept",
		`"Braces {inside} text"`: "Braces {inside} text",
		`"{not closed"`:          "{not closed",
		`{"name": "Team A"}`:     "Team A",
	} {
		if got := display(json.RawMessage(raw)); got != want {
			t.Errorf("display(%s) = %q; want %q", raw, got, want)
		}
	}
}

// An event names its field as a person reads it: one of Jira's own that
// the changelog names by its ID reads by the catalog's name in lower
// case, one it names in words keeps them, Jira's own words for a parent,
// a web link and a worklog's time read as those, and a worklog's ID is no
// event.
func TestEventsNameTheirFields(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	s := site{fields: jira.NewCatalog([]jira.Field{
		{ID: "status", Name: "Status"}, {ID: "issuetype", Name: "Issue Type"}, {ID: "customfield_10016", Name: "Story Points"},
	})}
	log := jira.Changelog{Entries: []jira.ChangeEntry{{Created: at, Items: []jira.ChangeItem{
		{FieldID: "status", Field: "status", ToText: "Done"},
		{FieldID: "issuetype", Field: "issuetype", ToText: "Bug"},
		{FieldID: "customfield_10016", Field: "Story Points", ToText: "3"},
		{FieldID: "fixVersions", Field: "Fix Version", ToText: "1.0"},
		{FieldID: "unlisted", Field: "unlisted", ToText: "x"},
		{Field: "Link", ToText: "This issue relates to WEB-2"},
		{Field: "WorklogId", ToText: "10001"},
		{Field: "WorklogTimeSpent", FromText: "1 hour, 30 minutes"},
		{Field: "IssueParentAssociation", ToText: "WEB-9"},
		{Field: "RemoteWorkItemLink", ToText: "This work item links to \"Runbook\""},
	}}}}
	var got []string
	for _, e := range events(log, s, newCatalog()) {
		got = append(got, e.Field)
	}
	want := []string{"status", "issue type", "Story Points", "Fix Version", "unlisted", "Link", "logged time", "parent", "web link"}
	if !slices.Equal(got, want) {
		t.Fatalf("fields\n%q\nwant\n%q", got, want)
	}
}
