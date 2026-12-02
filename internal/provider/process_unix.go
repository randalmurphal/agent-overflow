//go:build !windows

package provider

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

type stdoutPipeState uint8

const (
	// stdoutPipeClosed means the read fd is already closed or every writer fd is
	// closed (POLLHUP/POLLERR/POLLNVAL), so ReadLine will drain any remaining
	// kernel-buffered bytes and reach natural io.EOF without blocking.
	stdoutPipeClosed stdoutPipeState = iota
	// stdoutPipeOpenEmpty means at least one writer still holds the pipe open
	// and there are no unread bytes buffered in the kernel.
	stdoutPipeOpenEmpty
	// stdoutPipeOpenReadable means at least one writer still holds the pipe
	// open and unread bytes are currently buffered in the kernel.
	stdoutPipeOpenReadable
)

func probeStdoutPipe(f *os.File) stdoutPipeState {
	if f == nil {
		return stdoutPipeClosed
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return stdoutPipeClosed
	}
	state := stdoutPipeClosed
	ctrlErr := raw.Control(func(fd uintptr) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			n, err := unix.Poll(fds, 0)
			if err == unix.EINTR {
				continue
			}
			if err != nil || n < 0 {
				state = stdoutPipeClosed
				return
			}
			revents := fds[0].Revents
			if revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				state = stdoutPipeClosed
				return
			}
			if revents&unix.POLLIN != 0 {
				state = stdoutPipeOpenReadable
				return
			}
			state = stdoutPipeOpenEmpty
			return
		}
	})
	if ctrlErr != nil {
		return stdoutPipeClosed
	}
	return state
}

// applySysProcAttr enables Setpgid so the spawned provider gets its own
// process group. signalGroupPlatform later uses a negative-PID kill to
// reach every descendant — Claude / Codex spawn helper processes during
// a turn (subagents, MCP servers, etc), and a per-PID kill would leave
// those orphaned. The orphan reaper ends the same group when the backend
// dies (Lifetime).
func applySysProcAttr(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// signalGroupPlatform sends sig to the process group identified by pid.
// The negative-PID convention here is documented in kill(2): -pgid
// targets every process whose pgid matches the absolute value.
func signalGroupPlatform(pid int, sig syscall.Signal) {
	_ = syscall.Kill(-pid, sig)
}
