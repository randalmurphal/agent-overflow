//go:build !windows

package supervise

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/testutil/waitfor"

	"golang.org/x/sys/unix"
)

// The trial's children are scripted like the supervisor's: shell scripts on
// the real inherited descriptors, with PATH and a temp HOME only.

// stallTestWindow is the window of a test that exercises the stall rule. A
// scripted child reports its first frame within tens of milliseconds and
// paces its reports at 100ms, so neither approaches it, and a stall
// is still observed within a few seconds.
const stallTestWindow = time.Second

const fakeTrialScript = `#!/bin/sh
OBS='__OBS__'
DB='__DB__'
note() { printf '%s\n' "$*" >> "$OBS/log"; }
# Before anything is reported, as the real trial handles signals before it
# can say prepared: a stop that lands between prepared and the loop below
# must still be observed.
trap 'note stopped; exit 0' TERM INT
serve_until_stopped() {
	while :; do
		# The sleep must not inherit descriptor 5: the real trial makes it
		# close-on-exec, and a sleeping child would hold the lock. It is
		# short because a signal that lands just before wait runs the trap
		# only when the sleep ends, which must be well inside StopTimeout.
		sleep 1 5>&- &
		wait $! 2>/dev/null
	done
}
# A reporter's clock: progress advances updatedAt and aliveAt, a heartbeat
# only aliveAt, as the backend's startup reporter stamps them.
N=0
U=0
report() {
	printf '{"type":"progress","progress":{"phase":"%s","detail":"%s","updatedAt":%s,"aliveAt":%s}}\n' "$1" "$2" "$U" "$N" >&4
}
progress() { N=$((N+1)); U=$N; report "$1" "$2"; }
heartbeat() { N=$((N+1)); report "$1" "$2"; }
IFS= read -r ACTIVATE <&3
printf '%s\n' "$ACTIVATE" >> "$OBS/activate"
printf '%s\n' "${AO_BACKEND_LOCK_FD:-none}" >> "$OBS/lockenv"
if { true >&5; } 2>/dev/null; then note fd5-open; fi
__HELLO__
__BEHAVIOR__
`

const (
	helloProgress = `printf '{"type":"hello","protocolVersion":1,"version":"2.0.0","reportsProgress":true}\n' >&4`
	helloLegacy   = `printf '{"type":"hello","protocolVersion":1,"version":"2.0.0"}\n' >&4`
)

type trialRig struct {
	t      *testing.T
	dir    string
	obs    string
	home   string
	db     string
	logs   []string
	logsMu sync.Mutex
}

func newTrialRig(t *testing.T) *trialRig {
	t.Helper()
	root := t.TempDir()
	r := &trialRig{t: t, dir: root, obs: filepath.Join(root, "obs"), home: filepath.Join(root, "home"), db: filepath.Join(root, "data", "agent-overflow.db")}
	for _, dir := range []string{r.obs, r.home, filepath.Dir(r.db)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("child log:\n%s", r.read("log"))
			r.logsMu.Lock()
			t.Logf("trial log:\n  %s", strings.Join(r.logs, "\n  "))
			r.logsMu.Unlock()
		}
	})
	return r
}

func (r *trialRig) script(hello, behavior string) string {
	r.t.Helper()
	body := strings.NewReplacer("__OBS__", r.obs, "__DB__", r.db, "__HELLO__", hello, "__BEHAVIOR__", behavior).Replace(fakeTrialScript)
	path := filepath.Join(r.dir, "trial.sh")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return path
}

func (r *trialRig) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(r.obs, name))
	return string(data)
}

// config runs script with /bin/sh rather than executing it. macOS assesses
// an executable file on its first exec, which takes from 150ms to over a
// second for a script written moments before, and the trial's clock is
// already running. The rule and budget are long, so a test that is not
// about them never races them; a test that is sets its own.
func (r *trialRig) config(script string) TrialConfig {
	return TrialConfig{
		Binary:        "/bin/sh",
		Args:          []string{script},
		Env:           []string{"PATH=" + os.Getenv("PATH"), "HOME=" + r.home},
		Rule:          StallRule{Window: time.Minute, Ceiling: time.Minute},
		LegacyBudget:  time.Minute,
		StopTimeout:   5 * time.Second,
		UpdateID:      "u1",
		TargetVersion: "2.0.0",
		Log: func(format string, args ...any) {
			r.logsMu.Lock()
			defer r.logsMu.Unlock()
			r.logs = append(r.logs, strings.TrimSpace(format))
			_ = args
		},
	}
}

func trialFailure(t *testing.T, err error) string {
	t.Helper()
	var failed *TrialFailedError
	if !errors.As(err, &failed) {
		t.Fatalf("RunTrial = %v, want a TrialFailedError", err)
	}
	return failed.Reason
}

func TestTrialReportsPreparedAndIsStopped(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `progress store.migrate "Applying migration 1 of 1"
printf '{"type":"prepared","updateId":"u1"}\n' >&4
serve_until_stopped`))
	var got []startupprogress.Progress
	cfg.OnProgress = func(p startupprogress.Progress) { got = append(got, p) }
	stopping := 0
	cfg.OnStopping = func() { stopping++ }
	if err := RunTrial(context.Background(), cfg); err != nil {
		t.Fatalf("RunTrial: %v", err)
	}
	if !strings.Contains(r.read("log"), "stopped") {
		t.Fatal("the prepared trial was not stopped")
	}
	if stopping != 1 {
		t.Fatalf("OnStopping ran %d times", stopping)
	}
	if len(got) != 1 || got[0].Detail != "Applying migration 1 of 1" {
		t.Fatalf("progress = %+v", got)
	}
	activate := r.read("activate")
	for _, want := range []string{`"type":"activate"`, `"trial":true`, `"updateId":"u1"`, `"targetVersion":"2.0.0"`, `"ownsDataRoot":true`} {
		if !strings.Contains(activate, want) {
			t.Fatalf("activate %q lacks %s", activate, want)
		}
	}
}

func TestProgressKeepsATrialAlivePastTheWindow(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	// Thirteen steps 100ms apart outlast the window.
	cfg := r.config(r.script(helloProgress, `i=0
while [ $i -lt 13 ]; do
	i=$((i+1))
	progress store.migrate "Applying migration $i of 13"
	sleep 0.1
done
printf '{"type":"prepared"}\n' >&4
serve_until_stopped`))
	cfg.Rule = StallRule{Window: stallTestWindow, Ceiling: time.Minute}
	started := time.Now()
	if err := RunTrial(context.Background(), cfg); err != nil {
		t.Fatalf("RunTrial: %v", err)
	}
	if elapsed := time.Since(started); elapsed <= stallTestWindow {
		t.Fatalf("the trial prepared after %s, inside the window, so the test proved nothing", elapsed)
	}
}

func TestHeartbeatsAloneDoNotKeepATrialAlive(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `progress store.migrate "Applying migration 3 of 7 add_index"
while :; do
	heartbeat store.migrate "Applying migration 3 of 7 add_index"
	sleep 0.1
done`))
	var heartbeats int
	var last startupprogress.Progress
	cfg.OnProgress = func(p startupprogress.Progress) {
		if p.UpdatedAt == last.UpdatedAt && p.AliveAt != last.AliveAt {
			heartbeats++
		}
		last = p
	}
	cfg.Rule = StallRule{Window: stallTestWindow, Ceiling: time.Minute}
	started := time.Now()
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.HasPrefix(reason, "the new version did not finish starting: no progress for ") ||
		!strings.Contains(reason, "in phase store.migrate (Applying migration 3 of 7 add_index)") {
		t.Fatalf("reason = %q, want no progress naming the phase and step", reason)
	}
	if elapsed := time.Since(started); elapsed > 3*stallTestWindow {
		t.Fatalf("the stall took %s to be noticed", elapsed)
	}
	if heartbeats == 0 {
		t.Fatal("no heartbeat reached OnProgress, so the test proved nothing")
	}
}

// A trial whose reports stop altogether, heartbeat included, stopped
// responding, which says more than no progress. The stall is judged a
// window after the last progress, so the trial is unresponsive then only
// if that progress was its last sign of life: a heartbeat sent after it
// would race the timer.
func TestATrialWhoseHeartbeatStopsStoppedResponding(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `progress store.migrate "Applying migration 3 of 7 add_index"
serve_until_stopped`))
	cfg.Rule = StallRule{Window: stallTestWindow, Ceiling: time.Minute}
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.HasPrefix(reason, "the new version did not finish starting: backend stopped responding for ") ||
		!strings.Contains(reason, "in phase store.migrate (Applying migration 3 of 7 add_index)") {
		t.Fatalf("reason = %q, want the stopped heartbeat named", reason)
	}
}

func TestASilentTrialStallsAtTheWindow(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `serve_until_stopped`))
	cfg.Rule = StallRule{Window: stallTestWindow, Ceiling: time.Minute}
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.Contains(reason, "reported no progress within "+stallTestWindow.String()) {
		t.Fatalf("reason = %q", reason)
	}
	if !strings.Contains(r.read("log"), "stopped") {
		t.Fatal("the stalled trial was not stopped")
	}
}

func TestTheCeilingEndsATrialThatReportsForever(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `i=0
while :; do
	i=$((i+1))
	progress store.migrate "step $i"
	sleep 0.05
done`))
	ceiling := stallTestWindow + stallTestWindow/2
	cfg.Rule = StallRule{Window: stallTestWindow, Ceiling: ceiling}
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.Contains(reason, "did not finish starting within "+ceiling.String()+" (last step: step") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestALegacyTrialGetsTheFixedBudget(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	// Progress frames from a child that did not claim the capability do not
	// extend its budget.
	cfg := r.config(r.script(helloLegacy, `while :; do
	progress store.migrate "step"
	sleep 0.05
done`))
	cfg.LegacyBudget = 500 * time.Millisecond
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.Contains(reason, "did not report prepared within 500ms") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestAFailedFrameIsTheRecordedReason(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `printf '{"type":"failed","reason":"database schema 90 is newer than this build knows (88)"}\n' >&4
exit 1`))
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if reason != "database schema 90 is newer than this build knows (88)" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestATrialThatExitsEarlyNamesTheExitStatus(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `exit 3`))
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.Contains(reason, "exited before it finished starting: exit status 3") {
		t.Fatalf("reason = %q", reason)
	}
}

// TestATrialFailureNamesItsLastStep: every way a trial fails carries the
// last step it reported, which the failure memory keeps; a report without a
// detail does not replace it.
func TestATrialFailureNamesItsLastStep(t *testing.T) {
	t.Parallel()
	const reported = `progress store.migrate "Applying migration 1 of 1"
heartbeat store.migrate ""
`
	for _, tc := range []struct {
		name, behavior, step string
	}{
		{"an exit", reported + `exit 3`, "Applying migration 1 of 1"},
		{"a failed frame", reported + `printf '{"type":"failed","reason":"disk I/O error"}\n' >&4
exit 1`, "Applying migration 1 of 1"},
		{"a stall", reported + `serve_until_stopped`, "Applying migration 1 of 1"},
		{"nothing reported", `exit 3`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTrialRig(t)
			cfg := r.config(r.script(helloProgress, tc.behavior))
			cfg.Rule = StallRule{Window: stallTestWindow, Ceiling: time.Minute}
			err := RunTrial(context.Background(), cfg)
			var failed *TrialFailedError
			if !errors.As(err, &failed) || failed.Step != tc.step {
				t.Fatalf("RunTrial = %#v, want the step %q", err, tc.step)
			}
		})
	}
}

func TestATrialThatCannotStartFails(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config("")
	cfg.Binary, cfg.Args = filepath.Join(r.dir, "missing"), nil
	reason := trialFailure(t, RunTrial(context.Background(), cfg))
	if !strings.Contains(reason, "did not start") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestCancellingATrialStopsItWithoutAVerdict(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	cfg := r.config(r.script(helloProgress, `note ready
serve_until_stopped`))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunTrial(ctx, cfg) }()
	waitForFile(t, filepath.Join(r.obs, "log"), "ready")
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunTrial = %v, want context.Canceled", err)
	}
	if !strings.Contains(r.read("log"), "stopped") {
		t.Fatal("the cancelled trial was not stopped")
	}
}

// The trial inherits the data root's lock, so the root stays locked until
// the trial exits even after the parent lets go of its own descriptor.
func TestTheTrialHoldsTheInheritedLockUntilItExits(t *testing.T) {
	t.Parallel()
	r := newTrialRig(t)
	lockPath := filepath.Join(r.dir, "backend.lock")
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	cfg := r.config(r.script(helloProgress, `note ready
serve_until_stopped`))
	cfg.Lock = lock
	started := make(chan struct{}, 1)
	logf := cfg.Log
	cfg.Log = func(format string, args ...any) {
		logf(format, args...)
		if strings.HasPrefix(format, "supervise: started version") {
			select {
			case started <- struct{}{}:
			default:
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunTrial(ctx, cfg) }()
	waitForFile(t, filepath.Join(r.obs, "log"), "ready")
	// Start reads the descriptor; closing it is ordered after that read only
	// through this receive, not through the child's file.
	<-started
	if got := strings.TrimSpace(r.read("lockenv")); got != "5" {
		t.Fatalf("the trial was told its lock is on %q", got)
	}
	if !strings.Contains(r.read("log"), "fd5-open") {
		t.Fatal("descriptor 5 was not open in the trial")
	}
	// The parent lets go; the trial still holds the open file description.
	if err := lock.Close(); err != nil {
		t.Errorf("close lock: %v", err)
	}
	if lockable(t, lockPath) {
		t.Fatal("the data root was unlocked while the trial ran")
	}
	cancel()
	<-done
	// The trial's last fork can hold the descriptor between its fork and
	// its exec, after the trial itself is reaped, so the lock is polled.
	waitfor.Within(t, time.Second, "the data root to unlock after the trial exited", func() bool {
		return lockable(t, lockPath)
	})
}

func lockable(t *testing.T, path string) bool {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		unlockAndClose(t, file)
		return true
	}
	if closeErr := file.Close(); closeErr != nil {
		t.Errorf("close %s: %v", path, closeErr)
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false
	}
	t.Fatalf("flock: %v", err)
	return false
}

// unlockAndClose drops file's flock, then closes it. A close alone keeps the
// lock while another descriptor shares the open file description, which a
// fork anywhere in the test binary copies until the child's exec.
func unlockAndClose(t *testing.T, file *os.File) {
	t.Helper()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		t.Errorf("unlock %s: %v", file.Name(), err)
	}
	if err := file.Close(); err != nil {
		t.Errorf("close %s: %v", file.Name(), err)
	}
}

func waitForFile(t *testing.T, path, want string) {
	t.Helper()
	waitfor.Within(t, 10*time.Second, fmt.Sprintf("%s to contain %q", path, want), func() bool {
		data, _ := os.ReadFile(path)
		return strings.Contains(string(data), want)
	})
}

func TestAdoptInheritedLockMakesTheDescriptorCloseOnExec(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close file: %v", err)
		}
	}()
	fd, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	// Dup clears close-on-exec, as exec does for an inherited descriptor.
	env := map[string]string{EnvInheritedLock: itoa(fd)}
	adopted, err := AdoptInheritedLock(func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		func(k string) error { delete(env, k); return nil })
	if err != nil || adopted == nil {
		t.Fatalf("AdoptInheritedLock = %v, %v", adopted, err)
	}
	defer func() {
		if err := adopted.Close(); err != nil {
			t.Errorf("close adopted: %v", err)
		}
	}()
	if _, still := env[EnvInheritedLock]; still {
		t.Fatal("the marker was left for children to inherit")
	}
	if !closeOnExec(t, fd) {
		t.Fatal("the adopted lock would leak into every process the trial starts")
	}

	none, err := AdoptInheritedLock(func(string) (string, bool) { return "", false }, nil)
	if none != nil || err != nil {
		t.Fatalf("no marker = %v, %v", none, err)
	}
	if _, err := AdoptInheritedLock(func(string) (string, bool) { return "987", true }, nil); err == nil {
		t.Fatal("a descriptor that is not open was adopted")
	}
}

// A refused descriptor is never wrapped, so it stays with whoever holds it.
// A dropped wrapper would close it when collected, under whatever file had
// reused its number by then.
func TestRefusedInheritedDescriptorsStayWithTheirOwner(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "not-a-pipe")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close file: %v", err)
		}
	}()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := read.Close(); err != nil {
			t.Errorf("close read: %v", err)
		}
	}()
	defer func() {
		if err := write.Close(); err != nil {
			t.Errorf("close write: %v", err)
		}
	}()
	pipeFD, fileFD := itoa(int(read.Fd())), itoa(int(file.Fd()))

	// The read end passes and the write end does not.
	if _, err := OpenChildChannel(func(string) (string, bool) { return pipeFD + "," + fileFD, true }, nil); err == nil {
		t.Fatal("a regular file was accepted as the channel's write end")
	}
	if _, err := OpenChildChannel(func(string) (string, bool) { return pipeFD + "," + pipeFD, true }, nil); err == nil {
		t.Fatal("one descriptor was accepted as both ends")
	}
	if _, err := AdoptInheritedLock(func(string) (string, bool) { return pipeFD, true }, nil); err == nil {
		t.Fatal("a pipe was adopted as the lock")
	}
	// A dropped *os.File closes from a finalizer, and the finalizer
	// goroutine signals nothing, so the collections are spaced in wall
	// time for any to run before the descriptors are checked.
	for range 3 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := file.Write([]byte("kept")); err != nil {
		t.Fatalf("the refused file was closed: %v", err)
	}
	if _, err := write.Write([]byte("x")); err != nil {
		t.Fatalf("the pipe lost its read end: %v", err)
	}
	if _, err := read.Read(make([]byte, 1)); err != nil {
		t.Fatalf("the refused read end was closed: %v", err)
	}
}

func dupFD(t *testing.T, file *os.File) int {
	t.Helper()
	fd, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func TestOpenChildChannelMakesTheChannelCloseOnExec(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := read.Close(); err != nil {
			t.Errorf("close read: %v", err)
		}
	}()
	defer func() {
		if err := write.Close(); err != nil {
			t.Errorf("close write: %v", err)
		}
	}()
	readFD, err := syscall.Dup(int(read.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	writeFD, err := syscall.Dup(int(write.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := OpenChildChannel(func(string) (string, bool) { return itoa(readFD) + "," + itoa(writeFD), true }, nil)
	if err != nil {
		t.Fatalf("OpenChildChannel: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close conn: %v", err)
		}
	}()
	if !closeOnExec(t, readFD) || !closeOnExec(t, writeFD) {
		t.Fatal("the channel would leak into every process the backend starts")
	}
}

func closeOnExec(t *testing.T, fd int) bool {
	t.Helper()
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("fcntl: %v", err)
	}
	return flags&unix.FD_CLOEXEC != 0
}

func itoa(n int) string { return strconv.Itoa(n) }
