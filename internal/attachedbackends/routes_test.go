//go:build !noremote

package attachedbackends

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/servercert"
	"agent-overflow/internal/testutil/waitfor"
)

// routedPeer is a paired computer at a pinned TLS address that also
// advertised an address answering as another computer.
func routedPeer(t *testing.T) (*Manager, string, *httptest.Server, string) {
	t.Helper()
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer"})
		case "/auth/token/recover":
			var req struct {
				NextRefreshSecret string `json:"nextRefreshSecret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessionId": "session", "credential": "cred-1",
				"expiresAtMs":   time.Now().Add(time.Hour).UnixMilli(),
				"refreshSecret": req.NextRefreshSecret, "refreshExpiresAtMs": time.Now().Add(24 * time.Hour).UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(peer.Close)
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "someone-else"})
	}))
	t.Cleanup(other.Close)
	m, dir := newManager(t)
	seed(t, dir, deviceclient.Session{
		BackendID: "peer", Endpoint: peer.URL, CertFingerprint: servercert.Fingerprint(peer.Certificate().Raw),
		SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
		Routes: []computerroute.Route{{Endpoint: other.URL, CertFingerprint: servercert.Fingerprint(other.Certificate().Raw)}},
	})
	return m, dir, peer, other.URL
}

func routeOutcomes(routes []deviceclient.RouteStatus) map[string]deviceclient.RouteStatus {
	out := map[string]deviceclient.RouteStatus{}
	for _, route := range routes {
		out[route.Endpoint] = route
	}
	return out
}

func TestListShowsRoutesAndCheckRoutesRecordsOutcomesWithoutWriting(t *testing.T) {
	t.Parallel()
	m, dir, peer, other := routedPeer(t)
	rows, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Routes) != 2 || !rows[0].Routes[0].Original || rows[0].Routes[0].Endpoint != peer.URL {
		t.Fatalf("listed routes before a check: %+v", rows)
	}
	for _, route := range rows[0].Routes {
		if route.Outcome != deviceclient.RouteNotChecked || route.InUse {
			t.Fatalf("an unbuilt pairing answered a check or a route in use: %+v", route)
		}
	}
	path := filepath.Join(dir, deviceclient.SessionsDirName)
	before, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	sessionFile := filepath.Join(path, before[0].Name())
	stored, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatal(err)
	}

	routes, err := m.CheckRoutes(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	got := routeOutcomes(routes)
	if got[peer.URL].Outcome != deviceclient.RouteReachable || !got[peer.URL].InUse {
		t.Fatalf("paired address: %+v", got[peer.URL])
	}
	if got[other].Outcome != deviceclient.RouteDifferentComputer || got[other].InUse {
		t.Fatalf("other computer's address: %+v", got[other])
	}
	if after, err := os.ReadFile(sessionFile); err != nil || !bytes.Equal(stored, after) {
		t.Fatalf("a check rewrote the pairing (%v)", err)
	}
	// The list now reads the live client's record.
	rows, err = m.List()
	if err != nil {
		t.Fatal(err)
	}
	if listed := routeOutcomes(rows[0].Routes); listed[other].Outcome != deviceclient.RouteDifferentComputer || !listed[peer.URL].InUse {
		t.Fatalf("listed after a check: %+v", rows[0].Routes)
	}

	if _, err := m.CheckRoutes(context.Background(), "nobody"); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Fatalf("CheckRoutes for no pairing = %v", err)
	}
}

// An offline computer whose address answers a Check now reconnects at once
// instead of waiting out the prober's backoff, which here is an hour.
func TestCheckRoutesWakesAnOfflineCarrierWhoseAddressAnswers(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	probeRetryMin, probeActiveMax = time.Hour, time.Hour
	t.Cleanup(func() { probeRetryMin, probeActiveMax = prevMin, prevMax })
	m, _, _, _ := routedPeer(t)
	held, err := m.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	held.markUnreachable(errors.New("simulated outage"))
	if _, down := held.unreachableError(); !down {
		t.Fatal("carrier not offline")
	}
	if _, err := m.CheckRoutes(context.Background(), "peer"); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the carrier reachable after Check now", func() bool {
		_, down := held.unreachableError()
		return !down
	})
}
