//go:build windows

package main

// Experiment: does WebView2's LOW memory usage target level (the call the
// trim controller makes after a visible window stays unfocused), its return
// to NORMAL, or suspend and resume produce a one- or two-frame flash when
// the page then updates?
//
// Runs only with AO_WIN_TRIM_FLASH=1 and AO_WIN_TRIM_FLASH_OUT=<dir>:
//
//	AO_WIN_TRIM_FLASH=1 AO_WIN_TRIM_FLASH_OUT=out go test -tags noremote -run TestNativeWebView2TrimFlash -v ./cmd/agent-overflow-windows
//
// It starts a real Wails application with the launcher's own WebView2
// options (webviewBrowserOptions, harness mode, so CDP listens on the
// harness DevTools port), loads a synthetic page from a loopback server,
// and drives the memory calls through the launcher's own trim actions
// (wailsWebviewTrimActions). Every repetition is captured two ways: the
// webview's compositor frames from a CDP trace with the screenshot
// category, and the window's composed pixels read from the screen after
// each DWM composition. A planted full-viewport flash calibrates both.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/appidentity"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

const (
	trimFlashEnv    = "AO_WIN_TRIM_FLASH"
	trimFlashOutEnv = "AO_WIN_TRIM_FLASH_OUT"
	trimFlashHogEnv = "AO_WIN_TRIM_FLASH_HOG"
	trimFlashRepEnv = "AO_WIN_TRIM_FLASH_REPS"
	// trimFlashOnlyEnv limits the run to sequences whose names start with
	// one of its comma-separated prefixes; calibration always runs.
	trimFlashOnlyEnv = "AO_WIN_TRIM_FLASH_ONLY"
)

var (
	trimFlashMain  atomic.Pointer[application.WebviewWindow]
	trimFlashThief atomic.Pointer[application.WebviewWindow]
	trimFlashURL   string
)

func TestMain(m *testing.M) {
	switch os.Getenv(trimFlashHogEnv) {
	case "mem":
		os.Exit(runMemHog())
	case "disk":
		os.Exit(runDiskHog())
	}
	if os.Getenv(trimFlashEnv) != "1" {
		os.Exit(m.Run())
	}
	os.Exit(runTrimFlashApp(m))
}

func runTrimFlashApp(m *testing.M) int {
	page, err := os.ReadFile(filepath.Join("testdata", "trimflash", "page.html"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "trim flash:", err)
		return 1
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(page)
	}))
	defer srv.Close()
	trimFlashURL = srv.URL + "/"

	profile, err := os.MkdirTemp("", "ao-trim-flash-profile-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "trim flash:", err)
		return 1
	}
	app := application.New(application.Options{
		Name:    "ao-trim-flash-probe",
		Windows: webviewBrowserOptions(appidentity.ModeHarness, profile, "", true, false),
	})
	var started atomic.Bool
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		if !started.CompareAndSwap(false, true) {
			return
		}
		probeWin := app.Window.NewWithOptions(application.WebviewWindowOptions{
			Title: "Trim flash probe", Width: 800, Height: 600,
			InitialPosition: application.WindowXY, X: 0, Y: 0,
			BackgroundColour: application.NewRGBA(22, 22, 30, 255),
			URL:              trimFlashURL,
		})
		// A second window to take focus, so the probe window is visible and
		// unfocused when it goes LOW, as under the trim controller.
		thief := app.Window.NewWithOptions(application.WebviewWindowOptions{
			Title: "Focus holder", Width: 180, Height: 180,
			InitialPosition: application.WindowXY, X: 830, Y: 0,
			HTML: `<!doctype html><body style="background:#334">`,
		})
		go func() {
			code := 1
			if awaitHandle(probeWin) && awaitHandle(thief) {
				trimFlashMain.Store(probeWin)
				trimFlashThief.Store(thief)
				code = m.Run()
			} else {
				fmt.Fprintln(os.Stderr, "trim flash: windows never got native handles")
			}
			os.Exit(code)
		}()
	})
	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "trim flash:", err)
	}
	return 1
}

func awaitHandle(w *application.WebviewWindow) bool {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var ready bool
		application.InvokeSync(func() { ready = w.NativeWindow() != nil })
		if ready {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// --- capture plumbing -------------------------------------------------------

type goMark struct {
	Name    string `json:"name"`
	TsUs    int64  `json:"tsUs"`
	Focused bool   `json:"mainFocused"`
}

type methodResult struct {
	captureAnalysis
	PlantedRuns []int      `json:"plantedRuns,omitempty"`
	OSStats     *duplStats `json:"osStats,omitempty"`
	// After* are the maxima over frames at or after the sequence's key mark.
	AfterMark       string   `json:"afterMark,omitempty"`
	AfterMaxFlash1  float64  `json:"afterMaxFlash1"`
	AfterFlash1At   int      `json:"afterMaxFlash1Frame"`
	AfterMaxFlash2  float64  `json:"afterMaxFlash2"`
	AfterFlash2At   int      `json:"afterMaxFlash2Frame"`
	OutlierContexts []string `json:"outlierContexts,omitempty"`
	// BackgroundFrames are frames that are the window background colour
	// and nothing else (no page content), with when they were shown.
	BackgroundFrames []string `json:"backgroundFrames,omitempty"`
}

type captureResult struct {
	Sequence  string       `json:"sequence"`
	Rep       int          `json:"rep"`
	CDP       methodResult `json:"cdp"`
	OS        methodResult `json:"os"`
	GoMarks   []goMark     `json:"goMarks"`
	CDPMarks  []traceMark  `json:"cdpMarks"`
	WebviewMB []float64    `json:"webviewWorkingSetMB"`
	Notes     []string     `json:"notes,omitempty"`
	Error     string       `json:"error,omitempty"`
}

type probe struct {
	t       *testing.T
	ctx     context.Context
	cdp     *cdpClient
	main    *application.WebviewWindow
	thief   *application.WebviewWindow
	actions wailsWebviewTrimActions
	out     string
	hwnd    uintptr
	rect    [4]int

	marks []goMark
	wsMB  []float64
	notes []string

	markWG   sync.WaitGroup
	markMu   sync.Mutex
	markErrs []string
}

func (p *probe) mark(name string) {
	p.marks = append(p.marks, goMark{Name: name, TsUs: nowUs(), Focused: p.main.IsFocused()})
	// Not awaited: a suspended page runs no script until it resumes, and
	// the mark must not hold up the resume. The trace's copy of a mark
	// made while suspended therefore lands at the resume.
	p.markWG.Add(1)
	go func() {
		defer p.markWG.Done()
		if err := p.cdp.mark(p.ctx, name); err != nil {
			p.markMu.Lock()
			p.markErrs = append(p.markErrs, "cdp mark "+name+": "+err.Error())
			p.markMu.Unlock()
		}
	}()
}

func (p *probe) update() {
	p.mark("update")
	if _, err := p.cdp.eval(p.ctx, "window.__update()"); err != nil {
		p.notes = append(p.notes, "update: "+err.Error())
	}
}

func (p *probe) setLevel(low bool) {
	name := "normal"
	if low {
		name = "low"
	}
	p.mark(name)
	if err := p.actions.SetMemoryUsageTargetLevel(low); err != nil {
		p.notes = append(p.notes, "SetMemoryUsageTargetLevel("+name+"): "+err.Error())
	}
}

func (p *probe) unfocusMain() {
	p.thief.Focus()
	time.Sleep(300 * time.Millisecond)
}

func (p *probe) sampleWS(label string) {
	mb := webviewWorkingSetMB()
	p.wsMB = append(p.wsMB, mb)
	p.notes = append(p.notes, fmt.Sprintf("webview working set %s: %.0f MB", label, mb))
}

// capture records one repetition of body with both capture methods.
func (p *probe) capture(seq string, rep int, keyMark string, body func()) captureResult {
	p.marks, p.wsMB, p.notes = nil, nil, nil
	res := captureResult{Sequence: seq, Rep: rep}
	if err := p.ensureCDP(); err != nil {
		res.Error = "cdp: " + err.Error()
		p.t.Errorf("%s #%d: %s", seq, rep, res.Error)
		return res
	}
	if err := p.cdp.startTrace(p.ctx); err != nil {
		res.Error = "start trace: " + err.Error()
		p.t.Errorf("%s #%d: %s", seq, rep, res.Error)
		return res
	}
	osCap, err := startDuplCapture(p.rect[0], p.rect[1], p.rect[2], p.rect[3])
	if err != nil {
		_, _ = p.cdp.stopTrace(p.ctx)
		res.Error = "desktop duplication: " + err.Error()
		p.t.Errorf("%s #%d: %s", seq, rep, res.Error)
		return res
	}
	time.Sleep(400 * time.Millisecond)
	p.mark("start")
	body()
	time.Sleep(1500 * time.Millisecond)
	p.mark("end")
	p.markWG.Wait()
	p.notes = append(p.notes, p.markErrs...)
	p.markErrs = nil
	osFrames, osStats := osCap.finish()
	tr, err := p.cdp.stopTrace(p.ctx)
	if err != nil {
		res.Error = "stop trace: " + err.Error()
		p.t.Errorf("%s #%d: %s", seq, rep, res.Error)
	}
	res.GoMarks, res.CDPMarks, res.WebviewMB, res.Notes = p.marks, tr.Marks, p.wsMB, p.notes
	if len(p.marks) > 0 && len(tr.Marks) > 0 && tr.Marks[0].Name == p.marks[0].Name {
		res.Notes = append(res.Notes, fmt.Sprintf("trace clock minus QPC at first mark: %.1f ms", float64(tr.Marks[0].TsUs-p.marks[0].TsUs)/1000))
	}

	res.CDP = methodResult{captureAnalysis: analyzeFrames(tr.Frames), PlantedRuns: plantedHits(tr.Frames)}
	res.OS = methodResult{captureAnalysis: analyzeFrames(osFrames), PlantedRuns: plantedHits(osFrames), OSStats: &osStats}
	cdpMarks := make([]goMark, len(tr.Marks))
	for i, m := range tr.Marks {
		cdpMarks[i] = goMark{Name: m.Name, TsUs: m.TsUs}
	}
	annotate(&res.CDP, tr.Frames, cdpMarks, keyMark)
	annotate(&res.OS, osFrames, p.marks, keyMark)

	dir := filepath.Join(p.out, "captures", fmt.Sprintf("%s-%d", seq, rep))
	saveFrames(p.t, filepath.Join(dir, "cdp"), &res.CDP, tr.Frames, tr.JPEGs)
	saveFrames(p.t, filepath.Join(dir, "os"), &res.OS, osFrames, nil)
	writeJSON(p.t, filepath.Join(dir, "metrics.json"), map[string]any{
		"cdp": res.CDP.Metrics, "os": res.OS.Metrics, "goMarks": res.GoMarks, "cdpMarks": res.CDPMarks,
	})
	p.t.Logf("%s #%d: cdp %d frames flash1 %.4f@%d flash2 %.4f@%d after %.4f/%.4f | os %d frames flash1 %.4f@%d flash2 %.4f@%d after %.4f/%.4f | planted cdp %v os %v | os stats %+v | background cdp %v os %v | outliers cdp %v os %v | notes %v %s",
		seq, rep, res.CDP.Frames, res.CDP.MaxFlash1, res.CDP.MaxFlash1Frame, res.CDP.MaxFlash2, res.CDP.MaxFlash2Frame, res.CDP.AfterMaxFlash1, res.CDP.AfterMaxFlash2,
		res.OS.Frames, res.OS.MaxFlash1, res.OS.MaxFlash1Frame, res.OS.MaxFlash2, res.OS.MaxFlash2Frame, res.OS.AfterMaxFlash1, res.OS.AfterMaxFlash2,
		res.CDP.PlantedRuns, res.OS.PlantedRuns, osStats, res.CDP.BackgroundFrames, res.OS.BackgroundFrames, res.CDP.OutlierContexts, res.OS.OutlierContexts, res.Notes, res.Error)
	return res
}

// ensureCDP redials the page target after the connection dropped (a
// browser process restart) and waits for the page to be ready again.
func (p *probe) ensureCDP() error {
	if !p.cdp.broken() {
		return nil
	}
	p.cdp.close()
	c, err := dialCDPPage(p.ctx, appidentity.DevToolsPort(appidentity.ModeHarness), trimFlashURL)
	if err != nil {
		return err
	}
	p.cdp = c
	return waitPageReady(p.ctx, c)
}

func waitPageReady(ctx context.Context, c *cdpClient) error {
	for deadline := time.Now().Add(60 * time.Second); ; {
		v, err := c.eval(ctx, "window.__ready === true")
		if err == nil && string(v) == "true" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("page never became ready: %v %s", err, v)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func absF(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func markContext(ts int64, marks []goMark) string {
	ctx := "before first mark"
	for _, m := range marks {
		if m.TsUs <= ts {
			ctx = fmt.Sprintf("%s+%.1fms", m.Name, float64(ts-m.TsUs)/1000)
		}
	}
	return ctx
}

// annotate names the mark each outlier follows and computes maxima from the
// key mark on.
func annotate(r *methodResult, frames []flashFrame, marks []goMark, keyMark string) {
	r.AfterMark = keyMark
	r.AfterFlash1At, r.AfterFlash2At = -1, -1
	var keyTs int64 = -1
	for _, m := range marks {
		if m.Name == keyMark {
			keyTs = m.TsUs
		}
	}
	for _, m := range r.Metrics {
		if keyTs >= 0 && frames[m.Index].TsUs >= keyTs {
			if m.Flash1 > r.AfterMaxFlash1 {
				r.AfterMaxFlash1, r.AfterFlash1At = m.Flash1, m.Index
			}
			if m.Flash2 > r.AfterMaxFlash2 {
				r.AfterMaxFlash2, r.AfterFlash2At = m.Flash2, m.Index
			}
		}
	}
	for i, f := range frames {
		m := r.Metrics[i]
		if m.Uniform < 0.97 || absF(m.MeanR-22) > 6 || absF(m.MeanG-22) > 6 || absF(m.MeanB-30) > 6 {
			continue
		}
		shown := "until end"
		if i+1 < len(frames) {
			shown = fmt.Sprintf("%.1fms", float64(frames[i+1].TsUs-f.TsUs)/1000)
		}
		r.BackgroundFrames = append(r.BackgroundFrames, fmt.Sprintf("#%d %s shown %s", i, markContext(f.TsUs, marks), shown))
	}
	for _, o := range r.Outliers {
		ts := frames[o.Index].TsUs
		ctx := "before first mark"
		for _, m := range marks {
			if m.TsUs <= ts {
				ctx = fmt.Sprintf("%s+%.1fms", m.Name, float64(ts-m.TsUs)/1000)
			}
		}
		r.OutlierContexts = append(r.OutlierContexts, fmt.Sprintf("#%d %s (%s, uniform %.2f, rgb %.0f/%.0f/%.0f)",
			o.Index, o.FlagReason, ctx, o.Uniform, o.MeanR, o.MeanG, o.MeanB))
	}
}

func saveFrames(t *testing.T, dir string, r *methodResult, frames []flashFrame, jpegs [][]byte) {
	keep := map[int]bool{}
	add := func(i, lo, hi int) {
		for k := i + lo; k <= i+hi; k++ {
			if k >= 0 && k < len(frames) {
				keep[k] = true
			}
		}
	}
	if len(frames) > 0 {
		keep[0] = true
		keep[len(frames)-1] = true
	}
	for _, o := range r.Outliers {
		add(o.Index, -1, 2)
	}
	for _, i := range []int{r.MaxFlash1Frame, r.MaxFlash2Frame, r.MaxDiffPrevFrame, r.AfterFlash1At, r.AfterFlash2At} {
		if i >= 0 {
			add(i, -1, 2)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Errorf("mkdir %s: %v", dir, err)
		return
	}
	for i := range keep {
		var err error
		if jpegs != nil {
			err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("frame-%04d.jpg", i)), jpegs[i], 0o644)
		} else {
			err = writeFramePNG(filepath.Join(dir, fmt.Sprintf("frame-%04d.png", i)), frames[i])
		}
		if err != nil {
			t.Errorf("save frame: %v", err)
		}
	}
}

func writeJSON(t *testing.T, path string, v any) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Errorf("mkdir: %v", err)
		return
	}
	b, err := json.MarshalIndent(v, "", " ")
	if err == nil {
		err = os.WriteFile(path, b, 0o644)
	}
	if err != nil {
		t.Errorf("write %s: %v", path, err)
	}
}

// --- memory and disk pressure ------------------------------------------------

type hogs struct {
	cmds []*exec.Cmd
	// stdins stay referenced: closing a hog's stdin stops it.
	stdins []io.WriteCloser
}

func startHogs(t *testing.T, diskDir string) (*hogs, string) {
	h := &hogs{}
	start := func(kind string) (*exec.Cmd, *bufio.Reader, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), trimFlashHogEnv+"="+kind, "AO_WIN_TRIM_FLASH_DISK_DIR="+diskDir)
		cmd.Stderr = os.Stderr
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, nil, err
		}
		h.stdins = append(h.stdins, stdin)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		h.cmds = append(h.cmds, cmd)
		return cmd, bufio.NewReader(stdout), nil
	}
	var summary []string
	for i := 0; i < 2; i++ {
		if _, _, err := start("disk"); err != nil {
			t.Errorf("start disk hog: %v", err)
		}
	}
	_, out, err := start("mem")
	if err != nil {
		t.Errorf("start memory hog: %v", err)
		return h, ""
	}
	ready := make(chan string, 1)
	go func() {
		line, _ := out.ReadString('\n')
		ready <- strings.TrimSpace(line)
		_, _ = io.Copy(io.Discard, out)
	}()
	select {
	case line := <-ready:
		summary = append(summary, line)
	case <-time.After(4 * time.Minute):
		summary = append(summary, "memory hog not ready after 4m")
	}
	ms := globalMemory()
	summary = append(summary, fmt.Sprintf("after hogs: load %d%%, avail phys %d MB, avail page file %d MB",
		ms.MemoryLoad, ms.AvailPhys>>20, ms.AvailPageFile>>20))
	return h, strings.Join(summary, "; ")
}

func (h *hogs) stop() {
	for _, in := range h.stdins {
		_ = in.Close()
	}
	for _, c := range h.cmds {
		_ = c.Process.Kill()
		_ = c.Wait()
	}
}

func runMemHog() int {
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); os.Exit(0) }()
	const chunk = 256 << 20
	const reserve = 2560 << 20
	var chunks [][]byte
	for {
		ms := globalMemory()
		// AvailPageFile is the remaining commit charge; Go cannot recover
		// from an allocation the commit limit refuses.
		if ms.AvailPhys < reserve+chunk || ms.AvailPageFile < 2*reserve+chunk {
			break
		}
		b := make([]byte, chunk)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		chunks = append(chunks, b)
	}
	ms := globalMemory()
	fmt.Printf("memory hog holds %d MB; load %d%%, avail phys %d MB\n", len(chunks)*chunk>>20, ms.MemoryLoad, ms.AvailPhys>>20)
	// Keep touching every page so the hog's working set stays resident and
	// the system has to trim other processes.
	for v := byte(2); ; v++ {
		for _, b := range chunks {
			for i := 0; i < len(b); i += 4096 {
				b[i] = v
			}
		}
	}
}

func runDiskHog() int {
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); os.Exit(0) }()
	dir := os.Getenv("AO_WIN_TRIM_FLASH_DISK_DIR")
	f, err := os.CreateTemp(dir, "hog-*.bin")
	if err != nil {
		fmt.Fprintln(os.Stderr, "disk hog:", err)
		return 1
	}
	buf := make([]byte, 4<<20)
	for i := range buf {
		buf[i] = byte(i * 31)
	}
	const wrap = 2 << 30
	written := 0
	for {
		if _, err := f.Write(buf); err != nil {
			fmt.Fprintln(os.Stderr, "disk hog:", err)
			return 1
		}
		written += len(buf)
		if written%(64<<20) == 0 {
			_ = f.Sync()
		}
		if written >= wrap {
			_, _ = f.Seek(0, io.SeekStart)
			written = 0
		}
	}
}

// --- the experiment ------------------------------------------------------------

type calibration struct {
	Frames    int     `json:"plantedFrames"`
	Planted   int     `json:"planted"`
	CDPRuns   []int   `json:"cdpRuns"`
	OSRuns    []int   `json:"osRuns"`
	CDPCaught bool    `json:"cdpCaughtAll"`
	OSCaught  bool    `json:"osCaughtAll"`
	CDPFlash  float64 `json:"cdpMaxFlashScore"`
	OSFlash   float64 `json:"osMaxFlashScore"`
}

type trimFlashReport struct {
	Environment map[string]any  `json:"environment"`
	Calibration []calibration   `json:"calibration"`
	Captures    []captureResult `json:"captures"`
	Pressure    []string        `json:"pressure,omitempty"`
}

func TestNativeWebView2TrimFlash(t *testing.T) {
	_ = os.Getenv(trimFlashEnv)
	probeWin, thief := trimFlashMain.Load(), trimFlashThief.Load()
	if probeWin == nil {
		t.Skipf("set %s=1 to run the WebView2 trim flash experiment", trimFlashEnv)
	}
	out := os.Getenv(trimFlashOutEnv)
	if out == "" {
		t.Fatalf("%s must name the output directory", trimFlashOutEnv)
	}
	reps := 5
	if v := os.Getenv(trimFlashRepEnv); v != "" {
		_, _ = fmt.Sscan(v, &reps)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Minute)
	defer cancel()

	cdp, err := dialCDPPage(ctx, appidentity.DevToolsPort(appidentity.ModeHarness), trimFlashURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitPageReady(ctx, cdp); err != nil {
		t.Fatal(err)
	}

	var hwnd uintptr
	application.InvokeSync(func() { hwnd = uintptr(probeWin.NativeWindow()) })
	x, y, w, h, err := clientScreenRect(hwnd)
	if err != nil {
		t.Fatal(err)
	}
	var p *probe
	defer func() { p.cdp.close() }()
	p = &probe{t: t, ctx: ctx, cdp: cdp, main: probeWin, thief: thief, actions: wailsWebviewTrimActions{w: probeWin}, out: out, hwnd: hwnd, rect: [4]int{x, y, w, h}}

	sw, sh := screenSize()
	version, _ := cdp.call(ctx, "Browser.getVersion", nil)
	ms := globalMemory()
	report := trimFlashReport{Environment: map[string]any{
		"screen":              fmt.Sprintf("%dx%d", sw, sh),
		"clientRect":          p.rect,
		"dwmComposition":      compositionEnabled(),
		"browserVersion":      json.RawMessage(version),
		"totalPhysMB":         ms.TotalPhys >> 20,
		"availPhysMB":         ms.AvailPhys >> 20,
		"totalPageFileMB":     ms.TotalPageFile >> 20,
		"numCPU":              runtime.NumCPU(),
		"browserArgs":         browserArgs(appidentity.ModeHarness, true, false),
		"webviewWorkingSetMB": webviewWorkingSetMB(),
	}}
	pageState := `(async () => {
		const a = document.getElementById('sprite').getAnimations()[0];
		const t0 = a ? a.currentTime : null;
		await new Promise((r) => setTimeout(r, 500));
		const c = document.getElementById('composer').getBoundingClientRect();
		return { visibility: document.visibilityState, viewport: [innerWidth, innerHeight, devicePixelRatio],
			composer: [c.top, c.bottom], spriteAnimationAdvancedMs: a ? a.currentTime - t0 : null,
			reducedMotion: matchMedia('(prefers-reduced-motion: reduce)').matches };
	})()`
	if v, err := p.cdp.eval(ctx, pageState); err == nil {
		report.Environment["page"] = v
	} else {
		report.Environment["page"] = err.Error()
	}
	envJSON, _ := json.Marshal(report.Environment)
	t.Logf("environment: %s", envJSON)
	defer func() {
		writeJSON(t, filepath.Join(out, "report.json"), report)
		if err := os.WriteFile(filepath.Join(out, "report.md"), []byte(renderReport(report)), 0o644); err != nil {
			t.Errorf("write report.md: %v", err)
		}
	}()

	// Calibration: five planted flashes of one frame, then of two frames.
	p.unfocusMain()
	for _, frames := range []int{1, 2} {
		res := p.capture(fmt.Sprintf("calibration-%dframe", frames), 1, "start", func() {
			for i := 0; i < 5; i++ {
				p.mark(fmt.Sprintf("plant%d", i))
				if _, err := p.cdp.eval(ctx, fmt.Sprintf("window.__plant(%d)", frames)); err != nil {
					p.notes = append(p.notes, "plant: "+err.Error())
				}
				time.Sleep(300 * time.Millisecond)
			}
		})
		c := calibration{Frames: frames, Planted: 5, CDPRuns: res.CDP.PlantedRuns, OSRuns: res.OS.PlantedRuns}
		c.CDPCaught = len(c.CDPRuns) == 5
		c.OSCaught = len(c.OSRuns) == 5
		if frames == 1 {
			c.CDPFlash, c.OSFlash = res.CDP.MaxFlash1, res.OS.MaxFlash1
		} else {
			c.CDPFlash, c.OSFlash = res.CDP.MaxFlash2, res.OS.MaxFlash2
		}
		report.Calibration = append(report.Calibration, c)
		report.Captures = append(report.Captures, res)
	}
	if !report.Calibration[0].CDPCaught && !report.Calibration[0].OSCaught {
		t.Errorf("neither capture method caught all five planted one-frame flashes: cdp %v os %v",
			report.Calibration[0].CDPRuns, report.Calibration[0].OSRuns)
	}

	restore := func() {
		if probeWin.IsMinimised() {
			probeWin.UnMinimise()
		}
		p.actions.ResumeWebview()
		if err := p.actions.SetMemoryUsageTargetLevel(false); err != nil {
			t.Logf("restore NORMAL: %v", err)
		}
		p.unfocusMain()
		time.Sleep(1500 * time.Millisecond)
	}
	lowThenWait := func(wait time.Duration) {
		p.sampleWS("before low")
		p.setLevel(true)
		time.Sleep(wait)
		p.sampleWS("after low")
	}
	type sequence struct {
		name, keyMark string
		body          func()
	}
	sequences := []sequence{
		{"d-control", "update", func() {
			time.Sleep(time.Second)
			p.update()
		}},
		{"a-low-then-update", "low", func() {
			lowThenWait(3 * time.Second)
			p.update()
		}},
		{"b-low-then-focus-normal-update", "normal", func() {
			lowThenWait(3 * time.Second)
			p.mark("focus")
			p.main.Focus()
			p.setLevel(false)
			p.update()
		}},
		{"b2-low-then-focus-normal-update-3s-later", "normal", func() {
			lowThenWait(3 * time.Second)
			p.mark("focus")
			p.main.Focus()
			p.setLevel(false)
			time.Sleep(3 * time.Second)
			p.update()
		}},
		// Control for c: the same minimise and restore without suspending.
		{"c0-minimise-restore-no-suspend", "unminimise", func() {
			p.mark("minimise")
			p.main.Minimise()
			time.Sleep(4 * time.Second)
			p.mark("unminimise")
			p.main.UnMinimise()
			p.update()
		}},
		{"c-suspend-resume-update", "unminimise", func() {
			p.mark("minimise")
			p.main.Minimise()
			time.Sleep(time.Second)
			p.mark("suspend")
			p.actions.SuspendWebview()
			time.Sleep(3 * time.Second)
			p.mark("unminimise")
			p.main.UnMinimise()
			p.mark("resume")
			p.actions.ResumeWebview()
			p.setLevel(false)
			p.update()
		}},
	}
	selected := func(name string) bool {
		only := os.Getenv(trimFlashOnlyEnv)
		if only == "" {
			return true
		}
		for _, prefix := range strings.Split(only, ",") {
			if strings.HasPrefix(name, strings.TrimSpace(prefix)) {
				return true
			}
		}
		return false
	}
	for _, s := range sequences {
		if !selected(s.name) {
			continue
		}
		for rep := 1; rep <= reps; rep++ {
			p.unfocusMain()
			report.Captures = append(report.Captures, p.capture(s.name, rep, s.keyMark, s.body))
			restore()
		}
	}

	if selected("e-controller") {
		p.unfocusMain()
		runControllerSequence(t, p, out, reps)
	}
	if !selected("a-pressure") && !selected("b-pressure") && !selected("d-pressure") {
		return
	}
	// Pressure: a process holding nearly all free memory and touching it
	// continuously, two writers saturating the disk, and the webview's
	// working sets emptied while LOW, so the update has to page it back in.
	diskDir, err := os.MkdirTemp("", "ao-trim-flash-disk-")
	if err != nil {
		t.Fatal(err)
	}
	hg, summary := startHogs(t, diskDir)
	report.Pressure = append(report.Pressure, summary)
	t.Logf("pressure: %s", summary)
	defer func() {
		hg.stop()
		_ = os.RemoveAll(diskDir)
	}()
	lowTrimmed := func() {
		lowThenWait(5 * time.Second)
		p.mark("empty-working-set")
		n, err := emptyWebviewWorkingSets()
		if err != nil {
			p.notes = append(p.notes, "empty working set: "+err.Error())
		}
		p.notes = append(p.notes, fmt.Sprintf("emptied %d webview processes", n))
		time.Sleep(2 * time.Second)
		p.sampleWS("after empty")
	}
	pressured := []sequence{
		{"a-pressure-low-then-update", "low", func() {
			lowTrimmed()
			p.update()
		}},
		{"b-pressure-low-then-focus-normal-update", "normal", func() {
			lowTrimmed()
			p.mark("focus")
			p.main.Focus()
			p.setLevel(false)
			p.update()
		}},
		{"d-pressure-control-trimmed", "update", func() {
			p.sampleWS("before empty")
			p.mark("empty-working-set")
			if _, err := emptyWebviewWorkingSets(); err != nil {
				p.notes = append(p.notes, "empty working set: "+err.Error())
			}
			time.Sleep(2 * time.Second)
			p.sampleWS("after empty")
			p.update()
		}},
	}
	for _, s := range pressured {
		if !selected(s.name) {
			continue
		}
		for rep := 1; rep <= reps; rep++ {
			p.unfocusMain()
			report.Captures = append(report.Captures, p.capture(s.name, rep, s.keyMark, s.body))
			restore()
		}
	}
}

func renderReport(r trimFlashReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# WebView2 memory target flash experiment\n\n")
	fmt.Fprintf(&b, "Scores are the fraction of frame pixels in a one-frame (flash1) or two-frame (flash2) excursion; a frame is flagged at >= %.2f. `cdp` is the CDP trace screenshot stream (compositor output inside Chromium); `os` is the window's composed pixels from DXGI desktop duplication (every frame DWM composed; a frame with merged presents means the capture fell behind and an intermediate composition was not seen).\n\n", flashFlagScore)
	keys := make([]string, 0, len(r.Environment))
	for k := range r.Environment {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("## Environment\n\n")
	for _, k := range keys {
		v, _ := json.Marshal(r.Environment[k])
		fmt.Fprintf(&b, "- %s: `%s`\n", k, v)
	}
	for _, p := range r.Pressure {
		fmt.Fprintf(&b, "- pressure: %s\n", p)
	}
	b.WriteString("\n## Calibration (planted full-viewport magenta)\n\n| frames planted | planted | cdp runs seen | cdp caught all | cdp max score | os runs seen | os caught all | os max score |\n|---|---|---|---|---|---|---|---|\n")
	for _, c := range r.Calibration {
		fmt.Fprintf(&b, "| %d | %d | %v | %v | %.4f | %v | %v | %.4f |\n", c.Frames, c.Planted, c.CDPRuns, c.CDPCaught, c.CDPFlash, c.OSRuns, c.OSCaught, c.OSFlash)
	}
	b.WriteString("\n## Repetitions\n\nmax over the whole capture `score@frame`; `after` is the max from the sequence's key mark on.\n\n| sequence | rep | cdp frames | cdp flash1 | cdp flash2 | cdp after f1/f2 | os frames | os flash1 | os flash2 | os after f1/f2 | os frames with merged presents | webview WS MB |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	var flagged []string
	for _, c := range r.Captures {
		merged := "-"
		if c.OS.OSStats != nil {
			merged = fmt.Sprintf("%d/%d (max %d)", c.OS.OSStats.MergedPresents, c.OS.OSStats.Acquired, c.OS.OSStats.MaxAccumulated)
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %.4f@%d | %.4f@%d | %.4f/%.4f | %d | %.4f@%d | %.4f@%d | %.4f/%.4f | %s | %v |\n",
			c.Sequence, c.Rep, c.CDP.Frames, c.CDP.MaxFlash1, c.CDP.MaxFlash1Frame, c.CDP.MaxFlash2, c.CDP.MaxFlash2Frame,
			c.CDP.AfterMaxFlash1, c.CDP.AfterMaxFlash2,
			c.OS.Frames, c.OS.MaxFlash1, c.OS.MaxFlash1Frame, c.OS.MaxFlash2, c.OS.MaxFlash2Frame,
			c.OS.AfterMaxFlash1, c.OS.AfterMaxFlash2, merged, c.WebviewMB)
		if strings.HasPrefix(c.Sequence, "calibration") {
			continue
		}
		for _, o := range c.CDP.BackgroundFrames {
			flagged = append(flagged, fmt.Sprintf("%s #%d cdp background-only frame %s", c.Sequence, c.Rep, o))
		}
		for _, o := range c.OS.BackgroundFrames {
			flagged = append(flagged, fmt.Sprintf("%s #%d os background-only frame %s", c.Sequence, c.Rep, o))
		}
		for _, o := range c.CDP.OutlierContexts {
			flagged = append(flagged, fmt.Sprintf("%s #%d cdp %s", c.Sequence, c.Rep, o))
		}
		for _, o := range c.OS.OutlierContexts {
			flagged = append(flagged, fmt.Sprintf("%s #%d os %s", c.Sequence, c.Rep, o))
		}
		if c.Error != "" || len(c.Notes) > 0 {
			flagged = append(flagged, fmt.Sprintf("%s #%d notes: %s %v", c.Sequence, c.Rep, c.Error, c.Notes))
		}
	}
	b.WriteString("\n## Flagged frames and notes outside calibration\n\n")
	if len(flagged) == 0 {
		b.WriteString("None.\n")
	}
	for _, f := range flagged {
		fmt.Fprintf(&b, "- %s\n", f)
	}
	return b.String()
}
