package browser

import (
	"context"
	"errors"
	"log"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// ServedPage serves one HTML file and the rest of its site to a tab over
// loopback (filepreview.Tab). Names are slash paths under Directory.
type ServedPage interface {
	Directory() string
	Has(name string) bool
	// URL answers a single-use address for name.
	URL(name string) (string, error)
	Close()
}

// Site is what a tab keeps of the site its page was served from. The zero Site
// is of a page that was not served.
type Site struct {
	// Directory is ServedPage.Directory.
	Directory string
	// Offered is whether an agent opened the page: its site then loads nothing
	// from the network, as an agent's offer to another device does not
	// (transport.PreviewOffered).
	Offered bool
}

// kept is the site a tab that comes back is served from: s, or for a tab that was
// not served, one an agent opened, since nothing says the person did.
func (s Site) kept() Site {
	if s.Directory == "" {
		s.Offered = true
	}
	return s
}

// PageServer answers how to serve file, or nil for a page that shows as well
// from its file:// address. site.Directory, when set, is where it was served
// from before. The caller authorized file.
type PageServer func(file, workspace string, site Site) (ServedPage, error)

// servedPages is the served origins of live tabs, by host. The HTTP address is
// only how an engine reaches a file: the tab's address stays the file's own
// (managedPage.fileAddress), which is what is saved, restored, revealed,
// reopened and offered to other devices, and which outlives the server.
type servedPages struct {
	open PageServer

	mu      sync.Mutex
	origins map[string]*servedOrigin
}

// servedOrigin is one served site. The tabs that hold it, the one that opened
// it and its popups, share it until the last of them ends.
type servedOrigin struct {
	server ServedPage
	// base is the site's file URL as the renderer sees it, ending in a slash.
	base string
	// workspace is the canonical workspace the site belongs to.
	workspace string
	site      Site
	// tabs is how many hold it, guarded by servedPages.mu.
	tabs int
}

// hold makes p one of origin's tabs until p's engine page ends. p keeps what it
// needs to read its addresses after that. The caller holds p's page lock, or p
// is not listed yet.
func (s *servedPages) hold(p *managedPage, host string, origin *servedOrigin) {
	s.mu.Lock()
	s.origins[host] = origin
	origin.tabs++
	s.mu.Unlock()
	s.keep(p, host, origin)
}

// keep ends p's hold on origin, already counted, with p's engine page.
func (s *servedPages) keep(p *managedPage, host string, origin *servedOrigin) {
	next := map[string]*servedOrigin{host: origin}
	if held := p.served.Load(); held != nil {
		for host, origin := range *held {
			next[host] = origin
		}
	}
	p.served.Store(&next)
	context.AfterFunc(p.ctx, func() { s.release(host, origin) })
}

func (s *servedPages) release(host string, origin *servedOrigin) {
	s.mu.Lock()
	origin.tabs--
	last := origin.tabs == 0
	if last {
		delete(s.origins, host)
	}
	s.mu.Unlock()
	if last {
		origin.server.Close()
	}
}

// popupSite counts a popup of opener, which opened at address, among the tabs of
// the site it is of: the one address names, or for a blank popup, which its
// opener's script fills, the one opener shows. The caller passes it to keep or
// release. It answers no host for a popup of no live site.
func (s *servedPages) popupSite(opener *managedPage, address string) (host string, origin *servedOrigin) {
	origin, _ = opener.servedBy(address)
	if held := opener.served.Load(); held != nil && (address == "" || address == "about:blank") {
		site := opener.cachedInfo().site
		for _, candidate := range *held {
			if candidate.site == site {
				origin = candidate
			}
		}
	}
	if origin == nil {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for host, live := range s.origins {
		if live == origin {
			origin.tabs++
			return host, origin
		}
	}
	return "", nil
}

// file is the file address of raw, an address of a live site of workspace opened
// in some tab, with the site; or raw itself. The tab then serves the file for
// itself.
func (s *servedPages) file(raw, workspace string) (address, directory string) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !s.allowed(u.Host, workspace) {
		return raw, ""
	}
	s.mu.Lock()
	origin := s.origins[u.Host]
	s.mu.Unlock()
	if origin == nil {
		return raw, ""
	}
	return origin.file(u), origin.server.Directory()
}

// allowed answers whether a page of workspace may navigate to host: any host
// that is no served site, and its own workspace's. Workspaces can share a jar,
// and so each other's sites' cookies.
func (s *servedPages) allowed(host, workspace string) bool {
	s.mu.Lock()
	origin := s.origins[host]
	s.mu.Unlock()
	if origin == nil {
		return true
	}
	if strings.TrimSpace(workspace) == "" {
		return false
	}
	canonical, err := canonicalRoot(workspace)
	return err == nil && canonical == origin.workspace
}

// name is the file of the site u asks for.
func (o *servedOrigin) name(u *url.URL) string {
	name := strings.TrimPrefix(u.Path, "/")
	if name == "" || strings.HasSuffix(name, "/") {
		name += "index.html"
	}
	return name
}

// file is the file address of u, an address of the site.
func (o *servedOrigin) file(u *url.URL) string {
	file := url.URL{Path: o.name(u), RawQuery: u.RawQuery, Fragment: u.Fragment, RawFragment: u.RawFragment}
	return o.base + strings.TrimPrefix(file.String(), "./")
}

// servedBy reads raw as an address of a site p was served.
func (p *managedPage) servedBy(raw string) (*servedOrigin, *url.URL) {
	held := p.served.Load()
	if held == nil {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return nil, nil
	}
	return (*held)[u.Host], u
}

// fileAddress is raw as AO shows, saves and reports it: a served file's own
// address, and any other address as it is, without a preview's credential.
func (p *managedPage) fileAddress(raw string) string {
	raw = displayAddress(raw)
	if origin, u := p.servedBy(raw); origin != nil {
		return origin.file(u)
	}
	return raw
}

// fileLocation is the engine's address and title of p's document as its tab
// shows them. A path that names no file of the site is a route the page's
// script made up ("/settings"), and shows as the page the tab shows now. It
// reads the file system: the caller holds no lock but p's page lock.
func (p *managedPage) fileLocation(location pageLocation) pageLocation {
	raw := displayAddress(location.URL)
	out := pageLocation{URL: p.fileAddress(raw), Title: displayAddress(location.Title)}
	origin, u := p.servedBy(raw)
	if origin == nil {
		return out
	}
	out.site = origin.site
	name := origin.name(u)
	if !origin.server.Has(name) {
		if shown := p.cachedInfo().URL; strings.HasPrefix(shown, origin.base) {
			out.URL = shown
		}
	}
	if out.Title == raw || out.Title == strings.TrimPrefix(raw, "http://") {
		// An engine titles an untitled page with its address.
		out.Title = path.Base(name)
	}
	return out
}

// servedAddress is the address p's engine loads for target, which the caller
// authorized: a served one for a workspace's HTML page that needs it, target
// itself otherwise. site is PageServer's. A page that
// cannot be served loads from its file.
func (m *Manager) servedAddress(ctx context.Context, p *managedPage, target string, site Site) string {
	if m.served.open == nil || p.access.ThreadID.IsViewer() || strings.TrimSpace(p.access.Workspace) == "" {
		return target
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "file" || !slices.Contains([]string{".html", ".htm"}, strings.ToLower(path.Ext(u.Path))) {
		return target
	}
	served, err := m.servePage(ctx, p, u, site)
	if err != nil {
		log.Printf("browser: page %s opens its file directly: %v", p.id, err)
		return target
	}
	return served
}

func (m *Manager) servePage(ctx context.Context, p *managedPage, target *url.URL, site Site) (string, error) {
	file := filepath.FromSlash(target.Path)
	if engine, ok := m.engine.(engineFileURL); ok {
		mapped, err := engine.BackendFilePath(ctx, target.String())
		if err != nil {
			return "", err
		}
		file = mapped
	}
	file, err := canonicalPath(file)
	if err != nil {
		return "", err
	}
	workspace, err := canonicalRoot(p.access.Workspace)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(workspace, file); err != nil || !filepath.IsLocal(rel) {
		// Its folder may hold files the thread cannot open.
		return target.String(), nil
	}
	server, err := m.served.open(file, workspace, site)
	if err != nil {
		return "", err
	}
	if server == nil {
		return target.String(), nil
	}
	// The tab returning to a site it holds keeps its origin, and so what the
	// site stored there.
	site.Directory = server.Directory()
	origin := &servedOrigin{server: server, workspace: workspace, site: site}
	if held := p.served.Load(); held != nil {
		for _, other := range *held {
			if other.site == site {
				server.Close()
				origin = other
			}
		}
	}
	address, err := m.serveFrom(p, origin, file, target)
	if err != nil && origin.server == server {
		server.Close()
	}
	return address, err
}

func (m *Manager) serveFrom(p *managedPage, origin *servedOrigin, file string, target *url.URL) (string, error) {
	rel, err := filepath.Rel(origin.server.Directory(), file)
	if err != nil {
		return "", err
	}
	name := filepath.ToSlash(rel)
	address, err := origin.server.URL(name)
	if err != nil {
		return "", err
	}
	served, err := url.Parse(address)
	if err != nil {
		return "", errors.New("invalid served address")
	}
	if origin.base == "" {
		folder, ok := strings.CutSuffix(target.Path, name)
		if !ok {
			return "", errors.New("the file's address does not end in its path")
		}
		origin.base = (&url.URL{Scheme: target.Scheme, Host: target.Host, Path: folder}).String()
		m.served.hold(p, served.Host, origin)
	}
	if target.RawQuery != "" {
		served.RawQuery = target.RawQuery + "&" + served.RawQuery
	}
	served.Fragment, served.RawFragment = target.Fragment, target.RawFragment
	return served.String(), nil
}
