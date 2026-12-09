//go:build darwin

package instanceinfo

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// ProcessIdentity is the OS evidence used for PID-safe lifecycle actions.
type ProcessIdentity struct {
	StartTime  string
	Executable string
	Namespace  string
}

// runProcessCommand is injectable in darwin tests. ps is part of macOS and
// supplies the human-readable executable marker. The lifecycle marker comes
// from the kernel process record below.
var runProcessCommand = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}

func CaptureProcessIdentity(pid int) (ProcessIdentity, error) {
	if pid <= 0 {
		return ProcessIdentity{}, fmt.Errorf("process identity: %d is not a pid", pid)
	}
	out, err := runProcessCommand("/bin/ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	fields := strings.Fields(string(bytes.TrimSpace(out)))
	// The kernel record is read after ps: an exit that began before or
	// while ps ran shows here. ps prints a substitute name, or nothing, for
	// an exiting process, so its answer is used only for a running one.
	// Callers skip an exited or vanished process by fs.ErrNotExist, as
	// procfs reports it on Linux.
	proc, kernelErr := kernelProcess(pid)
	if errors.Is(kernelErr, errNoProcess) {
		return ProcessIdentity{}, fmt.Errorf("query process %d: %w", pid, kernelErr)
	}
	if kernelErr == nil && proc.Exited {
		return ProcessIdentity{}, exitedError(pid)
	}
	if err != nil {
		return ProcessIdentity{}, fmt.Errorf("query process %d: %w", pid, err)
	}
	if len(fields) == 0 {
		return ProcessIdentity{}, fmt.Errorf("query process %d returned incomplete identity", pid)
	}
	if kernelErr != nil {
		return ProcessIdentity{}, fmt.Errorf("query process %d kernel identity: %w", pid, kernelErr)
	}
	// ps comm is retained only as a stable human-readable executable marker.
	// The kernel start time is the lifecycle discriminator and has microsecond
	// precision, unlike ps lstart's one-second display.
	return ProcessIdentity{
		StartTime:  proc.Start,
		Executable: filepath.Clean(strings.Join(fields, " ")),
		Namespace:  "darwin",
	}, nil
}

// errNoProcess is a pid the kernel has no record of.
var errNoProcess = fmt.Errorf("no such process: %w", fs.ErrNotExist)

// ProcessStart reads pid's birth marker, as ProcessIdentity.StartTime holds
// it, and whether the process has not exited (Process.Exited). A pid that
// names no process is not alive, with a nil error.
func ProcessStart(pid int) (start string, alive bool, err error) {
	proc, found, err := ReadProcess(pid)
	if err != nil || !found {
		return "", false, err
	}
	return proc.Start, !proc.Exited, nil
}

// ReadProcess reads pid's Process from one kernel process record. A pid that
// names no process is not found, with a nil error.
func ReadProcess(pid int) (proc Process, found bool, err error) {
	if pid <= 0 {
		return Process{}, false, fmt.Errorf("process identity: %d is not a pid", pid)
	}
	proc, err = kernelProcess(pid)
	if errors.Is(err, errNoProcess) {
		return Process{}, false, nil
	}
	if err != nil {
		return Process{}, false, fmt.Errorf("read process %d: %w", pid, err)
	}
	return proc, true, nil
}

// Process states and flags from <sys/proc.h>. A process that has begun to
// exit carries P_WEXIT in the flags the kernel reports, from its exit call
// until it is reaped. Its state becomes SZOMB only once the exit completes.
const (
	darwinSZOMB  = 5
	darwinPWEXIT = 0x00002000
)

// darwinExited reports a kernel process record of a process that has
// exited: one exiting or a zombie.
func darwinExited(stat int8, flag int32) bool {
	return stat == darwinSZOMB || flag&darwinPWEXIT != 0
}

// kernelProcess reads the start time, as seconds.microseconds, the parent
// and whether the process has exited from the kernel's process record.
func kernelProcess(pid int) (Process, error) {
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// A missing pid answers ESRCH on some releases and, on current
		// macOS, zero bytes, which SysctlKinfoProc reports as EIO.
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EIO) {
			return Process{}, errNoProcess
		}
		return Process{}, err
	}
	t := proc.Proc.P_starttime
	if t.Sec < 0 || t.Usec < 0 || t.Usec >= 1_000_000 {
		return Process{}, fmt.Errorf("process %d has an invalid start time", pid)
	}
	return Process{
		Start:  strconv.FormatInt(t.Sec, 10) + "." + fmt.Sprintf("%06d", t.Usec),
		PPID:   int(proc.Eproc.Ppid),
		Exited: darwinExited(proc.Proc.P_stat, proc.Proc.P_flag),
	}, nil
}

func CurrentPIDNamespace() string { return "darwin" }
