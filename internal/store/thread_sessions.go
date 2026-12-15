package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/threadmode"
)

// A thread runs one provider session at a time. The live session is the
// thread row's provider, model and session_ref; the sessions before it
// are closed and live in thread_sessions (migration v190), each holding
// the turns [FirstTurn, EndTurn). A closed session ends with its boundary
// turn, EndTurn-1, which holds only the rows the switch writes: the
// boundary row (boundary_item_id, the divider) and the brief, and no row
// a provider wrote. So the live session's own turns start at EndTurn, and
// a cut at or past them never reaches the boundary turn. A closed session
// is history only: the app shows and searches its rows, and never
// resumes, forks or cuts its native files. Code that acts on a provider
// session takes a LiveSession, which only this file builds, so it cannot
// be handed a closed one.

// ErrLiveSessionChanged refuses a write made against a live session the
// thread no longer runs: another session started since it was read.
var ErrLiveSessionChanged = errors.New("store: the thread's live session changed")

// ErrInvalidThreadSession refuses a closed session that does not continue
// the thread's sessions: its seq is not the next one, or it ends no later
// than the previous session, so it holds no turn.
var ErrInvalidThreadSession = errors.New("store: invalid thread session")

// ErrTurnRunning refuses a session change while the thread has a turn that
// has not settled.
var ErrTurnRunning = errors.New("store: the thread has a turn running")

// ErrForkInClosedSession refuses a fork whose cut falls before the live
// session's first turn: the fork would continue a closed session.
var ErrForkInClosedSession = errors.New("store: the fork's cut falls in a closed session")

// ErrCutInClosedSession refuses a conversation cut whose first removed
// turn falls before the live session's first turn: the cut would remove a
// closed session's history, which only its own native files could match.
var ErrCutInClosedSession = errors.New("store: the cut falls in a closed session")

// LiveSession is the session a thread runs now, as read at one moment.
// Its fields are unexported so that only the store builds one from the
// thread row (LiveSession, SessionForTurn, StartNextSession). A write
// that takes one checks in its transaction that the thread still runs it.
type LiveSession struct {
	threadID            string
	seq                 int
	firstTurn           int
	provider            string
	model               string
	sessionRef          string
	pendingForkRef      string
	pendingForkResumeAt string
}

func (l LiveSession) ThreadID() string { return l.threadID }

// Seq is the session's position in the thread: the number of closed
// sessions before it.
func (l LiveSession) Seq() int { return l.seq }

// FirstTurn is the lowest turn index the session holds.
func (l LiveSession) FirstTurn() int { return l.firstTurn }

func (l LiveSession) Provider() string { return l.provider }

func (l LiveSession) Model() string { return l.model }

// SessionRef is the provider's session id, empty before the session's
// provider reported one.
func (l LiveSession) SessionRef() string { return l.sessionRef }

// PendingForkRef is the source session a lazy Claude fork that has not
// started forks at its first start, and PendingForkResumeAt the cut it
// pins (Thread.PendingForkRef, Thread.PendingForkResumeAt). The fork's
// live session is that one until its own start reports a ref.
func (l LiveSession) PendingForkRef() string { return l.pendingForkRef }

func (l LiveSession) PendingForkResumeAt() string { return l.pendingForkResumeAt }

// ResolvedSessionRef is the session the next start resumes: the session
// ref, else the lazy fork's pending ref (Thread.ResolvedSessionRef).
func (l LiveSession) ResolvedSessionRef() string {
	if l.sessionRef != "" {
		return l.sessionRef
	}
	return l.pendingForkRef
}

// ClosedSession is a session the thread ran before its live one.
type ClosedSession struct {
	ThreadID       string `json:"threadId"`
	Seq            int    `json:"seq"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	SessionRef     string `json:"sessionRef"`
	FirstTurn      int    `json:"firstTurn"`
	EndTurn        int    `json:"endTurn"`
	EndedAt        int64  `json:"endedAt"`
	BoundaryItemID string `json:"boundaryItemId"`
}

// TurnSession is the session that owns a turn: live or closed, never
// both. The zero value is neither.
type TurnSession struct {
	live   LiveSession
	closed ClosedSession
	isLive bool
}

// Live returns the live session when it owns the turn.
func (t TurnSession) Live() (LiveSession, bool) { return t.live, t.isLive }

// Closed returns the closed session when one owns the turn.
func (t TurnSession) Closed() (ClosedSession, bool) {
	return t.closed, !t.isLive && t.closed.ThreadID != ""
}

// liveSessionSQL reads a LiveSession: the thread row, and the seq and end
// of its newest closed session.
const liveSessionSQL = `SELECT id, provider, model, COALESCE(session_ref, ''),
	COALESCE(pending_fork_session_ref, ''), pending_fork_resume_at,
	COALESCE((SELECT seq + 1 FROM thread_sessions WHERE thread_id = threads.id ORDER BY seq DESC LIMIT 1), 0),
	COALESCE((SELECT end_turn FROM thread_sessions WHERE thread_id = threads.id ORDER BY seq DESC LIMIT 1), 0)
	FROM threads WHERE id = ?`

// closedSessionColumns reads a ClosedSession from thread_sessions; its
// first turn is the previous session's end.
const closedSessionColumns = `thread_id, seq, provider, model, session_ref,
	COALESCE((SELECT prev.end_turn FROM thread_sessions AS prev
	           WHERE prev.thread_id = thread_sessions.thread_id AND prev.seq = thread_sessions.seq - 1), 0),
	end_turn, ended_at, boundary_item_id`

func scanClosedSession(row interface{ Scan(...any) error }) (ClosedSession, error) {
	var c ClosedSession
	err := row.Scan(&c.ThreadID, &c.Seq, &c.Provider, &c.Model, &c.SessionRef, &c.FirstTurn, &c.EndTurn, &c.EndedAt, &c.BoundaryItemID)
	return c, err
}

func liveSessionQ(q transferQuerier, threadID string) (LiveSession, error) {
	var l LiveSession
	if err := q.QueryRow(liveSessionSQL, threadID).Scan(&l.threadID, &l.provider, &l.model, &l.sessionRef,
		&l.pendingForkRef, &l.pendingForkResumeAt, &l.seq, &l.firstTurn); err != nil {
		return LiveSession{}, fmt.Errorf("store: read the live session of %s: %w", threadID, err)
	}
	return l, nil
}

// LiveSession reads the session threadID runs now.
func (s *Store) LiveSession(threadID string) (LiveSession, error) {
	return liveSessionQ(s.reader(), threadID)
}

// SessionForTurn returns the session that owns turnIndex. A turn at or
// past the live session's first turn is the live session's, a turn not
// yet run included. The thread row and its closed rows are read in one
// snapshot: a returning transfer replaces both.
func (s *Store) SessionForTurn(threadID string, turnIndex int) (_ TurnSession, err error) {
	if turnIndex < 0 {
		return TurnSession{}, fmt.Errorf("store: session for turn %d of %s: negative turn", turnIndex, threadID)
	}
	tx, err := s.reader().Begin()
	if err != nil {
		return TurnSession{}, fmt.Errorf("store: begin the session read of %s: %w", threadID, err)
	}
	defer rollbackTx(tx, "store: session for turn", &err)
	live, err := liveSessionQ(tx, threadID)
	if err != nil {
		return TurnSession{}, err
	}
	if turnIndex >= live.firstTurn {
		return TurnSession{live: live, isLive: true}, nil
	}
	closed, err := scanClosedSession(tx.QueryRow(`SELECT `+closedSessionColumns+` FROM thread_sessions
		WHERE thread_id = ? AND end_turn > ? ORDER BY seq LIMIT 1`, threadID, turnIndex))
	if err != nil {
		return TurnSession{}, fmt.Errorf("store: read the session of turn %d of %s: %w", turnIndex, threadID, err)
	}
	return TurnSession{closed: closed}, nil
}

// checkLiveCutTx refuses a cut of live's thread from turn unless live is
// still the thread's session (ErrLiveSessionChanged) and turn is one of its
// turns (ErrCutInClosedSession). The session is the same while its seq is:
// a rollback repoints the session's ref before its cut.
func checkLiveCutTx(tx *sql.Tx, live LiveSession, turn int) error {
	if live.threadID == "" {
		return errors.New("store: cut: no live session")
	}
	current, err := liveSessionQ(tx, live.threadID)
	if err != nil {
		return err
	}
	if current.seq != live.seq {
		return fmt.Errorf("%w: %s", ErrLiveSessionChanged, live.threadID)
	}
	if turn < current.firstTurn {
		return fmt.Errorf("%w: %s from turn %d, its live session starts at turn %d", ErrCutInClosedSession, live.threadID, turn, current.firstTurn)
	}
	return nil
}

// StartNextSession closes live and makes next the thread's session, in one
// transaction: live becomes a closed session whose boundary turn is the
// turn after the thread's last, and the thread row takes next's settings
// and loses what belonged to live: its session ref, the lazy-fork pin and
// the last token usage. The next session starts with no ref, so its first
// turn, the one after the boundary turn, starts a new provider session.
// boundaryItemID names the row that marks the change in the timeline; the
// caller writes it, and the brief, in the boundary turn. It refuses a
// thread that runs no session here (checkSessionWritableTx), a live
// session the thread no longer runs, one that ran no turn of its own
// (ErrInvalidThreadSession), and a thread with a turn running
// (ErrTurnRunning). A thread bound to a
// dedicated account keeps it: its next session runs on the same provider
// and account, and one on another provider is refused
// (ErrThreadAccountBound).
func (s *Store) StartNextSession(live LiveSession, next ThreadModelSettings, boundaryItemID string) (_ LiveSession, err error) {
	if live.threadID == "" {
		return LiveSession{}, errors.New("store: start next session: no live session")
	}
	normalized, err := normalizeThreadForUpdate(Thread{
		Provider: next.Provider, Model: next.Model, ReasoningEffort: next.ReasoningEffort,
		FastMode: next.FastMode, ContextWindow: next.ContextWindow,
		AutoCompactStandardPercent: next.AutoCompactStandardPercent,
		AutoCompactExtendedPercent: next.AutoCompactExtendedPercent, RuntimeMode: next.RuntimeMode,
	})
	if err != nil {
		return LiveSession{}, err
	}
	next = normalized.ModelSettings()
	id := live.threadID
	tx, err := s.db.Begin()
	if err != nil {
		return LiveSession{}, fmt.Errorf("store: begin the next session of %s: %w", id, err)
	}
	defer rollbackTx(tx, "store: start next session", &err)
	if err := checkSessionWritableTx(tx, id); err != nil {
		return LiveSession{}, err
	}
	current, err := liveSessionQ(tx, id)
	if err != nil {
		return LiveSession{}, err
	}
	if current != live {
		return LiveSession{}, fmt.Errorf("%w: %s", ErrLiveSessionChanged, id)
	}
	if next.Provider != live.provider {
		var account string
		if err := tx.QueryRow(`SELECT account_id FROM threads WHERE id = ?`, id).Scan(&account); err != nil {
			return LiveSession{}, fmt.Errorf("store: read the account of thread %s: %w", id, err)
		}
		if account != "" {
			return LiveSession{}, fmt.Errorf("thread %s: %w", id, ErrThreadAccountBound)
		}
	}
	var running bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM turns WHERE thread_id = ? AND completed_at IS NULL)`, id).Scan(&running); err != nil {
		return LiveSession{}, fmt.Errorf("store: read the running turn of %s: %w", id, err)
	}
	if running {
		return LiveSession{}, fmt.Errorf("%w: %s", ErrTurnRunning, id)
	}
	last, err := lastTurnIndexQ(tx, id)
	if err != nil {
		return LiveSession{}, err
	}
	if !last.Valid {
		return LiveSession{}, fmt.Errorf("%w: %s session %d ran no turn", ErrInvalidThreadSession, id, live.seq)
	}
	end := int(last.Int64) + 2
	if err := insertClosedSessionTx(tx, storedSession{
		ThreadID: id, Seq: live.seq, Provider: live.provider, Model: live.model, SessionRef: live.sessionRef,
		EndTurn: end, EndedAt: time.Now().UnixMilli(), BoundaryItemID: boundaryItemID,
	}); err != nil {
		return LiveSession{}, err
	}
	if _, err := tx.Exec(`UPDATE threads SET provider = ?, model = ?, reasoning_effort = ?, fast_mode = ?, context_window = ?,
	    auto_compact_standard_percent = ?, auto_compact_extended_percent = ?, runtime_mode = ?,
	    session_ref = NULL, pending_fork_session_ref = NULL, pending_fork_resume_at = '', last_token_usage = ''
	  WHERE id = ?`,
		next.Provider, next.Model, next.ReasoningEffort, boolToInt(next.FastMode), next.ContextWindow,
		next.AutoCompactStandardPercent, next.AutoCompactExtendedPercent, next.RuntimeMode, id); err != nil {
		return LiveSession{}, fmt.Errorf("store: start the next session of %s: %w", id, err)
	}
	started, err := liveSessionQ(tx, id)
	if err != nil {
		return LiveSession{}, err
	}
	if err := tx.Commit(); err != nil {
		return LiveSession{}, fmt.Errorf("store: commit the next session of %s: %w", id, err)
	}
	return started, nil
}

// checkSessionWritableTx refuses a thread that runs no session on this
// computer: one whose delete has begun, a holder, a fork still being
// prepared, or one a transfer holds (CheckThreadDeleteAccess's rules).
func checkSessionWritableTx(tx *sql.Tx, id string) error {
	if err := checkThreadNotDeleting(tx, id); err != nil {
		return err
	}
	var mode string
	var preparing bool
	if err := tx.QueryRow(`SELECT mode, fork_preparing FROM threads WHERE id = ?`, id).Scan(&mode, &preparing); err != nil {
		return fmt.Errorf("store: read the state of thread %s: %w", id, err)
	}
	if mode == threadmode.ModeHolder {
		return fmt.Errorf("store: thread %s: %w", id, ErrThreadGone)
	}
	if preparing {
		return ErrForkPreparing
	}
	return checkThreadTransferAccess(tx, id)
}

// storedSession is a closed session as its row stores it. It has no first
// turn: that is the previous row's end, which the table derives.
type storedSession struct {
	ThreadID       string `json:"threadId"`
	Seq            int    `json:"seq"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	SessionRef     string `json:"sessionRef"`
	EndTurn        int    `json:"endTurn"`
	EndedAt        int64  `json:"endedAt"`
	BoundaryItemID string `json:"boundaryItemId"`
}

// storedSessionColumns reads a storedSession from thread_sessions.
const storedSessionColumns = `thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id`

func scanStoredSession(row interface{ Scan(...any) error }) (storedSession, error) {
	var c storedSession
	err := row.Scan(&c.ThreadID, &c.Seq, &c.Provider, &c.Model, &c.SessionRef, &c.EndTurn, &c.EndedAt, &c.BoundaryItemID)
	return c, err
}

// insertClosedSessionTx appends c to its thread's closed sessions, starting
// where the previous one ended. It is the table's one insert:
// StartNextSession closes the live session through it, and a transfer
// installs the sessions its archive carries through it, so both are held
// to the same continuity.
func insertClosedSessionTx(tx *sql.Tx, c storedSession) error {
	prevSeq, prevEnd := -1, 0
	err := tx.QueryRow(`SELECT seq, end_turn FROM thread_sessions WHERE thread_id = ? ORDER BY seq DESC LIMIT 1`, c.ThreadID).Scan(&prevSeq, &prevEnd)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: read the sessions of %s: %w", c.ThreadID, err)
	}
	switch {
	case c.Seq != prevSeq+1:
		return fmt.Errorf("%w: %s session %d follows session %d", ErrInvalidThreadSession, c.ThreadID, c.Seq, prevSeq)
	case c.EndTurn < prevEnd+2:
		return fmt.Errorf("%w: %s session %d ends at turn %d and holds no turn from %d before its boundary turn", ErrInvalidThreadSession, c.ThreadID, c.Seq, c.EndTurn, prevEnd)
	case strings.TrimSpace(c.Provider) == "" || strings.TrimSpace(c.BoundaryItemID) == "":
		return fmt.Errorf("%w: %s session %d has no provider or boundary row", ErrInvalidThreadSession, c.ThreadID, c.Seq)
	}
	if _, err := tx.Exec(`INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, c.ThreadID, c.Seq, c.Provider, c.Model, c.SessionRef, c.EndTurn, c.EndedAt, c.BoundaryItemID); err != nil {
		return fmt.Errorf("store: record session %d of %s: %w", c.Seq, c.ThreadID, err)
	}
	return nil
}

// copyForkSessionsTx gives a fork its source's closed sessions. A fork
// continues the source's live session, which must still be source, so it
// inherits every closed turn whole, the newest boundary turn included:
// cut, placed right after the last row the fork inherits, falls in the
// live session's turns or after the last row of the boundary turn before
// them. A fork cut there starts its live session with no ref. A fork
// that keeps nothing keeps no closed turn, so a source with closed
// sessions refuses it.
func copyForkSessionsTx(tx *sql.Tx, forkID string, source LiveSession, cut forkCut) error {
	live, err := liveSessionQ(tx, source.threadID)
	if err != nil {
		return err
	}
	if live.seq != source.seq {
		return fmt.Errorf("%w: %s", ErrLiveSessionChanged, source.threadID)
	}
	if cut.empty {
		if live.seq > 0 {
			return fmt.Errorf("%w: %s keeps no turn, its live session starts at turn %d", ErrForkInClosedSession, source.threadID, live.firstTurn)
		}
		return nil
	}
	if cut.turn < live.firstTurn {
		whole := cut.turn == live.firstTurn-1
		if whole {
			_, past, err := lastRowTx(tx, source.threadID, cut.turn, "items.item_index >= "+boundInt, cut.item)
			if err != nil {
				return err
			}
			whole = !past
		}
		if !whole {
			return fmt.Errorf("%w: %s at turn %d, its live session starts at turn %d", ErrForkInClosedSession, source.threadID, cut.turn, live.firstTurn)
		}
	}
	if _, err := tx.Exec(`INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id)
		SELECT ?, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id FROM thread_sessions WHERE thread_id = ?`,
		forkID, source.threadID); err != nil {
		return fmt.Errorf("store: copy the sessions of %s to its fork %s: %w", source.threadID, forkID, err)
	}
	return nil
}

// turnProviderSQL is the provider of the session that ran the row alias
// names: the closed session whose turns hold it, else the thread's live
// session (threads.provider, joined as threadsAlias). A sweep that settles
// what a provider left running picks its handler by it, so a closed
// session's rows go to the provider that ran them.
func turnProviderSQL(alias, threadsAlias string) string {
	return `COALESCE((SELECT s.provider FROM thread_sessions AS s
	           WHERE s.thread_id = ` + alias + `.thread_id AND s.end_turn > ` + alias + `.turn_index
	           ORDER BY s.end_turn LIMIT 1), ` + threadsAlias + `.provider)`
}
