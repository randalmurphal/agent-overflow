package appupdate

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// desktopTestHost is the Wails application's half of the desktop updater:
// its events reach the service through ForwardFrameworkEvent, as
// bridgeUpdaterEvents delivers them.
type desktopTestHost struct {
	service *Service
	quits   atomic.Int32
}

func (h *desktopTestHost) Emit(name string, data ...any) bool {
	var payload any
	if len(data) > 0 {
		payload = data[0]
	}
	h.service.ForwardFrameworkEvent(name, payload)
	return true
}

func (h *desktopTestHost) OnEvent(string, func(any)) func() { return func() {} }

func (h *desktopTestHost) OpenWindow(updater.WindowOptions) updater.WindowHandle { return nil }

func (h *desktopTestHost) Quit() { h.quits.Add(1) }

// fakeDesktopTrial answers Check and HandOff as told and records the calls.
type fakeDesktopTrial struct {
	mu           sync.Mutex
	takesTrial   bool
	checkErr     error
	handOffErr   error
	onHandOff    func(path, version string) error
	checks       []string
	handoffs     []string
	restartingTo string
	// restartingReads counts RestartingTo, which reads the durable record.
	restartingReads int
}

func (f *fakeDesktopTrial) Check(_ context.Context, path, version string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks = append(f.checks, path+"|"+version)
	return f.takesTrial, f.checkErr
}

func (f *fakeDesktopTrial) HandOff(_ context.Context, path, version string) error {
	f.mu.Lock()
	f.handoffs = append(f.handoffs, path+"|"+version)
	hook := f.onHandOff
	err := f.handOffErr
	f.mu.Unlock()
	if hook != nil {
		err = hook(path, version)
	}
	if err == nil {
		f.mu.Lock()
		f.restartingTo = version
		f.mu.Unlock()
	}
	return err
}

func (f *fakeDesktopTrial) RestartingTo() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restartingReads++
	return f.restartingTo
}

func (f *fakeDesktopTrial) calls() (checks, handoffs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.checks...), append([]string(nil), f.handoffs...)
}

type desktopTestApp struct {
	*Service
	rec    *eventRecorder
	host   *desktopTestHost
	trial  *fakeDesktopTrial
	quits  atomic.Int32
	exited chan int
}

// newDesktopTestApp is a desktop updater over the real provider chain and
// the mock release server, with the trial configured. The release it
// installs is a plain binary, so the download needs no archive.
func newDesktopTestApp(t *testing.T) *desktopTestApp {
	t.Helper()
	return newDesktopTestAppWith(t, []relSpec{
		{tag: "v0.8.1", name: "Next", withHeadless: true, withChecksum: true},
	})
}

// newDesktopTestAppWith is newDesktopTestApp over releases, newest first.
func newDesktopTestAppWith(t *testing.T, releases []relSpec) *desktopTestApp {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	srv := newMockGitHub(t, releases, sumsForHeadless)
	d := &desktopTestApp{trial: &fakeDesktopTrial{}, exited: make(chan int, 1)}
	d.Service = New("0.8.0", Deps{
		RestartWatchdogDelay: 50 * time.Millisecond,
		Exit: func(code int) {
			select {
			case d.exited <- code:
			default:
			}
		},
	})
	d.rec = newEventRecorder(d.Service)
	d.host = &desktopTestHost{service: d.Service}
	up := updater.New(d.host)
	t.Cleanup(func() { _ = up.DiscardStaging() })
	if err := d.Configure(up, Config{
		CurrentVersion: "0.8.0", Platform: headlessPlatform, Arch: headlessArch,
		Repository: testRepo, ChecksumAsset: "SHASUMS256", BaseURL: srv.URL, HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := d.ConfigureDesktopTrial(d.trial, func() { d.quits.Add(1) }); err != nil {
		t.Fatalf("ConfigureDesktopTrial: %v", err)
	}
	// The real swap re-executes the test binary as its helper.
	frameworkRestart = func(*updater.Updater, context.Context) error {
		t.Error("the framework's swap ran")
		return errors.New("the framework's swap ran")
	}
	t.Cleanup(func() { frameworkRestart = (*updater.Updater).Restart })
	return d
}

func (d *desktopTestApp) download(t *testing.T) *updater.Release {
	t.Helper()
	if _, err := d.CheckForUpdate(); err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	from := d.rec.mark()
	if err := d.DownloadUpdate(""); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	rel, ok := d.rec.awaitAfter(t, "updater:ready", from, 20*time.Second).(*updater.Release)
	if !ok || rel.Version != "0.8.1" {
		t.Fatalf("updater:ready = %+v, want release 0.8.1", rel)
	}
	return rel
}

func (d *desktopTestApp) refuteExit(t *testing.T) {
	t.Helper()
	select {
	case <-d.exited:
		t.Fatal("the restart watchdog fired for a restart that did not hand off")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestDesktopTrialHandsTheDownloadedTargetToItsHelper(t *testing.T) {
	d := newDesktopTestApp(t)
	d.trial.takesTrial = true
	if err := d.RestartReady(); !errors.Is(err, ErrUpdateNotReady) {
		t.Fatalf("RestartReady before a download = %v, want ErrUpdateNotReady", err)
	}
	d.download(t)
	if err := d.RestartReady(); err != nil {
		t.Fatalf("RestartReady after the download = %v", err)
	}
	path := d.updater.handle.DownloadedPath()
	// Until a helper has the update there is nothing restarting, and the
	// record is not read for it.
	if got := d.Availability().RestartingTo; got != "" {
		t.Fatalf("RestartingTo before the handoff = %q", got)
	}
	d.trial.mu.Lock()
	reads := d.trial.restartingReads
	d.trial.mu.Unlock()
	if reads != 0 {
		t.Fatalf("the record was read %d times before the handoff", reads)
	}

	if err := d.RestartToUpdate(nil); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	checks, handoffs := d.trial.calls()
	if want := path + "|0.8.1"; len(checks) != 1 || checks[0] != want || len(handoffs) != 1 || handoffs[0] != want {
		t.Fatalf("checks %q, handoffs %q; want one of each for %q", checks, handoffs, want)
	}
	if d.quits.Load() != 1 || d.host.quits.Load() != 0 {
		t.Fatalf("quit %d times and the framework's %d; want the host's ordinary quit once", d.quits.Load(), d.host.quits.Load())
	}
	if got := d.Availability().RestartingTo; got != "0.8.1" {
		t.Fatalf("RestartingTo = %q, want the handed-off 0.8.1", got)
	}
	if err := d.RestartReady(); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("RestartReady after the handoff = %v, want ErrUpdateBusy", err)
	}
	if err := d.DownloadUpdate(""); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("DownloadUpdate after the handoff = %v, want ErrUpdateBusy", err)
	}
	select {
	case <-d.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the restart watchdog was not armed after the handoff")
	}
}

// TestDesktopTrialRestartsIntoTheDownloadedRelease: a check after the
// download finds a newer release, and the restart still installs what was
// downloaded, by its own version.
func TestDesktopTrialRestartsIntoTheDownloadedRelease(t *testing.T) {
	d := newDesktopTestAppWith(t, []relSpec{
		{tag: "v0.8.2", name: "Newer", withHeadless: true, withChecksum: true},
		{tag: "v0.8.1", name: "Next", withHeadless: true, withChecksum: true},
	})
	d.trial.takesTrial = true
	from := d.rec.mark()
	if err := d.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	if rel, ok := d.rec.awaitAfter(t, "updater:ready", from, 20*time.Second).(*updater.Release); !ok || rel.Version != "0.8.1" {
		t.Fatalf("updater:ready = %+v, want release 0.8.1", rel)
	}
	path := d.updater.handle.DownloadedPath()
	if got, err := d.CheckForUpdate(); err != nil || got.LatestVersion != "0.8.2" {
		t.Fatalf("CheckForUpdate = %+v, %v; want the newer 0.8.2 pending", got, err)
	}
	if err := d.RestartToUpdate(nil); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	if _, handoffs := d.trial.calls(); len(handoffs) != 1 || handoffs[0] != path+"|0.8.1" {
		t.Fatalf("handoffs %q; want the downloaded 0.8.1 at %s", handoffs, path)
	}
}

func TestDesktopTrialReadyLandsAfterTheReleaseIsRecorded(t *testing.T) {
	d := newDesktopTestApp(t)
	d.trial.takesTrial = true
	record := d.deps.Emit
	restarted := make(chan error, 1)
	d.deps.Emit = func(evt eventchan.Event) {
		record(evt)
		if evt.Name() == ReadyChannel.Channel() {
			select {
			case restarted <- d.RestartToUpdate(nil):
			default:
			}
		}
	}
	if _, err := d.CheckForUpdate(); err != nil {
		t.Fatal(err)
	}
	if err := d.DownloadUpdate(""); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-restarted:
		if err != nil {
			t.Fatalf("restarting the instant updater:ready landed = %v, want success", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("updater:ready never arrived; saw %v", d.rec.channels())
	}
	if n := countEvents(d.rec, "updater:ready"); n != 1 {
		t.Fatalf("updater:ready arrived %d times, want once", n)
	}
}

func TestDesktopTrialFailuresKeepTheAppRunning(t *testing.T) {
	d := newDesktopTestApp(t)
	d.download(t)

	d.trial.checkErr = errors.New("not enough free space for the database backup")
	if err := d.RestartToUpdate(nil); err == nil || !strings.Contains(err.Error(), "not enough free space") {
		t.Fatalf("RestartToUpdate with a refused check = %v", err)
	}
	if _, handoffs := d.trial.calls(); len(handoffs) != 0 || d.busySnapshot() || d.quits.Load() != 0 {
		t.Fatalf("a refused check handed off %d, left busy %t, quit %d", len(handoffs), d.busySnapshot(), d.quits.Load())
	}

	d.trial.checkErr = nil
	d.trial.takesTrial = true
	d.trial.handOffErr = errors.New("start the update: exec format error")
	if err := d.RestartToUpdate(nil); err == nil || !strings.Contains(err.Error(), "exec format error") {
		t.Fatalf("RestartToUpdate with a failed handoff = %v", err)
	}
	if d.busySnapshot() || d.quits.Load() != 0 || d.Availability().RestartingTo != "" {
		t.Fatal("a failed handoff left the app busy, quitting or restarting")
	}
	d.refuteExit(t)
	// The update is still ready for another try.
	if err := d.RestartReady(); err != nil {
		t.Fatalf("RestartReady after a failed handoff = %v", err)
	}
}

func TestDesktopTrialLeavesATargetWithoutItToTheFrameworkSwap(t *testing.T) {
	d := newDesktopTestApp(t)
	d.download(t)
	swapped := make(chan struct{}, 1)
	frameworkRestart = func(*updater.Updater, context.Context) error {
		swapped <- struct{}{}
		return nil
	}
	if err := d.RestartToUpdate(nil); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	select {
	case <-swapped:
	default:
		t.Fatal("a target without the trial did not take the framework's swap")
	}
	if _, handoffs := d.trial.calls(); len(handoffs) != 0 || d.quits.Load() != 0 {
		t.Fatalf("the swap also handed off (%d) or quit the host (%d)", len(handoffs), d.quits.Load())
	}

	// A swap that cannot start releases the fence with its error.
	d2 := newDesktopTestApp(t)
	d2.download(t)
	frameworkRestart = func(*updater.Updater, context.Context) error { return errors.New("spawn helper: boom") }
	if err := d2.RestartToUpdate(nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("RestartToUpdate with a failed swap = %v", err)
	}
	if d2.busySnapshot() {
		t.Fatal("a failed swap left the updater busy")
	}
	d2.refuteExit(t)
}

// swapLines captures the standard logger's lines about a framework swap.
// Serial: it replaces the standard logger's output.
func swapLines(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var buf strings.Builder
	previous, flags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previous)
		log.SetFlags(flags)
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		var lines []string
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.HasPrefix(line, "updater: swap") {
				lines = append(lines, line)
			}
		}
		return lines
	}
}

// wantSwapLines fails unless got times each phase of want once, ends with
// one summary, and that summary lists want in order: a name, or
// name:skipped for a phase that did not run.
func wantSwapLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want)+1 {
		t.Fatalf("logged %d lines, want %d phases and a summary:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	var listed []string
	for i, name := range want {
		phase, skipped := strings.CutSuffix(name, ":skipped")
		prefix := "updater: swap to 0.8.1: phase=" + phase + " duration="
		listed = append(listed, phase+":")
		if skipped {
			prefix = "updater: swap to 0.8.1: phase=" + phase + " skipped: "
			listed[i] = name
		}
		if !strings.HasPrefix(got[i], prefix) {
			t.Fatalf("line %d = %q, want %q:\n%s", i, got[i], prefix, strings.Join(got, "\n"))
		}
	}
	summary := got[len(want)]
	_, phases, ok := strings.Cut(summary, " phases=")
	if !strings.HasPrefix(summary, "updater: swap to 0.8.1: summary total=") || !ok {
		t.Fatalf("last line = %q, want the summary:\n%s", summary, strings.Join(got, "\n"))
	}
	entries := strings.Split(strings.Fields(phases)[0], ",")
	if len(entries) != len(listed) {
		t.Fatalf("summary lists %q, want %q", entries, listed)
	}
	for i, entry := range entries {
		if !strings.HasPrefix(entry, listed[i]) {
			t.Fatalf("summary lists %q, want %q", entries, listed)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A target without the trial takes the framework's swap, and the update
// logs that branch as skipped, never failed, then the swap's start, this
// process's shutdown once the host has shut down, and one summary. A swap
// whose shutdown the watchdog cuts short says so, and one that cannot
// start ends with its error and no shutdown.
func TestDesktopSwapWithoutTheTrialLogsItsPhases(t *testing.T) {
	t.Run("swapped", func(t *testing.T) {
		d := newDesktopTestApp(t)
		// The watchdog's own case is below; here the host shuts down first.
		d.deps.RestartWatchdogDelay = time.Hour
		d.download(t)
		lines := swapLines(t)
		frameworkRestart = func(*updater.Updater, context.Context) error { return nil }
		if err := d.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		d.EndRestart(nil)
		d.EndRestart(errors.New("a second end"))
		want := []string{
			"updater: swap to 0.8.1: phase=handoff skipped: 0.8.1 does not apply updates with a trial",
			"updater: swap to 0.8.1: phase=swap duration=",
			"updater: swap to 0.8.1: phase=shutdown duration=",
			"updater: swap to 0.8.1: summary total=",
		}
		got := lines()
		if len(got) != len(want) {
			t.Fatalf("logged %q\nwant %q", got, want)
		}
		for i, prefix := range want {
			if !strings.HasPrefix(got[i], prefix) || strings.Contains(got[i], " failed: ") {
				t.Fatalf("line %d = %q, want %q and no failure", i, got[i], prefix)
			}
		}
		if !strings.Contains(got[3], "phases=handoff:skipped,swap:") || !strings.Contains(got[3], ",shutdown:") ||
			!strings.HasSuffix(got[3], " outcome=swapped") {
			t.Fatalf("summary = %q", got[3])
		}
	})
	t.Run("the watchdog ends the shutdown", func(t *testing.T) {
		d := newDesktopTestApp(t)
		d.download(t)
		lines := swapLines(t)
		frameworkRestart = func(*updater.Updater, context.Context) error { return nil }
		if err := d.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		select {
		case <-d.exited:
		case <-time.After(5 * time.Second):
			t.Fatal("the restart watchdog did not fire")
		}
		d.EndRestart(nil)
		got := strings.Join(lines(), "\n")
		if strings.Count(got, "phase=shutdown duration=") != 1 ||
			!strings.Contains(got, "phase=shutdown duration=") || !strings.Contains(got, "failed: the shutdown did not finish within 50ms") ||
			strings.Count(got, "summary total=") != 1 || !strings.Contains(got, "outcome=error") {
			t.Fatalf("logged:\n%s\nwant the shutdown failed once and one summary", got)
		}
	})
	// The framework's Restart quits the host before it returns, so the app
	// loop can end the swap first; the summary still comes last and lists
	// the swap.
	t.Run("the app loop ends before Restart returns", func(t *testing.T) {
		d := newDesktopTestApp(t)
		d.deps.RestartWatchdogDelay = time.Hour
		d.download(t)
		lines := swapLines(t)
		frameworkRestart = func(*updater.Updater, context.Context) error {
			d.EndRestart(nil)
			return nil
		}
		if err := d.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		d.EndRestart(nil)
		wantSwapLines(t, lines(), "handoff:skipped", "swap")
	})
	// The host's shutdown callback begins the shutdown inside Restart, and
	// the app loop ends it there or later, while the code after Restart
	// runs: the shutdown is timed from the callback, once.
	for _, tc := range []struct {
		name string
		// during is what the host does before Restart returns.
		during func(d *desktopTestApp, ended *sync.WaitGroup)
	}{
		{"the app loop ends after Restart returns", func(d *desktopTestApp, _ *sync.WaitGroup) {
			d.RestartQuitting()
		}},
		{"the app loop ends before Restart returns", func(d *desktopTestApp, _ *sync.WaitGroup) {
			d.RestartQuitting()
			d.EndRestart(nil)
		}},
		{"the app loop ends while Restart returns", func(d *desktopTestApp, ended *sync.WaitGroup) {
			d.RestartQuitting()
			ended.Add(1)
			go func() {
				defer ended.Done()
				d.EndRestart(nil)
			}()
		}},
	} {
		t.Run("the shutdown callback runs inside Restart; "+tc.name, func(t *testing.T) {
			d := newDesktopTestApp(t)
			d.deps.RestartWatchdogDelay = time.Hour
			d.download(t)
			lines := swapLines(t)
			var ended sync.WaitGroup
			frameworkRestart = func(*updater.Updater, context.Context) error {
				tc.during(d, &ended)
				return nil
			}
			if err := d.RestartToUpdate(nil); err != nil {
				t.Fatalf("RestartToUpdate: %v", err)
			}
			ended.Wait()
			d.EndRestart(nil)
			d.RestartQuitting()
			wantSwapLines(t, lines(), "handoff:skipped", "swap", "shutdown")
		})
	}
	t.Run("the swap cannot start", func(t *testing.T) {
		d := newDesktopTestApp(t)
		d.download(t)
		lines := swapLines(t)
		frameworkRestart = func(*updater.Updater, context.Context) error { return errors.New("spawn helper: boom") }
		if err := d.RestartToUpdate(nil); err == nil {
			t.Fatal("RestartToUpdate succeeded without its helper")
		}
		d.EndRestart(nil)
		got := strings.Join(lines(), "\n")
		if !strings.Contains(got, "phase=swap duration=") || !strings.Contains(got, "failed: spawn helper: boom") ||
			strings.Contains(got, "phase=shutdown") || strings.Count(got, "summary total=") != 1 ||
			!strings.Contains(got, "outcome=error") {
			t.Fatalf("logged:\n%s\nwant the swap failed, no shutdown and one summary", got)
		}
	})
}

func TestReportUnsuccessfulUpdateIsTheBootNotice(t *testing.T) {
	d := newDesktopTestApp(t)
	d.ReportUnsuccessfulUpdate("0.8.1", "the trial exited with exit status 3.")
	want := "Update to 0.8.1 didn't apply: the trial exited with exit status 3. Still running 0.8.0."
	if got := d.ApplyFailure(); got != want {
		t.Fatalf("ApplyFailure = %q, want %q", got, want)
	}
	if got := d.Availability().LastApplyFailure; got != want {
		t.Fatalf("LastApplyFailure = %q", got)
	}
}

func TestConfigureDesktopTrialNeedsAConfiguredDesktopUpdater(t *testing.T) {
	if err := New("0.8.0", Deps{}).ConfigureDesktopTrial(&fakeDesktopTrial{}, func() {}); !errors.Is(err, ErrUpdatesUnsupported) {
		t.Fatalf("an unconfigured updater = %v, want ErrUpdatesUnsupported", err)
	}
	d := newDesktopTestApp(t)
	if err := d.ConfigureDesktopTrial(nil, func() {}); err == nil {
		t.Fatal("a trial without a handoff was accepted")
	}
}

// configureDesktopTestService wires a desktop test updater against srv and
// registers staging cleanup on t. When withTrial is true it also installs a
// taking fakeDesktopTrial.
func configureDesktopTestService(t *testing.T, svc *Service, host updater.Host, srv *httptest.Server, withTrial bool) *updater.Updater {
	t.Helper()
	up := updater.New(host)
	t.Cleanup(func() { _ = up.DiscardStaging() })
	if err := svc.Configure(up, Config{
		CurrentVersion: "0.8.0", Platform: headlessPlatform, Arch: headlessArch,
		Repository: testRepo, ChecksumAsset: "SHASUMS256", BaseURL: srv.URL, HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if withTrial {
		trial := &fakeDesktopTrial{takesTrial: true}
		if err := svc.ConfigureDesktopTrial(trial, func() {}); err != nil {
			t.Fatalf("ConfigureDesktopTrial: %v", err)
		}
	}
	return up
}

func listFrameworkStagingDirs() map[string]struct{} {
	out := make(map[string]struct{})
	var roots []string
	if exe, err := os.Executable(); err == nil {
		roots = append(roots, filepath.Dir(exe))
	}
	if tmp := os.TempDir(); tmp != "" {
		roots = append(roots, tmp)
	}
	for _, root := range roots {
		matches, _ := filepath.Glob(filepath.Join(root, "wails-update-*"))
		for _, m := range matches {
			out[m] = struct{}{}
		}
	}
	return out
}

func TestRestartQuittingDiscardsAbandonedStagingAndPreservesHandoff(t *testing.T) {
	t.Run("ordinary quit removes abandoned staging and fences new downloads", func(t *testing.T) {
		d := newDesktopTestApp(t)
		d.download(t)
		stagedPath := d.updater.handle.DownloadedPath()
		if stagedPath == "" {
			t.Fatal("DownloadedPath is empty after download")
		}
		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("staged payload missing before quit: %v", err)
		}

		d.RestartQuitting()

		if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
			t.Fatalf("staged payload still exists after ordinary quit: err=%v", err)
		}
		if err := d.RestartReady(); !errors.Is(err, ErrUpdateNotReady) {
			t.Fatalf("RestartReady after ordinary quit = %v, want ErrUpdateNotReady", err)
		}
		if err := d.DownloadUpdate("v0.8.1"); !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("DownloadUpdate after Shutdown = %v, want ErrShuttingDown", err)
		}
	})

	t.Run("ordinary quit cancels in-flight download and leaves no staging directory", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		beforeDirs := listFrameworkStagingDirs()

		downloadStarted := make(chan struct{}, 1)
		downloadAborted := make(chan struct{}, 1)
		inner := newMockGitHub(t, []relSpec{
			{tag: "v0.8.1", name: "Next", withHeadless: true, withChecksum: true},
		}, sumsForHeadless)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/assets/headless/v0.8.1" {
				w.Header().Set("Content-Length", "100000")
				_, _ = w.Write(headlessAssetBytes[:1])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				select {
				case downloadStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case downloadAborted <- struct{}{}:
				default:
				}
				return
			}
			inner.Config.Handler.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		svc := New("0.8.0", Deps{})
		host := &desktopTestHost{service: svc}
		up := configureDesktopTestService(t, svc, host, srv, false)
		if _, err := svc.CheckForUpdate(); err != nil {
			t.Fatalf("CheckForUpdate: %v", err)
		}
		if err := svc.DownloadUpdate(""); err != nil {
			t.Fatalf("DownloadUpdate: %v", err)
		}
		select {
		case <-downloadStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for download request to start")
		}

		// Shutdown must cancel the in-flight download, join its goroutine, and
		// leave zero staging directories behind.
		svc.Shutdown()
		select {
		case <-downloadAborted:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight HTTP download was not cancelled by Shutdown")
		}
		if got := up.DownloadedPath(); got != "" {
			t.Fatalf("DownloadedPath after cancelled shutdown = %q, want empty", got)
		}
		for dir := range listFrameworkStagingDirs() {
			if _, existed := beforeDirs[dir]; !existed {
				t.Fatalf("staging dir %s leaked after quit during in-flight download", dir)
			}
		}
	})

	t.Run("desktop trial handoff moves payload and discards empty framework staging dir", func(t *testing.T) {
		d := newDesktopTestApp(t)
		d.download(t)
		stagedPath := d.updater.handle.DownloadedPath()
		stagingDir := filepath.Dir(stagedPath)
		movedTarget := filepath.Join(t.TempDir(), "staged-update")
		d.trial.takesTrial = true
		d.trial.onHandOff = func(path, _ string) error {
			// Copy and remove instead of os.Rename because Wails stages next to
			// the test binary while t.TempDir() can live on a different mount.
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := os.WriteFile(movedTarget, raw, 0o600); err != nil {
				return err
			}
			return os.Remove(path)
		}
		if err := d.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
			t.Fatalf("empty framework staging dir %s still exists after handoff: err=%v", stagingDir, err)
		}

		d.RestartQuitting()

		if _, err := os.Stat(movedTarget); err != nil {
			t.Fatalf("RestartQuitting removed handed-off payload: %v", err)
		}
	})

	t.Run("framework swap keeps staging intact across RestartQuitting", func(t *testing.T) {
		d := newDesktopTestApp(t)
		d.download(t)
		stagedPath := d.updater.handle.DownloadedPath()
		d.trial.takesTrial = false
		frameworkRestart = func(*updater.Updater, context.Context) error { return nil }
		if err := d.RestartToUpdate(nil); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}

		d.RestartQuitting()

		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("RestartQuitting removed payload owned by framework swap: %v", err)
		}
	})
}

func TestDesktopHandOffLostPayloadInvalidatesReadiness(t *testing.T) {
	d := newDesktopTestApp(t)
	d.download(t)
	stagedPath := d.updater.handle.DownloadedPath()
	stagingDir := filepath.Dir(stagedPath)
	d.trial.takesTrial = true
	d.trial.onHandOff = func(path, _ string) error {
		// Simulate HandOff moving the payload out and then failing to restore it.
		_ = os.Remove(path)
		return errors.New("start failed (restore downloaded update: permission denied)")
	}

	err := d.RestartToUpdate(nil)
	if err == nil || !strings.Contains(err.Error(), "restore downloaded update") {
		t.Fatalf("RestartToUpdate = %v, want wrapped restore error", err)
	}
	if err := d.RestartReady(); !errors.Is(err, ErrUpdateNotReady) {
		t.Fatalf("RestartReady after lost payload = %v, want ErrUpdateNotReady", err)
	}
	if got := d.updater.handle.DownloadedPath(); got != "" {
		t.Fatalf("DownloadedPath after lost payload = %q, want empty", got)
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Fatalf("staging dir %s still exists after unrecoverable handoff failure: err=%v", stagingDir, err)
	}
}

func TestDownloadEmitsTerminalErrorWhenDiscardStagingFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory chmod 0500 read-only guard requires non-root Unix")
	}
	d := newDesktopTestApp(t)
	d.download(t)
	stagedPath := d.updater.handle.DownloadedPath()
	stagingDir := filepath.Dir(stagedPath)
	// Make the staging directory read-only so Wails' pre-download discardStaging
	// fails to remove the file inside it and returns an error without EventError.
	if err := os.Chmod(stagingDir, 0o500); err != nil {
		t.Fatalf("chmod stagingDir 0500: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(stagingDir, 0o700)
		_ = d.updater.handle.DiscardStaging()
	})

	from := d.rec.mark()
	if err := d.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate: %v", err)
	}
	raw := d.rec.awaitAfter(t, "updater:error", from, 5*time.Second)
	info, ok := raw.(updater.ErrorInfo)
	if !ok || info.Message == "" {
		t.Fatalf("updater:error payload = %#v, want non-empty ErrorInfo", raw)
	}
	if status := d.Status(); status.Phase != "error" {
		t.Fatalf("Status().Phase = %q, want \"error\"", status.Phase)
	}
	if d.busySnapshot() {
		t.Fatal("busy fence stayed set after failed discardStaging")
	}
}

// asyncInstallingTestHost models Wails' per-event-name async mailboxes by
// delaying EventInstalling behind a caller-controlled gate while letting all
// other events through immediately.
type asyncInstallingTestHost struct {
	desktopTestHost
	installingEntered chan struct{}
	releaseInstalling chan struct{}
	installingDone    chan struct{}
}

func (h *asyncInstallingTestHost) Emit(name string, data ...any) bool {
	var payload any
	if len(data) > 0 {
		payload = data[0]
	}
	if name == updater.EventInstalling {
		go func() {
			defer close(h.installingDone)
			select {
			case h.installingEntered <- struct{}{}:
			default:
			}
			<-h.releaseInstalling
			h.service.ForwardFrameworkEvent(name, payload)
		}()
		return true
	}
	h.service.ForwardFrameworkEvent(name, payload)
	return true
}

func TestDesktopLateInstallingCannotOverwriteReady(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withTrial bool
	}{
		{"desktop trial", true},
		{"frontend-only desktop", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			srv := newMockGitHub(t, []relSpec{
				{tag: "v0.8.1", name: "Next", withHeadless: true, withChecksum: true},
			}, sumsForHeadless)
			svc := New("0.8.0", Deps{})
			rec := newEventRecorder(svc)
			host := &asyncInstallingTestHost{
				desktopTestHost:   desktopTestHost{service: svc},
				installingEntered: make(chan struct{}, 1),
				releaseInstalling: make(chan struct{}),
				installingDone:    make(chan struct{}),
			}
			configureDesktopTestService(t, svc, host, srv, tc.withTrial)
			if _, err := svc.CheckForUpdate(); err != nil {
				t.Fatalf("CheckForUpdate: %v", err)
			}
			from := rec.mark()
			if err := svc.DownloadUpdate(""); err != nil {
				t.Fatalf("DownloadUpdate: %v", err)
			}

			// Wait until Installing is held in its async goroutine AND Ready has
			// already landed on the transport bus.
			select {
			case <-host.installingEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for EventInstalling to be intercepted")
			}
			rec.awaitAfter(t, "updater:ready", from, 10*time.Second)

			// Release the older Installing callback after completion.
			close(host.releaseInstalling)
			select {
			case <-host.installingDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for delayed EventInstalling goroutine to finish")
			}

			if got := svc.Status().Phase; got != "ready" {
				t.Fatalf("Status().Phase after late Installing = %q, want \"ready\"", got)
			}
			if err := svc.RestartReady(); err != nil {
				t.Fatalf("RestartReady after late Installing = %v, want nil", err)
			}
			channels := rec.channels()
			readyIdx := -1
			for i, ch := range channels {
				if ch == "updater:ready" {
					readyIdx = i
				} else if readyIdx >= 0 && ch == "updater:installing" {
					t.Fatalf("stale updater:installing emitted after updater:ready in %v", channels)
				}
			}
			if readyIdx < 0 {
				t.Fatalf("missing updater:ready in %v", channels)
			}
		})
	}
}

func TestRestartQuittingAbortsBlockedReleaseCheckPromptly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(t *testing.T, svc *Service) (done <-chan struct{})
	}{
		{
			name: "passive CheckForUpdate blocked on release feed",
			start: func(_ *testing.T, svc *Service) <-chan struct{} {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = svc.CheckForUpdate()
				}()
				return done
			},
		},
		{
			name: "by-tag DownloadUpdate blocked on release feed",
			start: func(t *testing.T, svc *Service) <-chan struct{} {
				done := make(chan struct{})
				if err := svc.DownloadUpdate("v0.8.1"); err != nil {
					t.Fatalf("DownloadUpdate: %v", err)
				}
				close(done)
				return done
			},
		},
		{
			name: "ListReleases blocked on release feed",
			start: func(_ *testing.T, svc *Service) <-chan struct{} {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = svc.ListReleases()
				}()
				return done
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqStarted := make(chan struct{}, 1)
			reqAborted := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case reqStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case reqAborted <- struct{}{}:
				default:
				}
			}))
			t.Cleanup(srv.Close)

			svc := New("0.8.0", Deps{})
			configureDesktopTestService(t, svc, &desktopTestHost{service: svc}, srv, false)

			opDone := tc.start(t, svc)
			select {
			case <-reqStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for metadata request to reach server")
			}

			quitDone := make(chan struct{})
			go func() {
				svc.RestartQuitting()
				close(quitDone)
			}()

			select {
			case <-quitDone:
			case <-time.After(2 * time.Second):
				t.Fatal("RestartQuitting stalled waiting on blocked release metadata check")
			}
			select {
			case <-reqAborted:
			case <-time.After(2 * time.Second):
				t.Fatal("blocked metadata HTTP request was not aborted by RestartQuitting")
			}
			select {
			case <-opDone:
			case <-time.After(2 * time.Second):
				t.Fatal("background check did not unwind after RestartQuitting")
			}
		})
	}
}

// Shutdown joins a download in flight up to the moment its busy fence
// drops, and refuses every later one. The download's continuation runs
// after that moment, so a continuation that shuts the service down, as a
// restart does, does not wait for itself.
func TestShutdownJoinsTheDownloadWhoseContinuationShutsDown(t *testing.T) {
	reqStarted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case reqStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	svc := New("0.8.0", Deps{})
	configureDesktopTestService(t, svc, &desktopTestHost{service: svc}, srv, false)

	continued := make(chan struct{})
	if err := svc.DownloadUpdateThen(t.Context(), "v0.8.1", func(bool) {
		svc.Shutdown()
		close(continued)
	}); err != nil {
		t.Fatalf("DownloadUpdateThen: %v", err)
	}
	waitfor.Until(t, "the download's release request", func() bool {
		select {
		case <-reqStarted:
			return true
		default:
			return false
		}
	})

	// The download's exit takes statusMu before it drops busy, and
	// Shutdown never takes it: holding it keeps the download running
	// after Shutdown cancels it, so Shutdown can only return early by not
	// joining it.
	svc.updater.statusMu.Lock()
	held := true
	defer func() {
		if held {
			svc.updater.statusMu.Unlock()
		}
	}()
	shutDown := make(chan struct{})
	go func() {
		svc.Shutdown()
		close(shutDown)
	}()
	returned := func() bool {
		select {
		case <-shutDown:
			return true
		default:
			return false
		}
	}
	waitfor.Until(t, "Shutdown to wait on the download or return", func() bool {
		return svc.updater.downloads.Waiting() || returned()
	})
	if returned() {
		t.Fatal("Shutdown returned while the download it joins still ran")
	}
	if !svc.busySnapshot() {
		t.Fatal("the download dropped its fence while statusMu was held")
	}
	svc.updater.statusMu.Unlock()
	held = false

	waitfor.Until(t, "Shutdown to return once the download ends", returned)
	if svc.busySnapshot() {
		t.Fatal("Shutdown returned before the download it joins dropped its fence")
	}
	waitfor.Until(t, "the continuation's own Shutdown to return", func() bool {
		select {
		case <-continued:
			return true
		default:
			return false
		}
	})
	if err := svc.DownloadUpdate("v0.8.1"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("DownloadUpdate after Shutdown = %v, want ErrShuttingDown", err)
	}
}

func TestDesktopDeferredReadyCannotHideNextDownloadError(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	// Release v0.8.1 downloads cleanly; v0.8.2 fails verification with a wrong
	// SHA-256 so DownloadAndInstall transitions to StateError and emits
	// EventError.
	attempt2Verifying := make(chan struct{}, 1)
	releaseAttempt2 := make(chan struct{})
	srv := newMockGitHub(t, []relSpec{
		{tag: "v0.8.1", name: "Good", withHeadless: true, withChecksum: true},
		{tag: "v0.8.2", name: "Corrupt", withHeadless: true, withChecksum: true},
	}, func(tag string) string {
		if tag == "v0.8.2" {
			select {
			case attempt2Verifying <- struct{}{}:
			default:
			}
			<-releaseAttempt2
			return strings.Repeat("0", 64) + "  " + headlessAssetName + "\n"
		}
		return sumsForHeadless(tag)
	})

	svc := New("0.8.0", Deps{})
	rec := newEventRecorder(svc)
	configureDesktopTestService(t, svc, &desktopTestHost{service: svc}, srv, true)

	// Capture attempt 1's deferred Ready emitter, simulating the window right
	// after attempt 1 dropped busy and before its deferred terminal() ran.
	if err := svc.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate(v0.8.1): %v", err)
	}
	rec.await(t, "updater:ready", 10*time.Second)
	svc.updater.statusMu.Lock()
	attempt1Gen := svc.updater.attemptGen
	svc.updater.statusMu.Unlock()
	staleReady := svc.desktopDownloaded(attempt1Gen, &updater.Release{Version: "0.8.1"})

	// Start attempt 2; while attempt 2 is actively in flight, run attempt 1's
	// deferred Ready. It must be ignored rather than flipping status to "ready"
	// or emitting a stale updater:ready during attempt 2.
	from := rec.mark()
	if err := svc.DownloadUpdate("v0.8.2"); err != nil {
		t.Fatalf("DownloadUpdate(v0.8.2): %v", err)
	}
	select {
	case <-attempt2Verifying:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for attempt 2 to fetch checksums")
	}
	staleReady()
	if got := svc.Status().Phase; got != "downloading" {
		t.Fatalf("Status().Phase after staleReady during attempt 2 = %q, want \"downloading\"", got)
	}
	for _, ch := range rec.channels()[from:] {
		if ch == "updater:ready" {
			t.Fatalf("stale updater:ready emitted during attempt 2: %v", rec.channels()[from:])
		}
	}
	close(releaseAttempt2)

	raw := rec.awaitAfter(t, "updater:error", from, 10*time.Second)
	info, ok := raw.(updater.ErrorInfo)
	if !ok || info.Message == "" {
		t.Fatalf("updater:error payload = %#v, want non-empty ErrorInfo", raw)
	}
	if got := svc.Status().Phase; got != "error" {
		t.Fatalf("Status().Phase = %q, want \"error\"", got)
	}
}

func TestDownloadUpdateWaitsForInFlightReadyPublication(t *testing.T) {
	// Gate attempt 1's updater:ready inside deps.Emit before forwarding to the
	// recorder, then start attempt 2 against a blocked metadata feed. Attempt 2
	// must not return until attempt 1's Ready has finished publishing so clients
	// never receive attempt 1's Ready after DownloadUpdate(v0.8.2) succeeds.
	inner := newMockGitHub(t, []relSpec{
		{tag: "v0.8.1", name: "Good", withHeadless: true, withChecksum: true},
		{tag: "v0.8.2", name: "Next", withHeadless: true, withChecksum: true},
	}, sumsForHeadless)

	blockMeta := make(chan struct{})
	t.Cleanup(func() { close(blockMeta) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/"+testRepo+"/releases/tags/v0.8.2" {
			select {
			case <-blockMeta:
			case <-r.Context().Done():
			}
			http.Error(w, "blocked", http.StatusGatewayTimeout)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	readyEntered := make(chan struct{}, 1)
	releaseReady := make(chan struct{})
	var (
		tlMu     sync.Mutex
		timeline []string
	)
	recordStep := func(step string) {
		tlMu.Lock()
		timeline = append(timeline, step)
		tlMu.Unlock()
	}

	svc := New("0.8.0", Deps{
		Emit: func(evt eventchan.Event) {
			if evt.Name() == eventchan.UpdaterReady {
				select {
				case readyEntered <- struct{}{}:
				default:
				}
				<-releaseReady
				recordStep("ready")
			}
		},
	})
	configureDesktopTestService(t, svc, &desktopTestHost{service: svc}, srv, true)
	t.Cleanup(svc.Shutdown)

	if err := svc.DownloadUpdate("v0.8.1"); err != nil {
		t.Fatalf("DownloadUpdate(v0.8.1): %v", err)
	}
	select {
	case <-readyEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for attempt 1 Ready to enter Emit")
	}

	admitted2 := make(chan error, 1)
	go func() {
		err := svc.DownloadUpdate("v0.8.2")
		recordStep("admitted2")
		admitted2 <- err
	}()

	// Attempt 2 must wait while attempt 1's Ready is mid-publication.
	select {
	case err := <-admitted2:
		t.Fatalf("DownloadUpdate(v0.8.2) returned (%v) before attempt 1 Ready finished publishing", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseReady)
	select {
	case err := <-admitted2:
		if err != nil {
			t.Fatalf("DownloadUpdate(v0.8.2): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DownloadUpdate(v0.8.2) did not return after Ready finished publishing")
	}

	tlMu.Lock()
	got := append([]string(nil), timeline...)
	tlMu.Unlock()
	if len(got) != 2 || got[0] != "ready" || got[1] != "admitted2" {
		t.Fatalf("timeline = %v, want [ready admitted2]", got)
	}
}

// DownloadUpdateThen runs then once the download ended and its terminal
// event was published, and not for a download it refused. A canceled
// download still runs it, and leaves nothing to restart into.
func TestDownloadUpdateThenRunsAfterTheTerminalEvent(t *testing.T) {
	d := newDesktopTestApp(t)
	ran := make(chan bool, 2)
	then := func(ready bool) {
		events := d.rec.channels()
		ran <- ready && len(events) > 0 && events[len(events)-1] == "updater:ready"
	}
	if err := d.DownloadUpdateThen(t.Context(), "v0.8.1", then); err != nil {
		t.Fatalf("DownloadUpdateThen: %v", err)
	}
	if err := d.DownloadUpdateThen(t.Context(), "v0.8.1", then); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("a second download = %v, want ErrUpdateBusy", err)
	}
	select {
	case afterReady := <-ran:
		if !afterReady {
			t.Fatalf("then ran before updater:ready: %v", d.rec.channels())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("then never ran")
	}
	select {
	case <-ran:
		t.Fatal("then ran for the refused download")
	case <-time.After(100 * time.Millisecond):
	}
	if err := d.RestartReady(); err != nil {
		t.Fatalf("RestartReady after the download = %v", err)
	}

	// A download that fails, or is canceled, is not ready, though the
	// earlier one still is.
	for _, tc := range []struct {
		name string
		tag  string
		ctx  func() context.Context
	}{
		{"failed", "v9.9.9", t.Context},
		{"canceled", "v0.8.1", func() context.Context {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx
		}},
	} {
		result := make(chan bool, 1)
		if err := d.DownloadUpdateThen(tc.ctx(), tc.tag, func(ready bool) { result <- ready }); err != nil {
			t.Fatalf("%s: DownloadUpdateThen: %v", tc.name, err)
		}
		select {
		case ready := <-result:
			if ready {
				t.Fatalf("a %s download reported ready", tc.name)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("then never ran for the %s download", tc.name)
		}
	}
}

// LatestVersion is the newer release the last check that ran found, and a
// check that fails keeps it.
func TestLatestVersionFollowsTheChecksThatRan(t *testing.T) {
	d := newDesktopTestApp(t)
	if got := d.LatestVersion(); got != "" {
		t.Fatalf("LatestVersion before a check = %q", got)
	}
	if _, err := d.CheckForUpdate(); err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if got := d.LatestVersion(); got != "0.8.1" {
		t.Fatalf("LatestVersion = %q, want 0.8.1", got)
	}
	d.CancelActiveOps() // every later check fails at once
	if availability, err := d.CheckForUpdate(); err != nil || availability.CheckError == "" {
		t.Fatalf("CheckForUpdate after cancel = %+v, %v; want a failed check", availability, err)
	}
	if got := d.LatestVersion(); got != "0.8.1" {
		t.Fatalf("a failed check changed LatestVersion to %q", got)
	}
}

// A download its caller cancels is abandoned, not failed: no updater:error
// reaches a client, whether the framework's transfer or the tag's resolve
// was cut, and the status returns to rest for the caller to report.
func TestACanceledDownloadPublishesNoError(t *testing.T) {
	d := newDesktopTestApp(t)
	if _, err := d.CheckForUpdate(); err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	for _, tag := range []string{"", "v0.8.1"} {
		from := d.rec.mark()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		result := make(chan bool, 1)
		if err := d.DownloadUpdateThen(ctx, tag, func(ready bool) { result <- ready }); err != nil {
			t.Fatalf("tag %q: DownloadUpdateThen: %v", tag, err)
		}
		select {
		case ready := <-result:
			if ready {
				t.Fatalf("tag %q: a canceled download reported ready", tag)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("tag %q: then never ran", tag)
		}
		for _, channel := range d.rec.channels()[from:] {
			if channel == "updater:error" {
				t.Fatalf("tag %q: a canceled download published updater:error: %v", tag, d.rec.channels()[from:])
			}
		}
		if status := d.Status(); status.Phase != "" || status.ErrorMessage != "" {
			t.Fatalf("tag %q: status after the cancel = %+v, want rest", tag, status)
		}
	}
}
