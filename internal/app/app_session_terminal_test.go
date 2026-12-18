package app

import (
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/triage"
)

func TestReplacementRetiresOnlyWrittenSends(t *testing.T) {
	t.Parallel()
	q := newCodexQueue(t)
	app, id := q.app, q.thread.ID
	live, _ := app.sessionManager().get(id)
	app.triageRouter().MarkThreadActive(id, live.Token)
	first, _ := queueHeldPersonMessage(t, app, id, "written")
	q.flush(t)
	if !q.sent(first) {
		t.Fatal("prompt was not written")
	}
	if err := app.store.UpdateTurnCompleted("turn-3", time.Now().UnixMilli(), "end_turn", "", "", ""); err != nil {
		t.Fatal(err)
	}
	next, _ := queueHeldPersonMessage(t, app, id, "waiting")
	holdFlushQueue(app)
	unlock := app.threadLocks().Lock(id)
	err := app.stopExistingSessionLocked(id)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	router := app.triageRouter()
	router.MarkThreadActive(id, "replacement")
	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventInit, ThreadID: id, SessionToken: "replacement", Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if router.HasPendingSendForThread(id) || router.HasInFlightTurnOrRound(id) {
		t.Fatal("the replacement inherited a pending send or turn")
	}
	if mem, row := q.queued(t, next); !mem || !row {
		t.Fatalf("lost waiting send: memory %t row %t", mem, row)
	}
	requireDraft(t, app, id, "written")
	if draft, err := app.GetDraft(id); err != nil || !draft.UnconfirmedSend {
		t.Fatalf("draft %+v: %v", draft, err)
	}
}

func TestStoppingSession(t *testing.T) {
	for _, outcome := range []string{"terminate", "completed", "replaced"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			a, _ := newAppForFlushQueueRPC(t)
			thread := newClaudeThreadForProviderCommandTest(t, a, "stop")
			id := thread.ID
			router := a.triageRouter()
			closed := 0
			router.MarkThreadActive(id, "old")
			a.sessionManager().put(id, session{Provider: thread.Provider, Token: "old", Session: &shutdownStubProviderSession{closeFn: func() error { closed++; return nil }}, Liveness: newSessionLiveness(time.Now())})
			handle := func(kind provider.EventKind) {
				t.Helper()
				if err := router.Handle(provider.ProviderEvent{Kind: kind, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "interrupted"}, ThreadID: id, SessionToken: "old", Timestamp: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			handle(provider.EventTurnStart)
			round, ok := router.ActiveTurnSnapshot(id)
			if !ok || round.Stopping {
				t.Fatalf("start %+v", round)
			}
			terminate := func(turn string) {
				t.Helper()
				if err := a.TerminateStoppingSession(t.Context(), id, turn, nil); err != nil {
					t.Fatal(err)
				}
			}
			terminate(round.TurnID)
			if closed != 0 {
				t.Fatal("terminated before Stop")
			}
			if err := a.InterruptTurn(id, nil); err != nil {
				t.Fatal(err)
			}
			live, err := a.GetThreadLiveState(id)
			if err != nil || live.ActiveTurn == nil || !live.ActiveTurn.Stopping || live.ActiveTurn.TurnID != round.TurnID {
				t.Fatalf("stopping turn %+v: %v", live.ActiveTurn, err)
			}
			terminate("stale")
			if closed != 0 {
				t.Fatal("terminated a different round")
			}
			want := 0
			switch outcome {
			case "completed":
				handle(provider.EventTurnComplete)
			case "replaced":
				router.MarkThreadActive(id, "new")
			case "terminate":
				want = 1
			}
			terminate(round.TurnID)
			terminate(round.TurnID)
			if closed != want {
				t.Fatalf("closed %d, want %d", closed, want)
			}
			if outcome == "terminate" && router.HasInFlightTurnOrRound(id) {
				t.Fatal("turn still open after terminating session")
			}
		})
	}
}

func TestReplacementRenewsSessionStop(t *testing.T) {
	t.Parallel()
	a, _ := newAppForFlushQueueRPC(t)
	thread := newClaudeThreadForProviderCommandTest(t, a, "rest")
	id := thread.ID
	router := a.triageRouter()
	register := func(token string) {
		router.MarkThreadActive(id, token)
		router.AdmitPostsSession(id, token)
		a.sessionManager().put(id, session{Provider: thread.Provider, Token: token, Session: &shutdownStubProviderSession{}, Liveness: newSessionLiveness(time.Now())})
	}
	register("old")
	held := a.acceptSessionStop(id)
	if held == nil {
		t.Fatal("no hold for the first session")
	}
	register("new")
	renewed := a.acceptStartedSessionStop(id, held)
	defer renewed.Release()
	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: id, SessionToken: "new", TurnIndex: 1, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if router.DecideTurnEnd(id, "new", nil, triage.NoPause) {
		t.Fatal("the session being stopped received a reminder")
	}
}

// A provider-initiated turn has no pending send to identify it until the
// event worker processes turn/start.
func TestStoppingSessionSamplesBufferedStart(t *testing.T) {
	t.Parallel()
	a, _ := newAppForFlushQueueRPC(t)
	thread := newClaudeThreadForProviderCommandTest(t, a, "buffered")
	id := thread.ID
	router := a.triageRouter()
	router.MarkThreadActive(id, "live")
	a.sessionManager().put(id, session{Provider: thread.Provider, Token: "live", Session: &shutdownStubProviderSession{}, Liveness: newSessionLiveness(time.Now())})
	if err := a.providerEvents.stall(id); err != nil {
		t.Fatal(err)
	}
	a.providerEvents.enqueue(id, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: id, SessionToken: "live", Timestamp: time.Now()}, func(evt provider.ProviderEvent) {
		if err := router.Handle(evt); err != nil {
			t.Error(err)
		}
	})
	done := make(chan error, 1)
	go func() { done <- a.InterruptTurn(id, nil) }()
	waitUntil(t, 3*time.Second, func() bool { return eventQueueHasWaiter(a, id) || len(done) != 0 })
	if err := a.providerEvents.releaseStall(id); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitProviderEvents(t, a, id)
	if round, ok := router.ActiveTurnSnapshot(id); !ok || !round.Stopping {
		t.Fatalf("missed queued start: %+v", round)
	}
}

func TestStoppingSessionRechecksAgentConsent(t *testing.T) {
	t.Parallel()
	f := newClaudeAgentKillFixture(t)
	id := f.thread.ID
	r := f.app.triageRouter()
	r.MarkThreadActive(id, "agent-kill")
	if err := f.app.InterruptTurn(id, nil); err != nil {
		t.Fatal(err)
	}
	round, ok := r.ActiveTurnSnapshot(id)
	if !ok || !round.Stopping {
		t.Fatalf("missing acknowledged round: %+v", round)
	}
	f.launchAgent(t, "late", "task-late", "")
	agents := requireRefusal(t, f.app.TerminateStoppingSession(t.Context(), id, round.TurnID, nil))
	if len(agents) != 1 || agents[0].TranscriptRootID != "late" {
		t.Fatalf("agents: %+v", agents)
	}
	if err := f.app.TerminateStoppingSession(t.Context(), id, round.TurnID, []string{"late"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.app.sessionManager().get(id); ok {
		t.Fatal("confirmed session survived")
	}
}

func TestStoppingSessionRequiresPersonalInterrupt(t *testing.T) {
	for _, stop := range []turnStop{stopByWorkflow(), stopByUser(nil).endingSession()} {
		f := newClaudeAgentKillFixture(t)
		id := f.thread.ID
		r := f.app.triageRouter()
		r.MarkThreadActive(id, "agent-kill")
		if err := f.app.interruptTurnCtx(t.Context(), id, stop); err != nil {
			t.Fatal(err)
		}
		if round, ok := r.ActiveTurnSnapshot(id); !ok || round.Stopping {
			t.Fatalf("unexpected stopping state: %+v", round)
		}
	}
}
