package triage

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/usermessage"
)

// setPostsTurn puts turn of the thread's current process in posts mode,
// as a posts session's turn start does (enterPostsTurnLocked).
func setPostsTurn(r *Router, threadID string, turn int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(threadID)
	if st.postsTurns == nil {
		st.postsTurns = map[int]*postsTurn{}
	}
	st.postsTurns[turn] = &postsTurn{}
}

func handlePostsEvent(t *testing.T, r *Router, evt provider.ProviderEvent) {
	t.Helper()
	evt.ThreadID = "t1"
	evt.Timestamp = time.Now()
	if err := r.Handle(evt); err != nil {
		t.Fatalf("handle %s: %v", evt.Kind, err)
	}
}

// runPostsFixtureTurn runs one turn holding an Agent launch with a child
// reply, a Bash call, top-level thinking and top-level prose.
func runPostsFixtureTurn(t *testing.T, r *Router, turn int, posts bool) {
	t.Helper()
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventTurnStart, TurnIndex: turn})
	if posts {
		setPostsTurn(r, "t1", turn)
	}
	agent := "toolu_agent_" + string(rune('a'+turn))
	bash := "toolu_bash_" + string(rune('a'+turn))
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventToolStart, ItemID: agent, ItemType: "Agent"})
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventTextDelta, ParentToolUseID: agent, Content: "child says"})
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventToolStart, ItemID: bash, ItemType: "Bash"})
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventToolComplete, ItemID: bash, ItemType: "Bash", Content: "ok"})
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventThinking, Content: "pondering"})
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventTextDelta, Content: "the model's prose"})
	handlePostsEvent(t, r, provider.ProviderEvent{
		Kind:         provider.EventTurnComplete,
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"},
	})
	r.WaitForPendingSettles()
}

// Every top-level row the router writes into a posts turn stands in it
// (store.PostsTurn), in the store and in the last upsert the client
// received; a subagent's rows and an ordinary turn's rows do not.
func TestPostsTurnRowsCarryTheMarker(t *testing.T) {
	r, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "session-a")
	runPostsFixtureTurn(t, r, 1, true)
	runPostsFixtureTurn(t, r, 2, false)

	lastUpsert := map[string]store.Item{}
	for _, event := range filterItemStreamEvents(emissions.snapshot()) {
		if event.Action == itemStreamActionUpsert && event.Item != nil {
			lastUpsert[event.Item.ID] = *event.Item
		}
	}
	kinds := map[string]bool{}
	children := 0
	for _, row := range mustListItems(t, st, "t1") {
		want := store.PostsNone
		if row.TurnIndex == 1 && row.ParentID == "" {
			want = store.PostsTurn
		}
		if row.Posts != want {
			t.Errorf("%s (turn %d, kind %s, parent %q) posts = %d, want %d",
				row.ID, row.TurnIndex, row.Kind, row.ParentID, row.Posts, want)
		}
		if row.TurnIndex != 1 {
			continue
		}
		if row.ParentID != "" {
			children++
			continue
		}
		kinds[row.Kind] = true
		pushed, ok := lastUpsert[row.ID]
		if !ok {
			t.Errorf("%s was never pushed", row.ID)
			continue
		}
		if pushed.Posts != store.PostsTurn {
			t.Errorf("the last upsert of %s has posts %d, want %d", row.ID, pushed.Posts, store.PostsTurn)
		}
	}
	for _, kind := range []string{itemKindToolCall, itemKindAssistantText, itemKindThinking} {
		if !kinds[kind] {
			t.Errorf("the posts turn wrote no top-level %s row: %v", kind, kinds)
		}
	}
	if children == 0 {
		t.Error("the posts turn wrote no subagent row")
	}
}

// A narration block settles as assistant text through its own upsert; in a
// posts turn that row stands in it too.
func TestPostsTurnNarrationIsMarked(t *testing.T) {
	r, st, _ := newTestRouter(t)
	narrationThread(t, st)
	seedOpenTurn(t, r, st, "t1", 0)
	setPostsTurn(r, "t1", 0)
	handlePostsEvent(t, r, provider.ProviderEvent{
		Kind: provider.EventContentBlockStart,
		Meta: json.RawMessage(`{"index":0,"blockType":"thinking","apiMessageId":"msg_01"}`),
	})
	streamThinking(t, r, "", "", narrationText(t))
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventContentBlockStop, Meta: narrationStopMeta})
	r.WaitForPendingSettles()

	items := mustListItems(t, st, "t1")
	if len(items) != 1 || items[0].Kind != itemKindAssistantText {
		t.Fatalf("rows = %+v, want the one settled narration row", items)
	}
	if items[0].Posts != store.PostsTurn {
		t.Fatalf("the narration row has posts %d, want %d", items[0].Posts, store.PostsTurn)
	}
}

// An async question card is written by its own store call; in a posts turn
// it stands in it, and it stays a question card.
func TestPostsTurnAsyncQuestionIsMarked(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, r, st, "t1", 0)
	setPostsTurn(r, "t1", 0)
	handlePostsEvent(t, r, provider.ProviderEvent{
		Kind: provider.EventContentBlockStart, ItemID: "call",
		Meta: json.RawMessage(`{"delivery":"async","blockType":"text","questions":[{"title":"Which?","options":["A","B"]}]}`),
	})
	row, found, err := st.GetThreadItem("t1", "question:call")
	if err != nil || !found {
		t.Fatalf("question row: found=%v err=%v", found, err)
	}
	if row.Posts != store.PostsTurn || !strings.Contains(row.Meta, `"questions":[`) {
		t.Fatalf("question row posts = %d: %s", row.Posts, row.Meta)
	}
}

// The mode belongs to the process that ran the turn: a session commit
// replaces it, and the replacement's rows in the same turn index are
// ordinary.
func TestASessionCommitDropsThePostsTurns(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "session-a")
	setPostsTurn(r, "t1", 1)
	if !r.isPostsTurn("t1", 1) {
		t.Fatal("the fixture did not put turn 1 in posts mode")
	}
	r.MarkThreadActive("t1", "session-b")
	if r.isPostsTurn("t1", 1) {
		t.Fatal("a session commit kept the retired process's posts turns")
	}
}

func assertPosts(t *testing.T, st *store.Store, itemID string, want int) store.Item {
	t.Helper()
	row := mustGetItem(t, st, "t1", itemID)
	if row.Posts != want {
		t.Fatalf("%s posts = %d, want %d", itemID, row.Posts, want)
	}
	return row
}

// A queued wake persisted before its turn's mode was known is placed in a
// posts turn when the provider confirms it. The placement puts it in the
// turn, so the wake (an agent message, a run member) and the post right
// after it read as a posts turn's run and its post, not an ordinary run
// that opens live.
func TestPostsTurnPlacedWakeIsMarked(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 3)
	meta, err := usermessage.Marshal(usermessage.Input{SendID: "agent-wake:w1:1", Origin: agentmeta.OriginAgentWake})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	row := store.Item{
		ID: "user:3:flush:0", ThreadID: "t1", TurnIndex: 3, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "Loop fired.", Meta: meta, CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(row, nil); err != nil {
		t.Fatalf("quiet persist: %v", err)
	}
	assertPosts(t, st, row.ID, store.PostsNone)
	router.RegisterPendingQuietFlushSendWithExpectation("t1", "queue:a", row, 4, now, PendingSendExpectation{ProviderItemID: "uuid-1"})
	setPostsTurn(router, "t1", 3)
	handlePostsEvent(t, router, provider.ProviderEvent{
		Kind: provider.EventUserText, Content: "Loop fired.", Meta: json.RawMessage(`{"provider_item_id":"uuid-1"}`),
	})
	if err := router.PersistItem(store.Item{
		ID: "post-1", ThreadID: "t1", TurnIndex: 3, Kind: itemKindAssistantText, Role: "assistant",
		Status: statusCompleted, Summary: "the post", Posts: store.PostsPost, CreatedAt: now + 1, UpdatedAt: now + 1,
	}, nil); err != nil {
		t.Fatalf("persist post: %v", err)
	}

	wake := assertPosts(t, st, row.ID, store.PostsTurn)
	if usermessage.ReadProviderItemID(wake.Meta) != "uuid-1" {
		t.Fatalf("the echo did not confirm the wake: %s", wake.Meta)
	}
	post := assertPosts(t, st, "post-1", store.PostsPost)
	if post.ItemIndex <= wake.ItemIndex {
		t.Fatalf("the post (index %d) does not follow the wake (index %d)", post.ItemIndex, wake.ItemIndex)
	}
}

// A queued message the interrupt promoted in place is confirmed without a
// placement (UpdateItemMetaAtBoundary). In a posts turn it takes the
// turn's value there, as a placed one does.
func TestPostsTurnPromotedMessageIsMarked(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	handlePostsEvent(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, TurnIndex: 0})
	now := time.Now().UnixMilli()
	row := store.Item{
		ID: "user:0:flush:1", ThreadID: "t1", TurnIndex: 0, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "queued while streaming", CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(row, nil); err != nil {
		t.Fatalf("quiet persist: %v", err)
	}
	router.RegisterPendingQuietFlushSendWithExpectation("t1", "queue:q1", row, 1, now, PendingSendExpectation{ProviderItemID: "uuid-1"})
	if promoted := promoteQuietForTest(router, "t1"); len(promoted) != 1 || promoted[0].ID != row.ID {
		t.Fatalf("promoted = %+v, want the queued row", promoted)
	}
	index := assertPosts(t, st, row.ID, store.PostsNone).ItemIndex
	setPostsTurn(router, "t1", 0)
	handlePostsEvent(t, router, provider.ProviderEvent{
		Kind: provider.EventUserText, Content: "queued while streaming", Meta: json.RawMessage(`{"provider_item_id":"uuid-1"}`),
	})

	confirmed := assertPosts(t, st, row.ID, store.PostsTurn)
	if confirmed.ItemIndex != index || usermessage.ReadProviderItemID(confirmed.Meta) != "uuid-1" {
		t.Fatalf("the echo placed the promoted row (index %d, was %d) or did not confirm it: %s",
			confirmed.ItemIndex, index, confirmed.Meta)
	}
	if state, err := itemmeta.DecodePromotionState(confirmed.Meta); err != nil || !state.Promoted {
		t.Fatalf("the promoted row lost its promotion: %+v %v", state, err)
	}
}

// A generated image takes its launch's posts value, so a failed import is
// a posts-turn row (visible, outside the run) and its retried import,
// written after the process that ran the turn is gone, folds as any image
// does.
func TestGeneratedImageRetryKeepsItsLaunchsMarker(t *testing.T) {
	imports := &recordingImporter{err: errors.New("the image file is missing")}
	router, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{GeneratedImages: imports.importer})
	createGeneratedImageThread(t, st, "t1", "codex")
	now := time.Now().UnixMilli()
	if err := st.InsertItem(store.Item{
		ID: "img-1", ThreadID: "t1", Kind: itemKindToolCall, Role: "assistant", Status: statusRunning,
		Summary: "Generate image", ToolName: "ImageGeneration", Posts: store.PostsTurn, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	evt := imageGenerationComplete("t1", "img-1", imageGenerationMeta("completed", "/elsewhere/a.png", "p"))
	if err := router.Handle(evt); err != nil {
		t.Fatalf("handle complete: %v", err)
	}
	failed := assertPosts(t, st, GeneratedImageItemID("img-1"), store.PostsTurn)
	if failed.Status != statusErrored || !strings.Contains(failed.Meta, `"error":"the image file is missing"`) {
		t.Fatalf("failed import status %s: %s", failed.Status, failed.Meta)
	}

	imports.err = nil
	imports.result = GeneratedImage{AttachmentID: "att-1", Filename: "a.png", MimeType: "image/png", Size: 10}
	if err := router.Handle(evt); err != nil {
		t.Fatalf("handle retry: %v", err)
	}
	retried := assertPosts(t, st, GeneratedImageItemID("img-1"), store.PostsTurn)
	if retried.Status != statusCompleted || strings.Contains(retried.Meta, `"error"`) {
		t.Fatalf("retry status %s: %s", retried.Status, retried.Meta)
	}
}

// A tool row written top-level in a posts turn stands in it. When its
// launch's parent arrives later (a meta-only launch update naming it), the
// rewrite makes the row a child, and a child is never in a posts turn:
// the row the store keeps is PostsNone, though the struct written back
// was read with PostsTurn.
func TestPostsTurnRowMadeAChildLeavesTheTurn(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	r.MarkThreadActive("t1", "session-a")
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventTurnStart, TurnIndex: 1})
	setPostsTurn(r, "t1", 1)
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventToolStart, ItemID: "toolu_agent", ItemType: "Agent"})
	handlePostsEvent(t, r, provider.ProviderEvent{Kind: provider.EventToolStart, ItemID: "toolu_bash", ItemType: "Bash"})
	assertPosts(t, st, "toolu_bash", store.PostsTurn)

	handlePostsEvent(t, r, provider.ProviderEvent{
		Kind: provider.EventToolStart, ItemID: "toolu_bash", Meta: json.RawMessage(`{"parent_tool_use_id":"toolu_agent"}`),
	})
	child := assertPosts(t, st, "toolu_bash", store.PostsNone)
	if child.ParentID != "toolu_agent" {
		t.Fatalf("the meta-only update left the row's parent %q, want toolu_agent", child.ParentID)
	}
	assertPosts(t, st, "toolu_agent", store.PostsTurn)
}

// TestARowWrittenWithNoLiveProcessTakesItsTurnsMode: a row written into a
// posts turn after its process is gone, by the boot's sweep or by a
// session's end after its cleanup, reads the turn's mode from its rows
// (store.TurnInPosts). A live process's own turns are the whole answer for
// it: a live ordinary session writes an ordinary row into the same turn.
func TestARowWrittenWithNoLiveProcessTakesItsTurnsMode(t *testing.T) {
	launch := func(t *testing.T) (*Router, *store.Store) {
		t.Helper()
		r, st, _ := postsDeferralThread(t, "s", true)
		handleToolStart(t, r, "t1", "bg-top", "Bash", map[string]any{
			"toolName": "Bash", "is_background": true, "input": map[string]any{"command": "sleep 999"},
		})
		if row := mustItem(t, st, "t1", "bg-top"); row.Posts != store.PostsTurn {
			t.Fatalf("the launch's posts = %d, want it in the posts turn", row.Posts)
		}
		return r, st
	}
	completion := func(t *testing.T, st *store.Store) store.Item {
		t.Helper()
		dones := findItemsByKind(t, st, "t1", itemKindBackgroundDone)
		if len(dones) != 1 {
			t.Fatalf("completions = %+v, want one", dones)
		}
		return dones[0]
	}
	cases := map[string]struct {
		settle func(t *testing.T, r *Router, st *store.Store)
		want   int
	}{
		"the boot's sweep": {settle: func(t *testing.T, _ *Router, st *store.Store) {
			boot, _, _ := newTestRouterWith(t, st, RouterConfig{})
			if _, err := boot.RecoverOrphanedBackgroundTasks(); err != nil {
				t.Fatal(err)
			}
		}, want: store.PostsTurn},
		"a session's end after its cleanup": {settle: func(t *testing.T, r *Router, _ *store.Store) {
			r.CleanupThread("t1")
			if _, err := r.SettleBackgroundLaunchesForSessionEnd("t1"); err != nil {
				t.Fatal(err)
			}
		}, want: store.PostsTurn},
		"a live ordinary session": {settle: func(t *testing.T, r *Router, _ *store.Store) {
			r.MarkThreadActive("t1", "plain")
			if _, err := r.SettleBackgroundLaunchesForSessionEnd("t1"); err != nil {
				t.Fatal(err)
			}
		}, want: store.PostsNone},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, st := launch(t)
			tc.settle(t, r, st)
			if got := completion(t, st); got.Posts != tc.want || got.TurnIndex != 0 {
				t.Fatalf("completion posts %d in turn %d, want %d in turn 0", got.Posts, got.TurnIndex, tc.want)
			}
		})
	}
}

// readRuns counts the read pool's statement runs, so a test can tell
// whether a step read the store.
func readRuns(st *store.Store) uint64 {
	reader := st.PoolStats().Reader
	return reader.StatementHits + reader.StatementMisses
}

// A turn whose only row is the user row its start raised is in posts once
// its process is gone, and a live process answers from its own turns
// without reading the store, though the store would say otherwise.
func TestAPostsTurnsModeIsReadFromTheStoreOnlyWithNoLiveProcess(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	if err := st.InsertItem(store.Item{ID: "ask", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user",
		Summary: "fix it", Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	r.MarkThreadActive("t1", "posts")
	r.AdmitPostsSession("t1", "posts")
	startTurnOf(t, r, "t1", "posts", 1)
	if row := mustItem(t, st, "t1", "ask"); row.Posts != store.PostsTurn {
		t.Fatalf("the user row's posts = %d, want it raised", row.Posts)
	}

	r.CleanupThread("t1")
	if !r.isPostsTurn("t1", 1) {
		t.Fatal("a turn holding only its raised user row read as ordinary with no process")
	}

	r.MarkThreadActive("t1", "plain")
	before := readRuns(st)
	if r.isPostsTurn("t1", 1) {
		t.Fatal("a live ordinary process took the mode of the turn's rows")
	}
	if ran := readRuns(st) - before; ran != 0 {
		t.Fatalf("a live process read the store %d times for its turn's mode", ran)
	}
}
