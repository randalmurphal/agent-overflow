package attachedbackends

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
)

// abandonPeer is a far computer whose renewal answers with refusal, or
// rotates when refusal is empty (the owner confirmed the pairing).
func abandonPeer(t *testing.T, refusal string) (*Manager, string, *peer, *[]SetChange) {
	t.Helper()
	manager, dir := newManager(t)
	p := newPeer(t)
	p.mu.Lock()
	p.refusal = refusal
	p.mu.Unlock()
	seedPeer(t, dir, p, true)
	var changes []SetChange
	manager.SetChanged(func(change SetChange) { changes = append(changes, change) })
	return manager, dir, p, &changes
}

// The far computer withdrew the invitation (the SSH console's cancel): its
// renewal ends the session, so the pairing is forgotten here and announced
// as a removal nobody else made.
func TestAbandonForgetsAPairingTheFarComputerEnded(t *testing.T) {
	remotetest.Require(t)
	for _, refusal := range []string{"revoked_session", "unknown_session"} {
		manager, dir, _, changes := abandonPeer(t, refusal)
		outcome, err := manager.Abandon(t.Context(), "peer", "session")
		if err != nil || outcome != AbandonRemoved {
			t.Fatalf("%s: abandon = %v, %v", refusal, outcome, err)
		}
		if _, err := deviceclient.LoadSession(dir, "peer"); !errors.Is(err, deviceclient.ErrNoSession) {
			t.Fatalf("%s: the ended pairing stayed: %v", refusal, err)
		}
		if len(*changes) != 1 || (*changes)[0].Action != SetRemoved || (*changes)[0].Reason != "" {
			t.Fatalf("%s: observer told %v", refusal, *changes)
		}
		if manager.Carrier(context.Background(), "peer") != nil {
			t.Fatalf("%s: the ended pairing kept a carrier", refusal)
		}
	}
}

// Still awaiting its owner, confirmed meanwhile, or silent: the far
// computer's owner can still approve it, so it stays for its own wait.
func TestAbandonKeepsAPairingTheFarComputerHasNotEnded(t *testing.T) {
	remotetest.Require(t)
	for name, refusal := range map[string]string{"awaiting": "pending_confirmation", "confirmed": ""} {
		manager, dir, p, changes := abandonPeer(t, refusal)
		outcome, err := manager.Abandon(t.Context(), "peer", "session")
		if err != nil || outcome != AbandonKept {
			t.Fatalf("%s: abandon = %v, %v", name, outcome, err)
		}
		if stored, err := deviceclient.LoadSession(dir, "peer"); err != nil || stored.SessionID != "session" {
			t.Fatalf("%s: the pairing was forgotten: %+v, %v", name, stored, err)
		}
		if p.rotations.Load() == 0 || len(*changes) != 0 {
			t.Fatalf("%s: asked %d times, told %v", name, p.rotations.Load(), *changes)
		}
	}
	manager, dir, p, _ := abandonPeer(t, "")
	p.Close()
	if outcome, err := manager.Abandon(t.Context(), "peer", "session"); err != nil || outcome != AbandonKept {
		t.Fatalf("unanswered: abandon = %v, %v", outcome, err)
	}
	if _, err := deviceclient.LoadSession(dir, "peer"); err != nil {
		t.Fatalf("an unanswered pairing was forgotten: %v", err)
	}
}

// A later pairing with the computer replaced the abandoned one: nothing is
// asked or touched.
func TestAbandonLeavesAReplacingPairingAlone(t *testing.T) {
	remotetest.Require(t)
	manager, dir, p, changes := abandonPeer(t, "revoked_session")
	outcome, err := manager.Abandon(t.Context(), "peer", "an-earlier-session")
	if err != nil || outcome != AbandonReplaced {
		t.Fatalf("abandon = %v, %v", outcome, err)
	}
	if _, err := deviceclient.LoadSession(dir, "peer"); err != nil || p.rotations.Load() != 0 || len(*changes) != 0 {
		t.Fatalf("touched the replacing pairing: %v, %d renewals, %v", err, p.rotations.Load(), *changes)
	}
}

// Await waits for the pairing it names, not a later one with the computer.
func TestAwaitRefusesAPairingItDidNotStart(t *testing.T) {
	remotetest.Require(t)
	manager, dir := newManager(t)
	p := newPeer(t)
	seedPeer(t, dir, p, true)
	if err := manager.Await(context.Background(), "peer", "an-earlier-session"); !errors.Is(err, ErrPairingReplaced) {
		t.Fatalf("Await of a replaced pairing = %v", err)
	}
	if err := manager.Await(context.Background(), "peer", "session"); err != nil {
		t.Fatalf("Await of the stored pairing = %v", err)
	}
}

// A setup that pairs whatever computer an invitation names never replaces a
// stored pairing with it, and refuses before the invitation is spent.
func TestAddUnpairedRefusesAComputerAlreadyPaired(t *testing.T) {
	remotetest.Require(t)
	var redemptions atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redemptions.Add(1)
		http.Error(w, "unexpected", http.StatusTeapot)
	}))
	t.Cleanup(server.Close)
	manager, dir := newManager(t)
	legacy := false
	seed(t, dir, deviceclient.Session{RefreshRecovery: &legacy, BackendID: "peer", Endpoint: server.URL, SessionID: "working", Credential: "c"})
	payload, err := json.Marshal(deviceclient.Link{Version: deviceclient.LinkVersion, Purpose: "own-device", BackendID: "peer", Endpoint: server.URL, Token: "one-time"})
	if err != nil {
		t.Fatal(err)
	}
	link := server.URL + "/#" + deviceclient.LinkFragmentPrefix + base64.RawURLEncoding.EncodeToString(payload)
	if _, err := manager.AddUnpaired(t.Context(), link); !errors.Is(err, ErrAlreadyConnected) {
		t.Fatalf("AddUnpaired of a paired computer = %v", err)
	}
	if stored, err := deviceclient.LoadSession(dir, "peer"); err != nil || stored.SessionID != "working" || redemptions.Load() != 0 {
		t.Fatalf("the working pairing was disturbed: %+v, %v, %d requests", stored, err, redemptions.Load())
	}
}
