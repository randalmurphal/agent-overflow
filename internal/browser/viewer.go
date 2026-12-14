package browser

import (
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

func ViewerCaller(id ThreadID) (Caller, error) {
	computer, thread, ok := strings.Cut(strings.TrimPrefix(string(id), "viewer:"), ":")
	if !id.IsViewer() || !ok || !entityid.Valid(computer) || !entityid.ValidThread(thread) {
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
// before following a document redirect. The preview grant's CSP covers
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
