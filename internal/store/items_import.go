package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// ImportRow is one timeline row an import produces: the item plus the
// payloads it owns. Payload is the item's result/content blob and
// InputPayload the tool-call launch input; both are nil when the row has
// none, which is the common case.
type ImportRow struct {
	Item         Item
	Payload      *Payload
	InputPayload *Payload
}

// TurnCompletion settles one turn of an import. It carries every field
// UpdateTurnCompleted takes, including the original CompletedAt — the
// sidebar's activity ordering and LatestTurnCompletedAt derive from that
// column, so an imported thread that restamped it would sort as if it had
// just run.
type TurnCompletion struct {
	TurnID             string
	CompletedAt        int64
	StopReason         string
	AssistantMessageID string
	TokenUsageJSON     string
	ErrorMessage       string
}

// ImportBatch is everything one imported session branch contributes to a
// thread. It is built whole by the import writer and applied in one
// transaction: a 400-row session costs one fsync instead of 400, and a
// failure part-way leaves no half-imported thread behind.
//
// Turns and Rows must be NEW — ApplyImportBatch inserts them, so a
// re-applied batch fails on the primary key rather than silently
// overwriting history. TurnCompletions is the one exception: a refresh
// settles a turn whose row an earlier import already wrote.
type ImportBatch struct {
	Turns           []Turn
	TurnCompletions []TurnCompletion
	Rows            []ImportRow
	Usage           []UsageLedgerRow
}

// ApplyImportBatch writes one session import into threadID in a single
// transaction, in dependency order: turns, their completions, then each
// row's payloads before the item that references them, then usage.
//
// It deliberately does NOT touch threads.updated_at or thread activity.
// An import replays history that already happened; bumping either would
// float every imported thread to the top of the sidebar and mark it
// unread, which is the opposite of what the original timestamps say.
// Item timestamps are likewise written verbatim — applyItemDefaults only
// fills zeros, and imported rows always carry the provider's own.
func (s *Store) ApplyImportBatch(threadID string, batch ImportBatch) (err error) {
	if threadID == "" {
		return fmt.Errorf("store: apply import batch: thread id is required")
	}
	turns, rows, usage, err := scopeImportBatch(threadID, batch)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin import batch tx for thread %s: %w", threadID, err)
	}
	defer rollbackTx(tx, "store: apply import batch", &err)

	// Turns and usage are small prepared-statement loops. Payloads and items
	// use bounded multi-row INSERTs below: large branched transcripts can carry
	// millions of rows, where one driver round trip per row is material.
	if err := importTurnsTx(tx, threadID, turns); err != nil {
		return err
	}
	if err := importTurnCompletionsTx(tx, threadID, batch.TurnCompletions); err != nil {
		return err
	}
	if err := beginImportItemHistoryTx(tx, threadID, len(rows)); err != nil {
		return err
	}
	if err := importRowsSharedTx(tx, threadID, rows); err != nil {
		return err
	}
	if err := finishImportItemHistoryTx(tx, threadID, len(rows)); err != nil {
		return err
	}
	// finishImportItemHistoryTx advanced the thread stamp; the recompute
	// adds no bump of its own.
	w := s.bulkItemWrites(tx, threadID, false)
	touchImportedSubtrees(w, rows)
	if err := w.finish(); err != nil {
		return err
	}
	if err := appendUsageTx(tx, usage); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit import batch tx for thread %s: %w", threadID, err)
	}
	return nil
}

// touchImportedSubtrees records the chains an import batch adds rows
// under, for w to recompute. A row whose parent lies outside the batch may
// hang under a local anchor whose stamp it changes, or under an anchor a
// pointer fork inherits, which w's finish marks (markPlacedAnchorsTx).
func touchImportedSubtrees(w *cardWrite, rows []ImportRow) {
	inBatch := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		inBatch[row.Item.ID] = struct{}{}
	}
	seen := make(map[string]struct{})
	for _, row := range rows {
		parent := row.Item.ParentID
		if parent == "" {
			continue
		}
		if _, internal := inBatch[parent]; internal {
			continue
		}
		if placed := subagentRowOf(row.Item); placed.counts() {
			w.place(placed)
		}
		if _, dup := seen[parent]; dup {
			continue
		}
		seen[parent] = struct{}{}
		w.chains = append(w.chains, parent)
	}
}

// beginImportItemHistoryTx raises the thread's private bulk-load flag. The
// item triggers then suppress their otherwise-per-row UPDATE while this
// transaction loads immutable imported history. Readers cannot observe the
// flag: it exists only in the uncommitted writer transaction. A rollback
// restores it together with every other batch write.
func beginImportItemHistoryTx(tx *sql.Tx, threadID string, rowCount int) error {
	if rowCount == 0 {
		return nil
	}
	result, err := tx.Exec(
		`UPDATE threads SET history_bulk_load = 1
		  WHERE id = ? AND history_bulk_load = 0`,
		threadID,
	)
	if err != nil {
		return fmt.Errorf("store: begin import history revision for thread %s: %w", threadID, err)
	}
	return requireRowsAffected(result, fmt.Sprintf("store: begin import history revision for thread %s", threadID))
}

func finishImportItemHistoryTx(tx *sql.Tx, threadID string, rowCount int) error {
	if rowCount == 0 {
		return nil
	}
	result, err := tx.Exec(
		`UPDATE threads
		    SET history_rev = history_rev + ?, history_bulk_load = 0
		  WHERE id = ? AND history_bulk_load = 1`,
		rowCount, threadID,
	)
	if err != nil {
		return fmt.Errorf("store: finish import history revision for thread %s: %w", threadID, err)
	}
	return requireRowsAffected(result, fmt.Sprintf("store: finish import history revision for thread %s", threadID))
}

// importTurnsTx inserts the batch's turns. Turns are born with a NULL
// completed_at and their completions arrive next; see turnState in
// internal/sessionimport for why none may survive the batch that way.
func importTurnsTx(tx *sql.Tx, threadID string, turns []Turn) (err error) {
	if len(turns) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(
		`INSERT INTO turns (turn_id, thread_id, turn_index, started_at, completed_at,
		    stop_reason, assistant_message_id, token_usage_json, error_message, provider_turn_id)
		 VALUES (?, ?, ?, ?, NULL, '', '', '', '', ?)`)
	if err != nil {
		return fmt.Errorf("store: import turn prepare for thread %s: %w", threadID, err)
	}
	defer closeStmt(stmt, "store: import turns into thread "+threadID, &err)

	for _, turn := range turns {
		if turn.TurnID == "" {
			return fmt.Errorf("store: import batch for thread %s: turn id is required", threadID)
		}
		if _, err := stmt.Exec(
			turn.TurnID, turn.ThreadID, turn.TurnIndex, turn.StartedAt, turn.ProviderTurnID,
		); err != nil {
			return fmt.Errorf("store: import turn %s into thread %s: %w", turn.TurnID, threadID, err)
		}
	}
	return nil
}

// importTurnCompletionsTx settles the batch's turns. These are UPDATEs, not
// inserts, because a refresh settles a turn an earlier import wrote — which
// is also why a completion that matched no row is an error rather than a
// silent no-op.
func importTurnCompletionsTx(tx *sql.Tx, threadID string, completions []TurnCompletion) (err error) {
	if len(completions) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(
		`UPDATE turns
		    SET completed_at = ?,
		        stop_reason = ?,
		        assistant_message_id = ?,
		        token_usage_json = ?,
		        error_message = ?
		  WHERE turn_id = ? AND thread_id = ?`)
	if err != nil {
		return fmt.Errorf("store: import turn completion prepare for thread %s: %w", threadID, err)
	}
	defer closeStmt(stmt, "store: import turn completions into thread "+threadID, &err)

	for _, completion := range completions {
		if completion.TurnID == "" {
			return fmt.Errorf("store: import batch for thread %s: turn completion id is required", threadID)
		}
		if _, err := requireMutableTurnTx(tx, completion.TurnID, "store: import turn completion"); err != nil {
			return err
		}
		result, err := stmt.Exec(
			completion.CompletedAt, completion.StopReason, completion.AssistantMessageID,
			completion.TokenUsageJSON, completion.ErrorMessage, completion.TurnID, threadID,
		)
		if err != nil {
			return fmt.Errorf("store: import turn completion %s: %w", completion.TurnID, err)
		}
		if err := requireRowsAffected(
			result, fmt.Sprintf("store: import turn completion %s", completion.TurnID),
		); err != nil {
			return err
		}
	}
	return nil
}

const importRowsPerInsert = 256

func execImportInsertChunks[T any](
	tx *sql.Tx,
	prefix string,
	values string,
	rows []T,
	argsFor func(T) []any,
	labelFor func(T) string,
	kind string,
) (err error) {
	if len(rows) == 0 {
		return nil
	}
	argsPerRow := len(argsFor(rows[0]))
	fullChunkRows := min(importRowsPerInsert, len(rows))
	fullQuery := importInsertQuery(prefix, values, fullChunkRows)
	var fullStmt *sql.Stmt
	if len(rows) > importRowsPerInsert {
		fullStmt, err = tx.Prepare(fullQuery)
		if err != nil {
			return fmt.Errorf("store: prepare import %s chunks: %w", kind, err)
		}
		defer closeStmt(fullStmt, "store: import "+kind+" chunks", &err)
	}

	for start := 0; start < len(rows); start += importRowsPerInsert {
		end := min(start+importRowsPerInsert, len(rows))
		args := make([]any, 0, (end-start)*argsPerRow)
		for i := start; i < end; i++ {
			args = append(args, argsFor(rows[i])...)
		}
		var err error
		if end-start == fullChunkRows && fullStmt != nil {
			_, err = fullStmt.Exec(args...)
		} else {
			_, err = tx.Exec(importInsertQuery(prefix, values, end-start), args...)
		}
		if err != nil {
			return fmt.Errorf(
				"store: import %s chunk for items %s..%s: %w",
				kind, labelFor(rows[start]), labelFor(rows[end-1]), err,
			)
		}
	}
	return nil
}

func importInsertQuery(prefix, values string, rows int) string {
	var query strings.Builder
	query.Grow(len(prefix) + len(" VALUES ") + (len(values)+1)*rows)
	query.WriteString(prefix)
	query.WriteString(" VALUES ")
	for i := 0; i < rows; i++ {
		if i > 0 {
			query.WriteByte(',')
		}
		query.WriteString(values)
	}
	return query.String()
}

// scopeImportBatch stamps threadID onto every row that carries one and
// applies the item defaults, returning copies so the caller's batch is not
// mutated. A row whose own thread id names a DIFFERENT thread is refused
// rather than silently rewritten: that is a writer bug, and rewriting it
// would file one session's history under another thread.
func scopeImportBatch(threadID string, batch ImportBatch) ([]Turn, []ImportRow, []UsageLedgerRow, error) {
	turns := make([]Turn, len(batch.Turns))
	for i, turn := range batch.Turns {
		if turn.ThreadID != "" && turn.ThreadID != threadID {
			return nil, nil, nil, fmt.Errorf(
				"store: import batch turn %s belongs to thread %s, not %s",
				turn.TurnID, turn.ThreadID, threadID,
			)
		}
		turn.ThreadID = threadID
		turns[i] = turn
	}

	rows := make([]ImportRow, len(batch.Rows))
	for i, row := range batch.Rows {
		if row.Item.ThreadID != "" && row.Item.ThreadID != threadID {
			return nil, nil, nil, fmt.Errorf(
				"store: import batch item %s belongs to thread %s, not %s",
				row.Item.ID, row.Item.ThreadID, threadID,
			)
		}
		if row.Item.Posts != PostsNone {
			// Imported history has no column for it, so the row would read
			// back as ordinary text.
			return nil, nil, nil, fmt.Errorf(
				"store: import batch item %s is marked for a posts turn, which imported history cannot keep", row.Item.ID)
		}
		row.Item.ThreadID = threadID
		applyItemDefaults(&row.Item)
		rows[i] = row
	}

	usage := make([]UsageLedgerRow, len(batch.Usage))
	for i, entry := range batch.Usage {
		if entry.ThreadID != "" && entry.ThreadID != threadID {
			return nil, nil, nil, fmt.Errorf(
				"store: import batch usage row for turn %s belongs to thread %s, not %s",
				entry.TurnID, entry.ThreadID, threadID,
			)
		}
		entry.ThreadID = threadID
		usage[i] = entry
	}
	return turns, rows, usage, nil
}
