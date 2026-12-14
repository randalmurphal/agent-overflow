package deviceclient

import (
	"errors"
	"net/http"
	"net/url"
)

// PreviewTransport lends only the TLS verifier for an advertised host to
// one preview port. A preview never uses the app's authenticated transport.
func (c *Client) PreviewTransport(target *url.URL) (http.RoundTripper, error) {
	if target.Scheme != "https" || target.User != nil || target.Port() == "" || target.Hostname() == "" || c.routes == nil || c.Retired() {
		return nil, ErrNoSession
	}
	t := c.routes
	t.mu.Lock()
	defer t.mu.Unlock()
	var matched *dialRoute
	for _, route := range t.listLocked() {
		if route.target.Hostname() != target.Hostname() {
			continue
		}
		if route.target.Host == target.Host {
			return nil, errors.New("a preview cannot use the app port")
		}
		if route.CertFingerprint != "" {
			matched = route
		}
	}
	if matched == nil {
		return nil, errors.New("no paired certificate for this preview address")
	}
	return &previewTransport{c, matched, target.Host}, nil
}

type previewTransport struct {
	client *Client
	route  *dialRoute
	host   string
}

func (p *previewTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != p.host || req.URL.User != nil || (req.Host != "" && req.Host != p.host) || p.client.Retired() {
		return nil, ErrNoSession
	}
	t := p.client.routes
	t.mu.Lock()
	known := t.knownLocked(p.route.Route)
	t.mu.Unlock()
	if !known {
		return nil, ErrNoSession
	}
	return p.route.transport.RoundTrip(req)
}
