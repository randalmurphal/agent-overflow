//go:build darwin && cgo && !ios && !server && !nogui

package uiwindow

import (
	"fmt"
	"net"
	"os"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"agent-overflow/internal/ownedtemp"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/uiwindow/internal/undoprobe"
)

// nativeWindowEnv gates the tests that create real, hidden Wails windows
// with WKWebViews:
//
//	AO_NATIVE_WINDOW_SMOKE=1 make go-test GO_TEST_PKGS=./internal/uiwindow GO_TEST_FLAGS='-run TestNative -count=1'
//
// The app never activates and its windows are hidden or transparent, so the
// run takes no focus and shows nothing, but it needs a macOS login session.
const nativeWindowEnv = "AO_NATIVE_WINDOW_SMOKE"

// nativeWindows are the windows the gated run creates through New: one
// before App.Run, which Wails creates later on its own goroutine, and one
// from ApplicationStarted, which Wails creates inside New.
var nativeWindows struct {
	app                 *application.App
	beforeRun, afterRun *application.WebviewWindow
}

// textareaPage is the composer's shape: one textarea taking edits.
const textareaPage = `<!doctype html><title>undo</title><textarea></textarea>`

func TestMain(m *testing.M) {
	if os.Getenv(nativeWindowEnv) != "1" {
		os.Exit(m.Run())
	}
	os.Exit(runNativeWindows(m))
}

// runNativeWindows runs the tests beside an application loop that owns the
// main thread, and exits the process when they end.
func runNativeWindows(m *testing.M) int {
	// WebKit's helper processes can still be writing into the home when the
	// tests end, so its removal may fail; a later run's Sweep removes it.
	const homePrefix = "ao-uiwindow-native-"
	if err := ownedtemp.Sweep("", homePrefix); err != nil {
		fmt.Fprintf(os.Stderr, "native window smoke: sweep earlier homes: %v\n", err)
	}
	home, releaseHome, err := ownedtemp.Make("", homePrefix)
	if err != nil {
		fmt.Fprintf(os.Stderr, "native window smoke: %v\n", err)
		return 1
	}
	// WKWebView's default data store lives under the user's home; keep it
	// in the temporary one.
	for _, name := range []string{"HOME", "CFFIXED_USER_HOME"} {
		if err := os.Setenv(name, home); err != nil {
			fmt.Fprintf(os.Stderr, "native window smoke: %v\n", err)
			return 1
		}
	}
	// The window created after Run loads from a server that never answers,
	// so no navigation commits in it and only New's direct call can bound it.
	stalled, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "native window smoke: %v\n", err)
		return 1
	}
	var held sync.WaitGroup
	held.Add(1)
	go func() {
		defer held.Done()
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for {
			c, err := stalled.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()

	app := application.New(application.Options{
		Name: fmt.Sprintf("ao-uiwindow-native-%d", os.Getpid()),
		// An isolated harness window's policy (webviewShell.applicationOptions):
		// Wails activates only a regular app.
		Mac: application.MacOptions{ActivationPolicy: application.ActivationPolicyAccessory},
	})
	nativeWindows.app = app
	nativeWindows.beforeRun = New(app, application.WebviewWindowOptions{
		Title: "undo before run", Width: 400, Height: 300, Hidden: true, HTML: textareaPage,
	})
	var started sync.Once
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		started.Do(func() {
			nativeWindows.afterRun = New(app, application.WebviewWindowOptions{
				Title: "undo after run", Width: 400, Height: 300, Hidden: true,
				URL: "http://" + stalled.Addr().String() + "/",
			})
			go func() {
				code := m.Run()
				if err := stalled.Close(); err != nil {
					fmt.Fprintf(os.Stderr, "native window smoke: close stalled listener: %v\n", err)
					code = 1
				}
				held.Wait()
				if err := releaseHome(); err != nil {
					fmt.Fprintf(os.Stderr, "native window smoke: remove %s (a later run sweeps it): %v\n", home, err)
				}
				// Exit here rather than quit the loop: quitting can end the
				// process with its own status, which would hide a failure.
				os.Exit(code)
			}()
		})
	})
	if err := app.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "native window smoke: %v\n", err)
	}
	return 1
}

// nativeWindow answers the gated run's window, skipping t without the gate.
func nativeWindow(t *testing.T, window *application.WebviewWindow) unsafe.Pointer {
	t.Helper()
	_ = os.Getenv(nativeWindowEnv)
	if window == nil {
		t.Skipf("set %s=1 to drive real WKWebView windows", nativeWindowEnv)
	}
	var native unsafe.Pointer
	waitfor.Until(t, "the window's NSWindow", onMain(func() bool {
		native = window.NativeWindow()
		return native != nil
	}))
	return native
}

// onMain answers cond evaluated on the AppKit main thread.
func onMain(cond func() bool) func() bool {
	return func() bool { return application.InvokeSyncWithResult(cond) }
}

func TestNativeUndoBoundOnWindowCreatedBeforeRun(t *testing.T) {
	native := nativeWindow(t, nativeWindows.beforeRun)
	waitfor.Until(t, "the bound on the window created before Run", onMain(func() bool {
		return undoprobe.Levels(native) == undoLevels
	}))
}

func TestNativeUndoBoundOnWindowCreatedAfterRun(t *testing.T) {
	native := nativeWindow(t, nativeWindows.afterRun)
	waitfor.Until(t, "the bound on the window created after Run", onMain(func() bool {
		return undoprobe.Levels(native) == undoLevels
	}))
}

// TestNativeUndoBoundReappliedOnNavigation isolates the navigation listener,
// which is all that bounds a window Wails creates after New returns.
func TestNativeUndoBoundReappliedOnNavigation(t *testing.T) {
	window := nativeWindows.beforeRun
	native := nativeWindow(t, window)
	waitfor.Until(t, "the initial bound", onMain(func() bool { return undoprobe.Levels(native) == undoLevels }))
	application.InvokeSync(func() { undoprobe.SetLevels(native, 0) })
	window.SetHTML(textareaPage)
	waitfor.Until(t, "the bound after a navigation", onMain(func() bool {
		return undoprobe.Levels(native) == undoLevels
	}))
}

// TestNativeUndoBoundCapsWebKitEdits checks that the levelsOfUndo New sets
// bounds the steps WebKit records: the shell page and a browser-pane-hosted
// page record on the window's undo manager, and a bound on that manager
// trims their recorded edits. It types past a small bound of its own rather
// than past undoLevels: a hidden window's page runs in the background
// scheduling tier, where each edit's round trip took about half a second on
// the macOS CI runner.
func TestNativeUndoBoundCapsWebKitEdits(t *testing.T) {
	native := nativeWindow(t, nativeWindows.beforeRun)
	waitfor.Until(t, "the bound", onMain(func() bool { return undoprobe.Levels(native) == undoLevels }))
	waitfor.Until(t, "the textarea page", onMain(func() bool { return undoprobe.ShellSharesUndo(native) }))
	if !application.InvokeSyncWithResult(func() bool { return undoprobe.HostedSharesUndo(native) }) {
		t.Fatal("a WKWebView nested in the window, as the browser pane hosts pages, does not use the window's undo manager")
	}
	const bound = 10
	application.InvokeSync(func() {
		// Start from an empty stack so earlier tests' navigations cannot count.
		undoprobe.Drain(native)
		undoprobe.SetLevels(native, bound)
	})
	t.Cleanup(func() { application.InvokeSync(func() { undoprobe.SetLevels(native, undoLevels) }) })

	// Every edit is one group, so typing past the bound shows it.
	const edits = 2 * bound
	type typed struct {
		timing string
		err    error
	}
	done := make(chan typed, 1)
	application.InvokeSync(func() {
		undoprobe.TypeEdits(native, edits, func(timing string, err error) { done <- typed{timing, err} })
	})
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("type edits: %v (%s)", got.err, got.timing)
		}
		t.Logf("typed %s", got.timing)
	case <-time.After(waitfor.Budget(t)):
		t.Fatalf("timed out typing edits: %s", application.InvokeSyncWithResult(undoprobe.Progress))
	}
	depth := application.InvokeSyncWithResult(func() int { return undoprobe.Drain(native) })
	if depth != bound {
		t.Fatalf("undo stack after %d separate edits holds %d steps, want the bound %d", edits, depth, bound)
	}
}
