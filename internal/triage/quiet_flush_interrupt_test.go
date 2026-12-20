package triage

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/usermessage"
)

// TestConsumedEchoReplay_DoesNotPersistInjectedRow pins CT5: once an
// AO-sent user message's echo is consumed (pending entry popped), a
// session-resume REPLAY of the same envelope finds no pending match and
// falls to the wire-only branch, which must dedup on the consumed id
// instead of persisting an injected:wire:* duplicate of the user's own
// message. Covered per consumption shape: the eager quiet flush stamp,
// the pre-stamped direct send (unchanged-meta early return), and the
// deferred flush persist.
func TestConsumedEchoReplay_DoesNotPersistInjectedRow(t *testing.T) {
	echo := func(uuid, content string) provider.ProviderEvent {
		return provider.ProviderEvent{
			Kind: provider.EventUserText, ThreadID: "t1", Content: content,
			Meta:      json.RawMessage(`{"provider_item_id":"` + uuid + `"}`),
			Timestamp: time.Now(),
		}
	}

	t.Run("eager quiet flush", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createTestThread(t, st, "t1")
		now := time.Now().UnixMilli()
		row := store.Item{
			ID: "user:0:flush:1", ThreadID: "t1", TurnIndex: 0,
			Kind: "user_text", Role: "user", Status: "completed",
			Summary: "queued", CreatedAt: now, UpdatedAt: now,
		}
		if err := router.PersistItemQuiet(row, nil); err != nil {
			t.Fatalf("quiet persist: %v", err)
		}
		router.RegisterPendingQuietFlushSendWithExpectation("t1", "queue:q1", row, 1, now, PendingSendExpectation{ProviderItemID: "uuid-flush"})

		if err := router.Handle(echo("uuid-flush", "queued")); err != nil {
			t.Fatalf("echo: %v", err)
		}
		if err := router.Handle(echo("uuid-flush", "queued")); err != nil {
			t.Fatalf("replay: %v", err)
		}
		if _, found, _ := st.GetThreadItem("t1", "injected:wire:uuid-flush"); found {
			t.Fatal("replayed flush echo persisted an injected-context duplicate")
		}
	})

	t.Run("pre-stamped direct send", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createTestThread(t, st, "t1")
		meta, err := usermessage.MergeProviderItemID("", "uuid-direct")
		if err != nil {
			t.Fatalf("pre-stamp meta: %v", err)
		}
		now := time.Now().UnixMilli()
		if err := st.InsertItem(store.Item{
			ID: "user:0", ThreadID: "t1", TurnIndex: 0, ItemIndex: 0,
			Kind: "user_text", Role: "user", Status: "completed",
			Summary: "direct", Meta: meta, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("insert row: %v", err)
		}
		router.RegisterPendingSendWithExpectation("t1", "user:0", 0, PendingSendExpectation{ProviderItemID: "uuid-direct"})

		if err := router.Handle(echo("uuid-direct", "direct")); err != nil {
			t.Fatalf("echo: %v", err)
		}
		if err := router.Handle(echo("uuid-direct", "direct")); err != nil {
			t.Fatalf("replay: %v", err)
		}
		if _, found, _ := st.GetThreadItem("t1", "injected:wire:uuid-direct"); found {
			t.Fatal("replayed direct-send echo persisted an injected-context duplicate")
		}
	})

	t.Run("deferred flush", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createTestThread(t, st, "t1")
		router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", store.Item{
			ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
			Kind: "user_text", Role: "user", Status: "completed",
			Summary: "deferred",
		}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "uuid-deferred"})

		if err := router.Handle(echo("uuid-deferred", "deferred")); err != nil {
			t.Fatalf("echo: %v", err)
		}
		router.WaitForPendingSettles()
		if _, found, err := st.GetThreadItem("t1", "user:1:flush:1"); err != nil || !found {
			t.Fatalf("deferred row not persisted: found=%v err=%v", found, err)
		}
		if err := router.Handle(echo("uuid-deferred", "deferred")); err != nil {
			t.Fatalf("replay: %v", err)
		}
		if _, found, _ := st.GetThreadItem("t1", "injected:wire:uuid-deferred"); found {
			t.Fatal("replayed deferred echo persisted an injected-context duplicate")
		}
	})
}

// TestEchoFailurePreDurability_ReinsertsPendingEntry:
// when echo handling fails before any
// durable write (here: the deferred item's meta is malformed, so the
// provider-id merge errors before persistItem), the popped pending
// entry is reinserted; a re-delivered echo re-matches it instead of
// persisting an injected-context duplicate. The echo's arrival proved
// the provider consumed the message, so a session-death drain must NOT
// hand it back as restorable (a draft restore would re-send content
// the provider transcript already has); it self-heals the timeline row
// from the retained copy instead.
func TestEchoFailurePreDurability_ReinsertsPendingEntry(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued text to keep",
		Meta:    "{not-json",
	}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	echo := provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued text to keep",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}
	if err := router.Handle(echo); err == nil {
		t.Fatal("echo with malformed deferred meta must error")
	}
	if !router.HasPendingSendForThread("t1") {
		t.Fatal("pending entry lost after pre-durability failure — death drain could no longer restore the message")
	}
	if _, found, _ := st.GetThreadItem("t1", "injected:wire:ao-uuid-1"); found {
		t.Fatal("failed echo persisted an injected-context row")
	}

	// A re-delivered echo re-matches the reinserted entry (fails the
	// same way here, but never falls through to the injected branch).
	if err := router.Handle(echo); err == nil {
		t.Fatal("replayed echo must still error against the malformed meta")
	}
	if _, found, _ := st.GetThreadItem("t1", "injected:wire:ao-uuid-1"); found {
		t.Fatal("replayed echo persisted an injected-context duplicate")
	}

	// the echo proved the provider consumed the message, so the
	// session-death drain returns nothing restorable; a draft restore
	// would re-send content the provider transcript already has. (This
	// fixture's malformed meta also defeats the drain's self-heal
	// persist: loudly logged; production deferred rows carry
	// Marshal-built meta, so the heal itself is pinned in
	// TestEchoConsumedEntries_DrainSelfHealsInsteadOfRestoring.)
	drained := router.DrainUnconfirmedFlushItems("t1")
	if len(drained) != 0 {
		t.Fatalf("drain after consumed echo = %+v, want nothing restorable", drained)
	}
	if router.HasPendingSendForThread("t1") {
		t.Fatal("drain left the echo-consumed entry registered")
	}
}

// TestEchoConsumedEntries_DrainSelfHealsInsteadOfRestoring pins the
// Drain semantics for both retained-copy shapes. EchoConsumed
// entries (reinserted after a pre-durability echo failure: the
// provider transcript provably contains the message) must not be
// returned as restorable: deleting the persisted quiet row and pushing
// the message back into the draft would re-send content the provider
// context already has. Instead the drain leaves an
// existing row in place and persists a missing one from the retained
// copy.
func TestEchoConsumedEntries_DrainSelfHealsInsteadOfRestoring(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	// Quiet-row shape: the row is already in the store; only the echo's
	// stamp write was lost. Heal is a no-op: the row must survive.
	quietRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "eager quiet text",
	}
	if err := router.PersistItemQuiet(quietRow, nil); err != nil {
		t.Fatalf("persist quiet row: %v", err)
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:1:flush:1", QueueItemID: "queue:q1", TurnIndex: 1,
		Shape:        sendShapeFlush,
		QuietItem:    &quietRow,
		Confirmation: testConfirmationPlan(quietRow, ""),
	})

	// Deferred shape: the retained copy never reached the store (the
	// eager persist and the echo both failed transiently). The drain
	// persists it so the timeline matches the provider transcript.
	deferredRow := store.Item{
		ID: "user:2:flush:1", ThreadID: "t1", TurnIndex: 2,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "deferred text",
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:2:flush:1", QueueItemID: "queue:q2", TurnIndex: 2,
		Shape:        sendShapeFlush,
		DeferredItem: &deferredRow,
		Confirmation: testConfirmationPlan(deferredRow, ""),
	})

	drained := router.DrainUnconfirmedFlushItems("t1")
	if len(drained) != 0 {
		t.Fatalf("drain of echo-consumed entries = %+v, want nothing restorable", drained)
	}
	kept, found, err := st.GetThreadItem("t1", "user:1:flush:1")
	if err != nil || !found {
		t.Fatalf("quiet row after drain: found=%v err=%v", found, err)
	}
	if kept.Summary != "eager quiet text" {
		t.Fatalf("quiet row summary = %q, want unchanged content", kept.Summary)
	}
	healed, found, err := st.GetThreadItem("t1", "user:2:flush:1")
	if err != nil || !found {
		t.Fatalf("self-healed deferred row after drain: found=%v err=%v", found, err)
	}
	if healed.Summary != "deferred text" {
		t.Fatalf("self-healed row summary = %q, want the retained copy", healed.Summary)
	}
	if router.HasPendingSendForThread("t1") {
		t.Fatal("drain left echo-consumed entries registered")
	}
}

// TestOpenTurnIndex_SamplesLiveTurn pins the sampler: -1 with no
// turn in flight, the open index otherwise.
func TestOpenTurnIndex_SamplesLiveTurn(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	if got := router.OpenTurnIndex("t1"); got != -1 {
		t.Fatalf("OpenTurnIndex with no open turn = %d, want -1", got)
	}
	seedOpenTurn(t, router, st, "t1", 3)
	if got := router.OpenTurnIndex("t1"); got != 3 {
		t.Fatalf("OpenTurnIndex = %d, want 3", got)
	}
}

// TestEchoConsumedDrain_StampsStashedEchoIdentity:
// a reinserted EchoConsumed entry carries the failed echo's wire
// identity, and the session-death self-heal stamps it: onto an
// existing row (only the echo's write was lost) and into a re-persisted
// retained copy alike. Without the stamp the entry is dropped with the
// row permanently anchor-less: a later revert would ordinal-walk or
// full-clone while the provider transcript still contains the message.
func TestEchoConsumedDrain_StampsStashedEchoIdentity(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	// Existing-row shape: the row is in the store; the echo's stamp
	// write failed. The heal must stamp, not skip.
	quietRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "eager quiet text",
	}
	if err := router.PersistItemQuiet(quietRow, nil); err != nil {
		t.Fatalf("persist quiet row: %v", err)
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:1:flush:1", QueueItemID: "queue:q1", TurnIndex: 1,
		Shape:              sendShapeFlush,
		QuietItem:          &quietRow,
		EchoProviderItemID: "uuid-echo-1",
		EchoParentUUID:     "uuid-parent-1",

		Confirmation: testConfirmationPlan(quietRow, ""),
	})

	if err := router.persistItem(store.Item{ID: "echo-prefix", ThreadID: "t1", TurnIndex: 2, Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "prefix"}, nil); err != nil {
		t.Fatal(err)
	}
	// Missing-row shape: the retained copy persists WITH the ids (and,
	// for a promoted row, the echo-time boundary) already merged.
	deferredRow := store.Item{
		ID: "user:2:flush:1", ThreadID: "t1", TurnIndex: 2,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "deferred text",
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:2:flush:1", QueueItemID: "queue:q2", TurnIndex: 2,
		Shape:              sendShapeFlush,
		DeferredItem:       &deferredRow,
		EchoProviderItemID: "uuid-echo-2",
		EchoParentUUID:     "uuid-parent-2",

		Confirmation: testConfirmationPlan(deferredRow, "echo-prefix"),
	})

	if drained := router.DrainUnconfirmedFlushItems("t1"); len(drained) != 0 {
		t.Fatalf("drain of echo-consumed entries = %+v, want nothing restorable", drained)
	}

	stamped, found, err := st.GetThreadItem("t1", "user:1:flush:1")
	if err != nil || !found {
		t.Fatalf("quiet row after drain: found=%v err=%v", found, err)
	}
	if got := usermessage.ReadProviderItemID(stamped.Meta); got != "uuid-echo-1" {
		t.Errorf("existing row provider_item_id = %q, want the stashed echo id", got)
	}
	if got := usermessage.ReadProviderParentUUID(stamped.Meta); got != "uuid-parent-1" {
		t.Errorf("existing row provider_parent_uuid = %q, want the stashed parent", got)
	}

	healed, found, err := st.GetThreadItem("t1", "user:2:flush:1")
	if err != nil || !found {
		t.Fatalf("healed row after drain: found=%v err=%v", found, err)
	}
	if got := usermessage.ReadProviderItemID(healed.Meta); got != "uuid-echo-2" {
		t.Errorf("healed row provider_item_id = %q, want the stashed echo id", got)
	}
	if got := usermessage.ReadProviderParentUUID(healed.Meta); got != "uuid-parent-2" {
		t.Errorf("healed row provider_parent_uuid = %q, want the stashed parent", got)
	}

}

// markUserInterruptForTest mirrors the production interrupt sequence:
// pre-ack open-turn sample + Mark, then the post-ack bookkeeping with
// that sample and token.
func markUserInterruptForTest(router *Router, threadID string) (string, error) {
	sample := router.SampleInterrupt(threadID)
	tok := router.MarkFlushSendsInterrupted(threadID, sample.Turn)
	return router.MarkInterrupt(threadID, sample, tok, StoppedByUser)
}

// TestMarkFlushSendsInterrupted_PreAckStampSettlesInterrupted:
// the interrupt paths publish the pre-ack
// interrupted-turn sample onto unconsumed pending flush entries BEFORE
// awaiting the provider ack. An echo the CLI's queue drain delivers
// during that wait (before EagerPersistDeferredFlushSends ever runs)
// must still settle the cut turn "interrupted"; the settlement claim
// blocks any later correction, so a post-ack stamp is too late.
func TestMarkFlushSendsInterrupted_PreAckStampSettlesInterrupted(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)

	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "queued",
	}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	// Pre-ack publish, then the echo lands during the ack wait: no
	// eager persist has run.
	router.MarkFlushSendsInterrupted("t1", 0)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	router.WaitForPendingSettles()

	turn0, found, err := st.GetTurn("t1:0")
	if err != nil || !found {
		t.Fatalf("turns row t1:0: found=%v err=%v", found, err)
	}
	if turn0.StopReason != "interrupted" {
		t.Errorf("turn 0 stop_reason = %q, want interrupted (echo consumed during the ack wait)", turn0.StopReason)
	}

	// A failed interrupt request restores the previous stamp (-1 for a
	// never-claimed entry): the turn was not provably cut, so a later
	// natural drain settles end_turn (restore, not wipe).
	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q2", store.Item{
		ID: "user:2:flush:1", ThreadID: "t1", TurnIndex: 2,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "second",
	}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-2"})

	tok := router.MarkFlushSendsInterrupted("t1", 1)
	router.RestoreFlushSendsInterrupted("t1", tok)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "second",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-2"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("second echo: %v", err)
	}
	router.WaitForPendingSettles()
	turn1, found, err := st.GetTurn("t1:1")
	if err != nil || !found {
		t.Fatalf("turns row t1:1: found=%v err=%v", found, err)
	}
	if turn1.StopReason != "end_turn" {
		t.Errorf("turn 1 stop_reason = %q, want end_turn (cleared stamp after a failed interrupt)", turn1.StopReason)
	}
}

// TestInterruptedQueuedEchoPredecessor_FlipsStreamsToStopped pins
// When a queued echo settles its predecessor
// "interrupted", the predecessor's in-flight streaming rows are partial
// output cut by a user interrupt and must flip to errored + " — stopped"
// BEFORE the streaming settle; the settlement claim routes the later
// truncated wire result away from the normal interrupt cleanup, so a
// completed-status settle here would permanently display partial text
// as a finished answer.
func TestInterruptedQueuedEchoPredecessor_FlipsStreamsToStopped(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)

	// Partial streaming output on the turn the interrupt cuts.
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t1", Content: "partial answer",
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("text delta: %v", err)
	}

	router.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), 0, "")
	router.WaitForPendingSettles()

	items, err := st.ListTurnItems("t1", 0)
	if err != nil {
		t.Fatalf("list turn 0 items: %v", err)
	}
	var stream store.Item
	for _, item := range items {
		if item.Kind == "assistant_text" {
			stream = item
		}
	}
	if stream.ID == "" {
		t.Fatalf("no assistant_text row in turn 0, items = %+v", items)
	}
	if stream.Status != "errored" {
		t.Errorf("interrupted stream status = %q, want errored", stream.Status)
	}
	if !strings.HasSuffix(stream.Summary, " — stopped") {
		t.Errorf("interrupted stream summary = %q, want the — stopped suffix", stream.Summary)
	}

	// Control: an end_turn predecessor settle completes its streams.
	createTestThread(t, st, "t2")
	seedOpenTurn(t, router, st, "t2", 0)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t2", Content: "finished answer",
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("t2 text delta: %v", err)
	}
	router.openQueuedEchoTurn("t2", 1, time.Now().UnixMilli(), -1, "")
	router.WaitForPendingSettles()
	items, err = st.ListTurnItems("t2", 0)
	if err != nil {
		t.Fatalf("list t2 turn 0 items: %v", err)
	}
	stream = store.Item{}
	for _, item := range items {
		if item.Kind == "assistant_text" {
			stream = item
		}
	}
	if stream.ID == "" {
		t.Fatalf("no assistant_text row in t2 turn 0, items = %+v", items)
	}
	if stream.Status != "completed" {
		t.Errorf("naturally drained stream status = %q, want completed", stream.Status)
	}
}

// TestInFlightEchoPoppedBeforeMark_SettlesInterrupted:
// the pre-ack stamp covers entries resident in the
// FIFO, but the CLI's queue drain can pop an entry a moment BEFORE
// MarkFlushSendsInterrupted runs; the mark then stamps nothing while
// the in-flight echo carries its retained -1 and would settle the cut
// turn "end_turn", with the settlement claim blocking the interrupt
// bookkeeping from ever correcting it. The thread-level marked-turn
// record closes that window.
func TestInFlightEchoPoppedBeforeMark_SettlesInterrupted(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)

	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed", Summary: "queued",
	}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	// Pop before the mark: the interrupt's pre-ack publish finds an
	// empty FIFO.
	popped, ok := router.consumeMatchingPendingSend("t1", "ao-uuid-1", "")
	if !ok {
		t.Fatal("consume did not match the registered entry")
	}
	if popped.InterruptedTurnIndex != -1 {
		t.Fatalf("popped stamp = %d, want the retained -1", popped.InterruptedTurnIndex)
	}
	router.MarkFlushSendsInterrupted("t1", 0)

	// The in-flight echo finishes and opens its turn with the stale
	// popped stamp; the record must settle the cut predecessor
	// "interrupted".
	router.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), popped.InterruptedTurnIndex, "")
	router.WaitForPendingSettles()
	turn0, found, err := st.GetTurn("t1:0")
	if err != nil || !found {
		t.Fatalf("turns row t1:0: found=%v err=%v", found, err)
	}
	if turn0.StopReason != "interrupted" {
		t.Errorf("turn 0 stop_reason = %q, want interrupted (thread-level record covers the popped entry)", turn0.StopReason)
	}
}

// TestInterruptMarkedTurnRecord_RestoreAndLinger pins the record
// transitions: a failed interrupt's restore steps the record back (a
// no-stamp mark has no stamp-epoch to fence with, so the seq fence
// carries it, including a duplicate restore), and a record lingering
// after a SUCCESSFUL interrupt matches only the turn that really was
// cut, never a later sibling's.
func TestInterruptMarkedTurnRecord_RestoreAndLinger(t *testing.T) {
	router, st, _ := newTestRouter(t)

	// Failed interrupt over an empty FIFO: restore unwinds the record;
	// the in-flight echo's predecessor settles end_turn. A duplicate
	// restore must not corrupt the unwound state.
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)
	tok := router.MarkFlushSendsInterrupted("t1", 0)
	router.RestoreFlushSendsInterrupted("t1", tok)
	router.RestoreFlushSendsInterrupted("t1", tok)
	router.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "")
	router.WaitForPendingSettles()
	turn0, found, err := st.GetTurn("t1:0")
	if err != nil || !found {
		t.Fatalf("turns row t1:0: found=%v err=%v", found, err)
	}
	if turn0.StopReason != "end_turn" {
		t.Errorf("turn 0 stop_reason = %q, want end_turn (failed interrupt's record unwound)", turn0.StopReason)
	}

	// Successful interrupt: the record settles its own turn interrupted,
	// then lingers without mislabeling the next sibling predecessor.
	createTestThread(t, st, "t2")
	seedOpenTurn(t, router, st, "t2", 0)
	router.MarkFlushSendsInterrupted("t2", 0)
	router.openQueuedEchoTurn("t2", 1, time.Now().UnixMilli(), -1, "")
	router.WaitForPendingSettles()
	cut, found, err := st.GetTurn("t2:0")
	if err != nil || !found {
		t.Fatalf("turns row t2:0: found=%v err=%v", found, err)
	}
	if cut.StopReason != "interrupted" {
		t.Errorf("turn 0 stop_reason = %q, want interrupted", cut.StopReason)
	}
	router.openQueuedEchoTurn("t2", 2, time.Now().UnixMilli(), -1, "")
	router.WaitForPendingSettles()
	sibling, found, err := st.GetTurn("t2:1")
	if err != nil || !found {
		t.Fatalf("turns row t2:1: found=%v err=%v", found, err)
	}
	if sibling.StopReason != "end_turn" {
		t.Errorf("turn 1 stop_reason = %q, want end_turn (lingering record matches only its own turn)", sibling.StopReason)
	}

	// Two overlapping FAILED no-stamp interrupts restored out of order:
	// the earlier restore removes only its own seq-keyed entry, and the
	// later restore must not resurrect the earlier (already-withdrawn)
	// mark.
	createTestThread(t, st, "t3")
	seedOpenTurn(t, router, st, "t3", 0)
	tokA := router.MarkFlushSendsInterrupted("t3", 0)
	tokB := router.MarkFlushSendsInterrupted("t3", 5)
	router.RestoreFlushSendsInterrupted("t3", tokA)
	router.RestoreFlushSendsInterrupted("t3", tokB)
	router.openQueuedEchoTurn("t3", 1, time.Now().UnixMilli(), -1, "")
	router.WaitForPendingSettles()
	outOfOrder, found, err := st.GetTurn("t3:0")
	if err != nil || !found {
		t.Fatalf("turns row t3:0: found=%v err=%v", found, err)
	}
	if outOfOrder.StopReason != "end_turn" {
		t.Errorf("turn 0 stop_reason = %q, want end_turn (both interrupts failed; no mark may survive)", outOfOrder.StopReason)
	}

	// Session replacement: revert paths REUSE turn indexes, so marks
	// must not survive MarkThreadActive; a dead session's successful
	// interrupt would otherwise settle the replacement's reused-index
	// predecessor "interrupted" with no new interrupt.
	createTestThread(t, st, "t4")
	seedOpenTurn(t, router, st, "t4", 0)
	router.MarkFlushSendsInterrupted("t4", 0)
	router.MarkThreadActive("t4", "")
	router.openQueuedEchoTurn("t4", 1, time.Now().UnixMilli(), -1, "")
	router.WaitForPendingSettles()
	reused, found, err := st.GetTurn("t4:0")
	if err != nil || !found {
		t.Fatalf("turns row t4:0: found=%v err=%v", found, err)
	}
	if reused.StopReason != "end_turn" {
		t.Errorf("turn 0 stop_reason = %q, want end_turn (marks cleared at reactivation)", reused.StopReason)
	}
}

// TestMarkInterrupt_TargetsSampledTurnNotEchoOpenedTurn pins
// A queued echo consumed during the interrupt-ack
// wait opens the queued message's own turn, so a post-ack "current
// turn" read would land the "Stopped by user" record on the NEW turn
// (which drains naturally) instead of the turn the user provably
// cut. The post-ack bookkeeping must target the pre-ack sampled turn.
func TestMarkInterrupt_TargetsSampledTurnNotEchoOpenedTurn(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)

	interruptedTurn := router.OpenTurnIndex("t1")
	tok := router.MarkFlushSendsInterrupted("t1", interruptedTurn)
	// The CLI's mid-loop queue drain echoes the queued message during
	// the ack wait; its echo opens the queued message's turn.
	router.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), interruptedTurn, "")
	router.WaitForPendingSettles()

	errID, err := router.MarkInterrupt("t1", InterruptSample{Turn: interruptedTurn}, tok, StoppedByUser)
	if err != nil {
		t.Fatalf("MarkInterrupt: %v", err)
	}
	if errID == "" {
		t.Fatal("MarkInterrupt returned no error id")
	}
	stopped, found, err := st.GetThreadItem("t1", errID)
	if err != nil || !found {
		t.Fatalf("stopped row %s: found=%v err=%v", errID, found, err)
	}
	if stopped.TurnIndex != interruptedTurn {
		t.Errorf("Stopped by user landed on turn %d, want the sampled turn %d (not the echo-opened turn)",
			stopped.TurnIndex, interruptedTurn)
	}

	// Session replacement between ack and bookkeeping: the stale token must
	// make the whole call a no-op.
	tok = router.MarkFlushSendsInterrupted("t1", 1)
	router.MarkThreadActive("t1", "")
	if errID, err := router.MarkInterrupt("t1", InterruptSample{Turn: 1}, tok, StoppedByUser); err != nil || errID != "" {
		t.Errorf("stale MarkInterrupt = (%q, %v), want a silent no-op", errID, err)
	}
}

// TestMarkInterrupt_NegativeSampleIsNoOp:
// a -1 pre-ack OpenTurnIndex sample means no turn was open: the turn
// completed in the click-to-sample race and the interrupt ack'd an
// idle CLI. The post-ack bookkeeping must be a no-op: any fallback
// resolution would relabel completed history (LastTurnIndex) or a
// queued echo's freshly opened turn as "Stopped by user".
func TestMarkInterrupt_NegativeSampleIsNoOp(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	// A completed prior turn exists (exactly what a fallback would
	// wrongly target) but nothing is open.
	if err := st.InsertTurn(store.Turn{
		TurnID: "t1:0", ThreadID: "t1", TurnIndex: 0,
		StartedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("insert turn row: %v", err)
	}
	if open := router.OpenTurnIndex("t1"); open != -1 {
		t.Fatalf("OpenTurnIndex = %d, want -1 (no open turn)", open)
	}

	tok := router.MarkFlushSendsInterrupted("t1", -1)
	errID, err := router.MarkInterrupt("t1", InterruptSample{Turn: -1}, tok, StoppedByUser)
	if err != nil {
		t.Fatalf("MarkInterrupt: %v", err)
	}
	if errID != "" {
		t.Fatalf("MarkInterrupt returned error id %q, want empty (no-op)", errID)
	}
	items, err := st.ListItems("t1")
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	for _, item := range items {
		if item.Kind == "error" {
			t.Errorf("negative sample persisted error row %s on turn %d, want none", item.ID, item.TurnIndex)
		}
	}
}

// TestRestoreFlushSendsInterrupted_EpochGuard:
// interrupt paths are not serialized against each other (a stop press
// can race the revert path's interrupt), so a failed interrupt's
// restore must not clobber a newer interrupt's live stamp, while
// overlapping interrupts that ALL fail must unwind fully in either
// failure order.
func TestRestoreFlushSendsInterrupted_EpochGuard(t *testing.T) {
	router, st, _ := newTestRouter(t)
	stamp := func(threadID string) int {
		t.Helper()
		router.mu.Lock()
		defer router.mu.Unlock()
		pending := router.state(threadID).pendingSends
		if len(pending) != 1 {
			t.Fatalf("pending entries on %s = %d, want 1", threadID, len(pending))
		}
		return pending[0].InterruptedTurnIndex
	}
	seed := func(threadID string) {
		t.Helper()
		createTestThread(t, st, threadID)
		router.RegisterPendingFlushSendWithExpectation(threadID, "queue:"+threadID, store.Item{
			ID: "user:1:flush:1", ThreadID: threadID, TurnIndex: 1,
			Kind: "user_text", Role: "user", Status: "completed", Summary: "queued",
		}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-" + threadID})

	}

	// Newer interrupt succeeded: the older failure's restore parks and
	// the newer stamp stays live.
	seed("t1")
	tokA := router.MarkFlushSendsInterrupted("t1", 0)
	router.MarkFlushSendsInterrupted("t1", 1)
	router.RestoreFlushSendsInterrupted("t1", tokA)
	if got := stamp("t1"); got != 1 {
		t.Fatalf("stamp after stale restore = %d, want the newer interrupt's 1", got)
	}

	// Both fail, LIFO order: B restores (back to A's 0), then A.
	seed("t2")
	tokA = router.MarkFlushSendsInterrupted("t2", 0)
	tokB := router.MarkFlushSendsInterrupted("t2", 1)
	router.RestoreFlushSendsInterrupted("t2", tokB)
	if got := stamp("t2"); got != 0 {
		t.Fatalf("stamp after newest restore = %d, want the prior interrupt's 0", got)
	}
	router.RestoreFlushSendsInterrupted("t2", tokA)
	if got := stamp("t2"); got != -1 {
		t.Fatalf("stamp after LIFO unwind = %d, want -1", got)
	}

	// Both fail, out of order: A's restore parks under B's live epoch;
	// B's restore then chains the parked unwind down to -1.
	seed("t3")
	tokA = router.MarkFlushSendsInterrupted("t3", 0)
	tokB = router.MarkFlushSendsInterrupted("t3", 1)
	router.RestoreFlushSendsInterrupted("t3", tokA)
	if got := stamp("t3"); got != 1 {
		t.Fatalf("stamp after parked restore = %d, want the newer interrupt's 1", got)
	}
	router.RestoreFlushSendsInterrupted("t3", tokB)
	if got := stamp("t3"); got != -1 {
		t.Fatalf("stamp after chained unwind = %d, want -1", got)
	}

	// Session replacement (MarkThreadActive bumps the reactivation
	// epoch): a stale failed interrupt's restore must not touch the
	// replacement's same-ID entries.
	seed("t4")
	tokA = router.MarkFlushSendsInterrupted("t4", 2)
	router.MarkThreadActive("t4", "")
	router.RestoreFlushSendsInterrupted("t4", tokA)
	if got := stamp("t4"); got != 2 {
		t.Fatalf("stamp after cross-session restore = %d, want 2 untouched", got)
	}

	// Duplicate restore of an already-applied token: applied restores
	// step the epoch back down, so a later Mark REUSES the epoch number.
	// The duplicate must be rejected, not parked: a parked duplicate
	// would chain-apply over the epoch-sharing fresh mark's live stamp
	// when a still-newer interrupt fails.
	seed("t5")
	tokA = router.MarkFlushSendsInterrupted("t5", 0)
	router.RestoreFlushSendsInterrupted("t5", tokA)
	router.RestoreFlushSendsInterrupted("t5", tokA)
	router.MarkFlushSendsInterrupted("t5", 1) // reuses A's epoch
	tokC := router.MarkFlushSendsInterrupted("t5", 2)
	router.RestoreFlushSendsInterrupted("t5", tokC)
	if got := stamp("t5"); got != 1 {
		t.Fatalf("stamp after duplicate-restore replay = %d, want the live interrupt's 1", got)
	}
}

// TestDeferredEchoPersistFailure_StillOpensQueuedTurn:
// the echo proves the provider advanced to the queued
// message's turn regardless of AO's write, so a failed deferred persist
// must still open that logical turn, otherwise the response streaming
// in right behind the echo attributes to the predecessor while the
// replay retry / death self-heal later put the user row in its own
// turn, permanently separating prompt from response.
func TestDeferredEchoPersistFailure_StillOpensQueuedTurn(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 0)

	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued", Meta: "{not-json",
	}, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}); err == nil {
		t.Fatal("echo with malformed deferred meta must error")
	}
	router.WaitForPendingSettles()

	if got, ok := router.openTurnIndex("t1"); !ok || got != 1 {
		t.Fatalf("open turn after failed deferred persist = (%d, %v), want the queued message's turn 1", got, ok)
	}
	if _, found, err := st.GetTurn("t1:1"); err != nil || !found {
		t.Fatalf("turns row t1:1 after failed persist: found=%v err=%v", found, err)
	}
}

// TestEchoBoundaryAnchor_RecordedOnFailureNotReplacedOnRetry pins
// When a flush echo's write fails pre-durability, the
// confirmed-hook anchor is recorded RIGHT THEN against the existing
// row; the echo is the consumption boundary. The retry's success-path
// hook must then be skipped so the boundary-time record stands.
// Deferred shapes whose row never persisted stay honestly anchor-less
// (the anchor row needs the item FK).
func TestEchoBoundaryAnchor_RecordedOnFailureNotReplacedOnRetry(t *testing.T) {
	var hookRows []store.Item
	router, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{FlushUserTextConfirmed: func(threadID string, item store.Item) {
		hookRows = append(hookRows, item)
	}})
	createTestThread(t, st, "t1")
	now := time.Now().UnixMilli()

	quietRow := store.Item{
		ID: "user:0:flush:1", ThreadID: "t1", TurnIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued text", CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(quietRow, nil); err != nil {
		t.Fatalf("persist quiet row: %v", err)
	}

	// Failure-path capture: hook runs once against the existing row and
	// the entry is marked; a second call (echo replayed and failing
	// again) must not re-capture.
	entry := pendingSend{
		AOItemID: "user:0:flush:1", QueueItemID: "queue:q1", TurnIndex: 0,
		Shape:     sendShapeFlush,
		QuietItem: &quietRow, ExpectedProviderItemID: "ao-uuid-1",
		InterruptedTurnIndex: -1,
	}
	router.recordEchoBoundaryAnchor("t1", &entry)
	if len(hookRows) != 1 || hookRows[0].ID != "user:0:flush:1" {
		t.Fatalf("hook rows after failure record = %+v, want the quiet row once", hookRows)
	}
	if !entry.AnchorRecordedAtEcho {
		t.Fatal("AnchorRecordedAtEcho not set after record")
	}
	router.recordEchoBoundaryAnchor("t1", &entry)
	if len(hookRows) != 1 {
		t.Fatalf("hook rows after repeated record = %d, want still 1", len(hookRows))
	}

	// Deferred shape: row not in the store; no capture, no flag.
	deferredRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "deferred text",
	}
	deferredEntry := pendingSend{
		AOItemID: "user:1:flush:1", QueueItemID: "queue:q2", TurnIndex: 1,
		Shape:        sendShapeFlush,
		DeferredItem: &deferredRow, InterruptedTurnIndex: -1,
	}
	router.recordEchoBoundaryAnchor("t1", &deferredEntry)
	if len(hookRows) != 1 || deferredEntry.AnchorRecordedAtEcho {
		t.Fatalf("deferred record = (rows %d, flag %v), want no record for a missing row", len(hookRows), deferredEntry.AnchorRecordedAtEcho)
	}

	// Retry: the reinserted entry carries the flag; the successful echo
	// must skip the success-path hook so the boundary-time record stands.
	router.reinsertPendingSendHead("t1", entry)
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued text",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("retry echo: %v", err)
	}
	if len(hookRows) != 1 {
		t.Fatalf("hook rows after retry echo = %d, want still 1 — the retry must not replace the boundary ref", len(hookRows))
	}
	if _, found, err := st.GetThreadItem("t1", "user:0:flush:1"); err != nil || !found {
		t.Fatalf("flush row after retry echo: found=%v err=%v", found, err)
	}

	// Control: an unflagged entry's successful echo still captures.
	quietRow2 := store.Item{
		ID: "user:0:flush:2", ThreadID: "t1", TurnIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "second queued", CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(quietRow2, nil); err != nil {
		t.Fatalf("persist second quiet row: %v", err)
	}
	router.RegisterPendingQuietFlushSendWithExpectation("t1", "queue:q3", quietRow2, 0, now, PendingSendExpectation{ProviderItemID: "ao-uuid-2"})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "second queued",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-2"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("control echo: %v", err)
	}
	if len(hookRows) != 2 || hookRows[1].ID != "user:0:flush:2" {
		t.Fatalf("hook rows after control echo = %+v, want the second row appended", hookRows)
	}
}

// TestUnanchoredEagerFlushEcho_DrainsDeferredRowsBelowBump pins the
// success half: the unanchored eager echo drains
// rows deferred behind a mid-settle stream BEFORE bumping its own row
// to the turn tail. A post-bump drain would sort content the model
// emitted before consuming the queued message ABOVE its attachment:
// display order inverting provider order.
func TestUnanchoredEagerFlushEcho_DrainsDeferredRowsBelowBump(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 0,
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn 0 start: %v", err)
	}
	now := time.Now().UnixMilli()

	// Eager quiet flush dispatch into the active turn: no interrupt,
	// so the entry stays unanchored.
	flushRow := store.Item{
		ID: "user:0:flush:1", ThreadID: "t1", TurnIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued while streaming", CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(flushRow, nil); err != nil {
		t.Fatalf("quiet persist: %v", err)
	}
	router.RegisterPendingQuietFlushSendWithExpectation("t1", "queue:q1", flushRow, 0, now, PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	// A tool completion dispatched before the echo sits in the interrupt
	// queue (its same-scope stream is still mid-settle): no item_index
	// yet.
	deferredCompletion := store.Item{
		ID: "tool:0:1", ThreadID: "t1", TurnIndex: 0,
		Kind: "tool_call", Role: "assistant", Status: "completed",
		Summary: "pre-echo completion", CreatedAt: now + 1, UpdatedAt: now + 1,
	}
	router.mu.Lock()
	router.state("t1").interruptQueue = append(router.state("t1").interruptQueue, queuedPersistence{item: deferredCompletion})
	router.mu.Unlock()

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1",
		Content:   "queued while streaming",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("echo: %v", err)
	}

	completion, found, err := st.GetThreadItem("t1", "tool:0:1")
	if err != nil || !found {
		t.Fatalf("deferred completion after echo: found=%v err=%v — the echo must drain the queue before its bump", found, err)
	}
	row, found, err := st.GetThreadItem("t1", "user:0:flush:1")
	if err != nil || !found {
		t.Fatalf("flush row after echo: found=%v err=%v", found, err)
	}
	if row.ItemIndex <= completion.ItemIndex {
		t.Errorf("bumped flush row index %d not above the drained completion %d — display order diverges from provider order", row.ItemIndex, completion.ItemIndex)
	}
	// The successful bump put the row at the tail: no promotion marker
	// belongs on it (the normal index cut is already provider order).
	state, err := itemmeta.DecodePromotionState(row.Meta)
	if err != nil {
		t.Fatalf("decode promotion state: %v", err)
	}
	if state.Promoted || state.HasEchoBoundary {
		t.Errorf("promotion state after successful bump = %+v, want unmarked", state)
	}
}

// A failed quiet confirmation retains its exact predecessor. Death repair
// restores display placement as well as the matching provider-order cut.
func TestSelfHealUnanchoredFailureRestoresFrozenPlacement(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	now := time.Now().UnixMilli()

	// Dispatch-time state: the quiet row persisted at index 0, then the
	// model emitted output that persisted after it, pre-echo.
	quietRow := store.Item{
		ID: "user:0:flush:1", ThreadID: "t1", TurnIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed",
		Meta: `{"pendingFlush":true}`, Summary: "queued text", CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(quietRow, nil); err != nil {
		t.Fatalf("persist quiet row: %v", err)
	}
	preEcho := store.Item{
		ID: "tool:0:1", ThreadID: "t1", TurnIndex: 0,
		Kind: "tool_call", Role: "assistant", Status: "completed",
		Summary: "pre-echo output", CreatedAt: now + 1, UpdatedAt: now + 1,
	}
	if err := router.persistItem(preEcho, nil); err != nil {
		t.Fatalf("persist pre-echo output: %v", err)
	}
	preEchoRow, _, err := st.GetThreadItem("t1", "tool:0:1")
	if err != nil {
		t.Fatalf("read pre-echo output: %v", err)
	}

	// Echo arrived, sampled the boundary, and the tail bump failed: the
	// entry is reinserted echo-consumed with the boundary stashed. The
	// response then persists before the session dies.
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:0:flush:1", QueueItemID: "queue:q1", TurnIndex: 0,
		Shape:              sendShapeFlush,
		QuietItem:          &quietRow,
		EchoProviderItemID: "uuid-echo-1",
		EchoParentUUID:     "uuid-parent-1",

		Confirmation: testConfirmationPlan(quietRow, preEchoRow.ID),
	})
	response := store.Item{
		ID: "text:0:9", ThreadID: "t1", TurnIndex: 0,
		Kind: "assistant_text", Role: "assistant", Status: "completed",
		Summary: "response to queued", CreatedAt: now + 3, UpdatedAt: now + 3,
	}
	if err := router.persistItem(response, nil); err != nil {
		t.Fatalf("persist response: %v", err)
	}

	if drained := router.DrainUnconfirmedFlushItems("t1"); len(drained) != 0 {
		t.Fatalf("drain of echo-consumed entry = %+v, want nothing restorable", drained)
	}

	healed, found, err := st.GetThreadItem("t1", "user:0:flush:1")
	if err != nil || !found {
		t.Fatalf("healed row after drain: found=%v err=%v", found, err)
	}
	healedMeta := map[string]any{}
	if healed.Meta != "" {
		if err := json.Unmarshal([]byte(healed.Meta), &healedMeta); err != nil {
			t.Fatal(err)
		}
	}
	if _, pending := healedMeta["pendingFlush"]; pending {
		t.Fatalf("self-heal left the consumed row pending: %s", healed.Meta)
	}
	if healed.ItemIndex <= preEchoRow.ItemIndex {
		t.Fatal("self-heal failed to restore captured display placement")
	}

	// End to end: revert at the healed message keeps the pre-echo output
	// (provider-order BEFORE the attachment) and cuts the response.
	if _, _, _, err := st.DeleteConversationFromItem(mustLiveSession(t, st, "t1"), "user:0:flush:1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, found, _ := st.GetThreadItem("t1", "tool:0:1"); !found {
		t.Error("revert cut the pre-echo output — provider-order-before content lost while the session slice retains it")
	}
	if _, found, _ := st.GetThreadItem("t1", "text:0:9"); found {
		t.Error("revert kept the response row — provider-order-after content should be cut")
	}
}

// TestSelfHealDeferredEcho_PersistsPromptAboveItsResponse:
// a deferred prompt whose turn was EMPTY at its first echo
// (the empty predecessor was captured) owns that turn, when the first persist
// failed, the turn opened anyway and response rows took 0..n by
// the time the session-death self-heal re-persists the retained copy.
// A MAX+1 append would sort the prompt AFTER its own response:
// turn-head placement keeps it first, matching the provider transcript.
func TestSelfHealDeferredEcho_PersistsPromptAboveItsResponse(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	// The response streamed in behind the failed first echo, taking the
	// turn's low indexes.
	response := store.Item{
		ID: "text:1:0", ThreadID: "t1", TurnIndex: 1,
		Kind: "assistant_text", Role: "assistant", Status: "completed",
		Summary: "response to queued",
	}
	if err := router.persistItem(response, nil); err != nil {
		t.Fatalf("persist response: %v", err)
	}

	deferredRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued",
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:1:flush:1", QueueItemID: "queue:q1", TurnIndex: 1,
		Shape:              sendShapeFlush,
		DeferredItem:       &deferredRow,
		EchoConsumed:       true,
		EchoProviderItemID: "uuid-echo-1",

		InterruptedTurnIndex: -1,

		Confirmation: testConfirmationPlan(deferredRow, ""),
	})

	if drained := router.DrainUnconfirmedFlushItems("t1"); len(drained) != 0 {
		t.Fatalf("drain of echo-consumed entry = %+v, want nothing restorable", drained)
	}
	prompt := mustGetItem(t, st, "t1", "user:1:flush:1")
	persistedResponse := mustGetItem(t, st, "t1", "text:1:0")
	if prompt.ItemIndex >= persistedResponse.ItemIndex {
		t.Fatalf("healed prompt index %d not above its response %d — revert at the prompt would keep response rows the session slice removes",
			prompt.ItemIndex, persistedResponse.ItemIndex)
	}
}

// TestDeferredEchoRetry_PersistsPromptAboveItsResponse is the replay
// twin of the self-heal test above: a re-delivered
// echo retrying a reinserted EchoConsumed entry must honor the stashed
// the captured empty predecessor and persist the prompt at the turn head, above the
// response rows that filled the turn after the failed first attempt.
func TestDeferredEchoRetry_PersistsPromptAboveItsResponse(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	response := store.Item{
		ID: "text:1:0", ThreadID: "t1", TurnIndex: 1,
		Kind: "assistant_text", Role: "assistant", Status: "completed",
		Summary: "response to queued",
	}
	if err := router.persistItem(response, nil); err != nil {
		t.Fatalf("persist response: %v", err)
	}

	deferredRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued",
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:1:flush:1", QueueItemID: "queue:q1", TurnIndex: 1,
		Shape:              sendShapeFlush,
		DeferredItem:       &deferredRow,
		EchoConsumed:       true,
		EchoProviderItemID: "uuid-echo-1",

		InterruptedTurnIndex: -1,

		Confirmation: testConfirmationPlan(deferredRow, ""),
	})

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued",
		Meta:      json.RawMessage(`{"provider_item_id":"uuid-echo-1"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("retry echo: %v", err)
	}
	prompt := mustGetItem(t, st, "t1", "user:1:flush:1")
	persistedResponse := mustGetItem(t, st, "t1", "text:1:0")
	if prompt.ItemIndex >= persistedResponse.ItemIndex {
		t.Fatalf("retried prompt index %d not above its response %d — the stashed first-echo occupancy must drive placement",
			prompt.ItemIndex, persistedResponse.ItemIndex)
	}
	if got := usermessage.ReadProviderItemID(prompt.Meta); got != "uuid-echo-1" {
		t.Errorf("retried prompt provider_item_id = %q, want the echoed id", got)
	}
}

// TestSelfHealFoundRow_EmitsUpsert: a non-interrupt
// quiet flush row is persisted quietly (never emitted) and only becomes
// visible through its echo's bump, when that write fails and the
// session dies, the self-heal's stamp must emit the upsert, or the
// user's message stays invisible until a thread reload.
func TestSelfHealFoundRow_EmitsUpsert(t *testing.T) {
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")

	quietRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "quiet text",
	}
	if err := router.PersistItemQuiet(quietRow, nil); err != nil {
		t.Fatalf("persist quiet row: %v", err)
	}
	router.reinsertPendingSendHead("t1", pendingSend{
		AOItemID: "user:1:flush:1", QueueItemID: "queue:q1", TurnIndex: 1,
		Shape:                sendShapeFlush,
		QuietItem:            &quietRow,
		EchoConsumed:         true,
		EchoProviderItemID:   "uuid-echo-1",
		InterruptedTurnIndex: -1,

		Confirmation: testConfirmationPlan(quietRow, ""),
	})

	emissions.reset()
	if drained := router.DrainUnconfirmedFlushItems("t1"); len(drained) != 0 {
		t.Fatalf("drain = %+v, want nothing restorable", drained)
	}
	upserts := filterItemEventUpserts(emissions.snapshot())
	var healed *store.Item
	for i := range upserts {
		if upserts[i].ID == "user:1:flush:1" {
			healed = &upserts[i]
			break
		}
	}
	if healed == nil {
		t.Fatal("self-heal stamped the row without emitting its upsert — the message stays invisible until a thread reload")
	}
	if got := usermessage.ReadProviderItemID(healed.Meta); got != "uuid-echo-1" {
		t.Errorf("emitted row provider_item_id = %q, want the stamped echo id", got)
	}
}

// mustGetItem loads an item that must exist.
func mustGetItem(t *testing.T, st *store.Store, threadID, itemID string) store.Item {
	t.Helper()
	item, found, err := st.GetThreadItem(threadID, itemID)
	if err != nil || !found {
		t.Fatalf("item %s/%s: found=%v err=%v", threadID, itemID, found, err)
	}
	return item
}

// A failed first-echo read is retained as an explicit failure. It must never
// turn into a successful current-tail capture after the response arrives.
func TestDeferredEchoCaptureFailureRemainsExplicitForUnopenedTurn(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")

	deferredRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued",
	}
	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", deferredRow, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	// Closing the store fails BOTH the occupancy sample and the
	// subsequent persist: the entry reinserts EchoConsumed, and the
	// recorded occupancy is all a retry will ever have.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}); err == nil {
		t.Fatal("echo on a closed store should fail the deferred persist")
	}

	router.mu.Lock()
	pending := append([]pendingSend(nil), router.state("t1").pendingSends...)
	router.mu.Unlock()
	if len(pending) != 1 {
		t.Fatalf("pending entries = %d, want the reinserted echo-consumed entry", len(pending))
	}
	entry := pending[0]
	if !entry.EchoConsumed {
		t.Fatal("entry not reinserted EchoConsumed after failed echo handling")
	}
	if entry.Confirmation == nil || entry.Confirmation.CaptureError == nil {
		t.Fatal("failed first-echo capture was not retained")
	}
}

// Existing turn activity likewise cannot substitute for a missing first-echo
// predecessor: retain the capture failure rather than inventing a position.
func TestDeferredEchoCaptureFailureRemainsExplicitForOpenTurn(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 1)

	deferredRow := store.Item{
		ID: "user:1:flush:1", ThreadID: "t1", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "queued",
	}
	router.RegisterPendingFlushSendWithExpectation("t1", "queue:q1", deferredRow, time.Now().UnixMilli(), PendingSendExpectation{ProviderItemID: "ao-uuid-1"})

	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "queued",
		Meta:      json.RawMessage(`{"provider_item_id":"ao-uuid-1"}`),
		Timestamp: time.Now(),
	}); err == nil {
		t.Fatal("echo on a closed store should fail the deferred persist")
	}

	router.mu.Lock()
	pending := append([]pendingSend(nil), router.state("t1").pendingSends...)
	router.mu.Unlock()
	if len(pending) != 1 {
		t.Fatalf("pending entries = %d, want the reinserted echo-consumed entry", len(pending))
	}
	if pending[0].Confirmation == nil || pending[0].Confirmation.CaptureError == nil {
		t.Fatal("failed first-echo capture was not retained")
	}
}

func testConfirmationPlan(row store.Item, boundary string) *userMessageConfirmation {
	if row.CreatedAt == 0 {
		row.CreatedAt = time.Now().UnixMilli()
	}
	row.UpdatedAt = row.CreatedAt
	return &userMessageConfirmation{Row: row, Placement: true, BoundaryID: boundary}
}

func TestFailedBackgroundTurnLeavesClaudeInputForItsEcho(t *testing.T) {
	r, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	now := time.Now()
	row := store.Item{
		ID: "user:0:flush:1", ThreadID: "t1", Kind: "user_text", Role: "user",
		Status: "completed", Summary: "prompt", CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
	}
	r.RegisterPendingFlushTurnStartWithExpectation("t1", "queued", row, now.UnixMilli(), PendingSendExpectation{ProviderItemID: "prompt-id"})
	// A task notification can open and fail before Claude reads stdin.
	for _, event := range []provider.ProviderEvent{
		{Kind: provider.EventTurnStart},
		{Kind: provider.EventTurnComplete, TurnComplete: &provider.WireTurnCompleteMeta{ErrorMessage: "background failure"}},
		{Kind: provider.EventTurnStart, TurnIndex: 1},
		{Kind: provider.EventUserText, TurnIndex: 1, Content: "prompt", Meta: json.RawMessage(`{"provider_item_id":"prompt-id"}`)},
	} {
		event.ThreadID, event.Timestamp = "t1", now
		if err := r.Handle(event); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.PeekUndeliveredSends("t1")) != 0 {
		t.Fatal("background failure returned a prompt still held by Claude")
	}
	if item, found, err := st.GetThreadItem("t1", row.ID); err != nil || !found || item.TurnIndex != 1 {
		t.Fatalf("prompt should be in the second turn, found=%v turn=%d err=%v", found, item.TurnIndex, err)
	}
}
