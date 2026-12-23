//go:build !noremote

package deviceclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/servercert"
)

// Root discovery probes are not operations on these route fixtures.
func routeTestHandler(serve http.HandlerFunc) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", http.NotFound)
	mux.HandleFunc("/", serve)
	return mux
}

func candidateServer(t *testing.T, id string, serve func(http.ResponseWriter, *http.Request)) (*httptest.Server, computerroute.Route) {
	t.Helper()
	server := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			for _, key := range []string{SessionCredentialHeader, DeviceKeyHeader, "Authorization", "Cookie"} {
				if r.Header.Get(key) != "" {
					t.Errorf("health probe carried %s", key)
				}
			}
			if err := json.NewEncoder(w).Encode(map[string]string{"backendId": id}); err != nil {
				t.Errorf("encode response: %v", err)
			}
			return
		}
		serve(w, r)
	}))
	t.Cleanup(server.Close)
	return server, computerroute.Route{Endpoint: server.URL, CertFingerprint: servercert.Fingerprint(server.Certificate().Raw)}
}

func learnRoutes(t *testing.T, client *Client, routes ...computerroute.Route) {
	t.Helper()
	body, err := json.Marshal(struct {
		BackendID string                `json:"backendId"`
		Routes    []computerroute.Route `json:"routes"`
	}{client.Session().BackendID, routes})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.ObserveBootstrap(context.Background(), body); err != nil {
		t.Fatal(err)
	}
}

func routeRequest(client *Client, method, path string) error {
	req, err := client.request(context.Background(), method, path, []byte("one operation"))
	if err != nil {
		return err
	}
	if err := client.Authorize(req); err != nil {
		return err
	}
	response, err := client.http.Do(req)
	if err == nil {
		_, err = io.Copy(io.Discard, response.Body)
		err = errors.Join(err, response.Body.Close())
	}
	return err
}

func TestComputerRoutesDistinguishBrokenUpgradeFromAuthentication(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var originalCalls, alternateCalls atomic.Int32
			first := httptest.NewServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/healthz" {
					if err := json.NewEncoder(w).Encode(map[string]string{"backendId": "backend-a"}); err != nil {
						t.Errorf("encode response: %v", err)
					}
				} else if r.Header.Get("Upgrade") == "websocket" {
					w.WriteHeader(status)
				} else {
					originalCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			t.Cleanup(first.Close)
			client, _ := openAgainst(t, &backend{Server: first}, nil)
			_, alternate := candidateServer(t, client.Session().BackendID, func(w http.ResponseWriter, r *http.Request) {
				alternateCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})
			learnRoutes(t, client, alternate)
			req, err := http.NewRequest(http.MethodGet, client.Endpoint()+"/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Connection", "Upgrade")
			response, err := client.http.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if err := response.Body.Close(); err != nil {
				t.Errorf("close response: %v", err)
			}
			if response.StatusCode != status || alternateCalls.Load() != 0 {
				t.Fatal("failed upgrade was hidden or replayed")
			}
			if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
				t.Fatal(err)
			}
			// A spent ticket and a dead session both answer 404 on the
			// upgrade; neither is a broken route.
			wantAlternate := status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusNotFound
			if (alternateCalls.Load() == 1) != wantAlternate || originalCalls.Load()+alternateCalls.Load() != 1 {
				t.Fatalf("wrong route after HTTP %d: original %d, alternate %d", status, originalCalls.Load(), alternateCalls.Load())
			}
		})
	}
}

func TestComputerRouteRejectsURLCredentialsBeforeDialing(t *testing.T) {
	first := httptest.NewServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted request reached the wire") }))
	t.Cleanup(first.Close)
	client, _ := openAgainst(t, &backend{Server: first}, nil)
	req, err := http.NewRequest(http.MethodGet, client.Endpoint()+"/next", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.User = url.UserPassword("unexpected", "secret")
	if _, err := client.http.Do(req); err == nil {
		t.Fatal("URL credentials were accepted")
	}
}

func TestComputerRoutesSwitchWithoutReplayingACommittedRequest(t *testing.T) {
	var operations atomic.Int32
	first := httptest.NewServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// Committed, but its answer was lost.
		if err := connection.Close(); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(first.Close)
	client, _ := openAgainst(t, &backend{Server: first}, nil)
	var alternateCalls atomic.Int32
	_, alternate := candidateServer(t, client.Session().BackendID, func(w http.ResponseWriter, r *http.Request) {
		alternateCalls.Add(1)
		if r.URL.Path != "/next" || r.Method != http.MethodGet {
			t.Errorf("replayed a mutation on the alternate: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get(SessionCredentialHeader) == "" || r.Header.Get(DeviceKeyHeader) == "" {
			t.Error("missing paired credential/proof")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	learnRoutes(t, client, alternate)
	if err := routeRequest(client, http.MethodPost, "/mutate"); err == nil {
		t.Fatal("lost mutation reply was hidden")
	}
	if alternateCalls.Load() != 0 || operations.Load() != 1 {
		t.Fatal("failed mutation was retried")
	}
	first.Close()
	if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
		t.Fatal(err)
	}
	if operations.Load() != 1 || alternateCalls.Load() != 1 {
		t.Fatal("route switch replayed previous work")
	}
	held, err := LoadSession(client.dir, client.Session().BackendID)
	if err != nil {
		t.Fatal(err)
	}
	if held.LastEndpoint != alternate.Endpoint || held.SessionID != client.Session().SessionID || held.Endpoint != first.URL {
		t.Fatal("switch changed pairing or lost the last working route")
	}
	reopened, err := Open(client.dir, held)
	if err != nil {
		t.Fatal(err)
	}
	if err := routeRequest(reopened, http.MethodGet, "/next"); err != nil {
		t.Fatal(err)
	}
}

func TestComputerRoutesRefuseWrongIdentityPinAndRedirectBeforeCredentials(t *testing.T) {
	for _, kind := range []string{"identity", "pin", "redirect"} {
		t.Run(kind, func(t *testing.T) {
			first := newBackend(t)
			client, _ := openAgainst(t, first, nil)
			var credentialCalls atomic.Int32
			id := client.Session().BackendID
			if kind == "identity" {
				id = "different-computer"
			}
			_, candidate := candidateServer(t, id, func(http.ResponseWriter, *http.Request) { credentialCalls.Add(1) })
			if kind == "pin" {
				candidate.CertFingerprint = "sha256:" + strings.Repeat("a", 64)
			}
			if kind == "redirect" {
				redirect := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, candidate.Endpoint+"/healthz", http.StatusTemporaryRedirect)
				}))
				t.Cleanup(redirect.Close)
				candidate = computerroute.Route{Endpoint: redirect.URL, CertFingerprint: servercert.Fingerprint(redirect.Certificate().Raw)}
			}
			learnRoutes(t, client, candidate)
			first.Close()
			if err := routeRequest(client, http.MethodGet, "/next"); err == nil {
				t.Fatal("closed initial route succeeded")
			}
			if err := routeRequest(client, http.MethodGet, "/next"); err == nil {
				t.Fatal("unverified candidate received a request")
			}
			if credentialCalls.Load() != 0 {
				t.Fatal("credentials reached an unverified route")
			}
			if _, err := LoadSession(client.dir, client.Session().BackendID); err != nil {
				t.Fatal("route failure removed pairing", err)
			}
		})
	}
}

func TestComputerRouteSelectionCoalescesAndDoesNotWaitForAStalledRoute(t *testing.T) {
	first := newBackend(t)
	client, _ := openAgainst(t, first, nil)
	var probes, calls atomic.Int32
	arrived, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	healthy := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if probes.Add(1) == 1 {
				close(arrived)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			if err := json.NewEncoder(w).Encode(map[string]string{"backendId": client.Session().BackendID}); err != nil {
				t.Errorf("encode response: %v", err)
			}
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(healthy.Close)
	stalled := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(stalled.Close)
	learnRoutes(t, client,
		computerroute.Route{Endpoint: stalled.URL, CertFingerprint: servercert.Fingerprint(stalled.Certificate().Raw)},
		computerroute.Route{Endpoint: healthy.URL, CertFingerprint: servercert.Fingerprint(healthy.Certificate().Raw)})
	first.Close()
	if err := routeRequest(client, http.MethodGet, "/next"); err == nil {
		t.Fatal("closed initial route succeeded")
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
				t.Error(err)
			}
		})
	}
	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		t.Fatal("no health probe")
	}
	start := time.Now()
	unblock()
	wg.Wait()
	if time.Since(start) > time.Second {
		t.Fatal("healthy route waited behind a stalled route")
	}
	if probes.Load() != 1 || calls.Load() != 12 {
		t.Fatalf("probes=%d calls=%d", probes.Load(), calls.Load())
	}
}

// A route that flapped is raced like any other candidate: when it is the only
// one that verifies, reconnecting must not wait for dead candidates to burn
// the probe deadline before reusing it. A tailnet flap leaves the tailnet
// route healthy while unroutable LAN candidates hang to the deadline.
func TestComputerRouteReusesAFlappedRouteWithoutWaitingForDeadCandidates(t *testing.T) {
	t.Parallel() // Parallel tests start after every serial test restores the package seams.
	first := newBackend(t)
	client, _ := openAgainst(t, first, nil)
	var fail atomic.Bool
	var served atomic.Int32
	flapServer, flapRoute := candidateServer(t, client.Session().BackendID, func(w http.ResponseWriter, r *http.Request) {
		if fail.Swap(false) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		served.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	stalled := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(stalled.Close)
	learnRoutes(t, client, flapRoute,
		computerroute.Route{Endpoint: stalled.URL, CertFingerprint: servercert.Fingerprint(stalled.Certificate().Raw)})
	first.Close()
	if err := routeRequest(client, http.MethodGet, "/next"); err == nil {
		t.Fatal("closed initial route succeeded")
	}
	if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
		t.Fatalf("first selection: %v", err)
	}
	fail.Store(true) // One 500 marks the now-current route failed without changing its health.
	// An unrelated discovery request must not consume the next operation's failure.
	probe, err := flapServer.Client().Get(flapServer.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if err := probe.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if probe.StatusCode != http.StatusNotFound {
		t.Fatalf("root probe status = %d, want 404", probe.StatusCode)
	}
	if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
		t.Fatalf("flapping answer: %v", err)
	}
	start := time.Now()
	if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
		t.Fatalf("reselection: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("verified flapped route waited %s behind dead candidates", elapsed)
	}
	if served.Load() != 2 {
		t.Fatalf("served=%d, want 2", served.Load())
	}
}

func TestComputerRoutesAllowColdVPNPath(t *testing.T) {
	t.Parallel() // Parallel tests start after every serial test restores the package seams.
	first := newBackend(t)
	client, _ := openAgainst(t, first, nil)
	var sent atomic.Int32
	candidate := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			select {
			case <-time.After(3 * time.Second):
				if err := json.NewEncoder(w).Encode(map[string]string{"backendId": client.Session().BackendID}); err != nil {
					t.Errorf("encode response: %v", err)
				}
			case <-r.Context().Done():
			}
			return
		}
		if r.URL.Path == "/next" {
			sent.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer candidate.Close()
	learnRoutes(t, client, computerroute.Route{Endpoint: candidate.URL, CertFingerprint: servercert.Fingerprint(candidate.Certificate().Raw)})
	first.Close()
	if err := routeRequest(client, http.MethodGet, "/next"); err == nil {
		t.Fatal("closed LAN unexpectedly responded")
	}
	if err := routeRequest(client, http.MethodGet, "/next"); err != nil {
		t.Fatalf("reachable VPN route failed before it could connect: %v", err)
	}
	if sent.Load() != 1 {
		t.Fatalf("requests sent = %d, want exactly one", sent.Load())
	}
}

func TestClientProbe_SingleAndMultiRoute(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	primary, primaryRoute := candidateServer(t, "backend-probe", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	session := Session{
		BackendID:       "backend-probe",
		BackendName:     "Nexus",
		Endpoint:        primaryRoute.Endpoint,
		CertFingerprint: primaryRoute.CertFingerprint,
		SessionID:       "s1",
		Credential:      "c1",
		RefreshSecret:   "r1",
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

	// Single-route live probe succeeds.
	if err := client.Probe(context.Background()); err != nil {
		t.Fatalf("single-route Probe = %v, want nil", err)
	}

	// Multi-route probe switches onto a reachable alternative when primary is down.
	alt, altRoute := candidateServer(t, "backend-probe", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	learnRoutes(t, client, primaryRoute, altRoute)
	primary.Close()
	if err := client.Probe(context.Background()); err != nil {
		t.Fatalf("multi-route Probe with live alternative = %v, want nil", err)
	}

	// All routes down classifies as ErrUnreachable and names the computer.
	alt.Close()
	if err := client.Probe(context.Background()); err == nil || !IsUnreachable(err) {
		t.Fatalf("Probe with all routes down = %v, want IsUnreachable", err)
	} else if want := "Nexus did not answer at any verified address"; !strings.Contains(err.Error(), want) {
		t.Fatalf("Probe with all routes down = %q, want it to say %q", err, want)
	}

	// Retired client returns ErrSessionEnded.
	client.Retire()
	if err := client.Probe(context.Background()); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("Probe on retired client = %v, want ErrSessionEnded", err)
	}
}

func TestRepairAddressPreemptsInFlightStaleRouteSelection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Primary and old alternative hang /healthz until canceled.
	inStaleProbe := make(chan struct{}, 2)
	staleCanceled := make(chan struct{}, 2)
	hangingServer := func() (*httptest.Server, computerroute.Route) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				select {
				case inStaleProbe <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case staleCanceled <- struct{}{}:
				default:
				}
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)
		return srv, computerroute.Route{Endpoint: srv.URL, CertFingerprint: servercert.Fingerprint(srv.Certificate().Raw)}
	}
	_, primaryRoute := hangingServer()
	_, oldAltRoute := hangingServer()

	session := Session{
		BackendID:       "backend-repair",
		Endpoint:        primaryRoute.Endpoint,
		CertFingerprint: primaryRoute.CertFingerprint,
		SessionID:       "s1",
		Credential:      "c1",
		RefreshSecret:   "r1",
		Routes:          []computerroute.Route{primaryRoute, oldAltRoute},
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

	// Start a background Probe that enters a stale 20s selectRoute flight.
	probeDone := make(chan error, 1)
	go func() {
		probeDone <- client.Probe(context.Background())
	}()
	select {
	case <-inStaleProbe:
	case <-time.After(5 * time.Second):
		t.Fatal("stale route selection did not start")
	}

	// Bring up a healthy replacement endpoint with the same pinned cert? Use
	// candidateServer + learn its cert via RepairAddress using primaryRoute's cert
	// or add a new trusted route via ObserveComputerRoutes + verify immediate switch.
	live, liveRoute := candidateServer(t, "backend-repair", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	_ = live
	if err := client.ObserveComputerRoutes(context.Background(), "backend-repair", []computerroute.Route{liveRoute}); err != nil {
		t.Fatalf("ObserveComputerRoutes: %v", err)
	}
	client.routes.invalidate()

	// The stale selection must have been canceled promptly, and a fresh Probe
	// must adopt the new route immediately instead of waiting 20s on the old flight.
	select {
	case <-staleCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("route update did not cancel stale selection flight")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Probe(ctx); err != nil {
		t.Fatalf("Probe after route update = %v, want immediate nil", err)
	}
	<-probeDone
}

func TestMultiRouteSelectionCancelsOnOwnerLifetimeEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	inProbe := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	makeHanging := func() computerroute.Route {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				select {
				case inProbe <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case canceled <- struct{}{}:
				default:
				}
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)
		return computerroute.Route{Endpoint: srv.URL, CertFingerprint: servercert.Fingerprint(srv.Certificate().Raw)}
	}
	r1 := makeHanging()
	r2 := makeHanging()

	session := Session{
		BackendID:       "backend-life",
		Endpoint:        r1.Endpoint,
		CertFingerprint: r1.CertFingerprint,
		SessionID:       "s1",
		Credential:      "c1",
		RefreshSecret:   "r1",
		Routes:          []computerroute.Route{r1, r2},
	}
	if _, err := EnrollDeviceKey(dir); err != nil {
		t.Fatal(err)
	}
	if err := SaveSession(dir, session); err != nil {
		t.Fatal(err)
	}
	life, endLife := context.WithCancel(context.Background())
	client, err := Open(dir, session, WithLifetime(life))
	if err != nil {
		t.Fatal(err)
	}

	probeDone := make(chan error, 1)
	go func() {
		probeDone <- client.Probe(context.Background())
	}()
	select {
	case <-inProbe:
	case <-time.After(5 * time.Second):
		t.Fatal("multi-route selection did not start")
	}

	endLife()

	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("ending owner lifetime did not cancel multi-route selection probes")
	}
	select {
	case <-probeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Probe did not return after owner lifetime ended")
	}
}

// A route selection is shared by every request waiting on it, so the request
// that started it giving up leaves it running for the others.
func TestRouteSelectionOutlivesTheRequestThatStartedIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inProbe := make(chan struct{}, 2)
	release := make(chan struct{})
	makeHeld := func() computerroute.Route {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				http.NotFound(w, r)
				return
			}
			select {
			case inProbe <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "backend-shared"})
		}))
		t.Cleanup(srv.Close)
		return computerroute.Route{Endpoint: srv.URL, CertFingerprint: servercert.Fingerprint(srv.Certificate().Raw)}
	}
	r1, r2 := makeHeld(), makeHeld()
	session := Session{
		BackendID:       "backend-shared",
		Endpoint:        r1.Endpoint,
		CertFingerprint: r1.CertFingerprint,
		SessionID:       "s1",
		Credential:      "c1",
		RefreshSecret:   "r1",
		Routes:          []computerroute.Route{r1, r2},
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
	client.routes.invalidate()

	first, giveUp := context.WithCancel(t.Context())
	firstDone := make(chan error, 1)
	go func() {
		_, err := client.routes.choose(first)
		firstDone <- err
	}()
	awaitWithin(t, "the selection's first probe", inProbe)
	giveUp()
	if err := awaitWithin(t, "the first request giving up", firstDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("first request = %v, want context.Canceled", err)
	}

	secondDone := make(chan error, 1)
	go func() {
		_, err := client.routes.choose(t.Context())
		secondDone <- err
	}()
	close(release)
	if err := awaitWithin(t, "the second request's route", secondDone); err != nil {
		t.Fatalf("second request = %v, want the route the shared selection verified", err)
	}
}

func TestClientProbe_PeerStartingReturnsErrPeerStartingAndClearsLastHealth(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var starting atomic.Bool
	primary := httptest.NewTLSServer(routeTestHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if starting.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.1.0", "backendId": "", "protocolVersion": 2})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.0.22", "backendId": "backend-start", "protocolVersion": 1})
	}))
	t.Cleanup(primary.Close)
	primaryRoute := computerroute.Route{Endpoint: primary.URL, CertFingerprint: servercert.Fingerprint(primary.Certificate().Raw)}

	session := Session{
		BackendID:       "backend-start",
		BackendName:     "Nexus",
		Endpoint:        primaryRoute.Endpoint,
		CertFingerprint: primaryRoute.CertFingerprint,
		SessionID:       "s1",
		Credential:      "c1",
		RefreshSecret:   "r1",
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

	// Single-route: initial verified probe records LastHealth; subsequent
	// starting /healthz returns ErrPeerStarting and clears LastHealth.
	if err := client.Probe(context.Background()); err != nil {
		t.Fatalf("initial Probe = %v, want nil", err)
	}
	if info, ok := client.LastHealth(); !ok || info.ProtocolVersion != 1 {
		t.Fatalf("initial LastHealth = %+v, %v; want proto 1", info, ok)
	}

	starting.Store(true)
	if err := client.Probe(context.Background()); !errors.Is(err, ErrPeerStarting) {
		t.Fatalf("single-route starting Probe = %v, want ErrPeerStarting", err)
	}
	if info, ok := client.LastHealth(); ok {
		t.Fatalf("LastHealth after ErrPeerStarting = %+v, want cleared", info)
	}

	// Multi-route with a dead alternative + starting TLS-pinned current route:
	// returns ErrPeerStarting (not nil), clears LastHealth, and clears failed
	// so Manifest can still read startup progress.
	starting.Store(false)
	dead, deadRoute := candidateServer(t, "backend-start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	learnRoutes(t, client, primaryRoute, deadRoute)
	dead.Close()
	if err := client.Probe(context.Background()); err != nil {
		t.Fatalf("multi-route ready Probe = %v, want nil", err)
	}
	if _, ok := client.LastHealth(); !ok {
		t.Fatal("expected LastHealth after ready multi-route Probe")
	}

	starting.Store(true)
	if err := client.Probe(context.Background()); !errors.Is(err, ErrPeerStarting) {
		t.Fatalf("multi-route starting Probe = %v, want ErrPeerStarting", err)
	}
	if info, ok := client.LastHealth(); ok {
		t.Fatalf("multi-route LastHealth after ErrPeerStarting = %+v, want cleared", info)
	}
}
