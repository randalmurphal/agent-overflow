package store

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// ListUserTextMetaBefore returns exactly the user_text rows ListItems
// holds below the bound, over local, imported, overridden, nested,
// wire-only and pointer-fork rows, at every bound.
func TestListUserTextMetaBeforeMatchesListItems(t *testing.T) {
	s := newTestStore(t)
	seedTimelineParityThread(t, s)
	assertTimelineParityFixtureIsRepresentative(t, s)
	threads := seedTimelineParityForks(t, s)
	sortRows := func(rows []UserTextMeta) {
		slices.SortFunc(rows, func(a, b UserTextMeta) int {
			return cmp.Or(cmp.Compare(a.TurnIndex, b.TurnIndex), strings.Compare(a.Meta, b.Meta))
		})
	}
	for _, threadID := range threads {
		items, err := s.ListItems(threadID)
		if err != nil {
			t.Fatal(err)
		}
		for before := 0; before <= 4; before++ {
			want := []UserTextMeta{}
			for _, item := range items {
				if item.Kind == "user_text" && item.Role == "user" && item.TurnIndex < before {
					want = append(want, UserTextMeta{TurnIndex: item.TurnIndex, Meta: item.Meta})
				}
			}
			got, err := s.ListUserTextMetaBefore(t.Context(), mustLiveSession(t, s, threadID), before)
			if err != nil {
				t.Fatalf("%s before %d: %v", threadID, before, err)
			}
			if got == nil {
				got = []UserTextMeta{}
			}
			sortRows(got)
			sortRows(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s before %d:\n got %v\nwant %v", threadID, before, got, want)
			}
			if before == 4 && len(want) < 3 {
				t.Errorf("%s holds %d user rows below turn 4; the fixture no longer covers its sources", threadID, len(want))
			}
		}
	}
}

// The read searches each source by index; it scans no table and does not
// read through the timeline_items view.
func TestListUserTextMetaBeforeSearchesIndexes(t *testing.T) {
	s := newTestStore(t)
	seedTimelineParityThread(t, s)
	threads := seedTimelineParityForks(t, s)
	rec := recordStatements(t, s)
	for _, threadID := range threads {
		stmts := rec.capture(func() {
			if _, err := s.ListUserTextMetaBefore(t.Context(), mustLiveSession(t, s, threadID), 3); err != nil {
				t.Fatal(err)
			}
		})
		var read *recordedStatement
		for i := range stmts {
			if strings.Contains(stmts[i].query, "items.kind = 'user_text'") {
				read = &stmts[i]
			}
		}
		if read == nil {
			t.Fatalf("%s: recorded no user text read in %d statements", threadID, len(stmts))
		}
		plan := explainPlan(t, s, read.query, read.args...)
		for _, row := range plan {
			if strings.HasPrefix(row.detail, "SCAN ") || strings.Contains(row.detail, "timeline_items") {
				t.Errorf("%s: %q\n%s", threadID, row.detail, planText(plan))
			}
		}
	}
}

// BenchmarkListUserTextMetaBefore compares the narrow read with the
// whole-thread hydration it replaced on a 250-row thread.
func BenchmarkListUserTextMetaBefore(b *testing.B) {
	s := newBenchStore(b)
	const threadID = "bench-user-meta"
	if err := s.CreateThread(makeThread(threadID, "codex")); err != nil {
		b.Fatal(err)
	}
	for turn := range 50 {
		for index := range 5 {
			kind, role, meta := "assistant_text", "assistant", "{}"
			if index == 0 {
				kind, role, meta = "user_text", "user", fmt.Sprintf(`{"provider_item_id":"p-%d"}`, turn)
			}
			if err := insertCarded(s, Item{
				ID: fmt.Sprintf("i-%d-%d", turn, index), ThreadID: threadID, TurnIndex: turn, ItemIndex: index,
				Kind: kind, Role: role, Status: "completed", Summary: strings.Repeat("x", 200), Meta: meta,
				CreatedAt: 1, UpdatedAt: 1,
			}); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("ListUserTextMetaBefore", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.ListUserTextMetaBefore(b.Context(), mustLiveSession(b, s, threadID), 50); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ListItems", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.ListItems(threadID); err != nil {
				b.Fatal(err)
			}
		}
	})
}
