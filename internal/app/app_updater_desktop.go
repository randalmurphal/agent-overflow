//go:build !nogui

// app_updater_desktop.go is the native Wails adapter for internal/appupdate.
// It stays behind !nogui because only the desktop process owns an
// application.App and its framework updater handle.
package app

import (
	"log"
	"net/http"
	"runtime"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/selfupdate"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/updater"
)

// desktopUpdaterHost adapts a Wails desktop application to updater.Host while
// forwarding framework events synchronously in emit order directly to
// appupdate.Service. Using app.Updater's default Wails event bus would fan each
// event name onto an independent async listener mailbox, allowing an earlier
// Installing or Progress callback to land after Ready.
type desktopUpdaterHost struct {
	service *appupdate.Service
	quit    func()
}

func (h *desktopUpdaterHost) Emit(name string, data ...any) bool {
	var payload any
	if len(data) > 0 {
		payload = data[0]
	}
	h.service.ForwardFrameworkEvent(name, payload)
	return true
}

func (h *desktopUpdaterHost) OnEvent(string, func(any)) func() { return func() {} }

func (h *desktopUpdaterHost) OpenWindow(updater.WindowOptions) updater.WindowHandle { return nil }

func (h *desktopUpdaterHost) Quit() {
	if h.quit != nil {
		h.quit()
	}
}

// InitUpdater constructs a standalone Wails updater wired through
// desktopUpdaterHost so framework events forward synchronously in emit order
// onto the transport bus. Called once from runDesktop after application.New
// and before the transport server starts, so the configured service is visible
// to RPC handlers without a race.
//
// It leaves the service unconfigured (the RPCs report unsupported) for
// unstamped "dev" builds, for Linux installs the swap could never write to
// (see internal/selfupdate/linuxgate.go), and on any provider/init failure
// (logged): in-app updates simply stay unavailable while the app runs
// normally. Failing to set up the updater must never block startup.
//
// trial, when non-nil, applies this app's updates through a helper with a
// database snapshot and a trial (appupdate.DesktopTrial); the app quits
// through its ordinary shutdown once the helper has the update.
func InitUpdater(appService *App, app *application.App, trial appupdate.DesktopTrial) {
	if !InitWindowUpdater(appService.updater, app, appService.version, nil) || trial == nil {
		return
	}
	if err := appService.updater.ConfigureDesktopTrial(trial, app.Quit); err != nil {
		log.Printf("updater: the update trial is unavailable: %v", err)
	}
}

// InitWindowUpdater shares the native update adapter with frontend-only windows.
// Call before serving their page so handlers never observe partial configuration.
// It reports whether the updater is configured.
func InitWindowUpdater(service *appupdate.Service, app *application.App, version string, relaunchArgs []string) bool {
	if version == "dev" {
		log.Printf("updater: disabled for dev build (version=%q)", version)
		return false
	}

	// Native-Linux preflight: an AppImage's squashfs mount is read-only, and
	// a system-wide install (/usr/bin, /opt) is not writable by the user
	// running us. Neither can host the in-place binary swap, so report the
	// feature unsupported now rather than after a tens-of-MB download. See
	// internal/selfupdate/linuxgate.go; macOS is deliberately unaffected.
	if runtime.GOOS == "linux" {
		if reason := selfupdate.LinuxUpdaterBlocked(); reason != "" {
			log.Printf("updater: %s — in-app updates disabled", reason)
			return false
		}
	}

	// No global client timeout: the same client streams the (tens-of-MB)
	// release binary, and http.Client.Timeout caps the WHOLE exchange
	// including the body read — a fixed cap would abort downloads on slow
	// links. Per-call deadlines via context (UpdaterCheckTimeout /
	// updaterDownloadTimeout) bound each operation instead; DefaultTransport
	// still applies sane dial / TLS-handshake timeouts. Shared with the
	// targetable wrapper so list/by-tag API calls use the same client.
	handle := updater.New(&desktopUpdaterHost{
		service: service,
		quit:    app.Quit,
	})
	if err := service.Configure(handle, appupdate.Config{
		CurrentVersion: version,
		RelaunchArgs:   relaunchArgs,
		Platform:       runtime.GOOS,
		Arch:           runtime.GOARCH,
		HTTPClient:     &http.Client{},
	}); err != nil {
		log.Printf("updater: init failed: %v — in-app updates disabled", err)
		return false
	}

	// The framework's Restart quits through this shutdown before it
	// returns, and a swap's shutdown phase begins here.
	app.OnShutdown(service.RestartQuitting)
	log.Printf("updater: configured (current version %s)", version)
	return true
}
