package app

import "log"

// settlePriorInstance settles what the previous app instance left in
// flight, one boot phase per sweep. It runs before any provider session
// can spawn, so everything a sweep finds is the previous instance's. A
// sweep that fails is reported on its phase (bootPhaseFailed), which every
// client shows, and the boot goes on; the next start runs it again. See
// docs/architecture/turn-lifecycle.md §Crash behavior.
func (a *App) settlePriorInstance() {
	// An in-app session death settles its turn through the synthesized
	// truncated turn-complete. An app crash leaves completed_at NULL, which
	// GetActiveTurn reads as a live turn: revert waits on an interrupt with
	// nothing to interrupt, and the turn's streaming items never settle.
	endPhase := a.bootPhase("app.recover_crashed_turns", "Settling interrupted turns")
	if settled, err := a.triageRouter().RecoverCrashedTurns(); err != nil {
		a.bootPhaseFailed(err)
	} else if settled > 0 {
		log.Printf("app: settled %d crashed in-flight turns as interrupted", settled)
	}
	endPhase()
	// Codex child identities are resumable, but live turns and background
	// PTYs belong to the app-server process. Retiring them keeps the tray
	// from presenting prior-process work as still running.
	endPhase = a.bootPhase("app.recover_codex_background_runtime", "Settling background agents")
	if err := a.recoverCodexBackgroundRuntimeOnStartup(); err != nil {
		a.bootPhaseFailed(err)
	}
	endPhase()
	// Background launches whose Claude session did not survive get a
	// session_died completion; no live agent will ever report them.
	endPhase = a.bootPhase("app.recover_orphaned_background_tasks", "Settling background tasks")
	if recovered, err := a.triageRouter().RecoverOrphanedBackgroundTasks(); err != nil {
		a.bootPhaseFailed(err)
	} else if recovered > 0 {
		log.Printf("app: recovered %d Claude background launches as session_died", recovered)
	}
	endPhase()
	// A worktree setup runs only inside a live process, so a 'running' row
	// is residue over a worktree whose state nobody can vouch for: 'failed',
	// which puts the retry in reach.
	endPhase = a.bootPhase("app.sweep_crashed_worktree_setups", "Settling worktree setups")
	if err := a.sweepCrashedWorktreeSetups(); err != nil {
		a.bootPhaseFailed(err)
	}
	endPhase()
	// A message claims its review drafts before it is delivered: a direct
	// send's row insert settles the claim, a queued message's provider
	// confirmation does. A claim still unsettled belongs to a message no
	// provider received, so its drafts are drafts again.
	endPhase = a.bootPhase("app.release_unsettled_review_claims", "Returning unsent review comments")
	if released, err := a.store.ReleaseUnsettledDiffReviewClaims(); err != nil {
		a.bootPhaseFailed(err)
	} else if released > 0 {
		log.Printf("app: returned %d review comments no message delivered to drafts", released)
	}
	endPhase()
	// A delete that claimed threads and never committed stopped and removed
	// nothing of them, and the process that held the claim is gone: the
	// threads are released before any client or delete can act on them.
	// The deletes that committed are finished later
	// (startPendingThreadDeletes).
	endPhase = a.bootPhase("app.release_undecided_deletes", "Returning threads whose delete never went ahead")
	a.releaseUndecidedDeletes()
	endPhase()
}

// releaseUndecidedDeletes takes back every delete claim no delete committed
// (store.ReleaseUndecidedDeleteClaims).
func (a *App) releaseUndecidedDeletes() {
	if released, err := a.store.ReleaseUndecidedDeleteClaims(); err != nil {
		a.bootPhaseFailed(err)
	} else if released > 0 {
		log.Printf("app: released %d threads a delete claimed and never committed", released)
	}
}
