//go:build !windows

package browser

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

// A launcher that exits at once and leaves the program it started holding
// its output (xdg-open leaving a file manager) is a finished reveal: it
// returns without waiting for that program, and leaves it running.
func TestRunRevealCommandReturnsWhenALauncherLeavesItsOutputHeld(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "manager.pid")
	start := time.Now()
	err := runRevealCommand(t.Context(), revealCommand{Name: "sh", Args: []string{"-c", "sleep 30 & echo $! > " + pidFile + "; echo launched"}}, false)
	elapsed := time.Since(start)
	pid := readRevealPID(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if err != nil {
		t.Fatalf("runRevealCommand = %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("reveal waited %v on the program its launcher left running", elapsed)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the program the launcher started was stopped")
	}
}

// A reveal that times out stops everything its command started.
func TestRunRevealCommandTimeoutStopsTheCommandsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := runRevealCommand(ctx, revealCommand{Name: "sh", Args: []string{"-c", "sleep 30 & echo $! > " + pidFile + "; wait"}}, false)
	if err == nil {
		t.Fatal("expected the timeout to fail the reveal")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("a timed-out reveal returned after %v, held by the child it started", elapsed)
	}
	pid := readRevealPID(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitfor.Within(t, 5*time.Second, "the reveal's child to exit", func() bool {
		return syscall.Kill(pid, 0) != nil
	})
}

func readRevealPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("pid file %q: %v", data, err)
	}
	return pid
}
