package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/sessionswitch"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ThreadDraft is the composer draft state for a single thread. Attachments
// and TerminalChips are opaque JSON blobs produced and consumed by the
// frontend. The store does not interpret them.
//
// PendingPlanImplementation is a JSON-encoded ProposedPlanSourceRef
// pointing at the proposed plan a draft is preparing to implement, or
// empty if the draft is not preparing an implementation. Column is
// nullable; "" round-trips as SQL NULL so the partial index in migration
// v31 stays selective and the sidebar visibility carve-out remains
// scoped to actual plan-implementation drafts.
//
// NextSession is the next session the draft's send starts, the zero
// Choice when nothing is staged. The column holds its one encoding
// (sessionswitch.Encode), and every read decodes and validates it. A draft
// stages one only while its thread shows a turn (threadShowsTurnQ):
// staging (SetThreadDraftNextSession) refuses a thread that shows none,
// and a cut that removes the last one clears it
// (clearStageOfTurnlessThreadTx).
// UpsertThreadDraft leaves the stored value as it is, so a save that does
// not know of it cannot clear it.
type ThreadDraft struct {
	UnconfirmedSend           bool                 `json:"unconfirmedSend,omitempty"`
	ThreadID                  string               `json:"threadId"`
	Content                   string               `json:"content"`
	Attachments               string               `json:"attachments"`
	TerminalChips             string               `json:"terminalChips"`
	PendingPlanImplementation string               `json:"pendingPlanImplementation,omitempty"`
	NextSession               sessionswitch.Choice `json:"nextSession,omitzero"`
	UpdatedAt                 int64                `json:"updatedAt"`
}

// stored is the draft as UpsertThreadDraft writes it: an empty attachment or
// chip list is "[]".
func (d ThreadDraft) stored() ThreadDraft {
	if d.Attachments == "" {
		d.Attachments = "[]"
	}
	if d.TerminalChips == "" {
		d.TerminalChips = "[]"
	}
	return d
}

// SameDraft reports whether two drafts hold the same text, attachments,
// terminal snippets, plan link and staged session, the comparison a consuming delete makes
// (DeleteThreadDraft). A draft no row holds is the zero ThreadDraft.
func SameDraft(a, b ThreadDraft) bool {
	a, b = a.stored(), b.stored()
	return a.Content == b.Content && a.Attachments == b.Attachments &&
		a.TerminalChips == b.TerminalChips && a.PendingPlanImplementation == b.PendingPlanImplementation &&
		a.NextSession == b.NextSession
}

// ErrDraftThreadMissing is a draft write for a thread row that no longer
// exists, such as an empty draft thread another request cleaned up. It wraps
// sql.ErrNoRows, which the transport answers as not_found.
var ErrDraftThreadMissing = fmt.Errorf("store: the draft's thread no longer exists: %w", sql.ErrNoRows)

// GetThreadDraft returns the draft for a thread, or (empty, false, nil) if no
// draft row exists yet.
func (s *Store) GetThreadDraft(threadID string) (ThreadDraft, bool, error) {
	return getThreadDraft(s.reader(), threadID)
}

func getThreadDraft(q sqlQueryer, threadID string) (ThreadDraft, bool, error) {
	row := q.QueryRow(
		`SELECT thread_id, content, attachments, terminal_chips, pending_plan_implementation, next_session, unconfirmed_send, updated_at
		 FROM thread_drafts WHERE thread_id = ?`,
		threadID,
	)
	var d ThreadDraft
	var pendingPlan, nextSession sql.NullString
	err := row.Scan(&d.ThreadID, &d.Content, &d.Attachments, &d.TerminalChips, &pendingPlan, &nextSession, &d.UnconfirmedSend, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return ThreadDraft{ThreadID: threadID, Attachments: "[]", TerminalChips: "[]"}, false, nil
	}
	if err != nil {
		return ThreadDraft{}, false, fmt.Errorf("store: get thread draft %s: %w", threadID, err)
	}
	if pendingPlan.Valid {
		d.PendingPlanImplementation = pendingPlan.String
	}
	if d.NextSession, err = sessionswitch.ParseChoice(nextSession.String); err != nil {
		return ThreadDraft{}, false, fmt.Errorf("store: get thread draft %s: the next session: %w", threadID, err)
	}
	return d, true, nil
}

// DraftWrite is what a draft write moved.
type DraftWrite struct {
	// Changed reports that the stored draft differs from before.
	Changed bool
	// Listing reports whether the write moved the thread across the sidebar
	// listing rule: a thread with nothing else to list it is listed while its
	// draft has content. A screen whose catalog read came before the write
	// learns of the change only from the announcement this calls for.
	Listing ListingChange
}

// UpsertThreadDraft writes the draft for a thread, replacing any existing row,
// and reports whether the write actually moved it and whether it listed the
// thread. Callers should pre-encode Attachments and TerminalChips as JSON
// arrays. It does not write NextSession: a new row stages nothing, and an
// existing row keeps what it staged.
//
// The changed flag exists because every persisted draft write is broadcast on
// `draft:updated`, and the composer AUTOSAVES: a save fired on a buffer nobody
// touched must not wake every attached client. `updated_at` is deliberately
// left out of the change test — it is a fresh timestamp on every call, so
// including it would make every write look like a change and defeat the point.
// The consequence is that a no-op save leaves the stored timestamp where it
// was, which is the honest answer (nothing was edited) and which nothing
// reads: the draft's updated_at is not rendered anywhere.
func (s *Store) UpsertThreadDraft(d ThreadDraft) (DraftWrite, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: upsert thread draft %s: %w", d.ThreadID, err)
	}
	defer func() { _ = tx.Rollback() }()
	write, err := upsertThreadDraft(tx, d)
	if err != nil {
		return DraftWrite{}, err
	}
	return write, tx.Commit()
}

// upsertThreadDraft runs inside the caller's transaction, so the listing
// read before the write and the one after it see no other write between.
func upsertThreadDraft(q sqlQueryer, d ThreadDraft) (DraftWrite, error) {
	if d.ThreadID == "" {
		return DraftWrite{}, fmt.Errorf("store: upsert draft: thread id is required")
	}
	// Normalise nullable JSON fields so SELECTs always return valid JSON.
	if d.Attachments == "" {
		d.Attachments = "[]"
	}
	if d.TerminalChips == "" {
		d.TerminalChips = "[]"
	}
	var pendingPlan any
	if d.PendingPlanImplementation != "" {
		pendingPlan = d.PendingPlanImplementation
	}
	hasContent := 0
	if strings.TrimSpace(d.Content) != "" ||
		(d.Attachments != "" && d.Attachments != "[]" && d.Attachments != "null") ||
		(d.TerminalChips != "" && d.TerminalChips != "[]" && d.TerminalChips != "null") ||
		d.PendingPlanImplementation != "" {
		hasContent = 1
	}
	listedBefore, err := threadListed(q, d.ThreadID)
	if err != nil {
		return DraftWrite{}, err
	}
	// `IS NOT` rather than `<>` on every term: pending_plan_implementation is
	// nullable and `NULL <> 'x'` is NULL, which SQLite reads as false — a `<>`
	// predicate would report a plan link appearing or disappearing as a no-op.
	var written string
	err = q.QueryRow(
		`INSERT INTO thread_drafts (thread_id, content, attachments, terminal_chips, pending_plan_implementation, updated_at, has_content, unconfirmed_send)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(thread_id) DO UPDATE SET
			content = excluded.content,
			attachments = excluded.attachments,
			terminal_chips = excluded.terminal_chips,
			pending_plan_implementation = excluded.pending_plan_implementation,
			updated_at = excluded.updated_at,
			has_content = excluded.has_content,
			unconfirmed_send = excluded.unconfirmed_send
		 WHERE excluded.unconfirmed_send > thread_drafts.unconfirmed_send OR thread_drafts.content IS NOT excluded.content
		    OR thread_drafts.attachments IS NOT excluded.attachments
		    OR thread_drafts.terminal_chips IS NOT excluded.terminal_chips
		    OR thread_drafts.pending_plan_implementation IS NOT excluded.pending_plan_implementation
		 RETURNING thread_id`,
		d.ThreadID, d.Content, d.Attachments, d.TerminalChips, pendingPlan, d.UpdatedAt, hasContent, d.UnconfirmedSend,
	).Scan(&written)
	if errors.Is(err, sql.ErrNoRows) {
		// The row already held exactly this draft. A normal outcome, not an
		// error: the composer autosaves whether or not anything was typed.
		return DraftWrite{}, nil
	}
	var engine *sqlite.Error
	if errors.As(err, &engine) && engine.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
		// thread_id is the table's only foreign key.
		return DraftWrite{}, fmt.Errorf("store: upsert thread draft %s: %w", d.ThreadID, ErrDraftThreadMissing)
	}
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: upsert thread draft %s: %w", d.ThreadID, err)
	}
	listedAfter, err := threadListed(q, d.ThreadID)
	if err != nil {
		return DraftWrite{}, err
	}
	return DraftWrite{Changed: true, Listing: listingChange(listedBefore, listedAfter)}, nil
}

// DeleteThreadDraft removes the draft for a thread and reports whether a row
// was there to remove (Changed) and whether that unlisted the thread. Missing rows are not an error — clearing something that
// was never there is a no-op, and it is one nothing needs to hear about.
// A non-nil expected snapshot is compared atomically with deletion, so another
// client saving while a send is in flight cannot lose its newer draft. Its
// staged session is compared by its one encoding, which is the column's
// (sessionswitch.Encode): equal choices encode alike. A nil
// one never deletes a draft that stages a next session: only a send that
// read the staged session may take it.
func (s *Store) DeleteThreadDraft(threadID string, expected *ThreadDraft) (DraftWrite, error) {
	return s.consumeDraft(threadID, expected, nil)
}

// BeginComposerSend transfers the submitted snapshot to its recovery row.
// A newer draft is left alone. A crash cannot leave both copies to restore.
func (s *Store) BeginComposerSend(row FlushQueueItem, expected *ThreadDraft) (DraftWrite, error) {
	return s.consumeDraft(row.ThreadID, expected, &row)
}

func (s *Store) consumeDraft(threadID string, expected *ThreadDraft, row *FlushQueueItem) (DraftWrite, error) {
	query := `DELETE FROM thread_drafts WHERE thread_id = ?`
	args := []any{threadID}
	if expected == nil {
		query += ` AND next_session IS NULL`
	} else {
		e := expected.stored()
		staged, err := sessionswitch.Encode(e.NextSession)
		if err != nil {
			return DraftWrite{}, fmt.Errorf("store: delete thread draft %s: %w", threadID, err)
		}
		var plan any
		if e.PendingPlanImplementation != "" {
			plan = e.PendingPlanImplementation
		}
		query += ` AND content = ? AND attachments = ? AND terminal_chips = ? AND pending_plan_implementation IS ? AND next_session IS ?`
		args = append(args, e.Content, e.Attachments, e.TerminalChips, plan, nilIfEmpty(staged))
	}

	tx, err := s.db.Begin()
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: delete thread draft %s: %w", threadID, err)
	}
	defer func() { _ = tx.Rollback() }()
	listedBefore, err := threadListed(tx, threadID)
	if err != nil {
		return DraftWrite{}, err
	}
	if row != nil {
		if err := insertFlushQueueItem(tx, *row); err != nil {
			return DraftWrite{}, err
		}
	}
	var deleted string
	err = tx.QueryRow(
		query+` RETURNING thread_id`, args...,
	).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftWrite{}, tx.Commit()
	}
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: delete thread draft %s: %w", threadID, err)
	}
	listedAfter, err := threadListed(tx, threadID)
	if err != nil {
		return DraftWrite{}, err
	}
	write := DraftWrite{Changed: true, Listing: listingChange(listedBefore, listedAfter)}
	if err := tx.Commit(); err != nil {
		return DraftWrite{}, fmt.Errorf("store: commit delete thread draft %s: %w", threadID, err)
	}
	return write, nil
}

// SetThreadDraftNextSession stages choice as the next session a thread's
// send starts, in its one encoding (sessionswitch.Encode, which refuses a
// choice that does not validate), and the zero Choice clears it. A stage
// is refused (ErrInvalidThreadSession) on a thread that shows no turn
// (threadShowsTurnQ), in the transaction that writes it. It writes
// no other column, so it never lists or unlists the thread, and a clear of
// a draft that staged nothing writes nothing.
func (s *Store) SetThreadDraftNextSession(threadID string, choice sessionswitch.Choice, updatedAt int64) (_ DraftWrite, err error) {
	if threadID == "" {
		return DraftWrite{}, errors.New("store: stage the next session: thread id is required")
	}
	nextSession, err := sessionswitch.Encode(choice)
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: stage the next session of %s: %w", threadID, err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: begin staging the next session of %s: %w", threadID, err)
	}
	defer rollbackTx(tx, "store: stage the next session", &err)
	query := `UPDATE thread_drafts SET next_session = NULL, updated_at = ?2
		 WHERE thread_id = ?1 AND next_session IS NOT NULL RETURNING thread_id`
	args := []any{threadID, updatedAt}
	if nextSession != "" {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM threads WHERE id = ?)`, threadID).Scan(&exists); err != nil {
			return DraftWrite{}, fmt.Errorf("store: stage the next session of %s: %w", threadID, err)
		}
		if !exists {
			return DraftWrite{}, fmt.Errorf("store: stage the next session of %s: %w", threadID, ErrDraftThreadMissing)
		}
		shows, err := threadShowsTurnQ(tx, threadID)
		if err != nil {
			return DraftWrite{}, err
		}
		if !shows {
			return DraftWrite{}, fmt.Errorf("%w: %s ran no turn", ErrInvalidThreadSession, threadID)
		}
		query = `INSERT INTO thread_drafts (thread_id, updated_at, next_session) VALUES (?1, ?2, ?3)
		 ON CONFLICT(thread_id) DO UPDATE SET next_session = excluded.next_session, updated_at = excluded.updated_at
		 WHERE thread_drafts.next_session IS NOT excluded.next_session
		 RETURNING thread_id`
		args = append(args, nextSession)
	}
	var written string
	err = tx.QueryRow(query, args...).Scan(&written)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftWrite{}, nil
	}
	if err != nil {
		return DraftWrite{}, fmt.Errorf("store: stage the next session of %s: %w", threadID, err)
	}
	if err := tx.Commit(); err != nil {
		return DraftWrite{}, fmt.Errorf("store: commit staging the next session of %s: %w", threadID, err)
	}
	return DraftWrite{Changed: true}, nil
}

// StagedNextSession reads the next session threadID's draft stages, the
// zero Choice when it stages none or has no draft, reading that column
// alone: a send compares it with its snapshot before any effect.
func (s *Store) StagedNextSession(threadID string) (sessionswitch.Choice, error) {
	return stagedNextSessionQ(s.reader(), threadID)
}

func stagedNextSessionQ(q sqlQueryer, threadID string) (sessionswitch.Choice, error) {
	var stored sql.NullString
	if err := q.QueryRow(`SELECT next_session FROM thread_drafts WHERE thread_id = ?`, threadID).Scan(&stored); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sessionswitch.Choice{}, fmt.Errorf("store: read the next session the draft of %s stages: %w", threadID, err)
	}
	choice, err := sessionswitch.ParseChoice(stored.String)
	if err != nil {
		return sessionswitch.Choice{}, fmt.Errorf("store: the next session the draft of %s stages: %w", threadID, err)
	}
	return choice, nil
}

// threadShowsTurnQ reports whether threadID shows a turn: a turns row of
// its own, or one its fork lineage shows (timeline_turns). It is what a
// draft may stage a next session on. A turn row lands when the provider
// starts the turn, or when the app records a send whose provider failed
// to start as a failed turn, and an import or a transfer writes one for
// every turn it carries. A timeline row alone is not one: a send's row
// lands before its provider starts the turn, and the composer restore
// deletes it when the provider retires the send unrun. Only a cut removes
// a turn row a thread shows (clearStageOfTurnlessThreadTx). The switch's
// own check (lastRanTurnQ) accepts any timeline row as well, so staging is
// the stricter of the two: a turn holds the row of the prompt that
// started it.
func threadShowsTurnQ(q sqlQueryer, threadID string) (bool, error) {
	var shows bool
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM timeline_turns WHERE thread_id = ?)`, threadID).Scan(&shows); err != nil {
		return false, fmt.Errorf("store: read whether %s shows a turn: %w", threadID, err)
	}
	return shows, nil
}

// clearStageOfTurnlessThreadTx clears the next session threadID's draft
// stages when the thread shows no turn (threadShowsTurnQ), the state a cut of its first prompt leaves. Every write that removes
// turns of a live thread calls it in its transaction, and its caller
// announces the draft write it returns.
func clearStageOfTurnlessThreadTx(tx *sql.Tx, threadID string) (DraftWrite, error) {
	var staged bool
	if err := tx.QueryRow(`SELECT next_session IS NOT NULL FROM thread_drafts WHERE thread_id = ?`, threadID).Scan(&staged); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DraftWrite{}, fmt.Errorf("store: read the next session the draft of %s stages: %w", threadID, err)
	}
	if !staged {
		return DraftWrite{}, nil
	}
	shows, err := threadShowsTurnQ(tx, threadID)
	if err != nil {
		return DraftWrite{}, err
	}
	if shows {
		return DraftWrite{}, nil
	}
	if _, err := tx.Exec(`UPDATE thread_drafts SET next_session = NULL, updated_at = ? WHERE thread_id = ?`, time.Now().UnixMilli(), threadID); err != nil {
		return DraftWrite{}, fmt.Errorf("store: clear the next session the draft of %s stages: %w", threadID, err)
	}
	return DraftWrite{Changed: true}, nil
}
