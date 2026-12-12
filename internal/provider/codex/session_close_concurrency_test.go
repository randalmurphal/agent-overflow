package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
)

// TestRolloutObserverArmRacesCloseWithoutPanicOrLeak exercises concurrent
// armRolloutSubagentNotificationTail (both direct and via collabAsync's
// registerChildMailboxTail) racing Session.Close(). Under -race, an observer
// started after Close's Stop, or waiting rolloutObserver before collabAsync,
// leaks a goroutine or triggers a data race.
func TestRolloutObserverArmRacesCloseWithoutPanicOrLeak(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const rootID = "root-race-thread"
	const childID = "child-race-thread"
	rootRollout := filepath.Join(dir, "rollout-2026-08-25T00-00-00-"+rootID+".jsonl")
	childRollout := filepath.Join(dir, "rollout-2026-08-25T00-00-00-"+childID+".jsonl")
	if err := os.WriteFile(rootRollout, nil, 0o644); err != nil {
		t.Fatalf("write root rollout: %v", err)
	}
	if err := os.WriteFile(childRollout, nil, 0o644); err != nil {
		t.Fatalf("write child rollout: %v", err)
	}

	for range 40 {
		ctx, cancel := context.WithCancel(context.Background())
		s := &Session{
			threadID: testThread,
			ctx:      ctx,
			readDone: make(chan struct{}),
			onEvent:  func(provider.ProviderEvent) {},
		}
		id := rootID
		s.codexThreadID.Store(&id)
		s.prepareRolloutSubagentNotificationTail(rootRollout)
		s.mu.Lock()
		s.collab.childParentByThread = map[string]string{childID: "spawn-1"}
		s.mu.Unlock()

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			s.armRolloutSubagentNotificationTail("direct race")
		}()
		go func() {
			defer wg.Done()
			<-start
			s.collabAsync.Go(func() {
				s.registerChildMailboxTail(childID, childRollout)
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = s.Close()
		}()
		close(start)

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("concurrent armRolloutSubagentNotificationTail / Session.Close did not complete")
		}
		cancel()
	}
}

// TestQueueReconcileJoinedByCloseAndSuppressesPostCloseEmit verifies that:
//  1. startQueueReconcile runs on the session's joined async group and is
//     cancelled via readDone when Close() runs (even on a shared Conn whose
//     context is not cancelled).
//  2. No foreign-queue notification is emitted after Close() begins/returns.
func TestQueueReconcileJoinedByCloseAndSuppressesPostCloseEmit(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-q-close"
	fx := newConnFixture(t)
	fx.conn.recordInitialize(json.RawMessage(`{"userAgent":"codex_cli_rs/0.149.0 (test)"}`))
	fx.answer("thread/backgroundTerminals/clean", `{}`)
	closedLine := mustJSONLine(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "thread/closed",
		"params":  map[string]any{"threadId": providerThreadID},
	})
	fx.answer("thread/unsubscribe", func(_ json.RawMessage) any {
		go func() {
			if err := fx.pipe.deliver(closedLine); err != nil {
				t.Errorf("deliver thread/closed: %v", err)
			}
		}()
		return map[string]any{}
	})

	var closed atomic.Bool
	var postCloseEvents atomic.Int32
	s := fx.session(testThread, providerThreadID, func(evt provider.ProviderEvent) {
		if closed.Load() && evt.Kind == provider.EventNotification {
			postCloseEvents.Add(1)
		}
	})
	// Shared Conn mode: Close() runs closeShared() and leaves s.ctx live,
	// so cancelling an in-flight QueueList depends on watching s.readDone.
	s.ownsConn = false
	s.threadQueueNative.Store(true)

	s.startQueueReconcile()
	// Hold thread/queue/list unanswered while Close() runs.
	reqID := fx.claimRequest()

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Session.Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		fx.respond(reqID, `{"data":[{"id":"foreign-1","clientUserMessageId":""}]}`)
		t.Fatal("Session.Close() blocked waiting on in-flight startQueueReconcile")
	}
	closed.Store(true)
	// A late response after Close() must not cause any post-close emit.
	fx.respond(reqID, `{"data":[{"id":"foreign-1","clientUserMessageId":""}]}`)

	// Calling startQueueReconcile after Close must be a no-op and emit nothing.
	s.startQueueReconcile()
	s.collabAsync.Wait()
	if got := postCloseEvents.Load(); got != 0 {
		t.Fatalf("emitted %d foreign-queue notifications after Close()", got)
	}
}

// TestQueueReconcileSuppressesNoticeAfterSharedDisconnect gates the ownership
// lookup right before emit while a shared-Conn Close() emits disconnect,
// proving zero foreign-queue notices can arrive after the disconnect event.
func TestQueueReconcileSuppressesNoticeAfterSharedDisconnect(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-q-disconnect-race"
	fx := newConnFixture(t)
	fx.conn.recordInitialize(json.RawMessage(`{"userAgent":"codex_cli_rs/0.149.0 (test)"}`))
	fx.answer("thread/backgroundTerminals/clean", `{}`)
	closedLine := mustJSONLine(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "thread/closed",
		"params":  map[string]any{"threadId": providerThreadID},
	})
	fx.answer("thread/unsubscribe", func(_ json.RawMessage) any {
		go func() {
			if err := fx.pipe.deliver(closedLine); err != nil {
				t.Errorf("deliver thread/closed: %v", err)
			}
		}()
		return map[string]any{}
	})
	fx.answer("thread/queue/list", `{"data":[{"id":"foreign-after-disconnect","clientUserMessageId":"foreign-client-id"}]}`)

	ownsEntered := make(chan struct{})
	releaseOwns := make(chan struct{})
	disconnectSeen := make(chan struct{})
	var disconnected atomic.Bool
	var noticesAfterDisconnect atomic.Int32

	s := fx.session(testThread, providerThreadID, func(evt provider.ProviderEvent) {
		if evt.Kind == provider.EventSessionStatus && evt.Content == "disconnected" {
			if disconnected.CompareAndSwap(false, true) {
				close(disconnectSeen)
			}
			return
		}
		if disconnected.Load() && evt.Kind == provider.EventNotification {
			noticesAfterDisconnect.Add(1)
		}
	})
	s.ownsConn = false
	s.threadQueueNative.Store(true)
	var ownsOnce sync.Once
	s.ownsQueuedClient = func(string) bool {
		ownsOnce.Do(func() { close(ownsEntered) })
		<-releaseOwns
		return false
	}

	s.startQueueReconcile()
	select {
	case <-ownsEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("startQueueReconcile did not reach ownsQueuedClient")
	}

	// Start Close() on a shared Conn; wait until the disconnect event has been
	// delivered, then let the paused reconcile worker resume to emit.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()

	select {
	case <-disconnectSeen:
	case <-time.After(3 * time.Second):
		close(releaseOwns)
		t.Fatal("Close() did not emit disconnect while reconcile paused in ownsQueuedClient")
	}

	close(releaseOwns)

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Session.Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Session.Close() did not finish after releasing ownsQueuedClient")
	}

	if got := noticesAfterDisconnect.Load(); got != 0 {
		t.Fatalf("emitted %d foreign-queue notices after disconnect", got)
	}
}

// TestCloseSharedSucceedsWhenConnDiesDuringUnsubscribe proves that a shared
// connection dying while Close() has thread/unsubscribe in flight returns nil,
// matching the case where the connection was already dead before Close() ran.
func TestCloseSharedSucceedsWhenConnDiesDuringUnsubscribe(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-close-conn-death"
	fx := newConnFixture(t)
	fx.conn.recordInitialize(json.RawMessage(`{"userAgent":"codex_cli_rs/0.149.0 (test)"}`))
	fx.answer("thread/backgroundTerminals/clean", `{}`)

	unsubEntered := make(chan struct{})
	fx.answer("thread/unsubscribe", func(_ json.RawMessage) any {
		close(unsubEntered)
		// Abort the shared connection while thread/unsubscribe is in flight
		// instead of replying; Close() must observe s.conn.Done() and succeed.
		_ = fx.conn.Close()
		<-fx.conn.Done()
		return nil
	})

	s := fx.session(testThread, providerThreadID, func(provider.ProviderEvent) {})
	s.ownsConn = false
	if err := s.Close(); err != nil {
		t.Fatalf("Session.Close() error when shared conn dies during thread/unsubscribe = %v, want nil", err)
	}
	select {
	case <-unsubEntered:
	default:
		t.Fatal("thread/unsubscribe handler was not reached")
	}
}

// TestPooledCodexZeroByteCancelKeepsSiblingSessionHealthy verifies that when a
// pooled Codex stdin pipe is temporarily backpressured (full of complete frames)
// so Thread A's Send cancels with n==0 bytes written:
//  1. WriteLineCtx returns context.Canceled without ErrStdinWriteAborted and
//     without tainting or killing the shared pooled Conn.
//  2. Once the app-server resumes reading stdin, sibling Thread B on the same
//     pooled Conn still sends cleanly and receives its turn/start ACK.
func TestPooledCodexZeroByteCancelKeepsSiblingSessionHealthy(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	resumeFile := filepath.Join(t.TempDir(), "resume")
	script := "#!" + python + ` -u
import json, os, sys, time

resume_file = ` + func() string { b, _ := json.Marshal(resumeFile); return string(b) }() + `
started = 0
paused_once = False

def read_line_raw():
    buf = bytearray()
    while True:
        ch = os.read(0, 1)
        if not ch:
            return bytes(buf) if buf else b""
        buf.extend(ch)
        if ch == b"\n":
            return bytes(buf)

while True:
    raw = read_line_raw()
    if not raw:
        break
    line = raw.decode("utf-8", errors="replace").strip()
    if not line:
        continue
    msg = json.loads(line)
    method = msg.get("method", "")
    req_id = msg.get("id")
    if method == "initialize":
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"userAgent":"codex/0.150.0"}}) + "\n")
        sys.stdout.flush()
    elif method == "thread/start":
        started += 1
        tid = f"codex-bp-{started}"
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"thread":{"id":tid}}}) + "\n")
        sys.stdout.flush()
        if started == 2 and not paused_once:
            paused_once = True
            while not os.path.exists(resume_file):
                time.sleep(0.02)
    elif method == "turn/start":
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{"turn":{"id":"turn-ok"}}}) + "\n")
        sys.stdout.flush()
    elif req_id is not None:
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":req_id,"result":{}}) + "\n")
        sys.stdout.flush()
`
	binary := filepath.Join(t.TempDir(), "codex")
	mockexec.Write(t, binary, script)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	conn, err := Dial(ctx, ConnConfig{
		Home:    providertest.Home(),
		Binary:  binary,
		WorkDir: t.TempDir(),
		Reaper:  procutiltest.Reaper(),
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sessA, err := conn.OpenPooled(ctx, "ao-bp-a", Config{Home: providertest.Home(), WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}, nil)
	if err != nil {
		t.Fatalf("OpenPooled A: %v", err)
	}
	sessB, err := conn.OpenPooled(ctx, "ao-bp-b", Config{Home: providertest.Home(), WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}, nil)
	if err != nil {
		t.Fatalf("OpenPooled B: %v", err)
	}

	// Fill the paused pipe with exact 4096-byte notification frames (including '\n')
	// so the pipe buffer (a multiple of 4096 bytes on macOS and Linux) fills cleanly
	// to 0 free bytes with no partial frame, and the next write blocks at n==0.
	base := mustJSONLine(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "ao/noop",
		"params":  map[string]any{"pad": ""},
	})
	padLen := 4096 - len(base) - 1
	filler := mustJSONLine(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "ao/noop",
		"params":  map[string]any{"pad": string(bytes.Repeat([]byte("p"), padLen))},
	})
	if len(filler)+1 != 4096 {
		t.Fatalf("filler frame size = %d, want 4096", len(filler)+1)
	}
	filled := false
	for i := 0; i < 256; i++ {
		fillCtx, fillCancel := context.WithTimeout(ctx, 30*time.Millisecond)
		err := conn.writeLine(fillCtx, filler)
		fillCancel()
		if err == nil {
			continue
		}
		if errors.Is(err, provider.ErrStdinWriteAborted) {
			t.Fatalf("zero-byte backpressure fill #%d tainted pooled Conn: %v", i, err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			filled = true
			break
		}
		t.Fatalf("unexpected fill error at #%d: %v", i, err)
	}
	if !filled {
		t.Fatal("failed to fill paused Codex stdin pipe")
	}

	// Thread A attempts Send while pipe is full and cancels with n==0.
	sendACtx, cancelA := context.WithCancel(ctx)
	sendAErrCh := make(chan error, 1)
	go func() {
		sendAErrCh <- sessA.Send(sendACtx, "short-cancelled", provider.SendOptions{})
	}()
	time.Sleep(40 * time.Millisecond)
	cancelA()

	select {
	case err := <-sendAErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("sessA.Send err = %v, want context.Canceled", err)
		}
		if errors.Is(err, provider.ErrStdinWriteAborted) {
			t.Fatalf("zero-byte cancel on Thread A unexpectedly tainted/killed pooled Conn: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sessA.Send did not unblock on cancel")
	}

	// Shared pooled Conn must STILL be alive!
	select {
	case <-conn.Done():
		t.Fatal("pooled Conn died after zero-byte cancelled write on Thread A")
	default:
	}

	// Resume the mock app-server reader; sibling Thread B must send cleanly on
	// the SAME pooled Conn.
	if err := os.WriteFile(resumeFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write resume file: %v", err)
	}
	if err := sessB.Send(ctx, "hello-from-sibling-b", provider.SendOptions{}); err != nil {
		t.Fatalf("sibling sessB.Send after Thread A zero-byte cancel failed: %v", err)
	}
}

// TestCodexCancelAfterFullWriteReturnsAmbiguousOutcome proves that cancelling
// ctx AFTER the complete turn/start or turn/steer frame has been read by Codex
// (while waiting for the JSON-RPC ACK) returns RequestWaitCanceledError
// (IsAmbiguousTurnStart / IsAmbiguousSteer == true), whereas cancelling BEFORE
// writing does NOT mark the outcome ambiguous.
func TestCodexCancelAfterFullWriteReturnsAmbiguousOutcome(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-post-write-cancel"
	fx := newConnFixture(t)
	s := fx.session(testThread, providerThreadID, func(provider.ProviderEvent) {})

	// Pre-write cancel: nothing written -> NOT ambiguous.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := s.Send(preCtx, "never-written", provider.SendOptions{}); err == nil {
		t.Fatal("pre-cancelled Send unexpectedly succeeded")
	} else if IsAmbiguousTurnStart(err) {
		t.Fatalf("pre-write cancelled Send reported IsAmbiguousTurnStart=true: %v", err)
	}

	// Post-write cancel on turn/start: mock server has received the complete
	// frame (claimRequest succeeded) and holds the ACK until after ctx cancels.
	sendCtx, cancelSend := context.WithCancel(context.Background())
	sendErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- s.Send(sendCtx, "already-written-turn", provider.SendOptions{})
	}()

	reqID := fx.claimRequest()
	cancelSend()

	select {
	case err := <-sendErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("post-write cancelled Send err = %v, want context.Canceled", err)
		}
		if !IsAmbiguousTurnStart(err) || !IsRequestWaitCanceled(err, "turn/start") {
			t.Fatalf("post-write cancelled Send err = %v, want IsAmbiguousTurnStart && IsRequestWaitCanceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("post-write cancelled Send did not return")
	}
	// Late ACK arriving after cancel must not crash or panic.
	fx.respond(reqID, `{"turn":{"id":"turn-late"}}`)

	// Post-write cancel on turn/steer: set an active turn and hold the steer ACK.
	s.mu.Lock()
	s.turn.activeTurnID = "turn-active"
	s.mu.Unlock()

	steerCtx, cancelSteer := context.WithCancel(context.Background())
	steerErrCh := make(chan error, 1)
	go func() {
		steerErrCh <- s.Steer(steerCtx, "already-written-steer", provider.SendOptions{})
	}()

	steerReqID := fx.claimRequest()
	cancelSteer()

	select {
	case err := <-steerErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("post-write cancelled Steer err = %v, want context.Canceled", err)
		}
		if !IsAmbiguousSteer(err) || !IsRequestWaitCanceled(err, "turn/steer") {
			t.Fatalf("post-write cancelled Steer err = %v, want IsAmbiguousSteer && IsRequestWaitCanceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("post-write cancelled Steer did not return")
	}
	fx.respond(steerReqID, `{}`)
}

// TestCodexBufferedRejectionWinsOverCanceledWaitCtx proves that when a server
// RPC rejection is already buffered on ch at the same time ctx is cancelled,
// wait(ctx) deterministically returns the definitive *RPCError instead of
// letting Go's random select drop it as an ambiguous RequestWaitCanceledError.
func TestCodexBufferedRejectionWinsOverCanceledWaitCtx(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-buffered-reject"
	fx := newConnFixture(t)
	s := fx.session(testThread, providerThreadID, func(provider.ProviderEvent) {})

	for i := 0; i < 25; i++ {
		wait, err := s.startRequest(context.Background(), "turn/start", map[string]any{"threadId": providerThreadID})
		if err != nil {
			t.Fatalf("iter %d startRequest: %v", i, err)
		}
		reqID := fx.claimRequest()
		fx.feed(mustJSONLine(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]any{
				"code":    -32600,
				"message": "rejected by server",
			},
		}))
		// Give readLoop a moment to buffer the response into ch before wait(canceledCtx).
		time.Sleep(5 * time.Millisecond)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = wait(canceledCtx)
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32600 {
			t.Fatalf("iter %d wait(canceledCtx) = %v, want *RPCError(-32600), not ambiguous cancel", i, err)
		}
		if IsAmbiguousTurnStart(err) {
			t.Fatalf("iter %d definitive rejection misclassified as IsAmbiguousTurnStart: %v", i, err)
		}
	}
}

// TestCodexDrainPendingApprovalsHonorsContextOnFullPipe proves that draining
// pending approval responses during Interrupt or Close uses WriteLineCtx and
// unblocks promptly when stdin is full instead of hanging forever.
func TestCodexDrainPendingApprovalsHonorsContextOnFullPipe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Subprocess never reads stdin so filling the pipe blocks subsequent writes.
	proc, err := provider.Spawn(ctx, provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "sleep 60"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = proc.Kill() }()

	conn := &Conn{
		proc:          proc,
		pending:       make(map[int64]chan json.RawMessage),
		done:          make(chan struct{}),
		loaded:        make(map[string]struct{}),
		closedWaiters: make(map[string][]chan struct{}),
	}
	rootID := "codex-approval-full-pipe"
	s := conn.newSession(ctx, "ao-codex-approval-full-pipe", Config{ResumeThreadID: rootID}, func(provider.ProviderEvent) {}, false, nil, nil)
	s.codexThreadID.Store(&rootID)

	// Fill the stdin pipe to 0 free bytes with exact 4096-byte frames.
	filler := bytes.Repeat([]byte("a"), 4095)
	for i := 0; i < 256; i++ {
		fillCtx, fillCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		err := proc.WriteLineCtx(fillCtx, filler)
		fillCancel()
		if err != nil {
			break
		}
	}

	// Track a pending approval and exercise actual Session.Interrupt(ctx) on a full pipe.
	s.mu.Lock()
	s.turn.activeTurnID = "turn-full-pipe"
	s.mu.Unlock()
	s.trackPendingApprovalScoped(77, provider.EventApprovalResolved, s.rootThreadID())
	intCtx, cancelInt := context.WithCancel(ctx)
	intDone := make(chan error, 1)
	go func() {
		intDone <- s.Interrupt(intCtx)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelInt()

	select {
	case <-intDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Codex Session.Interrupt() hung draining pending approval on full stdin pipe")
	}

	// Track another pending approval and exercise actual Session.Close() on a full pipe.
	s.trackPendingApprovalScoped(78, provider.EventApprovalResolved, s.rootThreadID())
	s.closeTimeoutOverride = 100 * time.Millisecond
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Codex Session.Close() hung draining pending approval on full stdin pipe")
	}
}

// A pooled session whose process is gone, or condemned by an aborted stdin
// write, closes without error before the connection's read loop has seen the
// exit: that process's threads need no unsubscribe. The condemned process is
// killed.
func TestCodexCloseReportsNoErrorForAGoneOrCondemnedProcess(t *testing.T) {
	t.Parallel()
	for name, condemn := range map[string]func(*testing.T, context.Context, *provider.Process){
		"a stdin write was aborted partway": func(t *testing.T, ctx context.Context, proc *provider.Process) {
			// A line larger than the pipe buffer is cut off by its deadline.
			writeCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			if err := proc.WriteLineCtx(writeCtx, bytes.Repeat([]byte("a"), 1<<20)); !errors.Is(err, provider.ErrStdinWriteAborted) {
				t.Fatalf("WriteLineCtx of a line larger than the pipe = %v; want ErrStdinWriteAborted", err)
			}
		},
		"the process exited": func(_ *testing.T, _ context.Context, proc *provider.Process) {
			_ = proc.Kill()
			<-proc.Done()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			proc, err := provider.Spawn(ctx, provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
				Binary: "sh",
				Args:   []string{"-c", "sleep 60"},
			})
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			defer func() { _ = proc.Kill() }()
			// No read loop runs, so the connection never reads as closed.
			conn := &Conn{
				proc:          proc,
				pending:       make(map[int64]chan json.RawMessage),
				done:          make(chan struct{}),
				loaded:        make(map[string]struct{}),
				closedWaiters: make(map[string][]chan struct{}),
			}
			rootID := "codex-gone-process"
			s := conn.newSession(ctx, "ao-codex-gone-process", Config{ResumeThreadID: rootID}, func(provider.ProviderEvent) {}, false, nil, nil)
			s.codexThreadID.Store(&rootID)
			s.closeTimeoutOverride = 100 * time.Millisecond
			condemn(t, ctx, proc)
			if err := s.Close(); err != nil {
				t.Fatalf("Close() = %v; want nil", err)
			}
			select {
			case <-proc.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the condemned process is still running after Close()")
			}
		})
	}
}

// delayedExitTransport gates StderrTail after stdout EOF so tests deterministically
// hold readLoop after c.pending closes and before c.done closes (no 100ms timeout race).
type delayedExitTransport struct {
	*linePipe
	eofOnce         sync.Once
	eofCh           chan struct{}
	exitCh          chan struct{}
	teardownRelease chan struct{}
}

func (d *delayedExitTransport) ReadLine() ([]byte, error) {
	select {
	case <-d.eofCh:
		return nil, io.EOF
	default:
	}
	done := make(chan struct{})
	var line []byte
	var err error
	go func() {
		line, err = d.linePipe.ReadLine()
		close(done)
	}()
	select {
	case <-done:
		return line, err
	case <-d.eofCh:
		return nil, io.EOF
	}
}

func (d *delayedExitTransport) Done() <-chan struct{} { return d.exitCh }
func (d *delayedExitTransport) StderrTail() string {
	<-d.teardownRelease
	return ""
}
func (d *delayedExitTransport) closeStdout() { d.eofOnce.Do(func() { close(d.eofCh) }) }
func (d *delayedExitTransport) Close() error {
	d.closeStdout()
	return d.linePipe.Close()
}

// TestCloseSharedSuppressesUnsubscribeErrorDuringExitWait reproduces the crash
// window where Conn.readLoop closes pending RPC channels before teardown
// finishes and closes Conn.Done(). Session.Close() must treat the connection as
// closed instead of returning a spurious unsubscribe error.
func TestCloseSharedSuppressesUnsubscribeErrorDuringExitWait(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-close-exit-wait"

	unsubSent := make(chan struct{}, 1)
	var pipe *linePipe
	pipe = newLinePipe(func(data []byte) {
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(data, &req) != nil || req.ID == 0 {
			return
		}
		switch req.Method {
		case "thread/backgroundTerminals/clean":
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			pipe.enqueue(resp)
		case "thread/unsubscribe":
			select {
			case unsubSent <- struct{}{}:
			default:
			}
		}
	})
	exitCh := make(chan struct{})
	close(exitCh) // WaitProcessExitErr returns immediately and blocks inside StderrTail().
	teardownRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseTeardown := func() { releaseOnce.Do(func() { close(teardownRelease) }) }
	transport := &delayedExitTransport{
		linePipe:        pipe,
		eofCh:           make(chan struct{}),
		exitCh:          exitCh,
		teardownRelease: teardownRelease,
	}
	conn := newConnWithProcess(transport, context.Background(), nil, "codex")
	go conn.readLoop()
	t.Cleanup(func() {
		releaseTeardown()
		_ = conn.Close()
	})

	s := conn.newSession(context.Background(), testThread, Config{ResumeThreadID: providerThreadID}, func(provider.ProviderEvent) {}, false, nil, nil)
	fresh := conn.registerSession(s, providerThreadID)
	conn.bindSessionRoot(s, fresh)

	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- s.Close()
	}()

	select {
	case <-unsubSent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for thread/unsubscribe")
	}

	// End stdout while teardownRelease holds readLoop inside StderrTail(),
	// guaranteeing c.pending closes while conn.Done() stays open.
	transport.closeStdout()

	select {
	case err := <-closeErrCh:
		if err != nil {
			t.Fatalf("Session.Close() error = %v, want nil when shared conn dies during unsubscribe", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Session.Close() timed out after shared conn stdout closed")
	}
	// Prove we deterministically exercised the window before conn.Done() closed.
	select {
	case <-conn.Done():
		t.Fatal("conn.Done() closed before teardown gate was released")
	default:
	}
	releaseTeardown()
	select {
	case <-conn.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("conn.Done() did not close after releasing teardown gate")
	}
}
