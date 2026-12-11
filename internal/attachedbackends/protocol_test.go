package attachedbackends

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/transport"
	"github.com/coder/websocket"
)

func seedPairedProtocolHost(t *testing.T, peerID string, handler http.Handler) (*Manager, *httptest.Server) {
	t.Helper()
	remotetest.Require(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	m, dir := newManager(t)
	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery:    &legacy,
		BackendID:          peerID,
		BackendName:        "Nexus",
		Endpoint:           srv.URL,
		SessionID:          "sess-1",
		Credential:         "tok-1",
		ExpiresAtMs:        time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret:      "ref-1",
		RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
		Scopes:             []string{string(transport.ScopeAccessAdmin)},
		OwnDevice:          true,
	})
	return m, srv
}

func TestProtocolMismatchClassifiedViaHealthzBeforeTicketAndRecovers(t *testing.T) {
	origMin, origMax, origNow := protoProbeRetryMin, protoProbeRetryMax, probeNow
	t.Cleanup(func() {
		protoProbeRetryMin, protoProbeRetryMax, probeNow = origMin, origMax, origNow
	})
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	probeNow = func() time.Time { return now }
	protoProbeRetryMin = 5 * time.Second
	protoProbeRetryMax = 30 * time.Second

	peerID := entityid.New()
	var peerProto atomic.Int32
	peerProto.Store(1) // v0.0.22 peer
	var healthHits, ticketHits, wsHits atomic.Int32

	m, _ := seedPairedProtocolHost(t, peerID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			healthHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(transport.Health{
				Version:         "v0.0.22",
				BackendID:       peerID,
				ProtocolVersion: int(peerProto.Load()),
			})
		case "/auth/ticket":
			ticketHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"ticket": "t-1"})
		case "/ws":
			wsHits.Add(1)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			hello, _ := json.Marshal(map[string]any{
				"type":            "hello",
				"protocolVersion": int(peerProto.Load()),
				"backendId":       peerID,
				"backendName":     "Nexus",
				"launchId":        "launch-1",
				"capabilities":    []string{transport.CapabilityRemoteCommands},
			})
			_ = conn.Write(r.Context(), websocket.MessageText, hello)
			_, reqBytes, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(reqBytes, &req)
			resp, _ := json.Marshal(map[string]any{"type": "rpc", "id": req.ID, "result": []any{}})
			_ = conn.Write(r.Context(), websocket.MessageText, resp)
		default:
			http.NotFound(w, r)
		}
	}))

	// Local expects protocol 2; peer advertises 1 -> peer-outdated.
	m.SetLocalProtocolVersion(2)

	err := m.CheckAgentPeer(context.Background(), peerID)
	mismatch, ok := transport.AsProtocolMismatch(err)
	if !ok {
		t.Fatalf("expected ProtocolMismatchError, got %v", err)
	}
	if mismatch.Compatibility != transport.ProtocolPeerOutdated || mismatch.LocalVersion != 2 || mismatch.PeerVersion != 1 {
		t.Fatalf("unexpected mismatch: %+v", mismatch)
	}
	code, _, isPublic := errorsx.PublicDetails(err)
	if !isPublic || code != "protocol_mismatch" {
		t.Fatalf("expected public code protocol_mismatch, got code=%q public=%v", code, isPublic)
	}
	if Unanswered(err) {
		t.Fatal("protocol mismatch must not be classified as Unanswered")
	}
	if ticketHits.Load() != 0 || wsHits.Load() != 0 {
		t.Fatalf("expected zero ticket/ws hits on /healthz mismatch, got ticket=%d ws=%d", ticketHits.Load(), wsHits.Load())
	}
	if healthHits.Load() != 1 {
		t.Fatalf("expected 1 /healthz hit, got %d", healthHits.Load())
	}
	// Pairing must remain intact.
	if _, loadErr := deviceclient.LoadSession(m.dir, peerID); loadErr != nil {
		t.Fatalf("pairing was unexpectedly removed: %v", loadErr)
	}

	// Second call within backoff window must return cached mismatch with ZERO extra /healthz calls.
	err = m.CheckAgentPeer(context.Background(), peerID)
	if _, ok := transport.AsProtocolMismatch(err); !ok {
		t.Fatalf("second call within backoff: got %v, want ProtocolMismatchError", err)
	}
	if healthHits.Load() != 1 {
		t.Fatalf("expected cached backoff hit (healthHits still 1), got %d", healthHits.Load())
	}

	// CarryTransfer is refused with HTTP 409 while mismatched.
	held, err := m.carrier(context.Background(), peerID)
	if err != nil {
		t.Fatalf("carrier: %v", err)
	}
	rec := httptest.NewRecorder()
	held.CarryTransfer(rec, httptest.NewRequest(http.MethodGet, transport.AttachedTransferPrefix+peerID+"/attachments/x", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("CarryTransfer status = %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "protocol_mismatch") {
		t.Fatalf("CarryTransfer body = %q, want protocol_mismatch", rec.Body.String())
	}

	// Advance past backoff and upgrade peer to protocol 2 -> recovers cleanly!
	now = now.Add(6 * time.Second)
	peerProto.Store(2)
	if err := m.CheckAgentPeer(context.Background(), peerID); err != nil {
		t.Fatalf("expected recovery after peer upgrade, got %v", err)
	}
	if ticketHits.Load() != 1 || wsHits.Load() != 1 {
		t.Fatalf("expected normal dial after recovery, got ticket=%d ws=%d", ticketHits.Load(), wsHits.Load())
	}
}

func TestProtocolMismatchSelfOutdatedAndHelloFallback(t *testing.T) {
	peerID := entityid.New()
	var ticketHits, wsHits atomic.Int32

	// Stub omits /healthz (404) so openRPC falls through to hello.ProtocolVersion.
	m, _ := seedPairedProtocolHost(t, peerID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/ticket":
			ticketHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"ticket": "t-1"})
		case "/ws":
			wsHits.Add(1)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			hello, _ := json.Marshal(map[string]any{
				"type":            "hello",
				"protocolVersion": transport.ProtocolVersion + 1,
				"backendId":       peerID,
				"backendName":     "Nexus",
				"bundleVersion":   "v0.2.0",
				"launchId":        "launch-1",
				"capabilities":    []string{transport.CapabilityRemoteCommands},
			})
			_ = conn.Write(r.Context(), websocket.MessageText, hello)
		default:
			http.NotFound(w, r)
		}
	}))

	err := m.CheckAgentPeer(context.Background(), peerID)
	mismatch, ok := transport.AsProtocolMismatch(err)
	if !ok {
		t.Fatalf("expected ProtocolMismatchError from hello fallback, got %v", err)
	}
	if mismatch.Compatibility != transport.ProtocolSelfOutdated || mismatch.PeerVersion != transport.ProtocolVersion+1 || mismatch.PeerRelease != "v0.2.0" {
		t.Fatalf("unexpected mismatch: %+v", mismatch)
	}
	if ticketHits.Load() != 1 || wsHits.Load() != 1 {
		t.Fatalf("expected fallback dial once, got ticket=%d ws=%d", ticketHits.Load(), wsHits.Load())
	}
	// Pairing must still be preserved.
	if _, loadErr := deviceclient.LoadSession(m.dir, peerID); loadErr != nil {
		t.Fatalf("pairing lost on self-outdated mismatch: %v", loadErr)
	}

	// CheckPeerProtocol reports the cached mismatch without redialing.
	if checkErr := m.CheckPeerProtocol(context.Background(), peerID); !errors.As(checkErr, &mismatch) {
		t.Fatalf("CheckPeerProtocol = %v, want ProtocolMismatchError", checkErr)
	}
	if wsHits.Load() != 1 {
		t.Fatalf("expected CheckPeerProtocol to use cached verdict, got wsHits=%d", wsHits.Load())
	}

	// Unpaired computer returns nil from CheckPeerProtocol.
	if checkErr := m.CheckPeerProtocol(context.Background(), entityid.New()); checkErr != nil {
		t.Fatalf("CheckPeerProtocol(unpaired) = %v, want nil", checkErr)
	}
}

func TestCarryUpgradeStaysOpenAcrossProtocolMismatch(t *testing.T) {
	peerID := entityid.New()
	m, _ := seedPairedProtocolHost(t, peerID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(transport.Health{
				Version:         "v0.0.22",
				BackendID:       peerID,
				ProtocolVersion: 1,
			})
		case "/auth/ticket":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"ticket": "t-bridge"})
		case "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			hello, _ := json.Marshal(map[string]any{
				"type":            "hello",
				"protocolVersion": 1,
				"backendId":       peerID,
				"backendName":     "Nexus",
				"launchId":        "launch-1",
				"capabilities":    []string{},
			})
			_ = conn.Write(r.Context(), websocket.MessageText, hello)
			_, _, _ = conn.Read(r.Context())
		default:
			http.NotFound(w, r)
		}
	}))
	m.SetLocalProtocolVersion(2)

	// Record mismatch via Go peer check first.
	if err := m.CheckAgentPeer(context.Background(), peerID); err == nil {
		t.Fatal("expected mismatch")
	}

	// CarryUpgrade must still let the SPA connect and read hello so it can drive bridge updates.
	held, err := m.carrier(context.Background(), peerID)
	if err != nil {
		t.Fatalf("carrier: %v", err)
	}
	proxySrv := httptest.NewServer(http.HandlerFunc(held.CarryUpgrade))
	defer proxySrv.Close()

	wsURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("CarryUpgrade dial failed on mismatched peer: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	_, raw, err := conn.Read(context.Background())
	if err != nil {
		t.Fatalf("read hello over CarryUpgrade: %v", err)
	}
	if !strings.Contains(string(raw), `"protocolVersion":1`) {
		t.Fatalf("unexpected hello over CarryUpgrade: %s", raw)
	}
}

func TestCompatibleVerdictInvalidatedOnCarryUpgradeForcesFreshProbe(t *testing.T) {
	peerID := entityid.New()
	var peerProto atomic.Int32
	peerProto.Store(int32(transport.ProtocolVersion))
	var healthHits atomic.Int32

	m, _ := seedPairedProtocolHost(t, peerID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			healthHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(transport.Health{
				Version:         "v0.2.0",
				BackendID:       peerID,
				ProtocolVersion: int(peerProto.Load()),
			})
		case "/auth/ticket":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"ticket": "t-1"})
		case "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			hello, _ := json.Marshal(map[string]any{
				"type":            "hello",
				"protocolVersion": int(peerProto.Load()),
				"backendId":       peerID,
				"backendName":     "Nexus",
				"launchId":        "launch-1",
				"capabilities":    []string{},
			})
			_ = conn.Write(r.Context(), websocket.MessageText, hello)
			_, _, _ = conn.Read(r.Context())
		default:
			http.NotFound(w, r)
		}
	}))

	// Establish a cached compatible verdict (and populate client.LastHealth).
	if err := m.CheckPeerProtocol(context.Background(), peerID); err != nil {
		t.Fatalf("initial CheckPeerProtocol: %v", err)
	}
	if healthHits.Load() != 1 {
		t.Fatalf("expected 1 initial /healthz hit, got %d", healthHits.Load())
	}

	// Peer upgrades to a newer protocol while this host stays up.
	peerProto.Store(int32(transport.ProtocolVersion + 1))

	// A page reconnect through CarryUpgrade invalidates the cached compatible
	// verdict and forces a fresh /healthz probe instead of reusing LastHealth.
	held, err := m.carrier(context.Background(), peerID)
	if err != nil {
		t.Fatalf("carrier: %v", err)
	}
	proxySrv := httptest.NewServer(http.HandlerFunc(held.CarryUpgrade))
	defer proxySrv.Close()
	wsURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("CarryUpgrade dial: %v", err)
	}
	_, _, _ = conn.Read(context.Background())
	_ = conn.Close(websocket.StatusNormalClosure, "")

	// Both CheckPeerProtocol and CarryTransfer must now detect the mismatch via a fresh probe.
	err = m.CheckPeerProtocol(context.Background(), peerID)
	mismatch, ok := transport.AsProtocolMismatch(err)
	if !ok || mismatch.Compatibility != transport.ProtocolSelfOutdated {
		t.Fatalf("expected ProtocolSelfOutdated after CarryUpgrade invalidation, got %v", err)
	}
	if healthHits.Load() != 2 {
		t.Fatalf("expected fresh /healthz probe (healthHits=2), got %d", healthHits.Load())
	}

	rec := httptest.NewRecorder()
	held.CarryTransfer(rec, httptest.NewRequest(http.MethodGet, transport.AttachedTransferPrefix+peerID+"/attachments/x", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("CarryTransfer status = %d, want 409", rec.Code)
	}
}

func TestUnreachableCarrierSkipsPreDialProtocolProbe(t *testing.T) {
	peerID := entityid.New()
	var healthHits atomic.Int32

	m, _ := seedPairedProtocolHost(t, peerID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			healthHits.Add(1)
		}
		http.NotFound(w, r)
	}))

	held, err := m.carrier(context.Background(), peerID)
	if err != nil {
		t.Fatalf("carrier: %v", err)
	}
	// Mark unreachable directly (avoid starting the background probe loop in this test).
	held.reachMu.Lock()
	held.unreachable = true
	held.unreachableErr = errors.New("connection refused")
	held.reachMu.Unlock()

	if err := held.checkProtocolBeforeDial(context.Background()); err != nil {
		t.Fatalf("checkProtocolBeforeDial on unreachable carrier = %v, want nil", err)
	}
	if healthHits.Load() != 0 {
		t.Fatalf("expected zero pre-dial /healthz probes while carrier is already unreachable, got %d", healthHits.Load())
	}
}
