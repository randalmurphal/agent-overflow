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

	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/uiwindow/internal/presentprobe"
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
