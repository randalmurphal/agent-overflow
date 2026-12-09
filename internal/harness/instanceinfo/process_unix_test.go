//go:build linux

package instanceinfo

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// A binary replaced on disk after spawn (the harness-rebuild case) makes
// /proc/<pid>/exe read "<path> (deleted)". The captured identity must
// still match the record taken at spawn, or `ao-harness down` refuses
// the process it started.
func TestCaptureProcessIdentityStripsDeletedMarker(t *testing.T) {
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("no sleep binary: %v", err)
	}
	copied := mockexec.CopyFile(t, filepath.Join(t.TempDir(), "sleep-copy"), sleepPath, 0o755, nil)

	cmd := exec.Command(copied, "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start copy: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	before, err := CaptureProcessIdentity(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("capture before delete: %v", err)
	}
	if err := os.Remove(copied); err != nil {
		t.Fatalf("remove running binary: %v", err)
	}
	after, err := CaptureProcessIdentity(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("capture after delete: %v", err)
	}
	if after.Executable != before.Executable {
		t.Fatalf("executable changed across on-disk delete: before %q, after %q", before.Executable, after.Executable)
	}
	if err := VerifyProcessIdentity(cmd.Process.Pid, before); err != nil {
		t.Fatalf("verify against spawn-time record after delete: %v", err)
	}
}

// parseStat takes the state, parent and starttime from after the last ')',
// so a command name holding spaces and parentheses cannot shift the fields.
func TestParseStatReadsStateAndStartTimeAfterTheCommand(t *testing.T) {
	line := "4242 (a) b) c (d)) Z 17 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1234 56 18446744073709551615\n"
	proc, err := parseStat(4242, []byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Process{Start: "987654", PPID: 17, Exited: true}); proc != want {
		t.Fatalf("parseStat = %+v; want %+v", proc, want)
	}
	if exitedState("S") || exitedState("R") {
		t.Fatal("exitedState does not tell a zombie from a running process")
	}
	// A process that has begun to exit still reads running or sleeping;
	// PF_EXITING in its flags is the exit.
	for _, tc := range []struct {
		line   string
		exited bool
	}{
		{"4242 (a) R 17 4242 4242 0 -1 4194564 100 0 0 0 1 2 0 0 20 0 1 0 987654 1234", true},
		{"4242 (a) S 17 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1234", false},
	} {
		proc, err := parseStat(4242, []byte(tc.line))
		if err != nil {
			t.Fatal(err)
		}
		if proc.Exited != tc.exited {
			t.Errorf("parseStat(%q).Exited = %v, want %v", tc.line, proc.Exited, tc.exited)
		}
	}
	for _, bad := range []string{"4242 (no terminator", "4242 (short) S 1 2 3", "4242 (comm) S x 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1234", "4242 (comm) S 1 4242 4242 0 -1 flags 100 0 0 0 1 2 0 0 20 0 1 0 987654 1234"} {
		if _, err := parseStat(4242, []byte(bad)); err == nil {
			t.Errorf("parseStat(%q) accepted a malformed line", bad)
		}
	}
}

// ProcessStart is the reader behind ProcessIdentity.StartTime: the same
// marker for a running process, the exit of a zombie, and no process once
// it is reaped.
func TestProcessStartIsTheIdentitysBirthMarker(t *testing.T) {
	self, err := CaptureProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if start, alive, err := ProcessStart(os.Getpid()); err != nil || !alive || start != self.StartTime {
		t.Fatalf("ProcessStart(self) = %q, %v, %v; want %q, alive", start, alive, err, self.StartTime)
	}
	// The child runs until its identity is captured: a zombie has no
	// executable to read.
	cmd := exec.Command("/bin/sh", "-c", "read _")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	identity, err := CaptureProcessIdentity(cmd.Process.Pid)
	_ = stdin.Close()
	if err != nil {
		_ = cmd.Wait()
		t.Fatal(err)
	}
	// Not reaped yet: the exited child is a zombie until Wait.
	var start string
	waitfor.Until(t, "the exited child to read as not running", func() bool {
		var alive bool
		var err error
		start, alive, err = ProcessStart(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return !alive
	})
	if start != identity.StartTime {
		t.Fatalf("the zombie's start = %q, want %q", start, identity.StartTime)
	}
	_ = cmd.Wait()
	if start, alive, err := ProcessStart(cmd.Process.Pid); err != nil || alive || start != "" {
		t.Fatalf("ProcessStart after the reap = %q, %v, %v; want no process", start, alive, err)
	}
	if _, _, err := ProcessStart(0); err == nil {
		t.Fatal("ProcessStart(0) read a process")
	}
}

// ReadProcess reads the birth marker ProcessStart reports and the parent
// from the same record, and finds no process once the pid is reaped.
func TestReadProcessReadsStartAndParentTogether(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	proc, found, err := ReadProcess(cmd.Process.Pid)
	start, alive, startErr := ProcessStart(cmd.Process.Pid)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err != nil || startErr != nil || !found || !alive {
		t.Fatalf("ReadProcess = %+v, %v, %v; ProcessStart alive %v, %v", proc, found, err, alive, startErr)
	}
	if proc.PPID != os.Getpid() || proc.Start != start || proc.Exited {
		t.Fatalf("ReadProcess = %+v, want parent %d and start %q", proc, os.Getpid(), start)
	}
	if proc, found, err := ReadProcess(cmd.Process.Pid); err != nil || found {
		t.Fatalf("ReadProcess after the reap = %+v, %v, %v; want no process", proc, found, err)
	}
}

// rewriteStat replaces fields of a /proc/<pid>/stat line after the command:
// the state, the flags word and the start time, each when given.
func rewriteStat(t *testing.T, stat []byte, state string, flags func(uint64) uint64, start string) []byte {
	t.Helper()
	close := strings.LastIndexByte(string(stat), ')')
	fields := strings.Fields(string(stat[close+1:]))
	if state != "" {
		fields[0] = state
	}
	if flags != nil {
		word, err := strconv.ParseUint(fields[6], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		fields[6] = strconv.FormatUint(flags(word), 10)
	}
	if start != "" {
		fields[19] = start
	}
	return []byte(string(stat[:close+1]) + " " + strings.Join(fields, " ") + "\n")
}

// The kernel marks a process that has exited with PF_EXITING in the flags
// word parseStat reads, apart from its state letter: a real zombie read
// with its state put back to sleeping is still exited, and a running
// process is not.
func TestTheKernelFlagsAnExitedProcessAsExiting(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() })
	var stat []byte
	waitfor.Until(t, "the child to be a zombie", func() bool {
		var err error
		stat, err = readStatFile(pid)
		if err != nil {
			t.Fatal(err)
		}
		proc, err := parseStat(pid, stat)
		if err != nil {
			t.Fatal(err)
		}
		return exitedState(strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))[0]) && proc.Exited
	})
	proc, err := parseStat(pid, rewriteStat(t, stat, "S", nil, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !proc.Exited {
		t.Fatalf("the zombie's flags do not mark it exiting: %q", stat)
	}
	self, found, err := ReadProcess(os.Getpid())
	if err != nil || !found || self.Exited {
		t.Fatalf("ReadProcess(self) = %+v, %v, %v; want running", self, found, err)
	}
}

// fakeStat presents pid's real stat line, rewritten, to every reader in
// this package.
func fakeStat(t *testing.T, pid int, rewrite func([]byte) []byte) {
	t.Helper()
	real := readStatFile
	readStatFile = func(p int) ([]byte, error) {
		stat, err := real(p)
		if err != nil || p != pid {
			return stat, err
		}
		return rewrite(stat), nil
	}
	t.Cleanup(func() { readStatFile = real })
}

// A process in the part of its exit before it is a zombie still answers
// signal 0 and reads running or sleeping, but has already lost its
// executable link. Liveness and identity agree that it has exited, so a
// caller that checks liveness after a failed identity read takes it as
// gone rather than as a changed identity. The kernel cannot be made to
// hold a process there, so a live child's stat line is given the
// PF_EXITING flag.
func TestAnExitingProcessIsNotAliveAndHasNoIdentity(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	identity, err := CaptureProcessIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	fakeStat(t, pid, func(stat []byte) []byte {
		return rewriteStat(t, stat, "R", func(flags uint64) uint64 { return flags | pfExiting }, "")
	})
	if ProcessAlive(pid) {
		t.Error("ProcessAlive reports an exiting process as alive")
	}
	if _, alive, err := ProcessStart(pid); err != nil || alive {
		t.Errorf("ProcessStart of an exiting process = alive %v, %v; want exited", alive, err)
	}
	if _, err := CaptureProcessIdentity(pid); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("identity of an exiting process: %v, want fs.ErrNotExist", err)
	}
	if err := VerifyProcessIdentity(pid, identity); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("verify an exiting process: %v, want fs.ErrNotExist", err)
	}
}

// A running process that took a recorded pid stays alive and fails
// verification on its start time: an exit is told apart only by the
// kernel's own exit marker.
func TestARecycledPIDStillFailsVerification(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	identity, err := CaptureProcessIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	fakeStat(t, pid, func(stat []byte) []byte { return rewriteStat(t, stat, "", nil, identity.StartTime+"1") })
	if !ProcessAlive(pid) {
		t.Fatal("ProcessAlive reports the process now holding the pid as gone")
	}
	err = VerifyProcessIdentity(pid, identity)
	if err == nil || errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "start time") {
		t.Fatalf("verify a recycled pid: %v, want a start-time mismatch", err)
	}
}
