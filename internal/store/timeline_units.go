package store

import (
	"fmt"
	"math"
)

// Page units (docs/architecture/timeline-window-pages.md §2.1 step 1-2).
//
// A page is composed of UNITS, not rows: a prose row, or a whole activity
// run. A window never splits a run, so every page edge lands on a run
// boundary or a prose row, and a held window is describable as "these
// edges, these shipped rows, these stubs".
//
// Membership (activityScanRow.isMember: rail rows, agent messages, and
// notifications) is decided per row on sight, so older-ward and newer-ward
// walks accumulate consecutive member rows symmetrically.

// RunShipPolicy configures how many members collapsed activity runs ship.
type RunShipPolicy struct {
	// WindowRows is how many members a full shipped run window carries,
	// clamped to the settings bounds.
	WindowRows int
	// CollapseRuns ships a single visible anchor member (plus any bounded
	// trailing same-run covered bells) for completed historical collapsed
	// runs, retaining full WindowRows for anchored runs, cursor-straddled
	// runs, active/running runs, bounded all-bell runs, and (when OpenTailRun
	// is true) the thread's non-posts tail run.
	CollapseRuns bool
	// OpenTailRun ships WindowRows for the thread's newest unit when it is
	// a non-posts activity run (matching activityRunLiveDefault === 'expanded').
	OpenTailRun bool
}

func (p RunShipPolicy) normalized() RunShipPolicy {
	p.WindowRows = clampActivityRunWindowRows(p.WindowRows)
	return p
}

// pageUnit is one unit of a page with the members this page ships.
type pageUnit struct {
	// rows is every physical row of the unit in (turn_index, item_index)
	// order: one row for prose, every member for a run.
	rows []activityScanRow
	// run distinguishes a run from a prose row. A one-member run is still
	// a run: the client's rail is a collapse control at every length.
	run bool
	// shippedFrom / shippedTo bound the members this page ships as a
	// half-open range over rows.
	shippedFrom, shippedTo int
}

func (u pageUnit) oldest() activityScanRow { return u.rows[0] }
func (u pageUnit) newest() activityScanRow { return u.rows[len(u.rows)-1] }

func (u pageUnit) shippedRows() int { return u.shippedTo - u.shippedFrom }

// shouldShipRunMembers decides whether a run unit ships its full WindowRows
// slice under policy or only a single visible anchor member.
func (u pageUnit) shouldShipRunMembers(policy RunShipPolicy, lo, hi int, center *TimelineCursor, isTailUnit bool) bool {
	if !u.run || !policy.CollapseRuns {
		return true
	}
	// An anchored jump/restore inside this run ships centered on the anchor.
	if center != nil {
		return true
	}
	// A cursor boundary that straddles this run keeps shipping its slice so
	// an already-open partial run extends cleanly.
	if lo > 0 || hi < len(u.rows) {
		return true
	}
	// A bounded run consisting solely of hideable command bells ships whole
	// so cross-run bell suppression and lone-bell headers evaluate accurately
	// without leaving an uncovered older bell unshipped behind a covered one.
	if len(u.rows) <= policy.WindowRows {
		allHideable := true
		for _, row := range u.rows {
			if !row.isHideableCommandBell() {
				allHideable = false
				break
			}
		}
		if allHideable {
			return true
		}
	}
	hasPosts := false
	var endedLaunches map[string]struct{}
	for _, row := range u.rows {
		if row.PostsMarked {
			hasPosts = true
		}
		if row.endsLaunch() {
			if endedLaunches == nil {
				endedLaunches = make(map[string]struct{})
			}
			endedLaunches[row.completionOf()] = struct{}{}
		}
	}
	for _, row := range u.rows {
		if row.isRunningStatus() {
			if _, ended := endedLaunches[row.ID]; !ended {
				// Any run with an active/running member must ship its bounded
				// window so streaming deltas, status-only settle patches, and
				// pending prompt matching hit a mounted row instead of
				// stranding runningBefore.
				return true
			}
		}
	}
	if hasPosts {
		return false
	}
	// When the client opens live/tail runs by default, ship the thread's
	// newest non-posts run so it paints open on arrival.
	return isTailUnit && policy.OpenTailRun
}

// collapsedRunSpan picks the minimal visible span for a collapsed run inside
// rows[lo:hi]: the newest non-hideable member, plus any bounded trailing
// hideable task notifications (within policy.WindowRows) so neither same-run
// nor cross-run covered bells nor uncovered task notifications leave a phantom
// or stranded unshippedAfter boundary behind the anchor row.
func (u pageUnit) collapsedRunSpan(policy RunShipPolicy, lo, hi int) (int, int) {
	pick := hi - 1
	for i := hi - 1; i >= lo; i-- {
		if !u.rows[i].isHideableCommandBell() {
			pick = i
			break
		}
	}
	if pick < hi-1 && hi-pick <= policy.WindowRows {
		return pick, hi
	}
	return pick, pick + 1
}

// shipWindow selects the members the page ships from this unit.
//
// Candidates are rows[lo:hi]. That is the whole unit except on a cursor
// pager's first unit, which may reach back across the requested cursor to
// stay whole: re-shipping rows the caller explicitly excluded would spend
// the page's budget on rows it already holds.
//
// `center` is the anchor coordinate when this is the anchor's unit, nil
// otherwise. The anchor's run ships its window centered on the newest
// member at or before that coordinate, so a jump lands on a mounted row
// and an anchor that is a subagent child centers on the row it renders
// inside; every other run ships its newest members, which is the end a
// reader arrives at.
func (u *pageUnit) shipWindow(policy RunShipPolicy, lo, hi int, center *TimelineCursor, isTailUnit bool) {
	if lo < 0 {
		lo = 0
	}
	if hi > len(u.rows) {
		hi = len(u.rows)
	}
	if lo >= hi {
		u.shippedFrom, u.shippedTo = lo, lo
		return
	}
	if !u.run {
		u.shippedFrom, u.shippedTo = lo, hi
		return
	}
	if !u.shouldShipRunMembers(policy, lo, hi, center, isTailUnit) {
		u.shippedFrom, u.shippedTo = u.collapsedRunSpan(policy, lo, hi)
		return
	}
	width := policy.WindowRows
	if width > hi-lo {
		width = hi - lo
	}
	start := hi - width
	if center != nil {
		at := lo
		for i := lo; i < hi && !cursorBefore(*center, u.rows[i].cursor()); i++ {
			at = i
		}
		start = at - width/2
		if start < lo {
			start = lo
		}
		if start > hi-width {
			start = hi - width
		}
	}
	u.shippedFrom, u.shippedTo = start, start+width
}

// timelineTailBound is the exclusive bound an older-side walk starts from
// to reach a thread's newest row. Turn and item indexes are SQLite
// INTEGERs written from Go ints, so no row can sit at or past it.
func timelineTailBound() TimelineCursor {
	return TimelineCursor{TurnIndex: math.MaxInt32, ItemIndex: math.MaxInt32}
}

// inclusiveOlderBound turns a coordinate into the exclusive bound an
// older-side walk needs to INCLUDE that coordinate. Item indexes are
// dense within a turn only by convention — head-healed prompts go
// negative — so the bound is one step past the item index, never a turn
// boundary.
func inclusiveOlderBound(at TimelineCursor) TimelineCursor {
	return TimelineCursor{TurnIndex: at.TurnIndex, ItemIndex: at.ItemIndex + 1}
}

// cursorBefore reports whether a sits strictly older than b.
func cursorBefore(a, b TimelineCursor) bool {
	if a.TurnIndex != b.TurnIndex {
		return a.TurnIndex < b.TurnIndex
	}
	return a.ItemIndex < b.ItemIndex
}

// errRunTooLong is the refusal §2.1 step 3 requires. It names the run so
// an operator can find it; a truncated stub would be a silent wrong
// answer instead.
func errRunTooLong(threadID string, first activityScanRow) error {
	return fmt.Errorf(
		"store: activity run starting at %s/%s exceeds %d rows; refusing to build a truncated stub",
		threadID, first.ID, maxActivityRunScanRows)
}

// nextOlderUnit consumes the unit immediately older than the walk's
// position. ok=false means the walk reached the start of history.
func nextOlderUnit(w *activityScanWalk) (pageUnit, bool, error) {
	first, ok, err := w.peek()
	if err != nil || !ok {
		return pageUnit{}, false, err
	}
	w.take()
	if !first.isMember() {
		return pageUnit{rows: []activityScanRow{first}}, true, nil
	}
	members := []activityScanRow{first}
	for {
		row, ok, err := w.peek()
		if err != nil {
			return pageUnit{}, false, err
		}
		if !ok || !row.isMember() {
			break
		}
		members = append(members, row)
		w.take()
		if len(members) > maxActivityRunScanRows {
			return pageUnit{}, false, errRunTooLong(w.threadID, first)
		}
	}
	reverseActivityScanRows(members)
	return pageUnit{rows: members, run: true}, true, nil
}

// nextNewerUnit consumes the unit immediately newer than the walk's
// position.
func nextNewerUnit(w *activityScanWalk) (pageUnit, bool, error) {
	first, ok, err := w.peek()
	if err != nil || !ok {
		return pageUnit{}, false, err
	}
	w.take()
	if !first.isMember() {
		return pageUnit{rows: []activityScanRow{first}}, true, nil
	}
	unit := pageUnit{rows: []activityScanRow{first}, run: true}
	if err := absorbNewerMembers(w, &unit); err != nil {
		return pageUnit{}, false, err
	}
	return unit, true, nil
}

// absorbNewerMembers extends a run forward over the walk until a non-member
// row or the end of history.
func absorbNewerMembers(w *activityScanWalk, unit *pageUnit) error {
	for {
		row, ok, err := w.peek()
		if err != nil {
			return err
		}
		if !ok || !row.isMember() {
			return nil
		}
		unit.rows = append(unit.rows, row)
		w.take()
		if len(unit.rows) > maxActivityRunScanRows {
			return errRunTooLong(w.threadID, unit.rows[0])
		}
	}
}

// unitAtOrBefore resolves the whole unit that owns the newest visible
// top-level row at or older than `at`, and leaves both walks positioned
// on its edges so the page can keep walking outward from it.
//
// `at` may name a row that is not in a window at all — the anchor can be
// a subagent child, whose coordinates position the window even though the
// row itself never renders as a timeline row.
func unitAtOrBefore(
	q sqlQueryer,
	threadID string,
	at TimelineCursor,
	scope timelineScope,
) (unit pageUnit, older *activityScanWalk, newer *activityScanWalk, found bool, err error) {
	older = newActivityScanWalk(q, threadID, inclusiveOlderBound(at), false, scope)
	unit, found, err = nextOlderUnit(older)
	if err != nil || !found {
		return pageUnit{}, nil, nil, false, err
	}
	newer = newActivityScanWalk(q, threadID, unit.newest().cursor(), true, scope)
	if unit.run {
		if err := absorbNewerMembers(newer, &unit); err != nil {
			return pageUnit{}, nil, nil, false, err
		}
	}
	return unit, older, newer, true, nil
}

// firstNewerUnit resolves the unit that owns the oldest visible top-level
// row strictly newer than `after`, expanded WHOLE — backward across the
// cursor when that row continues a run the caller's page ended on.
//
// A page range holds only whole units, so a run that grew past the
// caller's last page comes back whole rather than as a headless fragment
// the client would mint a second run record for. The rows the caller
// already excluded are still in the range; they are counted by the stub,
// not shipped again.
func firstNewerUnit(
	q sqlQueryer,
	threadID string,
	after TimelineCursor,
	scope timelineScope,
) (unit pageUnit, newer *activityScanWalk, found bool, err error) {
	newer = newActivityScanWalk(q, threadID, after, true, scope)
	first, ok, err := newer.peek()
	if err != nil || !ok {
		return pageUnit{}, nil, false, err
	}
	if !first.isMember() {
		newer.take()
		return pageUnit{rows: []activityScanRow{first}}, newer, true, nil
	}
	older := newActivityScanWalk(q, threadID, inclusiveOlderBound(after), false, scope)
	previous, hasPrevious, err := nextOlderUnit(older)
	if err != nil {
		return pageUnit{}, nil, false, err
	}
	if hasPrevious && previous.run {
		if err := absorbNewerMembers(newer, &previous); err != nil {
			return pageUnit{}, nil, false, err
		}
		return previous, newer, true, nil
	}
	next, found, err := nextNewerUnit(newer)
	if err != nil || !found {
		return pageUnit{}, nil, false, err
	}
	return next, newer, true, nil
}

// lastOlderUnit is firstNewerUnit's mirror: the unit that owns the newest
// visible top-level row strictly older than `before`, expanded whole —
// forward across the cursor when that row belongs to a run the caller's
// page starts with.
func lastOlderUnit(
	q sqlQueryer,
	threadID string,
	before TimelineCursor,
	scope timelineScope,
) (unit pageUnit, older *activityScanWalk, found bool, err error) {
	older = newActivityScanWalk(q, threadID, before, false, scope)
	unit, found, err = nextOlderUnit(older)
	if err != nil || !found {
		return pageUnit{}, nil, false, err
	}
	if unit.run {
		newer := newActivityScanWalk(q, threadID, unit.newest().cursor(), true, scope)
		if err := absorbNewerMembers(newer, &unit); err != nil {
			return pageUnit{}, nil, false, err
		}
	}
	return unit, older, true, nil
}

// maxWalkScannedRows bounds how many physical rows walkUnitsOlder /
// walkUnitsNewer scan in one page when collapsed runs each ship only 1 row.
// At least one unit is always admitted whole so a single giant run still
// resolves.
func maxWalkScannedRows(budget int) int {
	return max(budget*4, 600)
}

// walkUnitsOlder admits whole units older than the walk's position until
// the shipped-row budget or scanned-row ceiling is reached. The first unit
// is always admitted whole so a single giant run still resolves; once at
// least one unit is admitted, stopping at the scanned-row ceiling prevents
// run-heavy threads from scanning thousands of historical rows per page.
//
// When startsAtTail is true, the first unit admitted is the thread's newest
// unit and is eligible for OpenTailRun expansion.
//
// Units come back in page order, oldest first.
func walkUnitsOlder(w *activityScanWalk, budget int, policy RunShipPolicy, startsAtTail bool) ([]pageUnit, error) {
	var units []pageUnit
	maxScanned := maxWalkScannedRows(budget)
	for shipped, scanned := 0, 0; shipped < budget && (len(units) == 0 || scanned < maxScanned); {
		unit, found, err := nextOlderUnit(w)
		if err != nil {
			return nil, err
		}
		if !found {
			break
		}
		unit.shipWindow(policy, 0, len(unit.rows), nil, startsAtTail && len(units) == 0)
		shipped += unit.shippedRows()
		scanned += len(unit.rows)
		units = append(units, unit)
	}
	for i, j := 0, len(units)-1; i < j; i, j = i+1, j-1 {
		units[i], units[j] = units[j], units[i]
	}
	return units, nil
}

// walkUnitsNewer is walkUnitsOlder's mirror. Units come back in page
// order, which is walk order on this side.
func walkUnitsNewer(w *activityScanWalk, budget int, policy RunShipPolicy) ([]pageUnit, error) {
	var units []pageUnit
	maxScanned := maxWalkScannedRows(budget)
	for shipped, scanned := 0, 0; shipped < budget && (len(units) == 0 || scanned < maxScanned); {
		unit, found, err := nextNewerUnit(w)
		if err != nil {
			return nil, err
		}
		if !found {
			break
		}
		unit.shipWindow(policy, 0, len(unit.rows), nil, false)
		shipped += unit.shippedRows()
		scanned += len(unit.rows)
		units = append(units, unit)
	}
	return units, nil
}
