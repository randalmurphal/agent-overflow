package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Page composition over activity runs
// (docs/architecture/timeline-window-pages.md §2, §2.1, §2.2). The rule
// every case here is about: a page is composed of whole units, so its
// range never splits a run, and every physical row in the range is either
// shipped or counted by exactly one stub.

// seedRunThread writes one turn of visible top-level rows from a compact
// spec: "p" is a prose row, "t" a tool call, "r" a still-running tool
// call, "k" a thinking row, "n" a notification, "a" the abandoned-blocks
// record, "c" the completion of the row before it, "m" an agent message (a
// spawned thread's reply), "u" the person's message. Ids are the spec
// letter plus the row index, so a failure names the row that broke.
func seedRunThread(t *testing.T, s *Store, threadID, spec string) []string {
	t.Helper()
	if err := s.CreateThread(makeThread(threadID, "claude")); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	ids := make([]string, 0, len(spec))
	for i, letter := range spec {
		item := Item{
			ID:        string(letter) + strconv.Itoa(i),
			ThreadID:  threadID,
			TurnIndex: 0,
			ItemIndex: i,
			Role:      "assistant",
			Status:    "completed",
			CreatedAt: int64(i + 1),
		}
		switch letter {
		case 'p':
			item.Kind = "assistant_text"
		case 't':
			item.Kind, item.ToolName = "tool_call", "Bash"
		case 'r':
			item.Kind, item.ToolName, item.Status = "tool_call", runningToolName(i), "running"
		case 'k':
			item.Kind = "thinking"
		case 'n':
			item.Kind, item.Role, item.ToolName = "notification", "system", "task_notification"
		case 'a':
			item.Kind, item.Role, item.ToolName = "notification", "system", AbandonedBlocksNotificationKind
		case 'c':
			if i == 0 {
				t.Fatalf("seed letter c needs a row before it")
			}
			item.Kind, item.ToolName, item.CompletionOf = "tool_completion", "Bash", ids[i-1]
		case 'm':
			item.Kind, item.Role = "user_text", "user"
			item.Meta = `{"origin":"agent-thread","originThread":{"threadId":"t-review","title":"Review","kind":"wake","token":"tok-1"}}`
		case 'u':
			item.Kind, item.Role = "user_text", "user"
		default:
			t.Fatalf("unknown seed letter %q", letter)
		}
		item.Summary = item.ID
		if err := insertCarded(s, item); err != nil {
			t.Fatalf("insert %s: %v", item.ID, err)
		}
		ids = append(ids, item.ID)
	}
	return ids
}

// runningToolName is the tool name a running seed row carries, unique per
// row so a test can tell WHICH running row a stub named.
func runningToolName(i int) string { return "Run" + strconv.Itoa(i) }

// runSpec builds a spec string of one prose row, `members` tool rows and
// one trailing prose row.
func runSpec(members int) string {
	return "p" + strings.Repeat("t", members) + "p"
}

func pageItemIDs(page PagedItems) []string {
	return collectIDs(page.Items)
}

func onlyRun(t *testing.T, page PagedItems) ActivityRunStub {
	t.Helper()
	if len(page.Runs) != 1 {
		t.Fatalf("page carries %d runs, want 1", len(page.Runs))
	}
	return page.Runs[0]
}

// assertPageAccounts is the invariant every case re-checks: the page's
// range holds exactly the rows it shipped plus the rows its stubs count.
func assertPageAccounts(t *testing.T, s *Store, threadID string, page PagedItems, wantRange []string) {
	t.Helper()
	if page.OldestCursor.ItemID != wantRange[0] || page.NewestCursor.ItemID != wantRange[len(wantRange)-1] {
		t.Fatalf("page range = %s..%s, want %s..%s",
			page.OldestCursor.ItemID, page.NewestCursor.ItemID,
			wantRange[0], wantRange[len(wantRange)-1])
	}
	counted := len(page.Items)
	for _, stub := range page.Runs {
		counted += stub.UnshippedBefore + stub.UnshippedAfter
	}
	if counted != len(wantRange) {
		t.Errorf("page accounts for %d rows over a range of %d", counted, len(wantRange))
	}
	shipped := map[string]struct{}{}
	for _, item := range page.Items {
		shipped[item.ID] = struct{}{}
	}
	for _, stub := range page.Runs {
		for _, id := range stub.UnshippedPairedLaunchIDs {
			if _, ok := shipped[id]; ok {
				t.Errorf("stub %s names shipped row %s as an unshipped launch", stub.FirstItemID, id)
			}
		}
		for _, id := range stub.ShippedSupersededLaunchIDs {
			if _, ok := shipped[id]; !ok {
				t.Errorf("stub %s names unshipped row %s as a shipped launch", stub.FirstItemID, id)
			}
		}
	}
}

// TestTrimShippedTracksSplitPairsInFoldOrder: a trim can fold a
// completion before its launch (newer side, newest-first) or after it
// (older side, oldest-first). Either way the stub's two launch lists name
// the half still shipped, and name nothing once neither half is.
func TestTrimShippedTracksSplitPairsInFoldOrder(t *testing.T) {
	s := newTestStore(t)
	// A launch/completion pair at each end of the run: t1,c2 and t29,c30.
	spec := []byte(runSpec(30))
	spec[2], spec[30] = 'c', 'c'
	ids := seedRunThread(t, s, "t", string(spec))

	page, err := s.ListThreadSliceAround(context.Background(), "t", ids[15], 60, RunShipPolicy{WindowRows: 30}, TimelineSelection{})
	if err != nil {
		t.Fatalf("anchored slice: %v", err)
	}
	if got := pageItemIDs(page); got[0] != ids[1] || got[len(got)-1] != ids[31] {
		t.Fatalf("page = %v, want the whole run shipped", got)
	}
	// Items[0] is ids[1], so Items[i] is ids[i+1].
	// A newer-side trim drops the prose row after the run out of the range;
	// the run itself never leaves it while a member survives.
	cases := []struct {
		name           string
		from, to       int
		wantRange      []string
		wantPaired     []string
		wantSuperseded []string
	}{
		{"newer side folds the completion first", 0, 29, ids[1:31], nil, []string{ids[29]}},
		{"newer side then folds its launch", 0, 28, ids[1:31], nil, nil},
		{"older side folds the launch first", 1, 31, ids[1:], []string{ids[1]}, nil},
		{"older side then folds its completion", 2, 31, ids[1:], nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trimmed := page.TrimShipped(tc.from, tc.to)
			assertPageAccounts(t, s, "t", trimmed, tc.wantRange)
			folded := onlyRun(t, trimmed)
			if got := folded.UnshippedPairedLaunchIDs; !sameStrings(got, tc.wantPaired) {
				t.Errorf("unshipped paired = %v, want %v", got, tc.wantPaired)
			}
			if got := folded.ShippedSupersededLaunchIDs; !sameStrings(got, tc.wantSuperseded) {
				t.Errorf("shipped superseded = %v, want %v", got, tc.wantSuperseded)
			}
		})
	}
	// Two trims in sequence agree with one trim of the same span.
	staged := onlyRun(t, page.TrimShipped(0, 29).TrimShipped(0, 28))
	if len(staged.UnshippedPairedLaunchIDs) != 0 || len(staged.ShippedSupersededLaunchIDs) != 0 {
		t.Errorf("staged trims left %v / %v", staged.UnshippedPairedLaunchIDs, staged.ShippedSupersededLaunchIDs)
	}
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestTailPageShipsTheNewestMembersOfAWholeRun is the headline case: a
// run far larger than the ask is admitted whole, costs one stub, and
// ships only the members that would mount.
func TestTailPageShipsTheNewestMembersOfAWholeRun(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", "p"+strings.Repeat("t", 50))

	page, err := s.ListThreadSliceAround(context.Background(), "t", "", 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("tail slice: %v", err)
	}
	if got := len(page.Items); got != 10 {
		t.Fatalf("shipped %d rows, want the run window of 10: %v", got, pageItemIDs(page))
	}
	stub := onlyRun(t, page)
	if stub.MemberCount != 50 {
		t.Errorf("stub memberCount = %d, want 50", stub.MemberCount)
	}
	if stub.FirstItemID != ids[1] || stub.LastItemID != ids[50] {
		t.Errorf("stub edges = %s..%s, want %s..%s", stub.FirstItemID, stub.LastItemID, ids[1], ids[50])
	}
	if stub.LoadedFirstItemID != ids[41] || stub.LoadedLastItemID != ids[50] {
		t.Errorf("loaded span = %s..%s, want %s..%s",
			stub.LoadedFirstItemID, stub.LoadedLastItemID, ids[41], ids[50])
	}
	if stub.UnshippedBefore != 40 || stub.UnshippedAfter != 0 {
		t.Errorf("unshipped = %d/%d, want 40/0", stub.UnshippedBefore, stub.UnshippedAfter)
	}
	assertPageAccounts(t, s, "t", page, ids[1:])
	if !page.HasMoreOlder {
		t.Error("the prose row before the run is older history and must be reported")
	}
	if page.HasMoreNewer {
		t.Error("the run reaches the thread's newest row")
	}
}

// TestAnchoredPageCentersTheAnchorRun pins §2.1 step 2: the anchor's run
// ships its window centered on the anchor, so a jump lands on a mounted
// row instead of on the run's newest end.
func TestAnchoredPageCentersTheAnchorRun(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", runSpec(50))

	page, err := s.ListThreadSliceAround(context.Background(), "t", ids[26], 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("anchored slice: %v", err)
	}
	stub := onlyRun(t, page)
	if stub.LoadedFirstItemID != ids[21] || stub.LoadedLastItemID != ids[30] {
		t.Fatalf("loaded span = %s..%s, want the 10 rows centered on %s (%s..%s)",
			stub.LoadedFirstItemID, stub.LoadedLastItemID, ids[26], ids[21], ids[30])
	}
	if stub.UnshippedBefore != 20 || stub.UnshippedAfter != 20 {
		t.Errorf("unshipped = %d/%d, want 20/20", stub.UnshippedBefore, stub.UnshippedAfter)
	}
	found := false
	for _, item := range page.Items {
		if item.ID == ids[26] {
			found = true
		}
	}
	if !found {
		t.Errorf("the anchor %s is not in the shipped rows %v", ids[26], pageItemIDs(page))
	}
	// The anchor unit alone spends the at-or-before budget, so the prose
	// row before the run stays outside the range; the newer side has its
	// own budget and admits the prose row after it.
	assertPageAccounts(t, s, "t", page, ids[1:])
	if !page.HasMoreOlder {
		t.Error("the prose row before the run is older history and must be reported")
	}
	if page.HasMoreNewer {
		t.Error("the page reaches the thread's newest row")
	}
}

// TestCursorPagesResolveACursorOnAnUnshippedRow is §2's promise that a
// page edge may name a row the page never shipped: the next page in
// either direction has to start from it anyway.
func TestCursorPagesResolveACursorOnAnUnshippedRow(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", runSpec(50))

	page, err := s.ListThreadSliceAround(context.Background(), "t", ids[26], 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("anchored slice: %v", err)
	}
	// Dropping the trailing prose unit leaves the page ending on the
	// run's last member, which it never shipped — the shape the byte
	// backstop produces and the one a client pages onward from.
	page = page.TrimShipped(0, len(page.Items)-1)
	if page.OldestCursor.ItemID != ids[1] || page.NewestCursor.ItemID != ids[50] {
		t.Fatalf("page range = %s..%s, want the whole run %s..%s",
			page.OldestCursor.ItemID, page.NewestCursor.ItemID, ids[1], ids[50])
	}
	for _, edge := range []string{page.OldestCursor.ItemID, page.NewestCursor.ItemID} {
		for _, item := range page.Items {
			if item.ID == edge {
				t.Fatalf("edge %s was shipped; this case needs an unshipped edge", edge)
			}
		}
	}

	older, err := s.ListItemsBeforeCursor(context.Background(), "t", page.OldestCursor, 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("page before an unshipped cursor: %v", err)
	}
	if got := pageItemIDs(older); len(got) != 1 || got[0] != ids[0] {
		t.Errorf("older page = %v, want [%s]", got, ids[0])
	}
	if len(older.Runs) != 0 {
		t.Errorf("older page carries %d runs, want none", len(older.Runs))
	}

	newer, err := s.ListItemsAfterCursor(context.Background(), "t", page.NewestCursor, 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("page after an unshipped cursor: %v", err)
	}
	if got := pageItemIDs(newer); len(got) != 1 || got[0] != ids[51] {
		t.Errorf("newer page = %v, want [%s]", got, ids[51])
	}
}

// TestCursorPagesAdmitWholeUnits: a cursor pager stops on a unit
// boundary, never inside a run, even when the run alone outruns the ask.
func TestCursorPagesAdmitWholeUnits(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", runSpec(40))
	tail := TimelineCursor{TurnIndex: 0, ItemIndex: 41, ItemID: ids[41]}

	older, err := s.ListItemsBeforeCursor(context.Background(), "t", tail, 5, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("older page: %v", err)
	}
	stub := onlyRun(t, older)
	if stub.MemberCount != 40 {
		t.Errorf("stub memberCount = %d, want the whole run of 40", stub.MemberCount)
	}
	if len(older.Items) != 10 {
		t.Errorf("shipped %d rows, want the run window of 10", len(older.Items))
	}
	assertPageAccounts(t, s, "t", older, ids[1:41])

	head := TimelineCursor{TurnIndex: 0, ItemIndex: 0, ItemID: ids[0]}
	newer, err := s.ListItemsAfterCursor(context.Background(), "t", head, 5, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("newer page: %v", err)
	}
	stub = onlyRun(t, newer)
	if stub.MemberCount != 40 {
		t.Errorf("forward stub memberCount = %d, want 40", stub.MemberCount)
	}
	assertPageAccounts(t, s, "t", newer, ids[1:41])
}

// TestAbandonedBlocksRecordJoinsTheRunItFollows: the abandoned-blocks
// record groups like any notification. After discarded thinking it joins
// that run and the retry continues it; after discarded prose it is a run of
// its own (TestAgentMessagesAndNotificationsPageOnSight, "pkpap").
func TestAbandonedBlocksRecordJoinsTheRunItFollows(t *testing.T) {
	for _, tc := range []struct {
		spec        string
		wantMembers int
	}{
		{spec: "pknp", wantMembers: 2},
		{spec: "pkakp", wantMembers: 3},
	} {
		s := newTestStore(t)
		ids := seedRunThread(t, s, "t", tc.spec)
		tail := TimelineCursor{TurnIndex: 0, ItemIndex: len(ids), ItemID: "after-tail"}
		page, err := s.ListItemsBeforeCursor(context.Background(), "t", tail, 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
		if err != nil {
			t.Fatalf("%s: page: %v", tc.spec, err)
		}
		stub := onlyRun(t, page)
		if stub.MemberCount != tc.wantMembers {
			t.Errorf("%s: run members = %d, want %d", tc.spec, stub.MemberCount, tc.wantMembers)
		}
		if stub.FirstItemID != ids[1] {
			t.Errorf("%s: run starts at %s, want the thinking row %s", tc.spec, stub.FirstItemID, ids[1])
		}
		if got := pageItemIDs(page); !reflect.DeepEqual(got, ids) {
			t.Errorf("%s: shipped %v, want %v", tc.spec, got, ids)
		}
	}
}

// TestAgentMessagesAndNotificationsPageOnSight: agent messages and
// notifications are run members on sight, and every classifying read agrees:
// a page read backward from the tail, forward from before the first row,
// centered on each such row and on the tail, the sync's page, and the
// members read of every run.
func TestAgentMessagesAndNotificationsPageOnSight(t *testing.T) {
	type run struct {
		first, last string
		members     int
	}
	for _, tc := range []struct {
		spec string
		want []run
	}{
		{spec: "pmp", want: []run{{"m1", "m1", 1}}},
		{spec: "pmtp", want: []run{{"m1", "t2", 2}}},
		{spec: "umtp", want: []run{{"m1", "t2", 2}}},
		{spec: "mtp", want: []run{{"m0", "t1", 2}}},
		{spec: "pm", want: []run{{"m1", "m1", 1}}},
		{spec: "pmmp", want: []run{{"m1", "m2", 2}}},
		{spec: "ptumtp", want: []run{{"t1", "t1", 1}, {"m3", "t4", 2}}},
		{spec: "ptmtp", want: []run{{"t1", "t3", 3}}},
		{spec: "ptmmp", want: []run{{"t1", "m3", 3}}},
		{spec: "pmnp", want: []run{{"m1", "n2", 2}}},
		{spec: "pmptp", want: []run{{"m1", "m1", 1}, {"t3", "t3", 1}}},
		// A notification with prose on both sides, as an idle session's
		// Monitor event lands: a run of one.
		{spec: "pnp", want: []run{{"n1", "n1", 1}}},
		{spec: "pnpnp", want: []run{{"n1", "n1", 1}, {"n3", "n3", 1}}},
		{spec: "pntp", want: []run{{"n1", "t2", 2}}},
		{spec: "untp", want: []run{{"n1", "t2", 2}}},
		{spec: "ntp", want: []run{{"n0", "t1", 2}}},
		{spec: "pn", want: []run{{"n1", "n1", 1}}},
		{spec: "pnnp", want: []run{{"n1", "n2", 2}}},
		{spec: "ptnp", want: []run{{"t1", "n2", 2}}},
		{spec: "pnmp", want: []run{{"n1", "m2", 2}}},
		{spec: "pkpap", want: []run{{"k1", "k1", 1}, {"a3", "a3", 1}}},
	} {
		wantRuns := tc.want
		name := tc.spec
		s := newTestStore(t)
		ids := seedRunThread(t, s, "t", tc.spec)
		runsOf := func(page PagedItems) []run {
			got := []run{}
			for _, stub := range page.Runs {
				got = append(got, run{stub.FirstItemID, stub.LastItemID, stub.MemberCount})
			}
			return got
		}
		check := func(read string, page PagedItems) {
			t.Helper()
			if got := runsOf(page); !reflect.DeepEqual(got, wantRuns) {
				t.Errorf("%s: %s runs = %v, want %v", name, read, got, wantRuns)
			}
		}
		ctx := context.Background()
		tail := TimelineCursor{TurnIndex: 0, ItemIndex: len(ids), ItemID: "after-tail"}
		older, err := s.ListItemsBeforeCursor(ctx, "t", tail, 50, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
		if err != nil {
			t.Fatalf("%s: older page: %v", name, err)
		}
		check("older page", older)
		assertPageAccounts(t, s, "t", older, ids)

		head := TimelineCursor{TurnIndex: 0, ItemIndex: -1, ItemID: "before-head"}
		newer, err := s.ListItemsAfterCursor(ctx, "t", head, 50, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
		if err != nil {
			t.Fatalf("%s: newer page: %v", name, err)
		}
		check("newer page", newer)
		assertPageAccounts(t, s, "t", newer, ids)

		for _, id := range append([]string{""}, ids...) {
			if id != "" && id[0] != 'm' && id[0] != 'n' && id[0] != 'a' {
				continue
			}
			around, err := s.ListThreadSliceAround(ctx, "t", id, 50, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
			if err != nil {
				t.Fatalf("%s: slice around %q: %v", name, id, err)
			}
			check("slice around "+id, around)
		}

		synced, err := s.SyncThreadWindow(ctx, "t", "", 50, RunShipPolicy{WindowRows: 10}, HistoryStamp{Epoch: -1, Rev: -1}, nil, TimelineSelection{})
		if err != nil {
			t.Fatalf("%s: sync: %v", name, err)
		}
		if synced.Page == nil {
			t.Fatalf("%s: sync answered %s with no page", name, synced.Status)
		}
		check("sync page", *synced.Page)

		for _, want := range wantRuns {
			members, err := s.ListActivityRunMembers(ctx, "t", ActivityRunMembersRequest{
				RunFirstItemID: want.first, Direction: ActivityRunMembersBefore,
			})
			if err != nil {
				t.Fatalf("%s: members of %s: %v", name, want.first, err)
			}
			if members.Stub.MemberCount != want.members || members.Stub.LastItemID != want.last {
				t.Errorf("%s: members of %s = %d ending %s, want %d ending %s", name, want.first,
					members.Stub.MemberCount, members.Stub.LastItemID, want.members, want.last)
			}
		}
	}
}

// TestActivityRunMembersRefusesNonLeadingRunID: asking for members starting
// at a tool row preceded by an agent message is refused as stale, because
// the run starts at the agent message.
func TestActivityRunMembersRefusesNonLeadingRunID(t *testing.T) {
	s := newTestStore(t)
	seedRunThread(t, s, "t", "pmtp")
	if _, err := s.ListActivityRunMembers(context.Background(), "t", ActivityRunMembersRequest{
		RunFirstItemID: "t2", Direction: ActivityRunMembersBefore,
	}); !errors.Is(err, ErrActivityRunStale) {
		t.Fatalf("members starting at non-leading row t2: err = %v, want ErrActivityRunStale", err)
	}
}

// TestForwardPageKeepsAGrownRunWhole: when a run grew past the caller's
// last page, the rows after its cursor continue that run. The page comes
// back describing the WHOLE run, so the client keeps one run record,
// while the budget still goes to rows the caller does not hold.
func TestForwardPageKeepsAGrownRunWhole(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", "p"+strings.Repeat("t", 20))
	cursor := TimelineCursor{TurnIndex: 0, ItemIndex: 10, ItemID: ids[10]}

	page, err := s.ListItemsAfterCursor(context.Background(), "t", cursor, 50, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("forward page: %v", err)
	}
	stub := onlyRun(t, page)
	if stub.FirstItemID != ids[1] || stub.MemberCount != 20 {
		t.Errorf("stub = %s with %d members, want %s with 20",
			stub.FirstItemID, stub.MemberCount, ids[1])
	}
	if stub.LoadedFirstItemID != ids[11] || stub.LoadedLastItemID != ids[20] {
		t.Errorf("loaded span = %s..%s, want the 10 rows the caller does not hold (%s..%s)",
			stub.LoadedFirstItemID, stub.LoadedLastItemID, ids[11], ids[20])
	}
	assertPageAccounts(t, s, "t", page, ids[1:])
}

// TestTrimShippedFoldsDroppedRowsIntoTheStub is §2.2: the byte backstop
// drops shipped rows, and every one of them stays accounted for.
func TestTrimShippedFoldsDroppedRowsIntoTheStub(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", runSpec(30))

	// The anchor unit spends the at-or-before budget on its own 20
	// centered members, so the page is t5..t24 plus the prose row after
	// the run, over a range of the whole run plus that row.
	page, err := s.ListThreadSliceAround(context.Background(), "t", ids[15], 40, RunShipPolicy{WindowRows: 20}, TimelineSelection{})
	if err != nil {
		t.Fatalf("anchored slice: %v", err)
	}
	stub := onlyRun(t, page)
	if got := pageItemIDs(page); len(got) != 21 || got[0] != ids[5] || got[20] != ids[31] {
		t.Fatalf("page = %v, want %s..%s plus %s", got, ids[5], ids[24], ids[31])
	}
	assertPageAccounts(t, s, "t", page, ids[1:])

	// Drop two rows off each end. On the older side both are members and
	// fold; on the newer side the prose unit leaves the range and one
	// member folds.
	trimmed := page.TrimShipped(2, len(page.Items)-2)
	if got := pageItemIDs(trimmed); len(got) != 17 || got[0] != ids[7] || got[16] != ids[23] {
		t.Fatalf("trimmed = %v, want %s..%s", got, ids[7], ids[23])
	}
	folded := onlyRun(t, trimmed)
	if folded.UnshippedBefore != stub.UnshippedBefore+2 || folded.UnshippedAfter != stub.UnshippedAfter+1 {
		t.Errorf("folded unshipped = %d/%d, want %d/%d",
			folded.UnshippedBefore, folded.UnshippedAfter,
			stub.UnshippedBefore+2, stub.UnshippedAfter+1)
	}
	if folded.LoadedFirstItemID != trimmed.Items[0].ID ||
		folded.LoadedLastItemID != trimmed.Items[len(trimmed.Items)-1].ID {
		t.Errorf("folded span = %s..%s, want %s..%s",
			folded.LoadedFirstItemID, folded.LoadedLastItemID,
			trimmed.Items[0].ID, trimmed.Items[len(trimmed.Items)-1].ID)
	}
	// The dropped prose row left the range; the run did not.
	assertPageAccounts(t, s, "t", trimmed, ids[1:31])
	if !trimmed.HasMoreOlder || !trimmed.HasMoreNewer {
		t.Errorf("has-more = %v/%v, want both after dropping the prose unit",
			trimmed.HasMoreOlder, trimmed.HasMoreNewer)
	}

	// The digest still describes exactly the unshipped members, which is
	// what makes the client's fold verifiable.
	rows := make([]WindowDigestRow, 0, 30)
	keptIDs := map[string]struct{}{}
	for _, item := range trimmed.Items {
		keptIDs[item.ID] = struct{}{}
	}
	for _, item := range page.Items {
		if _, ok := keptIDs[item.ID]; ok {
			continue
		}
		if item.Kind != "tool_call" {
			continue
		}
		rows = append(rows, WindowDigestRow{ID: item.ID, Rev: item.Rev})
	}
	wantBits := parseTestDigest(t, stub.UnshippedDigest) ^ parseTestDigest(t, WindowDigest(rows))
	if got := folded.UnshippedDigest; got != formatWindowDigest(wantBits) {
		t.Errorf("folded digest = %s, want %s", got, formatWindowDigest(wantBits))
	}
}

// TestTrimShippedDropsARunThatLosesItsWholeSpan: a run at a far end that
// keeps no shipped row leaves the range with its unit, and the cursor
// moves to the last surviving one.
func TestTrimShippedDropsARunThatLosesItsWholeSpan(t *testing.T) {
	s := newTestStore(t)
	ids := seedRunThread(t, s, "t", "ttppp")

	page, err := s.ListThreadSliceAround(context.Background(), "t", "", 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("tail slice: %v", err)
	}
	if len(page.Items) != 5 || len(page.Runs) != 1 {
		t.Fatalf("page = %v with %d runs, want the whole thread and one run",
			pageItemIDs(page), len(page.Runs))
	}
	trimmed := page.TrimShipped(2, 5)
	if len(trimmed.Runs) != 0 {
		t.Errorf("run survived with no shipped rows: %+v", trimmed.Runs)
	}
	if trimmed.OldestCursor.ItemID != ids[2] {
		t.Errorf("oldest cursor = %s, want %s", trimmed.OldestCursor.ItemID, ids[2])
	}
	if !trimmed.HasMoreOlder {
		t.Error("the dropped run is older history and must be reported")
	}
}

func parseTestDigest(t *testing.T, digest string) uint64 {
	t.Helper()
	bits, err := strconv.ParseUint(digest, 16, 64)
	if err != nil {
		t.Fatalf("parse digest %q: %v", digest, err)
	}
	return bits
}

// TestImportedRowsClassifyThroughTheirOwnArm: run membership and the
// file-change count both come from the PAYLOAD, and imported history
// resolves its payload through a different physical arm with a local
// overlay on top. A page over imported rows must classify them exactly as
// it classifies local ones, through the same overlay rule.
func TestImportedRowsClassifyThroughTheirOwnArm(t *testing.T) {
	s := newTestStore(t)
	newImportTargetThread(t, s, "imp")

	const base = 1_700_000_000_000
	row := func(id string, index int, kind, tool string, payload *Payload) ImportRow {
		return ImportRow{
			Item: Item{
				ID: id, TurnIndex: 0, ItemIndex: index,
				Kind: kind, Role: "assistant", Status: "completed", Summary: id,
				ToolName: tool, CreatedAt: base + int64(index), UpdatedAt: base + int64(index),
				PayloadID: payloadIDOf(payload),
			},
			Payload: payload,
		}
	}
	diff := &Payload{
		ID: "pay-edit", Kind: "diff", CreatedAt: base,
		Meta: `{"inlineDiff":{"totalFiles":3}}`, Data: []byte("patch"),
	}
	plan := &Payload{ID: "pay-plan", Kind: "proposed_plan", CreatedAt: base, Meta: "{}", Data: []byte("plan")}

	// One long run whose OLDEST member is a file-change tool, so the run
	// window leaves it unshipped and its count has to reach the reader
	// through the stub; then a proposed_plan payload breaking the run.
	rows := []ImportRow{
		row("i-ask", 0, "user_text", "", nil),
		row("i-edit", 1, "tool_call", "Edit", diff),
	}
	for i := 0; i < 12; i++ {
		rows = append(rows, row(fmt.Sprintf("i-tool-%02d", i), 2+i, "tool_call", "Bash", nil))
	}
	rows = append(rows,
		row("i-plan", 14, "tool_call", "ExitPlanMode", plan),
		row("i-after", 15, "tool_call", "Grep", nil),
	)
	if err := s.ApplyImportBatch("imp", ImportBatch{
		Turns: []Turn{{TurnID: "imp:0", ThreadID: "imp", TurnIndex: 0, StartedAt: base}},
		Rows:  rows,
	}); err != nil {
		t.Fatalf("apply import batch: %v", err)
	}

	const runWindow = 10
	page, err := s.ListThreadSliceAround(context.Background(), "imp", "", 200, RunShipPolicy{WindowRows: runWindow}, TimelineSelection{})
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	if len(page.Runs) != 2 {
		t.Fatalf("classified %d runs over imported rows, want 2: %+v", len(page.Runs), page.Runs)
	}
	if page.Runs[0].FirstItemID != "i-edit" || page.Runs[0].MemberCount != 13 {
		t.Fatalf("first run = %s with %d members, want i-edit with 13",
			page.Runs[0].FirstItemID, page.Runs[0].MemberCount)
	}
	if page.Runs[1].FirstItemID != "i-after" {
		t.Errorf("second run = %s, want i-after: the imported proposed_plan payload must break the run",
			page.Runs[1].FirstItemID)
	}
	if page.Runs[0].UnshippedBefore != 3 {
		t.Fatalf("unshipped before = %d, want the 3 members outside the run window",
			page.Runs[0].UnshippedBefore)
	}
	if got := groupRows(page.Runs[0], ActivityRunGroupKey{Kind: "tool_call", ToolName: "Edit"}); got != 3 {
		t.Errorf("imported Edit counted %d display rows, want 3 from its imported inlineDiff", got)
	}

	// A local payload row shadows the imported one; the scan resolves it
	// the same way queryHydratedTimelineItems does.
	if err := s.UpdatePayloadMeta("imp", "pay-edit", `{"inlineDiff":{"totalFiles":7}}`); err != nil {
		t.Fatalf("overlay the imported payload: %v", err)
	}
	page, err = s.ListThreadSliceAround(context.Background(), "imp", "", 200, RunShipPolicy{WindowRows: runWindow}, TimelineSelection{})
	if err != nil {
		t.Fatalf("window after the overlay: %v", err)
	}
	if got := groupRows(page.Runs[0], ActivityRunGroupKey{Kind: "tool_call", ToolName: "Edit"}); got != 7 {
		t.Errorf("after the overlay the Edit counted %d display rows, want 7", got)
	}
}

func payloadIDOf(payload *Payload) string {
	if payload == nil {
		return ""
	}
	return payload.ID
}

func groupRows(stub ActivityRunStub, key ActivityRunGroupKey) int {
	for _, group := range stub.UnshippedGroups {
		if group.ActivityRunGroupKey == key {
			return group.Rows
		}
	}
	return 0
}

// TestTrimShippedKeepsTheNewestRunningRowPerSide: the running edge a
// fold claims is decided by fold ORDER, and the rule is the same on both
// sides — the newest dropped running row is the one that stands, because
// that is the row the header would name if every row were loaded.
func TestTrimShippedKeepsTheNewestRunningRowPerSide(t *testing.T) {
	s := newTestStore(t)
	// Running rows at 3, 4 (older side of the kept span) and 26, 27
	// (newer side): the newest of each pair must win.
	spec := []byte(runSpec(30))
	for _, at := range []int{3, 4, 26, 27} {
		spec[at] = 'r'
	}
	ids := seedRunThread(t, s, "t", string(spec))

	page, err := s.ListThreadSliceAround(context.Background(), "t", ids[15], 60, RunShipPolicy{WindowRows: 30}, TimelineSelection{})
	if err != nil {
		t.Fatalf("anchored slice: %v", err)
	}
	if got := pageItemIDs(page); got[0] != ids[1] || got[len(got)-1] != ids[31] {
		t.Fatalf("page = %v, want the whole run shipped", got)
	}
	stub := onlyRun(t, page)
	if stub.RunningBefore != nil || stub.RunningAfter != nil {
		t.Fatalf("a fully shipped run has no unshipped running edge: %+v", stub)
	}

	// Keep t10..t20 (Items index 10..20 since ids[1] is Items[0]).
	trimmed := page.TrimShipped(9, 20)
	folded := onlyRun(t, trimmed)
	if folded.RunningBefore == nil || folded.RunningBefore.ToolName != runningToolName(4) {
		t.Errorf("running before = %+v, want the newest dropped older row %s", folded.RunningBefore, ids[4])
	}
	if folded.RunningAfter == nil || folded.RunningAfter.ToolName != runningToolName(27) {
		t.Errorf("running after = %+v, want the newest dropped newer row %s", folded.RunningAfter, ids[27])
	}
}

// TestAnchoredPageCentersOnTheRowAChildAnchorRendersInside: a subagent
// child is a valid anchor (a saved scroll position inside a card) but is
// never a page row, so the anchor run centers on the newest member at or
// before the child's coordinate — the row the card renders under.
func TestAnchoredPageCentersOnTheRowAChildAnchorRendersInside(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateThread(makeThread("t", "claude")); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	// Members at even item indexes so a child can sit between two of them.
	var ids []string
	for i := 0; i < 40; i++ {
		item := Item{
			ID: "t" + strconv.Itoa(i), ThreadID: "t", TurnIndex: 0, ItemIndex: 2 * i,
			Kind: "tool_call", ToolName: "Bash", Role: "assistant", Status: "completed",
			Summary: "t" + strconv.Itoa(i), CreatedAt: int64(i + 1),
		}
		if err := insertCarded(s, item); err != nil {
			t.Fatalf("insert %s: %v", item.ID, err)
		}
		ids = append(ids, item.ID)
	}
	child := Item{
		ID: "child", ThreadID: "t", TurnIndex: 0, ItemIndex: 2*20 + 1, ParentID: ids[20],
		Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed",
		Summary: "child", CreatedAt: 100,
	}
	if err := insertCarded(s, child); err != nil {
		t.Fatalf("insert child: %v", err)
	}

	page, err := s.ListThreadSliceAround(context.Background(), "t", child.ID, 10, RunShipPolicy{WindowRows: 10}, TimelineSelection{})
	if err != nil {
		t.Fatalf("slice around child: %v", err)
	}
	stub := onlyRun(t, page)
	if stub.LoadedFirstItemID != ids[15] || stub.LoadedLastItemID != ids[24] {
		t.Fatalf("span = %s..%s, want %s..%s centered on the child's parent",
			stub.LoadedFirstItemID, stub.LoadedLastItemID, ids[15], ids[24])
	}
	if len(page.Items) != 10 {
		t.Fatalf("page ships %d rows, want the 10 centered members and never the child", len(page.Items))
	}
}

func TestCollapsedRunsShipOneMemberAndKeepExactStubs(t *testing.T) {
	s := newTestStore(t)
	// Two historical runs separated by prose, a lone agent message, and a tail run.
	ids := seedRunThread(t, s, "t", "pttttp"+strings.Repeat("t", 12)+"pmp"+strings.Repeat("t", 8))
	// Indices:
	// 0: p0
	// 1..4: run1 (4 tools)
	// 5: p5
	// 6..17: run2 (12 tools)
	// 18: p18
	// 19: m19 (lone agent message)
	// 20: p20
	// 21..28: run3 (8 tools, tail)

	t.Run("tail open ships tail run and one newest anchor per historical run", func(t *testing.T) {
		page, err := s.ListThreadSliceAround(context.Background(), "t", "", 200, RunShipPolicy{
			WindowRows:   30,
			CollapseRuns: true,
			OpenTailRun:  true,
		}, TimelineSelection{})
		if err != nil {
			t.Fatalf("collapsed tail slice: %v", err)
		}
		assertPageAccounts(t, s, "t", page, ids)
		// Prose (p0, p5, p18, p20) + 1 anchor each for run1 (t4), run2 (t17) + lone agent message (m19) + tail run (t21..t28) = 15 rows.
		if got := len(page.Items); got != 15 {
			t.Fatalf("shipped %d rows (%v), want 15", got, pageItemIDs(page))
		}
		if len(page.Runs) != 4 {
			t.Fatalf("runs = %d, want 4", len(page.Runs))
		}
		for _, stub := range page.Runs[:2] {
			if stub.LoadedFirstItemID != stub.LastItemID || stub.LoadedLastItemID != stub.LastItemID {
				t.Errorf("historical run %s shipped %s..%s, want single newest member %s",
					stub.FirstItemID, stub.LoadedFirstItemID, stub.LoadedLastItemID, stub.LastItemID)
			}
			if stub.UnshippedBefore != stub.MemberCount-1 || stub.UnshippedAfter != 0 {
				t.Errorf("historical run %s unshipped = %d/%d, want %d/0",
					stub.FirstItemID, stub.UnshippedBefore, stub.UnshippedAfter, stub.MemberCount-1)
			}
		}
		// Run 3 (lone agent message) ships its sole member.
		if page.Runs[2].LoadedFirstItemID != ids[19] || page.Runs[2].LoadedLastItemID != ids[19] {
			t.Errorf("lone agent message run shipped %s..%s, want %s",
				page.Runs[2].LoadedFirstItemID, page.Runs[2].LoadedLastItemID, ids[19])
		}
		// Tail run ships all 8 members because OpenTailRun is true.
		if page.Runs[3].LoadedFirstItemID != ids[21] || page.Runs[3].LoadedLastItemID != ids[28] {
			t.Errorf("tail run shipped %s..%s, want %s..%s",
				page.Runs[3].LoadedFirstItemID, page.Runs[3].LoadedLastItemID, ids[21], ids[28])
		}
	})

	t.Run("tail collapsed ships one newest member for tail run too", func(t *testing.T) {
		page, err := s.ListThreadSliceAround(context.Background(), "t", "", 200, RunShipPolicy{
			WindowRows:   30,
			CollapseRuns: true,
			OpenTailRun:  false,
		}, TimelineSelection{})
		if err != nil {
			t.Fatalf("collapsed tail-closed slice: %v", err)
		}
		assertPageAccounts(t, s, "t", page, ids)
		// Prose (4) + 1 anchor for run1, run2, m19, run3 = 8 rows.
		if got := len(page.Items); got != 8 {
			t.Fatalf("shipped %d rows (%v), want 8", got, pageItemIDs(page))
		}
		tailStub := page.Runs[3]
		if tailStub.LoadedFirstItemID != ids[28] || tailStub.LoadedLastItemID != ids[28] || tailStub.UnshippedBefore != 7 {
			t.Fatalf("tail stub = %+v, want newest anchor %s with unshippedBefore=7", tailStub, ids[28])
		}
		// Expanding a 1-shipped run fetches earlier members before its anchor cleanly.
		expanded, err := s.ListActivityRunMembers(context.Background(), "t", ActivityRunMembersRequest{
			RunFirstItemID:    tailStub.FirstItemID,
			Direction:         "before",
			LoadedFirstItemID: tailStub.LoadedFirstItemID,
			LoadedLastItemID:  tailStub.LoadedLastItemID,
			Limit:             5,
		})
		if err != nil {
			t.Fatalf("ListActivityRunMembers before anchor: %v", err)
		}
		if got := collectIDs(expanded.Items); !reflect.DeepEqual(got, ids[23:28]) {
			t.Fatalf("expanded items = %v, want %v", got, ids[23:28])
		}
		if expanded.Stub.UnshippedBefore != 2 || expanded.Stub.UnshippedAfter != 0 {
			t.Errorf("expanded stub unshipped = %d/%d, want 2/0",
				expanded.Stub.UnshippedBefore, expanded.Stub.UnshippedAfter)
		}
	})

	t.Run("anchor inside collapsed run ships centered window", func(t *testing.T) {
		page, err := s.ListThreadSliceAround(context.Background(), "t", ids[10], 200, RunShipPolicy{
			WindowRows:   10,
			CollapseRuns: true,
			OpenTailRun:  false,
		}, TimelineSelection{})
		if err != nil {
			t.Fatalf("anchored collapsed slice: %v", err)
		}
		assertPageAccounts(t, s, "t", page, ids)
		run2 := page.Runs[1]
		if run2.LoadedFirstItemID == "" || run2.LoadedLastItemID == "" {
			t.Fatalf("anchored run %s was not shipped", run2.FirstItemID)
		}
		if run2.UnshippedBefore+run2.UnshippedAfter != 2 {
			t.Errorf("anchored run unshipped = %d+%d, want 2", run2.UnshippedBefore, run2.UnshippedAfter)
		}
		// Other runs stay 1-member collapsed.
		if page.Runs[0].LoadedFirstItemID != page.Runs[0].LastItemID || page.Runs[3].LoadedFirstItemID != page.Runs[3].LastItemID {
			t.Errorf("non-anchor runs should ship only 1 member: r0=%s..%s r3=%s..%s",
				page.Runs[0].LoadedFirstItemID, page.Runs[0].LoadedLastItemID,
				page.Runs[3].LoadedFirstItemID, page.Runs[3].LoadedLastItemID)
		}
	})

	t.Run("TrimShipped drops runs whose anchor item leaves the slice", func(t *testing.T) {
		page, err := s.ListThreadSliceAround(context.Background(), "t", "", 200, RunShipPolicy{
			WindowRows:   30,
			CollapseRuns: true,
			OpenTailRun:  false,
		}, TimelineSelection{})
		if err != nil {
			t.Fatalf("collapsed slice: %v", err)
		}
		// Items are [p0, t4, p5, t17, p18, m19, p20, t28]. Keeping [2:8] drops p0 and run1,
		// keeps p5, run2 (t17), p18, m19, p20, and run3 (t28).
		trimmed := page.TrimShipped(2, len(page.Items))
		assertPageAccounts(t, s, "t", trimmed, ids[5:])
		if len(trimmed.Runs) != 3 {
			t.Fatalf("trimmed runs = %d, want 3 (run2, m19, run3)", len(trimmed.Runs))
		}
		if trimmed.Runs[0].FirstItemID != ids[6] || trimmed.Runs[2].FirstItemID != ids[21] {
			t.Errorf("trimmed runs = %s..%s, want %s..%s",
				trimmed.Runs[0].FirstItemID, trimmed.Runs[2].FirstItemID, ids[6], ids[21])
		}
	})

	t.Run("running non-post run still ships bounded members under CollapseRuns", func(t *testing.T) {
		sRun := newTestStore(t)
		if err := sRun.CreateThread(makeThread("t-live", "claude")); err != nil {
			t.Fatal(err)
		}
		for i, item := range []Item{
			{ID: "u0", ThreadID: "t-live", TurnIndex: 0, ItemIndex: 0, Kind: "user_text", Role: "user", Status: "completed", Summary: "go"},
			{ID: "t1", ThreadID: "t-live", TurnIndex: 0, ItemIndex: 1, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "t2", ThreadID: "t-live", TurnIndex: 0, ItemIndex: 2, Kind: "thinking", Role: "assistant", Status: "running"},
		} {
			item.CreatedAt = int64(i + 1)
			if err := insertCarded(sRun, item); err != nil {
				t.Fatal(err)
			}
		}
		page, err := sRun.ListThreadSliceAround(context.Background(), "t-live", "", 80, RunShipPolicy{WindowRows: 30, CollapseRuns: true,
			OpenTailRun: false}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		if len(page.Runs) != 1 || page.Runs[0].LoadedFirstItemID != "t1" || page.Runs[0].LoadedLastItemID != "t2" {
			t.Fatalf("running non-post run did not ship all active members: %+v", page.Runs)
		}
	})

	t.Run("collapsed run suppresses same-run redundant command bell while preserving physical counts and monitor bells", func(t *testing.T) {
		sBell := newTestStore(t)
		if err := sBell.CreateThread(makeThread("t-bell", "claude")); err != nil {
			t.Fatal(err)
		}
		items := []Item{
			{ID: "u0", ThreadID: "t-bell", TurnIndex: 0, ItemIndex: 0, Kind: "user_text", Role: "user", Status: "completed", Summary: "run bg"},
			// Same-run completed Bash + redundant notification (task-1) + watch_task Monitor bell (task-watch).
			{ID: "b1", ThreadID: "t-bell", TurnIndex: 0, ItemIndex: 1, Kind: "tool_call", ToolName: "Bash", Role: "assistant", Status: "completed", Meta: `{"task_id":"task-1"}`},
			{ID: "n1", ThreadID: "t-bell", TurnIndex: 0, ItemIndex: 2, Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed", Meta: `{"task_id":"task-1"}`},
			{ID: "mw", ThreadID: "t-bell", TurnIndex: 0, ItemIndex: 3, Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed", Meta: `{"task_id":"task-watch","watch_task":true}`},
			// Prose separating run 1 from run 2.
			{ID: "a0", ThreadID: "t-bell", TurnIndex: 0, ItemIndex: 4, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "done"},
			// Run 2 carries an unrelated Read followed by a cross-run hideable bell for task-1.
			{ID: "r2", ThreadID: "t-bell", TurnIndex: 1, ItemIndex: 0, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "n2", ThreadID: "t-bell", TurnIndex: 1, ItemIndex: 1, Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed", Meta: `{"task_id":"task-1"}`},
			{ID: "a1", ThreadID: "t-bell", TurnIndex: 1, ItemIndex: 2, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "later"},
		}
		for i, it := range items {
			it.CreatedAt = int64(i + 1)
			if err := insertCarded(sBell, it); err != nil {
				t.Fatal(err)
			}
		}
		page, err := sBell.ListThreadSliceAround(context.Background(), "t-bell", "", 80, RunShipPolicy{WindowRows: 30, CollapseRuns: true,
			OpenTailRun: false}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		if len(page.Runs) != 2 {
			t.Fatalf("runs = %d, want 2", len(page.Runs))
		}
		run1, run2 := page.Runs[0], page.Runs[1]
		// Run 1 ships its newest non-hideable member (mw); b1 and n1 stay unshipped before it.
		if run1.MemberCount != 3 || run1.LoadedFirstItemID != "mw" || run1.UnshippedBefore != 2 || run1.UnshippedAfter != 0 {
			t.Fatalf("run1 = %+v, want loaded=mw unshipped=2/0", run1)
		}
		// Unshipped groups count Bash=1 and suppress same-run redundant n1 (0 notification rows unshipped).
		notifRows := 0
		for _, g := range run1.UnshippedGroups {
			if g.Kind == "notification" {
				notifRows += g.Rows
			}
		}
		if notifRows != 0 {
			t.Fatalf("run1 unshipped notification display rows = %d (groups=%+v), want 0 (n1 suppressed, mw shipped)", notifRows, run1.UnshippedGroups)
		}
		if !reflect.DeepEqual(run1.UnshippedCoveredTasks, map[string]string{"task-1": "b1"}) {
			t.Fatalf("run1 UnshippedCoveredTasks = %v, want map[task-1:b1]", run1.UnshippedCoveredTasks)
		}
		if len(run1.UnshippedHideableBellTaskIDs) != 0 {
			t.Fatalf("run1 UnshippedHideableBellTaskIDs = %v, want empty", run1.UnshippedHideableBellTaskIDs)
		}
		// Run 2 ships non-hideable r2 together with trailing bell n2 (bounded by
		// WindowRows) so cross-run bell suppression leaves r2 visible with
		// UnshippedAfter == 0 (no phantom "1 later" button).
		if run2.LoadedFirstItemID != "r2" || run2.LoadedLastItemID != "n2" || run2.UnshippedAfter != 0 {
			t.Fatalf("run2 = %+v, want loaded=r2..n2 unshippedAfter=0", run2)
		}
		if len(run2.UnshippedHideableBellTaskIDs) != 0 {
			t.Fatalf("run2 UnshippedHideableBellTaskIDs = %v, want empty (n2 shipped)", run2.UnshippedHideableBellTaskIDs)
		}
	})

	t.Run("taskless warning and uncovered task notification stay visible with zero unshippedAfter", func(t *testing.T) {
		sWarn := newTestStore(t)
		if err := sWarn.CreateThread(makeThread("t-warn", "claude")); err != nil {
			t.Fatal(err)
		}
		items := []Item{
			// Run 1: Read followed by a taskless warning (permission_denied).
			{ID: "r1", ThreadID: "t-warn", TurnIndex: 0, ItemIndex: 0, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "w1", ThreadID: "t-warn", TurnIndex: 0, ItemIndex: 1, Kind: "notification", ToolName: "permission_denied", Role: "system", Status: "completed", Summary: "denied"},
			{ID: "a0", ThreadID: "t-warn", TurnIndex: 0, ItemIndex: 2, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "ok"},
			// Run 2: Read followed by an uncovered task_notification.
			{ID: "r2", ThreadID: "t-warn", TurnIndex: 1, ItemIndex: 0, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "u2", ThreadID: "t-warn", TurnIndex: 1, ItemIndex: 1, Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed", Meta: `{"task_id":"uncovered-task"}`},
			{ID: "a1", ThreadID: "t-warn", TurnIndex: 1, ItemIndex: 2, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "done"},
		}
		for i, it := range items {
			it.CreatedAt = int64(i + 1)
			if err := insertCarded(sWarn, it); err != nil {
				t.Fatal(err)
			}
		}
		page, err := sWarn.ListThreadSliceAround(context.Background(), "t-warn", "", 80, RunShipPolicy{WindowRows: 30, CollapseRuns: true}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		if len(page.Runs) != 2 {
			t.Fatalf("runs = %d, want 2", len(page.Runs))
		}
		// Run 1: taskless warning w1 is NOT a hideable command bell -> shipped as anchor with UnshippedAfter == 0.
		if page.Runs[0].LoadedFirstItemID != "w1" || page.Runs[0].LoadedLastItemID != "w1" || page.Runs[0].UnshippedAfter != 0 {
			t.Fatalf("run1 = %+v, want loaded=w1..w1 unshippedAfter=0", page.Runs[0])
		}
		// Run 2: uncovered task bell ships alongside r2 with UnshippedAfter == 0.
		if page.Runs[1].LoadedFirstItemID != "r2" || page.Runs[1].LoadedLastItemID != "u2" || page.Runs[1].UnshippedAfter != 0 {
			t.Fatalf("run2 = %+v, want loaded=r2..u2 unshippedAfter=0", page.Runs[1])
		}
	})

	t.Run("trailing same-run covered bell ships alongside its covering command without phantom unshippedAfter", func(t *testing.T) {
		sTrail := newTestStore(t)
		if err := sTrail.CreateThread(makeThread("t-trail", "claude")); err != nil {
			t.Fatal(err)
		}
		items := []Item{
			{ID: "r0", ThreadID: "t-trail", TurnIndex: 0, ItemIndex: 0, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "b1", ThreadID: "t-trail", TurnIndex: 0, ItemIndex: 1, Kind: "tool_call", ToolName: "Bash", Role: "assistant", Status: "completed", Meta: `{"task_id":"task-trail"}`},
			{ID: "n1", ThreadID: "t-trail", TurnIndex: 0, ItemIndex: 2, Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed", Meta: `{"task_id":"task-trail"}`},
			{ID: "a0", ThreadID: "t-trail", TurnIndex: 0, ItemIndex: 3, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "done"},
		}
		for i, it := range items {
			it.CreatedAt = int64(i + 1)
			if err := insertCarded(sTrail, it); err != nil {
				t.Fatal(err)
			}
		}
		page, err := sTrail.ListThreadSliceAround(context.Background(), "t-trail", "", 80, RunShipPolicy{WindowRows: 30, CollapseRuns: true}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		stub := onlyRun(t, page)
		if stub.LoadedFirstItemID != "b1" || stub.LoadedLastItemID != "n1" || stub.UnshippedAfter != 0 || stub.UnshippedBefore != 1 {
			t.Fatalf("trailing covered bell stub = %+v, want loaded=b1..n1 unshipped=1/0", stub)
		}
	})

	t.Run("detached launch failure across prose propagates via compact stub ids while parked stop does not", func(t *testing.T) {
		sDet := newTestStore(t)
		if err := sDet.CreateThread(makeThread("t-det", "claude")); err != nil {
			t.Fatal(err)
		}
		items := []Item{
			// Run 1: two settled detached Agent launches + trailing Read (so both launches are unshipped).
			{ID: "ag1", ThreadID: "t-det", TurnIndex: 0, ItemIndex: 0, Kind: "tool_call", ToolName: "Agent", Role: "assistant", Status: "running", IsBackground: true, Meta: `{"live_background_active":false}`},
			{ID: "ag2", ThreadID: "t-det", TurnIndex: 0, ItemIndex: 1, Kind: "tool_call", ToolName: "Agent", Role: "assistant", Status: "running", IsBackground: true, Meta: `{"live_background_active":false}`},
			{ID: "r1", ThreadID: "t-det", TurnIndex: 0, ItemIndex: 2, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "a0", ThreadID: "t-det", TurnIndex: 0, ItemIndex: 3, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "wait"},
			// Run 2: errored ending completion for ag1, parked stop for ag2, plus trailing Read (so completions are unshipped).
			{ID: "c1", ThreadID: "t-det", TurnIndex: 1, ItemIndex: 0, Kind: "tool_completion", ToolName: "Agent", CompletionOf: "ag1", Role: "assistant", Status: "errored"},
			{ID: "c2", ThreadID: "t-det", TurnIndex: 1, ItemIndex: 1, Kind: "tool_completion", ToolName: "Agent", CompletionOf: "ag2", Role: "assistant", Status: "parked"},
			{ID: "r2", ThreadID: "t-det", TurnIndex: 1, ItemIndex: 2, Kind: "tool_call", ToolName: "Read", Role: "assistant", Status: "completed"},
			{ID: "a1", ThreadID: "t-det", TurnIndex: 1, ItemIndex: 3, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "after"},
		}
		for i, it := range items {
			it.CreatedAt = int64(i + 1)
			if err := insertCarded(sDet, it); err != nil {
				t.Fatal(err)
			}
		}
		page, err := sDet.ListThreadSliceAround(context.Background(), "t-det", "", 80, RunShipPolicy{WindowRows: 30, CollapseRuns: true}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		if len(page.Runs) != 2 {
			t.Fatalf("runs = %d, want 2", len(page.Runs))
		}
		run1, run2 := page.Runs[0], page.Runs[1]
		if !reflect.DeepEqual(run1.UnshippedDetachedLaunchIDs, []string{"ag1", "ag2"}) {
			t.Fatalf("run1 UnshippedDetachedLaunchIDs = %v, want [ag1 ag2]", run1.UnshippedDetachedLaunchIDs)
		}
		if !reflect.DeepEqual(run2.UnshippedFailedCompletionOf, []string{"ag1"}) {
			t.Fatalf("run2 UnshippedFailedCompletionOf = %v, want [ag1] (parked ag2 excluded)", run2.UnshippedFailedCompletionOf)
		}
	})

	t.Run("run with many covered bells plus one Monitor notice ships the Monitor notice even above WindowRows", func(t *testing.T) {
		sLone := newTestStore(t)
		if err := sLone.CreateThread(makeThread("t-lone-bell", "claude")); err != nil {
			t.Fatal(err)
		}
		items := []Item{
			{ID: "u0", ThreadID: "t-lone-bell", TurnIndex: 0, ItemIndex: 0, Kind: "user_text", Role: "user", Status: "completed", Summary: "run"},
			{ID: "b1", ThreadID: "t-lone-bell", TurnIndex: 0, ItemIndex: 1, Kind: "tool_call", ToolName: "Bash", Role: "assistant", Status: "completed", Meta: `{"task_id":"task-lone"}`},
			{ID: "a0", ThreadID: "t-lone-bell", TurnIndex: 0, ItemIndex: 2, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "prose"},
			// Monitor notice followed by 12 hideable command bells (> WindowRows=10).
			{ID: "mw", ThreadID: "t-lone-bell", TurnIndex: 1, ItemIndex: 0, Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed", Summary: "Monitor: build passed", Meta: `{"task_id":"task-mon","watch_task":true}`},
		}
		for k := 1; k <= 12; k++ {
			items = append(items, Item{
				ID: fmt.Sprintf("n%d", k), ThreadID: "t-lone-bell", TurnIndex: 1, ItemIndex: k,
				Kind: "notification", ToolName: "task_notification", Role: "system", Status: "completed",
				Meta: `{"task_id":"task-lone"}`,
			})
		}
		items = append(items, Item{ID: "a1", ThreadID: "t-lone-bell", TurnIndex: 1, ItemIndex: 13, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "after"})
		for i, it := range items {
			it.CreatedAt = int64(i + 1)
			if err := insertCarded(sLone, it); err != nil {
				t.Fatal(err)
			}
		}
		page, err := sLone.ListThreadSliceAround(context.Background(), "t-lone-bell", "", 80, RunShipPolicy{WindowRows: 10, CollapseRuns: true}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		shipped := map[string]bool{}
		for _, it := range page.Items {
			shipped[it.ID] = true
		}
		if !shipped["mw"] {
			t.Fatalf("expected Monitor notice mw to ship as the lone non-hideable anchor, got %v", shipped)
		}
		if !shipped["b1"] {
			t.Fatalf("expected 1-member run b1 to ship its sole member, got %v", shipped)
		}
	})

	t.Run("walkUnitsOlder bounds scanned rows across many collapsed runs", func(t *testing.T) {
		sScan := newTestStore(t)
		if err := sScan.CreateThread(makeThread("t-many", "claude")); err != nil {
			t.Fatal(err)
		}
		// 40 turns x (user + 50 tools + assistant) = 2,080 rows.
		tx, err := sScan.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		seq := int64(1)
		for turn := 0; turn < 40; turn++ {
			if _, err := tx.Exec(`INSERT INTO items(id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("u-%d", turn), "t-many", turn, 0, "user_text", "user", "completed", "ask", "{}", seq, seq); err != nil {
				t.Fatal(err)
			}
			seq++
			for k := 1; k <= 50; k++ {
				if _, err := tx.Exec(`INSERT INTO items(id, thread_id, turn_index, item_index, kind, role, status, tool_name, summary, meta, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
					fmt.Sprintf("t-%d-%d", turn, k), "t-many", turn, k, "tool_call", "assistant", "completed", "Read", "read", "{}", seq, seq); err != nil {
					t.Fatal(err)
				}
				seq++
			}
			if _, err := tx.Exec(`INSERT INTO items(id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("a-%d", turn), "t-many", turn, 51, "assistant_text", "assistant", "completed", "ok", "{}", seq, seq); err != nil {
				t.Fatal(err)
			}
			seq++
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		page, err := sScan.ListThreadSliceAround(context.Background(), "t-many", "", 200, RunShipPolicy{WindowRows: 30, CollapseRuns: true,
			OpenTailRun: false}, TimelineSelection{})
		if err != nil {
			t.Fatalf("slice: %v", err)
		}
		if !page.HasMoreOlder {
			t.Fatalf("expected scanned-row ceiling to stop before all 40 turns; got oldestTurn=%d", page.OldestTurnIndex)
		}
		// 200 budget -> maxWalkScannedRows=800 -> ~16 turns (~832 rows), well below all 40 turns (2,080 rows).
		if len(page.Runs) > 20 {
			t.Fatalf("page admitted %d 50-row runs (too many scanned rows), want <= 20", len(page.Runs))
		}
	})
}

func BenchmarkGiant5kRunSlice(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.db")
	if err := copyTestStoreTemplate(b, path); err != nil {
		b.Fatal(err)
	}
	s, err := New(path)
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	if err := s.CreateThread(makeThread("t-5k", "claude")); err != nil {
		b.Fatalf("create thread: %v", err)
	}
	editMeta := `{"toolName":"Edit","input":{"file_path":"src/a.ts","old_string":"` + strings.Repeat("a", 1800) + `","new_string":"` + strings.Repeat("b", 2400) + `"}}`
	editPayloadMeta := `{"itemType":"file_change","title":"Edited src/a.ts","preview":"` + strings.Repeat("p", 1100) + `","inlineDiff":{"availability":"exact_patch","insertions":18,"deletions":7,"files":[{"path":"src/a.ts","kind":"modified","insertions":18,"deletions":7,"previewPatch":"` + strings.Repeat("d", 900) + `","previewLineCount":30,"previewTruncated":true}]}}`
	readPayloadMeta := `{"path":"src/a.ts","lines":180,"preview":"` + strings.Repeat("r", 600) + `"}`
	bashMeta := `{"toolName":"Bash","input":{"command":"go test # ` + strings.Repeat("c", 900) + `"}}`
	bashPayloadMeta := `{"command":"go test","exitCode":0,"preview":"` + strings.Repeat("o", 1200) + `"}`
	payloadData := []byte(strings.Repeat("x", 2000))

	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 5100; i++ {
		turn := i / 50
		idx := i % 50
		id := fmt.Sprintf("i-%d", i)
		pid := ""
		kind, toolName, meta, pKind, pMeta := "thinking", "", "{}", "", ""
		switch i % 4 {
		case 1:
			kind, toolName, meta, pid, pKind, pMeta = "tool_call", "Read", `{"toolName":"Read","input":{"file_path":"src/a.ts"}}`, "p-"+id, "file", readPayloadMeta
		case 2:
			kind, toolName, meta, pid, pKind, pMeta = "tool_call", "Edit", editMeta, "p-"+id, "diff", editPayloadMeta
		case 3:
			kind, toolName, meta, pid, pKind, pMeta = "tool_call", "Bash", bashMeta, "p-"+id, "command_output", bashPayloadMeta
		}
		if pid != "" {
			if _, err := tx.Exec(`INSERT INTO payloads(thread_id, id, kind, meta, data, created_at) VALUES (?,?,?,?,?,?)`,
				"t-5k", pid, pKind, pMeta, payloadData, int64(i+1)); err != nil {
				b.Fatal(err)
			}
		}
		var pidArg any
		if pid != "" {
			pidArg = pid
		}
		if _, err := tx.Exec(`INSERT INTO items(id, thread_id, turn_index, item_index, kind, role, status, summary, payload_id, tool_name, meta, created_at, updated_at, rev) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "t-5k", turn, idx, kind, "assistant", "completed", "summary", pidArg, toolName, meta, int64(i+1), int64(i+1), int64(i+1)); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO items(id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at, rev) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		"final", "t-5k", 200, 0, "assistant_text", "assistant", "completed", "done", "{}", 99999, 99999, 99999); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.ListThreadSliceAround(context.Background(), "t-5k", "", 200, RunShipPolicy{WindowRows: 30, CollapseRuns: true}, TimelineSelection{}); err != nil {
			b.Fatal(err)
		}
	}
}
