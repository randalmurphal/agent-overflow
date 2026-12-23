package browser

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// FileServer serves a workspace's HTML files to the browser's own tabs over
// loopback (filepreview.Tabs). Open answers a single-use address for file and
// the directory the address's origin serves; the caller authorized the file.
type FileServer interface {
	Open(file, workspace string) (address, directory string, err error)
	Close()
}

// servedFiles loads a workspace's HTML pages over loopback HTTP. From a
// file:// address an engine blocks module scripts and fetches, and resolves
// "/app.js" at the filesystem root, so a built web app shows nothing.
//
// The HTTP address is only how the engine reaches the file. A tab's address
// stays the file's own (address), which is what is saved, restored, revealed,
// reopened and offered to other devices, and which outlives the server.
type servedFiles struct {
	server FileServer

	mu sync.RWMutex
	// origins is each served directory by its origin's host.
	origins map[string]servedOrigin
}

type servedOrigin struct {
	// base is the directory's file URL as the renderer sees it, its path
	// ending in a slash.
	base url.URL
	// directory is the path served, and workspace the one it belongs to:
	// both the backend's, canonical.
	directory, workspace string
}

func (s *servedFiles) origin(host string) (servedOrigin, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	origin, ok := s.origins[host]
	return origin, ok
}

// address is raw as a tab shows it: a served page's file address, and any
// other address as it is. shown is the tab's address now, which stands while a
// page's script routes to a path that names no file ("/settings").
func (s *servedFiles) address(raw, shown string) string {
	if !strings.HasPrefix(raw, "http://127.0.0.1:") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	origin, ok := s.origin(u.Host)
	if !ok {
		return raw
	}
	name := strings.TrimPrefix(strings.TrimPrefix(u.Path, filepath.ToSlash(origin.directory)+"/"), "/")
	switch {
	case name == "" || strings.HasSuffix(name, "/"):
		name += "index.html"
	case path.Ext(name) == "" && strings.HasPrefix(shown, origin.base.String()):
		return shown
	}
	file := origin.base
	file.Path += name
	file.RawQuery, file.Fragment, file.RawFragment = u.RawQuery, u.Fragment, u.RawFragment
	return file.String()
}

// shownLocation is an engine's address and title as p's tab shows them.
func (p *managedPage) shownLocation(location pageLocation, shown string) pageLocation {
	raw := displayAddress(location.URL)
	out := pageLocation{URL: raw, Title: displayAddress(location.Title)}
	if p.owner == nil || p.owner.manager == nil {
		return out
	}
	out.URL = p.owner.manager.served.address(raw, shown)
	if out.URL != raw && (out.Title == raw || out.Title == strings.TrimPrefix(raw, "http://")) {
		// An engine titles an untitled page with its address.
		out.Title = path.Base(strings.SplitN(out.URL, "?", 2)[0])
	}
	return out
}

// loadAddress is the address p's engine loads for target, which the caller
// authorized: a served one for an HTML file in p's workspace, target itself
// otherwise. A file the server refuses (a hidden one) loads directly.
func (m *Manager) loadAddress(ctx context.Context, p *managedPage, target string) string {
	if m.served.server == nil || p.access.ThreadID.IsViewer() || strings.TrimSpace(p.access.Workspace) == "" {
		return target
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "file" {
		return target
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".html", ".htm":
	default:
		return target
	}
	served, err := m.serveFile(ctx, p.access.Workspace, u)
	if err != nil {
		log.Printf("browser: page %s opens its file directly: %v", p.id, err)
		return target
	}
	return served
}

// serveFile answers target's served address, or target itself for a file
// outside workspace, whose folder may hold files the caller cannot open; for a
// page that names file:// addresses, which no page served over HTTP may load;
// and for a link whose own path differs from its file's.
func (m *Manager) serveFile(ctx context.Context, workspace string, target *url.URL) (string, error) {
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
	if workspace, err = canonicalRoot(workspace); err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(workspace, file); err != nil || !filepath.IsLocal(rel) {
		return target.String(), nil
	}
	if direct, err := namesFileAddresses(file); err != nil {
		return "", err
	} else if direct {
		return target.String(), nil
	}
	address, directory, err := m.served.server.Open(file, workspace)
	if err != nil {
		return "", err
	}
	served, err := url.Parse(address)
	if err != nil {
		return "", errors.New("invalid served address")
	}
	rel, err := filepath.Rel(directory, file)
	if err != nil {
		return "", err
	}
	base := url.URL{Scheme: target.Scheme, Host: target.Host}
	prefix, ok := strings.CutSuffix(target.Path, filepath.ToSlash(rel))
	if !ok {
		return target.String(), nil
	}
	base.Path = prefix
	m.served.mu.Lock()
	m.served.origins[served.Host] = servedOrigin{base: base, directory: directory, workspace: workspace}
	m.served.mu.Unlock()
	if target.RawQuery != "" {
		served.RawQuery = target.RawQuery + "&" + served.RawQuery
	}
	served.Fragment, served.RawFragment = target.Fragment, target.RawFragment
	return served.String(), nil
}

// maxScannedPageBytes bounds how much of a page is read for file:// addresses.
const maxScannedPageBytes = 1 << 20

func namesFileAddresses(name string) (_ bool, err error) {
	file, err := os.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	page, err := io.ReadAll(io.LimitReader(file, maxScannedPageBytes))
	return bytes.Contains(page, []byte("file:///")), err
}
