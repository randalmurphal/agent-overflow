package app

import (
	"context"
	"fmt"
	"strings"

	"agent-overflow/internal/editor"
	"agent-overflow/internal/wsldistro"
	"agent-overflow/internal/wsllauncher"
)

// wslHost is the WSL host the launcher-preference methods read and write.
// A nil field uses the production implementation. editor.IsWSL caches its
// /proc read, so tests set these fields on the App they build instead.
type wslHost struct {
	isWSL       func() bool
	listDistros func(context.Context) ([]wsllauncher.Distro, error)
	configDir   func() (string, bool)
	loadConfig  func(string) (*wsldistro.Config, error)
	saveConfig  func(string, *wsldistro.Config) error
}

func (a *App) wslIsWSL() bool {
	if a.wsl.isWSL != nil {
		return a.wsl.isWSL()
	}
	return editor.IsWSL()
}

func (a *App) wslListDistros(ctx context.Context) ([]wsllauncher.Distro, error) {
	if a.wsl.listDistros != nil {
		return a.wsl.listDistros(ctx)
	}
	return wsllauncher.ListDistros(ctx)
}

func (a *App) wslConfigDir() (string, bool) {
	if a.wsl.configDir != nil {
		return a.wsl.configDir()
	}
	return wsldistro.WSLConfigDir()
}

func (a *App) wslLoadConfig(dir string) (*wsldistro.Config, error) {
	if a.wsl.loadConfig != nil {
		return a.wsl.loadConfig(dir)
	}
	return wsldistro.Load(dir)
}

func (a *App) wslSaveConfig(dir string, cfg *wsldistro.Config) error {
	if a.wsl.saveConfig != nil {
		return a.wsl.saveConfig(dir, cfg)
	}
	return wsldistro.Save(dir, cfg)
}

// IsWSL reports whether the backend is running inside a WSL
// distribution.
//
//ao:scope threads:read
//ao:route home
func (a *App) IsWSL() (bool, error) {
	return a.wslIsWSL(), nil
}

// ListWSLDistros returns the WSL distros reported by `wsl.exe -l -v`
// over WSL interop, or nil + nil on non-WSL hosts. Re-queries each
// call so a distro installed mid-session shows up without a restart.
//
//ao:scope host
//ao:route home
func (a *App) ListWSLDistros() ([]wsllauncher.Distro, error) {
	if !a.wslIsWSL() {
		return nil, nil
	}
	distros, err := a.wslListDistros(a.lifeCtx())
	if err != nil {
		return nil, fmt.Errorf("list WSL distros: %w", err)
	}
	return distros, nil
}

// GetWSLDistroPreference returns the distro the Windows launcher is
// configured to boot into on next launch, or "" when the preference
// isn't readable: not running under WSL, the launcher didn't inject
// AGENT_OVERFLOW_WIN_APPDATA, or the wsl.json file doesn't exist yet.
//
//ao:scope host
//ao:route home
func (a *App) GetWSLDistroPreference() (string, error) {
	if !a.wslIsWSL() {
		return "", nil
	}
	dir, ok := a.wslConfigDir()
	if !ok {
		return "", nil
	}
	cfg, err := a.wslLoadConfig(dir)
	if err != nil {
		return "", fmt.Errorf("read launcher config: %w", err)
	}
	if cfg == nil {
		return "", nil
	}
	return cfg.Distro, nil
}

// SetWSLDistroPreference persists the new distro pick to the
// launcher's wsl.json. The change applies on the next Windows-side
// launch; the running backend stays in its current distro for the
// remainder of this session.
//
// Validates `name` against the live wsl.exe distro list so a typo or
// stale reference can't trap the user with an unbootable saved pick.
// Install metadata is preserved by load-mutate-save; the launcher owns it.
//
//ao:scope host
//ao:route home
//ao:stepup
func (a *App) SetWSLDistroPreference(name string) (string, error) {
	if !a.wslIsWSL() {
		return "", fmt.Errorf("WSL distro preference is only writable from a WSL backend")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("distro name is required")
	}
	distros, err := a.wslListDistros(a.lifeCtx())
	if err != nil {
		return "", fmt.Errorf("list WSL distros: %w", err)
	}
	found := false
	for _, d := range distros {
		if d.Name == name {
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("distro %q not found among installed distros", name)
	}
	dir, ok := a.wslConfigDir()
	if !ok {
		return "", fmt.Errorf("launcher config directory unavailable; was this backend started via the Windows launcher?")
	}
	cfg, err := a.wslLoadConfig(dir)
	if err != nil {
		return "", fmt.Errorf("read launcher config: %w", err)
	}
	if cfg == nil {
		cfg = &wsldistro.Config{}
	}
	cfg.Distro = name
	if err := a.wslSaveConfig(dir, cfg); err != nil {
		return "", fmt.Errorf("write launcher config: %w", err)
	}
	return name, nil
}

// GetWebviewGPUVsyncDisabled reports the Windows launcher's GPU vsync
// preference: saved, and as this session's launcher started with it. The
// launcher reads wsl.json at its start and then starts this backend, which
// stops with it, and nothing but SetWebviewGPUVsyncDisabled writes the
// preference, which records first: so the first successful read here is the
// launcher's value. Both values are false when the preference isn't readable:
// not running under WSL, no launcher-injected AGENT_OVERFLOW_WIN_APPDATA,
// or no wsl.json yet.
//
//ao:scope host
//ao:route home
func (a *App) GetWebviewGPUVsyncDisabled() (LaunchSetting, error) {
	if !a.wslIsWSL() {
		return LaunchSetting{}, nil
	}
	dir, ok := a.wslConfigDir()
	if !ok {
		return LaunchSetting{}, nil
	}
	cfg, err := a.wslLoadConfig(dir)
	if err != nil {
		return LaunchSetting{}, fmt.Errorf("read launcher config: %w", err)
	}
	saved := cfg != nil && cfg.DisableGPUVsync
	return LaunchSetting{Value: saved, Launched: a.launchGPUVsync.record(saved)}, nil
}

// SetWebviewGPUVsyncDisabled persists the GPU vsync preference to the
// launcher's wsl.json. The launcher reads it once at start, so the change
// applies on the next Windows-side launch; this session's WebView2
// environments keep their current flags, which the answer reports.
// Distro and install metadata are preserved by load-mutate-save.
//
//ao:scope host
//ao:route home
//ao:stepup
func (a *App) SetWebviewGPUVsyncDisabled(disabled bool) (LaunchSetting, error) {
	if !a.wslIsWSL() {
		return LaunchSetting{}, fmt.Errorf("the GPU vsync preference is only writable from a WSL backend")
	}
	dir, ok := a.wslConfigDir()
	if !ok {
		return LaunchSetting{}, fmt.Errorf("launcher config directory unavailable; was this backend started via the Windows launcher?")
	}
	cfg, err := a.wslLoadConfig(dir)
	if err != nil {
		return LaunchSetting{}, fmt.Errorf("read launcher config: %w", err)
	}
	if cfg == nil {
		cfg = &wsldistro.Config{}
	}
	launched := a.launchGPUVsync.record(cfg.DisableGPUVsync)
	cfg.DisableGPUVsync = disabled
	if err := a.wslSaveConfig(dir, cfg); err != nil {
		return LaunchSetting{}, fmt.Errorf("write launcher config: %w", err)
	}
	return LaunchSetting{Value: disabled, Launched: launched}, nil
}
