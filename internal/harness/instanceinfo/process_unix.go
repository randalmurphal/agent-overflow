//go:build linux

package instanceinfo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ProcessIdentity is the OS evidence used when a lifecycle command cannot
// use the authenticated shutdown RPC. PID is intentionally not part of it.
type ProcessIdentity struct {
	StartTime  string
	Executable string
	Namespace  string
}

// CaptureProcessIdentity reads the process birth marker and executable from
// procfs. Linux starttime is monotonic for a PID, so a recycled PID cannot
// satisfy the same record. Missing procfs evidence is an error rather than a
// wildcard match.
func CaptureProcessIdentity(pid int) (ProcessIdentity, error) {
	if pid <= 0 {
		return ProcessIdentity{}, fmt.Errorf("process identity: %d is not a pid", pid)
	}
	base := filepath.Join("/proc", fmt.Sprint(pid))
	proc, err := readStat(pid)
	if err != nil {
		return ProcessIdentity{}, err
	}
	if proc.Exited {
		return ProcessIdentity{}, exitedError(pid)
	}
	start := proc.Start
	// The kernel drops the executable link when an exiting process releases
	// its memory, before it is a zombie. That ENOENT is fs.ErrNotExist, as
	// for an exit seen in the state above, and ProcessAlive reads the same
	// process as exited from then on.
	exe, err := os.Readlink(filepath.Join(base, "exe"))
	if err != nil {
		return ProcessIdentity{}, fmt.Errorf("read process %d executable: %w", pid, err)
	}
	// When the binary is replaced on disk (every `make harness-build`
	// over a running rig), the kernel appends " (deleted)" to the link
	// target. That marker is procfs metadata, not part of the path, and
	// leaving it in made `ao-harness down` refuse the very process it
	// recorded at spawn. StartTime stays the anti-recycling evidence.
	exe = strings.TrimSuffix(exe, " (deleted)")
	procNS, err := os.Readlink(filepath.Join(base, "ns", "pid"))
	if err != nil {
		return ProcessIdentity{}, fmt.Errorf("read process %d pid namespace: %w", pid, err)
	}
	return ProcessIdentity{StartTime: start, Executable: filepath.Clean(exe), Namespace: procNS}, nil
}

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

// ReadProcess reads pid's Process from one /proc/<pid>/stat line. A pid that
// names no process is not found, with a nil error.
func ReadProcess(pid int) (proc Process, found bool, err error) {
	if pid <= 0 {
		return Process{}, false, fmt.Errorf("process identity: %d is not a pid", pid)
	}
	proc, err = readStat(pid)
	if errors.Is(err, fs.ErrNotExist) {
		return Process{}, false, nil
	}
	if err != nil {
		return Process{}, false, err
	}
	return proc, true, nil
}

// exitedState reports a /proc state letter of a process that has exited:
// a zombie, or one being reaped.
func exitedState(state string) bool {
	switch state {
	case "Z", "X", "x":
		return true
	}
	return false
}

// pfExiting is PF_EXITING in <linux/sched.h>: the kernel sets it in the
// stat flags word when the process starts to exit. The state letter still
// reads running or sleeping until the exit completes and it is a zombie,
// while the process already runs no user code and has lost its executable
// link.
const pfExiting = 0x4

// readStatFile is indirected so a test can present a live process in the
// part of its exit the kernel cannot be made to hold.
var readStatFile = func(pid int) ([]byte, error) {
	return os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
}

func readStat(pid int) (Process, error) {
	stat, err := readStatFile(pid)
	if err != nil {
		return Process{}, fmt.Errorf("read process %d stat: %w", pid, err)
	}
	return parseStat(pid, stat)
}

// parseStat reads the state (field 3), ppid (field 4), flags (field 9) and
// starttime (field 22, clock ticks since boot) of a /proc/<pid>/stat line.
// comm can contain spaces and parentheses. The final ')' is the end of that
// field, after which fields are whitespace-delimited, so flags is token 7
// and starttime token 20 of that suffix.
func parseStat(pid int, stat []byte) (Process, error) {
	close := strings.LastIndexByte(string(stat), ')')
	if close < 0 || close+1 >= len(stat) {
		return Process{}, fmt.Errorf("process %d stat has no comm terminator", pid)
	}
	fields := strings.Fields(string(stat[close+1:]))
	if len(fields) < 20 {
		return Process{}, fmt.Errorf("process %d stat has %d fields, want start time", pid, len(fields))
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return Process{}, fmt.Errorf("process %d stat has parent %q: %w", pid, fields[1], err)
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return Process{}, fmt.Errorf("process %d stat has flags %q: %w", pid, fields[6], err)
	}
	return Process{Start: fields[19], PPID: ppid, Exited: exitedState(fields[0]) || flags&pfExiting != 0}, nil
}

// CurrentPIDNamespace returns the namespace marker for this process.
func CurrentPIDNamespace() string {
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return ns
}
