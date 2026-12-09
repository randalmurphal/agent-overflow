//go:build darwin

package instanceinfo

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"testing"

	"agent-overflow/internal/testutil/waitfor"
	"golang.org/x/sys/unix"
)

// The kernel marks a process that has exited with P_WEXIT in the flags
// kernelProcess reads, apart from its state: a real zombie read as if it
// were still running is exited, and a running process is not.
func TestTheKernelFlagsAnExitedProcessAsExiting(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() })
	var record *unix.KinfoProc
	waitfor.Until(t, "the child to be a zombie", func() bool {
		var err error
		record, err = unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			t.Fatal(err)
		}
		return record.Proc.P_stat == darwinSZOMB
	})
	const running = 2 // SRUN
	if !darwinExited(running, record.Proc.P_flag) {
		t.Fatalf("the zombie's flags %#x do not mark it exiting", record.Proc.P_flag)
	}
	if _, err := CaptureProcessIdentity(pid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("identity of a zombie: %v, want fs.ErrNotExist", err)
	}
	self, found, err := ReadProcess(os.Getpid())
	if err != nil || !found || self.Exited {
		t.Fatalf("ReadProcess(self) = %+v, %v, %v; want running", self, found, err)
	}
}
