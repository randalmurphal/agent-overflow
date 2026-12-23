package appupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/selfupdate"
	"agent-overflow/internal/testutil/mockexec"

	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/updater/providers/github"
)

// --- fixtures ---------------------------------------------------------------

// eventRecorder captures Service emit traffic the way the production transport bus
// would see it, and lets a test block until a channel it cares about arrives.
type eventRecorder struct {
	mu     sync.Mutex
	events []recordedEvent
	waits  []chan recordedEvent
}

type recordedEvent struct {
	channel string
	data    any
}

func newEventRecorder(a *Service) *eventRecorder {
	r := &eventRecorder{}
	a.deps.Emit = func(evt eventchan.Event) {
		r.mu.Lock()
		ev := recordedEvent{channel: string(evt.Name()), data: evt.Data()}
		r.events = append(r.events, ev)
		waits := r.waits
		r.waits = nil
		r.mu.Unlock()
		for _, w := range waits {
			w <- ev
		}
	}
	return r
}

// mark returns a cursor into the recorded stream. Any test that runs more than
// one download/handoff cycle must take one and use awaitAfter: await scans from
// the beginning and would hand back the PREVIOUS cycle's event immediately,
// letting the test race ahead of the work it thinks it waited for.
func (r *eventRecorder) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// await blocks until an event on channel arrives (including one already
// recorded), so tests never race the download goroutine.
func (r *eventRecorder) await(t *testing.T, channel string, timeout time.Duration) any {
	t.Helper()
	return r.awaitAfter(t, channel, 0, timeout)
}

// awaitAfter is await restricted to events recorded at or past the cursor.
func (r *eventRecorder) awaitAfter(t *testing.T, channel string, from int, timeout time.Duration) any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		r.mu.Lock()
		for _, ev := range r.events[min(from, len(r.events)):] {
			if ev.channel == channel {
				r.mu.Unlock()
				return ev.data
			}
		}
		next := make(chan recordedEvent, 1)
		r.waits = append(r.waits, next)
		r.mu.Unlock()

		select {
		case <-next:
			// Re-scan: the woken event may not be the one we want.
		case <-deadline:
			t.Fatalf("timed out waiting for %s past cursor %d; saw %v", channel, from, r.channels())
			return nil
		}
	}
}

// refute fails if an event on channel has arrived by the time window
// elapses: a real-clock negative window, since an absent event has nothing
// to wait on.
func (r *eventRecorder) refute(t *testing.T, channel string, window time.Duration) {
	t.Helper()
	time.Sleep(window)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ev := range r.events {
		if ev.channel == channel {
			t.Fatalf("unexpected %s event: %+v", channel, ev.data)
		}
	}
}

func (r *eventRecorder) channels() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.events))
	for _, ev := range r.events {
		out = append(out, ev.channel)
	}
	return out
}

// wslTestDeadlines injects the two install deadlines rather than sleeping
// through the production 10s / 3m ones. noDeadlines pushes both far enough out
// that they can never fire, which is what every test NOT about a deadline
// wants: an unexpectedly firing timer would otherwise unwind the install under
// the test's feet and turn a real defect into a confusing timing failure.
type wslTestDeadlines struct{ ack, backstop time.Duration }

var noDeadlines = wslTestDeadlines{ack: time.Hour, backstop: time.Hour}

// newWSLTestApp wires the full production chain (real github.Provider →
// targetableProvider → verifiedProvider → real updater.Updater) against the
// mock release server, configured exactly as initWSLUpdaterIn configures it:
// platform "wsl", arch "amd64", WindowNone, and the WSL host.
func newWSLTestApp(t *testing.T, srv *httptest.Server, current string, deadlines wslTestDeadlines) (*Service, *eventRecorder, *wslUpdateMode) {
	t.Helper()
	return newWSLTestAppInRoot(t, srv, current, t.TempDir(), t.TempDir(), deadlines)
}

func newWSLTestAppInRoot(t *testing.T, srv *httptest.Server, current, stagingRoot, markerDir string, deadlines wslTestDeadlines) (*Service, *eventRecorder, *wslUpdateMode) {
	t.Helper()
	return newWSLTestAppWithHost(t, srv, current, stagingRoot, markerDir, deadlines, nil)
}

func newWSLTestAppWithHost(
	t *testing.T,
	srv *httptest.Server,
	current, stagingRoot, markerDir string,
	deadlines wslTestDeadlines,
	wrapHost func(wslUpdaterHost) updater.Host,
) (*Service, *eventRecorder, *wslUpdateMode) {
	t.Helper()
	scope := selfupdate.StagingScopeDir(os.Getenv("WSL_DISTRO_NAME"), markerDir)
	mode := &wslUpdateMode{
		stagingDir:      filepath.Join(stagingRoot, selfupdate.StagingDirName, scope),
		stagingScope:    scope,
		markerDir:       markerDir,
		ackTimeout:      deadlines.ack,
		backstopTimeout: deadlines.backstop,
	}
	a := &Service{updater: appUpdaterState{wsl: mode}, version: current}
	rec := newEventRecorder(a)

	gh, err := github.New(github.Config{
		Repository:    testRepo,
		ChecksumAsset: "SHASUMS256",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	req := updater.CheckRequest{CurrentVersion: current, Platform: wslUpdaterPlatform(), Arch: "amd64"}
	tp := newTargetableProvider(gh, newGitHubFeed(testRepo, srv.URL, srv.Client()), githubAssetURLKey, "SHASUMS256", req)
	var host updater.Host = wslUpdaterHost{service: a}
	if wrapHost != nil {
		host = wrapHost(wslUpdaterHost{service: a})
	}
	u := updater.New(host)
	t.Cleanup(func() { _ = u.DiscardStaging() })
	if err := u.Init(updater.Config{
		CurrentVersion: req.CurrentVersion,
		Platform:       req.Platform,
		Arch:           req.Arch,
		Providers:      []updater.Provider{verifiedProvider{inner: tp}},
		Window:         updater.WindowNone,
	}); err != nil {
		t.Fatalf("init updater: %v", err)
	}
	a.updater.handle = u
	a.updater.provider = tp
	return a, rec, mode
}

// wslReleases is the mock feed the flow tests run against: one release newer
// than 0.0.1 that ships the wsl asset plus a checksum sidecar.
func wslReleases() []relSpec {
	return []relSpec{{tag: "v0.0.8", name: "WSL release", withPlatform: true, withWSL: true, withChecksum: true}}
}

func readMarker(t *testing.T, dir string) *selfupdate.Marker {
	t.Helper()
	m, err := selfupdate.LoadMarker(dir)
	if err != nil {
		t.Fatalf("load marker: %v", err)
	}
	return m
}

func (a *Service) busySnapshot() bool {
	a.updater.mu.Lock()
	defer a.updater.mu.Unlock()
	return a.updater.busy
}

func TestConfigureWSLTargetsLauncherArtifact(t *testing.T) {
	stagingRoot := t.TempDir()
	markerDir := t.TempDir()
	a := New("0.0.10", Deps{})

	failure := LauncherFailure{To: "0.0.11", Reason: "the trial did not finish"}
	if err := a.ConfigureWSL(WSLConfig{
		CurrentVersion:  "0.0.10",
		Arch:            "amd64",
		StagingRoot:     stagingRoot,
		MarkerDir:       markerDir,
		LauncherFailure: failure,
		Provider:        wslTestProvider(t),
	}); err != nil {
		t.Fatalf("ConfigureWSL: %v", err)
	}

	if a.updater.handle == nil || a.updater.provider == nil || a.updater.wsl == nil {
		t.Fatalf("expected configured updater, got handle=%v provider=%v mode=%v",
			a.updater.handle, a.updater.provider, a.updater.wsl)
	}
	if a.updater.provider.req.Platform != wslUpdaterPlatform() {
		t.Fatalf("provider platform = %q, want %q", a.updater.provider.req.Platform, wslUpdaterPlatform())
	}
	if a.updater.provider.req.Arch != "amd64" {
		t.Fatalf("provider arch = %q, want amd64", a.updater.provider.req.Arch)
	}
	if a.updater.handle.CurrentVersion() != "0.0.10" {
		t.Fatalf("updater version = %q, want 0.0.10", a.updater.handle.CurrentVersion())
	}
	wantScope := selfupdate.StagingScopeDir(os.Getenv("WSL_DISTRO_NAME"), markerDir)
	wantStaging := filepath.Join(stagingRoot, selfupdate.StagingDirName, wantScope)
	if a.updater.wsl.stagingDir != wantStaging || a.updater.wsl.stagingScope != wantScope {
		t.Fatalf("staging = (%q, scope=%q), want (%q, scope=%q)",
			a.updater.wsl.stagingDir, a.updater.wsl.stagingScope, wantStaging, wantScope)
	}
	if a.updater.wsl.markerDir != markerDir {
		t.Fatalf("markerDir = %q, want %q", a.updater.wsl.markerDir, markerDir)
	}
	if a.updater.wsl.launcherFailure != failure {
		t.Fatalf("launcherFailure = %+v, want %+v", a.updater.wsl.launcherFailure, failure)
	}
}

func TestConfigureWSLRequiresStorageRoots(t *testing.T) {
	a := New("0.0.10", Deps{})
	if err := a.ConfigureWSL(WSLConfig{MarkerDir: t.TempDir()}); err == nil {
		t.Fatal("ConfigureWSL accepted an empty staging root")
	}
	if err := a.ConfigureWSL(WSLConfig{StagingRoot: t.TempDir()}); err == nil {
		t.Fatal("ConfigureWSL accepted an empty marker directory")
	}
}

// --- full flow --------------------------------------------------------------

// TestWSLUpdateFlowStagesAndHandsOff walks the whole WSL path: check, download
// + verify, copy across the boundary, hand off to the launcher, and the
// launcher's acknowledgement.
func TestWSLUpdateFlowStagesAndHandsOff(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)

	avail, err := a.CheckForUpdate()
	if err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if !avail.Available || avail.LatestVersion != "0.0.8" {
		t.Fatalf("availability = %+v, want available 0.0.8", avail)
	}

	beforeStaging := listFrameworkStagingDirs()
	if err := a.DownloadUpdate(""); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	ready := rec.await(t, "updater:ready", 20*time.Second)

	// updater:ready carries the same *updater.Release the desktop bridge
	// forwards for EventUpdateReady — the frontend keys only off the channel
	// today, but the shapes must not diverge.
	rel, ok := ready.(*updater.Release)
	if !ok {
		t.Fatalf("updater:ready payload = %T, want *updater.Release", ready)
	}
	if rel.Version != "0.0.8" || rel.Artifact.Filename != wslAssetName {
		t.Fatalf("ready release = %+v, want 0.0.8 / %s", rel, wslAssetName)
	}

	// The staged file must exist on the Windows side with the verified bytes.
	stagedPath := filepath.Join(mode.stagingDir, wslAssetName)
	got, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("read staged artifact: %v", err)
	}
	if digest := sha256.Sum256(got); hex.EncodeToString(digest[:]) != wslAssetDigestHex {
		t.Fatalf("staged bytes digest = %x, want %s", digest, wslAssetDigestHex)
	}
	if a.busySnapshot() {
		t.Fatal("the download fence must be released once the artifact is staged")
	}
	// The framework's download is not needed once staged: the launcher
	// ends this backend without the framework's Restart, which would
	// remove it.
	if got := a.updater.handle.DownloadedPath(); got != "" {
		t.Fatalf("framework DownloadedPath = %q after WSL staging, want empty", got)
	}
	for dir := range listFrameworkStagingDirs() {
		if _, existed := beforeStaging[dir]; !existed {
			t.Fatalf("framework download folder %s outlived the staging", dir)
		}
	}

	// Hand off.
	if err := a.RestartToUpdate(nil); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	directive, ok := rec.await(t, selfupdate.ChannelInstall, 5*time.Second).(selfupdate.InstallDirective)
	if !ok {
		t.Fatal("install directive has the wrong payload type")
	}
	if err := directive.Validate(); err != nil {
		t.Fatalf("emitted directive does not validate: %v", err)
	}
	if directive.Filename != wslAssetName || directive.Version != "0.0.8" || directive.SHA256 != wslAssetDigestHex {
		t.Fatalf("directive = %+v, want %s / 0.0.8 / %s", directive, wslAssetName, wslAssetDigestHex)
	}
	if !a.busySnapshot() {
		t.Fatal("the fence must stay held while the launcher has the directive")
	}
	marker := readMarker(t, mode.markerDir)
	if marker == nil || marker.ExpectedVersion != "0.0.8" || marker.PriorVersion != "0.0.1" {
		t.Fatalf("marker = %+v, want expected 0.0.8 / prior 0.0.1", marker)
	}

	// The launcher acknowledges: the ACK timer is cancelled, the marker stays
	// (the next boot needs it), and the fence stays held because the process is
	// about to be killed.
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(proceeding): %v", err)
	}
	if readMarker(t, mode.markerDir) == nil {
		t.Fatal("a proceeding install must leave the marker in place for the next boot")
	}
	if !a.busySnapshot() {
		t.Fatal("a proceeding install must keep the fence held")
	}
	rec.refute(t, "updater:error", 100*time.Millisecond)

	// The acknowledgement does not END the install, it moves it into its second
	// phase: still in flight, now acknowledged, under the silence backstop
	// instead of the ACK deadline. The launcher's promise to kill this process
	// is not a fact until it happens.
	a.updater.mu.Lock()
	inflight, acked, timer := a.updater.install, a.updater.installAcked, a.updater.installTimer
	a.updater.mu.Unlock()
	if inflight == nil || !acked || timer == nil {
		t.Fatalf("acknowledged install must stay in flight under the backstop: install=%v acked=%v timer=%v",
			inflight, acked, timer)
	}
}

func TestWSLReadyEventLandsAfterTheDownloadFenceDrops(t *testing.T) {
	// A client that acts on updater:ready the instant it arrives calls
	// RestartToUpdate, which refuses while the download fence is held. The
	// terminal event must therefore be emitted AFTER the fence drops — a UI
	// that is merely fast must never be told "an update is already being
	// installed" by the goroutine that just finished installing it.
	//
	// Restarting from inside the emit hook is the sharpest form of that
	// assertion and is safe here precisely because of the property under test:
	// the ready event is raised from the download goroutine's deferred block,
	// which holds no Service lock.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, _ := newWSLTestApp(t, srv, "0.0.1", noDeadlines)

	record := a.deps.Emit
	restarted := make(chan error, 1)
	a.deps.Emit = func(evt eventchan.Event) {
		record(evt)
		if evt.Name() != ReadyChannel.Channel() {
			return
		}
		select {
		case restarted <- a.RestartToUpdate(nil):
		default:
		}
	}

	if _, err := a.CheckForUpdate(); err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if err := a.DownloadUpdate(""); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	select {
	case err := <-restarted:
		if err != nil {
			t.Fatalf("restarting the instant updater:ready landed = %v, want success", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("updater:ready never arrived; saw %v", rec.channels())
	}
	// And the directive really went out, so this is proving a working restart
	// rather than a silently swallowed one.
	rec.await(t, selfupdate.ChannelInstall, 5*time.Second)
}

// Every unwind of a handed-off install runs the host's onAbandoned exactly
// once: the host closed work admission for the restart and must reopen it.
// This test, the ACK timeout, the backstop and the failure-after-ack tests
// below each assert that count for their way of unwinding.
func TestWSLInstallFailedReportUnwinds(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	stageForTest(t, a, rec)

	var abandoned atomic.Int32
	if err := a.RestartToUpdate(func() { abandoned.Add(1) }); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rec.await(t, selfupdate.ChannelInstall, 5*time.Second)
	if n := abandoned.Load(); n != 0 {
		t.Fatalf("onAbandoned ran %d times during a live handoff", n)
	}

	if err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.8", "swap denied by antivirus"); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(failed): %v", err)
	}

	info, ok := rec.await(t, "updater:error", 5*time.Second).(updater.ErrorInfo)
	if !ok {
		t.Fatal("updater:error has the wrong payload type")
	}
	if info.Stage != updater.StageInstall || info.Message != "swap denied by antivirus" {
		t.Fatalf("error info = %+v, want install stage carrying the launcher's message", info)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("a failed install must clear the marker, got %+v", m)
	}
	if a.busySnapshot() {
		t.Fatal("a failed install must release the fence so the user can retry")
	}
	// The artifact is genuinely still staged on the Windows side, so the service's
	// record of it stays — a retry has something to hand over, and the next
	// download sweeps it first anyway.
	a.updater.mu.Lock()
	staged := a.updater.staged
	a.updater.mu.Unlock()
	if staged == nil {
		t.Fatal("a failed handoff must not forget the still-staged artifact")
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times, want 1", n)
	}

	// A duplicate failed report finds nothing in flight: refused, no second
	// event, no second onAbandoned, and no state change (in particular it must
	// not re-clear a marker a NEW install may have written).
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.8", "second"); !errors.Is(err, ErrNoInstallInFlight) {
		t.Fatalf("duplicate failed report = %v, want ErrNoInstallInFlight", err)
	}
	if n := countEvents(rec, "updater:error"); n != 1 {
		t.Fatalf("updater:error count = %d, want exactly 1", n)
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times after a late report, want 1", n)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("marker = %+v, want cleared once", m)
	}
}

// TestCheckForUpdateReportsARestartThatHandedOff: a page loaded after the
// handoff sees the restart underway, read from the marker, until the
// handoff is abandoned. A marker this process did not hand off with names
// no restart.
func TestCheckForUpdateReportsARestartThatHandedOff(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	check := func(want string) {
		t.Helper()
		got, err := a.CheckForUpdate()
		if err != nil {
			t.Fatal(err)
		}
		if got.RestartingTo != want {
			t.Fatalf("CheckForUpdate().RestartingTo = %q, want %q", got.RestartingTo, want)
		}
		if got := a.Availability(); got.RestartingTo != want {
			t.Fatalf("Availability().RestartingTo = %q, want %q", got.RestartingTo, want)
		}
	}
	// A marker the boot could not clear is not this process's handoff.
	if err := selfupdate.SaveMarker(mode.markerDir, selfupdate.Marker{ExpectedVersion: "0.0.8", PriorVersion: "0.0.1", StagedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := selfupdate.ClearMarker(mode.markerDir); err != nil {
		t.Fatal(err)
	}

	handOffForTest(t, a, rec)
	check("0.0.8")
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatal(err)
	}
	check("0.0.8")

	// The marker is the record the answer comes from.
	if err := selfupdate.ClearMarker(mode.markerDir); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := selfupdate.SaveMarker(mode.markerDir, selfupdate.Marker{ExpectedVersion: "0.0.8", PriorVersion: "0.0.1", StagedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	check("0.0.8")

	if err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.8", "swap denied"); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestWSLInstallACKTimeoutUnwinds(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", wslTestDeadlines{ack: 20 * time.Millisecond, backstop: time.Hour})
	stageForTest(t, a, rec)

	// No live-handoff count here: the deadline can unwind before the test looks.
	var abandoned atomic.Int32
	if err := a.RestartToUpdate(func() { abandoned.Add(1) }); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	info, ok := rec.await(t, "updater:error", 5*time.Second).(updater.ErrorInfo)
	if !ok {
		t.Fatal("updater:error has the wrong payload type")
	}
	if !strings.Contains(info.Message, "did not respond") {
		t.Fatalf("timeout message = %q, want it to name the unresponsive launcher", info.Message)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("a timed-out install must clear the marker, got %+v", m)
	}
	if a.busySnapshot() {
		t.Fatal("a timed-out install must release the fence")
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times, want 1", n)
	}

	// A report that arrives after the deadline is refused, and changes nothing.
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); !errors.Is(err, ErrNoInstallInFlight) {
		t.Fatalf("late report = %v, want ErrNoInstallInFlight", err)
	}
	if a.busySnapshot() {
		t.Fatal("a late report must not re-claim the fence")
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times after a late report, want 1", n)
	}
}

// --- post-acknowledgement backstop ------------------------------------------

// handOffForTest drives the flow to "the launcher has the directive", which is
// where every acknowledgement-phase test starts.
func handOffForTest(t *testing.T, a *Service, rec *eventRecorder) {
	t.Helper()
	stageForTest(t, a, rec)
	from := rec.mark()
	if err := a.RestartToUpdate(nil); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rec.awaitAfter(t, selfupdate.ChannelInstall, from, 5*time.Second)
}

func TestWSLInstallBackstopUnwindsAfterSilentLauncher(t *testing.T) {
	// The gap this closes: the launcher acknowledges, then hits an install
	// error AND its "failed" report never lands (the bridge died in exactly
	// that window). It stays alive on the old version; without the backstop
	// this backend would hold a.updater.busy and the marker forever — no retry
	// short of restarting the app, plus a spurious "didn't apply" next boot.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", wslTestDeadlines{ack: time.Hour, backstop: 20 * time.Millisecond})
	stageForTest(t, a, rec)
	var abandoned atomic.Int32
	if err := a.RestartToUpdate(func() { abandoned.Add(1) }); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rec.await(t, selfupdate.ChannelInstall, 5*time.Second)
	if n := abandoned.Load(); n != 0 {
		t.Fatalf("onAbandoned ran %d times during a live handoff", n)
	}

	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(proceeding): %v", err)
	}
	// ... and then silence.

	info, ok := rec.await(t, "updater:error", 5*time.Second).(updater.ErrorInfo)
	if !ok {
		t.Fatal("updater:error has the wrong payload type")
	}
	if !strings.Contains(info.Message, "went silent") || !strings.Contains(info.Message, "0.0.1") {
		t.Fatalf("backstop message = %q, want it to name the silence and the version still running", info.Message)
	}
	if info.Stage != updater.StageInstall {
		t.Fatalf("error stage = %q, want %q", info.Stage, updater.StageInstall)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("marker = %+v, want cleared — nothing is going to swap", m)
	}
	if a.busySnapshot() {
		t.Fatal("the backstop must release the fence so the user can retry")
	}
	a.updater.mu.Lock()
	inflight, acked, timer := a.updater.install, a.updater.installAcked, a.updater.installTimer
	a.updater.mu.Unlock()
	if inflight != nil || acked || timer != nil {
		t.Fatalf("backstop must return the install state to rest: install=%v acked=%v timer=%v", inflight, acked, timer)
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times, want 1", n)
	}

	// The launcher's report finally gets through after the backstop already
	// gave up. Nothing is in flight, so it is refused idempotently: no second
	// error event, and no state to corrupt.
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.8", "late news"); !errors.Is(err, ErrNoInstallInFlight) {
		t.Fatalf("late failed report = %v, want ErrNoInstallInFlight", err)
	}
	if n := countEvents(rec, "updater:error"); n != 1 {
		t.Fatalf("updater:error count = %d, want exactly 1", n)
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times after a late report, want 1", n)
	}
	if a.busySnapshot() {
		t.Fatal("a late report must not re-claim the fence")
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("marker = %+v, want still cleared", m)
	}
}

func TestWSLInstallFailedReportAfterAckCancelsBackstop(t *testing.T) {
	// The ordinary way the acknowledged phase ends without a swap: the launcher
	// accepted the directive, then failed, and said so. That report must unwind
	// immediately AND disarm the backstop, or the backstop would later fire
	// against a settled install.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", wslTestDeadlines{ack: time.Hour, backstop: 50 * time.Millisecond})
	stageForTest(t, a, rec)
	var abandoned atomic.Int32
	if err := a.RestartToUpdate(func() { abandoned.Add(1) }); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rec.await(t, selfupdate.ChannelInstall, 5*time.Second)
	if n := abandoned.Load(); n != 0 {
		t.Fatalf("onAbandoned ran %d times during a live handoff", n)
	}

	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(proceeding): %v", err)
	}
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.8", "swap helper refused"); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(failed) after ack: %v", err)
	}

	info := rec.await(t, "updater:error", 5*time.Second).(updater.ErrorInfo)
	if info.Message != "swap helper refused" {
		t.Fatalf("error message = %q, want the launcher's own reason", info.Message)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("marker = %+v, want cleared", m)
	}
	if a.busySnapshot() {
		t.Fatal("a failure after the acknowledgement must release the fence")
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times, want 1", n)
	}
	// Well past the backstop: it was disarmed, so no second unwind and no
	// second event. A real-clock negative window: the backstop is a
	// time.AfterFunc that only a passing clock can show never fires.
	time.Sleep(150 * time.Millisecond)
	if n := countEvents(rec, "updater:error"); n != 1 {
		t.Fatalf("updater:error count = %d, want exactly 1 (the backstop must have been disarmed)", n)
	}
	// A late report finds nothing in flight and runs nothing.
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.8", "late"); !errors.Is(err, ErrNoInstallInFlight) {
		t.Fatalf("late report = %v, want ErrNoInstallInFlight", err)
	}
	if n := abandoned.Load(); n != 1 {
		t.Fatalf("onAbandoned ran %d times after the backstop window and a late report, want 1", n)
	}
}

func TestWSLInstallDuplicateProceedingDoesNotExtendTheBackstop(t *testing.T) {
	// A looping or chatty launcher must not be able to push the deadline out
	// forever — that would restore the very deadlock the backstop exists to
	// prevent. The duplicate is accepted (idempotent) but re-arms nothing.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, _ := newWSLTestApp(t, srv, "0.0.1", wslTestDeadlines{ack: time.Hour, backstop: 150 * time.Millisecond})
	handOffForTest(t, a, rec)

	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("first proceeding: %v", err)
	}
	a.updater.mu.Lock()
	first := a.updater.installTimer
	a.updater.mu.Unlock()

	// The timer's identity, not elapsed time, shows whether a duplicate
	// re-armed the deadline.
	for i := 0; i < 3; i++ {
		if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
			t.Fatalf("duplicate proceeding %d: %v", i, err)
		}
	}
	a.updater.mu.Lock()
	still := a.updater.installTimer
	a.updater.mu.Unlock()
	if still != first {
		t.Fatal("a duplicate acknowledgement re-armed the deadline; a chatty launcher could hold the fence forever")
	}

	// The original deadline still lands on schedule.
	rec.await(t, "updater:error", 5*time.Second)
	if a.busySnapshot() {
		t.Fatal("the backstop must still have released the fence")
	}
}

func TestWSLInstallResequencesAfterBackstop(t *testing.T) {
	// End to end for the recovery the backstop exists to enable: hand off,
	// acknowledge, go silent, get unwound — then download and hand off again,
	// with no interference from the dead generation's state or timer.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", wslTestDeadlines{ack: time.Hour, backstop: 20 * time.Millisecond})
	handOffForTest(t, a, rec)
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(proceeding): %v", err)
	}
	rec.await(t, "updater:error", 5*time.Second)

	a.updater.mu.Lock()
	deadGen := a.updater.installGen
	a.updater.mu.Unlock()

	// A fresh cycle: re-check, re-download (which sweeps and re-stages), and
	// hand off again. Give this one an unreachable backstop so the assertions
	// below describe the new sequence, not another expiry.
	mode.backstopTimeout = time.Hour
	stageForTest(t, a, rec)
	from := rec.mark()
	if err := a.RestartToUpdate(nil); err != nil {
		t.Fatalf("second RestartToUpdate: %v", err)
	}
	rec.awaitAfter(t, selfupdate.ChannelInstall, from, 5*time.Second)

	a.updater.mu.Lock()
	gen, inflight, acked := a.updater.installGen, a.updater.install, a.updater.installAcked
	a.updater.mu.Unlock()
	if gen == deadGen {
		t.Fatalf("install generation = %d, want a fresh one past the abandoned %d", gen, deadGen)
	}
	if inflight == nil || acked {
		t.Fatalf("a fresh handoff must start unacknowledged and in flight: install=%v acked=%v", inflight, acked)
	}
	if !a.busySnapshot() {
		t.Fatal("the second handoff must hold the fence again")
	}
	if m := readMarker(t, mode.markerDir); m == nil || m.ExpectedVersion != "0.0.8" {
		t.Fatalf("marker = %+v, want a freshly written 0.0.8", m)
	}

	// And the new sequence settles on its own terms: exactly one error event
	// from the whole test (the abandoned first attempt), none from the second.
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("second proceeding: %v", err)
	}
	if n := countEvents(rec, "updater:error"); n != 1 {
		t.Fatalf("updater:error count = %d, want exactly 1 (only the abandoned first attempt)", n)
	}
	if readMarker(t, mode.markerDir) == nil {
		t.Fatal("the second acknowledgement must leave its marker for the next boot")
	}
}

func TestWSLInstallStaleAckDeadlineCannotUnwindAnAcknowledgedInstall(t *testing.T) {
	// The race: the ACK deadline fires just as the launcher's "proceeding"
	// report wins a.updater.mu. Stop can no longer help — the fired callback is
	// past stopping, merely parked on the lock — so the only thing keeping it
	// from unwinding the acknowledged install is its generation now being
	// stale (armWSLInstallDeadlineLocked bumps on every arm). Without that, it
	// would clear the marker and emit an error while the launcher continues
	// the swap it was just told to proceed with. Simulate the parked callback
	// by driving the deadline path with the pre-acknowledgement generation.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	handOffForTest(t, a, rec)

	a.updater.mu.Lock()
	ackGen := a.updater.installGen
	a.updater.mu.Unlock()

	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(proceeding): %v", err)
	}

	// The stale ACK callback finally gets the lock — it must stand down.
	a.failWSLInstall(ackGen, "the Windows launcher did not respond")

	rec.refute(t, "updater:error", 100*time.Millisecond)
	if m := readMarker(t, mode.markerDir); m == nil || m.ExpectedVersion != "0.0.8" {
		t.Fatalf("marker = %+v, want intact — the launcher is mid-swap and the next boot needs it", m)
	}
	if !a.busySnapshot() {
		t.Fatal("the fence must stay held for the acknowledged install")
	}
	a.updater.mu.Lock()
	inflight, acked, timer := a.updater.install, a.updater.installAcked, a.updater.installTimer
	a.updater.mu.Unlock()
	if inflight == nil || !acked || timer == nil {
		t.Fatalf("acknowledged install must stay in flight under its backstop: install=%v acked=%v timer=%v",
			inflight, acked, timer)
	}
}

func TestWSLInstallUnwindDropsTheMarkerBeforeTheFenceLifts(t *testing.T) {
	// The defect shape this pins against: an unwind that releases a.updater.busy
	// under the lock but clears the marker after the unlock leaves a window
	// where a waiting RestartToUpdate claims the fence and writes a FRESH
	// marker — which the old unwind's deferred cleanup then deletes, making a
	// silent failure of the new swap undetectable on the next boot. So the
	// invariant is positional: by the time abandonWSLInstallLocked returns,
	// with a.updater.mu still held and the fence just lifted, the marker must
	// already be gone.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	handOffForTest(t, a, rec)

	a.updater.mu.Lock()
	_, _, acted := a.abandonWSLInstallLocked(a.updater.installGen)
	marker, err := selfupdate.LoadMarker(mode.markerDir)
	a.updater.mu.Unlock()
	if !acted {
		t.Fatal("abandonWSLInstallLocked must act on the install in flight")
	}
	if err != nil {
		t.Fatalf("load marker: %v", err)
	}
	if marker != nil {
		t.Fatalf("marker = %+v, want already cleared inside the locked unwind", marker)
	}
}

func TestWSLInstallDeadlineStandsDownDuringShutdown(t *testing.T) {
	// The backstop's subject is a process that is supposed to be dying, so it
	// will routinely still be armed while the launcher's quit unwinds. Firing
	// there would delete the marker the next boot needs to judge the swap and
	// emit a terminal error into a bus being torn down.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", wslTestDeadlines{ack: time.Hour, backstop: 20 * time.Millisecond})
	var shuttingDown atomic.Bool
	a.deps.IsShuttingDown = shuttingDown.Load
	handOffForTest(t, a, rec)
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); err != nil {
		t.Fatalf("ReportUpdateInstallStatus(proceeding): %v", err)
	}
	shuttingDown.Store(true)

	rec.refute(t, "updater:error", 200*time.Millisecond)
	if m := readMarker(t, mode.markerDir); m == nil || m.ExpectedVersion != "0.0.8" {
		t.Fatalf("marker = %+v, want it left intact for the next boot", m)
	}
}

// stageForTest drives check + download so a test can start from "an artifact is
// staged and waiting for the restart".
func stageForTest(t *testing.T, a *Service, rec *eventRecorder) {
	t.Helper()
	// Cursor first: a test running a second cycle must not be satisfied by the
	// first cycle's readiness and charge ahead while this download still holds
	// the fence.
	from := rec.mark()
	if _, err := a.CheckForUpdate(); err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if err := a.DownloadUpdate(""); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	rec.awaitAfter(t, "updater:ready", from, 20*time.Second)
}

// --- ReportUpdateInstallStatus edge orders ----------------------------------

func TestReportUpdateInstallStatusRejectsUnknownStage(t *testing.T) {
	a := &Service{updater: appUpdaterState{wsl: &wslUpdateMode{markerDir: t.TempDir(), stagingDir: t.TempDir()}}}
	if err := a.ReportUpdateInstallStatus("installed", "0.0.8", ""); !errors.Is(err, ErrInvalidInstallStatus) {
		t.Fatalf("unknown stage = %v, want ErrInvalidInstallStatus", err)
	}
}

func TestReportUpdateInstallStatusUnsupportedOffWSL(t *testing.T) {
	a := &Service{} // desktop / test build: no WSL mode
	if err := a.ReportUpdateInstallStatus(selfupdate.StatusProceeding, "0.0.8", ""); !errors.Is(err, ErrUpdatesUnsupported) {
		t.Fatalf("off-WSL report = %v, want ErrUpdatesUnsupported", err)
	}
}

func TestReportUpdateInstallStatusBeforeAnyRestart(t *testing.T) {
	// A launcher that reports without ever having received a directive (a
	// replayed frame, a confused build) must not be able to invent state.
	a := &Service{updater: appUpdaterState{wsl: &wslUpdateMode{markerDir: t.TempDir(), stagingDir: t.TempDir()}}}
	for _, stage := range []string{selfupdate.StatusProceeding, selfupdate.StatusFailed} {
		if err := a.ReportUpdateInstallStatus(stage, "0.0.8", "x"); !errors.Is(err, ErrNoInstallInFlight) {
			t.Fatalf("%s before any restart = %v, want ErrNoInstallInFlight", stage, err)
		}
	}
	if a.busySnapshot() {
		t.Fatal("a report with no install in flight must not touch the fence")
	}
}

func TestReportUpdateInstallStatusRejectsStaleVersion(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	stageForTest(t, a, rec)
	if err := a.RestartToUpdate(nil); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rec.await(t, selfupdate.ChannelInstall, 5*time.Second)

	err := a.ReportUpdateInstallStatus(selfupdate.StatusFailed, "0.0.7", "stale")
	if !errors.Is(err, ErrInstallVersionMismatch) {
		t.Fatalf("stale-version report = %v, want ErrInstallVersionMismatch", err)
	}
	// Nothing moved: the real install is still in flight.
	if !a.busySnapshot() {
		t.Fatal("a stale report must not release the fence")
	}
	if readMarker(t, mode.markerDir) == nil {
		t.Fatal("a stale report must not clear the marker")
	}
	rec.refute(t, "updater:error", 50*time.Millisecond)
}

func countEvents(rec *eventRecorder, channel string) int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	n := 0
	for _, ev := range rec.events {
		if ev.channel == channel {
			n++
		}
	}
	return n
}

// --- restart guards ---------------------------------------------------------

func TestRestartToUpdateWSLRequiresStagedArtifact(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, _, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	if err := a.RestartToUpdate(nil); !errors.Is(err, ErrUpdateNotReady) {
		t.Fatalf("RestartToUpdate with nothing staged = %v, want ErrUpdateNotReady", err)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("a refused restart must write no marker, got %+v", m)
	}
}

func TestRestartToUpdateWSLRejectedWhileBusy(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, _ := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	stageForTest(t, a, rec)

	a.updater.mu.Lock()
	a.updater.busy = true
	a.updater.mu.Unlock()
	if err := a.RestartToUpdate(nil); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("RestartToUpdate while busy = %v, want ErrUpdateBusy", err)
	}
}

// --- release-identity stash sequences ---------------------------------------

func TestUpdaterPendingStashSequences(t *testing.T) {
	srv := newMockGitHub(t, []relSpec{
		{tag: "v0.0.8", name: "Latest", withPlatform: true, withWSL: true, withChecksum: true},
		{tag: "v0.0.6", name: "Older", withPlatform: true, withWSL: true, withChecksum: true},
	}, sumsForWSL)

	t.Run("check stashes the resolved identity", func(t *testing.T) {
		a, _, _ := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
		if _, err := a.CheckForUpdate(); err != nil {
			t.Fatalf("CheckForUpdate: %v", err)
		}
		if a.updater.pending == nil || a.updater.pending.Version != "0.0.8" {
			t.Fatalf("stash = %+v, want 0.0.8", a.updater.pending)
		}
		if a.updater.pending.Artifact.Filename != wslAssetName {
			t.Fatalf("stashed artifact = %q, want the wsl asset", a.updater.pending.Artifact.Filename)
		}
	})

	t.Run("up-to-date clears the stash", func(t *testing.T) {
		// Running the newest release: Check returns nil, so there is nothing a
		// download could install and the stash must not describe one.
		a, _, _ := newWSLTestApp(t, srv, "0.0.8", noDeadlines)
		if _, err := a.CheckForUpdate(); err != nil {
			t.Fatalf("CheckForUpdate: %v", err)
		}
		if a.updater.pending != nil {
			t.Fatalf("stash = %+v, want nil when up to date", a.updater.pending)
		}
	})

	t.Run("by-tag download restashes the resolved tag", func(t *testing.T) {
		a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
		if err := a.DownloadUpdate("v0.0.6"); err != nil {
			t.Fatalf("DownloadUpdate(v0.0.6): %v", err)
		}
		rec.await(t, "updater:ready", 20*time.Second)
		a.updater.mu.Lock()
		pending, staged := a.updater.pending, a.updater.staged
		a.updater.mu.Unlock()
		if pending == nil || pending.Version != "0.0.6" {
			t.Fatalf("stash after by-tag download = %+v, want 0.0.6", pending)
		}
		if staged == nil || staged.Version != "0.0.6" {
			t.Fatalf("staged = %+v, want the rolled-back 0.0.6", staged)
		}
		if _, err := os.Stat(filepath.Join(mode.stagingDir, wslAssetName)); err != nil {
			t.Fatalf("stat staged rollback artifact: %v", err)
		}
	})

	t.Run("re-check after ready leaves the staged identity alone", func(t *testing.T) {
		// A second --connect client can check while an update sits staged. That
		// re-check retargets the provider and rewrites the pending stash — it
		// must not touch what was already copied to the Windows side, or the
		// restart would hand the launcher a directive for a different release
		// than the file on disk.
		a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
		if err := a.DownloadUpdate("v0.0.6"); err != nil {
			t.Fatalf("DownloadUpdate(v0.0.6): %v", err)
		}
		rec.await(t, "updater:ready", 20*time.Second)

		avail, err := a.CheckForUpdate()
		if err != nil {
			t.Fatalf("CheckForUpdate after ready: %v", err)
		}
		if avail.LatestVersion != "0.0.8" {
			t.Fatalf("re-check LatestVersion = %q, want 0.0.8", avail.LatestVersion)
		}
		a.updater.mu.Lock()
		pending, staged := a.updater.pending, a.updater.staged
		a.updater.mu.Unlock()
		if pending == nil || pending.Version != "0.0.8" {
			t.Fatalf("stash after re-check = %+v, want the newly resolved 0.0.8", pending)
		}
		if staged == nil || staged.Version != "0.0.6" {
			t.Fatalf("staged = %+v, want the untouched 0.0.6", staged)
		}

		if err := a.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		directive := rec.await(t, selfupdate.ChannelInstall, 5*time.Second).(selfupdate.InstallDirective)
		if directive.Version != "0.0.6" {
			t.Fatalf("directive version = %q, want the staged 0.0.6", directive.Version)
		}
		if m := readMarker(t, mode.markerDir); m == nil || m.ExpectedVersion != "0.0.6" {
			t.Fatalf("marker = %+v, want expected 0.0.6", m)
		}
	})
}

// --- staging failures -------------------------------------------------------

func TestStageWSLUpdateDigestMismatchEmitsError(t *testing.T) {
	// StageCopy re-verifies what it writes to the Windows side. Feed it an
	// identity whose digest does not describe the downloaded bytes and the
	// staging must fail closed: no file at the destination, no staged state,
	// and a terminal event so the UI does not hang at "installing".
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	stageForTest(t, a, rec)
	if err := selfupdate.SweepStagingDir(mode.stagingDir); err != nil {
		t.Fatalf("clear staging dir: %v", err)
	}

	wrong, err := hex.DecodeString(testValidDigestHex)
	if err != nil {
		t.Fatalf("decode fixture digest: %v", err)
	}
	// stageWSLUpdate hands its terminal event back rather than emitting it, so
	// the download goroutine can drop the busy fence first; drive that here.
	a.stageWSLUpdate(context.Background(), a.updater.attemptGen, &updater.Release{
		Version:      "0.0.8",
		Artifact:     updater.Artifact{Filename: wslAssetName},
		Verification: &updater.Verification{DigestAlgo: "sha256", Digest: wrong},
	})()

	info := rec.await(t, "updater:error", 5*time.Second).(updater.ErrorInfo)
	if info.Stage != updater.StageInstall {
		t.Fatalf("error stage = %q, want %q", info.Stage, updater.StageInstall)
	}
	if _, err := os.Stat(filepath.Join(mode.stagingDir, wslAssetName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a digest mismatch must leave nothing at the destination (stat err = %v)", err)
	}
	a.updater.mu.Lock()
	staged := a.updater.staged
	a.updater.mu.Unlock()
	if staged != nil {
		t.Fatalf("staged = %+v, want nil after a failed copy", staged)
	}
	// The restart must now refuse rather than hand the launcher a directive for
	// a file that is not there.
	if err := a.RestartToUpdate(nil); !errors.Is(err, ErrUpdateNotReady) {
		t.Fatalf("RestartToUpdate after a failed stage = %v, want ErrUpdateNotReady", err)
	}
}

func TestStageWSLUpdateWithoutIdentityFailsClosed(t *testing.T) {
	// The download succeeded but no release identity came with it (a stash that
	// went stale, or a caller that skipped the check). Nothing may be staged:
	// the digest is the only integrity gate on the /mnt/c hop.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, rec, mode := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	a.stageWSLUpdate(context.Background(), a.updater.attemptGen, nil)()

	info := rec.await(t, "updater:error", 5*time.Second).(updater.ErrorInfo)
	if info.Stage != updater.StageInstall {
		t.Fatalf("error stage = %q, want %q", info.Stage, updater.StageInstall)
	}
	if entries, err := os.ReadDir(mode.stagingDir); err == nil && len(entries) > 0 {
		t.Fatalf("staging dir holds %d entries, want none", len(entries))
	}
}

// --- boot reconciliation ----------------------------------------------------

func newReconcileFixture(t *testing.T) (*Service, *wslUpdateMode) {
	t.Helper()
	mode := &wslUpdateMode{
		markerDir:  t.TempDir(),
		stagingDir: filepath.Join(t.TempDir(), selfupdate.StagingDirName),
	}
	return &Service{updater: appUpdaterState{wsl: mode}}, mode
}

// seedStagedArtifact drops a file in the staging dir so the sweep half of the
// boot check has something to prove it cleared.
func seedStagedArtifact(t *testing.T, mode *wslUpdateMode) string {
	t.Helper()
	if err := os.MkdirAll(mode.stagingDir, 0o755); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	path := filepath.Join(mode.stagingDir, wslAssetName)
	mockexec.WriteFile(t, path, wslAssetBytes, 0o755)
	return path
}

func TestReconcileWSLUpdateMarkerAbsent(t *testing.T) {
	a, mode := newReconcileFixture(t)
	staged := seedStagedArtifact(t, mode)

	reconcileWSLUpdateMarker(a, "0.0.10", mode)

	if a.updater.applyFailure != "" {
		t.Fatalf("notice = %q, want empty on an ordinary boot", a.updater.applyFailure)
	}
	// No marker means no install was ever handed over, so the boot check has no
	// business deleting anything a download in this session might be mid-stage.
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("an ordinary boot must not sweep the staging dir: %v", err)
	}
}

func TestReconcileWSLUpdateMarkerMatchClearsAndSweeps(t *testing.T) {
	a, mode := newReconcileFixture(t)
	staged := seedStagedArtifact(t, mode)
	if err := selfupdate.SaveMarker(mode.markerDir, selfupdate.Marker{
		ExpectedVersion: "0.0.10", PriorVersion: "0.0.9", StagedAt: time.Now(),
	}); err != nil {
		t.Fatalf("save marker: %v", err)
	}

	reconcileWSLUpdateMarker(a, "0.0.10", mode)

	if a.updater.applyFailure != "" {
		t.Fatalf("notice = %q, want empty when the swap worked", a.updater.applyFailure)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("marker = %+v, want cleared once its question is answered", m)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an applied update must sweep the staged artifact (stat err = %v)", err)
	}
}

func TestReconcileWSLUpdateMarkerMismatchRecordsNotice(t *testing.T) {
	a, mode := newReconcileFixture(t)
	staged := seedStagedArtifact(t, mode)
	if err := selfupdate.SaveMarker(mode.markerDir, selfupdate.Marker{
		ExpectedVersion: "0.0.11", PriorVersion: "0.0.10", StagedAt: time.Now(),
	}); err != nil {
		t.Fatalf("save marker: %v", err)
	}

	reconcileWSLUpdateMarker(a, "0.0.10", mode)

	want := "Update to 0.0.11 didn't apply — still running 0.0.10."
	if a.updater.applyFailure != want {
		t.Fatalf("notice = %q, want %q", a.updater.applyFailure, want)
	}
	if m := readMarker(t, mode.markerDir); m != nil {
		t.Fatalf("marker = %+v, want cleared so the next boot does not re-accuse", m)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed apply must still sweep the dead artifact (stat err = %v)", err)
	}
}

// TestReconcileWSLUpdateMarkerNamesTheLauncherReason: the notice quotes
// the reason the launcher passed for the update the marker expected, and
// only for that update.
func TestReconcileWSLUpdateMarkerNamesTheLauncherReason(t *testing.T) {
	const reason = "the trial stopped reporting progress during migrate."
	generic := "Update to 0.0.11 didn't apply — still running 0.0.10."
	for _, tc := range []struct {
		name    string
		failure LauncherFailure
		want    string
	}{
		{"rolled back", LauncherFailure{To: "0.0.11", Reason: reason},
			"Update to 0.0.11 didn't apply: the trial stopped reporting progress during migrate. Still running 0.0.10."},
		{"failed", LauncherFailure{To: "0.0.11", Reason: "the new launcher could not be started"},
			"Update to 0.0.11 didn't apply: the new launcher could not be started. Still running 0.0.10."},
		{"another target", LauncherFailure{To: "0.0.12", Reason: reason}, generic},
		{"no reason", LauncherFailure{To: "0.0.11"}, generic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, mode := newReconcileFixture(t)
			mode.launcherFailure = tc.failure
			if err := selfupdate.SaveMarker(mode.markerDir, selfupdate.Marker{
				ExpectedVersion: "0.0.11", PriorVersion: "0.0.10", StagedAt: time.Now(),
			}); err != nil {
				t.Fatalf("save marker: %v", err)
			}

			reconcileWSLUpdateMarker(a, "0.0.10", mode)

			if a.updater.applyFailure != tc.want {
				t.Fatalf("notice = %q, want %q", a.updater.applyFailure, tc.want)
			}
		})
	}
}

func TestReconcileWSLUpdateMarkerCorruptIsLoudAndSelfHealing(t *testing.T) {
	// An undecodable marker means an install WAS attempted and we cannot tell
	// which. Report the uncertainty rather than swallow it, and clear the file
	// so it does not repeat forever.
	a, mode := newReconcileFixture(t)
	staged := seedStagedArtifact(t, mode)
	if err := os.WriteFile(selfupdate.MarkerPath(mode.markerDir), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt marker: %v", err)
	}

	reconcileWSLUpdateMarker(a, "0.0.10", mode)

	if !strings.Contains(a.updater.applyFailure, "unreadable") {
		t.Fatalf("notice = %q, want it to name the unreadable record", a.updater.applyFailure)
	}
	if _, err := os.Stat(selfupdate.MarkerPath(mode.markerDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a corrupt marker must be cleared (stat err = %v)", err)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a corrupt marker must still sweep the staging dir (stat err = %v)", err)
	}
}

func TestInitWSLUpdaterSurfacesApplyFailureThroughCheck(t *testing.T) {
	// End to end for the notice: a marker the running version does not match
	// must reach the frontend through CheckForUpdate, and survive re-checks —
	// re-checking is not evidence that the install worked.
	appData := t.TempDir()
	markerDir := t.TempDir()
	if err := selfupdate.SaveMarker(markerDir, selfupdate.Marker{
		ExpectedVersion: "0.0.11", PriorVersion: "0.0.10", StagedAt: time.Now(),
	}); err != nil {
		t.Fatalf("save marker: %v", err)
	}

	a := New("0.0.10", Deps{})
	if err := a.ConfigureWSL(WSLConfig{
		CurrentVersion: "0.0.10",
		Arch:           "amd64",
		StagingRoot:    appData,
		MarkerDir:      markerDir,
		Provider:       wslTestProvider(t),
	}); err != nil {
		t.Fatalf("ConfigureWSL: %v", err)
	}
	if a.updater.handle == nil {
		t.Fatal("expected a configured updater")
	}

	// Take the busy fence so CheckForUpdate answers from state alone. This test
	// is about the notice reaching the wire shape, and the busy path is the one
	// return that touches no network — the production updater here points at
	// the real api.github.com.
	a.updater.mu.Lock()
	a.updater.busy = true
	a.updater.mu.Unlock()

	avail, err := a.CheckForUpdate()
	if err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if avail.LastApplyFailure != "Update to 0.0.11 didn't apply — still running 0.0.10." {
		t.Fatalf("LastApplyFailure = %q, want the boot notice", avail.LastApplyFailure)
	}

	// A second check reports it again: the notice clears on the next boot whose
	// marker matches, never merely because the user pressed Check.
	again, err := a.CheckForUpdate()
	if err != nil {
		t.Fatalf("second CheckForUpdate: %v", err)
	}
	if again.LastApplyFailure != avail.LastApplyFailure {
		t.Fatalf("LastApplyFailure = %q on re-check, want it unchanged", again.LastApplyFailure)
	}
}

func TestConfigureWSLNamesTheLauncherReason(t *testing.T) {
	appData := t.TempDir()
	markerDir := t.TempDir()
	if err := selfupdate.SaveMarker(markerDir, selfupdate.Marker{
		ExpectedVersion: "0.0.11", PriorVersion: "0.0.10", StagedAt: time.Now(),
	}); err != nil {
		t.Fatalf("save marker: %v", err)
	}

	a := New("0.0.10", Deps{})
	if err := a.ConfigureWSL(WSLConfig{
		CurrentVersion:  "0.0.10",
		Arch:            "amd64",
		StagingRoot:     appData,
		MarkerDir:       markerDir,
		LauncherFailure: LauncherFailure{To: "0.0.11", Reason: "the trial did not finish within 30m0s"},
		Provider:        wslTestProvider(t),
	}); err != nil {
		t.Fatalf("ConfigureWSL: %v", err)
	}
	want := "Update to 0.0.11 didn't apply: the trial did not finish within 30m0s. Still running 0.0.10."
	if got := a.ApplyFailure(); got != want {
		t.Fatalf("ApplyFailure = %q, want %q", got, want)
	}
}

// The install marker names the update this boot follows, which the boot
// times: applied when this boot runs its version, as after the direct
// swap, and not applied otherwise. A boot without a marker follows none.
func TestConfigureWSLNamesTheUpdateThisBootFollows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		expected string
		to       string
		applied  bool
	}{
		{"applied", "0.0.10", "0.0.10", true},
		{"did not apply", "0.0.11", "0.0.11", false},
		{"no marker", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markerDir := t.TempDir()
			if tc.expected != "" {
				if err := selfupdate.SaveMarker(markerDir, selfupdate.Marker{
					ExpectedVersion: tc.expected, PriorVersion: "0.0.9", StagedAt: time.Now(),
				}); err != nil {
					t.Fatalf("save marker: %v", err)
				}
			}
			a := New("0.0.10", Deps{})
			if to, applied := a.UpdateThisBootFollows(); to != "" || applied {
				t.Fatalf("before ConfigureWSL = %q, %t", to, applied)
			}
			if err := a.ConfigureWSL(WSLConfig{
				CurrentVersion: "0.0.10", Arch: "amd64", StagingRoot: t.TempDir(), MarkerDir: markerDir,
				Provider: wslTestProvider(t),
			}); err != nil {
				t.Fatalf("ConfigureWSL: %v", err)
			}
			if to, applied := a.UpdateThisBootFollows(); to != tc.to || applied != tc.applied {
				t.Fatalf("UpdateThisBootFollows = %q, %t; want %q, %t", to, applied, tc.to, tc.applied)
			}
		})
	}
	var none *Service
	if to, applied := none.UpdateThisBootFollows(); to != "" || applied {
		t.Fatalf("a nil service = %q, %t", to, applied)
	}
}

func TestCheckForUpdateSurfacesCheckFailureAsState(t *testing.T) {
	// An offline check must not eat the boot-detected apply-failure notice.
	// The failed release check comes back as CheckError on the result, not as
	// an RPC error, so the fields the backend knows without the network —
	// Supported, CurrentVersion, LastApplyFailure — still reach the panel.
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)
	a, _, _ := newWSLTestApp(t, srv, "0.0.1", noDeadlines)
	notice := "Update to 0.0.9 didn't apply — still running 0.0.1."
	a.setUpdateApplyFailure(notice)
	srv.Close() // every request now fails: the offline check

	avail, err := a.CheckForUpdate()
	if err != nil {
		t.Fatalf("CheckForUpdate = %v, want the failure carried as result state", err)
	}
	if !avail.Supported || avail.CurrentVersion != "0.0.1" {
		t.Fatalf("availability = %+v, want supported with the current version", avail)
	}
	if avail.CheckError == "" {
		t.Fatal("CheckError is empty, want the failed check reported")
	}
	if avail.Available || avail.LatestVersion != "" {
		t.Fatalf("availability = %+v, want no release fields from a failed check", avail)
	}
	if avail.LastApplyFailure != notice {
		t.Fatalf("LastApplyFailure = %q, want %q preserved through the failed check", avail.LastApplyFailure, notice)
	}
}

// --- host adapter -----------------------------------------------------------

func TestWSLUpdaterHostSuppressesFrameworkUpdateReady(t *testing.T) {
	// The framework fires EventUpdateReady when the artifact is staged inside
	// the DISTRO. On this path that is not ready — the launcher cannot see it
	// yet — so the host must swallow it and let stageWSLUpdate emit the real
	// one after the copy lands.
	a := New("dev", Deps{})
	rec := newEventRecorder(a)
	host := wslUpdaterHost{service: a}

	host.Emit(updater.EventUpdateReady, &updater.Release{Version: "0.0.8"})
	if n := countEvents(rec, "updater:ready"); n != 0 {
		t.Fatalf("updater:ready count = %d, want 0 (the framework's is premature here)", n)
	}

	host.Emit(updater.EventDownloadProgress, updater.Progress{Written: 5, Total: 10})
	got := rec.await(t, "updater:progress", time.Second)
	if p, ok := got.(updater.Progress); !ok || p.Written != 5 {
		t.Fatalf("progress payload = %#v, want it forwarded verbatim", got)
	}

	// Unbridged framework events are logged, not forwarded.
	host.Emit(updater.EventNoUpdate)
	if n := len(rec.channels()); n != 1 {
		t.Fatalf("emitted %d events (%v), want only the bridged progress one", n, rec.channels())
	}
}

func TestWSLUpdaterHostOnEventReturnsUsableRemover(t *testing.T) {
	// OnEvent is unreachable with Window=WindowNone and CheckInterval=0 (only
	// openSession calls it, only CheckAndInstall and the periodic loop call
	// that). It must still hand back a callable remover rather than nil so a
	// framework change cannot turn an unused path into a nil dereference.
	remove := wslUpdaterHost{service: New("dev", Deps{})}.OnEvent("anything", func(any) {})
	if remove == nil {
		t.Fatal("OnEvent returned a nil remover")
	}
	remove()
}

func TestWSLUpdaterHostOpenWindowIsNilSafe(t *testing.T) {
	if h := (wslUpdaterHost{service: New("dev", Deps{})}).OpenWindow(updater.WindowOptions{}); h != nil {
		t.Fatalf("OpenWindow = %v, want nil — there is no display server in the distro", h)
	}
}

// --- directive wire shape ---------------------------------------------------

func TestInstallDirectiveMarshalsForTheLauncher(t *testing.T) {
	// The launcher decodes this off the transport event ring, so the JSON keys
	// are contract. Guard the shape here rather than only in selfupdate's own
	// tests, since this is the side that produces it.
	raw, err := json.Marshal(selfupdate.InstallDirective{
		Filename: wslAssetName, Scope: "0123456789abcdef", SHA256: wslAssetDigestHex, Version: "0.0.8",
	})
	if err != nil {
		t.Fatalf("marshal directive: %v", err)
	}
	var back selfupdate.InstallDirective
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal directive: %v", err)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("round-tripped directive does not validate: %v", err)
	}
	for _, key := range []string{`"filename"`, `"scope"`, `"sha256"`, `"version"`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("directive JSON %s is missing %s", raw, key)
		}
	}
}

// wslTestProvider is the provider config of the ConfigureWSL tests above. A
// build without remote access configures only with a linked release project,
// so there they link the fake one. None of these tests reads a feed.
func wslTestProvider(t *testing.T) Config {
	t.Helper()
	if buildvariant.RemoteAccess {
		return Config{}
	}
	setGitLabProject(t, testGitLabProject)
	return Config{GitLab: newFakeGitLab(t).gitlab}
}

func TestWSLStageUpdateCancelledRemovesUnpublishedArtifactAndPreservesHandedOff(t *testing.T) {
	srv := newMockGitHub(t, wslReleases(), sumsForWSL)

	t.Run("cancelled staging leaves staging dir empty and does not publish ready", func(t *testing.T) {
		a, _, mode := newWSLTestApp(t, srv, "0.0.7", noDeadlines)

		if _, err := a.CheckForUpdate(); err != nil {
			t.Fatalf("CheckForUpdate: %v", err)
		}
		if err := a.updater.handle.DownloadAndInstall(context.Background()); err != nil {
			t.Fatalf("DownloadAndInstall: %v", err)
		}
		rel := a.updater.pending

		// Pre-cancelled context aborts before staging and discards framework temp dir.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if term := a.stageWSLUpdate(ctx, a.updater.attemptGen, rel); term != nil {
			t.Fatal("stageWSLUpdate with cancelled ctx returned a terminal emitter, want nil")
		}
		if entries, err := os.ReadDir(mode.stagingDir); err == nil && len(entries) != 0 {
			t.Fatalf("staging dir not empty after cancelled stageWSLUpdate: %v", entries)
		}
		if err := a.RestartReady(); !errors.Is(err, ErrUpdateNotReady) {
			t.Fatalf("RestartReady after cancelled stage = %v, want ErrUpdateNotReady", err)
		}
	})

	t.Run("shutdown after staging without launcher handoff sweeps Windows artifact", func(t *testing.T) {
		a, rec, mode := newWSLTestApp(t, srv, "0.0.7", noDeadlines)
		stageForTest(t, a, rec)

		stagedPath := filepath.Join(mode.stagingDir, wslAssetName)
		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("expected staged artifact before shutdown: %v", err)
		}

		// Quitting without handing off to the Windows launcher must sweep this
		// backend's scoped staging directory so no orphaned executable remains.
		a.Shutdown()
		if entries, err := os.ReadDir(mode.stagingDir); err == nil && len(entries) != 0 {
			t.Fatalf("staging dir after unhanded Shutdown = %v, want empty or removed", entries)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadDir(%s) after unhanded Shutdown = %v", mode.stagingDir, err)
		}
		if err := a.RestartReady(); !errors.Is(err, ErrUpdateNotReady) {
			t.Fatalf("RestartReady after unhanded Shutdown = %v, want ErrUpdateNotReady", err)
		}
	})

	t.Run("shutdown preserves staged artifact already handed off to launcher", func(t *testing.T) {
		a, rec, mode := newWSLTestApp(t, srv, "0.0.7", noDeadlines)
		stageForTest(t, a, rec)

		if err := a.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		a.Shutdown()

		stagedPath := filepath.Join(mode.stagingDir, wslAssetName)
		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("Shutdown removed WSL artifact already handed to launcher: %v", err)
		}
	})

	t.Run("sibling backends stage distinct releases, hand off independently, and reconcile/shutdown without interfering", func(t *testing.T) {
		payloadForTag := func(tag string) []byte {
			return []byte("distinct-wsl-launcher-payload-for-" + tag)
		}
		checksumForTag := func(tag string) string {
			sum := sha256.Sum256(payloadForTag(tag))
			return hex.EncodeToString(sum[:]) + "  " + wslAssetName + "\n"
		}
		distinctSrv := newMockGitHubWithWSLBytes(t, []relSpec{
			{tag: "v0.0.9", name: "Nine", withWSL: true, withChecksum: true},
			{tag: "v0.0.8", name: "Eight", withWSL: true, withChecksum: true},
		}, checksumForTag, payloadForTag)

		stagingRoot := t.TempDir()
		markerA := t.TempDir()
		markerB := t.TempDir()
		markerIdle := t.TempDir()

		a, recA, _ := newWSLTestAppInRoot(t, distinctSrv, "0.0.7", stagingRoot, markerA, noDeadlines)
		b, recB, modeB := newWSLTestAppInRoot(t, distinctSrv, "0.0.7", stagingRoot, markerB, noDeadlines)
		idle, _, _ := newWSLTestAppInRoot(t, distinctSrv, "0.0.7-dev", stagingRoot, markerIdle, noDeadlines)

		if err := a.DownloadUpdate("v0.0.8"); err != nil {
			t.Fatalf("a.DownloadUpdate(v0.0.8): %v", err)
		}
		recA.await(t, "updater:ready", 10*time.Second)

		if err := b.DownloadUpdate("v0.0.9"); err != nil {
			t.Fatalf("b.DownloadUpdate(v0.0.9): %v", err)
		}
		recB.await(t, "updater:ready", 10*time.Second)

		// Idle sibling shutdown must not disturb either staged release.
		idle.Shutdown()

		verifyDirectiveFile := func(label string, d selfupdate.InstallDirective, wantVersion string) string {
			t.Helper()
			if d.Version != wantVersion {
				t.Fatalf("%s directive version = %q, want %q", label, d.Version, wantVersion)
			}
			p, err := selfupdate.ResolveStagedPath(stagingRoot, d)
			if err != nil {
				t.Fatalf("%s ResolveStagedPath(%+v): %v", label, d, err)
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("%s read staged file %s: %v", label, p, err)
			}
			sum := sha256.Sum256(raw)
			if got := hex.EncodeToString(sum[:]); got != d.SHA256 {
				t.Fatalf("%s staged file %s digest = %s, want %s", label, p, got, d.SHA256)
			}
			return p
		}

		// Both backends must still pass RestartReady and emit directives pointing
		// to their own distinct verified artifacts.
		if err := a.RestartReady(); err != nil {
			t.Fatalf("a.RestartReady after b staged: %v", err)
		}
		if err := b.RestartReady(); err != nil {
			t.Fatalf("b.RestartReady: %v", err)
		}
		if err := a.RestartToUpdate(nil); err != nil {
			t.Fatalf("a.RestartToUpdate: %v", err)
		}
		dirA := recA.await(t, selfupdate.ChannelInstall, 5*time.Second).(selfupdate.InstallDirective)
		if err := b.RestartToUpdate(nil); err != nil {
			t.Fatalf("b.RestartToUpdate: %v", err)
		}
		dirB := recB.await(t, selfupdate.ChannelInstall, 5*time.Second).(selfupdate.InstallDirective)
		if dirA.Scope == "" || dirB.Scope == "" || dirA.Scope == dirB.Scope {
			t.Fatalf("directive scopes = (%q, %q), want distinct non-empty scopes", dirA.Scope, dirB.Scope)
		}
		if dirA.SHA256 == dirB.SHA256 {
			t.Fatalf("test fixture did not produce distinct digests: both %s", dirA.SHA256)
		}
		pathA := verifyDirectiveFile("backend A", dirA, "0.0.8")
		pathB := verifyDirectiveFile("backend B", dirB, "0.0.9")

		// Reconciling backend B's boot marker sweeps B's staging directory while
		// preserving backend A's staged file intact.
		reconcileWSLUpdateMarker(New("0.0.9", Deps{}), "0.0.9", modeB)
		if _, err := os.Stat(pathB); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backend B file %s after marker reconciliation: err=%v, want ErrNotExist", pathB, err)
		}
		verifyDirectiveFile("backend A after B marker reconciliation", dirA, "0.0.8")

		// Another backend C staging and shutting down without handoff cleans
		// only C's scope dir while keeping A's staged file intact.
		c, recC, modeC := newWSLTestAppInRoot(t, distinctSrv, "0.0.7", stagingRoot, t.TempDir(), noDeadlines)
		if err := c.DownloadUpdate("v0.0.9"); err != nil {
			t.Fatalf("c.DownloadUpdate(v0.0.9): %v", err)
		}
		recC.await(t, "updater:ready", 10*time.Second)
		c.Shutdown()
		if _, err := os.Stat(modeC.stagingDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backend C staging dir %s after unhanded Shutdown: err=%v, want ErrNotExist", modeC.stagingDir, err)
		}
		if _, err := os.Stat(pathA); err != nil {
			t.Fatalf("backend A file %s missing after C shutdown: %v", pathA, err)
		}
	})

	t.Run("download budget deadline expiry during WSL staging surfaces staged-file updater:error", func(t *testing.T) {
		var (
			mu          sync.Mutex
			expireClock func()
		)
		prevCtx := newDownloadContext
		newDownloadContext = func(parent context.Context) (context.Context, context.CancelFunc) {
			ctrl := newControllableDeadlineContext(parent)
			mu.Lock()
			expireClock = ctrl.expire
			mu.Unlock()
			return ctrl, ctrl.cancel
		}
		t.Cleanup(func() { newDownloadContext = prevCtx })

		a, rec, mode := newWSLTestAppWithHost(t, srv, "0.0.7", t.TempDir(), t.TempDir(), noDeadlines, func(base wslUpdaterHost) updater.Host {
			return wslReadyHookHost{
				wslUpdaterHost: base,
				onFrameworkReady: func() {
					// Fires at EventUpdateReady, AFTER Wails' final ctx.Err() check,
					// so DownloadAndInstall returns nil and DownloadUpdate enters
					// stageWSLUpdate(ctx, ...) with ctx.Err()==DeadlineExceeded while
					// dlCtx stays live.
					mu.Lock()
					fn := expireClock
					mu.Unlock()
					if fn != nil {
						fn()
					}
				},
			}
		})
		t.Cleanup(a.Shutdown)

		if _, err := a.CheckForUpdate(); err != nil {
			t.Fatalf("CheckForUpdate: %v", err)
		}
		if err := a.DownloadUpdate(""); err != nil {
			t.Fatalf("DownloadUpdate: %v", err)
		}
		raw := rec.await(t, "updater:error", 10*time.Second)
		info, ok := raw.(updater.ErrorInfo)
		if !ok || info.Stage != updater.StageInstall || info.Provider != selfupdate.ProviderName || !strings.Contains(info.Message, context.DeadlineExceeded.Error()) {
			t.Fatalf("updater:error = %#v, want StageInstall Provider=%q DeadlineExceeded", raw, selfupdate.ProviderName)
		}
		if got := a.Status().Phase; got != "error" {
			t.Fatalf("Status().Phase = %q, want \"error\"", got)
		}
		if entries, err := os.ReadDir(mode.stagingDir); err == nil && len(entries) != 0 {
			t.Fatalf("staging dir after deadline expiry = %v, want empty", entries)
		}
	})
}

type controllableDeadlineContext struct {
	parent context.Context
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
}

func newControllableDeadlineContext(parent context.Context) *controllableDeadlineContext {
	c := &controllableDeadlineContext{parent: parent, done: make(chan struct{})}
	go func() {
		select {
		case <-parent.Done():
			c.finish(parent.Err())
		case <-c.done:
		}
	}()
	return c
}

func (c *controllableDeadlineContext) finish(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *controllableDeadlineContext) expire() { c.finish(context.DeadlineExceeded) }
func (c *controllableDeadlineContext) cancel() { c.finish(context.Canceled) }

func (c *controllableDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *controllableDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *controllableDeadlineContext) Value(key any) any           { return c.parent.Value(key) }
func (c *controllableDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

type wslReadyHookHost struct {
	wslUpdaterHost
	onFrameworkReady func()
}

func (h wslReadyHookHost) Emit(name string, data ...any) bool {
	if name == updater.EventUpdateReady && h.onFrameworkReady != nil {
		h.onFrameworkReady()
	}
	return h.wslUpdaterHost.Emit(name, data...)
}
