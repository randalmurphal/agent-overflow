package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/sessionswitch"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"

	"github.com/google/uuid"
)

// Sessions in sequence (docs/specs/thread-sessions.md): a thread whose turn
// has ended closes its live provider session and starts the next one, on
// the provider and model the person picked, in the same thread. Everything
// that belongs to the thread stays: the queue, loops and watches,
// reminders, workers and requests. The next session's first message opens
// with a block built from the boundary row the switch stored
// (sessionOpeningBlock).

// nextThreadSession is the session a switch starts: a provider and model,
// resolved the way the composer's model picker resolves one
// (threadapp.ModelSettingsForSwitch), and the person's consent to kill the thread's running background work.
type nextThreadSession struct {
	Provider                   string
	Model                      string
	KillRunningBackgroundTasks bool
}

// sendSwitch is what the send that runs a switch brings to it
// (startStagedSession); a switch no send runs has none. The session the
// switch starts is the staged one; nextThreadSession's provider and model
// are not read.
type sendSwitch struct {
	// staged is the next session the thread's draft staged
	// (store.ThreadDraft.NextSession). The switch refuses before any effect
	// when the draft no longer stages it, and its commit takes it from the
	// draft (store.SessionBoundary.TakeStagedDraft).
	staged sessionswitch.Choice
}

// errSwitchRefused wraps every refusal of a switch that changed nothing.
var errSwitchRefused = errors.New("start a new session")

// startNextThreadSession ends threadID's live provider session and makes
// next its session, in the same thread. Nothing a person or another thread
// can see changes until every check and every read that can fail has
// passed, apart from the cost figure the final cost read stores and
// announces; after the first step that cannot be undone, each step either
// cannot fail or leaves the thread sendable with its queue moving. The
// thread action lock is held throughout.
//
// Checks and reads, which change nothing but the stored cost figure (6):
//  1. Admission (admitSessionSwitch) and autonomy, against the thread's
//     runtime mode, which the switch does not change.
//  2. The turn has ended (requireTurnEndedForSwitch), and running background
//     work has the person's consent to be killed.
//  3. The store's refusals (store.CheckStartNextSession), which the commit
//     checks again.
//  4. The requests the session read and did not answer, which settle in
//     the commit (readRequestsToSettle).
//  5. The facts (readSwitchFacts), with the one-time facts of an opening no
//     kept turn took (Facts.Carry).
//  6. A Codex session's final cost read (SettleThreadCost), which stores
//     and emits the figure; a failed read refuses. Its slot is the
//     switch's until it returns. Released, it polls again if the switch
//     fenced a poll or a turn settled meanwhile: on the session after a
//     switch that did not close it, and nothing after one that did.
//  7. The thread mutation lock, held through the commit, and autonomy again
//     against the runtime mode read under it, before step 8: a Claude or
//     Antigravity permission report changes the mode under that lock
//     alone. The final cost read of step 6 comes before it. A switch a
//     draft staged checks the staged session again under it, since
//     staging takes that lock.
//
// Effects:
//  8. A Codex session's background terminals are cleaned while it is
//     live. A failure refuses with the session live: Codex reports each
//     terminal the clean killed complete, which removes its tracker
//     (observeCodexUnifiedExecComplete), and the rest keep running and
//     tracked. Codex terminals have no persisted rows to mark.
//  9. The session ends, keeping the thread's queue (keepQueue); its
//     process close ends Claude's background work. From here every exit
//     of a switch no send runs sends the queue on: to the next session, or
//     after a failed commit to the old one, which its next start resumes.
//     A send's switch leaves it for the send's session start. The background rows
//     still marked running are marked ended; a failure is reported in the
//     thread.
//  10. Under the settle locks of the requests of step 4, one transaction
//     closes the session, settles those requests still running, and
//     writes the boundary row with the facts, which list as settled only
//     the requests it settled, and the next session's settings
//     (store.StartNextSession). A failure returns with the thread on its
//     old session and no process, its requests unsettled.
//  11. The callers of the settled requests are told.
//
// The session ends before the commit so that no frame of it can file into
// the next session's turns. The next session starts with the thread's
// next send or queued message.
func (a *App) startNextThreadSession(ctx context.Context, threadID string, next nextThreadSession) (store.Thread, error) {
	if err := a.requireAutonomyForThread(ctx, threadID, ""); err != nil {
		return store.Thread{}, err
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	settings, err := a.threadApplication().ModelSettingsForSwitch(next.Provider, next.Model)
	if err != nil {
		return store.Thread{}, err
	}
	if err := a.admitSessionSwitch(thread, settings); err != nil {
		return store.Thread{}, err
	}
	endWork, err := a.workAdmission.begin(ctx)
	if err != nil {
		return store.Thread{}, err
	}
	defer endWork()

	unlock, err := a.threadLocks().LockCtx(ctx, threadID)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	return a.startNextThreadSessionLocked(ctx, threadID, next, nil)
}

// startNextThreadSessionLocked is startNextThreadSession from the thread
// action lock on: a send runs it inside its own critical section
// (startStagedSession). The caller holds that lock and work admission.
func (a *App) startNextThreadSessionLocked(ctx context.Context, threadID string, next nextThreadSession, send *sendSwitch) (store.Thread, error) {
	var staged sessionswitch.Choice
	if send != nil {
		// The session a send's switch starts is the one its draft staged:
		// the settings resolve from the choice the store checks and takes.
		staged = send.staged
		next.Provider, next.Model = staged.Provider, staged.Model
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	settings, err := a.threadApplication().ModelSettingsForSwitch(next.Provider, next.Model)
	if err != nil {
		return store.Thread{}, err
	}
	if err := a.admitSessionSwitch(thread, settings); err != nil {
		return store.Thread{}, err
	}
	if err := a.requireTurnEndedForSwitch(threadID); err != nil {
		return store.Thread{}, err
	}
	live, err := a.store.LiveSession(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	running, err := a.countRunningBackgroundTasks(threadID)
	if err != nil {
		return store.Thread{}, fmt.Errorf("%w: check background tasks: %w", errSwitchRefused, err)
	}
	if running > 0 && !next.KillRunningBackgroundTasks {
		return store.Thread{}, fmt.Errorf("%w: running background tasks must be killed first", errSwitchRefused)
	}
	if err := a.store.CheckStartNextSession(live, settings, staged); err != nil {
		return store.Thread{}, fmt.Errorf("%w: %w", errSwitchRefused, err)
	}
	toSettle, err := a.readRequestsToSettle(threadID)
	if err != nil {
		return store.Thread{}, fmt.Errorf("%w: read the requests the session read: %w", errSwitchRefused, err)
	}
	facts := sessionswitch.Facts{BackgroundEnded: running}
	if err := a.readSwitchFacts(thread, toSettle, &facts); err != nil {
		return store.Thread{}, fmt.Errorf("%w: %w", errSwitchRefused, err)
	}
	untaken, carry, err := a.untakenOpening(threadID, live)
	if err != nil {
		return store.Thread{}, fmt.Errorf("%w: %w", errSwitchRefused, err)
	}
	why := interruptedSettlement(threadtools.Cause{Code: threadtools.CauseSessionEndedUnanswered}, "")
	settles := make([]store.SessionRequestSettle, 0, len(toSettle))
	for _, token := range toSettle {
		settlement := why
		settlement.Agent = a.threadTools().answerAgent(token, threadID)
		settles = append(settles, store.SessionRequestSettle{Token: token, Settlement: settlement})
	}
	// The facts list as settled only the requests the commit settled; one
	// answered meanwhile is not. The one-time facts carried from an opening
	// no turn took were settled by an earlier switch and are added after.
	factsFor := func(settled []string) (json.RawMessage, error) {
		written := facts
		written.SettledUnanswered = slices.DeleteFunc(slices.Clone(facts.SettledUnanswered), func(ask sessionswitch.Ask) bool {
			return !slices.Contains(settled, ask.Token)
		})
		if carry {
			written.Carry(untaken)
		}
		written.Bound()
		return json.Marshal(written)
	}
	sess, hasSession := a.sessionManager().get(threadID)
	if hasSession && sess.Codex != nil {
		release, err := a.codexThreadService().SettleThreadCost(ctx, threadID, sess.Token)
		if err != nil {
			return store.Thread{}, fmt.Errorf("%w: the final cost read: %w", errSwitchRefused, err)
		}
		defer release()
	}
	unlockMutable, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return store.Thread{}, fmt.Errorf("%w: %w", errSwitchRefused, err)
	}
	defer unlockMutable()
	if err := a.requireAutonomyForThread(ctx, threadID, ""); err != nil {
		return store.Thread{}, err
	}
	// The staged session as the draft holds it now: staging takes the
	// mutation lock, so another screen's change or clear lands before this
	// read or after the commit, and refuses here before the first effect.
	if !staged.IsZero() {
		if err := a.store.CheckStartNextSession(live, settings, staged); err != nil {
			return store.Thread{}, fmt.Errorf("%w: %w", errSwitchRefused, err)
		}
	}

	if running > 0 {
		if err := a.cleanRunningBackgroundTasksBeforeProviderRevert(thread, "start a new session"); err != nil {
			return store.Thread{}, err
		}
	}
	// A message the thread had queued goes on whichever way the switch
	// ends: to the next session, or to the old one, which a failed commit
	// left the thread on. A send's committed switch keeps it for the send:
	// the person's message goes first, and the queue follows once its
	// session is up (runSessionStart), or waits for the person's retry if
	// none came up.
	committed := false
	defer func() {
		if (send == nil || !committed) && a.triageRouter() != nil && a.triageRouter().HasQueuedFlushItems(threadID) {
			a.triageRouter().FlushQueuedItems(threadID)
		}
	}()
	if sess, ok := a.sessionManager().take(threadID); ok {
		// The session is out of the manager and its frames are refused,
		// so a close that failed ends the switch no less.
		if err := a.teardownSession(threadID, sess, true, keepQueue); err != nil {
			a.reportSwitchStep(threadID, "end the session", err)
		}
	}
	if running > 0 {
		if err := a.markConfirmedBackgroundTasksInactiveAfterProviderCleanup(threadID, "start a new session"); err != nil {
			a.reportSwitchStep(threadID, "mark the background tasks ended", err)
		}
	}
	// Each settlement is written and its wake decided under the token's
	// settle lock, as every settlement is. Locked in token order; no holder
	// of one settle lock waits for another. Taken after the teardown,
	// whose session end settles under them.
	slices.Sort(toSettle)
	unlocks := make([]func(), 0, len(toSettle))
	for _, token := range toSettle {
		unlocks = append(unlocks, a.threadRequestSettleLock(token))
	}
	_, boundary, settled, err := a.store.StartNextSession(live, settings, store.SessionBoundary{
		ItemID: "session-" + uuid.NewString(), Settle: settles, Facts: factsFor, TakeStagedDraft: staged,
	})
	works := make([]threadSettlementWork, 0, len(settled))
	for _, result := range settled {
		works = append(works, a.settledWork(result, keepScratchThread))
	}
	for _, unlock := range slices.Backward(unlocks) {
		unlock()
	}
	if err != nil {
		return store.Thread{}, fmt.Errorf("start a new session: %w", err)
	}
	committed = true
	// A death of the closed session restores nothing now: its restore
	// waits for the thread action lock, and the queue is the next
	// session's. A failed commit leaves that restore valid.
	if a.triageRouter() != nil {
		a.triageRouter().SessionSwitched(threadID)
	}
	// Together, so a caller with several requests the session read is
	// told once; detached, as the thread's locks are held.
	a.runThreadSettlementWorksDetached(works)
	a.emit(triage.ItemStreamChannel.With(triage.NewItemStreamUpsert(boundary)))
	a.emit(provider.UsageChannel.With(provider.UsageEvent{Action: "reset", ThreadID: threadID}))
	a.announceThread(triage.ThreadActionFull, threadID)
	if !staged.IsZero() {
		a.announceDraftWrite(clientOf(ctx), threadID, time.Now().UnixMilli(), store.DraftWrite{Changed: true})
	}
	return a.store.GetThread(threadID)
}

// reportSwitchStep reports a step of a switch that failed after the
// switch could no longer be refused: in the log and as an error row in the
// thread.
func (a *App) reportSwitchStep(threadID, step string, err error) {
	log.Printf("start a new session of %s: %s: %v", threadID, step, err)
	a.emitErrorToThread(threadID, "Starting a new session: could not "+step+": "+err.Error())
}

// admitSessionSwitch refuses a switch of thread to settings that this piece
// cannot run: Claude terminal mode on either side, a workflow thread, an
// archived one, a thread under an assistant while assistants are off, and
// a thread bound to a dedicated account changing provider.
func (a *App) admitSessionSwitch(thread store.Thread, settings store.ThreadModelSettings) error {
	if !provider.CapabilitiesForProvider(thread.Provider).SwitchesSessions || !provider.CapabilitiesForProvider(settings.Provider).SwitchesSessions {
		return fmt.Errorf("%w: Claude terminal mode cannot switch sessions", errSwitchRefused)
	}
	if thread.Mode == threadmode.ModeWorkflow {
		return fmt.Errorf("%w: a workflow thread's sessions belong to its run", errSwitchRefused)
	}
	if thread.Archived {
		return fmt.Errorf("%w: the thread is archived", errSwitchRefused)
	}
	if err := a.refusePausedAssistantThread(thread.ID); err != nil {
		return err
	}
	if settings.Provider != thread.Provider {
		if _, account, err := a.store.ThreadAccount(thread.ID); err != nil {
			return err
		} else if account != "" {
			return fmt.Errorf("%w: the thread runs on a dedicated account of %s, so its next session stays on %s", errSwitchRefused, thread.Provider, thread.Provider)
		}
	}
	return nil
}

// requireTurnEndedForSwitch refuses a switch while the thread's turn has
// not ended: a turn running, a send awaiting its confirmation, a queued
// batch the dispatcher holds, or a prompt waiting for an answer. Caller
// holds the thread action lock.
func (a *App) requireTurnEndedForSwitch(threadID string) error {
	if _, active, err := a.store.GetActiveTurn(threadID); err != nil {
		return err
	} else if active {
		return fmt.Errorf("%w: a turn is running; wait for it to end", errSwitchRefused)
	}
	if a.triageRouter() == nil {
		return nil
	}
	snapshot := a.triageRouter().LiveStateSnapshotForThread(threadID)
	switch {
	case snapshot.ActiveTurn != nil || snapshot.TurnOwed:
		return fmt.Errorf("%w: a turn is running; wait for it to end", errSwitchRefused)
	case a.triageRouter().HasPendingSendForThread(threadID) || len(snapshot.FlushedItems) > 0 || a.flushDispatchItemCount(threadID) > 0:
		return fmt.Errorf("%w: a message is on its way to the provider; wait for its turn to end", errSwitchRefused)
	case len(snapshot.Interactive.Approvals)+len(snapshot.Interactive.UserInputs) > 0:
		return fmt.Errorf("%w: the session is waiting for an answer", errSwitchRefused)
	}
	return nil
}

// readSwitchFacts reads what the next session is told about the thread's
// work into facts. It only reads. settling names the requests to the
// thread the switch settles unanswered in its commit.
func (a *App) readSwitchFacts(thread store.Thread, settling []string, facts *sessionswitch.Facts) error {
	threadID := thread.ID
	workers, err := a.store.ListSpawnedThreadIDs(threadID)
	if err != nil {
		return fmt.Errorf("read the workers: %w", err)
	}
	for _, id := range workers {
		if len(facts.Workers) == sessionswitch.MaxListed {
			break
		}
		worker, err := a.store.GetThread(id)
		if err != nil {
			return fmt.Errorf("read worker %s: %w", id, err)
		}
		if !worker.Archived {
			facts.Workers = append(facts.Workers, sessionswitch.Thread{ID: id, Title: worker.Title})
		}
	}
	wakes, err := a.store.ListAgentWakes(threadID)
	if err != nil {
		return fmt.Errorf("read the loops and watches: %w", err)
	}
	for _, wake := range wakes[:min(len(wakes), sessionswitch.MaxListed)] {
		facts.Wakes = append(facts.Wakes, sessionswitch.Wake{Label: wake.Label, Kind: wake.Kind})
	}
	made, err := a.store.ListThreadRequestsByCaller(threadID, 2*sessionswitch.MaxListed, 0)
	if err != nil {
		return fmt.Errorf("read the requests the thread made: %w", err)
	}
	for _, request := range made {
		if !slices.Contains([]string{"unconfirmed", "accepted", "running"}, request.State) {
			continue
		}
		if request.Kind == "remind" {
			if len(facts.Reminders) < sessionswitch.MaxListed {
				facts.Reminders = append(facts.Reminders, sessionswitch.Ask{Token: request.Token, DueAt: request.DueAt})
			}
			continue
		}
		if len(facts.Awaiting) == sessionswitch.MaxListed {
			continue
		}
		title := request.TargetThreadTitle
		if title == "" && request.TargetComputerID == "" && request.TargetThreadID != "" {
			target, err := a.store.GetThread(request.TargetThreadID)
			switch {
			case err == nil:
				title = target.Title
			case !errors.Is(err, store.ErrNotFound):
				return fmt.Errorf("read the thread a request went to: %w", err)
			}
		}
		facts.Awaiting = append(facts.Awaiting, sessionswitch.Ask{Token: request.Token, ThreadID: request.TargetThreadID, Title: title})
	}
	receipts, err := a.store.ListThreadRequestReceiptsForThread(threadID)
	if err != nil {
		return fmt.Errorf("read the requests to the thread: %w", err)
	}
	for _, receipt := range receipts {
		ask := sessionswitch.Ask{Token: receipt.Token, ThreadID: receipt.SourceThreadID, Title: receipt.SourceThreadTitle}
		switch {
		case slices.Contains(settling, receipt.Token):
			// All of them: the commit lists those it settled, up to
			// MaxListed (Facts.Bound).
			facts.SettledUnanswered = append(facts.SettledUnanswered, ask)
		case receipt.State == store.ThreadReceiptAccepted || receipt.State == store.ThreadReceiptRunning:
			if len(facts.OpenToYou) < sessionswitch.MaxListed {
				facts.OpenToYou = append(facts.OpenToYou, ask)
			}
		}
	}
	if todo, found, err := a.store.ThreadLiveTodo(threadID); err != nil {
		return fmt.Errorf("read the task list: %w", err)
	} else if found {
		for _, step := range todo.Steps {
			if step.Status != "completed" && len(facts.OpenTasks) < sessionswitch.MaxListed {
				facts.OpenTasks = append(facts.OpenTasks, step.Step)
			}
		}
	}
	if thread.WorkspacePath != "" {
		snapshot, err := a.gitCore().PromptSnapshot(thread.WorkspacePath)
		if err != nil {
			return fmt.Errorf("read the workspace's changes: %w", err)
		}
		facts.Changes = snapshot.ShortStatus
	}
	return nil
}

// sessionOpeningBlock is the opening a send that opens a turn of
// threadID's live session carries ahead of its text: the block of the
// switch that started the session (sessionswitch.Block), built from the
// boundary row it stored, until the opening is taken (openingTaken).
// start is the live session's start, which the send read with its turn
// (store.NextTurn); a thread that never switched reads nothing more.
func (a *App) sessionOpeningBlock(threadID string, start store.SessionStart) (usermessage.SessionOpening, error) {
	if a.openingTaken(threadID, start) {
		return usermessage.SessionOpening{}, nil
	}
	opening, err := a.openingOf(threadID, start.FirstTurn)
	if err != nil {
		return usermessage.SessionOpening{}, err
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return usermessage.SessionOpening{}, fmt.Errorf("the opening block: %w", err)
	}
	opening.ThreadTools = a.threadReadToolsOn(thread)
	return usermessage.SessionOpening{Block: sessionswitch.Block(opening), EndTurn: start.FirstTurn}, nil
}

// openingTaken reports whether the live session that start describes needs
// no opening: a thread that never switched, a session whose opening a
// message took, which its provider accepted (store.MarkSessionOpeningTaken,
// recordOpeningTaken), and one whose opening a registered send carries
// now, which is not yet accepted or refused (triage.OpeningInFlight). A
// refused send leaves the registry without recording anything, so the
// next message carries the opening.
func (a *App) openingTaken(threadID string, start store.SessionStart) bool {
	return start.FirstTurn == 0 || start.OpeningTaken || a.triageRouter().OpeningInFlight(threadID, start.FirstTurn)
}

// recordOpeningTaken records that the provider accepted a message carrying
// the opening of a session (triage.SendDelivery.OpensSession), at the
// first delivery signal, whether or not its turn has opened. A failed
// write is logged; the next message carries the opening again.
func (a *App) recordOpeningTaken(threadID string, delivery triage.SendDelivery) {
	if delivery.OpensSession == 0 {
		return
	}
	if _, err := a.store.MarkSessionOpeningTaken(threadID, delivery.OpensSession, delivery.RowTurn); err != nil {
		log.Printf("thread sessions: %s: the provider accepted the opening in %s, not recorded, so the next message carries it again: %v",
			threadID, delivery.UserItemID, err)
	}
}

// openSessionTurn puts the opening block (sessionOpeningBlock) ahead of
// joined when placement opens a turn: on the wire text and in the row's
// metadata together (usermessage.MergeSessionOpening). A message that
// joins the running turn opens nothing, and a command the provider routes
// goes as typed.
func (a *App) openSessionTurn(thread store.Thread, placement userMessagePlacement, joined *joinedFlushMessage) error {
	if placement.joinsActiveTurn {
		return nil
	}
	opening, err := a.sessionOpeningBlock(thread.ID, placement.liveStart)
	if err != nil || opening.Block == "" || routesToCommand(thread.Provider, joined.providerContent, joined.guardSlashCommand, false) {
		return err
	}
	meta, err := usermessage.MergeSessionOpening(joined.meta, opening)
	if err != nil {
		return fmt.Errorf("record the opening block: %w", err)
	}
	joined.meta = meta
	joined.providerContent = agentmeta.WithAppNote(opening.Block, joined.providerContent)
	return nil
}

// opensSwitchedSession reports whether the next turn of threadID opens the
// session a switch started and its opening is not taken (openingTaken),
// with the turn and the session's start it read. A thread that never
// switched, or whose opening is taken, costs one statement.
func (a *App) opensSwitchedSession(threadID string) (opens bool, next int, start store.SessionStart, err error) {
	if start, err = a.store.LiveSessionStart(threadID); err != nil || a.openingTaken(threadID, start) {
		return false, 0, store.SessionStart{}, err
	}
	if next, start, err = a.nextSendTurnIndex(threadID); err != nil {
		return false, 0, store.SessionStart{}, err
	}
	return !a.openingTaken(threadID, start), next, start, nil
}

// untakenOpening returns the facts of the switch that started live, when
// its opening is not taken (openingTaken): a session that never sent, or
// whose message that took it a revert cut. found is false for a thread
// that never switched and for a session whose opening is taken.
func (a *App) untakenOpening(threadID string, live store.LiveSession) (_ sessionswitch.Facts, found bool, _ error) {
	if a.openingTaken(threadID, live.Start()) {
		return sessionswitch.Facts{}, false, nil
	}
	opening, err := a.openingOf(threadID, live.FirstTurn())
	if err != nil {
		return sessionswitch.Facts{}, false, err
	}
	return opening.Facts, true, nil
}

// openingOf reads the opening of the live session that starts at
// liveFirst from the boundary row of the switch that started it: both
// sides, the last turn before it, and its facts.
func (a *App) openingOf(threadID string, liveFirst int) (sessionswitch.Opening, error) {
	owner, err := a.store.SessionForTurn(threadID, liveFirst-1)
	if err != nil {
		return sessionswitch.Opening{}, fmt.Errorf("the opening block: %w", err)
	}
	closed, ok := owner.Closed()
	if !ok {
		return sessionswitch.Opening{}, fmt.Errorf("the opening block: turn %d of %s is in no closed session", liveFirst-1, threadID)
	}
	row, found, err := a.store.GetThreadItem(threadID, closed.BoundaryItemID)
	if err != nil {
		return sessionswitch.Opening{}, fmt.Errorf("the opening block: read the boundary row: %w", err)
	}
	if !found {
		return sessionswitch.Opening{}, fmt.Errorf("the opening block: the boundary row %s of %s is missing", closed.BoundaryItemID, threadID)
	}
	var meta store.SessionBoundaryMeta
	if err := json.Unmarshal([]byte(row.Meta), &meta); err != nil {
		return sessionswitch.Opening{}, fmt.Errorf("the opening block: decode the boundary row: %w", err)
	}
	raw, err := a.store.GetPayloadData(threadID, row.PayloadID)
	if err != nil {
		return sessionswitch.Opening{}, fmt.Errorf("the opening block: read the facts of the boundary row %s: %w", row.ID, err)
	}
	var facts sessionswitch.Facts
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &facts); err != nil {
			return sessionswitch.Opening{}, fmt.Errorf("the opening block: decode the facts: %w", err)
		}
	}
	// The turn before the boundary turn; after a session that kept no
	// turn of its own, that is the previous boundary turn.
	return sessionswitch.Opening{
		ThreadID: threadID,
		From:     sessionswitch.Side{Provider: meta.From.Provider, Model: meta.From.Model},
		To:       sessionswitch.Side{Provider: meta.To.Provider, Model: meta.To.Model},
		LastTurn: closed.EndTurn - 2,
		Facts:    facts,
	}, nil
}
