package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/agenthome"
	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/claude/sessionfork"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
)

// New Thread, Same Assistant (docs/specs/standing-agents.md, "Next thread").
//
// The click opens the assistant's next thread; the person's first send there
// moves the assistant to it. The record moves in one store transaction that
// also moves the loops, watches and every request the old thread made, and
// archives it as a past thread. Then the old thread's session ends, and
// everything the app had queued for it goes back to its owner the way an
// archive gives it back, except that every give-back path asks
// assistantCurrentThread first and sends the message on to the successor
// instead of disarming or dropping it. The handoff block rides with the
// first message; a session loss's successor, which no person sends in
// first, opens with it as a queued message.

// StartNextAssistantThread opens the assistant's next thread and returns it:
// a new thread in its home on a new thread's defaults, or the one it opened
// before and the person has not sent in yet, reopened when the person
// archived it. The assistant stays on
// threadID until the person's first send in the next thread hands it off
// (handOffToNextThread), so nothing else reaches the next thread before the
// person has picked its model. Refused for a thread that is not an
// assistant's current thread on this computer and for an archived one.
//
//ao:scope threads:autonomy
func (a *App) StartNextAssistantThread(ctx context.Context, threadID string) (store.Thread, error) {
	if err := a.refuseAssistantsOff(); err != nil {
		return store.Thread{}, err
	}
	agent, found, err := a.store.GetStandingAgent(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	if !found {
		return store.Thread{}, errNotAssistantThread
	}
	old, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, fmt.Errorf("read the assistant's thread: %w", err)
	}
	if old.Archived {
		return store.Thread{}, store.ErrAssistantArchived
	}
	if next, err := a.store.AssistantNextThread(threadID); err != nil {
		return store.Thread{}, err
	} else if next != "" {
		// One the person archived opens again, with what its composer held.
		row, err := a.store.GetThread(next)
		if err != nil || !row.Archived {
			return row, err
		}
		return a.UnarchiveThread(next)
	}
	endWork, err := a.workAdmission.begin(ctx)
	if err != nil {
		return store.Thread{}, err
	}
	defer endWork()
	// Where an assistant's thread lives: outside every project, in the home.
	created, err := a.createThreadRow(ctx, CreateThreadOptions{Title: old.Title, Mode: string(threadmode.ModeChat), home: agent.Home}, false)
	if err != nil {
		return store.Thread{}, fmt.Errorf("create the assistant's next thread: %w", err)
	}
	next, set, err := a.store.SetAssistantNextThread(threadID, created.ID)
	if err != nil || !set {
		// Refused, or another click recorded its own first: this one goes.
		if deleteErr := a.deleteThread(created.ID); deleteErr != nil {
			log.Printf("assistants: delete the next thread %s that was not recorded: %v", created.ID, deleteErr)
		}
		if err != nil {
			return store.Thread{}, err
		}
		return a.store.GetThread(next)
	}
	a.announceThread(triage.ThreadActionListed, next)
	return a.store.GetThread(next)
}

// errAssistantSessionGone is a start of an assistant's current thread whose
// provider session the provider itself cleaned up: Claude's transcript file
// is gone, or Codex refuses thread/resume with no rollout. The start fails
// with it and the assistant continues in a new thread
// (recoverAssistantSessionLoss).
var errAssistantSessionGone = errors.New("the provider no longer has this assistant's session, so the assistant continues in a new thread")

// assistantSessionGoneMessage is what a person whose send found the session
// gone is told.
const assistantSessionGoneMessage = "The provider cleaned up this assistant's session. It continues in a new thread, and your message is waiting in that thread's composer."

// requireAssistantSession refuses a resume of an assistant's current thread
// whose transcript its provider says is gone, before the start tears
// anything down. A provider with no transcript to look for
// (provider.NoResumeTranscript) refuses the resume itself
// (startSessionNow). A check that cannot tell lets the start go on, and the
// provider's own refusal decides.
func (a *App) requireAssistantSession(t store.Thread, home provider.Home, opts provider.SessionOptions) error {
	if opts.Resume == "" || opts.ForkSession || t.AgentID == "" {
		return nil
	}
	switch provider.CapabilitiesForProvider(t.Provider).ResumeTranscript {
	case provider.NoResumeTranscript:
		return nil
	case provider.ClaudeProjectsTranscript:
		projectsDir, err := home.ClaudeProjectsDir()
		if err != nil {
			log.Printf("assistants: check the transcript of %s: %v", t.ID, err)
			return nil
		}
		gone, err := sessionfork.ResumeTranscriptGone(projectsDir, opts.Resume, opts.WorkDir)
		if err != nil {
			log.Printf("assistants: check the transcript of %s: %v", t.ID, err)
			return nil
		}
		if gone {
			return errors.Join(errAssistantSessionGone, sessionfork.ErrSessionFileNotFound)
		}
		return nil
	default:
		return fmt.Errorf("check the session of %s: provider %s keeps its transcript where the app cannot look", t.ID, t.Provider)
	}
}

// recoverAssistantSessionLoss runs New Thread, Same Assistant for an
// assistant whose session the provider cleaned up, off the start that found
// it (which holds the thread's action lock), unless a handoff of the
// assistant already runs, which takes the person's sends the same way. The
// new thread's opening block says why. A handoff that fails, or never starts
// because the app is stopping, puts every message a send left for it back
// in the old thread's composer.
func (a *App) recoverAssistantSessionLoss(threadID string) {
	agent, found, err := a.store.GetStandingAgent(threadID)
	if err != nil {
		log.Printf("assistants: %s lost its provider session; read its assistant: %v", threadID, err)
		return
	}
	if !found || !a.assistantHandOffs.begin(agent.ID, threadID) {
		return
	}
	started := a.goAgentNoticeWork(threadID, func() {
		if a.sessionLossHandOffForTest != nil {
			a.sessionLossHandOffForTest(threadID)
		}
		successor, err := a.nextAssistantThread(a.lifeCtx(), threadID)
		switch {
		case successor.ID == "":
			log.Printf("assistants: %s lost its provider session and could not move to a new thread: %v", threadID, err)
			a.emitErrorToThread(threadID, "The provider cleaned up this assistant's session, and moving it to a new thread failed: "+err.Error()+". Use New Thread, Same Assistant to try again.")
		case err != nil:
			log.Printf("assistants: %s lost its provider session and continues in %s: %v", threadID, successor.ID, err)
		default:
			log.Printf("assistants: %s lost its provider session; it continues in %s", threadID, successor.ID)
		}
		a.endAssistantHandOff(agent.ID, threadID)
	})
	if !started {
		a.endAssistantHandOff(agent.ID, threadID)
	}
}

// nextAssistantThread is the session loss's New Thread, Same Assistant: a
// successor on the old thread's settings, made and handed off to at once,
// with the block queued as its opening message, which says the provider
// cleaned up the previous thread's session.
func (a *App) nextAssistantThread(ctx context.Context, threadID string) (store.Thread, error) {
	if err := a.refuseAssistantsOff(); err != nil {
		return store.Thread{}, err
	}
	agent, found, err := a.store.GetStandingAgent(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	if !found {
		return store.Thread{}, errNotAssistantThread
	}
	old, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, fmt.Errorf("read the assistant's thread: %w", err)
	}
	if err := a.store.CheckThreadTransferAccess(threadID); err != nil {
		return store.Thread{}, err
	}
	// The successor lives where an assistant's thread does: outside every
	// project, in the home. The handoff's transaction refuses an archived
	// assistant and replaces this title and these settings with the old
	// thread's as they stand then, so a rename or a settings change made
	// meanwhile is kept.
	standardPercent, extendedPercent := old.AutoCompactStandardPercent, old.AutoCompactExtendedPercent
	opts := CreateThreadOptions{
		Title:                      old.Title,
		Provider:                   old.Provider,
		Model:                      old.Model,
		Mode:                       string(threadmode.ModeChat),
		ReasoningEffort:            old.ReasoningEffort,
		FastMode:                   &old.FastMode,
		ContextWindow:              old.ContextWindow,
		AutoCompactStandardPercent: &standardPercent,
		AutoCompactExtendedPercent: &extendedPercent,
		RuntimeMode:                old.RuntimeMode,
		home:                       agent.Home,
	}
	endWork, err := a.workAdmission.begin(ctx)
	if err != nil {
		return store.Thread{}, err
	}
	defer endWork()
	successor, err := a.createThreadRow(ctx, opts, false)
	if err != nil {
		return store.Thread{}, fmt.Errorf("create the assistant's next thread: %w", err)
	}
	if a.handOffSuccessorMadeForTest != nil {
		a.handOffSuccessorMadeForTest(threadID, successor.ID)
	}
	moved, err := a.handOffTo(threadID, successor.ID, true)
	if err != nil {
		if deleteErr := a.deleteThread(successor.ID); deleteErr != nil {
			log.Printf("assistants: delete the next thread %s of a handoff that failed: %v", successor.ID, deleteErr)
		}
		return store.Thread{}, err
	}
	if moved.readErr != nil {
		return moved.successor, moved.readErr
	}
	block := moved.block(a, true)
	if err := a.queueAssistantMessage(moved.successor.ID, assistantSendID(string(agentmeta.ReportHandOff), threadID), moved.successor.Title, agenthome.HandOffMessage(block)); err != nil {
		return moved.successor, fmt.Errorf("the assistant moved to its new thread, but its opening block could not be queued: %w", err)
	}
	log.Printf("assistants: %s moved from thread %s to %s", agent.ID, threadID, moved.successor.ID)
	return moved.successor, nil
}

// handedOff is what handOffTo did.
type handedOff struct {
	oldThreadID string
	handOff     store.AssistantHandOff
	interrupted []string
	carried     int
	// successor is the successor as it stands after the handoff; readErr
	// is a failure to read it back, after the handoff committed.
	successor store.Thread
	readErr   error
}

// block is what the successor's opening block says of the handoff.
func (h handedOff) block(a *App, sessionLost bool) agenthome.HandOff {
	return agenthome.HandOff{
		Name:             h.successor.Title,
		PreviousThreadID: h.oldThreadID,
		MovedWakes:       len(h.handOff.MovedWakeIDs),
		MovedRequests:    h.handOff.MovedRequests,
		Interrupted:      a.interruptedByHandOff(h.interrupted),
		SessionLost:      sessionLost,
		Carried:          h.carried,
	}
}

// handOffTo moves the assistant on oldThreadID to successorID, which the
// caller made: the store handoff, the old thread's session, what was queued
// for it, and the frames that move the panes. moveComposer moves the old
// composer under the same locks; the next thread's handoff moves it once the
// person's message has taken the next thread's draft
// (finishNextThreadHandOff).
func (a *App) handOffTo(oldThreadID, successorID string, moveComposer bool) (handedOff, error) {
	handOff, interrupted, carried, err := a.handOffAssistantLocked(oldThreadID, successorID, moveComposer)
	if err != nil {
		return handedOff{}, err
	}
	if a.handOffCommittedForTest != nil {
		a.handOffCommittedForTest(oldThreadID, successorID)
	}
	a.continueAfterHandOff(oldThreadID, successorID, handOff)
	moved := handedOff{oldThreadID: oldThreadID, handOff: handOff, interrupted: interrupted, carried: carried}
	if moved.successor, err = a.store.GetThread(successorID); err != nil {
		moved.successor = store.Thread{ID: successorID}
		moved.readErr = fmt.Errorf("the assistant moved to its new thread, which could not be read back: %w", err)
	}
	// The successor takes the agent row's place before the old row leaves
	// the list as an archive does, so a client moves the panes that showed
	// the old thread to it instead of closing them; the workers now nest
	// under it.
	a.announceThread(triage.ThreadActionListed, successorID)
	a.threadAnnouncer().AnnounceHandOff(a.emitEvent, oldThreadID, successorID)
	a.broadcastSpawnedThreadRows(successorID)
	return moved, nil
}

// nextThreadHandOff is a handoff to an assistant's next thread that the
// person's first send there ran, open until finishNextThreadHandOff.
type nextThreadHandOff struct {
	agentID, oldThreadID, threadID string
	// block is the handoff block (agenthome.HandOffMessage) that tells the
	// assistant it moved, which the person's first message carries.
	block string
}

// handOffToNextThread hands the assistant whose next thread threadID is
// off to it from its current thread, for the person's first send there;
// nil for a thread that is no assistant's next thread. The caller is the
// send that admitted the message, holding the thread's action lock and not
// its mutation lock (registerQueueItem takes it for what moves here). That
// message carries the handoff block. The handoff runs while the assistant's other handoffs wait
// (assistant_handoff_running refuses the send meanwhile), and stays open
// until finishNextThreadHandOff. It needs threads:autonomy, as
// StartNextAssistantThread does.
func (a *App) handOffToNextThread(ctx context.Context, threadID string) (*nextThreadHandOff, error) {
	agent, found, err := a.store.AssistantOfNextThread(threadID)
	if err != nil || !found {
		return nil, err
	}
	if err := a.refuseAssistantsOff(); err != nil {
		return nil, err
	}
	if err := a.requireScope(ctx, transport.ScopeThreadsAutonomy, "move the assistant to this thread"); err != nil {
		return nil, err
	}
	oldThreadID := agent.ThreadID
	if !a.assistantHandOffs.begin(agent.ID, oldThreadID) {
		return nil, errorsx.Public(transport.ErrCodeAssistantHandOffRunning, "This assistant is moving to a new thread. Send again in a moment.", nil)
	}
	open := false
	defer func() {
		if !open {
			a.endAssistantHandOff(agent.ID, oldThreadID)
		}
	}()
	if err := a.store.CheckThreadTransferAccess(oldThreadID); err != nil {
		return nil, err
	}
	endWork, err := a.workAdmission.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer endWork()
	if a.handOffSuccessorMadeForTest != nil {
		a.handOffSuccessorMadeForTest(oldThreadID, threadID)
	}
	moved, err := a.handOffTo(oldThreadID, threadID, false)
	if err != nil {
		return nil, err
	}
	if moved.readErr != nil {
		log.Printf("assistants: %v", moved.readErr)
	}
	open = true
	log.Printf("assistants: %s moved from thread %s to its next thread %s", agent.ID, oldThreadID, threadID)
	return &nextThreadHandOff{
		agentID: agent.ID, oldThreadID: oldThreadID, threadID: threadID,
		block: agenthome.HandOffMessage(moved.block(a, false)),
	}, nil
}

// routesToCommand reports whether a provider takes a user message with
// this text as a command instead of passing it to the model, so nothing may
// come before its first word: Claude's and claude-tui's command router for
// an unguarded command-shaped first word, and a Codex /review, which sends
// no text.
func routesToCommand(providerName, content string, guarded, codexReview bool) bool {
	switch providerName {
	case string(provider.Claude):
		return claude.RoutesToCommand(content, guarded)
	case string(provider.ClaudeTUI):
		// The TUI's own command handling takes the first word as typed.
		return claude.RoutesToCommand(content, false)
	case string(provider.Codex):
		return codexReview
	}
	return false
}

// finishNextThreadHandOff ends the handoff the person's first send in the
// next thread ran: what waits in the old thread's composer moves into the
// next thread's, which the send has taken.
func (a *App) finishNextThreadHandOff(h *nextThreadHandOff) {
	a.moveComposerAfterHandOff(h.oldThreadID, h.threadID)
	a.endAssistantHandOff(h.agentID, h.oldThreadID)
}

// moveComposerAfterHandOff moves the old thread's composer into the
// successor's under the locks the handoff's own move holds, and the
// successor's mutation lock, which its draft saves take: the person can
// type there already, and the move reads its draft before it writes it.
func (a *App) moveComposerAfterHandOff(oldThreadID, successorID string) {
	unlock := a.threadLocks().Lock(oldThreadID)
	defer unlock()
	refused := func(err error) {
		log.Printf("assistants: move the composer of %s into %s: %v", oldThreadID, successorID, err)
		a.emitErrorToThread(successorID, "Unsent text in the previous thread's composer could not be moved here, and is still there: "+err.Error())
	}
	unlockMutable, err := a.threadApplication().LockMutable(a.lifeCtx(), oldThreadID)
	if err != nil {
		refused(err)
		return
	}
	defer unlockMutable()
	unlockSuccessor, err := a.threadApplication().LockMutable(a.lifeCtx(), successorID)
	if err != nil {
		refused(err)
		return
	}
	defer unlockSuccessor()
	a.moveComposerAcrossHandOffLocked(oldThreadID, successorID)
}

// handOffAssistantLocked runs the store handoff, moves the composer when
// moveComposer is set, and ends the old thread's session under its action
// lock, as an archive does. The requests the old thread had read and not
// answered settle first, saying where the assistant went; it returns their
// tokens, and how many carried messages the composer move took.
func (a *App) handOffAssistantLocked(oldThreadID, newThreadID string, moveComposer bool) (store.AssistantHandOff, []string, int, error) {
	unlock := a.threadLocks().Lock(oldThreadID)
	defer unlock()
	unlockMutable, err := a.threadApplication().LockMutable(a.lifeCtx(), oldThreadID)
	if err != nil {
		return store.AssistantHandOff{}, nil, 0, err
	}
	handOff, err := a.store.HandOffAssistant(oldThreadID, newThreadID, time.Now().UnixMilli())
	if err != nil {
		unlockMutable()
		return store.AssistantHandOff{}, nil, 0, err
	}
	carried := 0
	if moveComposer {
		carried = a.moveComposerAcrossHandOffLocked(oldThreadID, newThreadID)
	}
	unlockMutable()
	interrupted := a.settleReadRequestsForHandOff(oldThreadID)
	if sess, ok := a.sessionManager().take(oldThreadID); ok {
		// The old provider can still hold the person's first message.
		// Recover it before the remaining composer move.
		if err := a.teardownAndCloseSessionRestoringQueue(oldThreadID, sess); err != nil {
			log.Printf("assistants: hand off %s: close its provider session: %v", oldThreadID, err)
		}
	}
	if err := a.closeThreadBrowserPages(oldThreadID); err != nil {
		log.Printf("assistants: hand off %s: close browser pages: %v", oldThreadID, err)
	}
	return handOff, interrupted, carried, nil
}

// settleReadRequestsForHandOff settles the requests addressed to the old
// thread that it had read and not answered: their turn is the one the
// handoff ends. One not read yet is the teardown's to give back, and it goes
// on to the successor's queue.
func (a *App) settleReadRequestsForHandOff(oldThreadID string) []string {
	settled, err := a.settleReadRequests(oldThreadID, interruptedSettlement(threadtools.Cause{Code: threadtools.CauseHandedOff, Arg: oldThreadID}, ""))
	if err != nil {
		log.Printf("assistants: hand off %s: settle the requests it read: %v", oldThreadID, err)
	}
	return settled
}

// settleReadRequests settles, with why, the requests addressed to threadID
// that its session had read and not answered (readRequestsToSettle), and
// returns their tokens. The caller holds the thread action lock and has
// not ended the session. A request whose read or settle fails is left
// running and named in the returned error, after the others settled.
func (a *App) settleReadRequests(oldThreadID string, why store.ThreadRequestSettlement) ([]string, error) {
	tokens, readErr := a.readRequestsToSettle(oldThreadID)
	settled, settleErr := a.settleRequestsRead(tokens, why)
	return settled, errors.Join(readErr, settleErr)
}

// readRequestsToSettle returns the tokens of the requests addressed to
// threadID that its session had read and not answered: a running receipt
// bound to the turn that read it, or one the session took in or that a
// delivery named the turn of. One not read yet stays for the thread's
// next session. It only reads. The caller holds the thread action lock and
// has not ended the session, whose end drops the router's record of what
// it took in. A receipt whose delivery read fails is left out and named in
// the returned error.
func (a *App) readRequestsToSettle(threadID string) ([]string, error) {
	receipts, err := a.store.ListThreadRequestReceiptsForThread(threadID)
	if err != nil {
		return nil, err
	}
	var tokens []string
	var errs []error
	for _, receipt := range receipts {
		if receipt.State != store.ThreadReceiptRunning {
			continue
		}
		if receipt.TurnID == "" && !a.receiptTakenIn(threadID, receipt.Token) {
			// Unread, unless a delivery whose binding failed to write
			// named the turn that read it.
			delivered, found, err := a.deliveredReceipt(receipt.Token)
			if err != nil {
				errs = append(errs, fmt.Errorf("read request %s: %w", receipt.Token, err))
				continue
			}
			if !found || delivered.TurnID == "" {
				continue
			}
		}
		tokens = append(tokens, receipt.Token)
	}
	return tokens, errors.Join(errs...)
}

// settleRequestsRead settles each of tokens from running with why, and
// returns the ones it settled. A token whose settle fails stays running and
// is named in the returned error, after the others settled; one another
// settlement took first is neither.
func (a *App) settleRequestsRead(tokens []string, why store.ThreadRequestSettlement) ([]string, error) {
	var settled []string
	var works []threadSettlementWork
	var errs []error
	for _, token := range tokens {
		work, applied, err := a.settleThreadReceiptNoScratch(token, []string{store.ThreadReceiptRunning}, why)
		if err != nil {
			errs = append(errs, fmt.Errorf("settle request %s: %w", token, err))
			continue
		}
		works = append(works, work)
		if applied {
			settled = append(settled, token)
		}
	}
	// Together, so a caller with several requests the old thread read is
	// told once.
	a.runThreadSettlementWorksDetached(works)
	return settled, errors.Join(errs...)
}

// interruptedByHandOff names the senders of the requests the handoff
// settled, for the successor's opening block.
func (a *App) interruptedByHandOff(tokens []string) []agenthome.InterruptedRequest {
	out := make([]agenthome.InterruptedRequest, 0, len(tokens))
	for _, token := range tokens {
		receipt, found, err := a.store.GetThreadRequestReceipt(token)
		if err != nil || !found {
			if err != nil {
				log.Printf("assistants: read interrupted request %s: %v", token, err)
			}
			continue
		}
		out = append(out, agenthome.InterruptedRequest{Token: token, SenderTitle: receipt.SourceThreadTitle, SenderID: receipt.SourceThreadID})
	}
	return out
}
