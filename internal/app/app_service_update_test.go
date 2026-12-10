package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/transport"
)

// The remote update flow, end to end, with nothing real behind it.
//
// The release feed is an httptest server on loopback: the flow's whole job is
// to fetch bytes and verify them, and a fake source that returned bytes would
// prove the verification only against itself. The BINARY is a description, not
// an executable — the preflight is injected — so no test here spawns anything,
// and the layout is a t.TempDir the supervisor half never sees.

const (
	serviceUpdateTestRepo   = "owner/repo"
	serviceUpdateTestAsset  = "agent-overflow-headless-linux-amd64"
	serviceUpdateTestSums   = "SHASUMS256"
	serviceUpdateRunningVer = "1.4.0"
)

// serviceUpdateArtifact is what the mock release ships. Not an ELF and not
// meant to be: nothing in this file executes it, because the preflight — the
// only step that would — is the injected seam.
var serviceUpdateArtifact = []byte("agent-overflow release artifact, deterministic test bytes\n")

// serviceUpdateRig is one supervised host under test.
type serviceUpdateRig struct {
	t      *testing.T
	app    *App
	layout supervise.Layout
	source *appupdate.ReleaseSource

	mu sync.Mutex
	// frames is every service:update-status payload, in order.
	frames []ServiceUpdateStatus
	// requested is every version handed to the supervisor.
	requested []string
	// logs is every line the seam logged.
	logs []string
	// checkTicks drives the passive check when the rig was built with one.
	checkTicks chan time.Time
	// frameEntered, when set, is closed by the next status frame, which then
	// waits for frameRelease.
	frameEntered, frameRelease chan struct{}
	// requestErr, when set, is what the supervisor answers with.
	requestErr error
	// preflight answers what the downloaded file claims to be.
	preflightVersion  string
	preflightProtocol int
	preflightErr      error
	preflightBinary   string
}

type serviceUpdateOptions struct {
	assetName, platform, arch string
	artifact                  []byte
	// tags are the releases the feed publishes, newest first.
	tags []string
	// checksum, when non-empty, replaces the artifact's published digest, so
	// a test can describe bytes the sidecar does not cover.
	checksum string
	// noSidecar publishes releases with no SHASUMS256 at all.
	noSidecar bool
	// configure is false for the "this host cannot fetch releases" cases.
	configure bool
	// supervised is false for a `serve` nobody supervises.
	supervised bool
	// feed, when set, makes the published releases changeable between checks.
	feed *serviceUpdateFeedControl
	// checkTicks, when set, drives the passive check's interval.
	checkTicks chan time.Time
}

// serviceUpdateFeedControl changes what the mock feed publishes while a test
// runs: the tags it lists, or a listing failure.
type serviceUpdateFeedControl struct {
	mu   sync.Mutex
	tags []string
	fail bool
}

func (c *serviceUpdateFeedControl) set(fail bool, tags ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail = fail
	c.tags = tags
}

func (c *serviceUpdateFeedControl) current() ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.tags...), c.fail
}

func newServiceUpdateRig(t *testing.T, opts serviceUpdateOptions) *serviceUpdateRig {
	t.Helper()
	if len(opts.tags) == 0 {
		opts.tags = []string{"v1.5.0"}
	}
	rig := &serviceUpdateRig{
		t:                 t,
		preflightVersion:  "1.5.0",
		preflightProtocol: supervise.ProtocolVersion,
		checkTicks:        opts.checkTicks,
	}

	layout, err := supervise.NewLayout(t.TempDir())
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	rig.layout = layout

	srv := newServiceUpdateFeed(t, opts)
	if opts.platform == "" {
		opts.platform = "headless-linux"
	}
	if opts.arch == "" {
		opts.arch = "amd64"
	}
	rig.source, err = appupdate.NewReleaseSource(appupdate.Config{
		CurrentVersion: serviceUpdateRunningVer,
		Platform:       opts.platform,
		Arch:           opts.arch,
		Repository:     serviceUpdateTestRepo,
		ChecksumAsset:  serviceUpdateTestSums,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewReleaseSource: %v", err)
	}

	app := &App{version: serviceUpdateRunningVer}
	app.appCtx, app.appCancel = context.WithCancel(context.Background())
	t.Cleanup(app.appCancel)
	// Ends a release check loop the test left running, without joining it.
	t.Cleanup(func() {
		app.serviceUpdate.mu.Lock()
		stop := app.serviceUpdate.stopChecks
		app.serviceUpdate.mu.Unlock()
		if stop != nil {
			stop()
		}
	})
	app.setTestEmitHook(func(name string, data any) {
		if eventchan.Channel(name) != eventchan.ServiceUpdateStatus {
			return
		}
		status, ok := data.(ServiceUpdateStatus)
		if !ok {
			t.Errorf("service:update-status carried %T, not ServiceUpdateStatus", data)
			return
		}
		rig.mu.Lock()
		rig.frames = append(rig.frames, status)
		entered, release := rig.frameEntered, rig.frameRelease
		rig.frameEntered = nil
		rig.mu.Unlock()
		if entered != nil {
			close(entered)
			<-release
		}
	})
	rig.app = app
	if opts.checkTicks != nil {
		app.serviceUpdate.checkTicks = opts.checkTicks
	}

	if opts.supervised {
		SetServiceUpdateRequester(app, func(target string) (string, error) {
			rig.mu.Lock()
			rig.requested = append(rig.requested, target)
			err := rig.requestErr
			rig.mu.Unlock()
			if err != nil {
				return "", err
			}
			return "upd-test-" + target, nil
		})
	}
	if opts.configure {
		deps := ServiceUpdateDeps{
			Layout:    layout,
			Preflight: rig.fakePreflight,
			Log:       rig.log,
		}
		if opts.supervised || opts.configure {
			deps.Source = rig.source
		}
		ConfigureServiceUpdates(app, deps)
	}
	return rig
}

// configureWithoutSource is the supervised host that has no release artifact
// it could install, such as an architecture the feed does not publish.
func (r *serviceUpdateRig) configureWithoutSource() {
	ConfigureServiceUpdates(r.app, ServiceUpdateDeps{
		Layout:    r.layout,
		Preflight: r.fakePreflight,
	})
}

func (r *serviceUpdateRig) log(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

// serviceUpdateWait bounds each wait on the flow or the check loop. They run
// on their own goroutines, which a loaded runner can hold off for seconds.
const serviceUpdateWait = 30 * time.Second

// check returns once a passive check that began after the call has finished.
// The tick channel is unbuffered and the loop receives only between checks, so
// the second send proves the first one's check completed.
func (r *serviceUpdateRig) check() {
	r.t.Helper()
	for range 2 {
		select {
		case r.checkTicks <- time.Now():
		case <-time.After(serviceUpdateWait):
			r.t.Fatal("the passive check loop stopped receiving ticks")
		}
	}
}

func (r *serviceUpdateRig) fakePreflight(_ context.Context, binary string) (supervise.Preflight, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.preflightBinary = binary
	if r.preflightErr != nil {
		return supervise.Preflight{}, r.preflightErr
	}
	return supervise.Preflight{ProtocolVersion: r.preflightProtocol, Version: r.preflightVersion}, nil
}

// settled waits for the flow to reach a terminal phase and exit, and returns
// the last status frame. The flow runs on its own goroutine by design — the
// RPC returns as soon as it is claimed — so every assertion below has to wait
// for it. It publishes the phase before its deferred cleanup runs, so the
// phase alone does not mean the flow has finished.
func (r *serviceUpdateRig) settled() ServiceUpdateStatus {
	r.t.Helper()
	deadline := time.Now().Add(serviceUpdateWait)
	for time.Now().Before(deadline) {
		status, err := r.app.GetServiceUpdateStatus()
		if err != nil {
			r.t.Fatalf("GetServiceUpdateStatus: %v", err)
		}
		switch status.Phase {
		case serviceUpdatePhaseRequested, serviceUpdatePhaseError, serviceUpdatePhaseCanceled:
			r.app.serviceUpdate.mu.Lock()
			running := r.app.serviceUpdate.busy
			r.app.serviceUpdate.mu.Unlock()
			if !running {
				return status
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatal("the update flow never reached a terminal phase")
	return ServiceUpdateStatus{}
}

func (r *serviceUpdateRig) phases() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.frames))
	for _, frame := range r.frames {
		if len(out) > 0 && out[len(out)-1] == frame.Phase {
			continue
		}
		out = append(out, frame.Phase)
	}
	return out
}

func (r *serviceUpdateRig) supervisorCalls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requested...)
}

// stagedVersions lists the version directories the layout holds, which is the
// assertion "nothing was staged" is made against.
func (r *serviceUpdateRig) stagedVersions() []string {
	r.t.Helper()
	entries, err := os.ReadDir(r.layout.VersionsDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		r.t.Fatalf("read versions dir: %v", err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	return out
}

// leftovers lists what a flow left in the layout root besides its own
// subdirectories: the temp download must never be one of them.
func (r *serviceUpdateRig) leftovers() []string {
	r.t.Helper()
	entries, err := os.ReadDir(r.layout.Root())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		r.t.Fatalf("read layout root: %v", err)
	}
	out := []string{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		out = append(out, entry.Name())
	}
	return out
}

// newServiceUpdateFeed serves the subset of the GitHub releases API the source
// uses. Loopback, and it publishes exactly one artifact plus its sidecar.
func newServiceUpdateFeed(t *testing.T, opts serviceUpdateOptions) *httptest.Server {
	t.Helper()
	if opts.artifact == nil {
		opts.artifact = serviceUpdateArtifact
	}
	if opts.assetName == "" {
		opts.assetName = serviceUpdateTestAsset
	}
	digest := sha256.Sum256(opts.artifact)
	published := hex.EncodeToString(digest[:])
	if opts.checksum != "" {
		published = opts.checksum
	}

	var srv *httptest.Server
	mux := http.NewServeMux()
	base := "/repos/" + serviceUpdateTestRepo + "/releases"

	release := func(tag string) map[string]any {
		assets := []map[string]any{{
			"name":                 opts.assetName,
			"content_type":         "application/octet-stream",
			"size":                 len(opts.artifact),
			"browser_download_url": srv.URL + "/dl/bin/" + tag,
		}}
		if !opts.noSidecar {
			assets = append(assets, map[string]any{
				"name":                 serviceUpdateTestSums,
				"content_type":         "text/plain",
				"size":                 128,
				"browser_download_url": srv.URL + "/dl/sums/" + tag,
			})
		}
		return map[string]any{
			"tag_name": tag, "name": "Release " + tag, "body": "What changed in " + tag, "assets": assets,
		}
	}

	publishedTags := func() ([]string, bool) {
		if opts.feed != nil {
			return opts.feed.current()
		}
		return opts.tags, false
	}

	write := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode release feed response: %v", err)
		}
	}

	mux.HandleFunc(base+"/tags/", func(w http.ResponseWriter, r *http.Request) {
		tag := strings.TrimPrefix(r.URL.Path, base+"/tags/")
		tags, _ := publishedTags()
		for _, published := range tags {
			if published == tag {
				write(w, release(tag))
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc(base, func(w http.ResponseWriter, _ *http.Request) {
		tags, fail := publishedTags()
		if fail {
			http.Error(w, "feed unavailable", http.StatusBadGateway)
			return
		}
		out := make([]map[string]any, 0, len(tags))
		for _, tag := range tags {
			out = append(out, release(tag))
		}
		write(w, out)
	})
	mux.HandleFunc("/dl/sums/", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, published+"  "+opts.assetName+"\n"); err != nil {
			t.Errorf("write sidecar: %v", err)
		}
	})
	mux.HandleFunc("/dl/bin/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if _, err := w.Write(opts.artifact); err != nil {
			t.Errorf("write artifact: %v", err)
		}
	})

	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// The happy path: the client sees the phases in order, the artifact lands
// under the PREFLIGHT's version, its bytes are the verified ones, the
// supervisor is asked for that same version, and the temp download is gone.
// The download lands under the layout ROOT, on the same filesystem as the
// version directory it becomes, so StageBinary is a local copy rather than a
// cross-device move that could tear; that assertion is on the path, because
// the property is where the file is and not what it is called.
func TestRequestServiceUpdateStagesTheVerifiedBinaryAndAsksTheSupervisor(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.5.0"}, configure: true, supervised: true,
	})
	// Deliberately NOT the tag's version: the directory is named for what the
	// binary says it is, and a rig that made them equal would not prove which
	// one the flow used.
	rig.preflightVersion = "1.5.0+build7"

	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	status := rig.settled()
	if status.Phase != serviceUpdatePhaseRequested {
		t.Fatalf("phase = %s (%s), want requested", status.Phase, status.Error)
	}
	if status.TargetTag != "v1.5.0" || status.TargetVersion != "1.5.0+build7" {
		t.Errorf("status = %+v, want tag v1.5.0 resolving to the preflight's version", status)
	}
	if status.UpdateID != "upd-test-1.5.0+build7" {
		t.Errorf("UpdateID = %q, want the supervisor's id", status.UpdateID)
	}

	if got := rig.supervisorCalls(); len(got) != 1 || got[0] != "1.5.0+build7" {
		t.Fatalf("supervisor asked for %v, want [1.5.0+build7]", got)
	}
	binary, err := rig.layout.VersionBinary("1.5.0+build7")
	if err != nil {
		t.Fatalf("VersionBinary: %v", err)
	}
	staged, err := os.ReadFile(binary)
	if err != nil {
		t.Fatalf("read the staged binary: %v", err)
	}
	if string(staged) != string(serviceUpdateArtifact) {
		t.Errorf("the staged bytes are not the downloaded artifact")
	}
	if got := rig.leftovers(); len(got) != 0 {
		t.Errorf("the flow left %v in the layout root, want the temp download removed", got)
	}

	want := []string{
		serviceUpdatePhaseResolving,
		serviceUpdatePhaseDownloading,
		serviceUpdatePhaseVerifying,
		serviceUpdatePhaseStaging,
		serviceUpdatePhaseRequested,
	}
	if got := rig.phases(); !slices.Equal(got, want) {
		t.Fatalf("phases = %v, want %v", got, want)
	}

	// The preflight ran the artifact's copy of the download, which lives in
	// its own directory beside the download in the layout root.
	rig.mu.Lock()
	preflighted := rig.preflightBinary
	rig.mu.Unlock()
	if preflighted == "" {
		t.Fatal("the preflight never saw a downloaded file")
	}
	artifactDir := filepath.Dir(preflighted)
	if filepath.Dir(artifactDir) != rig.layout.Root() {
		t.Fatalf("the preflighted copy landed in %s, want a directory in the layout root %s", artifactDir, rig.layout.Root())
	}
	if _, err := os.Stat(artifactDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the artifact copy at %s survived the flow (%v)", artifactDir, err)
	}
	entries, err := os.ReadDir(rig.layout.Root())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "download-") {
			t.Errorf("the temp download %s survived the flow", entry.Name())
		}
	}
}

// Every synchronous refusal, and the two things they all have in common: no
// flow starts, and the supervisor is never asked.
func TestRequestServiceUpdateRefusalsTouchNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts serviceUpdateOptions
		// trial parks the activation gate, which is what a supervisor trial
		// boot looks like from inside this process.
		trial bool
		tag   string
		want  error
	}{
		{
			name:  "a trial boot",
			opts:  serviceUpdateOptions{configure: true, supervised: true},
			trial: true,
			tag:   "v1.5.0",
			want:  ErrServiceUpdateTrial,
		},
		{
			name: "an unsafe tag",
			opts: serviceUpdateOptions{configure: true, supervised: true},
			tag:  "../../etc/passwd",
			want: ErrInvalidReleaseTag,
		},
		{
			name: "an empty tag",
			opts: serviceUpdateOptions{configure: true, supervised: true},
			tag:  "   ",
			want: ErrInvalidReleaseTag,
		},
		{
			name: "the version already running",
			opts: serviceUpdateOptions{configure: true, supervised: true},
			tag:  "v" + serviceUpdateRunningVer,
			want: ErrServiceUpdateAlreadyRunning,
		},
		{
			name: "no supervisor to apply it",
			opts: serviceUpdateOptions{configure: true},
			tag:  "v1.5.0",
			want: errNoSupervisor,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newServiceUpdateRig(t, tc.opts)
			if tc.trial {
				ParkUnattendedWork(rig.app)
			}
			if err := rig.app.RequestServiceUpdate(context.Background(), tc.tag); !errors.Is(err, tc.want) {
				t.Fatalf("RequestServiceUpdate = %v, want %v", err, tc.want)
			}
			if got := rig.supervisorCalls(); len(got) != 0 {
				t.Errorf("the supervisor was asked %v for a refused request", got)
			}
			if got := rig.stagedVersions(); len(got) != 0 {
				t.Errorf("a refused request staged %v", got)
			}
			if got := rig.leftovers(); len(got) != 0 {
				t.Errorf("a refused request downloaded %v", got)
			}
			status, err := rig.app.GetServiceUpdateStatus()
			if err != nil {
				t.Fatalf("GetServiceUpdateStatus: %v", err)
			}
			if status.Phase != serviceUpdatePhaseIdle {
				t.Errorf("phase = %s after a refused request, want idle", status.Phase)
			}
		})
	}
}

// A supervised host with no release source refuses the flow AND says why in
// the status, so the client shows a sentence rather than a dead button.
func TestASupervisedHostWithNoReleaseSourceSaysSo(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{supervised: true})
	rig.configureWithoutSource()

	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); !errors.Is(err, ErrServiceUpdateUnavailable) {
		t.Fatalf("RequestServiceUpdate = %v, want ErrServiceUpdateUnavailable", err)
	}
	if _, err := rig.app.ListServiceReleases(); !errors.Is(err, ErrServiceUpdateUnavailable) {
		t.Fatalf("ListServiceReleases = %v, want ErrServiceUpdateUnavailable", err)
	}
	status, err := rig.app.GetServiceUpdateStatus()
	if err != nil {
		t.Fatalf("GetServiceUpdateStatus: %v", err)
	}
	if !status.Supervised || !status.RemoteUpdatable || status.Available {
		t.Fatalf("status = %+v, want supervised, remote-updatable and unavailable", status)
	}
	if status.Unavailable == "" {
		t.Fatal("Available is false and Unavailable says nothing")
	}
	if strings.Contains(status.Unavailable, "—") {
		t.Errorf("the sentence a person reads carries an em dash: %q", status.Unavailable)
	}
}

// The answer of a host nothing here can update (an unsupervised serve, a
// desktop without an updater): no error, no surface.
func TestGetServiceUpdateStatusOffASupervisedHostIsNotAnError(t *testing.T) {
	t.Parallel()
	app := &App{version: serviceUpdateRunningVer}
	status, err := app.GetServiceUpdateStatus()
	if err != nil {
		t.Fatalf("GetServiceUpdateStatus: %v", err)
	}
	if status.Supervised || status.RemoteUpdatable || status.Available {
		t.Errorf("status = %+v, want neither supervised, remote-updatable nor available", status)
	}
	if status.CurrentVersion != serviceUpdateRunningVer {
		t.Errorf("CurrentVersion = %q, want %q", status.CurrentVersion, serviceUpdateRunningVer)
	}
	if status.Phase != serviceUpdatePhaseIdle {
		t.Errorf("phase = %q, want idle", status.Phase)
	}
	if status.Unavailable != "" {
		t.Errorf("an unsupervised host explained why it is unavailable (%q); it is not supervised, which the client already knows", status.Unavailable)
	}
}

// One flow at a time. The second caller is refused rather than queued: two
// downloads racing for one staging layout is a corrupted version directory.
func TestRequestServiceUpdateRefusesASecondFlow(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.5.0"}, configure: true, supervised: true,
	})
	// Hold the flow inside the preflight so the fence is provably still held
	// when the second request lands.
	release := make(chan struct{})
	rig.app.serviceUpdate.mu.Lock()
	rig.app.serviceUpdate.deps.Preflight = func(context.Context, string) (supervise.Preflight, error) {
		<-release
		return supervise.Preflight{ProtocolVersion: supervise.ProtocolVersion, Version: "1.5.0"}, nil
	}
	rig.app.serviceUpdate.mu.Unlock()

	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	deadline := time.Now().Add(serviceUpdateWait)
	for {
		status, err := rig.app.GetServiceUpdateStatus()
		if err != nil {
			t.Fatalf("GetServiceUpdateStatus: %v", err)
		}
		if status.Phase == serviceUpdatePhaseVerifying {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the flow never reached verifying (phase %s, %s)", status.Phase, status.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); !errors.Is(err, ErrServiceUpdateBusy) {
		t.Fatalf("the second RequestServiceUpdate = %v, want ErrServiceUpdateBusy", err)
	}
	close(release)
	if status := rig.settled(); status.Phase != serviceUpdatePhaseRequested {
		t.Fatalf("phase = %s (%s), want the first flow to finish", status.Phase, status.Error)
	}
	if got := rig.supervisorCalls(); len(got) != 1 {
		t.Fatalf("the supervisor was asked %v, want one update", got)
	}
}

// Every asynchronous failure, and what they all have to leave behind: an error
// phase naming the step, nothing staged, no temp file, and a supervisor that
// was never asked.
func TestAFailedFlowLeavesTheSupervisorAndTheLayoutUntouched(t *testing.T) {
	t.Parallel()
	wrongDigest := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name    string
		opts    serviceUpdateOptions
		arrange func(*serviceUpdateRig)
		names   string
	}{
		{
			name:  "the bytes are not what the checksum covers",
			opts:  serviceUpdateOptions{tags: []string{"v1.5.0"}, checksum: wrongDigest, configure: true, supervised: true},
			names: "downloading",
		},
		{
			name:  "the release ships no checksum",
			opts:  serviceUpdateOptions{tags: []string{"v1.5.0"}, noSidecar: true, configure: true, supervised: true},
			names: "downloading",
		},
		{
			name:  "the tag is not published",
			opts:  serviceUpdateOptions{tags: []string{"v1.5.0"}, configure: true, supervised: true},
			names: "downloading",
		},
		{
			name:    "the download is not a binary this host can run",
			opts:    serviceUpdateOptions{tags: []string{"v1.5.0"}, configure: true, supervised: true},
			arrange: func(r *serviceUpdateRig) { r.preflightErr = errors.New("it did not answer") },
			names:   "checking",
		},
		{
			name:    "the download speaks a newer update protocol",
			opts:    serviceUpdateOptions{tags: []string{"v1.5.0"}, configure: true, supervised: true},
			arrange: func(r *serviceUpdateRig) { r.preflightProtocol = supervise.ProtocolVersion + 1 },
			names:   "service update",
		},
		{
			name:    "the download reports a version that cannot name a directory",
			opts:    serviceUpdateOptions{tags: []string{"v1.5.0"}, configure: true, supervised: true},
			arrange: func(r *serviceUpdateRig) { r.preflightVersion = "../escape" },
			names:   "cannot name a directory",
		},
		{
			// The tag says 1.5.0, so the synchronous check on the tag's own
			// version half passes. The BINARY says it is the version already
			// running, and the binary's answer is what names the directory it
			// would be staged into: versions/<running>, replaced with a
			// different build under a name that asserts otherwise.
			name:    "the download reports the version already running",
			opts:    serviceUpdateOptions{tags: []string{"v1.5.0"}, configure: true, supervised: true},
			arrange: func(r *serviceUpdateRig) { r.preflightVersion = serviceUpdateRunningVer },
			names:   "already running",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newServiceUpdateRig(t, tc.opts)
			if tc.arrange != nil {
				tc.arrange(rig)
			}
			tag := "v1.5.0"
			if tc.name == "the tag is not published" {
				tag = "v9.9.9"
			}
			if err := rig.app.RequestServiceUpdate(context.Background(), tag); err != nil {
				t.Fatalf("RequestServiceUpdate: %v", err)
			}
			status := rig.settled()
			if status.Phase != serviceUpdatePhaseError {
				t.Fatalf("phase = %s, want error", status.Phase)
			}
			if !strings.Contains(status.Error, tc.names) {
				t.Errorf("Error = %q, want it to name %q", status.Error, tc.names)
			}
			if got := rig.supervisorCalls(); len(got) != 0 {
				t.Errorf("the supervisor was asked %v for a flow that failed", got)
			}
			if got := rig.stagedVersions(); len(got) != 0 {
				t.Errorf("a failed flow staged %v", got)
			}
			if got := rig.leftovers(); len(got) != 0 {
				t.Errorf("a failed flow left %v behind", got)
			}
		})
	}
}

// The supervisor's own refusal is the last thing that can go wrong, and its
// reason is what the client shows. The staged version stays: the supervisor
// refused to SELECT it, not to have it, and the next attempt restages the same
// bytes under the same name.
func TestASupervisorRefusalBecomesTheError(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.5.0"}, configure: true, supervised: true,
	})
	rig.requestErr = errors.New("an update is already in flight")

	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	status := rig.settled()
	if status.Phase != serviceUpdatePhaseError {
		t.Fatalf("phase = %s, want error", status.Phase)
	}
	if !strings.Contains(status.Error, "an update is already in flight") {
		t.Errorf("Error = %q, want the supervisor's own reason", status.Error)
	}
	if got := rig.leftovers(); len(got) != 0 {
		t.Errorf("the temp download survived a supervisor refusal: %v", got)
	}
}

// A new flow clears the previous one's failure. A status carrying a fresh
// phase beside a stale error is a client rendering two updates at once.
func TestANewFlowClearsTheLastOnesFailure(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.5.0"}, configure: true, supervised: true,
	})
	rig.preflightErr = errors.New("it did not answer")
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate: %v", err)
	}
	if status := rig.settled(); status.Error == "" {
		t.Fatal("the first flow recorded no error")
	}

	rig.mu.Lock()
	rig.preflightErr = nil
	rig.mu.Unlock()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatalf("the second RequestServiceUpdate: %v", err)
	}
	status := rig.settled()
	if status.Phase != serviceUpdatePhaseRequested {
		t.Fatalf("phase = %s (%s), want requested", status.Phase, status.Error)
	}
	if status.Error != "" {
		t.Errorf("Error = %q, want the previous flow's failure cleared", status.Error)
	}
}

// The picker's read, and the boot check that fills LatestVersion. Both are the
// only network reads on this surface and neither installs anything.
func TestTheReleaseListAndThePassiveCheckReportWhatIsPublished(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.6.0", "v1.5.0", "v1.4.0"}, configure: true, supervised: true,
	})

	releases, err := rig.app.ListServiceReleases()
	if err != nil {
		t.Fatalf("ListServiceReleases: %v", err)
	}
	if len(releases) != 3 || releases[0].Tag != "v1.6.0" || !releases[0].IsLatest {
		t.Fatalf("ListServiceReleases = %+v, want three rows newest first", releases)
	}
	if !releases[2].IsCurrent {
		t.Errorf("v1.4.0 is the running version and is not marked current: %+v", releases[2])
	}
	// The picker's listing carries each release's notes, read when a person
	// opens it.
	for _, release := range releases {
		if release.Notes != "What changed in "+release.Tag {
			t.Errorf("%s carries notes %q, want the feed's description", release.Tag, release.Notes)
		}
	}

	// ConfigureServiceUpdates started the passive check on its own goroutine,
	// so wait for the boot check's answer rather than assuming it landed.
	deadline := time.Now().Add(serviceUpdateWait)
	for {
		status, err := rig.app.GetServiceUpdateStatus()
		if err != nil {
			t.Fatalf("GetServiceUpdateStatus: %v", err)
		}
		if status.LatestVersion != "" {
			if status.LatestVersion != "1.6.0" || status.LatestTag != "v1.6.0" {
				t.Fatalf("the passive check found %+v, want 1.6.0", status)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the passive check never recorded a newer release")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The passive check is a NETWORK READ, and the rule for the activation gate's
// parked set is "would restoring the database undo it?". This one undoes
// itself by ending, so it deliberately runs during a trial — and a trial that
// reported no known release for its whole life would be a worse answer for no
// property gained.
func TestThePassiveCheckRunsDuringATrial(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{supervised: true})
	ParkUnattendedWork(rig.app)
	ConfigureServiceUpdates(rig.app, ServiceUpdateDeps{
		Source: rig.source, Layout: rig.layout, Preflight: rig.fakePreflight,
	})

	deadline := time.Now().Add(serviceUpdateWait)
	for {
		status, err := rig.app.GetServiceUpdateStatus()
		if err != nil {
			t.Fatalf("GetServiceUpdateStatus: %v", err)
		}
		if status.LatestVersion == "1.5.0" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a parked backend never ran its release check (%+v)", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newServiceUpdateCheckRig(t *testing.T, tags ...string) (*serviceUpdateRig, *serviceUpdateFeedControl) {
	t.Helper()
	feed := &serviceUpdateFeedControl{}
	feed.set(false, tags...)
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		feed: feed, checkTicks: make(chan time.Time), configure: true, supervised: true,
	})
	return rig, feed
}

func (r *serviceUpdateRig) requireLatest(version, tag string) ServiceUpdateStatus {
	r.t.Helper()
	status, err := r.app.GetServiceUpdateStatus()
	if err != nil {
		r.t.Fatalf("GetServiceUpdateStatus: %v", err)
	}
	if status.LatestVersion != version || status.LatestTag != tag {
		r.t.Fatalf("latest = %q/%q, want %q/%q", status.LatestVersion, status.LatestTag, version, tag)
	}
	return status
}

func (r *serviceUpdateRig) requireFrames(want int) {
	r.t.Helper()
	r.app.serviceUpdate.mu.Lock()
	status := r.app.serviceUpdate.status
	r.app.serviceUpdate.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.frames) != want {
		r.t.Fatalf("published %d status frames, want %d: %+v", len(r.frames), want, r.frames)
	}
	if want == 0 {
		return
	}
	last := r.frames[len(r.frames)-1]
	if last.LatestVersion != status.LatestVersion || last.LatestTag != status.LatestTag {
		r.t.Fatalf("last frame says %q/%q, state says %q/%q",
			last.LatestVersion, last.LatestTag, status.LatestVersion, status.LatestTag)
	}
}

// The passive check repeats on its interval, publishes a frame only when its
// answer changes, and clears the answer when no newer release is published.
func TestThePassiveCheckRepeatsAndPublishesOnlyChanges(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")

	rig.check()
	rig.requireLatest("1.5.0", "v1.5.0")
	rig.requireFrames(1)

	rig.check()
	rig.requireFrames(1)

	feed.set(false, "v1.6.0", "v1.5.0")
	rig.check()
	rig.requireLatest("1.6.0", "v1.6.0")
	rig.requireFrames(2)

	// A pulled release: the newest published is the running version.
	feed.set(false, "v1.4.0")
	rig.check()
	rig.requireLatest("", "")
	rig.requireFrames(3)
}

// A failed check keeps the last answer, logs, publishes nothing, and the next
// tick still runs.
func TestAFailedPassiveCheckKeepsTheLastAnswer(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()
	rig.requireLatest("1.5.0", "v1.5.0")

	feed.set(true)
	rig.check()
	rig.requireLatest("1.5.0", "v1.5.0")
	rig.requireFrames(1)
	rig.mu.Lock()
	logs := strings.Join(rig.logs, "\n")
	rig.mu.Unlock()
	if !strings.Contains(logs, "could not check for a newer release") {
		t.Fatalf("a failed check logged nothing: %q", logs)
	}

	feed.set(false, "v1.6.0", "v1.5.0")
	rig.check()
	rig.requireLatest("1.6.0", "v1.6.0")
	rig.requireFrames(2)
}

// A check during an update flow publishes the new answer without disturbing
// the flow's phase or target.
func TestThePassiveCheckRunsBesideAnUpdateFlow(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()

	rig.app.serviceUpdate.mu.Lock()
	rig.app.serviceUpdate.busy = true
	rig.app.serviceUpdate.status.Phase = serviceUpdatePhaseDownloading
	rig.app.serviceUpdate.status.TargetTag = "v1.5.0"
	rig.app.serviceUpdate.mu.Unlock()

	feed.set(false, "v1.6.0", "v1.5.0")
	rig.check()
	status := rig.requireLatest("1.6.0", "v1.6.0")
	if status.Phase != serviceUpdatePhaseDownloading || status.TargetTag != "v1.5.0" {
		t.Fatalf("the check disturbed the flow: %+v", status)
	}
	rig.requireFrames(2)
}

// Shutdown stops the check loop and waits for a check that is still
// publishing.
func TestShutdownJoinsThePassiveCheck(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()

	entered := make(chan struct{})
	release := make(chan struct{})
	rig.mu.Lock()
	rig.frameEntered, rig.frameRelease = entered, release
	rig.mu.Unlock()
	// The check in flight from rig.check may be the one that sees the change.
	feed.set(false, "v1.6.0", "v1.5.0")
	deadline := time.After(serviceUpdateWait)
waitForFrame:
	for {
		select {
		case <-entered:
			break waitForFrame
		case rig.checkTicks <- time.Now():
		case <-deadline:
			t.Fatal("the check never published the newer release")
		}
	}

	done := make(chan error, 1)
	go func() { done <- rig.app.Shutdown(context.Background()) }()
	// Shutdown is at the join once it waits on the running check.
	waitUntil(t, serviceUpdateWait, rig.app.serviceUpdate.checks.Waiting)
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned (%v) while the release check was still publishing", err)
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(serviceUpdateWait):
		t.Fatal("Shutdown never joined the release check loop")
	}
	if n := rig.app.serviceUpdate.checks.Members(); n != 0 {
		t.Fatalf("%d release check loops outlived Shutdown", n)
	}
}

// A supervised boot configures updates before Start creates the app context,
// so the check loop cannot live on it: Shutdown must still end and join it.
func TestShutdownStopsAPassiveCheckConfiguredBeforeStart(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{supervised: true})
	rig.app.appCtx, rig.app.appCancel = nil, nil
	rig.checkTicks = make(chan time.Time)
	rig.app.serviceUpdate.checkTicks = rig.checkTicks
	ConfigureServiceUpdates(rig.app, ServiceUpdateDeps{
		Source: rig.source, Layout: rig.layout, Preflight: rig.fakePreflight,
	})
	rig.check()

	done := make(chan error, 1)
	go func() { done <- rig.app.Shutdown(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(serviceUpdateWait):
		t.Fatal("Shutdown never returned: the release check loop outlived it")
	}
	if n := rig.app.serviceUpdate.checks.Members(); n != 0 {
		t.Fatalf("%d release check loops outlived Shutdown", n)
	}
}

// Configuring after Shutdown starts no loop, and Shutdown without any
// configuration returns.
func TestNoPassiveCheckStartsAfterShutdown(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{supervised: true})
	if err := rig.app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	ConfigureServiceUpdates(rig.app, ServiceUpdateDeps{
		Source: rig.source, Layout: rig.layout, Preflight: rig.fakePreflight,
	})
	if n := rig.app.serviceUpdate.checks.Members(); n != 0 {
		t.Fatalf("%d release check loops started after Shutdown", n)
	}
}

// requireCheckLoops waits for the number of running release check loops.
func (r *serviceUpdateRig) requireCheckLoops(want int) {
	r.t.Helper()
	waitUntil(r.t, serviceUpdateWait, func() bool { return r.app.serviceUpdate.checks.Members() == want })
}

// A configuration replaces the one before it: taking the source away ends
// the loop and the answer it found, giving one back starts a single loop,
// and configuring twice leaves one loop.
func TestReconfiguringReplacesThePassiveCheck(t *testing.T) {
	t.Parallel()
	rig, _ := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()
	rig.requireLatest("1.5.0", "v1.5.0")

	rig.configureWithoutSource()
	rig.requireCheckLoops(0)
	if status := rig.requireLatest("", ""); status.Available {
		t.Fatalf("a host without a release source reports updates available: %+v", status)
	}

	withSource := ServiceUpdateDeps{Source: rig.source, Layout: rig.layout, Preflight: rig.fakePreflight}
	ConfigureServiceUpdates(rig.app, withSource)
	rig.check()
	rig.requireLatest("1.5.0", "v1.5.0")
	rig.requireCheckLoops(1)

	ConfigureServiceUpdates(rig.app, withSource)
	rig.check()
	rig.requireCheckLoops(1)
}

// Status frames leave in the order their mutations happened. One publisher
// advances Written on every frame while release checks publish alternating
// answers. The subscriber is slow on the first frame carrying a new answer,
// which is the check's own, and must never see Written go backwards: that is
// a check's stale whole-status snapshot emitted after a newer frame.
func TestServiceUpdateFramesLeaveInMutationOrder(t *testing.T) {
	t.Parallel()
	feed := &serviceUpdateFeedControl{}
	feed.set(false, "v1.5.0")
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		feed: feed, checkTicks: make(chan time.Time), configure: true, supervised: true,
	})
	rig.check()

	var mu sync.Mutex
	var seen []int64
	lastLatest := "1.5.0"
	rig.app.serviceUpdate.mu.Lock()
	deps := rig.app.serviceUpdate.deps
	rig.app.serviceUpdate.mu.Unlock()
	rig.app.setTestEmitHook(func(_ string, data any) {
		status, ok := data.(ServiceUpdateStatus)
		if !ok {
			return
		}
		mu.Lock()
		changed := status.LatestVersion != lastLatest
		lastLatest = status.LatestVersion
		mu.Unlock()
		if changed {
			time.Sleep(200 * time.Microsecond)
		}
		mu.Lock()
		seen = append(seen, status.Written)
		mu.Unlock()
	})

	stop := make(chan struct{})
	flowDone := make(chan struct{})
	go func() {
		defer close(flowDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			rig.app.publishServiceUpdate(func(status *ServiceUpdateStatus) { status.Written++ })
		}
	}()
	var checkErr error
	for i := range 40 {
		if i%2 == 0 {
			feed.set(false, "v1.6.0", "v1.5.0")
		} else {
			feed.set(false, "v1.5.0")
		}
		if err := rig.app.checkServiceUpdate(context.Background(), deps); err != nil {
			checkErr = fmt.Errorf("check %d: %w", i, err)
			break
		}
	}
	close(stop)
	<-flowDone
	if checkErr != nil {
		t.Fatal(checkErr)
	}

	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(seen); i++ {
		if seen[i] < seen[i-1] {
			t.Fatalf("frame %d carried Written=%d after a frame with %d (of %d frames)",
				i, seen[i], seen[i-1], len(seen))
		}
	}
}

// A shutting-down backend refuses rather than starting work its own teardown
// is about to cancel halfway through a staging copy.
func TestRequestServiceUpdateRefusesWhileShuttingDown(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.5.0"}, configure: true, supervised: true,
	})
	rig.app.shuttingDown.Store(true)
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("RequestServiceUpdate = %v, want ErrShuttingDown", err)
	}
	if got := rig.leftovers(); len(got) != 0 {
		t.Errorf("a refused request downloaded %v", got)
	}
}

// The struct that crosses the wire is JSON, and the fields a client reads by
// name have to be the names it reads. Pinned because renaming a Go field is a
// silent wire break for every client that already shipped.
func TestServiceUpdateStatusWireNames(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(ServiceUpdateStatus{
		Supervised: true, Available: true, CurrentVersion: "1.4.0",
		LatestVersion: "1.5.0", LatestTag: "v1.5.0", Phase: serviceUpdatePhaseDownloading,
		TargetTag: "v1.5.0", TargetVersion: "1.5.0", UpdateID: "upd-1",
		Written: 10, Total: 20, Error: "", Unavailable: "",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, name := range []string{
		"supervised", "remoteUpdatable", "available", "currentVersion", "latestVersion", "latestTag",
		"phase", "targetTag", "targetVersion", "updateId", "written", "total",
	} {
		if _, ok := decoded[name]; !ok {
			t.Errorf("the wire shape has no %q field: %s", name, encoded)
		}
	}
	if _, ok := decoded["error"]; ok {
		t.Errorf("an empty Error rode the wire: %s", encoded)
	}
	// Release notes are read on demand through ListServiceReleases. The
	// status is retained per machine and pushed on every phase change, so
	// it names the offered release by tag and version alone.
	for field := range reflect.TypeFor[ServiceUpdateStatus]().Fields() {
		if strings.Contains(strings.ToLower(field.Name), "notes") {
			t.Errorf("ServiceUpdateStatus carries %s; notes belong to the release listing", field.Name)
		}
	}
}

// A person's Check for updates runs the release check now: the answer is
// returned and published at once, a repeat that finds nothing new publishes
// nothing, and the passive loop is not needed for any of it.
func TestCheckServiceUpdateRefreshesTheOfferNow(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()
	rig.requireLatest("1.5.0", "v1.5.0")
	rig.requireFrames(1)

	feed.set(false, "v1.6.0", "v1.5.0")
	status, err := rig.app.CheckServiceUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckServiceUpdate: %v", err)
	}
	if status.LatestVersion != "1.6.0" || status.LatestTag != "v1.6.0" || !status.Available {
		t.Fatalf("CheckServiceUpdate answered %+v, want the new release offered", status)
	}
	rig.requireLatest("1.6.0", "v1.6.0")
	rig.requireFrames(2)

	if _, err := rig.app.CheckServiceUpdate(context.Background()); err != nil {
		t.Fatalf("second CheckServiceUpdate: %v", err)
	}
	rig.requireFrames(2)
}

// A check during an update flow updates the offer and leaves the flow alone:
// its phase, target, progress and fence are the flow's.
func TestCheckServiceUpdateLeavesAnUpdateInFlightAlone(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()

	rig.app.serviceUpdate.mu.Lock()
	rig.app.serviceUpdate.busy = true
	rig.app.serviceUpdate.status.Phase = serviceUpdatePhaseDownloading
	rig.app.serviceUpdate.status.TargetTag = "v1.5.0"
	rig.app.serviceUpdate.status.Written, rig.app.serviceUpdate.status.Total = 10, 20
	rig.app.serviceUpdate.mu.Unlock()

	feed.set(false, "v1.6.0", "v1.5.0")
	status, err := rig.app.CheckServiceUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckServiceUpdate: %v", err)
	}
	if status.Phase != serviceUpdatePhaseDownloading || status.TargetTag != "v1.5.0" ||
		status.Written != 10 || status.Total != 20 || status.LatestVersion != "1.6.0" {
		t.Fatalf("the check disturbed the flow: %+v", status)
	}
	rig.app.serviceUpdate.mu.Lock()
	busy := rig.app.serviceUpdate.busy
	rig.app.serviceUpdate.mu.Unlock()
	if !busy {
		t.Fatal("the check released the flow's fence")
	}
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.6.0"); !errors.Is(err, ErrServiceUpdateBusy) {
		t.Fatalf("RequestServiceUpdate during the flow = %v, want ErrServiceUpdateBusy", err)
	}
}

// A check that cannot reach the feed fails the call, so the person who asked
// reads why, and keeps the offer it had.
func TestAFailedManualCheckAnswersWhyAndKeepsTheOffer(t *testing.T) {
	t.Parallel()
	rig, feed := newServiceUpdateCheckRig(t, "v1.5.0")
	rig.check()

	feed.set(true)
	_, err := rig.app.CheckServiceUpdate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "checking for a newer release") {
		t.Fatalf("CheckServiceUpdate = %v, want the failed check named", err)
	}
	rig.requireLatest("1.5.0", "v1.5.0")
	rig.requireFrames(1)
}

// A host that cannot fetch releases, or is shutting down, refuses the check.
func TestCheckServiceUpdateRefusesWhereNoCheckCanRun(t *testing.T) {
	t.Parallel()
	unconfigured := &App{version: serviceUpdateRunningVer}
	if _, err := unconfigured.CheckServiceUpdate(context.Background()); !errors.Is(err, ErrServiceUpdateUnavailable) {
		t.Errorf("an unconfigured host = %v, want ErrServiceUpdateUnavailable", err)
	}

	rig := newServiceUpdateRig(t, serviceUpdateOptions{supervised: true})
	rig.configureWithoutSource()
	if _, err := rig.app.CheckServiceUpdate(context.Background()); !errors.Is(err, ErrServiceUpdateUnavailable) {
		t.Errorf("a host with no release source = %v, want ErrServiceUpdateUnavailable", err)
	}

	shutting, _ := newServiceUpdateCheckRig(t, "v1.5.0")
	shutting.app.shuttingDown.Store(true)
	if _, err := shutting.app.CheckServiceUpdate(context.Background()); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("a host shutting down = %v, want ErrShuttingDown", err)
	}
}

// The gate's answer for this surface, stated where the surface is. It is the
// precondition every test above rests on: a wave that put these back on `host`
// would leave the whole feature reachable only from the machine it exists to
// save a trip to, and nothing else in this file would notice.
func TestTheUpdateSurfaceIsReachableByAPairedAdmin(t *testing.T) {
	t.Parallel()
	admin := []string{string(transport.ScopeAccessAdmin)}
	for _, method := range []string{"GetServiceUpdateStatus", "ListServiceReleases", "CheckServiceUpdate"} {
		if refusal := transport.AuthorizeSessionMethod(admin, method, transport.CallerProof{}); refusal != nil {
			t.Errorf("an access:admin session is refused %s: %+v", method, refusal)
		}
	}

	// The trigger is admitted by the same grant and then STOPPED for want of
	// a fresh proof, which is the whole shape of //ao:stepup: no standing
	// grant opens it, and the client's next move is to produce a proof.
	refusal := transport.AuthorizeSessionMethod(admin, "RequestServiceUpdate", transport.CallerProof{})
	if refusal == nil {
		t.Fatal("RequestServiceUpdate was admitted with no step-up proof")
	}
	if refusal.Code != transport.ErrCodeStepUpRequired {
		t.Fatalf("refusal code = %q, want %q", refusal.Code, transport.ErrCodeStepUpRequired)
	}
	if refusal := transport.AuthorizeSessionMethod(
		admin, "RequestServiceUpdate", transport.CallerProof{StepUp: true},
	); refusal != nil {
		t.Errorf("a proved step-up is still refused: %+v", refusal)
	}
	// A session with no grants gets neither.
	for _, method := range []string{"GetServiceUpdateStatus", "ListServiceReleases", "CheckServiceUpdate", "RequestServiceUpdate"} {
		if transport.AuthorizeSessionMethod(nil, method, transport.CallerProof{StepUp: true}) == nil {
			t.Errorf("%s answered a session granted nothing", method)
		}
	}
}

// The in-method recheck, which reads the proof the gate already resolved
// rather than asking again. It matters because the flow is claimed and handed
// to a goroutine: a call that got past the gate by some other route must still
// not start one.
func TestRequestServiceUpdateRefusesASessionWithNoProvenStepUp(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{
		tags: []string{"v1.5.0"}, configure: true, supervised: true,
	})
	err := rig.app.RequestServiceUpdate(callFrom("session-under-test", false), "v1.5.0")
	if err == nil {
		t.Fatal("RequestServiceUpdate ran for a session that proved nothing")
	}
	if !strings.Contains(err.Error(), "fresh proof") {
		t.Errorf("the refusal does not name what is missing: %v", err)
	}
	if got := rig.leftovers(); len(got) != 0 {
		t.Errorf("a refused request downloaded %v", got)
	}
	if got := rig.supervisorCalls(); len(got) != 0 {
		t.Errorf("the supervisor was asked %v", got)
	}

	// The same call with the proof the transport resolved for it runs.
	if err := rig.app.RequestServiceUpdate(callSteppedUp("session-under-test"), "v1.5.0"); err != nil {
		t.Fatalf("RequestServiceUpdate with a proved step-up: %v", err)
	}
	if status := rig.settled(); status.Phase != serviceUpdatePhaseRequested {
		t.Fatalf("phase = %s (%s), want requested", status.Phase, status.Error)
	}
}

// A sanity check on the fixture itself: the artifact the feed serves is the
// one the sidecar covers, so a checksum failure in any test above is the
// flow's answer rather than the rig's arrangement.
func TestTheReleaseFeedFixtureIsInternallyConsistent(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{tags: []string{"v1.5.0"}})
	var got strings.Builder
	resolved, err := rig.source.Fetch(context.Background(), "v1.5.0", &got, nil)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	digest := sha256.Sum256(serviceUpdateArtifact)
	if resolved.Digest != hex.EncodeToString(digest[:]) {
		t.Fatalf("resolved digest %s, want %s", resolved.Digest, hex.EncodeToString(digest[:]))
	}
	if got.String() != string(serviceUpdateArtifact) {
		t.Fatalf("the feed served %q", got.String())
	}
	if fmt.Sprint(resolved.AssetName) != serviceUpdateTestAsset {
		t.Fatalf("resolved asset %q", resolved.AssetName)
	}
}

func TestServiceUpdateStagesTheCompleteMacBundleAfterPreflightingItsExecutable(t *testing.T) {
	t.Parallel()
	if os.PathSeparator == '\\' {
		t.Skip("macOS bundle execution modes require Unix")
	}
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, entry := range []struct {
		name, body string
		mode       os.FileMode
	}{
		{"agent-overflow.app/Contents/MacOS/agent-overflow", "fake Mach-O", 0o755},
		{"agent-overflow.app/Contents/Info.plist", "bundle metadata", 0o644},
	} {
		h := &zip.FileHeader{Name: entry.name}
		h.SetMode(entry.mode)
		w, err := archive.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	rig := newServiceUpdateRig(t, serviceUpdateOptions{tags: []string{"v1.5.0"}, configure: true, supervised: true,
		platform: "darwin", arch: "arm64", assetName: "agent-overflow-darwin-arm64.zip", artifact: data.Bytes()})
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatal(err)
	}
	if status := rig.settled(); status.Phase != serviceUpdatePhaseRequested {
		t.Fatal("bundle update did not reach supervisor", status)
	}
	rig.mu.Lock()
	preflight := rig.preflightBinary
	rig.mu.Unlock()
	if !strings.HasSuffix(preflight, filepath.Join("agent-overflow.app", "Contents", "MacOS", "agent-overflow")) {
		t.Fatal("preflight did not inspect the bundled executable", preflight)
	}
	version, _ := rig.layout.VersionDir("1.5.0")
	info, err := os.ReadFile(filepath.Join(version, "agent-overflow.app", "Contents", "Info.plist"))
	if err != nil || string(info) != "bundle metadata" {
		t.Fatal("bundle metadata lost", err)
	}
	if len(rig.supervisorCalls()) != 1 {
		t.Fatal("supervisor was not asked exactly once")
	}
	if leftovers := rig.leftovers(); len(leftovers) != 0 {
		t.Fatal("update retained extraction files", leftovers)
	}
}

// A preflight may finish successfully after cancellation. That late success
// must not cross the supervisor boundary or masquerade as an installation.
func TestCancelServiceUpdateFencesLatePreparation(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{configure: true, supervised: true})
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	rig.app.serviceUpdate.mu.Lock()
	rig.app.serviceUpdate.deps.Preflight = func(context.Context, string) (supervise.Preflight, error) {
		close(entered)
		<-release
		return supervise.Preflight{ProtocolVersion: supervise.ProtocolVersion, Version: "1.5.0"}, nil
	}
	rig.app.serviceUpdate.mu.Unlock()
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(serviceUpdateWait):
		t.Fatal("preflight did not start")
	}
	status, _ := rig.app.GetServiceUpdateStatus()
	if !status.Cancelable {
		t.Fatal("preparation cannot be canceled")
	}
	if err := rig.app.CancelServiceUpdate(); err != nil {
		t.Fatal(err)
	}
	status, _ = rig.app.GetServiceUpdateStatus()
	if status.Cancelable {
		t.Fatal("canceled preparation remains actionable")
	}
	unblock()
	status = rig.settled()
	if status.Phase != serviceUpdatePhaseCanceled || status.Error != "" || status.Cancelable {
		t.Fatalf("cancellation: %+v", status)
	}
	if len(rig.supervisorCalls()) != 0 {
		t.Fatal("late success restarted the backend")
	}
	if err := rig.app.CancelServiceUpdate(); err != nil {
		t.Fatal("cancel retry:", err)
	}
}

func TestCancelServiceUpdateCannotUndoSupervisorHandoff(t *testing.T) {
	t.Parallel()
	rig := newServiceUpdateRig(t, serviceUpdateOptions{configure: true, supervised: true})
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	SetServiceUpdateRequester(rig.app, func(string) (string, error) {
		close(entered)
		<-release
		return "accepted", nil
	})
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.5.0"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(serviceUpdateWait):
		t.Fatal("handoff did not start")
	}
	status, _ := rig.app.GetServiceUpdateStatus()
	if status.Cancelable {
		t.Fatal("handoff still advertises cancellation")
	}
	if err := rig.app.CancelServiceUpdate(); err == nil {
		t.Fatal("claimed to cancel an accepted restart")
	}
	unblock()
	if status := rig.settled(); status.Phase != serviceUpdatePhaseRequested {
		t.Fatalf("handoff: %+v", status)
	}
	if err := rig.app.RequestServiceUpdate(context.Background(), "v1.6.0"); !errors.Is(err, ErrServiceUpdateBusy) {
		t.Fatal("accepted restart admitted a second update:", err)
	}
}
