package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

// referencesCTE matches a statement that names a common table expression.
var referencesCTE = regexp.MustCompile(`\bWITH\b`)

// perLevelArms matches a statement rendered with a pair of arms per
// lineage level, each naming its level's depth (renderTimelineArms).
var perLevelArms = regexp.MustCompile(`\bl\.depth = [0-9]`)

// compoundOrder matches the ordering or limit renderTimelineArms writes on
// the compound after its last arm.
var compoundOrder = regexp.MustCompile(`\b(ORDER BY|LIMIT)\b`)

// orderedAfterItsArms reports whether query, which has a pair of arms per
// level, orders or limits the compound after its deepest level's arms: the
// selection's own ordering, which alone renders arms per level
// (perLevelLineage).
func orderedAfterItsArms(query string) bool {
	levels := perLevelArms.FindAllStringIndex(query, -1)
	return compoundOrder.MatchString(query[levels[len(levels)-1][1]:])
}

// itemIndexBound matches a statement that takes a turn's item index bound.
var itemIndexBound = regexp.MustCompile(`\b(MIN|MAX)\(items\.item_index\)`)

// A fork's reads and writes open at every lineage depth up to the cap.
// SQLite 3.54 refuses a CTE reference that it expands once the statement
// holds 1000 cursors (select.c withExpand), so every statement keeps one
// text at every depth except an ordered read's pair of arms per level,
// which grows and holds no CTE (renderTimelineArms). The append's item
// index bound is one text at every depth (turnItemIndexSQL). The fixture is
// imported history with an agent whose children span two turns, under a
// chain of forks whose first cut excludes a child the source's card counts,
// so the reads walk the agent instead of reading its stamp.
func TestForkReadsKeepTheirShapeAtEveryDepth(t *testing.T) {
	s := newTestStore(t)
	seedKeyedLookupThread(t, s)
	if err := s.InsertTurn(Turn{TurnID: keyedThreadID + ":5", ThreadID: keyedThreadID, TurnIndex: 5, StartedAt: 1_700_000_005_000}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []stampFixtureRow{
		{id: "A", kind: "tool_call", tool: "Agent", summary: "Agent: A", turn: 4, index: 2},
		{id: "A-c1", kind: "tool_call", tool: "Bash", summary: "Bash: one", parent: "A", turn: 4, index: 3},
		{id: "A-c2", kind: "assistant_text", summary: "two", parent: "A", turn: 4, index: 4},
		{id: "A-c3", kind: "tool_call", tool: "Read", summary: "Read: three", parent: "A", turn: 5},
	} {
		if err := insertCarded(s, row.item(keyedThreadID)); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}
	prev := keyedThreadID
	for level := 1; level <= forkLineageMaxDepth; level++ {
		cut := ForkCut{}
		if level == 1 {
			cut = throughTurn(4)
		}
		id := "depth-" + strconv.Itoa(level)
		mustPointerFork(t, s, prev, id, cut)
		prev = id
	}
	shallow, deep := "depth-1", "depth-"+strconv.Itoa(forkLineageMaxDepth)

	var mu sync.Mutex
	ran := map[string]map[string]bool{shallow: {}, deep: {}}
	current := ""
	prevHook := cachedStmtRan
	cachedStmtRan = func(stmt driver.Stmt, query string) {
		prevHook(stmt, query)
		mu.Lock()
		defer mu.Unlock()
		if current != "" {
			ran[current][query] = true
		}
	}
	t.Cleanup(func() { cachedStmtRan = prevHook })
	at := func(threadID string, run func()) {
		mu.Lock()
		current = threadID
		mu.Unlock()
		run()
		mu.Lock()
		current = ""
		mu.Unlock()
	}

	ctx := context.Background()
	reads := func(threadID string) {
		for _, read := range []struct {
			name string
			run  func() error
		}{
			{"window", func() error {
				_, err := s.ListThreadSliceAround(ctx, threadID, "", 100, RunShipPolicy{WindowRows: testRunWindowRows}, TimelineSelection{})
				return err
			}},
			{"sync", func() error {
				_, err := s.SyncThreadWindow(ctx, threadID, "", 100, RunShipPolicy{WindowRows: testRunWindowRows}, HistoryStamp{}, nil, TimelineSelection{})
				return err
			}},
			{"agent scope", func() error {
				_, err := s.ListThreadSliceAround(ctx, threadID, "", 100, RunShipPolicy{WindowRows: testRunWindowRows}, TimelineSelection{ScopeRootID: "A"})
				return err
			}},
			{"search", func() error {
				_, err := s.SearchThreadItems(ctx, threadID, "answer", TimelineSelection{}, 50, nil)
				return err
			}},
			{"ListItems", func() error { _, err := s.ListItems(threadID); return err }},
			{"SnapshotSubagentExecutionMeta", func() error {
				_, _, err := s.SnapshotSubagentExecutionMeta(threadID, "A", "", "{}", 4, 2, 10)
				return err
			}},
		} {
			if err := read.run(); err != nil {
				t.Errorf("%s at %s: %v", read.name, threadID, err)
			}
		}
		t.Run("cards at "+threadID, func(t *testing.T) { subagentCardsForTest(t, s, s.reader(), threadID) })
	}
	at(shallow, func() { reads(shallow) })
	at(deep, func() { reads(deep) })
	// The writes come last, the deepest fork's first: depth-1's writes
	// change rows every deeper fork reads.
	for _, threadID := range []string{deep, shallow} {
		at(threadID, func() {
			for _, lookup := range forkLookups(threadID) {
				t.Run(threadID+"/"+lookup.name, func(t *testing.T) { lookup.run(t, s) })
			}
		})
	}

	mu.Lock()
	defer mu.Unlock()
	var grown []string
	shared := 0
	for query := range ran[deep] {
		switch {
		case itemIndexBound.MatchString(query) && query != minTurnItemIndexSQL && query != maxTurnItemIndexSQL:
			t.Errorf("an item index bound ran at depth %d through a text other than turnItemIndexSQL's:\n%s",
				forkLineageMaxDepth, strings.TrimSpace(query))
		case ran[shallow][query]:
			shared++
		case !perLevelArms.MatchString(query):
			grown = append(grown, query)
		case referencesCTE.MatchString(query):
			t.Errorf("a statement with a pair of arms per level references a CTE at depth %d (%s cursors):\n%s",
				forkLineageMaxDepth, cursorCountForTest(t, s, query), strings.TrimSpace(query))
		case !orderedAfterItsArms(query):
			t.Errorf("a statement with a pair of arms per level has no ordering or limit of its own at depth %d (%d bytes):\n%.2000s",
				forkLineageMaxDepth, len(query), strings.TrimSpace(query))
		}
	}
	sort.Strings(grown)
	for _, query := range grown {
		t.Errorf("a statement ran at depth %d with a text that never ran at depth 1 (%s cursors):\n%s",
			forkLineageMaxDepth, cursorCountForTest(t, s, query), strings.TrimSpace(query))
	}
	if shared < 10 {
		t.Errorf("%d statements ran at both depths; the check proved nothing", shared)
	}
	for _, threadID := range []string{shallow, deep} {
		if !ran[threadID][maxTurnItemIndexSQL] {
			t.Errorf("no item index bound ran at %s; the check proved nothing", threadID)
		}
	}
}

// cursorCountForTest is one more than the highest cursor query's program
// opens: the least the statement holds.
func cursorCountForTest(t *testing.T, s *Store, query string) string {
	t.Helper()
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}()
	most := -1
	err = conn.Raw(func(dc any) error {
		st, err := dc.(*stmtCacheConn).sqliteConn.PrepareContext(context.Background(), "EXPLAIN "+query)
		if err != nil {
			return err
		}
		tls, pstmt, err := sqliteStmtHandles(st)
		if err != nil {
			return errors.Join(err, st.Close())
		}
		args := make([]driver.NamedValue, sqlite3.Xsqlite3_bind_parameter_count(tls, pstmt))
		for i := range args {
			args[i].Ordinal = i + 1
		}
		rows, err := st.(driver.StmtQueryContext).QueryContext(context.Background(), args)
		if err != nil {
			return errors.Join(err, st.Close())
		}
		vals := make([]driver.Value, len(rows.Columns()))
		for rows.Next(vals) == nil {
			op, _ := vals[1].(string)
			opens := strings.HasPrefix(op, "Open") || op == "SorterOpen" || op == "ReopenIdx"
			if p1, ok := vals[2].(int64); ok && opens && int(p1) > most {
				most = int(p1)
			}
		}
		return errors.Join(rows.Close(), st.Close())
	})
	if err != nil {
		return "EXPLAIN failed: " + err.Error()
	}
	return fmt.Sprint(most + 1)
}
