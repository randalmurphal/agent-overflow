//go:build linux

package providerpath

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// markEnvPrefix starts the name of the variable Guard sets in this
// process's environment before the tests run. Every process a test starts
// inherits it however it is reparented or grouped, unless the code that
// starts it builds a fresh environment: the orphan reaper's sidecar gets
// PATH alone. The name ends in this process's pid and random bytes, so a
// test binary that a test runs adds its own and keeps this one's. It does
// not start with AO_, which agent watch scripts are started without.
const markEnvPrefix = "AGENT_OVERFLOW_TEST_PROCESS_"

const (
	// leftoverGrace is how long a process a test started may take to exit once
	// the tests are done before it counts as left running.
	leftoverGrace = 5 * time.Second
	// execSettleGrace bounds how long endLeftovers keeps re-scanning when no
	// marked process is visible yet, only a live userspace process whose
	// environ and cmdline are still empty mid-execve.
	execSettleGrace      = time.Second
	leftoverPollInterval = 50 * time.Millisecond
	leftoverExecInterval = 5 * time.Millisecond
)

// markProcesses sets the variable and returns the check Guard runs after
// the tests: every process still alive with the variable once
// leftoverGrace has passed is named and killed, and the check fails.
func markProcesses() (check func() error, err error) {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("mark this test process's children: %w", err)
	}
	name := fmt.Sprintf("%s%d_%x", markEnvPrefix, os.Getpid(), id)
	if err := os.Setenv(name, "1"); err != nil {
		return nil, fmt.Errorf("mark this test process's children: %w", err)
	}
	entry := []byte(name + "=1")
	return func() error { return endLeftovers(entry) }, nil
}

func endLeftovers(entry []byte) error {
	self := os.Getpid()
	return waitLeftovers(
		time.Now,
		time.Sleep,
		func() ([]int, bool, error) { return scanMarked("/proc", self, entry) },
		killLeftovers,
	)
}

func waitLeftovers(
	now func() time.Time,
	sleep func(time.Duration),
	scan func() (pids []int, pending bool, err error),
	kill func([]int) error,
) error {
	deadline := now().Add(leftoverGrace)
	var pendingSince time.Time
	for {
		pids, pending, err := scan()
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			if !pending {
				return nil
			}
			t := now()
			if pendingSince.IsZero() {
				pendingSince = t
			}
			if t.After(deadline) || t.Sub(pendingSince) >= execSettleGrace {
				return nil
			}
			sleep(leftoverExecInterval)
			continue
		}
		pendingSince = time.Time{}
		if now().After(deadline) {
			return kill(pids)
		}
		sleep(leftoverPollInterval)
	}
}

// scanMarked lists the processes under procRoot other than self whose
// environment holds entry. pending is true when another live userspace
// process has both an empty environ and an empty cmdline, which happens on
// Linux between begin_new_exec (which closes O_CLOEXEC fds so exec.Cmd.Start
// returns) and create_elf_tables (which populates mm->arg_end and mm->env_end).
// A process that exits meanwhile, or that another user owns, is skipped;
// zombies and kernel threads have vsize == 0 and are not pending.
func scanMarked(procRoot string, self int, entry []byte) (pids []int, pending bool, err error) {
	procs, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, false, fmt.Errorf("list processes: %w", err)
	}
	for _, proc := range procs {
		pid, err := strconv.Atoi(proc.Name())
		if err != nil || pid == self {
			continue
		}
		dir := filepath.Join(procRoot, proc.Name())
		environ, err := os.ReadFile(filepath.Join(dir, "environ"))
		if isGoneOrDenied(err) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("read the environment of pid %d: %w", pid, err)
		}
		if len(environ) == 0 {
			inExec, matched, err := inspectEmptyEnviron(dir, pid, entry)
			if err != nil {
				return nil, false, err
			}
			if matched {
				pids = append(pids, pid)
			} else if inExec {
				pending = true
			}
			continue
		}
		if hasEnvEntry(environ, entry) {
			pids = append(pids, pid)
		}
	}
	return pids, pending, nil
}

func inspectEmptyEnviron(dir string, pid int, entry []byte) (inExec bool, matched bool, err error) {
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if isGoneOrDenied(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read the stat of pid %d: %w", pid, err)
	}
	if !statHasLiveMM(stat) {
		return false, false, nil
	}
	cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if isGoneOrDenied(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read the command line of pid %d: %w", pid, err)
	}
	if len(cmdline) == 0 {
		return true, false, nil
	}
	// create_elf_tables sets arg_end and env_end together; re-read environ
	// once in case execve finished between reading environ and cmdline.
	environ, err := os.ReadFile(filepath.Join(dir, "environ"))
	if isGoneOrDenied(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read the environment of pid %d: %w", pid, err)
	}
	return false, hasEnvEntry(environ, entry), nil
}

// statHasLiveMM reports whether a /proc/<pid>/stat line describes a non-exited
// userspace process. Zombies and kernel threads have vsize == 0; a process
// mid-execve already has its initial stack page mapped by __bprm_mm_init.
func statHasLiveMM(stat []byte) bool {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return false
	}
	fields := bytes.Fields(stat[end+1:])
	// After ") ", field 0 is state (field 3) and field 20 is vsize (field 23).
	if len(fields) <= 20 {
		return false
	}
	switch string(fields[0]) {
	case "Z", "X", "x", "I":
		return false
	}
	vsize, err := strconv.ParseUint(string(fields[20]), 10, 64)
	return err == nil && vsize > 0
}

func hasEnvEntry(environ, entry []byte) bool {
	for variable := range bytes.SplitSeq(environ, []byte{0}) {
		if bytes.Equal(variable, entry) {
			return true
		}
	}
	return false
}

func isGoneOrDenied(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, fs.ErrPermission)
}

func killLeftovers(pids []int) error {
	var b strings.Builder
	fmt.Fprintf(&b, "providerpath: the tests left %d process(es) running %s after they ended, killed now; the test or fixture that started each must end it:", len(pids), leftoverGrace)
	for _, pid := range pids {
		dir := "/proc/" + strconv.Itoa(pid)
		cmdline, _ := os.ReadFile(dir + "/cmdline")
		cwd, _ := os.Readlink(dir + "/cwd")
		fmt.Fprintf(&b, "\n  pid %d in %s: %s", pid, cwd, strings.TrimSpace(string(bytes.ReplaceAll(cmdline, []byte{0}, []byte{' '}))))
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			fmt.Fprintf(&b, " (kill: %v)", err)
		}
	}
	return errors.New(b.String())
}
