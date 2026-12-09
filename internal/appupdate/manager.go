package appupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/selfupdate"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/workgroup"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// Deps are the process-level capabilities the updater needs from its host.
// Keeping these as narrow functions lets the updater own its state machine
// without depending on package main or the transport implementation.
type Deps struct {
	Context              func() context.Context
	IsShuttingDown       func() bool
	Emit                 func(eventchan.Event)
	Exit                 func(int)
	RestartWatchdogDelay time.Duration
}

// Service owns the complete in-app update lifecycle for one process.
// It must be used through a pointer: the state contains a mutex and live timers.
type Service struct {
	updater appUpdaterState
	deps    Deps
	version string
}

// appUpdaterState travels as one unit with Service: the Wails updater handle,
// provider, and all resolve/download/WSL-install state guarded by mu.
type appUpdaterState struct {
	handle       *updater.Updater
	provider     *targetableProvider
	mu           sync.Mutex
	busy         bool
	shuttingDown bool
	// downloads joins the download goroutine up to the moment busy drops,
	// so Shutdown waits for it before discarding staging. Its terminal
	// event and its caller's continuation run after membership ends: a
	// continuation may restart, which runs Shutdown. Admission and Stop
	// both hold mu, ordered against shuttingDown.
	downloads workgroup.Group
	// cancelMu is a leaf mutex tracking cancel funcs for all active network
	// and staging operations (passive checks, by-tag checks, downloads, WSL
	// copies) so RestartQuitting/Shutdown can abort them before acquiring mu.
	cancelMu         sync.Mutex
	shutdownSignaled bool
	opCancels        map[uint64]context.CancelFunc
	nextOpCancelID   uint64
	pending          *updater.Release
	staged           *updater.Release
	install          *updater.Release
	// installAbandoned is the callback RestartToUpdate was given for the
	// install in flight.
	installAbandoned func()
	installAcked     bool
	installGen       uint64
	installTimer     *time.Timer
	applyFailure     string
	// swap times a restart that took the framework's swap, from its start
	// to this process's end (EndRestart); nil until one does.
	swap *supervise.SwapTiming
	wsl  *wslUpdateMode
	// desktop is the macOS and Linux desktop's trial, nil without one
	// (ConfigureDesktopTrial).
	desktop *desktopTrialMode

	// emitMu serializes download-lifecycle emissions so status snapshots and
	// transport frames always observe the same monotonic event order.
	// Lock order: emitMu -> mu -> statusMu (never acquire emitMu while holding
	// mu or statusMu; cancelMu is a leaf lock).
	emitMu sync.Mutex
	// statusMu guards the last emitted updater lifecycle snapshot so gap
	// recovery (GetUpdaterStatus) can read authoritative state without
	// colliding with a.updater.mu or probing the network.
	statusMu   sync.Mutex
	status     UpdaterStatus
	phaseRank  int
	attemptGen uint64
	// latest is the version the last release check that ran found newer
	// than this one, "" when it found none or none ran. A failed check
	// keeps it. Guarded by statusMu, so it reads without waiting for a
	// check that holds mu across the network (LatestVersion).
	latest string
	// dlParent is the context the download in flight was started under,
	// nil when none runs. Guarded by statusMu. A caller that cancels it
	// abandons the download: its error is not an outcome (callerCanceled).
	dlParent context.Context
}

// UpdaterStatus is the process's current in-app updater lifecycle snapshot,
// mirrored from emitted updater:* events so a client recovering from a
// transport gap can converge without re-checking the release feed.
type UpdaterStatus struct {
	Phase        string `json:"phase"`
	Written      int64  `json:"written,omitempty"`
	Total        int64  `json:"total,omitempty"`
	ErrorStage   string `json:"errorStage,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	RestartPhase string `json:"restartPhase,omitempty"`
	WaitingFor   string `json:"waitingFor,omitempty"`
	// WaitingKind is "terminals" when a waiting restart waits only for open
	// terminals.
	WaitingKind  string `json:"waitingKind,omitempty"`
	RestartError string `json:"restartError,omitempty"`
}

// New returns an unconfigured updater service. Configure or ConfigureWSL must
// run before the RPC methods report support.
func New(version string, deps Deps) *Service {
	return &Service{deps: deps, version: version}
}

// context is the host's lifetime context, or a context.Background root for
// a Service built without one (hosts that wire no lifetime, as tests do).
func (a *Service) context() context.Context {
	if a.deps.Context != nil {
		return a.deps.Context()
	}
	return context.Background()
}

func (a *Service) isShuttingDown() bool {
	return a.deps.IsShuttingDown != nil && a.deps.IsShuttingDown()
}

const (
	phaseRankDownloading = 1
	phaseRankVerifying   = 2
	phaseRankInstalling  = 3
	phaseRankTerminal    = 4
)

func (a *Service) beginOpContext(parent context.Context, timeout time.Duration) (context.Context, func()) {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	a.updater.cancelMu.Lock()
	if a.updater.shutdownSignaled {
		a.updater.cancelMu.Unlock()
		cancel()
		return ctx, cancel
	}
	if a.updater.opCancels == nil {
		a.updater.opCancels = make(map[uint64]context.CancelFunc)
	}
	a.updater.nextOpCancelID++
	id := a.updater.nextOpCancelID
	a.updater.opCancels[id] = cancel
	a.updater.cancelMu.Unlock()
	return ctx, func() {
		a.updater.cancelMu.Lock()
		delete(a.updater.opCancels, id)
		a.updater.cancelMu.Unlock()
		cancel()
	}
}

func (a *Service) cancelAllOps() {
	a.updater.cancelMu.Lock()
	a.updater.shutdownSignaled = true
	cancels := a.updater.opCancels
	a.updater.opCancels = nil
	a.updater.cancelMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// CancelActiveOps aborts any in-flight release check, release-list fetch,
// download, or WSL staging copy without acquiring a.updater.mu. Call before
// draining transport RPCs on shutdown so stalled release-feed requests unwind
// promptly.
func (a *Service) CancelActiveOps() {
	if a == nil {
		return
	}
	a.cancelAllOps()
}

func (a *Service) emit(evt eventchan.Event) {
	if a.deps.Emit != nil {
		a.deps.Emit(evt)
	}
}

func (a *Service) emitTransition(evt eventchan.Event, fromFramework bool, attemptGen uint64, checkAttempt bool) {
	a.updater.emitMu.Lock()
	defer a.updater.emitMu.Unlock()
	if !a.applyStatusTransition(evt, fromFramework, attemptGen, checkAttempt) {
		return
	}
	a.emit(evt)
}

// emitForAttempt emits a deferred terminal lifecycle event (Ready or Error)
// only if no newer download attempt has superseded attemptGen since the worker
// dropped the busy fence.
func (a *Service) emitForAttempt(attemptGen uint64, evt eventchan.Event) {
	a.emitTransition(evt, false, attemptGen, true)
}

func (a *Service) emitFrameworkEvent(evt eventchan.Event) {
	a.emitTransition(evt, true, 0, false)
}

// applyStatusTransition updates the mirrored UpdaterStatus. When fromFramework
// is true, out-of-order or stale events from an asynchronous framework bridge
// are rejected so an older progress/installing event cannot overwrite a later
// phase or terminal Ready/Error state. When checkAttempt is true, events from a
// superseded download/handoff generation are dropped so a deferred Ready/Error
// from attempt N cannot corrupt attempt N+1.
func (a *Service) applyStatusTransition(evt eventchan.Event, fromFramework bool, attemptGen uint64, checkAttempt bool) bool {
	a.updater.statusMu.Lock()
	defer a.updater.statusMu.Unlock()
	if checkAttempt && attemptGen != a.updater.attemptGen {
		return false
	}
	switch evt.Name() {
	case eventchan.UpdaterDownloadStarted:
		if fromFramework && (a.updater.phaseRank > phaseRankDownloading || a.updater.status.Written > 0) {
			return false
		}
		a.updater.phaseRank = phaseRankDownloading
		a.updater.status = UpdaterStatus{Phase: "downloading"}
	case eventchan.UpdaterProgress:
		if fromFramework && a.updater.phaseRank > phaseRankDownloading {
			return false
		}
		if p, ok := evt.Data().(updater.Progress); ok {
			if fromFramework && p.Written < a.updater.status.Written {
				return false
			}
			a.updater.phaseRank = phaseRankDownloading
			a.updater.status.Phase = "downloading"
			a.updater.status.Written = p.Written
			a.updater.status.Total = p.Total
			a.updater.status.ErrorStage = ""
			a.updater.status.ErrorMessage = ""
		}
	case eventchan.UpdaterVerifying:
		if fromFramework && a.updater.phaseRank >= phaseRankVerifying {
			return false
		}
		a.updater.phaseRank = phaseRankVerifying
		a.updater.status.Phase = "verifying"
		a.updater.status.ErrorStage = ""
		a.updater.status.ErrorMessage = ""
	case eventchan.UpdaterInstalling:
		if fromFramework && a.updater.phaseRank >= phaseRankInstalling {
			return false
		}
		a.updater.phaseRank = phaseRankInstalling
		a.updater.status.Phase = "installing"
		a.updater.status.ErrorStage = ""
		a.updater.status.ErrorMessage = ""
	case eventchan.UpdaterReady:
		if fromFramework && a.updater.phaseRank >= phaseRankTerminal {
			return false
		}
		a.updater.phaseRank = phaseRankTerminal
		a.updater.status.Phase = "ready"
		a.updater.status.ErrorStage = ""
		a.updater.status.ErrorMessage = ""
	case eventchan.UpdaterError:
		// The framework reports the abandoned transfer of a download its
		// caller canceled as a failure; it is not one.
		if fromFramework && a.callerCanceledLocked() {
			return false
		}
		// Errors can arrive after Ready (for example, a restart-stage failure),
		// so never suppress a framework error behind phaseRankTerminal.
		if info, ok := evt.Data().(updater.ErrorInfo); ok {
			a.updater.phaseRank = phaseRankTerminal
			a.updater.status.Phase = "error"
			a.updater.status.ErrorStage = string(info.Stage)
			a.updater.status.ErrorMessage = info.Message
		}
	}
	return true
}

// callerCanceledLocked reports whether the download in flight was abandoned
// by its caller canceling the context it was started under, rather than by
// shutdown. Caller holds a.updater.statusMu.
func (a *Service) callerCanceledLocked() bool {
	return a.updater.dlParent != nil && a.updater.dlParent.Err() != nil && !a.isShuttingDown()
}

// restAttempt returns the status of download attempt gen, which its caller
// abandoned, to rest, unless a newer attempt replaced it. Nothing is
// published: the caller that canceled it reports the cancellation.
func (a *Service) restAttempt(gen uint64) {
	a.updater.emitMu.Lock()
	defer a.updater.emitMu.Unlock()
	a.updater.statusMu.Lock()
	defer a.updater.statusMu.Unlock()
	if a.updater.attemptGen != gen {
		return
	}
	a.updater.status = UpdaterStatus{}
	a.updater.phaseRank = 0
}

// attemptReady reports whether download attempt gen is the latest and
// published updater:ready.
func (a *Service) attemptReady(gen uint64) bool {
	a.updater.statusMu.Lock()
	defer a.updater.statusMu.Unlock()
	return a.updater.attemptGen == gen && a.updater.status.Phase == "ready"
}

// Status returns the last emitted in-app updater phase for gap recovery.
func (a *Service) Status() UpdaterStatus {
	a.updater.statusMu.Lock()
	defer a.updater.statusMu.Unlock()
	return a.updater.status
}

// In-app self-update surface, shared by both builds. The native adapter passes
// the Wails application updater to Configure; the WSL adapter asks ConfigureWSL
// to build a headless updater over the same providers and stage the artifact
// for the Windows launcher. Every method guards an unconfigured handle and
// reports the feature unsupported rather than panicking.
//
// Trust model: integrity-only. Releases are verified against the SHA-256
// SHASUMS256 sidecar published alongside each release (not cryptographic
// signatures). verifiedProvider below fails the check closed if that sidecar is
// missing, so an update never installs unverified. The sidecar is fetched over
// the same TLS channel as the binary and is NOT independently signed, so it
// guards against corruption and partial/missing assets — not against an attacker
// who can publish a matching {binary, SHASUMS256} pair. The trust root is
// therefore the release-publishing pipeline (the workflow's GITHUB_TOKEN and
// maintainer credentials, or for a GitLab-fed build whoever can publish to
// that project); if that ever needs hardening, Wails supports an
// ed25519 PublicKey + signature in updater.Config.
//
// UX contract: nothing is downloaded, installed, or restarted without an
// explicit user action. CheckForUpdate only reads release metadata;
// DownloadUpdate and RestartToUpdate are each driven by a distinct button.

const (
	// UpdaterCheckTimeout bounds a single CheckForUpdate round trip to the
	// release feed.
	UpdaterCheckTimeout = 30 * time.Second
	// updaterDownloadTimeout bounds the whole download+verify+stage flow. The
	// release binary is tens of MB; this leaves generous headroom for slow
	// links while still failing a genuinely stuck transfer.
	updaterDownloadTimeout = 15 * time.Minute
)

// newDownloadContext bounds one download+verify+stage flow by
// updaterDownloadTimeout. Overridable in tests to trigger deadline expiry
// deterministically at a specific lifecycle edge.
var newDownloadContext = func(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, updaterDownloadTimeout)
}

// ReleaseRepository is the GitHub "owner/repo" the updater polls for releases.
// Releases are matched by asset filename (agent-overflow-<platform>-<arch>[.ext],
// where platform is the running GOOS on desktop and "wsl" on the WSL backend)
// and verified against the SHASUMS256 sidecar. The Android shell downloads
// its APK from the same repository (ApkRelease.java; a root test pins the two).
const ReleaseRepository = "randalmurphal/agent-overflow"

// updaterChecksumAsset is the exact release-asset name the GitHub provider
// fetches and parses for SHA-256 digests. Must match the file written by
// scripts/package-release-assets.sh; a mismatch makes the provider fall open
// (no verification), which verifiedProvider then rejects.
const updaterChecksumAsset = "SHASUMS256"

// ForwardFrameworkEvent maps one Wails updater event onto the transport
// channel shared by the desktop and WSL hosts.
func (a *Service) ForwardFrameworkEvent(name string, data any) {
	if name == updater.EventUpdateReady && a.desktopTrialConfigured() {
		// desktopDownloaded emits it once the release is recorded.
		return
	}
	if evt, ok := bridgedEvent(name, data); ok {
		a.emitFrameworkEvent(evt)
	}
}

var (
	// ErrUpdatesUnsupported is returned by the updater RPCs on builds that
	// cannot self-update: an unconfigured host, including unstamped "dev"
	// builds. The frontend treats it as "hide the update UI".
	ErrUpdatesUnsupported = errors.New("app: in-app updates are not available in this build")
	// ErrUpdateNotReady is returned by RestartToUpdate when no downloaded
	// update has been staged yet (DownloadUpdate has not completed).
	ErrUpdateNotReady = errors.New("app: no downloaded update is ready to install")
	// ErrNoUpdateToDownload is returned by DownloadUpdate when CheckForUpdate
	// has not found a newer release to download.
	ErrNoUpdateToDownload = errors.New("app: no update is available to download")
	// ErrInvalidReleaseTag is returned by DownloadUpdate when the caller passes
	// a tag that fails validation (defense-in-depth before it reaches a URL).
	ErrInvalidReleaseTag = errors.New("app: invalid release tag")
	// ErrUpdateBusy is returned by DownloadUpdate when another download/install
	// is already in flight (the updater handles one at a time).
	ErrUpdateBusy = errors.New("app: an update is already being installed")
	// ErrShuttingDown is returned by DownloadUpdate once shutdown has fenced
	// the updater against starting new downloads.
	ErrShuttingDown = errors.New("app: updater is shutting down")

	// The next three are the WSL install-handoff refusals, returned to the
	// Windows launcher by ReportUpdateInstallStatus. Each leaves the in-flight
	// install state untouched, so a malformed or stale report can never cancel
	// an install that is genuinely under way.
	//
	// ErrInvalidInstallStatus rejects a stage outside the selfupdate vocabulary.
	ErrInvalidInstallStatus = errors.New("app: unknown update install status")
	// ErrNoInstallInFlight rejects a report that matches no outstanding
	// directive: one that arrives before any RestartToUpdate, a duplicate after
	// the first report settled the install, or one that lost the race with the
	// acknowledgement timeout.
	ErrNoInstallInFlight = errors.New("app: no update install is awaiting a launcher report")
	// ErrInstallVersionMismatch rejects a report naming a different release
	// than the one in flight — a stale directive the launcher acted on late.
	ErrInstallVersionMismatch = errors.New("app: update install report names a different release")
)

// UpdateAvailability is the result of CheckForUpdate. Supported is false on
// builds that can't self-update, in which case the frontend hides the update
// section entirely. When Supported && Available, the release fields describe
// the newer version the user may choose to install.
type UpdateAvailability struct {
	Supported      bool   `json:"supported"`
	Available      bool   `json:"available"`
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion,omitempty"`
	ReleaseName    string `json:"releaseName,omitempty"`
	ReleaseNotes   string `json:"releaseNotes,omitempty"`
	// LastApplyFailure is the boot-detected notice that a previously staged
	// update never got applied (WSL only: the Windows launcher owns that swap
	// and this process is gone by the time it runs, so the NEXT boot is the
	// only observer). Empty on every ordinary launch. It is process-lifetime
	// state recomputed from the on-disk marker at boot, so it persists across
	// re-checks within a session and clears on the next boot whose running
	// version matches what the marker expected — a re-check must not make a
	// failed install look successful.
	LastApplyFailure string `json:"lastApplyFailure,omitempty"`
	// CheckError, when non-empty, reports that the release check itself failed
	// (network down, GitHub unreachable, rate-limited). It is result state
	// rather than an RPC error so the fields the backend knows WITHOUT the
	// network — Supported, CurrentVersion, and above all LastApplyFailure —
	// still reach the panel: the boot-detected "didn't apply" notice must not
	// vanish behind an offline check.
	CheckError string `json:"checkError,omitempty"`
	// RestartWaitingFor names the running work a requested restart to update
	// is waiting for. The host sets it; it is empty unless a restart waits.
	RestartWaitingFor string `json:"restartWaitingFor,omitempty"`
	// RestartWaitingKind is "terminals" when that restart waits only for
	// open terminals, which the person can close from the update surface.
	RestartWaitingKind string `json:"restartWaitingKind,omitempty"`
	// RestartingTo is the version a restart to update handed this host to,
	// read from the update's durable record, from the handoff until the
	// process is replaced or the handoff is abandoned. A page loaded in
	// between shows the restart underway rather than offering it again.
	RestartingTo string `json:"restartingTo,omitempty"`
}

// CheckForUpdate asks the configured provider whether a newer release exists.
// It only reads metadata — nothing is downloaded or installed. Returns
// Supported=false (no error) on builds without an updater so the caller can
// quietly hide the UI. A failed release check comes back as CheckError on the
// result rather than an RPC error — the caller still gets every field that
// does not depend on the network.
func (a *Service) CheckForUpdate() (UpdateAvailability, error) {
	if a.updater.handle == nil {
		return UpdateAvailability{Supported: false, CurrentVersion: a.version}, nil
	}

	a.updater.mu.Lock()
	defer a.updater.mu.Unlock()

	// A download or install is in flight, including a restart that handed off
	// (reachable from a second --connect client or a page loaded since; the
	// client that started it blocks checks meanwhile). Running Check now would
	// retarget the provider and overwrite the pending release the installer
	// is about to use, so report the current state, RestartingTo included,
	// without probing the network. The busy client's next check, after the
	// install settles, returns the authoritative answer.
	if a.updater.busy || a.updater.shuttingDown {
		return a.availabilityLocked(), nil
	}

	// The passive check always reports the newest release: clear any tag a
	// prior DownloadUpdate aimed the provider at, so rolling back to an older
	// version doesn't make a later check report that older version as "latest".
	if a.updater.provider != nil {
		a.updater.provider.SetTarget("")
	}

	ctx, cancel := a.beginOpContext(a.context(), UpdaterCheckTimeout)
	defer cancel()

	rel, err := a.updater.handle.Check(ctx)
	if err != nil {
		// The stash mirrors what the updater would install NOW; a failed
		// resolve means we no longer know, so drop it rather than let a stale
		// identity outlive the release it described.
		a.updater.pending = nil
		log.Printf("updater: check for update failed: %v", err)
		return UpdateAvailability{
			Supported:        true,
			CurrentVersion:   a.updater.handle.CurrentVersion(),
			LastApplyFailure: a.updater.applyFailure,
			CheckError:       fmt.Sprintf("check for update: %v", err),
		}, nil
	}
	// Stash the resolved identity (nil when up to date) under the same lock
	// that just ran the Check, so the updater's pending release and our record
	// of it can never be observed out of step. The WSL staging path is the only
	// reader; on desktop this is one small snapshot per check and nothing more.
	a.updater.pending = snapshotRelease(rel)
	a.updater.statusMu.Lock()
	a.updater.latest = ""
	if rel != nil {
		a.updater.latest = rel.Version
	}
	a.updater.statusMu.Unlock()

	out := UpdateAvailability{
		Supported:        true,
		CurrentVersion:   a.updater.handle.CurrentVersion(),
		LastApplyFailure: a.updater.applyFailure,
	}
	if rel != nil {
		out.Available = true
		out.LatestVersion = rel.Version
		out.ReleaseName = rel.Name
		out.ReleaseNotes = rel.Notes
	}
	return out, nil
}

// LatestVersion is the newer version the last release check that ran
// found, "" when it found none or none ran. A check that failed, or that a
// download in flight answered from state, leaves it as it was. It never
// waits for a check in flight.
func (a *Service) LatestVersion() string {
	a.updater.statusMu.Lock()
	defer a.updater.statusMu.Unlock()
	return a.updater.latest
}

// Supported reports whether Configure or ConfigureWSL configured this
// service, so its RPCs can update this process.
func (a *Service) Supported() bool {
	return a.updater.handle != nil
}

// Availability is CheckForUpdate's answer from state alone, without a release
// check: support, the running version and the boot notice.
func (a *Service) Availability() UpdateAvailability {
	if a.updater.handle == nil {
		return UpdateAvailability{Supported: false, CurrentVersion: a.version}
	}
	a.updater.mu.Lock()
	defer a.updater.mu.Unlock()
	return a.availabilityLocked()
}

// availabilityLocked is Availability. Caller holds a.updater.mu.
func (a *Service) availabilityLocked() UpdateAvailability {
	return UpdateAvailability{
		Supported:        true,
		CurrentVersion:   a.updater.handle.CurrentVersion(),
		LastApplyFailure: a.updater.applyFailure,
		RestartingTo:     a.restartingToLocked(),
	}
}

// snapshotRelease copies the parts of a resolved release the service retains, so
// nothing we hold aliases a struct the Wails updater owns and may reuse. nil in,
// nil out — "up to date" is a legitimate resolve result.
//
// Metadata is carried by reference on purpose: the map is populated at resolve
// time and never mutated afterwards, and it is part of the payload the desktop
// bridge already forwards on updater:ready.
func snapshotRelease(rel *updater.Release) *updater.Release {
	if rel == nil {
		return nil
	}
	out := *rel
	if rel.Verification != nil {
		v := *rel.Verification
		v.Digest = append([]byte(nil), rel.Verification.Digest...)
		v.Signature = append([]byte(nil), rel.Verification.Signature...)
		out.Verification = &v
	}
	return &out
}

// DownloadUpdate downloads, verifies, and stages a release, then leaves it
// pending a user-driven restart. It returns as soon as the work is launched:
// the download blocks for seconds-to-minutes, so it runs off the RPC goroutine
// and the frontend tracks progress + the terminal (ready / error) state via the
// bridged updater:* events. Decoupling from the RPC lifecycle also means a
// WebSocket reconnect mid-download doesn't abandon the install.
//
// tag selects which release to install:
//
//   - "" installs the pending release a prior CheckForUpdate already found
//     (the latest). This requires StateAvailable now, so the common misuse
//     (download with no prior check) fails fast and synchronously.
//   - a specific tag (e.g. "v0.0.7") aims the provider at that exact release
//     and resolves it in the goroutine below — including an OLDER version, so
//     the user can roll back. The newer-than-current gate is deliberately
//     skipped for an explicit pick; integrity verification still applies.
//
// Only one download runs at a time: it claims a.updater.busy under a.updater.mu and
// returns ErrUpdateBusy if another is already in flight. The busy flag also
// fences a concurrent CheckForUpdate out of re-targeting the provider while the
// chosen release is being resolved and installed.
func (a *Service) DownloadUpdate(tag string) error {
	return a.downloadUpdate(a.context(), tag, nil)
}

// DownloadUpdateThen is DownloadUpdate for a flow that continues after the
// download: the download runs under ctx, so canceling ctx abandons it, and
// then runs once it has ended and its terminal event, if any, was
// published, whether it succeeded, failed or was canceled. A download ctx
// canceled (outside shutdown) publishes no updater:error and leaves the
// status at rest; the caller reports the cancellation. ready is whether
// this download published updater:ready, so its release is the one a
// restart installs; a release an earlier download left does not count.
// then is not called when the download is refused.
func (a *Service) DownloadUpdateThen(ctx context.Context, tag string, then func(ready bool)) error {
	return a.downloadUpdate(ctx, tag, then)
}

func (a *Service) downloadUpdate(parent context.Context, tag string, then func(ready bool)) error {
	if a.updater.handle == nil {
		return ErrUpdatesUnsupported
	}
	if tag != "" && !validReleaseTag(tag) {
		return fmt.Errorf("%w: %q", ErrInvalidReleaseTag, tag)
	}

	// Serialize attempt admission with terminal publication (emitMu -> mu ->
	// statusMu) so a deferred Ready/Error from attempt N either finishes
	// publishing before attempt N+1 is accepted, or observes the bumped
	// attemptGen and is dropped.
	a.updater.emitMu.Lock()
	a.updater.mu.Lock()
	if a.updater.shuttingDown || a.isShuttingDown() {
		a.updater.mu.Unlock()
		a.updater.emitMu.Unlock()
		return ErrShuttingDown
	}
	if a.updater.busy {
		a.updater.mu.Unlock()
		a.updater.emitMu.Unlock()
		return ErrUpdateBusy
	}
	if tag == "" {
		// Empty tag installs the already-staged latest; require StateAvailable
		// so a download with no prior check fails fast. A specific tag resolves
		// its own pending release below, so it has no such precondition.
		if st := a.updater.handle.State(); st != updater.StateAvailable {
			a.updater.mu.Unlock()
			a.updater.emitMu.Unlock()
			return fmt.Errorf("%w (state=%s)", ErrNoUpdateToDownload, st)
		}
	}
	leave, ok := a.updater.downloads.Enter()
	if !ok {
		a.updater.mu.Unlock()
		a.updater.emitMu.Unlock()
		return ErrShuttingDown
	}
	dlCtx, dlCancel := a.beginOpContext(parent, 0)
	a.updater.busy = true
	a.updater.statusMu.Lock()
	a.updater.attemptGen++
	myGen := a.updater.attemptGen
	a.updater.status = UpdaterStatus{Phase: "downloading"}
	a.updater.phaseRank = phaseRankDownloading
	a.updater.dlParent = parent
	a.updater.statusMu.Unlock()
	// Copy the resolved identity out under the busy fence. From here on the
	// goroutine works from this local, so a CheckForUpdate that lands after the
	// install settles (the busy flag only fences it until then) cannot retarget
	// the release the staging step is about to name and verify against. The
	// by-tag path below overwrites it with its own resolve.
	pending := a.updater.pending
	a.updater.mu.Unlock()
	a.updater.emitMu.Unlock()

	a.updater.downloads.GoEntered(leave, func() {
		// terminal, when set, is the event that ends this flow for the
		// frontend. It fires from the deferred block AFTER a.updater.busy drops,
		// because a client's very next action can test that same fence: the WSL
		// RestartToUpdate refuses while a download holds it, and a UI that acts
		// on "ready" the instant it lands must not be told an update is still
		// installing by the goroutine that just finished installing it.
		var terminal func()
		defer func() {
			dlCancel()
			a.updater.statusMu.Lock()
			// A download its caller abandoned ends at rest rather than in
			// its error: the caller reports the cancellation.
			if a.callerCanceledLocked() {
				terminal = func() { a.restAttempt(myGen) }
			}
			if a.updater.attemptGen == myGen {
				a.updater.dlParent = nil
			}
			a.updater.statusMu.Unlock()
			a.updater.mu.Lock()
			a.updater.busy = false
			if a.updater.shuttingDown {
				terminal = nil
			}
			a.updater.mu.Unlock()
			leave()
			if terminal != nil {
				terminal()
			}
			if then != nil {
				then(a.attemptReady(myGen))
			}
		}()

		if tag != "" {
			// Retarget + resolve under the lock so a racing CheckForUpdate can't
			// reset the provider target between SetTarget and Check. a.updater.busy
			// (still set) keeps that check from running its own Check until the
			// install finishes, so the pending release stays this tag's. Bound
			// the resolve by the short check timeout — not the download timeout
			// — so the lock (which a concurrent check may wait on) is held only
			// for the metadata round trip, never the multi-minute download.
			rctx, rcancel := context.WithTimeout(dlCtx, UpdaterCheckTimeout)
			a.updater.mu.Lock()
			if a.updater.provider != nil {
				a.updater.provider.SetTarget(tag)
			}
			rel, err := a.updater.handle.Check(rctx)
			// Both resolve paths stash the same way, still holding the lock the
			// Check ran under: this one and CheckForUpdate's. If only one did,
			// the WSL staging step below could copy freshly downloaded bytes
			// under a stale release's filename and digest.
			a.updater.pending = snapshotRelease(rel)
			pending = a.updater.pending
			a.updater.mu.Unlock()
			rcancel()
			// The library's own check-stage error event is not bridged, so on
			// failure we surface our own updater:error, after busy drops: the
			// frontend has already flipped to "downloading" and would otherwise
			// hang with no terminal event. A nil release means the tag isn't
			// installable on this platform (no matching asset).
			if err != nil {
				log.Printf("updater: resolve %s failed: %v", tag, err)
				terminal = a.updaterErrorEmitter(myGen, updater.ErrorInfo{Stage: updater.StageCheck, Message: err.Error(), Provider: a.providerName()})
				return
			}
			if rel == nil {
				log.Printf("updater: resolve %s returned no installable release", tag)
				terminal = a.updaterErrorEmitter(myGen, updater.ErrorInfo{Stage: updater.StageCheck, Message: fmt.Sprintf("release %s is not installable on this platform", tag), Provider: a.providerName()})
				return
			}
		}

		ctx, cancel := newDownloadContext(dlCtx)
		defer cancel()
		// DownloadAndInstall emits EventVerifying / EventInstalling /
		// EventUpdateReady on success and transitions to StateError + emits
		// EventError on in-flow failure. Pre-flow failures (such as a failed
		// stale-staging removal before download starts) return an error without
		// moving to StateError or emitting EventError, so synthesize one
		// terminal updater:error whenever the framework did not enter StateError.
		if err := a.updater.handle.DownloadAndInstall(ctx); err != nil {
			log.Printf("updater: download/install failed: %v", err)
			if a.updater.handle.State() != updater.StateError {
				terminal = a.updaterErrorEmitter(myGen, updater.ErrorInfo{
					Stage:    updater.StageInstall,
					Message:  err.Error(),
					Provider: a.providerName(),
				})
			}
			return
		}
		if dlCtx.Err() != nil {
			return
		}
		// WSL mode: the verified artifact is still inside the distro, where the
		// Windows launcher that performs the swap cannot reach it. Copying it
		// across /mnt/c is what "ready" means here, so the WSL host suppresses
		// the framework's EventUpdateReady and stageWSLUpdate emits the
		// updater:ready the frontend acts on once the bytes have landed —
		// verified again on the far side. Desktop mode never enters this branch
		// and keeps the bridged event.
		switch {
		case a.updater.wsl != nil:
			terminal = a.stageWSLUpdate(ctx, myGen, pending)
		case a.desktopTrialConfigured():
			terminal = a.desktopDownloaded(myGen, pending)
		}
	})
	return nil
}

// providerName labels updater:error payloads with the configured release
// feed ("github" or "gitlab"), or "" before Configure.
func (a *Service) providerName() string {
	if a.updater.provider == nil {
		return ""
	}
	return a.updater.provider.Name()
}

// updaterErrorEmitter defers one updater:error emission scoped to attemptGen.
// Used for the terminal events DownloadUpdate's goroutine raises itself (the
// ones the framework does not emit for us), so they land on the same
// after-the-fence edge as the success event without overwriting a newer attempt.
func (a *Service) updaterErrorEmitter(attemptGen uint64, info updater.ErrorInfo) func() {
	return func() { a.emitForAttempt(attemptGen, ErrorChannel.With(info)) }
}

// defaultRestartExitWatchdogDelay preserves a safe fallback for standalone
// package use. The production App passes its root-owned shutdown budget through
// Deps.RestartWatchdogDelay so that cross-package policy is explicit.
const defaultRestartExitWatchdogDelay = 25 * time.Second

// RestartToUpdate swaps in the staged update and relaunches. It spawns the
// detached swap helper and asks Wails to begin its normal shutdown, so the
// transport drains and stores flush before the process exits; the helper then
// replaces the binary (or .app bundle) and starts the new version. This quits
// the running app, so it is only ever wired to an explicit button.
//
// The WSL backend cannot do any of that — the executable being replaced is the
// Windows launcher's, on a filesystem this process only sees through /mnt/c —
// so it hands the staged artifact to the launcher instead and lets the launcher
// kill it. See restartToUpdateWSL.
//
// onAbandoned runs if a handoff this call reported as started ends without a
// restart: the WSL launcher failed, refused or went silent. The host reopens
// what it closed for the restart there. On desktop every failure is this
// call's error, and success quits the process.
func (a *Service) RestartToUpdate(onAbandoned func()) error {
	if a.updater.handle == nil {
		return ErrUpdatesUnsupported
	}
	if a.updater.wsl != nil {
		return a.restartToUpdateWSL(onAbandoned)
	}
	if a.desktopTrialConfigured() {
		return a.restartToUpdateDesktop()
	}
	if a.updater.handle.DownloadedPath() == "" {
		return ErrUpdateNotReady
	}
	swap := supervise.NewSwapTiming(log.Printf, a.pendingVersion(), nil)
	swap.Phases().Skip("handoff", "this app applies its updates without a trial")
	return a.restartWithExitWatchdog(swap, a.frameworkRestart)
}

// pendingVersion is the version of the release last resolved, "" when
// none is.
func (a *Service) pendingVersion() string {
	a.updater.mu.Lock()
	defer a.updater.mu.Unlock()
	if a.updater.pending == nil {
		return ""
	}
	return a.updater.pending.Version
}

// Shutdown fences the updater against new downloads, cancels and joins any
// in-flight download, and removes any abandoned framework staging directory
// unless a framework swap or desktop trial handoff owns it. Safe to call
// repeatedly from both desktop OnShutdown hooks and App.Shutdown (including
// WSL backends).
func (a *Service) Shutdown() {
	if a == nil {
		return
	}
	// Cancel all active checks, downloads, and staging copies before locking mu
	// so blocked network calls abort immediately instead of stalling shutdown.
	a.cancelAllOps()
	a.updater.mu.Lock()
	a.updater.shuttingDown = true
	a.updater.downloads.Stop()
	a.updater.mu.Unlock()
	a.updater.downloads.Wait()

	a.updater.mu.Lock()
	swap := a.updater.swap
	handedOff := a.updater.desktop != nil && a.updater.desktop.handedOff
	wslMode := a.updater.wsl
	wslHandedOff := a.updater.install != nil
	if wslMode != nil && !wslHandedOff {
		a.updater.staged = nil
	}
	handle := a.updater.handle
	a.updater.mu.Unlock()

	if swap == nil && !handedOff && handle != nil {
		discardFrameworkStaging(handle, "on shutdown")
	}
	if wslMode != nil && !wslHandedOff {
		// Each WSL backend owns its own scoped staging subdirectory under
		// <configDir>/update/<scope>, so sweeping here only removes artifacts
		// staged by this backend and never affects sibling distros or dev runs.
		sweepAndRemoveStagingDir(wslMode.stagingDir, "on shutdown")
	}
}

// discardFrameworkStaging removes Wails' staging directory unless a framework
// restart already owns it, logging any other error.
func discardFrameworkStaging(handle *updater.Updater, where string) {
	if handle == nil {
		return
	}
	if err := handle.DiscardStaging(); err != nil && !errors.Is(err, updater.ErrRestartPending) {
		log.Printf("updater: discard staging dir %s: %v", where, err)
	}
}

// sweepAndRemoveStagingDir sweeps files inside a backend's scoped staging
// directory and removes the directory once empty.
func sweepAndRemoveStagingDir(dir, where string) {
	if err := selfupdate.SweepStagingDir(dir); err != nil {
		log.Printf("updater: sweep staging dir %s: %v", where, err)
	} else if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("updater: remove empty staging dir %s: %v", where, err)
	}
}

// RestartQuitting begins the shutdown of a restart to update that took the
// framework's swap (supervise.SwapTiming), ending the swap, and runs Shutdown
// to cancel any in-flight check or download and remove abandoned staging on
// ordinary quits.
func (a *Service) RestartQuitting() {
	if a == nil {
		return
	}
	// Abort active checks/downloads before acquiring mu so a stalled release
	// feed check cannot stall the Wails OnShutdown hook on the UI thread.
	a.cancelAllOps()
	a.updater.mu.Lock()
	swap := a.updater.swap
	a.updater.mu.Unlock()
	swap.Quitting()
	a.Shutdown()
}

// EndRestart ends the timing of a restart to update that took the
// framework's swap (supervise.SwapTiming): its open phase, with err when
// the shutdown failed or the process ends with one, and its summary. A
// process whose restart did not take the swap logs nothing. Call once the
// host's shutdown is done.
func (a *Service) EndRestart(err error) {
	if a == nil {
		return
	}
	a.updater.mu.Lock()
	swap := a.updater.swap
	a.updater.mu.Unlock()
	swap.End(err)
}

// frameworkRestart is the framework's swap and relaunch
// (updater.Updater.Restart), which re-executes the running binary as its
// helper. Tests replace it.
var frameworkRestart = (*updater.Updater).Restart

func (a *Service) frameworkRestart(ctx context.Context) error {
	return frameworkRestart(a.updater.handle, ctx)
}

// RestartReady returns the error RestartToUpdate would refuse with now, or
// nil, without starting anything. A host that waits for running work before
// the restart asks first, so a restart with nothing to install is refused
// before the wait rather than after it.
func (a *Service) RestartReady() error {
	if a.updater.handle == nil {
		return ErrUpdatesUnsupported
	}
	if a.updater.wsl != nil {
		a.updater.mu.Lock()
		defer a.updater.mu.Unlock()
		_, err := a.wslRestartTargetLocked()
		return err
	}
	if a.desktopTrialConfigured() {
		a.updater.mu.Lock()
		defer a.updater.mu.Unlock()
		_, _, err := a.desktopRestartTargetLocked()
		return err
	}
	if a.updater.handle.DownloadedPath() == "" {
		return ErrUpdateNotReady
	}
	return nil
}

// restartWithExitWatchdog arms a force-exit watchdog around the restart
// dance. The swap helper waits for THIS process to exit and aborts the
// update if it is still alive after 30s. A wedged graceful shutdown would
// therefore not just hang the app — it silently cancels the update and
// leaves a windowless zombie the user has to Force Quit (observed in the
// field on macOS: helper log "parent did not exit within timeout —
// aborting swap"). The process is going away either way, SQLite runs WAL
// (crash-safe), and provider session files are the authoritative recovery
// source, so a hard exit that lets the swap proceed strictly beats a
// zombie that cancels it. Disarmed only when the helper spawn itself
// fails and the app intentionally stays alive on the old version.
//
// swap times it: the swap until the host's shutdown callback
// (RestartQuitting), then the shutdown, which EndRestart or the watchdog
// ends. The framework's Restart quits the host before it returns, so both
// can run before Restart returns (supervise.SwapTiming).
func (a *Service) restartWithExitWatchdog(swap *supervise.SwapTiming, restart func(ctx context.Context) error) error {
	disarm := a.armRestartExitWatchdog(a.restartWatchdogDelay(), swap)
	// Recorded before the restart, whose quit begins and can end the
	// shutdown.
	a.updater.mu.Lock()
	a.updater.swap = swap
	a.updater.mu.Unlock()
	swap.Swapping()
	err := restart(a.context())
	if err != nil {
		disarm()
		a.updater.mu.Lock()
		a.updater.swap = nil
		a.updater.mu.Unlock()
		swap.End(err)
		return fmt.Errorf("restart to update: %w", err)
	}
	swap.Quitting()
	return nil
}

// restartWatchdogDelay is the host's shutdown budget for a restart.
func (a *Service) restartWatchdogDelay() time.Duration {
	if a.deps.RestartWatchdogDelay > 0 {
		return a.deps.RestartWatchdogDelay
	}
	return defaultRestartExitWatchdogDelay
}

// armRestartExitWatchdog schedules a hard process exit after delay and
// returns a disarm function. Fires through Deps.Exit (os.Exit when nil) so
// tests can observe the trigger without dying. A firing ends swap, the
// timing of a framework swap (nil for a handoff), with its shutdown
// failed.
func (a *Service) armRestartExitWatchdog(delay time.Duration, swap *supervise.SwapTiming) (disarm func()) {
	timer := time.AfterFunc(delay, func() {
		log.Printf("updater: graceful shutdown did not finish within %s of RestartToUpdate — force-exiting so the swap helper can proceed", delay)
		swap.End(fmt.Errorf("the shutdown did not finish within %s", delay))
		exitFn := a.deps.Exit
		if exitFn == nil {
			exitFn = os.Exit
		}
		exitFn(0)
	})
	return func() { timer.Stop() }
}

// verifiedProvider wraps an updater.Provider and fails closed when a release
// arrives without verification material. The stock GitHub provider populates
// Release.Verification only when its checksum-sidecar lookup succeeds; on any
// miss (sidecar absent, asset-name mismatch) it returns a Release with nil
// Verification, and the Updater would then install it WITHOUT any integrity
// check. That silent fall-open is exactly the failure mode this codebase
// refuses to ship, so we turn it into a hard error at the provider boundary —
// before the Updater ever sees an unverifiable release.
type verifiedProvider struct {
	inner updater.Provider
}

func (p verifiedProvider) Name() string { return p.inner.Name() }

func (p verifiedProvider) Check(ctx context.Context, req updater.CheckRequest) (*updater.Release, error) {
	rel, err := p.inner.Check(ctx, req)
	if err != nil || rel == nil {
		// err: propagate as-is. rel == nil: caller is up to date — there is
		// nothing to verify, so this is the normal "no update" path.
		return rel, err
	}
	if rel.Verification == nil || len(rel.Verification.Digest) == 0 {
		return nil, fmt.Errorf("updater: release %s ships no checksum to verify against; refusing to install unverified", rel.Version)
	}
	return rel, nil
}

func (p verifiedProvider) Download(ctx context.Context, rel *updater.Release, dst io.Writer, onProgress func(written, total int64)) error {
	return downloadBoundedArtifact(ctx, p.inner, rel, dst, onProgress, maxDownloadBytes)
}
