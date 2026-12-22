package supervise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/workgroup"
)

// UpdateLockWait is how long a snapshot or trial command waits for the
// previous backend to release the data root's lock, the same budget the
// desktop helper gives the old app to exit.
const UpdateLockWait = 30 * time.Second

// UpdateCommand runs the in-app update's steps for a supervisor on the other
// side of wsl.exe (docs/specs/app-update.md). Each method reports progress
// on Out and returns the result report; the caller writes it and exits.
type UpdateCommand struct {
	DataDir  string
	UpdateID string
	// Out receives the report lines. A failed write means the caller's
	// supervisor is gone: the trial stops and nothing is restored.
	Out io.Writer
	// Progress, when set, receives the progress instead of Out: the steps
	// run in the process that shows it (DesktopUpdate).
	Progress func(startupprogress.Progress)
	// OwnsAppLayout is set by the process that applies the in-app layout's
	// record, whose pending update is its own (PrepareOptions).
	OwnsAppLayout bool
	// AcquireLock takes the data root's backend lock, waiting up to wait.
	// The file is what a trial inherits; release drops the lock.
	AcquireLock func(ctx context.Context, wait time.Duration) (lock *os.File, release func(), err error)
	// SchemaVersion reads the live database's migration version without
	// changing it. The snapshot reports it, so the update can remember a
	// failed trial by the schema it started from. nil reports none.
	SchemaVersion func() (int, error)
	// ReadSpace reads the data directory's filesystem for the snapshot's
	// space check. nil means ReadDiskSpace.
	ReadSpace func(path string) (DiskSpace, error)
	// Now is the clock. nil means time.Now.
	Now func() time.Time
	// Log receives diagnostics. nil is silent.
	Log func(format string, args ...any)
}

// TrialRunOptions are the trial command's own inputs.
type TrialRunOptions struct {
	// Binary and Args start UpdateTrialCommand of the target version.
	Binary string
	Args   []string
	Env    []string
	// Stdout and Stderr receive the trial's output. nil means stderr.
	Stdout, Stderr *os.File
	TargetVersion  string
	// Attempt is the trial's durable attempt number, 1 on the first. It is
	// recorded in the snapshot manifest with what the attempt's trial left
	// (see CheckLiveBeforeAttempt).
	Attempt int
	// Rule and StopTimeout default as in TrialConfig.
	Rule        StallRule
	StopTimeout time.Duration
}

// Started is the first report.
func (c UpdateCommand) Started() UpdateEvent {
	return UpdateEvent{Type: UpdateEventStarted, PID: os.Getpid()}
}

// Snapshot backs up the database for the update. host bounds free space
// from the host that holds the data directory's disk (see SnapshotOptions).
func (c UpdateCommand) Snapshot(ctx context.Context, host *HostDisk) UpdateEvent {
	relay, ctx, cancel := c.startRelay(ctx)
	defer cancel()
	defer relay.close()
	layout, err := NewAppUpdateLayout(c.DataDir)
	if err != nil {
		return failedEvent(UpdateOutcomeRefused, err)
	}
	phases := c.phases()
	release, result, ok := c.lockAndPrepare(ctx, relay, phases, "snapshot")
	if !ok {
		return result
	}
	defer release()
	schema := c.readSchemaVersion(phases)
	relay.step("update.snapshot", "Backing up the database")
	_, err = TakeSnapshot(layout, c.DataDir, c.now(), SnapshotOptions{
		UpdateID:  c.UpdateID,
		Host:      host,
		ReadSpace: c.ReadSpace,
		Progress:  relay.copyProgress("update.snapshot", "Backing up the database"),
		Phases:    phases,
	})
	if err != nil {
		var space *InsufficientSpaceError
		outcome := UpdateOutcomeFailed
		if errors.As(err, &space) || errors.Is(err, errNoDatabase) || errors.Is(err, errChangedDuringCopy) {
			outcome = UpdateOutcomeRefused
		}
		event := failedEvent(outcome, err)
		event.Schema = schema
		return event
	}
	return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeOK, Schema: schema}
}

// readSchemaVersion is the live database's migration version, read under
// the lock before the snapshot copies it; 0 when it cannot be read, which
// only costs remembering a failed trial and is logged. The read can
// checkpoint a WAL an unclean shutdown left, so it is a timed phase.
func (c UpdateCommand) readSchemaVersion(phases *PhaseLog) int {
	if c.SchemaVersion == nil {
		phases.Skip("snapshot.schema", "this command has no schema reader")
		return 0
	}
	reading := phases.Begin("snapshot.schema")
	schema, err := c.SchemaVersion()
	reading.End(err, "schema", schema)
	if err != nil {
		c.log("supervise: update %s: read the database's schema version: %v", c.UpdateID, err)
		return 0
	}
	return schema
}

// Space answers whether the snapshot this update would take fits, by the
// rule TakeSnapshot applies (SnapshotPlan). It takes no lock and changes
// nothing: it runs while the version being replaced still serves the
// database, so the refusal reaches the user before anything stops.
// host is as for Snapshot.
func (c UpdateCommand) Space(host *HostDisk) UpdateEvent {
	layout, err := NewAppUpdateLayout(c.DataDir)
	if err != nil {
		return failedEvent(UpdateOutcomeRefused, err)
	}
	checking := c.phases().Begin("space")
	plan, found, err := PlanSnapshot(layout, c.DataDir)
	// No database is the snapshot step's refusal to make, with its reason.
	if err == nil && found {
		err = plan.Check(c.DataDir, host, c.ReadSpace)
	}
	checking.End(err, "bytes", plan.DatabaseBytes)
	if err != nil {
		var space *InsufficientSpaceError
		if found && errors.As(err, &space) {
			return failedEvent(UpdateOutcomeRefused, err)
		}
		return failedEvent(UpdateOutcomeFailed, err)
	}
	return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeOK}
}

// TrialRun runs the trial against the snapshotted database and restores the
// snapshot when the trial fails.
//
// Cancellation stops the trial and restores nothing: the caller that
// cancelled owns the update's recovery and may be about to retry it.
func (c UpdateCommand) TrialRun(ctx context.Context, opts TrialRunOptions) UpdateEvent {
	relay, ctx, cancel := c.startRelay(ctx)
	defer cancel()
	defer relay.close()
	layout, err := NewAppUpdateLayout(c.DataDir)
	if err != nil {
		return failedEvent(UpdateOutcomeRefused, err)
	}
	phases := c.phases()
	lock, release, result, ok := c.lockAndPrepareFile(ctx, relay, phases, "trial")
	if !ok {
		return result
	}
	defer release()
	checking := phases.Begin("trial.check")
	if event, ok := c.requireSnapshot(layout); !ok {
		checking.End(errors.New(event.Reason))
		return event
	}
	if event, ok := c.checkBeforeAttempt(layout, relay, phases, opts.Attempt); !ok {
		checking.End(errors.New(event.Reason))
		return event
	}
	if err := RecordAttempt(layout, c.DataDir, opts.Attempt, false); err != nil {
		checking.End(err)
		return failedEvent(UpdateOutcomeRefused, err)
	}
	checking.End(nil, "attempt", opts.Attempt)
	// ended records the database a trial that stopped without failing
	// left. A restore records its own end, including one a later process
	// finishes from the marker.
	ended := func() {
		if err := RecordAttempt(layout, c.DataDir, opts.Attempt, true); err != nil {
			c.log("supervise: update %s attempt %d: %v; a retry restores the database backup first", c.UpdateID, opts.Attempt, err)
		}
	}

	relay.step("update.trial", "Starting "+startupprogress.DisplayVersion(opts.TargetVersion))
	trialErr := RunTrial(ctx, TrialConfig{
		Binary: opts.Binary, Args: opts.Args, Env: opts.Env,
		Stdout: opts.Stdout, Stderr: opts.Stderr,
		Lock:          lock,
		UpdateID:      c.UpdateID,
		TargetVersion: opts.TargetVersion,
		Rule:          opts.Rule,
		StopTimeout:   opts.StopTimeout,
		OnProgress:    relay.forward,
		OnStopping:    func() { relay.step(phaseTrialStop, "Stopping the trial") },
		Log:           c.log,
		Phases:        phases,
	})
	if trialErr == nil {
		ended()
		return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomePrepared}
	}
	var failed *TrialFailedError
	if !errors.As(trialErr, &failed) {
		ended()
		return failedEvent(UpdateOutcomeFailed, fmt.Errorf("the trial was interrupted: %w", trialErr))
	}
	c.log("supervise: trial of update %s failed: %s", c.UpdateID, failed.Reason)
	relay.step(phaseRestore, "Restoring the database")
	if err := RestoreSnapshot(layout, c.DataDir, c.UpdateID, failed.Reason, c.now(),
		RestoreOptions{Progress: relay.copyProgress(phaseRestore, "Restoring the database"), Phases: phases}); err != nil {
		return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeFailed, Step: failed.Step,
			Reason: fmt.Sprintf("%s, and the database backup could not be restored: %v", failed.Reason, err)}
	}
	return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeRolledBack, Reason: failed.Reason, Step: failed.Step}
}

// checkBeforeAttempt runs CheckLiveBeforeAttempt. An attempt that never
// recorded its end is undone first: its database holds writes no record
// vouches for, so the snapshot is restored, which ends that attempt, and
// this one runs on the snapshot.
func (c UpdateCommand) checkBeforeAttempt(layout Layout, relay *commandRelay, phases *PhaseLog, attempt int) (UpdateEvent, bool) {
	err := CheckLiveBeforeAttempt(layout, c.DataDir)
	var unended *UnendedAttemptError
	if errors.As(err, &unended) {
		c.log("supervise: update %s: %v; restoring the database backup before attempt %d", c.UpdateID, err, attempt)
		relay.step(phaseRestore, "Restoring the database")
		if err := RestoreSnapshot(layout, c.DataDir, c.UpdateID, err.Error(), c.now(),
			RestoreOptions{Progress: relay.copyProgress(phaseRestore, "Restoring the database"), Phases: phases}); err != nil {
			return failedEvent(UpdateOutcomeFailed, fmt.Errorf("%v, and the database backup could not be restored: %w", unended, err)), false
		}
		err = CheckLiveBeforeAttempt(layout, c.DataDir)
	}
	if err != nil {
		var changed *LiveDatabaseChangedError
		if errors.As(err, &changed) {
			return failedEvent(UpdateOutcomeChanged, err), false
		}
		return failedEvent(UpdateOutcomeRefused, err), false
	}
	return UpdateEvent{}, true
}

// Restore puts the snapshot back, or finishes a marked restore. reason is
// recorded in the marker.
func (c UpdateCommand) Restore(ctx context.Context, reason string) UpdateEvent {
	relay, ctx, cancel := c.startRelay(ctx)
	defer cancel()
	defer relay.close()
	layout, err := NewAppUpdateLayout(c.DataDir)
	if err != nil {
		return failedEvent(UpdateOutcomeRefused, err)
	}
	// lockAndPrepare finishes a marked restore, which is this command's
	// whole job when one is marked.
	phases := c.phases()
	release, result, ok := c.lockAndPrepare(ctx, relay, phases, "restore")
	if !ok {
		return result
	}
	defer release()
	if event, ok := c.requireSnapshot(layout); !ok {
		return event
	}
	relay.step(phaseRestore, "Restoring the database")
	if err := RestoreSnapshot(layout, c.DataDir, c.UpdateID, reason, c.now(),
		RestoreOptions{Progress: relay.copyProgress(phaseRestore, "Restoring the database"), Phases: phases}); err != nil {
		return failedEvent(UpdateOutcomeFailed, err)
	}
	return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeOK}
}

// Discard removes the update's snapshot (DiscardSnapshot). It takes the lock
// without waiting: a backend that holds it keeps the snapshot until a later
// launch discards again. It does not prepare the data root, which could
// finish a restore: a snapshot a marked restore needs is refused.
func (c UpdateCommand) Discard(ctx context.Context) UpdateEvent {
	relay, ctx, cancel := c.startRelay(ctx)
	defer cancel()
	defer relay.close()
	layout, err := NewAppUpdateLayout(c.DataDir)
	if err != nil {
		return failedEvent(UpdateOutcomeRefused, err)
	}
	relay.step("update.discard", "Removing the database backup")
	phases := c.phases()
	locking := phases.Begin("discard.lock")
	_, release, err := c.AcquireLock(ctx, 0)
	locking.End(err)
	if err != nil {
		return failedEvent(UpdateOutcomeRefused,
			fmt.Errorf("the database is in use by another Agent Overflow backend, so its backup is kept for now: %w", err))
	}
	defer release()
	discarding := phases.Begin("discard")
	err = DiscardSnapshot(layout, c.UpdateID)
	discarding.End(err)
	if err != nil {
		outcome := UpdateOutcomeFailed
		if errors.Is(err, errRestoreUnfinished) {
			outcome = UpdateOutcomeRefused
		}
		return failedEvent(outcome, err)
	}
	return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeOK}
}

// requireSnapshot refuses a missing snapshot, or one taken for a different
// update.
func (c UpdateCommand) requireSnapshot(layout Layout) (UpdateEvent, bool) {
	snapshot, found, err := ReadSnapshot(layout)
	if err != nil {
		return failedEvent(UpdateOutcomeFailed, err), false
	}
	if !found {
		return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeNoSnapshot,
			Reason: "there is no backup of the database for this update"}, false
	}
	if snapshot.UpdateID != c.UpdateID {
		return UpdateEvent{Type: UpdateEventResult, Outcome: UpdateOutcomeNoSnapshot,
			Reason: fmt.Sprintf("the database backup belongs to update %q, not %q", snapshot.UpdateID, c.UpdateID)}, false
	}
	return UpdateEvent{}, true
}

func (c UpdateCommand) lockAndPrepare(ctx context.Context, relay *commandRelay, phases *PhaseLog, step string) (func(), UpdateEvent, bool) {
	_, release, result, ok := c.lockAndPrepareFile(ctx, relay, phases, step)
	return release, result, ok
}

// lockAndPrepareFile takes the lock and runs PrepareDataRoot under it,
// timed as the phases <step>.lock and <step>.prepare. Waiting for the lock
// is waiting for the previous backend to stop.
func (c UpdateCommand) lockAndPrepareFile(ctx context.Context, relay *commandRelay, phases *PhaseLog, step string) (*os.File, func(), UpdateEvent, bool) {
	relay.step("update.lock", "Waiting for the previous version to stop")
	locking := phases.Begin(step + ".lock")
	lock, release, err := c.AcquireLock(ctx, UpdateLockWait)
	locking.End(err)
	if err != nil {
		return nil, nil, failedEvent(UpdateOutcomeRefused,
			fmt.Errorf("the database is still in use by another Agent Overflow backend: %w", err)), false
	}
	preparing := phases.Begin(step + ".prepare")
	err = PrepareDataRoot(c.DataDir, PrepareOptions{
		OwnsAppLayout: c.OwnsAppLayout,
		Progress:      relay.copyProgress(phaseRestore, "Finishing an interrupted restore"),
		Phases:        phases,
		Log:           c.log,
	})
	preparing.End(err)
	if err != nil {
		release()
		outcome := UpdateOutcomeFailed
		if IsPendingUpdate(err) {
			outcome = UpdateOutcomeRefused
		}
		return nil, nil, failedEvent(outcome, err), false
	}
	return lock, release, UpdateEvent{}, true
}

func (c UpdateCommand) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c UpdateCommand) log(format string, args ...any) {
	if c.Log != nil {
		c.Log(format, args...)
	}
}

// phases logs the phases this command runs, in its own log.
func (c UpdateCommand) phases() *PhaseLog {
	return NewPhaseLog(c.log, "supervise: update "+c.UpdateID, c.now)
}

func failedEvent(outcome UpdateOutcome, err error) UpdateEvent {
	return UpdateEvent{Type: UpdateEventResult, Outcome: outcome, Reason: err.Error()}
}

// commandHeartbeatInterval is how often a command's relay advances AliveAt
// and samples the command's own work, as a starting backend's reporter does.
const commandHeartbeatInterval = time.Second

// commandRelay reports a command's progress on its output in the command's
// own clock, so the launcher judges one reporter: the command's steps and
// copies are progress; a trial's reports are forwarded with their advances
// restamped; and a heartbeat advances AliveAt, and UpdatedAt when the
// shared sampler finds the command working (a long fsync, say). A failed
// write cancels the command's context.
type commandRelay struct {
	*ProgressRelay
	sampler *startupprogress.Sampler
	now     func() time.Time

	mu      sync.Mutex
	current startupprogress.Progress
	// child is the last forwarded trial report, nil after a step of the
	// command's own.
	child *startupprogress.Progress
	stop  chan struct{}
	// beats joins the heartbeat.
	beats workgroup.Group
}

func (c UpdateCommand) startRelay(ctx context.Context) (*commandRelay, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	out := c.Out
	if out == nil {
		out = io.Discard
	}
	deliver := func(p startupprogress.Progress) error {
		if err := WriteUpdateEvent(out, UpdateEvent{Type: UpdateEventProgress, Progress: &p}); err != nil {
			// The relay delivers nothing after a failure, so this runs once.
			c.log("supervise: the update command's output closed; stopping")
			cancel()
			return err
		}
		return nil
	}
	if c.Progress != nil {
		deliver = func(p startupprogress.Progress) error {
			c.Progress(p)
			return nil
		}
	}
	relay := newCommandRelay(deliver, startupprogress.NewSampler(startupprogress.SamplerOptions{
		Interval: commandHeartbeatInterval, Logf: c.log,
	}), c.now, commandHeartbeatInterval)
	return relay, ctx, cancel
}

// newCommandRelay starts a relay that beats every interval, which should
// be the sampler's interval.
func newCommandRelay(deliver func(startupprogress.Progress) error, sampler *startupprogress.Sampler, now func() time.Time, interval time.Duration) *commandRelay {
	r := &commandRelay{
		ProgressRelay: NewProgressRelay(deliver),
		sampler:       sampler,
		now:           now,
		stop:          make(chan struct{}),
	}
	r.current.StartedAt = now().UnixMilli()
	r.beats.Go(func() { r.heartbeat(interval) })
	return r
}

// close stops the heartbeat and delivers what is queued.
func (r *commandRelay) close() {
	close(r.stop)
	r.beats.Wait()
	_ = r.Close()
}

// advance is a stamp that differs from prev, so a clock that stood still or
// stepped back cannot hide an advance.
func advance(prev, now int64) int64 {
	if now > prev {
		return now
	}
	return prev + 1
}

func (r *commandRelay) heartbeat(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.beat()
		}
	}
}

// beat advances AliveAt, and UpdatedAt when the sampler saw the command
// working, once the command has reported a step.
func (r *commandRelay) beat() {
	progressed := r.sampler.Sample()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current.Phase == "" {
		return
	}
	now := r.now().UnixMilli()
	if progressed {
		r.current.UpdatedAt = advance(r.current.UpdatedAt, now)
	}
	r.current.AliveAt = advance(r.current.AliveAt, now)
	r.Report(r.current)
}

// step reports a step of the command itself.
func (r *commandRelay) step(phase, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UnixMilli()
	r.current.Phase, r.current.Detail = phase, detail
	r.current.Step, r.current.Steps, r.current.UpdatingTo = 0, 0, ""
	r.current.UpdatedAt = advance(r.current.UpdatedAt, now)
	r.current.AliveAt = advance(r.current.AliveAt, now)
	r.child = nil
	r.Report(r.current)
}

// forward reports a trial's report as the command's: its phase and detail,
// with progress where the trial's UpdatedAt changed and a sign of life
// where its AliveAt did.
func (r *commandRelay) forward(p startupprogress.Progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UnixMilli()
	progressed := r.child == nil || p.UpdatedAt != r.child.UpdatedAt
	if progressed {
		r.current.UpdatedAt = advance(r.current.UpdatedAt, now)
	}
	if progressed || p.AliveAt != r.child.AliveAt {
		r.current.AliveAt = advance(r.current.AliveAt, now)
	}
	r.current.Phase, r.current.Detail = p.Phase, p.Detail
	r.current.Step, r.current.Steps, r.current.UpdatingTo = p.Step, p.Steps, p.UpdatingTo
	r.child = &p
	r.Report(r.current)
}

// copyProgress reports a copy's bytes as real progress.
func (r *commandRelay) copyProgress(phase, detail string) CopyProgress {
	return func(copied, total int64) {
		r.step(phase, fmt.Sprintf("%s: %s of %s", detail, FormatBytes(uint64(copied)), FormatBytes(uint64(total))))
	}
}
