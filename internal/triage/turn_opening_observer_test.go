package triage

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

// openingSeen is what the turn-opening observer saw at one call: the
// thread, whether the router's lock was held, and the turn row then.
type openingSeen struct {
	thread    string
	locked    bool
	row       store.Turn
	rowExists bool
}

// openingObserver records every turn-opening mark from watch on, reading
// turn turnID's row as each is made. Its mark is the router's
// RouterConfig.TurnOpening.
type openingObserver struct {
	t        *testing.T
	r        *Router
	st       *store.Store
	turnID   string
	watching atomic.Bool
	seen     []openingSeen
}

// newOpeningObservedRouter is newTestRouter with thread t1 and an
// observer of its turn openings, not yet watching.
func newOpeningObservedRouter(t *testing.T) (*Router, *store.Store, *openingObserver) {
	t.Helper()
	o := &openingObserver{t: t}
	r, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{TurnOpening: o.mark})
	o.r, o.st = r, st
	createTestThread(t, st, "t1")
	return r, st, o
}

// watch starts recording marks, reading turnID's row at each.
func (o *openingObserver) watch(turnID string) *[]openingSeen {
	o.turnID = turnID
	o.watching.Store(true)
	return &o.seen
}

func (o *openingObserver) mark(threadID string) {
	if !o.watching.Load() {
		return
	}
	locked := !o.r.mu.TryLock()
	if !locked {
		o.r.mu.Unlock()
	}
	row, found, err := o.st.GetTurn(o.turnID)
	if err != nil {
		o.t.Errorf("read turn %s: %v", o.turnID, err)
	}
	o.seen = append(o.seen, openingSeen{thread: threadID, locked: locked, row: row, rowExists: found})
}

// Every turn open tells the observer at its mark, under the router's lock,
// before its turn row is open: a provider's start, before the row exists;
// a soft-closed turn's continuation, while the row still reads settled;
// and a queued message's echo, before the row exists.
func TestEveryTurnOpeningIsObservedAtItsMark(t *testing.T) {
	handle := func(t *testing.T, r *Router, evt provider.ProviderEvent) {
		t.Helper()
		evt.ThreadID, evt.Timestamp = "t1", time.Now()
		if err := r.Handle(evt); err != nil {
			t.Fatalf("%s: %v", evt.Kind, err)
		}
	}
	expectOne := func(t *testing.T, seen []openingSeen, open func(openingSeen) bool) {
		t.Helper()
		if len(seen) != 1 || seen[0].thread != "t1" || !seen[0].locked || open(seen[0]) {
			t.Fatalf("observed %+v; want one mark of t1 under the router's lock, its row not yet open", seen)
		}
	}
	t.Run("start", func(t *testing.T) {
		r, _, openings := newOpeningObservedRouter(t)
		seen := openings.watch("t1:0")
		handle(t, r, provider.ProviderEvent{Kind: provider.EventTurnStart})
		expectOne(t, *seen, func(s openingSeen) bool { return s.rowExists })
	})
	t.Run("soft-close continuation", func(t *testing.T) {
		r, st, openings := newOpeningObservedRouter(t)
		handle(t, r, provider.ProviderEvent{Kind: provider.EventTurnStart})
		handle(t, r, provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.SoftRoundCloseMeta{StopReason: "end_turn"}})
		seen := openings.watch("t1:0")
		handle(t, r, parentContentBlockStart("t1", "text"))
		expectOne(t, *seen, func(s openingSeen) bool { return !s.rowExists || s.row.CompletedAt == nil })
		if turn, _, err := st.GetTurn("t1:0"); err != nil || turn.CompletedAt != nil {
			t.Fatalf("the continuation did not reopen its row: %+v, %v", turn, err)
		}
	})
	t.Run("queued echo", func(t *testing.T) {
		r, st, openings := newOpeningObservedRouter(t)
		now := time.Now().UnixMilli()
		if _, err := st.AppendItem(store.Item{ID: "user:1", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user",
			Status: "completed", Summary: "queued", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		r.RegisterPendingSendWithExpectation("t1", "user:1", 1, PendingSendExpectation{ProviderItemID: "echo-1"})
		seen := openings.watch("t1:1")
		handle(t, r, provider.ProviderEvent{Kind: provider.EventUserText, Content: "queued", Meta: json.RawMessage(`{"provider_item_id":"echo-1"}`)})
		expectOne(t, *seen, func(s openingSeen) bool { return s.rowExists })
		if got := r.OpenTurnIndex("t1"); got != 1 {
			t.Fatalf("open turn after the echo = %d; want 1", got)
		}
	})
}
