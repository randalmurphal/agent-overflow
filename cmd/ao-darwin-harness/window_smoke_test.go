//go:build darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/harnessclient"
	"agent-overflow/internal/testutil/reporoot"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/windowgeom"
)

// windowSmokeEnv gates the end-to-end run of a background windowed harness,
// which `make harness-window-smoke` builds for and runs.
//
// It launches the built binaries in a macOS login session. The window is
// the background one, so the run shows nothing and takes no focus.
const windowSmokeEnv = "AO_NATIVE_HARNESS_WINDOW_SMOKE"

// smokeMemoryLimit is the run's memory limit: 768 MiB.
const smokeMemoryLimit = 768 << 20

// savedPlacement is a saved placement a foreground window restores at
// 720x480, which fits every screen a run meets, CI's 1024x768 included. The
// background window must ignore it and open at the default size.
const savedPlacement = `{"window":{"x":90,"y":90,"width":720,"height":480,"display":{"x":0,"y":0,"width":1024,"height":768},"valid":true}}`

// TestBackgroundWindowHarnessRendersUnseen runs `ao-darwin-harness -- --harness
// --window` and checks the whole background path: the app never becomes
// frontmost and is an accessory; the page is visible, unfocused and renders
// at full rate; the window ignores the saved placement and does
// not persist its own; reveal is refused; and `down` ends the run.
func TestBackgroundWindowHarnessRendersUnseen(t *testing.T) {
	if os.Getenv(windowSmokeEnv) != "1" {
		t.Skipf("set %s=1 to launch a real background harness window", windowSmokeEnv)
	}
	root := reporoot.Dir(t)
	bin := filepath.Join(root, "bin")
	for _, name := range []string{"agent-overflow", "ao-harness", "ao-mockprovider", "ao-darwin-harness"} {
		if _, err := os.Stat(filepath.Join(bin, name)); err != nil {
			t.Fatalf("%s is not built (run make harness-window-smoke): %v", name, err)
		}
	}
	dataRoot, err := os.MkdirTemp("", "ao-darwin-window-smoke-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// WebKit helpers can still be writing as the run ends.
		if err := os.RemoveAll(dataRoot); err != nil {
			t.Logf("remove %s: %v", dataRoot, err)
		}
	})
	settingsPath := filepath.Join(dataRoot, "agent-overflow", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte(savedPlacement), 0o600); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	launcher := exec.Command(filepath.Join(bin, "ao-darwin-harness"),
		"--binary", filepath.Join(bin, "agent-overflow"),
		"--data-root", dataRoot,
		"--plist", filepath.Join(root, "build", "darwin", "Info.dev.plist"),
		"--driver", filepath.Join(bin, "ao-harness"),
		// The run's tree is about 400 MB. up's 2 GiB default would not fit
		// beside the host floor on a small CI runner.
		"--memory-limit-bytes", strconv.FormatUint(smokeMemoryLimit, 10),
		"--", "--harness", "--window")
	launcher.Stderr = &stderr
	if err := launcher.Start(); err != nil {
		t.Fatal(err)
	}
	// exited closes when the launcher has exited, and launchErr is then its
	// Wait result; both stay readable for every later check and the cleanup.
	exited := make(chan struct{})
	var launchErr error
	go func() {
		launchErr = launcher.Wait()
		close(exited)
	}()
	// Read only after Wait and before removing the data root. A watchdog
	// shutdown can end the launcher successfully during any of the waits.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("launcher result = %v\n%s", launchErr, stderr.String())
		for _, name := range []string{"harness-watchdog.json", "backend-stderr.log"} {
			lines, err := harnessclient.TailFile(filepath.Join(dataRoot, "agent-overflow", "logs", name), 40)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Logf("read %s: %v", name, err)
				continue
			}
			t.Logf("%s:\n%s", name, strings.Join(lines, "\n"))
		}
	})
	t.Cleanup(func() {
		select {
		case <-exited:
			return
		default:
		}
		if out, err := harness(bin, dataRoot, "down"); err != nil {
			t.Logf("down: %v: %s", err, out)
		}
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			if err := launcher.Process.Kill(); err != nil {
				t.Logf("kill launcher: %v", err)
			}
			<-exited
		}
	})

	var info struct {
		Info struct {
			PID int `json:"pid"`
		} `json:"info"`
	}
	poll(t, exited, "the instance to come up", func() bool {
		out, err := harness(bin, dataRoot, "-o", "json", "info")
		return err == nil && json.Unmarshal(out, &info) == nil && info.Info.PID > 0
	})

	var view struct {
		PageVisibility string `json:"pageVisibility"`
		PageFocused    bool   `json:"pageFocused"`
	}
	poll(t, exited, "the page to report visible", func() bool {
		out, err := harness(bin, dataRoot, "-o", "json", "ui", "snapshot")
		return err == nil && json.Unmarshal(out, &view) == nil && view.PageVisibility == "visible"
	})
	if view.PageFocused {
		t.Fatal("the background page has focus")
	}

	if out, err := harness(bin, dataRoot, "perf", "start"); err != nil {
		t.Fatalf("perf start: %v: %s", err, out)
	}
	poll(t, exited, "three seconds of perf samples", func() bool {
		out, err := harness(bin, dataRoot, "-o", "json", "perf", "status")
		var status struct {
			ElapsedMs int `json:"elapsedMs"`
		}
		return err == nil && json.Unmarshal(out, &status) == nil && status.ElapsedMs >= 3000
	})
	out, err := harness(bin, dataRoot, "-o", "json", "perf", "stop")
	if err != nil {
		t.Fatalf("perf stop: %v: %s", err, out)
	}
	var perf struct {
		Frontend struct {
			Frames struct {
				Frames int     `json:"frames"`
				FPS    float64 `json:"fps"`
			} `json:"frames"`
		} `json:"frontend"`
	}
	if err := json.Unmarshal(out, &perf); err != nil {
		t.Fatalf("decode perf: %v: %s", err, out)
	}
	// A throttled page draws next to nothing; a CI display may refresh at 30 Hz.
	if perf.Frontend.Frames.Frames < 60 || perf.Frontend.Frames.FPS < 20 {
		t.Fatalf("the background page rendered %d frames at %.1f fps, want full rate", perf.Frontend.Frames.Frames, perf.Frontend.Frames.FPS)
	}

	out, err = harness(bin, dataRoot, "-o", "json", "rpc", "HarnessWindowState")
	if err != nil {
		t.Fatalf("HarnessWindowState: %v: %s", err, out)
	}
	var state struct {
		Bounds struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"bounds"`
		Fullscreen bool `json:"fullscreen"`
		Screen     struct {
			WorkArea struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"workArea"`
		} `json:"screen"`
	}
	if err := json.Unmarshal(out, &state); err != nil {
		t.Fatalf("decode window state: %v: %s", err, out)
	}
	// AppKit fits the default 1280x800 into a smaller work area, as on a
	// 1024x768 CI display, where the window then also reads as maximized.
	wantWidth, wantHeight := min(1280, state.Screen.WorkArea.Width), min(800, state.Screen.WorkArea.Height)
	if state.Fullscreen || state.Bounds.Width != wantWidth || state.Bounds.Height != wantHeight {
		t.Fatalf("window state = %s, want the default size %dx%d, not the saved 720x480 placement", out, wantWidth, wantHeight)
	}

	out, err = harness(bin, dataRoot, "rpc", "HarnessWindowCommand", `{"action":"reveal"}`)
	if err == nil || !strings.Contains(string(out), "--foreground") {
		t.Fatalf("reveal on the background window: err = %v, output %s; want the --foreground refusal", err, out)
	}

	poll(t, exited, "the integrated sidebar on the native traffic-light axis", func() bool {
		row, ok := queryElement(bin, dataRoot, ".mac-window .sidebar-toolbar", false, 1)
		return ok && row.First != nil && row.First.Rect.Y == 0 && row.First.Rect.H == 52
	})

	verifyFractionalZoomScrollIconPixels(t, exited, bin, dataRoot)

	backend := serialNumber(t, info.Info.PID)
	if appType := applicationType(t, backend); appType != "UIElement" {
		t.Fatalf("the backend app type is %q, want UIElement (the accessory policy)", appType)
	}
	if front := frontmost(t); front == backend {
		t.Fatalf("the harness app %s is frontmost", backend)
	}

	if out, err := harness(bin, dataRoot, "down"); err != nil {
		t.Fatalf("down: %v: %s", err, out)
	}
	select {
	case <-exited:
		if launchErr != nil {
			t.Fatalf("the launcher failed: %v", launchErr)
		}
	case <-time.After(waitfor.Budget(t)):
		t.Fatal("the launcher did not exit after down")
	}

	var saved, want struct {
		Window windowgeom.Geometry `json:"window"`
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(json.Unmarshal(raw, &saved), json.Unmarshal([]byte(savedPlacement), &want)); err != nil {
		t.Fatal(err)
	}
	if saved.Window != want.Window {
		t.Fatalf("the background window rewrote the saved placement: %+v, want %+v", saved.Window, want.Window)
	}
}

// harness runs one ao-harness command against the smoke's instance and
// answers its stdout, or its stderr when it fails. Warnings go to stderr,
// so a successful command's stdout is its JSON alone.
func harness(bin, dataRoot string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "ao-harness"), append([]string{"--instance", dataRoot}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return append(stdout.Bytes(), stderr.Bytes()...), err
	}
	return stdout.Bytes(), nil
}

// poll checks cond every half second until the test's wait budget ends.
// Each check is an ao-harness process that may mint a page URL, which the
// backend rate-limits, so it must not spin.
func poll(t *testing.T, exited <-chan struct{}, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(waitfor.Budget(t))
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-exited:
			t.Fatalf("launcher exited while waiting for %s", what)
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

// asnPattern is an application serial number as lsappinfo prints it, before
// the display name `find` appends and `front` leaves out.
var asnPattern = regexp.MustCompile(`ASN:0x[0-9a-f]+-0x[0-9a-f]+`)

// frontmost names the frontmost application's serial number, or "" when
// no application is frontmost.
func frontmost(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("lsappinfo", "front").Output()
	if err != nil {
		t.Fatalf("lsappinfo front: %v", err)
	}
	return asnPattern.FindString(string(out))
}

// serialNumber names pid's application process serial number, as
// frontmost does.
func serialNumber(t *testing.T, pid int) string {
	t.Helper()
	out, err := exec.Command("lsappinfo", "find", "pid="+strconv.Itoa(pid)).Output()
	if err != nil {
		t.Fatalf("lsappinfo find: %v", err)
	}
	asn := asnPattern.FindString(string(out))
	if asn == "" {
		t.Fatalf("lsappinfo find pid=%d printed %q", pid, out)
	}
	return asn
}

// applicationType answers Launch Services' type for the application asn
// names: Foreground for a regular app, UIElement for an accessory.
func applicationType(t *testing.T, asn string) string {
	t.Helper()
	out, err := exec.Command("lsappinfo", "info", "-only", "ApplicationType", asn).Output()
	if err != nil {
		t.Fatalf("lsappinfo info: %v", err)
	}
	if appType, ok := parseApplicationType(string(out)); ok {
		return appType
	}
	t.Fatalf("lsappinfo info printed %q", out)
	return ""
}

// appTypePattern matches both older macOS (`"ApplicationType"="UIElement"`)
// and macOS 27+ (`... type="UIElement" ...`) lsappinfo output.
var appTypePattern = regexp.MustCompile(`(?:"ApplicationType"|type)="([^"]+)"`)

func parseApplicationType(out string) (string, bool) {
	if m := appTypePattern.FindStringSubmatch(out); len(m) == 2 {
		return m[1], true
	}
	return "", false
}
