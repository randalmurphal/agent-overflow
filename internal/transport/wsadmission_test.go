package transport

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agent-overflow/internal/loopback"
	"agent-overflow/internal/servercert"
)

// The /ws admission matrix (docs/specs/remote-access.md §4, "Local
// clients"): the launch credential alone admits an upgrade only from
// this machine, and a peer that is not on it must NAME a live durable
// session.
//
// HOW A NON-LOOPBACK PEER IS PRODUCED here. The predicate under test is
// loopback.PeerAddress over the kernel-reported r.RemoteAddr, and a test
// process cannot make the kernel report a LAN address for a connection
// it makes to itself. So the fixture serves the SAME *http.Server the
// production boot builds over a second listener whose accepted
// connections report a non-loopback peer — net/http copies exactly that
// string into Request.RemoteAddr, so handleWS reads the input a real LAN
// browser produces. Everything past that point is the real path: the
// real mux, the real Origin check, the real credential, the real
// handshake.

// remotePeerAddr is the peer every connection on the fixture's second
// listener reports. TEST-NET-1 (RFC 5737), which is documentation-only
// and can never be a real peer of anything.
const remotePeerAddr = "192.0.2.7:52001"

type lanAddr struct{}

func (lanAddr) Network() string { return "tcp" }
func (lanAddr) String() string  { return remotePeerAddr }

type remotePeerConn struct{ net.Conn }

func (c remotePeerConn) RemoteAddr() net.Addr { return lanAddr{} }

type remotePeerListener struct{ net.Listener }

func (l remotePeerListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return remotePeerConn{conn}, nil
}

// admissionFixture is one server reachable three ways: its own listener,
// whose peers really are loopback, a second listener carrying the same
// handler whose peers read as a LAN address, and — for a case that
// configured a certificate — that same off-host leg with TLS terminated
// on it by the production wrapper.
type admissionFixture struct {
	srv      *Server
	loopback string
	remote   string
	// remoteTLS is empty unless the case configured a certificate. It is
	// where a paired Go-native client actually arrives: a peer that is not
	// on this machine, over TLS it pinned from the pairing payload.
	remoteTLS string
}

// admissionSessionCredential is the one credential the fixture's session
// hook recognises, and admissionSessionID is what it resolves to.
const (
	admissionSessionCredential = "session-credential-under-test"
	admissionSessionID         = "sess-admission"
)

func newAdmissionFixture(t *testing.T) *admissionFixture {
	return newAdmissionFixtureWith(t, nil)
}

// newAdmissionFixtureWith lets a case drop one of the session hooks
// before Start, which is the only safe moment: every hook is read live
// off Config by the request goroutines.
func newAdmissionFixtureWith(t *testing.T, mutate func(*Config)) *admissionFixture {
	t.Helper()
	d := NewDispatcher()
	if _, err := d.Register(&integrationStub{}, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	cfg := Config{
		Dispatcher: d,
		EventBus:   NewEventBus(8),
		Token:      "admission-token",
		// The production shape: a request presenting no session
		// credential proceeds naming none, and one presenting the known
		// credential names its session.
		Sessions: &testSessionAuthority{resolve: func(r *http.Request) (string, bool) {
			creds := SessionCredentials(r)
			if len(creds) == 0 {
				return "", true
			}
			for _, cred := range creds {
				if cred == admissionSessionCredential {
					return admissionSessionID, true
				}
			}
			return "", false
		},
			live: func(id string) bool { return id == admissionSessionID },
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the remote-peer leg: %v", err)
	}
	// Built after Start, because BaseContext reads the root context Start
	// installs. Same handler, same credential, same ticket book — only
	// the reported peer differs.
	httpSrv := srv.buildHTTPServer()
	go func() { _ = httpSrv.Serve(remotePeerListener{listener}) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	fixture := &admissionFixture{srv: srv, loopback: srv.Addr(), remote: listener.Addr().String()}

	// The TLS leg, when the case asked for a certificate. It goes through
	// sniffTLS rather than tls.NewListener so the first byte is classified
	// exactly as the bound listener classifies it — a paired client and a
	// cleartext browser reach one address in production, and a fixture
	// that assumed TLS would not exercise that.
	if tlsConfig := serverTLSConfig(cfg.Certificates); tlsConfig != nil {
		secure, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen for the remote TLS leg: %v", err)
		}
		go func() { _ = httpSrv.Serve(sniffTLS(remotePeerListener{secure}, tlsConfig, 5*time.Second)) }()
		fixture.remoteTLS = secure.Addr().String()
	}
	return fixture
}

// dial performs one upgrade and reports the refusal status, or 101 when
// the socket opened. A refusal is a status rather than an error string
// because the whole point of the shape is that every refusal looks the
// same on the wire.
func (f *admissionFixture) dial(t *testing.T, addr, query string, header http.Header) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws://" + addr + "/ws"
	if query != "" {
		url += "?" + query
	}
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		t.Fatalf("dial %s: %v (no HTTP response to read a status from)", url, err)
	}
	return resp.StatusCode
}

// dialSecure is dial over the off-host leg's TLS half, pinning the
// server's certificate the way a Go-native paired client does.
func (f *admissionFixture) dialSecure(t *testing.T, material servercert.Material, query string, header http.Header) int {
	t.Helper()
	if f.remoteTLS == "" {
		t.Fatal("this fixture has no TLS leg: configure a certificate")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "wss://" + f.remoteTLS + "/ws"
	if query != "" {
		url += "?" + query
	}
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: header,
		HTTPClient: pinnedClient(material),
	})
	if err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		t.Fatalf("dial %s: %v (no HTTP response to read a status from)", url, err)
	}
	return resp.StatusCode
}

func sessionHeader() http.Header {
	return http.Header{SessionCredentialHeader: []string{admissionSessionCredential}}
}

// TestUpgradeAdmitsAPairedDeviceOffHostOverPinnedTLS composes the two
// halves the two waves each built one of: the peer is not on this
// machine, the connection is the TLS half of the one port, and what it
// presents is a session rather than the launch credential. That is the
// whole of how `agent-overflow --connect` attaches across hosts, and the
// point of asserting it here is that terminating TLS changes NOTHING
// about admission — the launch credential alone is refused on the secure
// leg exactly as it is on the cleartext one.
//
// It lives in this package because producing a non-loopback peer needs
// the second listener above, which is unexported by construction.
func TestUpgradeAdmitsAPairedDeviceOffHostOverPinnedTLS(t *testing.T) {
	material, err := servercert.Load(t.TempDir())
	if err != nil {
		t.Fatalf("mint a certificate: %v", err)
	}
	source := NewCertificateSource()
	source.SetSelfSigned(&material.Certificate)
	f := newAdmissionFixtureWith(t, func(cfg *Config) { cfg.Certificates = source })

	ticket, err := f.srv.wsTickets.mint(admissionSessionID)
	if err != nil {
		t.Fatalf("mint ws ticket: %v", err)
	}
	cases := []struct {
		name   string
		query  string
		header http.Header
		want   int
	}{{
		// The Go-native client's own path: it holds no launch credential
		// and never will, so the ticket is the whole of its admission.
		name:  "a spent ticket alone",
		query: WSTicketParam + "=" + ticket,
		want:  http.StatusSwitchingProtocols,
	}, {
		name:   "a session credential alongside the launch credential",
		query:  "token=admission-token",
		header: sessionHeader(),
		want:   http.StatusSwitchingProtocols,
	}, {
		name:  "the launch credential alone",
		query: "token=admission-token",
		want:  http.StatusNotFound,
	}, {
		name: "nothing at all",
		want: http.StatusNotFound,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.dialSecure(t, material, tc.query, tc.header); got != tc.want {
				t.Fatalf("upgrade status over TLS = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestUpgradeAdmitsTheLaunchCredentialOnlyFromThisMachine(t *testing.T) {
	f := newAdmissionFixture(t)

	cases := []struct {
		name   string
		addr   string
		query  string
		header http.Header
		want   int
	}{{
		// Every one of this host's own processes: the embedded webview's
		// page cookie, ao-harness, the e2e rig, the WSL launcher's
		// notification socket before it has a credential to forward.
		name:  "loopback peer, launch credential, no session",
		addr:  f.loopback,
		query: "token=admission-token",
		want:  http.StatusSwitchingProtocols,
	}, {
		name:   "loopback peer naming a session",
		addr:   f.loopback,
		query:  "token=admission-token",
		header: sessionHeader(),
		want:   http.StatusSwitchingProtocols,
	}, {
		// The paired device, and the same shape a relay forwarding the
		// local channel's credential arrives in.
		name:   "non-loopback peer naming a session",
		addr:   f.remote,
		query:  "token=admission-token",
		header: sessionHeader(),
		want:   http.StatusSwitchingProtocols,
	}, {
		// The change this test exists for: a LAN browser holding the
		// page cookie the share URL planted, and nothing else.
		name:  "non-loopback peer with the launch credential alone",
		addr:  f.remote,
		query: "token=admission-token",
		want:  http.StatusNotFound,
	}, {
		name: "non-loopback peer presenting nothing",
		addr: f.remote,
		want: http.StatusNotFound,
	}, {
		// Not a new refusal — the credential gate already answered this
		// one — but it must stay indistinguishable from the rule above.
		name:  "non-loopback peer with a session credential the hook refuses",
		addr:  f.remote,
		query: "token=admission-token",
		header: http.Header{
			SessionCredentialHeader: []string{"a credential this backend never issued"},
		},
		want: http.StatusNotFound,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.dial(t, tc.addr, tc.query, tc.header); got != tc.want {
				t.Fatalf("upgrade status = %d, want %d", got, tc.want)
			}
		})
	}
}

// A ticket is how a paired browser names its session: it cannot set a
// header on a WebSocket handshake, and after a backend restart it holds
// no page credential either. So the ticket arm has to admit a
// non-loopback peer carrying NO launch credential at all, or the one
// client this wave exists to serve could never connect.
func TestUpgradeAdmitsANonLoopbackPeerOnATicketAlone(t *testing.T) {
	f := newAdmissionFixture(t)

	ticket, err := f.srv.wsTickets.mint(admissionSessionID)
	if err != nil {
		t.Fatalf("mint ws ticket: %v", err)
	}
	if got := f.dial(t, f.remote, WSTicketParam+"="+ticket, nil); got != http.StatusSwitchingProtocols {
		t.Fatalf("ticketed upgrade status = %d, want %d", got, http.StatusSwitchingProtocols)
	}
}

// admissionLocalSessionID is a session whose BINDING CLASS is
// loopback-only: the posture the backend mints for its own page.
const admissionLocalSessionID = "sess-admission-local"

// The ticket arm is the one presentation path that never reaches
// SessionForRequest, so the binding-class comparison every other path
// gets for free has to be asked for here. A ticket is minted by a request
// that presented the credential and spent by whoever holds the URL, and
// the mint says nothing about where it will be spent. Without the second
// question, the backend's own loopback-only session would open a socket
// for a peer that is not on this machine.
func TestUpgradeRefusesALoopbackOnlySessionsTicketOffHost(t *testing.T) {
	f := newAdmissionFixtureWith(t, func(cfg *Config) {
		sessionAuthorityForTest(cfg).live = func(id string) bool {
			return id == admissionSessionID || id == admissionLocalSessionID
		}
		// The app-side rule, in the shape internal/app satisfies it:
		// loopback-only is the one class with a listener restriction.
		sessionAuthorityForTest(cfg).admits = func(id, remoteAddr string) bool {
			if id != admissionLocalSessionID {
				return true
			}
			return loopback.PeerAddress(remoteAddr)
		}
	})

	offHost, err := f.srv.wsTickets.mint(admissionLocalSessionID)
	if err != nil {
		t.Fatalf("mint ws ticket: %v", err)
	}
	if got := f.dial(t, f.remote, WSTicketParam+"="+offHost, nil); got != http.StatusNotFound {
		t.Fatalf("off-host ticketed upgrade status = %d, want %d", got, http.StatusNotFound)
	}

	// The same session on the listener its class DOES reach, so the
	// refusal above is the binding class rather than the ticket book.
	onHost, err := f.srv.wsTickets.mint(admissionLocalSessionID)
	if err != nil {
		t.Fatalf("mint ws ticket: %v", err)
	}
	if got := f.dial(t, f.loopback, WSTicketParam+"="+onHost, nil); got != http.StatusSwitchingProtocols {
		t.Fatalf("loopback ticketed upgrade status = %d, want %d", got, http.StatusSwitchingProtocols)
	}
}

// TestBootstrapPlantsTheLocalChannelForLoopbackPeersOnly is the PLANTING
// half of the binding-class rule (docs/specs/remote-access.md §2).
//
// The credential Config.PageSessionCredential hands out is the backend's
// own `loopback-only` session, and the presentation side refuses one from
// an off-host peer (internal/app bindingAdmitsPeer). Planting it there
// anyway would hand a page a credential that stops working the moment it
// is used, so the two ends state one rule.
//
// The share URL still LOADS: the person holding it has to reach the SPA's
// pairing prompt, so the page cookie is planted exactly as before. What
// the off-host exchange no longer carries is the local channel.
func TestBootstrapPlantsTheLocalChannelForLoopbackPeersOnly(t *testing.T) {
	const credential = "ao1.local-channel-credential"
	f := newAdmissionFixtureWith(t, func(cfg *Config) {
		cfg.PageSessionCredential = func() string { return credential }
	})
	f.srv.MarkReady()

	for _, tc := range []struct {
		name        string
		addr        string
		wantSession bool
	}{
		{name: "loopback peer", addr: f.loopback, wantSession: true},
		{name: "off-host peer", addr: f.remote, wantSession: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A page ticket, because that is what a share URL carries and
			// what makes the exchange plant the page cookie at all.
			ticket, err := f.srv.MintPageTicket()
			if err != nil {
				t.Fatalf("mint page ticket: %v", err)
			}
			resp, err := http.Get("http://" + tc.addr + "/bootstrap.json?" + PageTicketParam + "=" + ticket)
			if err != nil {
				t.Fatalf("bootstrap request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("bootstrap status = %d, want 200 — the share URL must keep loading the page", resp.StatusCode)
			}

			page, session := false, false
			for _, cookie := range resp.Cookies() {
				switch {
				case strings.HasPrefix(cookie.Name, sessionCookiePrefix):
					session = true
					if cookie.Value != credential {
						t.Fatalf("session cookie value = %q", cookie.Value)
					}
				case strings.HasPrefix(cookie.Name, pageCookiePrefix):
					page = true
				}
			}
			if !page {
				t.Error("the exchange planted no page cookie; the pairing prompt could not load")
			}
			if session != tc.wantSession {
				t.Errorf("session cookie planted = %t, want %t", session, tc.wantSession)
			}
		})
	}
}

// The rule is about the peer, not about the hook being wired: a server
// that cannot resolve a session at all cannot admit a session-naming
// connection either, so off-host peers are refused rather than admitted
// unattributable.
func TestUpgradeRefusesEveryNonLoopbackPeerWithNoSessionResolver(t *testing.T) {
	f := newAdmissionFixtureWith(t, func(cfg *Config) { sessionAuthorityForTest(cfg).resolve = nil })

	if got := f.dial(t, f.remote, "token=admission-token", sessionHeader()); got != http.StatusNotFound {
		t.Fatalf("upgrade status = %d, want %d", got, http.StatusNotFound)
	}
	// The host's own processes are unaffected by the hook being absent,
	// which is what keeps a boot whose session core failed usable from
	// the desktop.
	if got := f.dial(t, f.loopback, "token=admission-token", nil); got != http.StatusSwitchingProtocols {
		t.Fatalf("loopback upgrade status = %d, want %d", got, http.StatusSwitchingProtocols)
	}
}
