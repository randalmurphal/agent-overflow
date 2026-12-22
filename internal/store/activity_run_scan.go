package store

import (
	"database/sql"
	"fmt"
	"math"
	"strings"

	"agent-overflow/internal/agentmeta"
)

// The narrow scan behind run classification and stub aggregation
// (docs/architecture/timeline-window-pages.md §2.1 step 3).
//
// A page that ships 30 members of a 5,000-member run still has to know
// what the other 4,970 add up to, so the scan must be able to walk a
// whole run cheaply. It reads narrow columns and no row body: no
// `summary`, no full `meta`, no payload data. Ids and coordinates come
// from timelineArms (ordered, limited, one index walk per physical arm);
// the columns that need the payload join come from a narrow sibling of
// queryHydratedTimelineItems with the same two arms and the same
// local-overlay-wins rule for imported rows.

// maxActivityRunScanRows caps one run expansion. A run longer than this
// is an error rather than a truncated stub: a stub that under-counts
// would put a wrong number in the header and, worse, would leave rows in
// the page's range that no stub counts, which is the invariant every
// held-window and retention decision rests on.
const maxActivityRunScanRows = 100000

// Start small for ordinary pages, then grow the batch only while a walk
// keeps consuming it. Long runs otherwise pay one SQL round trip per 512
// members even though the run must be scanned as one unit.
const (
	activityScanChunkRows    = 512
	maxActivityScanChunkRows = 8192
)

// fileChangeToolNames are the tools whose one call renders as one row per
// file (frontend/src/lib/utils/fileChangeRows.ts). The scan reads the
// file-count expressions only for these, and the Go rule below gates on
// the same set, so a native tool never pays for a JSON walk.
var fileChangeToolNames = []string{
	"Edit", "MultiEdit", "Write", "NotebookEdit", "apply_patch", "file_change", "fileChange",
}

var fileChangeToolNameSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(fileChangeToolNames))
	for _, name := range fileChangeToolNames {
		set[name] = struct{}{}
	}
	return set
}()

// fileChangeToolPredicate is the SQL half of that gate. `trim` matches the
// client, which trims the tool name before looking it up.
var fileChangeToolPredicate = "trim(items.tool_name) IN ('" +
	strings.Join(fileChangeToolNames, "', '") + "')"

// activityScanRow is one visible top-level row, in the only shape run
// classification and stub aggregation need.
type activityScanRow struct {
	ID           string
	TurnIndex    int
	ItemIndex    int
	Kind         string
	ToolName     string
	Status       string
	CompletionOf string
	Rev          int64
	PayloadKind  string
	MCP          string
	// DisplayRows is the row's §4 display-row count, already resolved
	// from the three file-change sources.
	DisplayRows int
	// AgentMessage is true for a user_text row an agent wrote rather than
	// the person (agentMessageRowExpr), which groups as an activity-run member.
	AgentMessage bool
	// BackgroundSettled is true for a backgrounded tool_call whose
	// meta.live_background_active was stamped false when its ending
	// completion landed (possibly in a later activity run after prose or
	// a steered user message).
	BackgroundSettled bool
	// PostsMarked is true for a row of a posts turn (Item.Posts is not
	// PostsNone). A run with such a member is a posts run.
	PostsMarked bool
	// PostsFolded is true for model prose or a generated image of a posts
	// turn that is not a post (postsScanSQL): it joins its run.
	PostsFolded bool
	// TaskID is meta.task_id on non-agent command lifecycle and notification
	// rows, used to match frontend notificationFilter.ts suppression rules
	// without changing physical member counts.
	TaskID string
	// WatchTask is meta.watch_task === true on Monitor notification rows,
	// which are exempt from redundant-bell suppression.
	WatchTask bool
}

func (r activityScanRow) cursor() TimelineCursor {
	return TimelineCursor{TurnIndex: r.TurnIndex, ItemIndex: r.ItemIndex, ItemID: r.ID}
}

// jsonFieldExpr guards every json_extract in this projection. `meta` and
// `payloads.meta` are free-form TEXT columns that can be empty or absent,
// and json_extract over a non-JSON string is a hard SQLite error that
// would fail the whole scan rather than one row.
func jsonFieldExpr(column, path string) string {
	return "CASE WHEN json_valid(" + column + ")" +
		" THEN json_extract(" + column + ", '" + path + "') END"
}

// activityScanColumns is the narrow projection, with caller-supplied
// expressions for the three things an arm cannot write against the `items`
// alias: the payload fields (local payload, or imported payload under a
// local overlay), the row revision and the row's posts value (imported
// history has none).
//
// The three file-change expressions are read separately rather than
// COALESCEd in SQL because the client's precedence falls THROUGH a
// present-but-empty source: `inlineDiff.totalFiles` of 0 does not stop
// `inlineDiff.files` from counting. Folding them in SQL would answer 1
// where the client answers 4.
func activityScanColumns(payloadKind, payloadMeta, posts, rev string) string {
	fileChange := func(expr string) string {
		return "CASE WHEN " + fileChangeToolPredicate + " THEN " + expr + " END"
	}
	return `items.id, items.turn_index, items.item_index,
    items.kind, items.tool_name, items.status, items.completion_of,
    ` + rev + `, ` + payloadKind + `,
    COALESCE(` + jsonFieldExpr("items.meta", "$.mcp") + `, ''),
    ` + fileChange(inlineDiffTotalFilesExpr(payloadMeta)) + `,
    ` + fileChange(inlineDiffFilesLengthExpr(payloadMeta)) + `,
    ` + fileChange(inputFilePathCountExpr("items.meta")) + `,
    ` + agentMessageRowExpr("items.meta") + `,
    ` + backgroundSettledRowExpr("items.meta") + `,
    ` + postsScanSQL(posts) + `,
    COALESCE(CASE WHEN items.kind IN ('tool_call', 'tool_completion', 'notification') AND json_valid(items.meta) AND json_type(items.meta, '$.task_id') = 'text' THEN json_extract(items.meta, '$.task_id') END, ''),
    CASE WHEN items.kind = 'notification' AND json_valid(items.meta) AND json_type(items.meta, '$.watch_task') = 'true' THEN 1 ELSE 0 END`
}

func backgroundSettledRowExpr(itemMeta string) string {
	return "CASE WHEN items.kind = 'tool_call' AND items.is_background = 1 AND json_valid(" + itemMeta + ") AND json_extract(" + itemMeta + ", '$.live_background_active') = 0 THEN 1 ELSE 0 END"
}

// agentMessageRowExpr is 1 for a user_text row the timeline renders as an
// agent message, not the person's message, and 0 for any other row. It is
// the SQL reading of the frontend's isAgentMessageItem
// (frontend/src/lib/utils/agentMessage.ts), which decides the same rows'
// run membership on the client: AgentMessageFilterFor's two origins, plus
// the provider's own agent messages, a Claude peer session's
// (`peer-session`) and a Codex collab agent's (`agent_message.sender`).
// The composer's `expandComposerCommands` makes a row the person's, except
// on a Codex collab message, as the client reads it. The shared
// activity-run vectors hold the two readings to each other.
func agentMessageRowExpr(itemMeta string) string {
	origin := "trim(CASE WHEN json_type(" + itemMeta + ", '$.origin') = 'text' THEN json_extract(" + itemMeta + ", '$.origin') END)"
	composer := "COALESCE(json_type(" + itemMeta + ", '$.expandComposerCommands') = 'true', 0)"
	sender := "COALESCE(json_type(" + itemMeta + ", '$.agent_message.sender') = 'text', 0)"
	return "CASE WHEN items.kind = 'user_text' AND json_valid(" + itemMeta + ") THEN" +
		" ((NOT " + composer + " AND COALESCE(" + origin + " IN ('" +
		agentmeta.OriginAgentThread + "', '" + agentmeta.OriginAgentWake + "', '" + peerSessionOrigin + "'), 0))" +
		" OR " + sender + ")" +
		" ELSE 0 END"
}

// peerSessionOrigin mirrors claude.PeerTurnOrigin, the origin a Claude peer
// session's message carries. Duplicated rather than imported because the
// store does not reach into a provider package; pinned by
// TestPeerSessionOriginMatchesTheProviderConstant.
const peerSessionOrigin = "peer-session"

// inlineDiffTotalFilesExpr is the client's `positiveInteger` test: a
// non-numeric `totalFiles` is not a count, and reading it as one would
// disagree with the client on the same row.
func inlineDiffTotalFilesExpr(payloadMeta string) string {
	return "CASE WHEN json_valid(" + payloadMeta + ")" +
		" AND json_type(" + payloadMeta + ", '$.inlineDiff.totalFiles') IN ('integer', 'real')" +
		" THEN json_extract(" + payloadMeta + ", '$.inlineDiff.totalFiles') END"
}

func inlineDiffFilesLengthExpr(payloadMeta string) string {
	return "CASE WHEN json_valid(" + payloadMeta + ")" +
		" AND json_type(" + payloadMeta + ", '$.inlineDiff.files') = 'array'" +
		" THEN json_array_length(" + payloadMeta + ", '$.inlineDiff.files') END"
}

// inputFilePathCountExpr counts `meta.input.files` the way the client
// does: array entries that are non-empty strings, nothing else.
func inputFilePathCountExpr(itemMeta string) string {
	return "CASE WHEN json_valid(" + itemMeta + ")" +
		" AND json_type(" + itemMeta + ", '$.input.files') = 'array'" +
		" THEN (SELECT COUNT(*) FROM json_each(" + itemMeta + ", '$.input.files') AS paths" +
		" WHERE paths.type = 'text' AND trim(paths.value) <> '') END"
}

func localActivityScanColumns(_, rev string) string {
	return activityScanColumns("COALESCE(payloads.kind, '')", "payloads.meta", armPostsLocal, rev)
}

func importedActivityScanColumns(_, rev string) string {
	return activityScanColumns(
		"COALESCE(local_payloads.kind, imported_payloads.kind, '')",
		"COALESCE(local_payloads.meta, imported_payloads.meta)",
		"0",
		rev,
	)
}

var (
	activityScanBranchesNoFork = buildSelectedTimelineBranches(localActivityScanColumns, importedActivityScanColumns, "", "2, 3", false)
	activityScanBranchesFork   = buildSelectedTimelineBranches(localActivityScanColumns, importedActivityScanColumns, "", "2, 3", true)
)

// queryActivityScanRows resolves ids to scan rows through the physical
// branch that owns each one, in (turn_index, item_index) order. It is
// queryHydratedTimelineItems' narrow sibling and joins payloads exactly
// as that does, local overlay included, so payload kind and the
// file-change sources are the same values a hydrated row would carry.
func queryActivityScanRows(q sqlQueryer, threadID string, capacity int, sel idSelection) (_ []activityScanRow, err error) {
	set, setArgs, found, err := selectedSet(q, sel)
	if err != nil {
		return nil, fmt.Errorf("store: select activity scan rows for %s: %w", threadID, err)
	}
	if !found {
		return nil, nil
	}
	branches, branchArgs, err := resolvePrecomputedTimelineSQL(q, threadID, activityScanBranchesNoFork, activityScanBranchesFork)
	if err != nil {
		return nil, fmt.Errorf("store: query activity scan rows for %s: %w", threadID, err)
	}
	args := make([]any, 0, len(setArgs)+len(branchArgs))
	args = append(args, setArgs...)
	args = append(args, branchArgs...)
	rows, err := q.Query(set+branches, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query activity scan rows for %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: select activity scan rows", &err)

	out := make([]activityScanRow, 0, capacity)
	var row activityScanRow
	var totalFiles sql.NullFloat64
	var diffFiles, inputFiles sql.NullInt64
	var posts int
	targets := []any{
		&row.ID, &row.TurnIndex, &row.ItemIndex,
		&row.Kind, &row.ToolName, &row.Status, &row.CompletionOf,
		&row.Rev, &row.PayloadKind, &row.MCP,
		&totalFiles, &diffFiles, &inputFiles,
		&row.AgentMessage, &row.BackgroundSettled,
		&posts,
		&row.TaskID, &row.WatchTask,
	}
	for rows.Next() {
		row = activityScanRow{}
		if err := rows.Scan(targets...); err != nil {
			return nil, fmt.Errorf("store: scan activity scan row for %s: %w", threadID, err)
		}
		row.DisplayRows = displayRowCount(row.ToolName, totalFiles, diffFiles, inputFiles)
		row.PostsMarked, row.PostsFolded = posts != 0, posts == 2
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate activity scan rows for %s: %w", threadID, err)
	}
	return out, nil
}

// maxDisplayRows bounds one row's projected file count. A count is a
// number a header prints; a provider that reported an absurd one must not
// be able to overflow the sum a run reports.
const maxDisplayRows = 1 << 20

// displayRowCount is §4's display-row rule, in the client's precedence
// order: a positive `inlineDiff.totalFiles`, else a non-empty
// `inlineDiff.files`, else the non-empty string paths of
// `meta.input.files`, else 1. Anything that is not a file-change tool is
// one row whatever its meta says.
func displayRowCount(toolName string, totalFiles sql.NullFloat64, diffFiles, inputFiles sql.NullInt64) int {
	if _, ok := fileChangeToolNameSet[strings.TrimSpace(toolName)]; !ok {
		return 1
	}
	if totalFiles.Valid && totalFiles.Float64 >= 1 && !math.IsInf(totalFiles.Float64, 0) {
		return clampDisplayRows(int64(math.Floor(math.Min(totalFiles.Float64, maxDisplayRows))))
	}
	if diffFiles.Valid && diffFiles.Int64 > 0 {
		return clampDisplayRows(diffFiles.Int64)
	}
	if inputFiles.Valid && inputFiles.Int64 > 0 {
		return clampDisplayRows(inputFiles.Int64)
	}
	return 1
}

func clampDisplayRows(count int64) int {
	if count > maxDisplayRows {
		return maxDisplayRows
	}
	return int(count)
}

// activityScanWalk yields a thread's visible top-level rows outward from
// a coordinate, one chunk of statements at a time, so a page reads only
// as far as its units reach.
type activityScanWalk struct {
	q        sqlQueryer
	threadID string
	scope    timelineScope
	// newer picks the direction: true walks (turn_index, item_index)
	// ascending, false descending.
	newer bool
	// from is the exclusive bound the next chunk reads past. It moves to
	// the last row of each chunk.
	from TimelineCursor
	// buf holds the rows read and not yet consumed, from index `at`.
	buf       []activityScanRow
	at        int
	chunkRows int
	exhausted bool
}

// newActivityScanWalk starts a walk strictly outside `from`. `from` may
// name a row that no longer exists or was never visible: only its
// coordinate is used.
func newActivityScanWalk(q sqlQueryer, threadID string, from TimelineCursor, newer bool, scope timelineScope) *activityScanWalk {
	return &activityScanWalk{q: q, threadID: threadID, newer: newer, from: from, scope: scope, chunkRows: activityScanChunkRows}
}

// peek returns the next unconsumed row in walk order without consuming it.
// ok=false means the walk reached the end of history.
func (w *activityScanWalk) peek() (activityScanRow, bool, error) {
	if w.at >= len(w.buf) {
		if w.exhausted {
			return activityScanRow{}, false, nil
		}
		if err := w.fill(); err != nil {
			return activityScanRow{}, false, err
		}
		if w.at >= len(w.buf) {
			return activityScanRow{}, false, nil
		}
	}
	return w.buf[w.at], true, nil
}

// take consumes the next row in walk order. The caller must have peeked it.
func (w *activityScanWalk) take() {
	w.at++
	if w.at == len(w.buf) {
		w.buf, w.at = nil, 0
	}
}

func (w *activityScanWalk) fill() error {
	sel := beyondCursor(w.scope, w.from, w.newer)
	sel.OrderBy, sel.Limit = "turn_index DESC, item_index DESC", w.chunkRows
	if w.newer {
		sel.OrderBy = "turn_index ASC, item_index ASC"
	}
	selectedSQL, err := timelineIDSelection(w.q, w.threadID, sel)
	if err != nil {
		return err
	}
	chunk, err := queryActivityScanRows(w.q, w.threadID, w.chunkRows, selectedSQL)
	if err != nil {
		return err
	}
	if len(chunk) == 0 {
		w.exhausted = true
		return nil
	}
	if !w.newer {
		reverseActivityScanRows(chunk)
	}
	w.from = chunk[len(chunk)-1].cursor()
	w.buf, w.at = chunk, 0
	if len(chunk) < w.chunkRows {
		w.exhausted = true
	} else if w.chunkRows < maxActivityScanChunkRows {
		w.chunkRows = min(maxActivityScanChunkRows, w.chunkRows*2)
	}
	return nil
}

func reverseActivityScanRows(rows []activityScanRow) {
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
}
