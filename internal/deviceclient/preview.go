package deviceclient

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"agent-overflow/internal/computerroute"
)

// PreviewTransport lends the paired route's dialer and TLS verifier to one
// preview port. This includes names only the embedded tailnet can resolve.
// A preview never uses the app's authenticated transport.
func (c *Client) PreviewTransport(target *url.URL) (http.RoundTripper, error) {
	if target.Scheme != "https" || target.User != nil || target.Port() == "" || target.Hostname() == "" || c.routes == nil || c.Retired() {
		return nil, ErrNoSession
	}
	origin, err := computerroute.Normalize(computerroute.Route{Endpoint: "https://" + target.Host})
	if err != nil {
		return nil, err
	}
	t := c.routes
	t.mu.Lock()
	defer t.mu.Unlock()
	var matched *dialRoute
	for _, route := range t.listLocked() {
		if !strings.EqualFold(route.target.Hostname(), target.Hostname()) {
			continue
		}
		if route.Endpoint == origin.Endpoint {
			return nil, errors.New("a preview cannot use the app port")
		}
		if route.CertFingerprint != "" || (matched == nil && net.ParseIP(target.Hostname()) == nil) {
			matched = route
		}
	}
	if matched == nil {
		return nil, errors.New("no paired route for this preview address")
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
