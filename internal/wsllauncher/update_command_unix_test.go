//go:build !windows

package wsllauncher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/testutil/mockexec"
)

// fakeWSL stands in for wsl.exe: it checks the `-d <distro> --exec` prefix
// and runs the rest of the argv, so a signal the runner sends with `kill`
// reaches the real process. The payload, a script written by the test, runs
// under /bin/sh rather than being executed: macOS assesses an executable on
// its first exec, which takes from 150ms to over a second for a file written
// moments before, and the runner's stall clock is already running.
type fakeWSL struct {
	t     *testing.T
	mu    sync.Mutex
	calls [][]string
}

func (f *fakeWSL) runner(ctx context.Context, name string, args ...string) *exec.Cmd {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{name}, args...))
	f.mu.Unlock()
	if name != "wsl.exe" || len(args) < 4 || args[0] != "-d" || args[1] != "Ubuntu" || args[2] != "--exec" {
		f.t.Errorf("unexpected wsl.exe argv %q %q", name, args)
		return exec.CommandContext(ctx, "false")
	}
	if isScript(f.t, args[3]) {
		return exec.CommandContext(ctx, "/bin/sh", args[3:]...)
	}
	return exec.CommandContext(ctx, args[3], args[4:]...)
}

func isScript(t *testing.T, path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close %s: %v", path, err)
		}
	}()
	head := make([]byte, 2)
	n, _ := file.Read(head)
	return string(head[:n]) == "#!"
}

func (f *fakeWSL) signals() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, call := range f.calls {
		if len(call) >= 6 && call[4] == "kill" {
			out = append(out, call[5])
		}
	}
	return out
}

// commandScript writes a payload that runs body with an `ev` helper for
// report lines.
func commandScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-overflow")
	script := "#!/bin/sh\nN=0\nev() { printf '" + supervise.UpdateEventPrefix + "%s\\n' \"$1\"; }\n" + body + "\n"
	mockexec.WriteFile(t, path, []byte(script), 0o755)
	return path
}

const (
	startedLine = `ev "{\"type\":\"started\",\"pid\":$$}"`
	// N is the reporter's clock: a heartbeat advances only aliveAt, a
	// progress report both.
	heartbeatLine = `N=$((N+1)); ev "{\"type\":\"progress\",\"progress\":{\"phase\":\"store.open\",\"detail\":\"Opening the database\",\"updatedAt\":1,\"aliveAt\":$N}}"`
	progressLine  = `N=$((N+1)); ev "{\"type\":\"progress\",\"progress\":{\"phase\":\"update.snapshot\",\"detail\":\"Backing up the database\",\"updatedAt\":$N,\"aliveAt\":$N}}"`
	failOnTerm    = `trap 'ev "{\"type\":\"result\",\"outcome\":\"failed\",\"reason\":\"the trial was interrupted\"}"; exit 1' TERM`
)

// stallTestWindow is the window of a test that exercises the stall rule. A
// scripted command reports within tens of milliseconds and paces its
// reports at 100ms or less, so neither approaches it.
const stallTestWindow = time.Second

func testRunner(f *fakeWSL, rule supervise.StallRule) UpdateCommandRunner {
	return UpdateCommandRunner{
		Distro: "Ubuntu", Command: f.runner, Rule: rule,
		TermGrace: 2 * time.Second, KillGrace: 2 * time.Second,
		Logf: func(string, ...any) {},
	}
}

func TestUpdateCommandRunnerReturnsTheResult(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, startedLine+"\n"+progressLine+"\necho a log line\nev '{\"type\":\"result\",\"outcome\":\"ok\"}'")
	var details []string
	result, err := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second}).Run(
		t.Context(), payload, supervise.UpdateSnapshotCommand, []string{"--id", "u1"},
		func(p startupprogress.Progress) { details = append(details, p.Detail) })
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != supervise.UpdateOutcomeOK {
		t.Fatalf("result = %+v", result)
	}
	if strings.Join(details, "|") != "Backing up the database" {
		t.Fatalf("progress = %q", details)
	}
	want := []string{"wsl.exe", "-d", "Ubuntu", "--exec", payload, supervise.UpdateSnapshotCommand, "--id", "u1"}
	if strings.Join(f.calls[0], " ") != strings.Join(want, " ") {
		t.Fatalf("argv = %q, want %q", f.calls[0], want)
	}
}

func TestUpdateCommandRunnerStopsACommandThatOnlyHeartbeats(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, failOnTerm+"\n"+startedLine+"\nwhile "+testParentAlive()+"; do "+heartbeatLine+"; sleep 0.05; done")
	var heartbeats int
	_, err := testRunner(f, supervise.StallRule{Window: stallTestWindow, Ceiling: 10 * time.Second}).Run(
		t.Context(), payload, supervise.UpdateTrialRunCommand, nil,
		func(startupprogress.Progress) { heartbeats++ })
	var stopped *UpdateCommandStoppedError
	if !errors.As(err, &stopped) {
		t.Fatalf("err = %v, want a stop", err)
	}
	if !strings.HasPrefix(stopped.Reason, "the "+supervise.UpdateTrialRunCommand+" step did not finish: no progress for ") ||
		!strings.Contains(stopped.Reason, "in phase store.open (Opening the database)") {
		t.Fatalf("reason = %q", stopped.Reason)
	}
	if stopped.Result == nil || stopped.Result.Outcome != supervise.UpdateOutcomeFailed {
		t.Fatalf("the result reported while stopping was lost: %+v", stopped.Result)
	}
	if heartbeats == 0 {
		t.Fatal("heartbeats were not delivered")
	}
	if got := f.signals(); len(got) != 1 || got[0] != "-TERM" {
		t.Fatalf("signals = %q, want one SIGTERM", got)
	}
}

// TestUpdateCommandRunnerJudgesAQuietOrSilentCommand: a command whose
// reports stop is stopped as having stopped responding, in its last phase;
// one that never reports is stopped as silent.
func TestUpdateCommandRunnerJudgesAQuietOrSilentCommand(t *testing.T) {
	for _, c := range []struct {
		name, body, reason, phase string
	}{
		{"quiet", startedLine + "\n" + progressLine + "\nwhile " + testParentAlive() + "; do sleep 0.05; done",
			"the " + supervise.UpdateTrialRunCommand + " step did not finish: backend stopped responding for ",
			"in phase update.snapshot (Backing up the database)"},
		{"silent", startedLine + "\nwhile " + testParentAlive() + "; do sleep 0.05; done",
			"the " + supervise.UpdateTrialRunCommand + " step reported nothing within " + stallTestWindow.String(), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeWSL{t: t}
			payload := commandScript(t, failOnTerm+"\n"+c.body)
			_, err := testRunner(f, supervise.StallRule{Window: stallTestWindow, Ceiling: 10 * time.Second}).Run(
				t.Context(), payload, supervise.UpdateTrialRunCommand, nil, func(startupprogress.Progress) {})
			var stopped *UpdateCommandStoppedError
			if !errors.As(err, &stopped) {
				t.Fatalf("err = %v, want a stop", err)
			}
			if !strings.HasPrefix(stopped.Reason, c.reason) || !strings.Contains(stopped.Reason, c.phase) {
				t.Fatalf("reason = %q, want %q ... %q", stopped.Reason, c.reason, c.phase)
			}
		})
	}
}

func TestUpdateCommandRunnerKeepsACommandThatReportsProgress(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, startedLine+"\ni=0\nwhile [ $i -lt 10 ]; do "+progressLine+"; sleep 0.1; i=$((i+1)); done\nev '{\"type\":\"result\",\"outcome\":\"ok\"}'")
	result, err := testRunner(f, supervise.StallRule{Window: stallTestWindow, Ceiling: 10 * time.Second}).Run(
		t.Context(), payload, supervise.UpdateSnapshotCommand, nil, nil)
	if err != nil || result.Outcome != supervise.UpdateOutcomeOK {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if got := f.signals(); len(got) != 0 {
		t.Fatalf("a progressing command was signalled: %q", got)
	}
}

func TestUpdateCommandRunnerStopsAtTheCeiling(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, failOnTerm+"\n"+startedLine+"\nwhile "+testParentAlive()+"; do "+progressLine+"; sleep 0.05; done")
	_, err := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 500 * time.Millisecond}).Run(
		t.Context(), payload, supervise.UpdateTrialRunCommand, nil, nil)
	var stopped *UpdateCommandStoppedError
	if !errors.As(err, &stopped) || !strings.Contains(stopped.Reason, "did not finish within 500ms") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpdateCommandRunnerEscalatesToSIGKILL(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, "trap '' TERM\n"+startedLine+"\nwhile "+testParentAlive()+"; do "+heartbeatLine+"; sleep 0.05; done")
	runner := testRunner(f, supervise.StallRule{Window: stallTestWindow, Ceiling: 10 * time.Second})
	runner.TermGrace = 300 * time.Millisecond
	started := time.Now()
	_, err := runner.Run(t.Context(), payload, supervise.UpdateTrialRunCommand, nil, nil)
	var stopped *UpdateCommandStoppedError
	if !errors.As(err, &stopped) {
		t.Fatalf("err = %v", err)
	}
	if got := f.signals(); len(got) != 2 || got[0] != "-TERM" || got[1] != "-KILL" {
		t.Fatalf("signals = %q, want SIGTERM then SIGKILL", got)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the stop took %s", elapsed)
	}
}

func TestUpdateCommandRunnerKillsWSLWhenThePIDIsUnknown(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, "exec sleep 30")
	started := time.Now()
	_, err := testRunner(f, supervise.StallRule{Window: stallTestWindow, Ceiling: 10 * time.Second}).Run(
		t.Context(), payload, supervise.UpdateSnapshotCommand, nil, nil)
	var stopped *UpdateCommandStoppedError
	if !errors.As(err, &stopped) {
		t.Fatalf("err = %v", err)
	}
	if got := f.signals(); len(got) != 0 {
		t.Fatalf("signals = %q, want none without a pid", got)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the stop took %s", elapsed)
	}
}

func TestUpdateCommandRunnerFailsACommandWithoutAResult(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, startedLine+"\nexit 3")
	_, err := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second}).Run(
		t.Context(), payload, supervise.UpdateRestoreCommand, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "exited without a result") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpdateCommandRunnerStopsOnCancel(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, failOnTerm+"\n"+startedLine+"\nwhile "+testParentAlive()+"; do "+progressLine+"; sleep 0.05; done")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Cancelled once the command has reported, so its pid is known.
	_, err := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second}).Run(
		ctx, payload, supervise.UpdateTrialRunCommand, nil, func(startupprogress.Progress) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := f.signals(); len(got) != 1 || got[0] != "-TERM" {
		t.Fatalf("signals = %q", got)
	}
}

func TestUpdatePayloadsCommitAndRemove(t *testing.T) {
	f := &fakeWSL{t: t}
	dir := t.TempDir()
	record := supervise.LauncherRecord{
		Distro:        "Ubuntu",
		StablePayload: filepath.Join(dir, "agent-overflow"),
		StagedPayload: filepath.Join(dir, "agent-overflow.update-u1"),
	}
	write := func(path, contents string) {
		t.Helper()
		mockexec.WriteFile(t, path, []byte(contents), 0o755)
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write(record.StablePayload, "old")
	write(record.StagedPayload, "new")
	payloads := UpdatePayloads{Runner: UpdateCommandRunner{Command: f.runner}}
	for range 2 {
		if err := payloads.CommitPayload(t.Context(), record); err != nil {
			t.Fatal(err)
		}
		if got := read(record.StablePayload); got != "new" {
			t.Fatalf("stable = %q after commit", got)
		}
		if _, err := os.Stat(record.StagedPayload); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged payload remains: %v", err)
		}
	}
	write(record.StagedPayload, "newer")
	for range 2 {
		if err := payloads.RemoveStagedPayload(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(record.StagedPayload); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged payload remains: %v", err)
	}
	if got := read(record.StablePayload); got != "new" {
		t.Fatalf("removing the staged payload touched the stable one: %q", got)
	}
}

func TestUpdatePayloadsPreflight(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := commandScript(t, `echo "a log line"; echo '{"protocolVersion":1,"version":"2.0.0"}'`)
	answer, err := UpdatePayloads{Runner: UpdateCommandRunner{Command: f.runner}}.Preflight(t.Context(), "Ubuntu", payload)
	if err != nil || answer.Version != "2.0.0" || answer.ProtocolVersion != 1 {
		t.Fatalf("preflight = %+v, %v", answer, err)
	}
}

// diagnosticScript is a payload that writes raw to its stderr, as wsl.exe
// writes its own errors, and then runs body.
func diagnosticScript(t *testing.T, raw, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "diagnostic")
	mockexec.WriteFile(t, path, []byte(raw), 0o600)
	return commandScript(t, "cat '"+path+"' >&2\n"+body)
}

// logLines collects a runner's log.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) count(want string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, want) {
			n++
		}
	}
	return n
}

// TestUpdateCommandRunnerLogsWhyAFastExitFailed: what wsl.exe wrote right
// before it exited is in the log, decoded, by the time Run returns.
func TestUpdateCommandRunnerLogsWhyAFastExitFailed(t *testing.T) {
	f := &fakeWSL{t: t}
	var reason strings.Builder
	for range 2000 {
		reason.WriteString("Catastrophic failure\r\n")
	}
	var logged logLines
	runner := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second})
	runner.Logf = logged.logf
	_, err := runner.Run(t.Context(), diagnosticScript(t, utf16LE(reason.String()), "exit 1"), supervise.UpdateRestoreCommand, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "exited without a result: exit status 1") {
		t.Fatalf("err = %v", err)
	}
	if n := logged.count(supervise.UpdateRestoreCommand + " stderr: Catastrophic failure"); n != 2000 {
		t.Fatalf("%d of 2000 lines logged", n)
	}
}

// TestUpdateCommandRunnerReturnsWhileStderrIsHeldOpen: a process the command
// left behind delays its result by the grace, not for as long as it runs.
func TestUpdateCommandRunnerReturnsWhileStderrIsHeldOpen(t *testing.T) {
	f := &fakeWSL{t: t}
	var logged logLines
	runner := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second})
	runner.Logf, runner.StderrGrace = logged.logf, 10*time.Millisecond
	payload := commandScript(t, startedLine+"\n(while "+testParentAlive()+"; do sleep 0.05; done) >/dev/null &\nev '{\"type\":\"result\",\"outcome\":\"ok\"}'")
	result, err := runner.Run(t.Context(), payload, supervise.UpdateSnapshotCommand, nil, nil)
	if err != nil || result.Outcome != supervise.UpdateOutcomeOK {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if logged.count("its stderr is still open") != 1 {
		t.Fatalf("log = %q", logged.lines)
	}
}

// failingOnce is a payload body that exits with nothing on stdout the first
// time it runs, and succeeds the second.
func failingOnce(t *testing.T) string {
	ran := filepath.Join(t.TempDir(), "ran")
	return "if [ ! -e '" + ran + "' ]; then : >'" + ran + "'; echo 'not ready'; exit 1; fi\n" +
		startedLine + "\nev '{\"type\":\"result\",\"outcome\":\"ok\"}'"
}

func TestUpdateCommandRunnerRetriesADiscardThatReportedNothing(t *testing.T) {
	f := &fakeWSL{t: t}
	runner := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second})
	runner.RetryDelay = time.Millisecond
	payload := diagnosticScript(t, utf16LE("The service is not ready\r\n"), failingOnce(t))
	result, err := runner.Run(t.Context(), payload, supervise.UpdateDiscardCommand, []string{"--id", "u1"}, nil)
	if err != nil || result.Outcome != supervise.UpdateOutcomeOK {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if len(f.calls) != 2 || strings.Join(f.calls[0], " ") != strings.Join(f.calls[1], " ") {
		t.Fatalf("calls = %q, want the discard twice", f.calls)
	}

	// It is run once more, not until it works.
	f.calls = nil
	if _, err := runner.Run(t.Context(), commandScript(t, "exit 1"), supervise.UpdateDiscardCommand, nil, nil); err == nil || len(f.calls) != 2 {
		t.Fatalf("err = %v after %d runs, want a failure after 2", err, len(f.calls))
	}
}

// TestUpdateCommandRunnerRunsAnythingElseOnce: a command that showed any
// sign of having run, one whose output was not read to its end, one that was
// stopped, and any other step.
func TestUpdateCommandRunnerRunsAnythingElseOnce(t *testing.T) {
	quiet := "while " + testParentAlive() + "; do sleep 0.05; done"
	for _, tc := range []struct{ name, command, body string }{
		{"started", supervise.UpdateDiscardCommand, startedLine + "\nexit 1"},
		{"started without a pid", supervise.UpdateDiscardCommand, `ev '{"type":"started"}'` + "\nexit 1"},
		{"progress", supervise.UpdateDiscardCommand, progressLine + "\nexit 1"},
		{"a malformed report", supervise.UpdateDiscardCommand, "ev '{'\nexit 1"},
		{"a line too long to read", supervise.UpdateDiscardCommand, "head -c 70000 /dev/zero | tr '\\0' x\nexit 1"},
		{"a result", supervise.UpdateDiscardCommand, `ev '{"type":"result","outcome":"failed","reason":"disk"}'` + "\nexit 1"},
		{"stopped as silent", supervise.UpdateDiscardCommand, quiet},
		{"another step", supervise.UpdateRestoreCommand, "exit 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWSL{t: t}
			runner := testRunner(f, supervise.StallRule{Window: stallTestWindow, Ceiling: 10 * time.Second})
			runner.RetryDelay = time.Millisecond
			result, err := runner.Run(t.Context(), commandScript(t, tc.body), tc.command, nil, nil)
			if err == nil && result.Outcome != supervise.UpdateOutcomeFailed {
				t.Fatalf("result = %+v", result)
			}
			if len(f.calls) != 1 {
				t.Fatalf("calls = %q, want one", f.calls)
			}
		})
	}
}

// TestUpdateCommandRunnerCancelledDuringTheRetryPauseStartsNothing: the pause
// ends with the context, and so does a context that ended before it.
func TestUpdateCommandRunnerCancelledDuringTheRetryPauseStartsNothing(t *testing.T) {
	f := &fakeWSL{t: t}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runner := testRunner(f, supervise.StallRule{Window: 5 * time.Second, Ceiling: 10 * time.Second})
	runner.RetryDelay = time.Hour
	runner.Logf = func(format string, args ...any) {
		if strings.Contains(fmt.Sprintf(format, args...), "running it once more") {
			cancel()
		}
	}
	_, err := runner.Run(ctx, commandScript(t, "exit 1"), supervise.UpdateDiscardCommand, nil, nil)
	if !errors.Is(err, context.Canceled) || len(f.calls) != 1 {
		t.Fatalf("err = %v after %d runs", err, len(f.calls))
	}
}

// TestAFailedPayloadCommandQuotesTheDecodedDiagnostic: the one-shot wsl.exe
// calls put its diagnostic in their error as text.
func TestAFailedPayloadCommandQuotesTheDecodedDiagnostic(t *testing.T) {
	f := &fakeWSL{t: t}
	payload := diagnosticScript(t, utf16LE("There is no distribution\r\n"), "exit 1")
	_, err := UpdatePayloads{Runner: UpdateCommandRunner{Command: f.runner}}.Preflight(t.Context(), "Ubuntu", payload)
	if err == nil || !strings.HasSuffix(err.Error(), "(stderr: There is no distribution)") {
		t.Fatalf("err = %q", err)
	}
}
