//go:build windows

package procutil

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// ConfigureGroup is the Windows counterpart. Workflow providers, check
// commands, and worktree setup hooks all execute in the Linux backend on
// Windows — the Windows binary is only the WSL launcher and never reaches this
// command path — so there is no Job Object to attach here. WaitDelay still
// bounds the reaper.
func ConfigureGroup(command *exec.Cmd) {
	command.WaitDelay = time.Second
}

// KillConfiguredGroup uses taskkill's tree walk for commands launched by the
// Windows-side harness CLI. The launcher itself uses a Job Object, but an
// ordinary functional-flow child is owned by this process directly.
func KillConfiguredGroup(command *exec.Cmd) error {
	if command == nil || command.Process == nil {
		return fmt.Errorf("process is not running")
	}
	if command.ProcessState != nil {
		return os.ErrProcessDone
	}
	pid := command.Process.Pid
	out := NewTailBuffer(4 << 10)
	kill := exec.Command("taskkill.exe", "/PID", strconv.Itoa(pid), "/T", "/F")
	kill.Stdout, kill.Stderr = out, out
	kill.WaitDelay = time.Second
	if err := kill.Start(); err != nil {
		return fmt.Errorf("taskkill process tree %d: %w", pid, err)
	}
	// A hung taskkill must not hang the stop that called it.
	timer := time.AfterFunc(taskkillTimeout, func() { _ = kill.Process.Kill() })
	err := kill.Wait()
	if !timer.Stop() {
		return fmt.Errorf("taskkill process tree %d: no answer within %s (%s)", pid, taskkillTimeout, out.String())
	}
	if err != nil {
		return fmt.Errorf("taskkill process tree %d: %w (%s)", pid, err, out.String())
	}
	return nil
}

// taskkillTimeout bounds one taskkill.exe run.
const taskkillTimeout = 10 * time.Second

// terminateConfiguredGroup has no graceful tree signal on Windows; the forced
// tree kill is the only termination available to the launcher-side harness.
func terminateConfiguredGroup(command *exec.Cmd) error {
	return KillConfiguredGroup(command)
}

// ConfiguredGroupAlive cannot enumerate descendants without a Job Object; the
// tree kill above is synchronous, so nothing is reported as left behind.
func ConfiguredGroupAlive(command *exec.Cmd) bool {
	return false
}
