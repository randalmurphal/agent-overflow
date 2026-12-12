package triage

import (
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

func lastCompletion(t *testing.T, emissions *emissionLog) TurnCompletedEvent {
	t.Helper()
	completions := filterEmissions(emissions.snapshot(), "provider:turn_completed")
	if len(completions) == 0 {
		t.Fatal("no turn_completed emission")
	}
	return completions[len(completions)-1].data.(TurnCompletedEvent)
}

func attentionOf(t *testing.T, st *store.Store) *store.ThreadAttention {
	t.Helper()
	thread, err := st.GetThread("t1")
	if err != nil {
		t.Fatal(err)
	}
	return thread.Attention
}

// A posts turn its main agent ended ordinarily with neither a post nor a
// quiet end raises the thread's flag, and the round's completion says so.
// A turn that posted or ended quiet, one the person stopped, one that was
// cut or ended otherwise, and a plain session's turn raise nothing; a flag
// already pending stands.
func TestAPostsTurnEndedWithoutPostingIsFlagged(t *testing.T) {
	for name, tc := range map[string]struct {
		posts bool
		setup func(t *testing.T, r *Router, st *store.Store)
		end   *provider.WireTurnCompleteMeta
		flag  bool
	}{
		"ended without posting": {posts: true, end: ordinaryEnd(), flag: true},
		"posted": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			if result, err := r.PublishPost("t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
				t.Fatalf("post %+v %v", result, err)
			}
		}},
		"ended quiet": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			r.EndTurnQuiet("t1", "s", provider.ToolCaller{ToolUse: "toolu_main"})
		}},
		"stopped":             {posts: true, end: ordinaryEnd(), setup: func(_ *testing.T, r *Router, _ *store.Store) { r.SetPostsTurnStopped("t1", 0, true) }},
		"cut":                 {posts: true, end: &provider.WireTurnCompleteMeta{StopReason: "interrupted", OrdinaryModelEnd: true}},
		"not an ordinary end": {posts: true, end: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}},
		"a plain session":     {end: ordinaryEnd()},
		"a pending flag": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, _ *Router, st *store.Store) {
			if _, _, err := st.SetThreadAttention("t1", store.AttentionReview, "Agent's flag", time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "s", tc.posts)
			if err := r.Handle(outputToolStart("t1", "s", "toolu_main", "thread_post", "")); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, r, st)
			}
			endTurnOf(t, r, "t1", "s", tc.end)
			attention := attentionOf(t, st)
			flagged := attention != nil && attention.Kind == store.AttentionProblem && attention.Reason == UnpostedTurnReason
			if flagged != tc.flag || lastCompletion(t, emissions).Flagged != tc.flag {
				t.Fatalf("attention %+v, completion flagged %v; want flagged %v", attention, lastCompletion(t, emissions).Flagged, tc.flag)
			}
			if name == "a pending flag" && (attention == nil || attention.Reason != "Agent's flag") {
				t.Fatalf("the pending flag was replaced: %+v", attention)
			}
		})
	}
}

// A posts turn's posts count as shown, and its end can be flagged, only
// once its row's end is written: a refused end write marks and flags
// nothing, and a refused usage write takes neither away.
func TestAPostsTurnsEndWriteDecidesItsMarkAndFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse   string
		post     bool
		reported int
		flag     bool
	}{
		"end refused, posted":      {refuse: "end", post: true},
		"end refused, unposted":    {refuse: "end"},
		"ledger refused, posted":   {refuse: "ledger", post: true, reported: 1},
		"ledger refused, unposted": {refuse: "ledger", flag: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, raw, _, _ := newUnsavedRowRouter(t)
			r.MarkThreadActive("t1", "s")
			r.AdmitPostsSession("t1", "s")
			startTurnOf(t, r, "t1", "s", 0)
			if err := r.Handle(outputToolStart("t1", "s", "toolu_main", "thread_post", "")); err != nil {
				t.Fatal(err)
			}
			if tc.post {
				if result, err := r.PublishPost("t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
					t.Fatalf("post %+v %v", result, err)
				}
			}
			switch tc.refuse {
			case "end":
				refuseTurnEnds(t, raw, "database or disk is full")
			case "ledger":
				if _, err := raw.Exec(`CREATE TRIGGER refuse_ledger BEFORE INSERT ON usage_ledger BEGIN SELECT RAISE(ABORT, 'ledger refused'); END`); err != nil {
					t.Fatal(err)
				}
			}
			end := ordinaryEnd()
			end.ModelUsage = []provider.ModelTokenUsage{{Model: "m", TokenUsage: provider.TokenUsage{InputTokens: 10}}}
			// The refused write is the handler's error; the test reads what
			// it left.
			_ = r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s", TurnComplete: end, Timestamp: time.Now()})

			r.mu.Lock()
			reported := r.state("t1").postsTurns[0].reported
			r.mu.Unlock()
			attention := attentionOf(t, st)
			flagged := attention != nil && attention.Reason == UnpostedTurnReason
			if reported != tc.reported || flagged != tc.flag {
				t.Fatalf("reported %d, flagged %v; want %d, %v", reported, flagged, tc.reported, tc.flag)
			}
		})
	}
}

// A posts turn is quiet when it shows the person nothing new: it ended
// quiet, or every post it wrote was reported by an earlier round. A turn
// whose post was not yet reported is the person's to read.
func TestAPostsTurnIsQuietOnlyWithNothingNewToRead(t *testing.T) {
	r, _, emissions := postsDeferralThread(t, "s", true)
	if err := r.Handle(outputToolStart("t1", "s", "toolu_main", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost("t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("post %+v %v", result, err)
	}
	frame(t, r, softCloseOf("s", "msg_1"))
	if lastCompletion(t, emissions).Quiet {
		t.Fatal("a turn with an unread post was quiet")
	}
	// The model continues the turn and ends it again with nothing new.
	if err := r.Handle(outputBlockStart("t1", "s", "toolu_more", "thread_post")); err != nil {
		t.Fatal(err)
	}
	if open, ok := r.openTurnIndex("t1"); !ok || open != 0 {
		t.Fatalf("open turn %d/%v, want the continued turn 0", open, ok)
	}
	frame(t, r, softCloseOf("s", "msg_2"))
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("a later round with its posts already reported was not quiet")
	}
	// A further continuation posts again: its end has a post to read.
	if err := r.Handle(outputBlockStart("t1", "s", "toolu_again", "thread_post")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost("t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_again"}, Text: "One more."}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("second post %+v %v", result, err)
	}
	endTurnOf(t, r, "t1", "s", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if lastCompletion(t, emissions).Quiet {
		t.Fatal("a round with a new post was quiet")
	}

	startTurnOf(t, r, "t1", "s", 1)
	if err := r.Handle(outputToolStart("t1", "s", "toolu_quiet", "thread_quiet", "")); err != nil {
		t.Fatal(err)
	}
	r.EndTurnQuiet("t1", "s", provider.ToolCaller{ToolUse: "toolu_quiet"})
	endTurnOf(t, r, "t1", "s", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("a turn that ended quiet was not quiet")
	}
}

// A later round of a turn that shows nothing new keeps the thread read
// only when the person read past the round that showed the turn's post:
// read between the rounds, the thread stays read past the quiet end;
// unread, it stays unread, as the stored thread row says.
func TestAQuietLaterRoundLeavesAnUnreadPostUnread(t *testing.T) {
	for name, readBetween := range map[string]bool{"read between the rounds": true, "unread between the rounds": false} {
		t.Run(name, func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "s", true)
			ctx := t.Context()
			start := time.Now().UnixMilli()
			if _, _, err := st.MarkThreadReadThrough(ctx, "t1", start); err != nil {
				t.Fatal(err)
			}
			if err := r.Handle(outputToolStart("t1", "s", "toolu_main", "thread_post", "")); err != nil {
				t.Fatal(err)
			}
			if result, err := r.PublishPost("t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done: PR ready."}); err != nil || result.Refusal != PostTaken {
				t.Fatalf("post %+v %v", result, err)
			}
			first := time.UnixMilli(start + 10_000)
			soft := softCloseOf("s", "msg_1")
			soft.Timestamp = first
			frame(t, r, soft)
			if lastCompletion(t, emissions).Quiet {
				t.Fatal("the round that showed the post was quiet")
			}
			if readBetween {
				if _, _, err := st.MarkThreadReadThrough(ctx, "t1", first.UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			before := readAt(mustThread(t, st))

			if err := r.Handle(outputBlockStart("t1", "s", "toolu_more", "thread_post")); err != nil {
				t.Fatal(err)
			}
			second := time.UnixMilli(start + 20_000)
			soft = softCloseOf("s", "msg_2")
			soft.Timestamp = second
			frame(t, r, soft)
			if !lastCompletion(t, emissions).Quiet {
				t.Fatal("the later round with nothing new was not quiet")
			}
			after := readAt(mustThread(t, st))
			if readBetween {
				if after != second.UnixMilli() {
					t.Fatalf("read marker %d, want it kept read past the quiet end %d", after, second.UnixMilli())
				}
				return
			}
			if after != before || after >= first.UnixMilli() {
				t.Fatalf("read marker %d (was %d), want it left before the post's round %d", after, before, first.UnixMilli())
			}
		})
	}
}

// readAt is thread's read marker, -1 when it is not tracked.
func readAt(thread store.Thread) int64 {
	if thread.LastReadAt == nil {
		return -1
	}
	return *thread.LastReadAt
}

func mustThread(t *testing.T, st *store.Store) store.Thread {
	t.Helper()
	thread, err := st.GetThread("t1")
	if err != nil {
		t.Fatal(err)
	}
	return thread
}

// A conversation cut that deletes the turn whose post was last shown takes
// that post's claim on the read marker with it: a later quiet end keeps the
// thread read.
func TestACutForgetsThePostItDeleted(t *testing.T) {
	r, st, emissions := postsDeferralThread(t, "s", true)
	ctx := t.Context()
	start := time.Now().UnixMilli()
	if _, _, err := st.MarkThreadReadThrough(ctx, "t1", start); err != nil {
		t.Fatal(err)
	}
	endTurn := func(at int64) {
		t.Helper()
		if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s",
			TurnComplete: ordinaryEnd(), Timestamp: time.UnixMilli(at)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Handle(outputToolStart("t1", "s", "toolu_0", "thread_quiet", "")); err != nil {
		t.Fatal(err)
	}
	r.EndTurnQuiet("t1", "s", provider.ToolCaller{ToolUse: "toolu_0"})
	endTurn(start + 5_000)
	readThrough := readAt(mustThread(t, st))
	if readThrough != start+5_000 {
		t.Fatalf("read marker %d, want the quiet turn 0 kept read at %d", readThrough, start+5_000)
	}
	startTurnOf(t, r, "t1", "s", 1)
	if err := r.Handle(outputToolStart("t1", "s", "toolu_1", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost("t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_1"}, Text: "Done: PR ready."}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("post %+v %v", result, err)
	}
	endTurn(start + 10_000)

	if _, _, err := st.DeleteConversationFromTurn("t1", 1); err != nil {
		t.Fatal(err)
	}
	r.ForgetCutHistory("t1", 1)
	startTurnOf(t, r, "t1", "s", 1)
	if err := r.Handle(outputToolStart("t1", "s", "toolu_again", "thread_quiet", "")); err != nil {
		t.Fatal(err)
	}
	r.EndTurnQuiet("t1", "s", provider.ToolCaller{ToolUse: "toolu_again"})
	endTurn(start + 20_000)
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("the quiet turn after the cut was not quiet")
	}
	if got := readAt(mustThread(t, st)); got != start+20_000 {
		t.Fatalf("read marker %d, want it kept read past the quiet end %d: the unread post was cut", got, start+20_000)
	}
}
