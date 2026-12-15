//go:build !noremote

package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/backendproxy"
	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/netisolate"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/transport"
)

// Stand in for a name only the paired computer's dialer can reach. The
// embedded listener still binds the isolated IP. Only the advertised
// host changes. The app and preview ports share the fixture's pin.
type namedPreviewSource struct {
	*transport.PreviewLANSource
	name string
}

func (s namedPreviewSource) PreviewHost() string { return s.name }

func TestPairedPreviewsAfterLosingOriginalRoute(t *testing.T) {
	t.Parallel()
	if !netisolate.Contained() {
		t.Skip("needs isolated LAN")
	}
	const name = "owner.offlan.test"
	const ip = "10.203.0.2"
	a, browser := newBrowserTestApp(t)
	if err := a.initIdentity("offlan"); err != nil {
		t.Fatal(err)
	}
	var routes atomic.Value
	routes.Store([]computerroute.Route(nil))
	backend := servePairedApp(t, a, func(cfg *transport.Config) {
		cfg.ComputerRoutes = func() []computerroute.Route { return routes.Load().([]computerroute.Route) }
	})
	backend.srv.SetAuxiliaryHosts([]string{name})
	source := namedPreviewSource{backend.srv.PreviewLANSource(func() string { return ip }), name}
	ln, err := source.ListenPreview(0)
	if err != nil {
		t.Fatal(err)
	}
	aux, err := backend.srv.ServeAuxiliary(ln, func(err error) { t.Errorf("alternate listener: %v", err) })
	if err != nil {
		closeChecked(t, "alternate socket", ln)
		t.Fatal(err)
	}
	t.Cleanup(func() { closeChecked(t, "alternate listener", aux) })
	endpoint := "https://" + net.JoinHostPort(name, strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	alternate := computerroute.Route{Endpoint: endpoint, CertFingerprint: backend.fingerprint}
	routes.Store([]computerroute.Route{alternate})
	installPeerPreviews(t, a, browser, endpoint, source)

	ctx, cancel := context.WithTimeout(t.Context(), testutil.WaitBudget(t))
	defer cancel()
	invite, link := backend.mintLink(t, string(identity.PairingAccessFull))
	var down atomic.Value
	dial := func(ctx context.Context, network, target string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(target)
		if err != nil {
			return nil, err
		}
		if host == down.Load() {
			return nil, errors.New("network unreachable")
		}
		switch host {
		case name:
			target = net.JoinHostPort(ip, port)
		case "127.0.0.1":
		default:
			return nil, errors.New("unexpected destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	client, pairing, err := pairTestDevice(t, t.TempDir(), link, "viewer", "linux", deviceclient.WithDialContext(dial))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Retire()
	if err := a.ConfirmDevicePairing(ctx, invite.LinkID); err != nil {
		t.Fatal(err)
	}
	if err := client.AwaitActivation(ctx); err != nil {
		t.Fatal(err)
	}
	ws, err := client.WebSocketURL()
	if err != nil {
		t.Fatal(err)
	}
	carrier, err := backendproxy.New(backendproxy.Config{WSURL: ws, Paired: client})
	if err != nil {
		t.Fatal(err)
	}
	manifest := func() {
		t.Helper()
		if status, _, err := carrier.FetchBootstrap(ctx); err != nil || status != http.StatusOK {
			t.Fatalf("bootstrap: %d, %v", status, err)
		}
	}
	manifest()
	if !slices.Contains(client.Session().Routes, alternate) {
		t.Fatal("bootstrap did not publish the alternate route")
	}
	// Only this viewer loses the path. Both listeners stay available. A failed
	// request surfaces once, never replayed automatically on the new route.
	lose := func(host, want string) {
		t.Helper()
		down.Store(host)
		(&http.Client{Transport: client.RoundTripper()}).CloseIdleConnections()
		if _, _, err := carrier.FetchBootstrap(ctx); err == nil {
			t.Fatalf("lost route %s still answered", host)
		}
		manifest()
		if got := client.Session(); got.LastEndpoint != want || got.SessionID != pairing.SessionID {
			t.Fatalf("expected the original session on %s, got route %s", want, got.LastEndpoint)
		}
	}
	original := client.Endpoint()
	lose("127.0.0.1", endpoint)
	checkPairedSession(t, ctx, client, endpoint, name)
	lose(name, original)
}
