package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/sessionswitch"
	"agent-overflow/internal/threadmode"
)

// A thread runs one provider session at a time. The live session is the
// thread row's provider, model and session_ref; the sessions before it
// are closed and live in thread_sessions (migration v190), each holding
// the turns [FirstTurn, EndTurn). A closed session ends with its boundary
// turn, EndTurn-1, which holds only the rows the switch writes: the
// boundary row (boundary_item_id, the divider), and no row a provider
// wrote. A closed session holds at least its boundary turn: one that kept
// no turn of its own (a revert cut them, or the thread switched again
// before a send) holds only that turn, EndTurn = FirstTurn+1
// (insertClosedSessionTx). So the live session's own turns start at EndTurn, and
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

// ErrStagedSessionChanged refuses a switch a draft staged when the draft no
// longer stages that session: it was cleared or changed since the send read
// it.
var ErrStagedSessionChanged = errors.New("the next session staged in the draft changed; nothing was sent")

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
	openingTaken        bool
}

func (l LiveSession) ThreadID() string { return l.threadID }

// Seq is the session's position in the thread: the number of closed
// sessions before it.
func (l LiveSession) Seq() int { return l.seq }

// FirstTurn is the lowest turn index the session holds.
func (l LiveSession) FirstTurn() int { return l.firstTurn }

// Start is the session's start: its first turn, and whether a message its
// provider accepted took the opening of the switch that started it.
func (l LiveSession) Start() SessionStart {
	return SessionStart{FirstTurn: l.firstTurn, OpeningTaken: l.openingTaken}
}

// SessionStart is where a thread's live session starts, as a send reads
// it. FirstTurn is the session's first turn, 0 for a thread that never
// switched. OpeningTaken reports that a message carrying the opening block
// of the switch that started the session reached its provider, which
// accepted it (MarkSessionOpeningTaken), and that no cut has removed it
// since; a thread that never switched has no opening and reports false.
type SessionStart struct {
	FirstTurn    int
	OpeningTaken bool
}

// liveSessionStartQ reads threadID's SessionStart from its newest closed
// session, the one whose end is the live session's first turn.
func liveSessionStartQ(q sqlQueryer, threadID string) (SessionStart, error) {
	var start SessionStart
	err := q.QueryRow(`SELECT end_turn, opening_turn IS NOT NULL FROM thread_sessions
		WHERE thread_id = ? ORDER BY seq DESC LIMIT 1`, threadID).Scan(&start.FirstTurn, &start.OpeningTaken)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SessionStart{}, fmt.Errorf("store: read the start of the live session of %s: %w", threadID, err)
	}
	return start, nil
}

// MarkSessionOpeningTaken records that the provider accepted the message,
// in turn, that carried the opening of the session the switch that closed
// at endTurn started. The first acceptance is kept; it reports whether
// this call recorded it. The column's CHECK refuses a turn before endTurn:
// no message of that session is there.
func (s *Store) MarkSessionOpeningTaken(threadID string, endTurn, turn int) (bool, error) {
	action := fmt.Sprintf("store: record the opening of %s's session from turn %d as taken", threadID, endTurn)
	result, err := s.db.Exec(`UPDATE thread_sessions SET opening_turn = ?
		WHERE thread_id = ? AND end_turn = ? AND opening_turn IS NULL`, turn, threadID, endTurn)
	if err != nil {
		return false, fmt.Errorf("%s: %w", action, err)
	}
	return rowsChanged(result, action)
}

// clearCutOpeningTx forgets that live's opening was taken when a cut from
// turn removes the turn of the message that took it: the next message
// carries the opening again. A thread that never switched has no opening.
func clearCutOpeningTx(tx *sql.Tx, live LiveSession, turn int) error {
	if live.seq == 0 {
		return nil
	}
	if _, err := tx.Exec(`UPDATE thread_sessions SET opening_turn = NULL
		WHERE thread_id = ? AND seq = ? AND opening_turn >= ?`, live.threadID, live.seq-1, turn); err != nil {
		return fmt.Errorf("store: clear the opening of %s cut from turn %d: %w", live.threadID, turn, err)
	}
	return nil
}

func (l LiveSession) Provider() string { return l.provider }

// UsageSession is the live session as the session a usage row of one of
// its turns was spent in.
func (l LiveSession) UsageSession() UsageSession {
	return UsageSession{threadID: l.threadID, seq: l.seq, provider: l.provider}
}

// UsageSession is the session a usage row was spent in: the session of its
// thread that holds its turn. The zero value is no session, which a usage
// row of a thread refuses, so a writer cannot stamp a row of a thread
// without resolving the session of its turn.
type UsageSession struct {
	threadID string
	seq      int
	provider string
}

// Provider is the provider that ran the session.
func (u UsageSession) Provider() string { return u.provider }

// UsageAttribution is what a usage row of one turn takes from its thread:
// the thread's project and the session that holds the turn.
type UsageAttribution struct {
	ProjectID string
	Session   UsageSession
}

// usageAttributionSQL reads a turn's attribution in one statement. The
// turn is held by the first closed session that ends past it, else by the
// live session (the thread row), a turn not yet run included. The turn
// expression's parameter comes before the thread's.
func usageAttributionSQL(turn string) string {
	return `SELECT COALESCE(t.project_id, ''),
	COALESCE(c.seq, (SELECT seq + 1 FROM thread_sessions WHERE thread_id = t.id ORDER BY seq DESC LIMIT 1), 0),
	COALESCE(c.provider, t.provider)
	FROM threads AS t
	LEFT JOIN thread_sessions AS c ON c.thread_id = t.id AND c.seq =
		(SELECT seq FROM thread_sessions WHERE thread_id = t.id AND end_turn > ` + turn + ` ORDER BY seq LIMIT 1)
	WHERE t.id = ?`
}

var (
	usageAttributionAtSQL = usageAttributionSQL(`?`)
	// A turn id no turn row holds any more (a revert deleted it) names no
	// index, so no closed session holds it: a revert runs only in the
	// live session.
	usageAttributionOfSQL = usageAttributionSQL(`(SELECT turn_index FROM turns WHERE turn_id = ?)`)
)

// UsageAttributionForTurn is the attribution of a usage row of threadID's
// turn at turnIndex. The session that holds a turn never changes: a
// closed session keeps its turns, and the live session keeps its seq and
// provider when it closes. A thread deleted before its usage landed has
// no row left; its usage rows keep the thread, name no project, count as
// its first session and name no provider, and no session read reaches
// them.
func (s *Store) UsageAttributionForTurn(threadID string, turnIndex int) (UsageAttribution, error) {
	if turnIndex < 0 {
		return UsageAttribution{}, fmt.Errorf("store: usage attribution of turn %d of %s: negative turn", turnIndex, threadID)
	}
	return s.usageAttribution(threadID, usageAttributionAtSQL, turnIndex)
}

// UsageAttributionForTurnID is UsageAttributionForTurn for the turn the
// provider names providerTurnID.
func (s *Store) UsageAttributionForTurnID(threadID, providerTurnID string) (UsageAttribution, error) {
	if strings.TrimSpace(providerTurnID) == "" {
		return UsageAttribution{}, fmt.Errorf("store: usage attribution of %s: no turn id", threadID)
	}
	return s.usageAttribution(threadID, usageAttributionOfSQL, ScopedTurnID(threadID, providerTurnID, 0))
}

func (s *Store) usageAttribution(threadID, query string, turn any) (UsageAttribution, error) {
	if threadID == "" {
		return UsageAttribution{}, errors.New("store: usage attribution of no thread")
	}
	a := UsageAttribution{Session: UsageSession{threadID: threadID}}
	err := s.reader().QueryRow(query, turn, threadID).Scan(&a.ProjectID, &a.Session.seq, &a.Session.provider)
	if errors.Is(err, sql.ErrNoRows) {
		return UsageAttribution{Session: UsageSession{threadID: threadID}}, nil
	}
	if err != nil {
		return UsageAttribution{}, fmt.Errorf("store: usage attribution of %s: %w", threadID, err)
	}
	return a, nil
}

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

// liveSessionSQL reads a LiveSession: the thread row, and the seq, end and
// opening of its newest closed session.
const liveSessionSQL = `SELECT id, provider, model, COALESCE(session_ref, ''),
	COALESCE(pending_fork_session_ref, ''), pending_fork_resume_at,
	COALESCE((SELECT seq + 1 FROM thread_sessions WHERE thread_id = threads.id ORDER BY seq DESC LIMIT 1), 0),
	COALESCE((SELECT end_turn FROM thread_sessions WHERE thread_id = threads.id ORDER BY seq DESC LIMIT 1), 0),
	COALESCE((SELECT opening_turn IS NOT NULL FROM thread_sessions WHERE thread_id = threads.id ORDER BY seq DESC LIMIT 1), 0)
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
		&l.pendingForkRef, &l.pendingForkResumeAt, &l.seq, &l.firstTurn, &l.openingTaken); err != nil {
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

// SessionBoundary is what a switch writes about itself: the id of its
// boundary row, the requests it settles, and the facts the app read at the
// switch, which the store keeps as written in the row's payload
// (PayloadKindSessionFacts).
type SessionBoundary struct {
	ItemID string
	// Settle is the requests to the thread that the closing session read
	// and did not answer. Each settles from running in the commit's
	// transaction (SettleLocalThreadRequest); one another settlement took
	// first is left as it is, and one to another thread fails the commit.
	Settle []SessionRequestSettle
	// Facts encodes the facts, given the tokens of Settle the transaction
	// settled. Nil writes none.
	Facts func(settled []string) (json.RawMessage, error)
	// TakeStagedDraft is the next session the thread's draft staged for the
	// send that runs this switch (ThreadDraft.NextSession), nil for a
	// switch no draft staged. The commit clears it from the draft.
	TakeStagedDraft *sessionswitch.Choice
}

// SessionRequestSettle is one request a switch settles.
type SessionRequestSettle struct {
	Token      string
	Settlement ThreadRequestSettlement
}

// PayloadKindSessionFacts is the kind of a boundary row's payload: the
// facts of its switch, as written. They live in the payload, which is read
// only on demand, so no window or item event carries them.
const PayloadKindSessionFacts = "session_facts"

// SessionBoundaryMeta is a session boundary row's meta: the session the
// switch ended and the one it started.
type SessionBoundaryMeta struct {
	From SessionSettings `json:"from"`
	To   SessionSettings `json:"to"`
}

// SessionSettings names one side of a switch.
type SessionSettings struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (s SessionSettings) String() string {
	if s.Model == "" {
		return s.Provider
	}
	return s.Provider + " " + s.Model
}

// summary is the boundary row's summary, its text where a row's text is
// read (thread_show).
func (m SessionBoundaryMeta) summary() string {
	return "New session: " + m.From.String() + " -> " + m.To.String()
}

// BoundaryTurns returns the boundary turns of threadID's closed sessions,
// oldest first: each session's end_turn - 1.
func (s *Store) BoundaryTurns(threadID string) (_ []int, err error) {
	rows, err := s.reader().Query(`SELECT end_turn - 1 FROM thread_sessions WHERE thread_id = ? ORDER BY seq`, threadID)
	if err != nil {
		return nil, fmt.Errorf("store: read the boundary turns of %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: boundary turns", &err)
	var turns []int
	for rows.Next() {
		var turn int
		if err := rows.Scan(&turn); err != nil {
			return nil, fmt.Errorf("store: scan a boundary turn of %s: %w", threadID, err)
		}
		turns = append(turns, turn)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the boundary turns of %s: %w", threadID, err)
	}
	return turns, nil
}

// StartNextSession closes live and makes next the thread's session, in one
// transaction: live becomes a closed session whose boundary turn is the
// turn after the thread's last, and the thread row takes next's settings
// and loses what belonged to live: its session ref, the lazy-fork pin, the
// last token usage and the task list (live_todo). The closed session takes
// the provider's figure for its provider thread from provider_thread_cost.
// A switch never changes the thread's runtime mode: next carries none, and
// the commit leaves the column to its own writers.
// The next session starts with no ref, so its first turn, the one after
// the boundary turn, starts a new provider session. The boundary row, kind
// session, is written in the boundary turn in the same transaction and
// returned, with the facts in its payload. Every switch closes the live
// session, one that kept no turn of its own included, so a closed session
// keeps its seq, its usage rows and its figure, and a boundary row is
// never rewritten.
//
// The requests of boundary.Settle settle in the same transaction, and the
// settlements that applied are returned and published after the commit;
// a settle that fails fails the commit.
//
// It refuses what CheckStartNextSession refuses, in the same transaction.
func (s *Store) StartNextSession(live LiveSession, next ThreadModelSettings, boundary SessionBoundary) (_ LiveSession, _ Item, _ []LocalSettlement, err error) {
	if live.threadID == "" {
		return LiveSession{}, Item{}, nil, errors.New("store: start next session: no live session")
	}
	if strings.TrimSpace(boundary.ItemID) == "" {
		return LiveSession{}, Item{}, nil, errors.New("store: start next session: no boundary row id")
	}
	if next.RuntimeMode != "" {
		return LiveSession{}, Item{}, nil, errors.New("store: start next session: a switch does not change the runtime mode")
	}
	normalized, err := normalizeThreadForUpdate(Thread{
		Provider: next.Provider, Model: next.Model, ReasoningEffort: next.ReasoningEffort,
		FastMode: next.FastMode, ContextWindow: next.ContextWindow,
		AutoCompactStandardPercent: next.AutoCompactStandardPercent,
		AutoCompactExtendedPercent: next.AutoCompactExtendedPercent,
	})
	if err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	next = normalized.ModelSettings()
	id := live.threadID
	var started LiveSession
	var row Item
	var settled []LocalSettlement
	err = s.writeItems(id, nil, "store: start next session", func(tx *sql.Tx, w *cardWrite) error {
		var err error
		started, row, settled, err = s.startNextSessionTx(tx, w, live, next, boundary)
		return err
	})
	if err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	for _, settlement := range settled {
		s.noteLocalSettlement(settlement)
	}
	return started, row, settled, nil
}

// CheckStartNextSession reports whether StartNextSession would refuse to
// close live for next, reading in one snapshot and writing nothing, so a
// switch can refuse before it changes anything. StartNextSession runs the
// same checks again in its transaction. It refuses a thread that runs no
// session here (checkSessionWritableTx), a live session the thread no
// longer runs (ErrLiveSessionChanged), a thread that never ran a turn
// (ErrInvalidThreadSession), a thread with a turn running
// (ErrTurnRunning), and a thread bound to a dedicated account moving to
// another provider (ErrThreadAccountBound): a bound thread keeps its
// account, and its next session runs on the same provider. A switch a
// draft staged (staged, SessionBoundary.TakeStagedDraft) is refused when
// the draft no longer stages it (ErrStagedSessionChanged).
func (s *Store) CheckStartNextSession(live LiveSession, next ThreadModelSettings, staged *sessionswitch.Choice) (err error) {
	tx, err := s.reader().Begin()
	if err != nil {
		return fmt.Errorf("store: begin the session check of %s: %w", live.threadID, err)
	}
	defer rollbackTx(tx, "store: check start next session", &err)
	_, err = checkStartNextSessionTx(tx, live, next, staged)
	return err
}

// checkStartNextSessionTx is CheckStartNextSession's checks, and returns
// the thread's last turn.
func checkStartNextSessionTx(tx *sql.Tx, live LiveSession, next ThreadModelSettings, staged *sessionswitch.Choice) (int, error) {
	id := live.threadID
	if id == "" {
		return 0, errors.New("store: start next session: no live session")
	}
	if err := checkSessionWritableTx(tx, id); err != nil {
		return 0, err
	}
	current, err := liveSessionQ(tx, id)
	if err != nil {
		return 0, err
	}
	if current != live {
		return 0, fmt.Errorf("%w: %s", ErrLiveSessionChanged, id)
	}
	if next.Provider != live.provider {
		var account string
		if err := tx.QueryRow(`SELECT account_id FROM threads WHERE id = ?`, id).Scan(&account); err != nil {
			return 0, fmt.Errorf("store: read the account of thread %s: %w", id, err)
		}
		if account != "" {
			return 0, fmt.Errorf("thread %s: %w", id, ErrThreadAccountBound)
		}
	}
	var running bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM turns WHERE thread_id = ? AND completed_at IS NULL)`, id).Scan(&running); err != nil {
		return 0, fmt.Errorf("store: read the running turn of %s: %w", id, err)
	}
	if running {
		return 0, fmt.Errorf("%w: %s", ErrTurnRunning, id)
	}
	if staged != nil {
		var stored sql.NullString
		if err := tx.QueryRow(`SELECT next_session FROM thread_drafts WHERE thread_id = ?`, id).Scan(&stored); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("store: read the next session the draft of %s staged: %w", id, err)
		}
		choice, err := sessionswitch.ParseChoice(stored.String)
		if err != nil {
			return 0, fmt.Errorf("store: the next session the draft of %s staged: %w", id, err)
		}
		if !sessionswitch.Same(choice, staged) {
			return 0, ErrStagedSessionChanged
		}
	}
	return lastRanTurnQ(tx, id)
}

// CheckThreadRanTurn refuses a thread that never ran a turn
// (ErrInvalidThreadSession): no switch can close its session, since the
// boundary turn would follow nothing. It is the check StartNextSession
// makes, so staging a next session (SetThreadDraftNextSession's caller)
// refuses what the switch would.
func (s *Store) CheckThreadRanTurn(threadID string) (err error) {
	tx, err := s.reader().Begin()
	if err != nil {
		return fmt.Errorf("store: begin the turn check of %s: %w", threadID, err)
	}
	defer rollbackTx(tx, "store: check the thread ran a turn", &err)
	_, err = lastRanTurnQ(tx, threadID)
	return err
}

// lastRanTurnQ returns threadID's last turn, and refuses a thread that
// never ran one.
func lastRanTurnQ(q sqlQueryer, threadID string) (int, error) {
	last, err := lastTurnIndexQ(q, threadID)
	if err != nil {
		return 0, err
	}
	if !last.Valid {
		return 0, fmt.Errorf("%w: %s ran no turn", ErrInvalidThreadSession, threadID)
	}
	return int(last.Int64), nil
}

func (s *Store) startNextSessionTx(tx *sql.Tx, w *cardWrite, live LiveSession, next ThreadModelSettings, boundary SessionBoundary) (LiveSession, Item, []LocalSettlement, error) {
	id := live.threadID
	last, err := checkStartNextSessionTx(tx, live, next, boundary.TakeStagedDraft)
	if err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	now := time.Now().UnixMilli()
	if boundary.TakeStagedDraft != nil {
		if _, err := tx.Exec(`UPDATE thread_drafts SET next_session = NULL, updated_at = ? WHERE thread_id = ?`, now, id); err != nil {
			return LiveSession{}, Item{}, nil, fmt.Errorf("store: take the next session the draft of %s staged: %w", id, err)
		}
	}
	// The boundary turn is the one after the thread's last. A session that
	// kept no turn of its own has the previous boundary turn as the last,
	// so it closes holding only its own boundary turn.
	end := last + 2
	// The closed session takes the provider's figure for its provider
	// thread, read under GetProviderThreadCost's identity rule, and the
	// thread's row goes: a figure has one owner, and provider_thread_cost
	// holds only the live session's.
	figure, _, err := providerThreadCostQ(tx, id)
	if err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	if err := insertClosedSessionTx(tx, storedSession{
		ThreadID: id, Seq: live.seq, Provider: live.provider, Model: live.model, SessionRef: live.sessionRef,
		EndTurn: end, EndedAt: now, BoundaryItemID: boundary.ItemID,
	}, figure); err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	meta := SessionBoundaryMeta{From: SessionSettings{Provider: live.provider, Model: live.model}, To: SessionSettings{Provider: next.Provider, Model: next.Model}}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return LiveSession{}, Item{}, nil, fmt.Errorf("store: encode the boundary row of %s: %w", id, err)
	}
	var settled []LocalSettlement
	var tokens []string
	for _, request := range boundary.Settle {
		// Only a request to this thread: the session that read it is the
		// one this transaction closes.
		var target string
		switch err := tx.QueryRow(`SELECT target_thread_id FROM thread_request_receipts WHERE token = ?`, request.Token).Scan(&target); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return LiveSession{}, Item{}, nil, fmt.Errorf("store: read the thread of request %s: %w", request.Token, err)
		case target != id:
			return LiveSession{}, Item{}, nil, fmt.Errorf("store: start the next session of %s: request %s is to thread %q", id, request.Token, target)
		}
		out, _, err := s.settleLocalThreadRequestTx(tx, request.Token, []string{ThreadReceiptRunning}, request.Settlement,
			ThreadRequestStateForReceipt(request.Settlement.State), nil)
		if err != nil {
			return LiveSession{}, Item{}, nil, err
		}
		if out.Settled {
			settled = append(settled, out)
			tokens = append(tokens, request.Token)
		}
	}
	var facts json.RawMessage
	if boundary.Facts != nil {
		if facts, err = boundary.Facts(tokens); err != nil {
			return LiveSession{}, Item{}, nil, fmt.Errorf("store: the facts of the boundary row of %s: %w", id, err)
		}
	}
	if err := insertPayloadTx(tx, id, sessionFactsPayload(boundary.ItemID, facts, now), "store: write the facts of the boundary row of "+id); err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	if err := insertItemTx(tx, w, Item{
		ID: boundary.ItemID, ThreadID: id, TurnIndex: end - 1, Kind: ItemKindSession, Role: "system",
		Status: "completed", Summary: meta.summary(), PayloadID: boundary.ItemID, Meta: string(encoded), CreatedAt: now, UpdatedAt: now,
	}, "store: write the boundary row of "+id); err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	if _, err := tx.Exec(`DELETE FROM provider_thread_cost WHERE thread_id = ?`, id); err != nil {
		return LiveSession{}, Item{}, nil, fmt.Errorf("store: move the provider figure of %s to its closed session: %w", id, err)
	}
	if _, err := tx.Exec(`UPDATE threads SET provider = ?, model = ?, reasoning_effort = ?, fast_mode = ?, context_window = ?,
	    auto_compact_standard_percent = ?, auto_compact_extended_percent = ?,
	    session_ref = NULL, pending_fork_session_ref = NULL, pending_fork_resume_at = '', last_token_usage = '', live_todo = ''
	  WHERE id = ?`,
		next.Provider, next.Model, next.ReasoningEffort, boolToInt(next.FastMode), next.ContextWindow,
		next.AutoCompactStandardPercent, next.AutoCompactExtendedPercent, id); err != nil {
		return LiveSession{}, Item{}, nil, fmt.Errorf("store: start the next session of %s: %w", id, err)
	}
	started, err := liveSessionQ(tx, id)
	if err != nil {
		return LiveSession{}, Item{}, nil, err
	}
	row, err := readBackItemTx(tx, id, boundary.ItemID)
	if err != nil {
		return LiveSession{}, Item{}, nil, fmt.Errorf("store: read back the boundary row of %s: %w", id, err)
	}
	return started, row, settled, nil
}

// sessionFactsPayload is the payload of boundary row rowID, which shares
// its id: the facts of its switch.
func sessionFactsPayload(rowID string, facts json.RawMessage, now int64) Payload {
	return Payload{ID: rowID, Kind: PayloadKindSessionFacts, Meta: "{}", Data: facts, CreatedAt: now}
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
	// OpeningTurn is the turn of the accepted message that took the
	// opening of the session this one's switch started, nil while none has
	// (MarkSessionOpeningTaken).
	OpeningTurn *int `json:"openingTurn,omitempty"`
}

// storedSessionColumns reads a storedSession from thread_sessions.
const storedSessionColumns = `thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id, opening_turn`

func scanStoredSession(row interface{ Scan(...any) error }) (storedSession, error) {
	var c storedSession
	err := row.Scan(&c.ThreadID, &c.Seq, &c.Provider, &c.Model, &c.SessionRef, &c.EndTurn, &c.EndedAt, &c.BoundaryItemID, &c.OpeningTurn)
	return c, err
}

// insertClosedSessionTx appends c to its thread's closed sessions, starting
// where the previous one ended. It is the table's one insert of a session
// of the thread's own: StartNextSession closes the live session through
// it, and a transfer installs the sessions its archive carries through it,
// so both are held to the same continuity: the next seq, and an end at
// least one turn past the previous session's, since a session holds at
// least its boundary turn. figure is the provider's own
// figure for the session's provider thread, which the session keeps; the
// zero value is none.
func insertClosedSessionTx(tx *sql.Tx, c storedSession, figure ProviderThreadCost) error {
	prevSeq, prevEnd := -1, 0
	err := tx.QueryRow(`SELECT seq, end_turn FROM thread_sessions WHERE thread_id = ? ORDER BY seq DESC LIMIT 1`, c.ThreadID).Scan(&prevSeq, &prevEnd)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: read the sessions of %s: %w", c.ThreadID, err)
	}
	switch {
	case c.Seq != prevSeq+1:
		return fmt.Errorf("%w: %s session %d follows session %d", ErrInvalidThreadSession, c.ThreadID, c.Seq, prevSeq)
	case c.EndTurn < prevEnd+1:
		return fmt.Errorf("%w: %s session %d ends at turn %d and holds no boundary turn from %d", ErrInvalidThreadSession, c.ThreadID, c.Seq, c.EndTurn, prevEnd)
	case strings.TrimSpace(c.Provider) == "" || strings.TrimSpace(c.BoundaryItemID) == "":
		return fmt.Errorf("%w: %s session %d has no provider or boundary row", ErrInvalidThreadSession, c.ThreadID, c.Seq)
	}
	if _, err := tx.Exec(`INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id,
		cost_usd_micros, cost_source, opening_turn) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ThreadID, c.Seq, c.Provider, c.Model, c.SessionRef, c.EndTurn, c.EndedAt, c.BoundaryItemID,
		figure.CostUSDMicros, figure.CostSource, c.OpeningTurn); err != nil {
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
func copyForkSessionsTx(tx *sql.Tx, forkID string, source LiveSession, cut forkCut, freshSession bool) error {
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
	if live.seq == 0 {
		return nil
	}
	// An opening stays taken only when the fork keeps the turn that took it
	// whole: a turn before the cut's, or the cut's when the cut falls after
	// its last row. Otherwise the fork's next message carries it. An
	// earlier session's opening is before the live session's first turn,
	// so before the cut's.
	keptWhole := cut.turn
	if live.openingTaken {
		_, past, err := lastRowTx(tx, source.threadID, cut.turn, "items.item_index >= "+boundInt, cut.item)
		if err != nil {
			return err
		}
		if !past {
			keptWhole++
		}
	}
	// A fork whose provider session starts fresh keeps no opening of the
	// live session's switch; an earlier session's is before its first turn.
	if freshSession {
		keptWhole = min(keptWhole, live.firstTurn)
	}
	// The copies keep no provider figure: a fork copies none of its
	// source's usage rows, so the spend of these sessions is the source's.
	if _, err := tx.Exec(`INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id, opening_turn)
		SELECT ?, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id,
		       CASE WHEN opening_turn < ? THEN opening_turn END
		  FROM thread_sessions WHERE thread_id = ?`,
		forkID, keptWhole, source.threadID); err != nil {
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

// SessionFigure is the provider's own figure for the provider thread of
// one session of a thread: a closed session's, which it kept when it
// closed, or the live session's.
type SessionFigure struct {
	Seq           int
	Provider      string
	CostUSDMicros int64
}

// CostUSD converts the figure's micros to dollars.
func (f SessionFigure) CostUSD() float64 { return float64(f.CostUSDMicros) / 1e6 }

// sessionFiguresQ reads the figures of threadID's sessions that have one:
// each closed session that kept one, and the live session while
// provider_thread_cost holds one for its provider thread. A nonempty
// providerName keeps the figures of that provider's sessions. A thread
// that no longer exists has no sessions; its usage rows outlive it.
func sessionFiguresQ(tx *sql.Tx, threadID, providerName string) (_ []SessionFigure, err error) {
	live, err := liveSessionQ(tx, threadID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT seq, provider, cost_usd_micros FROM thread_sessions
		WHERE thread_id = ? AND cost_source <> '' ORDER BY seq`, threadID)
	if err != nil {
		return nil, fmt.Errorf("store: read the session figures of %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: session figures", &err)
	var figures []SessionFigure
	for rows.Next() {
		var f SessionFigure
		if err := rows.Scan(&f.Seq, &f.Provider, &f.CostUSDMicros); err != nil {
			return nil, fmt.Errorf("store: scan a session figure of %s: %w", threadID, err)
		}
		figures = append(figures, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the session figures of %s: %w", threadID, err)
	}
	cost, found, err := providerThreadCostQ(tx, threadID)
	if err != nil {
		return nil, err
	}
	if found {
		figures = append(figures, SessionFigure{Seq: live.seq, Provider: cost.Provider, CostUSDMicros: cost.CostUSDMicros})
	}
	kept := figures[:0]
	for _, f := range figures {
		if providerName == "" || f.Provider == providerName {
			kept = append(kept, f)
		}
	}
	return kept, nil
}

// keptSessionFigure is a closed session's figure with the session it
// describes: its seq, provider and provider thread.
type keptSessionFigure struct {
	seq        int
	provider   string
	sessionRef string
	usdMicros  int64
	source     string
}

// closedSessionFiguresTx reads the figures threadID's closed sessions kept.
func closedSessionFiguresTx(tx *sql.Tx, threadID string) (_ []keptSessionFigure, err error) {
	rows, err := tx.Query(`SELECT seq, provider, session_ref, cost_usd_micros, cost_source FROM thread_sessions
		WHERE thread_id = ? AND cost_source <> ''`, threadID)
	if err != nil {
		return nil, fmt.Errorf("store: read the session figures of %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: session figures", &err)
	var figures []keptSessionFigure
	for rows.Next() {
		var f keptSessionFigure
		if err := rows.Scan(&f.seq, &f.provider, &f.sessionRef, &f.usdMicros, &f.source); err != nil {
			return nil, fmt.Errorf("store: scan a session figure of %s: %w", threadID, err)
		}
		figures = append(figures, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the session figures of %s: %w", threadID, err)
	}
	return figures, nil
}

// liveSessionFigureTx reads the figure provider_thread_cost holds for
// threadID's live session, with that session: a returning transfer can
// bring the session back closed.
func liveSessionFigureTx(tx *sql.Tx, threadID string) (keptSessionFigure, bool, error) {
	live, err := liveSessionQ(tx, threadID)
	if err != nil {
		return keptSessionFigure{}, false, err
	}
	figure, found, err := providerThreadCostQ(tx, threadID)
	if err != nil || !found {
		return keptSessionFigure{}, false, err
	}
	return keptSessionFigure{seq: live.seq, provider: live.provider, sessionRef: live.sessionRef,
		usdMicros: figure.CostUSDMicros, source: figure.CostSource}, true, nil
}

// restoreSessionFiguresTx gives a returning thread's closed sessions back
// the figures they kept here, and the figure its live session had here
// when the archive brings that session back closed, which then leaves
// provider_thread_cost: a figure has one owner. A figure follows its usage
// rows, and a returning transfer keeps the local rows, so a session keeps
// its figure while the archive's session is the same one: the same seq,
// provider and provider thread.
func restoreSessionFiguresTx(tx *sql.Tx, threadID string, closed []keptSessionFigure, live keptSessionFigure, hasLive bool) error {
	for _, f := range closed {
		if _, err := restoreSessionFigureTx(tx, threadID, f); err != nil {
			return err
		}
	}
	if !hasLive {
		return nil
	}
	restored, err := restoreSessionFigureTx(tx, threadID, live)
	if err != nil || !restored {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM provider_thread_cost WHERE thread_id = ?`, threadID); err != nil {
		return fmt.Errorf("store: move the live figure of %s to its closed session: %w", threadID, err)
	}
	return nil
}

// restoreSessionFigureTx gives f to threadID's closed session when that
// session is f's, and reports whether it did.
func restoreSessionFigureTx(tx *sql.Tx, threadID string, f keptSessionFigure) (bool, error) {
	result, err := tx.Exec(`UPDATE thread_sessions SET cost_usd_micros = ?, cost_source = ?
		WHERE thread_id = ? AND seq = ? AND provider = ? AND session_ref = ?`,
		f.usdMicros, f.source, threadID, f.seq, f.provider, f.sessionRef)
	if err != nil {
		return false, fmt.Errorf("store: restore the figure of session %d of %s: %w", f.seq, threadID, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: restore the figure of session %d of %s: %w", f.seq, threadID, err)
	}
	return n == 1, nil
}
