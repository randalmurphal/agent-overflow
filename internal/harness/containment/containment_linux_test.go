//go:build linux

package containment

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnescapeMountField(t *testing.T) {
	if got := unescapeMountField(`/sys/fs/cgroup\040with\011tab`); got != "/sys/fs/cgroup with\ttab" {
		t.Fatalf("unescapeMountField() = %q", got)
	}
}

func TestPrepareWithFallbackInstallsInheritedDataLimit(t *testing.T) {
	group, mode, err := PrepareWithFallback(64 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := group.Close(); err != nil {
			t.Errorf("close group: %v", err)
		}
	}()
	if mode == "cgroup-v2" {
		t.Skip("host delegated cgroup v2; fallback is covered only on non-delegated hosts")
	}
	cmd := exec.Command("/bin/sh", "-c", "ulimit -d")
	if err := group.Configure(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(out)) != "65536" {
		t.Fatalf("inherited data limit = %q, want 65536 KiB", out)
	}
}

func TestFallbackAdoptReturnsAfterTheLauncherExecsTheCommand(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(sleep)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sleep, "30")
	group := &linuxFallbackGroup{limit: 64 << 20}
	if err := group.Configure(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if err := group.Adopt(cmd); err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	// The caller records process identity next; it must name the command.
	got, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("executable after Adopt = %q, want %q", got, want)
	}
}

func TestFallbackLauncherDoneWaitsForTheForkedChildToExec(t *testing.T) {
	group := &linuxFallbackGroup{limit: 64 << 20}
	if err := group.Configure(exec.Command("/usr/bin/sleep", "30")); err != nil {
		t.Fatal(err)
	}
	// The forked child shares the parent's address space, so its cmdline is
	// the parent's, which differs from the launcher's.
	// A zombie has no cmdline and no executable link.
	for _, tc := range []struct {
		name    string
		state   string
		flags   uint64
		cmdline string
		want    bool
	}{
		{name: "forked, not exec'd", state: "R", flags: 0x400000 | pfForkNoExec, cmdline: "/parent\x00-flag\x00", want: false},
		{name: "exec'd into the command", state: "R", flags: 0x400000, cmdline: "/parent\x00-flag\x00", want: true},
		{name: "exited before its exec", state: "Z", flags: 0x400000 | pfForkNoExec, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := t.TempDir()
			stat := fmt.Sprintf("42 (parent (x)) %s 1 42 42 0 -1 %d 1 0 0 0\n", tc.state, tc.flags)
			if err := os.WriteFile(filepath.Join(proc, "stat"), []byte(stat), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(proc, "cmdline"), []byte(tc.cmdline), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.cmdline != "" {
				if err := os.Symlink("/parent", filepath.Join(proc, "exe")); err != nil {
					t.Fatal(err)
				}
			}
			done, err := group.launcherDone(proc)
			if err != nil {
				t.Fatalf("launcherDone: %v", err)
			}
			if done != tc.want {
				t.Fatalf("launcherDone = %v, want %v", done, tc.want)
			}
		})
	}
}

// The cgroup group's Adopt waits out the same forked-child window before the
// caller records the process identity.
func TestCgroupExecedWaitsForTheForkedChildToExec(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		flags uint64
		want  bool
	}{
		{name: "forked, not exec'd", state: "R", flags: 0x400000 | pfForkNoExec, want: false},
		{name: "exec'd", state: "S", flags: 0x400000, want: true},
		{name: "exited before its exec", state: "Z", flags: 0x400000 | pfForkNoExec, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := t.TempDir()
			stat := fmt.Sprintf("42 (parent) %s 1 42 42 0 -1 %d 1 0 0 0\n", tc.state, tc.flags)
			if err := os.WriteFile(filepath.Join(proc, "stat"), []byte(stat), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := execed(proc)
			if err != nil {
				t.Fatalf("execed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("execed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCgroupAdoptReturnsAfterTheCommandExecs(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(sleep)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sleep, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Errorf("kill: %v", err)
		}
		if err := cmd.Wait(); err == nil {
			t.Error("sleep exited cleanly after kill")
		}
	})
	if err := (&linuxGroup{}).Adopt(cmd); err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	got, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("executable after Adopt = %q, want %q", got, want)
	}
}

func TestFallbackAdoptReturnsWhenTheLauncherExitsBeforeExec(t *testing.T) {
	cmd := exec.Command(filepath.Join(t.TempDir(), "missing"))
	group := &linuxFallbackGroup{limit: 64 << 20}
	if err := group.Configure(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := group.Adopt(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("Adopt: %v", err)
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("launcher exit = %v, want its exec failure", err)
	}
}

func TestFallbackAdoptBoundsTheWaitForTheLauncher(t *testing.T) {
	previous := launcherExecTimeout
	launcherExecTimeout = 50 * time.Millisecond
	t.Cleanup(func() { launcherExecTimeout = previous })
	// A process that keeps the recorded launcher cmdline stands in for a
	// launcher that never execs.
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	group := &linuxFallbackGroup{limit: 64 << 20, configured: true, launcherCmdline: strings.Join(cmd.Args, "\x00") + "\x00"}
	if err := group.Adopt(cmd); err == nil || !strings.Contains(err.Error(), "did not exec") {
		t.Fatalf("Adopt error = %v, want the launcher bound", err)
	}
}

func TestFallbackLauncherDoneReadsExecAndExit(t *testing.T) {
	group := &linuxFallbackGroup{launcherCmdline: "sh\x00-c\x00script\x00"}
	for _, tc := range []struct {
		name    string
		cmdline string
		hasExe  bool
		done    bool
	}{
		{name: "launcher running", cmdline: group.launcherCmdline, hasExe: true, done: false},
		{name: "exec publishing its arguments", cmdline: "", hasExe: true, done: false},
		{name: "command running", cmdline: "/bin/backend\x00--harness\x00", hasExe: true, done: true},
		{name: "exited", cmdline: "", hasExe: false, done: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := t.TempDir()
			if err := os.WriteFile(filepath.Join(proc, "stat"), []byte("42 (sh) S 1 42 42 0 -1 4194304 1 0 0 0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(proc, "cmdline"), []byte(tc.cmdline), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.hasExe {
				if err := os.Symlink("/bin/sh", filepath.Join(proc, "exe")); err != nil {
					t.Fatal(err)
				}
			}
			done, err := group.launcherDone(proc)
			if err != nil {
				t.Fatal(err)
			}
			if done != tc.done {
				t.Fatalf("launcherDone = %v, want %v", done, tc.done)
			}
		})
	}
}

// The fallback has no kernel handle on its processes, so it must not claim
// to kill them: a caller that finds a Killer trusts it to end the tree.
func TestFallbackIsNotAKiller(t *testing.T) {
	if _, ok := any(&linuxFallbackGroup{}).(Killer); ok {
		t.Fatal("the RLIMIT fallback implements Killer without owning a kill handle")
	}
}

// TestPrepareInsideDelegatedUnit runs only inside a systemd unit started with
// Delegate=yes, as the installed Linux service is. Run it with:
//
//	go test -c -trimpath -o /tmp/containment.test ./internal/harness/containment
//	systemd-run --user --wait --pipe -p Delegate=yes -p DelegateSubgroup=ao-backend \
//	  -E AO_CONTAINMENT_DELEGATED=1 /tmp/containment.test \
//	  -test.run TestPrepareInsideDelegatedUnit -test.v
func TestPrepareInsideDelegatedUnit(t *testing.T) {
	if os.Getenv("AO_CONTAINMENT_DELEGATED") != "1" {
		t.Skip("set AO_CONTAINMENT_DELEGATED=1 inside a Delegate=yes systemd unit")
	}
	const limit = 32 << 20
	group, mode, err := PrepareWithFallback(limit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := group.Close(); err != nil {
			t.Error(err)
		}
	}()
	if mode != "cgroup-v2" {
		t.Fatalf("enforcement = %q, want cgroup-v2 in a delegated unit", mode)
	}
	path := group.(*linuxGroup).path
	got, err := os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != fmt.Sprint(limit) {
		t.Fatalf("memory.max = %q, want %d", got, limit)
	}
	// A second launch finds the controller already enabled.
	second, mode, err := PrepareWithFallback(limit)
	if err != nil || mode != "cgroup-v2" {
		t.Fatalf("second launch: %q, %v", mode, err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	// A child that holds more than the limit is killed by the kernel, not
	// left to grow: tail -c buffers the last 64 MiB of a pipe in memory.
	cmd := exec.Command("/bin/sh", "-c", "cat /proc/self/cgroup; head -c 67108864 /dev/zero | tail -c 67108864 >/dev/null")
	if err := group.Configure(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), filepath.Base(path)) {
		t.Fatalf("child ran outside the group: %s", out)
	}
	events, readErr := os.ReadFile(filepath.Join(path, "memory.events"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	t.Logf("child: err=%v out=%q memory.events=%q", err, out, events)
	if err == nil || !strings.Contains(string(events), "oom_group_kill 1") {
		t.Fatalf("allocation past memory.max was not OOM-killed: err=%v events=%q", err, events)
	}
}

func TestLaunchParentStaysInAnUndelegatedCgroup(t *testing.T) {
	current := filepath.Join(t.TempDir(), "app.slice", "foo.scope")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := launchParent(current)
	if err != nil || got != current {
		t.Fatalf("launchParent = %q, %v; want %q", got, err, current)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(current), "cgroup.subtree_control")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("touched the parent of an undelegated cgroup: %v", err)
	}
}

func TestLaunchParentEnablesMemoryInTheDelegatedRootOnce(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent-overflow.service")
	leaf := filepath.Join(root, ServiceSubgroup)
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(root, "cgroup.subtree_control")
	if err := os.WriteFile(control, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := launchParent(leaf)
	if err != nil || got != root {
		t.Fatalf("launchParent = %q, %v; want %q", got, err, root)
	}
	if data, _ := os.ReadFile(control); string(data) != "+memory" {
		t.Fatalf("subtree_control write = %q, want +memory", data)
	}
	// Already enabled (as the kernel reads it back): no second write, which
	// a delegated root whose controller a sibling launch enabled must allow.
	if err := os.WriteFile(control, []byte("cpu memory\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if got, err := launchParent(leaf); err != nil || got != root {
		t.Fatalf("repeat launchParent = %q, %v", got, err)
	}
	if data, _ := os.ReadFile(control); string(data) != "cpu memory\n" {
		t.Fatalf("rewrote an enabled controller: %q", data)
	}
}

func TestLaunchParentReportsARefusedDelegation(t *testing.T) {
	leaf := filepath.Join(t.TempDir(), "unit.service", ServiceSubgroup)
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	// No subtree_control file: not a cgroup the caller can delegate in.
	if _, err := launchParent(leaf); err == nil || !strings.Contains(err.Error(), "delegate memory below") {
		t.Fatalf("launchParent error = %v", err)
	}
}

func TestPruneSparesAGroupItsLiveCreatorHasNotStartedYet(t *testing.T) {
	parent := t.TempDir()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(parent, fmt.Sprintf("agent-overflow-%d-1", os.Getpid()))
	orphan := filepath.Join(parent, fmt.Sprintf("agent-overflow-%d-2", dead.Process.Pid))
	for _, dir := range []string{live, orphan} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// An empty cgroup is removable with its interface files in it; a plain
	// directory is not, so the sweep's removal error names each group it
	// tried to remove.
	err := pruneOrphanGroups(parent)
	if err != nil && strings.Contains(err.Error(), filepath.Base(live)) {
		t.Fatalf("swept a group whose creator is alive: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), filepath.Base(orphan)) {
		t.Fatalf("sweep did not reach the dead creator's group: %v", err)
	}
}

// Two launches sweeping one parent: a group the other sweep removed between
// this one's listing and its read is gone, not a failure that would drop
// this launch to the fallback.
func TestPruneToleratesAGroupAnotherSweepRemoved(t *testing.T) {
	parent := t.TempDir()
	// No cgroup.procs: the directory listed, then went, as a concurrent
	// sweep's removal leaves it to this one. PID 0 has no live creator.
	if err := os.Mkdir(filepath.Join(parent, "agent-overflow-0-gone"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := pruneOrphanGroups(parent); err != nil {
		t.Fatalf("prune = %v", err)
	}
}
