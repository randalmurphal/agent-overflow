package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/shellenv"
	"agent-overflow/internal/testutil/mockexec"
)

// withoutProviderBinaries points every provider at a binary that does not
// exist, so detection spawns nothing.
func withoutProviderBinaries(t *testing.T, app *App) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := app.settings.Update(map[string]any{
		"claudeBinaryPath": filepath.Join(missing, "claude"),
		"codexBinaryPath":  filepath.Join(missing, "codex"),
		"agyBinaryPath":    filepath.Join(missing, "agy"),
	}); err != nil {
		t.Fatal(err)
	}
}

// installedToolsApp is a test App whose PATH refresh answers refresh.
func installedToolsApp(t *testing.T, refresh shellenv.PathRefresh, err error) *App {
	t.Helper()
	app := newTestAppWithStore(t)
	withoutProviderBinaries(t, app)
	app.refreshShellPathFn = func(context.Context) (shellenv.PathRefresh, error) { return refresh, err }
	app.providerDiscoveryCaches.AgyModels.Put("agy", []provider.ModelInfo{{Slug: "cached"}})
	return app
}

func agyCatalogCached(app *App) bool {
	_, ok := app.providerDiscoveryCaches.AgyModels.Get("agy")
	return ok
}

// A PATH that changed drops what the old PATH resolved, and the providers
// are detected again on the new one.
func TestRefreshInstalledToolsForgetsWhatTheOldPathResolved(t *testing.T) {
	t.Parallel()
	app := installedToolsApp(t, shellenv.PathRefresh{Changed: true, Added: 2, Removed: 1}, nil)
	result, err := app.RefreshInstalledTools(context.Background())
	if err != nil {
		t.Fatalf("RefreshInstalledTools: %v", err)
	}
	if !result.PathRefreshed || result.AddedPathEntries != 2 || result.PathError != "" {
		t.Fatalf("result = %+v, want a refreshed PATH with two entries added", result)
	}
	if agyCatalogCached(app) {
		t.Fatal("the model catalog read through the old PATH survived the refresh")
	}
	if len(result.Providers) != len(provider.StandaloneProviders()) {
		t.Fatalf("providers = %+v, want every standalone provider", result.Providers)
	}
}

// A PATH whose folders only moved can resolve a name to another binary, so
// it drops what the old order resolved too.
func TestRefreshInstalledToolsForgetsOnReorder(t *testing.T) {
	t.Parallel()
	app := installedToolsApp(t, shellenv.PathRefresh{Changed: true}, nil)
	result, err := app.RefreshInstalledTools(context.Background())
	if err != nil || !result.PathRefreshed || !result.PathChanged || result.AddedPathEntries != 0 {
		t.Fatalf("RefreshInstalledTools = %+v, %v", result, err)
	}
	if agyCatalogCached(app) {
		t.Fatal("a reordered PATH kept the model catalog the old order resolved")
	}
}

// A refresh that changed nothing keeps what was resolved.
func TestRefreshInstalledToolsKeepsResolutionsWhenPathIsUnchanged(t *testing.T) {
	t.Parallel()
	app := installedToolsApp(t, shellenv.PathRefresh{}, nil)
	result, err := app.RefreshInstalledTools(context.Background())
	if err != nil || !result.PathRefreshed {
		t.Fatalf("RefreshInstalledTools = %+v, %v", result, err)
	}
	if !agyCatalogCached(app) {
		t.Fatal("an unchanged PATH dropped the model catalog")
	}
}

// A login shell that cannot be read keeps the last PATH and its
// resolutions, says why, and the providers are still reported.
func TestRefreshInstalledToolsReportsAFailedProbe(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err     error
		want    string
		problem string
	}{
		"probe":      {errors.New("shellenv: /bin/zsh -ilc: exit status 1"), "exit status 1", "probe_failed"},
		"not synced": {shellenv.ErrNotSynced, "did not read its login shell at startup", "not_synced"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := installedToolsApp(t, shellenv.PathRefresh{}, c.err)
			result, err := app.RefreshInstalledTools(context.Background())
			if err != nil {
				t.Fatalf("a failed probe failed the request: %v", err)
			}
			if result.PathRefreshed || !strings.Contains(result.PathError, c.want) || result.PathProblem != c.problem {
				t.Fatalf("result = %+v, want a PATH error naming %q", result, c.want)
			}
			if !agyCatalogCached(app) {
				t.Fatal("a failed probe dropped what the kept PATH resolved")
			}
			if len(result.Providers) != len(provider.StandaloneProviders()) {
				t.Fatalf("providers = %+v", result.Providers)
			}
		})
	}
}

// A request its caller abandoned fails as abandoned.
func TestRefreshInstalledToolsStopsWithItsCaller(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	app.refreshShellPathFn = func(context.Context) (shellenv.PathRefresh, error) {
		cancel()
		return shellenv.PathRefresh{}, context.Canceled
	}
	if _, err := app.RefreshInstalledTools(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RefreshInstalledTools = %v, want the caller's cancellation", err)
	}
}

// A serve host whose boot found no Chromium offers no browser tools. A
// refresh after a browser is installed finds it: the engine and the MCP
// server serve threads from then on, with no restart.
func TestRefreshInstalledToolsGivesAServeHostItsBrowser(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	withoutProviderBinaries(t, app)
	app.refreshShellPathFn = func(context.Context) (shellenv.PathRefresh, error) { return shellenv.PathRefresh{}, nil }
	app.browser.headlessChromium = true
	chromium := filepath.Join(t.TempDir(), "chromium")
	if _, err := app.settings.Update(map[string]any{"browserChromiumPath": chromium}); err != nil {
		t.Fatal(err)
	}
	app.browser.manager = app.newBrowserManager(t.TempDir(), app.currentSettings())
	app.browser.mcp = appbrowser.NewMCPServer(app.browser.manager, true)
	t.Cleanup(func() { _ = app.browser.mcp.Close(); _ = app.browser.manager.Close() })
	thread, _ := browserTestCaller(t, app, "serve-browser")

	if BrowserToolsAvailable(app) {
		t.Fatal("a serve host with no browser reports one")
	}
	if servers, err := app.browserMCPConfigForThread(thread, "before"); err != nil || servers != nil {
		t.Fatalf("a thread was offered browser tools with no browser: %v, %v", servers, err)
	}
	if err := app.setBrowserThreadMCPEnabled(thread, true); err == nil {
		t.Fatal("browser tools were switched on with no browser")
	}

	result, err := app.RefreshInstalledTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !result.BrowserRetried || result.BrowserAvailable || !strings.Contains(result.BrowserError, chromium) {
		t.Fatalf("result = %+v, want a retry that names the missing browser", result)
	}

	mockexec.WriteFile(t, chromium, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	result, err = app.RefreshInstalledTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !result.BrowserRetried || !result.BrowserAvailable || result.BrowserError != "" {
		t.Fatalf("result = %+v, want the browser found", result)
	}
	if !BrowserToolsAvailable(app) {
		t.Fatal("the transport would still advertise no browser")
	}
	servers, err := app.browserMCPConfigForThread(thread, "after")
	if err != nil || servers[appbrowser.ServerName] == nil {
		t.Fatalf("a thread started after the refresh was offered %v, %v", servers, err)
	}
}

// A desktop keeps its engine: the refresh looks for no browser.
func TestRefreshInstalledToolsLeavesADesktopBrowserAlone(t *testing.T) {
	t.Parallel()
	app, _ := newBrowserTestApp(t)
	withoutProviderBinaries(t, app)
	app.refreshShellPathFn = func(context.Context) (shellenv.PathRefresh, error) { return shellenv.PathRefresh{}, nil }
	result, err := app.RefreshInstalledTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.BrowserRetried || !result.BrowserAvailable || result.BrowserError != "" {
		t.Fatalf("result = %+v, want the desktop's engine unchanged", result)
	}
}
