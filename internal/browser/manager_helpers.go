package browser

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/browser/ids"
)

// ownedPages answers tb's live pages.
func (m *Manager) ownedPages(tb *threadBrowser) []*managedPage {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*managedPage
	for _, scope := range m.scopes {
		for _, p := range scope.pages {
			if p.owner == tb {
				out = append(out, p)
			}
		}
	}
	return out
}

// errPageNotFound answers a page that is gone or that another thread owns.
var errPageNotFound = errors.New("browser: page not found")

// errViewClosed answers an operation that reached a native engine's page
// after the page closed: the view is never touched then.
var errViewClosed = errors.New("browser: the page is closed")

func (m *Manager) lookupOwnedPage(access Access, pageID PageID) (*managedPage, *jarScope, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, scope := range m.scopes {
		if p := scope.pages[pageID]; p != nil {
			if p.owner != access.tb {
				return nil, nil, errPageNotFound
			}
			return p, scope, nil
		}
	}
	return nil, nil, errPageNotFound
}

// pageByHandleLocked answers the listed page whose driver has handle, or
// nil. The caller holds m.mu.
func (m *Manager) pageByHandleLocked(handle ids.PageHandle) *managedPage {
	for _, scope := range m.scopes {
		if p := pageWithHandle(scope, handle); p != nil {
			return p
		}
	}
	return nil
}

// threadPageCountLocked counts the tabs of the thread lifetime tb, live, suspended and
// pending, and its pages still closing: a suspended page holds no engine
// resource but keeps its slot in the thread's page cap, which is what bounds
// the saved pages a thread keeps, and a closed page holds its slot until its
// engine page is gone (lifecycle.go). A page a jar switch closed and the
// record it left under the same id are one tab, counted once; a closed
// record leaves the slot to the page until its teardown ends (SetJar). The
// caller holds m.mu.
func (m *Manager) threadPageCountLocked(tb *threadBrowser) int {
	count := 0
	for _, scope := range m.scopes {
		for _, p := range scope.pages {
			if p.owner == tb {
				count++
			}
		}
		for _, c := range scope.closing {
			if c.p.owner == tb && m.suspended[c.p.id] == nil {
				count++
			}
		}
	}
	for _, pending := range m.pending {
		if pending.p.owner == tb {
			count++
		}
	}
	for _, rec := range m.suspended {
		if rec.owner == tb {
			count++
		}
	}
	for _, p := range m.adopting {
		if p != nil && p.owner == tb {
			count++
		}
	}
	return count
}

// scopeLoadLocked counts the engine pages a jar holds, is creating or is
// still closing: a jar is one profile, and it holds no more pages than one
// workspace may. Suspended pages hold none. The caller holds m.mu.
func scopeLoadLocked(scope *jarScope) int {
	return len(scope.pages) + len(scope.closing) + len(scope.creating)
}

// countPagesLocked counts the engine pages of every scope, the quantity the
// process cap bounds. The caller holds m.mu.
func countPagesLocked(scopes map[jarKey]*jarScope) int {
	count := 0
	for _, scope := range scopes {
		count += scopeLoadLocked(scope)
	}
	return count
}

// ambiguousPageError names the thread's tabs, in tab order, for a call that
// omitted page_id while the thread has several.
func ambiguousPageError(tabs []threadTab) error {
	refs := make([]string, 0, len(tabs))
	for _, tab := range tabs {
		info := tab.info
		ref := info.ID
		if info.Label != "" {
			ref += " (" + info.Label + ")"
		} else if info.Title != "" {
			ref += " (" + truncateUTF8(info.Title, 80) + ")"
		}
		refs = append(refs, ref)
	}
	return fmt.Errorf("browser: page_id is required because this thread has %d open pages; call browser_page(action=\"list\") and pass the intended page_id (%s)", len(tabs), strings.Join(refs, ", "))
}

func (p *managedPage) touch() { p.lastUse.Store(time.Now().UnixNano()) }

func operationContext(caller, pageCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(pageCtx, timeout)
	stop := context.AfterFunc(caller, cancel)
	return ctx, func() { stop(); cancel() }
}

// pageRead is what a read of a page's info found: the address and title it
// read, and whether they were committed, which they are unless a write that
// began later (an engine report) set the address during the read.
type pageRead struct {
	Location pageLocation
	Located  bool
}

// readInfo reads one page's live URL, title, and history state and commits
// them with listing as a read stamped before it asked (commitRead). It
// answers the info the tab shows after, whose fields a write that began
// during the read may hold instead, and what it read.
func (m *Manager) readInfo(ctx context.Context, p *managedPage, listing pageListing) (PageInfo, pageRead, error) {
	stamp := p.readStamp()
	location, title, err := p.driver.Info(ctx)
	if err != nil {
		return PageInfo{}, pageRead{}, err
	}
	back, forward, err := p.driver.HistoryState(ctx)
	if err != nil {
		return PageInfo{}, pageRead{}, err
	}
	read := pageRead{Location: pageLocation{URL: location, Title: title}}
	info, located := m.commitRead(p, pageUpdate{
		Location: &read.Location,
		History:  &pageHistory{CanGoBack: back, CanGoForward: forward},
		Listing:  listing,
	}, stamp)
	read.Located = located
	return info, read, nil
}

// maxSettleReads bounds settledAddress on a page that keeps navigating.
const maxSettleReads = 4

// settledAddress reads p's address until a read commits with no engine
// report landing during it, which makes that read the engine's address as
// of then: a report committed during a read may be newer than the read's
// answer (the page navigated itself) or older (delivered late), and a stamp
// alone cannot tell which, but a read is at least as new as every report
// committed before it began. After maxSettleReads it answers the last read.
// The caller holds the page-operation lock, so no operation moves the page
// between the reads.
func (m *Manager) settledAddress(ctx context.Context, p *managedPage) (pageLocation, error) {
	for attempt := 1; ; attempt++ {
		_, read, err := m.readInfo(ctx, p, pageListing{})
		if err != nil {
			return pageLocation{}, err
		}
		if read.Located {
			return read.Location, nil
		}
		if attempt == maxSettleReads {
			log.Printf("browser: page %s reported a new address during each of %d reads; keeping the last read, %s", p.id, maxSettleReads, read.Location.URL)
			return read.Location, nil
		}
	}
}

// truncateUTF8 bounds value to limit bytes at a rune boundary. A truncated
// result is a copy, so keeping it does not keep the engine's whole value.
func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && (value[limit]&0xc0) == 0x80 {
		limit--
	}
	return strings.Clone(value[:limit])
}

func finite(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }

// validateScrollDelta bounds every scroll a tool can request, wherever the
// gesture originates.
func validateScrollDelta(x, y float64) error {
	if !finite(x) || !finite(y) || x < -100_000 || x > 100_000 || y < -100_000 || y > 100_000 {
		return fmt.Errorf("browser: scroll delta is out of range")
	}
	return nil
}

func validatePoint(point Point) error {
	if !finite(point.X) || !finite(point.Y) || point.X < 0 || point.Y < 0 || point.X > maxCompanionWidth || point.Y > maxCompanionHeight {
		return fmt.Errorf("browser: pointer coordinates are outside the bounded viewport")
	}
	return nil
}

// canonicalRoot is path made absolute, with its symbolic links resolved
// where canonicalPath can resolve them and lexically where it cannot.
func canonicalRoot(path string) (string, error) {
	path = strings.TrimSpace(path)
	if resolved, err := canonicalPath(path); err == nil {
		return resolved, nil
	}
	return filepath.Abs(path)
}

// maxLinkHops bounds the symbolic links canonicalPath follows, as the
// kernel bounds one lookup's.
const maxLinkHops = 40

// canonicalPath is path made absolute with every symbolic link resolved,
// in the order the kernel looks it up: component by component from the
// left, each link followed before a ".." after it applies. A link whose
// target is missing is followed to where the target would be, and the
// components under a missing one are joined as spelled, so a missing path
// is placed where creating it would put it.
func canonicalPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(filepath.Separator) + path
	}
	volume := filepath.VolumeName(path)
	resolved := volume + string(filepath.Separator)
	rest := path[len(volume):]
	hops := 0
	for rest != "" {
		var name string
		name, rest = firstComponent(rest)
		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, name)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && info.Mode()&fs.ModeSymlink == 0) {
			resolved = next
			continue
		}
		if err != nil {
			return "", err
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("resolve %s: too many symbolic links", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			volume = filepath.VolumeName(target)
			resolved = volume + string(filepath.Separator)
			target = target[len(volume):]
		}
		rest = target + string(filepath.Separator) + rest
	}
	return resolved, nil
}

// firstComponent splits path's first component from the rest.
func firstComponent(path string) (name, rest string) {
	start := 0
	for start < len(path) && os.IsPathSeparator(path[start]) {
		start++
	}
	end := start
	for end < len(path) && !os.IsPathSeparator(path[end]) {
		end++
	}
	return path[start:end], path[end:]
}

// errFileOutsideWorkspace refuses a file outside every root a caller may
// open files in.
var errFileOutsideWorkspace = errors.New("browser: file is outside the workspace; copy it into the workspace, or the user can turn on Files outside workspace in Browser settings")

func (m *Manager) authorizeFile(access Caller, path string) (string, error) {
	resolved, _, err := m.authorizeFileGrant(access, path)
	return resolved, err
}

// authorizeFileGrant is authorizeFile answering, for a file granted only as
// a listed finished download's (listedDownloadFile), that download's file
// as it finished, which an open checks again where it opens it; nil for a
// file granted by its directory. The file is looked at only once it is
// granted, so a refusal says nothing about what exists outside the roots.
func (m *Manager) authorizeFileGrant(access Caller, path string) (string, os.FileInfo, error) {
	if access.ThreadID.IsViewer() {
		return "", nil, errFileOutsideWorkspace
	}
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		if access.Workspace == "" {
			return "", nil, errFileOutsideWorkspace
		}
		// Keep ".." until canonicalPath has followed any preceding link.
		path = access.Workspace + string(filepath.Separator) + path
	}
	var resolved string
	var download os.FileInfo
	var err error
	if m.allowOutsideWorkspace() {
		if resolved, err = canonicalRoot(path); err != nil {
			return "", nil, fmt.Errorf("browser: resolve file: %w", err)
		}
	} else {
		// A path whose links cannot be followed has no place to check
		// against the roots, and is refused as one outside them.
		if resolved, err = canonicalPath(path); err != nil {
			return "", nil, errFileOutsideWorkspace
		}
		if download, err = m.fileGrant(access, resolved); err != nil {
			return "", nil, err
		}
	}
	if resolved, err = regularFile(resolved); err != nil {
		return "", nil, err
	}
	return resolved, download, nil
}

// regularFile is the canonical path of the regular file at path.
func regularFile(path string) (string, error) {
	resolved, err := canonicalRoot(path)
	if err != nil {
		return "", fmt.Errorf("browser: resolve file: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("browser: open file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("browser: local path is not a regular file")
	}
	return resolved, nil
}

// pageNavigationAllowed is navigationAllowed of p's caller, and of any file on
// this computer once the person opened one in p.
func (m *Manager) pageNavigationAllowed(p *managedPage, rawURL string) bool {
	return m.navigationAllowed(p.access, rawURL) || p.anyFile.Load() && m.isFile(rawURL)
}

// isFile is whether rawURL is the address of a file on this computer.
func (m *Manager) isFile(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "file") {
		return false
	}
	_, err = m.backendFilePath(parsed, rawURL)
	return err == nil
}

// backendFilePath is the path here of the file rawURL, parsed as parsed, names.
// The address is in the RENDERER's form (file:///C:/...,
// file://wsl.localhost/...). One the engine cannot map names a filesystem the
// backend cannot reach.
func (m *Manager) backendFilePath(parsed *url.URL, rawURL string) (string, error) {
	if engine, ok := m.engine.(engineFileURL); ok {
		return engine.BackendFilePath(m.ctx, rawURL)
	}
	return filepath.FromSlash(parsed.Path), nil
}

// fileGrant answers whether access may open the canonical path resolved
// without outside-workspace access, and the listed download that grants
// it, if that is what does.
func (m *Manager) fileGrant(access Caller, resolved string) (os.FileInfo, error) {
	roots := []string{access.Workspace, access.ProjectRoot}
	// The workspace's own downloads, which the pane opens in a tab
	// (OpenThreadDownload): its artifact directory on an engine whose
	// downloads stay AO's, and otherwise the files of its listed finished
	// downloads in the user's Downloads folder, never the folder
	// (download_files.go).
	if workspace, err := canonicalRoot(access.Workspace); err == nil && strings.TrimSpace(access.Workspace) != "" {
		if m.downloadsToArtifacts() {
			roots = append(roots, m.workspaceDownloadDir(workspace))
		} else if file := m.listedDownloadFile(workspace, resolved); file != nil {
			return file, nil
		}
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		canonical, err := canonicalRoot(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(canonical, resolved)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil, nil
		}
	}
	return nil, errFileOutsideWorkspace
}

// allowOutsideWorkspace reports whether the setting that opens files
// outside a caller's roots is on.
func (m *Manager) allowOutsideWorkspace() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.config.AllowOutsideWorkspace
}

func (m *Manager) navigationAllowed(access Caller, rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		return m.served.allowed(parsed.Host, access.Workspace)
	case "https", "about", "data", "blob":
		return true
	case "chrome-extension":
		// Chrome's built-in PDF viewer. Keep arbitrary installed-extension
		// pages out of the navigation allow-list.
		return strings.EqualFold(parsed.Host, "mhjfbmdgcfjbbpaeojofohoefgiehjai")
	case "file":
		backendPath, err := m.backendFilePath(parsed, rawURL)
		if err != nil {
			return false
		}
		_, err = m.authorizeFile(access, backendPath)
		return err == nil
	default:
		return false
	}
}
