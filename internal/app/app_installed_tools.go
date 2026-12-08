package app

import (
	"context"
	"errors"
	"log"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/editor"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/shellenv"
)

// InstalledToolsRefresh is what one RefreshInstalledTools found. PATH
// entries stay on the computer; only their count crosses the wire.
type InstalledToolsRefresh struct {
	// PathRefreshed is true when the login shell answered and PATH was
	// recomputed from it.
	PathRefreshed bool `json:"pathRefreshed"`
	// PathError says why the login shell could not be read. PATH then stays
	// as it was.
	PathError string `json:"pathError,omitempty"`
	// PathProblem names why, for a client to word itself: "not_synced"
	// (this boot never read the login shell) or "probe_failed".
	PathProblem string `json:"pathProblem,omitempty"`
	// PathChanged is true when PATH changed at all, reordering included.
	PathChanged bool `json:"pathChanged"`
	// AddedPathEntries counts the PATH entries this refresh added.
	AddedPathEntries int `json:"addedPathEntries"`
	// Providers is every standalone provider's status after the refresh, as
	// GetProviderStatuses reports it.
	Providers []provider.ProviderStatus `json:"providers"`
	// BrowserAvailable is whether this computer has a browser engine now.
	BrowserAvailable bool `json:"browserAvailable"`
	// BrowserRetried is true when this computer, a serve host whose boot
	// found no Chromium, looked for one again.
	BrowserRetried bool `json:"browserRetried"`
	// BrowserError says why that look still found no browser.
	BrowserError string `json:"browserError,omitempty"`
}

// RefreshInstalledTools reads the login shell's PATH again, so tools
// installed since this computer started (a provider CLI, gh, node, go) are
// found by provider detection and by every process started afterwards, then
// reports the providers it now finds. On a serve host whose boot found no
// Chromium it also looks for the browser again. Running sessions keep the
// environment they started with, and configured binary paths still win.
//
//ao:scope access:admin
//ao:route selected
//ao:budget 1m
func (a *App) RefreshInstalledTools(ctx context.Context) (InstalledToolsRefresh, error) {
	var result InstalledToolsRefresh
	refresh := a.refreshShellPathFn
	if refresh == nil {
		refresh = shellenv.RefreshPath
	}
	changed, err := refresh(ctx)
	switch {
	case err == nil:
		result.PathRefreshed, result.PathChanged, result.AddedPathEntries = true, changed.Changed, changed.Added
		if changed.Changed {
			a.forgetPathResolutions()
		}
	case ctx.Err() != nil:
		return InstalledToolsRefresh{}, ctx.Err()
	case errors.Is(err, shellenv.ErrNotSynced):
		result.PathProblem = "not_synced"
		result.PathError = "This computer did not read its login shell at startup, so its PATH cannot be refreshed."
	default:
		log.Printf("refresh installed tools: %v", err)
		result.PathProblem = "probe_failed"
		result.PathError = "Could not read the login shell's PATH (" + err.Error() + ")."
	}
	result.Providers = a.providerStatuses()
	result.BrowserRetried, result.BrowserError = a.retryBrowserEngine()
	result.BrowserAvailable = BrowserToolsAvailable(a)
	return result, nil
}

// forgetPathResolutions drops what was resolved against the previous PATH,
// so the next use resolves against the new one. Pooled Codex and Antigravity
// servers carry the environment they started with into every command they
// run, so idle ones close and busy ones finish their sessions first; the
// model catalogs were read from the binary the old PATH named. Claude starts
// a process per session and needs nothing here. The default Codex binary
// and the upgrade watch's identities are re-read by providerStatuses.
func (a *App) forgetPathResolutions() {
	a.invalidateDefaultCodexBinary()
	a.drainCodexConnections()
	a.drainAgyConnections()
	a.refreshCodexModelCatalog()
	a.refreshAgyModelCatalog()
	editor.RefreshEditors()
}

// retryBrowserEngine looks for Chromium again on a serve host whose boot
// found none, and reports whether it looked and why it still found none.
// Every other deployment keeps its engine.
func (a *App) retryBrowserEngine() (bool, string) {
	manager := a.browser.manager
	options := a.headlessChromiumOptions(a.currentSettings())
	if manager == nil || options == nil {
		return false, ""
	}
	retried, err := manager.RetryUnavailableEngine(*options)
	if err != nil {
		return retried, err.Error()
	}
	return retried, ""
}

// browserMCPServer is the browser MCP server while this computer has a
// browser engine, nil otherwise. A serve host whose boot found no Chromium
// holds the server from boot so a later refresh that finds one needs no new
// server; until then no thread is offered it.
func (a *App) browserMCPServer() *appbrowser.MCPServer {
	if manager := a.browser.manager; manager != nil && !manager.Available() {
		return nil
	}
	return a.browser.mcp
}
