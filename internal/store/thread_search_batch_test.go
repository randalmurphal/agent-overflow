package store

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestBatchedForkSearchMatchesSingleRowIndexAndReplacesOldText(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"single", "batch"} {
		if err := s.CreateThread(makeThread(id, "claude")); err != nil {
			t.Fatal(err)
		}
	}
	var items []Item
	for i := 0; i < 270; i++ {
		kind, status := "assistant_text", "completed"
		if i%7 == 0 {
			kind = "thinking"
		}
		if i%11 == 0 {
			status = "streaming"
		}
		item := Item{ThreadID: "single", ID: fmt.Sprint(i), Kind: kind, Status: status, Summary: "identical searchable"}
		items = append(items, item)
	}
	write := func(batch bool, word string) {
		t.Helper()
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackT(t, tx)
		copied := append([]Item(nil), items...)
		for i := range copied {
			copied[i].Summary = word
			if batch {
				copied[i].ThreadID = "batch"
			} else if err := indexSettledItemTx(tx, "single", copied[i].ID, copied[i].Kind, copied[i].Status, word); err != nil {
				t.Fatal(err)
			}
		}
		if batch {
			if err := indexSettledItemsTx(tx, copied, ThreadSearchSourceItem); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// Search joins history rows, so seed the same timelines on each side.
	for _, thread := range []string{"single", "batch"} {
		for i, item := range items {
			item.ThreadID = thread
			item.TurnIndex = i
			item.Role = "assistant"
			item.Meta = "{}"
			item.CreatedAt = 1
			item.UpdatedAt = 1
			if err := s.InsertItem(item); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, word := range []string{"original", "replacement"} {
		write(false, word)
		write(true, word)
		a := mustSearch(t, s, word, ThreadSearchFilter{ThreadIDs: []string{"single"}, Limit: 500})
		b := mustSearch(t, s, word, ThreadSearchFilter{ThreadIDs: []string{"batch"}, Limit: 500})
		if len(a) == 0 || len(a) != len(b) {
			t.Fatalf("hit counts %d/%d", len(a), len(b))
		}
		for i := range a {
			if a[i].ItemID != b[i].ItemID || a[i].Kind != b[i].Kind || a[i].Source != b[i].Source {
				t.Fatalf("search order diverged at %d: %+v / %+v", i, a[i], b[i])
			}
		}
		if !reflect.DeepEqual(searchIndexRows(t, s, "single"), searchIndexRows(t, s, "batch")) {
			t.Fatal("indexable kinds or statuses changed")
		}
	}
	if hits := mustSearch(t, s, "original", ThreadSearchFilter{Limit: 500}); len(hits) != 0 {
		t.Fatalf("upsert kept %d stale documents", len(hits))
	}
	// A contentless FTS document can outlive a removed mapping until cleanup.
	mustExec(t, s.db, `DELETE FROM thread_search_rows WHERE thread_id='batch'`)
	write(true, "fresh")
	if hits := mustSearch(t, s, "replacement", ThreadSearchFilter{ThreadIDs: []string{"batch"}, Limit: 500}); len(hits) != 0 {
		t.Fatal("reused mapping rowids retained old FTS tokens")
	}
}

// Settled-row batches of any length run the same three statements on the
// writer, each compiled once, and index every row.
func TestSearchBatchesOfAnyLengthShareStatements(t *testing.T) {
	s, counts := openObservedStore(t)
	mustCreateThread(t, s, "batched")
	before := counts.snapshot()
	total := 0
	for _, length := range []int{1, 2, 5, 17, 64} {
		items := make([]Item, length)
		for i := range items {
			items[i] = Item{ThreadID: "batched", ID: fmt.Sprintf("%d-%d", length, i), Kind: "assistant_text", Status: "completed", Summary: "lengthword"}
		}
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := indexSettledItemsTx(tx, items, ThreadSearchSourceItem); err != nil {
			t.Fatal(errors.Join(err, tx.Rollback()))
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		total += length
	}
	compiled := map[string]int{}
	for key, n := range counts.snapshot() {
		if (key.use == sqlPrepared || key.use == sqlDirect) && n > before[key] && strings.Contains(key.query, "thread_search") {
			compiled[key.query] += n - before[key]
		}
	}
	want := map[string]int{indexSearchBatchRowsSQL: 1, clearSearchBatchTextSQL: 1, writeSearchBatchTextSQL: 1}
	if !reflect.DeepEqual(compiled, want) {
		t.Fatalf("batches compiled %d statements:\n%v", len(compiled), compiled)
	}
	var indexed, matched int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_search_rows WHERE thread_id = 'batched' AND item_id <> ''`).Scan(&indexed); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM thread_search WHERE thread_search MATCH 'lengthword'`).Scan(&matched); err != nil {
		t.Fatal(err)
	}
	if indexed != total || matched != total {
		t.Fatalf("indexed %d rows with %d documents, want %d", indexed, matched, total)
	}
	// The old text is deleted by rowid lookups, not a scan of the index.
	plan := explainPlan(t, s, clearSearchBatchTextSQL, "[]")
	if len(plan) == 0 || !strings.Contains(plan[0].detail, "thread_search VIRTUAL TABLE INDEX 0:=") {
		t.Fatalf("the batch text delete does not look up rowids: %+v", plan)
	}
}

// The reads that take a list of ids compile one statement whatever the
// list's length.
func TestIDListsOfAnyLengthShareStatements(t *testing.T) {
	s, counts := openObservedStore(t)
	var threads []string
	for i := range 5 {
		id := fmt.Sprintf("listed-%d", i)
		mustCreateThread(t, s, id)
		threads = append(threads, id)
	}
	compiledTexts := func() map[string]bool {
		texts := map[string]bool{}
		for key := range counts.snapshot() {
			if key.use == sqlPrepared || key.use == sqlDirect {
				texts[key.query] = true
			}
		}
		return texts
	}
	read := func(n int) {
		t.Helper()
		got, err := s.ListOwnedThreadsByID(threads[:n])
		if err != nil || len(got) != n {
			t.Fatalf("threads by %d ids = %d, %v", n, len(got), err)
		}
		plans := make([]Item, n)
		for i := range plans {
			plans[i] = Item{ID: fmt.Sprint("plan-", i), Role: "assistant", PayloadKind: "proposed_plan"}
		}
		if _, err := s.decorateProposedPlanItems(s.reader(), threads[0], plans); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SearchThreads("anything", ThreadSearchFilter{ThreadIDs: threads[:n], Kinds: []string{"assistant", "user"}[:1+n%2]}); err != nil {
			t.Fatal(err)
		}
	}
	read(1)
	first := compiledTexts()
	for _, n := range []int{2, 3, 5} {
		read(n)
	}
	for text := range compiledTexts() {
		if !first[text] {
			t.Errorf("a longer list compiled a statement the first did not:\n%s", text)
		}
	}
}
