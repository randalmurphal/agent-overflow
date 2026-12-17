package triage

import (
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// postsDeferralThread is t1 with token's session open on turn 0, a posts
// session when posts is true.
func postsDeferralThread(t *testing.T, token string, posts bool) (*Router, *store.Store, *emissionLog) {
	t.Helper()
	r, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", token)
	if posts {
		r.AdmitPostsSession("t1", token)
	}
	startTurnOf(t, r, "t1", token, 0)
	emissions.reset()
	return r, st, emissions
}

func softCloseOf(token, amid string) provider.ProviderEvent {
	evt := softCloseEvent(amid, time.Now())
	evt.SessionToken = token
	return evt
}

func frame(t *testing.T, r *Router, evt provider.ProviderEvent) FrameResult {
	t.Helper()
	result, err := r.HandleSessionFrame(evt)
	if err != nil {
		t.Fatalf("%s: %v", evt.Kind, err)
	}
	return result
}

func turnsCompleted(emissions *emissionLog) int {
	return len(filterEmissions(emissions.snapshot(), "provider:turn_completed"))
}

// A Claude soft close of a posts turn that has neither posted nor ended
// quiet is deferred: the host is told, no round ends, the turn stays open
// and is the one the turn-end check reminds, and its continuation's post
// is taken in it. The next soft close, of a turn that posted, settles it
// as any soft close does. Other frames report no deferral.
func TestASoftCloseOfAPostsTurnWithoutOutputIsDeferred(t *testing.T) {
	r, st, emissions := postsDeferralThread(t, "posts", true)
	if got := frame(t, r, softCloseOf("posts", "msg_1")); !got.TurnEndDeferred || !got.Current {
		t.Fatalf("soft close result %+v, want a deferral", got)
	}
	if n := turnsCompleted(emissions); n != 0 {
		t.Fatalf("turn_completed emissions = %d, want none", n)
	}
	if open, ok := r.openTurnIndex("t1"); !ok || open != 0 {
		t.Fatalf("open turn %d/%v, want turn 0", open, ok)
	}
	if completedAt(turnZeroRow(t, st)) != 0 {
		t.Fatal("the deferred turn's row was settled")
	}
	if !r.DecideTurnEnd("t1", "posts", nil, NoPause) {
		t.Fatal("the deferred turn was not reminded")
	}

	if got := frame(t, r, outputToolStart("t1", "posts", "toolu_post", "thread_post", "")); got.TurnEndDeferred {
		t.Fatal("a tool start reported a deferral")
	}
	if result, err := r.PublishPost(t.Context(), "t1", "posts", Post{Caller: provider.ToolCaller{ToolUse: "toolu_post"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("the continuation's post: %+v, %v", result, err)
	}
	if got := frame(t, r, softCloseOf("posts", "msg_2")); got.TurnEndDeferred {
		t.Fatal("the soft close of a turn that posted was deferred")
	}
	turn := turnZeroRow(t, st)
	if n := turnsCompleted(emissions); n != 1 || completedAt(turn) == 0 || turn.AssistantMessageID != "msg_2" {
		t.Fatalf("turn_completed %d, row %+v; want the second soft close to settle it", n, turn)
	}
}

// A deferral is the answer of the frame that deferred: another frame of
// the thread handled before that frame returns (here from inside it)
// neither takes it nor reports it.
func TestADeferralIsReportedOnlyByItsOwnFrame(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "posts", true)
	var inner FrameResult
	r.SetEventHook(func(evt provider.ProviderEvent) {
		if _, soft := evt.TurnComplete.(*provider.SoftRoundCloseMeta); !soft {
			return
		}
		inner = frame(t, r, provider.ProviderEvent{Kind: provider.EventNotification, ThreadID: "t1", SessionToken: "posts",
			Content: "between", Timestamp: time.Now()})
	})
	if got := frame(t, r, softCloseOf("posts", "msg_1")); !got.TurnEndDeferred {
		t.Fatalf("soft close result %+v, want a deferral", got)
	}
	if inner.TurnEndDeferred {
		t.Fatal("the frame handled in between reported the deferral")
	}
}

// A soft close is deferred only for a posts turn without output: a turn
// that ended quiet, and a session that is not a posts session, settle at
// it as today.
func TestOnlyAnUnresolvedPostsTurnDefersItsSoftClose(t *testing.T) {
	for name, setup := range map[string]func(r *Router){
		"a plain session": func(*Router) {},
		"a quiet turn": func(r *Router) {
			if err := r.Handle(outputToolStart("t1", "s", "toolu_quiet", "thread_quiet", "")); err != nil {
				t.Fatal(err)
			}
			if refusal := r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: "toolu_quiet"}); refusal != PostTaken {
				t.Fatalf("quiet: %d", refusal)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "s", name != "a plain session")
			setup(r)
			if got := frame(t, r, softCloseOf("s", "msg_1")); got.TurnEndDeferred {
				t.Fatal("the soft close was deferred")
			}
			if n := turnsCompleted(emissions); n != 1 || completedAt(turnZeroRow(t, st)) == 0 {
				t.Fatalf("turn_completed %d; want the soft close to settle the turn", n)
			}
		})
	}
}

// A deferred soft close leaves the turn to the CLI turn's result, which
// settles it once; a death instead truncates it, where a settled soft
// close would have left nothing to end (TestSessionEndAfterASoftCloseLeavesTheSettledTurn).
func TestADeferredTurnEndsAtItsResultOrItsDeath(t *testing.T) {
	for name, end := range map[string]provider.ProviderEvent{
		"result": {Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "posts",
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn", AssistantMessageID: "msg_1"}},
		"death": {Kind: provider.EventSessionStatus, ThreadID: "t1", SessionToken: "posts", Content: "error"},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "posts", true)
			frame(t, r, softCloseOf("posts", "msg_1"))
			end.Timestamp = time.Now()
			if got := frame(t, r, end); got.TurnEndDeferred {
				t.Fatal("the end was deferred")
			}
			turn := turnZeroRow(t, st)
			wantStop := "end_turn"
			if name == "death" {
				wantStop = "interrupted"
			}
			if n := turnsCompleted(emissions); n != 1 || completedAt(turn) == 0 || turn.StopReason != wantStop {
				t.Fatalf("turn_completed %d, stop %q, completed %d; want one end, %s", n, turn.StopReason, completedAt(turn), wantStop)
			}
		})
	}
}

// A message queued behind a posts turn is drained at the turn's deferred
// soft close, as at any round boundary: the continuation the turn-end
// check asks for takes it in.
func TestADeferredSoftCloseDrainsTheQueue(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", true)
	rec := &recordingDispatcher{}
	r.SetFlushDispatcher(rec.dispatch)
	r.RegisterQueueItem("t1", makeQueueItem("queue:0", "and the docs"))
	if result := frame(t, r, softCloseOf("s", "msg_1")); !result.TurnEndDeferred {
		t.Fatal("the soft close of a posts turn with no output was not deferred")
	}
	if got := rec.snapshot(); len(got) != 1 {
		t.Fatalf("dispatches at the deferred soft close = %+v, want the queued message", got)
	}
}
