//go:build windows

// agent-overflow-windows is the Windows entry point for the WSL-backed
// build of Agent Overflow. The binary:
//
//  1. Detects WSL distros via wsl.exe -l -v.
//  2. On first launch, shows a picker window so the user chooses
//     which distro hosts the backend. The choice is persisted to
//     %APPDATA%\agent-overflow\wsl.json.
//  3. Drops the embedded Linux ELF backend into the chosen distro
//     under ~/.local/bin/agent-overflow if the version on disk
//     doesn't match what's bundled.
//  4. Spawns wsl.exe --cd ~ -d <distro> --exec ~/.local/bin/agent-overflow
//     --print-url-fd 0 (wsllauncher.buildLaunchArgs) and pins the child
//     to a Win32 Job Object so closing this process kills the WSL-side
//     one.
//  5. Reads the bootstrap line { port, token } back from the child's
//     stdout.
//  6. Points the Wails WebView2 window at a BARE
//     http://localhost:<port>/?host=webview page URL and injects the
//     one-time page ticket into the document it just loaded, so the
//     ticket never rides a copyable URL (internal/pagehost).
//
// WSL2 forwards 127.0.0.1:<port> from inside the distro to the Windows
// host's localhost via vEthernet. localhostForwarding=true must be
// set in the user's /etc/wsl.conf or %USERPROFILE%/.wslconfig — it's
// the WSL2 default but a user can disable it. A port Windows has
// reserved (Hyper-V/WSL2 excluded ranges, re-seeded every reboot)
// breaks the same hop while the backend binds it happily inside the
// distro; since the backend pins its listen port per install, that
// would repeat on every launch, so launchAndProbe relaunches once with
// --reset-transport-port before giving up. The picker shows a clear
// error only if the retry fails too.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/diagenv"
	"agent-overflow/internal/harness/governor"
	"agent-overflow/internal/harness/instanceinfo"
	"agent-overflow/internal/nativenetwork"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/observability/pprofserve"
	"agent-overflow/internal/osidle"
	"agent-overflow/internal/pagehost"
	"agent-overflow/internal/startuppage"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/uikeys"
	"agent-overflow/internal/uiwindow"
	"agent-overflow/internal/webview2host"
	"agent-overflow/internal/wsldistro"
	"agent-overflow/internal/wsllauncher"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/updater"
	"golang.org/x/sys/windows"
)

//go:embed picker.html
var pickerHTML string

// linuxPayload is embedded as a string, not []byte: string embeds land
// in the read-only .rdata section (file-backed, shareable, no commit
// charge), while []byte embeds land in the writable .data section,
// which Windows maps copy-on-write and charges the full ~47 MiB
// against the process's private commit at load time — measured as the
// bulk of the launcher's memory footprint before this was a string.
//
//go:embed payload/agent-overflow-linux
var linuxPayload string

// payloadVersion is build-time display metadata recorded in wsl.json.
// embeddedPayloadFingerprint determines installation freshness. The Taskfile
// stamps the version with `-ldflags="-X main.payloadVersion=..."`.
var payloadVersion = "dev"

// launcherMode is stamped by the WSL build task as "dev" for
// make dev-wsl and "prod" for distribution builds. It deliberately
// does not infer from payloadVersion: production builds may omit a
// version string, but they still need the production single-instance ID.
var launcherMode = "prod"

// activeProfile is the runtime launch profile (--profile / the
// AGENT_OVERFLOW_PROFILE env var), set once in main() right after flag
// parsing and read-only afterwards. Empty is the normal instance;
// appidentity.ProfileHarness is the isolated instance an agent or a
// developer drives, appidentity.ProfileSoak is that same instance with the
// soak autopilot armed, and appidentity.ProfilePerf is the isolated target
// reserved for destructive renderer benchmarks.
//
// It is a package variable for the same reason launcherMode is: every
// per-instance name (single-instance id, title, WebView2 profile, CDP
// port, log file, window state) is derived from the folded mode, and
// those derivations are reached from Wails callbacks that take no
// arguments of ours.
var activeProfile = ""

// launcherRuntimeMode folds the build stamp with the runtime profile.
// This is THE function every per-instance name goes through — a soak run
// launched from the dev build is "soak", never "dev".
func launcherRuntimeMode() string {
	return appidentity.LauncherMode(launcherMode, activeProfile)
}

// soakWindowSize is the SOAK instance's initial window. Small on
// purpose: a soak sits visible on a real monitor for hours next to the
// developer's actual work, and it only has to be big enough to keep the
// renderer compositing a live thread. The harness profile deliberately
// does NOT share it — that instance is a working surface somebody reads
// and clicks, so it takes the ordinary default window size.
const (
	soakWindowWidth  = 800
	soakWindowHeight = 600
)

// webviewLogEnv opts in to Chromium's chrome_debug.log (see browserArgs).
// dev-wsl forwards it across the WSL→Windows interop hop via WSLENV.
const webviewLogEnv = "AGENT_OVERFLOW_WEBVIEW_LOG"

// webviewSoftwareEnv opts the webview out of GPU acceleration (see
// browserArgs). Diagnostic knob for isolating whether the app's GPU
// submissions are implicated in system-level compositor stalls — the
// standard WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS env var does not work
// here because Wails' Go webviewloader never reads it (that is a
// Microsoft WebView2Loader.dll feature). dev-wsl forwards this var
// across the WSL→Windows interop hop via WSLENV.
const webviewSoftwareEnv = "AGENT_OVERFLOW_WEBVIEW_SOFTWARE"

// disableGPUVsyncArg makes Chromium pace frames from a timer instead of
// the GPU's vblank signal. On a Windows machine driving monitors at
// different refresh rates the vblank path presents unevenly (a periodic
// hitch in every scroll glide and streamed line, visible in a plain CSS
// animation with no dropped animation frames), and this switch removes it
// at the display's full rate. Opt-in from Settings > Performance because
// vblank pacing is the better clock wherever it works; the preference is
// stored in wsl.json and read once at launch.
const disableGPUVsyncArg = "--disable-gpu-vsync"

// displayBrowserArgs returns the switches a user's display preferences add
// to BOTH WebView2 environments, the app window and the browser pane, so
// one restart changes them together.
func displayBrowserArgs(disableGPUVsync bool) []string {
	if !disableGPUVsync {
		return nil
	}
	return []string{disableGPUVsyncArg}
}

// webviewExtraArgsEnv appends raw Chromium switches (space-separated) to
// browserArgs. Diagnostic/experiment knob — memory-policy A/Bs like
// --force-gpu-mem-available-mb run on the soak rig through this without a
// launcher rebuild per flag. Not for production configuration: anything
// proven out here graduates into browserArgs with its own rationale.
// dev-wsl forwards it across the WSL→Windows interop hop via WSLENV.
const webviewExtraArgsEnv = "AGENT_OVERFLOW_WEBVIEW_EXTRA_ARGS"

// shutdownTimeout caps how long the launcher waits for the WSL-side
// backend to drain before tearing the Job Object down.
const shutdownTimeout = 5 * time.Second

const (
	launcherPrivateDirPerm os.FileMode = 0o700
	launcherLogFilePerm    os.FileMode = 0o600
)

func main() {
	// FIRST, before flags, config, logging, or anything else. When this
	// process was spawned as an updater swap helper (WAILS_UPDATER_HELPER=1),
	// HandleHelperMode performs the swap and never returns; without the
	// sentinel it returns immediately and costs one getenv. Wails calls this
	// itself from application.New, but that is far too late here: the helper
	// child is this same launcher binary, so it would first run distro
	// detection, the picker, and the payload install, and trip the
	// single-instance machinery against the app it is trying to replace.
	updater.HandleHelperMode()

	bootStarted := time.Now()

	// Flags first, before logging: the profile decides WHICH log file
	// this process appends to, and a soak run's evidence has to be
	// attributable to that run. A parse failure still gets a log — the
	// default one — so the reason is not lost to a GUI subsystem's
	// discarded stderr.
	flags, flagErr := parseLauncherFlags(os.Args[1:])
	activeProfile = flags.Profile

	logFile, err := openLog(activeProfile)
	if err == nil {
		// io.MultiWriter aborts the whole chain on the first writer's
		// error, and stderr in a `-H windowsgui` app is connected to
		// nothing — its first Write returns an error and the file
		// writer never sees the bytes. tolerantMultiWriter swallows
		// per-writer errors so launcher.log captures every log line
		// regardless of stderr's state. Stderr is still tried first
		// so a `make dev-wsl` invocation (which DOES have a connected
		// stderr) gets live output as before.
		log.SetOutput(tolerantMultiWriter(os.Stderr, logFile))
		log.Printf("launcher: started, log=%s", logFile.Name())
		defer func() {
			// Still reaches stderr when the file is what failed.
			if err := logFile.Close(); err != nil {
				log.Printf("launcher: close log: %v", err)
			}
		}()
	}

	// Same opt-in env var as the WSL backend (WSLENV forwards it across
	// the boundary), but a different loopback: this binds Windows-side
	// 127.0.0.1, the backend binds WSL-side 127.0.0.1 — same default
	// port, zero conflict. Lets the launcher's own heap be profiled;
	// query it from PowerShell, not a WSL shell.
	if pprofAddr, _, pprofErr := pprofserve.StartIfEnabled(); pprofErr != nil {
		log.Printf("launcher: pprof: %v", pprofErr)
	} else if pprofAddr != "" {
		log.Printf("launcher: pprof listening on %s (Windows loopback)", pprofAddr)
	}

	if flagErr != nil {
		// flag.ErrHelp means the user passed -h/-help and the flag
		// package already wrote the usage to stderr. Exit cleanly so
		// the launcher doesn't log a phantom "flags: flag: help requested"
		// to launcher.log on every help invocation.
		if errors.Is(flagErr, flag.ErrHelp) {
			os.Exit(0)
		}
		log.Fatalf("flags: %v", flagErr)
	}
	// The new launcher's preflight for an in-app update is headless and
	// writes its answer file; it never reaches Wails or single-instance.
	if flags.UpdatePreflight != "" {
		os.Exit(runUpdatePreflightMode(context.Background(), flags))
	}
	// A launcher started by the one it replaces waits for that one to exit
	// before claiming the single-instance identity.
	if flags.Wait.PID > 0 {
		if err := waitForParentLauncher(context.Background(), flags.Wait); err != nil {
			log.Printf("launcher: %v", err)
			if flags.UpdateApply != "" {
				failUpdateBeforeApply(flags.UpdateApply, flags.Distro, err)
				os.Exit(1)
			}
		}
	}
	if err := installHarnessBoundary(governor.DefaultCeilingBytes); err != nil {
		log.Fatalf("harness containment: %v", err)
	}
	// Before ANY WebView2 environment exists in this process, including the
	// one Wails builds for the SPA. An inherited WEBVIEW2_USER_DATA_FOLDER
	// overrides the folder we just pinned, and a SET BUT EMPTY one does it
	// silently: every environment collapses onto the default profile, the
	// pane would read the app's cookies, and nothing reports an error.
	removed, err := webview2host.ScrubEnvOverrides()
	if len(removed) > 0 {
		log.Printf("launcher: cleared inherited WebView2 env overrides: %s", webview2host.FormatScrub(removed))
	}
	if err != nil {
		// The pane host refuses its environment while one is left set.
		log.Printf("launcher: WebView2 env overrides left set: %v", err)
	}
	applier := flags.UpdateApply != ""
	if err := prepareWebviewStorage(launcherWebviewDataDir(launcherRuntimeMode(), applier), renderDiagnosticsDir(launcherRuntimeMode())); err != nil {
		log.Fatalf("webview2 storage: %v", err)
	}
	if activeProfile != "" {
		log.Printf("launcher: profile=%s (isolated instance: id/title/webview/log/window-state/data-dir)", activeProfile)
	}

	cfg, err := loadConfig()
	if err != nil {
		log.Printf("warning: load config: %v", err)
	}

	// Plumb the Windows-side AppData path into the WSL backend so the
	// Settings UI can read / mutate the same wsl.json the launcher
	// uses. WSLENV's /p flag translates the Windows path to its
	// /mnt/c form on the Linux side, so the backend reads the env var
	// as a Linux path it can stat directly. Best-effort: a missing
	// APPDATA just means the WSL Settings UI hides itself (the
	// backend's WSLConfigDir() returns ok=false), which is preferable
	// to silently writing into a phantom path.
	exportAppDataToWSL()

	// The same plumbing for the Windows Downloads folder, so a file the
	// backend saves lands where the Windows user looks rather than in the
	// WSL home. Best-effort: without it the backend keeps its own default.
	exportDownloadsToWSL()

	// Forward AGENT_OVERFLOW_DEBUG (if set) to the WSL backend so raw
	// provider stdio capture works for `make dev-wsl PROVIDER_DEBUG=1`
	// and for end users who set the env var in their Windows shell.
	forwardDebugEnvToWSL()

	// The new launcher of an in-app update shows the loading page with the
	// update's progress and needs no distro list or picker.
	if applier {
		app := buildApp(nil, "/loading", flags.Distro, false, true, cfg != nil && cfg.DisableGPUVsync)
		app.updateApplyID, app.updateApplyDistro = flags.UpdateApply, flags.Distro
		app.updateApplyTransient = !flags.RememberDistro
		app.run()
		return
	}

	phaseStarted := time.Now()
	distros, err := wsllauncher.ListDistros(context.Background())
	logBootPhase("launcher.list_distros", phaseStarted)
	if err != nil {
		log.Printf("list distros: %v", err)
	}

	// Pick precedence: --distro override beats saved config beats
	// single-distro auto-pick. A matched override is "transient" — we
	// use it for this run but don't persist to wsl.json, so the
	// developer's `make dev-wsl --distro Foo` doesn't overwrite the
	// user's "real" pick from double-clicking the .exe earlier.
	chosen, transient := resolveChosenDistro(flags, cfg, distros)

	// initialURL controls the page the WebView2 shows during the
	// brief gap between window creation and the WSL backend coming
	// online. Three cases:
	//   - no distros installed → dedicated /wsl-not-installed page
	//     with the `wsl --install` mitigation. Trumps everything;
	//     there's nothing to launch and no picker to render.
	//   - chosen distro (override / saved / single auto-pick) →
	//     /loading interstitial; SetURL flips to the WSL backend
	//     once Launch returns.
	//   - otherwise → /picker so the user can choose.
	initialURL := "/picker"
	switch {
	case len(distros) == 0:
		initialURL = "/wsl-not-installed"
	case chosen != "":
		initialURL = "/loading"
	}

	// buildApp creates the window (and, when chosen != "", kicks off the
	// backend launch) on ApplicationStarted — see its doc for why creation is
	// deferred into the running app loop.
	app := buildApp(distros, initialURL, chosen, transient, false, cfg != nil && cfg.DisableGPUVsync)
	logBootPhase("launcher.before_run", bootStarted)

	app.run()
}

// exportAppDataToWSL sets AGENT_OVERFLOW_WIN_APPDATA + WSLENV in the
// launcher's process environment so the wsl.exe child (and the Linux
// backend it spawns) sees the Windows AppData directory translated to
// its /mnt/c form. WSLENV is the documented mechanism for this; the
// /p flag is the per-variable rule for path translation.
//
// We append AGENT_OVERFLOW_WIN_APPDATA/p to any existing WSLENV the
// user already has set rather than overwriting — a developer with
// PYTHONPATH/p:GOPATH/p in WSLENV shouldn't lose those just because
// they launched the Windows app.
//
// A missing APPDATA is logged and ignored; the WSL backend's
// WSLConfigDir() returns ok=false in that case, the Settings UI
// hides the WSL section, and the launcher falls back to the saved
// config in %APPDATA%\agent-overflow\wsl.json on next launch (or the
// picker, if nothing is saved). This is a defense-in-depth path —
// %APPDATA% is set by Windows for every interactive user.
func exportAppDataToWSL() {
	appdata := os.Getenv("APPDATA")
	if appdata == "" {
		log.Printf("APPDATA unset; WSL Settings UI distro switcher will be unavailable")
		return
	}
	if err := os.Setenv(wsldistro.AppDataEnv, appdata); err != nil {
		log.Printf("set %s: %v", wsldistro.AppDataEnv, err)
		return
	}
	if err := prependWSLENVRule(wsldistro.AppDataEnv + "/p"); err != nil {
		log.Printf("set WSLENV: %v", err)
	}
}

// knownDownloadsFolder resolves the user's Downloads known folder, which
// may be redirected away from %USERPROFILE%\Downloads (OneDrive, a policy
// or the folder's Location tab). A variable so tests can replace it.
var knownDownloadsFolder = func() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Downloads, 0)
}

// exportDownloadsToWSL sets AGENT_OVERFLOW_WIN_DOWNLOADS + WSLENV the way
// exportAppDataToWSL does for AppData, with the /p rule translating the
// folder to its /mnt/c form for the backend's downloadsDir.
//
// A folder that cannot be resolved is logged and not exported. A folder
// /p cannot translate (a UNC redirection) reaches the backend in a form
// wsldistro.WindowsDownloadsDir refuses. Either way the backend falls back
// to its own Downloads resolution, and saving still works.
func exportDownloadsToWSL() {
	dir, err := knownDownloadsFolder()
	if err != nil {
		log.Printf("resolve the Windows Downloads folder: %v; saved files will use the WSL-side default", err)
		return
	}
	if dir == "" {
		log.Printf("the Windows Downloads folder resolved empty; saved files will use the WSL-side default")
		return
	}
	if err := os.Setenv(wsldistro.DownloadsEnv, dir); err != nil {
		log.Printf("set %s: %v", wsldistro.DownloadsEnv, err)
		return
	}
	if err := prependWSLENVRule(wsldistro.DownloadsEnv + "/p"); err != nil {
		log.Printf("set WSLENV: %v", err)
	}
}

// forwardDebugEnvToWSL forwards AGENT_OVERFLOW_DEBUG, when set in the
// launcher's environment, to the WSL-side backend by adding it to
// WSLENV. This lets `make dev-wsl PROVIDER_DEBUG=1` enable raw provider
// stdio capture inside the WSL backend the same way `make dev` does for
// the non-WSL path. End users can also set the env var in their Windows
// shell (or System Properties) and it will reach the backend.
//
// No-op when the var is unset, which is the production default. The
// var is forwarded as a plain string (no /p flag) — its value is a
// comma-separated topic list, not a path.
func forwardDebugEnvToWSL() {
	if os.Getenv("AGENT_OVERFLOW_DEBUG") == "" {
		return
	}
	if err := prependWSLENVRule("AGENT_OVERFLOW_DEBUG"); err != nil {
		log.Printf("forward AGENT_OVERFLOW_DEBUG via WSLENV: %v", err)
	}
}

// prependWSLENVRule prepends rule to WSLENV, preserving any rules a
// developer or another tool has already set. WSLENV uses ":" as the
// separator; wsl.exe processes entries left-to-right, so prepending
// keeps our entries deterministic without dropping prior ones.
func prependWSLENVRule(rule string) error {
	existing := os.Getenv("WSLENV")
	merged := rule
	if existing != "" {
		merged = rule + ":" + existing
	}
	return os.Setenv("WSLENV", merged)
}

// resolveChosenDistro is wsllauncher.ChooseDistro for these flags and the
// saved wsl.json config. The returned bool is the "transient" flag: true
// when the launcher must NOT persist the choice after a successful boot.
func resolveChosenDistro(flags launcherFlags, cfg *wsldistro.Config, distros []wsllauncher.Distro) (string, bool) {
	saved := ""
	if cfg != nil {
		saved = cfg.Distro
	}
	chosen, transient := wsllauncher.ChooseDistro(flags.Distro, flags.RememberDistro, saved, distros)
	if flags.Distro != "" && chosen == "" {
		// --distro pointed at a distro that wsl.exe doesn't know
		// about (typo, distro uninstalled since the env var was set).
		names := make([]string, 0, len(distros))
		for _, d := range distros {
			names = append(names, d.Name)
		}
		log.Printf(
			"warning: --distro %q not found among installed distros (%v); showing picker",
			flags.Distro, names,
		)
	}
	return chosen, transient
}

// openLog opens %APPDATA%\agent-overflow\launcher.log for append (or
// launcher-soak.log under the soak profile — see
// appidentity.StateFileName). The file is best-effort; if AppData isn't
// writable we fall back to stderr only. Logging is essential here
// because the Windows binary has no console UI for surfacing errors
// before the WebView opens.
//
// The soak profile splitting off its own file is what makes watchdog
// evidence attributable: `grep 'render recovery' launcher-soak.log`
// answers a question about one soak run, not about every dev launch
// interleaved with it.
func openLog(profile string) (*os.File, error) {
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		return nil, fmt.Errorf("openLog: AppData unresolvable")
	}
	name := appidentity.StateFileName("launcher.log", appidentity.LauncherMode(launcherMode, profile))
	if err := os.MkdirAll(dir, launcherPrivateDirPerm); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, launcherPrivateDirPerm); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(
		filepath.Join(dir, name),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY,
		launcherLogFilePerm,
	)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(f.Name(), launcherLogFilePerm); err != nil {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	return f, nil
}

// launcherApp is the Wails service exposing PickDistro to the picker
// HTML. It also owns the Launcher / window references so we can flip
// the window URL once the backend boots.
type launcherApp struct {
	wails *application.App
	// window is created on the ApplicationStarted handler goroutine and read by
	// the single-instance callback / launchAndShow; access it via win() (under
	// mu), never the field directly.
	window  *application.WebviewWindow
	distros []wsllauncher.Distro

	mu                sync.Mutex
	launcher          *wsllauncher.Launcher
	launcherWait      *launcherExit
	memoryWatchCancel context.CancelFunc
	memoryGovernor    *governor.Manager
	memoryLease       *governor.Lease
	memoryLeaseCancel context.CancelFunc
	backendBootstrap  *wsllauncher.Bootstrap
	// notificationService presents Windows toasts. notificationClient is the
	// narrow WS bridge back to the WSL backend; notificationCancel stops its
	// reconnect loop on backend exit or launcher shutdown. All are guarded by
	// mu because activation callbacks run independently of launchAndShow.
	notificationService *launcherNotificationService
	notificationClient  *wsllauncher.NotificationClient
	// notificationContext is set by buildApp, so it is never nil.
	notificationContext     context.Context
	notificationCancel      context.CancelFunc
	notificationActivations *wsllauncher.NotificationActivationQueue

	// browserHost is the embedded browser pane's WebView2 environment,
	// built on the first browser:host directive and nil until then
	// (browserhost.go). Guarded by mu like the bridge above, because
	// directives arrive on their own goroutine.
	browserHost *webview2host.Host
	// disableGPUVsync is the wsl.json display preference read at launch
	// (displayBrowserArgs); the pane environment is created later and must
	// get the same switches the app window got.
	disableGPUVsync bool
	// browserReports serializes the host's answers back to the backend.
	// It is deliberately NOT under mu: its deliveries take mu themselves,
	// and submission happens from a WebView2 completion handler on the UI
	// thread, which must never block.
	browserReports *webview2host.ReportQueue
	// paneGeometry holds the SPA's own browser pane geometry reports, posted
	// to the launcher directly (handlePaneGeometryMessage). It exists before
	// the browser host and is safe from any goroutine.
	paneGeometry *webview2host.GeometryMailbox
	// paneFocus holds the SPA's page focus intent arms and withdrawals
	// (handlePaneFocusMessage); safe from any goroutine.
	paneFocus *webview2host.FocusIntents
	// chords routes Ctrl+R to the SPA while it asks for the chord
	// (uikeys.PageChords), reported over the same raw message channel.
	chords *uikeys.PageChords

	// flushGeometry persists the window placement immediately. Set on the
	// ApplicationStarted handler (with window) and read on shutdown as a
	// backstop to the WindowClosing flush; both under mu. nil until that
	// handler runs.
	flushGeometry func()
	// stopWebviewTrim permanently disarms lifecycle memory trim timers on
	// shutdown as a backstop to WindowClosing; under mu.
	stopWebviewTrim func()

	// updateInstalling serializes install directives: one swap in flight at a
	// time, and a directive that arrives while one is running is dropped (see
	// handleUpdateInstall). Not under mu — it is claimed from the notification
	// bridge's dispatch goroutine and held across the whole install, which
	// would otherwise block every lifecycle path that takes the mutex.
	updateInstalling atomic.Bool
	// updateSwap times an install that took the framework's swap, from the
	// directive to this process's end (run); nil until one does. Under mu.
	updateSwap *supervise.SwapTiming
	// shutdownErr is OnShutdown's failed backend teardown, which run ends
	// updateSwap's shutdown with. Under mu.
	shutdownErr error
	// payloadDistro and payloadPath are the running backend's distro and
	// Linux path, recorded by launchAndShow for an in-app update (under mu).
	// payloadTransient is whether that launch saves its distro choice,
	// which the update's relaunch carries (wsllauncher.DistroArgs).
	payloadDistro    string
	payloadPath      string
	payloadTransient bool
	// updateApplyID is the update --update-apply runs for the data root in
	// updateApplyDistro, set before the app starts, with the launch's
	// choice of that distro. updateRunning keeps that window open while
	// it runs.
	updateApplyID        string
	updateApplyDistro    string
	updateApplyTransient bool
	updateRunning        atomic.Bool
	// yielded is set once this applier hid its window for a launch that
	// joined the update.
	yielded atomic.Bool
	// launching refuses a picker launch while another launch, including
	// its update record's recovery, runs.
	launching atomic.Bool
	// migrationRetry is the launch the failure page's Retry runs again
	// (RetryMigration): set when a remembered failed trial stopped that
	// launch's database upgrade, and taken by the one Retry that runs it.
	migrationRetry atomic.Pointer[launchTarget]
	// backendUpdateArgs is what the distro's update record tells the
	// backend this launch starts (ReconcileDecision.BackendArgs).
	backendUpdateArgs atomic.Pointer[[]string]

	// backendURL holds the page URL launchAndShow pointed the WebView at.
	// The reload keybinding (currentBackendURL) falls back to it when the
	// backend cannot answer a fresh one. atomic.Pointer because the writer
	// is launchAndShow (goroutine) and the reader is the Wails event loop.
	backendURL     atomic.Pointer[string]
	startupFailure atomic.Pointer[startuppage.Failure]
	startupDistro  string
	startupCache   wsllauncher.BackgroundCache
	// loading is what /loading.json reports while the backend starts.
	loading startuppage.Status
}

// launchTarget is a launch launchAndShow can run again.
type launchTarget struct {
	distro    string
	transient bool
}

type launcherExit struct {
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func (e *launcherExit) set(err error) {
	e.mu.Lock()
	e.err = err
	close(e.done)
	e.mu.Unlock()
}

func (e *launcherExit) error() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// PickDistro is bound to the picker HTML. It's invoked once when the
// user clicks a distro row. Subsequent invocations are silently
// ignored — the launcher is single-shot for a process lifetime.
//
// The chosen distro is intentionally NOT persisted here: if install or
// Launch fails downstream, persisting up front would trap the user on
// the next boot (the saved distro short-circuits the picker, the
// retry hits the same failure, no escape). launchAndShow persists the
// final {distro, version} pair only after a successful launch.
func (a *launcherApp) PickDistro(name string) error {
	a.mu.Lock()
	already := a.launcher != nil
	a.mu.Unlock()
	if already {
		return errors.New("backend already launched")
	}
	if err := a.validateDistroName(name); err != nil {
		return err
	}
	if !a.launching.CompareAndSwap(false, true) {
		return errors.New("a launch is already in progress")
	}
	defer a.launching.Store(false)

	// Picker selections are user intent — persist on success.
	// launchAndShow owns the WebView URL on every exit path (picker,
	// connectivity-error, or backend URL), so we don't override it here.
	if err := a.launchAndShow(name, false, false); err != nil {
		return err
	}
	return nil
}

// RetryMigration is bound to the failure page a remembered failed database
// upgrade shows. It runs that launch again, and the upgrade with it, which
// the failure memory otherwise stops (docs/specs/app-update.md). Only the
// launch the page was shown for runs, once.
func (a *launcherApp) RetryMigration() error {
	a.mu.Lock()
	already := a.launcher != nil
	a.mu.Unlock()
	if already {
		return errors.New("backend already launched")
	}
	if !a.launching.CompareAndSwap(false, true) {
		return errors.New("a launch is already in progress")
	}
	defer a.launching.Store(false)
	target := a.migrationRetry.Swap(nil)
	if target == nil {
		return errors.New("there is no database upgrade to retry")
	}
	if w := a.win(); w != nil {
		w.SetURL("/loading")
	}
	return a.launchAndShow(target.distro, target.transient, true)
}

// validateDistroName ensures `name` matches one of the distros wsl.exe
// reported when the launcher started. Without this check, unvalidated
// picker input could pass arbitrary strings into the WSL invocation. The
// list is fixed for the launcher's lifetime, so a linear scan is fine.
func (a *launcherApp) validateDistroName(name string) error {
	if name == "" {
		return errors.New("distro name is required")
	}
	for _, d := range a.distros {
		if d.Name == name {
			return nil
		}
	}
	return fmt.Errorf("unknown distro %q", name)
}

// launchAndShow runs the install + launch pipeline and then points
// the visible window at the WSL backend.
//
// transient suppresses persisting the chosen distro to wsl.json on
// success. Used by the --distro override path so a dev-mode run
// doesn't overwrite the user's saved pick from double-clicking the
// .exe earlier.
//
// retryMigration runs a database upgrade the failure memory would stop:
// the person pressed Retry on the page it showed (RetryMigration).
//
// Outer timeout removed — cold WSL2 boot can exceed any single budget
// (the WSL VM itself can take 20+ seconds, then 9P startup, then SQLite
// migrations). Inner phase timeouts (install, bootstrap) bound the
// user-visible wait per step. If the user wants to abort they close
// the window; the Wails OnShutdown hook tears the WSL child down.
func (a *launcherApp) launchAndShow(distro string, transient, retryMigration bool) error {
	ctx := context.Background()

	// The window is created on the ApplicationStarted handler, which kicks off
	// this call (or PickDistro does, after the picker has rendered), so it's set
	// by now; capture it under the mutex once and drive all SetURL calls through
	// it rather than re-reading the shared field.
	w := a.win()
	if w == nil {
		return errors.New("launchAndShow: window not created yet")
	}

	started := time.Now()
	defer logBootPhase("launcher.launch_and_show.total", started)
	a.loading.Begin(started)

	// The distro's update record is reconciled before anything runs in it.
	// A launch it hands off or blocks owns the window from there.
	if !a.reconcileUpdate(ctx, distro, transient) {
		return nil
	}

	phaseStarted := time.Now()
	binPath, cachedPath, err := a.ensurePayloadInstalled(ctx, distro)
	logBootPhase("launcher.ensure_payload", phaseStarted)
	if err != nil {
		w.SetURL("/picker")
		return fmt.Errorf("install payload: %w", err)
	}

	l, bs, err := a.launchAndProbe(ctx, distro, binPath)
	if err != nil && cachedPath && errors.Is(err, errLaunchFailed) {
		// The recorded path is the one thing this boot trusted without
		// asking WSL. If the distro's default user or HOME moved since
		// the install, the spawn dies before its bootstrap line; resolve
		// the path the slow way once, reinstall there, and retry. A
		// path that resolves the same is a real launch failure and falls
		// through to the error page below.
		if fresh, resolveErr := wslHomePath(ctx, distro); resolveErr != nil {
			log.Printf("launcher: recorded payload path %q failed to launch and could not be re-resolved: %v", binPath, resolveErr)
		} else if fresh != binPath {
			log.Printf("launcher: recorded payload path %q is stale; reinstalling at %q", binPath, fresh)
			if installErr := installPayload(ctx, distro, fresh); installErr != nil {
				w.SetURL("/picker")
				return fmt.Errorf("reinstall payload at %q: %w", fresh, installErr)
			}
			binPath = fresh
			l, bs, err = a.launchAndProbe(ctx, distro, binPath)
		}
	}
	// Only the refusal itself: one joined to a failed stop leaves a backend
	// that may still hold the database, and takes the failure page below.
	if pending, ok := err.(*wsllauncher.MigrationsPendingError); ok {
		if !a.migrateBeforeLaunch(ctx, distro, binPath, pending, transient, retryMigration) {
			return nil
		}
		l, bs, err = a.launchAndProbe(ctx, distro, binPath)
	}
	if err != nil {
		page := startupFailurePage(err)
		a.startupFailure.Store(&page)
		if errors.Is(err, wsllauncher.ErrBackendUnreachable) {
			w.SetURL("/connectivity-error")
		} else {
			w.SetURL("/startup-error")
		}
		return fmt.Errorf("backend startup failed: %w", err)
	}
	a.mu.Lock()
	a.backendBootstrap = bs
	a.mu.Unlock()
	if activeProfile != "" {
		if err := writeWSLContainmentEvidence(context.Background(), distro, binPath, bs); err != nil {
			if stopErr := a.stopLaunchedBackend(l, bs); stopErr != nil {
				return errors.Join(fmt.Errorf("write WSL containment evidence: %w", err), stopErr)
			}
			return fmt.Errorf("write WSL containment evidence: %w", err)
		}
	}

	if err := a.startNotificationBridge(bs, distro); err != nil {
		log.Printf("notifications: start launcher bridge: %v", err)
	}

	// Persist the chosen distro + installed payload identity only after the
	// backend has booted successfully. This pairs with PickDistro's
	// deliberate non-persistence on failure: a saved distro short-
	// circuits the picker on next launch, so we only commit it after
	// we've proven the install + launch path works end-to-end.
	//
	// A transient --distro override preserves the chosen default but records
	// the payload it installed. Otherwise a later normal launch could trust an
	// old digest over a binary replaced by the transient launch.
	if err := a.persistSuccessfulLaunch(distro, binPath, !transient); err != nil {
		log.Printf("save config after launch: %v", err)
	}
	a.mu.Lock()
	a.payloadDistro, a.payloadPath, a.payloadTransient = distro, binPath, transient
	a.mu.Unlock()

	// The backend assembles the page URL (main.go webviewPageURL): the
	// client id and page marker that ride on it are its own. It carries
	// no credential — this window's ticket arrives by injection — and it
	// names 127.0.0.1, not "localhost", because Windows resolves
	// "localhost" to both ::1 and 127.0.0.1 and WSL2's
	// localhostForwarding only proxies IPv4, so a ::1 attempt hits
	// Windows-loopback directly and is refused.
	pageURL := bs.PageURL
	// Redacted logging, same shape the probe uses. The URL no longer
	// carries a credential, but launcher.log persists in %APPDATA% across
	// runs and is a likely artifact in user bug reports, so the byte
	// counts stay the whole record.
	log.Printf("backend ready at http://127.0.0.1:%d/ (page url=%d bytes, token=%d bytes)", bs.Port, len(pageURL), len(bs.Token))
	// Publish the URL before SetURL so a reload that lands between
	// SetURL and the SPA's first bootstrap fetch still finds a credential.
	a.backendURL.Store(&pageURL)
	phaseStarted = time.Now()
	w.SetURL(pageURL)
	logBootPhase("launcher.window_set_url", phaseStarted)
	return nil
}

// resetTransportPortArg is the backend flag that discards this
// install's pinned listen port before binding (the backend declares the
// same name from wsllauncher and acts on it in internal/boot/transport_port.go).
// It rides the child's argv rather than an env var deliberately: WSLENV
// passthrough is for diagnostics, and anything load-bearing across the
// WSL boundary belongs in explicit launch args
// (internal/wsllauncher/AGENTS.md).
const resetTransportPortArg = "--" + wsllauncher.ResetTransportPortFlag

// launchAndProbe spawns the WSL backend and proves the Windows host can
// reach its listener, which is the whole reason for the probe: WSL2
// forwards 127.0.0.1:<port> out of the distro over vEthernet, and when
// that forward is missing the backend serves happily inside WSL while
// the WebView2 blank-screens with no feedback.
//
// It retries EXACTLY ONCE, on a fresh transport port, when the first
// attempt was unreachable at the transport layer. That case is not
// hypothetical: the backend pins its listen port per install so the
// webview origin (and every origin-scoped browser store behind it) is
// stable, and the pin is adopted from the ephemeral range — the same
// range Hyper-V/WSL2 excluded port ranges cover, re-seeded on every
// Windows reboot. Nothing on the WSL side can see that: the bind
// SUCCEEDS, so the backend's own pin-clearing never fires, and without
// this retry the app would show /connectivity-error identically on
// every launch, forever, with the mitigation on that page (turn
// localhostForwarding on) already true.
//
// One retry, not a loop: a fresh port costs the user their origin-scoped
// browser state, and if a second port is unreachable too the problem is
// the forwarding path itself, which is exactly what the error page
// describes.
func (a *launcherApp) launchAndProbe(ctx context.Context, distro, binPath string) (*wsllauncher.Launcher, *wsllauncher.Bootstrap, error) {
	l, bs, err := a.launchBackend(ctx, distro, binPath, nil)
	if err != nil {
		return nil, nil, err
	}

	probeErr := a.probeLaunchedBackend(ctx, bs)
	if probeErr == nil {
		return l, bs, nil
	}
	if !retryWithFreshTransportPort(probeErr) {
		if stopErr := a.stopLaunchedBackend(l, bs); stopErr != nil {
			return nil, nil, errors.Join(probeErr, stopErr)
		}
		return nil, nil, probeErr
	}

	log.Printf("launcher: port %d is unreachable from Windows; relaunching the backend on a fresh transport port", bs.Port)
	// Retire the unreachable backend first. It is healthy inside the
	// distro and holds the app's SQLite store; two backends on one data
	// dir would fight over the writer.
	if err := a.stopLaunchedBackend(l, bs); err != nil {
		return nil, nil, err
	}

	l, bs, err = a.launchBackend(ctx, distro, binPath, []string{resetTransportPortArg})
	if err != nil {
		return nil, nil, err
	}
	if retryErr := a.probeLaunchedBackend(ctx, bs); retryErr != nil {
		// Wrapped, so the caller's BootstrapHTTPError classification
		// still reads the retry's own failure; the first attempt rides
		// along as context for launcher.log.
		return nil, nil, fmt.Errorf("%w (also unreachable on the previous port: %v)", retryErr, probeErr)
	}
	return l, bs, nil
}

// profileBackendArgs returns the backend flags this launch profile
// implies.
//
// `--soak` is the internal launcher↔backend WIRE FLAG meaning "isolated
// mocked instance speaking the launcher bootstrap contract": it makes
// the WSL backend rewrite both provider binaries to ao-mockprovider,
// redirect HOME, and open its own data dir, while still printing the
// ordinary headless {port, token} line this launcher parses. The name is
// historical — the soak rig was the first thing to need it — and it is
// launcher-owned, never typed by a user. Both isolated profiles ride it;
// what separates them is `--autopilot`, which arms the soak preset (seed
// two threads, start a never-ending streaming turn). The harness profile
// boots the same instance and then waits for whoever is driving it.
//
// `--launcher-pid` hands the backend this launcher's own Windows pid so
// a deliberate teardown (`ao-harness down`) can close the window too: the
// launcher survives its child's death on purpose, to preserve the
// evidence of a crash.
//
// These ride the child's argv rather than an env var deliberately:
// WSLENV passthrough is for diagnostics, and anything load-bearing
// across the WSL boundary belongs in explicit launch args
// (internal/wsllauncher/AGENTS.md). --data-dir is deliberately NOT
// spelled here: the launcher runs on the Windows side and has no Linux
// path to offer, so the backend resolves its own default.
func profileBackendArgs() ([]string, error) {
	if activeProfile == "" {
		return nil, nil
	}
	identity, err := instanceinfo.CaptureProcessIdentity(os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("capture launcher process identity: %w", err)
	}
	mode := launcherRuntimeMode()
	args := []string{
		"--launcher-pid", strconv.Itoa(os.Getpid()),
		"--launcher-start-time", identity.StartTime,
		"--launcher-executable", identity.Executable,
		"--launcher-profile", mode,
		"--launcher-webview-profile", webviewDataDir(mode),
	}
	switch activeProfile {
	case appidentity.ProfileHarness:
		return append([]string{"--soak"}, args...), nil
	case appidentity.ProfileSoak:
		return append([]string{"--soak", "--autopilot"}, args...), nil
	case appidentity.ProfilePerf:
		return append([]string{"--soak", "--isolated-profile", "perf"}, args...), nil
	default:
		return nil, fmt.Errorf("unknown launcher profile %q", activeProfile)
	}
}

// launchBackend spawns the WSL child and records it as the live
// launcher. extraArgs are appended to the backend's own argv, after the
// profile's own flags.
func (a *launcherApp) launchBackend(ctx context.Context, distro, binPath string, extraArgs []string) (*wsllauncher.Launcher, *wsllauncher.Bootstrap, error) {
	phaseStarted := time.Now()
	if err := a.acquireHarnessReservation(ctx, distro); err != nil {
		return nil, nil, err
	}
	profileArgs, err := profileBackendArgs()
	if err != nil {
		return nil, nil, errors.Join(err, a.releaseHarnessReservation())
	}
	args := append(profileArgs, extraArgs...)
	if update := a.backendUpdateArgs.Load(); update != nil {
		args = append(args, *update...)
	}
	if activeProfile == "" {
		// The ordinary backend never migrates its database live: it
		// refuses, and launchAndShow migrates through a trial first. An
		// isolated profile runs the harness backend on its own data root,
		// which the update commands do not address.
		args = append(args, wsllauncher.RefusePendingMigrationsArgs()...)
	}
	l, bs, err := wsllauncher.Launch(ctx, wsllauncher.LaunchOptions{
		Distro:         distro,
		BinaryPath:     binPath,
		ExtraArgs:      args,
		PassthroughEnv: diagenv.Passthrough(),
		MemoryLimitBytes: func() uint64 {
			if activeProfile != "" {
				return governor.DefaultCeilingBytes
			}
			return 0
		}(),
		UseParentJob: activeProfile != "",
	})
	logBootPhase("launcher.wsl_launch", phaseStarted)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("%w: %w", errLaunchFailed, err), a.releaseHarnessReservation())
	}

	a.mu.Lock()
	a.launcher = l
	waitDone := &launcherExit{done: make(chan struct{})}
	a.launcherWait = waitDone
	if activeProfile != "" {
		a.memoryWatchCancel = startWSLMemoryWatchdog(context.Background(), distro, binPath, bs, governor.DefaultCeilingBytes, func() {
			log.Printf("harness memory watchdog: stopping isolated launcher after WSL safety failure")
			if err := l.Stop(); err != nil {
				log.Printf("harness memory watchdog: stop WSL launcher: %v", err)
			}
			a.mu.Lock()
			app := a.wails
			a.mu.Unlock()
			if app != nil {
				app.Quit()
			}
		})
	}
	a.mu.Unlock()
	go func() { waitDone.set(l.Wait()) }()
	return l, bs, nil
}

// stopLaunchedBackend tears down a backend we are abandoning and clears
// it from the launcher state, so OnShutdown can't later Stop a child
// that a newer launch has already replaced.
func (a *launcherApp) stopLaunchedBackend(l *wsllauncher.Launcher, bs *wsllauncher.Bootstrap) error {
	a.mu.Lock()
	var waitDone *launcherExit
	var watchCancel context.CancelFunc
	if a.launcher == l {
		a.launcher = nil
		waitDone = a.launcherWait
		a.launcherWait = nil
		watchCancel = a.memoryWatchCancel
		a.memoryWatchCancel = nil
		a.backendBootstrap = nil
	}
	a.mu.Unlock()
	if watchCancel != nil {
		watchCancel()
	}
	backendGone := false
	if bs != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if shutdownRequestLanded(a.shutdownBackend(ctx, bs)) {
			if err := waitBackendGone(ctx, bs); err != nil {
				log.Printf("launcher: backend did not finish its shutdown in time: %v", err)
			} else {
				backendGone = true
			}
		}
	}
	stopErr := l.Stop()
	if stopErr != nil {
		log.Printf("launcher: stop backend fallback: %v", stopErr)
	}
	if waitDone != nil {
		select {
		case <-waitDone.done:
			waitErr := waitDone.error()
			if waitErr != nil {
				log.Printf("launcher: backend wrapper exited with error: %v", waitErr)
			}
		case <-time.After(shutdownTimeout):
			return errors.New("launcher backend wrapper did not exit after stop")
		}
	}
	if stopErr != nil {
		return stopErr
	}
	if bs == nil {
		return nil
	}
	if backendGone {
		return a.releaseHarnessReservation()
	}
	return errors.New("backend teardown was not authenticated or confirmed; refusing to reuse its data root")
}

// shutdownRequestLanded decides whether the graceful shutdown may still be
// running after the RPC did not come back clean, and therefore whether the
// launcher should wait for the backend to go away before killing it.
//
// Same classification ClassifyInstallAck applies to the install handshake,
// and for the same reason. A backend that ANSWERED and rejected provably
// did nothing, so waiting for an exit that is not coming would only delay
// the Job Object by the whole budget. Every other failure is ambiguous:
// the request may have landed and taken the transport down with it, which
// is precisely what a graceful shutdown does to the connection carrying
// its own acknowledgement. Killing on that reading is how a backend ends
// up torn down mid-teardown, which is the outcome this door exists to
// remove. A backend that is already gone answers the probe immediately, so
// the ambiguous branch costs nothing in the common failure.
func shutdownRequestLanded(err error) bool {
	if err == nil {
		return true
	}
	var refused *wsllauncher.RPCRefusedError
	if errors.As(err, &refused) {
		log.Printf("launcher: backend refused the authenticated shutdown: %v; using Job Object fallback", err)
		return false
	}
	log.Printf("launcher: authenticated backend shutdown unacknowledged: %v; waiting for exit before the Job Object fallback", err)
	return true
}

// shutdownBackend uses the token from the just-validated bootstrap. The Job
// Object only owns the Windows wsl.exe process and WSL may transfer Linux
// children to wslhost.exe, so closing it is a fallback, never proof that the
// backend or its providers have stopped.
func (a *launcherApp) shutdownBackend(ctx context.Context, bs *wsllauncher.Bootstrap) error {
	client, err := wsllauncher.NewNotificationClient(wsllauncher.NotificationClientConfig{
		WSURL:      fmt.Sprintf("ws://127.0.0.1:%d/ws", bs.Port),
		Token:      bs.Token,
		Present:    func(notify.Send) error { return nil },
		MinBackoff: 20 * time.Millisecond,
		MaxBackoff: 100 * time.Millisecond,
		Logf:       log.Printf,
	})
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go client.Run(runCtx)
	return client.Shutdown(ctx)
}

func waitBackendGone(ctx context.Context, bs *wsllauncher.Bootstrap) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := wsllauncher.ProbeBootstrap(ctx, bs.Port, bs.Token, wsllauncher.ProbeConfig{
			AttemptTimeout: 200 * time.Millisecond,
			Deadline:       300 * time.Millisecond,
			PollInterval:   50 * time.Millisecond,
		}); err != nil && errors.Is(err, wsllauncher.ErrBackendUnreachable) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("backend remained reachable: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// probeLaunchedBackend runs the connectivity probe, publishing the
// backend's startup progress to the loading page, and logs its verdict.
func (a *launcherApp) probeLaunchedBackend(ctx context.Context, bs *wsllauncher.Bootstrap) error {
	phaseStarted := time.Now()
	a.loading.ClearProgress()
	err := wsllauncher.ProbeBootstrap(ctx, bs.Port, bs.Token, wsllauncher.ProbeConfig{
		OnProgress: a.loading.SetProgress,
	})
	logBootPhase("launcher.probe_bootstrap", phaseStarted)
	if err != nil {
		log.Printf("connectivity probe failed: %v", err)
	}
	return err
}

// currentBackendURL returns a page URL for the reload keybinding, or ""
// before the WSL backend has finished booting. "" tells
// uikeys.BrowserWithReload to fall through to the default
// window.Reload() — picker / loading / connectivity-error pages are
// static and reload-safe.
//
// It asks the backend for a FRESH page URL first, because the boot URL
// is a string the backend assembled for one navigation and a rebind (the
// LAN toggle) moves the origin out from under it. The credential is not
// on either URL (the reloaded document is ticketed by injection like
// every other one), so the stored URL is a perfectly good fallback and a
// blip costs a reload nothing. The request is one loopback GET against a
// backend that is by definition serving.
func (a *launcherApp) currentBackendURL() string {
	stored := ""
	if p := a.backendURL.Load(); p != nil {
		stored = *p
	}
	a.mu.Lock()
	bs := a.backendBootstrap
	a.mu.Unlock()
	if bs == nil {
		return stored
	}
	fresh, err := fetchPageURL(bs.Port, bs.Token)
	if err != nil {
		log.Printf("reload: fresh page url unavailable (%v); reusing the launch URL", err)
		return stored
	}
	return fresh
}

// pageTicket mints one one-time page ticket for the SPA document the
// WebView2 has just loaded, or fails before the WSL backend exists.
//
// The launcher owns this window, so the ticket is injected into the
// document rather than written into the URL that loaded it
// (internal/uiwindow.DeliverPageTicket). The failure before a backend is
// what keeps the launcher's own picker / loading / error pages out of the
// delivery path even if one of them ever announced itself as a host page.
func (a *launcherApp) pageTicket() (string, error) {
	a.mu.Lock()
	bs := a.backendBootstrap
	a.mu.Unlock()
	if bs == nil {
		return "", errors.New("page ticket requested before the backend booted")
	}
	answer, err := fetchWebviewPageURL(bs.Port, bs.Token)
	if err != nil {
		return "", err
	}
	return answer.Ticket, nil
}

// pageURLTimeout bounds the reload path's page-URL request. The
// keybinding runs on the WebView2 UI thread, so this is a stall budget
// as much as a network one: the backend is local and answering the
// route from memory.
const pageURLTimeout = 2 * time.Second

// fetchPageURL asks the backend's transport for a bare page URL to
// navigate to. The session token goes in a header — the query slot on
// this backend's routes belongs to the page ticket, and a header keeps
// the credential out of any URL a proxy or log would see.
func fetchPageURL(port int, token string) (string, error) {
	answer, err := fetchWebviewPageURL(port, token)
	if err != nil {
		return "", err
	}
	return answer.URL, nil
}

// fetchWebviewPageURL is the one request behind both halves: the bare
// URL a navigation needs and the ticket the document it produces needs.
// Asking with the webview marker is what splits them, so neither half
// ever appears in the other's string.
func fetchWebviewPageURL(port int, token string) (pagehost.Answer, error) {
	endpoint := fmt.Sprintf("http://127.0.0.1:%d%s%s", port, wsllauncher.PageURLPath, wsllauncher.PageURLWebviewQuery)
	resp, err := wsllauncher.GetWithToken(context.Background(), &http.Client{Timeout: pageURLTimeout}, endpoint, token)
	if err != nil {
		return pagehost.Answer{}, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Printf("launcher: close page url response: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return pagehost.Answer{}, fmt.Errorf("GET %s: status %d", endpoint, resp.StatusCode)
	}
	// One small JSON object; 8 KiB is far past any real page URL and
	// bounds a misbehaving responder.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if err != nil {
		return pagehost.Answer{}, err
	}
	var answer pagehost.Answer
	if err := json.Unmarshal(body, &answer); err != nil {
		return pagehost.Answer{}, fmt.Errorf("decode page url answer: %w", err)
	}
	answer.URL = strings.TrimSpace(answer.URL)
	answer.Ticket = strings.TrimSpace(answer.Ticket)
	if answer.URL == "" || answer.Ticket == "" {
		return pagehost.Answer{}, errors.New("page url answer was missing a half")
	}
	return answer, nil
}

// tolerantMultiWriter is io.MultiWriter without abort-on-first-error.
// Per-writer Write errors are dropped so a closed/disconnected writer
// (notably os.Stderr in a `windowsgui` app) doesn't suppress writes
// to the remaining writers. Always reports len(p) bytes written so
// the log package doesn't see a short-write error and stop logging.
func tolerantMultiWriter(writers ...io.Writer) io.Writer {
	return tolerantWriters(writers)
}

type tolerantWriters []io.Writer

func (t tolerantWriters) Write(p []byte) (int, error) {
	for _, w := range t {
		_, _ = w.Write(p)
	}
	return len(p), nil
}

// retryWithFreshTransportPort decides whether a failed connectivity
// probe is worth one relaunch on a fresh transport port. Only the
// unreachable class qualifies — a startup failure, a refused
// credential, or a host-guard rejection all prove the port is
// reachable, and moving it would cost the user their origin-scoped
// browser state for nothing.
func retryWithFreshTransportPort(err error) bool {
	return errors.Is(err, wsllauncher.ErrBackendUnreachable)
}

// persistSuccessfulLaunch records the installed payload digest, path and version
// to wsl.json once the backend has booted. Called only after a
// successful Launch so a half-broken launcher doesn't trap the user
// on the next boot with a saved-but-broken distro choice.
//
// We re-read wsl.json before mutating so any field the WSL backend
// wrote during the previous session (notably Distro, when the user
// switched via the Settings UI) doesn't get clobbered. The launcher
// owns the installed-payload fields; the backend owns Distro from
// the moment the user picks a different one.
func (a *launcherApp) persistSuccessfulLaunch(distro, binPath string, rememberDistro bool) error {
	if activeProfile != "" {
		// wsl.json is shared with the real instance (and co-written by
		// the WSL backend's Settings distro switch). A profiled launch
		// reads it but never writes it: its install record would make the
		// developer's next real launch skip a payload reinstall it
		// actually needed. This is the choke point rather than the
		// transient flag because the picker path passes transient=false.
		log.Printf("launcher: profile=%s — not persisting the distro choice to wsl.json", activeProfile)
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		// A record that cannot be read is left as it is: writing the
		// install fields over it would drop every field it holds.
		return fmt.Errorf("read wsl.json before recording the launch: %w", err)
	}
	if cfg == nil {
		cfg = &wsldistro.Config{}
	}
	if rememberDistro {
		cfg.Distro = distro
	}
	cfg.InstalledSHA256 = embeddedPayloadFingerprint()
	cfg.InstalledVer = payloadVersion
	cfg.InstalledDistro = distro
	cfg.InstalledBinPath = binPath
	return saveConfig(cfg)
}

// buildApp wires the Wails service + window. We pass the distro list
// at construction time so the picker can render it directly. (A
// freshly-running picker can't query Go for the list because Wails
// service bindings are method-based — the listing-as-data pattern
// keeps the picker UI dumb.)
//
// initialURL selects which static page the WebView2 lands on first.
// "/picker" shows the distro picker; "/loading" shows a spinner
// while we wait for SetURL to flip us over to the WSL backend.
//
// make dev-wsl adds the remote-debugging port (so a developer can
// attach Chrome DevTools / talk CDP from inside WSL) plus the staged
// memory-reduction experiments described in browserArgs.
// win returns the window under the mutex. It's created on the ApplicationStarted
// handler goroutine (see buildApp) while the single-instance callback and
// launchAndShow may read it concurrently; nil until that handler runs.
func (a *launcherApp) win() *application.WebviewWindow {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.window
}

// buildApp wires the Wails app and registers the window-creation handler.
// chosen/transient describe the resolved launch target: when chosen is
// non-empty the handler also kicks off the backend launch (the picker is
// skipped).
//
// applier is the launcher running an --update-apply. It holds no
// single-instance identity, so a launch can run beside it and join the
// update (wsllauncher.Join); that launch owns the identity, the WebView2
// profile with its DevTools port, and notifications. The applier gets its
// own profile and neither of the others.
func buildApp(distros []wsllauncher.Distro, initialURL, chosen string, transient, applier, disableGPUVsync bool) *launcherApp {
	a := &launcherApp{
		distros:                 distros,
		notificationActivations: wsllauncher.NewNotificationActivationQueue(),
		disableGPUVsync:         disableGPUVsync,
		paneGeometry:            webview2host.NewGeometryMailbox(),
		paneFocus:               webview2host.NewFocusIntents(),
		chords:                  uikeys.NewPageChords(),
	}
	a.browserReports = webview2host.NewReportQueue(a.deliverBrowserReport)
	if disableGPUVsync {
		log.Printf("webview2: GPU vsync disabled by Settings > Performance (%s on the app window and the browser pane)", disableGPUVsyncArg)
	}
	a.notificationContext, a.notificationCancel = context.WithCancel(context.Background())
	notificationService := newLauncherNotificationService(func(target notify.Target) {
		a.queueNotificationActivation(target)
	})
	a.notificationService = notificationService
	mode := launcherRuntimeMode()
	title := appidentity.AppTitle(mode)

	// Preserve the previous browser session's Chromium log before this
	// session's WebView2 environment truncates it — see rotateChromeDebugLog.
	profileDir := launcherWebviewDataDir(mode, applier)
	rotateChromeDebugLog(profileDir)

	diagnosticsDir := renderDiagnosticsDir(mode)
	if diagnosticsDir == "" {
		log.Printf("webview2: render-hang diagnostics disabled: %%APPDATA%% is unresolvable")
	} else {
		// One startup line so launcher.log always names the evidence
		// path — a hang report's first grep is this, then the dir.
		log.Printf("webview2: render-hang diagnostics dir: %s", diagnosticsDir)
	}

	singleInstance := wslSingleInstanceOptions(a.win)
	services := []application.Service{
		application.NewService(notificationService),
		application.NewService(a),
	}
	if applier {
		singleInstance = nil
		services = []application.Service{application.NewService(a)}
	}
	a.startupDistro = chosen
	a.startupCache = backgroundCache(chosen)
	hex, err := a.startupCache.Load()
	if err != nil {
		log.Printf("launcher: read window background: %v", err)
	}
	app := application.New(application.Options{
		Name:           title,
		SingleInstance: singleInstance,
		// Route Wails' internal slog into launcher.log. Its default logger
		// writes to stderr, which a GUI subsystem exe discards — that hid
		// the WebView2 process-failure/recovery lines ("webview2: process
		// failed: kind=...") during the mixed-DPI investigation.
		Logger: slog.New(slog.NewTextHandler(log.Writer(), &slog.HandlerOptions{
			Level: wailsLogLevel(mode),
		})),
		Services: services,
		Assets: application.AssetOptions{
			Handler: pickerAssetHandler(distros, hex, func() startuppage.Failure {
				if page := a.startupFailure.Load(); page != nil {
					return *page
				}
				return startupFailurePage(nil)
			}, func() startuppage.Report { return a.loading.Report(time.Now()) }),
		},
		Windows: webviewBrowserOptions(mode, profileDir, diagnosticsDir, !applier, disableGPUVsync),
		// The SPA's browser pane geometry, posted straight to this process
		// (browserhost.go). Wails keeps "wails:" messages for itself.
		RawMessageHandler: a.handleRawMessage,
		// Cancel app shutdown until the user explicitly closes the
		// window. Without this, a transient WSL hiccup during launch
		// would crash us silently.
		PanicHandler: func(d *application.PanicDetails) {
			log.Printf("wails panic: %v", d)
		},
		// Kill the WSL child when the launcher is told to quit. We
		// also lean on the Job Object — this hook is the graceful
		// shutdown path; the Job Object is the unconditional one.
		OnShutdown: func() {
			// Backstop the WindowClosing flush so the final placement is
			// persisted even if that event didn't fire. Uses the tracker's
			// in-memory latest, so it's safe after the window is gone.
			a.mu.Lock()
			flush := a.flushGeometry
			stopTrim := a.stopWebviewTrim
			l := a.launcher
			bs := a.backendBootstrap
			cancelNotifications := a.notificationCancel
			swap := a.updateSwap
			a.mu.Unlock()
			// An install's framework swap quits through here before its
			// Restart returns; its shutdown phase begins now.
			swap.Quitting()
			if stopTrim != nil {
				stopTrim()
			}
			if flush != nil {
				flush()
			}
			// Before Wails closes the windows below us: a pane controller
			// outliving its parent HWND faults inside WebView2. Safe to
			// call from here even though this hook already runs on the main
			// thread, because Wails' dispatch runs the closure inline when
			// it is already there rather than posting to a pump that is
			// blocked on us.
			a.closeBrowserHost()
			if l != nil {
				if err := a.stopLaunchedBackend(l, bs); err != nil {
					log.Printf("launcher: backend teardown: %v", err)
					a.mu.Lock()
					a.shutdownErr = fmt.Errorf("backend teardown: %w", err)
					a.mu.Unlock()
				}
			}
			if cancelNotifications != nil {
				cancelNotifications()
			}
		},
	})
	a.wails = app

	// Without KeyBindings the WebView2 swallows reload/fullscreen and leaves
	// Alt+Left/Right history navigation active, with no menu bar to fall back
	// on. `make dev-wsl` makes
	// this the only window the user touches, so the missing bindings
	// were the most user-visible symptom. BrowserWithReload asks
	// currentBackendURL on each reload, so Ctrl+R navigates to the
	// backend's current bare page URL, whose document is ticketed by
	// injection like the first one.
	//
	// F12 devtools is gated on launcherMode because dev and prod ship
	// the same .exe (only this ldflags string differs) and Wails
	// compiles WebView2 devtools in unconditionally — the binding is
	// the only thing standing between prod users and an inspector.
	keyBindings := a.chords.Bindings(uikeys.BrowserWithReload(a.currentBackendURL))
	if launcherMode == "dev" {
		keyBindings = uikeys.WithDevTools(keyBindings)
	}
	// Context-menu policy lives in the frontend guard
	// (browserHistoryGuard.ts): native menu allowed in editable fields
	// and on selected text, suppressed elsewhere. Don't set
	// DefaultContextMenuDisabled — on WebView2 it would hard-disable
	// the allowed menus below the JS layer. (The picker/loading pages
	// keep their native menu; they're plain trusted HTML with nothing
	// to hide.)
	width, height := 1280, 800
	if mode == appidentity.ModeSoak {
		width, height = soakWindowWidth, soakWindowHeight
	}
	opts := application.WebviewWindowOptions{
		Title:            title,
		Width:            width,
		Height:           height,
		MinWidth:         800,
		MinHeight:        600,
		BackgroundColour: uiwindow.BackgroundColour(hex),
		// Picker / loading first; once Launch returns we SetURL to
		// the WSL backend's localhost port. We can't use the WSL URL
		// up front because we don't know the port until after Launch.
		URL:         initialURL,
		KeyBindings: keyBindings,
	}
	// Reopen where we left off last. The window is created here — on
	// ApplicationStarted — rather than before app.Run() so it materializes
	// synchronously against a live app loop. That's what lets RestoreAndTrack
	// maximize/fullscreen a restored window on the monitor it was saved on and
	// reveal it already in that state (Wails' creation-time maximize lands on
	// the primary and flashes). The placement survives the picker → backend
	// SetURL navigation because it's the same window object, and is stored
	// Windows-side in window.json, not the WSL settings.
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		w, flush := uiwindow.RestoreAndTrack(app, opts, loadWindowGeometry(), windowPlacementSink(applier))
		stopTrim, webviewSuspended := attachWebviewTrimController(w)
		notificationService.setWebviewSuspended(webviewSuspended)
		// Every SPA document this window loads is handed its one-time
		// page ticket here, so the URL the launcher navigates to (and
		// logs, and reports in a window diagnostic) carries no
		// credential at all. Only the SPA announces itself to its host,
		// so the picker / loading / error pages never reach this — and
		// a.pageTicket refuses anyway until a backend exists to mint one.
		uiwindow.DeliverPageTicket(w, a.pageTicket)
		advertisePaneGeometry(w)
		w.OnWindowEvent(events.Common.WindowRuntimeReady, func(*application.WindowEvent) {
			a.chords.DocumentLoaded(w)
		})
		a.mu.Lock()
		a.window = w
		a.flushGeometry = flush
		a.stopWebviewTrim = stopTrim
		a.mu.Unlock()

		// The launch path takes 5-15s on cold boot, so run it off the event
		// goroutine while the window's /loading state covers the gap. We start
		// it only after the window exists so its SetURL calls land.
		go a.afterWindow(chosen, transient)
	})

	return a
}

// afterWindow runs an --update-apply, or finishes an interrupted update and
// then launches the chosen distro. launchAndShow owns the WebView URL on
// every exit path: WSL backend on success, /connectivity-error or /picker on
// failure; this goroutine just logs.
func (a *launcherApp) afterWindow(chosen string, transient bool) {
	if a.updateApplyID != "" {
		a.runUpdateApply(context.Background(), a.updateApplyID, a.updateApplyDistro, a.updateApplyTransient)
		return
	}
	if chosen == "" || !a.launching.CompareAndSwap(false, true) {
		return
	}
	defer a.launching.Store(false)
	if err := a.launchAndShow(chosen, transient, false); err != nil {
		log.Printf("launch backend: %v", err)
	}
}

func (a *launcherApp) startNotificationBridge(bs *wsllauncher.Bootstrap, distro string) error {
	// The picker can select a different distro from the original launch.
	// The ordered background handler owns this copy for all reconnects.
	cache := a.startupCache
	if !strings.EqualFold(distro, a.startupDistro) {
		cache = backgroundCache(distro)
		if _, err := cache.Load(); err != nil {
			log.Printf("launcher: read window background: %v", err)
		}
	}
	client, err := wsllauncher.NewNotificationClient(wsllauncher.NotificationClientConfig{
		WSURL:   fmt.Sprintf("ws://127.0.0.1:%d/ws", bs.Port),
		Token:   bs.Token,
		Present: a.notificationService.present,
		Logf:    log.Printf,
		// The backend stages the new launcher .exe but cannot swap a running
		// Windows executable; this is the callback that does (see update.go).
		HandleUpdateInstall: a.handleUpdateInstall,
		// The backend decides WHEN the renderer should drop its pooled GC
		// pages (frontend input idle + no provider turn); this process owns
		// the WebView2 and is the only one that can fire the GC
		// (webviewtrim.go).
		HandleWebviewTrim: func(reason string) {
			a.mu.Lock()
			w := a.window
			a.mu.Unlock()
			trimRendererMemory(w, reason)
		},
		// The backend owns the SETTING; this process owns the machine's
		// power state. SetThreadExecutionState is a Win32 call the WSL
		// backend cannot make, so keep awake is asserted here
		// (keepawake.go).
		HandleKeepAwake: applyKeepAwakeDirective,
		HandleWindowBackground: func(hex string) {
			if err := uiwindow.SetBackgroundColour(a.win(), uiwindow.BackgroundColour(hex)); err != nil {
				log.Printf("launcher: apply window background: %v", err)
			}
			if err := cache.Save(hex); err != nil {
				log.Printf("launcher: save window background: %v", err)
			}
		},
		// The backend decides what the embedded browser pane shows and
		// where it sits; the controllers that draw it must be child windows
		// of THIS process's HWND, driven from its UI thread (browserhost.go).
		HandleBrowserHost: func(directive webview2host.Directive) {
			a.handleBrowserHostDirective(bs, directive)
		},
		OSIdleActive: osidle.ActiveNow,
	})
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.notificationClient = client
	ctx := a.notificationContext
	startDrain := a.notificationActivations.StartIfPending(true)
	a.mu.Unlock()

	go client.Run(ctx)
	go nativenetwork.Run(ctx, client)
	if startDrain {
		go a.drainNotificationActivations()
	}
	a.mu.Lock()
	waitDone := a.launcherWait
	a.mu.Unlock()
	if waitDone != nil {
		go func() {
			<-waitDone.done
			err := waitDone.error()
			unexpectedExit := ctx.Err() == nil
			a.notificationCancel()
			if err != nil && unexpectedExit {
				log.Printf("notifications: WSL backend exited; stopping launcher bridge: %v", err)
			}
		}()
	}
	return nil
}

func (a *launcherApp) queueNotificationActivation(target notify.Target) {
	uiwindow.Reveal(a.win())
	a.mu.Lock()
	dropped, startDrain := a.notificationActivations.Push(target, a.notificationClient != nil)
	a.mu.Unlock()
	if dropped != nil {
		log.Printf("notifications: pending activation queue full; dropped oldest target kind=%s", dropped.Kind)
	}
	if startDrain {
		go a.drainNotificationActivations()
	}
}

func (a *launcherApp) drainNotificationActivations() {
	for {
		a.mu.Lock()
		client := a.notificationClient
		if client == nil {
			a.notificationActivations.Stop()
			a.mu.Unlock()
			return
		}
		target, ok := a.notificationActivations.Next()
		if !ok {
			a.mu.Unlock()
			return
		}
		ctx := a.notificationContext
		a.mu.Unlock()

		err := client.Activate(ctx, target)
		if ctx.Err() != nil {
			a.mu.Lock()
			a.notificationActivations.Stop()
			a.mu.Unlock()
			return
		}
		// Once an RPC write is attempted, a disconnect is ambiguous: the
		// backend may have emitted activation before its response was lost.
		// Do not retry without an idempotency key; one click must emit at most
		// one frontend event.
		if err != nil {
			log.Printf("notifications: post activation to backend: %v", err)
		}
	}
}

func wslSingleInstanceOptions(window func() *application.WebviewWindow) *application.SingleInstanceOptions {
	return &application.SingleInstanceOptions{
		UniqueID: appidentity.SingleInstanceID("wsl", launcherRuntimeMode()),
		OnSecondInstanceLaunch: func(_ application.SecondInstanceData) {
			uiwindow.Reveal(window())
		},
	}
}

// browserArgs returns the Chromium command-line flags forwarded to
// the embedded WebView2 via Wails' AdditionalBrowserArgs.
//
// Together with browserDisabledFeatures, the unconditional set turns
// off browser-grade subsystems that don't apply to a desktop shell
// pointing at a single trusted localhost origin: telemetry, sync,
// translation, autofill, casting, phishing detection, ping beacons,
// BFCache, and prerendering. Each is pure overhead; none affect
// rendering perf or correctness.
//
// base::Feature toggles do NOT belong here. Wails builds its own
// --disable-features switch (seeded with msSmartScreenProtection) and
// appends AdditionalBrowserArgs after it; Chromium keeps only the last
// occurrence of a duplicated switch, so a raw --disable-features here
// silently clobbered Wails' list (msSmartScreenProtection was being
// re-enabled) — and anything Wails seeds would clobber ours if the
// order ever flipped. Feature toggles go through
// browserDisabledFeatures, which Wails merges into its single switch.
//
// 3D APIs are deliberately left ENABLED. The terminal's xterm renderer
// loads the WebGL addon to draw box-drawing and block/quadrant glyphs
// (U+2500–259F — the half-blocks and quadrants TUI sprite art like
// Claude Code's startup banner is built from) through xterm's
// pixel-perfect custom-glyph atlas. That atlas only runs on the
// canvas/WebGL renderers; the DOM fallback defers those glyphs to the
// system font, which tiles them with visible seams. An earlier
// `--disable-3d-apis` here forced the DOM fallback (WebGL2 context
// creation throws when 3D APIs are off), so block-art rendered
// fragmented — keeping WebGL available is the fix. That flag is
// all-or-nothing: it gates WebGL and WebGPU together, so leaving it off
// also re-enables WebGPU, which the SPA never uses. Exposing the unused
// API is acceptable here because the WebView2 only ever renders the
// bundled SPA over loopback — no untrusted origin reaches the GPU
// stack. Revisit only if a real memory measurement justifies switching
// the terminal to the (CPU) canvas renderer instead.
//
// mode adds the loopback CDP attach point so a developer can talk
// Chrome DevTools / wsjson to the WebView2 from inside WSL, on a
// per-mode port (appidentity.DevToolsPort, distinct for every diagnostic
// profile so all can be attached at once). The protocol is unauthenticated, so
// production gets no port at all. devTools false omits it for a window that
// runs beside the one that owns the mode's port.
//
// disableGPUVsync is the Settings > Performance preference
// (displayBrowserArgs); the browser pane's environment takes the same
// switches through ensureBrowserHost.
//
// --single-process, --enable-low-end-device-mode and a V8 heap cap are
// left out: the first removes the renderer-crash recovery boundary, the
// second slows image decoding, and a heap cap turns a large diff or log
// into a whole-window crash.
func browserArgs(mode string, devTools, disableGPUVsync bool) []string {
	args := []string{
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-default-apps",
		"--disable-sync",
		"--disable-domain-reliability",
		"--disable-client-side-phishing-detection",
		"--no-pings",
		"--no-experiments",
		"--no-default-browser-check",
		// Every byte this webview loads comes from the loopback backend
		// (or the embedded picker page) — the HTTP disk cache can never
		// win anything over a localhost fetch, but Chromium still sizes
		// an index and in-memory bookkeeping for it in the network
		// service. 1 MiB is the practical floor (0 means "default").
		"--disk-cache-size=1048576",
	}
	if port := appidentity.DevToolsPort(mode); devTools && port > 0 {
		args = append(args,
			fmt.Sprintf("--remote-debugging-port=%d", port),
			"--remote-debugging-address=127.0.0.1",
		)
	}
	// Opt-in Chromium logging, written to
	// <WebviewUserDataPath>\EBWebView\chrome_debug.log (rotated per session
	// by rotateChromeDebugLog): GPU/compositor errors, process deaths, and
	// renderer CONSOLE(n) lines — this log is what root-caused the mixed-DPI
	// GPU-kill crash (wails #5732). NOT on by default because WebView2 opens
	// a visible console window whenever Chromium logging is enabled — even
	// for file-only destinations like --enable-logging=file
	// (WebView2Feedback #3192, tracked priority-low with no workaround) —
	// and closing that console CTRL_CLOSE-kills the whole app. Available in
	// prod too: it is explicit opt-in, and field debugging is exactly when
	// it is needed.
	if os.Getenv(webviewLogEnv) != "" {
		args = append(args, "--enable-logging", "--v=1")
	}
	// Opt-in software rendering helps isolate GPU-path costs. Raster and
	// compositing run on the CPU, so this diagnostic can reduce smoothness.
	if os.Getenv(webviewSoftwareEnv) != "" {
		args = append(args, "--disable-gpu")
	}
	args = append(args, displayBrowserArgs(disableGPUVsync)...)
	// Raw switch pass-through for experiments (see webviewExtraArgsEnv).
	// Appended last so an experiment can override an unconditional arg —
	// Chromium keeps the final occurrence of a duplicated switch. A bare
	// --disable-features would still clobber Wails' merged feature list
	// (see the function comment); feature toggles stay out of this knob.
	args = append(args, strings.Fields(os.Getenv(webviewExtraArgsEnv))...)
	return args
}

// webviewBrowserOptions is the one construction path for process-wide WebView2
// configuration. Keeping the final Wails shape pure lets tests inspect every
// mode, including EnabledFeatures, instead of proving only one input slice.
//
// Chromium defaults own text antialiasing and scroller placement. Paired
// overrides can promote content-sized layers and increase raster memory.
func webviewBrowserOptions(mode, userDataDir, diagnosticsDir string, devTools, disableGPUVsync bool) application.WindowsOptions {
	return application.WindowsOptions{
		WndProcInterceptor:    uiwindow.AppearanceMessage,
		AdditionalBrowserArgs: browserArgs(mode, devTools, disableGPUVsync),
		DisabledFeatures:      browserDisabledFeatures(),
		// Stable per-mode WebView2 profile. Without this the profile path
		// defaults to %APPDATA%\<exe name>, and dev builds carry a unique
		// timestamped exe name. A stable path also pins WebView2 diagnostics.
		// Empty (unresolvable %APPDATA%) intentionally takes the Wails default.
		WebviewUserDataPath: userDataDir,
		// Render-hang minidumps and breadcrumbs. Empty disables capture.
		// Field name is the wails fork's, not ours — do not rename it.
		RenderForensicsDir: diagnosticsDir,
	}
}

// browserDisabledFeatures returns the Chromium base::Feature names
// switched off in the WebView2, shipped via Wails'
// WindowsOptions.DisabledFeatures so they merge with Wails' own
// defaults into one --disable-features switch (see browserArgs for why
// a raw flag is unsafe).
func browserDisabledFeatures() []string {
	return []string{
		"Translate",
		"AutofillServerCommunication",
		"MediaRouter",
		"DialMediaRouteProvider",
		"OptimizationHints",
		"IsolateOrigins",
		"site-per-process",
		"BackForwardCache",
		"Prerender2",
		// Chromium's two-finger-trackpad back/forward gesture. Wails
		// already calls PutIsSwipeNavigationEnabled(false), but WebView2
		// ≥ 1.0.2151.40 stopped routing that setting to this
		// Chromium-side touchpad path (WebView2Feedback #4502, open
		// regression) — a horizontal trackpad swipe chaining to the root
		// scroller navigated the window back to the boot-time picker
		// page. browserHistoryGuard.ts can't catch it either: the
		// gesture is handled in the compositor and never surfaces as a
		// cancelable DOM event. Disabling the feature kills it at the
		// source; frontend/src/app.css carries an overscroll-behavior-x
		// backstop in case a future runtime renames the feature.
		"OverscrollHistoryNavigation",
	}
}

// rotateChromeDebugLog renames the previous browser session's
// EBWebView\chrome_debug.log (written when Chromium logging is opted in
// via webviewLogEnv) to chrome_debug.previous.log. Chromium truncates the
// live file at every browser startup, and the session worth autopsying is by
// definition the one that just died — without this rotation, relaunching
// after a blank-window event destroys the only record of why the previous
// browser process shut down. Must run before the WebView2 environment is
// created (i.e. before the window exists). Best-effort: no file or a failed
// rename only costs the post-mortem, never the launch.
func rotateChromeDebugLog(dataDir string) {
	if dataDir == "" {
		return
	}
	src := filepath.Join(dataDir, "EBWebView", "chrome_debug.log")
	if _, err := os.Stat(src); err != nil {
		return
	}
	dst := filepath.Join(dataDir, "EBWebView", "chrome_debug.previous.log")
	if err := os.Rename(src, dst); err != nil {
		log.Printf("launcher: rotate chrome_debug.log: %v", err)
	}
}

// wailsLogLevel picks how much of Wails' internal slog reaches launcher.log:
// debug in the isolated profile instances, info in dev (WebView2 recovery
// narration, window lifecycle), warn+ in production so user logs only carry
// actionable problems.
//
// Both isolated profiles take debug because they are where a render hang
// is reproduced, and part of the watchdog narrative — "render watchdog
// armed", "standing down" — is logged at debug by the pinned wails fork.
// Losing those leaves no record of when the watchdog started watching or
// stopped. The cost lands only on their own
// launcher-<profile>.log, never on the developer's.
func wailsLogLevel(mode string) slog.Level {
	switch mode {
	case appidentity.ModeSoak, appidentity.ModeHarness, appidentity.ModePerf:
		return slog.LevelDebug
	case appidentity.ModeDev:
		return slog.LevelInfo
	default:
		return slog.LevelWarn
	}
}

// webviewDataDir returns the stable WebView2 user-data folder for this
// launcher mode, or "" when %APPDATA% is unresolvable (Wails then falls back
// to its default). Dev, prod, and soak use separate profiles so a dev session
// never pollutes the production cache/cookies — and so a soak run's
// localStorage, IndexedDB thread replica, and Crashpad/chrome_debug.log
// evidence are its own — mirroring the single-instance and window-title
// mode split.
func webviewDataDir(mode string) string {
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		return ""
	}
	return filepath.Join(dir, appidentity.WebviewProfileDir(mode))
}

// launcherWebviewDataDir is webviewDataDir, or for a launcher applying an
// update its own profile beside it: a launch that joins the update runs a
// WebView2 environment on the mode's profile at the same time, and one
// profile shared by two processes needs identical environment options.
func launcherWebviewDataDir(mode string, applier bool) string {
	dir := webviewDataDir(mode)
	if !applier || dir == "" {
		return dir
	}
	return dir + "-update"
}

// renderDiagnosticsDir is where the wails fork's render watchdog writes its
// evidence: one early minidump of the WebView2 browser process after about
// 10s without a liveness answer, minidumps of the browser, renderer and GPU
// processes when it declares a hang, and a breadcrumb JSONL. The hang dumps
// are taken before recovery terminates the browser process, which is the
// only instant the evidence exists: Crashpad writes nothing for a hang.
// Always on, in every mode: a production user's hang report is only fixable
// if the dump was already taken when they hit it. The fork keeps the dumps
// of the 3 newest hangs and the 3 newest early dumps and caps the
// breadcrumb file, so the directory never needs tending. Empty
// (unresolvable %APPDATA%) disables capture rather than failing the launch,
// matching webviewDataDir.
func renderDiagnosticsDir(mode string) string {
	dir, ok := wsldistro.WSLConfigDir()
	if !ok {
		return ""
	}
	return filepath.Join(dir, appidentity.RenderDiagnosticsDir(mode))
}

// run drives the Wails app loop. Errors are logged but don't take
// down the launcher silently — the user sees the WebView regardless.
func (a *launcherApp) run() {
	runErr := a.wails.Run()
	if runErr != nil {
		log.Printf("wails run: %v", runErr)
	}
	// Defensive cleanup: if the user closes the window before the
	// backend finishes booting, OnShutdown still fires, but we run
	// Stop again here as a belt-and-braces. Stop is idempotent.
	a.mu.Lock()
	l := a.launcher
	bs := a.backendBootstrap
	a.mu.Unlock()
	var teardownErr error
	if l != nil {
		if err := a.stopLaunchedBackend(l, bs); err != nil {
			log.Printf("launcher: final backend teardown: %v", err)
			teardownErr = fmt.Errorf("final backend teardown: %w", err)
		}
	}
	// An install that took the framework's swap ends its shutdown here,
	// with what failed in it.
	a.mu.Lock()
	swap := a.updateSwap
	shutdownErr := a.shutdownErr
	a.mu.Unlock()
	swap.End(errors.Join(runErr, shutdownErr, teardownErr))
}

func logBootPhase(phase string, started time.Time) {
	log.Printf("boot: phase=%s duration=%s", phase, time.Since(started).Round(time.Millisecond))
}
