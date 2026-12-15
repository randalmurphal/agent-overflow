package app

import (
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// TestResolveCodexForkAnchorPicksLatestProviderBackedTurn locks the
// anchor-resolution contract for the `thread/fork` lastTurnId cut:
// the anchor for "keep turns <= K" is the provider turn id of the
// LATEST provider-backed turn at or before K.
//
// The fixture's one-turn-row-per-index shape is itself a property
// under test: steered messages share a turn segment (app_steer.go
// reuses the active turnIndex), and Codex compaction never bumps
// turn_index, so AO's turns table stays 1:1 with the app-server's
// user-turn segments. If either property regresses, the anchor picked
// here would cut the fork at the wrong turn.
func TestResolveCodexForkAnchorPicksLatestProviderBackedTurn(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-anchor", "codex", t.TempDir())

	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	insertCodexTurn(t, app.store, thread.ID, 2, "turn-c")

	cases := []struct {
		lastKept   int
		wantAnchor string
	}{
		{lastKept: 2, wantAnchor: "turn-c"},
		{lastKept: 1, wantAnchor: "turn-b"},
		{lastKept: 0, wantAnchor: "turn-a"},
	}
	for _, c := range cases {
		anchor, found, err := app.resolveCodexForkAnchor(t.Context(), mustLiveSession(t, app.store, thread.ID), c.lastKept)
		if err != nil {
			t.Fatalf("resolveCodexForkAnchor(%d): %v", c.lastKept, err)
		}
		if !found || anchor != c.wantAnchor {
			t.Errorf("resolveCodexForkAnchor(%d) = (%q, %v), want (%q, true)", c.lastKept, anchor, found, c.wantAnchor)
		}
	}
}

// TestResolveCodexForkAnchorSkipsTurnsWithoutProviderID covers the
// failed-send hole: `SendMessage` bumps turn_index BEFORE the provider
// send returns, so a send that errors pre-wire occupies an AO turn
// index that the Codex server never saw (no turns row, or a row with
// no provider id). The anchor walk must skip it and land on the
// previous provider-backed turn instead of failing or anchoring on a
// turn the server doesn't know.
func TestResolveCodexForkAnchorSkipsTurnsWithoutProviderID(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-anchor-skip", "codex", t.TempDir())

	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	// Turn 1 failed before the wire — no turns row at all.
	insertCodexTurn(t, app.store, thread.ID, 2, "turn-c")

	anchor, found, err := app.resolveCodexForkAnchor(t.Context(), mustLiveSession(t, app.store, thread.ID), 1)
	if err != nil {
		t.Fatalf("resolveCodexForkAnchor(1): %v", err)
	}
	if !found || anchor != "turn-a" {
		t.Fatalf("resolveCodexForkAnchor(1) = (%q, %v), want (turn-a, true)", anchor, found)
	}
}

// TestResolveCodexForkAnchorFreshWhenNoProviderTurns: a prefix with no
// provider-backed turns AND no provider-confirmed user items resolves
// to (found=false, nil) — the caller starts a fresh provider thread.
func TestResolveCodexForkAnchorFreshWhenNoProviderTurns(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-anchor-fresh", "codex", t.TempDir())

	// A local-only failed send and a wire-only echo, which carries a
	// provider id but is no user message, are the prefix's only occupants.
	insertUserItem(t, app.store, thread.ID, "u:0-failed", 0, "failed before provider")
	insertUserItemWithMeta(t, app.store, thread.ID, "u:0-wire", 0, "injected", `{"wire_only":true,"provider_item_id":"provider-wire-0"}`)

	anchor, found, err := app.resolveCodexForkAnchor(t.Context(), mustLiveSession(t, app.store, thread.ID), 0)
	if err != nil {
		t.Fatalf("resolveCodexForkAnchor(0): %v", err)
	}
	if found || anchor != "" {
		t.Fatalf("resolveCodexForkAnchor(0) = (%q, %v), want fresh-session miss", anchor, found)
	}
}

// TestResolveCodexForkAnchorRejectsLegacyDataHole: provider-confirmed
// user items with NO recorded provider turn ids means the turns rows
// went missing (a fork cloned before turn rows were copied). Silently
// answering "fresh session" would discard provider history, so the
// resolver must fail loudly instead.
func TestResolveCodexForkAnchorRejectsLegacyDataHole(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-anchor-hole", "codex", t.TempDir())

	insertUserItemWithMeta(t, app.store, thread.ID, "user:0", 0, "first", `{"provider_item_id":"provider-user-0"}`)

	_, _, err := app.resolveCodexForkAnchor(t.Context(), mustLiveSession(t, app.store, thread.ID), 0)
	if err == nil || !strings.Contains(err.Error(), "no recorded provider turn id") {
		t.Fatalf("resolveCodexForkAnchor error = %v, want legacy-data-hole error", err)
	}
}

func TestConversationRollbackCodexForksAtAnchorAndStopsSession(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-active-revert", "codex", workspace)
	thread.SessionRef = "provider-active-revert"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")

	requestLog := filepath.Join(t.TempDir(), "fork-requests.jsonl")
	binary := writeCodexForkAtBinary(t, codexForkMock{
		resumedThreadID: "provider-active-revert",
		forkedThreadID:  "forked-provider-thread",
		requestLogPath:  requestLog,
	})
	// This legacy-history thread cannot use the live in-place cut, so the
	// fork runs through a temp resume session spawned from settings.
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	sess, err := codex.NewSession(context.Background(), thread.ID, codex.Config{
		Home:           providertest.Home(),
		Reaper:         procutiltest.Reaper(),
		Binary:         binary,
		Model:          "test-model",
		WorkDir:        workspace,
		ResumeThreadID: thread.SessionRef,
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer closeSessionChecked(t, sess)
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex),
		Token:    "active-revert-token",
		Codex:    sess,
	})

	if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	// The stop is load-bearing (invariant 29): straggler wire events
	// from the pre-revert thread must hit the stopped-thread gate.
	if _, ok := app.activeCodexSession(thread.ID); ok {
		t.Fatal("Codex session still active after revert; revert must stop it")
	}
	forkRequest := readCodexForkRequest(t, requestLog)
	if !strings.Contains(forkRequest, `"threadId":"provider-active-revert"`) || !strings.Contains(forkRequest, `"lastTurnId":"turn-a"`) {
		t.Fatalf("fork request = %s, want cut of provider-active-revert at turn-a", forkRequest)
	}
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if updated.SessionRef != "forked-provider-thread" {
		t.Fatalf("SessionRef = %q, want forked-provider-thread", updated.SessionRef)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 || items[0].ID != "user:0" {
		t.Fatalf("items after revert = %+v", items)
	}
}

func TestConversationRollbackCodexForksThroughTempSessionWhenStopped(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-stopped-revert", "codex", workspace)
	thread.SessionRef = "provider-stopped-revert"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")

	requestLog := filepath.Join(t.TempDir(), "fork-requests.jsonl")
	binary := writeCodexForkAtBinary(t, codexForkMock{
		resumedThreadID: "provider-stopped-revert",
		forkedThreadID:  "forked-provider-thread",
		requestLogPath:  requestLog,
	})
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("update settings: %v", err)
	}

	if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if _, ok := app.activeCodexSession(thread.ID); ok {
		t.Fatal("temp fork session must not survive the revert")
	}
	forkRequest := readCodexForkRequest(t, requestLog)
	if !strings.Contains(forkRequest, `"lastTurnId":"turn-a"`) {
		t.Fatalf("fork request = %s, want lastTurnId turn-a", forkRequest)
	}
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if updated.SessionRef != "forked-provider-thread" {
		t.Fatalf("SessionRef = %q, want forked-provider-thread", updated.SessionRef)
	}
}

// The cold cut resumes the source and forks it in a throwaway app-server,
// and both load a thread of this app's: both state Codex's own memory as a
// start of the thread decides it, so the cut child follows the setting as
// a session's thread does.
func TestConversationRollbackCodexColdCutStatesTheMemorySetting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		when      string
		assistant bool
		off       bool
	}{
		{"always", settings.OwnMemoryOffAlways, false, true},
		{"an ordinary thread by default", settings.OwnMemoryOffWhereAgentOverflowMemory, false, false},
		{"an assistant by default", settings.OwnMemoryOffWhereAgentOverflowMemory, true, true},
		{"an assistant, never", settings.OwnMemoryOffNever, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp(t)
			thread := createAppTestThread(t, app, "codex-cold-memory", "codex", t.TempDir())
			thread.SessionRef = "provider-cold-memory"
			if err := app.store.UpdateThread(thread); err != nil {
				t.Fatalf("update thread: %v", err)
			}
			if tc.assistant {
				testAssistant(t, app, thread.ID)
			}
			insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
			insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
			insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
			insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
			seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")
			dir := t.TempDir()
			forkLog, resumeLog := filepath.Join(dir, "fork.jsonl"), filepath.Join(dir, "resume.jsonl")
			modeLog := filepath.Join(dir, "memory-mode.jsonl")
			binary := writeCodexForkAtBinary(t, codexForkMock{
				resumedThreadID:   "provider-cold-memory",
				forkedThreadID:    "forked-cold-memory",
				requestLogPath:    forkLog,
				resumeLogPath:     resumeLog,
				memoryModeLogPath: modeLog,
			})
			if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary, "codexOwnMemoryOff": tc.when}); err != nil {
				t.Fatalf("update settings: %v", err)
			}
			if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
				t.Fatalf("revert: %v", err)
			}
			resume, err := os.ReadFile(resumeLog)
			if err != nil {
				t.Fatal(err)
			}
			for what, request := range map[string]string{"thread/resume": string(resume), "thread/fork": readCodexForkRequest(t, forkLog)} {
				if off := strings.Contains(request, `"features.memories":false`) && strings.Contains(request, `"memories.generate_memories":false`); off != tc.off {
					t.Errorf("%s turns Codex's memory off = %v, want %v: %s", what, off, tc.off, request)
				}
			}
			// The resumed thread keeps the mode it was stored with, so only
			// the stored-mode update excludes it.
			mode, err := os.ReadFile(modeLog)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if stored := strings.Contains(string(mode), `"threadId":"provider-cold-memory"`) && strings.Contains(string(mode), `"mode":"disabled"`); stored != tc.off {
				t.Errorf("stores the resumed thread's memory mode as disabled = %v, want %v: %q", stored, tc.off, mode)
			}
		})
	}
}

func TestConversationRollbackCodexRejectsForkTailMismatch(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-mismatch-revert", "codex", workspace)
	thread.SessionRef = "provider-mismatch-revert"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItemWithMeta(t, app.store, thread.ID, "user:0", 0, "first", `{"provider_item_id":"provider-user-0"}`)
	insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")

	binary := writeCodexForkAtBinary(t, codexForkMock{
		resumedThreadID: "provider-mismatch-revert",
		forkedThreadID:  "forked-provider-thread",
		forkTailTurnID:  "turn-wrong",
	})
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("update settings: %v", err)
	}

	err := rollbackToMessage(app, thread.ID, "user:1")
	if err == nil || !strings.Contains(err.Error(), "expected anchor") {
		t.Fatalf("revert error = %v, want fork tail mismatch", err)
	}
	items, listErr := app.store.ListItems(thread.ID)
	if listErr != nil {
		t.Fatalf("list items: %v", listErr)
	}
	if len(items) != 2 {
		t.Fatalf("items after failed revert = %+v, want original rows preserved", items)
	}
	updated, getErr := app.store.GetThread(thread.ID)
	if getErr != nil {
		t.Fatalf("get thread: %v", getErr)
	}
	if updated.SessionRef != "provider-mismatch-revert" {
		t.Fatalf("SessionRef = %q, want untouched provider-mismatch-revert", updated.SessionRef)
	}
}

func TestConversationRollbackCodexAnchorSkipsLocalOnlyFailedTurn(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-local-only-revert", "codex", workspace)
	thread.SessionRef = "provider-local-only-revert"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItemWithMeta(t, app.store, thread.ID, "user:0", 0, "first", `{"provider_item_id":"provider-user-0"}`)
	insertUserItem(t, app.store, thread.ID, "user:1-failed-local", 1, "failed before provider")
	insertUserItemWithMeta(t, app.store, thread.ID, "user:2", 2, "third", `{"provider_item_id":"provider-user-2"}`)
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	// Turn 1 never reached the wire — no turns row.
	insertCodexTurn(t, app.store, thread.ID, 2, "turn-c")
	seedMessageAnchor(t, app.store, thread.ID, "user:2", 2, "", "")

	requestLog := filepath.Join(t.TempDir(), "fork-requests.jsonl")
	binary := writeCodexForkAtBinary(t, codexForkMock{
		resumedThreadID: "provider-local-only-revert",
		forkedThreadID:  "forked-provider-thread",
		requestLogPath:  requestLog,
	})
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("update settings: %v", err)
	}

	if err := rollbackToMessage(app, thread.ID, "user:2"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	forkRequest := readCodexForkRequest(t, requestLog)
	if !strings.Contains(forkRequest, `"lastTurnId":"turn-a"`) {
		t.Fatalf("fork request = %s, want anchor turn-a (local-only turn 1 skipped)", forkRequest)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 2 || items[0].ID != "user:0" || items[1].ID != "user:1-failed-local" {
		t.Fatalf("items after revert = %+v, want provider turn plus local-only failed turn", items)
	}
}

// TestConversationRollbackCodexTurnZeroClearsSessionRef: reverting
// the very first message needs no fork — SessionRef clears, the session
// stops, and the next send starts a fresh Codex thread.
func TestConversationRollbackCodexTurnZeroClearsSessionRef(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-turn-zero-revert", "codex", workspace)
	thread.SessionRef = "provider-turn-zero-revert"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	seedMessageAnchor(t, app.store, thread.ID, "user:0", 0, "", "")

	requestLog := filepath.Join(t.TempDir(), "fork-requests.jsonl")
	binary := writeCodexForkAtBinary(t, codexForkMock{
		resumedThreadID: "provider-turn-zero-revert",
		forkedThreadID:  "forked-provider-thread",
		requestLogPath:  requestLog,
	})
	sess, err := codex.NewSession(context.Background(), thread.ID, codex.Config{
		Home:           providertest.Home(),
		Reaper:         procutiltest.Reaper(),
		Binary:         binary,
		Model:          "test-model",
		WorkDir:        workspace,
		ResumeThreadID: thread.SessionRef,
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer closeSessionChecked(t, sess)
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex),
		Token:    "turn-zero-token",
		Codex:    sess,
	})

	if err := rollbackToMessage(app, thread.ID, "user:0"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if _, ok := app.activeCodexSession(thread.ID); ok {
		t.Fatal("Codex session still active after turn-zero revert")
	}
	if _, err := os.Stat(requestLog); !os.IsNotExist(err) {
		t.Fatalf("turn-zero revert must not issue thread/fork (stat err = %v)", err)
	}
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if updated.SessionRef != "" {
		t.Fatalf("SessionRef = %q, want cleared", updated.SessionRef)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("items after revert = %+v, want empty", items)
	}
}

// TestConversationRollbackCodexLocalOnlyThreadNeedsNoSessionRef:
// a thread whose sends all failed before reaching the provider has no
// SessionRef and no provider-backed turns. Reverting past turn 0 must
// take the fresh-thread path (no fork, cursor stays empty) instead of
// failing on the missing thread reference.
func TestConversationRollbackCodexLocalOnlyThreadNeedsNoSessionRef(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-local-only-thread", "codex", workspace)
	insertUserItem(t, app.store, thread.ID, "user:0-failed", 0, "first (send failed)")
	insertUserItem(t, app.store, thread.ID, "user:1-failed", 1, "second (send failed)")
	seedMessageAnchor(t, app.store, thread.ID, "user:1-failed", 1, "", "")

	if err := rollbackToMessage(app, thread.ID, "user:1-failed"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if updated.SessionRef != "" {
		t.Fatalf("SessionRef = %q, want empty", updated.SessionRef)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 || items[0].ID != "user:0-failed" {
		t.Fatalf("items after revert = %+v, want only the first failed send", items)
	}
}

// A canceled caller does not strand a rollback: its history reads run
// after irreversible effects such as the confirmed background-task kill, so
// rollbackConversationLocked finishes on a context detached from the
// caller's cancellation.
func TestConversationRollbackCodexIgnoresCallerCancellation(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-canceled-caller", "codex", t.TempDir())
	// Local-only turns leave no provider turn id, so the anchor walk falls
	// through to the provider-backed history count.
	insertUserItem(t, app.store, thread.ID, "user:0-failed", 0, "first (send failed)")
	insertUserItem(t, app.store, thread.ID, "user:1-failed", 1, "second (send failed)")
	seedMessageAnchor(t, app.store, thread.ID, "user:1-failed", 1, "", "")
	item, found, err := app.store.GetThreadItem(thread.ID, "user:1-failed")
	if err != nil || !found {
		t.Fatalf("load user item: found=%v err=%v", found, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	unlock := app.threadLocks().Lock(thread.ID)
	_, err = app.rollbackConversationLocked(rollbackConversationLockedArgs{
		ctx:         ctx,
		thread:      thread,
		live:        mustLiveSession(t, app.store, thread.ID),
		userItem:    item,
		anchor:      app.resolveMessageAnchor("test rollback", thread.ID, item),
		errorPrefix: "test rollback",
	})
	unlock()
	if err != nil {
		t.Fatalf("rollback with a canceled caller: %v", err)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 || items[0].ID != "user:0-failed" {
		t.Fatalf("items after revert = %+v, want only the first failed send", items)
	}
}

// insertCodexTurn seeds a settled provider-backed turns row the way
// the live triage path does for codex: wire turn id as both row id and
// provider_turn_id, completed so it doesn't trip the active-turn
// revert guard.
func insertCodexTurn(t *testing.T, st *store.Store, threadID string, turnIndex int, providerTurnID string) {
	t.Helper()
	if err := st.InsertTurn(store.Turn{
		TurnID:         providerTurnID,
		ProviderTurnID: providerTurnID,
		ThreadID:       threadID,
		TurnIndex:      turnIndex,
		StartedAt:      int64(turnIndex + 1),
	}); err != nil {
		t.Fatalf("insert codex turn %s: %v", providerTurnID, err)
	}
	if err := st.UpdateTurnCompleted(providerTurnID, int64(turnIndex+2), "end_turn", "", "", ""); err != nil {
		t.Fatalf("complete codex turn %s: %v", providerTurnID, err)
	}
}

func readCodexForkRequest(t *testing.T, requestLogPath string) string {
	t.Helper()
	data, err := os.ReadFile(requestLogPath)
	if err != nil {
		t.Fatalf("read fork request log: %v", err)
	}
	request := strings.TrimSpace(string(data))
	if request == "" || strings.Contains(request, "\n") {
		t.Fatalf("fork request log = %q, want exactly one thread/fork request", request)
	}
	return request
}

// A 0.148+ mock answers `thread/queue/list` with an empty queue because a
// real one always answers it: the rollback purges the provider-owned queue
// before it cuts, and a purge that cannot complete now REFUSES the rollback
// (purgeCodexProviderQueue). A mock that stayed silent would be asserting the
// old best-effort behavior by omission.
//
// codexForkMock configures writeCodexForkAtBinary, the fake app-server
// behind the Codex history-cut tests. It answers `thread/fork` without
// hydrating turns, then exposes the fork's tail through the metadata-only
// `thread/turns/list` call AO uses to validate an anchored cut.
// forkTailTurnID overrides the requested lastTurnId to simulate a server
// whose fork survives through a different turn than the requested anchor.
//
// The zero value is a pre-0.148 legacy-history server: no userAgent (so
// AO reads the build as unknown and every per-method floor fails closed)
// and no historyMode on the resumed thread. Threads created before AO's
// paginated-history opt-in keep this shape for life.
type codexForkMock struct {
	resumedThreadID string
	forkedThreadID  string
	requestLogPath  string
	forkTailTurnID  string
	// userAgent is what the server states at `initialize`; the ONLY
	// in-band statement of its build, and what appServerAtLeast reads.
	userAgent string
	// historyMode is the resumed thread's persisted history contract.
	// `thread/revert` needs "paginated"; anything else is refused
	// upstream, so anything else must keep AO on the fork cut.
	historyMode string
	// revertLogPath captures the `thread/revert` request frame.
	revertLogPath string
	// resumeLogPath captures every `thread/resume` request. A live in-place
	// revert must not cold-resume the thread a second time.
	resumeLogPath string
	// interruptLogPath captures every standalone `turn/interrupt` request.
	// thread/revert owns that transition for a live in-place cut.
	interruptLogPath string
	// activeTurnID makes the resumed fake session announce an active turn and
	// settle it as interrupted while handling thread/revert.
	activeTurnID string
	// sessionStartContext, set with activeTurnID, is the context a
	// SessionStart hook run delivers in the active turn.
	sessionStartContext string
	// activeTurnRevertStatus replaces "interrupted" as the status the
	// active turn settles with while handling thread/revert.
	activeTurnRevertStatus string
	// revertRecordPath is a file the mock writes while it handles
	// thread/revert, as a prompt's memory hook that ran during the cut
	// writes its record.
	revertRecordPath string
	// nextTurnID makes `turn/start` answer with this turn, then start and
	// complete it.
	nextTurnID string
	// revertErrorMessage makes `thread/revert` answer invalid_request
	// with this message instead of succeeding.
	revertErrorMessage string
	// injectLogPath captures every `thread/inject_items` request; the mock
	// answers them, and `config/read`, only when it is set.
	injectLogPath string
	// turnsTail is the turn `thread/turns/list` reports as the thread's
	// newest before any fork sets one.
	turnsTail string
	// memoryModeLogPath captures every `thread/memoryMode/set` request.
	memoryModeLogPath string
}

func writeCodexForkAtBinary(t *testing.T, mock codexForkMock) string {
	t.Helper()
	logForkRequest := ":"
	if mock.requestLogPath != "" {
		logForkRequest = fmt.Sprintf(`/bin/echo "$line" >> '%s'`, mock.requestLogPath)
	}
	logRevertRequest := ":"
	if mock.revertLogPath != "" {
		logRevertRequest = fmt.Sprintf(`/bin/echo "$line" >> '%s'`, mock.revertLogPath)
	}
	if mock.revertRecordPath != "" {
		logRevertRequest += fmt.Sprintf(`
        /bin/mkdir -p '%s' && /bin/echo '{}' > '%s'`, filepath.Dir(mock.revertRecordPath), mock.revertRecordPath)
	}
	logResumeRequest := ":"
	if mock.resumeLogPath != "" {
		logResumeRequest = fmt.Sprintf(`/bin/echo "$line" >> '%s'`, mock.resumeLogPath)
	}
	logInterruptRequest := ":"
	if mock.interruptLogPath != "" {
		logInterruptRequest = fmt.Sprintf(`/bin/echo "$line" >> '%s'`, mock.interruptLogPath)
	}
	tailExpr := `"$cut"`
	if mock.forkTailTurnID != "" {
		tailExpr = fmt.Sprintf(`'%s'`, mock.forkTailTurnID)
	}
	initializeResult := "{}"
	if mock.userAgent != "" {
		initializeResult = fmt.Sprintf(`{"userAgent":"%s"}`, mock.userAgent)
	}
	resumedHistoryMode := ""
	if mock.historyMode != "" {
		resumedHistoryMode = fmt.Sprintf(`,"historyMode":"%s"`, mock.historyMode)
	}
	// A real app-server answers the revert and THEN emits thread/reverted
	// on the same connection; the mock keeps that order because the RPC
	// waits for the echo.
	revertReply := fmt.Sprintf(
		`printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"%s"%s,"turns":[]},"turnsBackwardsCursor":"turns-cursor","itemsBackwardsCursor":"items-cursor"}}\n' "$id"
        printf '{"jsonrpc":"2.0","method":"thread/reverted","params":{"threadId":"%s"}}\n'`,
		mock.resumedThreadID, resumedHistoryMode, mock.resumedThreadID)
	resumeTurnStarted := ":"
	if mock.activeTurnID != "" {
		resumeTurnStarted = fmt.Sprintf(
			`printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%s","turn":{"id":"%s","status":"inProgress"}}}\n'`,
			mock.resumedThreadID, mock.activeTurnID)
		if mock.sessionStartContext != "" {
			run := `{"id":"session_start:0:0","eventName":"sessionStart","handlerType":"command","executionMode":"sync","scope":"thread","sourcePath":"/<session-flags>/config.toml","source":"sessionFlags","displayOrder":0,"startedAt":1,"status":"%s","entries":%s}`
			resumeTurnStarted += fmt.Sprintf(`
		printf '{"jsonrpc":"2.0","method":"hook/started","params":{"threadId":"%s","turnId":"%s","run":`+run+`}}\n'
		printf '{"jsonrpc":"2.0","method":"hook/completed","params":{"threadId":"%s","turnId":"%s","run":`+run+`}}\n'`,
				mock.resumedThreadID, mock.activeTurnID, "running", "[]",
				mock.resumedThreadID, mock.activeTurnID, "completed", `[{"kind":"context","text":"`+mock.sessionStartContext+`"}]`)
		}
		status := cmp.Or(mock.activeTurnRevertStatus, "interrupted")
		revertTurnCompleted := fmt.Sprintf(
			`printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"%s","turn":{"id":"%s","status":"%s"}}}\n'`,
			mock.resumedThreadID, mock.activeTurnID, status)
		revertReply = revertTurnCompleted + "\n        " + revertReply
	}
	if mock.revertErrorMessage != "" {
		revertReply = fmt.Sprintf(
			`printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32600,"message":"%s"}}\n' "$id"`,
			mock.revertErrorMessage)
	}
	memoryModeReply := `printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"`
	if mock.memoryModeLogPath != "" {
		memoryModeReply = fmt.Sprintf(`/bin/echo "$line" >> '%s'
        `, mock.memoryModeLogPath) + memoryModeReply
	}
	memoryModeClause := fmt.Sprintf(`    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/memoryMode/set"'; then
        %s
        continue
    fi
`, memoryModeReply)
	turnStartClause := ""
	if mock.nextTurnID != "" {
		turnStartClause = fmt.Sprintf(`    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"turn":{"id":"%[2]s","status":"inProgress"}}}\n' "$id"
        printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%[1]s","turn":{"id":"%[2]s","status":"inProgress"}}}\n'
        printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"%[1]s","turn":{"id":"%[2]s","status":"completed"}}}\n'
        continue
    fi
`, mock.resumedThreadID, mock.nextTurnID)
	}
	injectClauses := ""
	if mock.injectLogPath != "" {
		injectClauses = fmt.Sprintf(`    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/inject_items"'; then
        /bin/echo "$line" >> '%s'
        printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"config/read"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"config":{}}}\n' "$id"
        continue
    fi
`, mock.injectLogPath)
	}
	script := fmt.Sprintf(`#!/bin/sh
tail='%s'
while IFS= read -r line; do
    id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
    if [ -z "$id" ]; then
        continue
    fi
%s    if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":%s}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/resume"'; then
		%s
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"%s"%s,"turns":[]}}}\n' "$id"
		%s
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/revert"'; then
        %s
        %s
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/queue/list"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"data":[],"nextCursor":null}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/read"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"status":{"type":"idle"}}}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/interrupt"'; then
		%s
        printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/fork"'; then
        %s
        cut=$(/bin/echo "$line" | /usr/bin/grep -o '"lastTurnId":"[^"]*"' | /usr/bin/cut -d'"' -f4)
        tail=%s
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"%s","turns":[]}}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/turns/list"'; then
        if [ -n "$tail" ]; then
            printf '{"jsonrpc":"2.0","id":%%s,"result":{"data":[{"id":"%%s"}],"nextCursor":null}}\n' "$id" "$tail"
        else
            printf '{"jsonrpc":"2.0","id":%%s,"result":{"data":[],"nextCursor":null}}\n' "$id"
        fi
        continue
    fi
done
`, mock.turnsTail, turnStartClause+injectClauses+memoryModeClause, initializeResult, logResumeRequest, mock.resumedThreadID, resumedHistoryMode, resumeTurnStarted,
		logRevertRequest, revertReply, logInterruptRequest, logForkRequest, tailExpr,
		mock.forkedThreadID)

	path := filepath.Join(t.TempDir(), "codex-fork-at.sh")
	mockexec.Write(t, path, script)
	return path
}

// readCodexRevertRequest reads the single `thread/revert` frame the mock
// captured. Same one-request contract as readCodexForkRequest: a second
// line would mean the rollback cut history twice.
func readCodexRevertRequest(t *testing.T, requestLogPath string) string {
	t.Helper()
	data, err := os.ReadFile(requestLogPath)
	if err != nil {
		t.Fatalf("read revert request log: %v", err)
	}
	request := strings.TrimSpace(string(data))
	if request == "" || strings.Contains(request, "\n") {
		t.Fatalf("revert request log = %q, want exactly one thread/revert request", request)
	}
	return request
}

// requireNoCodexRequest asserts a capture file was never written — the
// mock only creates it when the method it guards was actually called, so
// its absence is the proof that AO chose the other cut.
func requireNoCodexRequest(t *testing.T, requestLogPath, method string) {
	t.Helper()
	if _, err := os.Stat(requestLogPath); err == nil {
		t.Fatalf("%s was sent; this rollback must not have used it", method)
	}
}

// paginatedRevertThread is the fixture every revert test shares: two
// provider-backed turns on a paginated thread served by a 0.149
// app-server, with the second one about to be rolled back.
func paginatedRevertThread(t *testing.T, app *App, name string, mock codexForkMock) store.Thread {
	t.Helper()
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, name, "codex", workspace)
	thread.SessionRef = mock.resumedThreadID
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")

	binary := writeCodexForkAtBinary(t, mock)
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	return thread
}

// TestConversationRollbackCodexRevertsInPlaceWhenSupported is the whole
// feature: a 0.148+ app-server serving a paginated thread cuts history
// with `thread/revert` and the thread KEEPS its provider identity —
// SessionRef unchanged, no fork request on the wire at all.
func TestConversationRollbackCodexRevertsInPlaceWhenSupported(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	logDir := t.TempDir()
	mock := codexForkMock{
		resumedThreadID: "provider-inplace-revert",
		forkedThreadID:  "forked-provider-thread",
		requestLogPath:  filepath.Join(logDir, "fork-requests.jsonl"),
		revertLogPath:   filepath.Join(logDir, "revert-requests.jsonl"),
		userAgent:       "codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) some/1.0",
		historyMode:     "paginated",
	}
	thread := paginatedRevertThread(t, app, "codex-inplace-revert", mock)
	if err := app.store.PutCodexDeveloperInstructionsDigest(thread.ID, "provider-inplace-revert", strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	app.configDir = t.TempDir()
	seedMemoryRecords(t, app, thread.ID)

	if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	// It can drop memory a turn delivered too, so the next prompt delivers
	// it whole.
	requireMemoryRecordsForgotten(t, app, thread.ID, "an in-place revert")
	// The cut can drop a developer-instructions message injected at an
	// earlier resume, so the thread's next start must send the text again.
	if _, ok, err := app.store.CodexDeveloperInstructionsDigest(thread.ID, "provider-inplace-revert"); err != nil || ok {
		t.Fatalf("delivered-instructions record after an in-place revert = (%v, %v), want it forgotten", ok, err)
	}

	revertRequest := readCodexRevertRequest(t, mock.revertLogPath)
	// The EXCLUSIVE anchor: the first dropped turn, not the fork's last
	// kept one.
	if !strings.Contains(revertRequest, `"beforeTurnId":"turn-b"`) {
		t.Fatalf("revert request = %s, want beforeTurnId turn-b", revertRequest)
	}
	if !strings.Contains(revertRequest, `"threadId":"provider-inplace-revert"`) {
		t.Fatalf("revert request = %s, want the thread's own id", revertRequest)
	}
	requireNoCodexRequest(t, mock.requestLogPath, "thread/fork")

	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	// Thread identity is the whole point of the in-place cut.
	if updated.SessionRef != "provider-inplace-revert" {
		t.Fatalf("SessionRef = %q, want the SAME provider thread", updated.SessionRef)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 || items[0].ID != "user:0" {
		t.Fatalf("items after revert = %+v, want only the kept prefix", items)
	}
	if _, ok := app.activeCodexSession(thread.ID); ok {
		t.Fatal("the cut session must not survive the revert")
	}
}

// TestConversationRollbackCodexLiveRevertForgetsToolCallLinks: a live
// thread/revert keeps the session, so no teardown clears the router's
// cached tool-call links; the cut must drop them itself.
func TestConversationRollbackCodexLiveRevertForgetsToolCallLinks(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: app.emit}))
	workspace := t.TempDir()
	thread := createAppTestThread(t, app, "codex-live-cut-links", "codex", workspace)
	thread.SessionRef = "provider-codex-live-cut"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("update thread: %v", err)
	}
	insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
	insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")
	requireLinksForgotten := primeCutToolCallLinks(t, app, thread.ID, 1)

	revertLog := filepath.Join(t.TempDir(), "revert.log")
	binary := writeCodexForkAtBinary(t, codexForkMock{
		resumedThreadID: thread.SessionRef,
		forkedThreadID:  "unused-fork",
		userAgent:       "codex_cli_rs/0.149.0 (Linux; x86_64)",
		historyMode:     "paginated",
		revertLogPath:   revertLog,
	})
	sess, err := codex.NewSession(context.Background(), thread.ID, codex.Config{
		Home:           providertest.Home(),
		Reaper:         procutiltest.Reaper(),
		Binary:         binary,
		Model:          "test-model",
		WorkDir:        workspace,
		ResumeThreadID: thread.SessionRef,
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer closeSessionChecked(t, sess)
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex),
		Token:    "codex-live-cut-token",
		Codex:    sess,
	})

	if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if active, ok := app.activeCodexSession(thread.ID); !ok || active != sess {
		t.Fatal("live Codex session was replaced around thread/revert")
	}
	if request := readCodexRevertRequest(t, revertLog); !strings.Contains(request, `"beforeTurnId":"turn-b"`) {
		t.Fatalf("thread/revert request = %s, want beforeTurnId turn-b", request)
	}
	requireLinksForgotten()
}

// TestConversationRollbackCodexLiveRevertRestoresDeveloperInstructions: a
// live in-place revert keeps the session, but upstream reloads the thread
// from its rollout and the cut can drop the message that delivered the
// session's developer instructions. The session injects its own text once
// more after the cut, before the rollback returns, and records it. The same
// restore holds on the revert's other success path: the cut is refused
// because its anchor is already gone, and the provider confirms the thread
// already sits on the boundary (a retry of a cut that landed), so the
// rollback converges in place.
func TestConversationRollbackCodexLiveRevertRestoresDeveloperInstructions(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, thread string
		base         codexForkMock
	}{
		{"revert applied", "codex-live-cut-instructions", codexForkMock{}},
		{"revert already applied", "codex-live-cut-applied", codexForkMock{
			revertErrorMessage: "turn not found: turn-b",
			turnsTail:          "turn-a",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp(t)
			app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: app.emit}))
			workspace := t.TempDir()
			thread := createAppTestThread(t, app, c.thread, "codex", workspace)
			thread.SessionRef = "provider-" + c.thread
			if err := app.store.UpdateThread(thread); err != nil {
				t.Fatalf("update thread: %v", err)
			}
			insertUserItem(t, app.store, thread.ID, "user:0", 0, "first")
			insertUserItem(t, app.store, thread.ID, "user:1", 1, "second")
			insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
			insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
			seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "", "")

			wireLog := filepath.Join(t.TempDir(), "wire.log")
			mock := c.base
			mock.resumedThreadID = thread.SessionRef
			mock.forkedThreadID = "unused-fork"
			mock.userAgent = "codex_cli_rs/0.149.0 (Linux; x86_64)"
			mock.historyMode = "paginated"
			mock.revertLogPath = wireLog
			mock.injectLogPath = wireLog
			binary := writeCodexForkAtBinary(t, mock)
			delivery, err := app.codexDeveloperInstructionsDelivery(thread.ID, thread.SessionRef)
			if err != nil {
				t.Fatal(err)
			}
			sess, err := codex.NewSession(context.Background(), thread.ID, codex.Config{
				Home:                          providertest.Home(),
				Reaper:                        procutiltest.Reaper(),
				Binary:                        binary,
				Model:                         "test-model",
				WorkDir:                       workspace,
				ResumeThreadID:                thread.SessionRef,
				DeveloperInstructions:         "session guide",
				DeveloperInstructionsDelivery: delivery,
			}, func(provider.ProviderEvent) {})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(func() {
				if err := sess.Close(); err != nil {
					t.Errorf("close session: %v", err)
				}
			})
			app.sessionManager().put(thread.ID, session{
				Provider: string(provider.Codex),
				Token:    c.thread + "-token",
				Codex:    sess,
			})

			// The thread had no record, so the resume injected once.
			if got := wireMethods(t, wireLog); !slices.Equal(got, []string{"thread/inject_items"}) {
				t.Fatalf("wire after the resume = %v, want one injection", got)
			}
			if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
				t.Fatalf("revert: %v", err)
			}
			if active, ok := app.activeCodexSession(thread.ID); !ok || active != sess {
				t.Fatal("the live session was replaced; the cut did not converge in place")
			}
			if got := wireMethods(t, wireLog); !slices.Equal(got, []string{"thread/inject_items", "thread/revert", "thread/inject_items"}) {
				t.Fatalf("wire after the live revert = %v, want the session's text injected again after the cut", got)
			}
			data, err := os.ReadFile(wireLog)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if !strings.Contains(lines[2], "session guide") {
				t.Fatalf("second injection = %s, want the session's own text", lines[2])
			}
			if _, ok, err := app.store.CodexDeveloperInstructionsDigest(thread.ID, thread.SessionRef); err != nil || !ok {
				t.Fatalf("record after the restore = (%v, %v), want it written again", ok, err)
			}
		})
	}
}

// wireMethods lists the methods of the requests logged at path, in order.
func wireMethods(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var methods []string
	for _, line := range strings.Split(string(data), "\n") {
		var req struct {
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &req) == nil && req.Method != "" {
			methods = append(methods, req.Method)
		}
	}
	return methods
}

// TestConversationRollbackCodexForksWhenRevertIsUnsupported: the fork cut
// stays for servers that cannot revert in place. 0.147 has no
// `thread/revert` at all. Upstream fixes history mode at thread creation and
// refuses a legacy revert, so on threads created before AO's
// paginated-history opt-in a new binary alone must not flip the cut.
func TestConversationRollbackCodexForksWhenRevertIsUnsupported(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, id, userAgent, historyMode string
	}{
		{"below the revert floor", "old-server", "codex_cli_rs/0.147.0 (Ubuntu 24.04; x86_64) some/1.0", "paginated"},
		{"legacy history thread", "legacy-history", "codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) some/1.0", "legacy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp(t)
			logDir := t.TempDir()
			mock := codexForkMock{
				resumedThreadID: "provider-" + c.id,
				forkedThreadID:  "forked-provider-thread",
				requestLogPath:  filepath.Join(logDir, "fork-requests.jsonl"),
				revertLogPath:   filepath.Join(logDir, "revert-requests.jsonl"),
				userAgent:       c.userAgent,
				historyMode:     c.historyMode,
			}
			thread := paginatedRevertThread(t, app, "codex-"+c.id, mock)

			if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
				t.Fatalf("revert: %v", err)
			}
			requireNoCodexRequest(t, mock.revertLogPath, "thread/revert")
			forkRequest := readCodexForkRequest(t, mock.requestLogPath)
			if !strings.Contains(forkRequest, `"lastTurnId":"turn-a"`) {
				t.Fatalf("fork request = %s, want the inclusive anchor turn-a", forkRequest)
			}
			if !strings.Contains(forkRequest, `"excludeTurns":true`) {
				t.Fatalf("fork request = %s, want metadata-only fork response", forkRequest)
			}
			updated, err := app.store.GetThread(thread.ID)
			if err != nil {
				t.Fatalf("get thread: %v", err)
			}
			if updated.SessionRef != "forked-provider-thread" {
				t.Fatalf("SessionRef = %q, want the fork", updated.SessionRef)
			}
		})
	}
}

// TestConversationRollbackCodexFallsBackToForkOnRefusedRevert covers
// version skew the local gate cannot see: the server reported a
// paginated thread and still refused. Upstream raises that refusal
// before it mutates anything, so the fork must complete the rollback on
// the same connection.
func TestConversationRollbackCodexFallsBackToForkOnRefusedRevert(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	logDir := t.TempDir()
	mock := codexForkMock{
		resumedThreadID:    "provider-refused-revert",
		forkedThreadID:     "forked-provider-thread",
		requestLogPath:     filepath.Join(logDir, "fork-requests.jsonl"),
		revertLogPath:      filepath.Join(logDir, "revert-requests.jsonl"),
		userAgent:          "codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) some/1.0",
		historyMode:        "paginated",
		revertErrorMessage: "thread/revert only supports paginated threads",
	}
	thread := paginatedRevertThread(t, app, "codex-refused-revert", mock)

	if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if revertRequest := readCodexRevertRequest(t, mock.revertLogPath); !strings.Contains(revertRequest, `"beforeTurnId":"turn-b"`) {
		t.Fatalf("revert request = %s, want the attempt to have happened", revertRequest)
	}
	if forkRequest := readCodexForkRequest(t, mock.requestLogPath); !strings.Contains(forkRequest, `"lastTurnId":"turn-a"`) {
		t.Fatalf("fork request = %s, want the fallback cut", forkRequest)
	}
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if updated.SessionRef != "forked-provider-thread" {
		t.Fatalf("SessionRef = %q, want the fallback fork", updated.SessionRef)
	}
}

// TestConversationRollbackCodexStopsLiveSessionBeforeForkFallback covers the
// live version-skew transition. AO first asks the existing paginated session
// for the identity-preserving cut. If the server refuses it, AO closes that
// source runtime before opening the cold fork path and never repeats revert.
func TestConversationRollbackCodexStopsLiveSessionBeforeForkFallback(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	logDir := t.TempDir()
	mock := codexForkMock{
		resumedThreadID:    "provider-live-refused-revert",
		forkedThreadID:     "forked-provider-thread",
		requestLogPath:     filepath.Join(logDir, "fork-requests.jsonl"),
		revertLogPath:      filepath.Join(logDir, "revert-requests.jsonl"),
		userAgent:          "codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) some/1.0",
		historyMode:        "paginated",
		revertErrorMessage: "thread/revert only supports paginated threads",
	}
	thread := paginatedRevertThread(t, app, "codex-live-refused-revert", mock)
	binary := app.providerBinaryPath(string(provider.Codex))
	sess, err := codex.NewSession(context.Background(), thread.ID, codex.Config{
		Home:           providertest.Home(),
		Reaper:         procutiltest.Reaper(),
		Binary:         binary,
		Model:          "test-model",
		WorkDir:        thread.WorkspacePath,
		ResumeThreadID: thread.SessionRef,
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex),
		Token:    "live-refused-revert",
		Codex:    sess,
	})

	if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if _, ok := app.activeCodexSession(thread.ID); ok {
		t.Fatal("source session survived an identity-changing fork fallback")
	}
	if revertRequest := readCodexRevertRequest(t, mock.revertLogPath); !strings.Contains(revertRequest, `"beforeTurnId":"turn-b"`) {
		t.Fatalf("revert request = %s, want exactly one live attempt", revertRequest)
	}
	if forkRequest := readCodexForkRequest(t, mock.requestLogPath); !strings.Contains(forkRequest, `"lastTurnId":"turn-a"`) {
		t.Fatalf("fork request = %s, want cold fallback at turn-a", forkRequest)
	}
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("get thread: %v", err)
	}
	if updated.SessionRef != mock.forkedThreadID {
		t.Fatalf("SessionRef = %q, want %q", updated.SessionRef, mock.forkedThreadID)
	}
}

// TestConversationRollbackCodexAbortsOnNonRefusalRevertFailure: any
// revert error that is NOT a pre-mutation refusal may have left the
// thread half-cut, so falling back to a fork built on it would silently
// disagree with both. The rollback fails with everything untouched.
func TestConversationRollbackCodexAbortsOnNonRefusalRevertFailure(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	logDir := t.TempDir()
	mock := codexForkMock{
		resumedThreadID:    "provider-broken-revert",
		forkedThreadID:     "forked-provider-thread",
		requestLogPath:     filepath.Join(logDir, "fork-requests.jsonl"),
		revertLogPath:      filepath.Join(logDir, "revert-requests.jsonl"),
		userAgent:          "codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) some/1.0",
		historyMode:        "paginated",
		revertErrorMessage: "timed out shutting down thread before revert",
	}
	thread := paginatedRevertThread(t, app, "codex-broken-revert", mock)

	err := rollbackToMessage(app, thread.ID, "user:1")
	if err == nil || !strings.Contains(err.Error(), "cut history") {
		t.Fatalf("rollback error = %v, want the revert failure to abort the rollback", err)
	}
	requireNoCodexRequest(t, mock.requestLogPath, "thread/fork")
	updated, getErr := app.store.GetThread(thread.ID)
	if getErr != nil {
		t.Fatalf("get thread: %v", getErr)
	}
	if updated.SessionRef != "provider-broken-revert" {
		t.Fatalf("SessionRef = %q, want it untouched", updated.SessionRef)
	}
	items, listErr := app.store.ListItems(thread.ID)
	if listErr != nil {
		t.Fatalf("list items: %v", listErr)
	}
	if len(items) != 2 {
		t.Fatalf("items after failed rollback = %+v, want the original rows", items)
	}
}

// TestResolveCodexRevertAnchorPicksEarliestDroppedProviderTurn is the
// mirror of the fork-anchor contract: the anchor for "drop turns >= K"
// is the provider turn id of the EARLIEST provider-backed turn at or
// after K.
func TestResolveCodexRevertAnchorPicksEarliestDroppedProviderTurn(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-revert-anchor", "codex", t.TempDir())

	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	insertCodexTurn(t, app.store, thread.ID, 1, "turn-b")
	insertCodexTurn(t, app.store, thread.ID, 2, "turn-c")

	for _, c := range []struct {
		firstDropped int
		wantAnchor   string
	}{
		{firstDropped: 0, wantAnchor: "turn-a"},
		{firstDropped: 1, wantAnchor: "turn-b"},
		{firstDropped: 2, wantAnchor: "turn-c"},
	} {
		anchor, found, err := app.resolveCodexRevertAnchor(mustLiveSession(t, app.store, thread.ID), c.firstDropped)
		if err != nil {
			t.Fatalf("resolveCodexRevertAnchor(%d): %v", c.firstDropped, err)
		}
		if !found || anchor != c.wantAnchor {
			t.Errorf("resolveCodexRevertAnchor(%d) = (%q, %v), want (%q, true)", c.firstDropped, anchor, found, c.wantAnchor)
		}
	}
}

// TestResolveCodexRevertAnchorSkipsTurnsWithoutProviderID: a send that
// failed before the wire occupies an AO turn index the server never saw.
// Naming it would be an anchor upstream cannot resolve, so the walk
// continues UP to the next real one.
func TestResolveCodexRevertAnchorSkipsTurnsWithoutProviderID(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-revert-anchor-skip", "codex", t.TempDir())

	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	// Turn 1 failed before the wire — no turns row at all.
	insertCodexTurn(t, app.store, thread.ID, 2, "turn-c")

	anchor, found, err := app.resolveCodexRevertAnchor(mustLiveSession(t, app.store, thread.ID), 1)
	if err != nil {
		t.Fatalf("resolveCodexRevertAnchor(1): %v", err)
	}
	if !found || anchor != "turn-c" {
		t.Fatalf("resolveCodexRevertAnchor(1) = (%q, %v), want (turn-c, true)", anchor, found)
	}
}

// TestResolveCodexRevertAnchorMissesPastTheTail: nothing being dropped
// reached the provider. That is a miss, not an error — the caller falls
// back to the fork cut, which describes the same boundary from the
// surviving side.
func TestResolveCodexRevertAnchorMissesPastTheTail(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	thread := createAppTestThread(t, app, "codex-revert-anchor-miss", "codex", t.TempDir())

	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")

	anchor, found, err := app.resolveCodexRevertAnchor(mustLiveSession(t, app.store, thread.ID), 1)
	if err != nil {
		t.Fatalf("resolveCodexRevertAnchor(1): %v", err)
	}
	if found || anchor != "" {
		t.Fatalf("resolveCodexRevertAnchor(1) = (%q, %v), want a miss", anchor, found)
	}
	// A thread with no turn rows at all is the same answer, without a
	// ceiling to walk to. Created directly because createAppTestThread
	// also creates project "p1", which already exists in this store.
	now := time.Now().UnixMilli()
	empty := store.Thread{
		ID: "codex-revert-anchor-empty", ProjectID: "p1", Title: "empty",
		Provider: "codex", WorkspacePath: t.TempDir(), CreatedAt: now, UpdatedAt: now,
	}
	if err := app.store.CreateThread(empty); err != nil {
		t.Fatalf("create empty thread: %v", err)
	}
	if anchor, found, err := app.resolveCodexRevertAnchor(mustLiveSession(t, app.store, empty.ID), 0); err != nil || found || anchor != "" {
		t.Fatalf("resolveCodexRevertAnchor on an empty thread = (%q, %v, %v), want a clean miss", anchor, found, err)
	}
}
