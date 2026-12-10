//go:build !windows

// Package orphanreapertest finds the orphan reaper sidecars a test causes. A
// sidecar whose backend died sends SIGTERM to the groups it watched and then
// waits its grace before the SIGKILL, so it outlives the test that killed the
// backend unless the test ends it (helperproc.EndGroup). Production code
// must not import it.
package orphanreapertest

import (
	"slices"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/orphanreaper"

	"github.com/shirou/gopsutil/v4/process"
)

// Sidecars returns the orphan reaper sidecars that are children of parent.
func Sidecars(t testing.TB, parent int) []int {
	t.Helper()
	proc, err := process.NewProcess(int32(parent))
	if err != nil {
		t.Fatal(err)
	}
	children, err := proc.Children()
	if err != nil {
		t.Fatalf("list the children of %d: %v", parent, err)
	}
	var pids []int
	for _, child := range children {
		// A child that exited meanwhile is not a sidecar.
		if args, err := child.CmdlineSlice(); err == nil && slices.Contains(args, orphanreaper.SidecarName) {
			pids = append(pids, int(child.Pid))
		}
	}
	return pids
}

// Require verifies that pid is a live orphan reaper sidecar owned by parent
// and leading its own process group. Prefer this over Sidecars when the caller
// already holds the sidecar's PID: it inspects that process directly without
// scanning the whole process table under parallel test churn.
func Require(t testing.TB, pid, parent int) {
	t.Helper()
	if pid <= 0 {
		t.Fatalf("invalid sidecar pid %d", pid)
	}
	proc, err := process.NewProcess(int32(pid))
	if err != nil {
		t.Fatalf("inspect sidecar %d: %v", pid, err)
	}
	ppid, err := proc.Ppid()
	if err != nil {
		t.Fatalf("read sidecar %d parent: %v", pid, err)
	}
	if int(ppid) != parent {
		t.Fatalf("sidecar %d parent = %d, want %d", pid, ppid, parent)
	}
	// Between fork and execve, /proc/<pid>/cmdline reads empty or as the
	// parent's own argv, which the child still holds. Retry only in those
	// states, so any other command line without the sidecar's name still
	// fails immediately.
	parentProc, err := process.NewProcess(int32(parent))
	if err != nil {
		t.Fatalf("inspect sidecar parent %d: %v", parent, err)
	}
	parentArgs, err := parentProc.CmdlineSlice()
	if err != nil {
		t.Fatalf("read sidecar parent %d command line: %v", parent, err)
	}
	var args []string
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		args, err = proc.CmdlineSlice()
		if err != nil {
			t.Fatalf("read sidecar %d command line: %v", pid, err)
		}
		if len(args) > 0 && !slices.Equal(args, parentArgs) {
			break
		}
		select {
		case <-deadline.C:
			status, _ := proc.Status()
			t.Fatalf("sidecar %d command line %q lacks %q (status=%v)", pid, args, orphanreaper.SidecarName, status)
		case <-ticker.C:
		}
	}
	if !slices.Contains(args, orphanreaper.SidecarName) {
		status, _ := proc.Status()
		t.Fatalf("sidecar %d command line %q lacks %q (status=%v)", pid, args, orphanreaper.SidecarName, status)
	}
	// A signal to the parent's group must not end the sidecar.
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid {
		t.Fatalf("sidecar %d is in group %d %v, want its own", pid, pgid, err)
	}
}

// Of returns the one sidecar backend started, which leads its own group.
// Call it while backend is alive: once backend dies, its sidecar is another
// process's child.
func Of(t testing.TB, backend int) int {
	t.Helper()
	sidecars := Sidecars(t, backend)
	if len(sidecars) != 1 {
		t.Fatalf("backend %d has sidecars %v, want one", backend, sidecars)
	}
	sidecar := sidecars[0]
	// A signal to the backend's group must not end the sidecar.
	if pgid, err := syscall.Getpgid(sidecar); err != nil || pgid != sidecar {
		t.Fatalf("the sidecar is in group %d %v, want its own", pgid, err)
	}
	return sidecar
}
