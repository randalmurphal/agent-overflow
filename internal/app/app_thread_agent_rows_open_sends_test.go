package app

// The open sends one caller has to one thread it did not spawn are one
// Agents row, and a Stop of that row stops them all (store.OpenSendGroup).

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// openSendTarget is a thread nobody spawned, held in a turn, and the
// fixture's file that says an interrupt reached its provider.
type openSendTarget struct {
	*requestFixture
	thread      store.Thread
	interrupted string
}

// newOpenSendTarget is a peer whose turn the first send opens and holds.
func newOpenSendTarget(t *testing.T) *openSendTarget {
	t.Helper()
	f := newRequestFixture(t)
	return &openSendTarget{requestFixture: f, interrupted: f.mockClaudeRecordingInterrupts(t, "on it"), thread: f.plainThread(t)}
}

// own sends caller's message to the idle peer, which opens its turn.
func (o *openSendTarget) own(t *testing.T, caller string, notify bool) string {
	t.Helper()
	ack, err := o.adapter().Send(t.Context(), o.targetIdentity(t, caller), threadtools.SendCall{
		ThreadID: o.thread.ID, Message: "check the changelog", Notify: notify,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		receipt := o.receipt(t, ack.Token)
		return receipt.State == store.ThreadReceiptRunning && receipt.TurnID != "" && receipt.OwnTurn && o.openTurn() >= 0
	})
	if row := o.request(t, ack.Token); row.RunToken != "" {
		t.Fatalf("send %+v; the test needs one that tracks no run", row)
	}
	return ack.Token
}

// steer records caller's send that joined the peer's running turn, which it
// does not own.
func (o *openSendTarget) steer(t *testing.T, caller, token string, notify bool) string {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := o.app.store.InsertThreadRequest(store.ThreadRequest{
		Token: token, CallerThreadID: caller, Kind: store.ThreadRequestSend, TargetThreadID: o.thread.ID, Notify: notify,
		State: store.ThreadRequestAccepted, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("InsertThreadRequest: %v", err)
	}
	if _, _, err := o.app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: token, OwnerDeviceID: threadReceiptLocalOwner, SourceThreadID: caller,
		Kind: store.ThreadRequestSend, TargetThreadID: o.thread.ID, CreatedAt: now,
	}); err != nil {
		t.Fatalf("AcceptThreadRequestReceipt: %v", err)
	}
	if o.openTurn() < 0 {
		t.Fatal("the peer has no turn running to steer into")
	}
	turn := threadRequestTurnKey(o.thread.ID, o.openTurn())
	if bound, err := o.app.store.BindThreadReceiptTurn(token, "u:"+token, turn, false); err != nil || !bound {
		t.Fatalf("BindThreadReceiptTurn = %v, %v", bound, err)
	}
	o.app.noteReceiptRunning(o.thread.ID, token, testSessionToken(o.app, o.thread.ID))
	return token
}

// openTurn is the index of the peer's running turn, negative for none.
func (o *openSendTarget) openTurn() int {
	return o.app.triageRouter().OpenTurnIndex(o.thread.ID)
}

func (o *openSendTarget) turnOpen(t *testing.T) bool {
	t.Helper()
	_, open, err := o.app.store.GetActiveTurn(o.thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	return open
}

// wasInterrupted is whether an interrupt reached the peer's provider.
func (o *openSendTarget) wasInterrupted() bool {
	_, err := os.Stat(o.interrupted)
	return err == nil
}

// assertUserStopped checks that token settled as the person's Stop.
func (o *openSendTarget) assertUserStopped(t *testing.T, token string, notify bool) {
	t.Helper()
	row := o.request(t, token)
	if row.State != store.ThreadRequestCancelled || string(row.Answer) != threadRequestUserStop || row.Notify != notify {
		t.Fatalf("%s = %s %q, notify %v; want it cancelled by the user with notify %v", token, row.State, row.Answer, row.Notify, notify)
	}
}

// atInterrupt records what each interrupt of the peer's turn finds tokens
// settled as, read once the Stop is accepted and before the provider is
// told, when the turn's end could still settle them itself.
func (o *openSendTarget) atInterrupt(t *testing.T, tokens ...string) (read func() [][]string) {
	t.Helper()
	var mu sync.Mutex
	var seen [][]string
	o.app.stopAcceptedForTest = func(threadID string) {
		if threadID != o.thread.ID {
			return
		}
		var states []string
		for _, token := range tokens {
			row, _, err := o.app.store.GetThreadRequest(token)
			if err != nil {
				t.Errorf("read %s at the interrupt: %v", token, err)
			}
			states = append(states, row.State)
		}
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, states)
	}
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// bothCancelledOnce is atInterrupt's record of one interrupt sent after both
// sends had settled cancelled.
var bothCancelledOnce = [][]string{{store.ThreadRequestCancelled, store.ThreadRequestCancelled}}

func assertOneOpenRow(t *testing.T, f *requestFixture, caller, token string) ThreadAgentRow {
	t.Helper()
	open := f.openRows(t, caller)
	if len(open) != 1 || open[0].Token != token {
		t.Fatalf("open rows %v; want %s alone", agentRowTokens(open), token)
	}
	if got := f.workerSummary(t, caller); got.Open != 1 {
		t.Fatalf("summary %+v; want the one thread counted", got)
	}
	return open[0]
}

// A thread sent to twice, the second message steered into the turn the first
// opened, is one open row, and its Stop cuts that turn whichever request the
// Stop names or owns the turn: the row's own, the hidden follow-up, or a
// quiet send that is no row at all. Every open send of the caller's to the
// thread settles as the person's Stop, with each wake as it was, before the
// turn is cut, whose end would settle a send still in it interrupted. The
// Stop reports one agent and one turn. A second Stop finds it ended.
func TestAStopOfAThreadSentToTwiceCutsTheTurnEitherOwns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		quietOwner bool
		press      func(owner, steer string) string
	}{
		{"Stop of the row", false, func(owner, _ string) string { return owner }},
		{"Stop naming the follow-up", false, func(_, steer string) string { return steer }},
		{"Stop of the row beside a quiet owner", true, func(_, steer string) string { return steer }},
		{"Stop All", false, nil},
		{"Stop All beside a quiet owner", true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOpenSendTarget(t)
			caller := o.caller.ID
			owner := o.own(t, caller, !c.quietOwner)
			steer := o.steer(t, caller, "steer", true)
			shown := owner
			if c.quietOwner {
				shown = steer
			}
			assertOneOpenRow(t, o.requestFixture, caller, shown)
			atInterrupt := o.atInterrupt(t, owner, steer)

			pressed := shown
			var stop ThreadAgentStop
			if c.press == nil {
				stops, err := o.app.StopThreadAgentRows(t.Context(), caller)
				if err != nil || len(stops) != 1 {
					t.Fatalf("StopThreadAgentRows = %+v, %v; want one result for the one row", stops, err)
				}
				stop = stops[0]
			} else {
				pressed = c.press(owner, steer)
				var err error
				if stop, err = o.app.StopThreadAgentRow(t.Context(), caller, pressed); err != nil {
					t.Fatalf("StopThreadAgentRow: %v", err)
				}
			}
			if want := (ThreadAgentStop{Token: pressed, Outcome: threadAgentStopped, Interrupted: true}); !reflect.DeepEqual(stop, want) {
				t.Fatalf("stop = %+v; want %+v", stop, want)
			}
			if got := atInterrupt(); !reflect.DeepEqual(got, bothCancelledOnce) {
				t.Fatalf("the sends at each interrupt of the turn = %v; want one, both cancelled", got)
			}
			waitUntil(t, 10*time.Second, o.wasInterrupted)
			o.assertUserStopped(t, owner, !c.quietOwner)
			o.assertUserStopped(t, steer, true)
			if open := o.openRows(t, caller); len(open) != 0 {
				t.Fatalf("open rows after the Stop: %v", agentRowTokens(open))
			}
			for _, token := range []string{owner, steer} {
				if again, err := o.app.StopThreadAgentRow(t.Context(), caller, token); err != nil || !reflect.DeepEqual(again, ThreadAgentStop{Token: token, Outcome: threadAgentEnded}) {
					t.Fatalf("a second Stop of %s = %+v, %v; want ended", token, again, err)
				}
			}
			// The wakes the Stop queued for the caller are incoming messages,
			// which a Stop All withdraws; no row is left to it.
			stops, err := o.app.StopThreadAgentRows(t.Context(), caller)
			if err != nil || slices.ContainsFunc(stops, func(stop ThreadAgentStop) bool { return !stop.Incoming }) {
				t.Fatalf("a second Stop All = %+v, %v; want no row left", stops, err)
			}
		})
	}
}

// When every send of the caller's joined a turn another thread's request
// opened, the Stop cancels them and leaves that turn and request running.
func TestAStopOfSteersLeavesAnotherThreadsTurnRunning(t *testing.T) {
	t.Parallel()
	o := newOpenSendTarget(t)
	stranger := o.plainThread(t)
	theirs := o.own(t, stranger.ID, true)
	first, second := o.steer(t, o.caller.ID, "steer-a", true), o.steer(t, o.caller.ID, "steer-b", true)
	assertOneOpenRow(t, o.requestFixture, o.caller.ID, first)

	stop, err := o.app.StopThreadAgentRow(t.Context(), o.caller.ID, first)
	if err != nil || !reflect.DeepEqual(stop, ThreadAgentStop{Token: first, Outcome: threadAgentStopped}) {
		t.Fatalf("StopThreadAgentRow = %+v, %v; want the sends stopped and no turn cut", stop, err)
	}
	o.assertUserStopped(t, first, true)
	o.assertUserStopped(t, second, true)
	if row := o.request(t, theirs); threadRequestSettled(row) || !o.turnOpen(t) {
		t.Fatalf("the other thread's request = %s, its turn open %v; want both left running", row.State, o.turnOpen(t))
	}
	assertOneOpenRow(t, o.requestFixture, stranger.ID, theirs)
}

// A Stop acts on the sends open when it was pressed: one made to the thread
// after that read stays open, becomes the row, and is not reached by a
// Stop that still names a send the first one settled.
func TestAStopLeavesASendMadeAfterItWasPressed(t *testing.T) {
	t.Parallel()
	for _, all := range []bool{false, true} {
		name := "Stop"
		if all {
			name = "Stop All"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := newOpenSendTarget(t)
			stranger := o.plainThread(t)
			o.own(t, stranger.ID, true)
			caller := o.caller.ID
			first, second := o.steer(t, caller, "steer-a", true), o.steer(t, caller, "steer-b", true)
			made := false
			o.app.agentStopCapturedForTest = func(threadID string) {
				if threadID == caller && !made {
					made = true
					o.steer(t, caller, "late", true)
				}
			}
			if all {
				stops, err := o.app.StopThreadAgentRows(t.Context(), caller)
				if err != nil || len(stops) != 1 || stops[0].Token != first || stops[0].Outcome != threadAgentStopped {
					t.Fatalf("StopThreadAgentRows = %+v, %v", stops, err)
				}
			} else if stop, err := o.app.StopThreadAgentRow(t.Context(), caller, first); err != nil || stop.Outcome != threadAgentStopped {
				t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
			}
			if !made {
				t.Fatal("the Stop read nothing before it stopped; the test needs the send made between the two")
			}
			o.assertUserStopped(t, first, true)
			o.assertUserStopped(t, second, true)
			assertOneOpenRow(t, o.requestFixture, caller, "late")
			if stop, err := o.app.StopThreadAgentRow(t.Context(), caller, first); err != nil || stop.Outcome != threadAgentEnded {
				t.Fatalf("a Stop of the settled send = %+v, %v; want ended", stop, err)
			}
			assertOneOpenRow(t, o.requestFixture, caller, "late")
		})
	}
}

// An agent's thread_cancel names one token and stops that request alone: the
// follow-up's cancel leaves the first send, its turn and the row.
func TestThreadCancelOfAFollowUpLeavesTheOtherSend(t *testing.T) {
	t.Parallel()
	o := newOpenSendTarget(t)
	owner := o.own(t, o.caller.ID, true)
	steer := o.steer(t, o.caller.ID, "steer", true)
	report, err := o.adapter().Cancel(t.Context(), o.callerIdentity(), threadtools.CancelCall{Token: steer})
	if err != nil || report.Effect != threadtools.EffectLeftRunning {
		t.Fatalf("Cancel = %+v, %v; want the turn left running", report, err)
	}
	if row := o.request(t, steer); row.State != store.ThreadRequestCancelled || row.Notify {
		t.Fatalf("the follow-up = %+v; want it cancelled by its sender", row)
	}
	if !o.turnOpen(t) {
		t.Fatal("the cancel of the follow-up ended the turn")
	}
	assertOneOpenRow(t, o.requestFixture, o.caller.ID, owner)
}

// A worker that sent to one thread twice nests one row for it: a Stop of
// that row from the thread above stops both sends, and a Stop of the worker
// counts them as one agent of its own, their wakes disarmed. Either cancels
// both before it cuts the turn.
func TestAWorkersSendsToOneThreadNestAndStopAsOne(t *testing.T) {
	t.Parallel()
	for _, nested := range []bool{true, false} {
		name := "Stop of the worker"
		if nested {
			name = "Stop of the nested row"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := newOpenSendTarget(t)
			worker := o.runningRequest(t, "lead the fix")
			owner := o.own(t, worker.ThreadID, true)
			steer := o.steer(t, worker.ThreadID, "steer", true)
			if got, want := agentRowTokens(o.agentRows(t, o.caller.ID).Rows), []string{worker.Token, owner}; !slices.Equal(got, want) {
				t.Fatalf("rows %v; want the worker and its one nested row %v", got, want)
			}
			atInterrupt := o.atInterrupt(t, owner, steer)
			pressed, want := worker.Token, 1
			if nested {
				pressed, want = steer, 0
			}
			stop, err := o.app.StopThreadAgentRow(t.Context(), o.caller.ID, pressed)
			if err != nil || stop.Token != pressed || stop.Outcome != threadAgentStopped || stop.Nested != want || len(stop.Failures) != 0 {
				t.Fatalf("StopThreadAgentRow = %+v, %v; want %d nested", stop, err, want)
			}
			if got := atInterrupt(); !reflect.DeepEqual(got, bothCancelledOnce) {
				t.Fatalf("the sends at each interrupt of the turn = %v; want one, both cancelled", got)
			}
			o.assertUserStopped(t, owner, nested)
			o.assertUserStopped(t, steer, nested)
			if row := o.request(t, worker.Token); threadRequestSettled(row) == nested {
				t.Fatalf("the worker's spawn = %s", row.State)
			}
		})
	}
}

// A row whose own send is still queued reads as running while a later send of
// the caller's to the thread runs, a quiet one included, in the listing and
// in a read by name, and is queued again once that one settles.
func TestARowReadsRunningWhileAnyOfItsSendsRuns(t *testing.T) {
	t.Parallel()
	for _, notify := range []bool{true, false} {
		t.Run(fmt.Sprintf("later send owed a wake %v", notify), func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			peer, caller := f.plainThread(t), f.caller.ID
			for _, row := range []store.ThreadRequest{
				{Token: "older", Notify: true, CreatedAt: 1_000},
				{Token: "newer", Notify: notify, CreatedAt: 2_000},
			} {
				row.CallerThreadID, row.Kind, row.TargetThreadID, row.State = caller, store.ThreadRequestSend, peer.ID, store.ThreadRequestAccepted
				if err := f.app.store.InsertThreadRequest(row); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(state string) {
				t.Helper()
				row := assertOneOpenRow(t, f, caller, "older")
				named, err := f.app.GetThreadAgentRows(t.Context(), caller, []string{"older"})
				if err != nil || len(named) != 1 || !named[0].Listed {
					t.Fatalf("GetThreadAgentRows = %+v, %v; want the row", named, err)
				}
				if row.State != state || named[0].Row.State != state {
					t.Fatalf("the row reads %s listed and %s by name; want %s", row.State, named[0].Row.State, state)
				}
			}
			expect(threadtools.RequestAccepted)
			f.watchAgentRows()
			before := f.callerAgentFrames(t, caller)
			if moved, err := f.app.store.AdvanceThreadRequestState("newer", store.ThreadRequestAccepted, store.ThreadRequestRunning); err != nil || !moved {
				t.Fatalf("AdvanceThreadRequestState = %v, %v", moved, err)
			}
			f.awaitCallerFrame(t, caller, before)
			expect(threadtools.RequestRunning)
			if settled, err := f.app.store.SettleThreadRequest("newer", store.ThreadRequestOpenStates(), store.ThreadRequestSettlement{
				State: store.ThreadRequestFinished, AnswerKind: store.ThreadAnswerFinal, SettledAt: time.Now().UnixMilli(),
			}); err != nil || !settled {
				t.Fatalf("SettleThreadRequest = %v, %v", settled, err)
			}
			expect(threadtools.RequestAccepted)
		})
	}
}

// The same on a paired computer, which reports each send by its token: the
// older one it has not confirmed says nothing of the thread, so the row
// takes the running one's reading, its prompt included, over running.
func TestAnUnconfirmedRowReadsItsRunningSendThere(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	const computer, thread = "linked-computer", "peer-thread"
	holdPairing(t, f.app, computer)
	for i, token := range []string{"older", "newer"} {
		if err := f.app.store.InsertThreadRequest(store.ThreadRequest{
			Token: token, CreatedAt: int64(1_000 * (i + 1)), CallerThreadID: f.caller.ID, Kind: store.ThreadRequestSend, State: store.ThreadRequestUnconfirmed,
			TargetComputerID: computer, TargetThreadID: thread, Notify: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	report := func(token string, answer ThreadPeerRequest) {
		t.Helper()
		answer.Known, answer.TargetThreadID = true, thread
		if _, err := f.app.applyThreadPeerRequest(token, computer, answer, threadPeerHearing{at: time.Now(), admissionMarked: true}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(state string, needYou int) {
		t.Helper()
		if row := assertOneOpenRow(t, f, f.caller.ID, "older"); row.State != state {
			t.Fatalf("the row reads %s; want %s", row.State, state)
		}
		if got := f.workerSummary(t, f.caller.ID); got.NeedYou != needYou {
			t.Fatalf("summary %+v; want %d waiting on the person", got, needYou)
		}
	}
	expect(threadtools.RequestUnconfirmed, 0)
	report("newer", ThreadPeerRequest{State: store.ThreadReceiptRunning})
	expect(threadtools.RequestRunning, 0)
	report("newer", ThreadPeerRequest{State: store.ThreadReceiptRunning, Blocked: true})
	expect(threadtools.RequestBlocked, 1)
	report("newer", ThreadPeerRequest{State: store.ThreadReceiptFinished, Revision: 1, SettledAt: time.Now().UnixMilli()})
	expect(threadtools.RequestUnconfirmed, 0)
	report("older", ThreadPeerRequest{State: store.ThreadReceiptRunning})
	expect(threadtools.RequestRunning, 0)
}

// The one row reads the thread as it stands: blocked on its approval and
// counted once as waiting on the person, running again with its latest tool
// call once that is answered.
func TestOneRowForTwoSendsShowsTheThreadsPromptAndActivity(t *testing.T) {
	t.Parallel()
	o := newOpenSendTarget(t)
	o.watchAgentRows()
	owner := o.own(t, o.caller.ID, true)
	o.steer(t, o.caller.ID, "steer", true)
	workerToolCall(t, o.app, o.thread.ID, "call", "make test")
	waitUntil(t, 10*time.Second, func() bool {
		return strings.Contains(assertOneOpenRow(t, o.requestFixture, o.caller.ID, owner).Activity, "make test")
	})
	workerEvent(t, o.app, o.thread.ID, provider.ProviderEvent{Kind: provider.EventApprovalRequest, ItemID: "approve"},
		map[string]any{"requestId": "approve", "toolName": "Bash", "input": map[string]any{"command": "make deploy"}})
	waitUntil(t, 10*time.Second, func() bool {
		return len(o.app.triageRouter().PendingInteractiveRequests(o.thread.ID).Approvals) == 1
	})
	row := assertOneOpenRow(t, o.requestFixture, o.caller.ID, owner)
	if row.State != threadtools.RequestBlocked || row.BlockedOn != "approval" {
		t.Fatalf("row %+v; want it blocked on the approval", row)
	}
	if got := o.workerSummary(t, o.caller.ID); got.NeedYou != 1 {
		t.Fatalf("summary %+v; want the one thread waiting on the person", got)
	}
}

// What the requests of one row did is one result: stopped when any of them
// was, else failed when any failed, every failure named, and none of them
// counted as an agent below the row.
func TestFoldAgentStops(t *testing.T) {
	t.Parallel()
	stopped := ThreadAgentStop{Token: "a", Outcome: threadAgentStopped}
	cut := ThreadAgentStop{Token: "b", Outcome: threadAgentStopped, Interrupted: true}
	ended := ThreadAgentStop{Token: "c", Outcome: threadAgentEnded}
	failed := ThreadAgentStop{Token: "d", Outcome: threadAgentFailed, Failures: []string{"one"}}
	failedToo := ThreadAgentStop{Token: "e", Outcome: threadAgentFailed, Failures: []string{"two"}}
	for _, c := range []struct {
		stops []ThreadAgentStop
		want  ThreadAgentStop
	}{
		{[]ThreadAgentStop{ended}, ThreadAgentStop{Outcome: threadAgentEnded}},
		{[]ThreadAgentStop{stopped, cut, ended}, ThreadAgentStop{Outcome: threadAgentStopped, Interrupted: true}},
		{[]ThreadAgentStop{failed, stopped, failedToo}, ThreadAgentStop{Outcome: threadAgentStopped, Failures: []string{"one", "two"}}},
		{[]ThreadAgentStop{ended, failed, ended}, ThreadAgentStop{Outcome: threadAgentFailed, Failures: []string{"one"}}},
		{[]ThreadAgentStop{{Outcome: threadAgentStopped, Background: 2, Nested: 3}}, ThreadAgentStop{Outcome: threadAgentStopped, Background: 2, Nested: 3}},
	} {
		c.want.Token = "row"
		if got := foldAgentStops("row", c.stops); !reflect.DeepEqual(got, c.want) {
			t.Errorf("fold of %+v = %+v; want %+v", c.stops, got, c.want)
		}
	}
}

// Two open sends to one thread on a paired computer are one row here. A Stop
// of it, or a Stop All, cancels each there by its token and cuts the turn, so
// each settles: the turn's owner cancelled, and the send that joined it
// cancelled, or interrupted when the turn ended between the two calls. A
// send that computer could not cancel is named in the one result beside what
// was stopped, and one its agent answered first keeps that answer.
func TestSendsToOneThreadOnAPairedComputerStopAsOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                  string
		all, refuse, answered bool
	}{{name: "Stop"}, {name: "Stop All", all: true}, {name: "one refused there", refuse: true}, {name: "one answered first", answered: true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			pair := newReachPair(t)
			holding := [][]string{{
				mockClaudeInitLine,
				`{"type":"assistant","message":{"id":"msg-hold","role":"assistant","content":[{"type":"text","text":"working"}]}}`,
			}}
			installMockClaudeTurns(t, pair.dest, holding)
			installMockClaudeTurns(t, pair.source, holding)
			target := reachThread(t, pair.dest, uuid.NewString(), "Remote peer")
			first := pair.sendThere(t, target.ID, "check the changelog")
			waitUntil(t, 10*time.Second, func() bool {
				receipt := pair.receipt(t, first.Token)
				return receipt.State == store.ThreadReceiptRunning && receipt.OwnTurn
			})
			second := pair.sendThere(t, target.ID, "and the migration notes")

			listing, err := pair.source.ListThreadAgentRows(t.Context(), pair.caller.ID)
			if err != nil || !slices.Equal(agentRowTokens(listing.Rows), []string{first.Token}) || listing.Rows[0].ComputerID != pair.computer {
				t.Fatalf("rows %+v, %v; want the first send alone", listing.Rows, err)
			}
			if c.refuse {
				execOnStore(t, pair.destDBPath, `CREATE TRIGGER refuse_cancel BEFORE UPDATE OF state ON thread_request_receipts
					WHEN OLD.token = '`+second.Token+`' BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`)
			}
			if c.answered {
				pair.source.agentStopCapturedForTest = func(string) {
					destID, _ := pair.dest.backendIdentity()
					if _, err := (threadToolsApp{app: pair.dest}).Reply(t.Context(),
						threadtools.Caller{ThreadID: target.ID, ComputerID: destID, ComputerName: "destination"},
						threadtools.ReplyCall{Token: second.Token, Text: "The notes are fine."}); err != nil {
						t.Errorf("Reply there: %v", err)
					}
				}
			}
			var stop ThreadAgentStop
			if c.all {
				stops, err := pair.source.StopThreadAgentRows(t.Context(), pair.caller.ID)
				if err != nil || len(stops) != 1 {
					t.Fatalf("StopThreadAgentRows = %+v, %v; want one result", stops, err)
				}
				stop = stops[0]
			} else if stop, err = pair.source.StopThreadAgentRow(t.Context(), pair.caller.ID, first.Token); err != nil {
				t.Fatal(err)
			}
			wantFailures := 0
			if c.refuse {
				wantFailures = 1
			}
			if stop.Token != first.Token || stop.Outcome != threadAgentStopped || !stop.Interrupted || stop.Nested != 0 || len(stop.Failures) != wantFailures {
				t.Fatalf("stop = %+v; want one agent stopped with its turn and %d failures", stop, wantFailures)
			}
			if got := pair.receipt(t, first.Token).State; got != store.ThreadReceiptCancelled {
				t.Fatalf("the first send there = %s; want cancelled", got)
			}
			want := []string{store.ThreadReceiptCancelled, store.ThreadReceiptInterrupted}
			switch {
			case c.refuse:
				want = store.ThreadReceiptOpenStates()
			case c.answered:
				want = []string{store.ThreadReceiptReplied}
			}
			if got := pair.receipt(t, second.Token).State; !slices.Contains(want, got) {
				t.Fatalf("the second send there = %s; want one of %v", got, want)
			}
			waitUntil(t, 10*time.Second, func() bool {
				return threadRequestSettled(pair.request(t, first.Token)) && threadRequestSettled(pair.request(t, second.Token)) != c.refuse
			})
			if row := pair.request(t, second.Token); c.answered && string(row.Answer) != "The notes are fine." {
				t.Fatalf("the answered send here = %s %q; want its answer", row.State, row.Answer)
			}
		})
	}
}
