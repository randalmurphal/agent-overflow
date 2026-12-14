package browser

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// PreviewOffer is the only part of a show request shared with other devices.
// The address stays here until a viewer redeems this particular request.
type PreviewOffer struct {
	ThreadID string `json:"threadId"`
	Seq      uint64 `json:"seq"`
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Host     string `json:"host"`
}

// PreviewTarget is a snapshot at show time. Later page navigation must
// neither steer another computer nor change what a button opens.
type PreviewTarget interface{ previewKind() string }

// A file address is in the renderer's namespace until redemption (WSL).
type previewFileURL string
type FilePreview string
type ServerPreview struct {
	Port int
	Path string
}
type WebsitePreview struct {
	Address string
	Host    string
}

func (previewFileURL) previewKind() string { return "file" }
func (FilePreview) previewKind() string    { return "file" }
func (ServerPreview) previewKind() string  { return "server" }
func (WebsitePreview) previewKind() string { return "website" }

type browserPreview struct {
	id     string
	page   PageID
	target PreviewTarget
}

func previewTarget(raw string) PreviewTarget {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Query().Has("ao_preview") {
		return nil
	}
	switch u.Scheme {
	case "file":
		switch strings.ToLower(filepath.Ext(u.Path)) {
		case ".html", ".htm":
			return previewFileURL(raw)
		}
	case "https", "http":
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "" {
			return nil
		}
		if ip := net.ParseIP(host); host == "localhost" || ip.IsLoopback() || ip.IsUnspecified() {
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || port == 0 {
				return nil
			}
			path := u.RequestURI()
			if u.Fragment != "" {
				path += "#" + u.EscapedFragment()
			}
			return ServerPreview{int(port), path}
		}
		if !publicWebsite(host) {
			return nil
		}
		return WebsitePreview{Address: raw, Host: u.Host}
	}
	return nil
}

// Exclude intranet names and alternate IPv4 spellings accepted by
// browsers. Even a click should show an unambiguous destination.
func publicWebsite(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		return ip.IsGlobalUnicast() && !ip.IsPrivate() && !tailnetRange.Contains(ip)
	}
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	if len(labels) < 2 || last == "local" || last == "localhost" || last == "internal" || last == "lan" || last == "home" || last == "arpa" || strings.HasPrefix(last, "0x") {
		return false
	}
	for _, label := range labels {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, c := range label {
			letter := c >= 'a' && c <= 'z'
			digit := c >= '0' && c <= '9'
			if !letter && !digit && c != '-' {
				return false
			}
		}
	}
	return last[0] >= 'a' && last[0] <= 'z'
}

var tailnetRange = netip.MustParsePrefix("100.64.0.0/10")

func (m *Manager) SetPreviewSink(sink func(PreviewOffer)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.previewSink = sink
}

func (m *Manager) previewLocked(id ThreadID) PreviewOffer {
	m.stateSeq++
	offer := PreviewOffer{ThreadID: string(id), Seq: m.stateSeq}
	if tb := m.currentLocked(id); tb != nil && tb.preview != nil {
		offer.ID = tb.preview.id
		offer.Kind = tb.preview.target.previewKind()
		if site, ok := tb.preview.target.(WebsitePreview); ok {
			offer.Host = site.Host
		}
	}
	return offer
}

func (m *Manager) Preview(id ThreadID) PreviewOffer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.previewLocked(id)
}

func (m *Manager) PreviewTarget(ctx context.Context, caller Caller, id string) (PreviewTarget, error) {
	m.mu.Lock()
	tb := m.currentLocked(caller.ThreadID)
	if tb == nil || tb.preview == nil || tb.preview.id != id || !m.hasTabLocked(tb, tb.preview.page) {
		m.mu.Unlock()
		return nil, errors.New("this preview has ended")
	}
	p := tb.preview
	m.mu.Unlock()
	if file, ok := p.target.(previewFileURL); ok {
		var path string
		if engine, ok := m.engine.(engineFileURL); ok {
			mapped, err := engine.BackendFilePath(ctx, string(file))
			if err != nil {
				return nil, err
			}
			path = mapped
		} else {
			target, _, err := fileAddress(string(file))
			if err != nil {
				return nil, err
			}
			path = target.path
		}
		if !filepath.IsAbs(path) {
			return nil, errFileOutsideWorkspace
		}
		resolved, err := m.authorizeFile(caller, path)
		if err != nil {
			return nil, err
		}
		return FilePreview(resolved), nil
	}
	return p.target, nil
}

// Only an explicit agent show publishes a target. Activating a tab or
// navigating in the host window does not share the user's browsing.
func (m *Manager) offerLocked(tb *threadBrowser, page PageID) *browserPreview {
	for _, tab := range m.threadTabsLocked(tb) {
		if tab.id == page {
			if target := previewTarget(tab.info.URL); target != nil {
				return &browserPreview{id: uuid.NewString(), page: page, target: target}
			}
			break
		}
	}
	return nil
}

// Publish only a change, after releasing the manager lock. A tab removed
// by close, disable or thread retirement withdraws its offer the same way.
func (m *Manager) changePreviewLocked(tb *threadBrowser, next *browserPreview) func() {
	if tb == nil || tb.preview == next {
		return nil
	}
	tb.preview = next
	sink := m.previewSink
	if sink == nil {
		return nil
	}
	offer := m.previewLocked(tb.id)
	return func() { sink(offer) }
}

func (m *Manager) visibilityLocked(tb *threadBrowser) SessionInfo {
	info := tb.session
	_, native := m.engine.(paneHost)
	switch {
	case !info.Visible:
		info.Presentation = "hidden"
	case native && m.presentedPageLocked(tb) != "":
		info.Presentation = "mounted"
	case tb.preview != nil:
		info.Presentation = "offered"
	case native:
		info.Presentation = "pending"
	default:
		info.Presentation = "unavailable"
	}
	return info
}
