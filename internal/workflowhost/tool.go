package workflowhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/memory"
	"agent-overflow/internal/workflow/profile"
	workflowrunner "agent-overflow/internal/workflow/runner"
)

// workflowToolOutputTailBytes bounds the stdout+stderr tail a tool phase
// attempt keeps. A failing build prints its diagnosis last, so the tail is the
// useful end of an arbitrarily long stream; the whole stream is never buffered.
const workflowToolOutputTailBytes = 32 * 1024

// workflowToolStop records why a tool process stopped being the runner's
// responsibility. The value is set before the process is killed, so the
// goroutine reaping it knows whether to report an outcome or stay silent
// because engine teardown already owns the transition.
type workflowToolStop uint8

const (
	workflowToolActive workflowToolStop = iota
	workflowToolStalled
	workflowToolTornDown
)

// workflowToolRun is one deterministic command the runner is asked to execute:
// everything that differs between a `driver: tool` phase attempt and a fan-out
// unit whose binding is a `command:`. Resolving it is the caller's job; running
// it, watching it, and reporting it is startToolRun's, so the two shapes cannot
// drift in how a command is supervised.
type workflowToolRun struct {
	workflowCompletion
	// label names the element in diagnostics — `phase "build"`, `unit "port-0"`.
	label string
	// contract is what the command's envelope must satisfy: the phase's for a
	// phase attempt and for a join, the unit's own for a work unit.
	contract     def.EnvelopeContract
	unitAttempt  int
	binding      string
	argv         []string
	envelopePath string
	secrets      profile.ResolvedSecrets
	watchdog     toolSilenceWindow
}

// workflowToolAttempt is one live `driver: tool` phase attempt or tool fan-out
// unit try. It holds no provider session and no AO thread: the work is a
// subprocess, and the run record's narrative is where a human reads what it did.
type workflowToolAttempt struct {
	workflowToolRun
	output   *procutil.TailBuffer
	complete func(engine.Outcome)
	cancel   context.CancelFunc
	started  time.Time
	// reaped is closed once the process is reaped, or was never started.
	reaped chan struct{}

	// lastOutput is nanoseconds since the epoch, written by the output writer
	// on every chunk and read by the watchdog timer.
	lastOutput atomic.Int64

	// timer and stop are owned by the runner mutex.
	timer Timer
	stop  workflowToolStop
}

// startToolPhase resolves a phase's profile-bound command and runs it.
func (r *Runner) startToolPhase(ctx context.Context, request engine.RunRequest, complete func(engine.Outcome)) error {
	label := fmt.Sprintf("phase %q", request.Phase.ID)
	r.markStartStep(request.Key, workflowStartStepReliability)
	projectProfile, err := r.projectProfile(ctx, request.Item.ProjectID)
	if err != nil {
		return err
	}
	watchdog, err := toolSilenceFor(projectProfile, request.Phase)
	if err != nil {
		return err
	}
	r.markStartStep(request.Key, workflowStartStepToolResolve)
	binding, argv, err := workflowToolCommand(projectProfile, request.Phase, request.Vars)
	if err != nil {
		return errors.Join(engine.ErrWiringFailed, fmt.Errorf("workflow runner: resolve tool %s command: %w", label, err))
	}
	secrets, err := projectProfile.ResolveSecrets()
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, fmt.Errorf("workflow runner: resolve tool %s secrets: %w", label, err))
	}
	r.markStartStep(request.Key, workflowStartStepWorkspace)
	prepared, err := r.prepareWorkspace(ctx, request)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, err)
	}
	// Provisioning and setup hooks are behind us; the rest of the start is bounded.
	r.armStartDeadline(request.Key)
	r.markStartStep(request.Key, workflowStartStepNarrative)
	narrativePath, err := workflowrunner.NarrativePath(r.dataRoot, request.Key.ItemID, request.Key.PhaseID, request.Key.Attempt)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, err)
	}
	envelopePath, err := workflowrunner.EnvelopePath(r.dataRoot, request.Key.ItemID, request.Key.PhaseID, request.Key.Attempt)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, err)
	}
	if err := prepareWorkflowToolFiles(narrativePath, envelopePath); err != nil {
		return errors.Join(engine.ErrSetupFailed, err)
	}
	if err := r.attachRun(request.Key, "", func() error {
		return r.store.AttachWorkItemPhaseRun(
			request.Key.ItemID, request.Key.PhaseID, request.Key.Attempt, "", narrativePath,
		)
	}); err != nil {
		return fmt.Errorf("workflow runner: attach tool phase run: %w", err)
	}
	return r.startToolRun(ctx, workflowToolRun{
		workflowCompletion: workflowCompletion{
			key: request.Key, workflow: request.Workflow, narrativePath: narrativePath,
			workspace: prepared.Path, projectPath: prepared.Project.Path,
			hosted: r.hostedFor(request.Key),
		},
		label: label, contract: def.PhaseEnvelope(request.Phase),
		binding: binding, argv: argv, envelopePath: envelopePath,
		secrets: secrets, watchdog: watchdog,
	}, complete)
}

// startToolRun launches a resolved command and returns once the process is
// running; the reaping goroutine reports the outcome. Phase attempts and tool
// fan-out units share it, so process supervision — the watchdog, the kill path,
// the narrative on a failed start — is written exactly once.
func (r *Runner) startToolRun(ctx context.Context, run workflowToolRun, complete func(engine.Outcome)) error {
	r.markStartStep(run.key, workflowStartStepToolSpawn)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("workflow runner: startup cancelled: %w", err)
	}

	// The process outlives Start, so it cannot hang off the engine's startup
	// context — that one is cancelled as soon as Start returns. Application
	// shutdown still tears the process down through the life context.
	processCtx, cancel := context.WithCancel(r.host.LifeCtx())
	attempt := &workflowToolAttempt{
		workflowToolRun: run,
		output:          procutil.NewTailBuffer(workflowToolOutputTailBytes),
		complete:        complete, cancel: cancel, started: r.now(), reaped: make(chan struct{}),
	}
	attempt.lastOutput.Store(attempt.started.UnixNano())

	runKey := workflowRunKey(run.key)
	r.mu.Lock()
	if _, exists := r.tools[runKey]; exists {
		r.mu.Unlock()
		cancel()
		return fmt.Errorf("workflow runner: attempt %s is already active", runKey)
	}
	// The same refusal `installAttempt` makes for an agent turn (see
	// startReportedDeadLocked). The stake is higher on this path — the registry
	// is what the fallback's `stopToolAttemptLocked` claims a process through,
	// so a registration made after it looked would leave a spawned process
	// nothing ever reaps.
	if r.startReportedDeadLocked(runKey) {
		r.mu.Unlock()
		cancel()
		return fmt.Errorf(
			"workflow runner: attempt %s was reported dead before its tool process could be started", runKey)
	}
	leaveReapers, admitted := r.toolReapers.Enter()
	if !admitted {
		r.mu.Unlock()
		cancel()
		return fmt.Errorf("workflow runner: attempt %s cannot start a tool process: the app is shutting down", runKey)
	}
	r.tools[runKey] = attempt
	r.mu.Unlock()

	// A process the command left running in its group is kept: a command may
	// start a service a later phase uses.
	group, err := procutil.StartGroup(processCtx, r.host.ProcessReaper(), procutil.GroupCommand{
		Dir:           run.workspace,
		Env:           append(append(os.Environ(), run.secrets.Environ()...), "AO_ENVELOPE="+run.envelopePath),
		Argv:          run.argv,
		Output:        &workflowToolWriter{attempt: attempt, now: r.now},
		KeepLeftovers: true,
	})
	if err != nil {
		leaveReapers()
		r.mu.Lock()
		// A stop that claimed the attempt while it spawned holds it in
		// stoppedTools, which only a reaper empties; there is none.
		r.stopToolAttemptLocked(runKey, workflowToolTornDown)
		if r.stoppedTools[runKey] == attempt {
			delete(r.stoppedTools, runKey)
		}
		close(attempt.reaped)
		r.mu.Unlock()
		attempt.cancel()
		startErr := fmt.Errorf("workflow runner: start tool %s command %s: %w", run.label, workflowrunner.FormatArgv(run.argv), err)
		r.writeToolNarrative(attempt, workflowrunner.ToolReport{
			Outcome:  "the command could not be started: " + err.Error(),
			Envelope: workflowrunner.ToolEnvelopeAbsent,
		})
		return errors.Join(engine.ErrSetupFailed, startErr)
	}
	r.mu.Lock()
	if r.tools[runKey] == attempt {
		attempt.timer = r.newTimer(time.Duration(run.watchdog), func() { r.toolWatchdogFired(runKey) })
	}
	r.mu.Unlock()

	r.toolReapers.GoEntered(leaveReapers, func() { r.awaitToolPhase(runKey, attempt, group) })

	// A teardown that raced this startup found nothing to stop, so kill the
	// process now rather than leaving it orphaned by its own success.
	if err := ctx.Err(); err != nil {
		r.stopToolAttempt(runKey, workflowToolTornDown)
		return fmt.Errorf("workflow runner: startup cancelled: %w", err)
	}
	return nil
}

// awaitToolPhase reaps the process and is the single place a tool attempt
// reports an outcome. It always writes the attempt narrative, including when
// teardown owns the transition, so a killed command still explains itself.
func (r *Runner) awaitToolPhase(runKey string, attempt *workflowToolAttempt, group *procutil.Group) {
	defer func() {
		r.mu.Lock()
		if r.stoppedTools[runKey] == attempt {
			delete(r.stoppedTools, runKey)
		}
		close(attempt.reaped)
		r.mu.Unlock()
	}()
	process, waitErr := group.Wait()
	attempt.cancel()
	stop := r.detachToolAttempt(runKey, attempt)
	if waitErr == nil {
		// A command that exited cleanly with its output cut did not complete.
		waitErr = process.OutputErr()
	} else if process.PipeErr != nil {
		log.Printf("workflow runner: tool run %s output: %v", runKey, process.PipeErr)
	}

	report := workflowrunner.ToolReport{
		Duration: r.now().Sub(attempt.started), Envelope: workflowrunner.ToolEnvelopeAbsent,
	}
	exitCode, exited := workflowToolExitStatus(waitErr)
	if process.Stopped && exited {
		// The status answers the stop signal; it is not the command's result.
		waitErr = fmt.Errorf("it was stopped before it finished (exit code %d)", exitCode)
		exitCode, exited = 0, false
	}
	report.Exited, report.ExitCode = exited, exitCode

	switch stop {
	case workflowToolTornDown:
		report.Outcome = workflowToolStopOutcome("by workflow teardown", waitErr)
		r.writeToolNarrative(attempt, report)
		return
	case workflowToolStalled:
		report.Outcome = workflowToolStopOutcome(fmt.Sprintf(
			"after %s without output (a phase's `watchdog`, or the profile's `reliability.watchdog`, sets this window)",
			time.Duration(attempt.watchdog)), waitErr)
		r.writeToolNarrative(attempt, report)
		attempt.complete(engine.Outcome{Kind: engine.OutcomeStalled})
		return
	case workflowToolActive:
	}
	if !exited {
		report.Outcome = "the process did not complete: " + waitErr.Error()
		r.writeToolNarrative(attempt, report)
		attempt.complete(engine.Outcome{Kind: engine.OutcomeExecutionFailure})
		return
	}
	report.Outcome = "the command exited"

	payload, source, readErr := r.readToolEnvelope(attempt, exitCode)
	report.Envelope = source
	if readErr != nil {
		report.Outcome = "the command exited but its envelope could not be read: " + readErr.Error()
		r.writeToolNarrative(attempt, report)
		attempt.complete(engine.Outcome{Kind: engine.OutcomeExecutionFailure})
		return
	}
	if validationErr := attempt.contract.Validate(payload); validationErr != nil {
		report.Findings = findingsForEnvelopeError(validationErr)
		report.Narrative, payload = def.SplitEnvelopeNarrative(payload)
		// Nothing is recorded from a REFUSED envelope: its notes are exactly
		// what post-validation just declined to accept. Stripping the field
		// anyway is what keeps the partial payload below prose-free.
		_, payload = def.SplitEnvelopeMemory(payload)
		r.writeToolNarrative(attempt, report)
		// A deterministic command has no feedback turn to correct itself, so
		// this goes straight to the exhaustion outcome an agent reaches after
		// its retry. The partial envelope rides along when it is at least JSON.
		outcome := engine.Outcome{Kind: engine.OutcomeExecutionFailure}
		if json.Valid(payload) {
			outcome.Envelope = payload
		}
		attempt.complete(outcome)
		return
	}
	// The schema now permits `narrative`, and post-validation is written once
	// against the contract for both drivers, so a command may write one too.
	// Refusing it here would be a second rule set for one contract; folding it
	// in costs a report field and keeps the strip in exactly the same place the
	// agent path does it — the account leads the narrative file, the process
	// output tail follows, and the engine never sees prose.
	report.Narrative, payload = def.SplitEnvelopeNarrative(payload)
	// Campaign memory is stripped and recorded on the same argument: one
	// contract, one strip point, and a command that learned something durable
	// (a check that only fails on a cold cache, say) has the same channel an
	// agent does.
	var notes []memory.Draft
	withMemory := payload
	notes, payload = def.SplitEnvelopeMemory(payload)
	if attempt.hosted == nil {
		r.host.RecordEnvelopeMemory(attempt.key, notes)
	}
	r.writeToolNarrative(attempt, report)
	outcome, err := workflowrunner.OutcomeFromEnvelope(payload)
	if err != nil {
		log.Printf("workflow runner: tool run %s: %v", runKey, err)
		attempt.complete(engine.Outcome{Kind: engine.OutcomeExecutionFailure, Envelope: payload})
		return
	}
	if attempt.hosted != nil {
		// The sending computer records the notes against its run.
		outcome.Envelope = withMemory
	}
	if outcome.Kind == engine.OutcomeDone && attempt.hosted == nil {
		r.settleDone(attempt.workflowCompletion, outcome.Envelope)
	}
	attempt.complete(outcome)
}

// readToolEnvelope returns the command's own envelope when it wrote one, and
// otherwise synthesizes one from the exit status. Post-validation is identical
// either way — the caller runs it.
func (r *Runner) readToolEnvelope(attempt *workflowToolAttempt, exitCode int) (json.RawMessage, workflowrunner.ToolEnvelopeSource, error) {
	written, present, err := readWorkflowToolEnvelopeFile(attempt.envelopePath)
	if err != nil {
		return nil, workflowrunner.ToolEnvelopeAbsent, err
	}
	if present {
		return workflowrunner.ApplyToolOutputs(written, exitCode), workflowrunner.ToolEnvelopeWritten, nil
	}
	synthesized, err := workflowrunner.SynthesizedToolEnvelope(attempt.contract, exitCode)
	if err != nil {
		return nil, workflowrunner.ToolEnvelopeAbsent, err
	}
	return synthesized, workflowrunner.ToolEnvelopeSynthesized, nil
}

// readWorkflowToolEnvelopeFile reads at most one byte past the envelope size
// cap, so an oversized file fails post-validation with the documented size
// finding instead of being loaded into memory.
func readWorkflowToolEnvelopeFile(path string) (payload []byte, present bool, resultErr error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("envelope path %q is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(def.DefaultEnvelopeSizeCap)+1))
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// prepareWorkflowToolFiles creates the run's directory and clears any envelope
// left by a prior process at the same path, so "the command wrote one" is an
// unambiguous fact rather than an inherited one.
func prepareWorkflowToolFiles(narrativePath, envelopePath string) error {
	if err := os.MkdirAll(filepath.Dir(narrativePath), appdirs.PrivateDirPerm); err != nil {
		return fmt.Errorf("workflow runner: create tool run directory: %w", err)
	}
	if err := os.Remove(envelopePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("workflow runner: clear stale tool envelope: %w", err)
	}
	return nil
}

// writeToolNarrative persists the human-facing record of one tool attempt: the
// command, how it ended, and its masked output tail. Failing to write it is
// visible, never silent, but never changes the run's outcome.
func (r *Runner) writeToolNarrative(attempt *workflowToolAttempt, report workflowrunner.ToolReport) {
	report.PhaseID = attempt.key.PhaseID
	report.Attempt = attempt.key.Attempt
	report.UnitID = attempt.key.UnitID
	report.UnitAttempt = attempt.unitAttempt
	report.Binding = attempt.binding
	report.Argv = attempt.argv
	report.Workspace = attempt.workspace
	if report.Duration == 0 {
		report.Duration = r.now().Sub(attempt.started)
	}
	report.Output = attempt.secrets.Mask(attempt.output.String())
	report.Truncated = attempt.output.Truncated()
	if err := atomicfile.Write(attempt.narrativePath, []byte(workflowrunner.ToolNarrative(report))); err != nil {
		log.Printf("workflow runner: write tool narrative %s: %v", attempt.narrativePath, err)
		r.host.Emit(engine.ErrorChannel.With(engine.ErrorEvent{
			ItemID: attempt.key.ItemID,
			Error:  "workflow tool narrative could not be written; inspect local diagnostics",
		}))
	}
}

// workflowToolStopOutcome is the narrative line for a process the runner
// stopped. A process that outlived the kill is said to be running, not killed.
func workflowToolStopOutcome(reason string, waitErr error) string {
	if errors.Is(waitErr, procutil.ErrGroupSurvived) {
		return "the process was signaled " + reason + " but could not be stopped and is still running"
	}
	return "the process was killed " + reason
}

// workflowToolExitStatus separates "the command ran and exited" from "the
// process never produced an exit status". A non-zero exit is a result, not a
// failure; a signal kill or a wait error is not a result at all.
func workflowToolExitStatus(waitErr error) (int, bool) {
	if waitErr == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0 {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

// workflowToolCommand resolves a tool phase's argv from the live project
// profile and interpolates the phase's variables into every element.
func workflowToolCommand(projectProfile *profile.Profile, phase def.Phase, vars map[string]any) (string, []string, error) {
	var binding string
	var template []string
	var bound bool
	switch {
	case phase.Check != "" && phase.Command != "":
		return "", nil, fmt.Errorf("phase binds both check %q and command %q", phase.Check, phase.Command)
	case phase.Check != "":
		binding = fmt.Sprintf("check %q", phase.Check)
		template, bound = projectProfile.Checks[phase.Check]
	case phase.Command != "":
		binding = fmt.Sprintf("command %q", phase.Command)
		template, bound = projectProfile.Commands[phase.Command]
	default:
		return "", nil, fmt.Errorf("phase declares neither a check nor a command binding")
	}
	argv, err := interpolateToolArgv(binding, template, bound, def.PhaseDeclarations(phase), vars)
	return binding, argv, err
}

// workflowUnitToolCommand resolves a fan-out unit's argv from the live project
// profile. A unit binds only `command:` — `check:` is a phase-level gate
// contract — so there is one discriminator here and no ambiguity to reject.
// Declarations come from the caller because they differ by role: a work unit
// reads the phase's inputs plus its element binding, a join the reserved unit
// results.
func workflowUnitToolCommand(
	projectProfile *profile.Profile, unit def.Unit,
	declarations map[string]def.Variable, vars map[string]any,
) (string, []string, error) {
	name := strings.TrimSpace(unit.Command)
	if name == "" {
		return "", nil, fmt.Errorf("unit declares no command binding")
	}
	binding := fmt.Sprintf("command %q", name)
	template, bound := projectProfile.Commands[name]
	argv, err := interpolateToolArgv(binding, template, bound, declarations, vars)
	return binding, argv, err
}

// interpolateToolArgv turns one profile binding into the argv a process is
// started with. Bindings are argv arrays in the profile, never shell strings, so
// nothing here is parsed.
func interpolateToolArgv(
	binding string, template []string, bound bool,
	declarations map[string]def.Variable, vars map[string]any,
) ([]string, error) {
	if !bound {
		return nil, fmt.Errorf("the project profile no longer binds %s", binding)
	}
	if len(template) == 0 || strings.TrimSpace(template[0]) == "" {
		return nil, fmt.Errorf("%s binds no executable", binding)
	}
	argv := make([]string, len(template))
	for index, argument := range template {
		interpolated, err := def.Interpolate(argument, declarations, vars)
		if err != nil {
			return nil, fmt.Errorf("%s argument %d: %w", binding, index, err)
		}
		argv[index] = interpolated
	}
	if strings.TrimSpace(argv[0]) == "" {
		return nil, fmt.Errorf("%s resolved to an empty executable", binding)
	}
	return argv, nil
}

// workflowToolWriter is the process's combined stdout/stderr sink. Every chunk
// stamps the inactivity clock the watchdog reads.
type workflowToolWriter struct {
	attempt *workflowToolAttempt
	now     func() time.Time
}

func (w *workflowToolWriter) Write(payload []byte) (int, error) {
	w.attempt.lastOutput.Store(w.now().UnixNano())
	return w.attempt.output.Write(payload)
}

// toolWatchdogFired parks a phase whose process has emitted nothing for the
// profile's inactivity window. A late-arriving chunk re-arms the timer for the
// remainder instead of tripping it.
func (r *Runner) toolWatchdogFired(runKey string) {
	r.mu.Lock()
	attempt := r.tools[runKey]
	if attempt == nil || attempt.timer == nil {
		r.mu.Unlock()
		return
	}
	idle := r.now().Sub(time.Unix(0, attempt.lastOutput.Load()))
	if window := time.Duration(attempt.watchdog); idle < window {
		attempt.timer.Reset(window - idle)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.stopToolAttempt(runKey, workflowToolStalled)
}

// stopToolAttempt detaches an attempt and stops its process group: SIGTERM,
// then SIGKILL after procutil's grace. It is the one stop path: teardown, the
// watchdog, and a cancelled startup all use it.
func (r *Runner) stopToolAttempt(runKey string, stop workflowToolStop) (*workflowToolAttempt, bool) {
	r.mu.Lock()
	attempt, ok := r.stopToolAttemptLocked(runKey, stop)
	r.mu.Unlock()
	if ok {
		attempt.cancel()
	}
	return attempt, ok
}

// StopTools stops every running tool command and returns once each is reaped
// and has written its narrative. Shutdown calls it before the engine closes,
// because a stop is SIGTERM first and the process would otherwise outlive the
// app inside the grace. A later tool start is refused. Idempotent.
func (r *Runner) StopTools() {
	r.mu.Lock()
	// Under the runner lock, as startToolRun's admission is: a start admitted
	// before this registered its attempt in the same hold, so it is stopped
	// below, and every later one is refused.
	r.toolReapers.Stop()
	attempts := make([]*workflowToolAttempt, 0, len(r.tools))
	for runKey := range r.tools {
		if attempt, ok := r.stopToolAttemptLocked(runKey, workflowToolTornDown); ok {
			attempts = append(attempts, attempt)
		}
	}
	r.mu.Unlock()
	for _, attempt := range attempts {
		attempt.cancel()
	}
	r.toolReapers.Wait()
}

// stopToolAttemptLocked is stopToolAttempt's registry half, for the one caller
// that has to decide to stop inside a wider critical section — the start
// watchdog's fallback, which must claim the attempt in the same breath it claims
// the right to report, so a reaper racing it cannot report the same work twice.
// The process cancellation stays with the caller: it runs outside the runner
// lock.
func (r *Runner) stopToolAttemptLocked(runKey string, stop workflowToolStop) (*workflowToolAttempt, bool) {
	attempt, ok := r.tools[runKey]
	if !ok {
		return nil, false
	}
	attempt.stop = stop
	delete(r.tools, runKey)
	r.disarmToolTimerLocked(attempt)
	select {
	case <-attempt.reaped:
	default:
		// Until its reaper reaps it, under this lock.
		r.stoppedTools[runKey] = attempt
	}
	return attempt, true
}

// stoppingToolAttempt is the attempt an earlier stop claimed whose process is
// not yet reaped, nil when there is none.
func (r *Runner) stoppingToolAttempt(runKey string) *workflowToolAttempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stoppedTools[runKey]
}

// detachToolAttempt removes a finished attempt and reports why it stopped.
func (r *Runner) detachToolAttempt(runKey string, attempt *workflowToolAttempt) workflowToolStop {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.tools[runKey]; ok && current == attempt {
		delete(r.tools, runKey)
		r.disarmToolTimerLocked(attempt)
	}
	return attempt.stop
}

func (r *Runner) disarmToolTimerLocked(attempt *workflowToolAttempt) {
	if attempt.timer != nil {
		attempt.timer.Stop()
		attempt.timer = nil
	}
}
