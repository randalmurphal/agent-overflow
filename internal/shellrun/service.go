// Package shellrun runs the shell commands a person starts from a thread's
// composer. It owns each run's process group, its bounded output capture and
// its live projection. What a finished command becomes (an attachment and a
// user message) belongs to the host through Config.Finish.
package shellrun

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/workgroup"
)

// Service owns every run, the registry lock and the group that joins
// execution before the host's stores close.
type Service struct {
	config Config

	// earlier holds the ids of commands an earlier process started. Read only
	// after construction.
	earlier map[string]bool
	started *startedMarkers

	mu      sync.Mutex
	runs    map[string]*run // by thread id
	settled settledRuns
	// executions joins each run's goroutine. Stop stops it under mu, so a
	// Start that holds mu either starts its run before Stop or is refused.
	executions workgroup.Group
}

// settledRunsKept bounds the memory of settled runs. A repeated start arrives
// within a reconnect of the first, so the newest few are the ones asked about.
const settledRunsKept = 256

// settledRuns remembers how recent runs ended, so a start repeated after its
// command settled is answered instead of running the command again.
type settledRuns struct {
	states map[string]string // run id to terminal state
	order  []string          // oldest first
}

func (r *settledRuns) record(runID, state string) {
	if r.states == nil {
		r.states = make(map[string]string)
	}
	if _, known := r.states[runID]; !known {
		if len(r.order) == settledRunsKept {
			delete(r.states, r.order[0])
			r.order = r.order[1:]
		}
		r.order = append(r.order, runID)
	}
	r.states[runID] = state
}

type run struct {
	request   Request
	startedAt time.Time
	cancel    context.CancelFunc
	tail      *procutil.TailBuffer
	seq       atomic.Uint64
	// capture is set once the output sink exists. It orders the tail and the
	// sequence for a snapshot.
	capture atomic.Pointer[capture]
	// terminal is set once the command's terminal exists.
	terminal atomic.Pointer[runTerminal]
	// exited closes once the process group is gone, before any Finish work.
	exited chan struct{}
	// stopped is set under Service.mu by whoever cancels the run: its result
	// is discarded.
	stopped bool
	// settling is set under Service.mu once the outcome is decided. A stop
	// that arrives later did not stop anything.
	settling bool
}

// New prepares the capture directory and returns a service with no runs.
func New(config Config) (*Service, error) {
	if strings.TrimSpace(config.Dir) == "" {
		return nil, errors.New("shellrun: capture directory is required")
	}
	if config.Finish == nil {
		return nil, errors.New("shellrun: finish hook is required")
	}
	if config.Reaper == nil {
		return nil, errors.New("shellrun: reaper is required")
	}
	if config.Context == nil {
		return nil, errors.New("shellrun: lifetime context is required")
	}
	if config.Emit == nil {
		config.Emit = func(Event) {}
	}
	if config.ShutdownError == nil {
		config.ShutdownError = errors.New("shell command service stopped")
	}
	if config.Run == nil {
		config.Run = procutil.RunGroup
	}
	if config.OpenTerminal == nil {
		config.OpenTerminal = procutil.OpenTerminal
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if err := os.MkdirAll(config.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("shellrun: create capture directory: %w", err)
	}
	// A capture outlives its run only when the process died mid-run, and a
	// run exists only inside a live process.
	entries, err := os.ReadDir(config.Dir)
	if err != nil {
		return nil, fmt.Errorf("shellrun: read capture directory: %w", err)
	}
	for _, entry := range entries {
		// Anything else by that name is removed with the captures, so a
		// damaged directory does not fail every later start of the service.
		if entry.Name() == startedMarkersDir && entry.IsDir() {
			continue
		}
		if err := os.RemoveAll(filepath.Join(config.Dir, entry.Name())); err != nil {
			return nil, fmt.Errorf("shellrun: clear capture directory: %w", err)
		}
	}
	started, earlier, err := loadStartedMarkers(filepath.Join(config.Dir, startedMarkersDir), settledRunsKept)
	if err != nil {
		return nil, fmt.Errorf("shellrun: %w", err)
	}
	return &Service{config: config, runs: make(map[string]*run), earlier: earlier, started: started}, nil
}

// Start launches the command and returns once it is registered. The process
// starts on the run's own goroutine; a start failure arrives as a failed
// terminal frame.
func (s *Service) Start(request Request) (RunState, error) {
	request.Command = strings.TrimSpace(request.Command)
	if request.ThreadID == "" || request.RunID == "" {
		return RunState{}, errors.New("shell command: thread and run ids are required")
	}
	if request.Command == "" {
		return RunState{}, errors.New("shell command: command is empty")
	}
	if strings.ContainsRune(request.Command, 0) {
		return RunState{}, errors.New("shell command: command contains a NUL byte")
	}
	if request.Shell == "" || request.Dir == "" {
		return RunState{}, errors.New("shell command: shell and working directory are required")
	}
	if request.RunID != filepath.Base(request.RunID) || strings.HasPrefix(request.RunID, ".") {
		return RunState{}, errors.New("shell command: run id is not a plain name")
	}
	if request.Timeout <= 0 {
		request.Timeout = DefaultTimeout
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.earlier[request.RunID] {
		return RunState{}, ErrStartedBeforeRestart
	}
	if state, settled := s.settled.states[request.RunID]; settled {
		return RunState{ThreadID: request.ThreadID, RunID: request.RunID, Command: request.Command, State: state}, nil
	}
	if existing := s.runs[request.ThreadID]; existing != nil {
		if existing.request.RunID == request.RunID {
			return existing.snapshot(), nil
		}
		return RunState{}, ErrBusy
	}
	ctx, cancel := context.WithTimeout(s.config.Context(), request.Timeout)
	current := &run{
		request: request, startedAt: s.config.Now(), cancel: cancel,
		tail: procutil.NewTailBuffer(tailBytes), exited: make(chan struct{}),
	}
	state := current.snapshot()
	// The run settles under mu, so it cannot leave the registry before this
	// Start registers it.
	if !s.executions.Go(func() {
		defer cancel()
		s.execute(ctx, current)
	}) {
		cancel()
		return RunState{}, s.config.ShutdownError
	}
	s.runs[request.ThreadID] = current
	return state, nil
}

// Active returns the thread's running command, if any.
func (s *Service) Active(threadID string) []RunState {
	s.mu.Lock()
	current := s.runs[threadID]
	s.mu.Unlock()
	if current == nil {
		return nil
	}
	return []RunState{current.snapshot()}
}

// HasActive reports whether any command is running or being sent.
func (s *Service) HasActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runs) != 0
}

// ActiveRunID is the id of the thread's running command, or empty. It is the
// cheap form of Active for a caller that only asks whether to read it.
func (s *Service) ActiveRunID(threadID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.runs[threadID]; current != nil {
		return current.request.RunID
	}
	return ""
}

// StopRun stops the named run at the person's request. Its output is
// discarded and nothing is sent.
func (s *Service) StopRun(threadID, runID string) error {
	s.mu.Lock()
	current := s.runs[threadID]
	if current == nil || current.request.RunID != runID || current.settling {
		s.mu.Unlock()
		return ErrNotRunning
	}
	current.stopped = true
	s.mu.Unlock()
	current.cancel()
	return nil
}

// CancelThread stops whatever the thread is running, for a teardown that
// removes the thread or its workspace, and returns once the process group is
// gone. It never waits on Finish, so a caller may hold locks a send needs.
func (s *Service) CancelThread(threadID string) {
	s.mu.Lock()
	current := s.runs[threadID]
	if current != nil {
		current.stopped = true
	}
	s.mu.Unlock()
	if current != nil {
		current.cancel()
		<-current.exited
	}
}

// HasActiveIn reports whether a command is running in dir or below it,
// whichever thread started it: the commands CancelDir would stop.
func (s *Service) HasActiveIn(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runsInLocked(dir)) != 0
}

// runsInLocked returns the runs whose directory is dir or below it. Caller
// holds s.mu.
func (s *Service) runsInLocked(dir string) []*run {
	dir = filepath.Clean(dir)
	var inside []*run
	for _, current := range s.runs {
		rel, err := filepath.Rel(dir, filepath.Clean(current.request.Dir))
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			inside = append(inside, current)
		}
	}
	return inside
}

// CancelDir stops every command running in dir or below it, for a teardown
// that removes the directory, and returns once their process groups are gone.
// A thread can have moved to another workspace since its command started, so
// the directory is the authority, not the thread.
func (s *Service) CancelDir(dir string) {
	s.mu.Lock()
	inside := s.runsInLocked(dir)
	for _, current := range inside {
		current.stopped = true
	}
	s.mu.Unlock()
	for _, current := range inside {
		current.cancel()
	}
	for _, current := range inside {
		<-current.exited
	}
}

// Stop cancels every run and joins them. Called at shutdown before the stores
// a Finish hook writes to are closed. Idempotent.
func (s *Service) Stop() {
	s.mu.Lock()
	s.executions.Stop()
	cancels := make([]context.CancelFunc, 0, len(s.runs))
	for _, current := range s.runs {
		current.stopped = true
		cancels = append(cancels, current.cancel)
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	s.executions.Wait()
}

// snapshot is the run as its emitted frames describe it: the output they
// carried and the sequence of the last one. A client that folds every later
// frame onto it holds each byte once.
func (r *run) snapshot() RunState {
	state := RunState{
		ThreadID: r.request.ThreadID, RunID: r.request.RunID, Command: r.request.Command,
		State: StateRunning, StartedAt: r.startedAt.UnixMilli(),
	}
	if sink := r.capture.Load(); sink != nil {
		state.OutputSeq, state.Output, state.OutputTruncated = sink.emitted()
	}
	if terminal := r.terminal.Load(); terminal != nil {
		state.Terminal, state.TerminalSeq = terminal.view.snapshot()
	}
	return state
}

func (s *Service) execute(ctx context.Context, current *run) {
	request := current.request
	s.config.Emit(Event{
		Phase: PhaseStarted, ThreadID: request.ThreadID, RunID: request.RunID,
		Command: request.Command, State: StateRunning, StartedAt: current.startedAt.UnixMilli(),
	})

	capturePath := filepath.Join(s.config.Dir, request.RunID+".log")
	settle := func(state, message string, exitCode int) {
		s.mu.Lock()
		delete(s.runs, request.ThreadID)
		s.settled.record(request.RunID, state)
		s.mu.Unlock()
		s.config.Emit(Event{
			Phase: PhaseFinished, ThreadID: request.ThreadID, RunID: request.RunID,
			Command: request.Command, State: state, Error: message, ExitCode: exitCode,
			StartedAt: current.startedAt.UnixMilli(), FinishedAt: s.config.Now().UnixMilli(),
		})
	}

	// Before the process exists: a marker written after it could be lost with
	// the command already running.
	if err := s.started.add(request.RunID); err != nil {
		close(current.exited)
		settle(StateFailed, "Could not record that the command started: "+err.Error(), -1)
		return
	}
	capture, err := newCapture(capturePath, current, s.config.Emit)
	if err != nil {
		close(current.exited)
		settle(StateFailed, "Could not capture the command's output: "+err.Error(), -1)
		return
	}
	// Registered only now: a capture this run did not create is another
	// run's file.
	defer func() {
		if err := os.Remove(capturePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			// The directory is emptied at the next start, so the leak is bounded.
			log.Printf("shellrun: remove capture %s: %v", capturePath, err)
		}
	}()
	current.capture.Store(capture)
	terminal, err := s.openTerminal(current)
	if err != nil {
		close(current.exited)
		closeErr := capture.close()
		settle(StateFailed, "Could not give the command a terminal: "+errors.Join(err, closeErr).Error(), -1)
		return
	}
	// The command's group ends with this process: the host's orphan reaper
	// watches it while it runs.
	outcome, runErr := s.config.Run(ctx, s.config.Reaper, procutil.GroupCommand{
		Dir: request.Dir, Env: request.Env,
		Argv: []string{request.Shell, "-c", request.Command}, Output: capture,
		Terminal: terminal.device,
	})
	terminal.close(request.RunID)
	close(current.exited)
	// Leftovers that outlived the sweep are reported as still running below,
	// so only a sweep that ended them says they were stopped.
	if outcome.Leftovers && !errors.Is(runErr, procutil.ErrGroupSurvived) {
		capture.note(leftoversNotice)
	}
	closeErr := errors.Join(capture.close(), outcome.PipeErr)
	duration := s.config.Now().Sub(current.startedAt)

	s.mu.Lock()
	stopped := current.stopped
	current.settling = true
	s.mu.Unlock()
	timedOut := !stopped && errors.Is(ctx.Err(), context.DeadlineExceeded)
	// A command that died to a signal reports -1 through an ExitError; any
	// other error with -1 means the process never ran.
	var exitErr *exec.ExitError
	started := runErr == nil || errors.As(runErr, &exitErr)
	switch {
	case errors.Is(runErr, procutil.ErrGroupSurvived):
		// Said even to the person who pressed Stop: the command is not gone.
		settle(StateFailed, "The command could not be stopped and is still running. It runs as another user, so end it from a terminal.", -1)
		return
	case stopped, ctx.Err() != nil && !timedOut:
		settle(StateStopped, "", outcome.ExitCode)
		return
	case !started:
		settle(StateFailed, "The command could not be started: "+runErr.Error(), -1)
		return
	case closeErr != nil:
		settle(StateFailed, "Could not capture the command's output: "+closeErr.Error(), outcome.ExitCode)
		return
	}

	// The result is the person's to see whether or not the host is going
	// away, so Finish runs on a context that outlives the run's own.
	finishErr := s.config.Finish(context.WithoutCancel(ctx), Result{
		ThreadID: request.ThreadID, RunID: request.RunID, Command: request.Command,
		ExitCode: outcome.ExitCode, Duration: duration, OutputPath: capturePath,
		Truncated: capture.truncated(), TimedOut: timedOut,
	})
	if finishErr != nil {
		settle(StateFailed, "The command finished, but its output was not sent: "+finishErr.Error(), outcome.ExitCode)
		return
	}
	settle(StateSent, "", outcome.ExitCode)
}
