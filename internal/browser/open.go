package browser

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (m *Manager) Open(ctx context.Context, access Access, rawURL string, opts OpenOptions) (PageInfo, error) {
	if err := m.bound(access); err != nil {
		return PageInfo{}, err
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return PageInfo{}, fmt.Errorf("browser: invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return PageInfo{}, fmt.Errorf("browser: URL scheme %q is not allowed; use browser_open with path for local files", parsed.Scheme)
	}
	if parsed.Host == "" {
		return PageInfo{}, fmt.Errorf("browser: URL host is required")
	}
	return m.navigate(ctx, access, parsed.String(), opts, nil)
}

func (m *Manager) NewPage(ctx context.Context, access Access) (PageInfo, error) {
	if err := m.bound(access); err != nil {
		return PageInfo{}, err
	}
	p, err := m.pageForOpen(ctx, access, "", false)
	if err != nil {
		return PageInfo{}, err
	}
	if err := m.lockPageForOperation(ctx, p); err != nil {
		return PageInfo{}, err
	}
	defer p.mu.Unlock()
	opCtx, cancel := operationContext(ctx, p.ctx, 5*time.Second)
	defer cancel()
	info, _, err := m.readInfo(opCtx, p, pageListing{})
	if err == nil {
		m.pageUsed(p)
	}
	return info, err
}

func (m *Manager) OpenFile(ctx context.Context, access Access, path string, opts OpenOptions) (PageInfo, error) {
	if err := m.bound(access); err != nil {
		return PageInfo{}, err
	}
	return m.openFile(ctx, access, path, nil, opts)
}

// errDownloadReplaced refuses to open a download's file that was moved,
// changed or replaced since it finished.
var errDownloadReplaced = errors.New("was moved, changed or replaced since it downloaded")

// openFile opens path in a page. A file opened as a finished download's,
// expect naming that file as it finished or the authorization granting it
// only as a listed download's, opens only while it is still that file
// (sameDownloadedFile), checked in the page's operation lock immediately
// before the navigation, after any tab creation.
func (m *Manager) openFile(ctx context.Context, access Access, path string, expect os.FileInfo, opts OpenOptions) (PageInfo, error) {
	stillExpected := func(path string) error {
		current, err := os.Stat(path)
		if err != nil || !sameDownloadedFile(expect, current) {
			return fmt.Errorf("browser: %s %w", filepath.Base(path), errDownloadReplaced)
		}
		return nil
	}
	if expect != nil {
		// Its own reason, before the authorization, which a replaced row's
		// file no longer passes.
		if err := stillExpected(path); err != nil {
			return PageInfo{}, err
		}
	}
	resolved, granted, err := m.authorizeFileGrant(access.Caller(), path)
	if personNavigates(ctx) && !access.ThreadID().IsViewer() {
		// The workspace bounds an agent. The person opens any file of theirs.
		opts.anyFile = true
		if errors.Is(err, errFileOutsideWorkspace) {
			resolved, err = regularFile(path)
		}
	}
	if err != nil {
		return PageInfo{}, err
	}
	if expect == nil {
		expect = granted
	}
	var check func() error
	if expect != nil {
		check = func() error { return stillExpected(resolved) }
	}
	// The URL must name the file as the RENDERER sees it. An engine whose
	// renderer is on the other side of a machine boundary answers through
	// engineFileURL; everywhere else the backend path is the renderer path.
	fileURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(resolved)}).String()
	if engine, ok := m.engine.(engineFileURL); ok {
		if fileURL, err = engine.FileURL(ctx, resolved); err != nil {
			return PageInfo{}, err
		}
	}
	return m.navigate(ctx, access, fileURL, opts, check)
}

// navigate loads targetURL in the page opts names, or a new one. check, when
// set, runs in the page's operation lock immediately before the load and
// refuses it with its error. A page opts holds (OpenOptions.tab) is loaded
// only while it is still its tab's (heldLocked), checked there too.
func (m *Manager) navigate(ctx context.Context, access Access, targetURL string, opts OpenOptions, check func() error) (PageInfo, error) {
	var p *managedPage
	var err error
	if opts.tab != nil {
		p = opts.tab.p
	} else if p, err = m.pageForOpen(ctx, access, opts.PageID, true); err != nil {
		return PageInfo{}, err
	}
	if err := m.lockPageForOperation(ctx, p); err != nil {
		return PageInfo{}, m.heldOr(access, opts, err)
	}
	defer p.mu.Unlock()
	defer p.runUserNavigation(ctx)()
	opCtx, cancel := operationContext(ctx, p.ctx, operationTimeout)
	defer cancel()
	if err := m.heldOr(access, opts, nil); err != nil {
		return PageInfo{}, err
	}
	if check != nil {
		if err := check(); err != nil {
			return PageInfo{}, err
		}
	}
	if p.access.ThreadID.IsViewer() {
		targetURL, err = m.viewerNavigation(opCtx, p, targetURL)
		if err != nil {
			return PageInfo{}, err
		}
	}
	hadAnyFile, epoch := p.anyFile.Load(), p.docEpoch.Load()
	if opts.anyFile {
		p.anyFile.Store(true)
	}
	targetURL, site := m.served.file(targetURL, p.access.Workspace)
	if opts.tab != nil && opts.tab.claim != nil {
		site = opts.tab.claim.site
	}
	err = p.driver.Navigate(opCtx, m.servedAddress(opCtx, p, targetURL, site))
	if (err != nil || p.userNavigationStopped()) && p.docEpoch.Load() == epoch {
		// The page it was leaving stayed, with what it could reach before.
		p.anyFile.Store(hadAnyFile)
	}
	if err != nil {
		if p.access.ThreadID.IsViewer() && strings.Contains(err.Error(), "ao_preview") {
			err = errors.New("browser: could not load the preview. Reopen it from the conversation")
		}
		return PageInfo{}, m.heldOr(access, opts, err)
	}
	p.touch()
	info, _, err := m.readInfo(opCtx, p, pageListing{})
	if err == nil {
		m.recordRecentAddress(p, info)
	}
	m.pageUsed(p)
	return info, err
}

// heldOr answers why the page opts holds is no longer its tab's, or err
// when it still is or opts holds none: an operation the page's close or
// suspension ended answers the tab's change, not the cancel it caused.
func (m *Manager) heldOr(access Access, opts OpenOptions, err error) error {
	if opts.tab == nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if held := m.heldLocked(access, *opts.tab); held != nil {
		return held
	}
	return err
}

// pageForOpen answers the page an open navigates: the requested one, or a new
// page. A suspended page asked for by a caller about to navigate it is
// restored blank (skipLoad), since loading its old address first is wasted.
func (m *Manager) pageForOpen(ctx context.Context, access Access, requested PageID, skipLoad bool) (*managedPage, error) {
	if !access.hasBrowserScope() {
		return nil, fmt.Errorf("browser: invalid caller scope")
	}
	if requested = requested.trim(); requested != "" {
		p, _, err := m.resolvePage(ctx, access, requested, skipLoad)
		return p, err
	}
	return m.createPage(ctx, access)
}

// openPageLocked starts the engine if it is not running, applies the jar,
// workspace and process caps, and creates p's engine page in the jar its
// thread's setting names, laid out at its thread's viewport. It stamps p with
// the setting's generation at the attempt's start and again in the hold that
// chooses its jar, so however the attempt ends it carries the generation it
// was admitted under, and stamps p with its workspace's authority. It returns with
// the scope reserved for p (scope.creating) once p is attached, with the
// error of a later step when one failed: the caller decides p
// (unlistedOutcomeLocked) and registers or abandons it (abandonPage). A
// failure before the attach returns no scope. The thread's cap is the
// caller's: a new page is admitted when its tab appears
// (createPage), and a restore's record already holds its thread's slot. A
// profile of the jar still being disposed is waited for, so two profiles
// never hold one jar's site data. admit, when set, decides the page's
// admission under m.mu, after any such wait and before the caps. The caller
// holds startMu.
func (m *Manager) openPageLocked(ctx context.Context, access Caller, p *managedPage, admit func() error) (*jarScope, error) {
	m.mu.Lock()
	p.jarGen = p.owner.session.jarGen
	m.mu.Unlock()
	var err error
	if !access.ThreadID.IsViewer() {
		access.Workspace, err = canonicalRoot(access.Workspace)
		if err != nil {
			return nil, fmt.Errorf("browser: resolve workspace: %w", err)
		}
	}
	workspace := access.Workspace
	p.access = access
	if err := m.startLocked(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		m.scheduleIdleClose()
		return nil, err
	}
	if m.engine.DownloadSaving() != downloadsSavedByEngine {
		// Once per Manager: artifacts a download kept, here or in an earlier
		// version that kept this engine's downloads as artifacts, go after
		// artifactMaxAge. A failed measure refuses only what reserves
		// artifact bytes, which retries it.
		if err := m.prepareArtifacts(); err != nil {
			log.Print(err)
		}
	}
	authorityDir := ""
	if m.downloadsToArtifacts() {
		authorityDir = m.workspaceDownloadDir(workspace)
		if err := m.makeArtifactDir(authorityDir); err != nil {
			m.scheduleIdleClose()
			return nil, fmt.Errorf("browser: create download directory: %w", err)
		}
	}
	m.mu.Lock()
	var jar jarIdentity
	for {
		if m.closed {
			m.mu.Unlock()
			return nil, fmt.Errorf("browser: manager closed")
		}
		if m.idleTimer != nil {
			m.idleTimer.Stop()
			m.idleTimer = nil
		}
		p.jarGen = p.owner.session.jarGen
		if jar, err = m.jarForLocked(p.owner, access, jarKindOf(p.owner.session)); err != nil {
			m.mu.Unlock()
			m.scheduleIdleClose()
			return nil, err
		}
		disposing := m.disposing[jar.key]
		if m.scopes[jar.key] != nil || disposing == nil {
			break
		}
		m.mu.Unlock()
		select {
		case <-disposing:
		case <-ctx.Done():
			m.scheduleIdleClose()
			return nil, ctx.Err()
		}
		m.mu.Lock()
	}
	// Before the caps: a refused admission waits and tries again, where a
	// cap only its own wait would lift fails.
	if admit != nil {
		if err := admit(); err != nil {
			m.mu.Unlock()
			m.scheduleIdleClose()
			return nil, err
		}
	}
	scope := m.scopes[jar.key]
	if scope == nil && len(m.scopes)+len(m.disposing) >= maxWorkspaceContexts {
		m.mu.Unlock()
		return nil, fmt.Errorf("browser: browser profile limit reached (%d); close the pages of another workspace or cookie jar", maxWorkspaceContexts)
	}
	if load, closing := m.workspaceLoadLocked(workspace); load >= maxPagesPerWorkspace {
		m.mu.Unlock()
		return nil, fmt.Errorf("browser: page limit reached for workspace (%d)%s", maxPagesPerWorkspace, closingHint(closing))
	}
	if scope != nil && scopeLoadLocked(scope) >= maxPagesPerWorkspace {
		m.mu.Unlock()
		return nil, fmt.Errorf("browser: page limit reached for the cookie jar (%d)%s", maxPagesPerWorkspace, closingHint(len(scope.closing)))
	}
	if countPagesLocked(m.scopes) >= maxPagesTotal {
		m.mu.Unlock()
		return nil, fmt.Errorf("browser: process page limit reached (%d)", maxPagesTotal)
	}
	// The reservation keeps a concurrent close of the scope's last page from
	// disposing the profile this page is being created in, and the page's
	// workspace authority is taken in the same hold: pruneAuthoritiesLocked
	// keeps the authority of every reserved page, so a close elsewhere cannot
	// forget the counter this page holds.
	if scope != nil {
		scope.creating[p] = struct{}{}
		p.authority = m.authorityLocked(workspace, authorityDir)
	}
	m.mu.Unlock()

	if scope == nil {
		scope, err = m.createScope(jar)
		if err != nil {
			// The engine may be running for this page alone.
			m.scheduleIdleClose()
			return nil, err
		}
		scope.creating[p] = struct{}{}
		m.mu.Lock()
		m.scopes[jar.key] = scope
		p.authority = m.authorityLocked(workspace, authorityDir)
		m.mu.Unlock()
	}

	if err := m.newPage(ctx, scope, p); err != nil {
		if p.driver != nil {
			// A step after the attach failed: the page stays reserved for its
			// caller's decision, which reads the end its engine recorded
			// (unlistedOutcomeLocked) and releases it.
			return scope, err
		}
		m.mu.Lock()
		delete(scope.creating, p)
		release := m.releaseScopeLocked(scope)
		m.mu.Unlock()
		if release {
			err = errors.Join(err, asTeardown(m.disposeScope(m.ctx, scope)))
		}
		return nil, err
	}
	return scope, nil
}

// newPage creates p's engine page in scope, laid out at its thread's
// viewport. A failure after the attach leaves p attached, its engine page
// open, for its caller's decision.
func (m *Manager) newPage(ctx context.Context, scope *jarScope, p *managedPage) error {
	// What the engine reports ending before it answers is kept for the
	// attach (creationWatch); the caller's startMu makes this the one
	// creation in flight.
	watch := &creationWatch{}
	m.mu.Lock()
	m.creationWatch = watch
	m.mu.Unlock()
	driver, err := scope.profile.NewPage(ctx, m.pageHooks(p))
	m.mu.Lock()
	m.creationWatch = nil
	if err != nil {
		m.mu.Unlock()
		return err
	}
	// Under m.mu: the jar's policy resolves a request to the page being
	// created (jarAllows) while it loads, before it is registered, and a
	// report of its end finds it from here (noteCreationEnd).
	p.attach(driver)
	p.unlistedEnd = watch.ends[driver.Handle()]
	held, hasHeld := m.takeHeldInfoLocked(driver.Handle())
	m.mu.Unlock()
	m.applyHeldInfo(p, held, hasHeld)
	if err := m.applyViewport(p); err != nil {
		return err
	}
	m.pageAttached(p)
	p.touch()
	return nil
}

// pageHooks binds one page's AO-owned state to the engine events its driver
// reports. Nothing here decides ownership or limits.
func (m *Manager) pageHooks(p *managedPage) pageHooks {
	return pageHooks{
		Console:           p.appendLog,
		PageURL:           func() string { return p.cachedInfo().URL },
		Allow:             func(rawURL string) bool { return m.pageNavigationAllowed(p, rawURL) },
		AnyFile:           p.anyFile.Load,
		DocumentCommitted: func() func() { return m.documentCommitted(p) },
		Loading:           func(loading bool, order uint64) { m.pageLoading(p, loading, order) },
		Info:              func(url, title string, order uint64) { m.pageInfoReport(p, url, title, order) },
		DocumentTitle:     func(url, title string) { m.pageDocumentTitle(p, url, title) },
	}
}

// createScope creates the profile of one jar. Its profile-level navigation
// policy answers with the authority of the page a request's frame belongs
// to, or its opener's (jarAllows). The engine writes the jar's downloads
// under jarDownloadingDir, apart from every workspace's finished ones, which
// authorizeFile opens.
func (m *Manager) createScope(jar jarIdentity) (*jarScope, error) {
	downloadDir := ""
	var openDownloadDir func() (*os.Root, error)
	if m.downloadsToArtifacts() {
		downloadDir = filepath.Join(m.artifactRoot, jarDownloadingDir, jarDirName(jar.key))
		if err := m.makeArtifactDir(downloadDir); err != nil {
			return nil, fmt.Errorf("browser: create download directory: %w", err)
		}
		openDownloadDir = func() (*os.Root, error) { return m.openArtifactDir(downloadDir) }
	}
	var stage func(downloadID) (string, error)
	var releaseStaged func(downloadID)
	if m.downloadsStagedHere() {
		stage, releaseStaged = m.stageDownload, m.releaseStagedDownload
	}
	scope := &jarScope{
		jar: jar, downloadDir: downloadDir,
		pages: make(map[PageID]*managedPage), closing: make(map[PageID]*pageClose),
		creating: make(map[*managedPage]struct{}),
	}
	profile, err := m.engine.NewProfile(m.ctx, profileOptions{
		Jar: jar.key, DownloadDir: downloadDir, OpenDownloadDir: openDownloadDir, StageDownload: stage, ReleaseStaged: releaseStaged, Ephemeral: jar.ephemeral,
		Allow: func(owners []frameID, rawURL string) (bool, bool) { return m.jarAllows(scope, owners, rawURL) },
	})
	if err != nil {
		return nil, err
	}
	scope.profile = profile
	return scope, nil
}

// startLocked starts the engine unless it is running. The caller holds
// startMu.
func (m *Manager) startLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return fmt.Errorf("browser: manager closed")
	}
	if !m.config.Enabled {
		m.mu.Unlock()
		return fmt.Errorf("browser: tools are disabled")
	}
	m.mu.Unlock()
	if m.engine.Running() {
		return nil
	}
	return m.engine.Start(ctx)
}
