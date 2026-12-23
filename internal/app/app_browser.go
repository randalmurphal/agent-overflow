package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unsafe"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/filepreview"
	"agent-overflow/internal/mcpapp"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
)

// SetBrowserNativeWindow hands the browser manager the desktop window an
// in-process engine hosts its views inside. Call it before Start: the manager
// is built during startup, and a deployment that answers no window gets NO
// engine for the life of the process. A getter (rather than a pointer)
// because the window is created later, on the app loop.
func SetBrowserNativeWindow(a *App, window func() unsafe.Pointer) {
	a.browser.nativeWindow = window
}

// headlessChromiumOptions builds the headless engine's wiring, or nil when
// this deployment did not ask for it. Only the serve boot does
// (UseHeadlessBrowserEngine); every other windowless deployment shares the
// same absent window and must keep getting no engine.
//
// It carries the operator's browserChromiumPath and the orphan reaper that
// ends a browser with the backend. An empty path is the normal value and
// means "find a Chromium on PATH"; nothing is ever downloaded, so a machine
// with no browser simply has no browser tools.
func (a *App) headlessChromiumOptions(current settings.Settings) *appbrowser.HeadlessChromiumOptions {
	if !a.browser.headlessChromium {
		return nil
	}
	return &appbrowser.HeadlessChromiumOptions{
		Binary: current.BrowserChromiumPath, Reaper: a.groupReaper("headless browser"),
	}
}

// newBrowserManager builds the browser manager over dbDir. Its construction
// loads the saved pages of every thread that keeps them
// (browserThreadKeepsPages).
func (a *App) newBrowserManager(dbDir string, current settings.Settings) *appbrowser.Manager {
	return appbrowser.NewManager(dbDir, browserConfigFromSettings(current), appbrowser.ManagerOptions{
		OpenViewerPreview: a.openViewerPreview,
		ServePage:         servePage,
		FakeEngine:        a.browser.mockEngine,
		PaneHost:          a.paneHostOptions(),
		HeadlessChromium:  a.headlessChromiumOptions(current),
		NativeWindow:      a.browser.nativeWindow,
		Accelerators:      a.browserAccelerators,
		KeepThread:        a.browserThreadKeepsPages,
	})
}

// servePage serves the pages of a workspace that need an origin to the
// browser's own tabs.
func servePage(file, workspace, site string) (appbrowser.ServedPage, error) {
	tab, err := filepreview.OpenTab(file, workspace, site)
	if tab == nil || err != nil {
		return nil, err
	}
	return servedTab{tab}, nil
}

// servedTab is a filepreview.Tab as the browser sees it.
type servedTab struct{ *filepreview.Tab }

func (t servedTab) Same(other appbrowser.ServedPage) bool {
	tab, ok := other.(servedTab)
	return ok && t.Tab.Same(tab.Tab)
}

func browserConfigFromSettings(current settings.Settings) appbrowser.Config {
	return appbrowser.Config{
		Enabled:               current.BrowserEnabled,
		PersistSiteData:       current.BrowserPersistSiteData,
		AllowOutsideWorkspace: current.BrowserAllowOutsideWorkspace,
	}
}

func (a *App) browserMCPConfigForThread(thread store.Thread, sessionToken string) (map[string]any, error) {
	if !provider.CapabilitiesForProvider(thread.Provider).SupportsAppManagedMCP {
		return nil, nil
	}
	server := a.browserMCPServer()
	if server == nil {
		// Either this deployment has no browser engine (spec §9), or a
		// focused fixture constructed a bare App without optional
		// subsystems. Both mean the thread is offered no browser server.
		return nil, nil
	}
	return server.RegisterThread(appbrowser.Caller{
		ThreadID:    appbrowser.ThreadID(thread.ID),
		Workspace:   thread.WorkspacePath,
		ProjectRoot: thread.ProjectPath,
		ProjectID:   thread.ProjectID,
	}, sessionToken)
}

// appManagedMCPServers names every MCP server the app registers on a session
// itself. Each one is hidden from the user-config MCP bindings, toggled in
// Settings, and named in the app guide (app_agent_guide.go).
var appManagedMCPServers = []string{appbrowser.ServerName, remoteMCPName, threadMCPName, workflowMCPName, trackerMCPName, readonlyMCPName}

func isAppManagedMCPServer(name string) bool {
	return slices.Contains(appManagedMCPServers, strings.TrimSpace(name))
}

func (a *App) withBrowserMCPRow(thread store.Thread, rows []ThreadMCPServer, live bool) []ThreadMCPServer {
	server := a.browserMCPServer()
	if server == nil {
		return rows
	}
	globalEnabled := a.currentSettings().BrowserEnabled
	threadEnabled := server.ThreadEnabled(thread.ID)
	available := globalEnabled && threadEnabled
	toggleDisabledReason := ""
	if !globalEnabled {
		toggleDisabledReason = "Browser tools are disabled in Settings."
	}
	source := mcpRowSourceConfig
	if live {
		source = mcpRowSourceSession
	}
	for i := range rows {
		if rows[i].Name != appbrowser.ServerName {
			continue
		}
		if !available {
			rows[i].Status = string(mcpstatus.StatusDisabled)
			rows[i].Tools = nil
		}
		rows[i].Source = source
		rows[i].ToggleDisabledReason = toggleDisabledReason
		rows[i].Disabled = !threadEnabled
		return rows
	}
	status := mcpstatus.StatusNotStarted
	if !available {
		status = mcpstatus.StatusDisabled
	}
	return append(rows, ThreadMCPServer{
		Provider:             thread.Provider,
		Name:                 appbrowser.ServerName,
		Status:               string(status),
		Disabled:             !threadEnabled,
		Source:               source,
		ToggleDisabledReason: toggleDisabledReason,
	})
}

func (a *App) setBrowserThreadMCPEnabled(thread store.Thread, enabled bool) error {
	if !a.currentSettings().BrowserEnabled {
		return fmt.Errorf("browser tools are disabled in Settings")
	}
	if a.browserMCPServer() == nil {
		return fmt.Errorf("browser tools are not available in this deployment")
	}
	a.browser.mcp.SetThreadEnabled(thread.ID, enabled)
	if _, ok := a.sessionManager().get(thread.ID); !ok {
		a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.Provider(thread.Provider), Name: appbrowser.ServerName})
		return nil
	}
	if err := a.mcpService().ApplyManagedServerEnabled(thread.ID, appbrowser.ServerName, enabled); err != nil {
		a.browser.mcp.SetThreadEnabled(thread.ID, !enabled)
		return err
	}
	a.refreshAgyMCP(thread.ID)
	a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.Provider(thread.Provider), Name: appbrowser.ServerName})
	return nil
}

// closeThreadBrowserPages closes the pages a deleted or archived
// conversation owns, suspended ones included. Its browser tools calls finish
// first, so none opens a page after the close; the caller's thread lock keeps
// a session start from registering the thread again meanwhile. A companion
// action bound before the close opens no page after it (Manager.BindThread).
func (a *App) closeThreadBrowserPages(threadID string) error {
	if a.closeBrowserPagesFn != nil {
		return a.closeBrowserPagesFn(threadID)
	}
	if a.browser.manager == nil {
		return nil
	}
	if a.browser.mcp != nil {
		a.browser.mcp.Retire(threadID)
	}
	// Cleanup a delete, archive or handoff owes: it finishes under
	// shutdown, bounded by its own timeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.lifeCtx()), 10*time.Second)
	defer cancel()
	return a.browser.manager.CloseThread(ctx, appbrowser.ThreadID(threadID))
}

// suspendThreadBrowserPages unloads the browser pages of a thread whose idle
// provider session the reaper ended. They stay in the thread's page list and
// reload on their next use. Shutdown cancels it between pages: a desktop
// shutdown holds the UI thread every engine call needs, and Close saves the
// pages still live.
func (a *App) suspendThreadBrowserPages(threadID string) error {
	if a.browser.manager == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(a.lifeCtx(), 10*time.Second)
	defer cancel()
	return a.browser.manager.SuspendThread(ctx, appbrowser.ThreadID(threadID))
}

// browserThreadKeepsPages answers at boot whether a thread's saved browser
// pages still belong to it: the thread exists and is not archived. Pages a
// delete or archive could not close (the app stopped mid-way) go here.
func (a *App) browserThreadKeepsPages(threadID appbrowser.ThreadID) (bool, error) {
	thread, err := a.browserThread(string(threadID))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !thread.Archived, nil
}

// ClearBrowserSiteData closes every browser page before clearing the
// engines' profile data (Manager.ClearSiteData), so no open profile writes
// cleared cookies back to disk.
//
//ao:scope terminal:operate
//ao:route home
func (a *App) ClearBrowserSiteData() error {
	if a.browser.manager == nil {
		return fmt.Errorf("browser manager unavailable")
	}
	ctx, cancel := context.WithTimeout(a.lifeCtx(), 30*time.Second)
	defer cancel()
	return a.browser.manager.ClearSiteData(ctx)
}

func patchTouchesBrowserSettings(patch map[string]any) bool {
	for _, key := range []string{"browserEnabled", "browserPersistSiteData", "browserAllowOutsideWorkspace"} {
		if _, ok := patch[key]; ok {
			return true
		}
	}
	return false
}

func (a *App) scheduleBrowserSettings(next settings.Settings) {
	if !next.BrowserEnabled && a.browser.mcp != nil {
		// Revoke authority before the async process teardown begins. Enabling
		// takes the opposite order in applyBrowserSettings: the manager must be
		// ready to accept calls before the tool list becomes visible.
		a.browser.mcp.SetEnabled(false)
	}
	generation := a.browser.settingsGeneration.Add(1)
	a.browser.applyWG.Go(func() {
		a.browser.applyMu.Lock()
		defer a.browser.applyMu.Unlock()
		if generation != a.browser.settingsGeneration.Load() {
			return
		}
		a.applyBrowserSettings(next)
	})
}

func (a *App) applyBrowserSettings(next settings.Settings) {
	if a.browser.manager != nil {
		if err := a.browser.manager.Reconfigure(browserConfigFromSettings(next)); err != nil {
			log.Printf("browser: apply settings: %v", err)
		}
	}
	if a.browser.mcp != nil {
		a.browser.mcp.SetEnabled(next.BrowserEnabled)
	}
	// Compare against the last provider refresh, not UpdateSettings' immediate
	// previous snapshot. A later site-data/authority update may supersede a
	// queued enable update before its worker runs; the final worker must still
	// deliver that skipped enable transition to live provider sessions.
	if a.browser.liveEnabled.Swap(next.BrowserEnabled) != next.BrowserEnabled {
		a.refreshLiveBrowserMCP(next.BrowserEnabled)
		a.refreshAllAgyMCP()
		for _, providerName := range []mcpstatus.Provider{mcpstatus.ProviderClaude, mcpstatus.ProviderCodex, mcpstatus.ProviderAgy} {
			a.mcpStatus().Invalidate(mcpstatus.Key{Provider: providerName, Name: appbrowser.ServerName})
		}
	}
}

func (a *App) refreshLiveBrowserMCP(enabled bool) {
	for _, live := range a.sessionManager().browserMCPSessions() {
		threadEnabled := enabled && (a.browser.mcp == nil || a.browser.mcp.ThreadEnabled(live.ThreadID))
		threadID := live.ThreadID
		// Members of applyWG like the apply that starts them, so shutdown
		// joins them before the sessions they reach close.
		a.browser.applyWG.Go(func() {
			if err := a.mcpService().ApplyManagedServerEnabled(threadID, appbrowser.ServerName, threadEnabled); err != nil {
				a.emitWireErrorToThread(threadID, "browser tools: live provider refresh failed: "+mcpapp.SanitizeError(err.Error()))
			}
		})
	}
}
