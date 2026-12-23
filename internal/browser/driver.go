package browser

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"

	"agent-overflow/internal/browser/ids"
)

// The engine seam. `Manager` owns policy — Access checks, the page registry and
// its per-thread ownership, labels, session/visibility state, every cap and
// bound, artifact quotas, the AO-managed per-tab clipboard, and the MCP server.
// An engine owns only how an operation is carried out against a live page.
//
// Three interfaces, one per lifetime: `browserEngine` is the process/profile
// factory, `engineProfile` is one cookie jar's isolated site data, and
// `pageDriver` is one page's tool-operation surface. Adding an engine
// (spec: docs/specs/embedded-browser.md §6) means implementing these and
// nothing else; no policy may migrate across the seam in either direction.

// browserEngine is the process half: whatever must exist before a page can.
type browserEngine interface {
	// Start makes the engine live. It is idempotent, and the caller has
	// already decided the feature is enabled.
	Start(ctx context.Context) error
	// Running reports whether pages can be created right now.
	Running() bool
	// Interrupt cancels an in-flight Start so a concurrent shutdown can
	// proceed. It does not tear down a started engine.
	Interrupt()
	// Stop tears the engine down. Profiles are disposed by their owner first.
	Stop()
	// NewProfile creates one isolated site-data profile.
	NewProfile(ctx context.Context, opts profileOptions) (engineProfile, error)
	// DiscardPage closes an engine page the Manager declined to adopt,
	// within ctx. It is idempotent, and a page it fails to close stays the
	// engine's to close at its profile's disposal; the Manager's
	// reservation for the page ends either way.
	DiscardPage(ctx context.Context, handle ids.PageHandle) error
	// DownloadSaving is where the engine's downloads go; constant for an
	// engine.
	DownloadSaving() downloadSaving
}

// engineSiteData is the engine half of ClearSiteData (spec §4), implemented by
// an engine whose site data lives somewhere the Manager cannot reach by path:
// the launcher's WebView2 user-data folder on Windows, WebKit's own data-store
// directory on macOS. The Manager calls it only after closeBrowser, so no page
// or profile is live when it runs. An engine whose data lives under the
// Manager's own profile tree (WebKitGTK) does not implement it — the tree
// delete already is the clear.
type engineSiteData interface {
	ClearSiteData(ctx context.Context) error
}

// engineUIThread is implemented by an engine whose every native call is a
// dispatch to the desktop UI thread (WKWebView, WebKitGTK). Wails runs
// ServiceShutdown ON that thread and blocks it until the services return, so
// a teardown fanned out to goroutines from there cannot make progress: each
// dispatch parks for its full timeout and the app beachballs through quit.
// When the caller IS the UI thread the Manager disposes inline instead — the
// dispatch runs synchronously there and the teardown takes milliseconds.
type engineUIThread interface {
	OnUIThread() bool
}

// engineDownloadEvents is implemented by an engine that delivers download
// reports on a queue of its own: WaitDownloadEvents returns once every
// report submitted so far has been delivered (Manager.Close).
type engineDownloadEvents interface {
	WaitDownloadEvents()
}

// engineAppFocus is implemented by an engine whose page views share the
// app's window and its one keyboard focus (WebKitGTK, WKWebView). FocusApp
// gives that focus to the app's own webview. The Manager calls it for every
// chord it claims, inside KeyChord on the UI thread, so the handoff lands
// before the next key and before the chord is dispatched (keyChord). The
// launcher-hosted WebView2 claims in its own process and hands focus there.
type engineAppFocus interface {
	FocusApp() error
}

// focusReleaseError reads a native engine's answer to hiding or closing a
// page view (paneHost): 1 the view held keyboard focus and gave it to the
// app, 0 it held none, -1 it held focus and the app could not take it.
func focusReleaseError(released int) error {
	if released < 0 {
		return errors.New("browser: the page held keyboard focus and the app has no webview to take it")
	}
	return nil
}

// engineAccelerators is implemented by an engine whose key-chord gate runs
// in ANOTHER process (the launcher-hosted WebView2): it cannot ask the Manager
// synchronously, so it is handed the bound set instead, and re-sent it here
// whenever the keybindings change. In-process engines ask through
// engineEvents.KeyChord and need nothing from this.
type engineAccelerators interface {
	SyncAccelerators()
}

// engineFileURL is implemented by an engine whose renderer reads the
// filesystem from a DIFFERENT machine than the backend: the launcher-hosted
// WebView2 renders on Windows while the backend's paths are WSL paths, so a
// local file is addressed by its Windows view (`wslpath -w`, the same
// boundary the clipboard copy-file feature crosses). An engine whose
// renderer shares the backend's filesystem does not implement it, and the
// Manager then navigates to the backend path's own file URL.
//
// The mapping runs BOTH ways. Every file URL the Manager later sees back
// from such an engine — the request interceptor's authority check, a file
// URL pasted into the companion address bar — is in the RENDERER's form,
// and authorizing it against backend workspace paths without translating
// first fails closed: the interceptor blocks the very navigation OpenFile
// just authorized (ERR_BLOCKED_BY_CLIENT).
// BackendFilePath is that inverse; a URL naming a filesystem the backend
// cannot reach (a foreign UNC host) is an error, which callers treat as
// "not authorized".
type engineFileURL interface {
	FileURL(ctx context.Context, path string) (string, error)
	BackendFilePath(ctx context.Context, rawURL string) (string, error)
}

// paneHost is the engine capability the Manager's visibility path drives.
// Every windowed engine implements it; an engine with no window to show does
// not. The Manager decides WHICH page is presented (policy); the engine
// decides how a controller is made to appear (mechanism).
//
// A page that is not visible never holds keyboard focus. HidePage, and the
// close of a page, give keyboard focus the page held to the app's webview,
// done by the same code that hands it over for a claimed chord
// (engineAppFocus, or the launcher's chord gate). ShowPage never takes focus.
type paneHost interface {
	ShowPage(handle ids.PageHandle)
	HidePage(handle ids.PageHandle)
	// SetPageBounds carries the placement the Manager computed: the page's
	// own viewport, the scale the pane shows it at, and the fitted rect in
	// the SPA's CSS pixels. The host converts that rect with the rect's
	// pixel ratio or its own size over the rect's viewport, so no engine
	// ever equates CSS pixels with its native units. Always sent before a
	// show.
	SetPageBounds(handle ids.PageHandle, placement PanePlacement)
	// SetPageBase sets the color the page's view paints wherever its
	// document leaves the background transparent or has not painted yet,
	// as "#rrggbb". It holds, shown or hidden, until the next call; the
	// Manager decides it (applyPageBase) and sends it only when it changes.
	SetPageBase(handle ids.PageHandle, color string)
	// FocusPage gives the page's view keyboard focus for one focus intent,
	// as a click into the page does, if and only if the host presents and
	// shows that view and req.Live holds at the moment focus would move;
	// otherwise it leaves focus alone. It never takes the OS focus from
	// another application. The Manager asks for the presented page only
	// (applyFocusIntent); the host's own checks are what hold when a hide or
	// a withdrawal races the request.
	FocusPage(handle ids.PageHandle, req focusRequest) (focusResult, error)
}

// paneDevTools is the OPTIONAL inspector half, split from paneHost because
// implementing it is a capability claim: WKWebView has no public call that
// opens its inspector (macOS devtools are Safari's Develop menu against an
// inspectable view), so the darwin engine does not implement this and the
// Manager's refusal, "devtools are not available on this browser engine",
// is the answer there. OpenPageDevTools answers, within ctx, nil once the
// inspector opened and why it did not otherwise, an engine that asks
// another process (the hosted engine) included.
type paneDevTools interface {
	OpenPageDevTools(ctx context.Context, handle ids.PageHandle) error
}

// engineProfile is one cookie jar's isolated site data (jar.go): the unit that
// owns its pages and their download behavior. Site data itself is the ENGINE's
// (spec §4) — a real browser profile on disk, or an ephemeral session — so
// nothing here reads or writes it.
type engineProfile interface {
	// Handle identifies this profile in engine events.
	Handle() profileHandle
	// NewPage creates a hidden page in this profile.
	NewPage(ctx context.Context, hooks pageHooks) (pageDriver, error)
	// AttachPage adopts a page the engine created on its own (a popup). On an
	// error the Manager discards the page, which is a no-op for an engine
	// that already closed it.
	AttachPage(ctx context.Context, handle ids.PageHandle, hooks pageHooks) (pageDriver, error)
	// CancelDownload aborts one in-flight download by its engine id. A nil
	// answer means the engine took the cancel; the download then ends with
	// the engine's own terminal report, a cancel or, when the download
	// finished first, its finish. errDownloadEnded means the engine had
	// already let the download go and its terminal report is on the way.
	// Any other error means the engine refused or could not be asked, and
	// the download may still be running.
	CancelDownload(id downloadID) error
	// Dispose destroys the profile and every page still in it.
	Dispose(ctx context.Context) error
}

// profileOptions is the AO-owned configuration a profile is created against.
type profileOptions struct {
	// Jar is the identity of the jar the profile isolates (jarIdentity.key).
	// An engine derives its profile directory or id from it and nothing
	// else, so one jar is one profile across restarts.
	Jar jarKey
	// DownloadDir is the AO artifact directory downloads must land in, for
	// an engine that keeps them there (downloadsAsArtifacts); empty
	// otherwise.
	DownloadDir string
	// OpenDownloadDir opens DownloadDir, made if it is missing, through the
	// Manager's held artifact root (openArtifactDir), for the caller to
	// close: an engine makes what it writes there through the directory it
	// answers, never by DownloadDir's name. Nil when DownloadDir is empty.
	OpenDownloadDir func() (*os.Root, error)
	// StageDownload answers the staged file an engine that stages
	// (downloadsStaged) writes download id into, resolved as the download
	// starts (download_staging.go); with an error the engine cancels the
	// download before writing and reports the error as its end. Nil for
	// other engines. It does file system work, so a native engine calls it
	// off its UI thread and completes the download's destination there
	// afterwards (webkit_downloads.go).
	StageDownload func(id downloadID) (string, error)
	// ReleaseStaged gives up the staged file StageDownload named for
	// download id when no download start took it: the engine's decision
	// for the download ended without one (destination.Settle). Nil when
	// StageDownload is.
	ReleaseStaged func(id downloadID)
	// Ephemeral keeps the profile in memory only (spec §4): the site-data
	// setting is off, or the jar is private. The hosted engine forwards it
	// as the directive's Ephemeral flag.
	Ephemeral bool
	// Allow is the CDP engines' whole navigation policy: one browser-wide
	// interception per connection, which also sees a popup before the
	// Manager adopts it, so no page installs one of its own. owners is the
	// frame the request belongs to followed by the pages that opened its
	// page, nearest first, as far as the engine knows them. The Manager
	// answers with the authority of the first owner it resolves to one of
	// its pages, and when none resolves answers resolved false with what a
	// page with no workspace's authority may open (jarAllows). The engine
	// allows that at once; for anything else it asks again as it learns
	// more owners and refuses the request past requestOwnerWait
	// (awaitRequestOwner). The WebKit engines
	// need none: their glue names a popup's opener for every navigation
	// decision.
	Allow func(owners []frameID, rawURL string) (allowed, resolved bool)
}

// pageHooks are the AO-owned callbacks a page driver reports into. They carry
// no policy: the driver reports a fact, the Manager decides what it means.
type pageHooks struct {
	// Console appends one captured console or log entry.
	Console func(ConsoleLog)
	// PageURL reports the page's last known URL, attributed to entries the
	// engine reports without one of their own.
	PageURL func() string
	// Allow answers the navigation-authority question for one request URL
	// of an in-process engine's page (WebKitGTK, WKWebView, the fake). The
	// CDP engines ask the profile's policy instead (profileOptions.Allow).
	Allow func(url string) bool
	// AnyFile is whether the page may use every file on this computer
	// (managedPage.anyFile), for an engine told so as it loads one (WKWebView).
	AnyFile func() bool
	// DocumentCommitted reports that the page's main frame committed a new
	// document: a load, a reload, or a history move to another document. A
	// same-document navigation (a fragment, the History API) is not one.
	// Engines call it where the engine reports the commit (the UI thread for
	// WebKitGTK and WKWebView), and it only stamps the commit's order. The
	// engine then runs the work it returns, when not nil, in the same
	// callback: that work never waits, and the Manager joins what it starts.
	DocumentCommitted func() (finish func())
	// Loading reports whether the page's main frame is loading. order is the
	// engine's count of the loading changes it has seen, which only grows:
	// the Manager keeps the answer with the highest order, so reports that
	// reach it out of order settle on the engine's latest. Never called on a
	// UI thread (it takes Manager locks).
	Loading func(loading bool, order uint64)
	// Info reports the page's address and title. order is the engine's
	// count of the reports it has made for the page, stamped where the
	// engine orders them (its UI thread), which only grows: the Manager
	// keeps the report with the highest order, so reports that reach it out
	// of order settle on the engine's latest. Bound from the moment the
	// engine page exists, so no report misses that fence; a popup's view
	// reports none before its adoption and reports its address and title as
	// it is adopted. Never called on a UI thread (it takes Manager locks).
	Info func(url, title string, order uint64)
	// DocumentTitle reports the title the page's document holds, read in
	// the document at address url (cdp_page.go: a CDP engine's reports
	// carry a navigation's placeholder title and miss later changes). It
	// names no address the tab should show; the Manager applies it only to
	// that address (commitInfo). Never called on a UI thread.
	DocumentTitle func(url, title string)
}

// pageDriver is one engine's implementation of every per-page operation the
// browser tools perform. Bounds, validation, and ownership are applied by the
// Manager before and after each call.
type pageDriver interface {
	// Lifetime is the context the page dies with. Operations are bounded
	// against it.
	Lifetime() context.Context
	// Handle identifies this page in engine events.
	Handle() ids.PageHandle
	// OwnsFrame reports whether an engine frame handle belongs to this page,
	// its main frame included.
	OwnsFrame(frame frameID) bool
	// Close destroys the page.
	Close()

	// Info reads the page's current location and title, untruncated.
	Info(ctx context.Context) (url, title string, err error)
	// Navigate loads one already-authorized URL.
	Navigate(ctx context.Context, url string) error
	// History runs one of back, forward, reload, or stop.
	History(ctx context.Context, action string) error
	// HistoryState answers whether the session history holds an entry
	// behind / ahead of the current one — what the companion toolbar's
	// back/forward buttons render as their enabled state.
	HistoryState(ctx context.Context) (canGoBack, canGoForward bool, err error)
	// PageStatus samples the load state a wait condition is evaluated against.
	PageStatus(ctx context.Context) (pageStatus, error)
	// NavigationMark captures the page's current navigation identity, so a
	// caller can tell that a navigation happened at all. Any part of it
	// that cannot be read fails the read with an error and no mark.
	NavigationMark(ctx context.Context) (navigationMark, error)

	// Snapshot returns the accessibility-ish page snapshot. Element node ids
	// are assigned by the Manager, not the driver.
	Snapshot(ctx context.Context) (Snapshot, error)
	// Screenshot captures the viewport, a clip, or the full page.
	Screenshot(ctx context.Context, opts ScreenshotOptions) ([]byte, error)
	// Evaluate evaluates source, an expression evaluationSource built,
	// awaits its value and returns the value's JSON text through
	// evaluationAnswer: nil for undefined, or the error the code threw. A
	// source that does not compile fails with *evaluateSyntaxError.
	// readOnly asks the engine to reject side effects before they happen,
	// where it can.
	Evaluate(ctx context.Context, source string, readOnly bool) (json.RawMessage, error)
	// ReadOnlyCaveat is what this engine can actually promise about a
	// read-only Evaluate. Empty means the engine rejects side effects itself;
	// a non-empty string is carried into the tool result verbatim, so an
	// engine that can only be best-effort is never SILENTLY different. The
	// Manager attaches the answer without learning which engine gave it.
	ReadOnlyCaveat() string

	// ResolveLocator evaluates a locator and returns its matches.
	ResolveLocator(ctx context.Context, locator Locator, attribute string) ([]LocatorMatch, error)
	// ReadNode reads one property of one already-matched element. kind is
	// attribute, innerText, textContent, enabled, or visible.
	ReadNode(ctx context.Context, match LocatorMatch, locator Locator, kind, argument string) (any, error)
	// ActOnNode performs one policy-checked mutation on a matched element.
	ActOnNode(ctx context.Context, match LocatorMatch, locator Locator, act nodeAction) error
	// ScrollNode scrolls one remembered element by a delta.
	ScrollNode(ctx context.Context, ref nodeReference, x, y float64) error

	// Click scrolls a selector into view and clicks it.
	Click(ctx context.Context, selector string) error
	// Type focuses a selector, optionally clears it, and types text.
	Type(ctx context.Context, selector, text string, clear bool) error
	// Press sends one key chord, spelled the way the tool takes it.
	Press(ctx context.Context, key string) error
	// TypeText types text at the current focus, with no selector.
	TypeText(ctx context.Context, text string) error
	// SelectionText reads the page's current selection, for the copy chord
	// and an engine find's seed; an error means it could not be read.
	SelectionText(ctx context.Context) (string, error)
	// Pointer dispatches a raw pointer gesture at viewport coordinates.
	Pointer(ctx context.Context, opts PointerOptions) error
	// Scroll scrolls a selector, or the window when it is empty.
	Scroll(ctx context.Context, selector string, x, y float64) error

	// SetViewport lays the page out at width x height CSS pixels: what it
	// lays out and captures at, presented or not. The Manager sets it from
	// the pane size or a pinned browser_viewport; a presented page larger
	// than the pane is shown scaled down to fit.
	SetViewport(ctx context.Context, width, height int) error

	// AssetInventory reports the page's referenced assets, unshaped.
	AssetInventory(ctx context.Context) (pageAssets, error)
	// AssetFetcher prepares a bundle-scoped fetcher bound to the page's
	// current document, so a bundle costs one frame lookup rather than one
	// per asset.
	AssetFetcher(ctx context.Context) (assetFetcher, error)
}

// pageFind is the optional find-in-page half of a page driver: the engine's
// own text search, never one AO runs in the document. A driver without it
// has no find. The Manager owns the session (which page, its query, the
// current match, when it ends); the driver only carries a call out.
type pageFind interface {
	// FindMode answers how this page's find is presented: FindModeBar, where
	// AO's find bar drives FindStart and FindStep and shows their answers;
	// FindModeEngine, where FindStart opens the engine's own find bar and the
	// engine steps and counts in it; or "" when this page has no find (an
	// engine runtime too old for its find API).
	FindMode() string
	// FindStart replaces any search with one for query. In FindModeEngine the
	// query seeds the engine's bar and the answer is empty.
	FindStart(ctx context.Context, query string) (findResult, error)
	// FindStep moves to the next match, or the previous one when backwards,
	// wrapping at the ends. FindModeBar only.
	FindStep(ctx context.Context, backwards bool) (findResult, error)
	// FindStop ends the search and clears what it highlighted or selected.
	FindStop(ctx context.Context) error
}

// findResult is one engine answer to a start or a step.
type findResult struct {
	Found bool
	// Matches is the engine's count of matches, or -1 when the engine can
	// only say whether there is one.
	Matches int
	// Capped is set when the engine stopped counting at its limit: Matches is
	// that limit and the page has more.
	Capped bool
}

// assetFetcher opens one asset through the page's own credentials.
type assetFetcher func(url string) (assetStream, error)

// assetStream is one opened asset: what the server said it is, and a bounded
// copy of its bytes. Opening is separate from copying because the content type
// is reported in the failure record for a file the Manager could not even
// create.
type assetStream struct {
	ContentType string
	// Copy writes the asset out, refusing to exceed either limit.
	Copy func(out io.Writer, perFile, remaining int64) (int64, error)
	// Close releases the engine-side stream.
	Close func()
}

// pageStatus is one sample of the conditions a wait can be satisfied by.
type pageStatus struct {
	URL string
	// Ready is the document readiness: loading, interactive, or complete.
	Ready string
	// NetworkIdle reports the engine's own quiet-network judgement.
	NetworkIdle bool
}

// navigationMark identifies a page's current navigation. Two marks that differ
// mean a navigation happened, which is all a caller needs to know.
type navigationMark struct {
	URL string
	// Loader is the engine's per-navigation token, empty when it has none.
	Loader string
}

// nodeAction is the policy-checked mutation a locator action performs on one
// resolved element. The Manager has already applied strictness, actionability,
// and argument rules; the driver only carries the action out.
type nodeAction struct {
	// Kind is click, type, press, fill, or select_option.
	Kind string
	// Value is the text for type, fill, and press.
	Value string
	// Clicks is 1 or 2 for a click.
	Clicks int
	// Button and Modifiers apply to a click.
	Button    string
	Modifiers []string
	// Selections are the resolved select_option descriptors.
	Selections []SelectArg
}

// pageAssets is the raw asset inventory a page reports, before the Manager
// deduplicates, bounds, and assigns opaque ids to it.
type pageAssets struct {
	PageURL    string      `json:"pageUrl"`
	Assets     []AssetInfo `json:"assets"`
	InlineSVGs []InlineSVG `json:"inlineSvgs"`
}

// matchStatus reports whether a sampled page state satisfies a wait condition.
// Shared by every engine: only the sampling differs.
func matchStatus(status pageStatus, matcher *regexp.Regexp, state string) bool {
	if matcher != nil && !matcher.MatchString(status.URL) {
		return false
	}
	switch state {
	case "commit":
		return true
	case "domcontentloaded":
		return status.Ready != "loading"
	case "load":
		return status.Ready == "complete"
	case "networkidle":
		return status.Ready == "complete" && status.NetworkIdle
	}
	return false
}
