package transport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"

	"github.com/coder/websocket"
)

// pairedBoundaryStub implements real generated methods across every tier so
// wire tests exercise real classifications rather than the unclassified
// default, and works in both default and `-tags noremote` builds:
//   - ListThreads: ScopeThreadsRead
//   - GetDeviceName: ScopeSession (returns sessionID + HostWindow)
//   - ForgetTailnetNode: ScopeHost
//   - ClearPushSenderCredential: ScopeAccessAdmin + StepUp (non-Remote)
type pairedBoundaryStub struct{}

func (s *pairedBoundaryStub) ListThreads() ([]string, error) { return []string{"t1"}, nil }
func (s *pairedBoundaryStub) ForgetTailnetNode() error       { return nil }
func (s *pairedBoundaryStub) ClearPushSenderCredential() error {
	return nil
}
func (s *pairedBoundaryStub) GetDeviceName(ctx context.Context) (string, error) {
	state := ConnStateFromContext(ctx)
	hw := "not-host-window"
	if state.HostWindow() {
		hw = "host-window"
	}
	return state.SessionID() + "|" + hw, nil
}

func decodeBootstrapBody(t *testing.T, resp *http.Response) Bootstrap {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("bootstrap status = %d, want 200 (body=%q)", resp.StatusCode, string(body))
	}
	var manifest Bootstrap
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	return manifest
}

// resolveViaRealCarrier parses the request using production SessionCredentials
// so header-over-cookie precedence and port-qualified session cookies are
// exercised identically to production.
func resolveViaRealCarrier(r *http.Request) (string, bool) {
	creds := SessionCredentials(r)
	if len(creds) == 0 {
		return "", true
	}
	for _, c := range creds {
		switch c {
		case "paired-cred":
			return "paired-sess", true
		case "local-cred":
			return "local-sess", true
		}
	}
	return "", false
}

// TestMixedCredentialsBootstrapPageURLAndAttachedRoutes pins mixed-credential
// precedence across /bootstrap.json, /pageurl, and all three attached routes
// using real port-qualified page/window/session cookies and SessionCredentials:
//   - Explicit valid X-AO-Session + ambient page/window cookies -> paired posture
//     (Remote: true, HostWindow: false, Backends: nil, no Set-Cookie), and
//     SessionAuthority.Resolve runs once.
//   - Explicit invalid OR empty X-AO-Session + ambient page/local cookies -> 404.
//   - Ambient paired session cookie + ambient page/window cookies -> paired
//     posture on /bootstrap.json (no local cookie overwrite, no Backends) and
//     404 on /pageurl and all attached routes.
//   - Fresh ?t= launch ticket OR explicit Bearer token + stale/paired ambient
//     session cookie -> recovers local host posture.
func TestMixedCredentialsBootstrapPageURLAndAttachedRoutes(t *testing.T) {
	var resolveCalls atomic.Int32
	carrier := &fakeCarrier{manifest: AttachedManifest{
		BackendID:         "store-uuid-mini",
		ReplicaGeneration: "gen-1",
		BackendName:       "workshop-mini",
		LaunchID:          "launch-mini",
		SessionScopes:     []string{string(ScopeThreadsRead)},
	}}
	set := &fakeAttached{
		profiles: []AttachedProfile{{ID: "mini", BackendID: "store-uuid-mini", Name: "The Mini", Nickname: "The Mini"}},
		carriers: map[string]*fakeCarrier{"mini": carrier},
	}

	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.AttachedBackends = set
		cfg.PageSessionCredential = func() string { return "local-cred" }
		cfg.Sessions = &testSessionAuthority{
			resolve: func(r *http.Request) (string, bool) {
				resolveCalls.Add(1)
				return resolveViaRealCarrier(r)
			},
			check: func(id string) SessionStatus {
				switch id {
				case "local-sess":
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead)}, LocalChannel: true}
				case "paired-sess":
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead)}, LocalChannel: false}
				default:
					return SessionStatus{Refusal: "unknown_session"}
				}
			},
		}
	})

	sessCookieName := sessionCookieName(f.srv.Addr())

	// Obtain genuine local page + host-window + local session cookies.
	winTicket, err := f.srv.MintWindowTicket()
	if err != nil {
		t.Fatalf("MintWindowTicket: %v", err)
	}
	first := bootstrapWithTicket(t, f.srv.Addr(), winTicket)
	firstManifest := decodeBootstrapBody(t, first)
	if firstManifest.Remote || !firstManifest.HostWindow || len(firstManifest.Backends) != 1 {
		t.Fatalf("host window bootstrap = %+v, want Remote=false HostWindow=true 1 backend", firstManifest)
	}
	// Separate page/window cookies from the local session cookie so subtests
	// can compose exact mixed cookie jars.
	var pageAndWindowCookies []*http.Cookie
	for _, c := range first.Cookies() {
		if c.Name != sessCookieName {
			pageAndWindowCookies = append(pageAndWindowCookies, c)
		}
	}
	allHostCookies := first.Cookies()

	t.Run("explicit valid X-AO-Session overrides ambient page and window cookies", func(t *testing.T) {
		resolveCalls.Store(0)
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range allHostCookies {
			req.AddCookie(c)
		}
		req.Header.Set(SessionCredentialHeader, "paired-cred")
		resp := do(t, req)
		setCookies := resp.Cookies()
		manifest := decodeBootstrapBody(t, resp)

		if !manifest.Remote {
			t.Errorf("Remote = false, want true for explicit paired header on loopback")
		}
		if manifest.HostWindow {
			t.Errorf("HostWindow = true, want false for paired session even with ambient window cookie")
		}
		if len(manifest.Backends) != 0 {
			t.Errorf("Backends = %+v, want none for paired session", manifest.Backends)
		}
		if len(setCookies) != 0 {
			t.Errorf("Set-Cookie = %+v, want none (must not plant local session cookie)", setCookies)
		}
		if got := resolveCalls.Load(); got != 1 {
			t.Errorf("SessionAuthority.Resolve called %d times, want 1", got)
		}
	})

	t.Run("explicit invalid or empty X-AO-Session refuses even with valid ambient page and local session cookies", func(t *testing.T) {
		for _, headerVal := range []string{"bad-paired-token", ""} {
			req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range allHostCookies {
				req.AddCookie(c)
			}
			req.Header.Set(SessionCredentialHeader, headerVal)
			resp := do(t, req)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("header %q status = %d, want 404 (must not fall back to ambient cookies)", headerVal, resp.StatusCode)
			}
		}
	})

	t.Run("ambient paired session cookie controls posture over ambient page and window cookies", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range pageAndWindowCookies {
			req.AddCookie(c)
		}
		req.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
		resp := do(t, req)
		setCookies := resp.Cookies()
		manifest := decodeBootstrapBody(t, resp)
		if !manifest.Remote || manifest.HostWindow || len(manifest.Backends) != 0 {
			t.Fatalf("mixed paired+page cookie bootstrap = %+v, want Remote=true HostWindow=false no backends", manifest)
		}
		if len(setCookies) != 0 {
			t.Fatalf("mixed paired+page cookie bootstrap wrote Set-Cookie %+v, want none", setCookies)
		}
	})

	t.Run("ambient paired session cookie refused on /pageurl and attached routes even with ambient page cookie", func(t *testing.T) {
		paths := []string{
			PageURLPath,
			"/bootstrap/mini.json",
			"/ws/backend/mini",
			"/backend/mini/attachments/x",
		}
		for _, p := range paths {
			req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+p, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range pageAndWindowCookies {
				req.AddCookie(c)
			}
			req.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
			resp := do(t, req)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s with ambient paired + page cookies answered %d, want 404", p, resp.StatusCode)
			}
		}
		if carrier.upgrades.Load() != 0 || carrier.transfers.Load() != 0 {
			t.Fatalf("attached carrier reached despite ambient paired cookie: upgrades=%d transfers=%d",
				carrier.upgrades.Load(), carrier.transfers.Load())
		}
	})

	t.Run("invalid or spent explicit ticket or bad launch token with both live cookies keeps paired posture", func(t *testing.T) {
		spentTicket, err := f.srv.MintPageTicket()
		if err != nil {
			t.Fatal(err)
		}
		spentResp := bootstrapWithTicket(t, f.srv.Addr(), spentTicket)
		_ = spentResp.Body.Close()

		cases := []struct {
			name   string
			query  string
			bearer string
		}{
			{"invalid page ticket", "?t=not-a-real-ticket", ""},
			{"spent page ticket", "?t=" + spentTicket, ""},
			{"invalid query token", "?token=wrong-token", ""},
			{"invalid bearer token", "", "Bearer wrong-token"},
		}
		for _, tc := range cases {
			req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath+tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range pageAndWindowCookies {
				req.AddCookie(c)
			}
			req.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
			if tc.bearer != "" {
				req.Header.Set("Authorization", tc.bearer)
			}
			resp := do(t, req)
			setCookies := resp.Cookies()
			manifest := decodeBootstrapBody(t, resp)
			if !manifest.Remote || manifest.HostWindow || len(manifest.Backends) != 0 || len(setCookies) != 0 {
				t.Errorf("%s with live paired+page cookies = %+v (cookies=%d), want paired posture with no Set-Cookie",
					tc.name, manifest, len(setCookies))
			}
		}

		// Same invalid explicit carriers on /pageurl and attached routes MUST refuse 404.
		for _, p := range []string{PageURLPath, "/bootstrap/mini.json", "/ws/backend/mini", "/backend/mini/attachments/x"} {
			for _, tc := range cases {
				req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+p+tc.query, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range pageAndWindowCookies {
					req.AddCookie(c)
				}
				req.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
				if tc.bearer != "" {
					req.Header.Set("Authorization", tc.bearer)
				}
				resp := do(t, req)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s (%s) with live paired+page cookies answered %d, want 404", p, tc.name, resp.StatusCode)
				}
			}
		}
	})

	t.Run("fresh page or window ticket recovers local host posture despite stale or live paired cookie", func(t *testing.T) {
		for _, cookieVal := range []string{"stale-cookie", "paired-cred"} {
			ticket, err := f.srv.MintPageTicket()
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath+"?t="+ticket, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range pageAndWindowCookies {
				req.AddCookie(c)
			}
			req.AddCookie(&http.Cookie{Name: sessCookieName, Value: cookieVal})
			resp := do(t, req)
			manifest := decodeBootstrapBody(t, resp)
			if manifest.Remote || len(manifest.Backends) != 1 {
				t.Errorf("fresh page ticket with ambient cookie %q = %+v, want Remote=false 1 backend", cookieVal, manifest)
			}
		}

		// Fresh window ticket WITHOUT any ambient window cookie alongside live
		// paired + page cookies must recover HostWindow=true, plant a new
		// window cookie, and consume the ticket so a replay reverts to paired.
		freshWinTicket, err := f.srv.MintWindowTicket()
		if err != nil {
			t.Fatal(err)
		}
		var pageOnlyCookies []*http.Cookie
		for _, c := range pageAndWindowCookies {
			if !strings.HasPrefix(c.Name, windowCookiePrefix) {
				pageOnlyCookies = append(pageOnlyCookies, c)
			}
		}
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath+"?t="+freshWinTicket, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range pageOnlyCookies {
			req.AddCookie(c)
		}
		req.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
		resp := do(t, req)
		setCookies := resp.Cookies()
		manifest := decodeBootstrapBody(t, resp)
		if manifest.Remote || !manifest.HostWindow || len(manifest.Backends) != 1 {
			t.Errorf("fresh window ticket with live paired+page cookies = %+v, want Remote=false HostWindow=true 1 backend", manifest)
		}
		plantedWindowCookie := false
		for _, c := range setCookies {
			if strings.HasPrefix(c.Name, windowCookiePrefix) {
				plantedWindowCookie = true
			}
		}
		if !plantedWindowCookie {
			t.Errorf("fresh window ticket did not issue a window cookie: %+v", setCookies)
		}
		// Second use of the same window ticket is spent -> paired cookie controls posture.
		replayReq, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath+"?t="+freshWinTicket, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range pageOnlyCookies {
			replayReq.AddCookie(c)
		}
		replayReq.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
		replayResp := do(t, replayReq)
		replayManifest := decodeBootstrapBody(t, replayResp)
		if !replayManifest.Remote || replayManifest.HostWindow {
			t.Errorf("replayed window ticket = %+v, want Remote=true HostWindow=false", replayManifest)
		}
	})

	t.Run("explicit launch Bearer token recovers local host on /pageurl despite ambient paired cookie", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+PageURLPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		req.AddCookie(&http.Cookie{Name: sessCookieName, Value: "paired-cred"})
		resp := do(t, req)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/pageurl with explicit Bearer token answered %d, want 200", resp.StatusCode)
		}
	})

	t.Run("explicit X-AO-Session (valid or empty) refused on /pageurl and attached routes even with ambient page cookie", func(t *testing.T) {
		paths := []string{
			PageURLPath,
			"/bootstrap/mini.json",
			"/ws/backend/mini",
			"/backend/mini/attachments/x",
		}
		for _, headerVal := range []string{"paired-cred", ""} {
			for _, p := range paths {
				req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+p, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range allHostCookies {
					req.AddCookie(c)
				}
				req.Header.Set(SessionCredentialHeader, headerVal)
				resp := do(t, req)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s with explicit X-AO-Session=%q + ambient page cookie answered %d, want 404", p, headerVal, resp.StatusCode)
				}
			}
		}
		if carrier.upgrades.Load() != 0 || carrier.transfers.Load() != 0 {
			t.Fatalf("attached carrier reached despite explicit X-AO-Session: upgrades=%d transfers=%d",
				carrier.upgrades.Load(), carrier.transfers.Load())
		}
	})
}

func mintTestWSTicket(t *testing.T, addr, cred string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+AuthTicketPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(SessionCredentialHeader, cred)
	resp := do(t, req)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint ws-ticket status = %d, want 200", resp.StatusCode)
	}
	var body struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode ws-ticket: %v", err)
	}
	if body.Ticket == "" {
		t.Fatal("empty ws-ticket")
	}
	return body.Ticket
}

// TestPairedSessionOnLoopbackHoldsRemoteTrustBoundary proves that a paired
// device session (LocalChannel: false) connecting over 127.0.0.1 NEVER
// receives host-present authority on any surface:
//   - ScopeHost RPC refused, even if stored scopes contain malformed "host"
//   - //ao:stepup RPC (non-Remote ClearPushSenderCredential) refused without
//     step-up token, admitted WITH step-up token (works in default and noremote)
//   - LocalOnly receiver unresolved (method_not_found)
//   - HostWindow is actually false (verified by running a ScopeSession RPC body
//     even when an ambient window cookie rides the upgrade)
//   - Retained AudienceLoopbackOnly/ScopeHost channel (HarnessForge) IS
//     replayed to a local host socket, and is withheld from ReplayBaseline,
//     explicit replay (drained past a granted marker), and live delivery on
//     the paired loopback socket
func TestPairedSessionOnLoopbackHoldsRemoteTrustBoundary(t *testing.T) {
	d := NewDispatcher()
	if _, err := d.Register(&pairedBoundaryStub{}, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register App: %v", err)
	}
	if _, err := d.Register(&localOnlyReceiver{}, RegisterOptions{Package: "main", TypeName: "Harness", LocalOnly: true}); err != nil {
		t.Fatalf("register LocalOnly: %v", err)
	}
	bus := NewEventBus(32)
	var stepUpChecks atomic.Int32
	srv, err := New(Config{
		Dispatcher:             d,
		EventBus:               bus,
		Token:                  "boundary-token",
		SessionRecheckInterval: time.Hour,
		StepUpProof: func(sessionID, token string) bool {
			stepUpChecks.Add(1)
			return sessionID == "paired-sess" && token == "valid-stepup"
		},
		Sessions: &testSessionAuthority{
			resolve: resolveViaRealCarrier,
			check: func(id string) SessionStatus {
				switch id {
				case "paired-sess":
					// Deliberately include malformed "host" and "session" tokens
					// to prove sessionScopeFilter strips non-grantable scopes.
					return SessionStatus{
						Scopes:       []string{string(ScopeThreadsRead), string(ScopeAccessAdmin), string(ScopeHost), string(ScopeSession)},
						LocalChannel: false,
					}
				case "local-sess":
					return SessionStatus{
						Scopes:       []string{string(ScopeThreadsRead), string(ScopeAccessAdmin)},
						LocalChannel: true,
					}
				default:
					return SessionStatus{Refusal: "unknown_session"}
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	srv.MarkReady()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	// Seed a RETAINED ScopeHost/AudienceLoopbackOnly event (HarnessForge) AND a
	// granted event (ProviderItemEvent) into the ring BEFORE connecting.
	if _, err := bus.Emit(eventchan.HarnessForge, map[string]any{"secret": "host-replay"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]any{"ok": "granted-replay"}); err != nil {
		t.Fatal(err)
	}

	// Obtain a genuine host-window cookie to prove it does NOT confer HostWindow
	// on a paired socket.
	winTicket, err := srv.MintWindowTicket()
	if err != nil {
		t.Fatal(err)
	}
	winResp := bootstrapWithTicket(t, srv.Addr(), winTicket)
	winCookies := winResp.Cookies()
	_ = winResp.Body.Close()
	cookieParts := make([]string, 0, len(winCookies))
	for _, c := range winCookies {
		cookieParts = append(cookieParts, c.Name+"="+c.Value)
	}
	windowCookieHeader := strings.Join(cookieParts, "; ")

	// POSITIVE BASELINE FIRST: genuine local host connection on 127.0.0.1
	// sees HarnessForge in ReplayBaseline, receives HarnessForge on explicit
	// replay, calls ScopeHost + LocalOnly, and observes HostWindow=true.
	localConn, _, err := websocket.Dial(context.Background(),
		"ws://"+srv.Addr()+WSPath+"?token=boundary-token",
		&websocket.DialOptions{HTTPHeader: http.Header{
			SessionCredentialHeader: []string{"local-cred"},
			"Cookie":                []string{windowCookieHeader},
		}})
	if err != nil {
		t.Fatalf("dial local ws: %v", err)
	}
	t.Cleanup(func() { _ = localConn.Close(websocket.StatusNormalClosure, "") })

	var localHello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, localConn), &localHello); err != nil {
		t.Fatalf("unmarshal local hello: %v", err)
	}
	if seq, ok := localHello.ReplayBaseline[string(eventchan.HarnessForge)]; !ok || seq == 0 {
		t.Fatalf("local host ReplayBaseline missing retained %s: %+v", eventchan.HarnessForge, localHello.ReplayBaseline)
	}
	// Prove local host replay actually delivers the retained HarnessForge event.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	localReplay, _ := json.Marshal(ClientFrame{
		Type:             frameTypeReplay,
		LastSeqByChannel: map[string]uint64{string(eventchan.HarnessForge): 0},
	})
	if err := localConn.Write(ctx, websocket.MessageText, localReplay); err != nil {
		t.Fatalf("write local replay: %v", err)
	}
	sawLocalForgeReplay := false
	for !sawLocalForgeReplay {
		_, data, err := localConn.Read(ctx)
		if err != nil {
			t.Fatalf("read local replay: %v", err)
		}
		var probe struct {
			Channel string  `json:"channel"`
			Events  []Event `json:"events"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			continue
		}
		if probe.Channel == string(eventchan.HarnessForge) {
			sawLocalForgeReplay = true
		}
		for _, ev := range probe.Events {
			if ev.Channel == string(eventchan.HarnessForge) {
				sawLocalForgeReplay = true
			}
		}
	}
	if resp := callRPC(t, localConn, "ForgetTailnetNode"); resp.Error != nil {
		t.Fatalf("local host ForgetTailnetNode refused: %+v", resp.Error)
	}
	if resp := callRPC(t, localConn, "Ping"); resp.Error != nil {
		t.Fatalf("local host LocalOnly Ping refused: %+v", resp.Error)
	}
	localDevResp := callRPC(t, localConn, "GetDeviceName")
	if localDevResp.Error != nil {
		t.Fatalf("local host GetDeviceName refused: %+v", localDevResp.Error)
	}
	var localIdentity string
	if err := json.Unmarshal(localDevResp.Result, &localIdentity); err != nil || localIdentity != "local-sess|host-window" {
		t.Fatalf("local host GetDeviceName = %q (%v), want local-sess|host-window", localIdentity, err)
	}

	// NOW TEST THE PAIRED LOOPBACK SOCKET (with ambient host-window cookie!).
	pairedTicket := mintTestWSTicket(t, srv.Addr(), "paired-cred")
	conn, _, err := websocket.Dial(context.Background(),
		"ws://"+srv.Addr()+WSPath+"?"+WSTicketParam+"="+pairedTicket,
		&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{windowCookieHeader}}})
	if err != nil {
		t.Fatalf("dial paired ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })

	// 1. Hello ReplayBaseline must NOT include HarnessForge.
	var hello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, conn), &hello); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if _, leaked := hello.ReplayBaseline[string(eventchan.HarnessForge)]; leaked {
		t.Fatalf("hello ReplayBaseline leaked host-only channel %s: %+v", eventchan.HarnessForge, hello.ReplayBaseline)
	}
	if _, ok := hello.ReplayBaseline[string(eventchan.ProviderItemEvent)]; !ok {
		t.Fatalf("hello ReplayBaseline missing granted channel %s: %+v", eventchan.ProviderItemEvent, hello.ReplayBaseline)
	}

	// 2. Normal granted RPC succeeds, and ScopeSession GetDeviceName executes
	//    and proves HostWindow is ACTUALLY false despite the ambient window cookie.
	if resp := callRPC(t, conn, "ListThreads"); resp.Error != nil {
		t.Fatalf("ListThreads refused: %+v", resp.Error)
	}
	devResp := callRPC(t, conn, "GetDeviceName")
	if devResp.Error != nil {
		t.Fatalf("GetDeviceName refused: %+v", devResp.Error)
	}
	var pairedIdentity string
	if err := json.Unmarshal(devResp.Result, &pairedIdentity); err != nil || pairedIdentity != "paired-sess|not-host-window" {
		t.Fatalf("paired loopback GetDeviceName = %q (%v), want paired-sess|not-host-window", pairedIdentity, err)
	}

	// 3. ScopeHost RPC is refused even with malformed "host" in stored scopes.
	hostRefused := callRPC(t, conn, "ForgetTailnetNode")
	if hostRefused.Error == nil || hostRefused.Error.Code != ErrCodeScopeRequired || hostRefused.Error.Scope != string(ScopeHost) {
		t.Fatalf("ForgetTailnetNode = %+v, want scope_required/host", hostRefused.Error)
	}

	// 4. LocalOnly receiver is invisible (method_not_found).
	localOnlyRefused := callRPC(t, conn, "Ping")
	if localOnlyRefused.Error == nil || localOnlyRefused.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("LocalOnly Ping = %+v, want method_not_found", localOnlyRefused.Error)
	}

	// 5. //ao:stepup RPC (non-Remote ClearPushSenderCredential) is refused
	//    without a step-up token, and admitted WITH one.
	stepUpRefused := callRPC(t, conn, "ClearPushSenderCredential")
	if stepUpRefused.Error == nil || stepUpRefused.Error.Code != ErrCodeStepUpRequired {
		t.Fatalf("ClearPushSenderCredential without step-up = %+v, want step_up_required", stepUpRefused.Error)
	}
	stepUpReq, err := json.Marshal(ClientFrame{
		Type:        frameTypeRPC,
		ID:          "stepup-1",
		Method:      "ClearPushSenderCredential",
		StepUpToken: "valid-stepup",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, stepUpReq); err != nil {
		t.Fatalf("write step-up call: %v", err)
	}
	var stepUpResp ServerFrame
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read step-up reply: %v", err)
		}
		var frame ServerFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		if frame.ID == "stepup-1" {
			stepUpResp = frame
			break
		}
	}
	if stepUpResp.Error != nil {
		t.Fatalf("ClearPushSenderCredential with valid step-up refused: %+v", stepUpResp.Error)
	}
	if stepUpChecks.Load() != 1 {
		t.Fatalf("stepUpProof checks = %d, want 1", stepUpChecks.Load())
	}

	// 6. Explicit replay requesting BOTH retained HarnessForge AND retained
	//    ProviderItemEvent: wait for the matching replay completion marker
	//    AND the retained ProviderItemEvent before testing live delivery, so
	//    a live marker can never preempt the replay assertion.
	replayReq, _ := json.Marshal(ClientFrame{
		Type: frameTypeReplay,
		ID:   "replay-1",
		LastSeqByChannel: map[string]uint64{
			string(eventchan.HarnessForge):      0,
			string(eventchan.ProviderItemEvent): 0,
		},
	})
	if err := conn.Write(ctx, websocket.MessageText, replayReq); err != nil {
		t.Fatalf("write replay: %v", err)
	}
	sawGrantedReplay := false
	sawReplayDone := false
	for !sawReplayDone {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read replay: %v", err)
		}
		if strings.Contains(string(data), string(eventchan.HarnessForge)) {
			t.Fatalf("replay leaked host-only channel %s: %s", eventchan.HarnessForge, string(data))
		}
		if strings.Contains(string(data), "granted-replay") {
			sawGrantedReplay = true
		}
		var frame ServerFrame
		if err := json.Unmarshal(data, &frame); err == nil && frame.Type == frameTypeReplay && frame.ID == "replay-1" {
			sawReplayDone = true
		}
	}
	if !sawGrantedReplay {
		t.Fatal("replay completed without delivering the retained granted ProviderItemEvent")
	}

	// 7. Live delivery after replay: host-only first, then a granted marker.
	if _, err := bus.Emit(eventchan.HarnessForge, map[string]any{"live": "secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]any{"live": "final-marker"}); err != nil {
		t.Fatal(err)
	}
	sawLiveMarker := false
	for !sawLiveMarker {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read live event: %v", err)
		}
		if strings.Contains(string(data), string(eventchan.HarnessForge)) {
			t.Fatalf("live delivery leaked host-only channel %s: %s", eventchan.HarnessForge, string(data))
		}
		if strings.Contains(string(data), "final-marker") {
			sawLiveMarker = true
		}
	}
}

// TestPairedSessionOnLoopbackEnforcesMaxRemoteConnLifetime isolates the
// lifetime cap from RPC checks so it cannot flake under load, and proves that
// a paired session on 127.0.0.1 is closed by MaxRemoteConnLifetime while a
// genuine LocalChannel: true session on 127.0.0.1 outlives the cap.
func TestPairedSessionOnLoopbackEnforcesMaxRemoteConnLifetime(t *testing.T) {
	d := NewDispatcher()
	if _, err := d.Register(&pairedBoundaryStub{}, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register App: %v", err)
	}
	srv, err := New(Config{
		Dispatcher:             d,
		EventBus:               NewEventBus(8),
		Token:                  "lifetime-token",
		MaxRemoteConnLifetime:  120 * time.Millisecond,
		SessionRecheckInterval: time.Hour,
		Sessions: &testSessionAuthority{
			resolve: resolveViaRealCarrier,
			check: func(id string) SessionStatus {
				switch id {
				case "paired-sess":
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead)}, LocalChannel: false}
				case "local-sess":
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead)}, LocalChannel: true}
				default:
					return SessionStatus{Refusal: "unknown_session"}
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	srv.MarkReady()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	// Genuine LocalChannel: true loopback connection MUST NOT be closed by
	// MaxRemoteConnLifetime. It opens first, so by the time the paired
	// connection below reaches its cap this one has outlived the cap too.
	localConn, _, err := websocket.Dial(context.Background(),
		"ws://"+srv.Addr()+WSPath+"?token=lifetime-token",
		&websocket.DialOptions{HTTPHeader: http.Header{SessionCredentialHeader: []string{"local-cred"}}})
	if err != nil {
		t.Fatalf("dial local ws: %v", err)
	}
	defer func() { _ = localConn.Close(websocket.StatusNormalClosure, "") }()
	readFirstFrame(t, localConn) // hello

	// Paired loopback connection MUST close when MaxRemoteConnLifetime elapses.
	pairedTicket := mintTestWSTicket(t, srv.Addr(), "paired-cred")
	pairedConn, _, err := websocket.Dial(context.Background(),
		"ws://"+srv.Addr()+WSPath+"?"+WSTicketParam+"="+pairedTicket, nil)
	if err != nil {
		t.Fatalf("dial paired ws: %v", err)
	}
	defer func() { _ = pairedConn.Close(websocket.StatusNormalClosure, "") }()
	readFirstFrame(t, pairedConn) // hello

	if err := readUntilClosed(pairedConn); err == nil {
		t.Fatal("paired loopback connection outlived MaxRemoteConnLifetime")
	}
	waitForSessionConns(t, srv.SessionConns(), "paired-sess", 0)

	if srv.SessionConns().CountForSession("local-sess") != 1 {
		t.Fatalf("local host session dropped from SessionConns after MaxRemoteConnLifetime")
	}
	if resp := callRPC(t, localConn, "ListThreads"); resp.Error != nil {
		t.Fatalf("local host connection closed by MaxRemoteConnLifetime: %+v", resp.Error)
	}
}

// TestWSUpgradeMixedCarrierPrecedence exercises the full carrier precedence
// matrix on /ws using real port-qualified session cookies and SessionCredentials:
//   - paired ticket + local session cookie/header -> paired session wins
//   - local ticket + paired header -> local session wins
//   - spent / invalid / empty ?ticket= + valid fallback cookie/header -> 404
//   - valid explicit X-AO-Session header + valid local session cookie -> paired wins
//   - invalid / empty explicit X-AO-Session header + valid local session cookie -> 404
func TestWSUpgradeMixedCarrierPrecedence(t *testing.T) {
	d := NewDispatcher()
	if _, err := d.Register(&pairedBoundaryStub{}, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register App: %v", err)
	}
	srv, err := New(Config{
		Dispatcher:             d,
		EventBus:               NewEventBus(8),
		Token:                  "matrix-token",
		SessionRecheckInterval: time.Hour,
		Sessions: &testSessionAuthority{
			resolve: resolveViaRealCarrier,
			check: func(id string) SessionStatus {
				switch id {
				case "paired-sess":
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead)}, LocalChannel: false}
				case "local-sess":
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead)}, LocalChannel: true}
				default:
					return SessionStatus{Refusal: "unknown_session"}
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	srv.MarkReady()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	sessCookie := sessionCookieName(srv.Addr()) + "=local-cred"

	dialAndInspect := func(t *testing.T, rawURL string, hdr http.Header) (sessionID string, hostAllowed bool) {
		t.Helper()
		conn, _, err := websocket.Dial(context.Background(), rawURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("dial %s: %v", rawURL, err)
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		readFirstFrame(t, conn)
		devResp := callRPC(t, conn, "GetDeviceName")
		if devResp.Error != nil {
			t.Fatalf("GetDeviceName: %+v", devResp.Error)
		}
		var ident string
		if err := json.Unmarshal(devResp.Result, &ident); err != nil {
			t.Fatalf("unmarshal GetDeviceName: %v", err)
		}
		sessionID, _, _ = strings.Cut(ident, "|")
		hostResp := callRPC(t, conn, "ForgetTailnetNode")
		return sessionID, hostResp.Error == nil
	}

	t.Run("paired ticket wins over local session cookie and local header", func(t *testing.T) {
		ticket := mintTestWSTicket(t, srv.Addr(), "paired-cred")
		sid, hostOK := dialAndInspect(t,
			"ws://"+srv.Addr()+WSPath+"?"+WSTicketParam+"="+ticket,
			http.Header{
				"Cookie":                []string{sessCookie},
				SessionCredentialHeader: []string{"local-cred"},
			})
		if sid != "paired-sess" || hostOK {
			t.Fatalf("admitted=(%q, hostOK=%v), want (paired-sess, false)", sid, hostOK)
		}
	})

	t.Run("local ticket wins over paired header", func(t *testing.T) {
		ticket := mintTestWSTicket(t, srv.Addr(), "local-cred")
		sid, hostOK := dialAndInspect(t,
			"ws://"+srv.Addr()+WSPath+"?"+WSTicketParam+"="+ticket,
			http.Header{SessionCredentialHeader: []string{"paired-cred"}})
		if sid != "local-sess" || !hostOK {
			t.Fatalf("admitted=(%q, hostOK=%v), want (local-sess, true)", sid, hostOK)
		}
	})

	t.Run("spent, invalid, or empty ticket refuses without falling back to cookie or header", func(t *testing.T) {
		spent := mintTestWSTicket(t, srv.Addr(), "paired-cred")
		// Spend the ticket once.
		c, _, err := websocket.Dial(context.Background(), "ws://"+srv.Addr()+WSPath+"?"+WSTicketParam+"="+spent, nil)
		if err != nil {
			t.Fatalf("initial dial: %v", err)
		}
		_ = c.Close(websocket.StatusNormalClosure, "")

		for _, rawParam := range []string{
			WSTicketParam + "=" + spent,
			WSTicketParam + "=bogus-ticket",
			WSTicketParam + "=",
			WSTicketParam + "=%ZZ",
			"%74icket=%ZZ",
		} {
			_, resp, err := websocket.Dial(context.Background(),
				"ws://"+srv.Addr()+WSPath+"?token=matrix-token&"+rawParam,
				&websocket.DialOptions{HTTPHeader: http.Header{
					"Cookie":                []string{sessCookie},
					SessionCredentialHeader: []string{"local-cred"},
				}})
			if err == nil {
				t.Fatalf("param=%q upgraded instead of refusing", rawParam)
			}
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				t.Fatalf("param=%q status=%v, want 404", rawParam, resp)
			}
		}
	})

	t.Run("valid explicit paired header wins over local session cookie when no ticket", func(t *testing.T) {
		sid, hostOK := dialAndInspect(t,
			"ws://"+srv.Addr()+WSPath+"?token=matrix-token",
			http.Header{
				"Cookie":                []string{sessCookie},
				SessionCredentialHeader: []string{"paired-cred"},
			})
		if sid != "paired-sess" || hostOK {
			t.Fatalf("admitted=(%q, hostOK=%v), want (paired-sess, false)", sid, hostOK)
		}
	})

	t.Run("invalid or empty explicit header refuses without falling back to local session cookie", func(t *testing.T) {
		for _, badHdr := range []string{"bad-cred", ""} {
			_, resp, err := websocket.Dial(context.Background(),
				"ws://"+srv.Addr()+WSPath+"?token=matrix-token",
				&websocket.DialOptions{HTTPHeader: http.Header{
					"Cookie":                []string{sessCookie},
					SessionCredentialHeader: []string{badHdr},
				}})
			if err == nil {
				t.Fatalf("header=%q upgraded instead of refusing", badHdr)
			}
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				t.Fatalf("header=%q status=%v, want 404", badHdr, resp)
			}
		}
	})
}
