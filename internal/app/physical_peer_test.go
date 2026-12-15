//go:build !noremote

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/netisolate"
	"agent-overflow/internal/pairbootstrap"
	"agent-overflow/internal/previewapp"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
	"github.com/coder/websocket"
)

func physicalPairAllowed(local, peer netip.Addr, addrs []net.Addr) bool {
	if !local.Is4() || !local.IsPrivate() || !peer.Is4() || !peer.IsPrivate() || local == peer {
		return false
	}
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil || prefix.Addr() != local || prefix.Bits() == 0 || !prefix.Contains(peer) {
			continue
		}
		network := prefix.Masked().Addr()
		return peer != network && prefix.Contains(peer.Next())
	}
	return false
}

// Filter before any TLS or HTTP exchange, on the app and every preview.
type physicalSource struct {
	*transport.PreviewLANSource
	peer netip.Addr
}

func (s physicalSource) ListenPreview(port int) (net.Listener, error) {
	l, err := s.PreviewLANSource.ListenPreview(port)
	if err != nil {
		return nil, err
	}
	return physicalListener{l, s.peer}, nil
}

type physicalListener struct {
	net.Listener
	peer netip.Addr
}

func (l physicalListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if addr, ok := c.RemoteAddr().(*net.TCPAddr); ok && addr.AddrPort().Addr().Unmap() == l.peer {
			return c, nil
		}
		if err := c.Close(); err != nil {
			log.Printf("close rejected peer: %v", err)
		}
	}
}

type physicalHost struct {
	app             *App
	address, window string
}

func servePhysicalPeer(t *testing.T, local, peer netip.Addr) physicalHost {
	t.Helper()
	a, browser := newBrowserTestApp(t)
	if err := a.initIdentity("physical-test"); err != nil {
		t.Fatal(err)
	}
	backend := servePairedApp(t, a, func(cfg *transport.Config) {
		cfg.Token = entityid.New()
		cfg.Dispatcher = transport.NewDispatcher()
		_, err := cfg.Dispatcher.Register(a, transport.RegisterOptions{Package: "main", TypeName: "App", AllowList: map[string]bool{
			"ThreadToolQuery":       true,
			"GetBrowserPreview":     true,
			"MintBrowserPreviewURL": true,
		}})
		if err != nil {
			t.Fatal(err)
		}
	})
	backend.srv.SetAuxiliaryHosts([]string{local.String()})
	source := physicalSource{backend.srv.PreviewLANSource(local.String), peer}
	ln, err := source.ListenPreview(0)
	if err != nil {
		t.Fatal(err)
	}
	aux, err := backend.srv.ServeAuxiliary(ln, func(err error) { t.Errorf("peer listener: %v", err) })
	if err != nil {
		closeChecked(t, "peer socket", ln)
		t.Fatal(err)
	}
	t.Cleanup(func() { closeChecked(t, "peer listener", aux) })
	address := ln.Addr().String()
	installPeerPreviews(t, a, browser, address, source)

	book := pairbootstrap.NewBook(a.cancelComputerPairingLink, time.Second)
	a.computerPairing.book = book
	t.Cleanup(func() {
		if err := book.Stop(); err != nil {
			t.Error(err)
		}
	})
	window, err := book.Open(func(string) (pairbootstrap.Invitation, error) {
		invite, err := a.mintDevicePairingOn("desktop", "full", identity.PairingPurposeStandard, true, func() (string, string, string, error) {
			return "https://" + address + "/", "https://" + address, backend.fingerprint, nil
		})
		return pairbootstrap.Invitation{LinkID: invite.LinkID, URL: invite.URL}, err
	}, admitTestWindow(a))
	if err != nil {
		t.Fatal(err)
	}
	return physicalHost{a, address, window.WindowID}
}

func (h physicalHost) confirm(t *testing.T, code string) {
	t.Helper()
	view, err := h.app.ComputerPairingStatus(h.window)
	if err != nil {
		t.Fatal(err)
	}
	if view.State != "ready" || code == "" || view.VerificationNumber != code {
		t.Fatal("pairing comparison failed")
	}
	if err := h.app.ConfirmDevicePairing(t.Context(), view.LinkID); err != nil {
		t.Fatal(err)
	}
	if err := h.app.CloseComputerPairing(h.window); err != nil {
		t.Fatal(err)
	}
}

func installPeerPreviews(t *testing.T, a *App, browser *appbrowser.Manager, seed string, source transport.PreviewListenerSource) {
	t.Helper()
	deps := a.previewDeps()
	deps.Sources = func(*transport.Server) []transport.PreviewListenerSource {
		return []transport.PreviewListenerSource{source}
	}
	a.previewOnce.Do(func() { a.preview = previewapp.New(deps) })
	t.Cleanup(func() { closeChecked(t, "previews", a.preview) })
	seedPhysicalPreviews(t, a, browser, seed)
}

func seedPhysicalPreviews(t *testing.T, a *App, m *appbrowser.Manager, seed string) {
	t.Helper()
	thread, file := browserTestThread(t, a, entityid.CopiedThread(seed+"/file"))
	folder := filepath.Join(thread.WorkspacePath, ".evidence")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "index.html")
	if err := os.WriteFile(path, []byte("<script src='app.js'></script>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "app.js"), []byte("document.title='ready'"), 0600); err != nil {
		t.Fatal(err)
	}
	page, err := m.OpenFile(t.Context(), file, path, appbrowser.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	visible := true
	if _, err = m.Visibility(t.Context(), file, &visible, appbrowser.PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.URL.Path != "/updates" && r.Header.Get("Cookie") != "") || r.Header.Get("Authorization") != "" {
			http.Error(w, "credential forwarded", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/updates" {
			http.SetCookie(w, &http.Cookie{Name: "devsession", Value: "private", Path: "/"})
			http.ServeFileFS(w, r, os.DirFS(folder), "app.js")
			return
		}
		if r.Header.Get("Cookie") != "devsession=private" {
			http.Error(w, "missing dev session or leaked credential", http.StatusForbidden)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		if err := ws.Write(r.Context(), websocket.MessageText, []byte("reload")); err != nil {
			t.Error(err)
		}
		// The client starts the close and its Close returns only after this
		// reply crosses both gateways, before the test cuts them. A close
		// started here could be answered from the client's buffer while the
		// client's own frame was still in the viewer gateway's socket.
		if _, _, err := ws.Read(r.Context()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Errorf("dev server close: %v", err)
		}
	}))
	t.Cleanup(dev.Close)
	// Another test can own the same port on the other loopback family.
	addr := dev.Listener.Addr().(*net.TCPAddr).AddrPort()
	a.preview.Gateway().SetPorts([]transport.PreviewTarget{{Port: int(addr.Port()), Addr: addr.Addr().Unmap(), Scheme: "http"}})
	_, server := browserTestThread(t, a, entityid.CopiedThread(seed+"/server"))
	page, err = m.Open(t.Context(), server, dev.URL+"/app.js", appbrowser.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Visibility(t.Context(), server, &visible, appbrowser.PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
}

func checkPhysicalPeer(t *testing.T, local netip.Addr, address string, compare func(string)) {
	t.Helper()
	dest, err := netip.ParseAddrPort(address)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "https://" + address
	dialer := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(local, 0)), Timeout: 5 * time.Second}
	dial := func(ctx context.Context, network, target string) (net.Conn, error) {
		to, err := netip.ParseAddrPort(target)
		if err != nil || to.Addr() != dest.Addr() {
			return nil, errors.New("unexpected peer")
		}
		return dialer.DialContext(ctx, network, target)
	}
	fixture := testPairing(t)
	fixture.dial = dial
	invite, code, err := fixture.nearby(endpoint, "Physical viewer", runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	link, err := deviceclient.DecodeLink(invite.URL)
	if err != nil {
		t.Fatal(err)
	}
	if link.Endpoint != endpoint || link.CertFingerprint == "" {
		t.Fatal("invitation does not match the selected peer")
	}
	client, _, err := pairTestDevice(t, t.TempDir(), link, "Physical viewer", runtime.GOOS, deviceclient.WithDialContext(dial))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Retire()
	compare(code)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := client.AwaitActivation(ctx); err != nil {
		t.Fatal(err)
	}
	checkPairedSession(t, ctx, client, address, dest.Addr().String())
}

func checkPairedSession(t *testing.T, ctx context.Context, client *deviceclient.Client, seed, previewHost string) {
	t.Helper()
	ticket, err := client.Ticket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.DialURL(ticket)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(ctx, raw, &websocket.DialOptions{HTTPClient: &http.Client{Transport: client.RoundTripper()}})
	if err != nil {
		var failure *url.Error
		if errors.As(err, &failure) {
			err = failure.Err
		}
		t.Fatalf("paired socket failed: %v", err)
	}
	rpc := rpcclient.New(conn)
	defer rpc.Close()
	var reply ThreadPeerReply
	call := ThreadPeerCall{Source: threadtools.Caller{ThreadID: entityid.CopiedThread(seed + "/caller")}, Tool: "thread_options", Args: json.RawMessage(`{"what":"projects"}`)}
	if err := rpc.Call(ctx, "ThreadToolQuery", &reply, call); err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Projects []json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(reply.Result, &catalog); err != nil || len(catalog.Projects) == 0 {
		t.Fatalf("missing project catalog: %v", err)
	}
	t.Log("paired TLS and transferred-thread callback passed")
	for _, kind := range []string{"file", "server"} {
		id := entityid.CopiedThread(seed + "/" + kind)
		var offer appbrowser.PreviewOffer
		if err := rpc.Call(ctx, "GetBrowserPreview", &offer, id); err != nil {
			t.Fatal(err)
		}
		if offer.Kind != kind || offer.ID == "" {
			t.Fatal("missing preview", kind)
		}
		var raw string
		if err := rpc.Call(ctx, "MintBrowserPreviewURL", &raw, id, offer.ID); err != nil {
			t.Fatal(err)
		}
		checkPhysicalPage(t, ctx, client, previewHost, raw, kind)
		t.Log(kind, "preview passed")
	}
}

func checkPhysicalPage(t *testing.T, ctx context.Context, client *deviceclient.Client, host, raw, kind string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() != host || u.Query().Get("ao_preview") == "" {
		t.Fatal("unexpected preview target")
	}
	pinned, err := client.PreviewTransport(u)
	if err != nil {
		t.Fatal(err)
	}
	local, closePreview, err := transport.OpenViewerPreview(ctx, u, pinned, func() bool { return !client.Retired() })
	if err != nil {
		t.Fatal(err)
	}
	defer closePreview()
	if local.Scheme != "http" || local.Hostname() != "127.0.0.1" || local.Query().Get("ao_preview") == u.Query().Get("ao_preview") {
		t.Fatal("viewer did not receive its own loopback grant")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	hc := http.Client{Jar: jar, Timeout: 10 * time.Second, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) != 1 || next.URL.Scheme != local.Scheme || next.URL.Host != local.Host || next.URL.Query().Has("ao_preview") {
			return errors.New("unexpected redirect")
		}
		return nil
	}}
	get := func(target string) string {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			t.Fatal("invalid preview request")
		}
		res, err := hc.Do(req)
		if err != nil {
			var failure *url.Error
			if errors.As(err, &failure) {
				t.Fatalf("pinned preview request failed: %v", failure.Err)
			}
			t.Fatal("pinned preview request failed")
		}
		defer closeChecked(t, "page", res.Body)
		b, err := io.ReadAll(io.LimitReader(res.Body, 4096))
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("preview response %d: %v", res.StatusCode, err)
		}
		return string(b)
	}
	body := get(local.String())
	if kind == "file" {
		if body != "<script src='app.js'></script>" {
			t.Fatal("unexpected report")
		}
		body = get(local.ResolveReference(&url.URL{Path: "app.js"}).String())
	}
	if body != "document.title='ready'" {
		t.Fatal("preview script failed")
	}
	if kind == "server" {
		ws, _, err := websocket.Dial(ctx, "ws://"+local.Host+"/updates", &websocket.DialOptions{HTTPClient: &hc, HTTPHeader: http.Header{"Origin": {"http://" + local.Host}}})
		if err != nil {
			t.Fatal(err)
		}
		_, update, err := ws.Read(ctx)
		if err != nil || string(update) != "reload" {
			t.Errorf("dev server update %q: %v", update, err)
		}
		if err := ws.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Error(err)
		}
		t.Log("dev server WebSocket passed")
	}
}

func TestPhysicalPeerAddresses(t *testing.T) {
	lan := []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 7, 2), Mask: net.CIDRMask(24, 32)}}
	local := netip.MustParseAddr("192.168.7.2")
	if !physicalPairAllowed(local, local.Next(), lan) || physicalPairAllowed(local.Next(), local, lan) {
		t.Fatal("only the configured interface can be the local endpoint")
	}
	for _, other := range []string{"192.168.7.2", "192.168.7.0", "192.168.7.255", "192.168.8.4", "127.0.0.1", "::1", "0.0.0.0", "203.0.113.1"} {
		if physicalPairAllowed(local, netip.MustParseAddr(other), lan) {
			t.Errorf("accepted %s", other)
		}
	}
}

// Exercise both roles without permitting a host-network connection.
func TestPhysicalPeerProtocol(t *testing.T) {
	if !netisolate.Contained() {
		t.Skip("needs isolated LAN")
	}
	ip := netip.MustParseAddr("10.203.0.2")
	host := servePhysicalPeer(t, ip, ip)
	// A different source must be disconnected before even receiving a TLS handshake.
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, Timeout: 2 * time.Second}
	c, err := d.Dial("tcp4", host.address)
	if err != nil {
		t.Fatal(err)
	}
	defer closeChecked(t, "unauthorized socket", c)
	if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("unexpected peer was not immediately disconnected: %v", err)
	}
	checkPhysicalPeer(t, ip, host.address, func(code string) { host.confirm(t, code) })
}
