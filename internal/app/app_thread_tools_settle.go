package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
)

// The settling half: how a request stops being open, and how the answer
// reaches the thread that asked for it.
//
// Two paths reach the same place. The target's agent calls thread_reply,
// which is the answer the sender asked for; or the turn that consumed the
// request's message ends without one, which is an answer of a different kind
// and is labelled as such. Either way exactly one settlement is written, the
// receipt's conditional update decides which, and the collector then hands it
// to the caller: to a parked wait if one is there, otherwise as a message.

// installThreadRequestObserver watches every thread's turn ends for the
// receipts bound to them. It is registered once, at startup, because a
// request's target is any thread on this computer and a per-thread
// subscription would have to follow spawns.
func (a *App) installThreadRequestObserver() {
	a.threadRequests.observerOnce.Do(func() {
		// Every write to a request reaches the Agents rows of its caller.
		a.store.OnThreadRequestChanged(a.noteThreadRequestChanged)
		a.subscribeGlobalTurnObserver(func(threadID string, evt provider.ProviderEvent) {
			// Top-level turn ends only: a subagent finishing inside the turn
			// is not the turn ending, and settling there would answer with a
			// Task tool's last words.
			sessionEnded := evt.Kind == provider.EventSessionStatus && evt.Content == "disconnected"
			turnEnded := evt.Kind == provider.EventTurnComplete && strings.TrimSpace(evt.ParentToolUseID) == ""
			if !sessionEnded && !turnEnded {
				return
			}
			// A read mark held for a turn that answered mid-turn has its
			// own gate, one map read, since that answer already left the
			// running set.
			if a.hasAnsweredReads(threadID) && a.lifeCtx().Err() == nil {
				a.goThreadRequestSettling(func() { a.finishAnsweredReads(threadID, sessionEnded) })
			}
			if sessionEnded {
				a.disarmRequestCancels(threadID)
			}
			// So does an echo whose confirmation failed to write.
			if a.hasUnwrittenEchoes(threadID) && a.lifeCtx().Err() == nil {
				a.goThreadRequestSettling(func() { a.retryOwnedEchoes(threadID) })
			}
			// The gate is read here, on the event worker, because that is what
			// keeps a turn end on a thread with no requests to one map read
			// and no goroutine.
			if _, ok := a.runningReceiptTokens(threadID); !ok {
				return
			}
			// Settling runs OFF the event worker. It deletes the scratch thread
			// an ask ran in and can start the caller's session to deliver a
			// wake, and both stop or start a provider session: a stop drains
			// the thread's event queue, so doing that on the worker waits for
			// itself. Shutdown joins these through threadRequestsWG.
			if a.lifeCtx().Err() != nil {
				return
			}
			a.goThreadRequestSettling(func() { a.settleThreadEnd(threadID, sessionEnded, evt.SessionToken) })
		})
	})
}

// settleThreadEnd is the settling pass of one end of threadID's turn, or
// of its session sessionToken when sessionEnded.
func (a *App) settleThreadEnd(threadID string, sessionEnded bool, sessionToken string) {
	if sessionEnded {
		a.settleReceiptsForEndedSession(threadID, sessionToken)
		return
	}
	a.settleReceiptsForEndedTurn(threadID)
}

// settleReceiptsForEndedTurn settles every receipt whose turn has now
// completed, then delivers what it settled. The in-memory gate keeps a
// turn end on a thread with no requests to a single map read.
func (a *App) settleReceiptsForEndedTurn(threadID string) {
	unlock := a.threadRequestEndLock(threadID)
	works := a.decideReceiptsForEndedTurn(threadID)
	unlock()
	a.runThreadSettlementWorks(works)
}

// decideReceiptsForEndedTurn settles the receipts of threadID's ended
// turns and retires the stops they read, returning the work their
// settlements owe. The caller holds threadRequestEndLock.
func (a *App) decideReceiptsForEndedTurn(threadID string) []threadSettlementWork {
	// The stops this pass may retire are those whose turn was over before
	// it read which requests are running: a turn that ends while it runs,
	// and a request that reaches such a turn meanwhile, are a later pass's.
	ended := a.endedTurnStops(threadID)
	tokens, ok := a.runningReceiptTokens(threadID)
	if !ok {
		return nil
	}
	// One turn can answer several requests: it consumed several messages.
	// They are all settled before anything is delivered, so their callers
	// are told once per turn rather than once per message.
	works := make([]threadSettlementWork, 0, len(tokens))
	holds := make([]receiptHold, 0, len(tokens))
	failed := false
	for _, token := range tokens {
		work, hold, err := a.settleReceiptOnTurnEnd(threadID, token)
		if err != nil {
			log.Printf("thread tools: settle request %s on %s: %v", token, threadID, err)
			failed = true
		}
		if hook := a.receiptSettledOnTurnEndForTest; hook != nil {
			hook(threadID, token)
		}
		works = append(works, work)
		holds = append(holds, hold)
	}
	if hook := a.turnEndSettledForTest; hook != nil {
		hook(threadID)
	}
	// An ended turn's stop has been read by every request its end settled.
	// It stays for the next try of a settlement that failed, and for a
	// request still waiting on that turn or on a delivery to name its turn.
	if !failed {
		a.retireTurnStops(threadID, slices.DeleteFunc(ended, func(recorded recordedTurnStop) bool {
			return slices.ContainsFunc(holds, func(hold receiptHold) bool { return hold.holds(recorded.turn) })
		}))
	}
	return works
}

// settleReceiptsForEndedSession settles the receipts on a thread whose
// provider session ended while they were running. The process that held
// their messages is gone: nothing will deliver an undelivered one, and
// nothing will continue the turn a delivered one was read in. A stop, a
// death and a replacement each end that turn as interrupted (CleanupThread,
// handleSessionDied, EndReplacedSessionTurn), and none of those ends is a
// frame this observer sees.
//
// A message the agent never took in belongs to the restore that holds it
// (a death's, a replacement's, a teardown's), which puts it back on its
// queue or settles it when it cannot (giveBackRequest). Every restore holds
// the thread action lock from taking the message until its receipt is back
// in `accepted`, and the messages still held are read under that lock, so
// this sees either the message held or the receipt returned, never the
// moment between.
//
// session is the session that ended. The pass runs off the event worker,
// so a replacement can have started and been handed requests by the time it
// runs, a message this session never took in included: it settles only the
// receipts whose message went to this session (receiptGate). An empty
// session names none and settles every running receipt.
//
// A stop sent to the session that ended has been read once its end settled
// what it cut: a send it cut that was still waiting never opens its turn
// there. One the end failed to settle stays for the next try. The pass
// then delivers what it settled.
func (a *App) settleReceiptsForEndedSession(threadID, session string) {
	unlock := a.threadRequestEndLock(threadID)
	stops := a.sessionTurnStops(threadID, session)
	works, settled := a.decideReceiptsForEndedSession(threadID, session)
	if settled {
		a.retireTurnStops(threadID, stops)
	}
	unlock()
	a.runThreadSettlementWorks(works)
}

// decideReceiptsForEndedSession settles the receipts settleReceiptsForEndedSession
// names, returning the work their settlements owe and whether all settled.
// The caller holds threadRequestEndLock.
func (a *App) decideReceiptsForEndedSession(threadID, session string) ([]threadSettlementWork, bool) {
	tokens, ok := a.runningReceiptTokens(threadID)
	if !ok {
		return nil, true
	}
	held, err := a.heldSendIDs(threadID)
	if err != nil {
		log.Printf("thread tools: read what %s still holds at its session's end: %v", threadID, err)
		return nil, false
	}
	// Every receipt settles before anything is delivered, as at a turn's
	// end, so a caller with several requests the session's end settled is
	// told once.
	works := make([]threadSettlementWork, 0, len(tokens))
	settled := true
	for _, token := range tokens {
		work, err := a.settleReceiptOnSessionEnd(threadID, session, token, held)
		if err != nil {
			log.Printf("thread tools: settle request %s on %s at its session's end: %v", token, threadID, err)
			settled = false
		}
		works = append(works, work)
	}
	return works, settled
}

// heldSendIDs names the messages a thread's queue, dispatch or provider
// registry still holds, read under the thread action lock.
func (a *App) heldSendIDs(threadID string) (map[string]bool, error) {
	unlock, err := a.threadLocks().LockCtx(a.lifeCtx(), threadID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	held := map[string]bool{}
	if a.triageRouter() == nil {
		return held, nil
	}
	items := a.triageRouter().UnconfirmedFlushSends(threadID)
	for _, queued := range append(a.triageRouter().QueuedFlushItems(threadID), a.pendingFlushDispatchItems(threadID)...) {
		items = append(items, triage.UnconfirmedFlushItem{QueueItemID: queued.ID, Payload: queued.Payload})
	}
	for _, item := range items {
		for _, id := range unconfirmedMembersOf(item).ids {
			held[id] = true
		}
	}
	return held, nil
}

// forgetUnownedGateLocked drops threadID's gate for a receipt nothing here
// owns any more, as a turn end does (settleBoundReceiptOnTurnEnd): one gone,
// bound to another thread, or settled. A session that ends before its turn
// does would otherwise leave the gate until the next turn end on the thread,
// which a scratch ask's thread never has. It reports whether it dropped the
// gate. Caller holds the token's settle lock.
func (a *App) forgetUnownedGateLocked(threadID, token string, receipt store.ThreadRequestReceipt, found bool) bool {
	if found && receipt.TargetThreadID == threadID &&
		(receipt.State == store.ThreadReceiptAccepted || receipt.State == store.ThreadReceiptRunning) {
		return false
	}
	a.forgetReceiptRunning(threadID, token)
	return true
}

// settleReceiptOnSessionEnd settles one running receipt for its session's
// end. One the provider took in with no turn open yet settles as never
// answered. One it never took in settles as never read, unless its message
// is still held (held) and so its restore's to give back. A delivered one
// settles interrupted with what its turn had written by then, unless that
// turn ended on its own first, whose end then answers it as any turn end
// does.
//
// The receipt is read once, under the token's settle lock, and that read is
// the one the settlement writes from. It returns the work the settlement
// owes, for the caller to run with the work of the session's other receipts
// once the lock is released.
//
// A receipt whose message went to another session than the one that ended
// (session) is that session's, and is left to it. The dispatch and the
// delivery record their session under the same settle lock.
func (a *App) settleReceiptOnSessionEnd(threadID, session, token string, held map[string]bool) (threadSettlementWork, error) {
	unlock := a.threadRequestSettleLock(token)
	defer unlock()
	if gate, held := a.heldReceiptGate(threadID, token); held {
		// Its own turn ended: the session's end is one of its thread's,
		// which cut the turn it ran then, if any.
		receipt, found, err := a.deliveredReceiptLocked(token)
		if err != nil {
			return threadSettlementWork{}, err
		}
		if a.forgetUnownedGateLocked(threadID, token, receipt, found) || receipt.State != store.ThreadReceiptRunning {
			return threadSettlementWork{}, nil
		}
		return a.settleHeldReceiptLocked(receipt, gate, heldEnd{sessionEnded: true, session: session})
	}
	if a.receiptSession(threadID, token) != session {
		return threadSettlementWork{}, nil
	}
	receipt, found, err := a.deliveredReceiptLocked(token)
	if err != nil {
		return threadSettlementWork{}, err
	}
	if a.forgetUnownedGateLocked(threadID, token, receipt, found) || receipt.State != store.ThreadReceiptRunning {
		return threadSettlementWork{}, nil
	}
	settlement := interruptedSettlement(threadtools.Cause{Code: threadtools.CauseSessionEndedUnanswered}, "")
	var rest *restDecision
	if receipt.TurnID == "" {
		switch {
		case a.receiptTakenIn(threadID, token):
		case !held[threadRequestSendID(token)]:
			settlement = interruptedSettlement(threadtools.Cause{Code: threadtools.CauseSessionEndedUnread}, "")
		default:
			return threadSettlementWork{}, nil
		}
	} else {
		if settlement, err = a.sessionEndSettlement(threadID, receipt.TurnID); err != nil {
			return threadSettlementWork{}, err
		}
		// A turn that ended on its own before its session did answers as
		// any turn end does, rest included.
		index, _ := threadRequestTurnIndex(threadID, receipt.TurnID)
		held := false
		if settlement, rest, held, err = a.restSettlement(receipt, settlement, index); err != nil || held {
			return threadSettlementWork{}, err
		}
		defer rest.done()
	}
	work, _, err := a.settleReadReceiptLocked(receipt, []string{store.ThreadReceiptRunning}, settlement, dropScratchThread, rest)
	return work, err
}

// sessionEndSettlement is what a delivered receipt answers when its
// session ends: its turn's own end if that turn ended first, or a person's
// Stop cut it, and otherwise an interruption with what the turn wrote.
func (a *App) sessionEndSettlement(threadID, turnID string) (store.ThreadRequestSettlement, error) {
	index, ok := threadRequestTurnIndex(threadID, turnID)
	if !ok {
		return store.ThreadRequestSettlement{}, fmt.Errorf("receipt names turn %q, which is not a turn of this thread", turnID)
	}
	turn, found, err := a.store.GetTurnByThreadIndex(threadID, index)
	if err != nil {
		return store.ThreadRequestSettlement{}, err
	}
	if found && turn.CompletedAt != nil && (turn.StopReason != "interrupted" || a.stoppedByPerson(threadID, turn)) {
		return a.turnSettlement(threadID, turn)
	}
	if (!found || turn.CompletedAt == nil) && a.triageRouter() != nil {
		// A replaced session's turn is ended after its disconnect, and
		// what it wrote last may still be in the stream buffers.
		if err := a.triageRouter().FlushThread(threadID); err != nil {
			return store.ThreadRequestSettlement{}, err
		}
	}
	text, err := a.lastAssistantText(threadID, index)
	if err != nil {
		return store.ThreadRequestSettlement{}, err
	}
	return interruptedSettlement(threadtools.Cause{Code: threadtools.CauseSessionEndedMidTurn}, text), nil
}

// giveBackRequest puts a request whose message a session's end took back
// before the agent took it in on its queue again, owed: its receipt returns
// to `accepted`, its sender is told nothing, and the thread's next session
// start sends it. One the agent did take in is the session end's to settle.
// One its queue refuses (an archived thread, a failed write) settles as
// never read.
func (a *App) giveBackRequest(threadID, token string, message usermessage.AgentMessage) {
	actualTarget, requeued, work := a.giveBackRequestWorkWithLock(threadID, token, message, false)
	a.runThreadSettlementWorkDetached(work)
	if requeued && actualTarget != threadID {
		a.flushIdleRetargetedSuccessor(actualTarget)
	}
}

func (a *App) giveBackRequestWorkWithLock(threadID, token string, message usermessage.AgentMessage, mutationsHeld bool) (actualTarget string, requeued bool, work threadSettlementWork) {
	tools := a.threadTools()
	if !tools.returnRequestNotTakenIn(threadID, token) {
		return threadID, false, threadSettlementWork{}
	}
	actualTarget, err := tools.requeueRequestWithLock(token, threadID, message, mutationsHeld)
	if err != nil {
		log.Printf("thread tools: give request %s back to %s: %v", token, actualTarget, err)
		return actualTarget, false, a.settleReceiptNotRead(actualTarget, token, store.ThreadReceiptAccepted, threadtools.CauseSessionEndedUnread)
	}
	return actualTarget, true, threadSettlementWork{}
}

// flushIdleRetargetedSuccessor wakes a live, idle assistant successor thread
// that just received a held requeued request from a superseded thread's teardown
// so the message does not sit parked until an unrelated turn or restart.
func (a *App) flushIdleRetargetedSuccessor(targetThreadID string) {
	if targetThreadID == "" || a.triageRouter() == nil || a.shuttingDown.Load() {
		return
	}
	if _, live := a.sessionManager().get(targetThreadID); live && !a.threadTurnInFlight(targetThreadID) {
		a.triageRouter().FlushQueuedItems(targetThreadID)
	}
}

// settleReceiptNotRead settles one receipt `interrupted` for why, the code
// of its cause (threadtools.Cause), if it is still in state with no turn:
// `running` for a message the provider was handed, `accepted` for one given
// back to a queue that refused it. The read and the write share the token's
// settle lock, which a delivery's binding takes too, so a delivery that
// lands first wins and this settles nothing.
//
// It returns the work the settlement owes. A restore holds the thread's
// action lock and the work takes thread locks of its own, so the caller runs
// it detached, with the work of the restore's other requests
// (runThreadSettlementWorksDetached) so a caller with several of them is
// told once.
func (a *App) settleReceiptNotRead(threadID, token, state, why string) threadSettlementWork {
	unlock := a.threadRequestSettleLock(token)
	defer unlock()
	receipt, found, err := a.deliveredReceiptLocked(token)
	if err != nil {
		log.Printf("thread tools: settle undelivered request %s on %s: %v", token, threadID, err)
		return threadSettlementWork{}
	}
	if !found || receipt.TargetThreadID != threadID || receipt.State != state || receipt.TurnID != "" {
		return threadSettlementWork{}
	}
	work, _, err := a.settleReadReceiptLocked(receipt, []string{state}, interruptedSettlement(threadtools.Cause{Code: why}, ""), dropScratchThread, nil)
	if err != nil {
		log.Printf("thread tools: settle undelivered request %s on %s: %v", token, threadID, err)
	}
	return work
}

// interruptedSettlement is the answer of a request cause interrupted: the
// cause as data, and what the turn had written by then, if anything, as its
// text. The words a caller reads are rendered from both (threadtools.Cause).
// The user's Stop answers with exactly what the turn said, which is its
// `final` message; every other cause's answer is an `error`, and text that
// is only white space is no text.
func interruptedSettlement(cause threadtools.Cause, written string) store.ThreadRequestSettlement {
	settlement := store.ThreadRequestSettlement{
		State:      store.ThreadReceiptInterrupted,
		AnswerKind: store.ThreadAnswerError,
		Cause:      cause.Code,
		CauseArg:   cause.Arg,
	}
	if cause.Code == threadtools.CauseUserStop {
		settlement.AnswerKind = store.ThreadAnswerFinal
		settlement.Answer = []byte(written)
		return settlement
	}
	if strings.TrimSpace(written) != "" {
		settlement.Answer = []byte(written)
	}
	return settlement
}

// settleReceiptOnTurnEnd reads what the receipt's own turn did and settles it.
//
// The binding is the turn, not the event: an end of some other turn on the
// same thread leaves this receipt's turn row unfinished and settles nothing,
// which is what keeps a user's own turn from answering an agent's request.
// A receipt no delivery has named a turn for is bound first to the turn
// that took its message, when one did (bindUndeliveredReceiptToTakingTurn).
//
// It returns the work the settlement owes, for the caller to run with the
// work of the turn's other receipts (runThreadSettlementWorks), and what a
// running receipt it left unsettled still waits for (receiptHold).
func (a *App) settleReceiptOnTurnEnd(threadID, token string) (threadSettlementWork, receiptHold, error) {
	work, undelivered, hold, err := a.settleBoundReceiptOnTurnEnd(threadID, token)
	if err != nil || undelivered == "" {
		return work, hold, err
	}
	bound, err := a.bindUndeliveredReceiptToTakingTurn(threadID, token, undelivered)
	if err != nil || !bound {
		return threadSettlementWork{}, receiptHold{unbound: true, turn: anyOpenTurn}, err
	}
	work, _, hold, err = a.settleBoundReceiptOnTurnEnd(threadID, token)
	return work, hold, err
}

// receiptHold is what a running receipt a turn-end pass left unsettled
// still waits for: the end of its bound turn (turn, with the row's start
// when it was read), or, with no turn bound yet (unbound), a delivery that
// can name any turn, an ended one too. The hold of a settled or absent
// receipt is noHold.
type receiptHold struct {
	unbound   bool
	turn      int
	startedAt int64
}

// holds reports whether the hold keeps the stop of turn.
func (h receiptHold) holds(turn stoppedTurn) bool {
	return h.unbound || (h.turn >= 0 && turn.matches(store.Turn{TurnIndex: h.turn, StartedAt: h.startedAt}))
}

var noHold = receiptHold{turn: anyOpenTurn}

// settleBoundReceiptOnTurnEnd is settleReceiptOnTurnEnd for a receipt whose
// delivery named its turn. For a running receipt no delivery has named a
// turn for, it settles nothing and returns the row of the receipt's message
// (undelivered).
//
// The receipt is read once, under the token's settle lock, and that read is
// the one the settlement writes from.
func (a *App) settleBoundReceiptOnTurnEnd(threadID, token string) (threadSettlementWork, string, receiptHold, error) {
	unlock := a.threadRequestSettleLock(token)
	defer unlock()
	receipt, found, err := a.deliveredReceiptLocked(token)
	if err != nil {
		return threadSettlementWork{}, "", noHold, err
	}
	if !found || receipt.TargetThreadID != threadID {
		// Gone, or bound to another thread: nothing here owns it any more.
		a.forgetReceiptRunning(threadID, token)
		return threadSettlementWork{}, "", noHold, nil
	}
	if receipt.State == store.ThreadReceiptAccepted {
		// The dispatch has not bound its turn yet. The gate is set before
		// the row, so dropping it here would take away the only thing
		// watching for this receipt's turn end. Its message has not reached
		// the provider, so no ended turn can take it.
		return threadSettlementWork{}, "", noHold, nil
	}
	if receipt.State != store.ThreadReceiptRunning {
		// Replied, cancelled or settled: nothing here owns it any more.
		a.forgetReceiptRunning(threadID, token)
		return threadSettlementWork{}, "", noHold, nil
	}
	if gate, held := a.heldReceiptGate(threadID, token); held {
		// Its own turn ended: the turn that ended now is a later one of its
		// thread's.
		work, err := a.settleHeldReceiptLocked(receipt, gate, heldEnd{})
		return work, "", noHold, err
	}
	if receipt.TurnID == "" {
		// The message is with the provider and no delivery has named its
		// turn: the turn that ended may be one it was written during, not
		// one that read it. The gate stays for the turn that is named.
		return threadSettlementWork{}, receipt.MessageItemID, noHold, nil
	}
	index, ok := threadRequestTurnIndex(threadID, receipt.TurnID)
	if !ok {
		return threadSettlementWork{}, "", noHold, fmt.Errorf("receipt names turn %q, which is not a turn of this thread", receipt.TurnID)
	}
	if a.triageRouter() != nil && a.triageRouter().IsTurnOpenOrAwaitingReopen(threadID, index) {
		// The turn is running, or was unclaimed from an empty provider-initiated
		// turn and is waiting for the real turn to reopen it. A row that still
		// carries an earlier completion (a soft-closed turn, a re-sent turn
		// start, or an empty phantom turn) is not this turn's end.
		return threadSettlementWork{}, "", receiptHold{turn: index}, nil
	}
	turn, found, err := a.store.GetTurnByThreadIndex(threadID, index)
	if err != nil {
		return threadSettlementWork{}, "", noHold, err
	}
	if !found || turn.CompletedAt == nil {
		// The request's own turn is still running. Some other turn ended.
		return threadSettlementWork{}, "", receiptHold{turn: index, startedAt: turn.StartedAt}, nil
	}
	settlement, err := a.turnSettlement(threadID, turn)
	if err != nil {
		return threadSettlementWork{}, "", noHold, err
	}
	settlement, rest, held, err := a.restSettlement(receipt, settlement, index)
	if err != nil || held {
		return threadSettlementWork{}, "", noHold, err
	}
	defer rest.done()
	work, _, err := a.settleReadReceiptLocked(receipt, []string{store.ThreadReceiptRunning}, settlement, dropScratchThread, rest)
	return work, "", noHold, err
}

// bindUndeliveredReceiptToTakingTurn binds a running receipt no delivery has
// named a turn for to the turn that took its message (the row
// messageItemID) and ran it (triage.PendingSendTurn): a provider that opens
// the message's turn and never echoes the message still answers there. A
// delivery that arrives first wins as always (BindThreadReceiptTurn). It
// reports whether the receipt is bound now.
//
// The caller holds no settle lock: the read of the send waits on the
// thread's flush anchor, which a delivery holds when it takes that lock.
func (a *App) bindUndeliveredReceiptToTakingTurn(threadID, token, messageItemID string) (bool, error) {
	if a.triageRouter() == nil {
		return false, nil
	}
	turnIndex, state := a.triageRouter().PendingSendTurn(threadID, messageItemID)
	if state != triage.PendingSendClaimed {
		return false, nil
	}
	unlock := a.threadRequestSettleLock(token)
	defer unlock()
	return a.store.BindThreadReceiptTurn(token, messageItemID, threadRequestTurnKey(threadID, turnIndex), true)
}

// turnSettlement maps one ended turn onto the answer its requester reads.
//
// A turn that answered without thread_reply still said something, and that
// last message is the most useful thing this computer has; it is reported as
// `final` so the caller is never told a fallback is the answer it asked for.
// An interrupted turn settles `interrupted` with the cause its stop recorded
// (recordTurnStop, threadtools.Cause); the user's own Stop keeps what the
// turn said by then. A turn whose session ended with it is settled by
// settleReceiptOnSessionEnd.
func (a *App) turnSettlement(threadID string, turn store.Turn) (store.ThreadRequestSettlement, error) {
	settledAt := time.Now().UnixMilli()
	if turn.CompletedAt != nil {
		settledAt = *turn.CompletedAt
	}
	switch {
	case turn.StopReason == "interrupted":
		cause := threadtools.Cause{Code: threadtools.CauseTurn}
		if stop, stopped := a.turnStopOf(threadID, turn); stopped {
			cause = stop.cause
		}
		said := ""
		if cause.Code == threadtools.CauseUserStop {
			text, err := a.lastAssistantText(threadID, turn.TurnIndex)
			if err != nil {
				return store.ThreadRequestSettlement{}, err
			}
			said = text
		}
		settlement := interruptedSettlement(cause, said)
		settlement.SettledAt = settledAt
		return settlement, nil
	case turn.ErrorMessage != "" || turn.StopReason == "error":
		message := turn.ErrorMessage
		if message == "" {
			message = "The turn ended with an error."
		}
		return store.ThreadRequestSettlement{
			State:      store.ThreadReceiptErrored,
			Answer:     []byte(message),
			AnswerKind: store.ThreadAnswerError,
			SettledAt:  settledAt,
		}, nil
	}
	text, err := a.lastAssistantText(threadID, turn.TurnIndex)
	if err != nil {
		return store.ThreadRequestSettlement{}, err
	}
	if strings.TrimSpace(text) == "" {
		text = "That thread's turn ended without a message."
	}
	return store.ThreadRequestSettlement{
		State:      store.ThreadReceiptFinished,
		Answer:     []byte(text),
		AnswerKind: store.ThreadAnswerFinal,
		SettledAt:  settledAt,
	}, nil
}

// lastAssistantText is the final top-level assistant message of one turn: what
// the thread said last before it stopped. Subagent rows are skipped because
// they are a tool's output, not the thread's answer.
//
// The whole body is read: the answer stored on the request is the complete
// settled text, and the preview a wake carries is applied where the wake is
// rendered, not here.
func (a *App) lastAssistantText(threadID string, turnIndex int) (string, error) {
	row, found, err := a.store.LastTurnOutputItem(threadID, turnIndex)
	if err != nil || !found {
		return "", err
	}
	text, _, err := a.threadTools().itemBody(row, threadItemWholeBody)
	return text, err
}

// threadSettlementWork is what one settlement owes once the token's settle
// lock is released. None of it may run under that lock: the wake takes the
// caller thread's own locks and can start its session, the scratch deletion
// takes the answering thread's action lock, and the admission refresh talks
// to a live provider.
type threadSettlementWork struct {
	token string
	// targetThread is the thread that answered: the scratch fork to delete
	// when this settlement owns it, and the session whose thread tools go
	// back to this computer's own switch now that the request is over.
	targetThread string
	dropScratch  bool
	// wake is whether the answer is owed to the caller as a message, and
	// late marks it as the second wake of a late reply.
	wake bool
	late bool
	// answered is the settled receipt when its answer reached the thread
	// on this computer that spawned the thread that answered, which may
	// then be marked read (markAnsweredRead). Nil for every other
	// settlement.
	answered *store.ThreadRequestReceipt
}

// dropScratchThread and keepScratchThread name what a settlement does with
// the thread that answered it.
const (
	dropScratchThread = true
	keepScratchThread = false
)

// runThreadSettlementWork performs what one settlement deferred.
func (a *App) runThreadSettlementWork(work threadSettlementWork) {
	a.runThreadSettlementWorks([]threadSettlementWork{work})
}

// runThreadSettlementWorks performs what the settlements of one event
// deferred: a turn end, a restart, a thread going away. It runs with every
// token's settle lock released; a wake takes its own again only to claim its
// delivery.
//
// The wakes are delivered together, after every admission refresh and before
// any scratch thread goes, so the ones that say the same thing to the same
// caller arrive as one message (deliverThreadWakes).
func (a *App) runThreadSettlementWorks(works []threadSettlementWork) {
	if hook := a.settlementDeliveryForTest; hook != nil && len(works) > 0 {
		hook()
	}
	wakes := make([]threadWakeRef, 0, len(works))
	for _, work := range works {
		if work.token == "" {
			continue
		}
		// The request is over, so a thread that was serving the tools only to
		// answer it returns to this computer's switch.
		a.refreshThreadToolsAdmission(work.targetThread)
		if work.wake {
			wakes = append(wakes, threadWakeRef{token: work.token, late: work.late})
		}
	}
	if len(wakes) > 0 {
		a.deliverThreadWakes(wakes)
	}
	for _, work := range works {
		if work.token == "" {
			continue
		}
		if work.answered != nil {
			a.markAnsweredRead(*work.answered)
		}
		if work.dropScratch {
			// The scratch thread has done its work. The answer lives in the
			// receipt, which the drop detaches from the thread first so a
			// paired computer that has not collected it yet still can; a
			// responder settling its own ask deletes the thread after its
			// reply is written.
			a.dropScratchThreadForRequest(work.token, work.targetThread)
		}
	}
}

// runThreadSettlementWorkDetached is runThreadSettlementWorksDetached for
// one settlement.
func (a *App) runThreadSettlementWorkDetached(work threadSettlementWork) {
	a.runThreadSettlementWorksDetached([]threadSettlementWork{work})
}

// runThreadSettlementWorksDetached runs the deferred work on its own
// goroutine, for settlements written inside an operation that holds thread
// locks of its own: the delete port, a delivery binding a receipt to its
// turn, and a restore settling a request whose message went back
// undelivered. None of that work may wait on a lock its own caller is
// holding. Shutdown joins these through threadRequestsWG, and a wake dropped
// by a shutdown is redelivered by the next boot's undelivered-wake pass.
func (a *App) runThreadSettlementWorksDetached(works []threadSettlementWork) {
	works = slices.DeleteFunc(works, func(work threadSettlementWork) bool { return work.token == "" })
	if len(works) == 0 || a.lifeCtx().Err() != nil {
		return
	}
	a.goThreadRequestSettling(func() { a.runThreadSettlementWorks(works) })
}

// goThreadRequestSettling runs a settlement or a wake delivery on its own
// goroutine, joined at shutdown through threadRequestsWG and counted in
// threadRequestSettling, and reports whether it started it. Once shutdown
// has begun it runs nothing: work started then could outlive the join and
// the store. What it would have done is left to the next boot's sweeps.
func (a *App) goThreadRequestSettling(fn func()) bool {
	if a.lifeCtx().Err() != nil {
		return false
	}
	leave, ok := a.threadRequestSettling.Enter()
	if !ok {
		return false
	}
	if !a.threadRequestsWG.Go(func() {
		defer leave()
		fn()
	}) {
		leave()
		return false
	}
	return true
}

// settleThreadReceipt writes one settlement on the destination row and hands
// it to the source. It is the single door: the turn observer, thread_cancel,
// the lifecycle hooks and the boot sweep all arrive here, so the scratch
// cleanup and the collection happen exactly once per settled request.
//
// It takes the token's settle lock itself, for the durable settlement and the
// delivery decision only, and releases it before the queue, provider and
// deletion work. The caller must not hold that lock.
func (a *App) settleThreadReceipt(token string, from []string, settlement store.ThreadRequestSettlement) error {
	work, _, err := a.settleReceiptUnderLock(token, from, settlement, dropScratchThread)
	if err != nil {
		return err
	}
	a.runThreadSettlementWork(work)
	return nil
}

// settleThreadReceiptNoScratch is the door for the delete and move ports: the
// thread that answered is being destroyed or handed away by the caller, which
// owns that destruction itself, so this settlement must not also delete it.
// It returns the work the settlement owes and whether it applied.
//
// Those callers hold the answering thread's action lock, so they run the
// deferred work detached (runThreadSettlementWorksDetached): the wake takes
// the asking thread's own locks, and a subtree delete can be holding those
// too.
func (a *App) settleThreadReceiptNoScratch(token string, from []string, settlement store.ThreadRequestSettlement) (threadSettlementWork, bool, error) {
	return a.settleReceiptUnderLock(token, from, settlement, keepScratchThread)
}

// settleReceiptUnderLock is the locking half of both doors.
func (a *App) settleReceiptUnderLock(
	token string, from []string, settlement store.ThreadRequestSettlement, scratch bool,
) (threadSettlementWork, bool, error) {
	unlock := a.threadRequestSettleLock(token)
	defer unlock()
	return a.settleThreadReceiptLocked(token, from, settlement, scratch)
}

// settleThreadReceiptLocked is the settlement itself, for a caller that
// already holds the token's settle lock because a read it made under that
// lock must not be separated from this write: thread_reply's idempotency
// check and a delivery binding a receipt to its turn. It returns the work
// the caller must run after releasing the lock.
//
// A request this computer made of its own thread is collected in the same
// transaction (store.SettleLocalThreadRequest); one from another computer is
// collected by that computer's poller. settlement.DisarmWake is the request's
// half and is written only to a request here.
func (a *App) settleThreadReceiptLocked(
	token string, from []string, settlement store.ThreadRequestSettlement, scratch bool,
) (threadSettlementWork, bool, error) {
	receipt, found, err := a.store.GetThreadRequestReceipt(token)
	if err != nil {
		return threadSettlementWork{}, false, err
	}
	if !found {
		return threadSettlementWork{}, false, nil
	}
	return a.settleReadReceiptLocked(receipt, from, settlement, scratch, nil)
}

// settleReadReceiptLocked is settleThreadReceiptLocked for a receipt the
// caller read under the token's settle lock. The receipt, the source row on
// this computer and the acknowledgement are one store transaction
// (SettleLocalThreadRequest); a request another computer made is collected
// by its poller. A settlement at its thread's rest carries that decision
// (rest): the transaction reads the rest again first and writes nothing
// when its thread is no longer at rest, which leaves the request held for
// the next pass.
func (a *App) settleReadReceiptLocked(
	receipt store.ThreadRequestReceipt, from []string, settlement store.ThreadRequestSettlement, scratch bool, rest *restDecision,
) (threadSettlementWork, bool, error) {
	token := receipt.Token
	// The answer records whether its thread is a standing agent now, and
	// the source row copies it, on this computer or another.
	settlement.Agent = a.threadTools().answerAgent(token, receipt.TargetThreadID)
	if settlement.AnswerKind == store.ThreadAnswerReply {
		// An explicit reply is owed to a caller on this computer as a
		// message whether or not it asked to be told (replyArmsWake); the
		// settlement arms it in the statement that stores the reply.
		row, found, err := a.store.GetThreadRequest(token)
		if err != nil {
			return threadSettlementWork{}, false, err
		}
		// A cancel's settlement disarms instead (DisarmWake), in the same
		// write; the store refuses both.
		settlement.ArmWake = found && row.TargetComputerID == "" && !settlement.DisarmWake && a.replyArmsWake(row)
	}
	var result store.LocalSettlement
	var err error
	if rest == nil {
		result, err = a.store.SettleLocalThreadRequest(token, from, settlement, store.ThreadRequestStateForReceipt(settlement.State))
	} else {
		result, err = a.store.SettleLocalThreadRequestAtRest(token, from, settlement, store.ThreadRequestStateForReceipt(settlement.State),
			rest.guard(receipt.TargetThreadID))
		// The attempt is complete once the write ran, settled or not at
		// rest, which ends a retry owed (noteRestRead). A rest that failed
		// to read, or no longer holds, is read again by the next pass: the
		// sweep's for a failure, the one the change asks for otherwise.
		a.noteRestRead(receipt.TargetThreadID, err)
		if err == nil && result.Unrested {
			a.noteRestWaitsMayChange()
		}
	}
	if err != nil {
		return threadSettlementWork{}, false, err
	}
	if !result.Settled {
		// Another path settled it first. Its collection ran with its answer.
		return threadSettlementWork{}, false, nil
	}
	return a.settledWork(result, scratch), true, nil
}

// settledWork is the work a committed settlement that applied owes, for a
// caller that holds the token's settle lock, under which the wake is
// decided (collectionWakeOwed).
func (a *App) settledWork(result store.LocalSettlement, scratch bool) threadSettlementWork {
	token, target := result.Receipt.Token, result.Receipt.TargetThreadID
	a.forgetReceiptRunning(target, token)
	if result.Outbound {
		// The row names a request THIS computer sent elsewhere. A receipt
		// carrying the same token was minted by a paired computer, and
		// settling the outbound row from it would write another computer's
		// answer into this one's request.
		log.Printf("thread tools: receipt %s collides with an outbound request; nothing collected", token)
	}
	work := threadSettlementWork{
		token:        token,
		targetThread: target,
		dropScratch:  scratch,
	}
	if result.Collected {
		work.wake = a.collectionWakeOwed(token, result.Notify)
	}
	if result.AnsweredBySpawned {
		// Collected here, or a paired computer's request from the thread
		// whose link owns the target, which that computer's poller collects.
		answered := result.Receipt
		work.answered = &answered
	}
	return work
}

// collectionWake decides the wake one collection owes the caller. A late
// reply collected with it is the one message: it replaces a first answer not
// yet delivered (store.ThreadRequest.WakeOwed), and a first answer already
// delivered is owed nothing more.
func (a *App) collectionWake(token string, collected store.ThreadRequestCollected) (wake, late bool) {
	switch {
	case collected.LateReply:
		return a.finishThreadRequestCollection(token, true), true
	case collected.Settled:
		return a.finishThreadRequestCollection(token, false), false
	}
	return false, false
}

// storeThreadReceiptLateReply stores a late reply on the receipt and, for a
// request this computer made of its own thread, collects the receipt into the
// request in the same transaction. agent is whether the thread that answered
// is a standing agent now, which both rows record. It reports whether the
// receipt took it and what the request collected.
func (a *App) storeThreadReceiptLateReply(token string, reply []byte, at int64, agent *store.ThreadAnswerAgent) (bool, store.ThreadRequestCollected, error) {
	source, local, err := a.localThreadRequest(token)
	if err != nil {
		return false, store.ThreadRequestCollected{}, err
	}
	if !local {
		stored, err := a.store.StoreThreadReceiptLateReply(token, reply, at, agent)
		return stored, store.ThreadRequestCollected{}, err
	}
	return a.store.StoreLocalThreadRequestLateReply(token, reply, at, agent, a.replyArmsWake(source))
}

// localThreadRequest reads the request a receipt answers, when this computer
// made it of its own thread. A token no request here owns belongs to another
// computer, whose poller collects it; that is the whole difference between
// the local path and the remote one.
func (a *App) localThreadRequest(token string) (store.ThreadRequest, bool, error) {
	row, found, err := a.store.GetThreadRequest(token)
	if err != nil || !found {
		return store.ThreadRequest{}, false, err
	}
	if row.TargetComputerID != "" {
		// The row names a request THIS computer sent elsewhere. A receipt
		// carrying the same token was minted by a paired computer, and
		// settling the outbound row from it would write another computer's
		// answer into this one's request.
		log.Printf("thread tools: receipt %s collides with an outbound request; nothing collected", token)
		return store.ThreadRequest{}, false, nil
	}
	return row, true, nil
}

// Reply settles one request the caller's thread was asked.
//
// The settlement runs under the token's settle lock and everything it owes
// after it, never inside it: an in-process caller runs the after-response
// work on this same goroutine, and the lock is not reentrant.
func (t threadToolsApp) Reply(ctx context.Context, caller threadtools.Caller, call threadtools.ReplyCall) (threadtools.ReplyAck, error) {
	if ack, handled, err := t.app.answerWorkerPrompt(ctx, caller, call); handled {
		if err != nil {
			return threadtools.ReplyAck{}, err
		}
		return ack, nil
	}
	if call.Decision != "" || len(call.Answers) > 0 {
		return threadtools.ReplyAck{}, errorsx.Public(threadtools.CodeInvalidRequest,
			"decision and answers answer a worker's question or approval. That token is a request's: put your answer in text.", nil)
	}
	ack, work, err := t.replyLocked(ctx, caller, call)
	if err != nil {
		return threadtools.ReplyAck{}, err
	}
	// Both halves wait for the response, because both act on the thread this
	// call is running in: the request is over, so its live session goes back
	// to this computer's switch, and an ask's scratch thread is deleted. A
	// call whose own session lost its tools, or whose own thread vanished,
	// would fail after having done exactly what it was asked.
	t.afterResponse(ctx, func() {
		t.app.runThreadSettlementWork(work)
		t.app.dropScratchThreadForRequest(call.Token, caller.ThreadID)
	})
	return ack, nil
}

func (t threadToolsApp) replyLocked(ctx context.Context, caller threadtools.Caller, call threadtools.ReplyCall) (threadtools.ReplyAck, threadSettlementWork, error) {
	unlock := t.app.threadRequestSettleLock(call.Token)
	defer unlock()

	var work threadSettlementWork
	receipt, found, err := t.app.store.GetThreadRequestReceipt(call.Token)
	if err != nil {
		return threadtools.ReplyAck{}, work, err
	}
	if !found {
		return threadtools.ReplyAck{}, work, t.notAskedRefusal(ctx, caller, call.Token, threadtools.CodeRequestUnknown,
			"No request carries that token on this computer. Take the token from the \"Agent request\" footer of the message you are answering.")
	}
	if receipt.TargetThreadID != caller.ThreadID {
		return threadtools.ReplyAck{}, work, t.notAskedRefusal(ctx, caller, call.Token, threadtools.CodeRequestNotYours,
			"That token belongs to a request addressed to another thread. Reply only to the requests this thread was asked.")
	}
	ack := threadtools.ReplyAck{
		Token:            call.Token,
		SourceThreadID:   receipt.SourceThreadID,
		SourceComputer:   receipt.SourceComputerName,
		SourceComputerID: receipt.SourceComputerID,
	}
	text := []byte(call.Text)
	switch receipt.State {
	case store.ThreadReceiptAccepted, store.ThreadReceiptRunning:
		// The target thread holds the token only once it has read the
		// message, so a reply from it settles an `accepted` receipt too: the
		// provider can start the turn and the agent answer before the
		// dispatch marks the receipt `running` (bindRequestDelivery,
		// markRequestDispatched), and both of those leave a settled
		// receipt alone.
		//
		// The scratch thread stays: this reply is being written in it, and
		// the caller drops it once the response has been handed back.
		settled := false
		work, settled, err = t.app.settleThreadReceiptLocked(call.Token, []string{store.ThreadReceiptAccepted, store.ThreadReceiptRunning}, store.ThreadRequestSettlement{
			State:      store.ThreadReceiptReplied,
			Answer:     text,
			AnswerKind: store.ThreadAnswerReply,
		}, keepScratchThread)
		if err != nil {
			return threadtools.ReplyAck{}, threadSettlementWork{}, err
		}
		if !settled {
			return threadtools.ReplyAck{}, threadSettlementWork{}, errorsx.Public(threadtools.CodeInvalidRequest,
				"That request settled while this reply was being written.", nil)
		}
		ack.Accepted, ack.State = true, threadtools.RequestReplied

	case store.ThreadReceiptReplied:
		// A retry of the same reply is the same reply, not a second one.
		if !bytes.Equal(receipt.Answer, text) {
			return threadtools.ReplyAck{}, work, errorsx.Public(threadtools.CodeInvalidRequest,
				"That request was already answered with different text. Reply once per token; send a correction with thread_send.", nil)
		}
		ack.State = threadtools.RequestReplied

	case store.ThreadReceiptFinished:
		// The turn ended before the reply. The sender has already been told
		// so, and this arrives as a follow-up revision rather than a refusal.
		ack.Late = true
		if len(receipt.LateReply) > 0 {
			if !bytes.Equal(receipt.LateReply, text) {
				return threadtools.ReplyAck{}, work, errorsx.Public(threadtools.CodeInvalidRequest,
					"That request already carries a late reply with different text. Reply once per token.", nil)
			}
			ack.State = threadtools.RequestFinished
			break
		}
		// The sender polls for a late reply only while the hold on the
		// first answer runs, so past it the reply would never be collected.
		now := time.Now().UnixMilli()
		if receipt.ExpiresAt != 0 && now >= receipt.ExpiresAt {
			return threadtools.ReplyAck{}, work, errorsx.Public(threadtools.CodeInvalidRequest,
				"That request finished more than a day ago and its sender has stopped listening for a reply. "+useThreadSend("", "", "to reach it"), nil)
		}
		stored, collected, err := t.app.storeThreadReceiptLateReply(call.Token, text, now, t.answerAgent(call.Token, receipt.TargetThreadID))
		if err != nil {
			return threadtools.ReplyAck{}, work, err
		}
		if !stored {
			return threadtools.ReplyAck{}, work, errorsx.Public(threadtools.CodeInvalidRequest,
				"That request stopped accepting replies while this one was being written.", nil)
		}
		work = threadSettlementWork{token: call.Token, targetThread: receipt.TargetThreadID}
		work.wake, work.late = t.app.collectionWake(call.Token, collected)
		ack.Accepted, ack.State = true, threadtools.RequestFinished

	default:
		refusal := fmt.Sprintf("That request is %s and no longer takes a reply.", receipt.State)
		if receipt.State == store.ThreadReceiptErrored || receipt.State == store.ThreadReceiptInterrupted {
			// The thread may have done the work after all, in a later turn.
			if threadID, computerID, ok := t.requesterAddress(ctx, caller, receipt); ok {
				refusal += " " + useThreadSend(threadID, computerID, "to send your answer to its sender")
			}
		}
		return threadtools.ReplyAck{}, work, errorsx.Public(threadtools.CodeInvalidRequest, refusal, nil)
	}

	if updated, found, err := t.app.store.GetThreadRequestReceipt(call.Token); err == nil && found {
		ack.Revision = updated.Revision
	}
	return ack, work, nil
}

// useThreadSend is the sentence a thread_reply refusal ends with when
// thread_send still reaches the thread the reply was meant for: the address
// in the form thread_send takes, when the caller can use one.
func useThreadSend(threadID, computerID, purpose string) string {
	address := ""
	if threadID != "" {
		address = fmt.Sprintf(" with thread_id %q", threadID)
		if computerID != "" {
			address += fmt.Sprintf(" and computer_id %q", computerID)
		}
	}
	return "Use thread_send" + address + " " + purpose + "."
}

// notAskedRefusal is the refusal of a reply with a token this thread was
// not asked. A token for a request the caller made itself is usually a
// reply's token read back from its wake: the refusal says so, as
// CodeRequestNotYours wherever that request's receipt is, and, for a send
// or a spawn, how to answer that thread. Any other token gets code and text.
func (t threadToolsApp) notAskedRefusal(ctx context.Context, caller threadtools.Caller, token, code, text string) error {
	row, found, err := t.app.store.GetThreadRequest(token)
	if err != nil {
		log.Printf("thread tools: read request %s for a refused reply: %v", token, err)
	}
	if !found || row.LineageOnly || row.CallerThreadID != caller.ThreadID {
		return errorsx.Public(code, text, nil)
	}
	text = "That token is for a request this thread made, not one it was asked; thread_reply answers only the requests this thread was asked."
	if row.Kind == store.ThreadRequestSpawn || row.Kind == store.ThreadRequestSend {
		if threadID, computerID, ok := t.sendAddress(ctx, caller, row.TargetThreadID, row.TargetComputerID); ok {
			text += " " + useThreadSend(threadID, computerID, "to answer that thread")
		}
	}
	return errorsx.Public(threadtools.CodeRequestNotYours, text, nil)
}

// sendAddress is threadID on computerID as caller's thread_send would take
// it, and whether it would. A thread here is resolved as the tool resolves
// it for that caller (ResolveThreadRef: no other thread's ask copy, no
// assistant's thread while assistants are off), then as Send does
// (sendTarget: an assistant's past thread is its current one). A thread on
// another computer needs this computer's pairing with it; an offline one
// keeps its address.
func (t threadToolsApp) sendAddress(ctx context.Context, caller threadtools.Caller, threadID, computerID string) (string, string, bool) {
	if threadID == "" {
		return "", "", false
	}
	if t.remoteDestination(computerID) {
		pairing, paired := t.threadToolsPairing(computerID)
		return threadID, pairing.ID, paired
	}
	resolved, err := t.ResolveThreadRef(threadtools.WithCaller(ctx, caller), threadID)
	if err != nil || len(resolved.Matches) != 1 || resolved.Matches[0].ThreadID != threadID {
		return "", "", false
	}
	target, err := t.sendTarget(threadID)
	return target.ID, "", err == nil
}

// requesterAddress is where the thread that made receipt's request can be
// reached with thread_send from caller, the thread the request asked.
// ok is false where that cannot be done: from a hidden thread (an ask's
// read-only copy), to a requester here thread_send would refuse, or to one
// on a computer this one holds no pairing with.
func (t threadToolsApp) requesterAddress(ctx context.Context, caller threadtools.Caller, receipt store.ThreadRequestReceipt) (threadID, computerID string, ok bool) {
	self, err := t.app.store.GetThread(caller.ThreadID)
	if err != nil {
		log.Printf("thread tools: read replying thread %s: %v", caller.ThreadID, err)
		return "", "", false
	}
	if threadmode.IsHidden(self.Mode) {
		return "", "", false
	}
	row, local, err := t.app.localThreadRequest(receipt.Token)
	if err != nil {
		log.Printf("thread tools: read request %s for a refused reply: %v", receipt.Token, err)
		return "", "", false
	}
	if local {
		return t.sendAddress(ctx, caller, row.CallerThreadID, "")
	}
	// A deleted requester here takes its request rows with it, and its
	// receipt's thread is then found nowhere.
	return t.sendAddress(ctx, caller, receipt.SourceThreadID, receipt.SourceComputerID)
}

// dropScratchThreadForRequest deletes the hidden thread an ask was answered
// in, once the answer is stored somewhere that outlives it.
//
// A thread that is not a scratch fork of this request is left alone: a send
// and a spawn address threads the person owns, and settling a request is
// never a reason to delete one of those.
func (a *App) dropScratchThreadForRequest(token, threadID string) {
	if threadID == "" {
		return
	}
	row, found, err := a.store.GetScratchThread(threadID)
	if err != nil {
		log.Printf("thread tools: read scratch thread %s: %v", threadID, err)
		return
	}
	if !found || row.RequestToken != token {
		return
	}
	// The receipt is what a paired computer collects, and its thread
	// binding would cascade it away with the thread.
	if _, err := a.store.DetachThreadReceiptsFromThread(threadID); err != nil {
		log.Printf("thread tools: detach receipts from scratch thread %s: %v", threadID, err)
		return
	}
	if err := a.deleteThread(threadID); err != nil {
		log.Printf("thread tools: delete scratch thread %s for request %s: %v", threadID, token, err)
		return
	}
	// The row cascades with the thread; deleting it again is a no-op that
	// covers a thread already gone for another reason.
	if _, err := a.store.DeleteScratchThread(threadID); err != nil {
		log.Printf("thread tools: delete scratch row %s: %v", threadID, err)
	}
}

// replyArmsWake reports whether an explicit reply to one of row's caller's
// requests is owed to that caller as a message.
//
// It is, whether or not the caller asked to be notified: `notify` decides
// whether a caller hears that a turn ended without an answer, and a
// thread_reply is the answer. The one caller it is not owed to is a thread
// that cannot take it: one that is gone, that this computer may no longer
// run, or whose delete committed (store.CheckThreadDeliverable); one a
// delete only claimed takes it into its queue. An archived caller is
// refused by the statement that stores the reply
// (store.ThreadRequestSettlement.ArmWake), where an archive cannot slip in
// between the check and the write. The reply stays on the request either
// way, where `thread_status` returns it.
func (a *App) replyArmsWake(row store.ThreadRequest) bool {
	if row.Notify {
		return true
	}
	thread, err := a.store.GetThread(row.CallerThreadID)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		// Unknown is not "cannot take it". The delivery reads the thread
		// again and records why it failed if it does.
		log.Printf("thread tools: read caller %s of request %s: %v", row.CallerThreadID, row.Token, err)
		return true
	}
	return a.store.CheckThreadDeliverable(thread) == nil
}

// finishThreadRequestCollection decides how a stored settlement reaches the
// caller. It is the delivery half of collection, shared by the local doors
// above and the poller that collects from another computer, so a remote
// answer arrives exactly the way a local one does.
//
// A parked wait IS the delivery: it returns the answer in the reply to the
// call that is waiting, so no message is owed. The caller holds the token's
// settle lock, which is what makes that decision exclusive with a timing-out
// wait; the row is re-read under it because the settlement the caller just
// wrote, and any wake a wait armed while it was parked, are both part of what
// the decision reads.
func (a *App) finishThreadRequestCollection(token string, late bool) bool {
	row, found, err := a.store.GetThreadRequest(token)
	if err != nil {
		a.wakeRequestWaits(token)
		log.Printf("thread tools: read request %s for delivery: %v", token, err)
		return false
	}
	return a.collectionWakeOwed(token, found && row.Notify)
}

// collectionWakeOwed wakes the calls parked on token and reports whether
// its answer is owed as a message: its wake is armed (notify, read under the
// token's settle lock after the settlement was written) and no wait is
// parked on it to return it.
func (a *App) collectionWakeOwed(token string, notify bool) bool {
	a.wakeRequestWaits(token)
	return notify && !a.requestWaitActive(token)
}
