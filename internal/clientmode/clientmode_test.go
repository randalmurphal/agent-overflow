package clientmode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"agent-overflow/internal/pagehost"
	"agent-overflow/internal/relaysession"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/transport"

	"github.com/coder/websocket"
)

// closeBody closes a response body, reporting a failure to the test.
func closeBody(t *testing.T, body io.Closer) {
	t.Helper()
	if err := body.Close(); err != nil {
		t.Errorf("close response body: %v", err)
	}
}

// closeConnNow drops a WebSocket. One its peer already closed answers
// net.ErrClosed, which is not a failure.
func closeConnNow(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Errorf("close websocket: %v", err)
	}
}

// splitAddrForTest mirrors net.SplitHostPort's behaviour but returns a
// typed error so the test surface stays small. Used to extract the
// resolved port from a Server.Addr() string for the Host-header test
// cases that need a concrete port to spell out the loopback target.
func splitAddrForTest(addr string) (string, string, error) {
	host, port, err := net.SplitHostPort(addr)
	return host, port, err
}

// fakeAssets returns a tiny fstest.MapFS with the SPA shell shape the
// production frontend/dist emits: index.html plus an /assets/ child.
func fakeAssets() fstest.MapFS {
	return fstest.MapFS{
		"index.html": &fstest.MapFile{
			Data: []byte(`<!doctype html>
<html>
  <head>
    <meta charset="UTF-8" />
    <title>Agent Overflow</title>
    <script type="module" src="/assets/index-abc.js"></script>
  </head>
  <body><div id="app"></div></body>
</html>`),
		},
		"assets/index-abc.js": &fstest.MapFile{
			Data: []byte("// fake spa entry"),
		},
		// The bundle's root-level files. boot-theme.js is the
		// first-paint theme stamp, which must load before the deferred
		// module or the frame it exists to paint is already gone;
		// favicon.svg is what index.html's <link rel="icon"> names.
		// Both live beside assets/ in dist rather than inside it.
		"boot-theme.js": &fstest.MapFile{
			Data: []byte("/* fake boot theme */"),
		},
		"favicon.svg": &fstest.MapFile{
			Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`),
		},
	}
}

// TestParseConnectURL_Rejects covers each --connect URL the parse refuses.
// want, when set, is the fix the error has to point at.
func TestParseConnectURL_Rejects(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"http", "http://example.com:8080/?token=abc", "ws:// or wss://"},
		// https:// is the obvious near-miss for wss://.
		{"https", "https://example.com:8080/?token=abc", ""},
		{"no token", "ws://example.com:8080/", "token"},
		{"no host", "ws:///?token=abc", ""},
		// Userinfo is not part of the auth model: accepting it would let an
		// operator paste ws://user:pass@host?token=t and fail later when the
		// server only honors ?token=.
		{"userinfo", "ws://user:pass@host:9999/?token=tkn", "userinfo"},
		{"user-only userinfo", "ws://user@host:9999/?token=tkn", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConnectURL(tc.raw)
			if err == nil {
				t.Fatalf("ParseConnectURL(%q) accepted it, want error", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestParseConnectURL_StripsTokenFromWSURL(t *testing.T) {
	cfg, err := ParseConnectURL("ws://host:9999/?token=secret-value&other=keep")
	if err != nil {
		t.Fatalf("ParseConnectURL: %v", err)
	}
	if cfg.Token != "secret-value" {
		t.Fatalf("Token = %q, want %q", cfg.Token, "secret-value")
	}
	// The wsClient appends ?token= on its own — leaving the token in
	// the bootstrap URL would double-encode it, so the parse step must
	// strip it. The other params survive.
	if strings.Contains(cfg.WSURL, "secret-value") {
		t.Fatalf("WSURL still contains token: %q", cfg.WSURL)
	}
	if !strings.Contains(cfg.WSURL, "other=keep") {
		t.Fatalf("WSURL dropped other params: %q", cfg.WSURL)
	}
}

func TestParseConnectURL_AcceptsWSS(t *testing.T) {
	cfg, err := ParseConnectURL("wss://remote.example.com/agent?token=abc")
	if err != nil {
		t.Fatalf("ParseConnectURL(wss): %v", err)
	}
	if !strings.HasPrefix(cfg.WSURL, "wss://") {
		t.Fatalf("WSURL = %q, want wss://", cfg.WSURL)
	}
	if cfg.Token != "abc" {
		t.Fatalf("Token = %q, want %q", cfg.Token, "abc")
	}
}

// serveStub boots a stub with the given config, filling in the fake
// assets and registering cleanup.
func serveStub(t *testing.T, cfg Config) *Server {
	t.Helper()
	cfg.Assets = fakeAssets()
	srv, err := Serve(cfg)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

// stubBootstrapURL builds the manifest URL a freshly loaded page fetches:
// the stub's own origin, carrying the page ticket the host window
// injected into that page.
func stubBootstrapURL(t *testing.T, srv *Server) string {
	t.Helper()
	parsed, err := url.Parse(srv.AppURL())
	if err != nil {
		t.Fatalf("parse app url: %v", err)
	}
	ticket, err := srv.MintPageTicket()
	if err != nil {
		t.Fatalf("mint page ticket: %v", err)
	}
	return fmt.Sprintf("http://%s/bootstrap.json?%s=%s", parsed.Host, transport.PageTicketParam, url.QueryEscape(ticket))
}

// TestServe_ServesTheShellVerbatim is the structural half of this
// change: the stub inserts nothing into the page. No injected manifest
// means no credential in the document, and no escaping question about
// what a markup-shaped token does to an inline script tag — the class
// is gone rather than defended, which the markup-shaped token below
// exercises.
func TestServe_ServesTheShellVerbatim(t *testing.T) {
	srv := serveStub(t, Config{
		WSURL: "ws://upstream:1234/",
		Token: "tok</" + "script><" + "script>marker()</" + "script>",
	})

	resp, err := http.Get(srv.AppURL())
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	// A deploy must never be shadowed by a cached shell.
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("index Cache-Control %q must include no-store", got)
	}
	// The stub serves the same bundle the transport does, so it ships the
	// same policy (see TestStubShipsTheProductionPolicy).
	if got := resp.Header.Get("Content-Security-Policy"); got != string(transport.CSPProduction) {
		t.Errorf("index Content-Security-Policy = %q, want the production policy", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("index X-Content-Type-Options = %q, want nosniff", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	want := fakeAssets()["index.html"].Data
	if string(body) != string(want) {
		t.Fatalf("the shell was modified in flight.\ngot:  %s\nwant: %s", body, want)
	}
	if strings.Contains(string(body), "marker()") {
		t.Fatal("the upstream token reached the document")
	}
}

// TestServe_AppURLCarriesNoCredential pins what rides the page URL and
// what does not. The stub's page is only ever loaded by the window the
// same process owns, so its ticket is injected (MintPageTicket) and the
// URL carries three markers and nothing else: the host marker the SPA
// waits on, the run mode it reads synchronously at module load, and the
// durable client identity.
func TestServe_AppURLCarriesNoCredential(t *testing.T) {
	srv := serveStub(t, Config{
		WSURL:    "ws://upstream:1234/",
		Token:    "tok-abc",
		ClientID: "11111111-2222-3333-4444-555555555555",
	})

	parsed, err := url.Parse(srv.AppURL())
	if err != nil {
		t.Fatalf("parse app url: %v", err)
	}
	q := parsed.Query()
	if q.Get(pagehost.Param) != pagehost.Webview {
		t.Errorf("host = %q, want %q", q.Get(pagehost.Param), pagehost.Webview)
	}
	if q.Get("mode") != "client" {
		t.Errorf("mode = %q, want client", q.Get("mode"))
	}
	if q.Get("cid") != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("cid = %q, want the configured client id", q.Get("cid"))
	}
	if got := q.Get(transport.PageTicketParam); got != "" {
		t.Fatalf("the page URL carries a ticket %q", got)
	}
	if strings.Contains(srv.AppURL(), "tok-abc") {
		t.Fatal("the upstream token reached the page URL")
	}
	// Stable across calls, because nothing single-use is on it: the
	// reload keybinding re-navigates to the same string and the reloaded
	// document is re-ticketed by injection.
	if srv.AppURL() != parsed.String() {
		t.Fatalf("two AppURL calls disagreed: %q vs %q", srv.AppURL(), parsed.String())
	}
}

// TestServe_MintPageTicketIsFreshPerDocument: the injected ticket is the
// same ordinary page ticket a URL used to carry — same book, same
// exchange (TestServe_ManifestNamesThisOriginAndCarriesNoCredential
// spends one against a live manifest) — so only the delivery channel
// moved, and every document the window loads gets its own.
func TestServe_MintPageTicketIsFreshPerDocument(t *testing.T) {
	srv := serveStub(t, Config{WSURL: "ws://upstream:1234/", Token: "tok-abc"})

	first, err := srv.MintPageTicket()
	if err != nil {
		t.Fatalf("mint page ticket: %v", err)
	}
	second, err := srv.MintPageTicket()
	if err != nil {
		t.Fatalf("mint page ticket: %v", err)
	}
	if first == "" || first == second {
		t.Fatalf("two mints handed out %q and %q", first, second)
	}
	if strings.Contains(srv.AppURL(), first) {
		t.Fatal("a minted ticket appears in the page URL")
	}
}

// TestServe_ManifestNamesThisOriginAndCarriesNoCredential is what lets
// the SPA be identical in both modes: the stub's manifest names the
// stub's own origin, so the page's same-origin rule holds with no
// exemption, and it carries nothing script could read.
func TestServe_ManifestNamesThisOriginAndCarriesNoCredential(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
	}))
	t.Cleanup(upstream.Close)
	srv := serveWithUpstream(t, upstream)

	resp, err := http.Get(stubBootstrapURL(t, srv))
	if err != nil {
		t.Fatalf("GET /bootstrap.json: %v", err)
	}
	defer closeBody(t, resp.Body)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var manifest struct {
		WSURL    string `json:"wsUrl"`
		LaunchID string `json:"launchId"`
		Remote   bool   `json:"remote"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatalf("decode manifest %s: %v", body, err)
	}
	if want := "ws://" + srv.Addr() + "/ws"; manifest.WSURL != want {
		t.Errorf("wsUrl = %q, want this stub's own origin %q", manifest.WSURL, want)
	}
	if manifest.LaunchID == "" {
		t.Error("manifest carries no launch id")
	}
	if strings.Contains(string(body), "tok-live") {
		t.Errorf("manifest carries the upstream credential: %s", body)
	}
	// And the exchange issued the page its own cookie.
	var issued *http.Cookie
	for _, cookie := range resp.Cookies() {
		if strings.HasPrefix(cookie.Name, "ao_page_") {
			issued = cookie
		}
	}
	if issued == nil {
		t.Fatal("the ticket exchange set no page cookie")
	}
	if !issued.HttpOnly {
		t.Error("page cookie is not HttpOnly")
	}
	if issued.Value == "tok-live" {
		t.Error("the stub handed the page its upstream credential as a cookie")
	}
}

// TestServe_ManifestLocalityFollowsTheUpstream pins which endpoint the
// view-only bit describes. The listener is always loopback; what the SPA
// gates on is whether the backend doing the work is this machine's.
func TestServe_ManifestLocalityFollowsTheUpstream(t *testing.T) {
	for _, tc := range []struct {
		wsURL      string
		wantRemote bool
	}{
		{wsURL: "ws://upstream:1234/ws", wantRemote: true},
		{wsURL: "ws://127.0.0.1:1234/ws", wantRemote: false},
		// The whole 127/8 block is this machine.
		{wsURL: "ws://127.0.0.2:1234/ws", wantRemote: false},
	} {
		t.Run(tc.wsURL, func(t *testing.T) {
			srv := serveStub(t, Config{WSURL: tc.wsURL, Token: "tok-abc"})
			if srv.remote != tc.wantRemote {
				t.Fatalf("remote = %v, want %v", srv.remote, tc.wantRemote)
			}
		})
	}
}

func TestServe_RejectsMissingIndex(t *testing.T) {
	// fstest.MapFS without index.html — buildInjectedIndex must surface
	// the failure rather than starting a half-broken server.
	noIndex := fstest.MapFS{
		"assets/foo.js": &fstest.MapFile{Data: []byte("x")},
	}
	_, err := Serve(Config{
		WSURL:  "ws://h/",
		Token:  "t",
		Assets: noIndex,
	})
	if err == nil {
		t.Fatal("Serve accepted asset fs missing index.html, want error")
	}
}

func TestServe_RequiresWSURLAndToken(t *testing.T) {
	if _, err := Serve(Config{Token: "t", Assets: fakeAssets()}); err == nil {
		t.Fatal("Serve accepted empty WSURL, want error")
	}
	if _, err := Serve(Config{WSURL: "ws://h/", Assets: fakeAssets()}); err == nil {
		t.Fatal("Serve accepted empty Token, want error")
	}
	if _, err := Serve(Config{WSURL: "ws://h/", Token: "t"}); err == nil {
		t.Fatal("Serve accepted nil Assets, want error")
	}
}

// TestServe_RejectsRebindHost covers the Host check. The stub binds
// 127.0.0.1, but a DNS name resolving there reaches it too: a page
// navigated to `http://foreign.test:<port>/` arrives with
// `Host: foreign.test`, and without the check the document it received
// — boot script and all — would run under that name's origin. Refuse
// anything that is not a loopback name.
//
// 404 is intentional: it matches the transport server's
// "indistinguishable from a real 404" refusal shape, so the presence of
// the check is not itself a fingerprint.
func TestServe_RejectsRebindHost(t *testing.T) {
	srv, err := Serve(Config{
		WSURL:  "ws://h/",
		Token:  "t",
		Assets: fakeAssets(),
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	// Empty Host is omitted from the table: HTTP/1.1 requires a Host
	// header and Go's http.Client substitutes the URL's authority when
	// Request.Host is "". The check still rejects an empty Host
	// (loopback.HostHeader("") is false, pinned in that package's own
	// test) but the Go client makes the branch unreachable from a real
	// request.
	cases := []struct {
		name string
		path string
		host string
	}{
		{"index foreign name", "/", "foreign.test"},
		{"index foreign name with port", "/", "foreign.test:8080"},
		{"asset foreign name", "/assets/index-abc.js", "foreign.test"},
		{"index public IP", "/", "192.168.1.50"},
		{"asset public IP", "/assets/index-abc.js", "192.168.1.50:54321"},
		{"index ipv6 non-loopback", "/", "[2001:db8::1]:8080"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.AppURL()+strings.TrimPrefix(c.path, "/"), nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Host = c.host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer closeBody(t, resp.Body)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("Host=%q path=%q status = %d, want 404", c.host, c.path, resp.StatusCode)
			}
		})
	}
}

func TestServe_AcceptsLoopbackHosts(t *testing.T) {
	srv, err := Serve(Config{
		WSURL:  "ws://h/",
		Token:  "t",
		Assets: fakeAssets(),
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	_, port, err := splitAddrForTest(srv.Addr())
	if err != nil {
		t.Fatalf("split addr %q: %v", srv.Addr(), err)
	}

	// The Host header values that must succeed. Skip "::1" (the IPv6
	// loopback) because Listen("tcp", "127.0.0.1:0") does not accept
	// IPv6 connections — the v6-loopback path is exercised elsewhere
	// when the bind explicitly opts into it.
	cases := []string{
		"127.0.0.1:" + port,
		"localhost:" + port,
		"127.0.0.1",
		"localhost",
		"LocalHost:" + port, // case-insensitive
	}
	for _, host := range cases {
		t.Run(host, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.AppURL(), nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Host = host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer closeBody(t, resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Host=%q status = %d, want 200", host, resp.StatusCode)
			}
		})
	}
}

func TestServe_ShutdownIsIdempotent(t *testing.T) {
	srv, err := Serve(Config{
		WSURL:  "ws://h/",
		Token:  "t",
		Assets: fakeAssets(),
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// serveWithUpstream boots a stub whose WSURL points at the given
// upstream httptest server, so /bootstrap.json probes land there.
func serveWithUpstream(t *testing.T, upstream *httptest.Server) *Server {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(upstream.URL, "http") + "/ws"
	srv, err := Serve(Config{
		WSURL:  wsURL,
		Token:  "tok-live",
		Assets: fakeAssets(),
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

// TestHandleBootstrap_RelaysVerdicts pins the whole revalidation
// contract: the stub probes the upstream manifest endpoint with its
// configured token, and maps upstream 200 → the stub's OWN manifest
// (upstream wsUrl would be wrong through a tunnel and carries no
// mode:"client"), refusal → 404, upstream-down → 503.
func TestHandleBootstrap_RelaysVerdicts(t *testing.T) {
	var upstreamStatus int
	var sawToken string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bootstrap.json" {
			t.Errorf("upstream probed at %q, want /bootstrap.json", r.URL.Path)
		}
		sawToken = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.WriteHeader(upstreamStatus)
		if upstreamStatus == http.StatusOK {
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws","token":"tok-live"}`))
		}
	}))
	t.Cleanup(upstream.Close)
	srv := serveWithUpstream(t, upstream)

	get := func() (*http.Response, string) {
		t.Helper()
		resp, err := http.Get(stubBootstrapURL(t, srv))
		if err != nil {
			t.Fatalf("GET /bootstrap.json: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		closeBody(t, resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp, string(body)
	}

	upstreamStatus = http.StatusOK
	resp, body := get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upstream 200: stub status = %d, want 200", resp.StatusCode)
	}
	if sawToken != "tok-live" {
		t.Errorf("upstream saw token %q, want the configured tok-live", sawToken)
	}
	if strings.Contains(body, "upstream-perspective") {
		t.Errorf("stub must serve its own manifest, not the upstream's: %s", body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	upstreamStatus = http.StatusNotFound
	resp, _ = get()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("upstream 404: stub status = %d, want 404", resp.StatusCode)
	}

	upstreamStatus = http.StatusServiceUnavailable
	resp, _ = get()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("upstream 503: stub status = %d, want 503 (transient stays transient)", resp.StatusCode)
	}
}

// TestHandleBootstrap_UnreachableUpstreamIsTransient pins that a dead
// network answers 503, never 404 — the SPA latches its terminal state
// on 404, and "can't reach the backend" is not "the backend refused".
func TestHandleBootstrap_UnreachableUpstreamIsTransient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	upstream.Close() // deliberately dead
	srv := serveWithUpstream(t, upstream)

	resp, err := http.Get(stubBootstrapURL(t, srv))
	if err != nil {
		t.Fatalf("GET /bootstrap.json: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("dead upstream: stub status = %d, want 503", resp.StatusCode)
	}
}

// TestHandleBootstrap_PassesOnUpstreamStartingReport: an upstream that is
// starting reports its progress through the stub, so a --connect page
// shows what the backend is doing instead of an outage. A bare 503 stays
// the plain transient answer.
func TestHandleBootstrap_PassesOnUpstreamStartingReport(t *testing.T) {
	var starting atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if starting.Load() {
			startupprogress.Write(w, startupprogress.Progress{
				Phase: "store.migrate", Detail: "Applying migration 2 of 3 x", Step: 2, Steps: 3,
				StartedAt: 10, UpdatedAt: 20, UpdatingTo: "4.5.6",
			})
			return
		}
		http.Error(w, "backend not ready", http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)
	srv := serveWithUpstream(t, upstream)

	get := func() (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Get(stubBootstrapURL(t, srv))
		if err != nil {
			t.Fatalf("GET /bootstrap.json: %v", err)
		}
		defer closeBody(t, resp.Body)
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp, body
	}

	resp, body := get()
	if _, ok := startupprogress.Parse(resp.StatusCode, body); ok || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("bare upstream 503 became %d %q, want the plain 503", resp.StatusCode, body)
	}

	starting.Store(true)
	resp, body = get()
	got, ok := startupprogress.Parse(resp.StatusCode, body)
	if !ok {
		t.Fatalf("starting upstream answered %d %q, want its starting report", resp.StatusCode, body)
	}
	if got.Phase != "store.migrate" || got.Step != 2 || got.Steps != 3 || got.UpdatedAt != 20 || got.UpdatingTo != "4.5.6" {
		t.Fatalf("passed-on report = %+v", got)
	}
	if resp.Header.Get("Retry-After") != "1" || resp.Header.Get("Cache-Control") != "no-store, max-age=0" {
		t.Errorf("headers = %v, want the readiness headers", resp.Header)
	}
}

// exchangeStubCookie walks the page's first contact against the stub and
// returns the session cookie it was issued.
func exchangeStubCookie(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	resp, err := http.Get(stubBootstrapURL(t, srv))
	if err != nil {
		t.Fatalf("GET /bootstrap.json: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d, want 200", resp.StatusCode)
	}
	for _, cookie := range resp.Cookies() {
		if strings.HasPrefix(cookie.Name, "ao_page_") {
			return cookie
		}
	}
	t.Fatal("the exchange set no page cookie")
	return nil
}

// TestHandleWS_CarriesTheUpgradeWithTheUpstreamCredential is the
// `--connect` design in one test: the page opens a same-origin socket
// authenticated by the cookie it holds, and this process swaps in the
// upstream credential on the way out. The upstream never sees the page's
// cookie or the stub's origin — a proxy hop is not a browser — and the
// page never sees the upstream's token.
func TestHandleWS_CarriesTheUpgradeWithTheUpstreamCredential(t *testing.T) {
	type observed struct {
		auth   string
		cookie string
		origin string
		query  string
	}
	seen := make(chan observed, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bootstrap.json" {
			// The stub probes this before it answers the page's manifest.
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
			return
		}
		if r.URL.Path != "/ws" {
			http.NotFound(w, r)
			return
		}
		seen <- observed{
			auth:   r.Header.Get("Authorization"),
			cookie: r.Header.Get("Cookie"),
			origin: r.Header.Get("Origin"),
			query:  r.URL.RawQuery,
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer closeConnNow(t, conn)
		typ, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), typ, data)
	}))
	t.Cleanup(upstream.Close)
	srv := serveWithUpstream(t, upstream)
	cookie := exchangeStubCookie(t, srv)

	header := http.Header{}
	header.Set("Cookie", cookie.Name+"="+cookie.Value)
	header.Set("Origin", "http://"+srv.Addr())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx,
		"ws://"+srv.Addr()+"/ws?did=screen-abcdef01&conn=live-abcdef01&nonsense=1",
		&websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatalf("dial the stub's /ws with the page cookie: %v", err)
	}
	defer closeConnNow(t, conn)

	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("write through the proxy: %v", err)
	}
	_, echoed, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read through the proxy: %v", err)
	}
	if string(echoed) != "ping" {
		t.Fatalf("proxy echoed %q, want ping", echoed)
	}

	got := <-seen
	if got.auth != "Bearer tok-live" {
		t.Errorf("upstream Authorization = %q, want the configured bearer", got.auth)
	}
	if got.cookie != "" {
		t.Errorf("the page's cookie reached the upstream: %q", got.cookie)
	}
	if got.origin != "" {
		t.Errorf("the stub's origin reached the upstream: %q", got.origin)
	}
	// The page's declared identity has to survive the hop: the upstream
	// scopes its ui_state bucket by the connection, so a stub that dropped
	// these two parameters would leave every --connect client with no
	// bucket at all. Nothing else the page put on the URL crosses.
	upstreamQuery, err := url.ParseQuery(got.query)
	if err != nil {
		t.Fatalf("upstream query %q: %v", got.query, err)
	}
	if upstreamQuery.Get("did") != "screen-abcdef01" {
		t.Errorf("upstream did = %q, want the page's device id", upstreamQuery.Get("did"))
	}
	if upstreamQuery.Get("conn") != "live-abcdef01" {
		t.Errorf("upstream conn = %q, want the page's connection id", upstreamQuery.Get("conn"))
	}
	if upstreamQuery.Has("nonsense") {
		t.Errorf("an undeclared page parameter crossed the hop: %q", got.query)
	}
}

// TestHandleWS_RefusesUnauthenticatedAndForeignOrigin pins the two gates
// on the stub's own upgrade, both the transport's own rules: a page from
// another origin on this host is refused before its credential is
// consulted (cookies are scoped by host, not by port), and a caller with
// no credential is refused with the same unfingerprintable 404.
func TestHandleWS_RefusesUnauthenticatedAndForeignOrigin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bootstrap.json" {
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
			return
		}
		t.Error("the upstream was reached by an upgrade the stub should have refused")
	}))
	t.Cleanup(upstream.Close)
	srv := serveWithUpstream(t, upstream)
	cookie := exchangeStubCookie(t, srv)

	for _, tc := range []struct {
		name   string
		header http.Header
	}{
		{name: "no credential", header: http.Header{}},
		{name: "foreign origin with a valid cookie", header: http.Header{
			"Cookie": {cookie.Name + "=" + cookie.Value},
			"Origin": {"http://untrusted.example"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, resp, err := websocket.Dial(ctx, "ws://"+srv.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: tc.header})
			if err == nil {
				closeConnNow(t, conn)
				t.Fatal("the stub carried an upgrade it should have refused")
			}
			if resp != nil && resp.StatusCode != http.StatusNotFound {
				t.Fatalf("refusal status = %d, want 404", resp.StatusCode)
			}
		})
	}
}

// sessionForwardingUpstream is an upstream that plants the backend's local
// page-channel cookie on /bootstrap.json and records the session
// credential each carried upgrade presents.
//
// `accept` decides whether an upgrade is honoured, so one stub covers both
// the forwarding case and the refused-upgrade case that follows it.
type sessionForwardingUpstream struct {
	*httptest.Server
	// credential is the stem of what /bootstrap.json plants; each fetch
	// gets its own suffix so a test can tell a cached value from a
	// refetched one. Read under no lock: set before the server is handed
	// to a stub and never written afterwards.
	credential string
	presented  chan string
	accept     atomic.Bool
	fetches    atomic.Int32
}

func newSessionForwardingUpstream(t *testing.T, credential string) *sessionForwardingUpstream {
	t.Helper()
	up := &sessionForwardingUpstream{
		credential: credential,
		presented:  make(chan string, 4),
	}
	up.accept.Store(true)
	up.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bootstrap.json":
			fetch := up.fetches.Add(1)
			if up.credential != "" {
				http.SetCookie(w, &http.Cookie{
					Name:  relaysession.CookiePrefix + "4321",
					Value: fmt.Sprintf("%s-%d", up.credential, fetch),
					Path:  "/", HttpOnly: true,
				})
			}
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
		case "/ws":
			up.presented <- r.Header.Get(relaysession.Header)
			if !up.accept.Load() {
				// The refusal shape the transport uses for a credential it
				// does not honour.
				http.NotFound(w, r)
				return
			}
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				t.Errorf("upstream accept: %v", err)
				return
			}
			closeConnNow(t, conn)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	return up
}

// dialThroughStub opens the stub's /ws the way the page does, with the
// cookie it exchanged and its own origin.
func dialThroughStub(t *testing.T, srv *Server, cookie *http.Cookie) error {
	t.Helper()
	header := http.Header{}
	header.Set("Cookie", cookie.Name+"="+cookie.Value)
	header.Set("Origin", "http://"+srv.Addr())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+srv.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: header})
	if conn != nil {
		closeConnNow(t, conn)
	}
	return err
}

// TestHandleWS_ForwardsTheUpstreamSessionCredential — the stub reaches the
// upstream over loopback or the LAN and would otherwise be trusted for its
// topology alone. Presenting the credential the upstream minted for its
// own local page channel is what makes the carried socket an attributable,
// revocable connection.
func TestHandleWS_ForwardsTheUpstreamSessionCredential(t *testing.T) {
	upstream := newSessionForwardingUpstream(t, "ao1.upstream-local")
	srv := serveWithUpstream(t, upstream.Server)
	cookie := exchangeStubCookie(t, srv)

	if err := dialThroughStub(t, srv, cookie); err != nil {
		t.Fatalf("dial through the stub: %v", err)
	}
	first := <-upstream.presented
	if first == "" || !strings.HasPrefix(first, "ao1.upstream-local-") {
		t.Fatalf("upstream saw session credential %q, want the one it planted", first)
	}

	// Cached: a second carried upgrade costs no second bootstrap fetch.
	before := upstream.fetches.Load()
	if err := dialThroughStub(t, srv, cookie); err != nil {
		t.Fatalf("second dial through the stub: %v", err)
	}
	if got := <-upstream.presented; got != first {
		t.Fatalf("the second upgrade presented %q, want the cached %q", got, first)
	}
	if got := upstream.fetches.Load(); got != before {
		t.Fatalf("a cached credential cost %d extra fetches", got-before)
	}
}

// TestHandleWS_ARefusedUpgradeRefreshesTheCredential — a refused upgrade is
// the one signal a forwarded credential has gone dead (the upstream
// restarted, or the session was revoked). Without the refresh the stub
// would replay the dead value on every reconnect until the process was
// restarted.
func TestHandleWS_ARefusedUpgradeRefreshesTheCredential(t *testing.T) {
	upstream := newSessionForwardingUpstream(t, "ao1.upstream-local")
	srv := serveWithUpstream(t, upstream.Server)
	cookie := exchangeStubCookie(t, srv)

	upstream.accept.Store(false)
	if err := dialThroughStub(t, srv, cookie); err == nil {
		t.Fatal("the upstream refused the upgrade and the dial reported success")
	}
	refused := <-upstream.presented
	if refused == "" {
		t.Fatal("the refused upgrade carried no credential to go stale")
	}

	upstream.accept.Store(true)
	if err := dialThroughStub(t, srv, cookie); err != nil {
		t.Fatalf("dial after the refusal: %v", err)
	}
	if got := <-upstream.presented; got == refused {
		t.Fatalf("the next upgrade replayed the refused credential %q", got)
	}
}

// TestHandleWS_ForwardsNoCredentialItDidNotFetch — the page cannot put a
// header on a WebSocket upgrade, but a local non-browser client holding
// this stub's cookie can, and a forwarded one would let it name a session
// it never obtained. Forwarding is never a requirement for the hop either:
// an upstream with no session cookie to give still carries the upgrade on
// the bearer token alone.
func TestHandleWS_ForwardsNoCredentialItDidNotFetch(t *testing.T) {
	// An upstream with no session core to speak of: nothing to plant, so
	// nothing legitimate should reach it.
	upstream := newSessionForwardingUpstream(t, "")
	srv := serveWithUpstream(t, upstream.Server)
	cookie := exchangeStubCookie(t, srv)

	header := http.Header{}
	header.Set("Cookie", cookie.Name+"="+cookie.Value)
	header.Set("Origin", "http://"+srv.Addr())
	header.Set(relaysession.Header, "ao1.not-ours")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+srv.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: header})
	if conn != nil {
		closeConnNow(t, conn)
	}
	if err != nil {
		t.Fatalf("dial through the stub: %v", err)
	}
	if got := <-upstream.presented; got != "" {
		t.Fatalf("a caller-supplied session credential crossed the hop: %q", got)
	}
}

// fakePaired is a PairedUpstream that records what it was asked for. The
// real one is `*deviceclient.Client`; this package deliberately does not
// import it, so the seam is exercised through the interface it declares
// rather than through the implementation that satisfies it.
type fakePaired struct {
	credential string
	// ticketErr, when set, is what Ticket answers instead of minting.
	ticketErr error
	tickets   atomic.Int32
	authorize atomic.Int32
	// paths records the request paths Authorize was asked to sign for, so
	// a test can see that the proof was minted against the request that
	// carried it.
	mu    sync.Mutex
	paths []string
}

func (f *fakePaired) Authorize(req *http.Request) error {
	f.authorize.Add(1)
	f.mu.Lock()
	f.paths = append(f.paths, req.URL.Path)
	f.mu.Unlock()
	req.Header.Set(relaysession.Header, f.credential)
	req.Header.Set("X-AO-Device-Key", "proof-for-"+req.Method+"-"+req.URL.Path)
	return nil
}

func (f *fakePaired) Ticket(context.Context) (string, error) {
	if f.ticketErr != nil {
		return "", f.ticketErr
	}
	return fmt.Sprintf("ticket-%d", f.tickets.Add(1)), nil
}

func (f *fakePaired) RoundTripper() http.RoundTripper { return http.DefaultTransport }

func (f *fakePaired) signedPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// servePaired boots a stub attached to a paired upstream, the cross-host
// shape: no launch token anywhere in this process.
func servePaired(t *testing.T, upstream *httptest.Server, paired PairedUpstream) *Server {
	t.Helper()
	srv, err := Serve(Config{
		WSURL:  "ws" + strings.TrimPrefix(upstream.URL, "http") + "/ws",
		Paired: paired,
		Assets: fakeAssets(),
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

// TestServe_TokenAndPairedAreAlternatives — a stub with both would have two
// answers to "whose request is this" and no rule for which wins. A stub
// with neither is refused in TestServe_RequiresWSURLAndToken.
func TestServe_TokenAndPairedAreAlternatives(t *testing.T) {
	if _, err := Serve(Config{WSURL: "ws://h/", Token: "t", Paired: &fakePaired{}, Assets: fakeAssets()}); err == nil {
		t.Fatal("Serve accepted both Token and Paired, want error")
	}
}

// TestHandleBootstrap_PairedProbeCarriesTheDeviceSession — the
// revalidation probe is the one place a `--connect` client learns its
// credential is finished, and a paired client's credential is its device
// session, not a launch token it does not have. The proof has to be minted
// for the probe's own path, because a signed proof binds it.
func TestHandleBootstrap_PairedProbeCarriesTheDeviceSession(t *testing.T) {
	var sawSession, sawProof, sawBearer string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawSession = r.Header.Get(relaysession.Header)
		sawProof = r.Header.Get("X-AO-Device-Key")
		sawBearer = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
	}))
	t.Cleanup(upstream.Close)
	paired := &fakePaired{credential: "ao1.device-session"}
	srv := servePaired(t, upstream, paired)

	resp, err := http.Get(stubBootstrapURL(t, srv))
	if err != nil {
		t.Fatalf("GET /bootstrap.json: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d, want 200", resp.StatusCode)
	}
	if sawSession != "ao1.device-session" {
		t.Errorf("upstream saw session %q, want the device session", sawSession)
	}
	if sawProof != "proof-for-GET-/bootstrap.json" {
		t.Errorf("upstream saw proof %q, want one minted for the probe's own request", sawProof)
	}
	if sawBearer != "" {
		t.Errorf("a paired stub presented a bearer credential it does not hold: %q", sawBearer)
	}
	if got := paired.signedPaths(); len(got) != 1 || got[0] != "/bootstrap.json" {
		t.Errorf("signed paths = %v, want exactly the probe's", got)
	}
}

// TestHandleWS_PairedUpgradeCarriesAFreshTicket is the cross-host carry in
// one test. Two things are load-bearing and both are pinned here: a spent
// ticket both names the session and stands in for the launch credential
// this device does not have, and it is single-use — so a second handshake
// gets a second ticket rather than replaying the first.
func TestHandleWS_PairedUpgradeCarriesAFreshTicket(t *testing.T) {
	type observed struct {
		query   string
		auth    string
		session string
	}
	seen := make(chan observed, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bootstrap.json" {
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
			return
		}
		if r.URL.Path != "/ws" {
			http.NotFound(w, r)
			return
		}
		seen <- observed{
			query:   r.URL.RawQuery,
			auth:    r.Header.Get("Authorization"),
			session: r.Header.Get(relaysession.Header),
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		closeConnNow(t, conn)
	}))
	t.Cleanup(upstream.Close)
	paired := &fakePaired{credential: "ao1.device-session"}
	srv := servePaired(t, upstream, paired)
	cookie := exchangeStubCookie(t, srv)

	tickets := make([]string, 0, 2)
	for range 2 {
		if err := dialThroughStub(t, srv, cookie); err != nil {
			t.Fatalf("dial through the stub: %v", err)
		}
		got := <-seen
		if got.auth != "" {
			t.Errorf("a paired upgrade presented a bearer credential: %q", got.auth)
		}
		// The session HEADER does not stand in for the launch credential
		// on /ws (internal/transport/AGENTS.md), so putting one here would
		// be a credential on the wire that nothing reads.
		if got.session != "" {
			t.Errorf("a paired upgrade carried an inert session header: %q", got.session)
		}
		query, err := url.ParseQuery(got.query)
		if err != nil {
			t.Fatalf("upstream query %q: %v", got.query, err)
		}
		ticket := query.Get(transport.WSTicketParam)
		if ticket == "" {
			t.Fatalf("the carried upgrade named no ticket: %q", got.query)
		}
		tickets = append(tickets, ticket)
	}
	if tickets[0] == tickets[1] {
		t.Fatalf("both upgrades carried ticket %q; a spent ticket is refused", tickets[0])
	}
}

// TestHandleWS_PairedTicketFailureIsTransient — a failed mint answers the
// same 503 an unreachable upstream does. A refused upgrade is not where
// the SPA learns its session is finished: /bootstrap.json is the one place
// that maps an upstream verdict onto the terminal state, and answering 404
// here would latch it on a network blink.
func TestHandleWS_PairedTicketFailureIsTransient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
	}))
	t.Cleanup(upstream.Close)
	paired := &fakePaired{credential: "ao1.device-session"}
	srv := servePaired(t, upstream, paired)
	cookie := exchangeStubCookie(t, srv)
	paired.ticketErr = errors.New("the backend no longer honours this session")

	req, err := http.NewRequest(http.MethodGet, "http://"+srv.Addr()+"/ws", nil)
	if err != nil {
		t.Fatalf("build the upgrade request: %v", err)
	}
	req.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	req.Header.Set("Origin", "http://"+srv.Addr())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /ws: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("stub status = %d, want 503", resp.StatusCode)
	}
	if paired.tickets.Load() != 0 {
		t.Errorf("a failing mint still handed out %d tickets", paired.tickets.Load())
	}
}

// TestAttachmentPrefixCoversTheTransportRoutes is the drift guard between
// this stub's ONE subtree pattern and the literal patterns the
// backend registers. The surfaces gate reads registrations out of the source, so
// the stub cannot register transport.AttachmentDownloadPath directly and
// the two spellings have to be held together by a test instead.
func TestAttachmentPrefixCoversTheTransportRoutes(t *testing.T) {
	for _, pattern := range []string{
		transport.AttachmentDownloadPath,
		transport.AttachmentUploadPath,
		transport.ForgeAttachmentDownloadPath,
		transport.LocalImageDownloadPath,
		transport.DictationUploadPath,
		transport.SpeechDownloadPath,
		transport.TrackerUploadPath,
		transport.TrackerDownloadPath,
	} {
		path := pattern
		if space := strings.IndexByte(pattern, ' '); space >= 0 {
			path = pattern[space+1:]
		}
		if !strings.HasPrefix(path, attachmentPrefix) {
			t.Fatalf("backend route %q is outside %q, so the stub would 404 it while the embedded webview served it",
				pattern, attachmentPrefix)
		}
	}
}

// TestHandleAttachmentTransfer_CarriesBytesWithoutACredential is the byte
// relay's whole contract. The page's cookie admits the request and stops
// here; the ticket already on the query is the upstream's admission, so
// this hop attaches nothing — and the URL crosses untouched, because both
// halves of it were minted by the upstream for the upstream.
func TestHandleAttachmentTransfer_CarriesBytesWithoutACredential(t *testing.T) {
	type observed struct {
		method string
		path   string
		query  string
		auth   string
		cookie string
		origin string
		body   string
	}
	seen := make(chan observed, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bootstrap.json" {
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		seen <- observed{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			auth:   r.Header.Get("Authorization"),
			cookie: r.Header.Get("Cookie"),
			origin: r.Header.Get("Origin"),
			body:   string(body),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"att-1"}`))
	}))
	t.Cleanup(upstream.Close)

	srv := serveStub(t, Config{WSURL: "ws://" + upstream.Listener.Addr().String() + "/ws", Token: "upstream-token"})
	cookie := exchangeStubCookie(t, srv)

	req, err := http.NewRequest(http.MethodPut,
		"http://"+srv.Addr()+"/attachments/upload?ticket=minted-upstream", strings.NewReader("PNGBYTES"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	req.Header.Set("Origin", "http://"+srv.Addr())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT through stub: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	got := <-seen
	if got.method != http.MethodPut || got.path != "/attachments/upload" || got.query != "ticket=minted-upstream" {
		t.Fatalf("upstream saw %s %s?%s; the URL must cross untouched", got.method, got.path, got.query)
	}
	if got.body != "PNGBYTES" {
		t.Fatalf("upstream body = %q", got.body)
	}
	if got.auth != "" || got.cookie != "" || got.origin != "" {
		t.Fatalf("the hop forwarded a credential or an origin: %+v", got)
	}
}

// TestHandleAttachmentTransfer_RefusesWithoutThePageCredential: the stub
// is LAN-capable, so a relay anyone could drive would be a way to reach
// the backend's transfer routes from a peer that never loaded the page.
func TestHandleAttachmentTransfer_RefusesWithoutThePageCredential(t *testing.T) {
	reached := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bootstrap.json" {
			_, _ = w.Write([]byte(`{"wsUrl":"ws://upstream-perspective/ws"}`))
			return
		}
		reached <- struct{}{}
	}))
	t.Cleanup(upstream.Close)

	srv := serveStub(t, Config{WSURL: "ws://" + upstream.Listener.Addr().String() + "/ws", Token: "upstream-token"})

	resp, err := http.Get("http://" + srv.Addr() + "/attachments/thr-1/att-1?ticket=minted-upstream")
	if err != nil {
		t.Fatalf("GET through stub: %v", err)
	}
	defer closeBody(t, resp.Body)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	select {
	case <-reached:
		t.Fatal("the hop relayed a request that carried no page credential")
	default:
	}
}

type fakePairedLoopbackUpstream struct {
	scopes []string
}

func (f *fakePairedLoopbackUpstream) Authorize(req *http.Request) error {
	req.Header.Set(transport.SessionCredentialHeader, "paired-sess-cred")
	return nil
}
func (f *fakePairedLoopbackUpstream) Ticket(context.Context) (string, error) { return "t1", nil }
func (f *fakePairedLoopbackUpstream) RoundTripper() http.RoundTripper        { return http.DefaultTransport }
func (f *fakePairedLoopbackUpstream) SessionScopes() []string                { return f.scopes }

// TestPairedLoopbackUpstreamReportsRemoteAndSessionScopes proves that a paired
// --connect stub pointed at a loopback upstream (for example via SSH port
// forwarding or a local reverse proxy) reports remote=true even when the
// upstream manifest omits `remote`, forwards both non-empty and explicitly
// empty paired sessionScopes, and leaves a launch-credential attach to the
// same loopback endpoint local (remote=false, sessionScopes omitted).
func TestPairedLoopbackUpstreamReportsRemoteAndSessionScopes(t *testing.T) {
	// Deliberately omit `remote` from the upstream manifest so this test fails
	// if backendproxy.Carrier stops marking Paired upstreams remote on loopback.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bootstrap.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"wsUrl": "ws://" + r.Host + "/ws",
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)
	wsURL := "ws://" + upstream.Listener.Addr().String() + "/ws"

	t.Run("paired loopback upstream with grants", func(t *testing.T) {
		srv := serveStub(t, Config{
			WSURL:  wsURL,
			Paired: &fakePairedLoopbackUpstream{scopes: []string{"threads:read", "files:read"}},
		})
		ticket, err := srv.MintPageTicket()
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get("http://" + srv.Addr() + "/bootstrap.json?t=" + ticket)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Remote        bool      `json:"remote"`
			SessionScopes *[]string `json:"sessionScopes"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode bootstrap: %v", err)
		}
		if !body.Remote {
			t.Fatalf("paired loopback stub reported Remote=false, want true")
		}
		if body.SessionScopes == nil || len(*body.SessionScopes) != 2 || (*body.SessionScopes)[0] != "threads:read" || (*body.SessionScopes)[1] != "files:read" {
			t.Fatalf("paired loopback stub SessionScopes = %v, want [threads:read files:read]", body.SessionScopes)
		}
	})

	t.Run("paired loopback upstream with explicitly empty grants", func(t *testing.T) {
		srv := serveStub(t, Config{
			WSURL:  wsURL,
			Paired: &fakePairedLoopbackUpstream{scopes: []string{}},
		})
		ticket, err := srv.MintPageTicket()
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get("http://" + srv.Addr() + "/bootstrap.json?t=" + ticket)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Remote        bool      `json:"remote"`
			SessionScopes *[]string `json:"sessionScopes"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode bootstrap: %v", err)
		}
		if !body.Remote {
			t.Fatalf("paired loopback stub reported Remote=false, want true")
		}
		if body.SessionScopes == nil || len(*body.SessionScopes) != 0 {
			t.Fatalf("paired loopback stub SessionScopes = %v, want non-nil empty []", body.SessionScopes)
		}
	})

	t.Run("launch-credential loopback upstream", func(t *testing.T) {
		srv := serveStub(t, Config{
			WSURL: wsURL,
			Token: "upstream-token",
		})
		ticket, err := srv.MintPageTicket()
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get("http://" + srv.Addr() + "/bootstrap.json?t=" + ticket)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Remote        bool      `json:"remote"`
			SessionScopes *[]string `json:"sessionScopes"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode bootstrap: %v", err)
		}
		if body.Remote {
			t.Fatalf("launch-credential loopback stub reported Remote=true, want false")
		}
		if body.SessionScopes != nil {
			t.Fatalf("launch-credential loopback stub SessionScopes = %v, want omitted", *body.SessionScopes)
		}
	})
}

func TestHandleBootstrapRejectsMalformedUpstreamManifest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte(`{"remote":"invalid"}`)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(upstream.Close)
	srv := serveWithUpstream(t, upstream)
	resp, err := http.Get(stubBootstrapURL(t, srv))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
}
