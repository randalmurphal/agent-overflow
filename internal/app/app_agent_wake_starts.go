package app

import (
	"sync"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
)

// A turn that only loop and watch wakes and one-shot reminders started
// (usermessage.AllScheduled) withdraws nothing when it starts: a routine
// wake does not take away a notification the user has not read, such as
// the Completed of a turn that showed a post. Its end is an
// ordinary turn's end. The start's mark comes from what the provider
// delivered into the turn before it opened (noteAgentTurnIntake), else from
// the dispatch that started it (noteAgentWakeDispatch), and the
// notification tap reads it at the start (agentWakeTurnStarted).

// agentWakeStarts is the start marks' state. Zero value ready.
type agentWakeStarts struct {
	mu sync.Mutex
	// started marks the threads whose current turn only wakes started.
	started map[string]bool
	// intake is, per thread and turn, every message the provider delivered
	// into that turn, by its row, and whether only wakes are in it. It
	// holds the turns from the last one that ended on, so a later round of
	// that turn starts marked as its first did.
	intake map[string]map[int]map[string]bool
}

// noteAgentWakeDispatch records whether the turn a flush dispatch starts is
// one only loop and watch wakes started, for its start when no delivery has
// named what the turn took in yet. A dispatch into a running turn starts
// nothing, but a person's message joining the wakes makes the turn theirs.
func (a *App) noteAgentWakeDispatch(threadID string, allWakes, newTurn bool) {
	s := &a.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case newTurn && allWakes:
		if s.started == nil {
			s.started = make(map[string]bool)
		}
		s.started[threadID] = true
	case newTurn || !allWakes:
		delete(s.started, threadID)
	}
}

// noteAgentTurnIntake records a message the provider delivered into a turn,
// and whether only wakes are in it, whichever turn its row shows in. A
// message taken in before its turn opened is recorded when that turn opens
// and reports it again. A merge that emptied a turn moves what it took in
// to the turn that ran the merged message.
func (a *App) noteAgentTurnIntake(threadID string, delivery triage.SendDelivery) {
	if delivery.AwaitingTurn {
		return
	}
	s := &a.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.intake == nil {
		s.intake = make(map[string]map[int]map[string]bool)
	}
	turns := s.intake[threadID]
	if turns == nil {
		turns = make(map[int]map[string]bool)
		s.intake[threadID] = turns
	}
	if delivery.Rebind {
		delete(turns, delivery.ReboundFrom)
	}
	messages := turns[delivery.TurnIndex]
	if messages == nil {
		messages = make(map[string]bool)
		turns[delivery.TurnIndex] = messages
	}
	wakes := usermessage.AllScheduled(delivery.Members)
	if prior, ok := messages[delivery.UserItemID]; ok {
		wakes = wakes && prior
	}
	messages[delivery.UserItemID] = wakes
}

// tapAgentWakeTurns keeps the start marks from the turn starts and ends on
// the emit funnel. runEmitTaps runs it before the notification tap, which
// reads a start's mark (agentWakeTurnStarted).
func (a *App) tapAgentWakeTurns(evt eventchan.Event) {
	switch evt.Name() {
	case eventchan.ProviderTurnStarted:
		if event, ok := evt.Data().(triage.TurnStartedEvent); ok {
			a.noteAgentWakeTurnStart(event.ThreadID, event.TurnIndex)
		}
	case eventchan.ProviderTurnCompleted:
		// CountsAsActivity is a top-level turn's end, not a subagent's.
		if event, ok := evt.Data().(triage.TurnCompletedEvent); ok && event.CountsAsActivity {
			a.endAgentWakeTurn(event.ThreadID, event.TurnIndex)
		}
	}
}

// agentWakeTurnStarted reports whether the turn threadID started last is
// one only wakes started, by the mark its start left.
func (a *App) agentWakeTurnStarted(threadID string) bool {
	s := &a.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started[threadID]
}

// noteAgentWakeTurnStart marks a starting turn by what it took in, when its
// deliveries came before its start (a message Claude `started` before the
// turn's init). A turn that has taken nothing in yet keeps the mark its
// dispatch left (noteAgentWakeDispatch).
func (a *App) noteAgentWakeTurnStart(threadID string, turnIndex int) {
	s := &a.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	messages := s.intake[threadID][turnIndex]
	if len(messages) == 0 {
		return
	}
	for _, wakes := range messages {
		if !wakes {
			delete(s.started, threadID)
			return
		}
	}
	if s.started == nil {
		s.started = make(map[string]bool)
	}
	s.started[threadID] = true
}

// endAgentWakeTurn runs when a top-level turn ends. It forgets the
// thread's mark, so a turn the provider starts on its own is not one, and
// what earlier turns took in.
func (a *App) endAgentWakeTurn(threadID string, turnIndex int) {
	s := &a.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.started, threadID)
	turns := s.intake[threadID]
	for turn := range turns {
		if turn < turnIndex {
			delete(turns, turn)
		}
	}
	if len(turns) == 0 {
		delete(s.intake, threadID)
	}
}

// forgetAgentWakeTurns drops a thread's marks when its session ends: the
// next session's turns are its own.
func (a *App) forgetAgentWakeTurns(threadID string) {
	s := &a.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.started, threadID)
	delete(s.intake, threadID)
}

// flushGroupIsAgentWakes reports whether every message of a dispatch is
// one the agent scheduled for itself (usermessage.AllScheduled).
func flushGroupIsAgentWakes(members []flushMember) bool {
	ids := make([]string, len(members))
	for i, member := range members {
		ids[i] = member.payload.SendID
	}
	return usermessage.AllScheduled(ids)
}
