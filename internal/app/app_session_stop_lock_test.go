package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"

	"github.com/google/uuid"
)

func TestStopSessionSerializesWithSessionStart(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}

	// 1. StopSession must wait until an in-flight startSessionTakingLock releases
	// the per-thread action lock before taking/closing the session.
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	closeEntered := make(chan struct{}, 1)

	app.setStartSessionFn(func(id string) error {
		close(startEntered)
		<-releaseStart
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "tok-1"})
		return nil
	})
	app.closeProviderSessionFn = func(string) error {
		closeEntered <- struct{}{}
		return nil
	}

	startDone := make(chan error, 1)
	go func() {
		startDone <- app.startSessionTakingLock(context.Background(), thread.ID)
	}()
	<-startEntered

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()

	select {
	case <-closeEntered:
		t.Fatal("StopSession entered teardown while startSessionTakingLock held the thread action lock")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseStart)
	if err := <-startDone; err != nil {
		t.Fatalf("startSessionTakingLock: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("StopSession did not close the session after start finished")
	}
	if _, active := app.sessionManager().get(thread.ID); active {
		t.Fatal("session still registered after StopSession completed")
	}

	// 2. Conversely, startSessionTakingLock must wait while StopSession holds the
	// thread action lock inside teardown.
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "tok-2"})
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	secondStartEntered := make(chan struct{}, 1)

	app.closeProviderSessionFn = func(string) error {
		close(stopEntered)
		<-releaseStop
		return nil
	}
	app.setStartSessionFn(func(id string) error {
		secondStartEntered <- struct{}{}
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "tok-3"})
		return nil
	})

	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()
	<-stopEntered

	go func() {
		startDone <- app.startSessionTakingLock(context.Background(), thread.ID)
	}()

	select {
	case <-secondStartEntered:
		t.Fatal("startSessionTakingLock started while StopSession held the thread action lock")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatalf("second StopSession: %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("second startSessionTakingLock: %v", err)
	}
	if got, active := app.sessionManager().get(thread.ID); !active || got.Token != "tok-3" {
		t.Fatalf("post-race session = (%+v, %v), want tok-3 active", got, active)
	}
}

func TestWorkflowTakeoverRestartHoldsActionLockAcrossStopAndStart(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread := store.Thread{
		ID:            "workflow-takeover-lock-thread",
		ProjectID:     defaultTestProjectID,
		ProjectPath:   t.TempDir(),
		WorkspacePath: t.TempDir(),
		Title:         "takeover lock test",
		Provider:      string(provider.Claude),
		Model:         "claude-opus-4-7",
		Mode:          "workflow",
		CreatedAt:     1,
		UpdatedAt:     1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	phase := def.Phase{
		ID:       "review",
		Driver:   def.DriverAgent,
		Provider: string(provider.Claude),
	}
	snapshot, err := json.Marshal(engine.Snapshot{
		Workflow: def.Workflow{ID: "flow", Phases: []def.Phase{phase}},
	})
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	item := store.WorkItem{
		ID: "taken-over-lock-test", ProjectID: defaultTestProjectID, Goal: "goal",
		WorkflowID: "flow", WorkflowScope: "shared", Snapshot: snapshot,
		State: string(engine.StateNeedsHuman), Reason: string(engine.ReasonTakenOver),
		Source: "manual", CreatedAt: 1,
	}
	if err := app.store.CreateWorkItem(item); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	if err := app.store.CreateWorkItemPhase(store.WorkItemPhase{
		ItemID: item.ID, PhaseID: phase.ID, Attempt: 1, ThreadID: thread.ID,
		Status: "running", StartedAt: 1,
	}); err != nil {
		t.Fatalf("CreateWorkItemPhase: %v", err)
	}

	runner := newWorkflowAppRunner(app, t.TempDir(), nil)
	app.workflowApplication().SetRunnerForTesting(runner)
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "schema-attached"})

	var (
		mu             sync.Mutex
		order          []string
		stopEntered    = make(chan struct{})
		releaseStop    = make(chan struct{})
		rivalEntered   = make(chan struct{}, 1)
		restartApplied = false
	)
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, event)
	}

	app.stopSessionFn = func(id string) error {
		record("takeover-stop")
		app.sessionManager().take(id)
		close(stopEntered)
		<-releaseStop
		return nil
	}
	app.setStartSessionFn(func(id string) error {
		record("takeover-start")
		restartApplied = true
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "schema-less"})
		return nil
	})
	app.closeProviderSessionFn = func(string) error {
		record("rival-stop")
		rivalEntered <- struct{}{}
		return nil
	}

	takeoverDone := make(chan error, 1)
	go func() {
		takeoverDone <- runner.RegisterTakeover(context.Background(), item.ID, thread.ID)
	}()
	<-stopEntered

	// A concurrent StopSession on the same thread must not interleave between
	// takeover's stop and start: the action lock is held across the whole restart.
	rivalDone := make(chan error, 1)
	go func() {
		rivalDone <- app.StopSession(thread.ID)
	}()

	select {
	case <-rivalEntered:
		t.Fatal("concurrent StopSession interleaved during takeover restart")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseStop)
	if err := <-takeoverDone; err != nil {
		t.Fatalf("RegisterTakeover: %v", err)
	}
	if err := <-rivalDone; err != nil {
		t.Fatalf("rival StopSession: %v", err)
	}
	if !restartApplied {
		t.Fatal("takeover restart never ran startSessionFn")
	}

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 3 || gotOrder[0] != "takeover-stop" || gotOrder[1] != "takeover-start" || gotOrder[2] != "rival-stop" {
		t.Fatalf("event order = %v, want [takeover-stop takeover-start rival-stop]", gotOrder)
	}

	// BeginTakeoverTransition (called by WorkflowResume / WorkflowCompleteTakeover
	// while holding the thread action lock) must restart without deadlocking even
	// when the takeover was not previously registered and a Claude session is live.
	runner.ClearTakeover(item.ID)
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "live-again"})
	var lockedStops, lockedStarts int
	app.stopSessionFn = func(id string) error {
		lockedStops++
		app.sessionManager().take(id)
		return nil
	}
	app.setStartSessionFn(func(id string) error {
		lockedStarts++
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "restarted-under-lock"})
		return nil
	})

	unlock := app.threadLocks().Lock(thread.ID)
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- runner.BeginTakeoverTransition(context.Background(), item.ID, thread.ID)
	}()
	select {
	case err := <-transitionDone:
		unlock()
		if err != nil {
			t.Fatalf("BeginTakeoverTransition under held action lock: %v", err)
		}
	case <-time.After(3 * time.Second):
		unlock()
		t.Fatal("BeginTakeoverTransition deadlocked while caller held thread action lock")
	}
	if lockedStops != 1 || lockedStarts != 1 {
		t.Fatalf("locked restart counts = (stops=%d, starts=%d), want (1, 1)", lockedStops, lockedStarts)
	}
}

// TestStopSessionUnblocksHungClaudeStdinSend proves that a SendMessageWithOptions
// blocked on a full Claude stdin pipe (while holding the per-thread action lock)
// does not deadlock StopSession: StopSession closes stdin on the registered
// session to wake WriteLine, then acquires the action lock and tears down cleanly.
func TestStopSessionUnblocksHungClaudeStdinSend(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}

	// Mock Claude CLI that emits init and then stops reading stdin forever.
	script := `#!/bin/sh
printf '{"type":"system","subtype":"init","session_id":"hung-stdin-session"}\n'
exec sleep 60
`
	binary := filepath.Join(t.TempDir(), "claude")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("Update claudeBinaryPath: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("startSessionTakingLock: %v", err)
	}

	placed := make(chan struct{}, 1)
	app.sendStageFn = func(id, stage string) {
		if id == thread.ID && stage == "placed" {
			select {
			case placed <- struct{}{}:
			default:
			}
		}
	}

	// 512 KiB exceeds both macOS and Linux kernel pipe buffers so WriteLine
	// blocks while sendMessageLocked holds threadLocks().Lock(thread.ID).
	largePayload := strings.Repeat("x", 512*1024)
	sendDone := make(chan error, 1)
	go func() {
		_, sendErr := app.SendMessageWithOptions(context.Background(), thread.ID, largePayload, pageSendOptions(uuid.NewString()))
		sendDone <- sendErr
	}()

	select {
	case <-placed:
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessageWithOptions never reached placement stage")
	}
	// Wait until sendToProvider has registered the active send (after SQLite
	// persistence finishes) and entered the blocking stdin write.
	sendDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(sendDeadline) && !app.hasActiveSend(thread.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	if !app.hasActiveSend(thread.ID) {
		t.Fatal("SendMessageWithOptions never entered active provider send")
	}
	time.Sleep(80 * time.Millisecond)

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()

	select {
	case err := <-sendDone:
		if err == nil {
			t.Fatal("SendMessageWithOptions succeeded against a hung stdin pipe closed by StopSession")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("SendMessageWithOptions remained deadlocked on hung stdin pipe")
	}

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopSession error = %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("StopSession deadlocked behind blocked SendMessageWithOptions")
	}

	if _, active := app.sessionManager().get(thread.ID); active {
		t.Fatal("session still registered after StopSession completed")
	}
}

// TestStopSessionWithUnrelatedLockContentionDoesNotCrashOrReconnect proves that
// when the thread action lock is held by unrelated work (not an active Send) for
// longer than a short poll interval, StopSession waits cleanly for the lock
// without closing stdin or disturbing the live resumable Claude session — so
// Stop closes it intentionally with zero crash events and zero auto-reconnect.
func TestStopSessionWithUnrelatedLockContentionDoesNotCrashOrReconnect(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}

	// Mock Claude CLI that emits init (publishing a resume SessionRef) and then
	// stays alive reading stdin until EOF, exiting cleanly on EOF. If StopSession
	// prematurely closed stdin while closing==false, Claude would exit early,
	// readLoop would emit error+disconnected, and auto-reconnect would respawn it.
	spawnCountFile := filepath.Join(t.TempDir(), "spawns.log")
	script := `#!/bin/sh
echo spawn >> "` + spawnCountFile + `"
printf '{"type":"system","subtype":"init","session_id":"resumable-claude-session"}\n'
cat >/dev/null
exit 0
`
	binary := filepath.Join(t.TempDir(), "claude")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("Update claudeBinaryPath: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("startSessionTakingLock: %v", err)
	}

	// Wait until init persisted SessionRef so auto-reconnect WOULD fire on any
	// unexpected session death.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stored, getErr := app.store.GetThread(thread.ID)
		if getErr == nil && stored.SessionRef == "resumable-claude-session" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stored, err := app.store.GetThread(thread.ID)
	if err != nil || stored.SessionRef != "resumable-claude-session" {
		t.Fatalf("stored SessionRef = %q (err=%v), want resumable-claude-session", stored.SessionRef, err)
	}

	// Hold the thread action lock with NO active Send for 180ms while StopSession waits.
	unlock := app.threadLocks().Lock(thread.ID)
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()

	time.Sleep(180 * time.Millisecond)
	select {
	case err := <-stopDone:
		unlock()
		t.Fatalf("StopSession returned while unrelated lock was held: %v", err)
	default:
	}

	// Session must still be registered and alive while the unrelated lock is held.
	if _, active := app.sessionManager().get(thread.ID); !active {
		unlock()
		t.Fatal("session died during unrelated lock contention before StopSession acquired the lock")
	}

	unlock()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopSession error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopSession did not finish after unrelated lock released")
	}

	// Give any spurious async auto-reconnect goroutine a chance to run if it had been triggered.
	time.Sleep(150 * time.Millisecond)

	if _, active := app.sessionManager().get(thread.ID); active {
		t.Fatal("spurious auto-reconnect respawned session after StopSession")
	}
	rawSpawns, err := os.ReadFile(spawnCountFile)
	if err != nil {
		t.Fatalf("read spawn count file: %v", err)
	}
	if spawns := len(strings.Fields(string(rawSpawns))); spawns != 1 {
		t.Fatalf("claude binary spawn count = %d, want 1 (no auto-reconnect)", spawns)
	}
	for _, ev := range bus.allEvents() {
		if ev.Name == "provider:session_died" {
			payload, _ := json.Marshal(ev.Data)
			t.Fatalf("unexpected provider:session_died event on clean StopSession: %s", payload)
		}
	}
}

// TestStopSessionUnblocksHungPooledCodexStdinSend proves that when two Codex
// threads share a pooled Conn (ownsConn=false) and the app-server stops reading
// stdin:
//  1. Thread A's blocked SendMessageWithOptions (holding threadLocks) unblocks
//     promptly when StopSession(A) cancels A's active send context.
//  2. Thread A stops cleanly without spawning an auto-reconnect.
//  3. The wedged pooled process is killed without marking the Conn intentionally
//     closing, so sibling Thread B observes the disconnect and cleans up cleanly
//     instead of hanging on a dead pooled process.
func TestStopSessionUnblocksHungPooledCodexStdinSend(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	app, bus := setupE2EApp(t)
	ws := t.TempDir()
	threadA, err := createTestThread(t, app, string(provider.Codex), ws, "gpt-5.4", "chat")
	if err != nil {
		t.Fatalf("createTestThread A: %v", err)
	}
	threadB, err := createTestThread(t, app, string(provider.Codex), ws, "gpt-5.4", "chat")
	if err != nil {
		t.Fatalf("createTestThread B: %v", err)
	}

	// Mock Codex app-server: answers initialize and two thread/start RPCs, then
	// stops reading stdin forever so the next turn/start with a large payload
	// fills the pipe buffer and blocks inside WriteLineCtx.
	script := "#!" + python + ` -u
import json, sys, time

started = 0
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    method = msg.get("method", "")
    req_id = msg.get("id")
    if method == "initialize":
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"userAgent":"codex/0.150.0"}}) + "\n")
        sys.stdout.flush()
    elif method == "thread/start":
        started += 1
        tid = f"codex-pooled-{started}"
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"thread":{"id":tid}}}) + "\n")
        sys.stdout.flush()
        if started >= 2:
            # Both pooled sessions are open; stop reading stdin forever.
            break
    elif req_id is not None:
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{}}) + "\n")
        sys.stdout.flush()

time.sleep(60)
`
	binary := filepath.Join(t.TempDir(), "codex")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("Update codexBinaryPath: %v", err)
	}

	if err := app.startSessionTakingLock(context.Background(), threadA.ID); err != nil {
		t.Fatalf("startSessionTakingLock A: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), threadB.ID); err != nil {
		t.Fatalf("startSessionTakingLock B: %v", err)
	}

	sessA, okA := app.sessionManager().get(threadA.ID)
	sessB, okB := app.sessionManager().get(threadB.ID)
	if !okA || !okB || sessA.Codex == nil || sessB.Codex == nil {
		t.Fatalf("expected both pooled Codex sessions registered: okA=%v okB=%v", okA, okB)
	}
	if sessA.Codex.PID() != sessB.Codex.PID() {
		t.Fatalf("expected pooled Codex sessions to share one process: pidA=%d pidB=%d", sessA.Codex.PID(), sessB.Codex.PID())
	}

	placed := make(chan struct{}, 1)
	app.sendStageFn = func(id, stage string) {
		if id == threadA.ID && stage == "placed" {
			select {
			case placed <- struct{}{}:
			default:
			}
		}
	}

	// 512 KiB exceeds both macOS and Linux kernel pipe buffers so Codex's
	// WriteLineCtx blocks on stdin while sendMessageLocked holds threadA's lock.
	largePayload := strings.Repeat("y", 512*1024)
	sendDone := make(chan error, 1)
	go func() {
		_, sendErr := app.SendMessageWithOptions(context.Background(), threadA.ID, largePayload, pageSendOptions(uuid.NewString()))
		sendDone <- sendErr
	}()

	select {
	case <-placed:
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessageWithOptions on pooled Codex never reached placement stage")
	}
	// Wait until sendToProvider has registered the active send (after SQLite
	// persistence finishes) and entered the blocking stdin write.
	sendDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(sendDeadline) && !app.hasActiveSend(threadA.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	if !app.hasActiveSend(threadA.ID) {
		t.Fatal("SendMessageWithOptions on pooled Codex never entered active provider send")
	}
	time.Sleep(80 * time.Millisecond)

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(threadA.ID)
	}()

	select {
	case err := <-sendDone:
		if err == nil {
			t.Fatal("SendMessageWithOptions succeeded against wedged pooled Codex stdin")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("SendMessageWithOptions remained deadlocked on wedged pooled Codex stdin")
	}

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopSession(A) error = %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("StopSession(A) deadlocked behind blocked pooled Codex Send")
	}

	if _, active := app.sessionManager().get(threadA.ID); active {
		t.Fatal("thread A session still registered after StopSession")
	}

	// Sibling thread B must observe the wedged pooled process death and unregister cleanly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, active := app.sessionManager().get(threadB.ID); !active {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, active := app.sessionManager().get(threadB.ID); active {
		t.Fatal("sibling thread B remained stuck registered after pooled Codex process wedged and was aborted")
	}

	// Thread A was intentionally stopped (no provider:session_died for A),
	// while sibling Thread B DID observe provider:session_died on the wedged Conn.
	siblingDied := false
	for _, ev := range bus.allEvents() {
		if ev.Name != "provider:session_died" {
			continue
		}
		payload, _ := json.Marshal(ev.Data)
		s := string(payload)
		if strings.Contains(s, threadA.ID) {
			t.Fatalf("stopped thread A emitted unexpected provider:session_died: %s", s)
		}
		if strings.Contains(s, threadB.ID) {
			siblingDied = true
		}
	}
	if !siblingDied {
		t.Fatal("expected sibling thread B to receive provider:session_died after wedged pooled Conn was aborted")
	}
}

// TestStopSessionUnblocksHungClaudeInterrupt proves that an InterruptTurn
// blocked inside Claude's control_request wait (holding threadLocks) unblocks
// promptly when StopSession cancels the thread's active provider op context,
// and closes intentionally with zero provider:session_died events.
func TestStopSessionUnblocksHungClaudeInterrupt(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}

	// Mock Claude CLI: emits init, then ignores control_request forever (never
	// sends control_response so Interrupt blocks waiting for ack).
	script := `#!/bin/sh
printf '{"type":"system","subtype":"init","session_id":"hung-interrupt-session"}\n'
exec sleep 60
`
	binary := filepath.Join(t.TempDir(), "claude")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("Update claudeBinaryPath: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("startSessionTakingLock: %v", err)
	}

	interruptDone := make(chan error, 1)
	go func() {
		interruptDone <- app.InterruptTurn(thread.ID, nil)
	}()

	// Wait until InterruptTurn entered the tracked provider op (holding threadLocks).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !app.hasActiveSend(thread.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	if !app.hasActiveSend(thread.ID) {
		t.Fatal("InterruptTurn never entered tracked provider op")
	}

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()

	select {
	case err := <-interruptDone:
		if err == nil {
			t.Fatal("InterruptTurn unexpectedly succeeded without control_response")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("InterruptTurn remained blocked after StopSession cancelled active op")
	}

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopSession error = %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("StopSession deadlocked behind blocked InterruptTurn")
	}

	for _, ev := range bus.allEvents() {
		if ev.Name == "provider:session_died" {
			payload, _ := json.Marshal(ev.Data)
			t.Fatalf("unexpected provider:session_died on StopSession during Interrupt: %s", payload)
		}
	}
}

// TestCodexPostWriteCancelPreservesDeliveredTurnWithoutSendFailureError gates a
// mock Codex app-server AFTER reading the complete turn/start frame and BEFORE
// returning the JSON-RPC ACK, then cancels the active send via StopSession.
// Because the complete frame reached Codex, SendMessageWithOptions must NOT
// persist a "Failed to send" error row declaring already-delivered work failed.
func TestCodexPostWriteCancelPreservesDeliveredTurnWithoutSendFailureError(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	app, _ := setupE2EApp(t)
	ws := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Codex), ws, "gpt-5.4", "chat")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}

	frameReceived := filepath.Join(t.TempDir(), "frame_received")
	script := "#!" + python + ` -u
import json, os, sys, time

marker = ` + func() string { b, _ := json.Marshal(frameReceived); return string(b) }() + `
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    method = msg.get("method", "")
    req_id = msg.get("id")
    if method == "initialize":
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"userAgent":"codex/0.150.0"}}) + "\n")
        sys.stdout.flush()
    elif method == "thread/start":
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"thread":{"id":"codex-post-write-1"}}}) + "\n")
        sys.stdout.flush()
    elif method == "turn/start":
        with open(marker, "w") as f:
            f.write("received")
        # Deliberately hold the ACK until StopSession cancels the wait,
        # while still answering subsequent close/unsubscribe RPCs cleanly.
    elif method == "thread/unsubscribe":
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{}}) + "\n")
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","method":"thread/closed","params":{"threadId":"codex-post-write-1"}}) + "\n")
        sys.stdout.flush()
    elif req_id is not None:
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{}}) + "\n")
        sys.stdout.flush()
`
	binary := filepath.Join(t.TempDir(), "codex")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatalf("Update codexBinaryPath: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("startSessionTakingLock: %v", err)
	}

	sendDone := make(chan error, 1)
	go func() {
		_, sendErr := app.SendMessageWithOptions(context.Background(), thread.ID, "delivered-before-ack", pageSendOptions(uuid.NewString()))
		sendDone <- sendErr
	}()

	// Wait until the mock Codex server has received the COMPLETE turn/start frame.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(frameReceived); statErr == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, statErr := os.Stat(frameReceived); statErr != nil {
		t.Fatal("mock Codex never received complete turn/start frame")
	}

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- app.StopSession(thread.ID)
	}()

	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("SendMessageWithOptions returned error after full turn/start frame reached Codex: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessageWithOptions did not unblock when StopSession cancelled post-write ACK wait")
	}

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopSession error = %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("StopSession did not complete")
	}

	// Verify no false "Failed to send" error row was persisted.
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	for _, it := range items {
		if it.Kind == "error" && strings.Contains(it.Summary, "Failed to send") {
			t.Fatalf("unexpected send-failure error row persisted for already-written Codex turn: %+v", it)
		}
	}
}

// TestCancelledTakeoverWaitDoesNotPreventRetryRestart verifies that if a
// Claude RegisterTakeover context expires while waiting for the thread action
// lock, no takeover state is published prematurely and a subsequent retry
// still restarts the live schema-attached Claude session.
func TestCancelledTakeoverWaitDoesNotPreventRetryRestart(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread := store.Thread{
		ID:            "workflow-takeover-cancel-retry-thread",
		ProjectID:     defaultTestProjectID,
		ProjectPath:   t.TempDir(),
		WorkspacePath: t.TempDir(),
		Title:         "takeover cancel retry",
		Provider:      string(provider.Claude),
		Model:         "claude-opus-4-7",
		Mode:          "workflow",
		CreatedAt:     1,
		UpdatedAt:     1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	phase := def.Phase{
		ID:       "review",
		Driver:   def.DriverAgent,
		Provider: string(provider.Claude),
	}
	snapshot, err := json.Marshal(engine.Snapshot{
		Workflow: def.Workflow{ID: "flow", Phases: []def.Phase{phase}},
	})
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	item := store.WorkItem{
		ID: "taken-over-cancel-retry", ProjectID: defaultTestProjectID, Goal: "goal",
		WorkflowID: "flow", WorkflowScope: "shared", Snapshot: snapshot,
		State: string(engine.StateNeedsHuman), Reason: string(engine.ReasonTakenOver),
		Source: "manual", CreatedAt: 1,
	}
	if err := app.store.CreateWorkItem(item); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	if err := app.store.CreateWorkItemPhase(store.WorkItemPhase{
		ItemID: item.ID, PhaseID: phase.ID, Attempt: 1, ThreadID: thread.ID,
		Status: "running", StartedAt: 1,
	}); err != nil {
		t.Fatalf("CreateWorkItemPhase: %v", err)
	}

	runner := newWorkflowAppRunner(app, t.TempDir(), nil)
	app.workflowApplication().SetRunnerForTesting(runner)
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "schema-attached"})

	var stops, starts int
	app.stopSessionFn = func(id string) error {
		stops++
		app.sessionManager().take(id)
		return nil
	}
	app.setStartSessionFn(func(id string) error {
		starts++
		app.sessionManager().put(id, session{Provider: string(provider.Claude), Token: "schema-less"})
		return nil
	})

	// Hold the thread action lock while RegisterTakeover expires on a short deadline.
	unlock := app.threadLocks().Lock(thread.ID)
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	err = runner.RegisterTakeover(shortCtx, item.ID, thread.ID)
	cancel()
	unlock()
	if err == nil {
		t.Fatal("RegisterTakeover succeeded despite deadline expiring while thread lock was held")
	}
	if stops != 0 || starts != 0 {
		t.Fatalf("cancelled takeover touched session: stops=%d starts=%d, want 0/0", stops, starts)
	}

	// Retry once the lock is free: must actually stop and restart schema-less.
	if err := runner.RegisterTakeover(context.Background(), item.ID, thread.ID); err != nil {
		t.Fatalf("retry RegisterTakeover error = %v", err)
	}
	if stops != 1 || starts != 1 {
		t.Fatalf("retry takeover restart counts = (stops=%d, starts=%d), want (1, 1)", stops, starts)
	}
	if got, active := app.sessionManager().get(thread.ID); !active || got.Token != "schema-less" {
		t.Fatalf("post-retry session = (%+v, %v), want schema-less active", got, active)
	}
}
