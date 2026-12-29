package uiwindow

import (
	"strings"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

type chromeProbe struct {
	listeners  map[events.WindowEventType]func(*application.WindowEvent)
	fullscreen bool
	scripts    []string
}

func (w *chromeProbe) OnWindowEvent(event events.WindowEventType, fn func(*application.WindowEvent)) func() {
	w.listeners[event] = fn
	return func() { delete(w.listeners, event) }
}

func (w *chromeProbe) IsFullscreen() bool { return w.fullscreen }
func (w *chromeProbe) ExecJS(js string)   { w.scripts = append(w.scripts, js) }

func TestChromeFollowsLiveFullscreenOncePerChange(t *testing.T) {
	w := &chromeProbe{listeners: make(map[events.WindowEventType]func(*application.WindowEvent))}
	listenMacChrome(w, func(fn func()) { fn() })
	fire := func(event events.WindowEventType) {
		t.Helper()
		fn := w.listeners[event]
		if fn == nil {
			t.Fatalf("no listener for %v", event)
		}
		fn(nil)
	}

	w.fullscreen = true
	fire(events.Common.WindowFullscreen) // restored before the page is ready
	if len(w.scripts) != 0 {
		t.Fatal("queued chrome for a document that is not ready")
	}
	fire(events.Common.WindowRuntimeReady)
	fire(events.Common.WindowRuntimeReady) // ticket retry
	fire(events.Common.WindowUnFullscreen) // delayed event, still fullscreen
	w.fullscreen = false
	fire(events.Common.WindowUnFullscreen)
	w.fullscreen = true
	fire(events.Common.WindowFullscreen)
	fire(events.Mac.WebViewDidCommitNavigation)
	fire(events.Common.WindowRuntimeReady)
	if len(w.scripts) != 4 || !strings.Contains(w.scripts[0], "fullscreen:true") ||
		!strings.Contains(w.scripts[1], "fullscreen:false") || w.scripts[2] != w.scripts[0] || w.scripts[3] != w.scripts[0] {
		t.Fatalf("unexpected deliveries: %v", w.scripts)
	}
}
