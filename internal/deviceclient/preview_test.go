//go:build !noremote

package deviceclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/servercert"
)

func TestPreviewUsesAdvertisedDNSRouteAndVerifiesTLS(t *testing.T) {
	const host = "preview.example.com" // Covered by httptest's certificate.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host+":5173" || r.TLS.ServerName != host {
			t.Errorf("preview lost its authority: host %q, SNI %q", r.Host, r.TLS.ServerName)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+":5173/demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != req.URL.Host {
			return nil, errors.New("unexpected dial address")
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	paired := func() *Client {
		c := newClient(t.TempDir(), nil, "https://192.168.1.5:38511", "", Session{
			Routes: []computerroute.Route{{Endpoint: "https://" + host}},
		}, []Option{WithDialContext(dial)})
		c.installRoutes()
		t.Cleanup(c.Retire)
		return c
	}
	c := paired()
	app := *req.URL
	app.Host = host + ":443"
	if _, err := c.PreviewTransport(&app); err == nil {
		t.Error("accepted the app's default HTTPS port")
	}
	rt, err := c.PreviewTransport(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	var untrusted *tls.CertificateVerificationError
	if _, err := rt.RoundTrip(req); !errors.As(err, &untrusted) {
		t.Fatalf("expected certificate verification after the paired dial, got %v", err)
	}

	// Trust the fixture CA only on a fresh paired route, without changing system roots.
	trusted := paired()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	route := trusted.routes.alternatives[0].transport.(*http.Transport)
	route.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	rt, err = trusted.PreviewTransport(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.RoundTrip(req.Clone(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Body.Close(); err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("preview status %d, close: %v", res.StatusCode, err)
	}
}

func TestPreviewTrustIsLimitedToOnePairedOrigin(t *testing.T) {
	var accepted atomic.Int32
	preview := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepted.Add(1)
		if len(r.Header.Values("Authorization")) != 0 {
			t.Error("app credential reached the preview")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer preview.Close()
	target, err := url.Parse(preview.URL)
	if err != nil {
		t.Fatal(err)
	}
	be := newBackend(t)
	app := strings.Replace(be.URL, "http:", "https:", 1)
	pin := servercert.Fingerprint(preview.Certificate().Raw)
	paired := func(fp string) *Client {
		c, _ := openAgainst(t, be, func(s *Session) { s.Endpoint = app; s.CertFingerprint = fp })
		return c
	}
	c := paired(pin)
	for _, other := range []string{app, strings.Replace(preview.URL, "127.0.0.1", "127.0.0.2", 1)} {
		u, err := url.Parse(other)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.PreviewTransport(u); err == nil {
			t.Fatalf("unexpected trust for %s", other)
		}
	}
	request := func(rt http.RoundTripper, raw string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := rt.RoundTrip(req)
		if err != nil {
			return err
		}
		return res.Body.Close()
	}
	wrong, err := paired(servercert.Fingerprint([]byte("different computer"))).PreviewTransport(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := request(wrong, preview.URL); !errors.Is(err, ErrCertificateMismatch) {
		t.Fatalf("different certificate: %v", err)
	}
	rt, err := c.PreviewTransport(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := request(rt, app); !errors.Is(err, ErrNoSession) {
		t.Fatalf("changed port: %v", err)
	}
	if err := request(rt, preview.URL); err != nil {
		t.Fatal(err)
	}
	c.Retire()
	if err := request(rt, preview.URL); !errors.Is(err, ErrNoSession) {
		t.Fatalf("forgotten computer: %v", err)
	}
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d requests", accepted.Load())
	}
}
