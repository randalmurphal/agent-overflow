//go:build !windows

package provider

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/procutil/procutiltest"
)

// testLifetime is the lifetime this package's tests give a launch that is
// not about lifetimes.
var testLifetime = Watched(procutiltest.Reaper())

// A launch's group is watched before Spawn returns, so a backend that dies at
// any point after the fork leaves the reaper holding it, and released once by
// the time the process is known to be gone, whether it was closed or exited on
// its own. Both lifetimes are watched.
func TestALaunchIsWatchedFromItsStartUntilItExits(t *testing.T) {
	for _, lifetime := range []struct {
		name string
		make func(procutil.Reaper) Lifetime
	}{{"watched", Watched}, {"bounded", Bounded}} {
		for _, c := range []struct {
			name   string
			binary string
			end    func(*Process)
		}{
			{"closed", "cat", func(p *Process) { _ = p.Close() }},
			{"exited on its own", "true", func(p *Process) { <-p.Done() }},
		} {
			t.Run(lifetime.name+" "+c.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				reaper := &procutiltest.Recorder{}
				p, err := Spawn(ctx, lifetime.make(reaper), SpawnConfig{Binary: c.binary})
				if err != nil {
					t.Fatal(err)
				}
				pid := p.PID()
				if watched, _ := reaper.Calls(); !slices.Equal(watched, []int{pid}) {
					t.Fatalf("watched %v when Spawn returned, want [%d]", watched, pid)
				}
				c.end(p)
				watched, released := reaper.Calls()
				if !slices.Equal(watched, []int{pid}) || !slices.Equal(released, []int{pid}) {
					t.Fatalf("watched %v released %v once the process was gone, want [%d] each", watched, released, pid)
				}
			})
		}
	}
}

// A launch that does not say what ends it with the backend, or a bounded one
// with no deadline, is refused before anything starts.
func TestALaunchWithoutALifetimeStartsNothing(t *testing.T) {
	for _, c := range []struct {
		name     string
		lifetime Lifetime
		want     error
	}{
		{"no lifetime", Lifetime{}, ErrNoLifetime},
		{"watched by no reaper", Watched(nil), ErrNoLifetime},
		{"bounded by no reaper", Bounded(nil), ErrNoLifetime},
		{"bounded with no deadline", Bounded(&procutiltest.Recorder{}), ErrUnbounded},
	} {
		t.Run(c.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "started")
			p, err := Spawn(context.Background(), c.lifetime, SpawnConfig{Binary: "sh", Args: []string{"-c", "touch " + marker}})
			if err == nil {
				_ = p.Kill()
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("Spawn = %v, want %v", err, c.want)
			}
			time.Sleep(50 * time.Millisecond)
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("the refused launch ran")
			}
		})
	}
}

// spawnLeavingAChild starts a leader that starts child in the background,
// prints its pid and exits, and returns the child's pid. The child is killed
// at cleanup if the test leaves it running.
func spawnLeavingAChild(t *testing.T, lifetime Lifetime, child string) (*Process, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	p, err := Spawn(ctx, lifetime, SpawnConfig{Binary: "sh", Args: []string{"-c", child + " & echo $!; exit 0"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill() })
	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	pid, err := strconv.Atoi(string(line))
	if err != nil {
		t.Fatalf("child pid %q: %v", line, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return p, pid
}

func requireGone(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child %d still exists once the launch was done (kill 0: %v)", pid, err)
	}
}

// The leader's exit is not its group's: what it left running is ended, and
// the group is released only once it is empty, before Done closes. Both
// lifetimes.
func TestALaunchsLeftoversEndBeforeItsGroupIsReleased(t *testing.T) {
	for _, lifetime := range []struct {
		name string
		make func(procutil.Reaper) Lifetime
	}{{"watched", Watched}, {"bounded", Bounded}} {
		t.Run(lifetime.name, func(t *testing.T) {
			reaper := &procutiltest.Recorder{}
			p, child := spawnLeavingAChild(t, lifetime.make(reaper), "sleep 120")
			<-p.Done()
			requireGone(t, child)
			if _, released := reaper.Calls(); !slices.Equal(released, []int{p.PID()}) {
				t.Fatalf("released %v, want [%d]", released, p.PID())
			}
			if err := p.Close(); err != nil {
				t.Fatalf("Close = %v, want nil", err)
			}
		})
	}
}

// A leftover that ignores SIGTERM is killed after killGrace, and Close
// returns only once it is gone.
func TestCloseAfterTheLeaderExitsReturnsOnceALeftoverIgnoringTermIsKilled(t *testing.T) {
	shortenGraces(t, 100*time.Millisecond, 200*time.Millisecond)
	reaper := &procutiltest.Recorder{}
	// The leader ignores SIGTERM before it forks, so the child ignores it
	// from its first instruction: a trap set in the child could lose the race
	// with the signal.
	p, child := spawnLeavingAChild(t, Watched(reaper), `trap "" TERM; sleep 120`)
	start := time.Now()
	if err := p.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	requireGone(t, child)
	if elapsed := time.Since(start); elapsed < killGrace {
		t.Fatalf("Close returned after %v, want the leftover given killGrace before SIGKILL", elapsed)
	}
	if _, released := reaper.Calls(); !slices.Equal(released, []int{p.PID()}) {
		t.Fatalf("released %v, want [%d]", released, p.PID())
	}
}

// A leftover that cannot be ended keeps its group watched, for the reaper to
// end with the backend, and Close and Kill report it.
func TestALeftoverThatCannotBeEndedKeepsItsGroupWatched(t *testing.T) {
	prev := stopLeftovers
	stopLeftovers = func(*exec.Cmd, time.Duration) error { return procutil.ErrGroupSurvived }
	t.Cleanup(func() { stopLeftovers = prev })
	reaper := &procutiltest.Recorder{}
	p, _ := spawnLeavingAChild(t, Watched(reaper), "sleep 120")
	if err := p.Close(); !errors.Is(err, procutil.ErrGroupSurvived) {
		t.Fatalf("Close = %v, want ErrGroupSurvived", err)
	}
	if err := p.Kill(); !errors.Is(err, procutil.ErrGroupSurvived) {
		t.Fatalf("Kill = %v, want ErrGroupSurvived", err)
	}
	if _, released := reaper.Calls(); len(released) != 0 {
		t.Fatalf("released %v, want the group still watched", released)
	}
}

// A graceful cancel stops the whole group, so a helper that ignores SIGTERM
// is gone once the cancelled launch's Close returns, and the group is
// released then.
func TestGracefulCancelEndsAChildThatIgnoresTerm(t *testing.T) {
	shortenGraces(t, shutdownGrace, 200*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reaper := &procutiltest.Recorder{}
	p, err := Spawn(ctx, Watched(reaper), SpawnConfig{
		Binary: "sh", Args: []string{"-c", `sh -c 'trap "" TERM; echo $$; exec sleep 120' & exec sleep 120`},
		GracefulCancel: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill() })
	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	child, err := strconv.Atoi(string(line))
	if err != nil {
		t.Fatalf("child pid %q: %v", line, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	cancel()
	if err := p.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	requireGone(t, child)
	if _, released := reaper.Calls(); !slices.Equal(released, []int{p.PID()}) {
		t.Fatalf("released %v, want [%d]", released, p.PID())
	}
}

// A descendant that escaped the leader's process group (setsid) and kept stdout
// open cannot be killed by group signals. Once Close or Kill sees <-p.done,
// force-closing stdoutFile must unblock ReadLine with io.EOF promptly so
// Session.Close never hangs.
func TestCloseAndKillUnblockReadLineWhenEscapedGrandchildHoldsStdout(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	for _, tc := range []struct {
		name string
		stop func(*Process) error
	}{
		{"Close", func(p *Process) error { return p.Close() }},
		{"Kill", func(p *Process) error { return p.Kill() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			script := `import subprocess, sys
g = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"], start_new_session=True, close_fds=False)
print(g.pid, flush=True)
sys.stdin.read()
`
			p, err := Spawn(ctx, Watched(procutiltest.Reaper()), SpawnConfig{
				Binary: python,
				Args:   []string{"-c", script},
			})
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}

			pidLine, err := p.ReadLine()
			if err != nil {
				_ = p.Kill()
				t.Fatalf("read grandchild pid: %v", err)
			}
			grandchildPID, err := strconv.Atoi(string(pidLine))
			if err != nil {
				_ = p.Kill()
				t.Fatalf("parse grandchild pid %q: %v", pidLine, err)
			}
			t.Cleanup(func() {
				_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			})

			readErrCh := make(chan error, 1)
			go func() {
				_, readErr := p.ReadLine()
				readErrCh <- readErr
			}()

			// Verify ReadLine is genuinely blocked while the leader and escaped
			// grandchild hold stdout open.
			select {
			case err := <-readErrCh:
				t.Fatalf("ReadLine returned before %s: %v", tc.name, err)
			case <-time.After(60 * time.Millisecond):
			}

			stopDone := make(chan error, 1)
			go func() {
				stopDone <- tc.stop(p)
			}()

			select {
			case err := <-stopDone:
				if tc.name == "Close" && err != nil {
					t.Fatalf("Close() error = %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s hung waiting on escaped grandchild", tc.name)
			}

			select {
			case err := <-readErrCh:
				if err != io.EOF {
					t.Fatalf("ReadLine after %s = %v, want io.EOF", tc.name, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("ReadLine stayed blocked after %s returned", tc.name)
			}
		})
	}
}

// A fast process that writes several lines and exits before ReadLine is called
// must still yield every buffered line before io.EOF: normal exit never closes
// stdoutFile out from under unread pipe bytes.
func TestFastExitPreservesBufferedStdoutLines(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	p, err := Spawn(ctx, Watched(procutiltest.Reaper()), SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "printf 'one\\ntwo\\nthree\\nfour\\nfive\\n'"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Wait for the process to exit completely BEFORE reading any line.
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("fast process did not exit")
	}

	want := []string{"one", "two", "three", "four", "five"}
	var got []string
	for {
		line, err := p.ReadLine()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("ReadLine: %v", err)
		}
		got = append(got, string(line))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("lines after fast exit = %v, want %v", got, want)
	}
}

// When a child writes two frames and exits cleanly (e.g. Claude emitting a
// final session_writes_lost frame on stdin EOF), Close() must never close
// stdoutFile out from under unread kernel-buffered bytes — neither when the
// reader is paused after frame 1, nor when the reader has not called ReadLine yet.
func TestClosePreservesBufferedFramesWhenReaderPausedOrUnstarted(t *testing.T) {
	t.Run("paused after frame 1", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		// Write frame-1 immediately, then write frame-2 on stdin EOF and exit.
		p, err := Spawn(ctx, Watched(procutiltest.Reaper()), SpawnConfig{
			Binary: "sh",
			Args:   []string{"-c", "printf 'frame-1\\n'; cat >/dev/null; printf 'frame-2\\n'"},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}

		first, err := p.ReadLine()
		if err != nil || string(first) != "frame-1" {
			_ = p.Kill()
			t.Fatalf("first ReadLine = (%q, %v), want (frame-1, nil)", first, err)
		}

		// Close while the reader is paused after frame 1; the child writes
		// frame-2 on stdin EOF and exits. Pause briefly before reading frame-2
		// to prove Close did not discard it.
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		time.Sleep(150 * time.Millisecond)

		second, err := p.ReadLine()
		if err != nil || string(second) != "frame-2" {
			t.Fatalf("second ReadLine after Close = (%q, %v), want (frame-2, nil)", second, err)
		}
		if _, err := p.ReadLine(); err != io.EOF {
			t.Fatalf("final ReadLine = %v, want io.EOF", err)
		}
	})

	t.Run("reader unstarted before Close", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		p, err := Spawn(ctx, Watched(procutiltest.Reaper()), SpawnConfig{
			Binary: "sh",
			Args:   []string{"-c", "cat >/dev/null; printf 'frame-1\\nframe-2\\n'"},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}

		// Close before ReadLine has ever been called (readStarted == false).
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		var got []string
		for {
			line, err := p.ReadLine()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("ReadLine: %v", err)
			}
			got = append(got, string(line))
		}
		want := []string{"frame-1", "frame-2"}
		if !slices.Equal(got, want) {
			t.Fatalf("lines read after unstarted Close = %v, want %v", got, want)
		}
	})
}

// Even when an escaped setsid grandchild still holds stdout open after the
// leader exits, Close() called before ReadLine() must NOT discard unread frames
// already buffered by the leader: ReadLine delivers the buffered leader frame
// and then promptly returns io.EOF while the grandchild is still alive.
func TestClosePreservesLeaderFrameWithEscapedGrandchild(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Spawn a detached setsid grandchild holding stdout open, write the
	// grandchild pid and a leader frame to stdout, then exit immediately.
	script := `
import os, subprocess, sys
child = subprocess.Popen(
    [sys.executable, "-c", "import time; time.sleep(60)"],
    stdin=subprocess.DEVNULL,
    stdout=sys.stdout,
    stderr=subprocess.DEVNULL,
    start_new_session=True,
    close_fds=False,
)
sys.stdout.write(f"{child.pid}\nleader-frame\n")
sys.stdout.flush()
`
	p, err := Spawn(ctx, Watched(procutiltest.Reaper()), SpawnConfig{
		Binary: python,
		Args:   []string{"-c", script},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	// Wait for the leader to exit completely, then call Close() BEFORE ReadLine().
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		_ = p.Kill()
		t.Fatal("leader did not exit")
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	pidLine, err := p.ReadLine()
	if err != nil {
		t.Fatalf("ReadLine(pid) after Close = %v, want grandchild pid line", err)
	}
	grandchildPID, err := strconv.Atoi(string(pidLine))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", pidLine, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	})

	// Confirm the escaped grandchild is still alive holding stdout open.
	if err := syscall.Kill(grandchildPID, 0); err != nil {
		t.Fatalf("expected escaped grandchild %d to still be alive: %v", grandchildPID, err)
	}

	frameLine, err := p.ReadLine()
	if err != nil || string(frameLine) != "leader-frame" {
		t.Fatalf("ReadLine(frame) after Close = (%q, %v), want (leader-frame, nil)", frameLine, err)
	}

	// Next ReadLine must return io.EOF promptly even though grandchild holds stdout open.
	eofCh := make(chan error, 1)
	go func() {
		_, readErr := p.ReadLine()
		eofCh <- readErr
	}()
	select {
	case err := <-eofCh:
		if err != io.EOF {
			t.Fatalf("final ReadLine = %v, want io.EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadLine hung on escaped grandchild after draining leader frame")
	}
}

// When a leader spawns an escaped setsid grandchild holding stdout open, writes
// its final frame, and exits naturally WITHOUT Close() or Kill() ever being
// called, the Wait goroutine arms escaped-writer draining so ReadLine delivers
// the leader's last frame and then promptly returns io.EOF while the grandchild
// is still alive.
func TestNaturalLeaderExitDeliversLastFrameAndEOFWithEscapedGrandchild(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	script := `
import subprocess, sys
child = subprocess.Popen(
    [sys.executable, "-c", "import time; time.sleep(60)"],
    stdin=subprocess.DEVNULL,
    stdout=sys.stdout,
    stderr=subprocess.DEVNULL,
    start_new_session=True,
    close_fds=False,
)
sys.stdout.write(f"{child.pid}\nleader-last-frame\n")
sys.stdout.flush()
`
	p, err := Spawn(ctx, Watched(procutiltest.Reaper()), SpawnConfig{
		Binary: python,
		Args:   []string{"-c", script},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	// Wait for the leader to exit naturally — deliberately do NOT call Close or Kill.
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		_ = p.Kill()
		t.Fatal("leader did not exit")
	}

	pidLine, err := p.ReadLine()
	if err != nil {
		t.Fatalf("ReadLine(pid) = %v, want grandchild pid", err)
	}
	grandchildPID, err := strconv.Atoi(string(pidLine))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", pidLine, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	})
	if err := syscall.Kill(grandchildPID, 0); err != nil {
		t.Fatalf("expected escaped grandchild %d to still be alive: %v", grandchildPID, err)
	}

	frameLine, err := p.ReadLine()
	if err != nil || string(frameLine) != "leader-last-frame" {
		t.Fatalf("ReadLine(frame) = (%q, %v), want (leader-last-frame, nil)", frameLine, err)
	}

	eofCh := make(chan error, 1)
	go func() {
		_, readErr := p.ReadLine()
		eofCh <- readErr
	}()
	select {
	case err := <-eofCh:
		if err != io.EOF {
			t.Fatalf("final ReadLine after natural exit = %v, want io.EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadLine hung on escaped grandchild after natural leader exit")
	}
}
