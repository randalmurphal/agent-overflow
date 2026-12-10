package boot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	appservice "agent-overflow/internal/app"
	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/platform"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/store"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/transport"
)

// The in-app update's WSL-side commands and the trial they start
// (docs/specs/app-update.md). The Windows launcher runs each command through
// wsl.exe with an explicit argv; its reports are supervise.UpdateEventPrefix
// lines on stdout, the last one the result. The steps live in
// internal/supervise; this file owns argv, the lock, signals and the exit
// code.

// processStarted is when this process started, as near as Go code can
// tell: package variables initialize before main.
var processStarted = time.Now()

// updateBoot times the boot that follows an update, the update's last
// phase: the new version's real boot after a commit, or the previous
// version's after a rollback or failure, from when this process's own work
// starts until it is ready for clients or fails to start. It ends once,
// whichever exit comes first. A nil *updateBoot is a boot that follows no
// update.
type updateBoot struct {
	phase supervise.Phase
	after string
	once  sync.Once
}

// activeUpdateBoot is the boot fatalf ends: a process can exit through
// fatalf from many places, and the boot's phase ends there too.
var activeUpdateBoot atomic.Pointer[updateBoot]

// beginUpdateBoot times the boot that follows the update to `to` from
// started, which committed says applied; nil when to is "".
func beginUpdateBoot(logf func(string, ...any), to string, committed bool, started time.Time) *updateBoot {
	if to == "" {
		return nil
	}
	after := "unsuccessful"
	if committed {
		after = "committed"
	}
	b := &updateBoot{
		phase: supervise.NewPhaseLog(logf, "updater: update to "+to, nil).BeginAt("first-boot", started),
		after: after,
	}
	activeUpdateBoot.Store(b)
	return b
}

// end ends the boot with err, nil once it is ready for clients. Only the
// first call logs.
func (b *updateBoot) end(err error) {
	if b == nil {
		return
	}
	b.once.Do(func() {
		activeUpdateBoot.CompareAndSwap(b, nil)
		b.phase.End(err, "after", b.after)
	})
}

// followedUpdate is the update a WSL backend's boot follows, and whether
// it applied: the launcher's record names a committed one (--updating-to)
// or one that did not apply (--update-failed-to); otherwise the install
// marker names one that took the direct swap, applied or not
// (appupdate.Service.UpdateThisBootFollows).
func followedUpdate(updatingTo string, failure appupdate.LauncherFailure, markerTo string, markerApplied bool) (to string, committed bool) {
	switch {
	case updatingTo != "":
		return updatingTo, true
	case failure.To != "":
		return failure.To, false
	}
	return markerTo, markerApplied
}

// endActiveUpdateBoot ends the boot in progress, if any, with err: the
// process is exiting.
func endActiveUpdateBoot(err error) {
	activeUpdateBoot.Load().end(err)
}

// shutDownAfterRun shuts a desktop window's transport down once its app
// loop has returned, logging a failure as "<prefix>: shutdown: <err>", then
// ends the shutdown of a restart that took the framework's swap
// (appupdate.Service.EndRestart) with the loop's error and the transport's.
// shutdown is nil when no transport started. The caller still exits on
// runErr alone.
func shutDownAfterRun(runErr error, prefix string, shutdown func(context.Context) error, endRestart func(error)) {
	var shutdownErr error
	if shutdown != nil {
		ctx, cancel := context.WithTimeout(context.Background(), transportShutdownTimeout)
		if err := shutdown(ctx); err != nil {
			log.Printf("%s: shutdown: %v", prefix, err)
			shutdownErr = fmt.Errorf("%s shutdown: %w", prefix, err)
		}
		cancel()
	}
	endRestart(errors.Join(runErr, shutdownErr))
}

func isUpdateCommand(name string) bool {
	switch name {
	case supervise.UpdateSpaceCommand, supervise.UpdateSnapshotCommand, supervise.UpdateTrialRunCommand,
		supervise.UpdateRestoreCommand, supervise.UpdateDiscardCommand,
		supervise.UpdateTrialCommand:
		return true
	}
	return false
}

type updateCommandFlags struct {
	id       string
	dataDir  string
	to       string
	attempt  int
	hostDisk *supervise.HostDisk
	reason   string
}

func parseUpdateCommandFlags(name string, args []string) (updateCommandFlags, error) {
	var flags updateCommandFlags
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	set.StringVar(&flags.id, "id", "", "the update id")
	set.StringVar(&flags.dataDir, "data-dir", "", "the data root, as for a boot")
	set.StringVar(&flags.to, "to", "", "the version the trial runs")
	set.IntVar(&flags.attempt, "attempt", 0, "the trial's attempt number")
	set.StringVar(&flags.reason, "reason", "", "why the snapshot is being restored")
	hostFree := set.Int64("host-free", -1, "free bytes on the host drive that holds the data root's disk")
	hostDiskBytes := set.Int64("host-disk-bytes", -1, "bytes the data root's virtual disk occupies on the host drive")
	hostDrive := set.String("host-drive", "", "the host drive's name, for messages")
	if err := set.Parse(args); err != nil {
		return flags, fmt.Errorf("%s: %w", name, err)
	}
	if set.NArg() > 0 {
		return flags, fmt.Errorf("%s: unexpected argument %q", name, set.Arg(0))
	}
	if *hostFree >= 0 {
		flags.hostDisk = &supervise.HostDisk{Free: uint64(*hostFree), Drive: *hostDrive}
		if *hostDiskBytes >= 0 {
			flags.hostDisk.Allocated = uint64(*hostDiskBytes)
		}
	} else if *hostDiskBytes >= 0 || *hostDrive != "" {
		return flags, fmt.Errorf("%s: --host-disk-bytes and --host-drive need --host-free", name)
	}
	if name == supervise.UpdateTrialCommand {
		return flags, nil
	}
	if strings.TrimSpace(flags.id) == "" {
		return flags, fmt.Errorf("%s: --id is required", name)
	}
	if name == supervise.UpdateTrialRunCommand {
		if err := supervise.ValidVersion(flags.to); err != nil {
			return flags, fmt.Errorf("%s: --to: %w", name, err)
		}
		if flags.attempt < 1 {
			return flags, fmt.Errorf("%s: --attempt must be 1 or more", name)
		}
	}
	return flags, nil
}

// runUpdateCommand runs one command and returns the process exit code: 0 for
// a result of ok or prepared, 1 for any other result, 2 for bad argv.
func runUpdateCommand(name string, args []string) int {
	flags, err := parseUpdateCommandFlags(name, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	dataDirRoot = flags.dataDir
	relocateOffWindowsDriveMount()
	if name == supervise.UpdateTrialCommand {
		return runUpdateTrial()
	}

	// A write to a closed stdout must return EPIPE rather than kill this
	// process with its trial still running: the failed write is how a
	// command learns that the launcher is gone.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	out := os.Stdout
	dataDir := bootSettingsDir()
	command := supervise.UpdateCommand{
		DataDir:     dataDir,
		UpdateID:    flags.id,
		Out:         out,
		AcquireLock: acquireUpdateLock,
		SchemaVersion: func() (int, error) {
			return store.ReadSchemaVersion(filepath.Join(dataDir, supervise.DatabaseFiles()[0]))
		},
		Log: log.Printf,
	}
	// The command's own duration: the launcher's wait for it, in its
	// summary, also counts starting it through wsl.exe.
	running := supervise.NewPhaseLog(log.Printf, "update: "+name+" "+flags.id, nil).Begin("command")
	if err := supervise.WriteUpdateEvent(out, command.Started()); err != nil {
		log.Printf("update: %s: report start: %v", name, err)
	}
	result := runUpdateStep(ctx, name, flags, command)
	if err := supervise.WriteUpdateEvent(out, result); err != nil {
		log.Printf("update: %s: report the result: %v", name, err)
	}
	// Every outcome but the two that succeed fails the command with its
	// reason.
	code, failure := 1, errors.New(result.Reason)
	switch result.Outcome {
	case supervise.UpdateOutcomeOK, supervise.UpdateOutcomePrepared:
		code, failure = 0, nil
	case supervise.UpdateOutcomeRolledBack, supervise.UpdateOutcomeRefused, supervise.UpdateOutcomeChanged,
		supervise.UpdateOutcomeNoSnapshot, supervise.UpdateOutcomeFailed:
	}
	running.End(failure, "outcome", result.Outcome)
	return code
}

func runUpdateStep(ctx context.Context, name string, flags updateCommandFlags, command supervise.UpdateCommand) supervise.UpdateEvent {
	if command.DataDir == "" {
		return supervise.UpdateEvent{Type: supervise.UpdateEventResult, Outcome: supervise.UpdateOutcomeRefused,
			Reason: "cannot determine the data directory"}
	}
	switch name {
	case supervise.UpdateSpaceCommand:
		return command.Space(flags.hostDisk)
	case supervise.UpdateSnapshotCommand:
		return command.Snapshot(ctx, flags.hostDisk)
	case supervise.UpdateTrialRunCommand:
		executable, err := os.Executable()
		if err != nil {
			return supervise.UpdateEvent{Type: supervise.UpdateEventResult, Outcome: supervise.UpdateOutcomeRefused,
				Reason: fmt.Sprintf("cannot find this binary's own path: %v", err)}
		}
		trialArgs := []string{supervise.UpdateTrialCommand}
		if flags.dataDir != "" {
			trialArgs = append(trialArgs, "--data-dir", flags.dataDir)
		}
		return command.TrialRun(ctx, supervise.TrialRunOptions{
			Binary: executable, Args: trialArgs,
			TargetVersion: flags.to, Attempt: flags.attempt,
		})
	case supervise.UpdateRestoreCommand:
		reason := flags.reason
		if reason == "" {
			reason = "the update did not finish"
		}
		return command.Restore(ctx, reason)
	case supervise.UpdateDiscardCommand:
		return command.Discard(ctx)
	}
	return supervise.UpdateEvent{Type: supervise.UpdateEventResult, Outcome: supervise.UpdateOutcomeRefused,
		Reason: "unknown update command " + name}
}

// acquireUpdateLock is the backend lock for an update command. The lock's
// file is what the trial inherits.
func acquireUpdateLock(ctx context.Context, wait time.Duration) (*os.File, func(), error) {
	lock, err := waitForBackendInstanceLock(ctx, bootSettingsDir(), wait)
	if err != nil {
		return nil, nil, err
	}
	return lock.file, func() {
		// flock belongs to the open file description, so a forked child's
		// copy keeps it until exec: unlock rather than rely on the close.
		if err := unlockFile(lock.file); err != nil {
			log.Printf("update: unlock the backend lock: %v", err)
		}
		if err := lock.file.Close(); err != nil {
			log.Printf("update: release the backend lock: %v", err)
		}
	}, nil
}

// trialBackend is the boot a trial proves: start runs until prepared or
// failure, and shutdown is the ordered teardown after the supervisor asks
// the trial to stop.
type trialBackend interface {
	start(ctx context.Context) error
	shutdown()
}

// runUpdateTrial is the trial: the platform's backend boot with no window and
// no client, judged by the process that started it.
func runUpdateTrial() int {
	return runTrialProtocol(newTrialAppBackend)
}

// runTrialProtocol speaks the trial's side of the channel around a boot. It
// reports progress, then prepared or failed, and then waits for the
// supervisor to stop it or go away.
func runTrialProtocol(newBackend func(observe func(startupprogress.Progress)) trialBackend) int {
	conn, err := supervise.OpenChildChannel(os.LookupEnv, os.Unsetenv)
	if err != nil {
		log.Printf("update trial: %v", err)
		return 2
	}
	if conn == nil {
		log.Printf("update trial: started without a supervisor channel; run %s instead", supervise.UpdateTrialRunCommand)
		return 2
	}
	defer func() {
		if err := conn.Close(); err != nil {
			log.Printf("update trial: close the supervisor channel: %v", err)
		}
	}()
	opening, err := conn.Receive()
	if err != nil || opening.Type != supervise.MsgActivate || !opening.Trial {
		log.Printf("update trial: the opening frame is not a trial's activate (%+v, %v)", opening, err)
		return 2
	}
	fail := func(reason string) int {
		log.Printf("update trial: %s", reason)
		if err := conn.Send(supervise.Message{Type: supervise.MsgFailed, Reason: reason}); err != nil {
			log.Printf("update trial: report the failure: %v", err)
		}
		return 1
	}
	lock, err := supervise.AdoptInheritedLock(os.LookupEnv, os.Unsetenv)
	if err != nil {
		return fail(err.Error())
	}
	if lock == nil {
		return fail("the trial was started without the data root's lock")
	}
	// The inherited lock's descriptor stays open for the trial's life: a
	// collected *os.File closes it.
	defer runtime.KeepAlive(lock)
	if err := conn.Send(supervise.Message{
		Type: supervise.MsgHello, ProtocolVersion: supervise.ProtocolVersion,
		Version: version, ReportsProgress: true,
	}); err != nil {
		log.Printf("update trial: greet the supervisor: %v", err)
		return 1
	}
	log.Printf("update trial: booting %s for update %s", version, opening.UpdateID)

	// Signals are caught from here on, so a stop during the boot cancels it
	// (a migration rolls back) and a stop after prepared runs the ordered
	// shutdown.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	// The supervisor closing the channel is the stop request of last resort:
	// a parent that died cannot send SIGTERM.
	supervisorGone := make(chan struct{})
	go func() {
		defer close(supervisorGone)
		for {
			if _, err := conn.Receive(); err != nil {
				return
			}
		}
	}()
	stopRequested := make(chan struct{})
	go func() {
		select {
		case sig := <-signals:
			log.Printf("update trial: received %s", sig)
		case <-supervisorGone:
			log.Printf("update trial: the supervisor closed the channel")
		}
		close(stopRequested)
	}()

	progress := supervise.NewProgressRelay(func(p startupprogress.Progress) error {
		return conn.Send(supervise.Message{Type: supervise.MsgProgress, Progress: &p})
	})
	backend := newBackend(progress.Report)
	// The shutdown closes the store, whose close-time WAL checkpoint the
	// trial's parent waits on (trial.stop).
	shutdown := func() {
		stopping := supervise.NewPhaseLog(log.Printf, "update trial", nil).Begin("shutdown")
		backend.shutdown()
		stopping.End(nil)
	}
	bootCtx, bootCancel := context.WithCancel(context.Background())
	defer bootCancel()
	cancelBootOnShutdownRequest(bootCtx, bootCancel, stopRequested)
	startErr := backend.start(bootCtx)
	if err := progress.Close(); err != nil {
		log.Printf("update trial: forward progress: %v", err)
	}
	if startErr != nil {
		reason := startErr.Error()
		if bootCtx.Err() != nil {
			reason = "the trial was stopped before it finished starting"
		}
		code := fail(reason)
		shutdown()
		return code
	}
	if err := conn.Send(supervise.Message{Type: supervise.MsgPrepared, UpdateID: opening.UpdateID}); err != nil {
		log.Printf("update trial: report prepared: %v", err)
	}
	log.Printf("update trial: prepared; waiting to be stopped")
	<-stopRequested
	shutdown()
	return 0
}

// trialAppBackend is the production trial: the headless boot with
// unattended work parked, an ephemeral loopback listener that is not pinned,
// and none of the boot-time update reconciliation or notices, which belong
// to the published version's boot.
type trialAppBackend struct {
	app *appservice.App
	srv *transport.Server
}

func newTrialAppBackend(observe func(startupprogress.Progress)) trialBackend {
	syncShellEnvForBoot()
	appService := newApp()
	appservice.ParkUnattendedWork(appService)
	if platform.IsWSL() {
		// As runHeadless: nothing is advertised before the launcher reports
		// the Windows network, and a trial has no launcher connection.
		appservice.ExpectNativeNetwork(appService)
	}
	srv := bootTransport(appService, "127.0.0.1:0", bootTransportOptions{
		BackendLockHeldBySupervisor: true,
		IgnorePersistedNetwork:      true,
		NoPortPin:                   true,
		BootProgressObserver:        observe,
	})
	return &trialAppBackend{app: appService, srv: srv}
}

func (b *trialAppBackend) start(ctx context.Context) error { return b.app.Start(ctx) }

func (b *trialAppBackend) shutdown() { shutdownHeadless(b.app, b.srv) }
