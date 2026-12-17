package app

import (
	"errors"
	"fmt"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"

	"github.com/google/uuid"
)

type userMessageIntent uint8

const (
	messageDirect        userMessageIntent = iota // Internal turn-opening send.
	messageComposer                               // Queue when the backend is active or starting.
	messagePerson                                 // messageComposer, ahead of the queue when it opens a switched session.
	messageAtRest                                 // Refuse when the backend is active or starting.
	messageFlush                                  // Dispatch an accepted queue item.
	messageFlushFallback                          // Provider refused steer: start a fresh turn.
)

type userMessagePersistence uint8

const (
	messagePersist userMessagePersistence = iota
	messagePersistQuiet
	messageDeferUntilEcho
)

// Placement is a dispatch decision, not an execution state. Display position
// and the response's logical turn differ for Claude input consumed mid-turn.
// Provider confirmation remains responsible for the consumption boundary.
type userMessagePlacement struct {
	displayTurn  int
	responseTurn int
	persistence  userMessagePersistence
	queue        bool
	// joinsActiveTurn is a flush delivered while a turn runs: Codex steers it
	// into that turn and Claude takes it in at its next model call.
	joinsActiveTurn bool
	// aheadOfQueue is a person's message that opens the session a switch
	// started while queued messages wait: it goes first, and they follow
	// once its session is up (startSessionNowHolding's flush).
	aheadOfQueue bool
	// liveStart is the start of the live session, read with the next
	// turn's index; the zero value for a thread that never switched, and
	// for a placement that joins the active turn, which opens no turn of
	// the session.
	liveStart store.SessionStart
}

// errThreadWorking refuses a send admitted only at rest.
var errThreadWorking = errors.New("thread is working: a message sent now would queue behind that work, and the turn it runs in could not be named; wait for the thread to rest, or send without waiting")

// resolveUserMessagePlacement is the sole App-side owner of turn placement.
// Call under the thread action lock; provider events can still complete a turn
// concurrently, so a rejected steer must explicitly resolve a fresh fallback.
func (a *App) resolveUserMessagePlacement(thread store.Thread, intent userMessageIntent) (userMessagePlacement, error) {
	var active store.Turn
	var found bool
	composer := intent == messageComposer || intent == messagePerson || intent == messageAtRest
	if composer || intent == messageFlush {
		var err error
		active, found, err = a.store.GetActiveTurn(thread.ID)
		if err != nil {
			return userMessagePlacement{}, fmt.Errorf("inspect active turn: %w", err)
		}
	}
	if composer && !found {
		var err error
		found, err = a.userMessageAwaitingStart(thread.ID)
		if err != nil {
			return userMessagePlacement{}, err
		}
	}
	if composer && !found && a.hasUndispatchedFlushItems(thread.ID) {
		// An earlier message still queued goes first: a direct send would
		// reach the provider ahead of it. The person's message that opens
		// the session a switch started goes ahead instead: the person
		// started that session for it, and the opening rides with it.
		if intent == messagePerson {
			opens, next, liveStart, err := a.opensSwitchedSession(thread.ID)
			if err != nil {
				return userMessagePlacement{}, err
			}
			if opens {
				return userMessagePlacement{displayTurn: next, responseTurn: next, liveStart: liveStart, aheadOfQueue: true}, nil
			}
		}
		found = true
	}
	if composer && found {
		if intent == messageAtRest {
			return userMessagePlacement{}, errThreadWorking
		}
		return userMessagePlacement{queue: true}, nil
	}
	if intent == messageFlush && found && provider.CapabilitiesForProvider(thread.Provider).SteersActiveTurn {
		return userMessagePlacement{displayTurn: active.TurnIndex, responseTurn: active.TurnIndex, persistence: messageDeferUntilEcho, joinsActiveTurn: true}, nil
	}
	next, liveStart, err := a.nextSendTurnIndex(thread.ID)
	if err != nil {
		return userMessagePlacement{}, err
	}
	placement := userMessagePlacement{displayTurn: next, responseTurn: next, liveStart: liveStart}
	if intent == messageFlush || intent == messageFlushFallback {
		placement.persistence = messageDeferUntilEcho
		if intent == messageFlush && found {
			placement.displayTurn = active.TurnIndex
			placement.persistence = messagePersistQuiet
			placement.joinsActiveTurn = true
		}
	}
	return placement, nil
}

// hasUndispatchedFlushItems reports whether a queued message of the thread
// has not been written to its provider yet: in triage's queue or claim, or in
// the dispatch worker. Triage is read first, as pendingFlushWorkCount does, so
// a batch moving to the worker between the reads is counted.
func (a *App) hasUndispatchedFlushItems(threadID string) bool {
	if a.triageRouter() != nil && a.triageRouter().QueuedFlushItemCount(threadID) > 0 {
		return true
	}
	return a.flushDispatchItemCount(threadID) > 0
}

func (a *App) userMessageAwaitingStart(threadID string) (bool, error) {
	if a.triageRouter() == nil {
		return false, nil
	}
	index, pending := a.triageRouter().MaxPendingSendTurnIndex(threadID)
	if !pending {
		return false, nil
	}
	turn, found, err := a.store.GetTurnByThreadIndex(threadID, index)
	if err != nil {
		return false, fmt.Errorf("inspect pending turn: %w", err)
	}
	// Correlation survives completion for late echoes. It is not activity.
	return !found || turn.CompletedAt == nil, nil
}

// nextSendTurnIndex is the turn a send that opens one takes, and the start
// of the live session, which the same read finds (sessionOpeningBlock).
func (a *App) nextSendTurnIndex(threadID string) (next int, liveStart store.SessionStart, err error) {
	next, liveStart, err = a.store.NextTurn(threadID)
	if err != nil {
		return 0, store.SessionStart{}, err
	}
	if a.triageRouter() != nil {
		if pending, ok := a.triageRouter().MaxPendingSendTurnIndex(threadID); ok && pending >= next {
			next = pending + 1
		}
	}
	return next, liveStart, nil
}

// Client identities do not encode placement: a turn/steer → turn/start race
// changes coordinates, never the accepted message or provider correlation ID.
// Hash arbitrary client input to preserve the reserved ID grammar. Empty IDs
// retain internal allocation.
func (a *App) userMessageItemID(threadID, sendID string, turnIndex int, intent userMessageIntent) (string, error) {
	scope := ""
	switch intent {
	case messageFlush, messageFlushFallback:
		scope = "flush"
	case messageDirect, messageComposer, messagePerson, messageAtRest:
	}
	if sendID != "" {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(sendID)).String()
		if scope != "" {
			return "user:" + scope + ":" + id, nil
		}
		return "user:" + id, nil
	}
	if scope == "flush" {
		return a.nextFlushUserItemID(threadID, turnIndex)
	}
	return fmt.Sprintf("user:%d", turnIndex), nil
}
