package triage

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// A deferred steer: the row of an app-written mid-turn message exists only
// once the provider's echo confirms it, and a teardown that never saw the
// echo drops it rather than handing it to the composer.

func deferredSteerRow(threadID string, turn int) store.Item {
	now := time.Now().UnixMilli()
	return store.Item{
		ID: "user:steer:s1", ThreadID: threadID, TurnIndex: turn,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "<operator-steer>narrower</operator-steer>", CreatedAt: now, UpdatedAt: now,
	}
}

func steerRowsOf(t *testing.T, st *store.Store, threadID string) []store.Item {
	t.Helper()
	items, err := st.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []store.Item
	for _, item := range items {
		if strings.HasPrefix(item.ID, "user:steer:") {
			rows = append(rows, item)
		}
	}
	return rows
}

func TestDeferredSteerHasNoRowUntilItsEchoAndThenLandsInTheRunningTurn(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 1)

	router.RegisterPendingDeferredSteerSendWithExpectation("t1", deferredSteerRow("t1", 1), PendingSendExpectation{ByClientID: true})
	// A reload reads history from the store and the live snapshot: neither
	// holds the steer before its echo.
	if rows := steerRowsOf(t, st, "t1"); len(rows) != 0 {
		t.Fatalf("an unconfirmed steer is in history: %+v", rows)
	}
	if snapshot := router.LiveStateSnapshotForThread("t1"); len(snapshot.FlushedItems) != 0 || snapshot.TurnOwed {
		t.Fatalf("live state = %+v, want no composer marker and no owed turn for a steer", snapshot)
	}

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: "t1", Content: "narrower",
		Meta:      json.RawMessage(`{"provider_item_id":"codex-steer","client_id":"user:steer:s1"}`),
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	rows := steerRowsOf(t, st, "t1")
	if len(rows) != 1 || rows[0].TurnIndex != 1 || !strings.Contains(rows[0].Meta, "codex-steer") {
		t.Fatalf("confirmed steer rows = %+v, want one at the running turn with the provider id", rows)
	}
	if router.HasPendingSendForThread("t1") {
		t.Fatal("the echo left the steer pending")
	}
}

func TestTeardownDropsAnUnconfirmedDeferredSteer(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	seedOpenTurn(t, router, st, "t1", 1)
	router.RegisterPendingDeferredSteerSendWithExpectation("t1", deferredSteerRow("t1", 1), PendingSendExpectation{ByClientID: true})

	if sends := router.UnconfirmedFlushSends("t1"); len(sends) != 0 {
		t.Fatalf("a teardown would give back %+v", sends)
	}
	if drained := router.DrainUnconfirmedFlushItems("t1"); len(drained) != 0 {
		t.Fatalf("the drain handed back an app-written steer: %+v", drained)
	}
	if router.HasPendingSend("t1", "user:steer:s1") {
		t.Fatal("the drain left the steer registered for a replacement session's echo")
	}
	if rows := steerRowsOf(t, st, "t1"); len(rows) != 0 {
		t.Fatalf("a dropped steer left rows %+v", rows)
	}
}
