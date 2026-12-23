// This file is the WSL half of in-app self-update: the process that
// can DOWNLOAD is not the process that can SWAP.
//
// The headless backend runs inside the distro and drives the same
// check/download/verify state machine the desktop build does, but the
// executable a swap would replace is the Windows launcher's, on a filesystem
// this process only reaches through /mnt/c. So the backend stages the verified
// `agent-overflow-wsl-amd64.exe` into the launcher's
// `%APPDATA%\agent-overflow\update` and emits an `updater:install` directive;
// the launcher re-verifies the digest, swaps, and relaunches. A marker written
// before the handoff lets the NEXT boot notice a swap that never happened —
// this process is gone by the time the launcher acts, so nothing here can
// observe the outcome directly.
//
// The handoff is therefore the whole risk, and it has two phases, each under
// its own deadline (armWSLInstallDeadlineLocked owns both, one timer field):
//
//	RestartToUpdate  → marker written, a.updater.busy claimed and held,
//	                   directive emitted, ACK deadline armed
//	  ├─ "proceeding" → acknowledged: marker and fence KEPT (the launcher is
//	  │                 about to kill this process), ACK deadline replaced by
//	  │                 the silence backstop
//	  │    ├─ process death .................. the success path; nothing to do
//	  │    ├─ "failed" ....................... unwind (the launcher hit an
//	  │    │                                   install error after accepting)
//	  │    └─ backstop expires ............... unwind (launcher gone / bridge
//	  │                                        dead, and nobody left to say so)
//	  ├─ "failed" ........................... unwind
//	  └─ ACK deadline expires ............... unwind
//
// "Unwind" is one thing everywhere (abandonWSLInstallLocked +
// emitWSLInstallFailure): clear the in-flight state, drop the marker, release
// the fence — all under the one lock — then emit a terminal updater:error.
// Every path is generation-guarded and idempotent, so a report and a deadline
// racing each other produce exactly one unwind and one event.
//
// Nothing in this file carries a build tag, deliberately. The gate is runtime
// state (the launcher's WSLENV-injected AppData path), not a build tag, so the
// whole flow compiles and is exercised by the ordinary `go test ./...` build
// rather than only under `-tags nogui`.
package appupdate

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/selfupdate"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// wslUpdaterPlatform is the release-asset platform token this backend
// installs for. It is NOT runtime.GOOS: a linux/amd64 process fetches a
// Windows .exe for the launcher to swap in, so the assets it can install
// are the ones named for "wsl". A build without remote access installs only
// its own variant, agent-overflow-wsl-noremote-<arch>.exe, and the exact
// matcher keeps either build from taking the other's launcher.
func wslUpdaterPlatform() string {
	if buildvariant.RemoteAccess {
		return "wsl"
	}
	return "wsl-noremote"
}

const (
	// wslInstallACKTimeout bounds how long RestartToUpdate waits for the
	// launcher to answer an install directive. The launcher acknowledges before
	// it starts any work, so this is generous; the point is that a launcher
	// that is wedged or not listening must not leave the UI stuck on
	// "restarting" with the updater fenced busy forever.
	wslInstallACKTimeout = 10 * time.Second

	// wslInstallBackstopTimeout bounds the silence AFTER the launcher has
	// acknowledged. The normal end of that silence is this process being killed
	// by the launcher's quit, so the timer only matters for the one case that
	// leaves nobody to tell us anything: the launcher hits an install error and
	// its "failed" report never lands (the bridge died in exactly that window).
	// It then stays alive on the old version while this backend holds the busy
	// fence and a marker on disk forever — the user cannot retry without
	// restarting the app, and the next boot reports a spurious "didn't apply".
	//
	// Derivation: after acknowledging, the launcher copies the verified
	// launcher into place (a local copy of tens of MB) and bounds the new
	// launcher's preflight at 3 minutes (updatePreflightTimeout in
	// cmd/agent-overflow-windows/update_trial.go). A target that predates
	// the trial answers that preflight at once and takes the direct swap,
	// bounded at 2 minutes (updateInstallTimeout in update.go). Either way
	// the launcher reports failed immediately after, and once it quits its
	// force-exit watchdog fires 25s later. Five minutes clears every path
	// the launcher can legitimately take; silence past it means the
	// launcher is gone or the bridge is dead. A successful handoff kills
	// this process long before the timer matters.
	wslInstallBackstopTimeout = 5 * time.Minute
)

// wslUpdateMode is the WSL-side self-update configuration. Non-nil on Service is
// the mode switch every WSL branch of the updater RPCs keys off. Set once by
// ConfigureWSL before the transport server starts and never mutated after,
// so readers need no lock.
type wslUpdateMode struct {
	// stagingDir is <WSLConfigDir()>/update/<stagingScope>: this backend's
	// isolated staging directory seen through /mnt/c. Scoping by distro and
	// markerDir ensures sibling distros or dev/prod backends never overwrite or
	// sweep each other's staged executables.
	stagingDir   string
	stagingScope string
	// markerDir is the backend's app-managed data dir (the same root
	// initStores resolves), holding the update-intent marker. Deliberately NOT
	// the Windows-side dir: the marker is this process's own record of what it
	// asked for, read by the next boot of this same backend, and it must
	// survive a launcher that never touches the staging dir at all.
	markerDir string
	// launcherFailure is the update the launcher's record settled as rolled
	// back or failed, which the launcher passed on this backend's argv.
	launcherFailure LauncherFailure
	// followed is the install this boot's marker named, and applied whether
	// this boot runs its version (UpdateThisBootFollows).
	followed string
	applied  bool
	// ackTimeout and backstopTimeout are the two install deadlines
	// (wslInstallACKTimeout / wslInstallBackstopTimeout in production; tests
	// inject short ones so both paths are asserted rather than slept through).
	//
	// ackTimeout must comfortably exceed the two statements between arming the
	// timer and emitting the directive, or a deadline could expire before the
	// launcher was ever told — the launcher would then get its report refused
	// as stale.
	ackTimeout      time.Duration
	backstopTimeout time.Duration
}

// WSLConfig contains every host-derived input needed by the WSL updater. The
// root boot package resolves environment and link-stamped globals before
// crossing this boundary.
type WSLConfig struct {
	CurrentVersion  string
	Arch            string
	StagingRoot     string
	MarkerDir       string
	LauncherFailure LauncherFailure
	ACKTimeout      time.Duration
	BackstopTimeout time.Duration
	Provider        Config
}

// LauncherFailure is an update from this backend's version that the
// Windows launcher's record settled as rolled back or failed: its target
// and the recorded reason. The launcher passes it on the backend's argv
// (wsllauncher.ReconcileDecision.BackendArgs); zero when there is none.
type LauncherFailure struct {
	To     string
	Reason string
}

// errNoReleaseProject refuses the updater of a build without remote access
// that was not linked with a GitLab project
// (scripts/build-release-noremote.sh). Such a build updates only from that
// project, never from the standard build's GitHub releases.
var errNoReleaseProject = errors.New("updater: this build updates only from its release project, and none was linked in")

// ConfigureWSL builds the headless updater and reconciles the previous
// launcher's install marker. Environment gating remains the caller's job.
func (a *Service) ConfigureWSL(config WSLConfig) error {
	if config.StagingRoot == "" {
		return errors.New("updater: WSL staging root is empty")
	}
	if config.MarkerDir == "" {
		return errors.New("updater: WSL marker directory is empty")
	}
	if gitlabProject == "" && !buildvariant.RemoteAccess {
		return errNoReleaseProject
	}
	if config.ACKTimeout <= 0 {
		config.ACKTimeout = wslInstallACKTimeout
	}
	if config.BackstopTimeout <= 0 {
		config.BackstopTimeout = wslInstallBackstopTimeout
	}
	scope := selfupdate.StagingScopeDir(os.Getenv("WSL_DISTRO_NAME"), config.MarkerDir)
	mode := &wslUpdateMode{
		stagingDir:      filepath.Join(config.StagingRoot, selfupdate.StagingDirName, scope),
		stagingScope:    scope,
		markerDir:       config.MarkerDir,
		launcherFailure: config.LauncherFailure,
		ackTimeout:      config.ACKTimeout,
		backstopTimeout: config.BackstopTimeout,
	}
	providerConfig := config.Provider
	providerConfig.CurrentVersion = config.CurrentVersion
	providerConfig.Platform = wslUpdaterPlatform()
	providerConfig.Arch = config.Arch

	u := updater.New(wslUpdaterHost{service: a})
	if err := a.Configure(u, providerConfig); err != nil {
		return err
	}
	a.updater.wsl = mode
	log.Printf("updater: WSL target %s/%s from %s releases", providerConfig.Platform, providerConfig.Arch, a.updater.provider.Name())
	reconcileWSLUpdateMarker(a, config.CurrentVersion, mode)
	return nil
}

// reconcileWSLUpdateMarker closes the loop on an install the previous run handed
// to the launcher. The swap happens after this process is gone, so the only
// observer of whether it worked is the next boot's own version.
//
// Deliberately WSL-only rather than a shared boot step: the marker is written
// exclusively by restartToUpdateWSL, and the sweep half needs the Windows-side
// staging dir that only exists under the launcher. On desktop the swap helper
// runs while the framework still owns the flow, and its failures surface
// through the updater's own error path.
func reconcileWSLUpdateMarker(a *Service, currentVersion string, mode *wslUpdateMode) {
	marker, err := selfupdate.LoadMarker(mode.markerDir)
	if err != nil {
		// A marker file exists but will not decode: an install WAS attempted
		// and we cannot tell which version it aimed at. Say so rather than
		// discard the evidence, then clear it — an unreadable file must not
		// re-accuse the launcher on every subsequent boot.
		log.Printf("updater: the update-intent marker in %s is unreadable: %v", mode.markerDir, err)
		a.setUpdateApplyFailure(fmt.Sprintf(
			"A previous update record was unreadable, so that update may not have applied — still running %s.",
			currentVersion))
		clearWSLUpdateResidue(mode)
		return
	}
	if marker == nil {
		return // nothing pending: the ordinary boot
	}
	mode.followed, mode.applied = marker.ExpectedVersion, marker.ExpectedVersion == currentVersion
	if marker.ExpectedVersion == currentVersion {
		log.Printf("updater: update to %s applied", currentVersion)
		clearWSLUpdateResidue(mode)
		return
	}
	log.Printf("updater: update to %s did not apply — still running %s (staged at %s)",
		marker.ExpectedVersion, currentVersion, marker.StagedAt.Format(time.RFC3339))
	reason := ""
	if failure := mode.launcherFailure; failure.To == marker.ExpectedVersion {
		reason = failure.Reason
	}
	a.setUpdateApplyFailure(unsuccessfulUpdateNotice(marker.ExpectedVersion, reason, currentVersion))
	clearWSLUpdateResidue(mode)
}

// UpdateThisBootFollows is the install the WSL boot's marker named, which
// this boot follows, and whether it applied; "" when the marker named none
// or the WSL updater is not configured. The boot that follows an update
// times its phase by it (docs/specs/app-update.md, "What an update logs").
func (a *Service) UpdateThisBootFollows() (to string, applied bool) {
	if a == nil || a.updater.wsl == nil {
		return "", false
	}
	return a.updater.wsl.followed, a.updater.wsl.applied
}

// unsuccessfulUpdateNotice is the boot notice for an update to `to` that
// did not apply, with the reason its record settled on when there is one.
func unsuccessfulUpdateNotice(to, reason, running string) string {
	if reason = strings.TrimRight(strings.TrimSpace(reason), "."); reason == "" {
		return fmt.Sprintf("Update to %s didn't apply — still running %s.", to, running)
	}
	return fmt.Sprintf("Update to %s didn't apply: %s. Still running %s.", to, reason, running)
}

// ReportUnsuccessfulUpdate records the boot notice for an update from this
// version to `to` that its durable record settled rolled back or failed with
// reason. The desktop's boot reads it from the record
// (supervise.DesktopDecision); ApplyFailure and CheckForUpdate carry it.
func (a *Service) ReportUnsuccessfulUpdate(to, reason string) {
	a.setUpdateApplyFailure(unsuccessfulUpdateNotice(to, reason, a.version))
}

// clearWSLUpdateResidue drops both halves of a settled install: the marker (its
// question has been answered) and every staged artifact (either it was swapped
// in, or it is never going to be). Failures are logged, not fatal — a staging
// dir we could not clear costs disk, and the next download sweeps it again
// before staging.
func clearWSLUpdateResidue(mode *wslUpdateMode) {
	if err := selfupdate.ClearMarker(mode.markerDir); err != nil {
		log.Printf("updater: clear update marker: %v", err)
	}
	sweepAndRemoveStagingDir(mode.stagingDir, "after marker reconciliation")
}

// setUpdateApplyFailure records the boot notice CheckForUpdate surfaces on
// UpdateAvailability.LastApplyFailure.
func (a *Service) setUpdateApplyFailure(notice string) {
	a.updater.mu.Lock()
	a.updater.applyFailure = notice
	a.updater.mu.Unlock()
}

// ApplyFailure returns the boot-detected notice that the root host may present
// after its notification transport has been wired.
func (a *Service) ApplyFailure() string {
	a.updater.mu.Lock()
	defer a.updater.mu.Unlock()
	return a.updater.applyFailure
}

// stageWSLUpdate copies the freshly downloaded and verified artifact out of the
// distro into the launcher's staging directory. It returns the terminal event
// its caller must emit — readiness or failure — rather than emitting it itself:
// the caller releases the a.updater.busy fence first, and a client that acts on
// "ready" the instant it lands would otherwise be refused a restart by a fence
// that is already on its way out.
//
// Called from DownloadUpdate's goroutine after DownloadAndInstall succeeds,
// still INSIDE that fence, so no concurrent check, download, or restart can
// observe the half-swapped state between the sweep and the copy.
//
// rel is the release identity captured under the same fence — it carries the
// asset filename and the SHASUMS256 digest, neither of which the Updater
// exposes after a download. StageCopy re-verifies the bytes it writes against
// that digest: the artifact crosses a filesystem this process does not own, and
// that check is the backend-side integrity gate on the hop.
func (a *Service) stageWSLUpdate(ctx context.Context, attemptGen uint64, rel *updater.Release) (terminal func()) {
	// The launcher installs the staged copy and ends this backend without
	// the framework's Restart, which is what removes the download
	// otherwise. A failed or cancelled copy is retried by a new download.
	defer discardFrameworkStaging(a.updater.handle, "after WSL copy")
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return a.failWSLStaging(attemptGen, err)
		}
		return nil
	}
	mode := a.updater.wsl
	filename, version, digest, err := releaseIdentity(rel, mode.stagingScope)
	if err != nil {
		return a.failWSLStaging(attemptGen, err)
	}
	src := a.updater.handle.DownloadedPath()
	if src == "" {
		return a.failWSLStaging(attemptGen, errors.New("updater: the download reported success but staged no file"))
	}

	// One staged artifact at a time. The directive names a bare filename the
	// launcher resolves inside this directory, so a previous download's .exe
	// (or a temp file a crashed copy left) has no business surviving next to
	// the one we are about to hand over. Clearing service state first keeps the two
	// in step: from here until the copy lands, nothing is staged.
	a.updater.mu.Lock()
	a.updater.staged = nil
	a.updater.mu.Unlock()
	if err := selfupdate.SweepStagingDir(mode.stagingDir); err != nil {
		return a.failWSLStaging(attemptGen, err)
	}

	staged, err := selfupdate.StageCopyContext(ctx, src, mode.stagingDir, filename, digest)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return a.failWSLStaging(attemptGen, err)
			}
			log.Printf("updater: WSL staging cancelled: %v", err)
			return nil
		}
		return a.failWSLStaging(attemptGen, err)
	}

	a.updater.mu.Lock()
	if a.updater.shuttingDown || ctx.Err() != nil {
		shuttingDown := a.updater.shuttingDown
		ctxErr := ctx.Err()
		a.updater.mu.Unlock()
		if rmErr := os.Remove(staged); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			log.Printf("updater: remove cancelled WSL staged artifact %s: %v", staged, rmErr)
		}
		if !shuttingDown && errors.Is(ctxErr, context.DeadlineExceeded) {
			return a.failWSLStaging(attemptGen, ctxErr)
		}
		return nil
	}
	a.updater.staged = rel
	a.updater.mu.Unlock()

	log.Printf("updater: staged %s (%s) at %s for the Windows launcher", filename, version, staged)
	// The same channel and payload shape the desktop bridge forwards for
	// EventUpdateReady, because it means the same thing to the frontend: the
	// bytes are in place and the only step left is the user's restart.
	return func() { a.emitForAttempt(attemptGen, ReadyChannel.With(rel)) }
}

// failWSLStaging records a staging failure and returns the terminal event that
// reports it. The UI has been showing progress since download-started and the
// framework's own EventUpdateReady is suppressed on this path, so without this
// the panel would sit at "installing" forever.
func (a *Service) failWSLStaging(attemptGen uint64, cause error) func() {
	log.Printf("updater: staging the update for the Windows launcher failed: %v", cause)
	a.updater.mu.Lock()
	a.updater.staged = nil
	a.updater.mu.Unlock()
	return a.updaterErrorEmitter(attemptGen, updater.ErrorInfo{
		Stage:    updater.StageInstall,
		Message:  cause.Error(),
		Provider: selfupdate.ProviderName,
	})
}

// restartToUpdateWSL hands the staged artifact to the Windows launcher. It does
// NOT quit: the launcher owns the swap and kills this backend itself once it
// has re-verified the file, so the process must stay alive and reachable long
// enough to be told what happened.
//
// a.updater.busy is claimed here and released only by the install settling: the
// launcher's "failed" report, an expired deadline (ACK or backstop), or — the
// success path — never, because the launcher kills this process. Holding it in
// between is what keeps a second click, or a second --connect client, from
// emitting a competing directive while the first is in flight.
func (a *Service) restartToUpdateWSL(onAbandoned func()) error {
	mode := a.updater.wsl

	a.updater.mu.Lock()
	staged, err := a.wslRestartTargetLocked()
	if err != nil {
		a.updater.mu.Unlock()
		return err
	}
	filename, version, digest, err := releaseIdentity(staged, mode.stagingScope)
	if err != nil {
		a.updater.mu.Unlock()
		return fmt.Errorf("restart to update: %w", err)
	}

	a.updater.busy = true
	// The marker goes down before the directive goes out. The launcher may kill
	// this process the moment it reads the directive, and a swap with no marker
	// on disk would leave the next boot unable to tell a successful update from
	// one that silently never applied. SaveMarker is atomic, so a failure here
	// leaves nothing behind and the fence is simply released again.
	if err := selfupdate.SaveMarker(mode.markerDir, selfupdate.Marker{
		ExpectedVersion: version,
		PriorVersion:    a.updater.handle.CurrentVersion(),
		StagedAt:        time.Now(),
	}); err != nil {
		a.updater.busy = false
		a.updater.mu.Unlock()
		return fmt.Errorf("restart to update: %w", err)
	}
	a.updater.install = staged
	a.updater.installAbandoned = onAbandoned
	// A fresh sequence starts unacknowledged even if a previous one ended in
	// the acknowledged phase. settleWSLInstallLocked already resets this; saying
	// so here is what makes the guarantee local to the handoff.
	a.updater.installAcked = false
	// Armed BEFORE the emit: the launcher can answer the moment the frame
	// lands, and an ACK that arrives before its own deadline exists would find
	// no install in flight and be refused as stale.
	a.armWSLInstallDeadlineLocked(mode.ackTimeout, fmt.Sprintf(
		"The Windows launcher did not respond to the install request within %s, so the update was not applied.",
		mode.ackTimeout))
	a.updater.mu.Unlock()

	log.Printf("updater: handing %s (%s) to the Windows launcher", filename, version)
	a.emit(InstallChannel.With(selfupdate.InstallDirective{
		Filename: filename,
		Scope:    mode.stagingScope,
		SHA256:   hex.EncodeToString(digest),
		Version:  version,
	}))
	return nil
}

// restartingToLocked is RestartingTo: on WSL, the version the marker names
// while this process's handoff is in flight. The marker is written before
// the directive and dropped when the handoff is abandoned; one the boot
// could not clear names no handoff of this process. On the desktop it is
// the pending update the trial's record names once a helper has it; before
// that there is none, and the record is not read. Caller holds
// a.updater.mu.
func (a *Service) restartingToLocked() string {
	if mode := a.updater.desktop; mode != nil {
		if !mode.handedOff {
			return ""
		}
		return mode.trial.RestartingTo()
	}
	if a.updater.wsl == nil || a.updater.install == nil {
		return ""
	}
	marker, err := selfupdate.LoadMarker(a.updater.wsl.markerDir)
	if err != nil {
		log.Printf("updater: read the update-intent marker: %v", err)
		return ""
	}
	if marker == nil {
		return ""
	}
	return marker.ExpectedVersion
}

// wslRestartTargetLocked is the staged release a handoff would hand over, or
// the reason there is none to hand over now. Caller holds a.updater.mu.
func (a *Service) wslRestartTargetLocked() (*updater.Release, error) {
	if a.updater.busy {
		return nil, ErrUpdateBusy
	}
	staged := a.updater.staged
	if staged == nil {
		return nil, ErrUpdateNotReady
	}
	// The target launcher asks the target backend whether the snapshot its
	// update takes fits, and the refusal comes back as the install's failure
	// report: only the target knows whether it takes one, and how much it
	// copies.
	if _, _, _, err := releaseIdentity(staged, a.updater.wsl.stagingScope); err != nil {
		return nil, fmt.Errorf("restart to update: %w", err)
	}
	return staged, nil
}

// ReportUpdateInstallStatus is how the Windows launcher answers an
// updater:install directive. Its name is pinned by selfupdate.RPCReportStatus,
// which both sides of the wire import.
//
// stage is selfupdate.StatusProceeding (the launcher accepted the directive and
// is about to install and kill this process) or selfupdate.StatusFailed
// (terminal failure; the launcher stays on the old version and message says
// why). version must name the install actually in flight — a report that does
// not is refused with no state change, so a stale or malformed answer can never
// cancel a real install.
//
// A "proceeding" report does not end the install, it moves it into its second
// phase: the launcher has promised to kill this process, so the ACK deadline is
// replaced by the silence backstop that catches the promise going unkept. A
// "failed" report is terminal from either phase — the launcher can hit an
// install error after acknowledging, which is the ordinary way that second
// phase ends without a swap.
//
// LocalOnly: it mutates install state, clears an on-disk marker, and releases
// the updater's busy fence.
func (a *Service) ReportUpdateInstallStatus(stage, version, message string) error {
	if a.updater.wsl == nil {
		return ErrUpdatesUnsupported
	}
	switch stage {
	case selfupdate.StatusProceeding, selfupdate.StatusFailed:
	default:
		return fmt.Errorf("%w: %q", ErrInvalidInstallStatus, stage)
	}

	a.updater.mu.Lock()
	inflight := a.updater.install
	if inflight == nil {
		a.updater.mu.Unlock()
		return ErrNoInstallInFlight
	}
	if version != inflight.Version {
		a.updater.mu.Unlock()
		return fmt.Errorf("%w: reported %q, in flight %q", ErrInstallVersionMismatch, version, inflight.Version)
	}

	if stage == selfupdate.StatusProceeding {
		if a.updater.installAcked {
			// A duplicate acknowledgement. Idempotent, and deliberately does NOT
			// re-arm: a chatty or looping launcher must not be able to extend
			// the silence backstop indefinitely, which is the one thing that
			// would put the deadlock this backstop exists to prevent back on
			// the table.
			a.updater.mu.Unlock()
			log.Printf("updater: duplicate acknowledgement for the install of %s; ignoring", version)
			return nil
		}
		a.updater.installAcked = true
		// The marker stays on disk and a.updater.busy stays held on purpose: the
		// launcher has the file and is about to kill this process. That marker
		// is the only thing the NEXT boot can compare its own version against,
		// and the fence keeps a late second click from emitting a directive
		// into a process that is already being torn down.
		//
		// But "about to" is a promise, not a fact. The ACK deadline is replaced
		// by a longer one so that a launcher which acknowledges and then dies
		// (or loses the bridge before it can report the failure) does not leave
		// this backend fenced busy with a marker on disk until the user
		// restarts the app by hand.
		a.armWSLInstallDeadlineLocked(a.updater.wsl.backstopTimeout, fmt.Sprintf(
			"The Windows launcher went silent during the install; still running %s.",
			a.updater.handle.CurrentVersion()))
		a.updater.mu.Unlock()
		log.Printf("updater: the launcher acknowledged the install of %s; awaiting shutdown", version)
		return nil
	}

	gen := a.updater.installGen
	onAbandoned, attemptGen, acted := a.abandonWSLInstallLocked(gen)
	a.updater.mu.Unlock()
	if acted {
		a.emitWSLInstallFailure(attemptGen, launcherFailureMessage(message), onAbandoned)
	}
	return nil
}

// armWSLInstallDeadlineLocked puts the in-flight install under a deadline,
// replacing whatever deadline it was under before. Caller holds a.updater.mu.
//
// One timer field, not one per phase: the acknowledgement deadline and the
// post-acknowledgement silence backstop are the same thing at different points
// in the same install, so a phase change structurally cannot leave the previous
// phase's timer armed, and settleWSLInstallLocked has exactly one timer to stop.
//
// The generation bump lives here, not at the call sites, so every armed
// deadline carries a token no earlier deadline shares. Stop below is not
// enough on its own: a callback that has already fired is past stopping —
// merely parked on a.updater.mu — and with a shared generation it would pass the
// guard after the phase change that replaced it, unwinding an install the
// launcher had just been told to proceed with (marker gone, error emitted,
// swap continuing anyway). With the bump, the replaced callback finds the
// generation moved on and stands down.
func (a *Service) armWSLInstallDeadlineLocked(after time.Duration, message string) {
	if a.updater.installTimer != nil {
		a.updater.installTimer.Stop()
	}
	a.updater.installGen++
	gen := a.updater.installGen
	a.updater.installTimer = time.AfterFunc(after, func() { a.failWSLInstallOnDeadline(gen, message) })
}

// failWSLInstallOnDeadline is the timer entry point for both install deadlines.
//
// It stands down once shutdown has begun. The backstop's whole subject is a
// process that is supposed to be dying, so it will routinely still be armed
// while the launcher's quit unwinds — and unwinding there would delete the
// marker that is precisely what the next boot needs to notice a swap that never
// applied, then emit a terminal error into a bus that is being torn down. A
// deadline expiring into a teardown has nothing useful to say.
func (a *Service) failWSLInstallOnDeadline(gen uint64, message string) {
	if a.isShuttingDown() {
		log.Printf("updater: install deadline expired during shutdown; leaving the marker for the next boot to judge")
		return
	}
	a.failWSLInstall(gen, message)
}

// failWSLInstall unwinds an install handoff that will not happen. Used by both
// install deadlines; the launcher's own failure report takes the same two steps
// while already holding the lock.
func (a *Service) failWSLInstall(gen uint64, message string) {
	a.updater.mu.Lock()
	onAbandoned, attemptGen, acted := a.abandonWSLInstallLocked(gen)
	a.updater.mu.Unlock()
	if acted {
		a.emitWSLInstallFailure(attemptGen, message, onAbandoned)
	}
}

// abandonWSLInstallLocked releases the in-flight install, drops its marker,
// and lifts the busy fence, reporting whether it was the one to do so and the
// install's abandonment callback. Caller holds a.updater.mu.
//
// gen is what makes the unwind idempotent across the races that matter: a
// deadline firing at the same moment the report it was waiting for arrives,
// and the sharper shapes where the fired callback loses a.updater.mu to a phase
// change (a "proceeding" re-arming the backstop) or to a report plus a
// subsequent RestartToUpdate. Every armed deadline gets its own generation
// (armWSLInstallDeadlineLocked owns the bump), so a replaced or settled
// deadline's callback finds the generation moved on and stands down instead of
// cancelling an install it no longer speaks for. The launcher's failure report
// reads the CURRENT generation under this same lock, so it always speaks for
// the install in flight.
//
// The marker drops here — under the lock, BEFORE the fence lifts — because the
// moment a.updater.busy is false a waiting RestartToUpdate can claim the fence and
// write a fresh marker; cleanup deferred past the unlock would delete that new
// install's marker and leave its swap invisible to the next boot. SaveMarker
// already runs under this lock, so marker I/O being a locked operation is the
// established shape, not a new cost.
//
// a.updater.staged is deliberately left alone: the artifact really is still staged
// on the Windows side, so a retry has something to hand over, and the next
// download sweeps it before staging its own.
func (a *Service) abandonWSLInstallLocked(gen uint64) (onAbandoned func(), attemptGen uint64, acted bool) {
	if a.updater.install == nil || a.updater.installGen != gen {
		return nil, 0, false
	}
	onAbandoned = a.updater.installAbandoned
	a.settleWSLInstallLocked()
	if err := selfupdate.ClearMarker(a.updater.wsl.markerDir); err != nil {
		log.Printf("updater: clear update marker after a failed install: %v", err)
	}
	a.updater.statusMu.Lock()
	attemptGen = a.updater.attemptGen
	a.updater.statusMu.Unlock()
	a.updater.busy = false
	return onAbandoned, attemptGen, true
}

// settleWSLInstallLocked returns the install state to rest: no install in
// flight, no phase, no deadline armed. Caller holds a.updater.mu.
func (a *Service) settleWSLInstallLocked() {
	if a.updater.installTimer != nil {
		a.updater.installTimer.Stop()
		a.updater.installTimer = nil
	}
	a.updater.install = nil
	a.updater.installAbandoned = nil
	a.updater.installAcked = false
}

// emitWSLInstallFailure is the unlocked tail of an abandoned install: the log
// line and the UI's terminal event. All state — the in-flight install, its
// marker, the busy fence — was already settled under the lock by
// abandonWSLInstallLocked; only the emit waits for the unlock, so it can never
// interleave with a new install claiming the fence. onAbandoned runs first,
// so the host has reopened what it closed for the restart by the time the
// error reaches a client.
func (a *Service) emitWSLInstallFailure(attemptGen uint64, message string, onAbandoned func()) {
	log.Printf("updater: install handoff failed: %s", message)
	if onAbandoned != nil {
		onAbandoned()
	}
	a.emitForAttempt(attemptGen, ErrorChannel.With(updater.ErrorInfo{
		Stage:    updater.StageInstall,
		Message:  message,
		Provider: selfupdate.ProviderName,
	}))
}

// launcherFailureMessage normalizes what the launcher said into something the
// UI can show. The launcher is a separate process whose message we do not
// control, so an empty one still has to read as a reason.
func launcherFailureMessage(message string) string {
	if message == "" {
		return "The Windows launcher could not install the update."
	}
	return message
}

// releaseIdentity extracts the three things the cross-process install contract
// needs from a resolved release, and refuses anything the launcher would reject
// anyway — validation runs through InstallDirective.Validate, so what gets
// staged is exactly what the far side will accept.
//
// Fail-closed on a missing digest: StageCopy's verification is the only
// integrity gate on the /mnt/c hop, and a release with nothing to verify
// against must never reach the staging directory. (verifiedProvider already
// rejects such releases at the provider boundary; this is the same rule
// enforced where the bytes actually cross.)
func releaseIdentity(rel *updater.Release, scope string) (filename, version string, digest []byte, err error) {
	if rel == nil {
		return "", "", nil, errors.New("updater: no resolved release identity to stage against")
	}
	if rel.Verification == nil || len(rel.Verification.Digest) == 0 {
		return "", "", nil, fmt.Errorf("updater: release %s carries no checksum to stage against", rel.Version)
	}
	directive := selfupdate.InstallDirective{
		Filename: rel.Artifact.Filename,
		Scope:    scope,
		SHA256:   hex.EncodeToString(rel.Verification.Digest),
		Version:  rel.Version,
	}
	if err := directive.Validate(); err != nil {
		return "", "", nil, err
	}
	return directive.Filename, directive.Version, rel.Verification.Digest, nil
}

// wslUpdaterHost is the updater.Host for the WSL backend. There is no Wails
// application here to route events through, so the host bridges straight onto
// the transport event bus.
type wslUpdaterHost struct{ service *Service }

// Emit forwards a lifecycle event onto the channel the frontend subscribes to.
// EventUpdateReady is the one exception: on this path "ready" means the
// artifact reached the WINDOWS side, which has not happened yet when the
// framework fires it (it only knows the file is staged inside the distro).
// Forwarding it would offer the user a Restart button for bytes the launcher
// cannot see. stageWSLUpdate emits the real one after StageCopy.
func (h wslUpdaterHost) Emit(name string, data ...any) bool {
	if name == updater.EventUpdateReady {
		return true
	}
	var payload any
	if len(data) > 0 {
		payload = data[0]
	}
	// Not a failure when nothing is bridged: the framework emits several events
	// that are redundant with the CheckForUpdate RPC's return value.
	if evt, ok := bridgedEvent(name, payload); ok {
		h.service.emitFrameworkEvent(evt)
	}
	return true
}

// OnEvent is unreachable in this configuration, verified against
// pkg/updater: the only caller is openSession, whose only callers are
// CheckAndInstall (which this backend never invokes — DownloadUpdate drives
// Check + DownloadAndInstall directly) and the periodic-check loop, which Init
// only starts when Config.CheckInterval > 0. Config leaves it zero here.
//
// It still returns a working remover rather than nil so that a future caller
// gets a no-op listener and a valid cancel, not a nil dereference. Nothing in
// this process ever emits the wails:updater:user:* events those listeners would
// wait on.
func (h wslUpdaterHost) OnEvent(string, func(any)) func() { return func() {} }

// OpenWindow cannot be reached under updater.WindowNone (classifyWindowOption
// routes to windowModeNone, which never calls it) and there is no display
// server inside the distro to open one on. Logs loudly and returns nil rather
// than half-succeeding, so a framework change that starts calling it shows up
// in the log instead of silently opening nothing.
func (h wslUpdaterHost) OpenWindow(updater.WindowOptions) updater.WindowHandle {
	log.Printf("updater: BUG — the WSL host was asked to open an update window; there is no display server here")
	return nil
}

// Quit is never expected: the WSL path hands the swap to the launcher and never
// calls Updater.Restart, which is the framework's only caller. If it ever fires,
// something is driving the updater's built-in restart path — which would spawn a
// swap helper against the wrong executable — so say so loudly and do nothing.
func (h wslUpdaterHost) Quit() {
	log.Printf("updater: BUG — the WSL host was asked to quit; the Windows launcher owns the swap and this process must not self-restart")
}

var _ updater.Host = wslUpdaterHost{}
