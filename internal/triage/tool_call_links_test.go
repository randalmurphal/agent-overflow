package triage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil/waitfor"
)

// itemEvents returns the provider:item_event emissions in a window, in
// order: a write to a background launch also sends its tray row, on
// provider:background_tray.
func itemEvents(events []emitted) []emitted {
	var out []emitted
	for _, e := range events {
		if e.eventName == eventchan.ProviderItemEvent.String() {
			out = append(out, e)
		}
	}
	return out
}

// itemUpserts returns the item upserts in an emission window, in order.
func itemUpserts(events []emitted) []store.Item {
	var rows []store.Item
	for _, e := range events {
		evt, ok := e.data.(ItemStreamEvent)
		if !ok || evt.Action != itemStreamActionUpsert || evt.Item == nil {
			continue
		}
		rows = append(rows, *evt.Item)
	}
	return rows
}

// seedAgentChain writes two nested agent launches straight to the store,
// as a session resumed after they were persisted finds them: agent-1 at
// the top level of turn 0 and agent-2 inside it.
func seedAgentChain(t *testing.T, st *store.Store, threadID string) {
	t.Helper()
	for _, row := range []store.Item{
		{ID: "agent-1", ThreadID: threadID, TurnIndex: 0, Kind: itemKindToolCall, Role: "assistant",
			Status: statusRunning, ToolName: "Agent", Summary: "Agent: outer", IsBackground: true, CreatedAt: 1, UpdatedAt: 1},
		{ID: "agent-2", ThreadID: threadID, TurnIndex: 0, Kind: itemKindToolCall, Role: "assistant",
			Status: statusRunning, ToolName: "Agent", Summary: "Agent: inner", ParentID: "agent-1", IsBackground: true, CreatedAt: 1, UpdatedAt: 1},
	} {
		if _, err := appendSeed(st, row); err != nil {
			t.Fatalf("seed %s: %v", row.ID, err)
		}
	}
}

// TestSubagentToolEventReadsItsRowOnce pins the store reads one live
// subagent tool call costs, with and without an open turn. Each event
// reads its own row once (the launch lookup, the completion's launch);
// every other read is a fixed, cheap one named below. The parent chain
// and the scope's turn come from the tool-call links after the first
// event pays one read per ancestor the session had not seen. Only the
// agent's first row pushes an anchor synchronously, the one whose card
// it opens, for one more read per parent per session; every later event
// pushes exactly its own row, and the anchors follow at the quiet point.
func TestSubagentToolEventReadsItsRowOnce(t *testing.T) {
	for _, openTurn := range []bool{false, true} {
		t.Run(fmt.Sprintf("openTurn=%v", openTurn), func(t *testing.T) {
			router, st, emissions := newTestRouter(t)
			createTestThread(t, st, "t1")
			seedAgentChain(t, st, "t1")
			if openTurn {
				if err := router.Handle(provider.ProviderEvent{
					Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1, Timestamp: time.Now(),
				}); err != nil {
					t.Fatalf("turn start: %v", err)
				}
			}
			startMeta, _ := json.Marshal(map[string]any{"toolName": "Bash", "input": map[string]any{"command": "echo hi"}})
			doneMeta, _ := json.Marshal(map[string]any{"exit_code": 0})
			for i := 0; i < 5; i++ {
				id := fmt.Sprintf("child-%d", i)
				emissions.reset()
				before := st.ReadCount()
				if err := router.Handle(provider.ProviderEvent{
					Kind: provider.EventToolStart, ThreadID: "t1", ItemID: id, ItemType: "Bash",
					Meta: startMeta, ParentToolUseID: "agent-2", Timestamp: time.Now(),
				}); err != nil {
					t.Fatalf("start %s: %v", id, err)
				}
				// The launch lookup and the decoration probe; the first
				// event also reads agent-2 (its turn) and agent-1 (the
				// parent chain) once each, and probes agent-2's card,
				// which its row opens and which goes out with it. The
				// opened card's agent is below the top level, so its row
				// also goes to the tray: the thread's provider, and the
				// tray's keyed read of that one launch with its stamp.
				wantStart := uint64(2)
				wantPushed := []string{id}
				if i == 0 {
					wantStart += 3 + 3
					wantPushed = append(wantPushed, "agent-2")
				}
				if got := st.ReadCount() - before; got != wantStart {
					t.Errorf("%s start: %d store reads, want %d", id, got, wantStart)
				}
				pushed := itemUpserts(emissions.snapshot())
				if got := pushedIDs(pushed); strings.Join(got, ",") != strings.Join(wantPushed, ",") {
					t.Errorf("%s start pushed %v, want %v", id, got, wantPushed)
				}
				if i == 0 && len(pushed) == 2 {
					if anchor := pushed[1]; anchor.Rev == store.UnstampedItemRev || !strings.Contains(anchor.Meta, `"subagentDescendantCount":1`) {
						t.Errorf("agent-2 pushed at rev %d meta %s, want its stored card counting one row", anchor.Rev, anchor.Meta)
					}
				}

				emissions.reset()
				before = st.ReadCount()
				if err := router.Handle(provider.ProviderEvent{
					Kind: provider.EventToolComplete, ThreadID: "t1", ItemID: id, Content: "hi\n",
					Meta: doneMeta, ParentToolUseID: "agent-2", Timestamp: time.Now(),
				}); err != nil {
					t.Fatalf("complete %s: %v", id, err)
				}
				// The launch lookup and the decoration probe (the thread's
				// provider was cached on the first start read).
				if got := st.ReadCount() - before; got != 2 {
					t.Errorf("%s complete: %d store reads, want 2", id, got)
				}
				pushed = itemUpserts(emissions.snapshot())
				if len(pushed) != 1 || pushed[0].ID != id || pushed[0].Status != statusCompleted {
					t.Errorf("%s complete pushed %+v, want only its own completed row", id, pushed)
				}
			}

			row, found, err := st.GetThreadItem("t1", "child-4")
			if err != nil || !found {
				t.Fatalf("read child-4: found=%v err=%v", found, err)
			}
			if row.ParentID != "agent-2" || row.TurnIndex != 0 {
				t.Fatalf("child-4 placed at parent %q turn %d, want agent-2 in turn 0", row.ParentID, row.TurnIndex)
			}

			emissions.reset()
			router.DrainWireItemRefresh()
			refreshed := map[string]store.Item{}
			for _, row := range itemUpserts(emissions.snapshot()) {
				refreshed[row.ID] = row
			}
			for _, anchor := range []string{"agent-1", "agent-2"} {
				row, ok := refreshed[anchor]
				if !ok {
					t.Fatalf("the refresh did not push anchor %s; pushed %v", anchor, mapKeys(refreshed))
				}
				if row.Rev == store.UnstampedItemRev || !strings.Contains(row.Meta, `"subagentDescendantCount"`) {
					t.Errorf("anchor %s refreshed as rev %d meta %s, want its decorated page read", anchor, row.Rev, row.Meta)
				}
			}
		})
	}
}

func pushedIDs(rows []store.Item) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

func mapKeys(rows map[string]store.Item) []string {
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	return ids
}

// TestToolCallLinksEvictUnreferencedFirst pins the bound and the clock:
// the map never holds more than maxToolCallLinksPerThread entries, and an
// entry looked up since the hand last passed survives a full rotation of
// new ones while unreferenced entries go.
func TestToolCallLinksEvictUnreferencedFirst(t *testing.T) {
	var links toolCallLinks
	for i := 0; i < maxToolCallLinksPerThread; i++ {
		links.put(fmt.Sprintf("leaf-%d", i), "root", 0)
	}
	links.put("root", "", 7)
	if len(links.byID) != maxToolCallLinksPerThread {
		t.Fatalf("holds %d links, want the bound %d", len(links.byID), maxToolCallLinksPerThread)
	}
	if _, ok := links.get("leaf-0"); ok {
		t.Fatal("the oldest unreferenced link survived the first eviction")
	}
	for i := 0; i < 3*maxToolCallLinksPerThread; i++ {
		if _, ok := links.get("root"); !ok {
			t.Fatalf("the referenced root was evicted after %d newer links", i)
		}
		links.put(fmt.Sprintf("new-%d", i), "root", 0)
		if len(links.byID) > maxToolCallLinksPerThread || len(links.ring) > maxToolCallLinksPerThread {
			t.Fatalf("grew past the bound: %d links, %d ring slots", len(links.byID), len(links.ring))
		}
	}
	link, ok := links.get("root")
	if !ok || link.turnIndex != 7 || link.parentID != "" {
		t.Fatalf("root link = %+v ok=%v, want turn 7 with no parent", link, ok)
	}
}

// TestShouldDropParentIDOverLinks keeps the parent_id guard's verdicts
// now that the chain is read through the links: a chain the session wrote
// costs no store read, and the self, cycle, non-tool_call, missing and
// depth verdicts are unchanged.
func TestShouldDropParentIDOverLinks(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	for _, row := range []store.Item{
		{ID: "a", ThreadID: "t1", Kind: itemKindToolCall, Role: "assistant", Status: statusRunning, ToolName: "Agent", CreatedAt: 1, UpdatedAt: 1},
		{ID: "b", ThreadID: "t1", Kind: itemKindToolCall, Role: "assistant", Status: statusRunning, ToolName: "Agent", ParentID: "a", CreatedAt: 1, UpdatedAt: 1},
		{ID: "text", ThreadID: "t1", Kind: itemKindAssistantText, Role: "assistant", Status: statusCompleted, Summary: "hi", CreatedAt: 1, UpdatedAt: 1},
	} {
		if err := router.persistItem(row, nil); err != nil {
			t.Fatalf("persist %s: %v", row.ID, err)
		}
	}

	before := st.ReadCount()
	if drop, reason := router.shouldDropParentID("t1", "c", "b"); drop {
		t.Fatalf("a valid chain was dropped: %s", reason)
	}
	if got := st.ReadCount() - before; got != 0 {
		t.Fatalf("walking a chain the session wrote cost %d store reads, want 0", got)
	}
	if drop, reason := router.shouldDropParentID("t1", "a", "b"); !drop || reason != "cycle detected" {
		t.Fatalf("a -> b -> a: drop=%v reason=%q, want a cycle", drop, reason)
	}
	if drop, reason := router.shouldDropParentID("t1", "c", "c"); !drop || reason != "self reference" {
		t.Fatalf("self parent: drop=%v reason=%q", drop, reason)
	}
	if drop, reason := router.shouldDropParentID("t1", "c", "text"); !drop || !strings.Contains(reason, `"assistant_text" is not tool_call`) {
		t.Fatalf("text parent: drop=%v reason=%q, want the non-tool_call drop", drop, reason)
	}
	if drop, _ := router.shouldDropParentID("t1", "c", "not-yet"); drop {
		t.Fatal("a parent that has not landed yet was dropped")
	}

	var links toolCallLinks
	for i := 0; i < 20; i++ {
		links.put(fmt.Sprintf("deep-%d", i), fmt.Sprintf("deep-%d", i+1), 0)
	}
	router.mu.Lock()
	router.state("t1").toolCalls = links
	router.mu.Unlock()
	if drop, reason := router.shouldDropParentID("t1", "c", "deep-0"); !drop || reason != "parent chain too deep" {
		t.Fatalf("20-deep chain: drop=%v reason=%q", drop, reason)
	}
}

// TestForgetCutHistoryDropsToolCallLinks: a live cut deletes a scope whose turn
// the links hold. Forgetting them sends a late event for that scope to
// the current turn, as the store would, instead of the deleted turn.
func TestForgetCutHistoryDropsToolCallLinks(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	for turn := 0; turn <= 2; turn++ {
		if _, err := st.AppendItem(store.Item{
			ID: fmt.Sprintf("user-%d", turn), ThreadID: "t1", TurnIndex: turn, Kind: itemKindUserText, Role: "user",
			Status: statusCompleted, Summary: "go", CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatalf("seed turn %d: %v", turn, err)
		}
	}
	if err := router.persistItem(store.Item{
		ID: "agent-1", ThreadID: "t1", TurnIndex: 2, Kind: itemKindToolCall, Role: "assistant",
		Status: statusRunning, ToolName: "Agent", CreatedAt: 1, UpdatedAt: 1,
	}, nil); err != nil {
		t.Fatalf("persist launch: %v", err)
	}
	if turn, err := router.turnIndexForScope("t1", "agent-1"); err != nil || turn != 2 {
		t.Fatalf("scope turn = %d err=%v, want 2", turn, err)
	}
	if _, _, _, err := st.DeleteConversationFromTurn(mustLiveSession(t, st, "t1"), 2); err != nil {
		t.Fatalf("cut: %v", err)
	}
	router.ForgetCutHistory("t1", 2)
	turn, err := router.turnIndexForScope("t1", "agent-1")
	if err != nil {
		t.Fatalf("scope turn after cut: %v", err)
	}
	if turn != 1 {
		t.Fatalf("a late event for the cut scope lands in turn %d, want the current turn 1", turn)
	}
}

// TestToolCallLinksNotMintedForStoppedThread: a write after teardown (a
// host-synthesized settle) must not give the thread state back, or the
// links would outlive the session with nothing to sweep them.
func TestToolCallLinksNotMintedForStoppedThread(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	router.MarkThreadActive("t1", "")
	router.CleanupThread("t1")
	if err := router.persistItem(store.Item{
		ID: "late", ThreadID: "t1", Kind: itemKindToolCall, Role: "assistant",
		Status: statusCompleted, ToolName: "Bash", CreatedAt: 1, UpdatedAt: 1,
	}, nil); err != nil {
		t.Fatalf("persist: %v", err)
	}
	router.mu.Lock()
	st1 := router.threadStateIfPresent("t1")
	router.mu.Unlock()
	if st1 != nil {
		t.Fatal("a write after teardown minted thread state for its link")
	}
}

// TestStampedAnchorPushedAsStored: the history triggers keep a live
// anchor's card on its row, so a write to it goes out at its stored
// revision with the card, and a field write whose meta lacks the card
// patches the stored meta (the trigger kept the card), never the caller's.
func TestStampedAnchorPushedAsStored(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedAgentChain(t, st, "t1")

	launch, found, err := st.GetThreadItem("t1", "agent-1")
	if err != nil || !found {
		t.Fatalf("read agent-1: found=%v err=%v", found, err)
	}
	launch.Summary = "Agent: outer (renamed)"
	emissions.reset()
	if err := router.persistItem(launch, nil); err != nil {
		t.Fatalf("persist anchor: %v", err)
	}
	pushed := itemUpserts(emissions.snapshot())
	stored, _, err := st.GetThreadItem("t1", "agent-1")
	if err != nil {
		t.Fatalf("reread agent-1: %v", err)
	}
	if len(pushed) != 1 || pushed[0].ID != "agent-1" || pushed[0].Rev != stored.Rev || pushed[0].Meta != stored.Meta ||
		!strings.Contains(pushed[0].Meta, `"subagentDescendantCount":1`) {
		t.Fatalf("write pushed %+v, want agent-1 as stored at rev %d with its card", pushed, stored.Rev)
	}

	meta := `{"marker":1}`
	emissions.reset()
	if err := router.persistItemFieldsAndPatch(stored, store.ItemPartialUpdate{Meta: &meta}); err != nil {
		t.Fatalf("patch anchor: %v", err)
	}
	events := itemEvents(emissions.snapshot())
	patches := filterItemEventPatches(events)
	stored, _, err = st.GetThreadItem("t1", "agent-1")
	if err != nil {
		t.Fatalf("reread agent-1: %v", err)
	}
	if len(events) != 1 || len(patches) != 1 || patches[0].Patch == nil || patches[0].Patch.Meta == nil ||
		*patches[0].Patch.Meta != stored.Meta || patches[0].Patch.Rev != stored.Rev {
		t.Fatalf("field write emitted %+v, want one patch carrying the stored meta at rev %d", events, stored.Rev)
	}
	if !strings.Contains(stored.Meta, `"marker":1`) || !strings.Contains(stored.Meta, `"subagentDescendantCount":1`) {
		t.Fatalf("stored meta %s, want the written marker and the kept card", stored.Meta)
	}
}

// TestDecoratedRowPushedUnstampedThenRefreshed: a write to an anchor whose
// card is not kept on its row (here one that predates the stamps, in a
// thread still waiting for their backfill) goes out as written, marked
// unstamped, with no decorated read on the write's path; the next refresh
// pushes the decorated page read at the stored revision. The field-patch
// path does the same instead of patching a decorated row.
func TestDecoratedRowPushedUnstampedThenRefreshed(t *testing.T) {
	dbPath := storetest.ClonePath(t)
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	emissions := &emissionLog{}
	router := NewRouter(RouterConfig{Store: st, Emit: func(evt eventchan.Event) { emissions.add(emitted{evt.Name().String(), evt.Data()}) }})
	holdWireRefresh(router)
	t.Cleanup(router.DrainWireItemRefresh)
	createTestThread(t, st, "t1")
	seedAgentChain(t, st, "t1")
	stripSubagentStampsAndListBackfill(t, dbPath, "t1")

	launch, found, err := st.GetThreadItem("t1", "agent-1")
	if err != nil || !found {
		t.Fatalf("read agent-1: found=%v err=%v", found, err)
	}
	launch.Summary = "Agent: outer (renamed)"
	emissions.reset()
	if err := router.persistItem(launch, nil); err != nil {
		t.Fatalf("persist anchor: %v", err)
	}
	pushed := itemUpserts(emissions.snapshot())
	if len(pushed) != 1 || pushed[0].ID != "agent-1" {
		t.Fatalf("write pushed %v, want only agent-1", pushedIDs(pushed))
	}
	if pushed[0].Rev != store.UnstampedItemRev || strings.Contains(pushed[0].Meta, "subagentDescendantCount") {
		t.Fatalf("anchor pushed at rev %d meta %s, want unstamped and undecorated", pushed[0].Rev, pushed[0].Meta)
	}

	current, _, err := st.GetThreadItem("t1", "agent-1")
	if err != nil {
		t.Fatalf("reread agent-1: %v", err)
	}
	meta := mergeItemMetaJSON(current.Meta, []byte(`{"marker":1}`))
	emissions.reset()
	if err := router.persistItemFieldsAndPatch(current, store.ItemPartialUpdate{Meta: &meta}); err != nil {
		t.Fatalf("patch anchor: %v", err)
	}
	events := itemEvents(emissions.snapshot())
	pushed = itemUpserts(events)
	if len(events) != 1 || len(pushed) != 1 || pushed[0].Rev != store.UnstampedItemRev || !strings.Contains(pushed[0].Meta, `"marker":1`) {
		t.Fatalf("field write to a decorated row emitted %+v, want one unstamped upsert of the written row", events)
	}

	emissions.reset()
	router.DrainWireItemRefresh()
	var refreshed *store.Item
	for _, row := range itemUpserts(emissions.snapshot()) {
		if row.ID == "agent-1" {
			row := row
			refreshed = &row
		}
	}
	stored, _, err := st.GetThreadItem("t1", "agent-1")
	if err != nil {
		t.Fatalf("reread agent-1: %v", err)
	}
	if refreshed == nil || refreshed.Rev != stored.Rev || !strings.Contains(refreshed.Meta, `"subagentDescendantCount"`) {
		t.Fatalf("refresh pushed %+v, want agent-1's decorated page read at rev %d", refreshed, stored.Rev)
	}
}

// TestThreadWithoutLiveStateDefersItsRefresh: a thread with no live
// state takes the debounced refresh too. The write pushes its own row and
// the card it opens (agent-2's first child) and nothing else; agent-1,
// whose count it moved, follows at the refresh, and the pending refresh
// is gone once it has run.
func TestThreadWithoutLiveStateDefersItsRefresh(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedAgentChain(t, st, "t1")

	emissions.reset()
	if err := router.persistItem(store.Item{
		ID: "child-text", ThreadID: "t1", Kind: itemKindAssistantText, Role: "assistant",
		Status: statusCompleted, Summary: "hello", ParentID: "agent-2", CreatedAt: 2, UpdatedAt: 2,
	}, nil); err != nil {
		t.Fatalf("persist child: %v", err)
	}
	if got := pushedIDs(itemUpserts(emissions.snapshot())); strings.Join(got, ",") != "child-text,agent-2" {
		t.Fatalf("write pushed %v, want its own row and the card it opened", got)
	}
	router.mu.Lock()
	pending := router.wireRefresh["t1"] != nil
	router.mu.Unlock()
	if !pending {
		t.Fatal("the write armed no refresh")
	}

	emissions.reset()
	router.DrainWireItemRefresh()
	ids := pushedIDs(itemUpserts(emissions.snapshot()))
	if !containsString(ids, "agent-1") {
		t.Fatalf("the refresh pushed %v, want agent-1, which the write stamped without a push", ids)
	}
	router.mu.Lock()
	left := len(router.wireRefresh)
	router.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d pending refreshes remain after the drain", left)
	}
}

// TestWireRefreshTimerPushesTheAnchor: with no drain, the refresh timer
// runs the thread's refresh at its quiet point. It pushes agent-1, which
// the write stamped without a push, as a page reads it, and leaves no
// pending refresh behind.
func TestWireRefreshTimerPushesTheAnchor(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	router.delays.wireRefreshQuiet = 10 * time.Millisecond
	createTestThread(t, st, "t1")
	seedAgentChain(t, st, "t1")

	emissions.reset()
	if err := router.persistItem(store.Item{
		ID: "child-text", ThreadID: "t1", Kind: itemKindAssistantText, Role: "assistant",
		Status: statusCompleted, Summary: "hello", ParentID: "agent-2", CreatedAt: 2, UpdatedAt: 2,
	}, nil); err != nil {
		t.Fatalf("persist child: %v", err)
	}
	var refreshed *store.Item
	waitfor.Until(t, "the refresh timer to push agent-1", func() bool {
		for _, row := range itemUpserts(emissions.snapshot()) {
			if row.ID == "agent-1" {
				refreshed = &row
			}
		}
		return refreshed != nil
	})
	stored, _, err := st.GetThreadItem("t1", "agent-1")
	if err != nil {
		t.Fatalf("read agent-1: %v", err)
	}
	if refreshed.Rev != stored.Rev || !strings.Contains(refreshed.Meta, `"subagentDescendantCount":2`) {
		t.Fatalf("agent-1 pushed at rev %d meta %s, want its page read at rev %d counting two rows", refreshed.Rev, refreshed.Meta, stored.Rev)
	}
	router.mu.Lock()
	left := len(router.wireRefresh)
	router.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d pending refreshes remain after the timer ran", left)
	}
}

// stripSubagentStampsAndListBackfill makes a thread look as it did before
// migration v121: no stamp for any anchor, and the thread listed for the
// deferred backfill, so reads decorate its anchors at read time. It goes
// through a second handle because no accessor can produce the state.
func stripSubagentStampsAndListBackfill(t *testing.T, dbPath, threadID string) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() {
		if err := rawDB.Close(); err != nil {
			t.Errorf("close raw db: %v", err)
		}
	}()
	for _, stmt := range []string{
		`DELETE FROM subagent_aggregates WHERE thread_id = ?`,
		`INSERT INTO subagent_aggregate_backfill (thread_id) VALUES (?)`,
	} {
		if _, err := rawDB.Exec(stmt, threadID); err != nil {
			t.Fatalf("strip stamps: %v", err)
		}
	}
}

// TestAgentsFirstRowPushesItsCardAtOnce: the row that opens an agent's
// card pushes the card with it, including a streaming row that goes out
// blanked, so the card appears with the agent's first activity. The next
// row changes the card too, but that push waits for the quiet point.
func TestAgentsFirstRowPushesItsCardAtOnce(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn start: %v", err)
	}
	startAgentLaunch(t, router, "t1", "agent-1", "", "task-1")

	emissions.reset()
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Role: "assistant",
		Content: "Looking", ParentToolUseID: "agent-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("first delta: %v", err)
	}
	pushed := itemUpserts(emissions.snapshot())
	if len(pushed) != 2 || pushed[0].ParentID != "agent-1" || pushed[0].Rev != store.UnstampedItemRev || pushed[1].ID != "agent-1" {
		t.Fatalf("the agent's first row pushed %v, want its blanked row and then agent-1", pushedIDs(pushed))
	}
	stored, _, err := st.GetThreadItem("t1", "agent-1")
	if err != nil {
		t.Fatalf("read agent-1: %v", err)
	}
	if card := pushed[1]; card.Rev != stored.Rev || card.Meta != stored.Meta || !strings.Contains(card.Meta, `"subagentDescendantCount":1`) {
		t.Fatalf("agent-1 pushed at rev %d meta %s, want its stored card at rev %d counting one row", card.Rev, card.Meta, stored.Rev)
	}

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventContentBlockStop, ThreadID: "t1", ParentToolUseID: "agent-1",
		Meta: json.RawMessage(`{"index":0,"blockType":"text"}`), Content: "Looking around.",
		ContentPresent: true, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("block stop: %v", err)
	}
	router.WaitForPendingSettles()
	emissions.reset()
	bashStart, _ := json.Marshal(map[string]any{"toolName": "Bash", "input": map[string]any{"command": "ls"}})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventToolStart, ThreadID: "t1", ItemID: "bash-1", ItemType: "Bash",
		Meta: bashStart, ParentToolUseID: "agent-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("second row: %v", err)
	}
	if got := pushedIDs(itemUpserts(emissions.snapshot())); len(got) != 1 || got[0] != "bash-1" {
		t.Fatalf("the agent's second row pushed %v, want only its own row", got)
	}
}

// subagentStampForTest reads an anchor's stamp through a second handle:
// its generation, which only the store's recompute moves, and its state
// (0 clean). ok is false for an unstamped anchor.
func subagentStampForTest(t *testing.T, dbPath, threadID, id string) (gen, state int64, ok bool) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() {
		if err := rawDB.Close(); err != nil {
			t.Errorf("close raw db: %v", err)
		}
	}()
	err = rawDB.QueryRow(`SELECT gen, state FROM subagent_aggregates WHERE thread_id = ? AND item_id = ?`,
		threadID, id).Scan(&gen, &state)
	if err == store.ErrNotFound {
		return 0, 0, false
	}
	if err != nil {
		t.Fatalf("read stamp %s/%s: %v", threadID, id, err)
	}
	return gen, state, true
}

// TestLiveSubagentWritesFeedTheirCard pins that triage writes an agent's
// rows with the card of their parent and that a flush writes the card in
// place: after inserts, a whole-row rewrite, a linked payload append and
// an amended approval under a nested agent, both launches are clean at
// the generation they had, which a recompute would have moved, and the
// inner one serves four children and the amended tool as its latest. The
// live session keeps the cards between writes. A row whose parent is not
// stored yet still persists, as does a row under a Codex spawn row,
// which anchors no card.
func TestLiveSubagentWritesFeedTheirCard(t *testing.T) {
	dbPath := storetest.ClonePath(t)
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	router := NewRouter(RouterConfig{Store: st, Emit: func(eventchan.Event) {}})
	t.Cleanup(router.DrainWireItemRefresh)
	createTestThread(t, st, "t1")
	seedAgentChain(t, st, "t1")
	router.identity("t1")

	row := func(id, kind, tool, summary, parent string) store.Item {
		return store.Item{ID: id, ThreadID: "t1", Kind: kind, Role: "assistant", Status: statusRunning,
			ToolName: tool, Summary: summary, ParentID: parent, CreatedAt: 2, UpdatedAt: 2}
	}
	if err := router.persistItem(row("c1", itemKindToolCall, "Bash", "Bash: ls", "agent-2"), nil); err != nil {
		t.Fatalf("persist first child: %v", err)
	}
	router.flushSubagentCards("t1")
	gens := make(map[string]int64)
	for _, id := range []string{"agent-1", "agent-2"} {
		gen, state, ok := subagentStampForTest(t, dbPath, "t1", id)
		if !ok || state != 0 {
			t.Fatalf("%s stamp: ok=%v state=%d, want clean", id, ok, state)
		}
		gens[id] = gen
	}
	router.mu.Lock()
	cached := router.state("t1").subagentCards["agent-2"] != nil
	router.mu.Unlock()
	if !cached {
		t.Fatal("the live session did not keep agent-2's card")
	}

	if err := router.persistItem(row("c2", itemKindToolCall, "Read", "Read: a.go", "agent-2"), nil); err != nil {
		t.Fatalf("persist second child: %v", err)
	}
	rewritten := row("c2", itemKindToolCall, "Read", "Read: b.go", "agent-2")
	rewritten.Status = statusCompleted
	if err := router.persistItem(rewritten, nil); err != nil {
		t.Fatalf("rewrite second child: %v", err)
	}
	output := row("c3", itemKindToolCall, "Bash", "Bash: make", "agent-2")
	output.PayloadID = "c3-out"
	if err := router.persistItem(output, &store.Payload{ID: "c3-out", Kind: payloadKindCommandOutput, Data: []byte("a")}); err != nil {
		t.Fatalf("persist streaming child: %v", err)
	}
	output.Summary = "Bash: make test"
	if err := router.persistItemWithPayloadAppend(output, "c3-out", []byte("b"), "", false); err != nil {
		t.Fatalf("append streaming child: %v", err)
	}
	if err := router.persistItem(row("c4", itemKindToolCall, "Bash", "Bash: rm a", "agent-2"), nil); err != nil {
		t.Fatalf("persist approval child: %v", err)
	}
	asked, _, err := st.GetThreadItem("t1", "c4")
	if err != nil {
		t.Fatal(err)
	}
	if err := router.updateApprovalItem(asked, provider.ApprovalRequest{ToolName: "Bash",
		Input: json.RawMessage(`{"command":"rm b"}`)}, "amended", 3); err != nil {
		t.Fatalf("amend approval: %v", err)
	}
	router.flushSubagentCards("t1")
	for id, was := range gens {
		if gen, state, ok := subagentStampForTest(t, dbPath, "t1", id); !ok || state != 0 || gen != was {
			t.Errorf("%s stamp: ok=%v state=%d gen=%d, want clean at gen %d (written in place)", id, ok, state, gen, was)
		}
	}
	inner, _, err := st.GetThreadItem("t1", "agent-2")
	if err != nil {
		t.Fatal(err)
	}
	amended, _, err := st.GetThreadItem("t1", "c4")
	if err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(amended.Summary)
	if err != nil {
		t.Fatal(err)
	}
	if amended.Summary == "Bash: rm a" || !strings.Contains(inner.Meta, `"subagentDescendantCount":4`) ||
		!strings.Contains(inner.Meta, `"subagentLatestToolSummary":`+string(quoted)) {
		t.Errorf("agent-2 serves %s after the amend to %q, want four children and the amended tool as its latest", inner.Meta, amended.Summary)
	}

	if err := router.persistItem(row("orphan", itemKindAssistantText, "", "early", "agent-3"), nil); err != nil {
		t.Fatalf("persist a row whose parent is not stored: %v", err)
	}
	if err := router.persistItem(row("spawn", itemKindToolCall, "collab_agent", "Spawned worker", ""), nil); err != nil {
		t.Fatalf("persist spawn row: %v", err)
	}
	if err := router.persistItem(row("under-spawn", itemKindAssistantText, "", "note", "spawn"), nil); err != nil {
		t.Fatalf("persist a row under a spawn row: %v", err)
	}
}

// TestLiveSubagentCardsFlushAtTheirBoundaries drives a live session
// through each boundary the router flushes its cards at: an agent's first
// row (its card opens with its anchor), the refresh timer, the agent's
// completion before its sibling is written, turn end and session close.
// Between boundaries a row stays in the card; at each one the stamp takes
// it, and the anchor push that follows carries the flushed card.
func TestLiveSubagentCardsFlushAtTheirBoundaries(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	router.MarkThreadActive("t1", "")
	seedOpenTurn(t, router, st, "t1", 0)
	startMeta, _ := json.Marshal(map[string]any{"toolName": "Bash", "input": map[string]any{"command": "ls"}})
	child := func(id, parent string) {
		t.Helper()
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventToolStart, ThreadID: "t1", ItemID: id, ItemType: "Bash",
			Meta: startMeta, ParentToolUseID: parent, Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("child %s: %v", id, err)
		}
		router.WaitForPendingSettles()
	}
	count := func(id string) any {
		t.Helper()
		row, found, err := st.GetThreadItem("t1", id)
		if err != nil || !found {
			t.Fatalf("read %s: found=%v err=%v", id, found, err)
		}
		return decodeItemMetaMap(t, row.Meta)["subagentDescendantCount"]
	}
	pushedCount := func(id string) any {
		t.Helper()
		var last any
		for _, row := range itemUpserts(emissions.snapshot()) {
			if row.ID == id {
				last = decodeItemMetaMap(t, row.Meta)["subagentDescendantCount"]
			}
		}
		return last
	}
	pending := func(stage, id string, want bool) {
		t.Helper()
		if got := st.SubagentCardPending("t1", id); got != want {
			t.Errorf("%s: %s pending = %v, want %v", stage, id, got, want)
		}
	}

	startAgentLaunch(t, router, "t1", "agent-a", "", "task-a")
	emissions.reset()
	child("a-1", "agent-a")
	pending("first row", "agent-a", false)
	if got := pushedCount("agent-a"); got != float64(1) {
		t.Errorf("first row pushed agent-a with count %v, want 1", got)
	}

	child("a-2", "agent-a")
	pending("second row", "agent-a", true)
	if got := count("agent-a"); got != float64(1) {
		t.Errorf("agent-a serves count %v before a flush, want 1", got)
	}
	emissions.reset()
	router.DrainWireItemRefresh()
	pending("refresh", "agent-a", false)
	if got, pushed := count("agent-a"), pushedCount("agent-a"); got != float64(2) || pushed != float64(2) {
		t.Errorf("after the refresh agent-a serves %v and was pushed with %v, want 2", got, pushed)
	}

	child("a-3", "agent-a")
	pending("third row", "agent-a", true)
	stashAgentTerminal(t, router, "t1", "agent-a", "task-a")
	notifyAgent(t, router, "t1", "agent-a", "task-a", "", nil)
	pending("completion", "agent-a", false)
	if got := count(ToolCompletionID("agent-a")); got != float64(3) {
		t.Errorf("the completion sibling serves count %v, want the launch's final 3", got)
	}
	router.mu.Lock()
	cached := router.state("t1").subagentCards["agent-a"] != nil
	router.mu.Unlock()
	if cached {
		t.Error("the completed agent's card is still cached")
	}

	startAgentLaunch(t, router, "t1", "agent-b", "", "task-b")
	child("b-1", "agent-b")
	child("b-2", "agent-b")
	pending("before turn end", "agent-b", true)
	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1",
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}, Timestamp: time.Now()}); err != nil {
		t.Fatalf("turn complete: %v", err)
	}
	pending("turn end", "agent-b", false)
	if got := count("agent-b"); got != float64(2) {
		t.Errorf("after turn end agent-b serves %v, want 2", got)
	}

	child("b-3", "agent-b")
	pending("after turn end", "agent-b", true)
	router.CleanupThread("t1")
	pending("session close", "agent-b", false)
	if got := count("agent-b"); got != float64(3) {
		t.Errorf("after session close agent-b serves %v, want 3", got)
	}
}
