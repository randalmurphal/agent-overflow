//go:build darwin && cgo && !ios && !server && !nogui

package browser

import (
	"context"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// holdDownloadEvents stops the engine's download reports from reaching the
// Manager until the answered release runs, as a busy event queue would.
func holdDownloadEvents(t *testing.T, manager *Manager) (release func()) {
	t.Helper()
	engine, ok := manager.engine.(*wkEngine)
	if !ok {
		t.Fatalf("the manager runs %T, not WKWebView", manager.engine)
	}
	gate := make(chan struct{})
	engine.downloadEvents.Go(func() { <-gate })
	return func() { close(gate) }
}

// Engine selection is the one part of the WKWebView engine that can be proven
// without a window, and it is the part that decides what every OTHER
// environment gets: no window means NO engine, which is what keeps
// `--connect`, the harness, and `go test` itself off an in-process one.
// The windowless half of that rule is tag-free, in manager_test.go.

func TestNativeEngineNeedsAWindowToExist(t *testing.T) {
	if engine := newNativeEngine(t.Context(), t.TempDir(), ManagerOptions{}, engineEvents{}); engine != nil {
		t.Fatal("without a window provider there must be no native engine at all")
	}
}

func TestNativeEngineRefusesToStartBeforeTheWindowExists(t *testing.T) {
	// The provider exists from boot but answers nil until the app loop has
	// created the window. Starting then must fail cleanly — never reach AppKit,
	// and never leave the engine reporting itself as running.
	engine := newNativeEngine(t.Context(), t.TempDir(), ManagerOptions{
		NativeWindow: func() unsafe.Pointer { return nil },
	}, engineEvents{})
	if engine == nil {
		t.Fatal("a window provider must select the native engine")
	}
	err := engine.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("start error = %v", err)
	}
	if engine.Running() {
		t.Fatal("a failed start must not report the engine as running")
	}
	// Stop is the shutdown path and must be safe on an engine that never
	// started, because that is exactly the state a failed boot leaves.
	engine.Stop()
	engine.Interrupt()
}

func TestNativeEngineRefusesProfilesWhileStopped(t *testing.T) {
	engine := newNativeEngine(t.Context(), t.TempDir(), ManagerOptions{
		NativeWindow: func() unsafe.Pointer { return nil },
	}, engineEvents{})
	if engine == nil {
		return
	}
	if _, err := engine.NewProfile(context.Background(), profileOptions{Jar: jarKey(t.TempDir()), Ephemeral: true}); err == nil {
		t.Fatal("a profile on a stopped engine must be an error, not a live session")
	}
}

// A popup loads the moment WebKit creates it, before the Manager adopts it,
// so the glue names its opener's page for its first navigations
// (ao_view_policy_page_id). Every navigation answers with the policy of the
// page named: its own once adopted, its opener's before. A page that is gone,
// or a view with none, refuses.
func TestWKNavigationPolicyIsThePagesOrItsOpeners(t *testing.T) {
	const (
		inside  = "file:///Users/dev/repo/index.html"
		outside = "file:///Users/dev/secret.txt"
	)
	page := &wkPage{id: wkPageSeq.Add(1), hooks: pageHooks{Allow: func(url string) bool { return url == inside }}}
	wkPageByID.Store(page.id, page)
	t.Cleanup(func() { wkPageByID.Delete(page.id) })
	closedPage := wkPageSeq.Add(1)

	for _, tc := range []struct {
		name   string
		pageID uint64
		url    string
		want   bool
	}{
		{"a page or a popup's opener allows its workspace's file", page.id, inside, true},
		{"a page or a popup's opener refuses a file outside it", page.id, outside, false},
		{"a closed page or opener refuses", closedPage, inside, false},
		{"a view with no page and no opener refuses", 0, inside, false},
	} {
		if got := wkNavigationAllowed(tc.pageID, tc.url); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// holdPopupAdoption makes the Manager adopt each popup only after hold
// (heldAdoption). Call it before the Manager opens a page.
func holdPopupAdoption(manager *Manager, hold time.Duration) {
	manager.engine.(*wkEngine).events.PopupOpened = heldAdoption(manager, hold)
}

func TestWKCaptureFramePreservesScaleAndTopAnchor(t *testing.T) {
	// Presented 1:1 in a bottom-left AppKit clip view: growing height to the
	// full document keeps the top edge (y + h = 400) fixed and extends downward.
	x, y, w, h := wkCaptureFrame(0, 0, 800, 400, 800, 400, 800, 2000, true, false)
	if x != 0 || y != -1600 || w != 800 || h != 2000 {
		t.Fatalf("presented 1:1 = (%v, %v, %v, %v), want (0, -1600, 800, 2000)", x, y, w, h)
	}
	// Presented at 0.5x scale (1280x720 fitted into 640x360 at origin 10, 20):
	// expanding to 1280x2880 preserves 0.5x scale (640x1440) and top edge 380.
	x, y, w, h = wkCaptureFrame(10, 20, 640, 360, 1280, 720, 1280, 2880, true, false)
	if x != 10 || y != -1060 || w != 640 || h != 1440 {
		t.Fatalf("presented scaled = (%v, %v, %v, %v), want (10, -1060, 640, 1440)", x, y, w, h)
	}
	// Flipped (top-left) container keeps origin.y unchanged.
	x, y, w, h = wkCaptureFrame(10, 20, 640, 360, 1280, 720, 1280, 2880, true, true)
	if x != 10 || y != 20 || w != 640 || h != 1440 {
		t.Fatalf("presented flipped = (%v, %v, %v, %v), want (10, 20, 640, 1440)", x, y, w, h)
	}
	// Parked view takes the target size directly at its slot origin.
	x, y, w, h = wkCaptureFrame(0, 730, 1280, 720, 1280, 720, 1280, 3000, false, false)
	if x != 0 || y != 730 || w != 1280 || h != 3000 {
		t.Fatalf("parked = (%v, %v, %v, %v), want (0, 730, 1280, 3000)", x, y, w, h)
	}
}

func checkWKCaptureRestoreModes(t *testing.T) {
	t.Helper()
	cases := []struct {
		name               string
		mode               int
		x, y, w, h, bw, bh float64
	}{
		{"single expand and restore", 0, 10, 20, 640, 360, 1280, 720},
		{"nested overlapping captures", 1, 10, 20, 640, 360, 1280, 720},
		{"intervening placement skips stale restore", 2, 0, 0, 800, 600, 1280, 720},
		{"viewport resize mid-capture uses base frame", 3, 10, 20, 640, 360, 1000, 600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x, y, w, h, bw, bh := wkExerciseCaptureRestore(tc.mode)
			near := func(a, b float64) bool { return math.Abs(a-b) < 1e-6 }
			if !near(x, tc.x) || !near(y, tc.y) || !near(w, tc.w) || !near(h, tc.h) || !near(bw, tc.bw) || !near(bh, tc.bh) {
				t.Fatalf("got frame=(%v,%v,%v,%v) bounds=(%v,%v), want frame=(%v,%v,%v,%v) bounds=(%v,%v)",
					x, y, w, h, bw, bh, tc.x, tc.y, tc.w, tc.h, tc.bw, tc.bh)
			}
		})
	}
}

// TestWKCaptureRestoreExercisesMRCLifetime drives ao_capture_begin and
// ao_capture_end across drained autorelease pools, both in-process and in a
// subprocess with NSZombieEnabled=YES so any MRC use-after-free of the saved
// frame NSValue traps deterministically.
func TestWKCaptureRestoreExercisesMRCLifetime(t *testing.T) {
	if os.Getenv("AO_WK_ZOMBIE_CHILD") == "1" {
		checkWKCaptureRestoreModes(t)
		return
	}
	checkWKCaptureRestoreModes(t)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWKCaptureRestoreExercisesMRCLifetime$", "-test.v")
	cmd.Env = append(os.Environ(), "AO_WK_ZOMBIE_CHILD=1", "NSZombieEnabled=YES")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("NSZombieEnabled=YES child failed: %v\n%s", err, out)
	}
}
