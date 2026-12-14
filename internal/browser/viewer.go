package browser

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"agent-overflow/internal/entityid"
)

// A viewer is a local, private browser for a conversation owned elsewhere.
// Its namespace cannot coincide with a stored thread, even after a move.
// The host companion is the only entry point. No MCP registration, local
// workspace, project cookie jar or saved tabs belong to this identity.
func (id ThreadID) IsViewer() bool {
	return strings.HasPrefix(string(id), "viewer:")
}

func (id ThreadID) viewerComputer() string {
	computer, thread, ok := strings.Cut(strings.TrimPrefix(string(id), "viewer:"), ":")
	if !id.IsViewer() || !ok || !entityid.Valid(computer) || !entityid.ValidThread(thread) {
		return ""
	}
	return computer
}

func ViewerCaller(id ThreadID) (Caller, error) {
	if id.viewerComputer() == "" {
		return Caller{}, errUnbound
	}
	return Caller{ThreadID: id}, nil
}

func (a Access) hasBrowserScope() bool {
	if a.ThreadID().IsViewer() {
		return a.Workspace() == "" && a.ProjectID() == ""
	}
	return strings.TrimSpace(a.Workspace()) != ""
}

// A native engine can report the initial navigation before the gateway's
// redirect. Its single-use credential is never part of an address or title.
func displayAddress(raw string) string {
	if !strings.Contains(raw, "ao_preview=") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	query := u.Query()
	query.Del("ao_preview")
	u.RawQuery = query.Encode()
	return u.String()
}

// Both page-based WebKit hooks and frame-based CDP hooks consult this
// before following a document redirect. An offered preview's CSP covers
// scripts and subresources, including requests that never navigate.
func (m *Manager) pageNavigationAllowed(p *managedPage, raw string) bool {
	if origin := p.previewOrigin.Load(); origin != nil {
		if raw == "about:blank" {
			return true
		}
		u, err := url.Parse(raw)
		return err == nil && u.User == nil && u.Scheme == origin.Scheme && strings.EqualFold(u.Host, origin.Host)
	}
	return m.navigationAllowed(p.access, raw)
}

// ViewerPreviewOpener resolves an IP-addressed gateway with the paired
// computer's certificate. DNS gateways use the engine's ordinary HTTPS trust.
type ViewerPreviewOpener func(context.Context, string, *url.URL) (*url.URL, func(), error)

// The page lock orders replacement. The driver lifetime also ends the relay
// on close, eviction or engine failure, even without another navigation.
func (m *Manager) viewerNavigation(ctx context.Context, p *managedPage, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("browser: invalid preview address")
	}
	ticketed := u.Query().Has("ao_preview")
	if origin := p.previewOrigin.Load(); !ticketed && origin != nil && u.Scheme == origin.Scheme && u.Host == origin.Host {
		return raw, nil
	}
	var closePreview func()
	if _, err := netip.ParseAddr(u.Hostname()); ticketed && u.Scheme == "https" && err == nil {
		computer := p.access.ThreadID.viewerComputer()
		if m.openViewerPreview == nil || computer == "" {
			return "", errors.New("browser: reconnect to the paired computer")
		}
		u, closePreview, err = m.openViewerPreview(ctx, computer, u)
		if err != nil {
			return "", err
		}
	}
	stop := m.holdViewerOrigin(p, u, closePreview)
	if p.stopPreview != nil {
		p.stopPreview()
	}
	p.stopPreview = stop
	if ticketed || stop != nil {
		p.previewOrigin.Store(u.ResolveReference(&url.URL{Path: "/"}))
	} else {
		p.previewOrigin.Store(nil)
	}
	return u.String(), nil
}

// Duplicating a tab copies its visible address, without the spent ticket.
// Keep the relay and the origin policy until the last tab using it leaves.
type viewerOrigin struct {
	tabs  int
	close func()
}

func (m *Manager) holdViewerOrigin(p *managedPage, u *url.URL, closePreview func()) func() {
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		return nil
	}
	tb, host := p.owner, u.Host
	m.mu.Lock()
	if closePreview != nil {
		if tb.viewerOrigins == nil {
			tb.viewerOrigins = make(map[string]*viewerOrigin)
		}
		tb.viewerOrigins[host] = &viewerOrigin{close: closePreview}
	}
	origin := tb.viewerOrigins[host]
	if origin == nil {
		m.mu.Unlock()
		return nil
	}
	origin.tabs++
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		origin.tabs--
		last := origin.tabs == 0
		if last {
			delete(tb.viewerOrigins, host)
		}
		m.mu.Unlock()
		if last {
			origin.close()
		}
	}
	cancel := context.AfterFunc(p.ctx, release)
	return func() {
		if cancel() {
			release()
		}
	}
}
