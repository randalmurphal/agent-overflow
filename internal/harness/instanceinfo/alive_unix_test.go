//go:build linux || darwin

package instanceinfo

import (
	"errors"
	"io/fs"
	"os/exec"
	"testing"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/testutil/waitfor"
)

// TestProcessAliveCallsAnUnreapedChildDead: signal 0 still succeeds for a
// child that has exited and waits to be reaped, on Linux and macOS alike.
func TestProcessAliveCallsAnUnreapedChildDead(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	waitfor.Until(t, "the child to exit", func() bool { return procutil.Exited(pid) })
	if ProcessAlive(pid) {
		t.Error("ProcessAlive reports an exited, unreaped child as alive")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if procutil.Exited(pid) {
		t.Error("a reaped child still reads as exited")
	}
}

// A process that exits between a listing and the identity read must read as
// fs.ErrNotExist, which process-group teardown skips, rather than fail the
// whole capture.
func TestCaptureProcessIdentityReportsAnExitedProcessAsNotExist(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := CaptureProcessIdentity(cmd.Process.Pid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("identity of a reaped pid: %v, want fs.ErrNotExist", err)
	}
}
