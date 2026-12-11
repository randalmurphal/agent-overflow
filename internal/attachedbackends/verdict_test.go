package attachedbackends

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/transport"
)

// peer stands in for one attached backend's credential routes and manifest.
// It honours only the credential it most recently issued, and a rotation
// either issues the next one or refuses with a reason — the two answers a
// real backend gives an aged credential and a revoked session.
type peer struct {
	*httptest.Server
	mu         sync.Mutex
	credential string
	refusal    string
	// starting, when set, is the report the manifest answers with.
	starting *startupprogress.Progress
	// window is how long each issued credential lasts; an hour unless a
	// test shortens it to bring the next renewal due.
	window    time.Duration
	rotations atomic.Int32
	// held, when set, parks every rotation: it is signalled when one
	// arrives, and the rotation is answered once release is closed.
	held    chan struct{}
	release chan struct{}
}

// newPeer honours nothing until its first rotation: the credential a test
// seeds is one that has aged out.
func newPeer(t *testing.T) *peer {
	t.Helper()
	p := &peer{window: time.Hour}
	p.Server = httptest.NewServer(http.HandlerFunc(p.route))
	t.Cleanup(p.Close)
	return p
}

func (p *peer) honours(r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.credential != "" && r.Header.Get(deviceclient.SessionCredentialHeader) == p.credential
}

// revoke ends the session: nothing is honoured and every rotation refuses.
func (p *peer) revoke() {
	p.mu.Lock()
	p.credential, p.refusal = "", "revoked_session"
	p.mu.Unlock()
}

func (p *peer) route(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/bootstrap.json":
		if !p.honours(r) {
			http.NotFound(w, r)
			return
		}
		p.mu.Lock()
		starting := p.starting
		p.mu.Unlock()
		if starting != nil {
			startupprogress.Write(w, *starting)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"backendId": "peer", "backendName": "Peer"})
	case "/auth/ticket":
		if !p.honours(r) {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"ticket": "ticket"})
	case "/auth/token/recover":
		var req struct {
			NextRefreshSecret string `json:"nextRefreshSecret"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if p.held != nil {
			p.held <- struct{}{}
			<-p.release
		}
		issued := int(p.rotations.Add(1))
		p.mu.Lock()
		refusal := p.refusal
		if refusal == "" {
			p.credential = "credential-" + strconv.Itoa(issued)
		}
		credential, window := p.credential, p.window
		p.mu.Unlock()
		if refusal != "" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"reason": refusal})
			return
		}
		secret := req.NextRefreshSecret
		if secret == "" {
			secret = "refresh-" + strconv.Itoa(issued)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sessionId":          "session",
			"credential":         credential,
			"expiresAtMs":        time.Now().Add(window).UnixMilli(),
			"refreshSecret":      secret,
			"refreshExpiresAtMs": time.Now().Add(24 * time.Hour).UnixMilli(),
		})
	default:
		http.NotFound(w, r)
	}
}

// seedPeer stores a live-looking session on p holding credential-0, which
// p no longer honours.
func seedPeer(t *testing.T, dir string, p *peer, own bool) {
	t.Helper()
	seed(t, dir, deviceclient.Session{
		OwnDevice: own,
		BackendID: "peer", Endpoint: p.URL, SessionID: "session", Credential: "credential-0",
		ExpiresAtMs:   time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret: "refresh-0", RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	})
}

// TestManifestRotatesAnAgedCredentialAndRetiresARevokedSession — a refused
// manifest is ambiguous, and the rotation is what tells an aged credential
// from a session the far side ended: the first serves after one renewal,
// the second is a typed verdict that evicts the carrier and tells the
// observer, instead of the 503 every outage answers.
func TestManifestRotatesAnAgedCredentialAndRetiresARevokedSession(t *testing.T) {
	remotetest.Require(t)
	manager, dir := newManager(t)
	p := newPeer(t)
	seedPeer(t, dir, p, false)
	var ended []SetChange
	manager.SetChanged(func(change SetChange) {
		if change.Action == SetRemoved {
			ended = append(ended, change)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := held.Manifest(ctx)
	if err != nil {
		t.Fatalf("manifest with an aged credential: %v", err)
	}
	if manifest.BackendID != "peer" || p.rotations.Load() != 1 {
		t.Fatalf("manifest = %+v after %d rotations, want the peer's after one", manifest, p.rotations.Load())
	}
	if stored, err := deviceclient.LoadSession(dir, "peer"); err != nil || stored.Credential != "credential-1" {
		t.Fatalf("stored credential = %q (%v), want the rotated one", stored.Credential, err)
	}
	if len(ended) != 0 {
		t.Fatalf("an aged credential ended the session: %v", ended)
	}

	p.revoke()
	_, err = held.Manifest(ctx)
	if !errors.Is(err, transport.ErrAttachedSessionEnded) || !errors.Is(err, deviceclient.ErrSessionEnded) {
		t.Fatalf("manifest after revocation = %v, want the typed verdict", err)
	}
	if len(ended) != 1 || ended[0].ID != "peer" || ended[0].Reason != RemovedByComputer {
		t.Fatalf("observer told %v, want the one ended pairing with its reason", ended)
	}
	// Nothing replaced the pairing the verdict ended, so acting on it ends
	// that computer's work, once, naming it as that pairing did (with no
	// nickname or name, its address).
	if name, ended := manager.TakeVerdict("peer"); !ended || name != p.URL {
		t.Errorf("the verdict reads ended=%v naming %q, want ended naming the computer", ended, name)
	}
	if _, ended := manager.TakeVerdict("peer"); ended {
		t.Error("the verdict was reported twice")
	}
	if manager.Carrier(context.Background(), "peer") != nil {
		t.Error("a revoked pairing still has a carrier")
	}
	if _, err := deviceclient.LoadSession(dir, "peer"); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Errorf("profile after revocation: %v, want it gone", err)
	}
	if profiles := manager.Attached(); len(profiles) != 0 {
		t.Errorf("attached after revocation = %+v, want none", profiles)
	}
}

// A verdict ends nothing once a pairing with that computer is saved again,
// here by another process, which this manager first sees when it opens the
// profile: the work continues under the pairing that replaced the ended one.
func TestAVerdictEndsNothingOnceAPairingIsSavedAgain(t *testing.T) {
	remotetest.Require(t)
	manager, dir := newManager(t)
	p := newPeer(t)
	seedPeer(t, dir, p, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	held, err := manager.carrier(ctx, "peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Manifest(ctx); err != nil {
		t.Fatalf("manifest before the revocation: %v", err)
	}
	p.revoke()
	if _, err := held.Manifest(ctx); !errors.Is(err, deviceclient.ErrSessionEnded) {
		t.Fatalf("manifest after revocation = %v, want the verdict", err)
	}

	seedPeer(t, dir, p, false)
	if _, err := manager.carrier(ctx, "peer"); err != nil {
		t.Fatal(err)
	}
	if _, ended := manager.TakeVerdict("peer"); ended {
		t.Fatal("a verdict on the replaced pairing still reads as the last pairing's end")
	}
}

// TestManifestReportsAStartingPeer: a peer answering its manifest with a
// starting report is reached and starting, not unreachable, so the hop
// can show the peer's progress.
func TestManifestReportsAStartingPeer(t *testing.T) {
	remotetest.Require(t)
	manager, dir := newManager(t)
	p := newPeer(t)
	seedPeer(t, dir, p, false)
	p.starting = &startupprogress.Progress{Phase: "store.migrate", Step: 1, Steps: 2, UpdatedAt: 7}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	held, err := manager.carrier(context.Background(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	_, err = held.Manifest(ctx)
	var starting *transport.BackendStartingError
	if !errors.As(err, &starting) {
		t.Fatalf("manifest from a starting peer = %v, want BackendStartingError", err)
	}
	if starting.Progress.Phase != "store.migrate" || starting.Progress.Steps != 2 || starting.Progress.UpdatedAt != 7 {
		t.Fatalf("report = %+v, want the peer's", starting.Progress)
	}
	if held.lastReachedMs.Load() == 0 {
		t.Error("a starting peer answered but was not recorded as reached")
	}
	if manager.Carrier(context.Background(), "peer") == nil {
		t.Error("a starting peer lost its carrier")
	}
}

// TestCarrierReopensAProfileWhoseCachedOwnerRetired — a retired owner never
// authorizes again, so a cache holding one is a miss: the file on disk is
// read again, and only its absence answers nil.
func TestCarrierReopensAProfileWhoseCachedOwnerRetired(t *testing.T) {
	manager, dir := newManager(t)
	seed(t, dir, deviceclient.Session{
		BackendID: "aaa", Endpoint: "https://mini.local:8443", SessionID: "s1", Credential: "c1",
	})
	first, err := manager.carrier(context.Background(), "aaa")
	if err != nil {
		t.Fatal(err)
	}
	first.client.Retire()
	second, err := manager.carrier(context.Background(), "aaa")
	if err != nil {
		t.Fatal(err)
	}
	if second == first || second.client.Retired() {
		t.Fatal("a retired owner was answered from the cache")
	}
	if second.client.Session().Credential != "c1" {
		t.Errorf("reopened credential = %q, want the stored one", second.client.Session().Credential)
	}
	second.client.Retire()
	if err := deviceclient.ForgetSession(dir, "aaa"); err != nil {
		t.Fatal(err)
	}
	if manager.Carrier(context.Background(), "aaa") != nil {
		t.Error("a retired owner with no file behind it still answers as a carrier")
	}
}

// TestRemoveWithNoLiveCarrierForgetsTheFile — a profile nothing has opened
// this launch has no owner to retire, and is removed from disk directly.
func TestRemoveWithNoLiveCarrierForgetsTheFile(t *testing.T) {
	manager, dir := newManager(t)
	seed(t, dir, deviceclient.Session{
		BackendID: "aaa", Endpoint: "https://mini.local:8443", SessionID: "s1", Credential: "c1",
	})
	if err := manager.Remove("aaa"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := deviceclient.LoadSession(dir, "aaa"); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Errorf("profile after removal: %v, want it gone", err)
	}
	if profiles := manager.Attached(); len(profiles) != 0 {
		t.Errorf("attached after removal = %+v, want none", profiles)
	}
}

// A removal that fails leaves the pairing as it was, its own-device
// exclusion included: the exclusion is what a removal adds first.
func TestARemovalThatFailsLeavesThePairingUnexcluded(t *testing.T) {
	manager, dir := newManager(t)
	seed(t, dir, deviceclient.Session{
		BackendID: "aaa", Endpoint: "https://mini.local:8443", SessionID: "s1", Credential: "c1",
	})
	if err := os.WriteFile(filepath.Join(dir, "agent-access.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Remove("aaa"); err == nil {
		t.Fatal("a removal whose agent access cannot be written succeeded")
	}
	if _, err := deviceclient.LoadSession(dir, "aaa"); err != nil {
		t.Fatalf("the failed removal took the profile: %v", err)
	}
	if excluded, err := manager.ownDeviceExcluded("aaa"); err != nil || excluded {
		t.Fatalf("the failed removal left the computer excluded=%v (%v)", excluded, err)
	}
}

// A removal whose session file cannot be deleted, or whose deletion cannot
// be made durable, fails and gives back what it took first: the pairing
// stays, and so do its agent opt-in, its exclusion, and the carrier cached
// for it, still working. Nothing announces it as removed.
func TestARemovalThatFailsKeepsTheAgentOptIn(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mode is the sessions directory's: 0500 refuses the unlink, 0300
		// allows it and refuses the directory sync after it.
		mode os.FileMode
		want string
	}{
		{name: "the unlink refused", mode: 0o500, want: "remove"},
		{name: "the sync refused", mode: 0o300, want: "sync dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, dir := newManager(t)
			const id = "0f6f8d3e-6f8b-4c39-9d5e-3a8f8f3f1c11"
			before := deviceclient.Session{BackendID: id, Endpoint: "https://mini.local:8443", SessionID: "s1", Credential: "c1"}
			seed(t, dir, before)
			if err := manager.SetAgentAccess(id, true); err != nil {
				t.Fatal(err)
			}
			held, err := manager.carrier(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			// A carrier taken out of the cache and left running would keep
			// Close waiting on its renewal; stop it before Close runs.
			t.Cleanup(func() { held.leave(errPairingForgotten) })
			var announced []SetChange
			manager.SetChanged(func(change SetChange) { announced = append(announced, change) })
			sessions := filepath.Join(dir, deviceclient.SessionsDirName)
			if err := os.Chmod(sessions, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(sessions, 0o700) })
			err = manager.Remove(id)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Remove = %v; want it to fail naming %q", err, tc.want)
			}
			if err := os.Chmod(sessions, 0o700); err != nil {
				t.Fatal(err)
			}
			unchangedCarrier(t, manager, id, held, before)
			if access, err := manager.AgentAccess(); err != nil || !access[id] {
				t.Fatalf("the failed removal left agent access %v (%v), want it kept", access, err)
			}
			if excluded, err := manager.ownDeviceExcluded(id); err != nil || excluded {
				t.Fatalf("the failed removal left the computer excluded=%v (%v)", excluded, err)
			}
			if len(announced) != 0 {
				t.Fatalf("the failed removal announced %+v", announced)
			}
		})
	}
}
