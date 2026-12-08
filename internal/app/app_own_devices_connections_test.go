package app

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/network"
	"agent-overflow/internal/owndevices"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"github.com/google/uuid"
)

type ownConnectionHost struct {
	*pairedBackend
	id      string
	profile string
}

func ownConnectionBackend(t *testing.T) ownConnectionHost {
	t.Helper()
	return ownConnectionHostOn(t, newPairedBackend(t))
}

// ownConnectionHostOn is ownConnectionBackend on a backend the caller
// served, which is how a test observes its calls.
func ownConnectionHostOn(t *testing.T, backend *pairedBackend) ownConnectionHost {
	t.Helper()
	backend.app.storeIdentity.Store(&store.Identity{BackendID: uuid.NewString(), ReplicaGeneration: uuid.NewString()})
	profile := t.TempDir()
	manager, err := newTestBackends(t, profile, "Own device", "linux")
	if err != nil {
		t.Fatal(err)
	}
	SetAttachedBackends(backend.app, manager)
	manager.SetNetwork(func() string { id, _ := BackendIdentity(backend.app); return id }, dialOwnFixture)
	id, _ := BackendIdentity(backend.app)
	return ownConnectionHost{pairedBackend: backend, id: id, profile: profile}
}

func pairOwnConnection(t *testing.T, target ownConnectionHost, source *attachedbackends.Manager, personal bool) {
	t.Helper()
	purpose := identity.PairingPurposeStandard
	if personal {
		if err := target.app.enableOwnDevices(); err != nil {
			t.Fatal(err)
		}
		if err := target.app.ensureOwnDeviceHosting(); err != nil {
			t.Fatal(err)
		}
		purpose = identity.PairingPurposeOwnDevice
	}
	invite, err := target.app.mintDevicePairingPurpose(string(identity.DeviceDesktop), "full", "", purpose, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	attached, err := source.Add(ctx, invite.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err = target.app.ConfirmDevicePairing(context.Background(), invite.LinkID); err != nil {
		t.Fatal(err)
	}
	if err = source.Await(ctx, target.id, attached.SessionID); err != nil {
		t.Fatal(err)
	}
}

func reconcileOwnConnection(t *testing.T, host ownConnectionHost) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	host.app.backends.ReconcileOwnDevices(ctx, host.app.ownDeviceHooks())
	rows, err := host.app.backends.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.OwnDeviceSyncError != "" {
			t.Fatalf("%s: %s", row.BackendID, row.OwnDeviceSyncError)
		}
	}
}

func TestOwnDeviceConnectionsJoinThreeHostsAndControllerWithoutPermanentHub(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b, c := ownConnectionBackend(t), ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, true)
	pairOwnConnection(t, b, c.app.backends, true)
	for range 3 {
		for _, host := range []ownConnectionHost{a, c, b} {
			reconcileOwnConnection(t, host)
		}
	}
	for _, host := range []ownConnectionHost{a, b, c} {
		profiles, err := host.app.backends.ConnectedOwnDeviceIDs()
		if err != nil || len(profiles) != 2 {
			t.Fatalf("host %s connections=%v: %v", host.id, profiles, err)
		}
		access, err := host.app.backends.AgentAccess()
		if err != nil || len(access) != 0 {
			t.Fatalf("membership enabled agent commands: %v %v", access, err)
		}
	}

	controller, err := newTestBackends(t, t.TempDir(), "Screen only", "linux")
	if err != nil {
		t.Fatal(err)
	}
	controller.SetNetwork(nil, dialOwnFixture)
	pairOwnConnection(t, a, controller, true)
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	hooks := controller.FrontendOwnDeviceHooks()
	controller.ReconcileOwnDevices(ctx, hooks)
	if profiles, err := controller.ConnectedOwnDeviceIDs(); err != nil || len(profiles) != 3 {
		t.Fatalf("controller did not learn all hosts: %v %v", profiles, err)
	}
	// The original intermediate host can disappear. Both another execution
	// host and a frontend-only screen retain independent credentials to C.
	if err := b.srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []*attachedbackends.Manager{a.app.backends, controller} {
		var result owndevices.List
		if err := manager.CallOwnDevice(ctx, c.id, "ListOwnDevices", &result); err != nil || !result.Enabled {
			t.Fatalf("direct path depended on stopped hub: enabled=%v %v", result.Enabled, err)
		}
	}
}

func TestOwnDeviceConnectionsDoNotEnrollOrdinaryPairings(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b := ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, false)
	reconcileOwnConnection(t, a)
	if rows := b.app.backends.Attached(); len(rows) != 0 {
		t.Fatalf("ordinary pairing created reverse grant: %+v", rows)
	}
	if snapshot, err := OwnDeviceSnapshot(a.app); err != nil || snapshot.Enabled {
		t.Fatalf("ordinary full access became own membership: %+v %v", snapshot, err)
	}
}

func TestOwnDeviceLocalRemovalSurvivesReconciliationAndRestart(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b := ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, true)
	reconcileOwnConnection(t, a)
	if err := b.app.backends.Remove(a.id); err != nil {
		t.Fatal(err)
	}
	manager, err := newTestBackends(t, b.profile, "Restarted", "linux")
	if err != nil {
		t.Fatal(err)
	}
	SetAttachedBackends(b.app, manager)
	manager.SetNetwork(func() string { return b.id }, dialOwnFixture)
	reconcileOwnConnection(t, a)
	if _, err := deviceclient.LoadSession(b.profile, a.id); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Fatalf("reconciliation restored locally removed computer: %v", err)
	}
}

func TestOwnDeviceConnectionsRetryOfflineMemberUpgradeLegacyAndPropagateRemoval(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b, c := ownConnectionBackend(t), ownConnectionBackend(t), ownConnectionBackend(t)
	var offline atomic.Bool
	_, aPort, _ := net.SplitHostPort(a.srv.Addr())
	for _, host := range []ownConnectionHost{b, c} {
		host.app.backends.SetNetwork(func() string { return host.id }, func(ctx context.Context, network, address string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(address)
			if offline.Load() && port == aPort {
				return nil, errors.New("test computer is offline")
			}
			return dialOwnFixture(ctx, network, address)
		})
	}
	// A already has an ordinary independent grant to C. Joining the approved
	// group must replace that profile with a group session, not stay one-way.
	pairOwnConnection(t, c, a.app.backends, false)
	pairOwnConnection(t, b, a.app.backends, true)
	reconcileOwnConnection(t, a)
	legacy, err := deviceclient.LoadSession(a.profile, c.id)
	if err != nil || legacy.OwnDevice {
		t.Fatalf("ordinary profile: %+v %v", legacy, err)
	}
	offline.Store(true)
	pairOwnConnection(t, b, c.app.backends, true)
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	c.app.backends.ReconcileOwnDevices(ctx, c.app.ownDeviceHooks())
	rows, err := c.app.backends.List()
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].OwnDeviceSyncError, a.id) || !strings.Contains(rows[0].OwnDeviceSyncError, "test computer is offline") {
		t.Fatalf("offline introduction was not reported with its target and cause: %+v", rows)
	}
	if _, err := deviceclient.LoadSession(c.profile, a.id); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Fatalf("offline target was spuriously paired: %v", err)
	}
	if rows := b.app.backends.Attached(); len(rows) != 2 {
		t.Fatalf("offline member prevented reachable reciprocal connection: %+v", rows)
	}
	offline.Store(false)
	reconcileOwnConnection(t, c)
	reconcileOwnConnection(t, a)
	upgraded, err := deviceclient.LoadSession(a.profile, c.id)
	if err != nil || !upgraded.OwnDevice || upgraded.SessionID == legacy.SessionID {
		t.Fatalf("approved group did not replace ordinary profile: %+v %v", upgraded, err)
	}

	// B removes C while C is not reconciling. A receives the removal through
	// B and drops C's group profile; stale membership cannot recreate it.
	stale, err := OwnDeviceSnapshot(c.app)
	if err != nil {
		t.Fatal(err)
	}
	key, err := c.app.backends.OwnIdentity()
	if err != nil {
		t.Fatal(err)
	}
	member, err := b.app.store.OwnDevice(key)
	if err != nil {
		t.Fatal(err)
	}
	member.Generation++
	member.Removed = true
	if _, err := MergeOwnDevices(b.app, []owndevices.Member{member}); err != nil {
		t.Fatal(err)
	}
	reconcileOwnConnection(t, b)
	reconcileOwnConnection(t, a)
	if _, err := deviceclient.LoadSession(a.profile, c.id); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Fatalf("removed member retained profile: %v", err)
	}
	if _, err := MergeOwnDevices(a.app, stale.Members); err != nil {
		t.Fatal(err)
	}
	reconcileOwnConnection(t, a)
	if _, err := deviceclient.LoadSession(a.profile, c.id); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Fatalf("stale catalog restored removed member: %v", err)
	}
	var snapshot owndevices.List
	if err := c.app.backends.CallOwnDevice(ctx, a.id, "ListOwnDevices", &snapshot); err == nil {
		t.Fatal("removed device retained authenticated membership access")
	}
}

// Exercise actual LAN advertisement and listener rebinds without depending on
// the test machine's NICs. Only the dialer's address translation is injected;
// TLS pins, proofs, scope checks, sessions and RPC dispatch remain production.
func ownConnectionNetwork(t *testing.T) {
	t.Helper()
	interfaces, addresses := network.Interfaces, network.InterfaceAddrs
	t.Cleanup(func() { network.Interfaces, network.InterfaceAddrs = interfaces, addresses })
	network.Interfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Index: 1, Name: "test-lan", Flags: net.FlagUp | net.FlagRunning}}, nil
	}
	network.InterfaceAddrs = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.50.5"), Mask: net.CIDRMask(24, 32)}}, nil
	}
}
func dialOwnFixture(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err == nil && host == "192.168.50.5" {
		address = net.JoinHostPort("127.0.0.1", port)
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

func TestOwnDeviceConnectionsMergePreviouslySeparateGroups(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b, c, d := ownConnectionBackend(t), ownConnectionBackend(t), ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, true)
	pairOwnConnection(t, d, c.app.backends, true)
	reconcileOwnConnection(t, a)
	reconcileOwnConnection(t, c)
	pairOwnConnection(t, c, a.app.backends, true)
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	for range 3 {
		for _, host := range []ownConnectionHost{a, b, c, d} {
			// A sponsor can learn a member before its own direct connection is
			// ready. Pending introductions must converge and clear their errors.
			host.app.backends.ReconcileOwnDevices(ctx, host.app.ownDeviceHooks())
		}
	}
	for _, host := range []ownConnectionHost{a, b, c, d} {
		reconcileOwnConnection(t, host)
		profiles, err := host.app.backends.ConnectedOwnDeviceIDs()
		if err != nil || len(profiles) != 3 {
			t.Fatalf("merged group missing direct peers: %s %v %v", host.id, profiles, err)
		}
	}
}

func TestOwnDeviceConnectionsReconcileWithoutAWindowAndStopWithHost(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b := ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, true)
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	t.Cleanup(func() { cancel(); a.app.backends.WaitOwnDevices(); b.app.backends.WaitOwnDevices() })
	for _, host := range []ownConnectionHost{a, b} {
		host.app.backends.StartOwnDevices(ctx, host.app.ownDeviceHooks())
	}
	for len(b.app.backends.Attached()) != 1 {
		select {
		case <-ctx.Done():
			t.Fatal("headless hosts did not establish reciprocal connection")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	a.app.backends.WaitOwnDevices()
	b.app.backends.WaitOwnDevices()
}

// TestOwnDeviceSelfRowPersistsWithoutRoutesAndReadsLiveOnes pins the one
// source of "my advertised routes": the live listeners. The stored self row
// carries none, every read of the catalog fills them from ComputerRoutes,
// and a peer that received our row stored what it was told. Moving the
// listener then changes what the next read says with no write at all.
func TestOwnDeviceSelfRowPersistsWithoutRoutesAndReadsLiveOnes(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b := ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, true)
	reconcileOwnConnection(t, a)

	selfRoutes := func(t *testing.T, host ownConnectionHost) []computerroute.Route {
		t.Helper()
		snapshot, err := OwnDeviceSnapshot(host.app)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range snapshot.Members {
			if m.KeyThumbprint == snapshot.SelfKeyThumbprint {
				return m.Routes
			}
		}
		t.Fatalf("host %s is missing from its own catalog", host.id)
		return nil
	}
	ownKey := func(t *testing.T, host ownConnectionHost) string {
		t.Helper()
		key, err := host.app.backends.OwnIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	for _, pair := range [][2]ownConnectionHost{{a, b}, {b, a}} {
		own, peer := pair[0], pair[1]
		live := ComputerRoutes(own.app)
		if len(live) == 0 {
			t.Fatalf("host %s advertises no live route", own.id)
		}
		key := ownKey(t, own)
		if stored, err := own.app.store.OwnDevice(key); err != nil || len(stored.Routes) != 0 {
			t.Fatalf("host %s persisted its own routes %v: %v", own.id, stored.Routes, err)
		}
		if got := selfRoutes(t, own); !slices.Equal(got, live) {
			t.Fatalf("host %s catalog read %v, live listeners %v", own.id, got, live)
		}
		if remote, err := peer.app.store.OwnDevice(key); err != nil || !slices.Equal(remote.Routes, live) {
			t.Fatalf("peer %s stored %v for %s, want %v: %v", peer.id, remote.Routes, own.id, live, err)
		}
	}

	// Move b's listener. The catalog read follows the live listener while
	// the stored row stays exactly as it was.
	before := ComputerRoutes(b.app)
	if _, _, err := saveOnFreeLoopbackPort(b.app, network.Settings{BindAll: true}); err != nil {
		t.Fatal(err)
	}
	after := ComputerRoutes(b.app)
	if len(after) == 0 || slices.Equal(after, before) {
		t.Fatalf("listener did not move: before %v after %v", before, after)
	}
	if got := selfRoutes(t, b); !slices.Equal(got, after) {
		t.Fatalf("catalog read %v after the move, live listeners %v", got, after)
	}
	if stored, err := b.app.store.OwnDevice(ownKey(t, b)); err != nil || len(stored.Routes) != 0 {
		t.Fatalf("the move wrote routes into the self row %v: %v", stored.Routes, err)
	}
}

// An own-device profile a tombstone retires is a removal like any other:
// the Agents rows forget the machine, so a settled spawn on it that last
// listed open work leaves the caller's pane, the sweep and the cache.
func TestOwnDeviceRetireForgetsTheMachinesAgentRows(t *testing.T) {
	remotetest.Require(t)
	ownConnectionNetwork(t)
	a, b := ownConnectionBackend(t), ownConnectionBackend(t)
	pairOwnConnection(t, b, a.app.backends, true)
	reconcileOwnConnection(t, a)

	caller, err := createTestThread(t, a.app, "claude", t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatal(err)
	}
	spawn := store.ThreadRequest{Token: uuid.NewString(), CallerThreadID: caller.ID, Kind: store.ThreadRequestSpawn,
		TargetComputerID: b.id, TargetThreadID: uuid.NewString(), State: store.ThreadRequestRunning}
	if err := a.app.store.InsertThreadRequest(spawn); err != nil {
		t.Fatal(err)
	}
	if settled, err := a.app.store.SettleThreadRequest(spawn.Token, store.ThreadRequestOpenStates(), store.ThreadRequestSettlement{
		State: store.ThreadRequestFinished, Answer: []byte("done"), AnswerKind: store.ThreadAnswerFinal,
		SettledAt: time.Now().Add(-time.Hour).UnixMilli(),
	}); err != nil || !settled {
		t.Fatalf("settle: %v %v", settled, err)
	}
	if _, err := a.app.store.SetThreadRequestNestedOpen(spawn.Token, true); err != nil {
		t.Fatal(err)
	}
	peers := &a.app.threadAgentPeers
	peers.mu.Lock()
	peers.noteAnswerLocked(spawn, ThreadAgentRows{Rows: []ThreadAgentRow{{Token: "there"}}}, nil, false)
	peers.backoff[b.id] = threadAgentPeerBackoff{until: time.Now().Add(time.Minute)}
	peers.mu.Unlock()
	frames := recordAgentRowFrames(a.app)

	// B is tombstoned in A's catalog; A's next pass retires its profile.
	key, err := b.app.backends.OwnIdentity()
	if err != nil {
		t.Fatal(err)
	}
	member, err := a.app.store.OwnDevice(key)
	if err != nil {
		t.Fatal(err)
	}
	member.Generation++
	member.Removed = true
	if _, err := MergeOwnDevices(a.app, []owndevices.Member{member}); err != nil {
		t.Fatal(err)
	}
	reconcileOwnConnection(t, a)
	if _, err := deviceclient.LoadSession(a.profile, b.id); !errors.Is(err, deviceclient.ErrNoSession) {
		t.Fatalf("the tombstone did not retire the profile: %v", err)
	}

	if row, _, err := a.app.store.GetThreadRequest(spawn.Token); err != nil || row.NestedOpen {
		t.Fatalf("after the retire nested_open = %v, %v; want cleared", row.NestedOpen, err)
	}
	if _, cached := a.app.cachedPeerAgentRows(spawn); cached {
		t.Fatal("the retired machine's answer is still cached")
	}
	peers.mu.Lock()
	_, backingOff := peers.backoff[b.id]
	peers.mu.Unlock()
	if backingOff {
		t.Fatal("the retired machine's backoff is kept")
	}
	waitUntil(t, 5*time.Second, func() bool { return frames.count(caller.ID) > 0 })
}

// mintOwnIntroduction merges b's device catalog into a over their confirmed
// connection, then mints a's introduction of b. It returns b's identity key,
// the introduction and its decoded link.
func mintOwnIntroduction(ctx context.Context, t *testing.T, a, b ownConnectionHost) (string, PairingInvite, deviceclient.Link) {
	t.Helper()
	var catalog owndevices.List
	if err := a.app.backends.CallOwnDevice(ctx, b.id, "ListOwnDevices", &catalog); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeOwnDeviceSource(a.app, catalog); err != nil {
		t.Fatal(err)
	}
	bkey, err := b.app.backends.OwnIdentity()
	if err != nil {
		t.Fatal(err)
	}
	invite, err := a.app.MintOwnDeviceIntroduction(context.Background(), bkey)
	if err != nil {
		t.Fatal(err)
	}
	link, err := deviceclient.DecodeLink(invite.URL)
	if err != nil {
		t.Fatal(err)
	}
	return bkey, invite, link
}
