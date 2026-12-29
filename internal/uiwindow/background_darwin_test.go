//go:build darwin && cgo && !ios && !server && !nogui

package uiwindow

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"agent-overflow/internal/startuppage"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/uiwindow/internal/presentprobe"
	"agent-overflow/internal/windowgeom"
)

// renderPage reports, every half second, how many animation frames and 10 ms
// timer ticks the page ran in that time and whether it is visible and focused.
const renderPage = `<!doctype html><title>background</title><script>
let frames = 0, ticks = 0;
function frame() { frames++; requestAnimationFrame(frame); }
requestAnimationFrame(frame);
setInterval(() => ticks++, 10);
setInterval(() => {
	fetch('/report?frames=' + frames + '&ticks=' + ticks + '&visibility=' + document.visibilityState + '&focus=' + document.hasFocus());
	frames = 0; ticks = 0;
}, 500);
</script>`

type renderReport struct {
	frames, ticks int
	visibility    string
	focus         bool
}

func (r renderReport) String() string {
	return fmt.Sprintf("frames=%d ticks=%d visibility=%s focus=%v", r.frames, r.ticks, r.visibility, r.focus)
}

// TestNativeBackgroundWindowRendersWithoutTakingFocus checks the isolated
// harness window's default presentation: invisible, click-through, never
// key, the app never active, and the page rendering as a visible window's
// does. Created hidden, the same page is throttled, which is the state
// PresentInBackground exists to leave.
func TestNativeBackgroundWindowRendersWithoutTakingFocus(t *testing.T) {
	_ = os.Getenv(nativeWindowEnv)
	app := nativeWindows.app
	if app == nil {
		t.Skipf("set %s=1 to drive real WKWebView windows", nativeWindowEnv)
	}
	reports := make(chan renderReport, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/report" {
			if _, err := fmt.Fprint(w, renderPage); err != nil {
				t.Errorf("serve the render page: %v", err)
			}
			return
		}
		frames, _ := strconv.Atoi(r.URL.Query().Get("frames"))
		ticks, _ := strconv.Atoi(r.URL.Query().Get("ticks"))
		report := renderReport{frames: frames, ticks: ticks, visibility: r.URL.Query().Get("visibility"), focus: r.URL.Query().Get("focus") == "true"}
		select {
		case reports <- report:
		default:
		}
	}))
	t.Cleanup(server.Close)

	window := New(app, application.WebviewWindowOptions{
		Title: "background", Width: 400, Height: 300, Hidden: true, URL: server.URL + "/",
	})
	t.Cleanup(window.Close)
	native := nativeWindow(t, window)

	awaitReport(t, reports, "the hidden page's throttled report", func(r renderReport) bool {
		return r.visibility == "hidden" && r.frames == 0
	})

	if err := PresentInBackground(window); err != nil {
		t.Fatal(err)
	}
	read := func() presentprobe.Presentation {
		return application.InvokeSyncWithResult(func() presentprobe.Presentation { return presentprobe.Read(native) })
	}
	checkUnseen := func(stage string) {
		t.Helper()
		p := read()
		if p.AppActive || p.Key {
			t.Fatalf("%s: the window took focus: %+v", stage, p)
		}
		if !p.Ordered || p.Alpha != 0 || !p.IgnoresMouse || !p.SharingNone || !p.AboveNormal {
			t.Fatalf("%s: the window is not presented transparent, click-through, out of screen capture and above normal windows: %+v", stage, p)
		}
		if !p.JoinsAllSpaces || !p.FullScreenAuxiliary || !p.Transient || !p.IgnoresCycle {
			t.Fatalf("%s: the window does not follow the user across Spaces outside Mission Control and window cycling: %+v", stage, p)
		}
	}
	checkUnseen("presented")
	waitfor.Until(t, "the window server to report the window visible", func() bool { return read().OcclusionVisible })

	// 60 Hz gives about 30 frames a report and 10 ms timers about 40 ticks; a
	// throttled page gives no frames and a tick or two.
	awaitReport(t, reports, "full-rate rendering", func(r renderReport) bool {
		if r.focus {
			t.Fatalf("the background page has focus: %v", r)
		}
		return r.visibility == "visible" && r.frames >= 10 && r.ticks >= 10
	})
	checkUnseen("rendering")
}

func awaitReport(t *testing.T, reports <-chan renderReport, what string, want func(renderReport) bool) {
	t.Helper()
	deadline := time.After(waitfor.Budget(t))
	var last renderReport
	for {
		select {
		case r := <-reports:
			if want(r) {
				return
			}
			last = r
		case <-deadline:
			t.Fatalf("timed out waiting for %s; last report: %v", what, last)
		}
	}
}

func TestNativeIntegratedChrome(t *testing.T) {
	if nativeWindows.app == nil {
		t.Skipf("set %s=1 to drive real WKWebView windows", nativeWindowEnv)
	}
	reports := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			select {
			case reports <- r.URL.RawQuery:
			default:
				t.Error("redundant chrome delivery")
			}
			return
		}
		if startuppage.Serve(w, r, startuppage.Loading("Preparing the update", ""), func() startuppage.Report {
			return startuppage.Report{}
		}, func() []byte { return startuppage.Failure{Title: "Failed", Retry: "retry"}.HTML("") }) {
			return
		}
		if _, err := fmt.Fprint(w, `<!doctype html><script>
addEventListener("ao-mac-window-chrome", () => {
  fetch("/report?" + [location.pathname, window.__aoMacWindowChrome.fullscreen, innerWidth, innerHeight].join(","));
});
window.webkit.messageHandlers.external.postMessage("wails:runtime:ready");
</script>`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	// AppKit caps the frame on a smaller CI display.
	var primary *application.Screen
	waitfor.Until(t, "Wails to publish the primary screen", func() bool {
		primary = nativeWindows.app.Screen.GetPrimary()
		return primary != nil
	})
	work := rect(primary.WorkArea)
	saved := windowgeom.Geometry{Valid: true, Display: work, Width: 1280, Height: 800, X: work.X, Y: work.Y}
	width, height := min(saved.Width, work.Width), min(saved.Height, work.Height)
	window, flush := RestoreAndTrack(nativeWindows.app, application.WebviewWindowOptions{
		Title: "integrated chrome", Width: 900, Height: 640, MinWidth: 800, MinHeight: 600, Hidden: true, URL: server.URL + "/first",
		// Static pages do not announce ready. Observe the shell script's
		// effect on their real layout without loading a runtime in them.
		JS: `if (document.body.hasAttribute('data-ao-startup')) {
  new MutationObserver(() => {
    const clear = document.elementFromPoint(140, 26) === document.body &&
      document.querySelector('main').getBoundingClientRect().top >= 52 &&
      getComputedStyle(document.body, '::before').height === '52px';
    fetch('/report?' + location.pathname + ',' + clear);
  }).observe(document.body, {attributes: true, attributeFilter: ['class']});
}`,
	}, saved, nil)
	t.Cleanup(window.Close)
	t.Cleanup(flush)
	native := nativeWindow(t, window)
	if err := PresentInBackground(window); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/first", "/second", startuppage.LoadingPath, startuppage.FailurePath} {
		want := fmt.Sprintf("%s,false,%d,%d", path, width, height)
		if path == startuppage.LoadingPath || path == startuppage.FailurePath {
			want = path + ",true"
		}
		if path != "/first" {
			window.SetURL(server.URL + path)
		}
		select {
		case report := <-reports:
			if report != want {
				t.Fatalf("unexpected WKWebView report %q", report)
			}
		case <-time.After(waitfor.Budget(t)):
			t.Fatalf("no chrome delivery to %s", path)
		}
	}
	c := application.InvokeSyncWithResult(func() presentprobe.Chrome { return presentprobe.ReadChrome(native) })
	t.Logf("integrated window: %+v", c)
	if c.Frame.Width != float64(width) || c.Frame.Height != float64(height) || c.Web != c.Content || c.Web != (presentprobe.Rect{Width: c.Frame.Width, Height: c.Frame.Height}) {
		t.Fatal("outer frame, WKWebView and browser pane coordinate space must match")
	}
	if !c.HitWeb {
		t.Fatal("native toolbar intercepts the sidebar toggle")
	}
	for _, b := range c.Lights {
		if b.Width <= 0 || b.Height <= 0 || b.X < 0 || b.X+b.Width > 86 || b.Y < 0 || b.Y+b.Height > 52 {
			t.Fatalf("traffic light outside titlebar inset: %+v", b)
		}
	}
}
