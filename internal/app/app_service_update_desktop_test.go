package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/notify"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// The desktop's remote update surface (app_service_update_desktop.go) over
// the real in-app updater, a mock release feed and a fake trial handoff.

const (
	desktopFeedRepo     = "owner/repo"
	desktopFeedPlatform = "headless-linux"
	desktopFeedArch     = "amd64"
	desktopFeedAsset    = "agent-overflow-headless-linux-amd64"
	desktopFeedNotes    = "Faster restarts and fewer surprises."
)

var desktopFeedBytes = []byte("agent-overflow desktop update payload for the remote surface tests\n")

// desktopFeed serves one release, v0.8.1, newer than the rig's 0.8.0. Its
// artifact download waits on gate while gate is set, so a test can hold a
// download in flight.
type desktopFeed struct {
	srv  *httptest.Server
	fail atomic.Bool
	mu   sync.Mutex
	gate chan struct{}
	// downloading receives once per artifact request that reached the gate.
	downloading chan struct{}
}

func newDesktopFeed(t *testing.T) *desktopFeed {
	t.Helper()
	f := &desktopFeed{downloading: make(chan struct{}, 8)}
	digest := sha256.Sum256(desktopFeedBytes)
	sums := hex.EncodeToString(digest[:]) + "  " + desktopFeedAsset + "\n"
	release := func(base string) map[string]any {
		asset := func(name, path string) map[string]any {
			return map[string]any{
				"name": name, "content_type": "application/octet-stream", "size": 64,
				"url": base + path, "browser_download_url": base + "/browser" + path,
			}
		}
		return map[string]any{
			"tag_name": "v0.8.1", "name": "Next", "body": desktopFeedNotes,
			"published_at": "2026-12-01T00:00:00Z",
			"assets": []any{
				asset(desktopFeedAsset, "/api/assets/bin"),
				asset("SHASUMS256", "/api/assets/sums"),
			},
		}
	}
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode the feed's answer: %v", err)
		}
	}
	mux := http.NewServeMux()
	base := func(r *http.Request) string { return "http://" + r.Host }
	feedDown := func(w http.ResponseWriter) bool {
		if f.fail.Load() {
			http.Error(w, "the feed is down", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	mux.HandleFunc("/repos/"+desktopFeedRepo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		if !feedDown(w) {
			writeJSON(w, release(base(r)))
		}
	})
	mux.HandleFunc("/repos/"+desktopFeedRepo+"/releases/tags/", func(w http.ResponseWriter, r *http.Request) {
		if feedDown(w) {
			return
		}
		if strings.TrimPrefix(r.URL.Path, "/repos/"+desktopFeedRepo+"/releases/tags/") != "v0.8.1" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, release(base(r)))
	})
	mux.HandleFunc("/repos/"+desktopFeedRepo+"/releases", func(w http.ResponseWriter, r *http.Request) {
		if !feedDown(w) {
			writeJSON(w, []any{release(base(r))})
		}
	})
	mux.HandleFunc("/api/assets/sums", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(sums)); err != nil {
			t.Errorf("write the checksums: %v", err)
		}
	})
	mux.HandleFunc("/api/assets/bin", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		gate := f.gate
		f.mu.Unlock()
		if gate != nil {
			f.downloading <- struct{}{}
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if _, err := w.Write(desktopFeedBytes); err != nil {
			t.Errorf("write the artifact: %v", err)
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// hold makes artifact downloads wait until the returned release runs.
func (f *desktopFeed) hold() (release func()) {
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			f.gate = nil
			f.mu.Unlock()
			close(gate)
		})
	}
}

func (f *desktopFeed) awaitDownload(t *testing.T) {
	t.Helper()
	select {
	case <-f.downloading:
	case <-time.After(10 * time.Second):
		t.Fatal("the artifact download never reached the feed")
	}
}

// desktopTrialFake is the desktop's trial handoff: it takes every target and
// records each one it is handed.
type desktopTrialFake struct {
	mu       sync.Mutex
	handoffs []string
	to       string
}

func (f *desktopTrialFake) Check(context.Context, string, string) (bool, error) { return true, nil }

func (f *desktopTrialFake) HandOff(_ context.Context, _ string, version string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handoffs = append(f.handoffs, version)
	f.to = version
	return nil
}

func (f *desktopTrialFake) RestartingTo() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.to
}

func (f *desktopTrialFake) handedOff() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.handoffs...)
}

// desktopFrameworkHost forwards the framework's events to the service, as
// the desktop's Wails adapter does.
type desktopFrameworkHost struct{ service *appupdate.Service }

func (h desktopFrameworkHost) Emit(name string, data ...any) bool {
	var payload any
	if len(data) > 0 {
		payload = data[0]
	}
	h.service.ForwardFrameworkEvent(name, payload)
	return true
}

func (desktopFrameworkHost) OnEvent(string, func(any)) func() { return func() {} }

func (desktopFrameworkHost) OpenWindow(updater.WindowOptions) updater.WindowHandle { return nil }

func (desktopFrameworkHost) Quit() {}

type desktopUpdateRig struct {
	t     *testing.T
	app   *App
	feed  *desktopFeed
	trial *desktopTrialFake
	quits atomic.Int32

	mu       sync.Mutex
	statuses []ServiceUpdateStatus
	events   []string
	outcomes []ServiceUpdateOutcome
}

// newDesktopUpdateRig is a desktop App at 0.8.0 whose in-app updater reads
// the mock feed and hands a ready update to the fake trial.
func newDesktopUpdateRig(t *testing.T) *desktopUpdateRig {
	t.Helper()
	rig := &desktopUpdateRig{t: t, feed: newDesktopFeed(t), trial: &desktopTrialFake{}}
	app := &App{version: "0.8.0"}
	app.updater = appupdate.New("0.8.0", appupdate.Deps{
		Context:        app.lifeCtx,
		IsShuttingDown: app.shuttingDown.Load,
		Emit:           app.emitUpdaterEvent,
		// The handoff arms the force-exit watchdog; it must not end the test.
		Exit:                 func(int) {},
		RestartWatchdogDelay: time.Hour,
	})
	up := updater.New(desktopFrameworkHost{service: app.updater})
	t.Cleanup(func() { _ = up.DiscardStaging() })
	if err := app.updater.Configure(up, appupdate.Config{
		CurrentVersion: "0.8.0", Platform: desktopFeedPlatform, Arch: desktopFeedArch,
		Repository: desktopFeedRepo, ChecksumAsset: "SHASUMS256",
		BaseURL: rig.feed.srv.URL, HTTPClient: rig.feed.srv.Client(),
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := app.updater.ConfigureDesktopTrial(rig.trial, func() { rig.quits.Add(1) }); err != nil {
		t.Fatalf("ConfigureDesktopTrial: %v", err)
	}
	app.setTestEmitHook(func(name string, data any) {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		rig.events = append(rig.events, name)
		switch eventchan.Channel(name) {
		case eventchan.ServiceUpdateStatus:
			status, ok := data.(ServiceUpdateStatus)
			if !ok {
				t.Errorf("service:update-status carried %T", data)
				return
			}
			rig.statuses = append(rig.statuses, status)
		case eventchan.ServiceUpdateOutcome:
			outcome, ok := data.(ServiceUpdateOutcome)
			if !ok {
				t.Errorf("service:update-outcome carried %T", data)
				return
			}
			rig.outcomes = append(rig.outcomes, outcome)
		}
	})
	rig.app = app
	t.Cleanup(func() {
		app.stopRestartUpdate()
		app.updater.Shutdown()
	})
	return rig
}

func (r *desktopUpdateRig) frames() []ServiceUpdateStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ServiceUpdateStatus(nil), r.statuses...)
}

func (r *desktopUpdateRig) emitted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// awaitPhase waits for a published frame and a status read in phase.
func (r *desktopUpdateRig) awaitPhase(phase string) ServiceUpdateStatus {
	r.t.Helper()
	var status ServiceUpdateStatus
	waitForCondition(r.t, "the status phase "+phase, func() bool {
		frames := r.frames()
		if len(frames) == 0 || frames[len(frames)-1].Phase != phase {
			return false
		}
		status, _ = r.app.GetServiceUpdateStatus()
		return status.Phase == phase
	})
	return status
}

// awaitReady waits for the in-app updater to hold a ready download.
func (r *desktopUpdateRig) awaitReady() {
	r.t.Helper()
	waitForCondition(r.t, "a ready download", func() bool { return r.app.updater.RestartReady() == nil })
}

// awaitFlowEnd waits for the update flow to release its claim.
func (r *desktopUpdateRig) awaitFlowEnd() {
	r.t.Helper()
	waitForCondition(r.t, "the update flow to end", func() bool { return !r.app.updateFlowActive() })
}

func framePhases(frames []ServiceUpdateStatus) []string {
	out := make([]string, 0, len(frames))
	for _, frame := range frames {
		if len(out) == 0 || out[len(out)-1] != frame.Phase {
			out = append(out, frame.Phase)
		}
	}
	return out
}

func (r *desktopUpdateRig) holdWork() func() {
	r.t.Helper()
	release, err := r.app.workAdmission.begin(context.Background())
	if err != nil {
		r.t.Fatalf("begin work: %v", err)
	}
	return release
}

func (r *desktopUpdateRig) admissionOpen() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	release, err := r.app.workAdmission.begin(ctx)
	if err != nil {
		return false
	}
	release()
	return true
}

// A desktop answers as a computer these RPCs can update, and not as a
// supervised one: a client that predates RemoteUpdatable keys its card on
// Supervised and could not drive a desktop. A desktop whose updater is not
// configured (a dev build) answers that nothing here can update it.
func TestADesktopIsRemoteUpdatableButNotSupervised(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	status, err := rig.app.GetServiceUpdateStatus()
	if err != nil {
		t.Fatalf("GetServiceUpdateStatus: %v", err)
	}
	if status.Supervised || !status.RemoteUpdatable || !status.Available {
		t.Fatalf("status = %+v, want remote-updatable, available and not supervised", status)
	}
	if status.Phase != serviceUpdatePhaseIdle || status.CurrentVersion != "0.8.0" || status.Unavailable != "" {
		t.Fatalf("status = %+v, want an idle 0.8.0", status)
	}

	unconfigured := &App{version: "dev", updater: appupdate.New("dev", appupdate.Deps{})}
	status, err = unconfigured.GetServiceUpdateStatus()
	if err != nil {
		t.Fatalf("GetServiceUpdateStatus without an updater: %v", err)
	}
	if status.Supervised || status.RemoteUpdatable || status.Available {
		t.Fatalf("an unconfigured desktop answered %+v", status)
	}
	if err := unconfigured.RequestServiceUpdate(context.Background(), "v0.8.1"); !errors.Is(err, errNoSupervisor) {
		t.Fatalf("RequestServiceUpdate without an updater = %v, want errNoSupervisor", err)
	}
}

// Check for updates on a desktop runs the local page's release check. Its
// answer is published to remote cards, and so is the local page's own
// check. A feed that cannot be reached fails the call and keeps the offer.
func TestCheckServiceUpdateOnADesktopRunsTheLocalCheck(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	status, err := rig.app.CheckServiceUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckServiceUpdate: %v", err)
	}
	if status.LatestVersion != "0.8.1" || status.LatestTag != "v0.8.1" {
		t.Fatalf("status = %+v, want the offer of v0.8.1", status)
	}
	frames := rig.frames()
	if len(frames) != 1 || frames[0].LatestTag != "v0.8.1" {
		t.Fatalf("frames = %+v, want one frame offering v0.8.1", frames)
	}

	// The local page's check finds nothing new: nothing is published.
	if _, err := rig.app.CheckForUpdate(); err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if got := len(rig.frames()); got != 1 {
		t.Fatalf("an unchanged check published %d frames, want 1", got)
	}

	rig.feed.fail.Store(true)
	if _, err := rig.app.CheckServiceUpdate(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "checking for a newer release") {
		t.Fatalf("CheckServiceUpdate against a down feed = %v, want the check's failure", err)
	}
	status, _ = rig.app.GetServiceUpdateStatus()
	if status.LatestTag != "v0.8.1" {
		t.Fatalf("a failed check dropped the offer: %+v", status)
	}
}

// The desktop's picker lists what the local picker lists, notes included;
// the status never carries them.
func TestListServiceReleasesOnADesktopCarriesNotes(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	releases, err := rig.app.ListServiceReleases()
	if err != nil {
		t.Fatalf("ListServiceReleases: %v", err)
	}
	if len(releases) != 1 || releases[0].Tag != "v0.8.1" || releases[0].Notes != desktopFeedNotes {
		t.Fatalf("releases = %+v, want v0.8.1 with its notes", releases)
	}
	if _, err := rig.app.CheckServiceUpdate(context.Background()); err != nil {
		t.Fatalf("CheckServiceUpdate: %v", err)
	}
	encoded, err := json.Marshal(rig.frames())
	if err != nil {
		t.Fatalf("marshal frames: %v", err)
	}
	if strings.Contains(string(encoded), desktopFeedNotes) {
		t.Fatalf("a status frame carried the release notes: %s", encoded)
	}
}

// A remote request on an idle desktop is the local flow: the in-app updater
// downloads, the restart hands the release to the trial and the app quits.
// Both the local page's updater:* events and the remote status follow it.
func TestRequestServiceUpdateOnADesktopRunsTheInAppFlow(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	if err := rig.app.RequestServiceUpdate(callSteppedUp("remote-owner"), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	status := rig.awaitPhase(serviceUpdatePhaseRequested)
	if status.TargetTag != "v0.8.1" || status.Cancelable {
		t.Fatalf("requested status = %+v, want v0.8.1 and not cancelable", status)
	}
	// The status says requested as the handoff begins; the quit ends it.
	waitForCondition(t, "the app to quit", func() bool { return rig.quits.Load() > 0 })
	if got := rig.trial.handedOff(); len(got) != 1 || got[0] != "0.8.1" {
		t.Fatalf("the trial was handed %v, want [0.8.1]", got)
	}
	if rig.quits.Load() != 1 {
		t.Fatalf("the app quit %d times, want once", rig.quits.Load())
	}
	phases := framePhases(rig.frames())
	for _, want := range []string{serviceUpdatePhaseDownloading, serviceUpdatePhaseRequested} {
		if !containsString(phases, want) {
			t.Errorf("the remote status never showed %s: %v", want, phases)
		}
	}
	events := rig.emitted()
	for _, want := range []eventchan.Channel{eventchan.UpdaterReady, eventchan.UpdaterRestart} {
		if !containsString(events, string(want)) {
			t.Errorf("the local page never received %s: %v", want, events)
		}
	}
	if restart := rig.app.lastRestartStatus(); restart.Phase != restartPhaseRestarting {
		t.Errorf("the local restart status is %+v, want restarting", restart)
	}
}

// RequestServiceUpdate replaces the code the desktop runs, so it needs the
// step-up proof on a desktop as on a supervised host.
func TestRequestServiceUpdateOnADesktopRequiresStepUp(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	err := rig.app.RequestServiceUpdate(callFrom("remote-owner", false), "v0.8.1")
	if err == nil || !strings.Contains(err.Error(), "fresh proof") {
		t.Fatalf("RequestServiceUpdate without step-up = %v, want the refusal", err)
	}
	if status, _ := rig.app.GetServiceUpdateStatus(); status.Phase != serviceUpdatePhaseIdle || len(rig.frames()) != 0 {
		t.Fatalf("a refused request moved the flow: %+v, frames %+v", status, rig.frames())
	}
	if rig.app.updateFlowActive() {
		t.Fatal("a refused request holds the update flow")
	}
}

// One flow on a desktop: a local download in flight refuses a remote
// request, and the remote status shows the local download live.
func TestALocalDownloadRefusesARemoteRequest(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	release := rig.feed.hold()
	defer release()
	if err := rig.app.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	rig.feed.awaitDownload(t)
	if status := rig.awaitPhase(serviceUpdatePhaseDownloading); status.Cancelable {
		t.Fatalf("a local download is cancelable remotely: %+v", status)
	}
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); !errors.Is(err, ErrServiceUpdateBusy) {
		t.Fatalf("RequestServiceUpdate during a local download = %v, want ErrServiceUpdateBusy", err)
	}
	if rig.app.updateFlowActive() {
		t.Fatal("the refused request kept the update flow")
	}
	if r := rig.app.restartSnapshot(); r.target != "" {
		t.Fatalf("the refused request left its target %q in the status", r.target)
	}
	release()
	rig.awaitReady()
	if got := rig.trial.handedOff(); len(got) != 0 {
		t.Fatalf("a local download restarted on its own: %v", got)
	}
}

// One flow on a desktop: a remote request refuses a local download, a
// local restart and a second request while it downloads, and a local
// download and restart while it waits for running work.
func TestARemoteRequestRefusesTheLocalFlow(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	release := rig.feed.hold()
	defer release()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	rig.feed.awaitDownload(t)
	if status := rig.awaitPhase(serviceUpdatePhaseDownloading); !status.Cancelable {
		t.Fatalf("a remote request's download is not cancelable: %+v", status)
	}
	if err := rig.app.DownloadUpdate(""); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("DownloadUpdate during a remote download = %v, want ErrUpdateBusy", err)
	}
	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("RestartToUpdate during a remote download = %v, want ErrUpdateBusy", err)
	}
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); !errors.Is(err, ErrServiceUpdateBusy) {
		t.Fatalf("a second request = %v, want ErrServiceUpdateBusy", err)
	}

	done := rig.holdWork()
	release()
	status := rig.awaitPhase(serviceUpdatePhaseWaiting)
	if status.WaitingFor == "" || !status.Cancelable {
		t.Fatalf("waiting status = %+v, want a reason and a cancel", status)
	}
	if restart := rig.app.lastRestartStatus(); restart.Phase != restartPhaseWaiting {
		t.Fatalf("the local page's restart status is %+v, want waiting", restart)
	}
	if err := rig.app.DownloadUpdate("v0.8.1"); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("DownloadUpdate while the request waits = %v, want ErrUpdateBusy", err)
	}
	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("RestartToUpdate while the request waits = %v, want ErrUpdateBusy", err)
	}
	if got := rig.trial.handedOff(); len(got) != 0 {
		t.Fatalf("the request restarted over running work: %v", got)
	}

	done()
	rig.awaitPhase(serviceUpdatePhaseRequested)
	waitForCondition(t, "the app to quit", func() bool { return rig.quits.Load() > 0 })
	if got := rig.trial.handedOff(); len(got) != 1 || got[0] != "0.8.1" {
		t.Fatalf("the trial was handed %v once the work ended, want [0.8.1]", got)
	}
}

// A local restart waiting for running work refuses a remote request.
func TestALocalRestartRefusesARemoteRequest(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	if err := rig.app.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	rig.awaitReady()
	done := rig.holdWork()
	defer done()
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rig.awaitPhase(serviceUpdatePhaseWaiting)
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); !errors.Is(err, ErrServiceUpdateBusy) {
		t.Fatalf("RequestServiceUpdate during a local restart's wait = %v, want ErrServiceUpdateBusy", err)
	}
}

// Cancel during the download abandons it: no restart, admission open, the
// status says canceled and the flow is free for the next request.
func TestCancelServiceUpdateOnADesktopStopsTheDownload(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	release := rig.feed.hold()
	defer release()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	rig.feed.awaitDownload(t)
	rig.awaitPhase(serviceUpdatePhaseDownloading)
	if err := rig.app.CancelServiceUpdate(); err != nil {
		t.Fatalf("CancelServiceUpdate: %v", err)
	}
	status := rig.awaitPhase(serviceUpdatePhaseCanceled)
	if status.Cancelable {
		t.Fatalf("a canceled flow is still cancelable: %+v", status)
	}
	rig.awaitFlowEnd()
	if !rig.admissionOpen() {
		t.Fatal("a canceled download left work admission closed")
	}
	if got := rig.trial.handedOff(); len(got) != 0 {
		t.Fatalf("a canceled request restarted: %v", got)
	}
	if err := rig.app.updater.RestartReady(); err == nil {
		t.Fatal("a canceled download left a release to restart into")
	}

	// The flow is free again.
	release()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate after a cancel: %v", err)
	}
	rig.awaitPhase(serviceUpdatePhaseRequested)
}

// Cancel during the wait for running work ends the wait and reopens
// admission; once the handoff began, cancel is refused.
func TestCancelServiceUpdateOnADesktopEndsTheWaitNotTheHandoff(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	done := rig.holdWork()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	rig.awaitPhase(serviceUpdatePhaseWaiting)
	if err := rig.app.CancelServiceUpdate(); err != nil {
		t.Fatalf("CancelServiceUpdate: %v", err)
	}
	rig.awaitPhase(serviceUpdatePhaseCanceled)
	done()
	if !rig.admissionOpen() {
		t.Fatal("a canceled wait left work admission closed")
	}
	if got := rig.trial.handedOff(); len(got) != 0 {
		t.Fatalf("a canceled wait restarted: %v", got)
	}

	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	rig.awaitPhase(serviceUpdatePhaseRequested)
	if err := rig.app.CancelServiceUpdate(); !errors.Is(err, ErrRestartUnderway) {
		t.Fatalf("CancelServiceUpdate after the handoff = %v, want ErrRestartUnderway", err)
	}
}

// A download that fails ends the remote flow with the updater's error and
// frees the flow; nothing restarts, not even into a release an earlier
// local download left ready.
func TestAFailedDesktopDownloadEndsTheRemoteFlow(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	if err := rig.app.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	rig.awaitReady()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v9.9.9"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	status := rig.awaitPhase(serviceUpdatePhaseError)
	if !strings.Contains(status.Error, "failed") {
		t.Fatalf("error status = %+v, want the updater's failure", status)
	}
	rig.awaitFlowEnd()
	if got := rig.trial.handedOff(); len(got) != 0 {
		t.Fatalf("a failed download restarted: %v", got)
	}
	if !rig.admissionOpen() {
		t.Fatal("a failed download left work admission closed")
	}
}

// Shutdown during a remote request's download ends the flow and joins it.
func TestShutdownEndsADesktopRequest(t *testing.T) {
	t.Parallel()
	rig := newDesktopUpdateRig(t)
	release := rig.feed.hold()
	defer release()
	rig.app.appCtx, rig.app.appCancel = context.WithCancel(context.Background())
	if err := rig.app.RequestServiceUpdate(context.Background(), "v0.8.1"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	rig.feed.awaitDownload(t)
	joined := make(chan struct{})
	go func() {
		rig.app.stopRestartUpdate()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not join the request's download")
	}
	if rig.app.updateFlowActive() {
		t.Fatal("the request still holds the flow after shutdown joined it")
	}
	if got := rig.trial.handedOff(); len(got) != 0 {
		t.Fatalf("a request ended by shutdown restarted: %v", got)
	}
	rig.app.appCancel()
}

// Download progress reaches remote cards throttled, and an unchanged status
// publishes nothing however long after the last frame.
func TestDesktopStatusFramesPublishChangesOnly(t *testing.T) {
	t.Parallel()
	now := time.Now()
	recent := now.Add(-serviceUpdateProgressInterval / 2)
	stale := now.Add(-serviceUpdateProgressInterval)
	idle := ServiceUpdateStatus{Phase: serviceUpdatePhaseIdle, RemoteUpdatable: true}
	at := func(written int64) ServiceUpdateStatus {
		return ServiceUpdateStatus{Phase: serviceUpdatePhaseDownloading, RemoteUpdatable: true, Written: written, Total: 100}
	}
	outcome := func(id string) ServiceUpdateStatus {
		status := idle
		status.LastOutcome = &ServiceUpdateOutcome{UpdateID: id}
		return status
	}
	cases := []struct {
		name string
		last *ServiceUpdateStatus
		at   time.Time
		next ServiceUpdateStatus
		due  bool
	}{
		{"first frame", nil, time.Time{}, idle, true},
		{"unchanged, recent", &idle, recent, idle, false},
		{"unchanged, long after", &idle, stale.Add(-time.Hour), idle, false},
		{"phase change, recent", &idle, recent, at(0), true},
		{"progress, recent", ptr(at(10)), recent, at(20), false},
		{"progress, after the interval", ptr(at(10)), stale, at(20), true},
		{"same outcome", ptr(outcome("a")), stale, outcome("a"), false},
		{"new outcome", ptr(outcome("a")), recent, outcome("b"), true},
	}
	for _, tc := range cases {
		if got := desktopFrameDue(tc.last, tc.at, tc.next, now); got != tc.due {
			t.Errorf("%s: due = %t, want %t", tc.name, got, tc.due)
		}
	}

	rig := newDesktopUpdateRig(t)
	rig.app.publishDesktopServiceUpdate()
	rig.app.publishDesktopServiceUpdate()
	if got := len(rig.frames()); got != 1 {
		t.Fatalf("two publishes of one status sent %d frames, want 1", got)
	}
}

// A desktop boot that settles an update reports its verdict once: on
// service:update-outcome for the client that asked, in the status a
// reconnecting client reads, and as one notification on the screen and the
// phone. An unsuccessful update's own boot notice is not sent beside it, and
// announcing twice sends nothing more.
func TestADesktopBootReportsItsUpdateOutcomeOnce(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"committed", "rolled-back", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			app, recorder, phone := updateNoticeApp(t)
			app.version = "1.5.0"
			app.updater = appupdate.New("1.5.0", appupdate.Deps{})
			var (
				mu       sync.Mutex
				outcomes []ServiceUpdateOutcome
			)
			app.setTestEmitHook(func(name string, data any) {
				if eventchan.Channel(name) != eventchan.ServiceUpdateOutcome {
					return
				}
				mu.Lock()
				outcomes = append(outcomes, data.(ServiceUpdateOutcome))
				mu.Unlock()
			})
			if outcome != "committed" {
				app.version = "1.4.0"
				ReportUnsuccessfulUpdate(app, "1.5.0", "the new version did not start")
			}
			RecordBootUpdateOutcome(app, ServiceUpdateOutcome{
				UpdateID: "desk-1", Outcome: outcome, Version: "ignored", Target: "1.5.0",
				Reason: "the new version did not start",
			})
			status, _ := app.GetServiceUpdateStatus()
			if status.LastOutcome == nil || status.LastOutcome.UpdateID != "desk-1" || status.LastOutcome.Version != app.version {
				t.Fatalf("status outcome = %+v, want desk-1 at the running version", status.LastOutcome)
			}

			NotifyBootUpdateOutcome(app)
			NotifyBootUpdateOutcome(app)
			sends, pushes := updateNotices(app, recorder, phone)
			if len(sends) != 1 || len(pushes) != 1 {
				t.Fatalf("the verdict reached %d screens and %d phones, want one each: %+v", len(sends), len(pushes), sends)
			}
			if sends[0].ID != "service-update:desk-1" || sends[0].Kind != notify.KindAppUpdate {
				t.Fatalf("send = %+v, want the outcome's notification", sends[0])
			}
			mu.Lock()
			defer mu.Unlock()
			if len(outcomes) != 1 || outcomes[0].Outcome != outcome || outcomes[0].Target != "1.5.0" {
				t.Fatalf("service:update-outcome = %+v, want one %s", outcomes, outcome)
			}
		})
	}
}

// A boot with no verdict records nothing; one whose record names no id (the
// WSL backend's) gets one, so a client can tell it from the next.
func TestRecordBootUpdateOutcomeNamesAnOutcomeWithoutAnID(t *testing.T) {
	t.Parallel()
	app := &App{version: "1.5.0"}
	RecordBootUpdateOutcome(app, ServiceUpdateOutcome{})
	if status, _ := app.GetServiceUpdateStatus(); status.LastOutcome != nil {
		t.Fatalf("a boot with no verdict recorded %+v", status.LastOutcome)
	}
	RecordBootUpdateOutcome(app, ServiceUpdateOutcome{Outcome: "committed", Target: "1.5.0"})
	status, _ := app.GetServiceUpdateStatus()
	if status.LastOutcome == nil || !strings.HasPrefix(status.LastOutcome.UpdateID, "boot-") || len(status.LastOutcome.UpdateID) < 10 {
		t.Fatalf("outcome = %+v, want a minted id", status.LastOutcome)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
