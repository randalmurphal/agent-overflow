//go:build darwin

package procutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

// startGroup starts script in a configured group and returns once no
// member is running but sleepers, leaving the leader unreaped.
func startGroup(t *testing.T, script string, running int) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sh", "-c", script)
	ConfigureGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	waitfor.Within(t, 5*time.Second, fmt.Sprintf("group %d to run %d members", cmd.Process.Pid, running), func() bool {
		members, err := RunningGroupMembers(cmd.Process.Pid)
		if err != nil {
			t.Fatalf("list the group: %v", err)
		}
		return len(members) == running && !RunningInGroup(cmd.Process.Pid, cmd.Process.Pid)
	})
	return cmd
}

// macOS refuses a signal to a group whose members have all exited but wait
// to be reaped with EPERM. That group is done: the kill a caller makes
// before reaping must not fail, and the group is not alive.
func TestSignalGroupTreatsAnExitedUnreapedGroupAsDone(t *testing.T) {
	cmd := startGroup(t, "exit 3", 0)
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("kill(-%d, 0) = %v; the platform no longer refuses an exited group with EPERM", pgid, err)
	}
	if err := KillConfiguredGroup(cmd); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("KillConfiguredGroup = %v, want os.ErrProcessDone", err)
	}
	if err := terminateConfiguredGroup(cmd); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("terminateConfiguredGroup = %v, want os.ErrProcessDone", err)
	}
	if ConfiguredGroupAlive(cmd) {
		t.Fatal("a group whose members have all exited is reported alive")
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("wait = %v, want exit status 3", err)
	}
}

// A member still running keeps the group alive after its leader exited,
// and the kill reaches it.
func TestSignalGroupReachesAMemberThatOutlivedTheLeader(t *testing.T) {
	cmd := startGroup(t, "sleep 30 & exit 0", 1)
	if !ConfiguredGroupAlive(cmd) {
		t.Fatal("a group with a running member is reported gone")
	}
	members, err := RunningGroupMembers(cmd.Process.Pid)
	if err != nil || len(members) != 1 {
		t.Fatalf("members %v (%v), want the sleeper", members, err)
	}
	if err := KillConfiguredGroup(cmd); err != nil {
		t.Fatalf("KillConfiguredGroup = %v", err)
	}
	waitfor.Within(t, 5*time.Second, fmt.Sprintf("member %d to end on the group kill", members[0]), func() bool {
		return !RunningInGroup(members[0], cmd.Process.Pid)
	})
}
