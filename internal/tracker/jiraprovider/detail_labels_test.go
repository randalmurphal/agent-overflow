package jiraprovider

import (
	"testing"
	"time"

	"agent-overflow/internal/tracker"
	"agent-overflow/internal/tracker/jira"
)

// A change of the labels reads as the labels taken off and those put on,
// not as the whole set before and after; a change of any other field
// reads as Jira wrote it.
func TestEventsNameTheLabelsThatChanged(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	item := func(from, to string) jira.ChangeItem {
		return jira.ChangeItem{FieldID: "labels", Field: "labels", FromText: from, ToText: to}
	}
	log := jira.Changelog{Entries: []jira.ChangeEntry{{Created: at, Items: []jira.ChangeItem{
		item("api backend ui", "api backend ui urgent"),
		item("api backend ui", "api ui"),
		item("api old stale", "api new"),
		item("", "first"),
		item("last", ""),
		{FieldID: "summary", Field: "summary", FromText: "api backend", ToText: "api backend ui"},
	}}}}
	want := []tracker.Event{
		{At: at, Field: "labels", To: "urgent"},
		{At: at, Field: "labels", From: "backend"},
		{At: at, Field: "labels", From: "old, stale", To: "new"},
		{At: at, Field: "labels", To: "first"},
		{At: at, Field: "labels", From: "last"},
		{At: at, Field: "summary", From: "api backend", To: "api backend ui"},
	}
	s := site{fields: jira.NewCatalog([]jira.Field{{ID: "labels", Name: "Labels"}, {ID: "summary", Name: "Summary"}})}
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
