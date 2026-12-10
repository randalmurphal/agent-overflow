//go:build !nogui

package boot

import (
	"testing"

	"agent-overflow/internal/uikeys"
	"agent-overflow/internal/windowgeom"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// scriptWindow records ExecJS and reloads; every other Window method is unset.
type scriptWindow struct {
	application.Window
	scripts []string
	reloads int
}

func (w *scriptWindow) ExecJS(js string) { w.scripts = append(w.scripts, js) }
func (w *scriptWindow) ID() uint         { return 0 }
func (w *scriptWindow) Reload()          { w.reloads++ }
func (w *scriptWindow) SetURL(string) application.Window {
	w.reloads++
	return w
}

// The desktop window hands Ctrl/Cmd+R to the SPA while it reports its
// browser pane focused, and reloads the app otherwise.
func TestWebviewShellRoutesReloadToTheFocusedBrowserPane(t *testing.T) {
	// ensureClientID writes beside bootSettingsDir, which this keeps in
	// the test's own tree rather than the developer's config directory.
	previousRoot := dataDirRoot
	dataDirRoot = t.TempDir()
	t.Cleanup(func() { dataDirRoot = previousRoot })
	shell := webviewShell{
		title:   "Agent Overflow",
		pageURL: func() string { return "http://127.0.0.1:4100/" },
		chords:  uikeys.NewPageChords(),
	}
	opts, err := shell.windowOptions()
	if err != nil {
		t.Fatal(err)
	}
	reload := opts.KeyBindings["CmdOrCtrl+r"]
	w := &scriptWindow{}
	reload(w)
	if w.reloads != 1 || len(w.scripts) != 0 {
		t.Fatalf("unfocused: reloads=%d scripts=%d", w.reloads, len(w.scripts))
	}
	shell.chords.DocumentLoaded(w)
	w.scripts = nil
	shell.chords.HandleMessage(w, uikeys.RouteMessage(1, 1, true))
	reload(w)
	if w.reloads != 1 || len(w.scripts) != 1 || w.scripts[0] != uikeys.DispatchScript {
		t.Fatalf("focused: reloads=%d scripts=%v", w.reloads, w.scripts)
	}
}

// Before the window exists, no raw message reaches the chord state.
func TestWebviewShellRawMessagesNeedTheOwnWindow(t *testing.T) {
	shell := webviewShell{
		pageURL:   func() string { return "http://127.0.0.1:4100/" },
		chords:    uikeys.NewPageChords(),
		navigated: &navigatedPage{url: "http://127.0.0.1:4100/"},
	}
	handle := shell.rawMessageHandler(func() *application.WebviewWindow { return nil })
	w := &scriptWindow{}
	shell.chords.DocumentLoaded(w)
	handle(w, uikeys.RouteMessage(1, 1, true), &application.OriginInfo{Origin: "http://127.0.0.1:4100"})
	if shell.chords.Routing() {
		t.Fatal("a message with no own window set the focus")
	}
}

// A raw message's origin is checked against the page the window last
// navigated to, never by asking for the page URL, which on an attached
// desktop reads the rendezvous and mints a window ticket. A reload takes
// the page URL again, and its origin is the one trusted after it.
func TestWebviewShellChecksRawMessagesAgainstTheNavigatedOrigin(t *testing.T) {
	// ensureClientID writes beside bootSettingsDir, which this keeps in
	// the test's own tree rather than the developer's config directory.
	previousRoot := dataDirRoot
	dataDirRoot = t.TempDir()
	t.Cleanup(func() { dataDirRoot = previousRoot })
	page, reads := "http://127.0.0.1:4100/", 0
	shell := webviewShell{
		title:     "Agent Overflow",
		pageURL:   func() string { reads++; return page },
		chords:    uikeys.NewPageChords(),
		navigated: &navigatedPage{},
	}
	opts, err := shell.windowOptions()
	if err != nil {
		t.Fatal(err)
	}
	own := &application.WebviewWindow{}
	handle := shell.rawMessageHandler(func() *application.WebviewWindow { return own })
	w := &scriptWindow{}
	shell.chords.DocumentLoaded(w)
	from := func(origin string) *application.OriginInfo { return &application.OriginInfo{Origin: origin} }
	for seq := range uint64(5) {
		handle(w, uikeys.RouteMessage(1, seq+1, true), from("http://127.0.0.1:4100"))
	}
	if !shell.chords.Routing() || reads != 1 {
		t.Fatalf("routing %v after %d page URL reads, want routing after the one navigation's read", shell.chords.Routing(), reads)
	}
	handle(w, uikeys.RouteMessage(1, 6, false), from("http://127.0.0.1:4100"))

	page = "http://192.168.1.5:4200/"
	opts.KeyBindings["CmdOrCtrl+r"](w)
	if reads != 2 || w.reloads != 1 {
		t.Fatalf("the reload read the page URL %d times and navigated %d times", reads-1, w.reloads)
	}
	shell.chords.DocumentLoaded(w)
	handle(w, uikeys.RouteMessage(2, 1, true), from("http://127.0.0.1:4100"))
	if shell.chords.Routing() {
		t.Fatal("a message from the origin the window left was trusted")
	}
	handle(w, uikeys.RouteMessage(2, 2, true), from("http://192.168.1.5:4200"))
	if !shell.chords.Routing() || reads != 2 {
		t.Fatalf("the new origin: routing %v, %d reads", shell.chords.Routing(), reads)
	}
}

// A background shell's app is an accessory, which Wails never activates and
// which has no Dock icon, and its window is created hidden so that only
// uiwindow.PresentInBackground orders it in. A foreground shell keeps the
// ordinary regular app and a window Wails shows.
func TestWebviewShellBackgroundOptions(t *testing.T) {
	previousRoot := dataDirRoot
	dataDirRoot = t.TempDir()
	t.Cleanup(func() { dataDirRoot = previousRoot })
	for _, background := range []bool{false, true} {
		shell := webviewShell{
			title:      "Agent Overflow (harness · 0f3a91cc)",
			pageURL:    func() string { return "http://127.0.0.1:4100/" },
			background: background,
		}
		wantPolicy := application.ActivationPolicyRegular
		if background {
			wantPolicy = application.ActivationPolicyAccessory
		}
		if got := shell.applicationOptions().Mac.ActivationPolicy; got != wantPolicy {
			t.Errorf("background=%v: activation policy = %v, want %v", background, got, wantPolicy)
		}
		opts, err := shell.windowOptions()
		if err != nil {
			t.Fatal(err)
		}
		if opts.Hidden != background {
			t.Errorf("background=%v: window Hidden = %v", background, opts.Hidden)
		}
	}
}

// A background window neither restores the saved placement nor persists its
// own: a saved maximized placement would otherwise show the window
// (uiwindow.RestoreAndTrack reveals it), and an invisible window's placement
// would overwrite the one a foreground run saved.
func TestWebviewShellBackgroundSkipsSavedPlacement(t *testing.T) {
	saved := windowgeom.Geometry{X: 10, Y: 20, Width: 900, Height: 700, Maximized: true, Valid: true}
	persisted := 0
	shell := webviewShell{
		loadGeometry:    func() windowgeom.Geometry { return saved },
		persistGeometry: func(windowgeom.Geometry) { persisted++ },
	}
	got, sink := shell.placement()
	if got != saved || sink == nil {
		t.Fatalf("foreground placement = %+v, sink set %v; want the saved placement and its sink", got, sink != nil)
	}
	sink(got)
	if persisted != 1 {
		t.Fatalf("foreground sink persisted %d times, want 1", persisted)
	}

	shell.background = true
	got, sink = shell.placement()
	if got.Valid || sink != nil {
		t.Fatalf("background placement = %+v, sink set %v; want no placement and no sink", got, sink != nil)
	}
}
