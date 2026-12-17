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
// A turn that posted or ended quiet, one the person stopped or a Stop not
// yet sent covers, one whose main agent's last check paused it to wait on
// background agents, one that was
// cut or ended otherwise, and a plain session's turn raise nothing; a flag
// already pending stands. A child's check does not end the pause; the main
// agent's next check does.
func TestAPostsTurnEndedWithoutPostingIsFlagged(t *testing.T) {
	for name, tc := range map[string]struct {
		posts bool
		setup func(t *testing.T, r *Router, st *store.Store)
		end   *provider.WireTurnCompleteMeta
		flag  bool
	}{
		"ended without posting": {posts: true, end: ordinaryEnd(), flag: true},
		"posted": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
				t.Fatalf("post %+v %v", result, err)
			}
		}},
		"ended quiet": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: "toolu_main"})
		}},
		"stopped": {posts: true, end: ordinaryEnd(), setup: func(_ *testing.T, r *Router, _ *store.Store) { r.MarkPostsTurnStopped("t1", 0) }},
		"paused for background agents": {posts: true, end: ordinaryEnd(), setup: func(_ *testing.T, r *Router, _ *store.Store) {
			r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn)
		}},
		"paused, then a child's end": {posts: true, end: ordinaryEnd(), setup: func(_ *testing.T, r *Router, _ *store.Store) {
			r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn)
			r.DecideTurnEnd("t1", "s", &provider.ToolCaller{Conversation: "child", Parent: "root"}, NoPause)
		}},
		"paused, then ended": {posts: true, end: ordinaryEnd(), flag: true, setup: func(_ *testing.T, r *Router, _ *store.Store) {
			r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn)
			r.DecideTurnEnd("t1", "s", nil, NoPause)
		}},
		"paused, then ended reminded": {posts: true, end: ordinaryEnd(), flag: true, setup: func(_ *testing.T, r *Router, _ *store.Store) {
			r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn)
			r.DecideTurnEnd("t1", "s", nil, NoPause)
			r.DecideTurnEnd("t1", "s", nil, NoPause)
		}},
		"paused, then posted": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn)
			if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
				t.Fatalf("post %+v %v", result, err)
			}
			r.DecideTurnEnd("t1", "s", nil, NoPause)
		}},
		"paused, then ended quiet": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn)
			r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: "toolu_main"})
			r.DecideTurnEnd("t1", "s", nil, NoPause)
		}},
		"a stop accepted, not yet sent": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, r *Router, _ *store.Store) {
			if r.AcceptStop("t1", "s", -1) == nil {
				t.Fatal("the posts session's stop was not accepted")
			}
		}},
		"cut":                 {posts: true, end: &provider.WireTurnCompleteMeta{StopReason: "interrupted", OrdinaryModelEnd: true}},
		"not an ordinary end": {posts: true, end: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}},
		"a plain session":     {end: ordinaryEnd()},
		"a pending flag": {posts: true, end: ordinaryEnd(), setup: func(t *testing.T, _ *Router, st *store.Store) {
			if _, _, err := st.SetThreadAttentionIfNonePending("t1", store.AttentionReview, "Agent's flag", time.Now().UnixMilli()); err != nil {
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
				if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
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
	if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."}); err != nil || result.Refusal != PostTaken {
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
	if err := r.Handle(outputToolStart("t1", "s", "toolu_again", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_again"}, Text: "One more."}); err != nil || result.Refusal != PostTaken {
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
	r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: "toolu_quiet"})
	endTurnOf(t, r, "t1", "s", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("a turn that ended quiet was not quiet")
	}
}

// A quiet end is taken again in the same turn, and a post after it makes
// the turn the person's to read: the turn is not quiet.
func TestAPostAfterAQuietEndMakesTheTurnNotQuiet(t *testing.T) {
	r, _, emissions := postsDeferralThread(t, "s", true)
	for _, id := range []string{"toolu_quiet", "toolu_quiet_again"} {
		if err := r.Handle(outputToolStart("t1", "s", id, "thread_quiet", "")); err != nil {
			t.Fatal(err)
		}
		if refusal := r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: id}); refusal != PostTaken {
			t.Fatalf("quiet end %s refused: %v", id, refusal)
		}
	}
	if err := r.Handle(outputToolStart("t1", "s", "toolu_post", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_post"}, Text: "Something did change."}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("post after the quiet end %+v %v", result, err)
	}
	endTurnOf(t, r, "t1", "s", &provider.WireTurnCompleteMeta{StopReason: "end_turn"})
	if lastCompletion(t, emissions).Quiet {
		t.Fatal("a turn that posted after its quiet end was quiet")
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
			if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done: PR ready."}); err != nil || result.Refusal != PostTaken {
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
				// The person reads the post the first round showed.
				if _, _, _, err := st.MarkThreadReadShown(ctx, "t1", first.UnixMilli()); err != nil {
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

func postAs(t *testing.T, r *Router, toolUse, text string) {
	t.Helper()
	if err := r.Handle(outputToolStart("t1", "s", toolUse, "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: toolUse}, Text: text}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("post %+v %v", result, err)
	}
}

func quietAs(t *testing.T, r *Router, toolUse string) {
	t.Helper()
	if err := r.Handle(outputToolStart("t1", "s", toolUse, "thread_quiet", "")); err != nil {
		t.Fatal(err)
	}
	r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: toolUse})
}

// roundPostsOf is turnIndex's reported posts and the round's held
// predecessors.
func roundPostsOf(r *Router, turnIndex int) (reported, held int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state("t1")
	if pt := st.postsTurns[turnIndex]; pt != nil {
		reported = pt.reported
	}
	return reported, len(st.roundPredecessors)
}

// A turn a later turn replaced in its round (a queued message's echo, a
// turn start) gets no completion of its own: the round's one completion
// reports its posts. The completion is the person's to read when the
// replaced turn wrote a post, and quiet only when neither turn showed
// anything new. The replaced turn is never flagged; the turn that ends the
// round is, by its own posts.
func TestARoundReportsThePostsOfTheTurnsItRanOnFrom(t *testing.T) {
	splits := map[string]func(t *testing.T, r *Router){
		"queued echo": func(_ *testing.T, r *Router) { r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s") },
		"turn start":  func(t *testing.T, r *Router) { startTurnOf(t, r, "t1", "s", 1) },
	}
	for splitName, split := range splits {
		for name, tc := range map[string]struct {
			before, after string
			quiet, flag   bool
		}{
			"posted, then quiet":        {before: "post", after: "quiet"},
			"quiet, then quiet":         {before: "quiet", after: "quiet", quiet: true},
			"nothing, then quiet":       {after: "quiet", quiet: true},
			"posted, then nothing":      {before: "post", flag: true},
			"nothing, then posted":      {after: "post"},
			"posted, then posted again": {before: "post", after: "post"},
		} {
			t.Run(splitName+"/"+name, func(t *testing.T) {
				r, st, emissions := postsDeferralThread(t, "s", true)
				act := func(what, toolUse string) {
					switch what {
					case "post":
						postAs(t, r, toolUse, "Done: PR ready.")
					case "quiet":
						quietAs(t, r, toolUse)
					}
				}
				act(tc.before, "toolu_before")
				split(t, r)
				if completions := filterEmissions(emissions.snapshot(), "provider:turn_completed"); len(completions) != 0 {
					t.Fatalf("the replaced turn announced a completion: %+v", completions)
				}
				act(tc.after, "toolu_after")
				endAt := time.Now().Add(10 * time.Second)
				if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s",
					TurnComplete: ordinaryEnd(), Timestamp: endAt}); err != nil {
					t.Fatal(err)
				}

				completion := lastCompletion(t, emissions)
				if completion.Quiet != tc.quiet || completion.Flagged != tc.flag {
					t.Fatalf("completion quiet %v flagged %v; want quiet %v flagged %v", completion.Quiet, completion.Flagged, tc.quiet, tc.flag)
				}
				if bumped := readThreadUpdatedAt(t, st, "t1") == endAt.UnixMilli(); bumped == tc.quiet {
					t.Fatalf("the thread's activity moved to the completion: %v; want %v", bumped, !tc.quiet)
				}
				reported, held := roundPostsOf(r, 0)
				wantReported := 0
				if tc.before == "post" {
					wantReported = 1
				}
				if reported != wantReported || held != 0 {
					t.Fatalf("the replaced turn's reported posts %d, held predecessors %d; want %d, 0", reported, held, wantReported)
				}
			})
		}
	}
}

// A round that ends cut short, by the session's death, still reports the
// posts of the turn it ran on from, and the turns it held go with it: the
// next round reports only its own.
func TestATruncatedRoundReportsTheTurnsItRanOnFrom(t *testing.T) {
	r, _, emissions := postsDeferralThread(t, "s", true)
	postAs(t, r, "toolu_before", "Done: PR ready.")
	r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
	if err := r.synthesizeTruncatedTurnComplete("t1", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if lastCompletion(t, emissions).Quiet {
		t.Fatal("a truncated round was quiet")
	}
	if reported, held := roundPostsOf(r, 0); reported != 1 || held != 0 {
		t.Fatalf("the replaced turn's reported posts %d, held predecessors %d; want 1, 0", reported, held)
	}

	startTurnOf(t, r, "t1", "s", 2)
	quietAs(t, r, "toolu_next")
	endTurnOf(t, r, "t1", "s", ordinaryEnd())
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("the next round reported the earlier round's posts again")
	}
}

// The turns a round holds go with the session's process: a replacement
// does not report the replaced session's posts.
func TestAReplacementDropsTheTurnsTheRoundHeld(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", true)
	postAs(t, r, "toolu_before", "Done: PR ready.")
	r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
	if _, held := roundPostsOf(r, 0); held != 1 {
		t.Fatalf("held predecessors %d, want 1", held)
	}
	r.MarkThreadActive("t1", "s2")
	if _, held := roundPostsOf(r, 0); held != 0 {
		t.Fatalf("held predecessors after a replacement %d, want 0", held)
	}
}

// A plain session's replaced turn holds nothing: its round's completion is
// decided as before.
func TestAPlainSessionsReplacedTurnHoldsNothing(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", false)
	r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
	if _, held := roundPostsOf(r, 0); held != 0 {
		t.Fatalf("held predecessors %d, want 0", held)
	}
}

// The round that reported a replaced turn's post showed it: a later quiet
// round of the turn that replaced it leaves the thread unread when the
// person did not read past that round.
func TestAQuietLaterRoundLeavesAReplacedTurnsUnreadPostUnread(t *testing.T) {
	r, st, emissions := postsDeferralThread(t, "s", true)
	start := time.Now().UnixMilli()
	postAs(t, r, "toolu_before", "Done: PR ready.")
	r.openQueuedEchoTurn("t1", 1, start+1_000, -1, "s")
	// The person reads the thread after the replaced turn's row ended and
	// before the round reports its post.
	if _, _, err := st.MarkThreadReadThrough(t.Context(), "t1", start+5_000); err != nil {
		t.Fatal(err)
	}
	quietAs(t, r, "toolu_after")
	first := time.UnixMilli(start + 10_000)
	soft := softCloseOf("s", "msg_1")
	soft.Timestamp = first
	frame(t, r, soft)
	if lastCompletion(t, emissions).Quiet {
		t.Fatal("the round that showed the replaced turn's post was quiet")
	}
	before := readAt(mustThread(t, st))

	if err := r.Handle(outputBlockStart("t1", "s", "toolu_more", "thread_quiet")); err != nil {
		t.Fatal(err)
	}
	soft = softCloseOf("s", "msg_2")
	soft.Timestamp = time.UnixMilli(start + 20_000)
	frame(t, r, soft)
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("the later round with nothing new was not quiet")
	}
	if after := readAt(mustThread(t, st)); after != before || after >= first.UnixMilli() {
		t.Fatalf("read marker %d (was %d), want it left before the round that showed the post %d", after, before, first.UnixMilli())
	}
}

// A split that shows the person nothing keeps a read thread read past it,
// so the quiet end of the round it ran into keeps it read: a turn that
// ended nothing new, and a reopened turn whose post was read before the
// split. A turn split with a post still unread leaves the thread unread,
// at the split and at the round's end.
func TestASplitThatShowsNothingKeepsAReadThreadRead(t *testing.T) {
	splits := map[string]func(t *testing.T, r *Router, at time.Time){
		"queued echo": func(_ *testing.T, r *Router, at time.Time) {
			r.openQueuedEchoTurn("t1", 1, at.UnixMilli(), -1, "s")
		},
		"turn start": func(t *testing.T, r *Router, at time.Time) {
			if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", SessionToken: "s", TurnIndex: 1, Timestamp: at}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for splitName, split := range splits {
		for _, tc := range []string{"nothing new", "read before the split", "unread post"} {
			t.Run(splitName+"/"+tc, func(t *testing.T) {
				r, st, emissions := postsDeferralThread(t, "s", true)
				ctx := t.Context()
				start := time.Now().UnixMilli()
				readThrough := func(at int64) {
					t.Helper()
					if _, _, err := st.MarkThreadReadThrough(ctx, "t1", at); err != nil {
						t.Fatal(err)
					}
				}
				readThrough(start)
				t1, t2, t3 := time.UnixMilli(start+10_000), time.UnixMilli(start+20_000), time.UnixMilli(start+30_000)
				switch tc {
				case "read before the split":
					postAs(t, r, "toolu_before", "Done: PR ready.")
					soft := softCloseOf("s", "msg_1")
					soft.Timestamp = t1
					frame(t, r, soft)
					// The person reads the post.
					if _, _, _, err := st.MarkThreadReadShown(ctx, "t1", t1.UnixMilli()); err != nil {
						t.Fatal(err)
					}
					if err := r.Handle(outputBlockStart("t1", "s", "toolu_more", "thread_quiet")); err != nil {
						t.Fatal(err)
					}
				case "unread post":
					postAs(t, r, "toolu_before", "Done: PR ready.")
				}
				before := readAt(mustThread(t, st))
				split(t, r, t2)
				if tc == "unread post" {
					if got := readAt(mustThread(t, st)); got != before {
						t.Fatalf("read marker %d after the split, want it left at %d", got, before)
					}
				} else if got := readAt(mustThread(t, st)); got != t2.UnixMilli() {
					t.Fatalf("read marker %d after the split, want it kept read past the split %d", got, t2.UnixMilli())
				}
				quietAs(t, r, "toolu_after")
				if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s",
					TurnComplete: ordinaryEnd(), Timestamp: t3}); err != nil {
					t.Fatal(err)
				}
				completion := lastCompletion(t, emissions)
				got := readAt(mustThread(t, st))
				if tc == "unread post" {
					if completion.Quiet || got != before {
						t.Fatalf("quiet %v, read marker %d; want the round announced and the marker left at %d", completion.Quiet, got, before)
					}
					return
				}
				if !completion.Quiet || got != t3.UnixMilli() {
					t.Fatalf("quiet %v, read marker %d; want the quiet round to keep the thread read past %d", completion.Quiet, got, t3.UnixMilli())
				}
			})
		}
	}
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
	r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: "toolu_0"})
	endTurn(start + 5_000)
	readThrough := readAt(mustThread(t, st))
	if readThrough != start+5_000 {
		t.Fatalf("read marker %d, want the quiet turn 0 kept read at %d", readThrough, start+5_000)
	}
	startTurnOf(t, r, "t1", "s", 1)
	if err := r.Handle(outputToolStart("t1", "s", "toolu_1", "thread_post", "")); err != nil {
		t.Fatal(err)
	}
	if result, err := r.PublishPost(t.Context(), "t1", "s", Post{Caller: provider.ToolCaller{ToolUse: "toolu_1"}, Text: "Done: PR ready."}); err != nil || result.Refusal != PostTaken {
		t.Fatalf("post %+v %v", result, err)
	}
	endTurn(start + 10_000)

	if _, _, _, err := st.DeleteConversationFromTurn(mustLiveSession(t, st, "t1"), 1); err != nil {
		t.Fatal(err)
	}
	r.ForgetCutHistory("t1", 1)
	startTurnOf(t, r, "t1", "s", 1)
	if err := r.Handle(outputToolStart("t1", "s", "toolu_again", "thread_quiet", "")); err != nil {
		t.Fatal(err)
	}
	r.EndTurnQuiet(t.Context(), "t1", "s", provider.ToolCaller{ToolUse: "toolu_again"})
	endTurn(start + 20_000)
	if !lastCompletion(t, emissions).Quiet {
		t.Fatal("the quiet turn after the cut was not quiet")
	}
	if got := readAt(mustThread(t, st)); got != start+20_000 {
		t.Fatalf("read marker %d, want it kept read past the quiet end %d: the unread post was cut", got, start+20_000)
	}
}

// A cut that keeps a turn whose unread post the same round showed keeps
// the post's claim: the round reported a replaced turn's post with its
// own, and a cut of only the later turn leaves the thread unread.
func TestACutKeepsTheShownPostOfAnEarlierTurn(t *testing.T) {
	r, st, _ := postsDeferralThread(t, "s", true)
	start := time.Now().UnixMilli()
	postAs(t, r, "toolu_0", "Done: PR ready.")
	r.openQueuedEchoTurn("t1", 1, start+1_000, -1, "s")
	if _, _, err := st.MarkThreadReadThrough(t.Context(), "t1", start+2_000); err != nil {
		t.Fatal(err)
	}
	postAs(t, r, "toolu_1", "And the docs.")
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s",
		TurnComplete: ordinaryEnd(), Timestamp: time.UnixMilli(start + 10_000)}); err != nil {
		t.Fatal(err)
	}
	before := readAt(mustThread(t, st))

	if _, _, _, err := st.DeleteConversationFromTurn(mustLiveSession(t, st, "t1"), 1); err != nil {
		t.Fatal(err)
	}
	r.ForgetCutHistory("t1", 1)
	startTurnOf(t, r, "t1", "s", 1)
	quietAs(t, r, "toolu_again")
	if err := r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s",
		TurnComplete: ordinaryEnd(), Timestamp: time.UnixMilli(start + 20_000)}); err != nil {
		t.Fatal(err)
	}
	if got := readAt(mustThread(t, st)); got != before {
		t.Fatalf("read marker %d, want it left at %d: turn 0's post is still unread", got, before)
	}
}

// A round whose end write is refused reports nothing of the turns it ran
// on from either: a replaced turn's post stays unreported, as the
// round's own does.
func TestARefusedRoundEndLeavesItsReplacedTurnsPostUnreported(t *testing.T) {
	for name, refuse := range map[string]bool{"end refused": true, "end written": false} {
		t.Run(name, func(t *testing.T) {
			r, _, raw, _, _ := newUnsavedRowRouter(t)
			r.MarkThreadActive("t1", "s")
			r.AdmitPostsSession("t1", "s")
			startTurnOf(t, r, "t1", "s", 0)
			postAs(t, r, "toolu_before", "Done: PR ready.")
			r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
			if refuse {
				refuseTurnEnds(t, raw, "database or disk is full")
			}
			_ = r.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: "s", TurnComplete: ordinaryEnd(), Timestamp: time.Now()})
			want := 1
			if refuse {
				want = 0
			}
			if got := postsTurnState(r, 0).reported; got != want {
				t.Fatalf("the replaced turn's reported posts = %d, want %d", got, want)
			}
		})
	}
}

// A turn-end check that reaches the router before the queued echo that
// splits its invocation (a stalled worker's lag) lands on the replaced
// turn. It still covers the invocation: the successor that ends with
// neither a post nor a quiet end is flagged, and the session is not
// warned that the check never arrived.
func TestACheckThatLandsOnTheReplacedTurnLeavesTheSuccessorFlagged(t *testing.T) {
	r, st, emissions := postsDeferralThread(t, "s", true)
	postAs(t, r, "toolu_before", "Done: PR ready.")
	if r.DecideTurnEnd("t1", "s", nil, NoPause) {
		t.Fatal("reminded a turn that posted")
	}
	r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
	endTurnOf(t, r, "t1", "s", ordinaryEnd())

	attention := attentionOf(t, st)
	if attention == nil || attention.Reason != UnpostedTurnReason || !lastCompletion(t, emissions).Flagged {
		t.Fatalf("the successor's unposted end was not flagged: %+v", attention)
	}
	if warnings := turnEndCheckWarnings(t, st, "t1"); len(warnings) != 0 {
		t.Fatalf("a check that arrived was reported missing: %+v", warnings)
	}
}
