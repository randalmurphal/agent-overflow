//go:build !noremote

package deviceclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/servercert"
)

// routeStatusClient opens a client paired at a healthy TLS primary.
func routeStatusClient(t *testing.T) (*Client, *httptest.Server, computerroute.Route, string) {
	t.Helper()
	dir := t.TempDir()
	primary, primaryRoute := candidateServer(t, "backend-routes", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	session := Session{
		BackendID: "backend-routes", BackendName: "Studio",
		Endpoint: primaryRoute.Endpoint, CertFingerprint: primaryRoute.CertFingerprint,
		SessionID: "s1", Credential: "c1", RefreshSecret: "r1",
	}
	if _, err := EnrollDeviceKey(dir); err != nil {
		t.Fatal(err)
	}
	if err := SaveSession(dir, session); err != nil {
		t.Fatal(err)
	}
	client, err := Open(dir, session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { settled(t, client) })
	return client, primary, primaryRoute, dir
}

// healthServer answers /healthz with status and body, and nothing else.
func healthServer(t *testing.T, status int, body string) computerroute.Route {
	t.Helper()
	server := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return computerroute.Route{Endpoint: server.URL, CertFingerprint: servercert.Fingerprint(server.Certificate().Raw)}
}

func statusFor(t *testing.T, statuses []RouteStatus, endpoint string) RouteStatus {
	t.Helper()
	for _, status := range statuses {
		if status.Endpoint == endpoint {
			return status
		}
	}
	t.Fatalf("no status for %s in %+v", endpoint, statuses)
	return RouteStatus{}
}

func sessionBytes(t *testing.T, dir, backendID string) []byte {
	t.Helper()
	path, err := sessionPath(dir, backendID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCheckRoutesRecordsEveryOutcomeInMemoryOnly(t *testing.T) {
	t.Parallel()
	client, _, primaryRoute, dir := routeStatusClient(t)
	other := healthServer(t, http.StatusOK, `{"backendId":"someone-else"}`)
	gateway := healthServer(t, http.StatusBadGateway, "bad gateway")
	starting := healthServer(t, http.StatusOK, `{"version":"1.2.3","backendId":""}`)
	wrongPin := healthServer(t, http.StatusOK, `{"backendId":"backend-routes"}`)
	wrongPin.CertFingerprint = "sha256:" + strings.Repeat("a", 64)
	learnRoutes(t, client, other, gateway, starting, wrongPin)

	if got := client.RouteStatuses(); len(got) != 5 || got[0].Endpoint != primaryRoute.Endpoint || !got[0].Original || !got[0].InUse {
		t.Fatalf("before a check: %+v", got)
	}
	for _, status := range client.RouteStatuses() {
		if status.Outcome != RouteNotChecked || status.CheckedAtMs != 0 {
			t.Fatalf("route checked before any check: %+v", status)
		}
	}
	before := sessionBytes(t, dir, "backend-routes")
	session := client.Session()

	statuses, err := client.CheckRoutes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for endpoint, want := range map[string]RouteOutcome{
		primaryRoute.Endpoint: RouteReachable,
		other.Endpoint:        RouteDifferentComputer,
		gateway.Endpoint:      RouteHTTPStatus,
		starting.Endpoint:     RouteStarting,
		wrongPin.Endpoint:     RoutePinMismatch,
	} {
		got := statusFor(t, statuses, endpoint)
		if got.Outcome != want || got.CheckedAtMs == 0 {
			t.Errorf("%s: %+v, want outcome %q", endpoint, got, want)
		}
		if got.Kind != computerroute.KindLAN {
			t.Errorf("%s: kind %q, want lan", endpoint, got.Kind)
		}
		if got.InUse != (endpoint == primaryRoute.Endpoint) {
			t.Errorf("%s: in use %v after a check", endpoint, got.InUse)
		}
	}
	if got := statusFor(t, statuses, gateway.Endpoint).Detail; got != "HTTP 502" {
		t.Errorf("HTTP detail = %q", got)
	}
	// A check writes nothing: the pairing, its credential and its saved
	// routes are byte for byte what they were.
	if after := sessionBytes(t, dir, "backend-routes"); !bytes.Equal(before, after) {
		t.Fatalf("check rewrote the session:\n%s\n%s", before, after)
	}
	if got := client.Session(); got.Credential != session.Credential || got.SessionID != session.SessionID || got.LastEndpoint != session.LastEndpoint {
		t.Fatalf("check changed the held session: %+v", got)
	}

	// Outcomes live with the client: one reopened from disk starts unchecked.
	stored, err := LoadSession(dir, "backend-routes")
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, stored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { settled(t, reopened) })
	for _, status := range reopened.RouteStatuses() {
		if status.Outcome != RouteNotChecked {
			t.Fatalf("outcome survived reopening: %+v", status)
		}
	}
}

func TestCheckRoutesTimesOutAndRecordsUnreachable(t *testing.T) {
	t.Parallel()
	client, primary, primaryRoute, _ := routeStatusClient(t)
	stalled := httptest.NewTLSServer(routeTestHandler(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(stalled.Close)
	stalledRoute := computerroute.Route{Endpoint: stalled.URL, CertFingerprint: servercert.Fingerprint(stalled.Certificate().Raw)}
	learnRoutes(t, client, stalledRoute)
	primary.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := client.CheckRoutes(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CheckRoutes past its caller's deadline = %v", err)
	}
	statuses := client.RouteStatuses()
	if got := statusFor(t, statuses, stalledRoute.Endpoint); got.Outcome != RouteTimedOut {
		t.Errorf("stalled route: %+v", got)
	}
	if got := statusFor(t, statuses, primaryRoute.Endpoint); got.Outcome != RouteUnreachable || got.Detail == "" || strings.Contains(got.Detail, "/healthz") {
		t.Errorf("closed route: %+v", got)
	}
	// A cancelled check is no outcome at all.
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, err := client.CheckRoutes(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled CheckRoutes = %v", err)
	}
	if got := statusFor(t, client.RouteStatuses(), stalledRoute.Endpoint); got.Outcome != RouteTimedOut {
		t.Errorf("a cancelled check replaced the outcome: %+v", got)
	}

	client.Retire()
	if _, err := client.CheckRoutes(context.Background()); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("CheckRoutes on a retired client = %v", err)
	}
}

// Selection records what it learned about each route, and the route it
// chose becomes the one in use.
func TestRouteSelectionRecordsOutcomesAndRouteInUse(t *testing.T) {
	t.Parallel()
	client, primary, primaryRoute, _ := routeStatusClient(t)
	_, altRoute := candidateServer(t, "backend-routes", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	learnRoutes(t, client, altRoute)
	primary.Close()
	if err := client.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	statuses := client.RouteStatuses()
	alt := statusFor(t, statuses, altRoute.Endpoint)
	if alt.Outcome != RouteReachable || !alt.InUse {
		t.Fatalf("selected route: %+v", alt)
	}
	if got := statusFor(t, statuses, primaryRoute.Endpoint); got.InUse || !got.Original {
		t.Fatalf("original route after switching: %+v", got)
	}
}

// A trust update for an endpoint drops the outcome checked under the old
// certificate: it says nothing about the new one.
func TestRouteOutcomeIsPrunedWithItsRoute(t *testing.T) {
	t.Parallel()
	client, _, _, _ := routeStatusClient(t)
	alt := healthServer(t, http.StatusBadGateway, "")
	learnRoutes(t, client, alt)
	if _, err := client.CheckRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := statusFor(t, client.RouteStatuses(), alt.Endpoint); got.Outcome != RouteHTTPStatus {
		t.Fatalf("before the trust update: %+v", got)
	}
	learnRoutes(t, client, computerroute.Route{Endpoint: alt.Endpoint, CertFingerprint: "sha256:" + strings.Repeat("b", 64)})
	if got := statusFor(t, client.RouteStatuses(), alt.Endpoint); got.Outcome != RouteNotChecked {
		t.Fatalf("outcome outlived its certificate: %+v", got)
	}
	client.routes.mu.Lock()
	held := len(client.routes.outcomes)
	client.routes.mu.Unlock()
	if held != 1 {
		t.Fatalf("outcomes held for %d routes, want the primary's alone", held)
	}
}

func TestSessionRouteStatusesListsOriginalFirst(t *testing.T) {
	t.Parallel()
	pin := "sha256:" + strings.Repeat("c", 64)
	got := SessionRouteStatuses(Session{
		Endpoint: "https://192.168.1.4:7777", CertFingerprint: pin,
		Routes: []computerroute.Route{{Endpoint: "https://studio.tail1.ts.net"}, {Endpoint: "https://192.168.1.4:7777", CertFingerprint: pin}},
	})
	want := []RouteStatus{
		{Endpoint: "https://192.168.1.4:7777", Kind: computerroute.KindLAN, Original: true},
		{Endpoint: "https://studio.tail1.ts.net", Kind: computerroute.KindTailnet},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("SessionRouteStatuses = %s, want %s", gotJSON, wantJSON)
	}
}

func TestClassifyRouteCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err     error
		want    RouteOutcome
		records bool
	}{
		{nil, RouteReachable, true},
		{context.Canceled, RouteNotChecked, false},
		{fmt.Errorf("wrapped: %w", context.Canceled), RouteNotChecked, false},
		{context.DeadlineExceeded, RouteTimedOut, true},
		{fmt.Errorf("tls: %w", ErrCertificateMismatch), RoutePinMismatch, true},
		{errDifferentComputer, RouteDifferentComputer, true},
		{errPeerStarting, RouteStarting, true},
		{routeHTTPStatus(503), RouteHTTPStatus, true},
		{errors.New("connection refused"), RouteUnreachable, true},
	} {
		got, _, records := classifyRouteCheck(tc.err)
		if got != tc.want || records != tc.records {
			t.Errorf("classifyRouteCheck(%v) = %q, %v; want %q, %v", tc.err, got, records, tc.want, tc.records)
		}
	}
}
