package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// ErrItemSettled is returned by the AppendItemSummary family, and by
// UpdateItemFields with IfStreaming, when the target row exists but is no
// longer streaming: an interrupt or settle has already ended it on a
// different goroutine. Callers drop the late write, distinct from
// sql.ErrNoRows, which means the row is absent.
var ErrItemSettled = errors.New("store: item is no longer streaming")

// itemColumns is the canonical physical-local SELECT projection for
// scanItemRow. Logical timeline reads use itemHydrationColumns so local and
// imported branches can share this same scan order without joining the
// compound timeline_payloads view. Keep both in sync with the Item struct;
// adding a column means updating these lists, insertItemTx, and scanItemRow.
//
// `items.rev` rides last because it is the one column an import arm cannot
// supply from its own row (imported history reads as -1); keeping it at the
// tail means a hand-written arm projection appends one expression instead of
// splicing one into the middle of a positional scan order.
//
// The meta column is the row's meta as a read serves it: a local
// projection merges the row's subagent stamp (servedItemMetaFor), which
// it reads through servedItemJoin.
var itemColumns = `items.id, items.thread_id, items.turn_index, items.item_index,
    items.kind, items.role, items.status, items.summary,
    COALESCE(items.payload_id, ''), COALESCE(payloads.kind, ''), COALESCE(payloads.meta, ''),
    COALESCE(payloads.preview_spans, ''),
    COALESCE(items.input_payload_id, ''),
    items.parent_id, items.is_background, items.completion_of,
    items.tool_name, items.decision, ` + servedItemMetaFor("items.rev") + `, items.posts, items.created_at, items.updated_at,
    ` + streamEndSQL + `,
    items.rev`

// streamEndSQL is Item.StreamEnd over a projection that joins the row's
// payload as `payloads`. A streaming text row's payload is its streamed
// text, appended in the transaction that appends its summary, so the end
// of its last append chunk (or of the base blob, before any chunk) is the
// stream's byte length. The chunk primary key serves the lookup.
const streamEndSQL = `CASE WHEN items.status = 'streaming'
      AND items.kind IN ('assistant_text', 'thinking', 'compaction_reasoning')
      AND payloads.id IS NOT NULL
    THEN COALESCE(
      (SELECT chunks.start_offset + length(chunks.data)
         FROM payload_chunks AS chunks
        WHERE chunks.thread_id = payloads.thread_id AND chunks.payload_id = payloads.id
        ORDER BY chunks.chunk_index DESC LIMIT 1),
      length(payloads.data))
    END`

// servedItemMetaFor is the meta column of an item projection on the arm
// whose revision expression is revExpr: a local row's meta as a read
// serves it (subagentServedMetaSQL, read through servedItemJoin).
// Imported rows carry no stamps.
func servedItemMetaFor(revExpr string) string {
	if revExpr == importedItemRevExpr {
		return "items.meta"
	}
	return subagentServedMetaSQL("items.")
}

const itemInsertPrefix = `INSERT INTO items (id, thread_id, turn_index, item_index, kind, role, status, summary,
		payload_id, input_payload_id, parent_id, is_background, completion_of, tool_name, decision, meta, posts,
		created_at, updated_at, find_text)`

const itemInsertValues = `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
const itemInsertSQL = itemInsertPrefix + ` VALUES ` + itemInsertValues

type sqlExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// scanItemRow accepts either *sql.Row or *sql.Rows via the common
// Scan(...any) error surface and hydrates one Item. Centralising the
// column order here lets the various list/get paths share a single
// definition instead of duplicating twelve field names five times.
func scanItemRow(scanner interface{ Scan(...any) error }) (Item, error) {
	var it Item
	var isBackground int
	var streamEnd sql.NullInt64
	if err := scanner.Scan(
		&it.ID, &it.ThreadID, &it.TurnIndex, &it.ItemIndex,
		&it.Kind, &it.Role, &it.Status, &it.Summary,
		&it.PayloadID, &it.PayloadKind, &it.PayloadMeta,
		&it.PayloadPreviewSpans,
		&it.InputPayloadID,
		&it.ParentID, &isBackground, &it.CompletionOf,
		&it.ToolName, &it.Decision, &it.Meta, &it.Posts, &it.CreatedAt, &it.UpdatedAt,
		&streamEnd,
		&it.Rev,
	); err != nil {
		return Item{}, err
	}
	it.IsBackground = isBackground != 0
	if streamEnd.Valid {
		end := streamEnd.Int64
		it.StreamEnd = &end
	}
	return it, nil
}

// scanItemRows drains a hydrated item result set while reusing one scan target
// slice across iterations, avoiding 24 interface-boxing allocations per row.
func scanItemRows(rows *sql.Rows, initialCap int) ([]Item, error) {
	items := make([]Item, 0, initialCap)
	var it Item
	var isBackground int
	var streamEnd sql.NullInt64
	targets := []any{
		&it.ID, &it.ThreadID, &it.TurnIndex, &it.ItemIndex,
		&it.Kind, &it.Role, &it.Status, &it.Summary,
		&it.PayloadID, &it.PayloadKind, &it.PayloadMeta,
		&it.PayloadPreviewSpans,
		&it.InputPayloadID,
		&it.ParentID, &isBackground, &it.CompletionOf,
		&it.ToolName, &it.Decision, &it.Meta, &it.Posts, &it.CreatedAt, &it.UpdatedAt,
		&streamEnd,
		&it.Rev,
	}
	for rows.Next() {
		it = Item{}
		isBackground = 0
		streamEnd = sql.NullInt64{}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		it.IsBackground = isBackground != 0
		if streamEnd.Valid {
			end := streamEnd.Int64
			it.StreamEnd = &end
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// defaultStatus coerces an empty Status to "completed" so callers that
// don't explicitly set the field still produce a valid row. The CHECK
// constraint would otherwise reject an empty string — this keeps the
// ergonomics of existing callers (InsertItem/AppendItem with a zero-
// value Status) working without forcing every call site to set Status
// explicitly.
func defaultStatus(s string) string {
	if s == "" {
		return "completed"
	}
	return s
}

func defaultItemMeta(meta string) string {
	if meta == "" {
		return "{}"
	}
	return meta
}

func applyItemDefaults(item *Item) {
	if item == nil {
		return
	}
	item.Status = defaultStatus(item.Status)
	item.Meta = defaultItemMeta(item.Meta)
	if item.CreatedAt == 0 {
		item.CreatedAt = nowMillis()
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = item.CreatedAt
	}
}

// turnItemIndexBound reads query, minTurnItemIndexSQL or
// maxTurnItemIndexSQL, for one turn of threadID on q.
func turnItemIndexBound(q sqlQueryer, query, threadID string, turnIndex int) (sql.NullInt64, error) {
	var bound sql.NullInt64
	if err := q.QueryRow(query, threadID, turnIndex).Scan(&bound); err != nil {
		return bound, fmt.Errorf("read the item index bound of %s turn %d: %w", threadID, turnIndex, err)
	}
	return bound, nil
}

func nextItemIndexTx(tx *sql.Tx, threadID string, turnIndex int, label string) (int, error) {
	maxIndex, err := turnItemIndexBound(tx, maxTurnItemIndexSQL, threadID, turnIndex)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", label, err)
	}
	if !maxIndex.Valid {
		return 0, nil
	}
	return int(maxIndex.Int64) + 1, nil
}

// headItemIndexTx mirrors nextItemIndexTx at the turn's HEAD:
// MIN(item_index)-1, or 0 for an empty turn (identical to
// nextItemIndexTx's empty-turn result, so head and tail placement only
// diverge once the turn has rows). Negative indexes are valid — every
// ordering read sorts by (turn_index, item_index), and the mid-turn
// anchor predicate (ItemIndex > 0) correctly treats a head-inserted
// row as turn-initial.
func headItemIndexTx(tx *sql.Tx, threadID string, turnIndex int, label string) (int, error) {
	minIndex, err := turnItemIndexBound(tx, minTurnItemIndexSQL, threadID, turnIndex)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", label, err)
	}
	if !minIndex.Valid {
		return 0, nil
	}
	return int(minIndex.Int64) - 1, nil
}

// itemInsertArgs is the bind list itemInsertSQL takes, in column order.
// It exists so the one-off inserts and the prepared-statement bulk path
// (ApplyImportBatch) cannot drift into two different column orders.
func itemInsertArgs(item Item) []any {
	return []any{
		item.ID, item.ThreadID, item.TurnIndex, item.ItemIndex, item.Kind, item.Role, item.Status, item.Summary,
		nilIfEmpty(item.PayloadID), nilIfEmpty(item.InputPayloadID), item.ParentID,
		boolToInt(item.IsBackground), item.CompletionOf, item.ToolName, item.Decision, item.Meta, item.Posts,
		item.CreatedAt, item.UpdatedAt, insertFindText(item),
	}
}

// insertFindText is the candidate text a row is inserted with
// (find_candidate.go), or NULL for a row whose candidate text reads its
// payload, which the insert trigger reads (trg_items_find_text_insert).
func insertFindText(item Item) any {
	if findPayloadKind(item.Kind) && item.PayloadID != "" {
		return nil
	}
	return findCandidateText(item.Kind, item.Summary, item.Meta, item.ToolName, nil)
}

// itemInsertAdoptingSQL is itemInsertSQL that reports whether the new row
// has a visible child already, in either arm: rows written before their
// parent, which it adopts (cardWrite.inserted).
var itemInsertAdoptingSQL = itemInsertSQL + ` RETURNING ` + aggHasChildSQL("?2", "?1", "")

// insertItemTx inserts one row and indexes its text when the row arrives
// settled (a user message, a fork's copy or a transferred row). A row that
// arrives streaming is indexed later by the write that settles it. The
// index write shares this transaction, so a rolled-back insert leaves
// nothing searchable. w records the row for the subagent cards; a row
// that may anchor a card or count toward one reports its children in the
// same statement.
func insertItemTx(tx *sql.Tx, w *cardWrite, item Item, label string) error {
	row := subagentRowOf(item)
	if err := w.check(row); err != nil {
		return err
	}
	hasChild := false
	if row.anchorable() || row.parentID != "" {
		if err := tx.QueryRow(itemInsertAdoptingSQL, itemInsertArgs(item)...).Scan(&hasChild); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	} else if _, err := tx.Exec(itemInsertSQL, itemInsertArgs(item)...); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	w.inserted(row, hasChild)
	if err := stampDiscardedRowsTx(tx, item); err != nil {
		return err
	}
	return indexSettledItemTx(tx, item.ThreadID, item.ID, item.Kind, item.Status, item.Summary)
}

func insertItemWithIDTx(tx *sql.Tx, w *cardWrite, item Item, label string) error {
	return insertItemTx(tx, w, item, label+" "+item.ID)
}

// itemColumnsSansPayload is itemColumns without the joined payload
// columns (kind, meta, preview spans) and the input payload id, for a
// local read that needs none of them and so joins no payloads: the
// force-close of a turn's running tool calls and the Codex background
// runtime retire. It reads through servedItemJoin like itemColumns.
// Column order in scanItemRowSansPayload must match exactly.
var itemColumnsSansPayload = `items.id, items.thread_id, items.turn_index, items.item_index,
    items.kind, items.role, items.status, items.summary,
    COALESCE(items.payload_id, ''),
    items.parent_id, items.is_background, items.completion_of,
    items.tool_name, items.decision, ` + servedItemMetaFor("items.rev") + `, items.posts, items.created_at, items.updated_at,
    items.rev`

// scanItemRowSansPayload hydrates an Item without the joined payload
// kind / meta columns. PayloadKind and PayloadMeta are left empty on
// the returned row — callers that need those must use scanItemRow.
func scanItemRowSansPayload(scanner interface{ Scan(...any) error }) (Item, error) {
	var it Item
	var isBackground int
	if err := scanner.Scan(
		&it.ID, &it.ThreadID, &it.TurnIndex, &it.ItemIndex,
		&it.Kind, &it.Role, &it.Status, &it.Summary,
		&it.PayloadID,
		&it.ParentID, &isBackground, &it.CompletionOf,
		&it.ToolName, &it.Decision, &it.Meta, &it.Posts, &it.CreatedAt, &it.UpdatedAt,
		&it.Rev,
	); err != nil {
		return Item{}, err
	}
	it.IsBackground = isBackground != 0
	return it, nil
}
