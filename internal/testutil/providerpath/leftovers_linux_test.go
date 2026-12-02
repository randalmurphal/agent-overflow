//go:build linux

package providerpath

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/testutil/reporoot"
)

// goTestLeftover runs go test on the leftover fixture package, narrowed to
// the tests run matches, and returns its output.
func goTestLeftover(t *testing.T, run string) (string, error) {
	t.Helper()
	reporoot.Observe(t, "internal/testutil/providerpath/testdata/leftover/leftover_test.go")
	out, err := exec.Command("go", "test", "-run", run, "./testdata/leftover").CombinedOutput()
	return string(out), err
}

// A test that leaves a process running fails its package, naming it, and
// the identical run fails again: the verdict is the test binary's, so go
// test has no pass to cache.
func TestATestThatLeavesAProcessFailsItsPackageEveryRun(t *testing.T) {
	t.Parallel()
	for run := 1; run <= 2; run++ {
		out, err := goTestLeftover(t, "^TestLeavesAProcess$")
		if err == nil || strings.Contains(out, "(cached)") ||
			!strings.Contains(out, "the tests left 1 process(es) running") || !strings.Contains(out, ": sleep 30") {
			t.Fatalf("run %d: %v, want a failed run naming the sleep it left\n%s", run, err, out)
		}
	}
}

// A process on its way out when the tests end is not left running.
func TestAProcessThatExitsWithinTheGraceIsNotLeft(t *testing.T) {
	t.Parallel()
	if out, err := goTestLeftover(t, "^TestLeavesAProcessThatExitsSoon$"); err != nil {
		t.Fatalf("%v, want a pass\n%s", err, out)
	}
}

func fakeProcStat(pid int, comm, state string, vsize uint64) string {
	// Fields 1..23 of /proc/<pid>/stat: pid, (comm), state, 19 numeric fields, vsize.
	return fmt.Sprintf("%d (%s) %s 1 1 1 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 100 %d 0\n",
		pid, comm, state, vsize)
}

func writeFakeProc(t *testing.T, procRoot string, pid int, stat, cmdline, environ string) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(environ), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScanMarkedDistinguishesMidExecFromZombiesKthreadsAndEmptyEnv(t *testing.T) {
	t.Parallel()
	procRoot := t.TempDir()
	entry := []byte(markEnvPrefix + "100_deadbeef=1")

	// Self holds the marker and is skipped.
	writeFakeProc(t, procRoot, 100, fakeProcStat(100, "test", "R", 4096), "test\x00", string(entry)+"\x00")
	// Zombie, kernel thread, idle kthread, and empty-env userspace process are not pending.
	writeFakeProc(t, procRoot, 101, fakeProcStat(101, "defunct", "Z", 0), "", "")
	writeFakeProc(t, procRoot, 102, fakeProcStat(102, "kworker/0:0", "S", 0), "", "")
	writeFakeProc(t, procRoot, 103, fakeProcStat(103, "kworker/u2:0", "I", 0), "", "")
	writeFakeProc(t, procRoot, 104, fakeProcStat(104, "envless", "S", 4096), "envless\x00", "")

	pids, pending, err := scanMarked(procRoot, 100, entry)
	if err != nil || len(pids) != 0 || pending {
		t.Fatalf("without mid-exec process: pids=%v pending=%v err=%v; want none and not pending", pids, pending, err)
	}

	// A live userspace process mid-execve (with parens and spaces in comm) has
	// vsize > 0 and both environ and cmdline empty.
	writeFakeProc(t, procRoot, 200, fakeProcStat(200, "foo (bar) baz", "R", 4096), "", "")
	pids, pending, err = scanMarked(procRoot, 100, entry)
	if err != nil || len(pids) != 0 || !pending {
		t.Fatalf("with mid-exec process: pids=%v pending=%v err=%v; want pending=true", pids, pending, err)
	}

	// Once create_elf_tables populates cmdline and environ, the marker is found.
	writeFakeProc(t, procRoot, 200, fakeProcStat(200, "sleep", "S", 4096), "sleep\x0030\x00", "PATH=/bin\x00"+string(entry)+"\x00")
	pids, pending, err = scanMarked(procRoot, 100, entry)
	if err != nil || !slices.Equal(pids, []int{200}) || pending {
		t.Fatalf("after exec completes: pids=%v pending=%v err=%v; want pids=[200] pending=false", pids, pending, err)
	}
}

func TestWaitLeftoversCatchesProcessMidExecWhenTestsEnd(t *testing.T) {
	t.Parallel()
	procRoot := t.TempDir()
	entry := []byte(markEnvPrefix + "100_deadbeef=1")
	writeFakeProc(t, procRoot, 200, fakeProcStat(200, "sleep", "R", 4096), "", "")

	clock := time.Unix(1000, 0)
	now := func() time.Time { return clock }
	var sleeps []time.Duration
	sleep := func(d time.Duration) {
		sleeps = append(sleeps, d)
		clock = clock.Add(d)
	}

	scans := 0
	var killed []int
	killErr := errors.New("killed leftovers")
	err := waitLeftovers(
		now,
		sleep,
		func() ([]int, bool, error) {
			scans++
			if scans == 2 {
				writeFakeProc(t, procRoot, 200, fakeProcStat(200, "sleep", "S", 4096), "sleep\x0030\x00", string(entry)+"\x00")
			}
			return scanMarked(procRoot, 100, entry)
		},
		func(pids []int) error {
			killed = append([]int(nil), pids...)
			return killErr
		},
	)
	if !errors.Is(err, killErr) {
		t.Fatalf("waitLeftovers = %v, want %v", err, killErr)
	}
	if !slices.Equal(killed, []int{200}) {
		t.Fatalf("killed = %v, want [200]", killed)
	}
	if len(sleeps) == 0 || sleeps[0] != leftoverExecInterval {
		t.Fatalf("first sleep = %v, want %v while waiting for execve to settle", sleeps, leftoverExecInterval)
	}
}

func TestWaitLeftoversReturnsOnceUnrelatedMidExecFinishes(t *testing.T) {
	t.Parallel()
	procRoot := t.TempDir()
	entry := []byte(markEnvPrefix + "100_deadbeef=1")
	writeFakeProc(t, procRoot, 200, fakeProcStat(200, "other", "R", 4096), "", "")

	clock := time.Unix(1000, 0)
	var sleeps []time.Duration
	scans := 0
	err := waitLeftovers(
		func() time.Time { return clock },
		func(d time.Duration) {
			sleeps = append(sleeps, d)
			clock = clock.Add(d)
		},
		func() ([]int, bool, error) {
			scans++
			if scans == 2 {
				writeFakeProc(t, procRoot, 200, fakeProcStat(200, "other", "S", 4096), "other\x00", "OTHER=1\x00")
			}
			return scanMarked(procRoot, 100, entry)
		},
		func(pids []int) error {
			t.Fatalf("unexpected kill(%v)", pids)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("waitLeftovers = %v, want nil", err)
	}
	if !slices.Equal(sleeps, []time.Duration{leftoverExecInterval}) {
		t.Fatalf("sleeps = %v, want a single %v retry", sleeps, leftoverExecInterval)
	}
}

func TestWaitLeftoversBoundsStuckPendingProcess(t *testing.T) {
	t.Parallel()
	clock := time.Unix(1000, 0)
	err := waitLeftovers(
		func() time.Time { return clock },
		func(d time.Duration) { clock = clock.Add(d) },
		func() ([]int, bool, error) { return nil, true, nil },
		func(pids []int) error {
			t.Fatalf("unexpected kill(%v)", pids)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("waitLeftovers = %v, want nil", err)
	}
	if elapsed := clock.Sub(time.Unix(1000, 0)); elapsed != execSettleGrace {
		t.Fatalf("elapsed = %v, want %v", elapsed, execSettleGrace)
	}
}

func TestWaitLeftoversWaitsForChildMidExecAfterParentExits(t *testing.T) {
	t.Parallel()
	start := time.Unix(1000, 0)
	clock := start
	var killed []int
	killErr := errors.New("killed child")
	// Parent pid 200 runs past execSettleGrace, exits while child pid 201 is
	// mid-execve, then pid 201 exposes the marker on the next scan.
	sawPending := false
	err := waitLeftovers(
		func() time.Time { return clock },
		func(d time.Duration) { clock = clock.Add(d) },
		func() ([]int, bool, error) {
			elapsed := clock.Sub(start)
			switch {
			case elapsed < execSettleGrace+500*time.Millisecond:
				return []int{200}, false, nil
			case !sawPending:
				sawPending = true
				return nil, true, nil
			default:
				return []int{201}, false, nil
			}
		},
		func(pids []int) error {
			killed = append([]int(nil), pids...)
			return killErr
		},
	)
	if !errors.Is(err, killErr) {
		t.Fatalf("waitLeftovers = %v, want %v", err, killErr)
	}
	if !slices.Equal(killed, []int{201}) {
		t.Fatalf("killed = %v, want [201]", killed)
	}
}
