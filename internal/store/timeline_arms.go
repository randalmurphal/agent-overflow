package store

import (
	"fmt"
	"strconv"
	"strings"
)

// The `timeline_items` VIEW is a `UNION ALL` of the PHYSICAL sources of a
// thread's rows: the thread-owned `items` overlay, the shared immutable
// import history (`thread_import_chunks` JOIN `import_history_items`, minus
// this thread's `thread_import_item_overrides`) and, for a pointer fork, the
// same two sources of every ancestor in its lineage, cut and filtered by
// inheritedItemVisibleSQL. It is the right way to express a SET of logical
// rows, and the WRONG way to express an ORDERED, LIMITED one.
//
// SQLite cannot push an outer `ORDER BY … LIMIT` into a compound view
// whose ordering keys are not part of the selected result: it runs both
// arms whole, pours them into a temp b-tree, and only then takes the
// first N. On a 67k-item thread the cold-open tail window read 18,079
// pages (74 MB) and 52 ms warm that way; the same rows selected as a
// TOP-LEVEL compound — each arm pre-sorted by its own index, `ORDER BY
// … LIMIT` applied to the compound — plan as `MERGE (UNION ALL)`, read
// 151 pages, and take 1-2 ms.
//
// timelineArms renders that compound. Every ordered or limited read of a
// thread's logical timeline goes through it; `timeline_items` stays for
// unordered whole-thread set reads and thread-level `EXISTS` probes.
// `TestTimelineArmSelectionsWalkIndexes` is the tripwire that keeps the
// class from coming back.
//
// The view's imported arm also starts from the thread's chunk references,
// so a lookup by id, by another key or by turn through it probes every
// chunk the thread references. Those lookups render the arms with
// KeyFirst or Turn instead; TestImportedLookupsDoNotEnumerateChunks pins
// their plans, and TestPointerForkLookupsProbeTheLineage pins the lineage
// arms' plans for a fork.

// importedNotOverridden is the imported arm's half of the view's
// semantics: a thread hides one imported row by writing a
// thread_import_item_overrides entry for it (the local `items` row that
// replaces it is already on the other arm). Every hand-written imported
// arm in this package states it, aliasing the chunk reference `refs` and
// the imported row `items`.
const importedNotOverridden = `NOT EXISTS (
		       SELECT 1 FROM thread_import_item_overrides o
		        WHERE o.thread_id = refs.thread_id AND o.item_id = items.id
		   )`

// inheritedKeyedItemVisibleSQL is inheritedItemVisibleSQL for a lineage arm
// a key drives: ids, a payload, a parent or another lookup key. SQLite has
// no statistics here and prices the cut, a range on the ancestor's
// idx_items_thread_turn_item_unique, below an id list or a partial key
// index, and so walks the ancestor's history below the cut. The unary plus
// keeps the cut a filter on the rows the key's index finds.
const inheritedKeyedItemVisibleSQL = `(+items.turn_index, +items.item_index) < (l.cut_turn_index, l.cut_item_index)
   AND ` + inheritedItemNotHiddenSQL

// importedItemRevExpr is the imported arm's `items.rev`. Imported history
// rows live in shared immutable chunks keyed by chunk id, so there is no
// thread-scoped place to stamp a per-row revision on them the way the item
// triggers stamp `items.rev` (docs/architecture/thread-replica-sync.md
// §3.1). -1 is the honest answer rather than a fabricated number: it can
// never equal a real stamp, and window verification refuses any window that
// contains one instead of treating an unstampable row as proof of freshness.
// A fork's inherited rows carry it too: they are stamped in their owner's
// history, not the fork's.
//
// The CAST is load-bearing. A bare literal has no affinity, `items.rev` has
// INTEGER affinity, and SQLite refuses to push WHERE terms into a UNION ALL
// whose arms disagree on any result column's affinity. A correlated join
// against `timeline_items` (threadColumns' proposed-plan probe, the
// ListThreadsWithItems EXISTS) then materializes the whole view per outer
// row: a full scan of `items` for every thread in the sidebar.
// TestTimelineItemsViewJoinPushesDown pins the plan.
const importedItemRevExpr = `CAST(-1 AS INTEGER)`

// timelineSelection describes one ordered/limited read of a thread's
// logical timeline. It is rendered once per physical arm, so a predicate
// or a projection is written once and cannot drift between them.
type timelineSelection struct {
	// Columns renders the arm's projection. Its arguments are the two
	// expressions an arm cannot write against the `items` alias: the
	// row's logical thread id (`items` owns it locally; the chunk
	// reference owns it for imported rows; the lineage row for a fork's
	// inherited rows) and the row revision (`items.rev` locally,
	// importedItemRevExpr for imported and inherited history) — most
	// callers ignore both. Every other column is written against the
	// `items` alias, which EVERY arm carries.
	//
	// The projection MUST name every ORDER BY key: a compound's ORDER BY
	// can only reference its own result columns, and it is precisely
	// ordering by a column the subquery does not return that forces the
	// temp b-tree this helper exists to avoid.
	Columns func(threadIDExpr, revExpr string) string

	// Source, when non-empty, is a row source CROSS JOINed AHEAD of the
	// timeline table in every arm (`rel` for the subagent descendant
	// walk). CROSS JOIN is a planner directive: it pins the caller's
	// small driving set on the outer side instead of letting the planner
	// rescan the thread per row.
	Source string

	// KeyFirst drives the imported arms from import_history_items through
	// an index that leads with a key Where pins (items.id, parent_id,
	// completion_of, meta.task_id, meta.transcript_root_id), then probes
	// the row's chunk for membership in the thread (or, on a lineage arm,
	// in the ancestor). The arm then costs the matching rows, not one
	// probe per chunk the thread references. Where MUST pin such a key:
	// without one the arm reads every imported row in the database.
	KeyFirst bool

	// FilterCut makes a lineage arm filter the ancestor's rows by the
	// fork's cut instead of ranging over the cut, for a selection whose
	// Where pins a key or a partial index's predicate that a local index
	// finds (materializedIDSelection, ListUnsettledTurnItems). KeyFirst and
	// Source imply it.
	FilterCut bool

	// Turn, when non-empty, pins the selection to one turn, or with
	// FromTurn to that turn and every later one. It is an SQL expression,
	// boundInt, a numbered intParam or an outer query's column, and TurnArgs are its
	// bind values, emitted at each place the expression is rendered. The
	// imported arms read only the chunk references whose turn range can
	// hold such a turn (importedTurnRange), so a turn past
	// the thread's imported history reads no chunk at all, and a lineage
	// arm whose cut precedes the turn reads nothing.
	//
	// FromTurn renders its row bound inside likely(). Without statistics
	// SQLite prices a turn bound as selective as a (turn_index,
	// item_index) bound in Where and picks the turn bound, which starts
	// the arm's walk at the turn's first row: a cursor deep in a long turn
	// would walk the turn up to the cursor. likely() makes Where's bound
	// the key, and the turn bound the key only when Where has none.
	Turn     string
	TurnArgs []any
	FromTurn bool

	// Thread, when non-empty, is the SQL expression that names the thread
	// in place of a bound thread id: an outer query's column, for a
	// selection correlated per outer row, which renders through
	// correlatedTimelineArms, or a numbered parameter of a text that is
	// the same for every thread (turnItemIndexSQL).
	Thread string

	// Where is the arm predicate, qualified with the `items.` alias and
	// EXCLUDING the thread-id term each arm supplies itself. The alias is
	// mandatory: the imported arm also has `refs` in scope and a lineage
	// arm `l`, and an unqualified column would be free to bind to them.
	// armPosts and armPostsByRowID in Where or Columns render as the arm
	// row's posts value (posts_rows.go).
	Where string

	// WhereArgs are Where's bind values. They are emitted once per arm.
	WhereArgs []any

	// OrderBy is the compound's ordering, written in the projection's
	// OUTPUT column names ("turn_index DESC, item_index DESC"). Empty
	// renders no ORDER BY. Leave it empty when the reader needs no order
	// or orders or aggregates the rows itself, as the hydrator
	// (queryHydratedTimelineItems) and a subagent aggregate's window
	// functions do: an ORDER BY with no Limit then only makes the compound
	// merge its arms and sort the imported arm's rows.
	OrderBy string

	// Limit caps the compound, rendered as a literal. Zero renders no
	// LIMIT clause, and timelineArms refuses a negative Limit. A caller
	// whose budget is caller-supplied must reject zero before it gets
	// here.
	Limit int

	// RowIDs adds each row's locator to the projection: own_rowid, the
	// rowid of the thread's own `items` row, inherited_rowid, of an
	// ancestor's `items` row a fork shows, and imported_rowid, of an
	// `import_history_items` row; the other two are NULL. Every index
	// holds the rowid, so an arm that selects off a covering index stays
	// on it, and the reader reads the columns the index lacks by rowid,
	// for only the rows the limit keeps (locatedRowsSQL).
	RowIDs bool
}

// everyLineageLevel is the depth of a correlated selection: the outer
// row's thread, and so its depth, is not known when the SQL is written, and
// one pair of arms reads every level.
const everyLineageLevel = -1

// timelineArms renders sel as the UNION ALL of every physical source of
// threadID's logical timeline with `ORDER BY … LIMIT …` applied to the
// compound, and returns the SQL plus its bind values in wire order: per arm
// the thread id, the turn and the predicate args.
//
// The sources are the thread's own `items`, its imported history and, for a
// pointer fork, one local and one imported arm per lineage level
// (lineageArms). The rows and their order are identical to the same
// selection against `timeline_items`, because the arms ARE the view's arms:
// same override and hidden-row exclusions, same predicate, and
// (turn_index, item_index) is unique across all of them by the v61 overlap
// triggers and the fork position triggers, so nothing depends on how a tie
// breaks.
//
// q reads the lineage depth; pass the transaction or pool that runs the
// rendered SQL. A thread that is not a fork renders exactly its own two
// arms. The arms join the lineage rows themselves, so a depth read in an
// earlier snapshot can only add a level that returns nothing.
func timelineArms(q sqlQueryer, threadID string, sel timelineSelection) (string, []any, error) {
	arms, err := timelineArmsSelection(q, threadID, sel)
	return arms.sql, arms.args, err
}

// timelineArmsSelection is timelineArms with whether it rendered a pair of
// arms per lineage level (idSelection.perLevel).
func timelineArmsSelection(q sqlQueryer, threadID string, sel timelineSelection) (idSelection, error) {
	if sel.Thread != "" {
		return idSelection{}, fmt.Errorf("store: timeline selection correlated on %s renders through correlatedTimelineArms", sel.Thread)
	}
	if sel.Limit < 0 {
		return idSelection{}, fmt.Errorf("store: timeline selection limit %d for %s is negative", sel.Limit, threadID)
	}
	depth, err := forkLineageDepth(q, threadID)
	if err != nil {
		return idSelection{}, err
	}
	sql, args := renderTimelineArms(threadID, depth, sel)
	return idSelection{sql: sql, args: args, perLevel: perLevelLineage(depth, sel)}, nil
}

// correlatedTimelineArms renders a selection correlated on sel.Thread. Every
// lineage level reads through one pair of arms, so the selection is exact
// for any outer row; it is for existence probes and key lookups, not for an
// ordered page, which could not merge the levels by index.
func correlatedTimelineArms(sel timelineSelection) (string, []any) {
	return renderTimelineArms("", everyLineageLevel, sel)
}

// renderTimelineArms renders sel for a thread whose lineage is depth levels
// deep, or with everyLineageLevel for any depth.
//
// A thread that is not a fork renders its own arms. An ordered selection
// (OrderBy or Limit) of a fork renders a pair of arms per level: a nearer
// level can hold rows that replace inherited ones at the same positions,
// so one arm per level stays ordered by its own index, the lineage probe
// is a one-row primary key lookup, and the compound merges them instead of
// sorting every inherited row. Any other selection of a fork renders one
// pair over every level, whose rows are the same.
//
// The per-level statement grows with depth, about 25 cursors a level, and
// SQLite 3.54 refuses a CTE reference expanded once a statement holds 1000
// cursors (select.c withExpand). So a per-level selection holds no CTE
// reference and runs as its own statement, never inside another
// (idSelection.perLevel); every other statement keeps one text at every
// depth (TestForkReadsKeepTheirShapeAtEveryDepth).
func renderTimelineArms(threadID string, depth int, sel timelineSelection) (string, []any) {
	r := newArmRenderer(threadID, sel)
	r.ownArms()
	switch {
	case depth == 0:
	case perLevelLineage(depth, sel):
		for level := 1; level <= depth; level++ {
			r.lineageArms("\n		   AND l.depth = " + strconv.Itoa(level))
		}
	default:
		r.lineageArms("")
	}
	return r.finish()
}

// perLevelLineage reports whether renderTimelineArms renders sel for a
// thread depth levels deep with a pair of arms per level.
func perLevelLineage(depth int, sel timelineSelection) bool {
	return depth > 0 && (sel.OrderBy != "" || sel.Limit > 0)
}

// inheritedTimelineArms renders only sel's lineage arms for threadID: the
// rows it shows from its ancestors, on the levels levelFilter (a predicate
// on the lineage row `l`, or "") selects. A fork's own writes to rows it
// inherits (fork_retract.go, snapshotRowsTx) use it, so they find
// inherited rows through the same sources and visibility rule as every
// timeline read.
func inheritedTimelineArms(threadID, levelFilter string, sel timelineSelection) (string, []any) {
	r := newArmRenderer(threadID, sel)
	r.lineageArms(levelFilter)
	return r.finish()
}

// ownTimelineArms renders only sel's own arms for threadID: its local rows
// and its imported history, without the rows it inherits.
func ownTimelineArms(threadID string, sel timelineSelection) (string, []any) {
	r := newArmRenderer(threadID, sel)
	r.ownArms()
	return r.finish()
}

// armRenderer is one selection rendered into arms: the row sources, turn
// bounds and bind values every arm of the selection shares.
type armRenderer struct {
	b                     armBuilder
	sel                   timelineSelection
	thread                string
	threadArgs            []any
	localWhere            string
	importedWhere         string
	localColumns          func(thread, rev string) string
	importedColumns       func(thread, rev string) string
	source                string
	importedSource        string
	lineageImportedSource string
	turnArgs              []any
	localTurn             string
	importedTurn          string
	lineageCut            string
	localTurnRenders      int
	importedTurnRenders   int
}

func newArmRenderer(threadID string, sel timelineSelection) *armRenderer {
	// The thread id is bound where the planner cannot read it. A pair of
	// arms per level binds it again per arm, and SQLite keeps one mark for
	// every parameter from the 32nd on: a read one there would expire the
	// statement whenever any integer from the 32nd on moves between 0 or 1
	// and another value (sql_rebind_test.go).
	r := &armRenderer{sel: sel, thread: boundText}
	if sel.Thread != "" {
		r.thread = sel.Thread
	} else {
		r.threadArgs = []any{threadID}
	}
	if sel.Where != "" {
		r.localWhere = "\n		   AND " + renderArmPosts(localArmPosts, sel.Where)
		r.importedWhere = "\n		   AND " + renderArmPosts(importedArmPosts, sel.Where)
	}
	r.localColumns = func(thread, rev string) string { return renderArmPosts(localArmPosts, sel.Columns(thread, rev)) }
	r.importedColumns = func(thread, rev string) string { return renderArmPosts(importedArmPosts, sel.Columns(thread, rev)) }
	if sel.Source != "" {
		r.source = sel.Source + "\n		  CROSS JOIN "
	}
	refs := "thread_import_chunks refs"
	if index := chunkRefsIndex(sel); index != "" {
		refs += " INDEXED BY " + index
	}
	switch {
	case sel.Source != "" || sel.KeyFirst:
		r.importedSource = r.source + "import_history_items items\n\t\t  CROSS JOIN thread_import_chunks refs ON refs.chunk_id = items.chunk_id"
		r.lineageImportedSource = r.source + "thread_fork_lineage l\n\t\t  CROSS JOIN import_history_items items\n\t\t  CROSS JOIN thread_import_chunks refs ON refs.chunk_id = items.chunk_id AND refs.thread_id = l.ancestor_id"
	case sel.Turn != "":
		r.importedSource = refs + "\n\t\t  CROSS JOIN import_history_items items ON items.chunk_id = refs.chunk_id"
		r.lineageImportedSource = "thread_fork_lineage l\n\t\t  CROSS JOIN " + refs + " ON refs.thread_id = l.ancestor_id\n\t\t  CROSS JOIN import_history_items items ON items.chunk_id = refs.chunk_id"
	default:
		r.importedSource = refs + "\n\t\t  JOIN import_history_items items ON items.chunk_id = refs.chunk_id"
		r.lineageImportedSource = "thread_fork_lineage l\n\t\t  CROSS JOIN " + refs + " ON refs.thread_id = l.ancestor_id\n\t\t  JOIN import_history_items items ON items.chunk_id = refs.chunk_id"
	}
	switch {
	case sel.Turn != "" && sel.FromTurn:
		r.localTurn = "\n		   AND likely(items.turn_index >= " + sel.Turn + ")"
		r.importedTurn = "\n		   AND refs.max_turn_index >= " + sel.Turn +
			"\n		   AND likely(items.turn_index >= " + sel.Turn + ")"
		r.localTurnRenders, r.importedTurnRenders = 1, 2
	case sel.Turn != "":
		r.localTurn = "\n		   AND items.turn_index = " + sel.Turn
		r.importedTurn = "\n		   AND " + importedTurnRange(sel.Turn) +
			"\n		   AND items.turn_index = " + sel.Turn
		r.localTurnRenders, r.importedTurnRenders = 1, 3
	}
	if sel.Turn != "" {
		r.turnArgs = sel.TurnArgs
		// An ancestor shows the fork nothing at or after its cut turn's
		// end, so a turn past the cut reads no ancestor row at all.
		r.lineageCut = "\n		   AND l.cut_turn_index >= " + sel.Turn
	}
	return r
}

// ownArms renders the thread's own local and imported arms.
func (r *armRenderer) ownArms() {
	sel := r.sel
	r.b.arm(`SELECT `+r.localColumns("items.thread_id", "items.rev")+r.rowIDs(ownRowIDs)+`
		  FROM `+r.source+`items
		 WHERE items.thread_id = `+r.thread+r.localTurn+r.localWhere,
		r.threadArgs, repeatArgs(r.localTurnRenders, r.turnArgs), sel.WhereArgs)
	r.b.arm(`SELECT `+r.importedColumns("refs.thread_id", importedItemRevExpr)+r.rowIDs(importedRowIDs)+`
		  FROM `+r.importedSource+`
		 WHERE refs.thread_id = `+r.thread+r.importedTurn+r.importedWhere+`
		   AND `+importedNotOverridden,
		r.threadArgs, repeatArgs(r.importedTurnRenders, r.turnArgs), sel.WhereArgs)
}

// lineageArms renders the local and imported arms of the lineage levels
// level selects. A lookup (KeyFirst, FilterCut or rows from Source) finds the
// ancestor's rows by its key and filters them by the cut; any other
// selection walks the ancestor's timeline index up to the cut.
func (r *armRenderer) lineageArms(level string) {
	sel := r.sel
	visible := inheritedItemVisibleSQL
	if sel.KeyFirst || sel.Source != "" || sel.FilterCut {
		visible = inheritedKeyedItemVisibleSQL
	}
	r.b.arm(`SELECT `+r.localColumns("l.thread_id", importedItemRevExpr)+r.rowIDs(inheritedRowIDs)+`
		  FROM `+r.source+`thread_fork_lineage l
		  CROSS JOIN items ON items.thread_id = l.ancestor_id
		 WHERE l.thread_id = `+r.thread+level+r.lineageCut+r.localTurn+r.localWhere+`
		   AND `+visible,
		r.threadArgs, repeatArgs(1+r.localTurnRenders, r.turnArgs), sel.WhereArgs)
	r.b.arm(`SELECT `+r.importedColumns("l.thread_id", importedItemRevExpr)+r.rowIDs(importedRowIDs)+`
		  FROM `+r.lineageImportedSource+`
		 WHERE l.thread_id = `+r.thread+level+r.lineageCut+r.importedTurn+r.importedWhere+`
		   AND `+importedNotOverridden+`
		   AND `+visible,
		r.threadArgs, repeatArgs(1+r.importedTurnRenders, r.turnArgs), sel.WhereArgs)
}

// localArmPosts and importedArmPosts render the posts placeholders of a
// local and an imported arm.
var (
	localArmPosts    = strings.NewReplacer(armPosts, armPostsLocal, armPostsByRowID, armPostsByRowIDLocal)
	importedArmPosts = strings.NewReplacer(armPosts, "0", armPostsByRowID, "0")
)

// renderArmPosts renders the posts placeholders in text with arm. Few
// selections hold one, and a Replacer pass over every arm's columns and
// predicate costs about a microsecond per timeline read, so text without
// one is returned as it is.
func renderArmPosts(arm *strings.Replacer, text string) string {
	if !strings.Contains(text, armPostsPrefix) {
		return text
	}
	return arm.Replace(text)
}

// The row locators of each kind of arm (RowIDs).
const (
	ownRowIDs       = ", items.rowid AS own_rowid, NULL AS inherited_rowid, NULL AS imported_rowid"
	inheritedRowIDs = ", NULL AS own_rowid, items.rowid AS inherited_rowid, NULL AS imported_rowid"
	importedRowIDs  = ", NULL AS own_rowid, NULL AS inherited_rowid, items.rowid AS imported_rowid"
)

// rowIDs is locators when the selection asks for them (RowIDs).
func (r *armRenderer) rowIDs(locators string) string {
	if !r.sel.RowIDs {
		return ""
	}
	return locators
}

// locatedRowsSQL reads columns for each row walk selects, in walk's
// order. walk is a selection rendered with RowIDs and ordered by
// (turn_index, item_index) in direction, ASC or DESC; SQLite takes the
// order from walk rather than sorting again. columns are written against
// w, walk's projection, and the row w locates: `local`, its `items` row,
// or `imported`, its `import_history_items` row, read as NULL when w
// locates the other (locatedColumn, locatedRevSQL).
func locatedRowsSQL(columns, walk, direction string) string {
	return `SELECT ` + columns + `
		  FROM (
` + walk + `
) w
		  LEFT JOIN items local ON local.rowid = COALESCE(w.own_rowid, w.inherited_rowid)
		  LEFT JOIN import_history_items imported ON imported.rowid = w.imported_rowid
		 ORDER BY w.turn_index ` + direction + `, w.item_index ` + direction
}

// locatedColumn is column of the row a locatedRowsSQL row locates.
func locatedColumn(column string) string {
	return "COALESCE(local." + column + ", imported." + column + ")"
}

// locatedRevSQL is a locatedRowsSQL row's revision: its own row's `rev`,
// importedItemRevExpr for an inherited or imported row.
const locatedRevSQL = `CASE WHEN w.own_rowid IS NULL THEN ` + importedItemRevExpr + ` ELSE local.rev END`

// chunkRefsIndex is the index a limited imported arm walks its thread's
// chunk references through when they drive the arm. SQLite sorts an
// imported arm's rows, and once its sorter holds the limit it stops
// reading a chunk at the first selected row that sorts after them. An arm
// that visits the chunks in its read's order therefore reads the chunks
// its rows come from, and each other chunk only up to its first selected
// row, where visited in the other order it would read every row. A
// newest-first read walks them newest first
// (idx_thread_import_chunks_newest), any other read, including a turn's,
// oldest first. Without statistics the planner prices both indexes alike,
// so the arm names its index.
//
// A read with no limit reads every row in any chunk order and names no
// index (""): a named index would also bind an arm the planner drives
// from an imported key, such as a scope's parent or a completion, and
// make it read all of the thread's chunk references per row instead of
// probing the row's own by chunk id.
func chunkRefsIndex(sel timelineSelection) string {
	if sel.Limit == 0 {
		return ""
	}
	if strings.HasPrefix(sel.OrderBy, "turn_index DESC") && (sel.Turn == "" || sel.FromTurn) {
		return "idx_thread_import_chunks_newest"
	}
	return "idx_thread_import_chunks_turns"
}

// finish applies the compound's ordering and limit.
func (r *armRenderer) finish() (string, []any) {
	sql, args := r.b.sql.String(), r.b.args
	if r.sel.OrderBy != "" {
		sql += "\n		 ORDER BY " + r.sel.OrderBy
	}
	if r.sel.Limit > 0 {
		sql += "\n		 LIMIT " + strconv.Itoa(r.sel.Limit)
	}
	return sql, args
}

// armBuilder joins compound arms with UNION ALL and collects their bind
// values in the order the arms render them.
type armBuilder struct {
	sql  strings.Builder
	args []any
}

func (b *armBuilder) arm(sql string, args ...[]any) {
	if b.sql.Len() > 0 {
		b.sql.WriteString("\n		UNION ALL\n		")
	}
	b.sql.WriteString(sql)
	for _, a := range args {
		b.args = append(b.args, a...)
	}
}

// repeatArgs is n copies of args, for an expression rendered n times.
func repeatArgs(n int, args []any) []any {
	if n <= 0 || len(args) == 0 {
		return nil
	}
	var out []any
	for range n {
		out = append(out, args...)
	}
	return out
}

// importedTurnRange limits an imported arm's chunk references (`refs`)
// to the ones whose turn range can hold turn, an SQL expression rendered
// twice. idx_thread_import_chunks_turns ranges over the leading
// max_turn_index term, so a turn past the imported history matches no
// reference.
func importedTurnRange(turn string) string {
	return "refs.max_turn_index >= " + turn + " AND refs.min_turn_index <= " + turn
}

// forkLineageDepthSQL reads how many ancestor levels a thread reads.
const forkLineageDepthSQL = `SELECT COALESCE(MAX(depth), 0) FROM thread_fork_lineage WHERE thread_id = ?`

// forkLineageDepth is the number of ancestor levels threadID reads
// through: zero for every thread that is not a pointer fork.
func forkLineageDepth(q sqlQueryer, threadID string) (int, error) {
	if crt, ok := q.(*contextReadTx); ok {
		if depth, cached := crt.lineageDepths[threadID]; cached {
			return depth, nil
		}
	}
	var depth int
	if err := q.QueryRow(forkLineageDepthSQL, threadID).Scan(&depth); err != nil {
		return 0, fmt.Errorf("store: read fork lineage depth for %s: %w", threadID, err)
	}
	if crt, ok := q.(*contextReadTx); ok {
		if crt.lineageDepths == nil {
			crt.lineageDepths = make(map[string]int, 2)
		}
		crt.lineageDepths[threadID] = depth
	}
	return depth, nil
}

// timelineIDColumns is the projection every id-selection uses: the id the
// hydrator resolves, plus the two ordering keys the compound needs to
// merge its arms instead of sorting them. Callers wrap the compound in
// `SELECT id FROM (…)` so the hydrator still sees a single `id` column.
func timelineIDColumns(string, string) string {
	return `items.id AS id, items.turn_index AS turn_index, items.item_index AS item_index`
}

// timelineIDSelection is the whole shape of an ordered, limited id page:
// the compound wrapped so it presents one `id` column.
func timelineIDSelection(q sqlQueryer, threadID string, sel timelineSelection) (idSelection, error) {
	sel.Columns = timelineIDColumns
	arms, err := timelineArmsSelection(q, threadID, sel)
	if err != nil {
		return idSelection{}, err
	}
	arms.sql = "SELECT id FROM (\n" + arms.sql + "\n)"
	return arms, nil
}

// turnIDSelection selects the ids of one turn's logical rows.
func turnIDSelection(q sqlQueryer, threadID string, turnIndex int) (idSelection, error) {
	return timelineIDSelection(q, threadID, timelineSelection{Turn: boundInt, TurnArgs: []any{turnIndex}})
}

// timelineKeyedIDSelection selects the ids of the few rows a key pins,
// ordered by orderBy (over result columns of project) and cut to limit,
// which must be positive. The materialized key rows are ordered
// afterwards: ordering the arms themselves would invite the local arm to
// walk its ordering index and test the key per row instead.
func timelineKeyedIDSelection(q sqlQueryer, threadID string, project, where string, whereArgs []any, orderBy string, limit int) (idSelection, error) {
	return materializedIDSelection(q, threadID, timelineSelection{
		Columns:   func(string, string) string { return "items.id AS id, " + project },
		KeyFirst:  true,
		Where:     where,
		WhereArgs: whereArgs,
	}, orderBy, limit)
}

// materializedIDSelection renders sel's arms without an ordering,
// materializes the few rows they select, and orders and cuts those. It is
// the shape for a key an index finds on every arm but that does not order
// the arm: ordering the arms would let the local arm walk its ordering
// index and test the key per row. sel's projection names id and every
// orderBy column; sel carries no ordering or limit of its own.
func materializedIDSelection(q sqlQueryer, threadID string, sel timelineSelection, orderBy string, limit int) (idSelection, error) {
	if limit <= 0 {
		return idSelection{}, fmt.Errorf("store: materialized timeline selection limit %d for %s is not positive", limit, threadID)
	}
	if sel.OrderBy != "" || sel.Limit != 0 {
		return idSelection{}, fmt.Errorf("store: materialized timeline selection for %s orders its arms", threadID)
	}
	sel.FilterCut = true
	sql, args, err := timelineArms(q, threadID, sel)
	if err != nil {
		return idSelection{}, err
	}
	return idSelection{sql: "WITH keyed AS MATERIALIZED (\n" + sql + "\n) SELECT id FROM keyed ORDER BY " + orderBy + " LIMIT " + strconv.Itoa(limit), args: args}, nil
}

// The MIN and MAX item_index of one turn's logical rows, NULL when the turn
// has none, bound to the thread (?1) and the turn (?2). Read them with
// turnItemIndexBound.
var (
	minTurnItemIndexSQL = turnItemIndexSQL("MIN")
	maxTurnItemIndexSQL = turnItemIndexSQL("MAX")
)

// turnItemIndexSQL renders aggregate, MIN or MAX, of one turn's item_index
// as one text for every thread and depth. Each arm takes its own bound, so
// a local arm reads one entry of its turn index instead of every row of the
// turn: the thread's own arms once, and the inherited arms once per lineage
// level, correlated on the level so each reads one ancestor. A turn past a
// level's cut reads nothing there.
func turnItemIndexSQL(aggregate string) string {
	sel := timelineSelection{
		Columns: func(string, string) string { return aggregate + "(items.item_index) AS item_index" },
		Thread:  textParam("?1"),
		Turn:    intParam("?2"),
	}
	own, _ := ownTimelineArms("", sel)
	inherited, _ := inheritedTimelineArms("", "\n		   AND l.depth = lv.depth", sel)
	return "SELECT " + aggregate + "(item_index) FROM (\n" + own + `
		UNION ALL
		SELECT (SELECT ` + aggregate + `(item_index) FROM (
` + inherited + `
		)) AS item_index
		  FROM thread_fork_lineage lv
		 WHERE lv.thread_id = ` + sel.Thread + `
)`
}
