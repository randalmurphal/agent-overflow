package app

import (
	"agent-overflow/internal/posttags"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
)

const attentionReason = "Pick the release date before Friday"

func quietTurnCompleted(a *App, quiet bool) func() {
	return func() {
		a.emit(triage.TurnCompletedChannel.With(triage.TurnCompletedEvent{ThreadID: mappingThreadID, TurnID: "turn-1", CountsAsActivity: true, StopReason: "end_turn", Quiet: quiet}))
	}
}

// raiseFlag raises the mapping thread's flag with a post, as its agent
// does.
func raiseFlag(t *testing.T, a *App, kind string) {
	t.Helper()
	postFlag(t, a, mappingThreadID, store.PostAttention{Kind: kind, Reason: attentionReason, At: time.Now().UnixMilli()})
}

// postFlag gives threadID the flag attention, as a post does
// (triage.Router), and says what it did as the router's PostFlagChanged
// does.
func postFlag(t *testing.T, a *App, threadID string, attention store.PostAttention) {
	t.Helper()
	thread, changed, err := a.store.SetPostAttention(threadID, attention)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if changed {
		a.sayPostFlag(threadID, thread)
	}
}

// A raised flag is said when raised, under its own id, as the flag's kind
// and never with the agent's reason; the turn that raised it ending cleanly,
// quiet or not, says nothing beside it.
func TestARaisedFlagIsSaidAtTheRaise(t *testing.T) {
	t.Parallel()
	t.Run("a quiet turn with no flag", func(t *testing.T) {
		t.Parallel()
		app, recorder := newNotificationMappingApp(t)
		if sends := settled(t, app, recorder, quietTurnCompleted(app, true)); len(sends) != 0 {
			t.Fatalf("a quiet turn notified: %#v", sends)
		}
	})
	for _, tc := range []struct {
		name  string
		kind  string
		quiet bool
		body  string
	}{
		{"a quiet turn that flagged a decision", store.AttentionDecision, true, "Needs your decision"},
		{"a turn that flagged a review", store.AttentionReview, false, "Ready for your review"},
		{"a turn that flagged a problem", store.AttentionProblem, false, "Hit a problem that needs you"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, recorder := newNotificationMappingApp(t)
			raiseFlag(t, app, tc.kind)
			sends := settled(t, app, recorder, quietTurnCompleted(app, tc.quiet))
			if len(sends) != 1 || sends[0].Kind != notify.KindThreadAttention || sends[0].Body != tc.body || sends[0].Title != mappingTitle || sends[0].ID != "attention:"+mappingThreadID {
				t.Fatalf("sends = %#v, want one %s notification saying %q", sends, notify.KindThreadAttention, tc.body)
			}
			if strings.Contains(sends[0].Body, attentionReason) || strings.Contains(sends[0].Title, attentionReason) {
				t.Fatalf("the agent's reason reached the notification: %#v", sends[0])
			}
		})
	}
}

// A raise that another replaces before it is said is not said as the later
// one: the person hears the flag that stands, once.
func TestAReplacedRaiseIsNotSaidTwice(t *testing.T) {
	t.Parallel()
	app, recorder := newNotificationMappingApp(t)
	raised := make(chan struct{})
	app.queueNotification(func() (notify.Notification, bool) {
		<-raised
		return notify.Notification{}, false
	})
	raiseFlag(t, app, store.AttentionReview)
	raiseFlag(t, app, store.AttentionDecision)
	close(raised)
	sends := settled(t, app, recorder, quietTurnCompleted(app, true))
	if len(sends) != 1 || sends[0].Body != "Needs your decision" {
		t.Fatalf("sends = %#v, want the standing flag once", sends)
	}
}

// While a flag is pending and unread, no later turn's start withdraws its
// notification and no later clean end says anything; a failure says Failed
// beside it, under the rest id, neither withdrawing nor replacing it.
func TestLaterTurnsLeaveARaisedFlag(t *testing.T) {
	t.Parallel()
	h := newTurnHarness(t, "flag-later-turns")
	attention, rest := "attention:"+h.thread, "thread:"+h.thread
	n := h.expectSends(0, "retract "+rest) // turn 0's start
	h.raise(store.AttentionReview)
	h.end()
	h.start() // a worker's answer, say
	h.end()
	h.start()
	h.fail()
	h.expectSends(n,
		string(notify.KindThreadAttention)+" "+attention,
		"retract "+rest,
		"retract "+rest,
		string(notify.KindError)+" "+rest)
}

// A flag raised in a turn that a queued message splits is said at the
// raise, before the split, which gives the first turn no completion of its
// own.
func TestAFlagRaisedInASplitTurnIsSaid(t *testing.T) {
	t.Parallel()
	h := newTurnHarness(t, "flag-split-turn")
	attention, rest := "attention:"+h.thread, "thread:"+h.thread
	completions := captureOrderedEmissions(h.app, string(eventchan.ProviderTurnCompleted))
	n := h.expectSends(0, "retract "+rest)
	h.raise(store.AttentionDecision)
	n = h.expectSends(n, string(notify.KindThreadAttention)+" "+attention)
	h.send("user:1", "uuid-1", personMeta)
	h.lifecycle("uuid-1", provider.CommandStarted)
	h.echo("uuid-1")
	if got := h.app.triageRouter().OpenTurnIndex(h.thread); got != 1 {
		t.Fatalf("the queued message opened turn %d, want 1", got)
	}
	h.end()
	if got := len(completions()); got != 1 {
		t.Fatalf("turn completions = %d, want only the second turn's", got)
	}
	h.expectSends(n, "retract "+rest) // the second turn's start
}

// Lowering a flag withdraws its notification and nothing else: a standing
// completion, failure or provider exit stays.
func TestLoweringAFlagTakesBackOnlyItsNotification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rest func(h *turnHarness) // leaves a notification under the rest id
		kind notify.Kind
	}{
		{"a completion", func(h *turnHarness) { h.end() }, notify.KindTurnComplete},
		{"a failure", func(h *turnHarness) { h.fail() }, notify.KindError},
		{"a provider exit", func(h *turnHarness) {
			h.handle(provider.ProviderEvent{Kind: provider.EventSessionStatus, Content: "error"})
		}, notify.KindError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTurnHarness(t, "flag-lower-"+strings.ReplaceAll(tc.name, " ", "-"))
			attention, rest := "attention:"+h.thread, "thread:"+h.thread
			n := h.expectSends(0, "retract "+rest)
			tc.rest(h)
			h.raise(store.AttentionProblem)
			h.lower()
			h.expectSends(n,
				string(tc.kind)+" "+rest,
				string(notify.KindThreadAttention)+" "+attention,
				"retract "+attention)
			if row, _ := h.app.store.GetThread(h.thread); row.Attention != nil {
				t.Fatalf("attention = %+v after lowering", row.Attention)
			}
			// Lowering again finds no flag and sends nothing.
			n = len(h.sends())
			h.lower()
			h.expectSends(n)
		})
	}
}

// A read that covers a pending flag withdraws its notification, on every
// read a person makes (MarkThreadReadShown, MarkThreadsRead), and a read that
// covers no pending flag withdraws nothing.
func TestReadingAFlagTakesItsNotificationBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		read func(h *turnHarness) error
	}{
		{"MarkThreadReadShown", func(h *turnHarness) error {
			return h.app.MarkThreadReadShown(t.Context(), h.thread, time.Now().UnixMilli()+10_000)
		}},
		{"MarkThreadsRead", func(h *turnHarness) error {
			_, err := h.app.MarkThreadsRead([]string{h.thread})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTurnHarness(t, "flag-read-"+tc.name)
			attention, rest := "attention:"+h.thread, "thread:"+h.thread
			n := h.expectSends(0, "retract "+rest)
			h.raise(store.AttentionReview)
			h.end()
			if err := tc.read(h); err != nil {
				t.Fatal(err)
			}
			n = h.expectSends(n, string(notify.KindThreadAttention)+" "+attention, "retract "+rest, "retract "+attention)
			// The flag read, the next turn completes as with no flag, and
			// reading that completion withdraws its rest notification too.
			h.start()
			h.end()
			if err := tc.read(h); err != nil {
				t.Fatal(err)
			}
			h.expectSends(n, "retract "+rest, string(notify.KindTurnComplete)+" "+rest, "retract "+rest)
		})
	}
}

// A withdrawal never takes the card of a flag pending when its job runs:
// a read or a lower followed by a raise leaves the new raise's card.
func TestAWithdrawalLeavesAPendingFlagsCard(t *testing.T) {
	t.Parallel()
	h := newTurnHarness(t, "flag-withdraw-pending")
	n := h.expectSends(0, "retract thread:"+h.thread)
	if _, _, err := h.app.store.SetThreadAttentionIfNonePending(h.thread, store.AttentionReview, attentionReason, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	h.app.withdrawAttention(h.thread)
	n = h.expectSends(n)
	if _, _, err := h.app.store.SetPostAttention(h.thread, store.PostAttention{Lower: true}); err != nil {
		t.Fatal(err)
	}
	h.app.withdrawAttention(h.thread)
	h.expectSends(n, "retract attention:"+h.thread)
}

// Loading a flagged thread into a pane (SwitchThread) leaves the flag's
// notification standing; reading it (MarkThreadRead, which the focused pane
// sends once the person sees the thread) takes the notification back.
// Reading one with no flag sends nothing.
func TestReadingAFlaggedThreadTakesItsNotificationBack(t *testing.T) {
	t.Parallel()
	open := func(h *turnHarness) {
		h.t.Helper()
		if _, err := h.app.SwitchThread(h.thread); err != nil {
			h.t.Fatal(err)
		}
	}
	read := func(h *turnHarness) {
		h.t.Helper()
		if _, err := h.app.MarkThreadsRead([]string{h.thread}); err != nil {
			h.t.Fatal(err)
		}
	}
	t.Run("a raised flag", func(t *testing.T) {
		t.Parallel()
		h := newTurnHarness(t, "flag-open-raised")
		n := h.expectSends(0, "retract thread:"+h.thread)
		h.raise(store.AttentionDecision)
		n = h.expectSends(n, string(notify.KindThreadAttention)+" attention:"+h.thread)
		open(h)
		n = h.expectSends(n)
		read(h)
		h.expectSends(n, "retract attention:"+h.thread)
	})
	t.Run("no flag", func(t *testing.T) {
		t.Parallel()
		h := newTurnHarness(t, "flag-open-none")
		h.end()
		n := h.expectSends(0, "retract thread:"+h.thread, string(notify.KindTurnComplete)+" thread:"+h.thread)
		open(h)
		read(h)
		h.expectSends(n, "retract thread:"+h.thread)
	})
}

func TestWithdrawThreadReadDoesNotRetractNewerUnreadCompletion(t *testing.T) {
	t.Parallel()
	h := newTurnHarness(t, "read-race-newer")
	h.end()
	n := h.expectSends(0, "retract thread:"+h.thread, string(notify.KindTurnComplete)+" thread:"+h.thread)

	// Record the completion timestamp of turn 1, then complete turn 2 at a
	// strictly later timestamp. A stale MarkThreadReadShown carrying turn 1's
	// shownAt must leave turn 2 unread and must NOT retract thread:<id>.
	first, err := h.app.store.GetThread(h.thread)
	if err != nil {
		t.Fatal(err)
	}
	shownAt := first.UpdatedAt
	time.Sleep(5 * time.Millisecond)
	h.start()
	h.end()
	n = h.expectSends(n, "retract thread:"+h.thread, string(notify.KindTurnComplete)+" thread:"+h.thread)

	if err := h.app.MarkThreadReadShown(context.Background(), h.thread, shownAt); err != nil {
		t.Fatal(err)
	}
	h.expectSends(n)

	// Reading through the newer completion DOES retract thread:<id>.
	second, err := h.app.store.GetThread(h.thread)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.app.MarkThreadReadShown(context.Background(), h.thread, second.UpdatedAt+1000); err != nil {
		t.Fatal(err)
	}
	h.expectSends(n, "retract thread:"+h.thread)
}

// A flag the retired thread_attention tool raised before the upgrade is the
// threads row a post's needs writes: later turns, on either side of the
// switch, leave it standing, and only a read that covers it or a post with
// needs none takes it down.
func TestAFlagRaisedBeforeTheUpgradeStandsUntilReadOrLowered(t *testing.T) {
	t.Parallel()
	thread := func(h *turnHarness) store.Thread {
		h.t.Helper()
		thread, err := h.app.store.GetThread(h.thread)
		if err != nil {
			h.t.Fatal(err)
		}
		return thread
	}
	for _, tc := range []struct {
		name string
		take func(*turnHarness)
	}{
		{"read", func(h *turnHarness) {
			if _, err := h.app.MarkThreadsRead([]string{h.thread}); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"lowered by a post", (*turnHarness).lower},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTurnHarness(t, "flag-before-upgrade-"+strings.ReplaceAll(tc.name, " ", "-"))
			if _, _, err := h.app.store.SetThreadAttentionIfNonePending(h.thread, store.AttentionReview, attentionReason, time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			h.end()
			h.start()
			h.end()
			if got := thread(h); !got.AttentionPending() || got.Attention.Kind != store.AttentionReview || got.Attention.Reason != attentionReason {
				t.Fatalf("after later turns the flag is %+v, want the review flag pending", got.Attention)
			}
			tc.take(h)
			if got := thread(h); got.AttentionPending() {
				t.Fatalf("the flag is still pending: %+v", got.Attention)
			}
		})
	}
}

// A screen's read carries the target it showed: a flag raised after that
// target keeps its notification, and a read that covers it takes it back.
func TestAShownReadWithdrawsOnlyAFlagItShowed(t *testing.T) {
	t.Parallel()
	h := newTurnHarness(t, "flag-shown-read")
	n := h.expectSends(0, "retract thread:"+h.thread)
	h.raise(store.AttentionDecision)
	n = h.expectSends(n, string(notify.KindThreadAttention)+" attention:"+h.thread)
	row, err := h.app.store.GetThread(h.thread)
	if err != nil || row.Attention == nil {
		t.Fatalf("GetThread = %+v, %v; want the raised flag", row.Attention, err)
	}
	if err := h.app.MarkThreadReadShown(context.Background(), h.thread, row.Attention.At-1); err != nil {
		t.Fatal(err)
	}
	n = h.expectSends(n)
	if err := h.app.MarkThreadReadShown(context.Background(), h.thread, row.Attention.At); err != nil {
		t.Fatal(err)
	}
	h.expectSends(n, "retract attention:"+h.thread)
}

// A post whose needs flags the thread raises the flag and moves the thread
// up the sidebar in one write, and says so on thread:updated.
func TestAFlaggedPostRaisesTheFlagAndMovesTheThreadUp(t *testing.T) {
	t.Parallel()
	app, _ := newNotificationMappingApp(t)
	before, err := app.store.GetThread(mappingThreadID)
	if err != nil {
		t.Fatal(err)
	}
	frames := captureOrderedEmissions(app, string(eventchan.ThreadUpdated))

	raiseFlag(t, app, store.AttentionReview)
	row, err := app.store.GetThread(mappingThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if !row.AttentionPending() || row.Attention.Kind != store.AttentionReview {
		t.Fatalf("attention = %+v, want a pending review", row.Attention)
	}
	if row.UpdatedAt <= before.UpdatedAt {
		t.Errorf("updated_at = %d, want it past %d: a flag moves the thread up", row.UpdatedAt, before.UpdatedAt)
	}
	var announced bool
	for _, frame := range frames() {
		if event, ok := frame.data.(triage.ThreadUpdateEvent); ok && event.Thread != nil && event.Thread.Attention != nil {
			announced = true
		}
	}
	if !announced {
		t.Error("no thread:updated frame carried the flag")
	}
}

// The attention kinds are one set in the store, a post's needs and the
// notification: each needs kind is one the store accepts, and each has a
// phrase of its own when raised.
func TestAttentionKindsAgreeAcrossTheStorePostsAndNotification(t *testing.T) {
	t.Parallel()
	needs := []string{posttags.NeedsDecision, posttags.NeedsReview, posttags.NeedsProblem}
	if !slices.Equal(needs, store.AttentionKinds()) {
		t.Errorf("needs kinds %v, store kinds %v: want one set", needs, store.AttentionKinds())
	}
	phrases := map[string]string{}
	for _, kind := range store.AttentionKinds() {
		rest, ok := notify.MapAttentionRaised(notify.AttentionRaised{Thread: notify.ThreadRef{ID: "t", Attention: kind}})
		if !ok || rest.Send.Kind != notify.KindThreadAttention || rest.Send.Body == notify.KindPhrase(notify.KindThreadAttention) {
			t.Errorf("kind %q at rest = %#v, want a phrase of its own", kind, rest.Send)
		}
		if other, seen := phrases[rest.Send.Body]; seen {
			t.Errorf("kinds %q and %q both say %q", other, kind, rest.Send.Body)
		}
		phrases[rest.Send.Body] = kind
	}
	if store.ValidAttentionKind(posttags.NeedsNone) {
		t.Error("the store accepts none as a kind")
	}
}

// turnHarness drives a real router whose deliveries reach the app as in
// production (onSendDelivered), for a thread whose turn 0 is running.
// Its notifications reach a recorder installed before turn 0 starts, so
// every send the turns cause is in it.
type turnHarness struct {
	t        *testing.T
	app      *App
	thread   string
	recorder *recordingNotificationSender
}

func newTurnHarness(t *testing.T, name string) *turnHarness {
	t.Helper()
	app := newTestAppWithStore(t)
	recorder := &recordingNotificationSender{}
	app.osNotifications = recorder
	app.storeIdentity.Store(&store.Identity{BackendID: "backend-under-test"})
	app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: app.emit, SendDelivered: app.onSendDelivered}))
	thread := testThread(name)
	thread.CreatedAt -= 1_000 // read before anything a test does
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	h := &turnHarness{t: t, app: app, thread: thread.ID, recorder: recorder}
	h.handle(provider.ProviderEvent{Kind: provider.EventTurnStart})
	return h
}

// sends is every notification send so far, as "kind id" or "retract id",
// once the notification queue has run what the harness caused.
func (h *turnHarness) sends() []string {
	h.t.Helper()
	h.app.notifications.queue.Wait()
	var out []string
	for _, send := range h.recorder.snapshot() {
		if send.Retract {
			out = append(out, "retract "+send.ID)
		} else {
			out = append(out, string(send.Kind)+" "+send.ID)
		}
	}
	return out
}

// expectSends checks the sends since from, and returns the count so far.
func (h *turnHarness) expectSends(from int, want ...string) int {
	h.t.Helper()
	got := h.sends()
	if !slices.Equal(got[from:], want) {
		h.t.Fatalf("sends = %q, want %q", got[from:], want)
	}
	return len(got)
}

// raise raises the flag as a post of its agent does,
// and waits for the raise to be said: it is mapped on the notification
// queue, and a lower or a read that lands first leaves it nothing to say.
func (h *turnHarness) raise(kind string) {
	h.t.Helper()
	postFlag(h.t, h.app, h.thread, store.PostAttention{Kind: kind, Reason: attentionReason, At: time.Now().UnixMilli()})
	h.app.notifications.queue.Wait()
}

// lower lowers the flag with a post whose needs is none.
func (h *turnHarness) lower() {
	h.t.Helper()
	postFlag(h.t, h.app, h.thread, store.PostAttention{Lower: true})
}

func (h *turnHarness) start() {
	h.t.Helper()
	h.handle(provider.ProviderEvent{Kind: provider.EventTurnStart})
}

// fail ends the running turn with the provider's error, as a failed turn
// ends.
func (h *turnHarness) fail() {
	h.t.Helper()
	h.handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "error", ErrorMessage: "the provider returned 529"}})
}

func (h *turnHarness) handle(evt provider.ProviderEvent) {
	h.t.Helper()
	evt.ThreadID, evt.Timestamp = h.thread, time.Now()
	if err := h.app.triageRouter().Handle(evt); err != nil {
		h.t.Fatalf("%s: %v", evt.Kind, err)
	}
}

// send writes a message into the running turn: its row, persisted at the
// next turn's index, and its pending send naming its members.
func (h *turnHarness) send(rowID, uuid, meta string) {
	h.t.Helper()
	now := time.Now().UnixMilli()
	if _, err := h.app.store.AppendItem(store.Item{
		ID: rowID, ThreadID: h.thread, TurnIndex: 1, Kind: "user_text", Role: "user",
		Status: "completed", Summary: "x", Meta: meta, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		h.t.Fatal(err)
	}
	members, _ := usermessage.SendOfRow(meta)
	h.app.triageRouter().RegisterPendingSendWithExpectation(h.thread, rowID, 1, triage.PendingSendExpectation{
		ProviderItemID: uuid, Members: members,
	})
	h.lifecycle(uuid, provider.CommandQueued)
}

func (h *turnHarness) lifecycle(uuid string, state provider.CommandLifecycleState) {
	h.t.Helper()
	meta, err := json.Marshal(provider.CommandLifecycleMeta{CommandUUID: uuid, State: state})
	if err != nil {
		h.t.Fatal(err)
	}
	h.handle(provider.ProviderEvent{Kind: provider.EventCommandLifecycle, ItemID: uuid, Meta: meta})
}

func (h *turnHarness) echo(uuid string) {
	h.t.Helper()
	meta, err := json.Marshal(map[string]any{"provider_item_id": uuid})
	if err != nil {
		h.t.Fatal(err)
	}
	h.handle(provider.ProviderEvent{Kind: provider.EventUserText, ItemID: uuid, Content: "x", Meta: meta})
}

func (h *turnHarness) init(opener provider.TurnOpener) {
	h.t.Helper()
	meta, err := json.Marshal(provider.SessionInfo{TurnOpener: opener})
	if err != nil {
		h.t.Fatal(err)
	}
	h.handle(provider.ProviderEvent{Kind: provider.EventInit, Meta: meta})
}

// end ends the running turn cleanly and waits for the completion to be
// mapped: it is mapped on the notification queue against the flag pending
// when its job runs, so a raise, lower or read that lands first changes
// what it says.
func (h *turnHarness) end() {
	h.t.Helper()
	h.handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}})
	h.app.notifications.queue.Wait()
}

const (
	wakeMeta          = `{"sendId":"agent-wake:w1:1","origin":"agent-wake"}`
	personMeta        = `{"sendId":"send-1"}`
	reminderWakeMeta  = `{"sendId":"thread-wake:remind-tok-1","origin":"agent-thread"}`
	answerWakeMeta    = `{"sendId":"thread-wake:tok-1","origin":"agent-thread"}`
	idlessPersonJoin  = `{"sendId":"agent-wake:w1:1","joinedSendIds":["agent-wake:w1:1"],"origin":"agent-wake","joinedParts":[{"bytes":4},{"sendId":"agent-wake:w1:1","bytes":4,"origin":"agent-wake"}]}`
	personWithWakeIDs = `{"sendId":"agent-wake:w1:1","joinedSendIds":["agent-wake:w1:1","send-1"],"origin":"agent-wake"}`
)

// A turn starts as one only wakes started by what it took in, whichever
// turn its rows show in and in whichever order Claude writes `started`,
// init and echo: queued wakes taken in make it their pickup, a turn that
// took nothing in is the provider's own and never one, and a person's
// message in it makes it theirs, an id-less one joined to a wake included.
// A one-shot reminder's wake counts as a loop's; a request's answer does
// not.
func TestATurnStartsAsAWakesTurnByWhatItTookIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		meta string
		// pickup takes the message in after turn 0 ends.
		pickup      func(h *turnHarness, uuid string)
		turn        int
		wakeStarted bool
	}{
		{name: "started, init, echo", meta: wakeMeta, turn: 1, wakeStarted: true, pickup: func(h *turnHarness, uuid string) {
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
		{name: "init, echo, started", meta: wakeMeta, turn: 1, pickup: func(h *turnHarness, uuid string) {
			h.init("")
			h.echo(uuid)
			h.lifecycle(uuid, provider.CommandStarted)
		}},
		{name: "a self-woken turn first", meta: wakeMeta, turn: 2, wakeStarted: true, pickup: func(h *turnHarness, uuid string) {
			h.init("")
			if got := h.app.triageRouter().OpenTurnIndex(h.thread); got != 1 {
				h.t.Fatalf("the self-woken turn is %d, want 1", got)
			}
			if h.app.agentWakeTurnStarted(h.thread) {
				h.t.Fatal("the turn Claude woke itself for started as a wake's")
			}
			h.end()
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
		{name: "a person's message", meta: personMeta, turn: 1, pickup: func(h *turnHarness, uuid string) {
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
		{name: "a person's message joined to a wake", meta: personWithWakeIDs, turn: 1, pickup: func(h *turnHarness, uuid string) {
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
		{name: "an id-less person's message joined to a wake", meta: idlessPersonJoin, turn: 1, pickup: func(h *turnHarness, uuid string) {
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
		{name: "a reminder's wake", meta: reminderWakeMeta, turn: 1, wakeStarted: true, pickup: func(h *turnHarness, uuid string) {
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
		{name: "a request's answer", meta: answerWakeMeta, turn: 1, pickup: func(h *turnHarness, uuid string) {
			h.lifecycle(uuid, provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo(uuid)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTurnHarness(t, "wake-start-"+strings.ReplaceAll(tc.name, " ", "-"))
			h.send("user:1", "uuid-1", tc.meta)
			h.end()
			tc.pickup(h, "uuid-1")
			if got := h.app.triageRouter().OpenTurnIndex(h.thread); got != tc.turn {
				t.Fatalf("the turn that took the message in is %d, want %d", got, tc.turn)
			}
			if got := h.app.agentWakeTurnStarted(h.thread); got != tc.wakeStarted {
				t.Fatalf("the turn started as a wake's = %v, want %v", got, tc.wakeStarted)
			}
		})
	}
}

// A turn a loop's or a watch's wake or a one-shot reminder opens ends as
// the agent's ordinary turn does, as one a request's answer opens: its
// clean end says Completed. Its start withdraws nothing the user has not
// read; an answer's turn's start withdraws the thread's rest notification.
func TestAWakesTurnSaysItsCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		meta     string
		withdraw bool
	}{
		{name: "a loop's wake", meta: wakeMeta},
		{name: "a reminder's wake", meta: reminderWakeMeta},
		{name: "a request's answer", meta: answerWakeMeta, withdraw: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTurnHarness(t, "silent-"+strings.ReplaceAll(tc.name, " ", "-"))
			rest := "thread:" + h.thread
			h.send("user:1", "uuid-1", tc.meta)
			h.end()
			n := h.expectSends(0, "retract "+rest, string(notify.KindTurnComplete)+" "+rest)
			h.lifecycle("uuid-1", provider.CommandStarted)
			h.init(provider.TurnOpenerCommand)
			h.echo("uuid-1")
			h.end()
			if !tc.withdraw {
				h.expectSends(n, string(notify.KindTurnComplete)+" "+rest)
				return
			}
			h.expectSends(n, "retract "+rest, string(notify.KindTurnComplete)+" "+rest)
		})
	}
}

// A dispatch starts a wake's turn when every message it sends is one the
// agent scheduled: a loop's or a watch's wake, or a one-shot reminder's.
func TestADispatchOfScheduledMessagesIsAWakes(t *testing.T) {
	t.Parallel()
	group := func(ids ...string) []flushMember {
		members := make([]flushMember, len(ids))
		for i, id := range ids {
			members[i].payload.SendID = id
		}
		return members
	}
	for _, tc := range []struct {
		name    string
		members []flushMember
		want    bool
	}{
		{"a loop's wake", group("agent-wake:w1:1"), true},
		{"a reminder's wake", group("thread-wake:remind-tok-1"), true},
		{"a reminder joined to a loop's wake", group("agent-wake:w1:1", "thread-wake:remind-tok-1"), true},
		{"a request's answer", group("thread-wake:tok-1"), false},
		{"a person's message joined to a reminder's", group("thread-wake:remind-tok-1", "send-1"), false},
		{"nothing", nil, false},
	} {
		if got := flushGroupIsAgentWakes(tc.members); got != tc.want {
			t.Errorf("%s: flushGroupIsAgentWakes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// What a turn took in stays for a later round of it, and goes once a later
// turn ends, and with the session; a merge's rebind moves it.
func TestAWakesTurnsIntakeOutlivesItsRoundsAndNotTheNextTurn(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	const thread = "intake-rounds"
	startsAsWakes := func(turn int) bool {
		t.Helper()
		app.noteAgentWakeTurnStart(thread, turn)
		return app.agentWakeTurnStarted(thread)
	}
	app.noteAgentTurnIntake(thread, triage.SendDelivery{UserItemID: "user:3", TurnIndex: 3, Members: []string{"agent-wake:w1:3"}})
	app.noteAgentTurnIntake(thread, triage.SendDelivery{UserItemID: "user:9", AwaitingTurn: true, Members: []string{"send-1"}})
	if !startsAsWakes(3) {
		t.Fatal("the pickup turn did not start as a wake's")
	}
	app.endAgentWakeTurn(thread, 3)
	if app.agentWakeTurnStarted(thread) {
		t.Fatal("the mark outlived its turn's end")
	}
	if !startsAsWakes(3) {
		t.Fatal("a later round of the pickup turn did not start as a wake's")
	}
	app.endAgentWakeTurn(thread, 3)
	if startsAsWakes(4) {
		t.Fatal("the turn after the pickup, which took nothing in, started as a wake's")
	}
	app.endAgentWakeTurn(thread, 4)
	if startsAsWakes(3) {
		t.Fatal("the pickup outlived the turn after it")
	}
	app.noteAgentTurnIntake(thread, triage.SendDelivery{UserItemID: "user:5", TurnIndex: 5, Members: []string{"agent-wake:w1:5"}})
	app.noteAgentTurnIntake(thread, triage.SendDelivery{UserItemID: "user:6", TurnIndex: 6, Rebind: true, ReboundFrom: 5, Members: []string{"send-2"}})
	if startsAsWakes(5) || startsAsWakes(6) {
		t.Fatal("a merge's rebind left the emptied turn a wake's or made the person's turn one")
	}
	app.noteAgentWakeDispatch(thread, true, true)
	app.forgetAgentWakeTurns(thread)
	s := &app.agentWakes.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.intake) != 0 || len(s.started) != 0 {
		t.Fatalf("intake %v, marks %v after the session ended", s.intake, s.started)
	}
}

// A posts turn whose end raised the flag (TurnCompletedEvent.Flagged) says
// the flag once, as an agent's raise does; the end itself says nothing
// beside it.
func TestAFlaggedTurnEndSaysTheFlag(t *testing.T) {
	t.Parallel()
	app, recorder := newNotificationMappingApp(t)
	if _, _, err := app.store.SetThreadAttentionIfNonePending(mappingThreadID, store.AttentionProblem, triage.UnpostedTurnReason, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	sends := settled(t, app, recorder, func() {
		app.emit(triage.TurnCompletedChannel.With(triage.TurnCompletedEvent{ThreadID: mappingThreadID, TurnID: "turn-1", CountsAsActivity: true, StopReason: "end_turn", Flagged: true}))
	})
	if len(sends) != 1 || sends[0].Kind != notify.KindThreadAttention || sends[0].ID != "attention:"+mappingThreadID {
		t.Fatalf("sends = %#v, want the flag's notification", sends)
	}
}
