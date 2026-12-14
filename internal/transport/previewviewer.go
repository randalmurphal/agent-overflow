package transport

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httputil"
	"net/url"
	"strings"
)

// OpenViewerPreview exchanges the owner's one-use ticket over the paired TLS route.
// The native engine receives a fresh loopback ticket. Neither the owner's
// cookie nor its certificate enters the engine's cookie jar or trust store.
func OpenViewerPreview(ctx context.Context, target *url.URL, route http.RoundTripper, live func() bool) (*url.URL, func(), error) {
	if route == nil || live == nil || !live() || target.Scheme != "https" || target.User != nil || target.Port() == "" || target.Query().Get(previewTicketParam) == "" {
		return nil, nil, errors.New("invalid paired preview")
	}
	req := (&http.Request{Method: http.MethodGet, URL: target, Header: make(http.Header)}).WithContext(ctx)
	// A raw RoundTrip never follows redirects. Only the grant from the
	// selected port's gateway can authorize the local preview.
	res, err := route.RoundTrip(req)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to paired preview: %w", err)
	}
	if err := res.Body.Close(); err != nil {
		return nil, nil, fmt.Errorf("close preview exchange: %w", err)
	}
	var grant *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == previewCookiePrefix+target.Port() && c.Value != "" && c.Secure && c.HttpOnly {
			grant = c
		}
	}
	if res.StatusCode != http.StatusFound || grant == nil {
		return nil, nil, errors.New("this preview expired. Open it again from Agent Overflow")
	}
	// Cookies on loopback span ports. Keep a dev server's session here so
	// it cannot read or replace another local service's cookies.
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, nil, err
	}
	host := target.Host
	rewriteLocation := previewRewriteLocation(host)
	proxy := &httputil.ReverseProxy{
		Transport: route,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = "https"
			p.Out.URL.Host = host
			p.Out.URL.Path = p.In.URL.Path
			p.Out.URL.RawPath = p.In.URL.RawPath
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Host = host
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Cookie")
			p.Out.Header.Del("Referer")
			p.Out.AddCookie(grant)
			for _, c := range jar.Cookies(p.Out.URL) {
				p.Out.AddCookie(c)
			}
			if p.In.Header.Get("Origin") != "" {
				p.Out.Header.Set("Origin", "https://"+host)
			}
		},
		ModifyResponse: func(res *http.Response) error {
			for _, c := range res.Cookies() {
				if !strings.HasPrefix(c.Name, ReservedCookiePrefix) {
					jar.SetCookies(res.Request.URL, []*http.Cookie{c})
				}
			}
			res.Header.Del("Set-Cookie")
			return rewriteLocation(res)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("paired preview: %v", err)
			http.Error(w, "Cannot reach this preview. Reconnect to the computer and open it again.", http.StatusBadGateway)
		},
	}
	gate, port, err := NewContentPreview(PreviewGatewayConfig{SessionLive: func(string) bool { return live() }}, proxy, true)
	if err != nil {
		return nil, nil, err
	}
	query := target.Query()
	query.Del(previewTicketParam)
	path := url.URL{Path: target.Path, RawPath: target.RawPath, RawQuery: query.Encode(), Fragment: target.Fragment, RawFragment: target.RawFragment}
	// The remote grant already carries the direct/offer policy and CSP.
	raw, err := gate.MintURL(PreviewDirect, "viewer", port, path.String())
	if err != nil {
		gate.Close()
		return nil, nil, err
	}
	local, err := url.Parse(raw)
	if err != nil {
		gate.Close()
		return nil, nil, errors.New("invalid local preview")
	}
	return local, gate.Close, nil
}
