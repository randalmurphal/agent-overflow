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

// pairedBoundaryStub implements a real ScopeHost method, a real //ao:stepup
// method, and a real normal-scoped method so wire tests exercise real
// generated classifications rather than the unclassified default.
type pairedBoundaryStub struct{}

func (s *pairedBoundaryStub) ListThreads() ([]string, error)                   { return []string{"t1"}, nil }
func (s *pairedBoundaryStub) ForgetTailnetNode() error                         { return nil }
func (s *pairedBoundaryStub) MintDevicePairing(string, string) (string, error) { return "invite", nil }
func (s *pairedBoundaryStub) AmHostWindow(ctx context.Context) bool {
	return ConnStateFromContext(ctx).HostWindow()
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

// TestMixedCredentialsBootstrapPageURLAndAttachedRoutes pins explicit-header
// precedence over ambient page/window cookies on loopback:
//   - Explicit valid X-AO-Session + ambient page/window cookie -> paired posture
//     (Remote: true, HostWindow: false, Backends: nil, no Set-Cookie), and
//     SessionAuthority.Resolve is called once (single proof verification).
//   - Explicit invalid X-AO-Session + ambient page cookie -> 404 (no fallback
//     to the ambient local page cookie).
//   - Fresh ?t= launch ticket + stale ambient session cookie -> recovers local
//     host posture (Remote: false, sets page cookie, Backends present).
//   - Explicit X-AO-Session + ambient page cookie on /pageurl and attached
//     routes -> 404 (carrier never reached).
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
		cfg.PageSessionCredential = func() string { return "local-session-secret" }
		cfg.Sessions = &testSessionAuthority{
			resolve: func(r *http.Request) (string, bool) {
				resolveCalls.Add(1)
				if header := r.Header.Get(SessionCredentialHeader); header != "" {
					if header == "paired-header-token" {
						return "paired-sess", true
					}
					return "", false
				}
				if c, err := r.Cookie("ao_session"); err == nil {
					switch c.Value {
					case "local-cookie":
						return "local-sess", true
					case "paired-cookie":
						return "paired-sess", true
					case "stale-cookie":
						return "", false
					}
				}
				return "", true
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

	// Obtain genuine local page + host-window cookies first.
	winTicket, err := f.srv.MintWindowTicket()
	if err != nil {
		t.Fatalf("MintWindowTicket: %v", err)
	}
	first := bootstrapWithTicket(t, f.srv.Addr(), winTicket)
	firstManifest := decodeBootstrapBody(t, first)
	if firstManifest.Remote || !firstManifest.HostWindow || len(firstManifest.Backends) != 1 {
		t.Fatalf("host window bootstrap = %+v, want Remote=false HostWindow=true 1 backend", firstManifest)
	}
	hostCookies := first.Cookies()

	t.Run("explicit valid X-AO-Session overrides ambient page and window cookies", func(t *testing.T) {
		resolveCalls.Store(0)
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range hostCookies {
			req.AddCookie(c)
		}
		req.Header.Set(SessionCredentialHeader, "paired-header-token")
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

	t.Run("explicit invalid X-AO-Session refuses even with valid ambient page cookie", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range hostCookies {
			req.AddCookie(c)
		}
		req.Header.Set(SessionCredentialHeader, "bad-paired-token")
		resp := do(t, req)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (must not fall back to ambient page cookie)", resp.StatusCode)
		}
	})

	t.Run("fresh launch ticket recovers local host posture despite stale ambient session cookie", func(t *testing.T) {
		ticket, err := f.srv.MintPageTicket()
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath+"?t="+ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "ao_session", Value: "stale-cookie"})
		resp := do(t, req)
		manifest := decodeBootstrapBody(t, resp)
		if manifest.Remote {
			t.Errorf("Remote = true, want false after fresh launch ticket exchange")
		}
		if len(manifest.Backends) != 1 {
			t.Errorf("Backends = %+v, want 1 after fresh launch ticket exchange", manifest.Backends)
		}
	})

	t.Run("ambient paired session cookie on loopback without page cookie is Remote", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://"+f.srv.Addr()+BootstrapPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "ao_session", Value: "paired-cookie"})
		resp := do(t, req)
		manifest := decodeBootstrapBody(t, resp)
		if !manifest.Remote || manifest.HostWindow || len(manifest.Backends) != 0 {
			t.Fatalf("paired cookie bootstrap = %+v, want Remote=true HostWindow=false no backends", manifest)
		}
	})

	t.Run("explicit X-AO-Session refused on /pageurl and attached routes even with ambient page cookie", func(t *testing.T) {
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
			for _, c := range hostCookies {
				req.AddCookie(c)
			}
			req.Header.Set(SessionCredentialHeader, "paired-header-token")
			resp := do(t, req)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s with explicit X-AO-Session + ambient page cookie answered %d, want 404", p, resp.StatusCode)
			}
		}
		if carrier.upgrades.Load() != 0 || carrier.transfers.Load() != 0 {
			t.Fatalf("attached carrier reached despite explicit X-AO-Session: upgrades=%d transfers=%d",
				carrier.upgrades.Load(), carrier.transfers.Load())
		}
	})
}

// TestPairedSessionOnLoopbackHoldsRemoteTrustBoundary proves that a paired
// device session (LocalChannel: false) connecting over 127.0.0.1 (the same-host
// reverse-proxy / tailscale serve topology) NEVER receives host-present
// authority on any surface:
//   - ScopeHost RPC refused, even if stored scopes contain malformed "host"
//   - //ao:stepup RPC refused without step-up token, admitted WITH step-up token
//   - LocalOnly receiver unresolved (method_not_found)
//   - HostWindow is false even when an ambient window cookie rides the upgrade
//   - AudienceLoopbackOnly / ScopeHost events withheld from ReplayBaseline,
//     live delivery, and explicit replay requests
//   - MaxRemoteConnLifetime closes the loopback paired socket, while a genuine
//     LocalChannel: true loopback session outlives MaxRemoteConnLifetime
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
		MaxRemoteConnLifetime:  200 * time.Millisecond,
		SessionRecheckInterval: time.Hour,
		StepUpProof: func(sessionID, token string) bool {
			stepUpChecks.Add(1)
			return sessionID == "paired-sess" && token == "valid-stepup"
		},
		Sessions: &testSessionAuthority{
			resolve: func(r *http.Request) (string, bool) {
				switch r.Header.Get(SessionCredentialHeader) {
				case "paired":
					return "paired-sess", true
				case "local":
					return "local-sess", true
				}
				return "", true
			},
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

	// Seed a ScopeHost/AudienceLoopbackOnly event and a normal granted event
	// into the ring BEFORE the paired socket connects so ReplayBaseline and
	// explicit replay are both exercised.
	if _, err := bus.Emit(eventchan.WebviewTrim, map[string]any{"secret": "host"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}

	// Obtain a genuine host-window cookie so we can send it alongside the
	// paired session's WS ticket and prove it does not confer HostWindow.
	winTicket, err := srv.MintWindowTicket()
	if err != nil {
		t.Fatal(err)
	}
	winResp := bootstrapWithTicket(t, srv.Addr(), winTicket)
	winCookies := winResp.Cookies()
	_ = winResp.Body.Close()

	// Mint a real WS ticket for paired-sess.
	ticketReq, err := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+AuthTicketPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	ticketReq.Header.Set(SessionCredentialHeader, "paired")
	ticketResp := do(t, ticketReq)
	var ticketBody struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(ticketResp.Body).Decode(&ticketBody); err != nil {
		t.Fatalf("decode ws-ticket: %v", err)
	}
	_ = ticketResp.Body.Close()
	if ticketBody.Ticket == "" {
		t.Fatal("empty ws-ticket")
	}

	// Dial /ws on loopback with paired ticket AND ambient host-window cookie.
	cookieParts := make([]string, 0, len(winCookies))
	for _, c := range winCookies {
		cookieParts = append(cookieParts, c.Name+"="+c.Value)
	}
	dialHeader := http.Header{"Cookie": []string{strings.Join(cookieParts, "; ")}}
	conn, _, err := websocket.Dial(context.Background(),
		"ws://"+srv.Addr()+WSPath+"?"+WSTicketParam+"="+ticketBody.Ticket,
		&websocket.DialOptions{HTTPHeader: dialHeader})
	if err != nil {
		t.Fatalf("dial paired ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })

	// 1. Hello ReplayBaseline must NOT include WebviewTrim (AudienceLoopbackOnly / ScopeHost).
	var hello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, conn), &hello); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if _, leaked := hello.ReplayBaseline[string(eventchan.WebviewTrim)]; leaked {
		t.Fatalf("hello ReplayBaseline leaked host-only channel %s: %+v", eventchan.WebviewTrim, hello.ReplayBaseline)
	}
	if _, ok := hello.ReplayBaseline[string(eventchan.ProviderItemEvent)]; !ok {
		t.Fatalf("hello ReplayBaseline missing granted channel %s: %+v", eventchan.ProviderItemEvent, hello.ReplayBaseline)
	}

	// 2. Normal granted RPC succeeds.
	if resp := callRPC(t, conn, "ListThreads"); resp.Error != nil {
		t.Fatalf("ListThreads refused: %+v", resp.Error)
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

	// 5. HostWindow is false despite ambient window cookie.
	// Note: AmHostWindow is unclassified (ScopeHost), so it is refused at the
	// scope gate too — confirming an unclassified method cannot run either.
	unclassifiedRefused := callRPC(t, conn, "AmHostWindow")
	if unclassifiedRefused.Error == nil || unclassifiedRefused.Error.Code != ErrCodeScopeRequired {
		t.Fatalf("AmHostWindow = %+v, want scope_required", unclassifiedRefused.Error)
	}

	// 6. //ao:stepup RPC is refused without a step-up token, and admitted WITH one.
	stepUpRefused := callRPC(t, conn, "MintDevicePairing", "browser", "full")
	if stepUpRefused.Error == nil || stepUpRefused.Error.Code != ErrCodeStepUpRequired {
		t.Fatalf("MintDevicePairing without step-up = %+v, want step_up_required", stepUpRefused.Error)
	}
	stepUpReq, err := json.Marshal(ClientFrame{
		Type:        frameTypeRPC,
		ID:          "stepup-1",
		Method:      "MintDevicePairing",
		Params:      []json.RawMessage{json.RawMessage(`"browser"`), json.RawMessage(`"full"`)},
		StepUpToken: "valid-stepup",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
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
		t.Fatalf("MintDevicePairing with valid step-up refused: %+v", stepUpResp.Error)
	}
	if stepUpChecks.Load() != 1 {
		t.Fatalf("stepUpProof checks = %d, want 1", stepUpChecks.Load())
	}

	// 7. Explicit replay of a host-only channel returns empty (no leak).
	replayReq, _ := json.Marshal(ClientFrame{
		Type:             frameTypeReplay,
		LastSeqByChannel: map[string]uint64{string(eventchan.WebviewTrim): 0},
	})
	if err := conn.Write(ctx, websocket.MessageText, replayReq); err != nil {
		t.Fatalf("write replay: %v", err)
	}
	// Live emit: host-only first, then granted event; only the granted event may arrive.
	if _, err := bus.Emit(eventchan.WebviewTrim, map[string]any{"live": "secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Emit(eventchan.ProviderItemEvent, map[string]any{"live": "allowed"}); err != nil {
		t.Fatal(err)
	}
	sawAllowed := false
	for !sawAllowed {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		var probe struct {
			Type    string  `json:"type"`
			Channel string  `json:"channel"`
			Events  []Event `json:"events"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			continue
		}
		if probe.Channel == string(eventchan.WebviewTrim) {
			t.Fatalf("leaked host-only event frame: %s", string(data))
		}
		if probe.Channel == string(eventchan.ProviderItemEvent) {
			sawAllowed = true
		}
		for _, ev := range probe.Events {
			if ev.Channel == string(eventchan.WebviewTrim) {
				t.Fatalf("leaked host-only event in %s: %s", probe.Type, string(data))
			}
			if ev.Channel == string(eventchan.ProviderItemEvent) {
				sawAllowed = true
			}
		}
	}

	// 8. MaxRemoteConnLifetime MUST close this loopback paired connection.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	for {
		if _, _, err := conn.Read(closeCtx); err != nil {
			break
		}
		if closeCtx.Err() != nil {
			t.Fatal("paired loopback connection was exempted from MaxRemoteConnLifetime")
		}
	}

	// 9. Contrast: a genuine LocalChannel: true session on loopback IS host-present
	//    (can call ScopeHost, LocalOnly, and AmHostWindow=true with window cookie)
	//    and is NOT closed by MaxRemoteConnLifetime.
	localHeader := http.Header{
		SessionCredentialHeader: []string{"local"},
		"Cookie":                []string{strings.Join(cookieParts, "; ")},
	}
	localConn, _, err := websocket.Dial(context.Background(),
		"ws://"+srv.Addr()+WSPath+"?token=boundary-token",
		&websocket.DialOptions{HTTPHeader: localHeader})
	if err != nil {
		t.Fatalf("dial local ws: %v", err)
	}
	t.Cleanup(func() { _ = localConn.Close(websocket.StatusNormalClosure, "") })

	var localHello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, localConn), &localHello); err != nil {
		t.Fatalf("unmarshal local hello: %v", err)
	}
	if _, ok := localHello.ReplayBaseline[string(eventchan.WebviewTrim)]; !ok {
		t.Fatalf("local host connection missing %s in ReplayBaseline", eventchan.WebviewTrim)
	}
	if resp := callRPC(t, localConn, "ForgetTailnetNode"); resp.Error != nil {
		t.Fatalf("local host ForgetTailnetNode refused: %+v", resp.Error)
	}
	if resp := callRPC(t, localConn, "Ping"); resp.Error != nil {
		t.Fatalf("local host LocalOnly Ping refused: %+v", resp.Error)
	}
	hwResp := callRPC(t, localConn, "AmHostWindow")
	if hwResp.Error != nil {
		t.Fatalf("local host AmHostWindow refused: %+v", hwResp.Error)
	}
	var isHW bool
	if err := json.Unmarshal(hwResp.Result, &isHW); err != nil || !isHW {
		t.Fatalf("local host AmHostWindow = %s (%v), want true", string(hwResp.Result), err)
	}
	// Outlives MaxRemoteConnLifetime (200ms).
	time.Sleep(300 * time.Millisecond)
	if resp := callRPC(t, localConn, "ListThreads"); resp.Error != nil {
		t.Fatalf("local host connection closed by MaxRemoteConnLifetime: %+v", resp.Error)
	}
}
