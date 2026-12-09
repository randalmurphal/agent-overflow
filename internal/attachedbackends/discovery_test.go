package attachedbackends

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/nearby"
	"agent-overflow/internal/pairbootstrap"
)

func discoveryServer(t *testing.T, handle func(http.ResponseWriter, *http.Request)) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.Method != http.MethodPost || r.URL.Path != pairbootstrap.Path {
			t.Errorf("unexpected discovery request %s %s TLS=%t", r.Method, r.URL.Path, r.TLS != nil)
		}
		for _, header := range []string{"Authorization", "Cookie", "X-Ao-Session", "X-Ao-Device-Key"} {
			if r.Header.Get(header) != "" {
				t.Errorf("discovery carried %s", header)
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != `{"op":"info"}` {
			t.Errorf("discovery body=%q error=%v", body, err)
		}
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

// TestDiscoveryKeyTellsHintSetsApartAndIgnoresNames — overlapping scans
// share one flight only when they brought the same addresses. The name is
// the probe's to replace, so it never splits a flight.
func TestDiscoveryKeyTellsHintSetsApartAndIgnoresNames(t *testing.T) {
	a := []DiscoveredComputer{{BackendID: "id", Name: "one", Address: "10.0.0.1:8443", Network: "tailnet"}}
	renamed := []DiscoveredComputer{{BackendID: "id", Name: "two", Address: "10.0.0.1:8443", Network: "tailnet"}}
	moved := []DiscoveredComputer{{BackendID: "id", Name: "one", Address: "10.0.0.2:8443", Network: "tailnet"}}
	if discoveryKey(a) != discoveryKey(renamed) {
		t.Error("a hint's name split the flight")
	}
	if discoveryKey(a) == discoveryKey(moved) || discoveryKey(a) == discoveryKey(nil) {
		t.Error("a different hint set shared the flight")
	}
}

func TestDiscoveryProbesRealTLSWithoutCredentialsAndAggregatesReachableRoutes(t *testing.T) {
	manager, _ := newManager(t)
	id := entityid.New()
	serve := func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(t, w, computerInfo{BackendID: id, Name: "Actual device name", Open: true})
	}
	lan := discoveryServer(t, serve)
	tailnet := discoveryServer(t, serve)
	dead := discoveryServer(t, serve)
	dead.Close()
	candidates := []DiscoveredComputer{
		{BackendID: id, Name: "untrusted name", Address: tailnet.URL, Network: "tailnet"},
		{BackendID: id, Address: dead.URL, Network: "lan"},
		{BackendID: id, Name: "wrong name", Address: lan.URL, Network: "lan"},
	}
	got, err := manager.probeCandidates(context.Background(), candidates)
	want := []DiscoveredComputer{{BackendID: id, Name: "Actual device name", Address: lan.URL, Network: "lan"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("discovery=%+v error=%v want=%+v", got, err, want)
	}
	sessions, err := deviceclient.ListSessions(manager.dir)
	if err != nil || len(sessions) != 0 {
		t.Fatalf("probe persisted trust: sessions=%+v error=%v", sessions, err)
	}
	// An unreachable LAN route must not hide the same host's working tailnet route.
	lan.Close()
	got, err = manager.probeCandidates(context.Background(), candidates)
	want[0].Address, want[0].Network = tailnet.URL, "tailnet"
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("fallback=%+v error=%v want=%+v", got, err, want)
	}
}

func TestDiscoveryRejectsMismatchedClosedAndMalformedHosts(t *testing.T) {
	manager, _ := newManager(t)
	id := entityid.New()
	var redirectRequests atomic.Int32
	redirect := discoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
		redirectRequests.Add(1)
		writeTestJSON(t, w, computerInfo{BackendID: id, Name: "Redirect target", Open: true})
	})
	cases := []struct {
		name   string
		handle func(http.ResponseWriter, *http.Request)
	}{
		{"different identity", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(t, w, computerInfo{BackendID: entityid.New(), Name: "Other", Open: true})
		}},
		{"pairing closed", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(t, w, computerInfo{BackendID: id, Name: "Closed", Open: false})
		}},
		{"not available", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }},
		{"malformed JSON", func(w http.ResponseWriter, r *http.Request) { writeTestBody(t, w, `{"backendId":`) }},
		{"invalid identity", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(t, w, computerInfo{BackendID: "not-a-backend-id", Name: "Bad ID", Open: true})
		}},
		{"missing name", func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(t, w, computerInfo{BackendID: id, Open: true})
		}},
		{"oversized body", func(w http.ResponseWriter, r *http.Request) { writeTestBody(t, w, strings.Repeat(" ", 4097)) }},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirect.URL+pairbootstrap.Path, http.StatusTemporaryRedirect)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := discoveryServer(t, tc.handle)
			got, err := manager.probeCandidates(context.Background(), []DiscoveredComputer{{BackendID: id, Address: server.URL, Network: "lan"}})
			if err != nil || len(got) != 0 {
				t.Fatalf("accepted %+v error=%v", got, err)
			}
		})
	}
	if redirectRequests.Load() != 0 {
		t.Fatal("followed an untrusted discovery redirect")
	}
}

func TestDiscoveryExcludesSelfAndSavedProfilesBeforeAndAfterProbing(t *testing.T) {
	manager, dir := newManager(t)
	self, known := entityid.New(), entityid.New()
	manager.SetNetwork(func() string { return self }, nil)
	seed(t, dir, deviceclient.Session{BackendID: known, BackendName: "Saved", Endpoint: "https://saved.invalid", SessionID: "session", Credential: "credential"})
	var calls atomic.Int32
	selfServer := discoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeTestJSON(t, w, computerInfo{BackendID: self, Name: "Self", Open: true})
	})
	knownServer := discoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeTestJSON(t, w, computerInfo{BackendID: known, Name: "Saved", Open: true})
	})
	candidates := []DiscoveredComputer{{BackendID: self, Address: selfServer.URL, Network: "lan"}, {BackendID: known, Address: knownServer.URL, Network: "lan"}}
	got, err := manager.probeCandidates(context.Background(), candidates)
	if err != nil || len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("known hints discovery=%+v calls=%d error=%v", got, calls.Load(), err)
	}
	for i := range candidates {
		candidates[i].BackendID = ""
		candidates[i].Network = "tailnet"
	}
	got, err = manager.probeCandidates(context.Background(), candidates)
	if err != nil || len(got) != 0 || calls.Load() != 2 {
		t.Fatalf("unidentified hints discovery=%+v calls=%d error=%v", got, calls.Load(), err)
	}
}

// TestDisabledLANDiscoverySendsNoMulticast: an isolated instance confined to
// this machine probes only the hints it was given. It never enumerates
// interfaces for a multicast scan, and with no hints it says why nothing
// can be found instead of answering an empty scan.
func TestDisabledLANDiscoverySendsNoMulticast(t *testing.T) {
	remotetest.Require(t)
	previous := nearby.Interfaces
	t.Cleanup(func() { nearby.Interfaces = previous })
	var scans atomic.Int32
	nearby.Interfaces = func() ([]net.Interface, error) {
		scans.Add(1)
		return nil, nil
	}
	manager, _ := newManager(t)
	manager.DisableLANDiscovery()
	if got, err := manager.Discover(context.Background(), nil); !errors.Is(err, nearby.ErrIsolated) || len(got) != 0 {
		t.Fatalf("discovery = %+v, %v; want nearby.ErrIsolated", got, err)
	}
	id := entityid.New()
	hinted := discoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(t, w, computerInfo{BackendID: id, Name: "Typed computer", Open: true})
	})
	got, err := manager.Discover(context.Background(), []DiscoveredComputer{{Address: hinted.URL, Network: "tailnet"}})
	want := []DiscoveredComputer{{BackendID: id, Name: "Typed computer", Address: hinted.URL, Network: "tailnet"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("hinted discovery = %+v, %v; want %+v", got, err, want)
	}
	if n := scans.Load(); n != 0 {
		t.Fatalf("disabled LAN discovery enumerated interfaces for %d multicast scans", n)
	}
}

// writeTestJSON answers a fixture request with v; a failed write fails the
// test from the handler goroutine.
func writeTestJSON(t *testing.T, w io.Writer, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("write fixture response: %v", err)
	}
}

func writeTestBody(t *testing.T, w io.Writer, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write fixture response: %v", err)
	}
}
