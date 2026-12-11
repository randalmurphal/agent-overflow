package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/workgroup"
)

// The remote update trigger (docs/specs/remote-access.md §7, "Headless serve
// mode and remote update"; operator's copy: docs/architecture/serve-mode.md).
//
// Before this, a supervised serve host could only be updated by somebody at
// the machine: `agent-overflow service update`. That is the wrong requirement
// for a backend whose whole point is being somewhere else. This file is the
// owner's path to the same outcome from any client: pick a release, and the
// backend resolves it, downloads it verified, preflights it, stages it into
// the supervisor's layout, and asks the supervisor to run it. From there W8h1
// owns the rest (trial boot, commit or roll back) and the version that comes
// back publishes `service:update-outcome`.
//
// The ORDER is the safety property, and it is the same order the local command
// uses (internal/aocli's serviceUpdate):
//
//	resolving -> downloading -> verifying -> staging -> waiting (if busy) -> requested
//
// Verify BEFORE stage, always. Two different refusals live in that step and
// both have to happen while the artifact is still a temp file: a download that
// is not an Agent Overflow binary this host can run, and one that speaks an
// update protocol the installed supervisor does not. A staged version
// directory is immutable and is what `acceptUpdate` selects from, so putting
// either question after the staging would mean writing down a version the
// supervisor then has to refuse.
//
// The VERSION staged is the preflight's answer, not the tag's. A tag is what
// the release feed calls a build; the binary's own `__service-preflight` is
// what it calls itself, and the version directory has to be named for the
// second or a rollback would return to a directory holding something else.
//
// The RPCs below are one surface over two ways a host applies an update
// (serviceUpdateDriver). A supervised serve host runs the flow in this file:
// ConfigureServiceUpdates runs only from a supervised serve host that can
// fetch its own artifact. A desktop that applies its own updates (macOS, the
// Linux desktop, the Windows launcher's WSL backend) projects its in-app
// update flow onto the same RPCs and events
// (app_service_update_desktop.go). Every other host answers honestly that
// nothing here can update it.

// serviceUpdateDriver is how this host carries out the remote update RPCs.
// status never touches the network; check and releases read the release
// feed; request starts a flow after RequestServiceUpdate's common refusals
// and returns once it is claimed; cancel stops one before its restart.
type serviceUpdateDriver interface {
	status() ServiceUpdateStatus
	check(ctx context.Context) error
	releases(ctx context.Context) ([]ReleaseSummary, error)
	request(tag string) error
	cancel() error
}

// serviceUpdateDriver picks the driver for this host now. A supervisor wins:
// a supervised serve host's child may also carry the WSL updater, and its
// supervisor is what applies its updates.
func (a *App) serviceUpdateDriver() serviceUpdateDriver {
	a.serviceUpdate.mu.Lock()
	supervised := a.serviceUpdate.request != nil
	a.serviceUpdate.mu.Unlock()
	if !supervised && a.updater != nil && a.updater.Supported() {
		return desktopServiceUpdates{a: a}
	}
	return supervisedServiceUpdates{a: a}
}

// supervisedServiceUpdates is the supervised serve host's driver, and the
// answer of a host nothing here can update.
type supervisedServiceUpdates struct{ a *App }

// ServiceUpdateDeps is what package main hands this seam at boot. Narrow
// functions and one value, so nothing here reaches for a supervisor channel,
// a release feed or an executable of its own.
type ServiceUpdateDeps struct {
	// Source resolves and downloads releases for THIS host's artifact. nil
	// means this host cannot fetch releases at all (no release artifact it
	// could install) which the status RPC says in words.
	Source *appupdate.ReleaseSource
	// Layout is the supervisor's directory tree: where a version is staged,
	// and the filesystem the download must land on so the stage is a local
	// copy rather than a cross-device move.
	Layout supervise.Layout
	// Preflight asks a downloaded file what it is, in its own process.
	// Injected rather than called directly so a test can describe a binary
	// instead of executing one; production passes supervise.PreflightBinary.
	Preflight func(ctx context.Context, binary string) (supervise.Preflight, error)
	// Log receives one line per flow transition. nil is silent, which is what
	// a test wants.
	Log func(format string, args ...any)
}

// serviceUpdateState is the App's half: the supervisor callback a supervised
// boot installs, plus the deps and the live flow this file owns. One mutex
// over all of it, because every field is read by the status RPC and written
// by the flow, and two locks would be two answers to "what is happening".
type serviceUpdateState struct {
	// publish orders status frames: every publisher takes it before mu and
	// holds it from its mutation through its emit, so frames leave in
	// mutation order. mu is released before the emit, so a status read never
	// waits on a subscriber.
	publish sync.Mutex
	mu      sync.Mutex
	// request asks the supervisor to run an already-staged version. Installed
	// by SetServiceUpdateRequester from a supervised `serve` boot and nil
	// everywhere else, which is what makes "this install has no supervisor" an
	// answer rather than a nil dereference.
	request func(target string) (string, error)
	// deps is what ConfigureServiceUpdates installed, zero when it did not run.
	deps ServiceUpdateDeps
	// busy is the one-flow-at-a-time fence. Claimed by RequestServiceUpdate
	// under mu and dropped by the goroutine that finishes.
	busy bool
	// cancel owns the flow independently of the requesting connection.
	// committing fences cancellation once the supervisor handoff begins.
	cancel          context.CancelFunc
	committing      bool
	cancelRequested bool
	// status is the last published frame, minus the fields derived per read.
	status ServiceUpdateStatus
	// lastOutcome is the boot verdict announced on service:update-outcome,
	// retained so GetServiceUpdateStatus can recover it after a gap.
	lastOutcome *ServiceUpdateOutcome
	// bootOutcome is a desktop boot's verdict RecordBootUpdateOutcome holds
	// until NotifyBootUpdateOutcome announces it. bootAnnounced is set by
	// the first announcement of anything, so this boot announces once.
	bootOutcome   *ServiceUpdateOutcome
	bootAnnounced bool
	// desktopFrame is the last status frame a desktop published and
	// desktopFrameAt when, guarded by publish: a desktop publishes a frame
	// that changed, and progress at most every serviceUpdateProgressInterval.
	desktopFrame   *ServiceUpdateStatus
	desktopFrameAt time.Time
	// checks joins the release check loop. stopChecks ends its lifetime,
	// which ConfigureServiceUpdates creates because it runs before Start
	// assigns the app context. checksStopped refuses a loop once Shutdown
	// has stopped them.
	checks        workgroup.Group
	stopChecks    context.CancelFunc
	checksStopped bool
	// checkTicks replaces the hourly ticker when non-nil. Test seam, set
	// before ConfigureServiceUpdates.
	checkTicks <-chan time.Time
}

// The phases a flow moves through, in order. Strings on the wire because the
// client renders them and a number would be a lookup table in two languages.
const (
	serviceUpdatePhaseIdle        = "idle"
	serviceUpdatePhaseResolving   = "resolving"
	serviceUpdatePhaseDownloading = "downloading"
	serviceUpdatePhaseVerifying   = "verifying"
	serviceUpdatePhaseStaging     = "staging"
	serviceUpdatePhaseRequested   = "requested"
	serviceUpdatePhaseWaiting     = "waiting"
	serviceUpdatePhaseError       = "error"
	serviceUpdatePhaseCanceled    = "canceled"
)

// serviceUpdateProgressInterval throttles the download's status frames. The
// artifact is tens of MB and the provider ticks per write, so an unthrottled
// flow would publish thousands of frames onto a latest-only ring nobody reads
// more than four times a second. The terminal frame for each phase is
// published unconditionally, so the throttle can never swallow the last one.
const serviceUpdateProgressInterval = 250 * time.Millisecond

// serviceUpdateCheckInterval paces the passive release check after the one at
// boot, so a host left running learns of a later release.
const serviceUpdateCheckInterval = time.Hour

// serviceUpdateCheckTimeout bounds the metadata round trips: each passive
// release check and the picker's ListServiceReleases. It is the release
// LISTING, not a download, so a host that cannot reach GitHub finds out in
// seconds instead of holding an RPC open.
const serviceUpdateCheckTimeout = 30 * time.Second

// serviceUpdateFlowTimeout bounds the whole resolve + download + verify +
// stage. Generous, because the artifact is tens of MB over whatever link the
// host has; bounded, because a stalled transfer must not hold the one-flow
// fence forever on a machine nobody can walk up to.
const serviceUpdateFlowTimeout = 20 * time.Minute

// ErrServiceUpdateBusy refuses a second flow while one is running. The
// supervisor accepts one update at a time and so does this: two downloads
// racing for one staging layout is a corrupted version directory with a
// friendly name.
var ErrServiceUpdateBusy = errors.New("app: this backend is already installing an update")

// ErrServiceUpdateUnavailable refuses a flow on a host with no release source.
// Distinct from errNoSupervisor: that one says nothing can apply an update
// here, this one says nothing can FETCH one, and the remedies differ.
var ErrServiceUpdateUnavailable = errors.New(
	"app: this backend cannot download releases for itself, so update it at the machine " +
		"with `agent-overflow service update`")

// ErrServiceUpdateAlreadyRunning refuses a request for the version already
// running. The supervisor would refuse it too, one trial and one database
// snapshot later; refusing it here costs nothing and says why.
//
// Asked TWICE, against two different facts. Before the download, against the
// tag, which is all a caller has. And after the preflight, against the
// version the downloaded binary reports of itself, which is the name its
// directory would take and the only one that can collide with a directory
// that already holds something.
var ErrServiceUpdateAlreadyRunning = errors.New("app: that version is the one already running")

// ErrServiceUpdateTrial refuses a request made of a TRIAL boot. A trial is a
// supervisor already mid-update: it accepts one at a time, so the request
// would be refused after the download and the stage, both wasted. The gate
// being parked is the fact this process has about being a trial.
var ErrServiceUpdateTrial = errors.New(
	"app: this backend is a trial of an update that has not committed yet, so wait for that one to settle")

// ServiceUpdateStatus is everything a client needs to render the update
// surface for one supervised machine. Flat and additive like every other wire
// shape here.
type ServiceUpdateStatus struct {
	// Supervised is whether a supervisor is attached. False on a desktop
	// install and on a `serve` started by hand. A client that predates
	// RemoteUpdatable renders a card only for this.
	Supervised bool `json:"supervised"`
	// RemoteUpdatable is whether these RPCs can update this host: a
	// supervised serve host, or a desktop that applies its own updates.
	RemoteUpdatable bool `json:"remoteUpdatable"`
	// Available is RemoteUpdatable AND a release source exists for this host.
	Available bool `json:"available"`
	// CurrentVersion is this build's version. Always answered, including on a
	// host that can do nothing else here.
	CurrentVersion string `json:"currentVersion"`
	// LatestVersion is the passive release check's answer, empty when this
	// host is up to date or no check has succeeded yet. A failed check keeps
	// the previous answer.
	LatestVersion string `json:"latestVersion,omitempty"`
	// LatestTag is that release's tag, which is what RequestServiceUpdate
	// takes.
	LatestTag string `json:"latestTag,omitempty"`
	// Phase is where the current or last flow got to: idle, resolving,
	// downloading, verifying, staging, waiting, requested, canceled, error.
	Phase string `json:"phase"`
	// Cancelable is false on older hosts and after the supervisor handoff.
	Cancelable bool `json:"cancelable,omitempty"`
	// WaitingFor names the work keeping a staged update from restarting.
	WaitingFor string `json:"waitingFor,omitempty"`
	// WaitingKind is "terminals" when open terminals are all that keeps it
	// from restarting, so CloseTerminalsForUpdate lets it proceed; ""
	// otherwise, and on older hosts.
	WaitingKind string `json:"waitingKind,omitempty"`
	// TargetTag is the tag the current or last flow was asked for.
	TargetTag string `json:"targetTag,omitempty"`
	// TargetVersion is what that tag resolved to, once known.
	TargetVersion string `json:"targetVersion,omitempty"`
	// UpdateID is the supervisor's id for the accepted update, set at phase
	// `requested`. It is what the client correlates the service:update-outcome
	// frame against after the backend restarts.
	UpdateID string `json:"updateId,omitempty"`
	// Written and Total are the download's progress in bytes. Total is zero
	// when the server sent no length.
	Written int64 `json:"written,omitempty"`
	Total   int64 `json:"total,omitempty"`
	// Error is the last flow's failure, naming the step it failed at. Cleared
	// when a new flow starts.
	Error string `json:"error,omitempty"`
	// Unavailable says why Available is false on a supervised host, in a
	// sentence. Empty otherwise.
	Unavailable string `json:"unavailable,omitempty"`
	// LastOutcome carries this boot's supervisor verdict (the same shape
	// emitted on service:update-outcome) so status reads recover a missed
	// outcome frame after a transport gap.
	LastOutcome *ServiceUpdateOutcome `json:"lastOutcome,omitempty"`
}

// ConfigureServiceUpdates installs the remote update seam and starts the
// passive release check: once at boot, then every serviceUpdateCheckInterval
// until shutdown.
//
// Bootstrap-boundary function rather than a method, for the reason every input
// in bootstrap.go is one: an exported method on App is a wire RPC by
// construction, and a caller that could point this backend's updater at a
// release feed of its choosing over the wire is not a thing to ship.
//
// Called only from a supervised `serve` boot whose host has an artifact it can
// install (internal/boot/serve.go). Every other boot leaves this unconfigured, and the
// RPCs below answer accordingly.
func ConfigureServiceUpdates(a *App, deps ServiceUpdateDeps) {
	if deps.Log == nil {
		deps.Log = func(string, ...any) {}
	}
	a.serviceUpdate.mu.Lock()
	defer a.serviceUpdate.mu.Unlock()
	a.serviceUpdate.deps = deps
	if a.serviceUpdate.status.Phase == "" {
		a.serviceUpdate.status.Phase = serviceUpdatePhaseIdle
	}
	// A configuration replaces the previous one whole: its loop ends, and
	// without a source there is no answer left to report.
	if a.serviceUpdate.stopChecks != nil {
		a.serviceUpdate.stopChecks()
		a.serviceUpdate.stopChecks = nil
	}
	if deps.Source == nil {
		a.serviceUpdate.status.LatestVersion, a.serviceUpdate.status.LatestTag = "", ""
	}
	if deps.Source == nil || a.serviceUpdate.checksStopped {
		return
	}
	ticks := a.serviceUpdate.checkTicks
	// Its own lifetime rather than lifeCtx: a supervised boot configures this
	// before Start creates the app context.
	ctx, stop := context.WithCancel(context.Background())
	a.serviceUpdate.stopChecks = stop
	// The passive check is deliberately NOT in the activation gate's parked
	// set, and the membership rule is why: the gate parks work a database
	// restore could not undo, and a read of a public release list undoes
	// itself by ending. A trial that learns there is a newer version has done
	// nothing a rollback has to reverse. Parking it would instead mean a
	// trial's status surface reported no known release for as long as the
	// trial ran, which is a worse answer for no property gained.
	//
	// It runs beside an update flow rather than skipping a tick: it only
	// lists releases, which never touches the source's by-tag target, and a
	// flow carries LatestVersion and LatestTag through its own status writes.
	a.serviceUpdate.checks.Go(func() {
		if ticks == nil {
			ticker := time.NewTicker(serviceUpdateCheckInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			if err := a.checkServiceUpdate(ctx, deps); err != nil && ctx.Err() == nil {
				deps.Log("serve: could not check for a newer release: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticks:
			}
		}
	})
}

// checkServiceUpdate asks the release source for the newest installable
// release and publishes a status frame when the answer changed. A failed
// check keeps the previous answer and returns the failure to its caller:
// the loop logs it, CheckServiceUpdate answers it to the person who asked.
//
// It writes only LatestVersion and LatestTag, which an update flow carries
// through its own status writes, so it runs beside a flow without waiting
// for it or changing its phase, target or progress.
func (a *App) checkServiceUpdate(ctx context.Context, deps ServiceUpdateDeps) error {
	checkCtx, cancel := context.WithTimeout(ctx, serviceUpdateCheckTimeout)
	latest, err := deps.Source.Latest(checkCtx)
	cancel()
	if err != nil {
		return err
	}
	var version, tag string
	if latest != nil {
		version, tag = latest.Version, latest.Tag
	}
	changed := a.publishServiceUpdateIf(func(status *ServiceUpdateStatus) bool {
		// A loop is ended under mu, so an answer that arrives after that
		// belongs to a configuration that is gone.
		if ctx.Err() != nil || (status.LatestVersion == version && status.LatestTag == tag) {
			return false
		}
		status.LatestVersion, status.LatestTag = version, tag
		return true
	})
	switch {
	case !changed:
	case latest != nil:
		deps.Log("serve: version %s is available (this backend is %s)", version, a.version)
	default:
		deps.Log("serve: no newer release is published (this backend is %s)", a.version)
	}
	return nil
}

// stopServiceUpdateChecks ends the release check loop and waits for it.
// Safe when ConfigureServiceUpdates never ran, and refuses a later one.
func (a *App) stopServiceUpdateChecks() {
	a.serviceUpdate.mu.Lock()
	a.serviceUpdate.checksStopped = true
	stop := a.serviceUpdate.stopChecks
	a.serviceUpdate.mu.Unlock()
	if stop != nil {
		stop()
	}
	a.serviceUpdate.checks.Close()
}

// serviceUpdateStatusLocked builds the wire shape from the state plus the
// facts derived per read. Caller holds a.serviceUpdate.mu.
func (a *App) serviceUpdateStatusLocked() ServiceUpdateStatus {
	status := a.serviceUpdate.status
	status.Cancelable = a.serviceUpdate.busy && a.serviceUpdate.cancel != nil &&
		!a.serviceUpdate.committing && !a.serviceUpdate.cancelRequested &&
		status.Phase != serviceUpdatePhaseError && status.Phase != serviceUpdatePhaseCanceled
	status.CurrentVersion = a.version
	status.Supervised = a.serviceUpdate.request != nil
	status.RemoteUpdatable = status.Supervised
	status.Available = status.Supervised && a.serviceUpdate.deps.Source != nil
	if status.Phase == "" {
		status.Phase = serviceUpdatePhaseIdle
	}
	if status.Supervised && !status.Available {
		status.Unavailable = ErrServiceUpdateUnavailable.Error()
	}
	if a.serviceUpdate.lastOutcome != nil {
		cp := *a.serviceUpdate.lastOutcome
		status.LastOutcome = &cp
	}
	return status
}

func (a *App) recordServiceUpdateOutcome(outcome ServiceUpdateOutcome) {
	a.serviceUpdate.mu.Lock()
	cp := outcome
	a.serviceUpdate.lastOutcome = &cp
	a.serviceUpdate.mu.Unlock()
}

// publishServiceUpdateIf records a mutation to the update state and, when
// mutate reports a change, publishes the resulting frame. mutate runs under
// mu. The publication lock is held through the emit so frames leave in
// mutation order; mu is released before it, so a subscriber's work never runs
// inside the fence a concurrent status read is waiting on. Callers hold
// neither lock.
func (a *App) publishServiceUpdateIf(mutate func(status *ServiceUpdateStatus) bool) bool {
	a.serviceUpdate.publish.Lock()
	defer a.serviceUpdate.publish.Unlock()
	a.serviceUpdate.mu.Lock()
	if !mutate(&a.serviceUpdate.status) {
		a.serviceUpdate.mu.Unlock()
		return false
	}
	status := a.serviceUpdateStatusLocked()
	a.serviceUpdate.mu.Unlock()
	a.emit(serviceUpdateStatusChannel.With(status))
	return true
}

// publishServiceUpdate is publishServiceUpdateIf for a mutation that always
// publishes.
func (a *App) publishServiceUpdate(mutate func(status *ServiceUpdateStatus)) {
	a.publishServiceUpdateIf(func(status *ServiceUpdateStatus) bool {
		mutate(status)
		return true
	})
}

// GetServiceUpdateStatus reports what this backend knows about updating
// itself. It NEVER touches the network: it is the read a client polls, the
// read the push channel mirrors, and a read that could block on GitHub would
// make the update surface unopenable on an offline host.
//
// Off a supervised host it answers Supervised:false and the current version,
// with no error — the client hides the surface rather than showing a failure
// for a machine that simply is not supervised.
//
// `access:admin` rather than `host`: choosing which build a machine runs is
// what a paired admin device is for, and `host` would leave the surface
// readable only from the machine this feature exists to save a trip to. It
// discloses this build's version, a release tag, a phase word and a byte
// count, all of which the same device could read from the release feed
// itself.
//
//ao:scope access:admin
//ao:route selected
//ao:bridge
func (a *App) GetServiceUpdateStatus() (ServiceUpdateStatus, error) {
	return a.serviceUpdateDriver().status(), nil
}

func (d supervisedServiceUpdates) status() ServiceUpdateStatus {
	d.a.serviceUpdate.mu.Lock()
	defer d.a.serviceUpdate.mu.Unlock()
	return d.a.serviceUpdateStatusLocked()
}

// ListServiceReleases returns the releases this host could install, newest
// first, for the version picker.
//
// A network read, and the only one on this surface a client drives: it runs
// when the picker opens, bounded by the check timeout so an unreachable feed
// fails in seconds. `access:admin` for the same reason
// GetServiceUpdateStatus is, and its answer is the public release list.
//
//ao:scope access:admin
//ao:route selected
//ao:bridge
func (a *App) ListServiceReleases() ([]ReleaseSummary, error) {
	releases, err := a.serviceUpdateDriver().releases(a.lifeCtx())
	if err != nil {
		return nil, err
	}
	if releases == nil {
		releases = []ReleaseSummary{}
	}
	return releases, nil
}

func (d supervisedServiceUpdates) releases(ctx context.Context) ([]ReleaseSummary, error) {
	d.a.serviceUpdate.mu.Lock()
	source := d.a.serviceUpdate.deps.Source
	d.a.serviceUpdate.mu.Unlock()
	if source == nil {
		return nil, ErrServiceUpdateUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, serviceUpdateCheckTimeout)
	defer cancel()
	return source.List(ctx)
}

// CheckServiceUpdate runs the passive release check now, for the person who
// pressed Check for updates, and answers the status it leaves. It is the
// check the hourly loop runs: a newer answer is published on
// `service:update-status` to every client, and it runs beside an update flow
// without disturbing it. A feed that cannot be reached fails the call, so the
// person who asked reads why, and the previous answer stays. Bounded by the
// check timeout, inside the default method budget. `access:admin` for the
// reason ListServiceReleases is: its answer is the public release list,
// reduced to the newest entry.
//
//ao:scope access:admin
//ao:route selected
//ao:bridge
func (a *App) CheckServiceUpdate(ctx context.Context) (ServiceUpdateStatus, error) {
	if a.shuttingDown.Load() {
		return ServiceUpdateStatus{}, ErrShuttingDown
	}
	driver := a.serviceUpdateDriver()
	if err := driver.check(ctx); err != nil {
		return ServiceUpdateStatus{}, err
	}
	return driver.status(), nil
}

func (d supervisedServiceUpdates) check(ctx context.Context) error {
	d.a.serviceUpdate.mu.Lock()
	deps := d.a.serviceUpdate.deps
	d.a.serviceUpdate.mu.Unlock()
	if deps.Source == nil {
		return ErrServiceUpdateUnavailable
	}
	if err := d.a.checkServiceUpdate(ctx, deps); err != nil {
		return fmt.Errorf("checking for a newer release: %w", err)
	}
	return nil
}

// RequestServiceUpdate downloads a release, proves it runs here, stages it,
// and restarts into it: on a supervised host by asking the supervisor to
// boot it, on a desktop through its in-app update (serviceUpdateDriver).
//
// It returns as soon as the flow is claimed. The work is a multi-minute
// download and the process is about to be stopped by its own supervisor, so
// binding it to an RPC's lifetime would mean a client that switched networks
// mid-download cancelled its own update. The client follows
// `service:update-status` instead, and correlates the restart through
// `service:update-outcome`.
//
// `//ao:stepup`: this replaces the code the machine runs. It is the same class
// of act as minting a pairing link or rebinding the listener, and §4 puts
// those behind a fresh per-call proof — host presence, or a passkey assertion
// this backend verified moments ago.
//
// `access:admin` rather than `host`, deliberately. `host` would make this
// callable only from the machine, which is exactly `agent-overflow service
// update`, and would leave the wave with no remote trigger at all; the spec
// (§7) asks for one that "requires step-up plus artifact verification", which
// is what this is. The download is verified against the published checksum and
// preflighted before anything is staged.
//
//ao:scope access:admin
//ao:stepup
//ao:route selected
//ao:remote
//ao:bridge
func (a *App) RequestServiceUpdate(ctx context.Context, tag string) error {
	if err := a.requireStepUp(ctx, "installing a different version of this backend"); err != nil {
		return err
	}
	if a.shuttingDown.Load() {
		return ErrShuttingDown
	}
	if a.activation.Parked() {
		return ErrServiceUpdateTrial
	}
	tag = strings.TrimSpace(tag)
	if !appupdate.ValidReleaseTag(tag) {
		return fmt.Errorf("%w: %q", ErrInvalidReleaseTag, tag)
	}
	// The version already running is refused HERE rather than by the
	// supervisor, which would refuse it too: one stop, one snapshot and one
	// trial later. Compared on the tag's version half because that is all the
	// caller has before the resolve.
	if running := strings.TrimPrefix(tag, "v"); running != "" && running == a.version {
		return ErrServiceUpdateAlreadyRunning
	}
	return a.serviceUpdateDriver().request(tag)
}

func (d supervisedServiceUpdates) request(tag string) error {
	a := d.a
	// The claim runs as a publication, so its frame is ordered with every
	// other publisher's. A refusal publishes nothing.
	var (
		deps    ServiceUpdateDeps
		flowCtx context.Context
		refusal error
	)
	a.publishServiceUpdateIf(func(status *ServiceUpdateStatus) bool {
		deps = a.serviceUpdate.deps
		switch {
		case a.serviceUpdate.request == nil:
			refusal = errNoSupervisor
		case deps.Source == nil:
			refusal = ErrServiceUpdateUnavailable
		case a.serviceUpdate.busy || status.Phase == serviceUpdatePhaseRequested:
			refusal = ErrServiceUpdateBusy
		}
		if refusal != nil {
			return false
		}
		a.serviceUpdate.busy = true
		flowCtx, a.serviceUpdate.cancel = context.WithCancel(a.lifeCtx())
		a.serviceUpdate.committing = false
		a.serviceUpdate.cancelRequested = false
		// The whole previous flow's record is replaced, not patched: a stale
		// target version or a stale error beside a fresh phase is a client
		// rendering two updates at once.
		*status = ServiceUpdateStatus{
			LatestVersion: status.LatestVersion,
			LatestTag:     status.LatestTag,
			Phase:         serviceUpdatePhaseResolving,
			TargetTag:     tag,
		}
		return true
	})
	if refusal != nil {
		return refusal
	}

	// A root, not joined at shutdown: once committing, the flow's request
	// waits on the supervisor, which may be the one stopping this process.
	// Every earlier step ends with flowCtx, which Step 1b cancels.
	go a.runServiceUpdate(flowCtx, deps, tag)
	return nil
}

// CancelServiceUpdate stops preparation before the restart takes ownership:
// the supervisor's handoff on a supervised host, the in-app handoff on a
// desktop. Disconnecting the requesting frontend never calls this implicitly.
//
//ao:scope access:admin
//ao:route selected
//ao:bridge
func (a *App) CancelServiceUpdate() error {
	return a.serviceUpdateDriver().cancel()
}

func (d supervisedServiceUpdates) cancel() error {
	a := d.a
	a.serviceUpdate.mu.Lock()
	defer a.serviceUpdate.mu.Unlock()
	if a.serviceUpdate.status.Phase == serviceUpdatePhaseRequested || (a.serviceUpdate.busy && a.serviceUpdate.committing) {
		return errors.New("this update is already restarting the computer")
	}
	if !a.serviceUpdate.busy || a.serviceUpdate.cancel == nil {
		return nil
	}
	a.serviceUpdate.cancelRequested = true
	a.serviceUpdate.cancel()
	return nil
}

// runServiceUpdate owns the flow on a.lifeCtx. Preparation/cancellation errors
// reopen admission; an accepted or uncertain handoff stays fenced until shutdown.
func (a *App) runServiceUpdate(ctx context.Context, deps ServiceUpdateDeps, tag string) {
	defer func() {
		a.serviceUpdate.mu.Lock()
		a.serviceUpdate.cancel()
		a.serviceUpdate.cancel = nil
		a.serviceUpdate.busy = false
		requested := a.serviceUpdate.status.Phase == serviceUpdatePhaseRequested
		a.serviceUpdate.mu.Unlock()
		if !requested {
			a.workAdmission.reopen()
		}
	}()

	if err := a.serviceUpdateFlow(ctx, deps, tag); err != nil {
		deps.Log("serve: update to %s failed: %v", tag, err)
		a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
			status.Phase = serviceUpdatePhaseError
			status.Error = err.Error()
			status.WaitingFor, status.WaitingKind = "", ""
			if errors.Is(err, context.Canceled) && a.serviceUpdate.cancelRequested {
				status.Phase = serviceUpdatePhaseCanceled
				status.Error = ""
			}
		})
	}
}

// serviceUpdateFlow is the ordered work, with every failure returning a
// sentence that names the step it failed at. The supervisor is untouched
// until the last one.
func (a *App) serviceUpdateFlow(ctx context.Context, deps ServiceUpdateDeps, tag string) error {
	// Preparation is bounded; waiting for the user's work is cancelable without
	// an arbitrary deadline interrupting a long workflow or GPU command.
	preparationCtx, finishPreparation := context.WithTimeout(ctx, serviceUpdateFlowTimeout)
	defer finishPreparation()

	// The download lands beside the version directories it is about to become
	// one of, so the stage is a local copy on one filesystem rather than a
	// cross-device move that could tear. 0700 on the directory and the file:
	// an unattended host's data root is the owner's, and an executable nobody
	// has vouched for yet is not something to leave group-readable.
	if err := os.MkdirAll(deps.Layout.Root(), 0o700); err != nil {
		return fmt.Errorf("preparing the download directory: %w", err)
	}
	file, err := os.CreateTemp(deps.Layout.Root(), "download-*")
	if err != nil {
		return fmt.Errorf("preparing the download: %w", err)
	}
	downloaded := file.Name()
	// Removed on EVERY exit path, success included: once StageBinary has
	// copied it into its version directory this file is a duplicate of an
	// immutable one, and a failed flow must leave nothing behind that a later
	// one could mistake for an artifact.
	defer func() {
		if err := os.Remove(downloaded); err != nil && !errors.Is(err, os.ErrNotExist) {
			deps.Log("serve: could not remove the downloaded update %s: %v", downloaded, err)
		}
	}()
	if err := file.Chmod(0o700); err != nil {
		return fmt.Errorf("preparing the download: %w", errors.Join(err, file.Close()))
	}

	a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
		status.Phase = serviceUpdatePhaseDownloading
	})
	resolved, err := deps.Source.Fetch(preparationCtx, tag, file, a.serviceUpdateProgress())
	if closeErr := file.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		// Both the resolve and the checksum comparison land here, and both
		// read the same way to the person looking at the screen: the release
		// they asked for is not something this host installed.
		return fmt.Errorf("downloading %s: %w", tag, err)
	}

	// Verify: the checksum was already compared inside Fetch, so what this
	// phase adds is the question only the file itself can answer. Running it
	// BEFORE the stage is the ordering rule: an artifact that is not an Agent
	// Overflow binary this host can run, or one that speaks an update protocol
	// the installed supervisor does not, is refused while it is still a temp
	// file rather than after a version directory exists for it.
	a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
		status.Phase = serviceUpdatePhaseVerifying
		status.TargetVersion = resolved.Version
	})
	artifact, err := supervise.PrepareArtifact(preparationCtx, downloaded, resolved.AssetName, resolved.Digest)
	if err != nil {
		return fmt.Errorf("preparing %s: %w", resolved.AssetName, err)
	}
	defer artifact.Close()
	answer, err := deps.Preflight(preparationCtx, artifact.Binary)
	if err != nil {
		return fmt.Errorf("checking the downloaded %s: %w", resolved.AssetName, err)
	}
	if err := supervise.CheckPreflight(answer); err != nil {
		return err
	}
	// The version STAGED is the binary's own answer, not the tag's. A version
	// directory is named for what is inside it, or a rollback returns to a
	// directory holding something else.
	if err := supervise.ValidVersion(answer.Version); err != nil {
		return fmt.Errorf("the downloaded %s reports version %q, which cannot name a directory: %w",
			resolved.AssetName, answer.Version, err)
	}
	// The version a binary REPORTS is not the version its tag promised, and
	// only the first one names a directory. A download whose own answer is
	// the version already running would be staged straight over that
	// version's directory, because a version directory is replaced on the
	// premise that a version names one build. The supervisor would then
	// refuse the update as already running, one download too late, leaving
	// versions/<running> holding a different build than its name asserts and
	// a later rollback returning to it. Refuse here, before anything is
	// written, and name both halves so the mismatch is readable.
	if answer.Version == a.version {
		return fmt.Errorf(
			"%w: %s is tagged %s but reports version %s, which is the version already running",
			ErrServiceUpdateAlreadyRunning, resolved.AssetName, resolved.Tag, answer.Version)
	}

	a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
		status.Phase = serviceUpdatePhaseStaging
		status.TargetVersion = answer.Version
	})
	if err := preparationCtx.Err(); err != nil {
		return err
	}
	if err := artifact.Stage(deps.Layout, answer.Version); err != nil {
		return fmt.Errorf("staging version %s: %w", answer.Version, err)
	}

	if err := preparationCtx.Err(); err != nil {
		return err
	}
	finishPreparation()
	if err := a.waitForUpdateIdle(ctx, updateWait{}, func(wait updateWait) {
		a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
			status.Phase = serviceUpdatePhaseWaiting
			status.WaitingFor, status.WaitingKind = wait.reason, wait.kind
		})
	}); err != nil {
		return err
	}

	// The supervisor's turn. Everything after this belongs to W8h1: it
	// accepts, stops this process, snapshots the database, and boots the
	// target as a trial.
	// Claim the handoff under the SAME lock as cancellation. A canceled
	// download that finishes staging late must never ask for a restart.
	a.serviceUpdate.mu.Lock()
	if err := ctx.Err(); err != nil {
		a.serviceUpdate.mu.Unlock()
		return err
	}
	a.serviceUpdate.committing = true
	a.serviceUpdate.mu.Unlock()
	updateID, err := a.serviceUpdateRequest(answer.Version)
	if errors.Is(err, supervise.ErrUpdateOutcomeUnknown) {
		// The bootstrap callback requests ordered shutdown in this case.
		// Keep admission closed: the supervisor may still accept its request.
		deps.Log("serve: restarting to resolve update to %s: %v", answer.Version, err)
		a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
			status.Phase = serviceUpdatePhaseRequested
			status.WaitingFor, status.WaitingKind = "", ""
			status.Error = err.Error()
		})
		return nil
	}
	if err != nil {
		return fmt.Errorf("asking the supervisor to run version %s: %w", answer.Version, err)
	}
	deps.Log("serve: update %s accepted; the supervisor is switching to version %s", updateID, answer.Version)
	a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
		status.Phase = serviceUpdatePhaseRequested
		status.WaitingFor, status.WaitingKind = "", ""
		status.TargetVersion = answer.Version
		status.UpdateID = updateID
	})
	// And the status STAYS here. This process is about to be stopped by its
	// supervisor, which is the expected end of the flow, and a client that
	// polls in the seconds before that happens needs to see which update to
	// wait for rather than an idle surface.
	return nil
}

// serviceUpdateProgress returns the download's progress callback, throttled.
// The closure owns its last-emit stamp, so two flows could never share one
// (they cannot overlap either, but a timestamp on the App would outlive the
// flow that set it and delay the next one's first frame).
func (a *App) serviceUpdateProgress() func(written, total int64) {
	last := time.Time{}
	return func(written, total int64) {
		now := time.Now()
		if now.Sub(last) < serviceUpdateProgressInterval {
			return
		}
		last = now
		a.publishServiceUpdate(func(status *ServiceUpdateStatus) {
			status.Written = written
			status.Total = total
		})
	}
}

// serviceUpdateNotificationComputerRunes bounds the computer's name inside a
// notification title, so the version or the verdict beside it survives the
// title budget.
const serviceUpdateNotificationComputerRunes = 40

// serviceUpdateOutcomeNotification is what a settled update says on a
// notifying screen: which computer, which version, and, when it did not
// commit, what it is running instead and why. One id per update, so a
// presenter that saw it already replaces rather than stacks it. ok is false
// for an outcome with no verdict to report.
func serviceUpdateOutcomeNotification(outcome ServiceUpdateOutcome, computer string) (notify.Notification, bool) {
	if outcome.Outcome == "" {
		return notify.Notification{}, false
	}
	computer = notify.SummaryLine(computer, serviceUpdateNotificationComputerRunes)
	if computer == "" {
		computer = "Your computer"
	}
	target := outcome.Target
	if target == "" {
		target = outcome.Version
	}
	var title, body string
	// A commit is a quiet report; an update that did not apply asks for
	// attention.
	silent := false
	switch outcome.Outcome {
	case string(supervise.UpdateCommitted):
		silent = true
		title = computer + " updated to version " + outcome.Version
	default:
		verdict := "didn't apply"
		if outcome.Outcome == string(supervise.UpdateRolledBack) {
			verdict = "rolled back"
		}
		title = "Update to version " + target + " on " + computer + " " + verdict
		body = "Still running version " + outcome.Version + "."
		if reason := strings.TrimSpace(outcome.Reason); reason != "" {
			body = "Still running version " + outcome.Version + ": " + reason
		}
	}
	id := "service-update"
	if outcome.UpdateID != "" {
		id += ":" + outcome.UpdateID
	}
	return notify.Notification{Send: notify.Send{
		ID:     id,
		Kind:   notify.KindAppUpdate,
		Title:  notify.SummaryLine(title, notify.MaxTitleRunes),
		Body:   notify.SummaryLine(body, notify.MaxBodyRunes),
		Target: notify.Target{Kind: notify.TargetNone},
		Silent: silent,
	}}, true
}
