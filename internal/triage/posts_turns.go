package triage

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// Posts sessions and their turns. The app decides once, at a session's
// registration, whether it is a posts session (App.readStandingAgentSession) and
// tells the router before the process can emit (AdmitPostsSession). Every
// turn that process opens then enters posts mode at its start
// (enterPostsTurnLocked), the one step that puts a turn in posts mode. The
// rows the turn already holds when it opens, such as the user row a send
// persisted before its session or turn started, are marked in the same
// step (stampPostsTurnRows); every row written into the turn after it
// carries the marker from its own write (markPostsRow).

// AdmitPostsSession records that sessionToken's session of threadID is a
// posts session. The host calls it after MarkThreadActive committed the
// thread to that session and before the session's process starts, so no
// frame of the process precedes it. A retired token records nothing; the
// record goes with the process (processBound).
func (r *Router) AdmitPostsSession(threadID, sessionToken string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return
	}
	r.state(threadID).postsSession = true
}

// enterPostsTurnLocked puts turnIndex in posts mode when the thread's
// process is a posts session, recording providerTurn, the provider's id of
// the turn as the frame that opened it names it (Codex: its turn/started,
// or the echo of a queued message steered into it), when there is one.
// True when it
// did: the caller then stamps the rows the turn already holds
// (stampPostsTurnRows) once it has released r.mu.
func (st *threadState) enterPostsTurnLocked(turnIndex int, providerTurn string) bool {
	if !st.postsSession {
		return false
	}
	if st.postsTurns == nil {
		st.postsTurns = map[int]*postsTurn{}
	}
	pt := st.postsTurns[turnIndex]
	if pt == nil {
		pt = &postsTurn{}
		st.postsTurns[turnIndex] = pt
	}
	// A Stop held for the turn before it opened (holdWaitingStop).
	if st.waitingStopSet && st.waitingStop.turn == turnIndex {
		pt.stopped = true
	}
	if providerTurn = strings.TrimSpace(providerTurn); providerTurn != "" {
		pt.providerTurn = providerTurn
	}
	return true
}

// UnsavedPostsTurnSummary is the entry of a posts turn whose earlier rows
// the store refused to fold into its activity (stampPostsTurnRows).
const UnsavedPostsTurnSummary = "The app could not fold this turn's earlier text into its activity, so it may show as messages."

// unsavedPostsTurnRow is the observer's entry for turnIndex's failed raise:
// one per turn, which a raise of the turn that succeeds withdraws.
func unsavedPostsTurnRow(threadID string, turnIndex int) UnsavedRow {
	return UnsavedRow{ThreadID: threadID, ItemID: fmt.Sprintf("posts-turn:%s:%d", threadID, turnIndex),
		Severity: UnsavedSeverityWarning, Summary: UnsavedPostsTurnSummary}
}

// stampPostsTurnRows raises the top-level rows turnIndex held when it
// entered posts mode to store.PostsTurn, and emits each changed row. A row
// written after the turn entered posts mode stands in it from its own write
// (markPostsRow), so the rows raised here are the ones written before it: a
// send persists its user row before the turn it opens starts, and before
// its session starts when the send starts it; a queued echo's row is
// committed before its turn opens; a direct send drained into a running
// turn opens its turn without a confirmation write.
//
// A failed write is reported where the person sees it, as any failed write
// of a provider report is (providerWriteFailed, the unsaved-rows surface):
// the turn's earlier rows stay ordinary and can show as messages. A later
// raise of the same turn that succeeds, with rows to raise or none,
// withdraws the entry.
func (r *Router) stampPostsTurnRows(threadID string, turnIndex int) error {
	rows, err := r.store.RaiseTurnPosts(threadID, turnIndex, time.Now().UnixMilli())
	if err != nil {
		what := fmt.Sprintf("mark posts turn %s/%d", threadID, turnIndex)
		if told := r.providerWriteFailed(threadID, what, err); !told && r.unsavedRows != nil {
			r.unsavedRows.RowRefused(unsavedPostsTurnRow(threadID, turnIndex), err)
		}
		return fmt.Errorf("triage: %s: %w", what, err)
	}
	if r.unsavedRows != nil {
		r.unsavedRows.RowSaved(unsavedPostsTurnRow(threadID, turnIndex))
	}
	for _, row := range rows {
		r.emitItemUpsert(row)
	}
	return nil
}

// postsTurn is the live state of one posts turn, from its start for as long
// as its process runs. It is the turn's logical state, so a compaction or a
// reopened soft close keeps it.
type postsTurn struct {
	// reminders counts the turn-end reminders the turn was sent
	// (DecideTurnEnd): one at most.
	reminders int
	// stopped is the person's Stop of the turn, which ends it without a
	// reminder (MarkPostsTurnStopped).
	stopped bool
	// providerTurn is the provider's id of the turn as the frame that
	// opened it named it (Codex); empty when the provider names none
	// (enterPostsTurnLocked).
	providerTurn string
	// blocks are the turn's completed prose blocks, in order, with what
	// each says about its output (posts_stream.go). lastSeq numbers them.
	blocks  []*postsBlock
	lastSeq int
	// lost are the blocks the store refused to settle that the turn's
	// settlement has yet to report (settleLostProse), and lostAny whether
	// the turn had one.
	lost    []lostProse
	lostAny bool
	// committed counts the posts of blocks (recountLocked). A post its
	// block left unclosed is counted at the turn's clean end
	// (completePostsTurn).
	committed int
	// flagMu orders the writes of the posts' flag changes, and flaggedSeq
	// is the block whose change was written last. It is taken without r.mu
	// held.
	flagMu     sync.Mutex
	flaggedSeq int
	// reported counts the posts a settlement of the turn wrote its end
	// for, so the person was shown them (markPostsReported).
	reported int
	// quiet is true once the main agent wrote a quiet line in a block
	// (recountLocked).
	quiet bool
	// waiting is true when the main agent's latest turn-end check of the
	// current invocation ended the invocation to wait on background
	// agents, whose ends wake it again (PauseEndsTurn): that end is not
	// the turn's last, so it is neither reminded nor flagged
	// (flagUnpostedTurn). The next check of the main agent, or a new
	// invocation (setOpenTurn), clears it.
	waiting bool
}

// TurnEndPause is how a main agent's end waits on background agents,
// whose ends wake it again (DecideTurnEnd).
type TurnEndPause int

const (
	// NoPause is an end that waits on no background agent.
	NoPause TurnEndPause = iota
	// PauseEndsTurn is a pause that ends the invocation, and the wake
	// is a later one (Claude): the end counts as the invocation's check
	// and is not flagged.
	PauseEndsTurn
	// PauseInPrompt is a pause inside the open prompt, which the wake
	// continues to its own end (agy): it records nothing, so that end is
	// checked, warned and flagged as though the pause had not happened.
	PauseInPrompt
)

// postsOutputResolvedLocked reports whether pt, the posts turn turnIndex,
// shows the person a post or ends quiet, as though it ended here: a post
// left unclosed counts, and an open block is read as it stands.
func (st *threadState) postsOutputResolvedLocked(turnIndex int, pt *postsTurn) bool {
	if pt.committed > 0 || pt.quiet || slices.ContainsFunc(pt.blocks, func(b *postsBlock) bool { return b.unclosed }) {
		return true
	}
	for _, src := range st.proseSources {
		if src.turnIndex == turnIndex && src.scanner.Output().Any() {
			return true
		}
	}
	return false
}

// awaitsCleanEnd reports whether a block left something for the turn's
// clean end (completePostsTurn): an unclosed post, or a flag change.
func (pt *postsTurn) awaitsCleanEnd() bool {
	return slices.ContainsFunc(pt.blocks, func(b *postsBlock) bool {
		return b.unclosed || b.flag != (store.PostAttention{}) || b.unclosedFlag != (store.PostAttention{})
	})
}

// DecideTurnEnd answers a posts session's turn-end check: true when the
// turn ending now must go on with one reminder, which it counts. The turn
// ending is the open one, or the one a soft round close settled, whose
// result the check runs before (Claude). It lets the turn end when the
// session is retired or not a posts session, no posts turn is ending, a
// Stop covers the turn (postsTurnStoppedLocked), the turn resolved its
// output, or it was already reminded once. It lets the turn end when the
// main agent pauses to wait on background agents (pause), whose ends wake
// it again, and leaves the reminder for the end that follows them.
//
// The turn's output is read from its blocks as they stand and changes
// nothing: a post left unclosed counts here, and closes only at the turn's
// clean end.
//
// agent is who ran the check, as its input says (codex.ReadTurnEnd,
// agy.ReadTurnEnd); nil for a main agent's check whose input names
// nothing the stream places (claude.ReadTurnEnd), and empty for an input
// that does not say who ran it. A child's check (postsChildLocked) lets
// the turn end and records nothing. Any other check the main agent cannot
// be confirmed to have run (postsMainLocked) lets the turn end and
// marks the session refused, which the missing-check warning names.
func (r *Router) DecideTurnEnd(threadID, sessionToken string, agent *provider.TurnEndAgent, pause TurnEndPause) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	turn, ok := st.openTurn, st.openTurnSet
	if !ok {
		turn, ok = st.softClosedTurn, st.softClosedTurnSet
	}
	// Only a posts session's turns are in postsTurns. A check placed on
	// no posts turn is not the session's check.
	pt := st.postsTurns[turn]
	if !ok || pt == nil {
		return false
	}
	if agent != nil {
		if st.postsChildLocked(*agent) {
			return false
		}
		if !st.postsMainLocked(pt, *agent) {
			log.Printf("triage: the turn-end check of %s/%d could not be confirmed as the main agent's; it lets the turn end", threadID, turn)
			st.turnEndRefused = true
			return false
		}
	}
	if pause == PauseInPrompt {
		return false
	}
	st.turnEndChecked = true
	pt.waiting = pause == PauseEndsTurn
	if pt.waiting || st.postsTurnStoppedLocked(turn, pt) || st.postsOutputResolvedLocked(turn, pt) || pt.reminders > 0 {
		return false
	}
	pt.reminders++
	return true
}

// MarkPostsTurnStopped records that the person's Stop of turnIndex was
// delivered, for DecideTurnEnd. A Stop is not marked before its interrupt
// is delivered, so a failed Stop, a retry included, leaves the mark of an
// earlier delivered Stop as it was. A turn that is not a posts turn of the
// thread's current process keeps nothing: a Stop covers a turn that has
// not opened through its AcceptedStop until its interrupt is delivered,
// and through the stop held for it after (holdWaitingStop).
func (r *Router) MarkPostsTurnStopped(threadID string, turnIndex int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		if pt := st.postsTurns[turnIndex]; pt != nil {
			pt.stopped = true
		}
	}
}

// AcceptedStop is a Stop the app accepted for a posts session, from its
// acceptance until its interrupt is sent or given up (Release). While it
// stands, the session's turn it stops ends without a reminder or a flag:
// any turn until the Stop knows which one it cuts (Narrow), then that
// turn, opened yet or not. A Stop the app refuses or fails to send is
// released, so it leaves nothing behind. Its methods accept nil.
type AcceptedStop struct {
	r        *Router
	threadID string
	// turn is the turn the Stop cuts; anyStoppedTurn until it knows.
	turn int
}

// anyStoppedTurn is an AcceptedStop's turn before the Stop knows which
// turn it cuts.
const anyStoppedTurn = -1

// AcceptStop records that the app accepted a Stop of sessionToken's
// session of threadID, which cuts turnIndex, or whatever turn the session
// runs when turnIndex is negative. It returns nil for a retired session.
func (r *Router) AcceptStop(threadID, sessionToken string, turnIndex int) *AcceptedStop {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return nil
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	stop := &AcceptedStop{r: r, threadID: threadID, turn: max(turnIndex, anyStoppedTurn)}
	st.acceptedStops = append(st.acceptedStops, stop)
	return stop
}

// Narrow records the turn the Stop cuts, once it knows: the open turn, or
// the turn of a send the provider holds. A negative turnIndex cuts none,
// which releases the Stop.
func (s *AcceptedStop) Narrow(turnIndex int) {
	if s == nil {
		return
	}
	if turnIndex < 0 {
		s.Release()
		return
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	s.turn = turnIndex
}

// Release ends the Stop's hold: its interrupt was sent, and what it cut
// keeps the Stop (MarkPostsTurnStopped, holdWaitingStop), or it was refused
// or failed. A Stop the session's replacement no longer holds releases
// nothing.
func (s *AcceptedStop) Release() {
	if s == nil {
		return
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if st := s.r.threadStateIfPresent(s.threadID); st != nil {
		st.acceptedStops = slices.DeleteFunc(st.acceptedStops, func(held *AcceptedStop) bool { return held == s })
	}
}

// postsTurnStoppedLocked reports whether a Stop covers pt, the posts turn
// turnIndex: the person's Stop of it, or an accepted Stop not yet sent
// that cuts it or has not yet said which turn it cuts. Caller holds r.mu.
func (st *threadState) postsTurnStoppedLocked(turnIndex int, pt *postsTurn) bool {
	return pt.stopped || slices.ContainsFunc(st.acceptedStops, func(stop *AcceptedStop) bool {
		return stop.turn == anyStoppedTurn || stop.turn == turnIndex
	})
}

// A posts session that runs without its turn-end check gets one warning
// (store.TurnEndCheckNotificationKind), which stands outside activity runs:
// when setting the check up failed (WarnTurnEndCheck), or when a provider
// ended a posts turn ordinarily and the check, which it runs before that
// end, never reached the router (reportMissedTurnEndCheck).

// WarnTurnEndCheck warns that sessionToken's posts session of threadID
// runs without its turn-end check because setting it up failed (cause),
// unless the session was warned.
func (r *Router) WarnTurnEndCheck(threadID, sessionToken string, cause error) error {
	if !r.claimTurnEndCheckWarning(threadID, sessionToken, func(*threadState) bool { return true }) {
		return nil
	}
	return r.HandleSynthetic(turnEndCheckWarningEvent(threadID, cause))
}

// reportMissedTurnEndCheck warns when evt, a provider's last end of
// turnIndex (its first settlement, or the result folded into a turn a soft
// close settled), ends a posts turn ordinarily
// (WireTurnCompleteMeta.OrdinaryModelEnd) and no turn-end check of the
// main agent counted during the invocation, unless the session was warned.
// The warning says whether no check arrived or only checks the router
// could not confirm were the main agent's (DecideTurnEnd).
func (r *Router) reportMissedTurnEndCheck(evt provider.ProviderEvent, turnIndex int) error {
	end, ok := evt.TurnComplete.(*provider.WireTurnCompleteMeta)
	if !ok || !end.OrdinaryModelEnd {
		return nil
	}
	refused := false
	if !r.claimTurnEndCheckWarning(evt.ThreadID, evt.SessionToken, func(st *threadState) bool {
		refused = st.turnEndRefused
		return st.postsTurns[turnIndex] != nil && !st.turnEndChecked
	}) {
		return nil
	}
	if refused {
		return r.handleTimelineNotification(turnEndCheckRefusedEvent(evt.ThreadID))
	}
	return r.handleTimelineNotification(turnEndCheckWarningEvent(evt.ThreadID, nil))
}

// claimTurnEndCheckWarning marks the session warned and reports true when
// it was not warned, its frame is live, and due holds.
func (r *Router) claimTurnEndCheckWarning(threadID, sessionToken string, due func(*threadState) bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false
	}
	st := r.state(threadID)
	if st.turnEndCheckWarned || !due(st) {
		return false
	}
	st.turnEndCheckWarned = true
	return true
}

// turnEndCheckRefusedEvent is the warning's notification when the only
// checks that arrived could not be confirmed as the main agent's.
func turnEndCheckRefusedEvent(threadID string) provider.ProviderEvent {
	return turnEndCheckNotification(threadID, "Agent Overflow could not confirm that the assistant ran the turn-end check in this session, "+
		"so the assistant is not reminded to post. Turns that end without a post are flagged.")
}

// turnEndCheckWarningEvent is the warning's notification, with the known
// cause when there is one.
func turnEndCheckWarningEvent(threadID string, cause error) provider.ProviderEvent {
	text := "Agent Overflow did not receive the turn-end check in this session"
	if cause != nil {
		text += " (setting it up failed: " + cause.Error() + ")"
	}
	text += ", so the assistant is not reminded to post. Turns that end without a post are flagged."
	return turnEndCheckNotification(threadID, text)
}

// turnEndCheckNotification is the turn-end check warning saying text.
func turnEndCheckNotification(threadID, text string) provider.ProviderEvent {
	return provider.ProviderEvent{
		Kind:      provider.EventNotification,
		ThreadID:  threadID,
		Content:   text,
		Meta:      json.RawMessage(`{"kind":"` + store.TurnEndCheckNotificationKind + `"}`),
		Timestamp: time.Now(),
	}
}

// deferPostsSoftClose reports whether a Claude soft round close of
// turnIndex, the open turn of sessionToken's session of threadID, is
// deferred: it is a posts turn whose main agent has neither posted nor
// ended it quiet, or left something for the turn's clean end
// (awaitsCleanEnd), which a soft close is not. The turn-end check, which
// runs after the soft close, may continue the turn, so it stays open and
// its round running; the continuation or the result ends it.
func (r *Router) deferPostsSoftClose(threadID, sessionToken string, turnIndex int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return false
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil || !st.openTurnSet || st.openTurn != turnIndex || st.settledTurns[turnIndex] {
		return false
	}
	pt := st.postsTurns[turnIndex]
	return pt != nil && (pt.awaitsCleanEnd() || !st.postsOutputResolvedLocked(turnIndex, pt))
}

// UnpostedTurnReason is the flag's reason when a posts turn ends without
// a post or a quiet end.
const UnpostedTurnReason = "Ended a turn without posting"

// postsQuiet is what a posts turn's classification reads: whether
// turnIndex is a posts turn, and if so whether it is quiet, with the
// posts it counted. A posts turn is quiet when every post it wrote was
// already reported and it ended quiet or reported posts before; one with
// a post not yet reported is the person's to read.
func (r *Router) postsQuiet(threadID string, turnIndex int) (posts, quiet bool, committed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false, false, 0
	}
	pt := st.postsTurns[turnIndex]
	if pt == nil {
		return false, false, 0
	}
	return true, pt.committed == pt.reported && (pt.quiet || pt.reported > 0), pt.committed
}

// markPostsReported records that a settlement of turnIndex wrote its end,
// the round's completion at at, with committed posts counted: those posts
// were shown, and a later round of the turn that adds none is quiet. A
// quiet end keeps the thread read only once the person read past at
// (postsShownAt). A settled turn takes no posts, so its first settlement
// counts all it wrote.
func (r *Router) markPostsReported(threadID string, turnIndex, committed int, at int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		if pt := st.postsTurns[turnIndex]; pt != nil && committed > pt.reported {
			pt.reported = committed
			st.notePostsShownLocked(turnIndex, at)
		}
	}
}

// notePostsShownLocked records that the round completed at at showed the
// person a post of turnIndex (postsShownAt). Caller holds r.mu.
func (st *threadState) notePostsShownLocked(turnIndex int, at int64) {
	switch {
	case at > st.postsShownAt:
		st.postsShownAt, st.postsShownTurn = at, turnIndex
	case at == st.postsShownAt:
		st.postsShownTurn = min(st.postsShownTurn, turnIndex)
	}
}

// roundPredecessor is a posts turn the open round ran on from, with its
// index.
type roundPredecessor struct {
	turn int
	pt   *postsTurn
}

// holdRoundPredecessor records that turnIndex, a posts turn, settled as
// the predecessor of the turn replacing it in the open round, whose
// completion then reports its posts.
func (r *Router) holdRoundPredecessor(threadID string, turnIndex int, sessionToken string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		return
	}
	if st := r.threadStateIfPresent(threadID); st != nil {
		if pt := st.postsTurns[turnIndex]; pt != nil {
			st.roundPredecessors = append(st.roundPredecessors, roundPredecessor{turn: turnIndex, pt: pt})
		}
	}
}

// postsTurnShowsNothingNew reports whether turnIndex is a posts turn with
// no post the person was not shown.
func (r *Router) postsTurnShowsNothingNew(threadID string, turnIndex int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	pt := st.postsTurns[turnIndex]
	return pt != nil && pt.committed == pt.reported
}

// takeRoundPredecessors takes the posts turns the round ending now ran
// on from (holdRoundPredecessor). The caller settles the turn the round
// ended in.
func (r *Router) takeRoundPredecessors(threadID string) []roundPredecessor {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	preds := st.roundPredecessors
	st.roundPredecessors = nil
	return preds
}

// postsUnreported reports whether a turn of preds wrote a post the person
// was not shown.
func (r *Router) postsUnreported(preds []roundPredecessor) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pred := range preds {
		if pred.pt.committed > pred.pt.reported {
			return true
		}
	}
	return false
}

// markPredecessorsReported records that the completion of the round preds
// ran into was written at at, so their posts were shown (markPostsReported).
func (r *Router) markPredecessorsReported(threadID string, preds []roundPredecessor, at int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	for _, pred := range preds {
		if pred.pt.committed > pred.pt.reported && st != nil {
			st.notePostsShownLocked(pred.turn, at)
		}
		pred.pt.reported = pred.pt.committed
	}
}

// flagUnpostedTurn raises the thread's flag when evt, the first settlement
// of turnIndex, ends a posts turn ordinarily (OrdinaryModelEnd) with
// neither a post nor a quiet end, unless a Stop covers it or the main
// agent paused to wait on background agents (postsTurn.waiting); a flag
// already pending stands. It reports whether the flag changed.
func (r *Router) flagUnpostedTurn(evt provider.ProviderEvent, turnIndex int, at int64) (bool, error) {
	end, ok := evt.TurnComplete.(*provider.WireTurnCompleteMeta)
	if !ok || !end.OrdinaryModelEnd || r.store == nil {
		return false, nil
	}
	r.mu.Lock()
	st := r.threadStateIfPresent(evt.ThreadID)
	pt := (*postsTurn)(nil)
	if st != nil && !r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		pt = st.postsTurns[turnIndex]
	}
	due := pt != nil && !pt.waiting && !st.postsTurnStoppedLocked(turnIndex, pt) && !st.postsOutputResolvedLocked(turnIndex, pt)
	r.mu.Unlock()
	if !due {
		return false, nil
	}
	_, changed, err := r.store.SetThreadAttentionIfNonePending(evt.ThreadID, store.AttentionProblem, UnpostedTurnReason, at)
	if err != nil {
		return false, fmt.Errorf("triage: flag %s/%d ended without posting: %w", evt.ThreadID, turnIndex, err)
	}
	if changed {
		r.emitThreadRow(evt.ThreadID)
	}
	return changed, nil
}
