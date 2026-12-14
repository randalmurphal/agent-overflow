package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/transport"
)

type BrowserCompanionAction struct {
	Kind    string `json:"kind"`
	PageID  string `json:"pageId,omitempty"`
	Address string `json:"address,omitempty"`
	// Index is the relative step for "step" (1 next, -1 previous,
	// wrapping).
	Index int `json:"index"`
	// Beside and After are where a "move" drops PageID: beside the tab
	// Beside, after it when After and before it otherwise. The Manager
	// resolves the position from that neighbor at the move's turn
	// (Manager.MoveCompanionPage).
	Beside string `json:"beside,omitempty"`
	After  bool   `json:"after,omitempty"`
	// Jar is the cookie jar for "jar": worktree, project, thread or private.
	Jar string `json:"jar,omitempty"`
	// Confirmed says the user agreed, for "jar", to lose the live tabs' page
	// state. Unconfirmed, a switch with a live tab is refused with code
	// browser_jar_unconfirmed and changes nothing; the pane asks and sends
	// it again confirmed.
	Confirmed bool `json:"confirmed,omitempty"`
	// Mount and Intent name a page focus intent for "focus-page" and
	// "focus-page-withdraw": the pane mount and its number for the request.
	// Mount alone is the pane a "jar" switch was chosen in, which it acts
	// on the browser of (Manager.BindMount).
	Mount  string `json:"mount,omitempty"`
	Intent uint64 `json:"intent,omitempty"`
	// Select numbers a user's tab selection made in Mount ("activate",
	// "step", "show-browser", and the "new", "reopen", "duplicate" and
	// "download-open" that select the tab they open) and a close ("close",
	// "close-others", "close-right"), consecutive from 1 in each Epoch of a
	// mount in the order the user acted. The Manager admits a mount's
	// commands in that order (internal/browser/selection.go). A close
	// requires Mount, Epoch and Select; a selection carries all three or
	// none, and with none applies in arrival order. Validated by
	// parseCompanionAction.
	Select uint64 `json:"select,omitempty"`
	// Epoch is the client's run of numbered commands Select counts in, from
	// 1: the client starts the next one only when every command it sent in
	// this one has answered or failed, and the Manager then refuses what
	// arrives of an older one.
	Epoch uint64 `json:"epoch,omitempty"`
	// DownloadID names one of the thread's downloads (ThreadDownload.ID)
	// for "download-cancel", "download-reveal" and "download-open".
	DownloadID string `json:"downloadId,omitempty"`
}

// browserCaller reads the thread's row as the browser's Caller, for a read
// of the thread's browser as it is now.
func (a *App) browserCaller(ctx context.Context, threadID string) (appbrowser.Caller, error) {
	id := appbrowser.ThreadID(strings.TrimSpace(threadID))
	if id.IsViewer() {
		if !transport.ConnStateFromContext(ctx).HostWindow() {
			return appbrowser.Caller{}, errBrowserPaneNotHostWindow
		}
		return appbrowser.ViewerCaller(id)
	}
	thread, err := a.browserThread(string(id))
	if err != nil {
		return appbrowser.Caller{}, err
	}
	return appbrowser.Caller{
		ThreadID: appbrowser.ThreadID(thread.ID), Workspace: thread.WorkspacePath, ProjectRoot: thread.ProjectPath, ProjectID: thread.ProjectID,
	}, nil
}

// bindBrowser binds an action to the thread's browser lifetime, before it
// reads the thread's row: a close of the thread after the read is one the
// action's Access sees, so the action changes nothing after it and its
// End answers appbrowser.ErrThreadClosed. A thread whose row cannot be read
// leaves no lifetime behind (Manager.BindThread).
func (a *App) bindBrowser(ctx context.Context, threadID string) (appbrowser.Access, error) {
	return a.browser.manager.BindThread(appbrowser.ThreadID(strings.TrimSpace(threadID)), func() (appbrowser.Caller, error) {
		return a.browserCaller(ctx, threadID)
	})
}

// bindBrowserOfPane binds an action to the browser lifetime the pane mount
// attached to (Manager.BindMount), before it reads the thread's row: a
// mount that is gone is refused with appbrowser.ErrMountGone, and one whose
// browser was closed changes nothing (appbrowser.ErrThreadClosed).
func (a *App) bindBrowserOfPane(ctx context.Context, threadID string, mount appbrowser.MountID) (appbrowser.Access, error) {
	return a.browser.manager.BindMount(appbrowser.ThreadID(strings.TrimSpace(threadID)), mount, func() (appbrowser.Caller, error) {
		return a.browserCaller(ctx, threadID)
	})
}

// BrowserCompanionThreadState answers the thread's current page/session
// snapshot without acquiring anything. The `browser:companion-state` channel
// is ephemeral (no replay), so a freshly loaded UI has no way to know a
// thread already has live pages — this is the hydration read behind the chat
// header's browser chip and the pane-reopen reconcile.
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionThreadState(ctx context.Context, threadID string) (appbrowser.CompanionEvent, error) {
	if a.browser.manager == nil {
		return appbrowser.CompanionEvent{}, fmt.Errorf("browser manager unavailable")
	}
	caller, err := a.browserCaller(ctx, threadID)
	if err != nil {
		return appbrowser.CompanionEvent{}, err
	}
	return a.browser.manager.CompanionState(caller), nil
}

// BrowserCompanionPaneAttach registers the calling connection's mounted pane
// surface for a thread. The native view is presented only while a mount with
// a paintable rect exists, so connection cleanup guarantees a dead UI can
// never leave a browser view painted over a window that no longer renders
// the pane under it.
//
// Only the host's own window may mount one: the native view lives in that
// window, so a pane in another client holding the launch credential, such
// as a browser tab on this machine, would be a mount nothing can be shown
// in. That client shows what a connected browser shows
// (transport.ConnState.HostWindow; the SPA's canUseNativeBrowser).
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionPaneAttach(ctx context.Context, threadID string) (appbrowser.CompanionSubscription, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return appbrowser.CompanionSubscription{}, err
	}
	manager := a.browser.manager
	if manager == nil {
		return appbrowser.CompanionSubscription{}, fmt.Errorf("browser manager unavailable")
	}
	if !conn.HostWindow() {
		return appbrowser.CompanionSubscription{}, errBrowserPaneNotHostWindow
	}
	caller, err := a.browserCaller(ctx, threadID)
	if err != nil {
		return appbrowser.CompanionSubscription{}, err
	}
	// The connection holds the mount from the moment it is published until
	// it is detached, by whichever connection asks.
	return manager.AttachPane(caller, func(mount appbrowser.MountID) (func(), error) {
		tie, err := conn.Bind(companionPaneCleanupKey(string(mount)), func() { manager.DetachPane(mount) })
		if err != nil {
			return nil, fmt.Errorf("browser: %w", err)
		}
		return tie.Untie, nil
	})
}

// BrowserCompanionPaneDetach releases a pane mount; the connection that
// attached it is untied (browser.PaneTie).
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionPaneDetach(ctx context.Context, paneID string) error {
	if a.browser.manager != nil {
		a.browser.manager.DetachPane(appbrowser.MountID(paneID))
	}
	return nil
}

func companionPaneCleanupKey(id string) string { return "companion-pane:" + id }

var errBrowserPaneNotHostWindow = errors.New("browser: the browser pane shows only in this computer's app window")

// BrowserCompanionPaneRect reports where the mounted pane's host rect sits,
// coalesced to one call per changed frame by the frontend.
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionPaneRect(paneID string, rect appbrowser.PaneRect) error {
	if a.browser.manager == nil {
		return fmt.Errorf("browser manager unavailable")
	}
	return a.browser.manager.SetPaneRect(appbrowser.MountID(paneID), rect)
}

// BrowserCompanionRevealPageFile opens the OS file manager with the local
// file a companion page is displaying selected, so it can be dragged into
// chat and mail apps — which accept file drops but not a pasted file object.
// Remote pages have no file to reveal.
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionRevealPageFile(ctx context.Context, threadID, pageID string) error {
	if a.browser.manager == nil {
		return fmt.Errorf("browser manager unavailable")
	}
	access, err := a.bindBrowser(ctx, threadID)
	if err != nil {
		return err
	}
	err = a.browser.manager.RevealPageFile(ctx, access, appbrowser.PageID(pageID))
	return errors.Join(err, access.End())
}

// BrowserCompanionRecentAddresses answers the addresses the thread's pages
// recently opened, newest first, for the address bar's suggestions. Read when
// the address field takes focus rather than carried by every state push.
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionRecentAddresses(ctx context.Context, threadID string) ([]appbrowser.RecentAddress, error) {
	if a.browser.manager == nil {
		return nil, fmt.Errorf("browser manager unavailable")
	}
	caller, err := a.browserCaller(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return a.browser.manager.RecentAddresses(caller), nil
}

//ao:scope host
//ao:route home
func (a *App) BrowserCompanionDo(ctx context.Context, threadID string, action BrowserCompanionAction) (appbrowser.CompanionEvent, error) {
	if a.browser.manager == nil {
		return appbrowser.CompanionEvent{}, fmt.Errorf("browser manager unavailable")
	}
	cmd, err := parseCompanionAction(action)
	if err != nil {
		return appbrowser.CompanionEvent{}, err
	}
	// Bound before the row is read: a close of the thread's pages after the
	// read leaves this action nothing to change (bindBrowser). A jar switch
	// binds to the browser of the pane it was chosen in, so a consent given
	// there never switches a browser opened after it.
	var access appbrowser.Access
	if cmd.kind == kindJar {
		access, err = a.bindBrowserOfPane(ctx, threadID, cmd.mount)
		err = jarSwitchError(err)
	} else {
		access, err = a.bindBrowser(ctx, threadID)
	}
	if err != nil {
		return appbrowser.CompanionEvent{}, err
	}
	// newPage is the page a "new", or a "show-browser" that found no tab,
	// opened, named in the answer so the client that asked can tell its own
	// tab from one an agent opened meanwhile.
	newPage := ""
	if cmd.numbered {
		ctx = appbrowser.WithSelection(ctx, cmd.place)
	}
	m := a.browser.manager
	switch cmd.kind {
	case kindNavigate:
		_, err = m.NavigateCompanion(ctx, access, cmd.page, cmd.address)
	case kindBack:
		_, err = m.History(ctx, access, cmd.page, "back")
	case kindForward:
		_, err = m.History(ctx, access, cmd.page, "forward")
	case kindReload:
		// A suspended or crashed tab is restored at its address.
		err = m.ReloadCompanionPage(ctx, access, cmd.page)
	case kindStop:
		err = m.StopCompanionLoad(ctx, access, cmd.page)
	case kindActivate:
		err = m.ActivateCompanionPage(ctx, access, cmd.page)
	case kindRestore:
		// The pane's own request for the suspended tab it shows.
		err = m.RestoreActiveCompanionPage(ctx, access, cmd.page)
	case kindStep:
		err = m.StepCompanionPage(ctx, access, cmd.index)
	case kindMove:
		err = m.MoveCompanionPage(ctx, access, cmd.page, appbrowser.TabPlace{Beside: cmd.beside, After: cmd.after})
	case kindShow:
		err = m.SetCompanionVisibility(ctx, access, true, cmd.page)
	case kindHide:
		err = m.SetCompanionVisibility(ctx, access, false, "")
	case kindShowBrowser:
		// The tab selected at its turn, or one blank tab it opens, which the
		// answer names.
		var outcome appbrowser.ShowOutcome
		var shown appbrowser.PageID
		outcome, shown, err = m.ShowCompanion(ctx, access)
		switch outcome {
		case appbrowser.ShowOpened:
			newPage = string(shown)
		case appbrowser.ShowShown, appbrowser.ShowPassed:
		}
	case kindNew:
		// Address, when set, is navigated in the new tab (a mod-clicked link).
		var page appbrowser.PageInfo
		page, err = m.NewCompanionPage(ctx, access, cmd.address)
		newPage = page.ID
	case kindClose:
		// At its turn, the tab it names if it is still there. Answers once
		// the tab is gone; a teardown failure after it is a "teardown" event.
		err = m.CloseCompanionPage(ctx, access, cmd.page)
	case kindCloseOthers:
		err = m.CloseCompanionTabs(ctx, access, cmd.page, appbrowser.CloseOtherTabs)
	case kindCloseRight:
		err = m.CloseCompanionTabs(ctx, access, cmd.page, appbrowser.CloseTabsRight)
	case kindReopen:
		// The most recently closed tab, at its place; nothing with none.
		err = m.ReopenClosedTab(ctx, access)
	case kindDuplicate:
		err = m.DuplicateCompanionPage(ctx, access, cmd.page)
	case kindDevtools:
		err = m.OpenPaneDevTools(ctx, access, cmd.page)
	case kindJar:
		// Closes the live tabs and reopens their addresses in the new jar;
		// unconfirmed, it is refused while a tab is live.
		err = jarSwitchError(m.SetJar(ctx, access, cmd.jar, cmd.consent))
	case kindDownloadCancel:
		err = downloadActionError(m.CancelThreadDownload(access, cmd.download))
	case kindDownloadReveal:
		err = downloadActionError(m.RevealThreadDownload(ctx, access, cmd.download))
	case kindDownloadOpen:
		// A new tab showing the finished file.
		var page appbrowser.PageInfo
		page, err = m.OpenThreadDownload(ctx, access, cmd.download)
		err = downloadActionError(err)
		newPage = page.ID
	case kindDownloadsClear:
		err = m.ClearThreadDownloads(access)
	case kindFocusPage, kindFocusPageWithdraw:
		// Keyboard focus moves within the window the native view lives in,
		// so only that window may ask for it or take the request back.
		switch {
		case !transport.ConnStateFromContext(ctx).HostWindow():
			err = errBrowserPaneNotHostWindow
		case cmd.kind == kindFocusPage:
			err = m.FocusCompanionPage(access, cmd.mount, cmd.page, cmd.intent)
		default:
			err = m.WithdrawCompanionPageFocus(access, cmd.mount, cmd.intent)
		}
	default:
		err = fmt.Errorf("%w: kind %d", errNoCompanionHandler, cmd.kind)
	}
	if endErr := access.End(); endErr != nil {
		return appbrowser.CompanionEvent{}, errors.Join(err, endErr)
	}
	if err != nil {
		return appbrowser.CompanionEvent{}, err
	}
	state := a.browser.manager.CompanionState(access.Caller())
	state.PageID = newPage
	return state, nil
}

// BrowserFindAction is one request of the browser pane's find: start (the
// query; empty ends the search, or opens an engine's own find bar empty),
// next, previous or stop. Mount is the pane mount the find belongs to and
// Seq the provider's sequence: a start's own, increasing with every start
// the provider makes; the one a step steps; for a stop, the highest the
// provider made, and the stop ends the mount's search at or below it. A step
// or stop for a search another owner holds changes nothing.
type BrowserFindAction struct {
	Kind   string `json:"kind"`
	PageID string `json:"pageId"`
	Query  string `json:"query,omitempty"`
	Mount  string `json:"mount"`
	Seq    uint64 `json:"seq"`
}

// BrowserCompanionFind runs one find action on the page the thread's browser
// pane shows, through the engine's own find-in-page. The answer is the
// session it leaves; an end the backend decides on its own (navigation, a
// tab switch, the page closing) arrives as a `find` companion event.
//
//ao:scope host
//ao:route home
func (a *App) BrowserCompanionFind(ctx context.Context, threadID string, action BrowserFindAction) (appbrowser.FindState, error) {
	if a.browser.manager == nil {
		return appbrowser.FindState{}, fmt.Errorf("browser manager unavailable")
	}
	access, err := a.bindBrowser(ctx, threadID)
	if err != nil {
		return appbrowser.FindState{}, err
	}
	state, err := a.browser.manager.Find(ctx, access, appbrowser.PageID(action.PageID), action.Kind, action.Query, appbrowser.MountID(action.Mount), action.Seq)
	if endErr := access.End(); endErr != nil {
		return appbrowser.FindState{}, errors.Join(err, endErr)
	}
	return state, err
}

// browserThread reads a thread that can hold browser pages. A deleted thread
// kept as the holder its forks read reads as missing.
func (a *App) browserThread(threadID string) (store.Thread, error) {
	thread, err := a.store.GetThread(threadID)
	if err == nil && thread.Mode == threadmode.ModeHolder {
		return store.Thread{}, fmt.Errorf("browser: thread %s was deleted: %w", threadID, store.ErrNotFound)
	}
	return thread, err
}
