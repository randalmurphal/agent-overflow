package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// FlushQueueItem holds one accepted message until a durable user row
// replaces it, the composer takes it back or its owner drops it.
//
// `Payload` is the app's opaque flush-queue JSON (attachment ids, plan and
// diff-review provenance, composer-command provenance). The store never
// decodes it — the shape belongs to `internal/flushqueue` — and a row whose
// payload no longer decodes still carries its `Message`, which is the part a
// person typed.
type FlushQueueItem struct {
	ID       string
	ThreadID string
	// SendID is the client-minted per-send idempotency id, or "" for an
	// app-internal injector and for any client too old to mint one.
	SendID     string
	Message    string
	Payload    json.RawMessage
	EnqueuedAt int64
	// DispatchItemID identifies an unconfirmed deferred write. All members
	// of a joined write name the same user row.
	DispatchItemID string
}

// InsertFlushQueueItem persists one queued message. It runs BEFORE the
// in-memory register, so a failure here fails the whole enqueue visibly
// rather than leaving a message whose only copy is process memory.
func (s *Store) InsertFlushQueueItem(item FlushQueueItem) error {
	return insertFlushQueueItem(s.db, item)
}

// EnsureFlushQueueItem persists a queued message that the app is putting
// back on the queue, unless its row is still there. A message taken back from
// a session it had already reached lost its row at that write; the requeue
// gives it one again before the in-memory register, as InsertFlushQueueItem
// does for a new message.
func (s *Store) EnsureFlushQueueItem(item FlushQueueItem) error {
	return writeFlushQueueItem(s.db, item, ` ON CONFLICT(id) DO NOTHING`)
}

// PromoteStaleUserRowToFlushQueueItem atomically retires staleUserItemID (its
// timeline user row and any diff-review claims) and inserts item into
// flush_queue_items in one SQLite transaction. Used before a deferred
// (!eagerPersist) redispatch of a rowless retry so no crash window leaves
// either zero durable copies or two durable copies.
func (s *Store) PromoteStaleUserRowToFlushQueueItem(item FlushQueueItem, staleUserItemID string) ([]DiffReviewReturnedComments, error) {
	if strings.TrimSpace(item.ID) == "" {
		return nil, fmt.Errorf("store: promote stale user row: flush queue item id is required")
	}
	if strings.TrimSpace(item.ThreadID) == "" || strings.TrimSpace(staleUserItemID) == "" {
		return nil, fmt.Errorf("store: promote stale user row: thread and stale user item id are required")
	}
	var returned []DiffReviewReturnedComments
	err := s.writeItems(item.ThreadID, nil, "promote stale user row "+item.ThreadID+"/"+staleUserItemID+" to "+item.ID, func(tx *sql.Tx, w *cardWrite) error {
		var err error
		returned, err = retireUndeliveredUserRowTx(tx, w, item.ThreadID, staleUserItemID)
		if err != nil {
			return err
		}
		return writeFlushQueueItem(tx, item, ` ON CONFLICT(id) DO NOTHING`)
	})
	if err != nil {
		return nil, err
	}
	return returned, nil
}

// UpdateFlushQueueItemPayload replaces the opaque payload column of an
// existing flush_queue_items row in place so refreshing returned review
// comments never deletes the row first.
func (s *Store) UpdateFlushQueueItemPayload(threadID, id string, payload json.RawMessage) error {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(id) == "" {
		return fmt.Errorf("store: update flush queue item payload: thread and id are required")
	}
	var raw any
	if len(payload) > 0 {
		raw = []byte(payload)
	}
	if _, err := s.db.Exec(
		`UPDATE flush_queue_items SET payload = ? WHERE thread_id = ? AND id = ?`,
		raw, threadID, id,
	); err != nil {
		return fmt.Errorf("store: update flush queue item payload %s/%s: %w", threadID, id, err)
	}
	return nil
}

func insertFlushQueueItem(db interface {
	Exec(string, ...any) (sql.Result, error)
}, item FlushQueueItem) error {
	return writeFlushQueueItem(db, item, "")
}

func writeFlushQueueItem(db interface {
	Exec(string, ...any) (sql.Result, error)
}, item FlushQueueItem, conflict string) error {
	if strings.TrimSpace(item.ID) == "" {
		return fmt.Errorf("store: insert flush queue item: id is required")
	}
	if strings.TrimSpace(item.ThreadID) == "" {
		return fmt.Errorf("store: insert flush queue item %s: thread id is required", item.ID)
	}
	var payload any
	if len(item.Payload) > 0 {
		payload = []byte(item.Payload)
	}
	if _, err := db.Exec(
		`INSERT INTO flush_queue_items (id, thread_id, send_id, message, payload, enqueued_at, dispatch_item_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`+conflict,
		item.ID, item.ThreadID, item.SendID, item.Message, payload, item.EnqueuedAt, item.DispatchItemID,
	); err != nil {
		return fmt.Errorf("store: insert flush queue item %s: %w", item.ID, err)
	}
	return nil
}

// DeleteFlushQueueItem drops one queued message by id. A row that is already
// gone is success: the two durable endpoints (a dispatched message's
// persisted row, a session-death restore into the composer) can settle the
// same item, and neither owes the other a check.
func (s *Store) DeleteFlushQueueItem(id string) error {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	if _, err := s.db.Exec(`DELETE FROM flush_queue_items WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: delete flush queue item %s: %w", id, err)
	}
	return nil
}

// FlushQueueItemsPresent reports, in one statement, which of ids are rows of
// threadID's queue now: a message whose row a withdrawal deleted is no
// longer wanted, whatever copy of it memory still holds.
func (s *Store) FlushQueueItemsPresent(threadID string, ids []string) (map[string]bool, error) {
	return s.flushRowsPresent(threadID, ids, false)
}

// FlushRecoveryRowsPresent includes members already handed to the provider.
func (s *Store) FlushRecoveryRowsPresent(threadID string, ids []string) (map[string]bool, error) {
	return s.flushRowsPresent(threadID, ids, true)
}

func (s *Store) flushRowsPresent(threadID string, ids []string, includeWritten bool) (map[string]bool, error) {
	present := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return present, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("store: read flush queue rows of %s: %w", threadID, err)
	}
	rows, err := s.db.Query(`SELECT id FROM flush_queue_items
		WHERE thread_id = ? AND id IN (SELECT value FROM json_each(?)) AND (? OR dispatch_item_id='')`, threadID, string(encoded), includeWritten)
	if err != nil {
		return nil, fmt.Errorf("store: read flush queue rows of %s: %w", threadID, err)
	}
	scanErr := func() error {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			present[id] = true
		}
		return rows.Err()
	}()
	if err := errors.Join(scanErr, rows.Close()); err != nil {
		return nil, fmt.Errorf("store: read flush queue rows of %s: %w", threadID, err)
	}
	return present, nil
}

// SetFlushDispatch binds the surviving members before the provider write.
// A fallback retargets them. A definite refusal clears the binding. Updating
// only existing rows keeps an early echo or a withdrawal final.
func (s *Store) SetFlushDispatch(threadID string, ids []string, itemID string) error {
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("encode flush members: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE flush_queue_items SET dispatch_item_id=? WHERE thread_id=? AND id IN (SELECT value FROM json_each(?))`, itemID, threadID, string(encoded)); err != nil {
		return fmt.Errorf("store: bind flush members of %s: %w", threadID, err)
	}
	return nil
}

// SettleUserMessage confirms a message whose echo changes no other fields.
func (s *Store) SettleUserMessage(threadID, itemID string) (err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer rollbackTx(tx, "store: confirm user message", &err)
	if err := settleUserMessageTx(tx, threadID, itemID); err != nil {
		return err
	}
	return tx.Commit()
}

// settleUserMessageTx retires recovery and review claims with the durable echo.
func settleUserMessageTx(tx *sql.Tx, threadID, itemID string) error {
	if _, err := tx.Exec(`DELETE FROM flush_queue_items WHERE thread_id=? AND dispatch_item_id=? AND dispatch_item_id<>''`, threadID, itemID); err != nil {
		return fmt.Errorf("store: retire confirmed flush %s: %w", itemID, err)
	}
	return settleDiffReviewClaimsTx(tx, threadID, itemID)
}

// DeleteDispatchedFlushQueueItems retires all eager members together.
// Deferred writes and submitted async answers keep recovery until echo.
// The caller records which members lost their row at the write.
func (s *Store) DeleteDispatchedFlushQueueItems(ids []string) (map[string]bool, error) {
	return s.retireFlushRows(ids, false)
}

// RetireHistoryFlushRows releases the copies of a message kept as history.
func (s *Store) RetireHistoryFlushRows(ids []string) error {
	_, err := s.retireFlushRows(ids, true)
	return err
}

func (s *Store) retireFlushRows(ids []string, history bool) (map[string]bool, error) {
	retired := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return retired, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("store: delete dispatched flush queue items: %w", err)
	}
	rows, err := s.db.Query(`DELETE FROM flush_queue_items WHERE (? OR dispatch_item_id='') AND id IN (SELECT value FROM json_each(?)) AND NOT EXISTS (
 SELECT 1 FROM async_questions q WHERE q.thread_id=flush_queue_items.thread_id
 AND q.send_id<>'' AND q.send_id=flush_queue_items.send_id AND q.state='submitted') RETURNING id`, history, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("store: delete dispatched flush queue items: %w", err)
	}
	scanErr := func() error {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			retired[id] = true
		}
		return rows.Err()
	}()
	if err := errors.Join(scanErr, rows.Close()); err != nil {
		return nil, fmt.Errorf("store: delete dispatched flush queue items: %w", err)
	}
	return retired, nil
}

// QueueDraftRestore is one return of undelivered messages to a thread's
// composer. It takes the person's messages only: an answer, a reminder or a
// completion the app wrote for an agent never enters the composer and goes
// back to its owner instead.
type QueueDraftRestore struct {
	UnconfirmedSend bool
	// Expected is the composer the restore read; Merged is what it writes
	// over it. Both name the thread.
	Expected, Merged ThreadDraft
	// QueueItemIDs are the durable queue rows the draft takes.
	QueueItemIDs []string
	// RetireItemIDs are unconfirmed user rows the draft takes, taken back as
	// RetireUndeliveredUserRow does.
	RetireItemIDs []string
}

// QueueDraftRestored is what a restore wrote.
type QueueDraftRestored struct {
	// Draft is the composer write: whether it changed the row and whether
	// it listed the thread. The rows the restore retires cannot unlist a
	// thread the draft's content lists, so the listing holds for the whole
	// transaction.
	Draft DraftWrite
	// Returned are the review comments the retired rows claimed, now drafts
	// again.
	Returned []DiffReviewReturnedComments
}

// RestoreFlushQueueToDraft puts undelivered messages back in the composer.
// In one transaction it writes Merged over Expected (when they differ),
// deletes the queue rows and takes back the unconfirmed user rows.
// Everything is written or nothing is, so no failure or crash leaves a
// message both in the composer and in a row a later restore takes back
// again, or in neither. A retired row still marked pendingFlush that the
// residue rule calls history (unconfirmedUserRowResidueSQL) refuses the whole
// restore with ErrUserRowIsHistory: its message was shown as sent and a later
// session ran, so neither the row nor its text may move.
func (s *Store) RestoreFlushQueueToDraft(r QueueDraftRestore) (QueueDraftRestored, error) {
	threadID := r.Merged.ThreadID
	if threadID == "" || r.Expected.ThreadID != threadID {
		return QueueDraftRestored{}, fmt.Errorf("queue restoration requires matching draft threads")
	}
	for _, itemID := range r.RetireItemIDs {
		if strings.TrimSpace(itemID) == "" {
			return QueueDraftRestored{}, fmt.Errorf("store: queue restoration: an unconfirmed row id is empty")
		}
	}
	var out QueueDraftRestored
	err := s.writeItems(threadID, nil, "restore queued messages to the draft of "+threadID, func(tx *sql.Tx, w *cardWrite) error {
		out = QueueDraftRestored{}
		current, _, err := getThreadDraft(tx, threadID)
		if err != nil {
			return err
		}
		if current != r.Expected {
			return fmt.Errorf("composer changed during queue restoration; queue retained")
		}
		if r.Merged != r.Expected {
			if out.Draft, err = upsertThreadDraft(tx, r.Merged); err != nil {
				return err
			}
		}
		for _, id := range r.QueueItemIDs {
			var owner string
			err := tx.QueryRow(`SELECT thread_id FROM flush_queue_items WHERE id=?`, id).Scan(&owner)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if owner != "" && owner != threadID {
				return fmt.Errorf("queue item belongs to another thread")
			}
			if _, err := tx.Exec(`UPDATE async_questions SET state='restored',user_item_id=''
 WHERE state='submitted' AND send_id<>'' AND (thread_id,send_id) IN
 (SELECT thread_id,send_id FROM flush_queue_items WHERE id=?)`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM flush_queue_items WHERE id=?`, id); err != nil {
				return err
			}
		}
		for _, itemID := range r.RetireItemIDs {
			comments, err := retireUndeliveredUserRowTx(tx, w, threadID, itemID)
			if err != nil {
				return err
			}
			out.Returned = append(out.Returned, comments...)
		}
		return nil
	})
	if err != nil {
		return QueueDraftRestored{}, err
	}
	return out, nil
}

// DeleteFlushQueueItemsForThread drops every queued message of one thread
// but those whose send id starts with keepSendIDPrefix (empty keeps none)
// and the rows keepIDs names. Its callers are the wholesale DROPS — a
// session teardown whose triage cleanup discards the in-memory queue, and
// the Codex rollback purge — where leaving rows behind would resurrect at
// the next boot exactly the messages the user's Stop or revert threw away. A
// row kept is the caller's to remove (RemoveFlushQueueItem, or its owner's
// own withdrawal, WithdrawThreadWake for a request's wake), so a dropped
// answer goes back to its request rather than reading as delivered.
func (s *Store) DeleteFlushQueueItemsForThread(threadID, keepSendIDPrefix string, keepIDs ...string) (err error) {
	if strings.TrimSpace(threadID) == "" {
		return nil
	}
	kept, err := json.Marshal(append([]string{}, keepIDs...))
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer rollbackTx(tx, "store: delete flush queue items", &err)
	dropped := `thread_id = ? AND (dispatch_item_id<>'' OR ? = '' OR substr(send_id, 1, ?) <> ?) AND id NOT IN (SELECT value FROM json_each(?))`
	args := []any{threadID, keepSendIDPrefix, len(keepSendIDPrefix), keepSendIDPrefix, string(kept)}
	if _, err := tx.Exec(`UPDATE async_questions SET state='unanswered',answer='',send_id='',user_item_id=''
      WHERE thread_id=? AND state='submitted' AND send_id<>'' AND send_id IN
      (SELECT send_id FROM flush_queue_items WHERE send_id<>'' AND `+dropped+`)`, append([]any{threadID}, args...)...); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM flush_queue_items WHERE `+dropped, args...); err != nil {
		return fmt.Errorf("store: delete flush queue items for thread %s: %w", threadID, err)
	}
	return tx.Commit()
}

// RemoveFlushQueueItem deletes one queued message and reports whether it was
// still there, so of two callers that both mean to remove it exactly one
// learns it did.
func (s *Store) RemoveFlushQueueItem(id string) (bool, error) {
	result, err := s.db.Exec(`DELETE FROM flush_queue_items WHERE id = ? AND dispatch_item_id=''`, id)
	if err != nil {
		return false, fmt.Errorf("store: remove flush queue item %s: %w", id, err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: remove flush queue item %s: rows affected: %w", id, err)
	}
	return removed == 1, nil
}

// ListFlushQueueItems returns one thread's queued messages in queue order.
// `rowid` is the tiebreak because two messages queued inside one millisecond
// still have a first one, and the queue is a FIFO.
func (s *Store) ListFlushQueueItems(threadID string) ([]FlushQueueItem, error) {
	return s.listFlushItems(threadID, false)
}

// ListFlushRecoveryItems also reads the members waiting for an echo.
func (s *Store) ListFlushRecoveryItems(threadID string) ([]FlushQueueItem, error) {
	return s.listFlushItems(threadID, true)
}

func (s *Store) listFlushItems(threadID string, includeWritten bool) (_ []FlushQueueItem, err error) {
	rows, err := s.reader().Query(
		`SELECT id, thread_id, send_id, message, payload, enqueued_at, dispatch_item_id
		   FROM flush_queue_items
		  WHERE thread_id = ? AND (? OR dispatch_item_id='')
          ORDER BY enqueued_at ASC, rowid ASC`,
		threadID, includeWritten,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list flush queue items for thread %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: list flush queue items", &err)
	items := []FlushQueueItem{}
	for rows.Next() {
		item, err := scanFlushQueueItem(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan flush queue item for thread %s: %w", threadID, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list flush queue items for thread %s: %w", threadID, err)
	}
	return items, nil
}

const findQueuedSendSQL = `SELECT id, thread_id, send_id, message, payload, enqueued_at, dispatch_item_id
 FROM flush_queue_items WHERE thread_id = ? AND send_id <> '' AND send_id = ? LIMIT 1`

// FindFlushQueueItemBySendID reads only the matching accepted message. Queues
// can contain large prompts; a duplicate check must never hydrate all of them.
func (s *Store) FindFlushQueueItemBySendID(threadID, sendID string) (FlushQueueItem, bool, error) {
	if sendID == "" {
		return FlushQueueItem{}, false, nil
	}
	item, err := scanFlushQueueItem(s.reader().QueryRow(findQueuedSendSQL, threadID, sendID))
	if errors.Is(err, sql.ErrNoRows) {
		return FlushQueueItem{}, false, nil
	}
	if err != nil {
		return FlushQueueItem{}, false, fmt.Errorf("store: find queued send for thread %s: %w", threadID, err)
	}
	return item, true, nil
}

func scanFlushQueueItem(row rowScanner) (FlushQueueItem, error) {
	var item FlushQueueItem
	var payload []byte
	err := row.Scan(&item.ID, &item.ThreadID, &item.SendID, &item.Message, &payload, &item.EnqueuedAt, &item.DispatchItemID)
	if len(payload) > 0 {
		item.Payload = json.RawMessage(payload)
	}
	return item, err
}

// ListThreadsWithFlushQueueItems returns the threads holding at least one
// queued message. The boot sweep asks this first so a machine with no crash
// residue pays one indexed scan and reads no rows.
func (s *Store) ListThreadsWithFlushQueueItems() (_ []string, err error) {
	rows, err := s.reader().Query(
		`SELECT DISTINCT thread_id FROM flush_queue_items ORDER BY thread_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list threads with flush queue items: %w", err)
	}
	defer closeRows(rows, "store: list threads", &err)
	threadIDs := []string{}
	for rows.Next() {
		var threadID string
		if err := rows.Scan(&threadID); err != nil {
			return nil, fmt.Errorf("store: scan thread with flush queue items: %w", err)
		}
		threadIDs = append(threadIDs, threadID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list threads with flush queue items: %w", err)
	}
	return threadIDs, nil
}

// unconfirmedUserRowResidueSQL is true when the marked user row u is residue
// of the process that wrote it, not history: the thread wrote it itself and
// nothing of a later turn exists. A quiet row is written in the running turn
// and keeps its mark only while its send is pending, so a process that died
// with the message unconfirmed left the row in the thread's last turn. A later
// turn means a later session ran with the row in its timeline, and a row older
// than its thread was copied in by a fork, a holder or a transfer; both are
// history.
const unconfirmedUserRowResidueSQL = `u.created_at >= (SELECT t.created_at FROM threads t WHERE t.id = u.thread_id)
    AND NOT EXISTS (SELECT 1 FROM turns later WHERE later.thread_id = u.thread_id AND later.turn_index > u.turn_index)
    AND NOT EXISTS (SELECT 1 FROM items later
                     WHERE later.thread_id = u.thread_id AND later.turn_index > u.turn_index AND later.parent_id = '')`

// pendingFlushMetaSQL is true when u.meta carries pendingFlush=true.
const pendingFlushMetaSQL = `instr(u.meta, '"pendingFlush"') > 0 AND json_valid(u.meta)
    AND json_extract(u.meta, '$.pendingFlush') = 1`

// confirmedUnrunMetaSQL is true when u.meta carries confirmedUnrun=true: the
// provider explicitly reported the send cancelled/discarded without running,
// so boot recovery restores it unconditionally even if a later turn exists.
const confirmedUnrunMetaSQL = `instr(u.meta, '"confirmedUnrun"') > 0 AND json_valid(u.meta)
    AND json_extract(u.meta, '$.confirmedUnrun') = 1`

// markedUserRowSQL is true when u is a main-timeline user row still marked
// pendingFlush. It starts with idx_items_user_text's predicate.
const markedUserRowSQL = `u.kind = 'user_text' AND u.parent_id = ''
    AND ` + pendingFlushMetaSQL

// listUnconfirmedUserRowsSQL starts with idx_items_user_text's predicate so
// the scan stays on the partial user-row index. Ordinary pendingFlush rows are
// filtered by unconfirmedUserRowResidueSQL; confirmedUnrun rows are recovered
// unconditionally.
const listUnconfirmedUserRowsSQL = `SELECT u.thread_id, u.id FROM items u
  WHERE u.kind = 'user_text' AND u.parent_id = ''
    AND (
      (` + pendingFlushMetaSQL + ` AND ` + unconfirmedUserRowResidueSQL + `)
      OR (` + confirmedUnrunMetaSQL + `)
    )
  ORDER BY u.thread_id, u.turn_index, u.item_index`

// markedHistoryUserRowSQL is true when u is marked pendingFlush (not
// confirmedUnrun) and the residue rule calls it history.
const markedHistoryUserRowSQL = markedUserRowSQL + `
    AND NOT (` + confirmedUnrunMetaSQL + `)
    AND NOT (` + unconfirmedUserRowResidueSQL + `)`

// markedHistoryRowSQL finds the row (thread, id) when it is marked history
// (markedHistoryUserRowSQL).
const markedHistoryRowSQL = `SELECT EXISTS (SELECT 1 FROM items u
  WHERE u.thread_id = ? AND u.id = ? AND ` + markedHistoryUserRowSQL + `)`

// listMarkedHistoryRowsSQL lists which of a thread's rows, bound as a JSON
// array, are marked history (markedHistoryUserRowSQL).
const listMarkedHistoryRowsSQL = `SELECT u.id FROM items u
  WHERE u.thread_id = ? AND u.id IN (SELECT value FROM json_each(?)) AND ` + markedHistoryUserRowSQL

// ErrUserRowIsHistory refuses to take back a user row still marked
// pendingFlush that a later turn follows (markedHistoryUserRowSQL): its
// message was shown as sent and a later session ran with it, so it stays in
// the timeline and the message counts as delivered.
var ErrUserRowIsHistory = errors.New("the row is history a later turn follows, not an unconfirmed message; it is kept")

// MarkedHistoryUserRows reports which of ids, rows of threadID, the store
// keeps as history and refuses to take back (ErrUserRowIsHistory), in one
// statement. A caller holding messages whose rows these are treats them as
// delivered rather than taking them back.
func (s *Store) MarkedHistoryUserRows(threadID string, ids []string) (map[string]bool, error) {
	history := make(map[string]bool)
	if len(ids) == 0 {
		return history, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("store: read history rows of %s: %w", threadID, err)
	}
	rows, err := s.reader().Query(listMarkedHistoryRowsSQL, threadID, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("store: read history rows of %s: %w", threadID, err)
	}
	scanErr := func() error {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			history[id] = true
		}
		return rows.Err()
	}()
	if err := errors.Join(scanErr, rows.Close()); err != nil {
		return nil, fmt.Errorf("store: read history rows of %s: %w", threadID, err)
	}
	return history, nil
}

// UnconfirmedUserRow names a user row the app reserved for a queued message
// and never saw confirmed: its meta still carries `pendingFlush`
// (itemmeta.SetPendingFlush).
type UnconfirmedUserRow struct {
	ThreadID string
	ItemID   string
}

// ListUnconfirmedUserRows returns the main-timeline user rows still marked
// pendingFlush that are residue of a process that died with the message
// unconfirmed (unconfirmedUserRowResidueSQL), by thread in timeline order.
// The boot restore deletes what this returns, so a marked row the rule calls
// history is never listed. The predicate starts with idx_items_user_text's,
// so the scan is of user rows.
func (s *Store) ListUnconfirmedUserRows() ([]UnconfirmedUserRow, error) {
	rows, err := s.reader().Query(listUnconfirmedUserRowsSQL)
	if err != nil {
		return nil, fmt.Errorf("store: list unconfirmed user rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []UnconfirmedUserRow
	for rows.Next() {
		var row UnconfirmedUserRow
		if err := rows.Scan(&row.ThreadID, &row.ItemID); err != nil {
			return nil, fmt.Errorf("store: scan unconfirmed user row: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list unconfirmed user rows: %w", err)
	}
	return out, nil
}
