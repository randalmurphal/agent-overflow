package app

import (
	"context"
	"fmt"
	"sync"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/transport"
)

// A message placed while a turn runs can join that turn, and it then runs
// with the access the turn started with, whatever the thread's mode says
// now: Codex applies a runtime-mode change at its next turn, and Claude
// defers one it cannot apply live until the thread is quiet. So a caller
// without threads:autonomy is judged on the running turn's access too
// (requireAutonomyForRunningTurn). The app cannot read that access from
// every provider, so when a change takes autonomy away while a turn is in
// flight, the change records the mode that turn keeps (noteAccessNarrowing);
// the record stands until that turn ends.

// narrowedTurn is the turn in flight when a thread's mode lost autonomy, and
// the mode it kept.
type narrowedTurn struct {
	turnIndex int
	mode      provider.RuntimeMode
}

type appTurnAccessState struct {
	mu       sync.Mutex
	narrowed map[string]narrowedTurn
}

// inFlightTurnIndex is the index of the turn a message placed now could
// join: the open turn, or the turn of a prompt written and waiting for its
// row (userMessageAwaitingStart).
func (a *App) inFlightTurnIndex(threadID string) (int, bool, error) {
	active, found, err := a.store.GetActiveTurn(threadID)
	if err != nil {
		return 0, false, err
	}
	if found {
		return active.TurnIndex, true, nil
	}
	if a.triageRouter() == nil {
		return 0, false, nil
	}
	index, pending := a.triageRouter().MaxPendingSendTurnIndex(threadID)
	if !pending {
		return 0, false, nil
	}
	turn, found, err := a.store.GetTurnByThreadIndex(threadID, index)
	if err != nil {
		return 0, false, err
	}
	if found && turn.CompletedAt != nil {
		return 0, false, nil
	}
	return index, true, nil
}

// noteAccessNarrowing records, before a change of threadID's mode from from
// to to is saved, that a turn in flight keeps from when the change takes
// autonomy away.
func (a *App) noteAccessNarrowing(threadID string, from, to provider.RuntimeMode) error {
	if !threadmode.RuntimeNeedsAutonomy(from) || threadmode.RuntimeNeedsAutonomy(to) {
		return nil
	}
	index, inFlight, err := a.inFlightTurnIndex(threadID)
	if err != nil {
		return fmt.Errorf("inspect the turn in flight: %w", err)
	}
	if !inFlight {
		return nil
	}
	a.turnAccess.mu.Lock()
	defer a.turnAccess.mu.Unlock()
	if a.turnAccess.narrowed == nil {
		a.turnAccess.narrowed = make(map[string]narrowedTurn)
	}
	a.turnAccess.narrowed[threadID] = narrowedTurn{turnIndex: index, mode: from}
	return nil
}

// requireAutonomyForRunningTurn refuses a caller without threads:autonomy a
// message that could join a turn whose access needs it: the mode the turn
// kept when the thread's mode narrowed under it, or else the thread's mode.
// A caller with no session principal is not judged.
func (a *App) requireAutonomyForRunningTurn(ctx context.Context, thread store.Thread) error {
	if transport.SessionFromContext(ctx) == "" {
		return nil
	}
	index, inFlight, err := a.inFlightTurnIndex(thread.ID)
	if err != nil {
		return fmt.Errorf("inspect the turn in flight: %w", err)
	}
	if !inFlight {
		return nil
	}
	mode := thread.RuntimeMode
	a.turnAccess.mu.Lock()
	if narrowed, ok := a.turnAccess.narrowed[thread.ID]; ok {
		if narrowed.turnIndex == index {
			mode = string(narrowed.mode)
		} else {
			delete(a.turnAccess.narrowed, thread.ID)
		}
	}
	a.turnAccess.mu.Unlock()
	return a.requireAutonomy(ctx, mode)
}
