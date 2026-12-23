package browser

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"slices"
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

// ViewerPreviewOpener exchanges a ticket through the paired computer's
// route and returns a local address the native engine can reach.
type ViewerPreviewOpener func(context.Context, string, *url.URL) (*url.URL, func(), error)

// prepareViewerPreview acquires a relay for a new tab or a navigation.
// The caller releases it once a tab holds it.
func (m *Manager) prepareViewerPreview(ctx context.Context, tb *threadBrowser, u *url.URL) (*url.URL, func(), error) {
	computer := tb.id.viewerComputer()
	if m.openViewerPreview == nil || computer == "" {
		return nil, nil, errors.New("browser: reconnect to the paired computer")
	}
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	local, closePreview, err := m.openViewerPreview(ctx, computer, u)
	if err != nil {
		return nil, nil, err
	}
	release := m.holdViewerOrigin(tb, local, closePreview)
	if release == nil {
		closePreview()
		return nil, nil, errors.New("browser: expected a local preview address")
	}
	return local, release, nil
}

func isViewerPreview(u *url.URL) bool {
	return u.Scheme == "https" && u.Query().Has("ao_preview")
}

// viewerNavigation is the address p's engine loads for raw. The caller holds p's
// page lock.
func (m *Manager) viewerNavigation(ctx context.Context, p *managedPage, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("browser: invalid preview address")
	}
	if isViewerPreview(u) {
		var release func()
		if u, release, err = m.prepareViewerPreview(ctx, p.owner, u); err != nil {
			return "", err
		}
		defer release()
	}
	m.holdPreview(p, u.Host)
	return u.String(), nil
}

// holdPreview makes p a tab of the live preview at host, if there is one, until
// p's engine page ends: its history leads back to a preview it left.
func (m *Manager) holdPreview(p *managedPage, host string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.previews[host] {
		return
	}
	release := m.holdViewerOriginLocked(p.owner, host)
	if release == nil {
		return
	}
	if p.previews == nil {
		p.previews = make(map[string]bool)
	}
	p.previews[host] = true
	context.AfterFunc(p.ctx, release)
}

// sharePreviews makes popup a tab of every preview its opener is one of: its
// opener's script can lead it to any of them.
func (m *Manager) sharePreviews(popup, opener *managedPage) {
	m.mu.Lock()
	hosts := slices.Collect(maps.Keys(opener.previews))
	m.mu.Unlock()
	for _, host := range hosts {
		m.holdPreview(popup, host)
	}
}

// showsPreviewLocked is whether p shows a preview, and not a page a link in one
// led to. The caller holds m.mu.
func (p *managedPage) showsPreviewLocked() bool {
	u, err := url.Parse(p.cachedInfo().URL)
	return err == nil && u.Scheme == "http" && p.previews[u.Host]
}

// Duplicating a tab copies its visible address, without the spent ticket.
// Keep the relay until the last tab using it ends.
type viewerOrigin struct {
	tabs  int
	close func()
}

func (m *Manager) holdViewerOrigin(tb *threadBrowser, u *url.URL, closePreview func()) func() {
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if tb.viewerOrigins == nil {
		tb.viewerOrigins = make(map[string]*viewerOrigin)
	}
	tb.viewerOrigins[u.Host] = &viewerOrigin{close: closePreview}
	return m.holdViewerOriginLocked(tb, u.Host)
}

// holdViewerOriginLocked counts one more holder of the live preview at host and
// answers its release, nil when there is none. The caller holds m.mu, which the
// release takes.
func (m *Manager) holdViewerOriginLocked(tb *threadBrowser, host string) func() {
	origin := tb.viewerOrigins[host]
	if origin == nil {
		return nil
	}
	origin.tabs++
	return func() {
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
}
