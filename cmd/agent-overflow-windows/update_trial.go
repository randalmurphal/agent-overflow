//go:build windows

// update_trial.go is the launcher's side of trial-and-rollback updates
// (docs/specs/app-update.md): the old launcher's hand-off, the new launcher's
// --update-preflight and --update-apply modes, and the recovery a launcher at
// the install path runs before it starts WSL. The order and the recovery
// table live in wsllauncher.UpdateSequence; this file supplies the Windows
// side effects.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"agent-overflow/internal/selfupdate"
	"agent-overflow/internal/startuppage"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/wsldistro"
	"agent-overflow/internal/wsllauncher"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	// updatePreflightTimeout bounds the new launcher's preflight: writing
	// and installing its payload into WSL, then asking it what it is and
	// whether the snapshot fits.
	updatePreflightTimeout = 3 * time.Minute
	// updateParentExitTimeout is how long a launcher waits for the one it
	// replaces to exit, as the Wails swap helper does.
	updateParentExitTimeout = 30 * time.Second
)

// errLegacyTarget is a target launcher that predates the trial flow. It
// writes no preflight answer, and the existing swap installs it.
var errLegacyTarget = errors.New("the new launcher predates trial updates")

// beginTrialUpdate is steps 2 and 3 of the Windows sequence: stage the new
// launcher, have it stage and check its payload, record the update durably,
// start the new launcher and quit. It returns errLegacyTarget when the target
// cannot run the trial, and nil only once the app is quitting. The handoff
// is the update's first timed phase; this launcher's shutdown follows it.
// Choosing the swap is logged on swap, as the branch taken: skipped for the
// running version, and for a target that writes no preflight answer the
// handoff's time with branch=swap, never a failed handoff.
func (a *launcherApp) beginTrialUpdate(ctx context.Context, directive selfupdate.InstallDirective, staged string, digest []byte, swap *supervise.SwapTiming) (err error) {
	// The same version has the same schema: nothing for a trial to prove.
	if directive.Version == payloadVersion {
		swap.Phases().Skip("handoff", "the target is the running version")
		return errLegacyTarget
	}
	a.mu.Lock()
	distro, stable, transient := a.payloadDistro, a.payloadPath, a.payloadTransient
	a.mu.Unlock()
	if distro == "" || stable == "" {
		return errors.New("the running backend's install location is unknown")
	}
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		return errors.New(`resolve %APPDATA%\agent-overflow`)
	}
	install, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate this launcher: %w", err)
	}
	id, err := supervise.NewUpdateID()
	if err != nil {
		return err
	}
	handing := supervise.NewPhaseLog(log.Printf, "updater: update "+id, nil).Begin("handoff")
	defer func() {
		if errors.Is(err, errLegacyTarget) {
			swap.Declined(handing)
			return
		}
		handing.End(err)
	}()
	launcherPath := wsllauncher.StagedLauncherPath(dir, id)
	// StageCopy verifies the digest of the bytes it writes, so the file the
	// new launcher runs from is the one the backend verified.
	if _, err := selfupdate.StageCopy(staged, filepath.Dir(launcherPath), filepath.Base(launcherPath), digest); err != nil {
		return fmt.Errorf("stage the new launcher: %w", err)
	}
	discardLauncher := func() {
		if err := os.Remove(launcherPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("updater: remove the staged launcher: %v", err)
		}
	}
	if err := probeWritable(filepath.Dir(install)); err != nil {
		discardLauncher()
		return fmt.Errorf("the folder %s cannot be written, so the update could not be installed: %w", filepath.Dir(install), err)
	}

	answerPath := wsllauncher.PreflightAnswerPath(dir, id)
	answer, found, err := runLauncherPreflight(ctx, launcherPath, answerPath, id, distro, stable)
	if removeErr := os.Remove(answerPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		log.Printf("updater: remove the preflight answer: %v", removeErr)
	}
	if err != nil {
		discardLauncher()
		return err
	}
	if !found {
		discardLauncher()
		return errLegacyTarget
	}
	if err := answer.Err(); err != nil {
		discardLauncher()
		return err
	}
	record := supervise.LauncherRecord{
		Distro: distro, StablePayload: stable, StagedPayload: answer.StagedPayload,
		StagedLauncher: launcherPath, InstallPath: install, TargetFingerprint: answer.Fingerprint,
	}
	payloads := newUpdatePayloads()
	if answer.Version != directive.Version {
		discardLauncher()
		if err := payloads.RemoveStagedPayload(ctx, record); err != nil {
			log.Printf("updater: remove the staged backend: %v", err)
		}
		return fmt.Errorf("the downloaded %s reports version %s", directive.Version, answer.Version)
	}
	recordPath := supervise.LauncherRecordPath(dir, launcherRuntimeMode(), distro)
	if _, err := wsllauncher.BeginLauncherUpdate(recordPath, record, payloadVersion, directive.Version, id, time.Now()); err != nil {
		discardLauncher()
		if removeErr := payloads.RemoveStagedPayload(ctx, record); removeErr != nil {
			log.Printf("updater: remove the staged backend: %v", removeErr)
		}
		return fmt.Errorf("record the update: %w", err)
	}
	if err := startApplier(recordPath, launcherPath, id, distro, transient); err != nil {
		// Settled before the error is reported, so no later launch tries
		// to resume an update whose new launcher never ran.
		if settleErr := wsllauncher.SettleLauncherUpdate(recordPath, id, supervise.UpdateFailed,
			"the new launcher could not be started: "+err.Error(), time.Now()); settleErr != nil {
			log.Printf("updater: settle update %s: %v", id, settleErr)
		}
		return fmt.Errorf("start the new launcher: %w", err)
	}
	log.Printf("updater: update %s to %s handed to %s", id, directive.Version, launcherPath)
	// The verified copy is now durably owned by the applier in runtime/;
	// retire the backend's staged source so a downgrade to a pre-scope build
	// leaves no orphaned executable or empty scope directory behind. Failures
	// earlier in this function return before here, preserving retry.
	if retireErr := selfupdate.RetireStagedFile(dir, directive); retireErr != nil {
		log.Printf("updater: retire staged source %s: %v", staged, retireErr)
	}
	armUpdateExitWatchdog(updateRestartExitWatchdogDelay, nil)
	a.wails.Quit()
	return nil
}

// runLauncherPreflight runs the new launcher's --update-preflight and reads
// its answer. found is false when the launcher wrote none.
func runLauncherPreflight(ctx context.Context, launcherPath, answerPath, id, distro, stable string) (wsllauncher.PreflightAnswer, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, updatePreflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, launcherPath, launcherArgs(
		"--update-preflight", answerPath, "--update-id", id, "--distro", distro, "--update-stable", stable)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err != nil {
		// A launcher that predates the flow exits non-zero on the unknown
		// flag, which is not a failure: the answer file decides.
		log.Printf("updater: the new launcher's preflight exited: %v", err)
		if ctx.Err() != nil {
			return wsllauncher.PreflightAnswer{}, false, fmt.Errorf("the new launcher did not finish its checks within %s", updatePreflightTimeout)
		}
	}
	return wsllauncher.ReadPreflightAnswer(answerPath)
}

// runUpdatePreflightMode is `--update-preflight`: install this launcher's
// payload beside the stable one and ask it what it is and whether the
// update's database snapshot fits (wsllauncher.PreflightStagedPayload). The
// answer file is the whole result.
func runUpdatePreflightMode(ctx context.Context, flags launcherFlags) int {
	answer := preflightStagedPayload(ctx, flags)
	if !answer.OK {
		log.Printf("updater: preflight for update %s failed: %s", flags.UpdateID, answer.Reason)
	}
	if err := wsllauncher.WritePreflightAnswer(flags.UpdatePreflight, answer); err != nil {
		log.Printf("updater: write the preflight answer: %v", err)
		return 1
	}
	return 0
}

func preflightStagedPayload(ctx context.Context, flags launcherFlags) wsllauncher.PreflightAnswer {
	ctx, cancel := context.WithTimeout(ctx, updatePreflightTimeout)
	defer cancel()
	return wsllauncher.PreflightStagedPayload(ctx, preflightHost{launcherUpdateHost{UpdatePayloads: newUpdatePayloads()}},
		wsllauncher.PreflightRequest{
			ID: flags.UpdateID, Distro: flags.Distro, Stable: flags.UpdateStable,
			Version: payloadVersion, Fingerprint: embeddedPayloadFingerprint(),
		})
}

// preflightHost is wsllauncher.PreflightHost on Windows.
type preflightHost struct {
	launcherUpdateHost
}

// InstallEmbeddedPayload writes this launcher's payload into the distro.
func (preflightHost) InstallEmbeddedPayload(ctx context.Context, distro, staged string) error {
	tmp, err := writeEmbeddedPayload()
	if err != nil {
		return fmt.Errorf("write the new backend: %w", err)
	}
	defer removeStagedPayload(tmp)
	return wsllauncher.InstallPayload(ctx, distro, tmp, staged)
}

// waitForParentLauncher waits for the launcher that started this one to
// exit, so this one can claim the single-instance identity. The wait holds
// a handle to the process whose creation time matches, so a reused process
// id is never waited on. The wait is the previous launcher's shutdown, an
// update's phase, so it is timed.
func waitForParentLauncher(ctx context.Context, parent supervise.ProcessRef) error {
	waiting := supervise.NewPhaseLog(log.Printf, "launcher", nil).Begin("wait-previous")
	err := supervise.WaitForExit(ctx, parent, updateParentExitTimeout)
	waiting.End(err, "pid", parent.PID)
	if err != nil {
		return fmt.Errorf("the previous launcher (pid %d): %w", parent.PID, err)
	}
	return nil
}

// failUpdateBeforeApply settles an update whose previous launcher never
// exited, so the next launch reports it rather than resuming it. One that
// already started a trial stays pending, and the next launch recovers it.
func failUpdateBeforeApply(id, distro string, cause error) {
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		return
	}
	recordPath := supervise.LauncherRecordPath(dir, launcherRuntimeMode(), distro)
	if err := wsllauncher.SettleLauncherUpdate(recordPath, id, supervise.UpdateFailed, cause.Error(), time.Now()); err != nil {
		log.Printf("updater: settle update %s: %v", id, err)
	}
}

// startLauncherAfterThis starts a launcher that waits for this one to exit
// before it claims the single-instance identity.
func startLauncherAfterThis(path string, args ...string) error {
	cmd, err := launcherAfterThis(path, args...)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// startApplier starts the launcher at path to apply update id once this one
// exits, and names it in the record before this one can exit, so a launch
// in between joins the update instead of settling it. transient is this
// launch's choice of distro, which the applier's relaunch carries.
func startApplier(recordPath, path, id, distro string, transient bool) error {
	cmd, err := launcherAfterThis(path, append([]string{"--update-apply", id}, wsllauncher.DistroArgs(distro, transient)...)...)
	if err != nil {
		return err
	}
	if err := wsllauncher.StartApplier(cmd, recordPath, id); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// launcherAfterThis is the command for a launcher that outlives this one
// and waits for it to exit.
func launcherAfterThis(path string, args ...string) (*exec.Cmd, error) {
	self, err := supervise.CurrentProcessRef()
	if err != nil {
		return nil, fmt.Errorf("name this launcher: %w", err)
	}
	cmd := exec.Command(path, launcherArgs(append(args, "--wait-pid", strconv.Itoa(self.PID), "--wait-start", self.Start)...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	return cmd, nil
}

// launcherArgs carries this launcher's profile to one it starts.
func launcherArgs(args ...string) []string {
	if activeProfile != "" {
		return append([]string{"--profile", activeProfile}, args...)
	}
	return args
}

// probeWritable proves a file can be created in dir, which publishing the
// new launcher beside the old one needs.
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".agent-overflow-update-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	closeErr := f.Close()
	if err := os.Remove(name); err != nil {
		return err
	}
	return closeErr
}

func newUpdatePayloads() wsllauncher.UpdatePayloads {
	return wsllauncher.UpdatePayloads{Runner: wsllauncher.UpdateCommandRunner{Logf: log.Printf}}
}

// updateSequence builds the sequence for the record of this runtime
// profile and distro, with the loading page as its progress sink.
func (a *launcherApp) updateSequence(dir, distro string) wsllauncher.UpdateSequence {
	return wsllauncher.UpdateSequence{
		RecordPath: supervise.LauncherRecordPath(dir, launcherRuntimeMode(), distro),
		Host:       launcherUpdateHost{UpdatePayloads: newUpdatePayloads(), configDir: dir},
		Progress:   a.loading.SetProgress,
		Logf:       log.Printf,
	}
}

// runUpdateApply is --update-apply: run the update from its record with the
// loading page showing progress, then start the install path and quit. The
// window hides instead of closing while the update runs. A launch while it
// runs joins the update (wsllauncher.Join): this window hides for it, and
// once the update ends this launcher quits and leaves the rest to it.
// transient is the choice of distro the install path is started with.
func (a *launcherApp) runUpdateApply(ctx context.Context, id, distro string, transient bool) {
	w := a.win()
	a.updateRunning.Store(true)
	w.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		if a.updateRunning.Load() {
			event.Cancel()
			w.Hide()
		}
	})
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		a.updateRunning.Store(false)
		a.showUpdateFailure("The update could not start.", `%APPDATA% could not be resolved.`)
		return
	}
	a.loading.Begin(time.Now())
	sequence := a.updateSequence(dir, distro)
	go wsllauncher.WatchJoiner(ctx, sequence.RecordPath, wsllauncher.UpdateJoinPoll, a.yieldToJoiner, log.Printf)
	self, err := supervise.CurrentProcessRef()
	if err != nil {
		a.updateRunning.Store(false)
		log.Printf("updater: update %s: name this launcher: %v", id, err)
		a.showUpdateFailure("The update could not start.", "Start Agent Overflow again to retry it. Details are in the launcher log.")
		return
	}
	sequence.Self = self
	publisher := wsllauncher.NewProgressPublisher(wsllauncher.UpdateProgressPath(sequence.RecordPath), wsllauncher.UpdateJoinPoll, log.Printf)
	show := sequence.Progress
	sequence.Progress = func(p startupprogress.Progress) {
		show(p)
		publisher.Report(p)
	}
	record, found, err := supervise.LoadLauncherRecord(sequence.RecordPath)
	if err == nil && found {
		target := record.Update.To
		progress := sequence.Progress
		sequence.Progress = func(p startupprogress.Progress) {
			p.UpdatingTo = target
			progress(p)
		}
		sequence.Progress(startupprogress.Progress{Phase: "update.start", Detail: "Preparing the update"})
	}
	end, err := sequence.Apply(ctx, id)
	if closeErr := publisher.Close(); closeErr != nil {
		log.Printf("updater: update %s: %v", id, closeErr)
	}
	a.updateRunning.Store(false)
	if joined, joinedErr := wsllauncher.JoinerRunning(sequence.RecordPath); joinedErr != nil {
		log.Printf("updater: look for a launch joined to update %s: %v", id, joinedErr)
	} else if joined {
		log.Printf("updater: update %s ended (%s, %v); the joined launch takes over", id, end.State, err)
		a.wails.Quit()
		return
	}
	switch {
	case errors.Is(err, wsllauncher.ErrNoUpdateRecord):
		log.Printf("updater: update %s has no record; starting the installed version", id)
	case err != nil:
		log.Printf("updater: update %s: %v", id, err)
		a.showUpdateFailure("The update could not finish.",
			"Start Agent Overflow again to finish it. Details are in the launcher log.")
		return
	case !end.Settled():
		log.Printf("updater: update %s: %s", id, end.Reason)
		a.showUpdateFailure("The update did not finish, and the database backup could not be restored.",
			"Nothing was started, so the data is left as it is. Start Agent Overflow again to retry the restore. Details are in the launcher log.")
		return
	default:
		log.Printf("updater: update %s ended %s", id, end.State)
	}
	a.relaunchInstallPath(sequence.RecordPath, distro, transient)
}

// yieldToJoiner is WatchJoiner's call while a launch that joined the update
// runs: the window hides for it while the update runs, and once the update
// ended, as when this window shows why it could not finish, this launcher
// quits so the joined launch decides.
func (a *launcherApp) yieldToJoiner() bool {
	if a.updateRunning.Load() {
		if w := a.win(); w != nil && a.yielded.CompareAndSwap(false, true) {
			log.Printf("updater: a launch joined the update; hiding this window")
			w.Hide()
		}
		return false
	}
	log.Printf("updater: a launch joined the ended update; leaving it to that launch")
	a.wails.Quit()
	return true
}

// relaunchInstallPath starts the launcher at the install path, which waits
// for this one to exit and launches distro with the same choice, and quits.
func (a *launcherApp) relaunchInstallPath(recordPath, distro string, transient bool) {
	record, found, err := supervise.LoadLauncherRecord(recordPath)
	if err != nil || !found {
		log.Printf("updater: no install path to start (found=%v): %v", found, err)
		a.showUpdateFailure("The update finished, but Agent Overflow could not be restarted.", "Start Agent Overflow again.")
		return
	}
	if err := startLauncherAfterThis(record.InstallPath, wsllauncher.DistroArgs(distro, transient)...); err != nil {
		log.Printf("updater: start %s: %v", record.InstallPath, err)
		a.showUpdateFailure("The update finished, but Agent Overflow could not be restarted.", "Start Agent Overflow again.")
		return
	}
	a.wails.Quit()
}

// reconcileUpdate runs the recovery table for distro's record before its
// backend starts, first waiting out an update another launcher is applying
// while the window shows its progress. It returns false when this launch
// must not start the backend: it handed off to the new launcher, left the
// launch to the install path, or shows why it cannot start. transient is
// launchAndShow's: the choice of distro a launcher it starts carries.
func (a *launcherApp) reconcileUpdate(ctx context.Context, distro string, transient bool) bool {
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		return true
	}
	sequence := a.updateSequence(dir, distro)
	fingerprint := embeddedPayloadFingerprint()
	decision, err := sequence.Reconcile(ctx, fingerprint)
	for err == nil && decision.Action == wsllauncher.ReconcileJoin {
		if sequence.Self, err = supervise.CurrentProcessRef(); err != nil {
			break
		}
		decision, err = sequence.Join(ctx, decision.Record, fingerprint)
		// The applier's last report is not this launch's.
		a.loading.ClearProgress()
	}
	if err != nil {
		log.Printf("updater: reconcile the update record: %v", err)
		a.showUpdateFailure("Agent Overflow could not read its update record.",
			"Nothing was started, so the data is left as it is. Details are in the launcher log.")
		return false
	}
	switch decision.Action {
	case wsllauncher.ReconcileLaunch:
	case wsllauncher.ReconcileJoin:
		// The loop above joins until the applier settles the record.
		log.Printf("updater: update %s still answers join after its applier settled", decision.Record.Update.ID)
		a.showUpdateFailure("Agent Overflow could not read its update record.",
			"Nothing was started, so the data is left as it is. Details are in the launcher log.")
		return false
	case wsllauncher.ReconcileHandOff:
		log.Printf("updater: resuming update %s with %s", decision.Record.Update.ID, decision.Record.StagedLauncher)
		if err := startApplier(sequence.RecordPath, decision.Record.StagedLauncher, decision.Record.Update.ID, distro, transient); err != nil {
			log.Printf("updater: start %s: %v", decision.Record.StagedLauncher, err)
			a.showUpdateFailure("The update could not resume.", "Start Agent Overflow again. Details are in the launcher log.")
			return false
		}
		a.wails.Quit()
		return false
	case wsllauncher.ReconcileRelaunch:
		log.Printf("updater: update %s committed while this launch waited; starting %s", decision.Record.Update.ID, decision.Record.InstallPath)
		if err := startLauncherAfterThis(decision.Record.InstallPath, wsllauncher.DistroArgs(distro, transient)...); err != nil {
			log.Printf("updater: start %s: %v", decision.Record.InstallPath, err)
			a.showUpdateFailure("The update finished, but Agent Overflow could not be restarted.", "Start Agent Overflow again.")
			return false
		}
		a.wails.Quit()
		return false
	case wsllauncher.ReconcileResume:
		log.Printf("updater: resuming migration %s", decision.Record.Update.ID)
		if end := sequence.ResumeMigration(ctx, decision.Record); !end.Launch {
			a.showUpdateFailure(end.Title, end.Detail)
			return false
		}
		a.loading.ClearProgress()
	case wsllauncher.ReconcileBlocked:
		log.Printf("updater: update %s blocks this launch: %s", decision.Record.Update.ID, decision.Reason)
		title, detail := "The update did not finish, and the database backup could not be restored.",
			"Nothing was started, so the data is left as it is. Start Agent Overflow again to retry the restore. Details are in the launcher log."
		if decision.Record.Update.State == supervise.UpdateCommitted {
			version := startupprogress.DisplayVersion(truncateRunes(decision.Record.Update.To, 40))
			title, detail = "The update to "+version+" could not be installed.",
				"Its new launcher is missing. Install "+version+" from the releases page."
		}
		a.showUpdateFailure(title, detail)
		return false
	}
	args := decision.BackendArgs(payloadVersion)
	a.backendUpdateArgs.Store(&args)
	return true
}

// migrateBeforeLaunch is the no-live-migration gate: the backend at payload
// refused to migrate its database live and was stopped, so the database is
// migrated through a snapshot and a trial of that payload before it starts
// again (wsllauncher.UpdateSequence.Migrate). It returns false when the
// launch must not continue; the window then shows why. A remembered failed
// trial of this build over this schema version stops the migration unless
// retry is set; its page offers Retry, which runs this launch again with
// retry set.
func (a *launcherApp) migrateBeforeLaunch(ctx context.Context, distro, payload string, pending *wsllauncher.MigrationsPendingError, transient, retry bool) bool {
	log.Printf("updater: %v; migrating the database through a trial", pending)
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		a.showUpdateFailure("Agent Overflow could not start the database upgrade this version needs.",
			`%APPDATA% could not be resolved, so the upgrade has nowhere to record its progress. Nothing was started.`)
		return false
	}
	// The refused boot's last report is not the upgrade's.
	a.loading.ClearProgress()
	end := a.updateSequence(dir, distro).Migrate(ctx, wsllauncher.MigrationRequest{
		Distro: distro, Payload: payload, Version: payloadVersion, Schema: pending.Database, Retry: retry,
	})
	if !end.Launch && end.Retry {
		a.migrationRetry.Store(&launchTarget{distro: distro, transient: transient})
		a.showFailurePage(migrationRetryPage(end.Title, end.Detail))
		return false
	}
	if !end.Launch {
		a.showUpdateFailure(end.Title, end.Detail)
		return false
	}
	a.loading.ClearProgress()
	return true
}

// showUpdateFailure puts a fixed-copy failure page in the window.
func (a *launcherApp) showUpdateFailure(title, detail string) {
	a.showFailurePage(failurePage(title, detail, ""))
}

// showFailurePage puts page in the window as the startup failure.
func (a *launcherApp) showFailurePage(page startuppage.Failure) {
	a.startupFailure.Store(&page)
	if w := a.win(); w != nil {
		w.SetURL("/startup-error")
	}
}

// launcherUpdateHost is wsllauncher.UpdateHost on Windows.
type launcherUpdateHost struct {
	wsllauncher.UpdatePayloads
	configDir string
}

// HostDisk reads the drive that holds the distro's virtual disk, and the
// disk's size on it, from the WSL registration. A disk whose size cannot be
// read counts as holding nothing beyond what its filesystem uses.
func (h launcherUpdateHost) HostDisk(distro string) (supervise.HostDisk, bool) {
	base, vhd, err := distroDiskPaths(distro)
	if err != nil {
		log.Printf("updater: locate %s's disk: %v", distro, err)
		return supervise.HostDisk{}, false
	}
	free, err := driveFreeBytes(base)
	if err != nil {
		log.Printf("updater: free space for %s's disk: %v", distro, err)
		return supervise.HostDisk{}, false
	}
	allocated, err := fileAllocatedBytes(vhd)
	if err != nil {
		log.Printf("updater: size of %s's disk: %v", distro, err)
	}
	return supervise.HostDisk{Free: free, Allocated: allocated, Drive: filepath.VolumeName(base)}, true
}

// InvalidatePayloadRecord clears wsl.json's installed payload. Isolated
// profiles never write wsl.json (persistSuccessfulLaunch).
func (h launcherUpdateHost) InvalidatePayloadRecord(supervise.LauncherRecord) error {
	if activeProfile != "" {
		return nil
	}
	return wsldistro.InvalidatePayload(h.configDir)
}

// RecordPayload records the committed payload in wsl.json: the trial was a
// successful boot of those bytes.
func (h launcherUpdateHost) RecordPayload(record supervise.LauncherRecord) error {
	if activeProfile != "" {
		return nil
	}
	cfg, err := wsldistro.Load(h.configDir)
	if err != nil {
		log.Printf("updater: read wsl.json before recording the new backend: %v", err)
	}
	if cfg == nil {
		cfg = &wsldistro.Config{}
	}
	cfg.InstalledSHA256 = record.TargetFingerprint
	cfg.InstalledVer = record.Update.To
	cfg.InstalledDistro = record.Distro
	cfg.InstalledBinPath = record.StablePayload
	return wsldistro.Save(h.configDir, cfg)
}

// PublishLauncher replaces the install path with the staged launcher.
func (h launcherUpdateHost) PublishLauncher(record supervise.LauncherRecord) error {
	return wsllauncher.PublishLauncherFile(record.StagedLauncher, record.InstallPath, record.Update.ID, replaceFile)
}

// RemoveLauncherResidue deletes the staged launcher and set-aside files.
func (h launcherUpdateHost) RemoveLauncherResidue(record supervise.LauncherRecord) error {
	return wsllauncher.RemoveLauncherFiles(record)
}

// replaceFile is MoveFileEx with REPLACE_EXISTING and WRITE_THROUGH, retried
// briefly because a scanner may hold a new file for a moment.
func replaceFile(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err = windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
		if err == nil || attempt == 4 {
			return err
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// lxssKey is where WSL registers each distribution for the current user.
const lxssKey = `Software\Microsoft\Windows\CurrentVersion\Lxss`

// distroDiskPaths is the directory that holds distro's virtual disk and the
// disk's path.
func distroDiskPaths(distro string) (base, vhd string, err error) {
	root, err := registry.OpenKey(registry.CURRENT_USER, lxssKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return "", "", err
	}
	defer closeRegistryKey(root, lxssKey)
	names, err := root.ReadSubKeyNames(-1)
	if err != nil {
		return "", "", err
	}
	for _, name := range names {
		key, err := registry.OpenKey(root, name, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		registered, _, nameErr := key.GetStringValue("DistributionName")
		base, _, baseErr := key.GetStringValue("BasePath")
		file, _, fileErr := key.GetStringValue("VhdFileName")
		closeRegistryKey(key, lxssKey+`\`+name)
		if nameErr != nil || !strings.EqualFold(registered, distro) {
			continue
		}
		if baseErr != nil {
			return "", "", fmt.Errorf("read %s's BasePath: %w", distro, baseErr)
		}
		if errors.Is(fileErr, registry.ErrNotExist) {
			file = "ext4.vhdx"
		} else if fileErr != nil {
			return "", "", fmt.Errorf("read %s's VhdFileName: %w", distro, fileErr)
		}
		base = strings.TrimPrefix(base, `\\?\`)
		return base, filepath.Join(base, file), nil
	}
	return "", "", fmt.Errorf("%s is not registered under HKCU\\%s", distro, lxssKey)
}

// closeRegistryKey closes a key opened only for reading. What was read
// stands, so a failure is logged.
func closeRegistryKey(key registry.Key, path string) {
	if err := key.Close(); err != nil {
		log.Printf("launcher: close registry key HKCU\\%s: %v", path, err)
	}
}

// driveFreeBytes is the free space, for this user, on the drive that holds
// path.
func driveFreeBytes(path string) (uint64, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &free, nil, nil); err != nil {
		return 0, fmt.Errorf("free space at %s: %w", path, err)
	}
	return free, nil
}

// fileStandardInfo is FILE_STANDARD_INFO.
type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

// fileAllocatedBytes is the space path occupies on its drive, which for a
// sparse file is less than its length. WSL holds the disk open while the
// distro runs, so it is opened for its attributes only.
func fileAllocatedBytes(path string) (_ uint64, err error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(pathPtr, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		if closeErr := windows.CloseHandle(handle); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
	var info fileStandardInfo
	if err := windows.GetFileInformationByHandleEx(handle, windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 0, fmt.Errorf("read the size of %s: %w", path, err)
	}
	if info.AllocationSize < 0 {
		return 0, fmt.Errorf("%s reports a negative size", path)
	}
	return uint64(info.AllocationSize), nil
}
