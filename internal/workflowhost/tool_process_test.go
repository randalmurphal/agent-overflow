//go:build unix

package workflowhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/profile"
)

// toolProcessRun is one tool command started through startToolRun on the
// start watchdog fixture, whose timers the test fires by hand.
type toolProcessRun struct {
	fixture       *startWatchdogFixture
	key           engine.RunKey
	workspace     string
	narrativePath string
}

func startToolProcess(t *testing.T, fixture *startWatchdogFixture, argv []string, watchdog time.Duration) (*toolProcessRun, error) {
	t.Helper()
	return startToolProcessUnder(t, context.Background(), fixture, argv, watchdog)
}

func startToolProcessUnder(t *testing.T, ctx context.Context, fixture *startWatchdogFixture, argv []string, watchdog time.Duration) (*toolProcessRun, error) {
	t.Helper()
	run := &toolProcessRun{
		fixture:       fixture,
		key:           engine.RunKey{ItemID: fixture.itemID, PhaseID: fixture.phaseID, Attempt: 1},
		workspace:     t.TempDir(),
		narrativePath: filepath.Join(t.TempDir(), "attempt.md"),
	}
	envelopePath := filepath.Join(t.TempDir(), "envelope.json")
	// StopTools is registered after startToolProcess's temp dirs so cleanup
	// stops and reaps the command and finishes writing its narrative before
	// those directories are removed.
	t.Cleanup(fixture.runner.StopTools)
	phase := def.Phase{ID: fixture.phaseID, Driver: def.DriverTool, Shape: def.ShapeSingle}
	err := fixture.runner.startToolRun(ctx, workflowToolRun{
		workflowCompletion: workflowCompletion{
			key: run.key, narrativePath: run.narrativePath,
			workspace: run.workspace, projectPath: run.workspace,
		},
		label: fmt.Sprintf("phase %q", fixture.phaseID), contract: def.PhaseEnvelope(phase),
		binding: `command "probe"`, argv: argv,
		envelopePath: envelopePath,
		watchdog:     toolSilenceWindow(watchdog),
	}, func(outcome engine.Outcome) { fixture.outcomes <- outcome })
	return run, err
}

func (run *toolProcessRun) awaitOutcome(t *testing.T) engine.Outcome {
	t.Helper()
	select {
	case outcome := <-run.fixture.outcomes:
		return outcome
	case <-time.After(20 * time.Second):
		t.Fatal("the tool run reported no outcome")
		return engine.Outcome{}
	}
}

// awaitNarrative returns the narrative once the reaper wrote it. The start
// failure path writes it before startToolRun returns.
func (run *toolProcessRun) awaitNarrative(t *testing.T) string {
	t.Helper()
	var narrative string
	waitfor.Within(t, 20*time.Second, "the narrative at "+run.narrativePath, func() bool {
		data, err := os.ReadFile(run.narrativePath)
		narrative = string(data)
		return err == nil && len(data) > 0
	})
	return narrative
}

func (run *toolProcessRun) awaitFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(run.workspace, name)
	var written string
	waitfor.Within(t, 10*time.Second, "the command to write "+path, func() bool {
		data, err := os.ReadFile(path)
		written = string(data)
		return err == nil && strings.HasSuffix(written, "\n")
	})
	return strings.TrimSpace(written)
}

func (run *toolProcessRun) recordedPID(t *testing.T) int {
	t.Helper()
	pid, err := strconv.Atoi(run.awaitFile(t, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill process %d: %v", pid, err)
		}
	})
	return pid
}

func (run *toolProcessRun) registered() bool {
	run.fixture.runner.mu.Lock()
	defer run.fixture.runner.mu.Unlock()
	return run.fixture.runner.tools[workflowRunKey(run.key)] != nil
}

// toolProcessRunning reports a process that has not exited. An exited process
// nobody has reaped yet still answers signal 0.
func toolProcessRunning(pid int) bool {
	return syscall.Kill(pid, 0) == nil && !procutil.Exited(pid)
}

func awaitToolProcessExit(t *testing.T, pid int) {
	t.Helper()
	waitfor.Within(t, 10*time.Second, fmt.Sprintf("process %d to exit", pid), func() bool {
		return !toolProcessRunning(pid)
	})
}

func TestToolRunReportsAStartFailureFromStart(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	run, err := startToolProcess(t, fixture, []string{"/nonexistent/ao-tool-binary"}, time.Hour)
	want := `workflow runner: start tool phase "work" command ["/nonexistent/ao-tool-binary"]: ` +
		`fork/exec /nonexistent/ao-tool-binary: no such file or directory`
	if !errors.Is(err, engine.ErrSetupFailed) || !strings.Contains(err.Error(), want) {
		t.Fatalf("start error = %v, want a setup failure containing %q", err, want)
	}
	narrative := run.awaitNarrative(t)
	if !strings.Contains(narrative, "- Outcome: the command could not be started: fork/exec /nonexistent/ao-tool-binary: no such file or directory\n") {
		t.Fatalf("narrative did not record the start failure:\n%s", narrative)
	}
	if run.registered() {
		t.Fatal("a failed start left its attempt registered")
	}
	fixture.refuteOutcome("a failed start also reported an outcome")
}

// A process a command left running on purpose, with its output redirected
// away, survives the command, and the command's own exit is the result.
func TestToolRunKeepsAProcessTheCommandLeftRunning(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	run, err := startToolProcess(t, fixture,
		[]string{"/bin/sh", "-c", "sleep 60 >/dev/null 2>&1 & echo $! > pid; echo leader-done"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := run.awaitOutcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", outcome)
	}
	pid := run.recordedPID(t)
	if !toolProcessRunning(pid) {
		t.Fatal("the process the command left running was stopped")
	}
	narrative := run.awaitNarrative(t)
	if !strings.Contains(narrative, "- Outcome: the command exited\n- Exit code: 0\n") || !strings.Contains(narrative, "leader-done") {
		t.Fatalf("narrative:\n%s", narrative)
	}
	if run.registered() {
		t.Fatal("a finished attempt stayed registered")
	}
}

// A process left running that still holds the command's output means the
// output never completed: the attempt fails, and the process is left running.
func TestToolRunFailsACommandWhoseLeftoverHoldsItsOutput(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	run, err := startToolProcess(t, fixture,
		[]string{"/bin/sh", "-c", "sleep 60 & echo $! > pid; echo leader-done"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := run.awaitOutcome(t); outcome.Kind != engine.OutcomeExecutionFailure {
		t.Fatalf("outcome = %+v, want an execution failure", outcome)
	}
	pid := run.recordedPID(t)
	if !toolProcessRunning(pid) {
		t.Fatal("the process the command left running was stopped")
	}
	narrative := run.awaitNarrative(t)
	if !strings.Contains(narrative, "- Outcome: the process did not complete: procutil: a process the command left running still holds its output\n") {
		t.Fatalf("narrative:\n%s", narrative)
	}
}

// stoppableToolScript backgrounds a child that left the output pipe, records
// it, and answers SIGTERM with a clean exit: the shape whose exit status must
// never be read as the command's result. The loop exits if the test binary
// dies without stopping the group.
func stoppableToolScript() string {
	return fmt.Sprintf(`trap 'exit 0' TERM
sleep 60 >/dev/null 2>&1 &
child=$!
echo $child > pid
while kill -0 %d 2>/dev/null; do sleep 0.05; done
kill $child 2>/dev/null`, os.Getpid())
}

// Teardown stops the whole group, writes the narrative and reports nothing,
// and the same attempt can be started and stopped again.
func TestToolRunTeardownStopsTheGroupAndReportsNothing(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	for round := range 3 {
		run, err := startToolProcess(t, fixture, []string{"/bin/sh", "-c", stoppableToolScript()}, time.Hour)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		pid := run.recordedPID(t)
		if _, err := fixture.runner.Stop(context.Background(), run.key); err != nil {
			t.Fatalf("round %d: stop: %v", round, err)
		}
		if run.registered() {
			t.Fatalf("round %d: the stopped attempt stayed registered", round)
		}
		narrative := run.awaitNarrative(t)
		if !strings.Contains(narrative, "- Outcome: the process was killed by workflow teardown\n") {
			t.Fatalf("round %d: narrative:\n%s", round, narrative)
		}
		if strings.Contains(narrative, "Exit code") {
			t.Fatalf("round %d: a stopped command's exit status was recorded as its result:\n%s", round, narrative)
		}
		awaitToolProcessExit(t, pid)
		fixture.refuteOutcome("teardown reported an outcome")
	}
}

// The watchdog stops the group and parks the attempt as stalled.
func TestToolRunWatchdogStopsTheGroupAndReportsAStall(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	const watchdog = 50 * time.Millisecond
	// The command writes no output, so the silence the watchdog measures is
	// this clock's: it reads a full window once the test moves it.
	start := time.Now()
	var elapsed atomic.Int64
	fixture.runner.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	run, err := startToolProcess(t, fixture, []string{"/bin/sh", "-c", stoppableToolScript()}, watchdog)
	if err != nil {
		t.Fatal(err)
	}
	pid := run.recordedPID(t)
	elapsed.Store(int64(watchdog))
	fixture.awaitTimer(watchdog).fire()
	if outcome := run.awaitOutcome(t); outcome.Kind != engine.OutcomeStalled {
		t.Fatalf("outcome = %+v, want stalled", outcome)
	}
	narrative := run.awaitNarrative(t)
	if !strings.Contains(narrative, "- Outcome: the process was killed after 50ms without output") ||
		strings.Contains(narrative, "Exit code") {
		t.Fatalf("narrative:\n%s", narrative)
	}
	awaitToolProcessExit(t, pid)
	fixture.refuteOutcome("the stalled attempt reported twice")
}

// The application's life context ending stops the command without a stop
// reason. Its clean exit in answer to the signal is not a passed check.
func TestToolRunStoppedByTheLifeContextIsNotAResult(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	life, endLife := context.WithCancel(context.Background())
	defer endLife()
	fixture.host.lifeCtx = life
	run, err := startToolProcess(t, fixture, []string{"/bin/sh", "-c", stoppableToolScript()}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pid := run.recordedPID(t)
	endLife()
	if outcome := run.awaitOutcome(t); outcome.Kind != engine.OutcomeExecutionFailure {
		t.Fatalf("outcome = %+v, want an execution failure", outcome)
	}
	narrative := run.awaitNarrative(t)
	if !strings.Contains(narrative, "- Outcome: the process did not complete: it was stopped before it finished (exit code 0)\n") ||
		strings.Contains(narrative, "Exit code:") {
		t.Fatalf("narrative:\n%s", narrative)
	}
	awaitToolProcessExit(t, pid)
}

func TestWorkflowToolStopOutcomeSaysWhenTheProcessSurvived(t *testing.T) {
	if got := workflowToolStopOutcome("by workflow teardown", errors.New("signal: terminated")); got != "the process was killed by workflow teardown" {
		t.Fatalf("stopped outcome = %q", got)
	}
	survived := fmt.Errorf("wait: %w", procutil.ErrGroupSurvived)
	want := "the process was signaled by workflow teardown but could not be stopped and is still running"
	if got := workflowToolStopOutcome("by workflow teardown", survived); got != want {
		t.Fatalf("survived outcome = %q, want %q", got, want)
	}
}

func TestStopToolsReturnsOnlyOnceEveryToolProcessIsReapedAndRefusesLaterStarts(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	// The command answers SIGTERM slowly, so a stop that did not wait would
	// return with it still running and its narrative unwritten.
	run, err := startToolProcess(t, fixture, []string{"/bin/sh", "-c",
		fmt.Sprintf(`trap 'sleep 0.4; echo gone > done; exit 0' TERM; echo $$ > pid; while kill -0 %d 2>/dev/null; do sleep 0.05; done`, os.Getpid()),
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pid := run.recordedPID(t)

	fixture.runner.StopTools()

	if toolProcessRunning(pid) {
		t.Fatalf("StopTools returned with process %d still running", pid)
	}
	if data, err := os.ReadFile(filepath.Join(run.workspace, "done")); err != nil || string(data) != "gone\n" {
		t.Fatalf("the command did not finish its SIGTERM handler: %q, %v", data, err)
	}
	narrative, err := os.ReadFile(run.narrativePath)
	if err != nil || !strings.Contains(string(narrative), "- Outcome: the process was killed by workflow teardown\n") {
		t.Fatalf("StopTools returned before the narrative was written: %q, %v", narrative, err)
	}
	if run.registered() {
		t.Fatal("the stopped attempt is still registered")
	}

	fixture.runner.StopTools()
	spawns := fixture.host.processStarts.Load()
	later, err := startToolProcess(t, fixture, []string{"/bin/sh", "-c", `echo ran > ran`}, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "the app is shutting down") {
		t.Fatalf("a tool start after StopTools: %v", err)
	}
	if got := fixture.host.processStarts.Load(); got != spawns {
		t.Fatalf("the refused start reached the process spawn (%d spawns, want %d)", got, spawns)
	}
	if later.registered() {
		t.Fatal("the refused start registered an attempt")
	}
}

// A tool phase started through the runner arms the tool silence window, not
// the agent turn's: a build or test run can be quiet for longer than a
// streaming turn ever is. Precedence over the profile and phase is
// TestToolSilenceWindowPrecedenceAndDefault's.
func TestToolPhaseArmsTheToolSilenceWindow(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	fixture.runner.profiles = staticWorkflowProfileSource{value: &profile.Profile{
		Commands: map[string][]string{"verify": {"/bin/sh", "-c", stoppableToolScript()}},
	}}
	request := fixture.request(engine.FreshTurn())
	request.Phase = def.Phase{ID: fixture.phaseID, Driver: def.DriverTool, Shape: def.ShapeSingle, Command: "verify"}
	request.Workflow.Phases = []def.Phase{request.Phase}
	if err := <-fixture.start(request); err != nil {
		t.Fatal(err)
	}
	if timer := fixture.awaitTimer(60 * time.Minute); !timer.active {
		t.Fatal("the tool silence window is not armed")
	}
	fixture.mu.Lock()
	agentWindows := len(fixture.timers[15*time.Minute])
	fixture.mu.Unlock()
	if agentWindows != 0 {
		t.Fatal("a tool phase armed the agent turn's window")
	}
	if _, err := fixture.runner.Stop(context.Background(), request.Key); err != nil {
		t.Fatal(err)
	}
}

// newTestRunner's cleanup stops and reaps tool processes before the test ends,
// whether the tool is still running or Runner.Stop only began stopping it
// asynchronously (as TestToolPhaseArmsTheToolSilenceWindow does).
func TestNewTestRunnerStopsToolProcessesBeforeCleanupEnds(t *testing.T) {
	for _, stopBeforeReturn := range []bool{false, true} {
		name := "still running"
		if stopBeforeReturn {
			name = "after Stop"
		}
		t.Run(name, func(t *testing.T) {
			marks := t.TempDir()
			pidFile := filepath.Join(marks, "pid")
			ended := filepath.Join(marks, "ended")
			var pid int
			t.Cleanup(func() {
				if pid > 0 {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			})
			t.Run("runner", func(t *testing.T) {
				fixture := newStartWatchdogFixture(t)
				script := fmt.Sprintf(
					`trap 'sleep 0.2; echo gone > %q; exit 0' TERM; echo $$ > %q; while kill -0 %d 2>/dev/null; do sleep 0.05; done`,
					ended, pidFile, os.Getpid(),
				)
				fixture.runner.profiles = staticWorkflowProfileSource{value: &profile.Profile{
					Commands: map[string][]string{"verify": {"/bin/sh", "-c", script}},
				}}
				request := fixture.request(engine.FreshTurn())
				request.Phase = def.Phase{ID: fixture.phaseID, Driver: def.DriverTool, Shape: def.ShapeSingle, Command: "verify"}
				request.Workflow.Phases = []def.Phase{request.Phase}
				if err := <-fixture.start(request); err != nil {
					t.Fatal(err)
				}
				fixture.await("the tool process to write "+pidFile, func() bool {
					data, err := os.ReadFile(pidFile)
					if err != nil || !strings.HasSuffix(string(data), "\n") {
						return false
					}
					parsed, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
					if convErr != nil {
						t.Fatal(convErr)
					}
					pid = parsed
					return true
				})
				if stopBeforeReturn {
					if _, err := fixture.runner.Stop(t.Context(), request.Key); err != nil {
						t.Fatal(err)
					}
				}
			})
			if toolProcessRunning(pid) {
				t.Fatalf("newTestRunner cleanup returned with tool process %d still running", pid)
			}
			if data, err := os.ReadFile(ended); err != nil || string(data) != "gone\n" {
				t.Fatalf("newTestRunner cleanup returned before SIGTERM handler finished: %q, %v", data, err)
			}
		})
	}
}

// stopHeldArgv runs a command that traps the stop and exits only once the
// test creates "go" in its workspace, so a wait that returns before then
// returned before the command exited. It opens ready for writing once the
// trap is set: a file it creates, or a FIFO a reader waits on.
func stopHeldArgv(ready string) []string {
	return []string{"/bin/sh", "-c", `trap 'while [ ! -e go ]; do sleep 0.01; done; touch finished; exit 0' TERM
echo $$ > pid
: > "$1"
while :; do sleep 0.01; done`, "sh", ready}
}

func awaitStopHeldReady(t *testing.T, ready string) {
	t.Helper()
	waitfor.Within(t, 10*time.Second, "the command to trap the stop", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
}

// stopHeldFIFOReady reports whether the stopHeldArgv command set its trap
// within the timeout, its ready path being a FIFO. It does not fail the
// test, so a caller holding the runner lock can release it first.
func stopHeldFIFOReady(ready string, timeout time.Duration) bool {
	read := make(chan error, 1)
	go func() {
		_, err := os.ReadFile(ready)
		read <- err
	}()
	select {
	case err := <-read:
		return err == nil
	case <-time.After(timeout):
		// Opening the write end ends the reader's wait.
		if writer, err := os.OpenFile(ready, os.O_WRONLY, 0); err == nil {
			_ = writer.Close()
		}
		return false
	}
}

// releaseStopHeld lets the stopHeldArgv command exit and checks StopHosted
// then returns only once it has, leaving no claimed attempt behind.
func (run *toolProcessRun) releaseStopHeld(t *testing.T, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(run.workspace, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.fixture.runner.StopHosted(context.Background(), run.key); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(run.workspace, "finished")); err != nil {
		t.Fatalf("StopHosted returned before the command finished: %v", err)
	}
	if toolProcessRunning(pid) {
		t.Fatal("StopHosted returned while the command still ran")
	}
	run.fixture.runner.mu.Lock()
	left := len(run.fixture.runner.stoppedTools)
	run.fixture.runner.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d reaped attempts stayed claimed", left)
	}
	run.fixture.refuteOutcome("a stopped command reported an outcome")
}

func expiredContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// A start cancelled after it spawned the command stops the command itself;
// StopHosted after it still waits for that command's exit, so a stopped
// hosted element's worktree is final when the receipt reads it.
func TestStopHostedWaitsForTheCommandACancelledStartStopped(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	ready := filepath.Join(t.TempDir(), "ready")
	if err := syscall.Mkfifo(ready, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timers := fixture.runner.newTimer
	// The watchdog timer is armed after the spawn and before the start's
	// last cancellation check: the cancel lands in exactly that window. It
	// is armed under the runner lock, so the wait reports after the start.
	var trapped bool
	fixture.runner.newTimer = func(delay time.Duration, callback func()) Timer {
		trapped = stopHeldFIFOReady(ready, 10*time.Second)
		cancel()
		return timers(delay, callback)
	}
	run, err := startToolProcessUnder(t, ctx, fixture, stopHeldArgv(ready), time.Hour)
	if !trapped {
		t.Fatal("the command never trapped the stop")
	}
	if err == nil || !strings.Contains(err.Error(), "startup cancelled") {
		t.Fatalf("start err = %v, want a cancelled startup", err)
	}
	pid := run.recordedPID(t)
	if err := fixture.runner.StopHosted(expiredContext(), run.key); err == nil {
		t.Fatal("StopHosted returned nil while the command a cancelled start stopped still ran")
	}
	run.releaseStopHeld(t, pid)
}

// A StopHosted whose wait expired leaves the command claimed; the next one
// waits for the same exit rather than finding nothing to stop.
func TestStopHostedRetriedAfterItsWaitExpiredWaitsAgain(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	ready := filepath.Join(t.TempDir(), "ready")
	run, err := startToolProcess(t, fixture, stopHeldArgv(ready), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pid := run.recordedPID(t)
	awaitStopHeldReady(t, ready)
	for attempt := range 2 {
		if err := fixture.runner.StopHosted(expiredContext(), run.key); err == nil {
			t.Fatalf("stop %d returned nil while the command still ran", attempt+1)
		}
	}
	run.releaseStopHeld(t, pid)
}

// A stop that claims the attempt while its command is spawning, of a command
// that then fails to start, leaves no claimed attempt behind.
func TestToolRunStopDuringAFailedSpawnLeavesNothingClaimed(t *testing.T) {
	fixture := newStartWatchdogFixture(t)
	key := engine.RunKey{ItemID: fixture.itemID, PhaseID: fixture.phaseID, Attempt: 1}
	stops := make(chan error, 1)
	fixture.host.spawning = func() {
		if _, claimed := fixture.runner.stopToolAttempt(workflowRunKey(key), workflowToolTornDown); !claimed {
			stops <- errors.New("the spawning attempt was not registered")
			return
		}
		stops <- nil
	}
	run, err := startToolProcess(t, fixture, []string{"/nonexistent/ao-tool-binary"}, time.Hour)
	if !errors.Is(err, engine.ErrSetupFailed) {
		t.Fatalf("start err = %v, want a setup failure", err)
	}
	if err := <-stops; err != nil {
		t.Fatal(err)
	}
	fixture.runner.mu.Lock()
	left := len(fixture.runner.stoppedTools)
	fixture.runner.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d attempts stayed claimed after a failed spawn", left)
	}
	if err := fixture.runner.StopHosted(expiredContext(), run.key); err != nil {
		t.Fatalf("StopHosted after a failed spawn err = %v", err)
	}
	if run.registered() {
		t.Fatal("a failed start left its attempt registered")
	}
	fixture.refuteOutcome("a failed start reported an outcome")
}
