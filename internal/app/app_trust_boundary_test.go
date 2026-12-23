package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/network"
	"agent-overflow/internal/transport"

	"github.com/coder/websocket"
)

// TestPairedBrowserOnLoopbackCannotCrossHostBoundary wires the real App,
// identity.Sessions, SessionAuthority and transport.Server over 127.0.0.1
// (the same-host reverse proxy / tailscale serve topology) and verifies that
// a paired device-bound browser (full-access AND view-only) never inherits
// host-present authority on /bootstrap.json or /ws, while a genuine local
// process-bound session on 127.0.0.1 keeps full host authority.
func TestPairedBrowserOnLoopbackCannotCrossHostBoundary(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)

	app := identityApp(t)
	id, err := app.store.Identity()
	if err != nil {
		t.Fatalf("store identity: %v", err)
	}
	app.storeIdentity.Store(&id)

	dispatcher := transport.NewDispatcher()
	if _, err := dispatcher.Register(app, transport.RegisterOptions{
		Package:   "main",
		TypeName:  "App",
		AllowList: transport.NewMethodAllowList(),
	}); err != nil {
		t.Fatalf("register App: %v", err)
	}
	bus := transport.NewEventBus(32)
	app.SetEventBus(bus)

	srv, err := transport.New(transport.Config{
		Dispatcher: dispatcher,
		EventBus:   bus,
		Token:      "trust-boundary-launch-token",
		Sessions:   SessionAuthority(app),
		StepUpProof: func(sessionID, token string) bool {
			return StepUpProof(app, sessionID, token)
		},
		PageSessionCredential: func() string {
			return PageSessionCredential(app)
		},
		AuthEndpoints: AuthEndpoints(app),
	})
	if err != nil {
		t.Fatalf("transport.New: %v", err)
	}
	app.SetTransportServer(srv)
	AttachSessionConns(app, srv.SessionConns())
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	srv.MarkReady()
	srv.SetCanonicalHost("ao.example.test")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	state := app.identityState()
	pairBrowser := func(t *testing.T, scopes []identity.Scope, thumb string) (string, string) {
		t.Helper()
		link, err := state.sessions.MintPairingLink(identity.PairingRequest{
			UserID:       state.owner.ID,
			DeviceClass:  identity.DeviceBrowser,
			BindingClass: identity.BindingDeviceBound,
			Scopes:       scopes,
		})
		if err != nil {
			t.Fatalf("MintPairingLink: %v", err)
		}
		redemption, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
			Token:    link.Token,
			Proof:    identity.DeviceProof{Value: thumb},
			Label:    "Proxied Browser",
			Platform: "macos",
		})
		if reason.Refused() {
			t.Fatalf("RedeemPairing: %s", reason.Code())
		}
		if _, err := state.sessions.ConfirmPairing(link.Link.ID); err != nil {
			t.Fatalf("ConfirmPairing: %v", err)
		}
		return redemption.Tokens.SessionID, redemption.Tokens.Credential
	}

	fullSessID, fullCred := pairBrowser(t, identity.Scopes, "thumb-full-loopback")
	_, viewCred := pairBrowser(t, []identity.Scope{identity.ScopeThreadsRead}, "thumb-view-loopback")

	callOverWS := func(t *testing.T, conn *websocket.Conn, id, method string, params ...any) transport.ServerFrame {
		t.Helper()
		rawParams := make([]json.RawMessage, len(params))
		for i, p := range params {
			b, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			rawParams[i] = b
		}
		req, err := json.Marshal(transport.ClientFrame{
			Type:   "rpc",
			ID:     id,
			Method: method,
			Params: rawParams,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("read %s: %v", method, err)
			}
			var frame transport.ServerFrame
			if err := json.Unmarshal(data, &frame); err != nil {
				continue
			}
			if frame.ID == id {
				return frame
			}
		}
	}

	dialWithSession := func(t *testing.T, cred, deviceProof string) *websocket.Conn {
		t.Helper()
		// Mint a single-use ws-ticket over 127.0.0.1 using X-AO-Session.
		req, err := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+transport.AuthTicketPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(transport.SessionCredentialHeader, cred)
		if deviceProof != "" {
			req.Header.Set(transport.DeviceKeyHeader, deviceProof)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("ws-ticket: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ws-ticket status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Ticket string `json:"ticket"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode ws-ticket: %v", err)
		}
		conn, _, err := websocket.Dial(context.Background(),
			"ws://"+srv.Addr()+transport.WSPath+"?"+transport.WSTicketParam+"="+body.Ticket, nil)
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
		// Drain initial hello frame.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("read hello: %v", err)
		}
		return conn
	}

	// 1. /bootstrap.json over 127.0.0.1 with paired browser credential reports Remote: true.
	bsReq, err := http.NewRequest(http.MethodGet, "http://"+srv.Addr()+transport.BootstrapPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	bsReq.Header.Set(transport.SessionCredentialHeader, fullCred)
	bsReq.Header.Set(transport.DeviceKeyHeader, "thumb-full-loopback")
	bsResp, err := http.DefaultClient.Do(bsReq)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	var bsBody struct {
		Remote     bool `json:"remote"`
		HostWindow bool `json:"hostWindow"`
	}
	if err := json.NewDecoder(bsResp.Body).Decode(&bsBody); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	_ = bsResp.Body.Close()
	if !bsBody.Remote || bsBody.HostWindow {
		t.Fatalf("paired browser bootstrap on 127.0.0.1 = %+v, want Remote=true HostWindow=false", bsBody)
	}

	// 2. Full-access paired browser over 127.0.0.1 WS:
	fullConn := dialWithSession(t, fullCred, "thumb-full-loopback")

	// 2a. GetNetworkSettings succeeds (access:admin) but withholds launch Token.
	netResp := callOverWS(t, fullConn, "net-1", "GetNetworkSettings")
	if netResp.Error != nil {
		t.Fatalf("GetNetworkSettings refused: %+v", netResp.Error)
	}
	var netSettings network.Settings
	if err := json.Unmarshal(netResp.Result, &netSettings); err != nil {
		t.Fatalf("unmarshal network.Settings: %v", err)
	}
	if netSettings.Token != "" {
		t.Fatalf("paired browser on 127.0.0.1 received launch Token %q, want empty", netSettings.Token)
	}

	// 2b. ScopeHost RPC (ForgetTailnetNode) is refused with scope_required/host.
	hostResp := callOverWS(t, fullConn, "host-1", "ForgetTailnetNode")
	if hostResp.Error == nil || hostResp.Error.Code != transport.ErrCodeScopeRequired || hostResp.Error.Scope != string(transport.ScopeHost) {
		t.Fatalf("ForgetTailnetNode = %+v, want scope_required/host", hostResp.Error)
	}

	// 2c. //ao:stepup RPCs (MintDevicePairing, SetNetworkSettings, BeginPasskeyRegistration)
	//     are ALL refused with step_up_required.
	stepUpCalls := []struct {
		id     string
		method string
		params []any
	}{
		{"su-1", "MintDevicePairing", []any{"browser", "full"}},
		{"su-2", "SetNetworkSettings", []any{network.Settings{BindAll: true}}},
		{"su-3", "BeginPasskeyRegistration", []any{"Proxied"}},
	}
	for _, tc := range stepUpCalls {
		resp := callOverWS(t, fullConn, tc.id, tc.method, tc.params...)
		if resp.Error == nil || resp.Error.Code != transport.ErrCodeStepUpRequired {
			t.Errorf("%s on loopback paired browser = %+v, want step_up_required", tc.method, resp.Error)
		}
	}

	//     A host-tier setting is not one of them: this session has a terminal here.
	if resp := callOverWS(t, fullConn, "set-1", "UpdateSettings", map[string]any{"retention": map[string]any{}}); resp.Error != nil {
		t.Errorf("host-tier UpdateSettings from a full-access paired browser = %+v, want it saved", resp.Error)
	}

	// 2d. ConfirmDevicePairing from the paired browser over 127.0.0.1 succeeds
	//     as access:admin, but MUST NOT grant a passkey enrollment permit.
	setupInvite, err := app.MintPasskeySetupPairing(context.Background(), "ao.example.test")
	if err != nil {
		t.Fatalf("MintPasskeySetupPairing: %v", err)
	}
	_, encoded, _ := strings.Cut(setupInvite.URL, pairingFragmentPrefix)
	payload, err := identity.DecodePairingPayload(encoded)
	if err != nil {
		t.Fatalf("DecodePairingPayload: %v", err)
	}
	targetRedemption, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
		Token: payload.Token, Proof: identity.DeviceProof{Value: "thumb-confirm-target"}, Label: "Target", Platform: "ios",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing target: %s", reason.Code())
	}
	confirmResp := callOverWS(t, fullConn, "confirm-1", "ConfirmDevicePairing", targetRedemption.PairingID)
	if confirmResp.Error != nil {
		t.Fatalf("ConfirmDevicePairing refused: %+v", confirmResp.Error)
	}
	if state.sessions.HasPasskeyEnrollmentPermit(targetRedemption.Tokens.SessionID) {
		t.Fatal("ConfirmDevicePairing from loopback paired browser granted a passkey enrollment permit")
	}

	// 2e. Confirm SessionAuthority reports LocalChannel=false for fullSessID and
	//     LocalChannel=true for the local process-bound session.
	if SessionAuthority(app).Check(fullSessID).LocalChannel {
		t.Fatal("paired device-bound session reported LocalChannel=true")
	}
	if !SessionAuthority(app).Check(localChannelSession(t, app).ID).LocalChannel {
		t.Fatal("local process-bound session reported LocalChannel=false")
	}

	// 3. View-only paired browser over 127.0.0.1 WS cannot reach access:admin
	//    or ScopeHost methods either.
	viewConn := dialWithSession(t, viewCred, "thumb-view-loopback")
	viewNet := callOverWS(t, viewConn, "view-1", "GetNetworkSettings")
	if viewNet.Error == nil || viewNet.Error.Code != transport.ErrCodeScopeRequired {
		t.Fatalf("view-only GetNetworkSettings = %+v, want scope_required", viewNet.Error)
	}
	viewHost := callOverWS(t, viewConn, "view-2", "ForgetTailnetNode")
	if viewHost.Error == nil || viewHost.Error.Code != transport.ErrCodeScopeRequired || viewHost.Error.Scope != string(transport.ScopeHost) {
		t.Fatalf("view-only ForgetTailnetNode = %+v, want scope_required/host", viewHost.Error)
	}

	// 4. Genuine local process-bound session on 127.0.0.1 keeps full host authority:
	//    GetNetworkSettings returns the launch Token, and MintDevicePairing succeeds
	//    without a passkey step-up token.
	localConn := dialWithSession(t, PageSessionCredential(app), "")
	localNet := callOverWS(t, localConn, "local-1", "GetNetworkSettings")
	if localNet.Error != nil {
		t.Fatalf("local GetNetworkSettings refused: %+v", localNet.Error)
	}
	var localNetSettings network.Settings
	if err := json.Unmarshal(localNet.Result, &localNetSettings); err != nil {
		t.Fatalf("unmarshal local network.Settings: %v", err)
	}
	if localNetSettings.Token != "trust-boundary-launch-token" {
		t.Fatalf("local GetNetworkSettings Token = %q, want launch token", localNetSettings.Token)
	}
	localMint := callOverWS(t, localConn, "local-2", "MintDevicePairing", "browser", "full")
	if localMint.Error != nil {
		t.Fatalf("local MintDevicePairing refused: %+v", localMint.Error)
	}
}
