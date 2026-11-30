package app

import (
	"fmt"
	"log"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadapp"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/triage"
)

// Claude can change its permission mode without being asked: since 2.1.299
// it leaves auto mode when a model switch lands on a model without auto
// support. The session adopts the reported mode as its base
// (provider/claude/permission_mode.go) and forwards
// EventPermissionModeChanged; this file moves the thread with it, so the
// access picker shows what the session runs and the reconciler does not
// plan a set_permission_mode the CLI would refuse.
//
// Switching back to a model with auto support brings the model's remembered
// Auto back (its chat model profile), never silently: the switch posts the
// matching notice (noticeClaudeAutoRestored).

// runtimeModeLabels names each runtime mode the way the composer's access
// picker does (AccessToggle.svelte), for the notice text.
var runtimeModeLabels = map[provider.RuntimeMode]string{
	provider.RuntimeReadOnly:         "Read-only",
	provider.RuntimeApprovalRequired: "Supervised",
	provider.RuntimeAutoAcceptEdits:  "Auto-accept edits",
	provider.RuntimeAuto:             "Auto",
	provider.RuntimeFullAccess:       "Full access",
}

// followClaudePermissionMode runs off the provider event worker: it waits
// for the per-thread config-apply lock, which a reconcile holds while its
// set_model waits for an ack the read loop delivers behind this event.
// Shutdown joins it (permissionModeFollowWG).
func (a *App) followClaudePermissionMode(threadID, sessionToken string) {
	a.permissionModeFollowWG.Go(func() { a.applyClaudePermissionMode(threadID, sessionToken) })
}

func (a *App) followAgyPermissionMode(threadID, sessionToken string) {
	a.permissionModeFollowWG.Go(func() { a.applyAgyPermissionMode(threadID, sessionToken) })
}

// followAgyProposedPlanMode moves a chat ("Build") Antigravity thread into plan
// mode when the model emits a top-level proposed plan artifact on its own
// (write_file/edit_file with ArtifactMetadata.RequestFeedback=true) without an
// ACP current_mode_update, so the composer mode toggle and subsequent plan
// refinement turns stay aligned with the detected plan.
func (a *App) followAgyProposedPlanMode(threadID, sessionToken string) {
	a.permissionModeFollowWG.Go(func() { a.applyAgyProposedPlanMode(threadID, sessionToken) })
}

func (a *App) applyAgyProposedPlanMode(threadID, sessionToken string) {
	unlockThread, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		log.Printf("thread %s: follow agy proposed plan mode: %v", threadID, err)
		return
	}
	defer unlockThread()
	unlock := a.configApplyLocks().Lock(threadID)
	defer unlock()
	if a.lifeCtx().Err() != nil {
		return
	}
	sess, ok := a.sessionManager().get(threadID)
	if !ok || sess.Token != sessionToken || sess.ACP == nil {
		return
	}
	if !sess.ACP.SupportsInteractionMode(provider.ModePlan) {
		return
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		log.Printf("thread %s: follow agy proposed plan mode: read thread: %v", threadID, err)
		return
	}
	if thread.Mode != threadmode.ModeChat || !thread.HasActionableProposedPlan {
		return
	}
	update, err := a.threadApplication().UpdateMode(threadID, threadmode.ModePlan)
	if err != nil {
		log.Printf("thread %s: follow agy proposed plan mode: %v", threadID, err)
		a.emitErrorToThread(threadID, fmt.Sprintf(
			"Antigravity proposed a plan, but the thread mode could not be updated to plan: %v", err))
		return
	}
	a.emitEvent(eventchan.ThreadModeChanged, ThreadModeChangedEvent{
		ThreadID: threadID, Mode: update.Mode, NeedsReconnect: false,
	})
	a.threadAnnouncer().AnnounceWithin(a.lifeCtx(), a.emitEvent, triage.ThreadActionFull, threadID)
}

// syncSessionLaunchInteractionMode aligns LaunchOptions.Mode with an ACP
// session's live interaction mode after a turn send reconciles chat/plan on the
// wire, so later provider-initiated current_mode_update transitions diff against
// the mode the session actually runs.
func (a *App) syncSessionLaunchInteractionMode(threadID, sessionToken string, mode provider.InteractionMode) {
	if mode == "" {
		return
	}
	unlock := a.configApplyLocks().Lock(threadID)
	defer unlock()
	cur, ok := a.sessionManager().get(threadID)
	if !ok || cur.Token != sessionToken || cur.ACP == nil {
		return
	}
	_, liveIM := cur.ACP.Modes()
	if liveIM != mode {
		return
	}
	if provider.NormalizeInteractionMode(string(cur.LaunchOptions.Mode)) == mode {
		return
	}
	opts := cur.LaunchOptions
	opts.Mode = mode
	a.sessionManager().updateLaunchOpts(threadID, sessionToken, opts)
}

func (a *App) applyAgyPermissionMode(threadID, sessionToken string) {
	unlockThread, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		log.Printf("thread %s: follow agy permission mode: %v", threadID, err)
		return
	}
	defer unlockThread()
	unlock := a.configApplyLocks().Lock(threadID)
	defer unlock()
	if a.lifeCtx().Err() != nil {
		return
	}
	sess, ok := a.sessionManager().get(threadID)
	if !ok || sess.Token != sessionToken || sess.ACP == nil {
		return
	}
	// Read the authoritative runtime and interaction modes from the ACP session
	// under lock rather than trusting event payload ordering across goroutines.
	nextRT, nextIM := sess.ACP.Modes()
	prevRT := provider.NormalizeRuntimeMode(string(sess.LaunchOptions.RuntimeMode))
	prevIM := provider.NormalizeInteractionMode(string(sess.LaunchOptions.Mode))
	if nextRT == "" {
		nextRT = prevRT
	}
	if nextIM == "" {
		nextIM = prevIM
	}
	if nextRT == prevRT && nextIM == prevIM {
		return
	}
	opts := sess.LaunchOptions
	if nextRT != prevRT {
		opts.RuntimeMode = nextRT
		a.sessionManager().updateLaunchOpts(threadID, sessionToken, opts)
		changed, err := a.store.SwapRuntimeMode(threadID, string(prevRT), string(nextRT))
		if err != nil {
			log.Printf("thread %s: follow agy runtime mode %q: %v", threadID, nextRT, err)
			a.emitErrorToThread(threadID, fmt.Sprintf(
				"Antigravity now runs %s, but the thread's access could not be updated: %v", runtimeModeLabels[nextRT], err))
		} else if changed {
			a.emitRuntimeModeChanged(threadID, nextRT)
		}
	}
	if nextIM != prevIM {
		// Re-read the thread's stored mode under lock so a concurrent user mode
		// selection is not overwritten by an asynchronous provider notification,
		// and only update LaunchOptions.Mode after UpdateMode accepts the mode.
		thread, getErr := a.store.GetThread(threadID)
		if getErr != nil {
			log.Printf("thread %s: follow agy interaction mode %q: read thread: %v", threadID, nextIM, getErr)
			a.emitErrorToThread(threadID, fmt.Sprintf(
				"Antigravity switched to %s mode, but the thread could not be updated: %v", nextIM, getErr))
			return
		}
		if !threadmode.IsPostCreationMode(thread.Mode) {
			return
		}
		threadMode := provider.NormalizeInteractionMode(thread.Mode)
		if threadMode != prevIM && threadMode != nextIM {
			log.Printf("thread %s: agy moved to %q on its own; thread mode changed meanwhile to %q and stays", threadID, nextIM, thread.Mode)
			return
		}
		if threadMode == nextIM {
			opts.Mode = nextIM
			a.sessionManager().updateLaunchOpts(threadID, sessionToken, opts)
			return
		}
		update, err := a.threadApplication().UpdateMode(threadID, string(nextIM))
		if err != nil {
			log.Printf("thread %s: follow agy interaction mode %q: %v", threadID, nextIM, err)
			a.emitErrorToThread(threadID, fmt.Sprintf(
				"Antigravity switched to %s mode, but the thread mode could not be updated: %v", nextIM, err))
			return
		}
		opts.Mode = nextIM
		a.sessionManager().updateLaunchOpts(threadID, sessionToken, opts)
		a.emitEvent(eventchan.ThreadModeChanged, ThreadModeChangedEvent{
			ThreadID: threadID, Mode: update.Mode, NeedsReconnect: false,
		})
		a.threadAnnouncer().AnnounceWithin(a.lifeCtx(), a.emitEvent, triage.ThreadActionFull, threadID)
	}
}

// applyClaudePermissionMode converges the session's launch options and the
// thread row onto the session's current base permission mode. It reads the
// mode from the session rather than the event, so reports applied out of
// order still settle on the newest.
//
// It takes the thread's mutation lock first, as the model switch that
// caused the change does. The switch broadcasts the row it read before this
// change landed; holding the same lock puts this change after that
// broadcast, so a client's access picker ends on the mode the session runs.
func (a *App) applyClaudePermissionMode(threadID, sessionToken string) {
	unlockThread, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		log.Printf("thread %s: follow claude permission mode: %v", threadID, err)
		return
	}
	defer unlockThread()
	unlock := a.configApplyLocks().Lock(threadID)
	defer unlock()
	if a.lifeCtx().Err() != nil {
		return
	}
	sess, ok := a.sessionManager().get(threadID)
	if !ok || sess.Token != sessionToken || sess.Claude == nil {
		return
	}
	cliMode := sess.Claude.BasePermissionMode()
	next, ok := claude.RuntimeModeForPermissionMode(cliMode)
	if !ok {
		log.Printf("thread %s: claude reported permission mode %q, which no runtime mode runs; thread left as is", threadID, cliMode)
		return
	}
	prev := provider.NormalizeRuntimeMode(string(sess.LaunchOptions.RuntimeMode))
	if next == prev {
		return
	}
	if next == provider.RuntimeReadOnly {
		// Read-only also removes tools at spawn, which a mode change on a
		// running process cannot do; claiming it would overstate the session.
		log.Printf("thread %s: claude moved to %q on its own; read-only needs a restart, thread left as is", threadID, cliMode)
		return
	}
	opts := sess.LaunchOptions
	opts.RuntimeMode = next
	a.sessionManager().updateLaunchOpts(threadID, sessionToken, opts)

	changed, err := a.store.SwapRuntimeMode(threadID, string(prev), string(next))
	if err != nil {
		log.Printf("thread %s: follow claude permission mode %q: %v", threadID, cliMode, err)
		a.emitErrorToThread(threadID, fmt.Sprintf(
			"Claude Code now runs %s, but the thread's access could not be updated: %v", runtimeModeLabels[next], err))
		return
	}
	if !changed {
		// The user picked another mode meanwhile; the reconciler applies
		// it against the launch options updated above.
		log.Printf("thread %s: claude moved to %q on its own; the thread's mode changed meanwhile and stays", threadID, cliMode)
		return
	}
	a.emitRuntimeModeChanged(threadID, next)
	notice := fmt.Sprintf("Claude Code turned off %s on %s. This thread's access is now %s.",
		runtimeModeLabels[prev], provider.TrimContextMarker(opts.Model), runtimeModeLabels[next])
	if err := a.emitNoticeToThread(threadID, noticeKindWarning, notice); err != nil {
		log.Printf("thread %s: %v", threadID, err)
	}
}

// noticeClaudeAutoRestored owns the notice for a Claude model switch that
// moved the thread back to Auto from another mode: the new model's
// remembered settings carry Auto. It posts at the switch, when the row and
// the composer's chip turn Auto, whichever way the session takes the new
// config: live, by the restart deferred until the thread is quiet, or at
// the next start. updated is the row after the live reconcile. The one
// exception is a session that took the switch live and did not keep auto:
// the CLI refused it for this model, and that drop posts its own notice.
func (a *App) noticeClaudeAutoRestored(update threadapp.ModelUpdate, updated store.Thread) {
	if updated.Provider != string(provider.Claude) || update.Previous.Model == updated.Model {
		return
	}
	if provider.NormalizeRuntimeMode(update.Previous.RuntimeMode) == provider.RuntimeAuto ||
		provider.NormalizeRuntimeMode(updated.RuntimeMode) != provider.RuntimeAuto {
		return
	}
	if sess, ok := a.sessionManager().get(updated.ID); ok && sess.Claude != nil &&
		provider.NormalizeRuntimeMode(string(sess.LaunchOptions.RuntimeMode)) == provider.RuntimeAuto &&
		sess.Claude.BasePermissionMode() != "auto" {
		return
	}
	notice := fmt.Sprintf("Auto is back on for %s. This thread's access is %s again.",
		provider.TrimContextMarker(updated.Model), runtimeModeLabels[provider.RuntimeAuto])
	if err := a.emitNoticeToThread(updated.ID, noticeKindWarning, notice); err != nil {
		log.Printf("thread %s: %v", updated.ID, err)
	}
}
