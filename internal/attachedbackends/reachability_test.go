//go:build !noremote

package attachedbackends

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/owndevices"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"

	"github.com/coder/websocket"
)

// TestCarrierReachabilityParksRenewalAndRecoversViaProbe verifies the full
// reachability lifecycle:
//   - a transport failure marks the carrier unreachable, stops KeepRenewed,
//     and answers passive Manifest polls immediately from cache without dialing
//   - explicit ForceProbe bypasses the unreachable cache and dials live
//   - NotifyNetworkChange wakes the single /healthz prober immediately
//   - once /healthz verifies, the carrier restarts KeepRenewed, emits
//     SetReachable, and serves passive Manifest calls again
func TestCarrierReachabilityParksRenewalAndRecoversViaProbe(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	prevDormantAfter, prevDormantInterval := probeDormantAfter, probeDormantInterval
	probeRetryMin = 20 * time.Millisecond
	probeActiveMax = 80 * time.Millisecond
	probeDormantAfter = time.Minute
	probeDormantInterval = time.Minute
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
		probeDormantAfter, probeDormantInterval = prevDormantAfter, prevDormantInterval
	})

	var healthzHits atomic.Int32
	var tokenHits atomic.Int32
	var bootstrapHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			healthzHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer"})
		case "/bootstrap.json":
			bootstrapHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer", "backendName": "Peer"})
		case "/auth/token":
			tokenHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessionId":          "session",
				"credential":         "cred-1",
				"expiresAtMs":        time.Now().Add(time.Hour).UnixMilli(),
				"refreshSecret":      "refresh-1",
				"refreshExpiresAtMs": time.Now().Add(24 * time.Hour).UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var down atomic.Bool
	var dials atomic.Int32
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		if down.Load() {
			return nil, errors.New("simulated host unreachable")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	})

	var mu sync.Mutex
	var reachable []SetChange
	manager.SetChanged(func(change SetChange) {
		if change.Action == SetReachable {
			mu.Lock()
			reachable = append(reachable, change)
			mu.Unlock()
		}
	})
	reachableCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(reachable)
	}

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "initial renewal loop running", renewalRunning)
	if _, err := held.Manifest(context.Background()); err != nil {
		t.Fatalf("initial manifest: %v", err)
	}

	// Simulate the paired computer going offline.
	down.Store(true)
	srv.CloseClientConnections()
	if _, err := held.Manifest(context.Background()); err == nil {
		t.Fatal("manifest while offline succeeded, want error")
	}

	// KeepRenewed should be parked while unreachable.
	waitfor.Until(t, "renewal parked while unreachable", func() bool { return !renewalRunning() })

	// Passive Manifest polls must answer immediately from cache without dialing.
	bootstrapBefore := bootstrapHits.Load()
	if _, err := held.Manifest(context.Background()); err == nil {
		t.Fatal("cached unreachable manifest succeeded, want error")
	}
	if bootstrapHits.Load() != bootstrapBefore {
		t.Fatalf("passive manifest hit upstream while unreachable")
	}

	// Explicit ForceProbe bypasses the unreachable cache and dials live.
	dialsBefore := dials.Load()
	if _, err := held.Manifest(transport.WithForceProbe(context.Background())); err == nil {
		t.Fatal("forced probe while still offline succeeded, want error")
	}
	if dials.Load() == dialsBefore {
		t.Fatal("ForceProbe did not dial live")
	}

	// Bring the computer back online and signal a network/wake event.
	down.Store(false)
	manager.NotifyNetworkChange()
	waitfor.Until(t, "SetReachable emitted after probe recovery", func() bool { return reachableCount() == 1 })
	waitfor.Until(t, "renewal restarted after recovery", renewalRunning)
	if healthzHits.Load() == 0 {
		t.Fatal("recovery did not verify /healthz")
	}
	if _, err := held.Manifest(context.Background()); err != nil {
		t.Fatalf("manifest after recovery: %v", err)
	}
}

// TestCarrierHTTP503OnRenewalDoesNotParkAsUnreachable verifies that an HTTP 503
// from a live backend's renewal endpoint does not falsely mark the computer
// unreachable.
func TestCarrierHTTP503OnRenewalDoesNotParkAsUnreachable(t *testing.T) {
	var tokenHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer"})
		case "/bootstrap.json":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer", "backendName": "Peer"})
		case "/auth/token":
			tokenHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	manager, dir := newManager(t)
	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(30 * time.Second).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "renewal attempted /auth/token", func() bool { return tokenHits.Load() >= 1 })
	if _, down := held.unreachableError(); down {
		t.Fatal("HTTP 503 from live backend marked carrier unreachable")
	}
	if _, err := held.Manifest(context.Background()); err != nil {
		t.Fatalf("manifest on live backend with 503 renewal failed: %v", err)
	}
}

// TestCarrierCarryUpgradeOnlyMarksReachableOn101 verifies that a failed
// CarryUpgrade attempt against an unreachable peer does not flip reachability,
// while a real upstream 101 Switching Protocols does.
func TestCarrierCarryUpgradeOnlyMarksReachableOn101(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	probeRetryMin = time.Hour
	probeActiveMax = time.Hour
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer"})
		case "/bootstrap.json":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer", "backendName": "Peer"})
		case "/auth/ticket":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ticket":      "tk-1",
				"expiresAtMs": time.Now().Add(time.Minute).UnixMilli(),
			})
		case "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			_, _, _ = conn.Read(r.Context())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var down atomic.Bool
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if down.Load() {
			return nil, errors.New("simulated unreachable")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	})

	var reachable atomic.Int32
	manager.SetChanged(func(change SetChange) {
		if change.Action == SetReachable {
			reachable.Add(1)
		}
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	localProxy := httptest.NewServer(http.HandlerFunc(held.CarryUpgrade))
	t.Cleanup(localProxy.Close)

	// Mark peer unreachable via failed Manifest.
	down.Store(true)
	if _, err := held.Manifest(context.Background()); err == nil {
		t.Fatal("manifest while down succeeded")
	}
	waitfor.Until(t, "renewal parked while down", func() bool { return !renewalRunning() })

	// A failed CarryUpgrade attempt must NOT mark the carrier reachable.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if conn, _, err := websocket.Dial(ctx, localProxy.URL, nil); err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("CarryUpgrade while peer is down unexpectedly succeeded")
	}
	if _, isDown := held.unreachableError(); !isDown {
		t.Fatal("failed CarryUpgrade flipped unreachable carrier to reachable")
	}
	if reachable.Load() != 0 {
		t.Fatalf("failed CarryUpgrade emitted %d SetReachable events, want 0", reachable.Load())
	}

	// Bring peer back online: a real 101 Switching Protocols marks reachable.
	down.Store(false)
	conn, resp, err := websocket.Dial(ctx, localProxy.URL, nil)
	if err != nil {
		t.Fatalf("CarryUpgrade once online: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitfor.Until(t, "101 upgrade emitted SetReachable", func() bool { return reachable.Load() == 1 })
	if _, isDown := held.unreachableError(); isDown {
		t.Fatal("carrier still marked unreachable after 101 upgrade")
	}
	waitfor.Until(t, "renewal restarted after 101 upgrade", renewalRunning)
}

// TestCarrierManifestBodyReadErrorDoesNotMarkUnreachable verifies that a
// non-transport failure after client.Do succeeded (such as a truncated response
// body) does not park the carrier as unreachable and trigger a probe flap loop.
func TestCarrierManifestBodyReadErrorDoesNotMarkUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer"})
		case "/bootstrap.json":
			// Advertise a 100-byte body, write 5 bytes, then close the TCP conn
			// so client.Do succeeds with 200 and io.ReadAll fails with UnexpectedEOF.
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ba`))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	manager, dir := newManager(t)
	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Manifest(context.Background()); err == nil {
		t.Fatal("truncated manifest body succeeded, want error")
	}
	if _, down := held.unreachableError(); down {
		t.Fatal("body read error after HTTP 200 falsely marked carrier unreachable")
	}
}

// TestCarrierProberTwoPhaseBackoffAndWakeReset verifies the exact two-phase
// backoff schedule (1s -> 2s -> 4s -> cap, then dormant interval after
// probeDormantAfter), immediate wake + fresh 1s reset on NotifyNetworkChange,
// and silent reset back to 1s on a failed ForceProbe.
func TestCarrierProberTwoPhaseBackoffAndWakeReset(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	prevDormantAfter, prevWakeFor, prevDormantInterval := probeDormantAfter, probeWakeActiveFor, probeDormantInterval
	prevAfter, prevNow := probeAfter, probeNow

	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}
	probeNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}

	waits := make(chan time.Duration, 16)
	fire := make(chan time.Time)
	probeAfter = func(d time.Duration) <-chan time.Time {
		waits <- d
		return fire
	}
	probeRetryMin = time.Second
	probeActiveMax = 4 * time.Second
	probeDormantAfter = 10 * time.Second
	probeWakeActiveFor = 5 * time.Second
	probeDormantInterval = 30 * time.Second
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
		probeDormantAfter, probeWakeActiveFor, probeDormantInterval = prevDormantAfter, prevWakeFor, prevDormantInterval
		probeAfter, probeNow = prevAfter, prevNow
	})

	nextWait := func(want time.Duration) {
		t.Helper()
		select {
		case got := <-waits:
			if got != want {
				t.Fatalf("probe wait = %v, want %v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for probe delay %v", want)
		}
	}

	var dials atomic.Int32
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("offline")
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: "http://127.0.0.1:1", SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	// Trigger unreachable state.
	if _, err := held.Manifest(context.Background()); err == nil {
		t.Fatal("manifest while offline succeeded")
	}

	// Active fast phase: 1s -> 2s -> 4s -> 4s (capped at probeActiveMax).
	nextWait(time.Second)
	advanceClock(time.Second)
	fire <- probeNow()

	nextWait(2 * time.Second)
	advanceClock(2 * time.Second)
	fire <- probeNow()

	nextWait(4 * time.Second)
	advanceClock(4 * time.Second)
	fire <- probeNow()

	nextWait(4 * time.Second)
	advanceClock(4 * time.Second) // total elapsed = 11s >= probeDormantAfter (10s)
	fire <- probeNow()

	// Dormant phase: flat 30s.
	nextWait(30 * time.Second)

	// NotifyNetworkChange wakes immediately and resets the next retry to 1s (not 2s).
	dialsBeforeWake := dials.Load()
	manager.NotifyNetworkChange()
	nextWait(time.Second)
	if dials.Load() == dialsBeforeWake {
		t.Fatal("NotifyNetworkChange did not run an immediate probe")
	}

	// Re-enter dormant phase, then run a failed ForceProbe: prober resets to 1s
	// without firing a duplicate immediate probe.
	advanceClock(15 * time.Second)
	fire <- probeNow()
	nextWait(30 * time.Second)

	if _, err := held.Manifest(transport.WithForceProbe(context.Background())); err == nil {
		t.Fatal("ForceProbe while offline succeeded")
	}
	nextWait(time.Second)
}

// TestCarrierPassiveDemandNudgesProberWithFloor verifies that passive manifest
// cache hits nudge the prober once probeDemandFloor has elapsed, and do not
// nudge again within the floor.
func TestCarrierPassiveDemandNudgesProberWithFloor(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	prevFloor := probeDemandFloor
	prevAfter, prevNow := probeAfter, probeNow

	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}
	probeNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	waits := make(chan time.Duration, 16)
	probeAfter = func(d time.Duration) <-chan time.Time {
		waits <- d
		return make(chan time.Time)
	}
	probeRetryMin = 5 * time.Minute
	probeActiveMax = 5 * time.Minute
	probeDemandFloor = 30 * time.Second
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
		probeDemandFloor = prevFloor
		probeAfter, probeNow = prevAfter, prevNow
	})

	var dials atomic.Int32
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("offline")
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: "http://127.0.0.1:1", SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = held.Manifest(context.Background())
	<-waits // initial probe wait armed

	// Within the 30s floor: passive cache hit does NOT advance lastProbeAt or queue a nudge.
	held.reachMu.Lock()
	initialProbeAt := held.lastProbeAt
	held.reachMu.Unlock()
	advanceClock(10 * time.Second)
	dialsBefore := dials.Load()
	_, _ = held.Manifest(context.Background())
	held.reachMu.Lock()
	afterBlocked := held.lastProbeAt
	pendingBlocked := held.pendingSignal
	held.reachMu.Unlock()
	if !afterBlocked.Equal(initialProbeAt) {
		t.Fatalf("lastProbeAt moved from %v to %v inside probeDemandFloor", initialProbeAt, afterBlocked)
	}
	if pendingBlocked != probeSignalNone {
		t.Fatalf("pendingSignal = %v inside probeDemandFloor, want none", pendingBlocked)
	}
	if dials.Load() != dialsBefore {
		t.Fatal("prober dialed inside probeDemandFloor")
	}

	// Past the 30s floor: passive cache hit nudges the prober once.
	advanceClock(25 * time.Second)
	_, _ = held.Manifest(context.Background())
	select {
	case <-waits:
	case <-time.After(5 * time.Second):
		t.Fatal("passive demand past probeDemandFloor did not nudge prober")
	}
	if dials.Load() == dialsBefore {
		t.Fatal("nudged prober did not dial")
	}
}

// TestCarrierFlappingPeerBackoffGrowsInsteadOfLoopingAt1s verifies hysteresis
// when a peer answers /healthz but immediately fails real traffic: probe waits
// climb (1s -> 2s -> 4s -> dormant) instead of repeating at 1s forever, and
// reset back to 1s only after staying reachable for probeStableAfter.
func TestCarrierFlappingPeerBackoffGrowsInsteadOfLoopingAt1s(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	prevDormantAfter, prevDormantInterval := probeDormantAfter, probeDormantInterval
	prevStable := probeStableAfter
	prevAfter, prevNow := probeAfter, probeNow

	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}
	probeNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}

	waits := make(chan time.Duration, 16)
	fire := make(chan time.Time)
	probeAfter = func(d time.Duration) <-chan time.Time {
		waits <- d
		return fire
	}
	probeRetryMin = time.Second
	probeActiveMax = 4 * time.Second
	probeDormantAfter = 10 * time.Second
	probeDormantInterval = 30 * time.Second
	probeStableAfter = 30 * time.Second
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
		probeDormantAfter, probeDormantInterval = prevDormantAfter, prevDormantInterval
		probeStableAfter = prevStable
		probeAfter, probeNow = prevAfter, prevNow
	})

	nextWait := func(want time.Duration) {
		t.Helper()
		select {
		case got := <-waits:
			if got != want {
				t.Fatalf("probe wait = %v, want %v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for probe delay %v", want)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	manager, dir := newManager(t)
	var reachable atomic.Int32
	manager.SetChanged(func(change SetChange) {
		if change.Action == SetReachable {
			reachable.Add(1)
		}
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate repeated flap: transport failure marks unreachable -> /healthz
	// succeeds -> immediate failure re-marks unreachable inside probeStableAfter.
	flap := func(wantWait time.Duration, step time.Duration, wantReachable int32) {
		t.Helper()
		held.markUnreachable(errors.New("ws dial failed"))
		nextWait(wantWait)
		advanceClock(step)
		fire <- probeNow()
		waitfor.Until(t, "healthz marked reachable", func() bool { return reachable.Load() == wantReachable })
	}

	flap(time.Second, time.Second, 1)
	flap(2*time.Second, 2*time.Second, 2)
	flap(4*time.Second, 4*time.Second, 3)
	flap(4*time.Second, 4*time.Second, 4) // elapsed = 11s >= probeDormantAfter (10s)
	// Past probeDormantAfter, flapping drops to dormant cadence instead of looping at 1s.
	flap(30*time.Second, time.Second, 5)

	// Once the peer stays reachable past probeStableAfter, a fresh outage starts at 1s again.
	advanceClock(probeStableAfter)
	held.markUnreachable(errors.New("new outage"))
	nextWait(time.Second)
}

// TestCarrierCallerDeadlineDoesNotMarkUnreachable verifies that a caller whose
// own context deadline expires does not falsely mark a slow but live peer as
// unreachable.
func TestCarrierCallerDeadlineDoesNotMarkUnreachable(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bootstrap.json":
			select {
			case <-unblock:
				_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer", "backendName": "Peer"})
			case <-r.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(unblock)
		srv.Close()
	})

	manager, dir := newManager(t)
	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := held.Manifest(shortCtx); err == nil {
		t.Fatal("Manifest under expired caller deadline succeeded")
	}
	if _, down := held.unreachableError(); down {
		t.Fatal("caller DeadlineExceeded falsely marked carrier unreachable")
	}
}

// TestCarrierCloseDuringInFlightProbe verifies that Manager.Close cancels an
// in-flight /healthz probe promptly and waits for the probe goroutine to exit.
func TestCarrierCloseDuringInFlightProbe(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	probeRetryMin = 5 * time.Millisecond
	probeActiveMax = 10 * time.Millisecond
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
	})

	inProbe := make(chan struct{})
	probeCanceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			select {
			case inProbe <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case <-probeCanceled:
			default:
				close(probeCanceled)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var down atomic.Bool
	down.Store(true)
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if down.Load() {
			return nil, errors.New("initial offline")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	// Fail initial manifest while down to start prober, then allow TCP connect so
	// the prober blocks in-flight on /healthz.
	_, _ = held.Manifest(context.Background())
	down.Store(false)

	select {
	case <-inProbe:
	case <-time.After(5 * time.Second):
		t.Fatal("prober did not enter /healthz probe")
	}

	done := make(chan struct{})
	go func() {
		manager.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return promptly during in-flight probe")
	}
	select {
	case <-probeCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel in-flight /healthz request")
	}
}

// TestReconcileOwnDevicesSkipsUnreachableCarrier verifies that own-device
// reconciliation does not redial a peer whose carrier is already marked
// unreachable.
func TestReconcileOwnDevicesSkipsUnreachableCarrier(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	probeRetryMin = time.Hour
	probeActiveMax = time.Hour
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
	})

	var dials atomic.Int32
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("offline")
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		OwnDevice: true, RefreshRecovery: &legacy, Nickname: " Nexus\n",
		BackendID: "peer", Endpoint: "http://127.0.0.1:1", SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	// Mark carrier unreachable via Manifest.
	_, _ = held.Manifest(context.Background())

	dialsBefore := dials.Load()
	failed := manager.ReconcileOwnDevices(context.Background(), OwnDeviceHooks{
		Snapshot: func() (owndevices.List, error) { return owndevices.List{}, nil },
	})
	if !failed {
		t.Fatal("ReconcileOwnDevices reported success for unreachable peer, want failed=true")
	}
	if dials.Load() != dialsBefore {
		t.Fatalf("ReconcileOwnDevices dialed %d times for already-unreachable peer, want 0", dials.Load()-dialsBefore)
	}
	// The cached answer names the computer as this installation calls it.
	if got := held.ownError(); !strings.HasPrefix(got, "attachedbackends: Nexus (peer) is unreachable: ") {
		t.Fatalf("own-device sync error = %q, want it to name Nexus", got)
	}
	if _, err := held.Manifest(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "attachedbackends: Nexus (peer) is unreachable: ") {
		t.Fatalf("cached unreachable manifest = %v, want it to name Nexus", err)
	}
}

// TestCarrierOpenRPCRedactsTicketBeforeCachingUnreachable verifies that when
// websocket.Dial fails after minting a one-use socket ticket, the ticket URL
// never leaks into cached unreachable errors or Settings OwnDeviceSyncError.
func TestCarrierOpenRPCRedactsTicketBeforeCachingUnreachable(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	probeRetryMin = time.Hour
	probeActiveMax = time.Hour
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
	})

	const secretTicket = "secret-one-use-ticket-xyz"
	var dropDial atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/ticket":
			dropDial.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ticket":      secretTicket,
				"expiresAtMs": time.Now().Add(time.Minute).UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dropDial.Load() {
			return nil, errors.New("simulated ws drop after ticket mint")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		OwnDevice: true, RefreshRecovery: &legacy,
		BackendID: "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.openRPC(context.Background(), "own-devices"); err == nil {
		t.Fatal("openRPC with dropped ws dial succeeded, want error")
	} else if strings.Contains(err.Error(), secretTicket) {
		t.Fatalf("openRPC error leaked ticket: %v", err)
	}

	cachedErr, down := held.unreachableError()
	if !down {
		t.Fatal("carrier was not marked unreachable after transport ws dial failure")
	}
	if strings.Contains(cachedErr.Error(), secretTicket) {
		t.Fatalf("cached unreachable error leaked ticket: %v", cachedErr)
	}

	// ReconcileOwnDevices copies cached error into OwnDeviceSyncError for Settings.
	_ = manager.ReconcileOwnDevices(context.Background(), OwnDeviceHooks{
		Snapshot: func() (owndevices.List, error) { return owndevices.List{}, nil },
	})
	if syncErr := held.ownError(); strings.Contains(syncErr, secretTicket) {
		t.Fatalf("OwnDeviceSyncError leaked ticket: %q", syncErr)
	}
}

// TestCarrierProbeRecognizesStartingPeerAndSurfacesStartupProgress verifies
// that when a cached-offline peer comes back in booting/migrating mode
// (/healthz returns version with empty backendId while /bootstrap.json returns
// typed 503 startup progress), the prober clears the offline cache so passive
// Manifest polls surface the live startup progress.
func TestCarrierProbeRecognizesStartingPeerAndSurfacesStartupProgress(t *testing.T) {
	prevMin, prevMax := probeRetryMin, probeActiveMax
	probeRetryMin = 20 * time.Millisecond
	probeActiveMax = 40 * time.Millisecond
	t.Cleanup(func() {
		probeRetryMin, probeActiveMax = prevMin, prevMax
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "0.1.0", "backendId": ""})
		case "/bootstrap.json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"reason": "starting",
				"phase":  "migrating",
				"detail": "Running migrations",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var down atomic.Bool
	down.Store(true)
	manager, dir := newManager(t)
	manager.SetNetwork(func() string { return "self" }, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if down.Load() {
			return nil, errors.New("offline")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	})

	var reachable atomic.Int32
	manager.SetChanged(func(change SetChange) {
		if change.Action == SetReachable {
			reachable.Add(1)
		}
	})

	legacy := false
	seed(t, dir, deviceclient.Session{
		RefreshRecovery: &legacy,
		BackendID:       "peer", Endpoint: srv.URL, SessionID: "session", Credential: "cred-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Manifest(context.Background()); err == nil {
		t.Fatal("initial offline manifest succeeded")
	}

	// Bring the peer up in starting/migrating mode.
	down.Store(false)
	waitfor.Until(t, "starting peer cleared offline cache", func() bool { return reachable.Load() == 1 })

	_, err = held.Manifest(context.Background())
	var starting *transport.BackendStartingError
	if !errors.As(err, &starting) {
		t.Fatalf("Manifest error = %v, want *transport.BackendStartingError", err)
	}
	if starting.Progress.Phase != "migrating" {
		t.Fatalf("starting phase = %q, want migrating", starting.Progress.Phase)
	}
}
