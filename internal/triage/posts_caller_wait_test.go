package triage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

// waitingCalls counts the output calls that started waiting for the
// stream to place them (SetPostsCallerWaitHook). The hook runs holding
// r.mu, so it only sends.
func waitingCalls(r *Router) <-chan string {
	waits := make(chan string, 16)
	r.SetPostsCallerWaitHook(func(threadID string) { waits <- threadID })
	return waits
}

// outputCall is an output call made on its own goroutine: a post, or a
// quiet end when post is false.
func outputCall(ctx context.Context, r *Router, token string, caller provider.ToolCaller, post bool) <-chan PostRefusal {
	answer := make(chan PostRefusal, 1)
	go func() {
		if !post {
			answer <- r.EndTurnQuiet(ctx, "t1", token, caller)
			return
		}
		result, err := r.PublishPost(ctx, "t1", token, Post{Caller: caller, Text: "Done."})
		if err != nil {
			answer <- PostRefusal(255)
			return
		}
		answer <- result.Refusal
	}()
	return answer
}

// A Claude output call that reaches the router before the frame naming its
// tool call waits for the frame, and the frame decides it: the main
// agent's is taken, a subagent's refused. A post and a quiet end wait the
// same way.
func TestAnOutputCallWaitsForTheFrameThatPlacesIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		post   bool
		parent string
		want   PostRefusal
	}{
		{"main post", true, "", PostTaken},
		{"main quiet", false, "", PostTaken},
		{"subagent post", true, "toolu_agent", PostNotMain},
		{"subagent quiet", false, "toolu_agent", PostNotMain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			waits := waitingCalls(r)
			answer := outputCall(t.Context(), r, "s", provider.ToolCaller{ToolUse: "toolu_late"}, tc.post)
			<-waits
			tool := "thread_post"
			if !tc.post {
				tool = "thread_quiet"
			}
			if err := r.Handle(outputToolStart("t1", "s", "toolu_late", tool, tc.parent)); err != nil {
				t.Fatal(err)
			}
			if got := <-answer; got != tc.want {
				t.Fatalf("answer %d, want %d", got, tc.want)
			}
			taken := tc.want == PostTaken
			wantPosts := 0
			if tc.post && taken {
				wantPosts = 1
			}
			if n := len(postRows(t, st)); n != wantPosts {
				t.Fatalf("posts %d, want %d", n, wantPosts)
			}
			if quiet := postsTurnState(r, 0).quiet; quiet != (!tc.post && taken) {
				t.Fatalf("quiet %v, want %v", quiet, !tc.post && taken)
			}
		})
	}
}

// A waiting call ends refused, writing nothing, when what it waits in
// ends first: the turn settles, soft-closes or fails (its result still to
// come or not), another turn starts, a cut forgets its posts turn, the
// session is replaced or stopped, or the caller leaves.
// The log names the call its stream never placed.
func TestAWaitingOutputCallEndsWithItsTurnSessionOrCaller(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, r *Router, cancel context.CancelFunc)
		want PostRefusal
	}{
		{"turn settled", func(t *testing.T, r *Router, _ context.CancelFunc) {
			endTurnOf(t, r, "t1", "s", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
		}, PostNoTurn},
		{"turn soft-closed", func(t *testing.T, r *Router, _ context.CancelFunc) {
			// A soft close settles only a turn that resolved its output.
			if err := r.Handle(outputToolStart("t1", "s", "toolu_main", "thread_post", "")); err != nil {
				t.Fatal(err)
			}
			if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
				t.Fatalf("the main agent's post: %+v, %v", result, err)
			}
			frame(t, r, softCloseOf("s", "msg_soft"))
		}, PostNoTurn},
		{"fatal provider error", func(t *testing.T, r *Router, _ context.CancelFunc) {
			if err := r.Handle(provider.ProviderEvent{Kind: provider.EventError, ThreadID: "t1", SessionToken: "s", Content: "boom",
				Meta: json.RawMessage(`{"fatal":true}`), Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, PostNoTurn},
		{"fatal provider error, its result to come", func(t *testing.T, r *Router, _ context.CancelFunc) {
			// The turn closes here; its settlement waits for the result,
			// which this test never sends.
			if err := r.Handle(provider.ProviderEvent{Kind: provider.EventError, ThreadID: "t1", SessionToken: "s", Content: "boom",
				Meta: json.RawMessage(`{"fatal":true,"expect_turn_complete":true}`), Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			claimed := r.state("t1").settledTurns[0]
			r.mu.Unlock()
			if claimed {
				t.Fatal("the error claimed the turn's settlement; this case is about a close without one")
			}
		}, PostNoTurn},
		{"a new turn started", func(t *testing.T, r *Router, _ context.CancelFunc) { startTurnOf(t, r, "t1", "s", 1) }, PostNoTurn},
		{"posts turn forgotten by a cut", func(_ *testing.T, r *Router, _ context.CancelFunc) { r.ForgetCutHistory("t1", 0) }, PostNoTurn},
		{"session replaced", func(_ *testing.T, r *Router, _ context.CancelFunc) { r.MarkThreadActive("t1", "s2") }, PostNoTurn},
		{"session stopped", func(_ *testing.T, r *Router, _ context.CancelFunc) { r.CleanupThread("t1") }, PostNoTurn},
		{"caller left", func(_ *testing.T, _ *Router, cancel context.CancelFunc) { cancel() }, PostAbandoned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			r, st, _ := postsDeferralThread(t, "s", true)
			waits := waitingCalls(r)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			quiet := outputCall(ctx, r, "s", provider.ToolCaller{ToolUse: "toolu_never"}, false)
			<-waits
			tc.end(t, r, cancel)
			if got := <-quiet; got != tc.want {
				t.Fatalf("answer %d, want %d", got, tc.want)
			}
			if logged := logs.String(); !strings.Contains(logged, "never placed output call") || !strings.Contains(logged, "toolu_never") {
				t.Fatalf("no log names the unplaced call: %q", logged)
			}
			if postsTurnState(r, 0).quiet {
				t.Fatal("a quiet end its stream never placed was taken")
			}
			if n := len(postRows(t, st)); n > 1 {
				t.Fatalf("posts %d: the unplaced call wrote one", n)
			}
		})
	}
}

// A Codex call is placed by its own tool row (its callId is the row's
// item id): the init and the turn start that name its conversation and
// turn do not place it, and the row with no parent takes it.
func TestACodexCallWaitsForItsOwnToolRow(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "s")
	r.AdmitPostsSession("t1", "s")
	r.RegisterPendingSendWithExpectation("t1", "user:0:send", 0, PendingSendExpectation{ByClientID: true})
	initWithRoot(t, r, "t1", "s", "root")
	waits := waitingCalls(r)
	answer := outputCall(t.Context(), r, "s", provider.ToolCaller{Conversation: "root", Turn: "turn-0", ToolUse: "call_1"}, true)
	<-waits
	codexWireTurnStart(t, r, "turn-0")
	if got := providerTurnOf(r, "t1", 0); got != "turn-0" {
		t.Fatalf("provider turn %q, want turn-0", got)
	}
	pt := postsTurnState(r, 0)
	r.mu.Lock()
	verdict := r.state("t1").postsCallerLocked(&pt, provider.ToolCaller{Conversation: "root", Turn: "turn-0", ToolUse: "call_1"})
	r.mu.Unlock()
	if verdict != callerUnconfirmed {
		t.Fatalf("verdict %d after the turn start, want unconfirmed until the row", verdict)
	}
	select {
	case got := <-answer:
		t.Fatalf("answered %d before its tool row", got)
	default:
	}
	if err := r.Handle(outputToolStart("t1", "s", "call_1", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if got := <-answer; got != PostTaken {
		t.Fatalf("answer %d, want taken", got)
	}
}

// A caller that left is answered abandoned even when the stream placed its
// call, and nothing is written: the context is read before the verdict.
func TestACallerThatLeftGetsNothingWrittenThoughItsCallIsPlaced(t *testing.T) {
	for _, post := range []bool{true, false} {
		r, st, _ := postsDeferralThread(t, "s", true)
		if err := r.Handle(outputToolStart("t1", "s", "toolu_placed", "thread_post", "")); err != nil {
			t.Fatal(err)
		}
		ctx, leave := context.WithCancel(t.Context())
		leave()
		if got := <-outputCall(ctx, r, "s", provider.ToolCaller{ToolUse: "toolu_placed"}, post); got != PostAbandoned {
			t.Fatalf("post %v: answer %d, want abandoned", post, got)
		}
		if n := len(postRows(t, st)); n != 0 || postsTurnState(r, 0).quiet {
			t.Fatalf("post %v: posts %d, quiet %v; want nothing taken", post, n, postsTurnState(r, 0).quiet)
		}
	}
}

// A post that waited raises the flag at the time it is written: a read of
// the thread made while it waited, after another post's flag, leaves its
// flag unread.
func TestAWaitingPostsFlagIsTimedAtItsWrite(t *testing.T) {
	r, st, _ := postsDeferralThread(t, "s", true)
	raise := func(at int64) store.PostAttention {
		return store.PostAttention{Kind: store.AttentionDecision, Reason: "Pick a plan.", At: at}
	}
	waits := waitingCalls(r)
	arrived := time.Now().UnixMilli()
	answer := make(chan PostRefusal, 1)
	go func() {
		result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_waits"}, Text: "Pick a plan.", Attention: raise(arrived)})
		if err != nil {
			t.Error(err)
		}
		answer <- result.Refusal
	}()
	<-waits
	// Another call of the turn, placed, raises the flag after the first
	// arrived, and the person reads it.
	waitfor.Until(t, "the clock to pass the first call's arrival", func() bool { return time.Now().UnixMilli() > arrived })
	if err := r.Handle(outputToolStart("t1", "s", "toolu_placed", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_placed"}, Text: "Pick a plan.", Attention: raise(time.Now().UnixMilli())}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("the placed post: %+v, %v", result, err)
	}
	read, _, flagRead, err := st.MarkThreadReadNow(t.Context(), "t1")
	if err != nil || read.LastReadAt == nil || !flagRead {
		t.Fatalf("read %v, flag read %v, %v", read.LastReadAt, flagRead, err)
	}
	waitfor.Until(t, "the clock to pass the read", func() bool { return time.Now().UnixMilli() > *read.LastReadAt })
	if err := r.Handle(outputToolStart("t1", "s", "toolu_waits", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if got := <-answer; got != PostTaken {
		t.Fatalf("answer %d, want taken", got)
	}
	if thread := mustThread(t, st); !thread.AttentionPending() {
		t.Fatalf("flag %+v, read at %d: the waiting post's flag reads as read", thread.Attention, *thread.LastReadAt)
	}
}

// An agy call, which names only its conversation, that reaches the router
// before the init that names the session's conversation waits for that
// init.
func TestACallWaitsForTheInitThatNamesItsConversation(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", true)
	waits := waitingCalls(r)
	answer := outputCall(t.Context(), r, "s", provider.ToolCaller{Conversation: "root"}, true)
	<-waits
	initWithRoot(t, r, "t1", "s", "root")
	if got := <-answer; got != PostTaken {
		t.Fatalf("answer %d, want taken", got)
	}
}
