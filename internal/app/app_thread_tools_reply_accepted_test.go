package app

import (
	"testing"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// A target that answers before its request's send marks the receipt
// running (the provider started the turn as it took the message) settles the
// request with its reply, and the send's binding afterwards leaves the
// settled receipt as it is.
func TestThreadReplyBeforeTheSendBindsTheReceiptSettlesIt(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.mockClaudeHoldingTheTurn(t, "on it")
	target := f.plainThread(t)
	responder := f.targetIdentity(t, target.ID)
	const answer = "Done before the receipt was marked running."

	type replied struct {
		ack threadtools.ReplyAck
		err error
	}
	result := make(chan replied, 1)
	var receiptAtReply string
	f.app.sendStageFn = func(threadID, stage string) {
		if threadID != target.ID || stage != "persisted" {
			return
		}
		// The message's row is written and its provider write and binding
		// are next: the receipt is still accepted.
		receipts, err := f.app.store.ListThreadRequestReceiptsForThread(target.ID)
		if err != nil || len(receipts) != 1 {
			t.Errorf("receipts of the target at the send = %+v, %v; want one", receipts, err)
			result <- replied{}
			return
		}
		receiptAtReply = receipts[0].State
		token := receipts[0].Token
		go func() {
			ack, err := f.adapter().Reply(t.Context(), responder, threadtools.ReplyCall{Token: token, Text: answer})
			result <- replied{ack: ack, err: err}
		}()
		// The reply's settlement lands, or the reply is refused, before the
		// send goes on; what runs after its response may wait on the send's
		// locks, so the reply's return is not waited for here.
		deadline := time.After(10 * time.Second)
		for {
			select {
			case early := <-result:
				result <- early
				return
			case <-deadline:
				t.Error("the reply neither settled the receipt nor returned")
				return
			case <-time.After(5 * time.Millisecond):
			}
			if row, found, err := f.app.store.GetThreadRequestReceipt(token); err == nil && found && row.State != store.ThreadReceiptAccepted {
				return
			}
		}
	}

	ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: target.ID, Message: "answer as soon as you read this"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	var got replied
	select {
	case got = <-result:
	case <-time.After(10 * time.Second):
		t.Fatal("the reply did not return")
	}
	if receiptAtReply != store.ThreadReceiptAccepted {
		t.Fatalf("receipt at the reply = %q, want accepted", receiptAtReply)
	}
	if got.err != nil {
		t.Fatalf("Reply while the receipt is accepted: %v", got.err)
	}
	if !got.ack.Accepted || got.ack.State != threadtools.RequestReplied {
		t.Fatalf("reply ack = %+v, want accepted and replied", got.ack)
	}
	// The send's binding ran after the reply and moved nothing.
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptReplied || string(receipt.Answer) != answer {
		t.Fatalf("receipt after the send = %+v, want replied with the answer", receipt)
	}
	row := f.awaitRequestState(t, ack.Token, store.ThreadRequestReplied)
	if string(row.Answer) != answer {
		t.Fatalf("request answer = %q, want %q", row.Answer, answer)
	}
	// The binding after the reply armed no gate. The turn is still open, so
	// only the binding could have left one, and a session that now ends
	// before the turn does would never drop it.
	if tokens, running := f.app.runningReceiptTokens(target.ID); running {
		t.Fatalf("gates after the send = %v, want none for a replied receipt", tokens)
	}
	live, ok := f.app.sessionManager().get(target.ID)
	if !ok {
		t.Fatal("the target has no session")
	}
	userRow := f.userRow(t, target.ID, ack.Token)
	f.adapter().markRequestDispatched(ack.Token, target.ID, live.Token, userRow.ID)
	f.app.bindRequestDelivery(ack.Token, target.ID, live.Token, userRow.ID, userRow.TurnIndex, true)
	f.app.rebindRequestDelivery(ack.Token, target.ID, live.Token, userRow.ID, userRow.TurnIndex, userRow.TurnIndex+1, false)
	if tokens, running := f.app.runningReceiptTokens(target.ID); running {
		t.Fatalf("gates after a late dispatch and delivery = %v, want none for a replied receipt", tokens)
	}
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptReplied {
		t.Fatalf("receipt after a late dispatch and delivery = %q, want replied", receipt.State)
	}
	// The same reply again is the same reply; another thread's is refused.
	if again, err := f.adapter().Reply(t.Context(), responder, threadtools.ReplyCall{Token: ack.Token, Text: answer}); err != nil || again.State != threadtools.RequestReplied {
		t.Fatalf("repeated reply = %+v, %v; want the same reply", again, err)
	}
	if _, err := f.adapter().Reply(t.Context(), f.callerIdentity(), threadtools.ReplyCall{Token: ack.Token, Text: answer}); err == nil {
		t.Fatal("a reply from a thread the request was not addressed to was accepted")
	}
}

// A session that ends before its turn does drops the gate of a receipt that
// settled meanwhile, as a turn end would: a scratch ask's thread closes with
// its session and has no later turn to drop it.
func TestASessionEndDropsTheGateOfASettledReceipt(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.mockClaudeHoldingTheTurn(t, "starting on it")
	ack := f.runningRequest(t, "say when you have it")
	live, ok := f.app.sessionManager().get(ack.ThreadID)
	if !ok {
		t.Fatal("the target has no session")
	}
	if _, err := f.adapter().Reply(t.Context(), f.targetIdentity(t, ack.ThreadID), threadtools.ReplyCall{Token: ack.Token, Text: "have it"}); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	// A gate left for the settled receipt, as a delivery that armed it
	// before its settlement read the row would leave one.
	if !f.app.noteReceiptRunning(ack.ThreadID, ack.Token, live.Token) {
		t.Fatal("noteReceiptRunning refused the session")
	}

	if !f.app.settleReceiptsForEndedSession(ack.ThreadID, live.Token) {
		t.Fatal("the session-end pass reported a failure")
	}
	if tokens, running := f.app.runningReceiptTokens(ack.ThreadID); running {
		t.Fatalf("gates after the session ended = %v, want none", tokens)
	}
}
