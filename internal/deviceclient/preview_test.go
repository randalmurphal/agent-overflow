//go:build !noremote

package deviceclient

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/servercert"
)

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
