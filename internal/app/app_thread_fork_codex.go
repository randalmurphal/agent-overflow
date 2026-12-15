// Codex half of the fork saga (app_thread_fork.go): the `thread/fork`
// cut over a throwaway threadless app-server, anchor resolution to a
// provider turn id, and the in-flight-turn anchor guard.
package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
)

// forkCodexThread creates a new Codex thread that mirrors the source up
// to atTurnIndex (or the tail when atTurnIndex == nil). One
// `thread/fork` with the resolved lastTurnId anchor does the whole cut
// (Codex >= 0.143); the source thread is untouched. Returns "" (no
// error) when the kept prefix has no provider-backed turns at all:
// the fork then starts a fresh provider thread on its first send, the
// same contract as resolveMessageForkResumeState's turn-0 branch.
//
// atTurnIndex == nil mid-turn is the tail fork's mid-turn shape and
// needs no special case: `thread/fork` with no lastTurnId is what codex
// documents for "snapshot as if interrupted" (0.147.0). An ANCHORED
// mid-turn fork must stay strictly below the in-flight turn (codex
// REJECTS a lastTurnId naming an in-progress turn) which both callers'
// cuts already guarantee (ForkThread normalizes such an anchor to a tail
// fork; the message path anchors at `anchor.TurnIndex - 1`). The
// assertion below is what catches a future caller that stops doing it:
// `InsertTurn` stamps provider_turn_id at insert, so an OPEN turn row
// really can carry an anchor codex would refuse, and the failure mode is
// a fork whose provider history disagrees with the items it shows.
//
// lineage is the thread the fork works for (forkOptions.Lineage).
func (a *App) forkCodexThread(ctx context.Context, source store.Thread, live store.LiveSession, home provider.Home, atTurnIndex *int, lineage string) (string, error) {
	const op = "fork codex thread"
	lastTurnID := ""
	if atTurnIndex != nil {
		activeTurn, active, err := a.store.GetActiveTurn(source.ID)
		if err != nil {
			return "", fmt.Errorf("%s: %w", op, err)
		}
		if active && *atTurnIndex >= activeTurn.TurnIndex {
			return "", fmt.Errorf(
				"%s: anchor turn %d is at or above thread %s's in-flight turn %d — codex rejects a lastTurnId naming an in-progress turn; fork at the tail instead",
				op, *atTurnIndex, source.ID, activeTurn.TurnIndex,
			)
		}
		anchor, found, err := a.resolveCodexForkAnchor(ctx, live, *atTurnIndex)
		if err != nil {
			return "", fmt.Errorf("%s: %w", op, err)
		}
		if !found {
			log.Printf("%s: thread %s has no provider-backed turns at or before %d — fork starts a fresh provider thread", op, source.ID, *atTurnIndex)
			return "", nil
		}
		lastTurnID = anchor
	}
	// Required only once a provider fork is actually happening: an
	// anchored fork of a local-only prefix returned fresh above, so
	// reaching here with no thread reference is an inconsistent row
	// (tail fork of a never-connected thread, or provider-backed turns
	// on a thread that lost its ref). A tail fork of a session a switch
	// started that holds no turn forks nothing: it has no provider thread
	// yet, and the fork starts fresh.
	if live.SessionRef() == "" {
		if atTurnIndex == nil {
			fresh, err := a.switchedSessionHoldsNoTurn(live)
			if err != nil {
				return "", fmt.Errorf("%s: %w", op, err)
			}
			if fresh {
				return "", nil
			}
		}
		return "", fmt.Errorf("%s: source thread %q is missing a Codex thread reference", op, source.ID)
	}
	forkedID, err := a.forkCodexThreadAt(ctx, source, live, home, lastTurnID, lineage)
	if err != nil {
		return "", fmt.Errorf("%s: %w", op, err)
	}
	return forkedID, nil
}

// resolveCodexForkAnchor picks the `thread/fork` lastTurnId for a cut
// that keeps turns <= lastKeptTurnIndex: the provider turn id of the
// LATEST provider-backed turn at or before that index. Walking down
// (instead of taking lastKeptTurnIndex verbatim) skips AO turn indexes
// that never became provider turns: failed sends that errored before
// the wire, and any turn whose row predates provider-id stamping.
//
// (found=false, err=nil) means the kept prefix holds no provider-backed
// turns at all; the caller starts a fresh provider thread. That answer
// is only trusted when the ITEMS agree: a prefix that carries
// provider-confirmed user messages but no provider turn ids is a
// legacy-data hole (a fork made before forks carried turn rows), and
// silently discarding its provider history would be worse than failing.
//
// Only live's turns are read: a closed session's turn ids name another
// Codex thread, so a kept prefix with no provider-backed turn of its own
// starts fresh.
func (a *App) resolveCodexForkAnchor(ctx context.Context, live store.LiveSession, lastKeptTurnIndex int) (string, bool, error) {
	return a.threadApplication().ResolveCodexForkAnchor(
		live, lastKeptTurnIndex, func(live store.LiveSession, beforeTurnIndex int) (int, error) {
			return a.knownCodexProviderTurnCountBefore(ctx, live, beforeTurnIndex)
		},
	)
}

// defaultCodexForkTimeout bounds one `thread/fork`: the app-server spawn, its
// initialize, the cut and the anchored cut's tail read. The whole fork runs
// under the SOURCE thread's action lock, so an app-server that accepts the
// connection and never answers would otherwise wedge that thread for as
// long as the process lives. It sits well above a cold spawn and well below
// any wait a person would accept on a thread they can no longer use.
const defaultCodexForkTimeout = 60 * time.Second

// codexForkTimeout is defaultCodexForkTimeout unless a test set
// codexForkTimeoutForTest to drive the timeout path without sleeping.
func (a *App) codexForkTimeout() time.Duration {
	if a.codexForkTimeoutForTest > 0 {
		return a.codexForkTimeoutForTest
	}
	return defaultCodexForkTimeout
}

// forkCodexThreadAt issues `thread/fork` (cut at lastTurnID, or full
// history when "") over a throwaway app-server that loads no thread. Never
// through the source's live session, even when one is running: the cut
// loads the child into the answering process, so a live source would keep
// the child's writer and the child's own first start would be refused
// (codex.ForkThread). The source is read from the thread store, which a
// live source's recorder flushes on every write.
//
// The cut runs to its answer whatever its caller does: Codex cannot delete
// a child over JSON-RPC, so a cut stopped after the child exists would
// leave it with no thread pointing at it.
//
// The child is created with Codex's own memory as its sessions will run
// it, the fork working for lineage: a child created with it off would stay
// out of mining after a start that leaves it on.
func (a *App) forkCodexThreadAt(ctx context.Context, source store.Thread, live store.LiveSession, home provider.Home, lastTurnID, lineage string) (string, error) {
	memoryOff, err := a.lineageOwnMemoryOff(source.Provider, lineage)
	if err != nil {
		return "", err
	}
	cut, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.codexForkTimeout())
	defer cancel()
	return codex.ForkThread(cut, codex.ForkSpec{
		Binary:          a.providerBinaryPath(source.Provider),
		Home:            home,
		WorkDir:         source.WorkspacePath,
		Env:             a.sessionProcessEnv(source.Provider),
		SourceThreadID:  live.SessionRef(),
		LastTurnID:      lastTurnID,
		NativeMemoryOff: memoryOff,
		Reaper:          a.groupReaper("codex fork"),
	})
}

// withCodexThreadSessionPreparedBy runs fn against an app-server connection
// for source: the thread's live session when one is running, otherwise a
// throwaway resume session closed on the way out. The in-place history cut
// (`thread/revert`, app_codex_revert.go) runs here: a live paginated
// rollback stays on its existing session so thread/revert can own
// active-turn shutdown, and the cold path resumes the thread once to cut
// it. The fork cut does not: it must not load its child into a session
// that outlives it (forkCodexThreadAt).
//
// prepare is a hook that runs against the connection BEFORE the thread is
// loaded.
//
// The distinction only exists on the throwaway branch, and it is the whole
// point of the hook: `thread/resume` LOADS the thread, and a loaded thread's
// idle hook drains its provider-side queue. Work that must happen before a
// queued row can dispatch (the rollback's purge of rows the user just removed)
// has to run on this side of the resume, not as fn's first statement. On the
// LIVE branch there is no resume to be ahead of, so prepare simply runs first;
// the thread has been loaded for as long as the session has existed and the
// purge is racing the idle hook either way.
func (a *App) withCodexThreadSessionPreparedBy(
	source store.Thread, live store.LiveSession, home provider.Home, prepare func(*codex.Session), fn func(*codex.Session) error,
) error {
	if activeSession, ok := a.activeCodexSession(source.ID); ok {
		if prepare != nil {
			prepare(activeSession)
		}
		return fn(activeSession)
	}

	// The resume loads the thread with the memory mode it states, as every
	// start of the thread does.
	memoryOff, err := a.lineageOwnMemoryOff(source.Provider, source.ID)
	if err != nil {
		return fmt.Errorf("resume source thread: %w", err)
	}
	// Detached, like the cut or fork it serves: shutdown must not end the
	// app-server under a request it has not answered.
	tempSession, err := codex.NewSession(context.WithoutCancel(a.lifeCtx()), source.ID, codex.Config{
		Binary:         a.providerBinaryPath(source.Provider),
		Home:           home,
		Model:          source.Model,
		WorkDir:        source.WorkspacePath,
		ResumeThreadID: live.SessionRef(),
		BeforeResume:   prepare,
		// Boot-mode overrides only, deliberately no `ao` credential: this is a
		// throwaway app-server used to issue one fork request, not a session an
		// agent takes a turn in.
		Env:             a.sessionProcessEnv(source.Provider),
		EventLogger:     a.logger,
		NativeMemoryOff: memoryOff,
		Reaper:          a.groupReaper("codex fork session"),
	}, func(provider.ProviderEvent) {})
	if err != nil {
		return fmt.Errorf("resume source thread: %w", err)
	}
	// The fork request has already settled when the throwaway session
	// closes, so a close failure is logged rather than reported as the
	// fork's outcome.
	defer func() {
		if err := tempSession.Close(); err != nil {
			log.Printf("app: close codex fork session for thread %s: %v", source.ID, err)
		}
	}()

	return fn(tempSession)
}

func (a *App) activeCodexSession(threadID string) (*codex.Session, bool) {
	sess, ok := a.sessionManager().get(threadID)
	if !ok || sess.Codex == nil {
		return nil, false
	}
	return sess.Codex, true
}
