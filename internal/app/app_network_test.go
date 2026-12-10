package app

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/network"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// atTheMachine is the ctx a bound method sees for a call made from THIS
// machine — the embedded webview, the harness, `ao-harness`, `--connect`
// on the same host. Every case below that reads a URL or a token needs it:
// the credential half of network.Settings is withheld from a caller that
// is not host-present, and a bare context.Background() carries the zero
// proof, which is that caller (app_network.go networkSettingsForCaller).
func atTheMachine() context.Context {
	return callFrom("", true)
}

// newNetworkTestApp wires the minimum App + transport + dispatcher
// needed for GetNetworkSettings / SetNetworkSettings tests. The
// dispatcher is empty — we never dial it via WS — but transport.New
// requires non-nil Dispatcher and EventBus.
func newNetworkTestApp(t *testing.T) (*App, *transport.Server) {
	t.Helper()

	app := &App{
		settings: settings.NewService(t.TempDir()),
	}
	srv := startTestTransportServer(t)
	app.SetTransportServer(srv)
	return app, srv
}

// startTestTransportServer boots a loopback transport server and shuts it down
// with the test. It is shared with the AO-credential tests, which need a live
// server only because a session's credential is minted from its URL.
func startTestTransportServer(t *testing.T) *transport.Server {
	t.Helper()
	srv, err := transport.New(transport.Config{
		Dispatcher: transport.NewDispatcher(),
		EventBus:   transport.NewEventBus(8),
		Token:      "test-network-token",
	})
	if err != nil {
		t.Fatalf("transport.New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("transport.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

func TestGetNetworkSettings_DefaultsToLoopback(t *testing.T) {
	t.Parallel()
	app, srv := newNetworkTestApp(t)

	got, err := app.GetNetworkSettings(atTheMachine())
	if err != nil {
		t.Fatalf("GetNetworkSettings: %v", err)
	}
	if got.BindAll {
		t.Fatalf("BindAll = true, want false (default)")
	}
	if got.Token != srv.Token() {
		t.Fatalf("Token = %q, want %q", got.Token, srv.Token())
	}
	// A loopback-only bind has no shareable remote URL and mints no page ticket.
	if got.URL != "" {
		t.Fatalf("URL = %q, want empty on loopback-only default", got.URL)
	}
}

// TestNetworkSettings_InsecureFlag pins the LAN-bind-plaintext
// warning surface: when BindAll is on and the URL is http://, the
// Insecure flag is true so the frontend can render a "use Tailscale
// / SSH tunnel" warning before the user shares the URL on an
// untrusted network. Loopback URLs are also http:// but never
// traverse a network — they stay safe and are not flagged.
func TestNetworkSettings_InsecureFlag(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, _ := newNetworkTestApp(t)

	// Default: loopback bind. http:// but not insecure (it stays on
	// the same machine).
	got, err := app.GetNetworkSettings(atTheMachine())
	if err != nil {
		t.Fatalf("GetNetworkSettings: %v", err)
	}
	if got.Insecure {
		t.Fatalf("loopback bind: Insecure = true, want false")
	}

	// Toggle to LAN bind: still http://, now Insecure. Skip the
	// test if no LAN IP discoverable (CI sandbox); we only assert
	// when the URL actually contains a non-loopback host.
	got, err = app.SetNetworkSettings(atTheMachine(), network.Settings{BindAll: true})
	if err != nil {
		t.Fatalf("SetNetworkSettings(true): %v", err)
	}
	if !strings.HasPrefix(got.URL, "http://") {
		t.Fatalf("LAN URL not http://: %q", got.URL)
	}
	if !got.Insecure {
		t.Fatalf("LAN bind: Insecure = false, want true (URL %q traverses LAN in cleartext)", got.URL)
	}

	// Toggle back: Insecure clears.
	got, err = app.SetNetworkSettings(atTheMachine(), network.Settings{BindAll: false})
	if err != nil {
		t.Fatalf("SetNetworkSettings(false): %v", err)
	}
	if got.Insecure {
		t.Fatalf("after toggle to loopback: Insecure = true, want false")
	}
}

// TestSetNetworkSettings_NoOpWhenUnchanged verifies the binding is
// idempotent — calling SetNetworkSettings with the same flag twice
// in a row doesn't churn the transport (which would interrupt
// in-flight connections for no reason).
func TestSetNetworkSettings_NoOpWhenUnchanged(t *testing.T) {
	t.Parallel()
	app, srv := newNetworkTestApp(t)
	originalAddr := srv.Addr()

	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{BindAll: false}); err != nil {
		t.Fatalf("SetNetworkSettings(false) on default: %v", err)
	}
	if srv.Addr() != originalAddr {
		t.Fatalf("addr changed on no-op set: was %q, now %q", originalAddr, srv.Addr())
	}
}

// The domain is applied to the live listener in the same call that
// persists it: the Host header carrying that name is answered, and the
// page origins under it may open a socket. Neither waits for a restart,
// and neither is a rebind — an open connection must survive a user
// typing their domain into the settings screen.
func TestSetNetworkSettings_AppliesTheCanonicalDomainLive(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, srv := newNetworkTestApp(t)
	addr := srv.Addr()

	got, err := app.SetNetworkSettings(atTheMachine(), network.Settings{
		CanonicalDomain: "  Backend.Example  ",
		ACMEDNSHook:     []string{"dns-hook", "--zone", "example"},
	})
	if err != nil {
		t.Fatalf("SetNetworkSettings: %v", err)
	}
	if got.CanonicalDomain != "backend.example" {
		t.Fatalf("canonicalDomain = %q, want the stored spelling", got.CanonicalDomain)
	}
	if srv.CanonicalHost() != "backend.example" {
		t.Fatalf("the listener answers to %q, want backend.example", srv.CanonicalHost())
	}
	if srv.Addr() != addr {
		t.Fatalf("a domain edit rebound the listener: %q -> %q", addr, srv.Addr())
	}
	if !app.settings.Get().Network.WantsACME() {
		t.Fatal("the stored settings do not describe a backend that wants issuance")
	}
	// Nothing was issued and BindAll is off, so no share URL is published
	// and the status says what is actually presented rather than what was
	// configured.
	if got.URL != "" {
		t.Fatalf("URL = %q, want empty while no certificate is loaded and LAN access is off", got.URL)
	}
	if got.TLS.Serving != network.TLSServingNone {
		t.Fatalf("serving = %q, want %q", got.TLS.Serving, network.TLSServingNone)
	}

	// Clearing the domain withdraws the name from the listener too.
	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{}); err != nil {
		t.Fatalf("SetNetworkSettings(clear): %v", err)
	}
	if srv.CanonicalHost() != "" {
		t.Fatalf("the listener still answers to %q after the domain was cleared", srv.CanonicalHost())
	}
}

// A refused domain never reaches the listener, and never reaches the
// file either: one write path, one set of rules.
func TestSetNetworkSettings_RefusesADomainThatCannotBeServed(t *testing.T) {
	t.Parallel()
	app, srv := newNetworkTestApp(t)

	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{CanonicalDomain: "https://backend.example/"}); err == nil {
		t.Fatal("a URL was accepted as the canonical domain")
	}
	if srv.CanonicalHost() != "" {
		t.Fatalf("the listener took %q from a refused write", srv.CanonicalHost())
	}
	if app.settings.Get().Network.CanonicalDomain != "" {
		t.Fatal("a refused write still persisted the domain")
	}
}

// The manual button is a kick, not a synchronous issuance: it answers
// with the current status and refuses only what it can answer for
// immediately.
func TestRenewCanonicalDomainCert_RefusesWithNoDomain(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, _ := newNetworkTestApp(t)

	if _, err := app.RenewCanonicalDomainCert(atTheMachine()); err == nil {
		t.Fatal("a renewal was accepted with no canonical domain configured")
	}

	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{
		CanonicalDomain: "backend.example",
		ACMEDNSHook:     []string{"dns-hook"},
	}); err != nil {
		t.Fatalf("SetNetworkSettings: %v", err)
	}
	// The reconciler is started by Start, which this fixture does not
	// run, so the call reports that rather than pretending it queued
	// work nothing will pick up.
	if _, err := app.RenewCanonicalDomainCert(atTheMachine()); err == nil {
		t.Fatal("a renewal was accepted with no reconciler running")
	}
}

// TestNetworkFromServer_LoopbackHasNoShareURL pins that a loopback-only bind
// publishes no share URL and never mints page tickets on read.
func TestNetworkFromServer_LoopbackHasNoShareURL(t *testing.T) {
	t.Parallel()
	_, srv := newNetworkTestApp(t)
	got := network.FromServer(srv, network.Settings{}, network.Reach{})
	if got.URL != "" {
		t.Fatalf("loopback URL = %q, want empty", got.URL)
	}
	if got.Token != "" {
		t.Fatalf("FromServer Token = %q, want empty", got.Token)
	}
}

// intToPortString matches what SplitHostPort produces — base-10
// integer with no leading zeros — so a string == string compare
// lines up exactly.
func intToPortString(p int) string {
	return strconv.Itoa(p)
}

// TestSetNetworkSettings_TransportUnavailable proves the binding
// fails fast when the transport server pointer is nil — the App
// was wired without SetTransportServer (a startup ordering bug, or
// a partial boot). The persisted settings must NOT change in that
// case; otherwise the next boot would honor a flag the transport
// never actually applied.
func TestSetNetworkSettings_TransportUnavailable(t *testing.T) {
	t.Parallel()
	app := &App{settings: settings.NewService(t.TempDir())}
	prev := app.settings.Get().Network.BindAll

	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{BindAll: true}); err == nil {
		t.Fatalf("SetNetworkSettings without transport should error")
	}

	if got := app.settings.Get().Network.BindAll; got != prev {
		t.Fatalf("Network.BindAll persisted despite transport-unavailable error: was %v, now %v", prev, got)
	}
}

// TestSetNetworkSettings_BindAllTrueFalseTrueCycle exercises the
// listener swap three times in a row to surface any state retention
// from previous rebinds (origin patterns reverting, listener leak,
// addr churn). Each toggle must land on the right bind host and keep
// the port, so any URL the user already shared keeps working at the
// host-only differing address, and the settings file persists the flag.
func TestSetNetworkSettings_BindAllTrueFalseTrueCycle(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, srv := newNetworkTestApp(t)
	originalPort := portFromAddr(srv.Addr())

	expectations := []struct {
		bindAll bool
		host    string
	}{
		{bindAll: true, host: "0.0.0.0"},
		{bindAll: false, host: "127.0.0.1"},
		{bindAll: true, host: "0.0.0.0"},
	}

	for i, exp := range expectations {
		got, err := app.SetNetworkSettings(atTheMachine(), network.Settings{BindAll: exp.bindAll})
		if err != nil {
			t.Fatalf("step %d SetNetworkSettings(%v): %v", i, exp.bindAll, err)
		}
		if got.BindAll != exp.bindAll {
			t.Fatalf("step %d BindAll = %v, want %v", i, got.BindAll, exp.bindAll)
		}
		host, port, err := net.SplitHostPort(srv.Addr())
		if err != nil {
			t.Fatalf("step %d split addr: %v", i, err)
		}
		// IPv6-only hosts may render 0.0.0.0 as "::" — accept either.
		if exp.host == "0.0.0.0" {
			if host != "0.0.0.0" && host != "::" {
				t.Fatalf("step %d bind host = %q, want %q", i, host, exp.host)
			}
		} else if host != exp.host {
			t.Fatalf("step %d bind host = %q, want %q", i, host, exp.host)
		}
		if port != intToPortString(originalPort) {
			t.Fatalf("step %d port changed: was %d, now %s", i, originalPort, port)
		}
		if persisted := app.settings.Get().Network.BindAll; persisted != exp.bindAll {
			t.Fatalf("step %d persisted Network.BindAll = %v, want %v", i, persisted, exp.bindAll)
		}
	}
}

// TestSetNetworkSettings_RebindFailureRollsBack drives the failure
// path: a Rebind that can't bind (someone else holds the address)
// must leave the settings file at its previous value, AND must
// leave the transport state untouched (Rebind's state-intact
// contract).
//
// We engineer the failure by holding a foreign listener on the
// exact 0.0.0.0:<live-port> the toggle will ask for. The kernel
// refuses the duplicate bind, Rebind fails before mutating
// anything, and SetNetworkSettings rolls the persisted flag back.
func TestSetNetworkSettings_RebindFailureRollsBack(t *testing.T) {
	t.Parallel()
	app, srv := newNetworkTestApp(t)

	preAddr := srv.Addr()
	preBindAll := app.settings.Get().Network.BindAll

	// SetNetworkSettings preserves the port across the toggle, so
	// the rebind addr will be 0.0.0.0:<currentPort>. Grab that addr
	// first to force the rebind to fail — the kernel won't let us
	// bind 0.0.0.0:N while another listener already holds it.
	livePort := portFromAddr(preAddr)
	blocker, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", livePort))
	if err != nil {
		// Some hosts won't allow this dual-bind because
		// 127.0.0.1:livePort is already held by the live server.
		// Skip rather than fail — the state-intact contract is
		// also covered directly by the transport-package test.
		t.Skipf("could not stage blocker on 0.0.0.0:%d: %v", livePort, err)
	}
	defer closeChecked(t, "blocker listener", blocker)

	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{BindAll: true}); err == nil {
		t.Fatalf("SetNetworkSettings expected to fail when target addr is held")
	}

	if got := app.settings.Get().Network.BindAll; got != preBindAll {
		t.Fatalf("settings BindAll persisted on rebind failure: pre=%v post=%v", preBindAll, got)
	}
	if got := srv.Addr(); got != preAddr {
		t.Fatalf("transport addr changed despite failed rebind: pre=%q post=%q", preAddr, got)
	}
}

// ---------------------------------------------------------------------
// The credential half does not leave the machine.
//
// GetNetworkSettings answers `access:admin`, which is what makes
// Settings → Devices → Access & network reachable from a paired admin device at all — the
// `host` annotation it carried before refused every one of them. What that
// device must NOT be handed is this launch's token (a holder attaches as
// the backend's own local channel: unattributed, and withdrawable only by
// restarting the process) or either ticket-bearing share URL.
// ---------------------------------------------------------------------

// offHostAdminApp is an identity-wired App on a live transport, plus a
// paired session holding the two grants this surface is reached through.
func offHostAdminApp(t *testing.T) (*App, store.Session) {
	t.Helper()
	app := identityApp(t)
	app.SetTransportServer(startTestTransportServer(t))
	session := pairSessionWithScopes(t, app, "thumb-network-admin", []identity.Scope{
		identity.ScopeAccessAdmin,
		identity.ScopeSettingsWrite,
	})
	// The precondition the rest of the file rests on: the gate ADMITS this
	// device's read. Were GetNetworkSettings still `host`, every assertion
	// below would be about an answer nobody could ask for.
	if refusal := transport.AuthorizeSessionMethod(
		session.Scopes, "GetNetworkSettings", transport.CallerProof{},
	); refusal != nil {
		t.Fatalf("an access:admin session is refused GetNetworkSettings: %+v", refusal)
	}
	return app, session
}

// withheldFrom is the whole redaction stated once: the full record with
// only the host-only launch token cleared. URLs are credential-free
// addresses and travel to remote access:admin callers.
func withheldFrom(full network.Settings) network.Settings {
	want := full
	want.Token = ""
	return want
}

func TestGetNetworkSettingsWithholdsCredentialsFromAnOffHostAdmin(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, session := offHostAdminApp(t)

	// A configuration worth reading remotely, written from the machine.
	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{
		BindAll:         true,
		CanonicalDomain: "backend.example",
		ACMEDNSHook:     []string{"dnstool", "--zone", "example.com"},
	}); err != nil {
		t.Fatalf("SetNetworkSettings: %v", err)
	}

	atMachine, err := app.GetNetworkSettings(atTheMachine())
	if err != nil {
		t.Fatalf("GetNetworkSettings (host): %v", err)
	}
	if atMachine.Token == "" {
		t.Fatal("the owner's own screen was not given this launch's token")
	}
	if atMachine.URL == "" || strings.Contains(atMachine.URL, "?") {
		t.Fatalf("host share URL = %q, want bare ticketless URL", atMachine.URL)
	}

	remote, err := app.GetNetworkSettings(callFrom(session.ID, false))
	if err != nil {
		t.Fatalf("GetNetworkSettings (off-host admin): %v", err)
	}
	if remote.Token != "" {
		t.Errorf("Token = %q reached a device that is not this machine", remote.Token)
	}
	if remote.URL != atMachine.URL || strings.Contains(remote.URL, "?") {
		t.Errorf("URL = %q, want bare ticketless share URL %q", remote.URL, atMachine.URL)
	}

	// Everything else is what the screen exists to show and change.
	if !remote.BindAll || remote.CanonicalDomain != "backend.example" {
		t.Fatalf("the remote admin lost the settings it came for: %+v", remote)
	}
	if want := withheldFrom(atMachine); !reflect.DeepEqual(remote, want) {
		t.Fatalf("redacted record\n got %+v\nwant %+v", remote, want)
	}
}

// The tailnet's sign-in link travels, and a stale input Tailnet.URL is
// recomputed from the node's live state (empty while NeedsLogin).
func TestRedactionKeepsTheTailnetSignInLink(t *testing.T) {
	t.Parallel()
	app, session := offHostAdminApp(t)

	staged := network.Settings{
		TailnetEnabled: true,
		Tailnet: network.TailnetStatus{
			State:   "NeedsLogin",
			AuthURL: "https://login.tailscale.com/a/0123456789abcdef",
			URL:     "http://node.example.ts.net:1234/?t=a-page-ticket",
		},
	}

	remote := app.networkSettingsForCaller(callFrom(session.ID, false), staged)
	if remote.Tailnet.AuthURL != staged.Tailnet.AuthURL {
		t.Errorf("AuthURL = %q, want the sign-in link to travel", remote.Tailnet.AuthURL)
	}
	if remote.Tailnet.State != "NeedsLogin" {
		t.Errorf("State = %q, want the node's own word for what it is doing", remote.Tailnet.State)
	}
	if remote.Tailnet.URL != "" {
		t.Errorf("Tailnet.URL = %q, want empty while node is not running", remote.Tailnet.URL)
	}
	if remote.Token != "" {
		t.Errorf("Token = %q reached an off-host caller", remote.Token)
	}
}

// The leak this closed. SetNetworkSettings is step-up reachable from a
// paired device (it carries //ao:stepup, and a passkey assertion is a
// proof a remote owner can produce), and its RETURN carried the launch
// token to that device — so the write a phone made handed it the one
// credential the read is careful never to.
func TestSetNetworkSettingsWithholdsCredentialsFromAnOffHostAdmin(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, session := offHostAdminApp(t)

	// The remote owner's own step-up proof, which is what reaches this
	// method from a device that is not the machine.
	written, err := app.SetNetworkSettings(callSteppedUp(session.ID), network.Settings{
		BindAll:         true,
		CanonicalDomain: "backend.example",
	})
	if err != nil {
		t.Fatalf("SetNetworkSettings (off-host admin): %v", err)
	}
	if written.Token != "" {
		t.Errorf("Token = %q rode the write's answer to a device that is not this machine", written.Token)
	}
	if written.URL == "" || strings.Contains(written.URL, "?") {
		t.Errorf("URL = %q, want bare ticketless share URL", written.URL)
	}
	// The write still ANSWERED with what it did, or the screen has nothing
	// to paint the result from.
	if !written.BindAll || written.CanonicalDomain != "backend.example" {
		t.Fatalf("the write's answer lost what it wrote: %+v", written)
	}

	// The same write from the machine carries the launch token as well.
	atMachine, err := app.SetNetworkSettings(atTheMachine(), network.Settings{
		BindAll:         true,
		CanonicalDomain: "backend.example",
	})
	if err != nil {
		t.Fatalf("SetNetworkSettings (host): %v", err)
	}
	if atMachine.Token == "" || atMachine.URL == "" {
		t.Fatalf("the owner's own screen lost the share panel: %+v", atMachine)
	}

	// A device-bound paired browser is never a local channel (even when
	// routed through a same-host reverse proxy on loopback), so transport
	// admits it with HostPresent=false and neither read nor stepped-up write
	// receives the process launch token, which outlives device revocation.
	if status := SessionAuthority(app).Check(session.ID); status.LocalChannel {
		t.Fatalf("device-bound session Check().LocalChannel = true, want false")
	}
	steppedUp := transport.WithCallerProof(callFrom(session.ID, false), transport.CallerProof{StepUp: true})
	proxiedRead, err := app.GetNetworkSettings(steppedUp)
	if err != nil {
		t.Fatalf("GetNetworkSettings (stepped-up paired browser): %v", err)
	}
	if proxiedRead.Token != "" {
		t.Errorf("stepped-up paired browser read Token = %q, want empty", proxiedRead.Token)
	}
	proxiedWrite, err := app.SetNetworkSettings(steppedUp, network.Settings{
		BindAll:         true,
		CanonicalDomain: "backend.example",
	})
	if err != nil {
		t.Fatalf("SetNetworkSettings (stepped-up paired browser): %v", err)
	}
	if proxiedWrite.Token != "" {
		t.Errorf("stepped-up paired browser write Token = %q, want empty", proxiedWrite.Token)
	}
}

// ForgetTailnetNode and RenewCanonicalDomainCert return the same shape and
// go through the same pick. Both are `host`-scoped, so the gate already
// refuses an off-host session — this is the belt to that braces, and the
// reason the rule is applied wherever the shape leaves the process rather
// than per method.
func TestEveryNetworkSettingsAnswerGoesThroughThePick(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, session := offHostAdminApp(t)
	remote := callFrom(session.ID, false)
	// The config root the reconciler would have been handed at boot, so
	// ForgetTailnetNode reaches its answer rather than refusing for want of
	// a directory. Its goroutine stays unstarted: nothing here needs a node.
	app.tailnet.mu.Lock()
	app.tailnet.dir = t.TempDir()
	app.tailnet.mu.Unlock()

	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{
		CanonicalDomain: "backend.example",
		ACMEDNSHook:     []string{"dnstool"},
	}); err != nil {
		t.Fatalf("SetNetworkSettings: %v", err)
	}

	// The reconciler is not running in this fixture, so the renewal
	// refuses before it formats anything — which is why the pick is
	// asserted through the formatter it shares rather than through a
	// return this fixture cannot produce.
	if _, err := app.RenewCanonicalDomainCert(remote); err == nil {
		t.Fatal("a renewal was accepted with no reconciler running")
	}

	forgotten, err := app.ForgetTailnetNode(remote)
	if err != nil {
		t.Fatalf("ForgetTailnetNode: %v", err)
	}
	if forgotten.Token != "" || forgotten.URL != "" || forgotten.Tailnet.URL != "" {
		t.Fatalf("ForgetTailnetNode answered an off-host caller with credentials: %+v", forgotten)
	}
	if forgotten.CanonicalDomain != "backend.example" {
		t.Fatalf("the answer lost the settings beside them: %+v", forgotten)
	}
}

// TestNetworkSettingsApplyIsSerializedWithOwnDeviceHosting: the own-devices
// worker turns LAN sharing on behind the screen (ensureOwnDeviceHosting), and
// `agent-overflow network lan enable` does the same through
// SetHostNetworkAccess, while the screen saves the whole record. One apply
// parked mid-rebind must hold the other back, or the patch's
// read-modify-write lands on top of the save and the port the operator chose
// is gone.
func TestNetworkSettingsApplyIsSerializedWithOwnDeviceHosting(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	for name, enableLAN := range map[string]func(*App) error{
		"own devices": func(app *App) error { return app.ensureOwnDeviceHosting() },
		"host console": func(app *App) error {
			_, err := app.SetHostNetworkAccess(atTheMachine(), hostNetworkLAN, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, srv := newNetworkTestApp(t)
			entered, release := make(chan struct{}, 1), make(chan struct{})
			app.boundPortRecorder = func(int) {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}
			type save struct {
				port int
				err  error
			}
			saved := make(chan save, 1)
			go func() {
				_, port, err := saveOnFreeLoopbackPort(app, network.Settings{})
				saved <- save{port, err}
			}()
			select {
			case <-entered:
			case result := <-saved:
				t.Fatalf("SetNetworkSettings returned before recording its port: %+v", result)
			}
			hosted := make(chan error, 1)
			go func() { hosted <- enableLAN(app) }()
			select {
			case err := <-hosted:
				t.Fatalf("the LAN patch ran inside the screen's apply: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if app.settings.Get().Network.BindAll {
				t.Fatal("the patch wrote BindAll while the screen's apply was still in flight")
			}
			close(release)
			result := <-saved
			if result.err != nil {
				t.Fatalf("SetNetworkSettings: %v", result.err)
			}
			chosen := result.port
			if err := <-hosted; err != nil {
				t.Fatalf("LAN patch: %v", err)
			}
			got := app.settings.Get().Network
			if !got.BindAll || got.ListenPort != chosen {
				t.Fatalf("settings after both applies = %+v, want BindAll on the port the screen chose (%d)", got, chosen)
			}
			if addr := srv.Addr(); addr != net.JoinHostPort(network.Reach{}.BindHost(true), strconv.Itoa(chosen)) {
				t.Fatalf("listener at %q, want every interface on port %d", addr, chosen)
			}
		})
	}
}
