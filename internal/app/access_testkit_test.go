package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/transport"

	"github.com/coder/websocket"
)

// accessApp is identityApp plus the two things the device-access surface
// reads outside the session core: a running transport (for the page URL a
// pairing link points at, and the live connection counts) and the store's
// published backend identity (which every minted payload names).
func accessApp(t *testing.T) *App {
	t.Helper()
	app := identityApp(t)
	app.SetTransportServer(startTestTransportServer(t))
	id, err := app.store.Identity()
	if err != nil {
		t.Fatalf("store identity: %v", err)
	}
	app.storeIdentity.Store(&id)
	return app
}

// startLiveSessionServer constructs and starts a real transport.Server wired
// to app's SessionAuthority, AuthEndpoints, and SessionConns registry so
// revocation tests verify real WebSocket closure through transport.SessionConns.
func startLiveSessionServer(t *testing.T, app *App) *transport.Server {
	t.Helper()
	srv, err := transport.New(transport.Config{
		Dispatcher: transport.NewDispatcher(),
		EventBus:   transport.NewEventBus(8),
		Token:      "test-live-session-token",
		Sessions:   SessionAuthority(app),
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
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

// dialPairedSessionSocket mints a single-use dial ticket on srv for the given
// session credential and upgrades a real WebSocket carrying that session,
// draining the initial hello frame so the connection is registered in
// srv.SessionConns before returning.
func dialPairedSessionSocket(t *testing.T, srv *transport.Server, credential, thumbprint string) *websocket.Conn {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+transport.AuthTicketPath, nil)
	if err != nil {
		t.Fatalf("new ticket request: %v", err)
	}
	req.Header.Set(transport.SessionCredentialHeader, credential)
	if thumbprint != "" {
		req.Header.Set(transport.DeviceKeyHeader, thumbprint)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", transport.AuthTicketPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s status = %d, want 200", transport.AuthTicketPath, resp.StatusCode)
	}
	var body struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode ticket response: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(
		ctx,
		"ws://"+srv.Addr()+transport.WSPath+"?"+transport.WSTicketParam+"="+body.Ticket,
		nil,
	)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read hello frame: %v", err)
	}
	return conn
}

// assertSessionSocketClosed verifies that the server force-closes a live
// WebSocket promptly after its session or device is revoked. Checking
// ctx.Err() before err is essential: coder/websocket returns an error on
// deadline expiry too, so accepting every Read error would pass vacuously if
// the server left the socket open.
func assertSessionSocketClosed(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if ctx.Err() != nil {
			t.Fatalf("revoked session socket stayed open past deadline: %v", err)
		}
		if err != nil {
			return
		}
	}
}

// findDevice picks one device out of an overview by label.
func findDevice(t *testing.T, overview AccessOverview, label string) AccessDevice {
	t.Helper()
	for _, device := range overview.Devices {
		if device.Label == label {
			return device
		}
	}
	t.Fatalf("no device labelled %q in %d rows", label, len(overview.Devices))
	return AccessDevice{}
}

// mintLink mints through the RPC and returns the link id plus the token
// the payload carries, which is what a redeeming device presents.
func mintLink(t *testing.T, app *App, class identity.DeviceClass) (linkID, token string) {
	t.Helper()
	invite, err := app.MintDevicePairing(string(class), "")
	if err != nil {
		t.Fatalf("MintDevicePairing(%s): %v", class, err)
	}
	_, encoded, found := strings.Cut(invite.URL, pairingFragmentPrefix)
	if !found {
		t.Fatalf("the invite URL carries no pairing fragment: %s", invite.URL)
	}
	payload, err := identity.DecodePairingPayload(encoded)
	if err != nil {
		t.Fatalf("decode the pairing payload: %v", err)
	}
	return invite.LinkID, payload.Token
}

// redeem presents a link the way the device side does.
func redeem(t *testing.T, app *App, token, label, thumbprint string) identity.Redemption {
	t.Helper()
	redemption, reason := app.identityState().sessions.RedeemPairing(identity.RedemptionRequest{
		Token: token, Proof: identity.DeviceProof{Value: thumbprint}, Label: label, Platform: "linux",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason.Code())
	}
	return redemption
}

// mintSessionFor issues a second session on an EXISTING device row.
func mintSessionFor(t *testing.T, app *App, device store.Device) store.Session {
	t.Helper()
	scopes := make([]string, 0, len(identity.Scopes))
	for _, scope := range identity.Scopes {
		scopes = append(scopes, string(scope))
	}
	return storetest.LiveSession(t, app.store, device, scopes, time.Hour)
}

// pairSessionWithScopes mints a device session holding exactly scopes, so a
// test can name the one grant it is about instead of the whole set.
func pairSessionWithScopes(t *testing.T, app *App, thumbprint string, scopes []identity.Scope) store.Session {
	t.Helper()
	state := app.identityState()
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
		Token: link.Token, Proof: identity.DeviceProof{Value: thumbprint}, Label: "a browser", Platform: "linux",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason.Code())
	}
	if _, err := state.sessions.ConfirmPairing(link.Link.ID); err != nil {
		t.Fatalf("ConfirmPairing: %v", err)
	}
	session, err := app.store.GetSession(redemption.Tokens.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return session
}

// callFrom is the ctx a bound method sees when the transport dispatched it
// on a connection carrying sessionID: the connection's principal, plus
// what the transport resolved this ONE call to have proved.
func callFrom(sessionID string, hostPresent bool) context.Context {
	ctx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{
		SessionID: sessionID,
	})
	return transport.WithCallerProof(ctx, transport.CallerProof{HostPresent: hostPresent})
}

// callSteppedUp is the same ctx for a call whose step-up was proved by a
// spent passkey token rather than by standing at the machine — the remote
// owner's path, which host presence alone can never produce.
func callSteppedUp(sessionID string) context.Context {
	ctx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{
		SessionID: sessionID,
	})
	return transport.WithCallerProof(ctx, transport.CallerProof{StepUp: true})
}

// wantScopeRefusal asserts err is the typed refusal naming scope.
func wantScopeRefusal(t *testing.T, err error, scope transport.Scope) {
	t.Helper()
	if err == nil {
		t.Fatalf("call was admitted, want a %s refusal", scope)
	}
	frame, ok := transport.AuthzFrame(err)
	if !ok {
		t.Fatalf("err = %v, want a typed authorization refusal", err)
	}
	if frame.Code != transport.ErrCodeScopeRequired {
		t.Errorf("code = %q, want %q", frame.Code, transport.ErrCodeScopeRequired)
	}
	if frame.Scope != string(scope) {
		t.Errorf("scope = %q, want %q", frame.Scope, scope)
	}
}
