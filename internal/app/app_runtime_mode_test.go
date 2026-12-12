package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/google/uuid"
)

// createRuntimeTestThread seeds a thread the runtime-mode bindings can
// operate on. Returns the ID so tests don't hard-code it.
func createRuntimeTestThread(t *testing.T, app *App, mode provider.RuntimeMode) string {
	t.Helper()
	id := "rt-" + strings.ReplaceAll(string(mode), "-", "_")
	err := app.store.CreateThread(store.Thread{
		ID:            id,
		ProjectID:     defaultTestProjectID,
		Title:         "runtime",
		Provider:      "claude",
		WorkspacePath: "/tmp",
		Model:         "claude-sonnet-4-6",
		RuntimeMode:   string(mode),
		CreatedAt:     1,
		UpdatedAt:     1,
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	return id
}

// captureEmissions wires a buffered-channel emit hook onto the app so
// tests can assert which events fired without deterministic sleeps.
func captureEmissions(app *App) *sync.Map {
	out := &sync.Map{}
	app.emitEventFn = func(name string, data any) {
		list, _ := out.LoadOrStore(name, []any{})
		out.Store(name, append(list.([]any), data))
	}
	return out
}

func emissionsFor(m *sync.Map, name string) []any {
	raw, ok := m.Load(name)
	if !ok {
		return nil
	}
	return raw.([]any)
}

// TestUpdateThreadRuntimeModeKeepsModeOnRestartFailure pins the reconciler
// semantics: a session with no live-update surface gets a deferred restart,
// the binding returns success immediately (the persisted mode is
// authoritative), the mode-changed event fires, and a restart failure does
// NOT roll the row back; the next lazy start converges on it.
func TestUpdateThreadRuntimeModeKeepsModeOnRestartFailure(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	emissions := captureEmissions(app)
	id := createRuntimeTestThread(t, app, provider.RuntimeApprovalRequired)
	app.sessionManager().put(id, session{Token: "t"})
	restartErr := errors.New("synthetic restart failure")
	started := make(chan struct{}, 1)
	app.setStartSessionFn(func(threadID string) error {
		stored, err := app.store.GetThread(threadID)
		if err != nil {
			t.Errorf("GetThread during deferred restart: %v", err)
		} else if stored.RuntimeMode != string(provider.RuntimeFullAccess) {
			t.Errorf("deferred restart saw mode = %q, want full-access", stored.RuntimeMode)
		}
		started <- struct{}{}
		return restartErr
	})

	if _, err := app.UpdateThreadRuntimeMode(context.Background(), id, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatalf("UpdateThreadRuntimeMode error = %v, want nil (restart is deferred)", err)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("deferred config reconnect never attempted a restart")
	}

	stored, err := app.store.GetThread(id)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if stored.RuntimeMode != string(provider.RuntimeFullAccess) {
		t.Fatalf("runtime mode after failed restart = %q, want persisted full-access", stored.RuntimeMode)
	}
	if fired := emissionsFor(emissions, "thread:runtime_mode_changed"); len(fired) != 1 {
		t.Fatalf("runtime_mode_changed emissions = %d, want 1", len(fired))
	}
}

func TestUpdateThreadRuntimeModeWaitsForThreadSendLock(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	id := createRuntimeTestThread(t, app, provider.RuntimeApprovalRequired)
	attempted := make(chan struct{}, 1)
	app.runtimeModeLockAttemptedForTest = func(threadID string) {
		if threadID == id {
			attempted <- struct{}{}
		}
	}

	unlock := app.threadLocks().Lock(id)
	done := make(chan error, 1)
	go func() {
		_, err := app.UpdateThreadRuntimeMode(context.Background(), id, string(provider.RuntimeFullAccess))
		done <- err
	}()

	select {
	case <-attempted:
	case <-time.After(10 * time.Second):
		t.Fatal("UpdateThreadRuntimeMode did not reach the send-lock boundary")
	}
	select {
	case err := <-done:
		t.Fatalf("UpdateThreadRuntimeMode returned while thread action lock was held: %v", err)
	default:
	}
	stored, err := app.store.GetThread(id)
	if err != nil {
		t.Fatalf("GetThread while locked: %v", err)
	}
	if stored.RuntimeMode != string(provider.RuntimeApprovalRequired) {
		t.Fatalf("runtime mode changed while thread action lock was held: %q", stored.RuntimeMode)
	}

	unlock()
	if err := <-done; err != nil {
		t.Fatalf("UpdateThreadRuntimeMode after unlock: %v", err)
	}
	stored, err = app.store.GetThread(id)
	if err != nil {
		t.Fatalf("GetThread after update: %v", err)
	}
	if stored.RuntimeMode != string(provider.RuntimeFullAccess) {
		t.Fatalf("runtime mode after update = %q, want full-access", stored.RuntimeMode)
	}
}

// TestSendRuntimeModeChangeReconnectsAfterInflightStart pins the reconcile
// interaction with an in-flight session start: the mode change waits for
// the start to settle (so it diffs against the session that actually
// exists), the send proceeds without being blocked by the restart, and the
// deferred reconnect then restarts the stale-config session against the
// new mode.
func TestSendRuntimeModeChangeReconnectsAfterInflightStart(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	id := createRuntimeTestThread(t, app, provider.RuntimeApprovalRequired)

	firstStartEntered := make(chan struct{})
	releaseFirstStart := make(chan struct{})
	secondStart := make(chan struct{})
	var startCalls atomic.Int32
	app.setStartSessionFn(func(threadID string) error {
		call := startCalls.Add(1)
		if threadID != id {
			t.Errorf("startSessionFn threadID = %q, want %q", threadID, id)
		}
		switch call {
		case 1:
			close(firstStartEntered)
			<-releaseFirstStart
			app.sessionManager().put(threadID, session{Provider: string(provider.Codex), Token: "old-mode-session"})
			return nil
		case 2:
			stored, err := app.store.GetThread(id)
			if err != nil {
				t.Errorf("GetThread during restart: %v", err)
			} else if stored.RuntimeMode != string(provider.RuntimeFullAccess) {
				t.Errorf("restart saw runtime mode = %q, want full-access", stored.RuntimeMode)
			}
			app.sessionManager().put(threadID, session{Provider: string(provider.Codex), Token: "new-mode-session"})
			close(secondStart)
			return nil
		default:
			t.Errorf("unexpected startSessionFn call %d", call)
			return nil
		}
	})

	startErr := make(chan error, 1)
	go func() {
		startErr <- app.startSession(context.Background(), id)
	}()
	<-firstStartEntered

	sendErr := make(chan error, 1)
	go func() {
		_, err := app.SendMessageWithOptions(context.Background(), id, "hello", SendMessageOptions{
			SendID:      uuid.NewString(),
			RuntimeMode: string(provider.RuntimeFullAccess),
		})
		sendErr <- err
	}()

	select {
	case <-sendErr:
		t.Fatal("SendMessageWithOptions returned before the in-flight start was released")
	case <-time.After(25 * time.Millisecond):
	}

	close(releaseFirstStart)
	if err := <-startErr; err != nil {
		t.Fatalf("initial startSession: %v", err)
	}
	err := <-sendErr
	if err == nil || !strings.Contains(err.Error(), "session has no provider") {
		t.Fatalf("SendMessageWithOptions error = %v, want fake provider send failure", err)
	}

	select {
	case <-secondStart:
	case <-time.After(5 * time.Second):
		t.Fatal("deferred config reconnect never restarted the stale-config session")
	}

	final, _ := app.sessionManager().get(id)
	if final.Token != "new-mode-session" {
		t.Fatalf("final session token = %q, want new-mode-session", final.Token)
	}
}

// TestUpdateThreadRuntimeModePersistsEveryMode ensures the stored row holds
// exactly the mode UpdateThreadRuntimeMode was given: normalization doesn't
// clobber a valid mode.
func TestUpdateThreadRuntimeModePersistsEveryMode(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	id := createRuntimeTestThread(t, app, provider.RuntimeFullAccess)

	for _, mode := range provider.AllRuntimeModes {
		if _, err := app.UpdateThreadRuntimeMode(context.Background(), id, string(mode)); err != nil {
			t.Fatalf("UpdateThreadRuntimeMode(%s): %v", mode, err)
		}
		thread, err := app.store.GetThread(id)
		if err != nil {
			t.Fatalf("GetThread(%s): %v", mode, err)
		}
		if got := thread.RuntimeMode; got != string(mode) {
			t.Errorf("round-trip %s: got %q, want %q", mode, got, mode)
		}
	}
}

func TestCreateThreadUsesFallbackRuntimeMode(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	thread, err := createTestThread(t, app, "claude", "/tmp", "claude-sonnet-4-6", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thread.RuntimeMode != string(provider.DefaultRuntimeMode) {
		t.Errorf("new thread runtime_mode = %q, want %q", thread.RuntimeMode, provider.DefaultRuntimeMode)
	}
}

func TestCreateThreadRejectsInvalidRuntimeMode(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	_, err := app.CreateThread(t.Context(), CreateThreadOptions{
		ProjectID:   defaultTestProjectID,
		Provider:    string(provider.Claude),
		Model:       "claude-sonnet-4-6",
		RuntimeMode: "bogus",
	})
	if err == nil {
		t.Fatal("CreateThread error = nil, want invalid runtime mode error")
	}
	if !strings.Contains(err.Error(), `invalid runtime mode "bogus"`) {
		t.Fatalf("CreateThread error = %v, want invalid runtime mode message", err)
	}
}

func TestUpdateThreadRuntimeModeSeedsNextNewThreadForSameModel(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	source, err := createTestThread(t, app, "claude", "/tmp/runtime-source", "claude-sonnet-4-6", "chat")
	if err != nil {
		t.Fatalf("create source thread: %v", err)
	}
	if _, err := app.UpdateThreadRuntimeMode(context.Background(), source.ID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatalf("UpdateThreadRuntimeMode: %v", err)
	}

	next, err := createTestThread(t, app, "claude", "/tmp/runtime-next", "claude-sonnet-4-6", "")
	if err != nil {
		t.Fatalf("create next thread: %v", err)
	}
	if next.RuntimeMode != string(provider.RuntimeApprovalRequired) {
		t.Fatalf("new thread runtime_mode = %q, want %q", next.RuntimeMode, provider.RuntimeApprovalRequired)
	}
}

// A send that narrows an idle thread whose live Claude session runs with full
// access does not run on that session: Claude cannot drop its tools live, so
// the session restarts in read-only before the prompt is written.
func TestSendNarrowingAnIdleClaudeSessionRunsOnARestartedSession(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	if err := app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	restricted := callFrom(pairSessionWithScopes(t, app, "thumb-limited", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate,
	}).ID, false)
	dir := t.TempDir()
	launches, input := filepath.Join(dir, "launches.log"), filepath.Join(dir, "input.log")
	mock := testutil.WriteMockClaudeScript(t, dir, [][]string{{
		`{"type":"system","subtype":"init","session_id":"sess-narrow","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"1.0"}`,
		`{"type":"assistant","message":{"id":"msg-1","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"result","subtype":"success","is_error":false}`,
	}})
	// Each process records its argv, and each line it reads, under its pid.
	wrapper := filepath.Join(dir, "claude-recorded.sh")
	mockexec.Write(t, wrapper, `#!/bin/bash
pid=$$
printf '%s %s\n' "$pid" "$*" >> '`+launches+`'
while IFS= read -r line; do printf '%s %s\n' "$pid" "$line" >> '`+input+`'; printf '%s\n' "$line"; done | '`+mock+`' "$@"
`)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": wrapper}); err != nil {
		t.Fatal(err)
	}
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.store.UpdateRuntimeMode(thread.ID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatal(err)
	}
	opts := pageSendOptions(uuid.NewString())
	opts.RuntimeMode = string(provider.RuntimeReadOnly)
	if _, err := app.SendMessageWithOptions(restricted, thread.ID, "narrowed now", opts); err != nil {
		t.Fatal(err)
	}
	var reader string
	waitfor.Until(t, "the message to reach a claude process", func() bool {
		raw, err := os.ReadFile(input)
		if err != nil {
			return false
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			if strings.Contains(line, "narrowed now") {
				reader, _, _ = strings.Cut(line, " ")
				return true
			}
		}
		return false
	})
	raw, err := os.ReadFile(launches)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		pid, args, _ := strings.Cut(line, " ")
		if pid == reader {
			if !strings.Contains(args, "--permission-mode dontAsk") {
				t.Fatalf("the read-only message was read by a process launched with %q", args)
			}
			return
		}
	}
	t.Fatalf("no launch recorded for process %s in %s", reader, raw)
}
