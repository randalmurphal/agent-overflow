//go:build !windows

package terminal

import (
	"errors"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
)

func TestManagerOpenRequiresThreadAndCwd(t *testing.T) {
	m := NewManager(nil, nil)
	if _, err := m.Open("", SessionOptions{Reaper: procutiltest.Reaper(), Cwd: t.TempDir()}); err == nil {
		t.Error("expected error for empty thread ID")
	}
	if _, err := m.Open("thread", SessionOptions{Reaper: procutiltest.Reaper()}); err == nil {
		t.Error("expected error for empty cwd")
	}
}

func TestManagerOpenAndOutput(t *testing.T) {
	var mu sync.Mutex
	var seen strings.Builder
	exitCh := make(chan ExitStatus, 1)

	onOutput := func(threadID, terminalID string, seq uint64, data []byte) {
		mu.Lock()
		seen.Write(data)
		mu.Unlock()
	}
	onExit := func(threadID, terminalID string, status ExitStatus) {
		exitCh <- status
	}

	m := NewManager(onOutput, onExit)
	summary, err := m.Open("thread-x", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		Args:   []string{"-c", "printf marker; exit 0"},
		Cwd:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if summary.TerminalID == "" {
		t.Fatal("expected a terminal ID")
	}

	select {
	case <-exitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("exit callback did not fire")
	}

	mu.Lock()
	got := seen.String()
	mu.Unlock()
	if !strings.Contains(got, "marker") {
		t.Fatalf("did not observe marker output, got %q", got)
	}

	// Manager must have cleaned up the session on exit.
	list := m.List("thread-x")
	if len(list) != 0 {
		t.Fatalf("expected list to be empty after exit, got %d", len(list))
	}
}

// A shell can exit before Open registers it. Its exit callback has then
// already run and deleted nothing, so registering it would list a dead
// terminal forever.
func TestManagerDoesNotListAShellThatExitedBeforeRegistration(t *testing.T) {
	exited := make(chan struct{})
	m := NewManager(nil, func(string, string, ExitStatus) { close(exited) })
	terminalID := "early-exit"
	sess, err := newSession(terminalID, "thread-early", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		Args:   []string{"-c", "exit 0"},
		Cwd:    t.TempDir(),
	}, m.sessionOutputCB("thread-early"), m.sessionExitCB("thread-early", terminalID))
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("exit callback did not fire")
	}

	m.register(sess)

	if list := m.List("thread-early"); len(list) != 0 {
		t.Fatalf("a terminal whose shell had exited is listed: %+v", list)
	}
}

func TestManagerWriteResizeRoundTrip(t *testing.T) {
	m := NewManager(nil, nil)
	summary, err := m.Open("thread-w", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		Args:   []string{"-c", "cat"},
		Cwd:    t.TempDir(),
		Rows:   24,
		Cols:   80,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.Close(summary.TerminalID) })

	if err := m.Write(summary.TerminalID, []byte("ping\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := m.Resize(summary.TerminalID, 30, 120); err != nil {
		t.Fatalf("Resize: %v", err)
	}

	// List must now reflect the new size.
	list := m.List("thread-w")
	if len(list) != 1 {
		t.Fatalf("expected 1 session, got %d", len(list))
	}
	if list[0].Rows != 30 || list[0].Cols != 120 {
		t.Errorf("size after resize: %dx%d", list[0].Rows, list[0].Cols)
	}
}

func TestManagerReplayReturnsBuffer(t *testing.T) {
	m := NewManager(nil, nil)
	summary, err := m.Open("thread-r", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		// The shell stays up until cleanup: an exited session is no longer
		// listed, so a short-lived one would race the polling below.
		Args: []string{"-c", "printf hello; sleep 30"},
		Cwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.Close(summary.TerminalID) })

	// Wait a bit for output to accumulate.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		replay, err := m.Replay(summary.TerminalID)
		if err == nil && strings.Contains(string(replay), "hello") {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("replay did not contain expected content within timeout")
}

func TestManagerCloseRemovesSession(t *testing.T) {
	m := NewManager(nil, nil)
	summary, err := m.Open("thread-c", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		Args:   []string{"-c", "sleep 10"},
		Cwd:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := m.Close(summary.TerminalID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if list := m.List("thread-c"); len(list) != 0 {
		t.Fatalf("expected no sessions after close, got %d", len(list))
	}
	// Second close is a no-op.
	if err := m.Close(summary.TerminalID); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestManagerCloseMissingIsNoError(t *testing.T) {
	m := NewManager(nil, nil)
	if err := m.Close("does-not-exist"); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestManagerMissingTerminalErrors(t *testing.T) {
	m := NewManager(nil, nil)
	if err := m.Write("x", []byte("hi")); !errors.Is(err, ErrTerminalNotFound) {
		t.Fatalf("Write: expected ErrTerminalNotFound, got %v", err)
	}
	if err := m.Resize("x", 1, 1); !errors.Is(err, ErrTerminalNotFound) {
		t.Fatalf("Resize: expected ErrTerminalNotFound, got %v", err)
	}
	if err := m.Refresh("x"); !errors.Is(err, ErrTerminalNotFound) {
		t.Fatalf("Refresh: expected ErrTerminalNotFound, got %v", err)
	}
	if _, err := m.Replay("x"); !errors.Is(err, ErrTerminalNotFound) {
		t.Fatalf("Replay: expected ErrTerminalNotFound, got %v", err)
	}
}

func TestManagerMoveThreadRekeysLiveSessions(t *testing.T) {
	outputs := make(chan string, 8)
	m := NewManager(
		func(threadID, terminalID string, seq uint64, data []byte) {
			outputs <- threadID + ":" + string(data)
		},
		nil,
	)
	summary, err := m.Open("draft:thread", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		Args:   []string{"-c", "cat"},
		Cwd:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.Close(summary.TerminalID) })

	moved, err := m.MoveThread("draft:thread", "thread-real")
	if err != nil {
		t.Fatalf("MoveThread: %v", err)
	}
	if len(moved) != 1 {
		t.Fatalf("moved summaries = %d, want 1", len(moved))
	}
	if moved[0].ThreadID != "thread-real" {
		t.Fatalf("moved ThreadID = %q, want thread-real", moved[0].ThreadID)
	}
	if len(m.List("draft:thread")) != 0 {
		t.Fatalf("old thread key should have no sessions after move")
	}
	if list := m.List("thread-real"); len(list) != 1 || list[0].TerminalID != summary.TerminalID {
		t.Fatalf("new thread key list = %+v, want moved terminal", list)
	}

	if err := m.Write(summary.TerminalID, []byte("after-move\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case output := <-outputs:
			if strings.Contains(output, "after-move") {
				if !strings.HasPrefix(output, "thread-real:") {
					t.Fatalf("output emitted under old key: %q", output)
				}
				return
			}
		case <-deadline:
			t.Fatal("did not observe output after terminal move")
		}
	}
}

func TestManagerShutdownClosesEverything(t *testing.T) {
	m := NewManager(nil, nil)
	for _, thread := range []string{"a", "b"} {
		if _, err := m.Open(thread, SessionOptions{
			Reaper: procutiltest.Reaper(),
			Shell:  "/bin/sh",
			Args:   []string{"-c", "sleep 10"},
			Cwd:    t.TempDir(),
		}); err != nil {
			t.Fatalf("Open %s: %v", thread, err)
		}
	}
	if err := m.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if len(m.List("a")) != 0 || len(m.List("b")) != 0 {
		t.Fatalf("expected no sessions after shutdown")
	}
}

// TestManagerRefreshSerializesWithConcurrentResize is the regression guard for
// the Refresh-vs-Resize lost-update race. Refresh shrinks the PTY by one row,
// pauses ~40ms, then restores the size it snapshotted. If a Resize lands inside
// that pause without serialization, Refresh's restore overwrites the new size
// with the stale one — the PTY ends mis-sized against the xterm grid, recreating
// the exact desync the refresh feature exists to clear.
//
// The shell reports `stty size` after each WINCH (winchSizeReporter). We start
// a Refresh, hold it inside its pause, then Resize to 30x120. With resizeMu the
// Resize blocks until Refresh's restore completes, so the PTY settles at the
// resized 30x120. Without it, the Resize lands inside the pause, the restore
// lands last and rolls the child back to 24x80, which fails the settle
// assertion.
func TestManagerRefreshSerializesWithConcurrentResize(t *testing.T) {
	var mu sync.Mutex
	var buf strings.Builder
	captured := func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	onOutput := func(threadID, terminalID string, seq uint64, data []byte) {
		mu.Lock()
		buf.Write(data)
		mu.Unlock()
	}

	m := NewManager(onOutput, nil)
	summary, err := m.Open("thread-refresh-race", SessionOptions{
		Reaper: procutiltest.Reaper(),
		Shell:  "/bin/sh",
		Args:   []string{"-c", winchSizeReporter()},
		Cwd:    t.TempDir(),
		Rows:   24,
		Cols:   80,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := summary.TerminalID
	t.Cleanup(func() { _ = m.Close(id) })

	// Wait for the trap to be installed before nudging (same startup-race guard
	// as TestProcessRefreshNudgesAndRestores).
	waitForOutput(t, captured, "READY", 3*time.Second)

	sess, err := m.get(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	pausing := make(chan struct{})
	resized := make(chan struct{})
	sess.proc.pauseNudge = func(time.Duration) {
		close(pausing)
		// An unserialized Resize completes inside the pause. A serialized
		// one waits for this Refresh, so the timeout ends the pause.
		select {
		case <-resized:
		case <-time.After(200 * time.Millisecond):
		}
	}
	done := make(chan error, 1)
	go func() { done <- m.Refresh(id) }()

	// Refresh has snapshotted the pre-resize size (24) and is inside its
	// pause: a Resize issued now lands in the shrink to restore window.
	select {
	case <-pausing:
	case <-time.After(3 * time.Second):
		t.Fatal("Refresh did not reach its pause")
	}
	if err := m.Resize(id, 30, 120); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	close(resized)
	if err := <-done; err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// The PTY must settle at the resized size, not roll back to the snapshot.
	mustSettleAtSize(t, captured, "30 120", 2*time.Second)

	list := m.List("thread-refresh-race")
	if len(list) != 1 {
		t.Fatalf("expected 1 session, got %d", len(list))
	}
	if list[0].Rows != 30 || list[0].Cols != 120 {
		t.Errorf("cached size after resize: %dx%d, want 30x120", list[0].Rows, list[0].Cols)
	}
}

// waitForOutput polls the captured PTY output until it contains needle.
func waitForOutput(t *testing.T, captured func() string, needle string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(captured(), needle) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("did not observe %q within %v; got %q", needle, timeout, captured())
}

// mustSettleAtSize waits until the last `stty size` line the child reported is
// target and stays there. The confirm re-check guards against the lost-update
// bug's transient: without serialization the resized size appears briefly before
// Refresh's restore rolls it back, so a single check could pass spuriously.
func mustSettleAtSize(t *testing.T, captured func() string, target string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if lastSizeLine(captured()) == target {
			time.Sleep(100 * time.Millisecond)
			if lastSizeLine(captured()) == target {
				return
			}
			continue
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("PTY did not settle at %q; last size line = %q\nfull output: %q",
		target, lastSizeLine(captured()), captured())
}

// lastSizeLine returns the last "<rows> <cols>" line in s (a child `stty size`
// report), or "" if none. PTY output terminates lines with \r\n.
func lastSizeLine(s string) string {
	last := ""
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimRight(raw, "\r")
		if isSizeLine(line) {
			last = line
		}
	}
	return last
}

// isSizeLine reports whether line is exactly two space-separated integer fields.
func isSizeLine(line string) bool {
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return false
	}
	for _, f := range fields {
		for _, r := range f {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// CloseMatching reaches every thread's sessions the predicate accepts, and
// only those, and each close reports its exit.
func TestManagerCloseMatchingClosesAcrossThreads(t *testing.T) {
	exits := make(chan string, 8)
	m := NewManager(nil, func(threadID, terminalID string, status ExitStatus) { exits <- terminalID })
	gone := t.TempDir()
	kept := t.TempDir()
	open := func(thread, cwd string) SessionSummary {
		t.Helper()
		summary, err := m.Open(thread, SessionOptions{Reaper: procutiltest.Reaper(), Shell: "/bin/sh", Args: []string{"-c", "sleep 10"}, Cwd: cwd})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return summary
	}
	a := open("thread-a", gone)
	b := open("draft:b", gone)
	keep := open("thread-a", kept)
	t.Cleanup(func() { _ = m.Shutdown() })

	inGone := func(summary SessionSummary) bool { return summary.Cwd == gone }
	if got := m.Matching(inGone); len(got) != 2 {
		t.Fatalf("Matching = %d sessions, want 2", len(got))
	}
	closed, err := m.CloseMatching(inGone)
	if err != nil {
		t.Fatalf("CloseMatching: %v", err)
	}
	ids := map[string]bool{}
	for _, summary := range closed {
		ids[summary.TerminalID] = true
	}
	if len(closed) != 2 || !ids[a.TerminalID] || !ids[b.TerminalID] {
		t.Fatalf("closed = %+v, want %s and %s", closed, a.TerminalID, b.TerminalID)
	}
	if got := m.List("thread-a"); len(got) != 1 || got[0].TerminalID != keep.TerminalID {
		t.Fatalf("thread-a sessions = %+v, want only %s", got, keep.TerminalID)
	}
	if got := m.List("draft:b"); len(got) != 0 {
		t.Fatalf("draft:b sessions = %+v, want none", got)
	}
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case id := <-exits:
			seen[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("exit callbacks = %v, want both closed sessions", seen)
		}
	}
	if !seen[a.TerminalID] || !seen[b.TerminalID] {
		t.Fatalf("exit callbacks = %v, want %s and %s", seen, a.TerminalID, b.TerminalID)
	}
}

// openStubbornShells opens n sessions on thread "a" whose shells ignore
// SIGTERM, so each close waits out the whole killGrace.
func openStubbornShells(t *testing.T, m *Manager, n int) []SessionSummary {
	t.Helper()
	summaries := make([]SessionSummary, 0, n)
	for range n {
		summary, err := m.Open("a", SessionOptions{
			Reaper: procutiltest.Reaper(),
			Shell:  "/bin/sh",
			Args:   []string{"-c", "trap '' TERM; exec sleep 60"},
			Cwd:    t.TempDir(),
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

// Every way of closing several sessions closes them at once: n shells that
// ignore SIGTERM end within one killGrace of each other, not n of them,
// which closing one by one could not do in under n*killGrace.
func TestManagerClosesSessionsTogether(t *testing.T) {
	t.Parallel()
	const n = 4
	closers := map[string]func(m *Manager) error{
		"CloseMatching": func(m *Manager) error {
			_, err := m.CloseMatching(func(SessionSummary) bool { return true })
			return err
		},
		"CloseThread": func(m *Manager) error { return m.CloseThread("a") },
		"Shutdown":    func(m *Manager) error { return m.Shutdown() },
	}
	for name, closeAll := range closers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := NewManager(nil, nil)
			openStubbornShells(t, m, n)
			start := time.Now()
			if err := closeAll(m); err != nil {
				t.Fatalf("close: %v", err)
			}
			if elapsed := time.Since(start); elapsed >= n*killGrace {
				t.Fatalf("closing %d stubborn shells took %v, want under %v", n, elapsed, n*killGrace)
			}
			if len(m.List("a")) != 0 {
				t.Fatal("sessions remain after the close")
			}
		})
	}
}

// TakeMatching removes the batch from every read before anything is
// signaled, and the batch's Close ends what it took and nothing else.
func TestManagerTakeMatchingClosesOnlyOnClose(t *testing.T) {
	t.Parallel()
	m := NewManager(nil, nil)
	t.Cleanup(func() { _ = m.Shutdown() })
	taken := openStubbornShells(t, m, 2)
	kept, err := m.Open("b", SessionOptions{
		Reaper: procutiltest.Reaper(), Shell: "/bin/sh", Args: []string{"-c", "sleep 60"}, Cwd: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	batch := m.TakeMatching(func(s SessionSummary) bool { return s.ThreadID == "a" })
	if got := m.Matching(func(SessionSummary) bool { return true }); len(got) != 1 || got[0].TerminalID != kept.TerminalID {
		t.Fatalf("after the take the manager lists %+v, want only %s", got, kept.TerminalID)
	}
	for _, s := range taken {
		if err := syscall.Kill(s.PID, 0); err != nil {
			t.Fatalf("shell %d ended before Close: %v", s.PID, err)
		}
	}
	closed, err := batch.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(closed) != len(taken) {
		t.Fatalf("closed %d sessions, want %d", len(closed), len(taken))
	}
	for _, s := range taken {
		if err := syscall.Kill(s.PID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("shell %d still exists after Close: %v", s.PID, err)
		}
	}
	if err := syscall.Kill(kept.PID, 0); err != nil {
		t.Fatalf("the session outside the batch ended: %v", err)
	}
}
