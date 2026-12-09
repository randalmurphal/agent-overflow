//go:build !windows

package shellrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/testutil/waitfor"
)

type recorder struct {
	mu      sync.Mutex
	events  []Event
	results []Result
	outputs []string
	finish  func(Result) error
}

func (r *recorder) emit(event Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recorder) finished(_ context.Context, result Result) error {
	data, err := os.ReadFile(result.OutputPath)
	r.mu.Lock()
	r.results = append(r.results, result)
	r.outputs = append(r.outputs, string(data))
	hook := r.finish
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		return hook(result)
	}
	return nil
}

func (r *recorder) snapshot() ([]Event, []Result, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...), append([]Result(nil), r.results...), append([]string(nil), r.outputs...)
}

func (r *recorder) terminal(t *testing.T) Event {
	t.Helper()
	var final Event
	waitfor.Until(t, "the terminal frame", func() bool {
		events, _, _ := r.snapshot()
		index := slices.IndexFunc(events, func(event Event) bool { return event.Phase == PhaseFinished })
		if index < 0 {
			return false
		}
		final = events[index]
		return true
	})
	return final
}

func newService(t *testing.T, rec *recorder, mutate func(*Config)) *Service {
	t.Helper()
	config := Config{
		Dir: filepath.Join(t.TempDir(), "captures"), Emit: rec.emit, Finish: rec.finished, Reaper: &groupWatch{},
		Context: t.Context,
	}
	if mutate != nil {
		mutate(&config)
	}
	service, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Stop)
	return service
}

func shellRequest(t *testing.T, runID, command string) Request {
	t.Helper()
	return Request{
		ThreadID: "thread-1", RunID: runID, Command: command, Dir: t.TempDir(),
		Shell: "/bin/sh", Env: []string{"PATH=" + os.Getenv("PATH")},
	}
}

func liveOutput(events []Event) string {
	var out strings.Builder
	for _, event := range events {
		if event.Phase == PhaseOutput {
			out.WriteString(event.Chunk)
		}
	}
	return out.String()
}

func TestRunDeliversOutputExitCodeAndOrderedFrames(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	state, err := service.Start(shellRequest(t, "run-1", "echo one; echo two 1>&2; exit 3"))
	if err != nil || state.State != StateRunning || state.Command != "echo one; echo two 1>&2; exit 3" {
		t.Fatalf("start: %+v %v", state, err)
	}
	final := rec.terminal(t)
	if final.State != StateSent || final.ExitCode != 3 || final.Error != "" {
		t.Fatalf("terminal frame: %+v", final)
	}
	events, results, outputs := rec.snapshot()
	if len(results) != 1 || results[0].ExitCode != 3 || results[0].TimedOut || results[0].Truncated {
		t.Fatalf("results: %+v", results)
	}
	if !strings.Contains(outputs[0], "one\n") || !strings.Contains(outputs[0], "two\n") {
		t.Fatalf("capture: %q", outputs[0])
	}
	if events[0].Phase != PhaseStarted || events[len(events)-1].Phase != PhaseFinished {
		t.Fatalf("frame order: %+v", events)
	}
	if live := liveOutput(events); live != outputs[0] {
		t.Fatalf("live output %q differs from capture %q", live, outputs[0])
	}
	var seq uint64
	for _, event := range events {
		if event.Phase == PhaseOutput {
			seq++
			if event.Seq != seq {
				t.Fatalf("output sequence %d at position %d", event.Seq, seq)
			}
		}
	}
	if _, err := os.Stat(results[0].OutputPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("capture retained after finish: %v", err)
	}
	if active := service.Active("thread-1"); len(active) != 0 {
		t.Fatalf("settled run still active: %+v", active)
	}
}

func TestStopDiscardsTheRun(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	if _, err := service.Start(shellRequest(t, "run-1", "echo started; sleep 60")); err != nil {
		t.Fatal(err)
	}
	waitActiveOutput(t, service, "started")
	if err := service.StopRun("thread-1", "other"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("stop of another run id: %v", err)
	}
	if err := service.StopRun("thread-1", "run-1"); err != nil {
		t.Fatal(err)
	}
	if final := rec.terminal(t); final.State != StateStopped {
		t.Fatalf("terminal frame: %+v", final)
	}
	if _, results, _ := rec.snapshot(); len(results) != 0 {
		t.Fatalf("stopped run was delivered: %+v", results)
	}
	if err := service.StopRun("thread-1", "run-1"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("second stop: %v", err)
	}
}

func waitActiveOutput(t *testing.T, service *Service, marker string) RunState {
	t.Helper()
	var state RunState
	waitfor.Until(t, fmt.Sprintf("output %q", marker), func() bool {
		active := service.Active("thread-1")
		if len(active) != 1 || !strings.Contains(active[0].Output, marker) {
			return false
		}
		state = active[0]
		return true
	})
	return state
}

func TestOneRunPerThreadAndRepeatedStartIsIdempotent(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	first, err := service.Start(shellRequest(t, "run-1", "echo started; sleep 60"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := waitActiveOutput(t, service, "started")
	if snapshot.OutputSeq == 0 || snapshot.RunID != "run-1" {
		t.Fatalf("snapshot: %+v", snapshot)
	}
	again, err := service.Start(shellRequest(t, "run-1", "echo started; sleep 60"))
	if err != nil || again.RunID != first.RunID || again.StartedAt != first.StartedAt {
		t.Fatalf("repeated start: %+v %v", again, err)
	}
	if _, err := service.Start(shellRequest(t, "run-2", "echo other")); !errors.Is(err, ErrBusy) {
		t.Fatalf("second command: %v", err)
	}
	other := shellRequest(t, "run-3", "echo other-thread")
	other.ThreadID = "thread-2"
	if _, err := service.Start(other); err != nil {
		t.Fatalf("another thread was refused: %v", err)
	}
	service.CancelThread("thread-1")
	if final := rec.terminal(t); final.Phase != PhaseFinished {
		t.Fatalf("terminal frame: %+v", final)
	}
}

func TestFinishFailureAndStartFailureReachTheTerminalFrame(t *testing.T) {
	t.Parallel()
	rec := &recorder{finish: func(Result) error { return errors.New("send refused") }}
	service := newService(t, rec, nil)
	if _, err := service.Start(shellRequest(t, "run-1", "echo hi")); err != nil {
		t.Fatal(err)
	}
	if final := rec.terminal(t); final.State != StateFailed || !strings.HasSuffix(final.Error, "was not sent: send refused") {
		t.Fatalf("finish failure frame: %+v", final)
	}

	rec2 := &recorder{}
	service2 := newService(t, rec2, nil)
	request := shellRequest(t, "run-1", "echo hi")
	request.Shell = "/nonexistent/ao-shell"
	if _, err := service2.Start(request); err != nil {
		t.Fatal(err)
	}
	final := rec2.terminal(t)
	if final.State != StateFailed || !strings.Contains(final.Error, "could not be started") {
		t.Fatalf("start failure frame: %+v", final)
	}
	if _, results, _ := rec2.snapshot(); len(results) != 0 {
		t.Fatalf("a command that never ran was delivered: %+v", results)
	}
}

func TestTimeoutDeliversWhatTheCommandPrinted(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	request := shellRequest(t, "run-1", "echo before; sleep 60")
	request.Timeout = 300 * time.Millisecond
	if _, err := service.Start(request); err != nil {
		t.Fatal(err)
	}
	if final := rec.terminal(t); final.State != StateSent {
		t.Fatalf("terminal frame: %+v", final)
	}
	_, results, outputs := rec.snapshot()
	if len(results) != 1 || !results[0].TimedOut || !strings.Contains(outputs[0], "before") {
		t.Fatalf("results=%+v outputs=%q", results, outputs)
	}
}

func TestStopJoinsRunsAndRefusesNewOnes(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	shutdown := errors.New("shutting down")
	service := newService(t, rec, func(config *Config) { config.ShutdownError = shutdown })
	if _, err := service.Start(shellRequest(t, "run-1", "echo started; sleep 60")); err != nil {
		t.Fatal(err)
	}
	waitActiveOutput(t, service, "started")
	service.Stop()
	events, results, _ := rec.snapshot()
	if last := events[len(events)-1]; last.Phase != PhaseFinished || last.State != StateStopped {
		t.Fatalf("stop returned before the run settled: %+v", last)
	}
	if len(results) != 0 {
		t.Fatalf("a run stopped by shutdown was delivered: %+v", results)
	}
	if _, err := service.Start(shellRequest(t, "run-2", "echo hi")); !errors.Is(err, shutdown) {
		t.Fatalf("start after stop: %v", err)
	}
}

func TestStartValidatesTheRequest(t *testing.T) {
	t.Parallel()
	service := newService(t, &recorder{}, nil)
	for name, mutate := range map[string]func(*Request){
		"empty command":  func(r *Request) { r.Command = "  \n" },
		"nul byte":       func(r *Request) { r.Command = "echo a\x00b" },
		"no thread":      func(r *Request) { r.ThreadID = "" },
		"no shell":       func(r *Request) { r.Shell = "" },
		"no directory":   func(r *Request) { r.Dir = "" },
		"path as run id": func(r *Request) { r.RunID = "../escape" },
		"dotted run id":  func(r *Request) { r.RunID = ".hidden" },
	} {
		request := shellRequest(t, "run-1", "echo hi")
		mutate(&request)
		if _, err := service.Start(request); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// A flood past the capture cap keeps the head, says how much it dropped and
// ends with the stream's own tail; live frames stay bounded and whole-rune.
func TestCaptureCapKeepsHeadMarkerAndTail(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	line := []byte(strings.Repeat("é", 511) + "\n")
	total := 0
	service := newService(t, rec, func(config *Config) {
		config.Run = func(_ context.Context, _ procutil.Reaper, command procutil.GroupCommand) (procutil.GroupOutcome, error) {
			_, _ = command.Output.Write([]byte("HEAD-MARK\n"))
			for total < CaptureLimitBytes+(1<<20) {
				// Split each line mid-rune to prove frames re-join them.
				_, _ = command.Output.Write(line[:101])
				_, _ = command.Output.Write(line[101:])
				total += len(line)
			}
			_, _ = command.Output.Write([]byte("TAIL-MARK\n"))
			return procutil.GroupOutcome{ExitCode: 0}, nil
		}
	})
	if _, err := service.Start(shellRequest(t, "run-1", "flood")); err != nil {
		t.Fatal(err)
	}
	if final := rec.terminal(t); final.State != StateSent {
		t.Fatalf("terminal frame: %+v", final)
	}
	events, results, outputs := rec.snapshot()
	if !results[0].Truncated {
		t.Fatal("truncation was not reported")
	}
	capture := outputs[0]
	if !strings.HasPrefix(capture, "HEAD-MARK\n") || !strings.HasSuffix(capture, "TAIL-MARK\n") {
		t.Fatalf("capture lost its head or tail: %q … %q", capture[:20], capture[len(capture)-20:])
	}
	if !strings.Contains(capture, "bytes of output omitted ...]") {
		t.Fatal("capture has no omission marker")
	}
	if len(capture) > CaptureLimitBytes+tailBytes+128 {
		t.Fatalf("capture is %d bytes", len(capture))
	}
	for _, event := range events {
		if event.Phase == PhaseOutput && !utf8.ValidString(event.Chunk) {
			t.Fatalf("frame %d splits a rune", event.Seq)
		}
	}
}

func TestNewClearsStaleCaptures(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "captures")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "old.log")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	service, err := New(Config{Dir: dir, Finish: func(context.Context, Result) error { return nil }, Reaper: &groupWatch{}, Context: t.Context})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale capture survived: %v", err)
	}
}

// A start that arrives again after its run settled is answered with how it
// settled, whether or not anything was delivered.
func TestARepeatedStartOfASettledRunIsAnsweredNotRun(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	marker := filepath.Join(t.TempDir(), "ran")
	sent := shellRequest(t, "run-sent", "echo once >> "+marker)
	if _, err := service.Start(sent); err != nil {
		t.Fatal(err)
	}
	rec.terminal(t)
	if again, err := service.Start(sent); err != nil || again.State != StateSent {
		t.Fatalf("repeat of a sent run: %+v %v", again, err)
	}

	stopped := shellRequest(t, "run-stopped", "echo once >> "+marker+"; echo started; sleep 60")
	if _, err := service.Start(stopped); err != nil {
		t.Fatal(err)
	}
	waitActiveOutput(t, service, "started")
	if err := service.StopRun("thread-1", "run-stopped"); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the stopped run to settle", func() bool { return !service.HasActive() })
	if again, err := service.Start(stopped); err != nil || again.State != StateStopped {
		t.Fatalf("repeat of a stopped run: %+v %v", again, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "once\nonce\n" {
		t.Fatalf("each command ran once, marker holds %q %v", data, err)
	}
}

// Stop answers for what it did: once the outcome is decided and the result is
// on its way, there is nothing left to stop.
func TestStopAfterTheOutcomeIsDecidedReportsNotRunning(t *testing.T) {
	t.Parallel()
	inFinish, release := make(chan struct{}), make(chan struct{})
	rec := &recorder{finish: func(Result) error {
		close(inFinish)
		<-release
		return nil
	}}
	service := newService(t, rec, nil)
	if _, err := service.Start(shellRequest(t, "run-1", "echo done")); err != nil {
		t.Fatal(err)
	}
	<-inFinish
	if err := service.StopRun("thread-1", "run-1"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("stop during delivery: %v", err)
	}
	close(release)
	if final := rec.terminal(t); final.State != StateSent {
		t.Fatalf("terminal frame: %+v", final)
	}
}

// Background processes are stopped with the command, and the output says so.
func TestLeftoverProcessesAreNamedInTheOutput(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	if _, err := service.Start(shellRequest(t, "run-1", "sleep 60 & echo started")); err != nil {
		t.Fatal(err)
	}
	if final := rec.terminal(t); final.State != StateSent {
		t.Fatalf("terminal frame: %+v", final)
	}
	_, _, outputs := rec.snapshot()
	if len(outputs) != 1 || outputs[0] != "started\n"+leftoversNotice {
		t.Fatalf("output: %q", outputs)
	}
}

// Removing a directory stops the commands running inside it, whichever
// thread they belong to, and no others.
func TestCancelDirStopsOnlyCommandsInsideTheDirectory(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	root := t.TempDir()
	inside, sibling := filepath.Join(root, "tree", "sub"), filepath.Join(root, "tree-other")
	for _, dir := range []string{inside, sibling} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	start := func(threadID, runID, dir string) {
		request := shellRequest(t, runID, "sleep 60")
		request.ThreadID, request.Dir = threadID, dir
		if _, err := service.Start(request); err != nil {
			t.Fatal(err)
		}
	}
	start("thread-inside", "run-inside", inside)
	start("thread-sibling", "run-sibling", sibling)
	if !service.HasActiveIn(filepath.Join(root, "tree")) || service.HasActiveIn(filepath.Join(root, "elsewhere")) {
		t.Fatal("HasActiveIn does not name exactly the directories CancelDir stops")
	}
	service.CancelDir(filepath.Join(root, "tree"))
	// CancelDir returns when the process group is gone. The run leaves the
	// registry when it settles, which the terminal frame follows.
	if final := rec.terminal(t); final.RunID != "run-inside" || final.State != StateStopped {
		t.Fatalf("terminal frame: %+v", final)
	}
	if service.HasActiveIn(filepath.Join(root, "tree")) {
		t.Fatal("HasActiveIn still reports the stopped command")
	}
	if service.ActiveRunID("thread-inside") != "" {
		t.Fatal("the command inside the directory is still registered as running")
	}
	if service.ActiveRunID("thread-sibling") != "run-sibling" {
		t.Fatal("a command in a sibling directory was stopped")
	}
}

// A command the kill could not end is reported as still running, even to the
// person who pressed Stop.
func TestACommandThatSurvivesTheKillIsReported(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, func(config *Config) {
		config.Run = func(ctx context.Context, _ procutil.Reaper, _ procutil.GroupCommand) (procutil.GroupOutcome, error) {
			<-ctx.Done()
			return procutil.GroupOutcome{ExitCode: -1, Leftovers: true}, procutil.ErrGroupSurvived
		}
	})
	if _, err := service.Start(shellRequest(t, "run-1", "sudo tail -f /dev/null")); err != nil {
		t.Fatal(err)
	}
	if err := service.StopRun("thread-1", "run-1"); err != nil {
		t.Fatal(err)
	}
	if final := rec.terminal(t); final.State != StateFailed || !strings.Contains(final.Error, "still running") {
		t.Fatalf("terminal frame: %+v", final)
	}
	// Leftovers that outlived the kill are not said to be stopped.
	events, _, _ := rec.snapshot()
	for _, event := range events {
		if strings.Contains(event.Chunk, strings.TrimSpace(leftoversNotice)) {
			t.Fatalf("output %q says the surviving leftovers were stopped", event.Chunk)
		}
	}
}

// groupWatch is a procutil.Reaper that records the groups it watched and
// released.
type groupWatch struct {
	mu       sync.Mutex
	watched  []int
	released []int
}

func (w *groupWatch) Watch(pgid int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.watched = append(w.watched, pgid)
}

func (w *groupWatch) Release(pgid int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.released = append(w.released, pgid)
}

func (w *groupWatch) snapshot() ([]int, []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int(nil), w.watched...), append([]int(nil), w.released...)
}

// A run's process group is handed to the host's orphan reaper while the
// command runs and taken back once the group is gone, whether the command
// exits or is stopped.
func TestARunsGroupIsWatchedWhileItRuns(t *testing.T) {
	t.Parallel()
	for _, stop := range []bool{false, true} {
		watch := &groupWatch{}
		rec := &recorder{}
		service := newService(t, rec, func(config *Config) {
			config.Reaper = watch
		})
		command := "echo started"
		if stop {
			command = "echo started; sleep 60"
		}
		if _, err := service.Start(shellRequest(t, "run-1", command)); err != nil {
			t.Fatal(err)
		}
		if stop {
			waitActiveOutput(t, service, "started")
			watched, released := watch.snapshot()
			if len(watched) != 1 || len(released) != 0 {
				t.Fatalf("while running: watched %v, released %v", watched, released)
			}
			if group, err := syscall.Getpgid(watched[0]); err != nil || group != watched[0] {
				t.Fatalf("watched %d: group %d %v, want the running command's own group", watched[0], group, err)
			}
			if err := service.StopRun("thread-1", "run-1"); err != nil {
				t.Fatal(err)
			}
		}
		rec.terminal(t)
		watched, released := watch.snapshot()
		if len(watched) != 1 || len(released) != 1 || released[0] != watched[0] {
			t.Fatalf("stop=%v: watched %v, released %v, want the one group watched and released", stop, watched, released)
		}
	}
}

// A service is not built without a reaper to end its commands with the host.
func TestANewServiceRequiresAReaper(t *testing.T) {
	t.Parallel()
	_, err := New(Config{Dir: t.TempDir(), Finish: func(context.Context, Result) error { return nil }, Context: t.Context})
	if err == nil || !strings.Contains(err.Error(), "reaper") {
		t.Fatalf("New without a reaper: %v", err)
	}
}

// A service is not built without the host lifetime that stops its commands.
func TestANewServiceRequiresALifetimeContext(t *testing.T) {
	t.Parallel()
	_, err := New(Config{Dir: t.TempDir(), Finish: func(context.Context, Result) error { return nil }, Reaper: &groupWatch{}})
	if err == nil || !strings.Contains(err.Error(), "lifetime context") {
		t.Fatalf("New without a lifetime context: %v", err)
	}
}

// Two runs with one id cannot share a capture: the second fails, and the
// first keeps its output.
func TestAFailedRunDoesNotRemoveAnotherRunsCapture(t *testing.T) {
	t.Parallel()
	rec := &recorder{}
	service := newService(t, rec, nil)
	// The first run ends only once the second has failed, however slow the
	// machine is. Start returns once the second run is registered; it meets
	// the first run's capture later, on its own goroutine.
	release := filepath.Join(t.TempDir(), "release")
	first := shellRequest(t, "run-shared", fmt.Sprintf("echo first; until [ -e %s ]; do kill -0 %d 2>/dev/null || exit 1; sleep 0.05; done; echo done", release, os.Getpid()))
	if _, err := service.Start(first); err != nil {
		t.Fatal(err)
	}
	waitActiveOutput(t, service, "first")
	second := shellRequest(t, "run-shared", "echo second")
	second.ThreadID = "thread-2"
	if _, err := service.Start(second); err != nil {
		t.Fatal(err)
	}
	var secondEnd Event
	waitfor.Until(t, "the second run to end", func() bool {
		events, _, _ := rec.snapshot()
		index := slices.IndexFunc(events, func(event Event) bool {
			return event.ThreadID == "thread-2" && event.Phase == PhaseFinished
		})
		if index < 0 {
			return false
		}
		secondEnd = events[index]
		return true
	})
	if secondEnd.State != StateFailed {
		t.Fatalf("the second run ended %s, want failed: %+v", secondEnd.State, secondEnd)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the runs to settle", func() bool { return !service.HasActive() })
	_, results, outputs := rec.snapshot()
	if len(results) != 1 || results[0].ThreadID != "thread-1" || outputs[0] != "first\ndone\n" {
		t.Fatalf("delivered: %+v %q", results, outputs)
	}
}

// The process that started a command is gone after a restart, and with it the
// memory of how the command ended. A start repeated with the same id is
// refused, whether the command finished, or was cut short by the shutdown.
func TestAStartRepeatedAfterARestartIsRefusedNotRun(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "captures")
	ran := filepath.Join(t.TempDir(), "ran")
	rec := &recorder{}
	first := newService(t, rec, func(config *Config) { config.Dir = dir })
	done := shellRequest(t, "run-done", "echo once >> "+ran)
	if _, err := first.Start(done); err != nil {
		t.Fatal(err)
	}
	rec.terminal(t)
	live := shellRequest(t, "run-live", "echo once >> "+ran+"; echo started; sleep 60")
	if _, err := first.Start(live); err != nil {
		t.Fatal(err)
	}
	waitActiveOutput(t, first, "started")
	first.Stop()

	// Twice: the memory outlives more than one restart.
	for restart := 1; restart <= 2; restart++ {
		service := newService(t, &recorder{}, func(config *Config) { config.Dir = dir })
		for _, request := range []Request{done, live} {
			if state, err := service.Start(request); !errors.Is(err, ErrStartedBeforeRestart) {
				t.Fatalf("restart %d: repeat of %s: %+v %v", restart, request.RunID, state, err)
			}
		}
		if service.HasActive() {
			t.Fatalf("restart %d: a refused start registered a run", restart)
		}
		service.Stop()
	}
	if data, err := os.ReadFile(ran); err != nil || string(data) != "once\nonce\n" {
		t.Fatalf("each command ran once, the file holds %q %v", data, err)
	}

	// The person asks again: a new id is a new command.
	again := &recorder{}
	service := newService(t, again, func(config *Config) { config.Dir = dir })
	fresh := done
	fresh.RunID = "run-fresh"
	if _, err := service.Start(fresh); err != nil {
		t.Fatal(err)
	}
	if terminal := again.terminal(t); terminal.State != StateSent {
		t.Fatalf("the new run: %+v", terminal)
	}
	if data, err := os.ReadFile(ran); err != nil || string(data) != "once\nonce\nonce\n" {
		t.Fatalf("the new run did not run, the file holds %q %v", data, err)
	}
}

// A command whose start cannot be recorded could run twice across a restart,
// so it is not started.
func TestACommandIsNotStartedWhenItsStartCannotBeRecorded(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "captures")
	rec := &recorder{}
	service := newService(t, rec, func(config *Config) { config.Dir = dir })
	markers := filepath.Join(dir, startedMarkersDir)
	if err := os.RemoveAll(markers); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markers, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	if _, err := service.Start(shellRequest(t, "run-1", "echo once >> "+ran)); err != nil {
		t.Fatal(err)
	}
	terminal := rec.terminal(t)
	if terminal.State != StateFailed || !strings.Contains(terminal.Error, "Could not record that the command started") {
		t.Fatalf("terminal frame: %+v", terminal)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran: %v", err)
	}
	if service.HasActive() {
		t.Fatal("the failed run is still registered")
	}
}

func TestNewReplacesAMarkersDirectoryThatIsNotADirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "captures")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, startedMarkersDir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	service := newService(t, rec, func(config *Config) { config.Dir = dir })
	if _, err := service.Start(shellRequest(t, "run-1", "true")); err != nil {
		t.Fatal(err)
	}
	if terminal := rec.terminal(t); terminal.State != StateSent {
		t.Fatalf("terminal frame: %+v", terminal)
	}
	if _, err := os.Stat(filepath.Join(dir, startedMarkersDir, "run-1")); err != nil {
		t.Fatalf("the run left no marker: %v", err)
	}
}

func TestStartedMarkersKeepOnlyTheNewest(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "started")
	if err := os.MkdirAll(filepath.Join(dir, "a-directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	// Oldest first, in an order the names do not share.
	for i, runID := range []string{"c", "a", "e", "b", "d", ".hidden"} {
		path := filepath.Join(dir, runID)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		at := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	markers, earlier, err := loadStartedMarkers(dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(earlier) != 3 || !earlier["e"] || !earlier["b"] || !earlier["d"] {
		t.Fatalf("earlier = %v, want the three newest", earlier)
	}
	present := func() string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return strings.Join(names, " ")
	}
	if got := present(); got != ".hidden a-directory b d e" {
		t.Fatalf("after load: %q", got)
	}
	for _, runID := range []string{"f", "g"} {
		if err := markers.add(runID); err != nil {
			t.Fatal(err)
		}
	}
	if got := present(); got != ".hidden a-directory d f g" {
		t.Fatalf("after two more starts: %q", got)
	}
}

// The marker is on disk, whole and under its own name, before the command's
// process exists: a crash after the process started must find it.
func TestTheStartIsRecordedBeforeTheCommandRuns(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "captures")
	markers := filepath.Join(dir, startedMarkersDir)
	recorded := make(chan string, 1)
	rec := &recorder{}
	service := newService(t, rec, func(config *Config) {
		config.Dir = dir
		config.Run = func(ctx context.Context, reaper procutil.Reaper, command procutil.GroupCommand) (procutil.GroupOutcome, error) {
			entries, err := os.ReadDir(markers)
			if err != nil {
				return procutil.GroupOutcome{ExitCode: -1}, err
			}
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			recorded <- strings.Join(names, " ")
			return procutil.RunGroup(ctx, reaper, command)
		}
	})
	if _, err := service.Start(shellRequest(t, "run-1", "true")); err != nil {
		t.Fatal(err)
	}
	if got := <-recorded; got != "run-1" {
		t.Fatalf("the markers directory held %q when the command started, want the run's marker alone", got)
	}
	if terminal := rec.terminal(t); terminal.State != StateSent {
		t.Fatalf("terminal frame: %+v", terminal)
	}
}
