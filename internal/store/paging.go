package store

import (
	"context"
	"fmt"
)

// visibleItemsFilterFor builds the WHERE-clause fragment shared by every
// read path that walks the timeline, qualified with the given table
// alias ("", "items.", "i."). plan_update notifications are excluded
// because the frontend renders them out of band (live plan store) —
// counting them against item budgets would systematically under-deliver
// visible content, and a thread whose only sub-floor rows are plan_update
// notifications would otherwise flash a "Load older messages" button
// that loads zero rows. One template so the aliased copies (needed
// because some queries LEFT JOIN `payloads`, which also has a `kind`
// column) cannot drift when an excluded kind is added.
func visibleItemsFilterFor(alias string) string {
	return fmt.Sprintf("NOT (%[1]skind = 'notification' AND %[1]stool_name = 'plan_update')", alias)
}

var visibleItemsFilter = visibleItemsFilterFor("")

// topLevelItemsFilterFor restricts a timeline read to top-level rows.
// Agent children use independent scoped pages and do not consume the main
// window's budget. decorateSubagentAnchors supplies collapsed-card summaries.
//
// The aliased form exists for the same reason visibleItemsFilterFor's
// does: a read written as physical timeline arms (timeline_arms.go) has
// a second table in scope and must qualify every column.
func topLevelItemsFilterFor(alias string) string {
	return alias + "parent_id = ''"
}

var topLevelItemsFilter = topLevelItemsFilterFor("")

// mainTimelineFilterFor is the main timeline's predicate: the visible
// top-level rows every main-timeline window, budget and probe selects.
// idx_items_top_level and idx_import_history_items_top_level (v136) hold
// exactly these rows, and an arm walks them only when it states both
// terms.
func mainTimelineFilterFor(alias string) string {
	return visibleItemsFilterFor(alias) + " AND " + topLevelItemsFilterFor(alias)
}

// TimelineCursor is a stable position in a thread timeline. The item id is
// carried for diagnostics/snapshot readability; ordering is by
// (turn_index, item_index), which is the store's unique timeline coordinate.
type TimelineCursor struct {
	TurnIndex int    `json:"turnIndex"`
	ItemIndex int    `json:"itemIndex"`
	ItemID    string `json:"itemId"`
}

// PagedItems is the return shape for windowed item loads
// (docs/architecture/timeline-window-pages.md §2).
//
// `Items` is sorted by (turn_index, item_index) ASC so callers can append
// or replace the slice directly in a timeline. It holds the page's PROSE
// rows plus, for each activity run in the page, only the members that
// would mount; `Runs` carries one stub per run in the range, counting
// every member the page did not ship.
//
// `OldestCursor` / `NewestCursor` are the inclusive item-coordinate bounds
// of the page's RANGE, which holds only whole units — prose rows and whole
// runs. Either cursor may therefore name a row that is not in `Items`: a
// page whose newest unit is a run ends at that run's last member even when
// the shipped span stops earlier. The cursor pagers accept such a cursor.
// Cursor turn/item indexes are -1 when the page is empty.
//
// Every physical row in [OldestCursor, NewestCursor] is either in `Items`
// or counted by exactly one stub. That invariant is what lets a client
// fold stubs into a held-window description (§5) and drop rows without
// asking the server (§6).
//
// `OldestTurnIndex` / `NewestTurnIndex` are legacy turn-only aliases derived
// from the cursors. Active-pane callers should use the cursor fields so one
// dense turn cannot punch through the item window cap.
//
// HasMoreOlder / HasMoreNewer report whether visible top-level items exist
// outside the cursor bounds. HasMore is the legacy older-history alias kept
// for frontend and transport compatibility while callers migrate to the
// explicit names.
type PagedItems struct {
	Scope           *TimelineScopeContext `json:"scope,omitempty"`
	Items           []Item                `json:"items"`
	Runs            []ActivityRunStub     `json:"runs"`
	OldestCursor    TimelineCursor        `json:"oldestCursor"`
	NewestCursor    TimelineCursor        `json:"newestCursor"`
	OldestTurnIndex int                   `json:"oldestTurnIndex"`
	NewestTurnIndex int                   `json:"newestTurnIndex"`
	HasMore         bool                  `json:"hasMore"`
	HasMoreOlder    bool                  `json:"hasMoreOlder"`
	HasMoreNewer    bool                  `json:"hasMoreNewer"`
}

// TrimShipped rebuilds the page around a contiguous sub-range of its own
// SHIPPED rows, `[from, to)` over `Items` — the byte backstop
// (docs/architecture/timeline-window-pages.md §2.2) is the one caller
// that shortens a page for its own reasons.
//
// A dropped row does not leave the page's range: if it is a run member it
// becomes unshipped and folds into its run's stub — digest, groups, side
// counts, span edges and the failed/running edges all move — so the
// invariant "every physical row in the range is shipped or counted by
// exactly one stub" survives the trim. Only when a unit loses every
// shipped row does it leave the range, which can happen at the far ends
// only, and then the cursor moves to the last surviving unit and the
// has-more flag on that side gains what was dropped.
//
// Trimming to nothing returns the empty page rather than a page with
// impossible cursors.
func (p PagedItems) TrimShipped(from, to int) PagedItems {
	return p.TrimShippedForAnchor(from, to, -1)
}

func (f activityFoldRow) isPotentialHideableBell() bool {
	return (f.key.Kind == notificationKind && f.displayRows == 0) || f.hideableBellTaskID != ""
}

// TrimShippedForAnchor is TrimShipped with the caller's anchor item index so
// byte trimming never leaves a partially trimmed activity run shipping ONLY
// potentially suppressible command bells (whether the run also had a
// non-hideable member or was a bounded all-bell run that may contain an
// uncovered notification alongside a covered one). Non-anchor edge runs drop
// whole so pagination can reach them intact; an anchor or sole run widens to
// its nearest non-hideable member (or full bounded all-bell slice).
func (p PagedItems) TrimShippedForAnchor(from, to, anchor int) PagedItems {
	if from <= 0 && to >= len(p.Items) {
		return p
	}
	if from < 0 {
		from = 0
	}
	if to > len(p.Items) {
		to = len(p.Items)
	}
	if from >= to {
		empty := emptyPagedItems()
		empty.Scope = p.Scope
		return empty
	}
	if len(p.Runs) == 0 {
		return p.trimShippedRange(from, to)
	}
	itemPos := make(map[string]int, len(p.Items))
	for i := range p.Items {
		itemPos[p.Items[i].ID] = i
	}
	for _, orig := range p.Runs {
		if len(orig.shipped) < 2 {
			continue
		}
		firstIdx, lastIdx := -1, -1
		origFirstIdx, origLastIdx := -1, -1
		surviving := 0
		allHideable := true
		for _, f := range orig.shipped {
			idx, ok := itemPos[f.id]
			if !ok {
				continue
			}
			if origFirstIdx < 0 || idx < origFirstIdx {
				origFirstIdx = idx
			}
			if idx > origLastIdx {
				origLastIdx = idx
			}
			if idx < from || idx >= to {
				continue
			}
			if firstIdx < 0 {
				firstIdx = idx
			}
			lastIdx = idx
			surviving++
			if !f.isPotentialHideableBell() {
				allHideable = false
			}
		}
		if surviving == 0 || surviving >= len(orig.shipped) || !allHideable {
			continue
		}
		containsAnchor := anchor >= firstIdx && anchor <= lastIdx
		if !containsAnchor {
			if firstIdx == from && lastIdx+1 < to {
				from = lastIdx + 1
				continue
			}
			if lastIdx+1 == to && firstIdx > from {
				to = firstIdx
				continue
			}
		}
		// Pick the nearest non-hideable member on either side (ties to the older side).
		leftIdx, rightIdx := -1, -1
		for _, f := range orig.shipped {
			if f.isPotentialHideableBell() {
				continue
			}
			idx, ok := itemPos[f.id]
			if !ok {
				continue
			}
			if idx < firstIdx && (leftIdx < 0 || idx > leftIdx) {
				leftIdx = idx
			} else if idx > lastIdx && (rightIdx < 0 || idx < rightIdx) {
				rightIdx = idx
			}
		}
		chosenIdx := -1
		if leftIdx >= 0 && rightIdx >= 0 {
			if rightIdx-lastIdx < firstIdx-leftIdx {
				chosenIdx = rightIdx
			} else {
				chosenIdx = leftIdx
			}
		} else if leftIdx >= 0 {
			chosenIdx = leftIdx
		} else if rightIdx >= 0 {
			chosenIdx = rightIdx
		}
		if chosenIdx >= 0 {
			if chosenIdx < from {
				from = chosenIdx
			} else if chosenIdx >= to {
				to = chosenIdx + 1
			}
		} else if origFirstIdx >= 0 && origLastIdx >= origFirstIdx {
			// Bounded all-bell run: keep the full shipped group intact so an
			// uncovered notification cannot be stranded behind a suppressed bell.
			if origFirstIdx < from {
				from = origFirstIdx
			}
			if origLastIdx >= to {
				to = origLastIdx + 1
			}
		}
	}
	return p.trimShippedRange(from, to)
}

func (p PagedItems) trimShippedRange(from, to int) PagedItems {
	kept := p.Items[from:to]
	keptIDs := make(map[string]struct{}, len(kept))
	for _, item := range kept {
		keptIDs[item.ID] = struct{}{}
	}
	runs := make([]ActivityRunStub, 0, len(p.Runs))
	for _, stub := range p.Runs {
		trimmed, survives := stub.trimShipped(keptIDs)
		if survives {
			runs = append(runs, trimmed)
		}
	}
	oldest := pageEdgeCursor(kept[0], runs, true)
	newest := pageEdgeCursor(kept[len(kept)-1], runs, false)
	hasMoreOlder := p.HasMoreOlder || cursorBefore(p.OldestCursor, oldest)
	hasMoreNewer := p.HasMoreNewer || cursorBefore(newest, p.NewestCursor)
	return PagedItems{
		Scope:           p.Scope,
		Items:           kept,
		Runs:            runs,
		OldestCursor:    oldest,
		NewestCursor:    newest,
		OldestTurnIndex: oldest.TurnIndex,
		NewestTurnIndex: newest.TurnIndex,
		HasMore:         hasMoreOlder,
		HasMoreOlder:    hasMoreOlder,
		HasMoreNewer:    hasMoreNewer,
	}
}

// trimShipped folds every member this stub shipped that the trim dropped.
// survives=false means the run lost its whole shipped span, which by the
// trim's contiguity can only happen at a far end: the unit leaves the
// range entirely rather than lingering as a run nobody can reach.
func (p ActivityRunStub) trimShipped(keptIDs map[string]struct{}) (ActivityRunStub, bool) {
	firstKept, lastKept := -1, -1
	for i, fold := range p.shipped {
		if _, ok := keptIDs[fold.id]; !ok {
			continue
		}
		if firstKept < 0 {
			firstKept = i
		}
		lastKept = i
	}
	if firstKept < 0 {
		return ActivityRunStub{}, false
	}
	if firstKept == 0 && lastKept == len(p.shipped)-1 {
		return p, true
	}
	// Fold order is what foldShippedMember's running-edge rule relies on:
	// the older side folds oldest-first (each fold overwrites, the newest
	// stands), the newer side folds newest-first (the first fold stands).
	for i := 0; i < firstKept; i++ {
		p.foldShippedMember(p.shipped[i], true)
	}
	for i := len(p.shipped) - 1; i > lastKept; i-- {
		p.foldShippedMember(p.shipped[i], false)
	}
	p.shipped = p.shipped[firstKept : lastKept+1]
	p.LoadedFirstItemID = p.shipped[0].id
	p.LoadedLastItemID = p.shipped[len(p.shipped)-1].id
	p.setLaunchLists()
	return p, true
}

// pageEdgeCursor is the page range's edge on one side: the surviving edge
// ITEM when it is prose, or its whole run's physical edge when it is a run
// member, which may be a row the page does not ship.
func pageEdgeCursor(edge Item, runs []ActivityRunStub, oldestSide bool) TimelineCursor {
	for _, stub := range runs {
		for _, fold := range stub.shipped {
			if fold.id != edge.ID {
				continue
			}
			if oldestSide {
				return stub.first
			}
			return stub.last
		}
	}
	return cursorFromItem(edge)
}

// ListItemsBeforeCursor loads older visible top-level items strictly
// before `before`, in whole units, until `itemBudget` shipped rows have
// been selected. `runWindowRows` is how many members of each run the page
// ships; it is clamped to the settings bounds.
//
// The page's newest unit is expanded whole, so its range can reach back
// across `before` when the row immediately older than the cursor belongs
// to a run that continues past it. Those rows are counted by the run's
// stub, never re-shipped.
func (s *Store) ListItemsBeforeCursor(ctx context.Context, threadID string, before TimelineCursor, itemBudget int, policy RunShipPolicy, selection TimelineSelection) (PagedItems, error) {
	resolved := policy.normalized()
	return historyReadSnapshot(ctx, s, "before cursor page", func(q sqlQueryer) (PagedItems, error) {
		scope, err := s.resolveTimelineScope(q, threadID, selection)
		if err != nil {
			return PagedItems{}, err
		}
		page, err := s.listItemsBeforeCursor(q, threadID, before, itemBudget, resolved, scope)
		page.Scope = scope.context
		return page, err
	})
}

func (s *Store) listItemsBeforeCursor(q sqlQueryer, threadID string, before TimelineCursor, itemBudget int, policy RunShipPolicy, scope timelineScope) (PagedItems, error) {
	if itemBudget <= 0 || !cursorIsValid(before) {
		return emptyPagedItems(), nil
	}
	unit, older, found, err := lastOlderUnit(q, threadID, before, scope)
	if err != nil {
		return PagedItems{}, err
	}
	if !found {
		return emptyPagedItems(), nil
	}
	unit.shipWindow(policy, 0, countRowsBefore(unit.rows, before), nil, false)
	units, err := walkUnitsOlder(older, itemBudget-unit.shippedRows(), policy, false)
	if err != nil {
		return PagedItems{}, err
	}
	return s.composePagedUnits(q, threadID, append(units, unit), scope)
}

// ListItemsAfterCursor loads newer visible top-level items strictly after
// `after`, in whole units, until `itemBudget` shipped rows have been
// selected. It is the forward pager companion to ListItemsBeforeCursor
// and expands its oldest unit whole for the same reason.
func (s *Store) ListItemsAfterCursor(ctx context.Context, threadID string, after TimelineCursor, itemBudget int, policy RunShipPolicy, selection TimelineSelection) (PagedItems, error) {
	resolved := policy.normalized()
	return historyReadSnapshot(ctx, s, "after cursor page", func(q sqlQueryer) (PagedItems, error) {
		scope, err := s.resolveTimelineScope(q, threadID, selection)
		if err != nil {
			return PagedItems{}, err
		}
		page, err := s.listItemsAfterCursor(q, threadID, after, itemBudget, resolved, scope)
		page.Scope = scope.context
		return page, err
	})
}

func (s *Store) listItemsAfterCursor(q sqlQueryer, threadID string, after TimelineCursor, itemBudget int, policy RunShipPolicy, scope timelineScope) (PagedItems, error) {
	if itemBudget <= 0 || !cursorIsValid(after) {
		return emptyPagedItems(), nil
	}
	unit, newer, found, err := firstNewerUnit(q, threadID, after, scope)
	if err != nil {
		return PagedItems{}, err
	}
	if !found {
		return emptyPagedItems(), nil
	}
	unit.shipWindow(policy, countRowsAtOrBefore(unit.rows, after), len(unit.rows), nil, false)
	units, err := walkUnitsNewer(newer, itemBudget-unit.shippedRows(), policy)
	if err != nil {
		return PagedItems{}, err
	}
	return s.composePagedUnits(q, threadID, append([]pageUnit{unit}, units...), scope)
}

// countRowsBefore / countRowsAtOrBefore split a unit's rows at a cursor.
// They bound what a cursor pager's first unit may ship: the unit stays
// whole in the range, but the caller asked for rows outside the cursor and
// the budget belongs to those.
func countRowsBefore(rows []activityScanRow, at TimelineCursor) int {
	count := 0
	for _, row := range rows {
		if !cursorBefore(row.cursor(), at) {
			break
		}
		count++
	}
	return count
}

func countRowsAtOrBefore(rows []activityScanRow, at TimelineCursor) int {
	count := 0
	for _, row := range rows {
		if cursorBefore(at, row.cursor()) {
			break
		}
		count++
	}
	return count
}

// querySelectedPagedItems runs the cursor-based paging shape used by
// active panes. `selectedSQL` must return a single `id` column
// containing the page's top-level row ids; the outer query hydrates and
// orders them for rendering.
func (s *Store) querySelectedPagedItems(q sqlQueryer, threadID string, sel idSelection) ([]Item, error) {
	items, err := queryHydratedTimelineItems(q, threadID, sel)
	if err != nil {
		return nil, fmt.Errorf("store: query selected paged items for %s: %w", threadID, err)
	}
	return s.decoratePagedItems(q, threadID, items)
}

// decoratePagedItems applies the read-time decorations every
// frontend-bound window needs: proposed-plan state, subagent anchor
// aggregates (descendant count + collapsed-card preview), a completion's
// launch and the discarded mark of rows an abandonment record names.
func (s *Store) decoratePagedItems(q sqlQueryer, threadID string, items []Item) ([]Item, error) {
	decorated, err := s.decorateProposedPlanItems(q, threadID, items)
	if err != nil {
		return nil, fmt.Errorf("store: decorate paged proposed plans for %s: %w", threadID, err)
	}
	decorated, err = s.decorateSubagentAnchors(q, threadID, decorated)
	if err != nil {
		return nil, fmt.Errorf("store: decorate paged subagent anchors for %s: %w", threadID, err)
	}
	decorated, err = s.decorateCompletionLaunches(q, threadID, decorated)
	if err != nil {
		return nil, err
	}
	return s.decorateDiscardedRows(q, threadID, decorated)
}

func emptyPagedItems() PagedItems {
	return PagedItems{
		Items:           []Item{},
		Runs:            []ActivityRunStub{},
		OldestCursor:    emptyTimelineCursor(),
		NewestCursor:    emptyTimelineCursor(),
		OldestTurnIndex: -1,
		NewestTurnIndex: -1,
		HasMore:         false,
		HasMoreOlder:    false,
		HasMoreNewer:    false,
	}
}

func emptyTimelineCursor() TimelineCursor {
	return TimelineCursor{TurnIndex: -1, ItemIndex: -1}
}

func cursorFromItem(item Item) TimelineCursor {
	return TimelineCursor{
		TurnIndex: item.TurnIndex,
		ItemIndex: item.ItemIndex,
		ItemID:    item.ID,
	}
}

// cursorIsValid distinguishes real cursors from the empty sentinel by
// TurnIndex alone: turn indexes are never negative, but item indexes
// can be — head-healed prompts persist at negative indexes
// (UpsertItemAtTurnHead), and a page bounded by one must keep paging.
func cursorIsValid(cursor TimelineCursor) bool {
	return cursor.TurnIndex >= 0
}

func hasOlderItems(q sqlQueryer, threadID string, cursor TimelineCursor, scope timelineScope) (bool, error) {
	return hasItemsBeyond(q, threadID, cursor, scope, false)
}
func hasNewerItems(q sqlQueryer, threadID string, cursor TimelineCursor, scope timelineScope) (bool, error) {
	return hasItemsBeyond(q, threadID, cursor, scope, true)
}

// beyondCursor selects scope's rows strictly older than cursor, or newer
// with newer set.
func beyondCursor(scope timelineScope, cursor TimelineCursor, newer bool) timelineSelection {
	filter, args := scope.filter("items.")
	sel := cursorBound(cursor, newer)
	sel.Where, sel.WhereArgs = filter+" AND "+sel.Where, append(args, sel.WhereArgs...)
	return sel
}

// cursorBound selects every row strictly older than cursor, or newer with
// newer set. The (turn_index, item_index) comparison keys each arm's index
// walk at the cursor. Written as an OR of turn and item terms it is no
// index range, and a walk would first read the rows between the cursor and
// the start of its turn or the edge of the thread. A newer row is in the
// cursor's turn or a later one, so only the chunks that reach that turn can
// hold it: at the tail of a thread that is none of them.
func cursorBound(cursor TimelineCursor, newer bool) timelineSelection {
	comparison := "<"
	if newer {
		comparison = ">"
	}
	sel := timelineSelection{
		Where:     "(items.turn_index, items.item_index) " + comparison + " (?, ?)",
		WhereArgs: []any{cursor.TurnIndex, cursor.ItemIndex},
	}
	if newer {
		sel.Turn, sel.TurnArgs, sel.FromTurn = boundInt, []any{cursor.TurnIndex}, true
	}
	return sel
}

func hasItemsBeyond(q sqlQueryer, threadID string, cursor TimelineCursor, scope timelineScope, newer bool) (bool, error) {
	sel := beyondCursor(scope, cursor, newer)
	sel.Columns = func(string, string) string { return "1" }
	probe, probeArgs, err := timelineArms(q, threadID, sel)
	if err != nil {
		return false, fmt.Errorf("probe timeline edge: %w", err)
	}
	var exists bool
	err = q.QueryRow(`SELECT EXISTS(`+probe+`)`, probeArgs...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("probe timeline edge: %w", err)
	}
	return exists, nil
}

// ListThreadSliceAround loads the bounded active-pane window around an
// anchor. The slice ships roughly `targetItemCount` top-level rows
// (defaults to 50 when <= 0), split half at-or-before and half after the
// anchor's item coordinate, and composed in whole units so no run is
// split. `runWindowRows` is how many members of each run the page ships,
// clamped to the settings bounds.
//
// The ANCHOR's run ships its window centered on the anchor, so a jump
// lands on a mounted row; every other run ships its newest members. The
// anchor may be a subagent child: its coordinates still position the
// window even though child rows themselves load through scoped pages.
//
// When `anchorItemID` is "" or the item doesn't belong to `threadID`
// (bottom-snapshot restore, stale snapshot whose anchor has been
// deleted), the function returns the tail window.
func (s *Store) ListThreadSliceAround(ctx context.Context, threadID, anchorItemID string, targetItemCount int, policy RunShipPolicy, selection TimelineSelection) (PagedItems, error) {
	resolved := policy.normalized()
	return historyReadSnapshot(ctx, s, "thread slice", func(q sqlQueryer) (PagedItems, error) {
		scope, err := s.resolveTimelineScope(q, threadID, selection)
		if err != nil {
			return PagedItems{}, err
		}
		page, err := s.listThreadSliceAround(q, threadID, anchorItemID, targetItemCount, resolved, scope)
		page.Scope = scope.context
		return page, err
	})
}

// listThreadSliceAround is ListThreadSliceAround against a caller-chosen
// queryer, so SyncThreadWindow can run the same window inside the
// transaction its stamps are read in.
func (s *Store) listThreadSliceAround(q sqlQueryer, threadID, anchorItemID string, targetItemCount int, policy RunShipPolicy, scope timelineScope) (PagedItems, error) {
	if targetItemCount <= 0 {
		targetItemCount = 50
	}
	if anchorItemID == "" {
		return s.listTailSlice(q, threadID, targetItemCount, policy, scope)
	}
	anchor, found, err := s.getThreadItem(q, threadID, anchorItemID)
	if err != nil {
		return PagedItems{}, fmt.Errorf("store: list thread slice for %s anchor=%s: %w", threadID, anchorItemID, err)
	}
	if !found {
		return s.listTailSlice(q, threadID, targetItemCount, policy, scope)
	}

	if scope.selection.ScopeRootID != "" && anchor.ParentID != scope.selection.ScopeRootID {
		return PagedItems{}, fmt.Errorf("anchor %q is outside the selected transcript", anchorItemID)
	}

	atOrBeforeBudget := targetItemCount / 2
	if atOrBeforeBudget < 1 {
		atOrBeforeBudget = 1
	}
	afterBudget := targetItemCount - atOrBeforeBudget
	if afterBudget < 1 {
		afterBudget = 1
	}
	anchorCursor := cursorFromItem(anchor)
	unit, older, newer, found, err := unitAtOrBefore(q, threadID, anchorCursor, scope)
	if err != nil {
		return PagedItems{}, err
	}
	if !found {
		// Nothing visible at or before the anchor — a child anchor in the
		// thread's first turn. The whole budget goes to the newer side.
		return s.listSliceAfter(q, threadID, anchorCursor, targetItemCount, policy, scope)
	}
	unit.shipWindow(policy, 0, len(unit.rows), &anchorCursor, false)
	olderUnits, err := walkUnitsOlder(older, atOrBeforeBudget-unit.shippedRows(), policy, false)
	if err != nil {
		return PagedItems{}, err
	}
	newerUnits, err := walkUnitsNewer(newer, afterBudget, policy)
	if err != nil {
		return PagedItems{}, err
	}
	units := append(olderUnits, unit)
	return s.composePagedUnits(q, threadID, append(units, newerUnits...), scope)
}

// listSliceAfter is the whole-budget forward window, used when an anchor
// coordinate has no visible top-level row at or before it.
func (s *Store) listSliceAfter(q sqlQueryer, threadID string, after TimelineCursor, targetItemCount int, policy RunShipPolicy, scope timelineScope) (PagedItems, error) {
	w := newActivityScanWalk(q, threadID, after, true, scope)
	units, err := walkUnitsNewer(w, targetItemCount, policy)
	if err != nil {
		return PagedItems{}, err
	}
	return s.composePagedUnits(q, threadID, units, scope)
}

// listTailSlice returns the newest units of the thread, shipping each
// run's newest `policy.WindowRows` members (or one newest visible member
// when CollapseRuns is set), until `targetItemCount` rows have been selected.
// Used when the snapshot is a bottom-restore or the anchor item has been deleted.
func (s *Store) listTailSlice(q sqlQueryer, threadID string, targetItemCount int, policy RunShipPolicy, scope timelineScope) (PagedItems, error) {
	w := newActivityScanWalk(q, threadID, timelineTailBound(), false, scope)
	units, err := walkUnitsOlder(w, targetItemCount, policy, true)
	if err != nil {
		return PagedItems{}, err
	}
	return s.composePagedUnits(q, threadID, units, scope)
}
