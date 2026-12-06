package app

import (
	"context"
	"strings"
	"testing"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

func TestPasskeyHostsAndSetupPairing(t *testing.T) {
	app := accessApp(t)
	srv := app.transportServer.Load()

	// No domain and no tailnet HTTPS: empty list, MintPasskeySetupPairing refused.
	hosts, err := app.ListPasskeyHosts(context.Background())
	if err != nil {
		t.Fatalf("ListPasskeyHosts (none): %v", err)
	}
	if len(hosts) != 0 {
		t.Fatalf("hosts = %+v, want empty", hosts)
	}
	if _, err := app.MintPasskeySetupPairing(context.Background(), "ao.example.test"); err == nil {
		t.Fatal("MintPasskeySetupPairing succeeded for unconfigured host")
	}

	// Configure a canonical domain on the live listener.
	srv.SetCanonicalHost("ao.example.test")
	callerCtx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{
		RequestHost: "ao.example.test",
	})
	hosts, err = app.ListPasskeyHosts(callerCtx)
	if err != nil {
		t.Fatalf("ListPasskeyHosts (canonical): %v", err)
	}
	if len(hosts) != 1 || hosts[0].RPID != "ao.example.test" || hosts[0].Source != "canonical" || !hosts[0].Current || hosts[0].URL != "https://ao.example.test/" {
		t.Fatalf("hosts = %+v, want single current canonical host", hosts)
	}

	// Desktop loopback caller sees Current == false.
	desktopCtx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{
		RequestHost: "127.0.0.1",
	})
	desktopCtx = transport.WithCallerProof(desktopCtx, transport.CallerProof{HostPresent: true})
	hosts, err = app.ListPasskeyHosts(desktopCtx)
	if err != nil {
		t.Fatalf("ListPasskeyHosts (desktop): %v", err)
	}
	if len(hosts) != 1 || hosts[0].Current {
		t.Fatalf("desktop hosts = %+v, want Current=false", hosts)
	}

	// MintPasskeySetupPairing emits a ticketless HTTPS pairing link for that RP.
	invite, err := app.MintPasskeySetupPairing(desktopCtx, "ao.example.test")
	if err != nil {
		t.Fatalf("MintPasskeySetupPairing: %v", err)
	}
	beforeHash, encoded, ok := strings.Cut(invite.URL, pairingFragmentPrefix)
	if !ok {
		t.Fatalf("invite URL missing pairing fragment: %s", invite.URL)
	}
	if beforeHash != "https://ao.example.test/" {
		t.Fatalf("beforeHash = %q, want https://ao.example.test/", beforeHash)
	}
	payload, err := identity.DecodePairingPayload(encoded)
	if err != nil {
		t.Fatalf("DecodePairingPayload: %v", err)
	}
	if payload.Endpoint != "https://ao.example.test" {
		t.Fatalf("payload.Endpoint = %q, want https://ao.example.test", payload.Endpoint)
	}
}

func TestConfirmDevicePairingGrantsPermitOnlyForLocalHostConfirmers(t *testing.T) {
	app := accessApp(t)
	app.transportServer.Load().SetCanonicalHost("ao.example.test")
	state := app.identityState()

	redeemBrowser := func(t *testing.T, thumb string) (linkID, sessionID string) {
		t.Helper()
		invite, err := app.MintPasskeySetupPairing(context.Background(), "ao.example.test")
		if err != nil {
			t.Fatalf("MintPasskeySetupPairing: %v", err)
		}
		_, encoded, _ := strings.Cut(invite.URL, pairingFragmentPrefix)
		payload, err := identity.DecodePairingPayload(encoded)
		if err != nil {
			t.Fatalf("DecodePairingPayload: %v", err)
		}
		redemption, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
			Token: payload.Token,
			Proof: identity.DeviceProof{Value: thumb},
			Label: "Browser",
		})
		if reason.Refused() {
			t.Fatalf("RedeemPairing: %s", reason)
		}
		return redemption.PairingID, redemption.Tokens.SessionID
	}

	ctxForSession := func(sessionID, requestHost string, hostPresent bool) context.Context {
		ctx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{
			SessionID:   sessionID,
			RequestHost: requestHost,
		})
		return transport.WithCallerProof(ctx, transport.CallerProof{HostPresent: hostPresent})
	}

	// 1. In-process / local host confirm grants the permit on the passkey host.
	linkID, localSessID := redeemBrowser(t, "thumb-local-confirm")
	if err := app.ConfirmDevicePairing(context.Background(), linkID); err != nil {
		t.Fatalf("ConfirmDevicePairing (local): %v", err)
	}
	offered, err := app.PasskeyEnrollmentOffered(ctxForSession(localSessID, "ao.example.test", false))
	if err != nil || !offered {
		t.Fatalf("PasskeyEnrollmentOffered (passkey host) = %v, %v; want true, nil", offered, err)
	}
	// Off the passkey host (e.g. plain-HTTP LAN IP), the offer is false.
	offeredWrongHost, err := app.PasskeyEnrollmentOffered(ctxForSession(localSessID, "192.168.1.5", false))
	if err != nil || offeredWrongHost {
		t.Fatalf("PasskeyEnrollmentOffered (wrong host) = %v, %v; want false, nil", offeredWrongHost, err)
	}
	if _, err := app.BeginPairedPasskeyRegistration(ctxForSession(localSessID, "ao.example.test", false), "Safari"); err != nil {
		t.Fatalf("BeginPairedPasskeyRegistration (permitted): %v", err)
	}

	// 2. Remote admin confirm (HostPresent: false) must NOT grant a permit.
	remoteLinkID, remoteSessID := redeemBrowser(t, "thumb-remote-target")
	if err := app.ConfirmDevicePairing(ctxForSession(localSessID, "ao.example.test", false), remoteLinkID); err != nil {
		t.Fatalf("ConfirmDevicePairing (remote): %v", err)
	}
	offered, err = app.PasskeyEnrollmentOffered(ctxForSession(remoteSessID, "ao.example.test", false))
	if err != nil || offered {
		t.Fatalf("remote confirmation granted passkey enrollment permit: %v, %v", offered, err)
	}
	if _, err := app.BeginPairedPasskeyRegistration(ctxForSession(remoteSessID, "ao.example.test", false), "Attacker"); err == nil {
		t.Fatal("BeginPairedPasskeyRegistration succeeded after remote confirmation")
	}

	// 3. A device-bound paired browser is never a local channel in
	//    SessionAuthority (so even over loopback behind a reverse proxy,
	//    transport sets HostPresent: false). Without a passkey StepUp token it
	//    cannot grant a permit or call MintPasskeySetupPairing /
	//    BeginPasskeyRegistration; with StepUp it can call those RPCs, and a
	//    genuine local-channel session gets LocalChannel: true.
	if status := SessionAuthority(app).Check(localSessID); status.LocalChannel {
		t.Fatalf("device-bound session LocalChannel = true, want false")
	}
	if status := SessionAuthority(app).Check(localChannelSession(t, app).ID); !status.LocalChannel {
		t.Fatalf("local process-bound session LocalChannel = false, want true")
	}
	pairedCtx := ctxForSession(localSessID, "ao.example.test", false)
	if _, err := app.MintPasskeySetupPairing(pairedCtx, "ao.example.test"); err == nil {
		t.Fatal("device-bound session called MintPasskeySetupPairing without step-up")
	}
	if _, err := app.BeginPasskeyRegistration(pairedCtx, "Proxied"); err == nil {
		t.Fatal("device-bound session called BeginPasskeyRegistration without step-up")
	}
	// With a verified passkey step-up proof, the paired browser IS admitted to
	// step-up RPCs, while ConfirmDevicePairing still withholds enrollment permits
	// because it is not physically on the host.
	pairedStepUpCtx := transport.WithCallerProof(pairedCtx, transport.CallerProof{StepUp: true})
	proxiedLinkID, proxiedTargetSessID := redeemBrowser(t, "thumb-proxied-target")
	if err := app.ConfirmDevicePairing(pairedStepUpCtx, proxiedLinkID); err != nil {
		t.Fatalf("ConfirmDevicePairing (stepped-up paired browser): %v", err)
	}
	offered, err = app.PasskeyEnrollmentOffered(ctxForSession(proxiedTargetSessID, "ao.example.test", false))
	if err != nil || offered {
		t.Fatalf("stepped-up paired confirmation granted passkey enrollment permit: %v, %v", offered, err)
	}
	if _, err := app.MintPasskeySetupPairing(pairedStepUpCtx, "ao.example.test"); err != nil {
		t.Fatalf("MintPasskeySetupPairing with StepUp: %v", err)
	}
	if _, err := app.BeginPasskeyRegistration(pairedStepUpCtx, "Proxied"); err != nil {
		t.Fatalf("BeginPasskeyRegistration with StepUp: %v", err)
	}
}

func TestListPasskeysReportsUsableAndUsableHere(t *testing.T) {
	app := accessApp(t)
	app.transportServer.Load().SetCanonicalHost("ao.example.test")
	state := app.identityState()
	if err := app.store.CreatePasskey(store.Passkey{
		ID:           "pk-canonical",
		UserID:       state.owner.ID,
		Label:        "Mac Touch ID",
		CredentialID: []byte("cred-1"),
		PublicKey:    []byte("key-1"),
		RPID:         "ao.example.test",
		CreatedAt:    1000,
	}); err != nil {
		t.Fatalf("CreatePasskey: %v", err)
	}
	if err := app.store.CreatePasskey(store.Passkey{
		ID:           "pk-old",
		UserID:       state.owner.ID,
		Label:        "Old Domain",
		CredentialID: []byte("cred-2"),
		PublicKey:    []byte("key-2"),
		RPID:         "old.example.test",
		CreatedAt:    2000,
	}); err != nil {
		t.Fatalf("CreatePasskey: %v", err)
	}

	onDomain, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{RequestHost: "ao.example.test"})
	rows, err := app.ListPasskeys(onDomain)
	if err != nil {
		t.Fatalf("ListPasskeys (onDomain): %v", err)
	}
	if len(rows) != 2 || !rows[0].Usable || !rows[0].UsableHere || rows[1].Usable || rows[1].UsableHere {
		t.Fatalf("onDomain rows = %+v", rows)
	}

	onLoopback, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{RequestHost: "127.0.0.1"})
	rows, err = app.ListPasskeys(onLoopback)
	if err != nil {
		t.Fatalf("ListPasskeys (onLoopback): %v", err)
	}
	if len(rows) != 2 || !rows[0].Usable || rows[0].UsableHere {
		t.Fatalf("onLoopback rows = %+v, want Usable=true UsableHere=false", rows)
	}
}

func TestBuildPasskeyRelyingPartiesAndHostsCoexistence(t *testing.T) {
	// Tailscale HTTPS alone: trailing dot trimmed, https origin on 443.
	rps := buildPasskeyRelyingParties("", "127.0.0.1:8080", "Mac.tail1234.ts.net.")
	if len(rps) != 1 || rps[0].ID != "mac.tail1234.ts.net" {
		t.Fatalf("tailnet-only rps = %+v", rps)
	}
	if len(rps[0].Origins) != 1 || rps[0].Origins[0] != "https://mac.tail1234.ts.net" {
		t.Fatalf("tailnet-only origins = %+v", rps[0].Origins)
	}

	// Canonical + Tailscale HTTPS coexist with distinct RP IDs.
	both := buildPasskeyRelyingParties("ao.example.test", "127.0.0.1:8080", "mac.tail1234.ts.net.")
	if len(both) != 2 {
		t.Fatalf("coexisting rps = %+v, want 2", both)
	}
	hosts := buildPasskeyHosts("mac.tail1234.ts.net", "ao.example.test", "127.0.0.1:8080", false, "mac.tail1234.ts.net.")
	if len(hosts) != 2 {
		t.Fatalf("coexisting hosts = %+v, want 2", hosts)
	}
	if hosts[0].RPID != "mac.tail1234.ts.net" || hosts[0].Source != "tailnet" || !hosts[0].Current {
		t.Fatalf("hosts[0] = %+v, want current tailnet host", hosts[0])
	}
	if hosts[1].RPID != "ao.example.test" || hosts[1].Source != "canonical" || hosts[1].Current {
		t.Fatalf("hosts[1] = %+v, want non-current canonical host", hosts[1])
	}

	// Same hostname in both canonical and tailnet: deduped, origins unioned.
	dedup := buildPasskeyRelyingParties("mac.tail1234.ts.net", "127.0.0.1:8443", "mac.tail1234.ts.net.")
	if len(dedup) != 1 || dedup[0].ID != "mac.tail1234.ts.net" {
		t.Fatalf("dedup rps = %+v, want 1", dedup)
	}
	if len(dedup[0].Origins) != 2 || dedup[0].Origins[0] != "https://mac.tail1234.ts.net" || dedup[0].Origins[1] != "https://mac.tail1234.ts.net:8443" {
		t.Fatalf("dedup origins = %+v", dedup[0].Origins)
	}
	dedupHosts := buildPasskeyHosts("mac.tail1234.ts.net", "mac.tail1234.ts.net", "127.0.0.1:8443", false, "mac.tail1234.ts.net.")
	if len(dedupHosts) != 1 || dedupHosts[0].Source != "tailnet" {
		t.Fatalf("dedupHosts = %+v, want single tailnet host", dedupHosts)
	}
}

func TestPasskeyOriginSchemeEnforcementAndStepUpSessionBinding(t *testing.T) {
	app := accessApp(t)
	app.transportServer.Load().SetCanonicalHost("ao.example.test")
	state := app.identityState()

	// Seed one passkey on ao.example.test and pair two sessions (sessA gets a
	// local-host-confirmed enrollment permit).
	if err := app.store.CreatePasskey(store.Passkey{
		ID:           "pk-scheme-test",
		UserID:       state.owner.ID,
		Label:        "Touch ID",
		CredentialID: []byte("cred-scheme-1"),
		PublicKey:    []byte("key-scheme-1"),
		RPID:         "ao.example.test",
		CreatedAt:    1000,
	}); err != nil {
		t.Fatalf("CreatePasskey: %v", err)
	}
	pairSession := func(thumb string) string {
		t.Helper()
		invite, err := app.MintPasskeySetupPairing(context.Background(), "ao.example.test")
		if err != nil {
			t.Fatalf("MintPasskeySetupPairing: %v", err)
		}
		_, encoded, _ := strings.Cut(invite.URL, pairingFragmentPrefix)
		payload, err := identity.DecodePairingPayload(encoded)
		if err != nil {
			t.Fatalf("DecodePairingPayload: %v", err)
		}
		redemption, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
			Token: payload.Token,
			Proof: identity.DeviceProof{Value: thumb},
			Label: "Browser",
		})
		if reason.Refused() {
			t.Fatalf("RedeemPairing: %s", reason)
		}
		if err := app.ConfirmDevicePairing(context.Background(), redemption.PairingID); err != nil {
			t.Fatalf("ConfirmDevicePairing: %v", err)
		}
		return redemption.Tokens.SessionID
	}
	sessA := pairSession("thumb-scheme-a")
	sessB := pairSession("thumb-scheme-b")

	ctxOrigin := func(sessionID, origin string, stepUp bool) context.Context {
		ctx, _ := transport.WithConnState(context.Background(), transport.ConnPrincipal{
			SessionID:     sessionID,
			RequestHost:   "ao.example.test",
			RequestOrigin: origin,
		})
		return transport.WithCallerProof(ctx, transport.CallerProof{StepUp: stepUp})
	}

	// Plain HTTP origin on the canonical domain must be rejected everywhere.
	plainCtx := ctxOrigin(sessA, "http://ao.example.test:8080", true)
	hosts, err := app.ListPasskeyHosts(plainCtx)
	if err != nil || len(hosts) != 1 || hosts[0].Current {
		t.Fatalf("ListPasskeyHosts(plain HTTP) = %+v, %v; want Current=false", hosts, err)
	}
	keys, err := app.ListPasskeys(plainCtx)
	if err != nil || len(keys) != 1 || keys[0].UsableHere {
		t.Fatalf("ListPasskeys(plain HTTP) = %+v, %v; want UsableHere=false", keys, err)
	}
	offered, err := app.PasskeyEnrollmentOffered(plainCtx)
	if err != nil || offered {
		t.Fatalf("PasskeyEnrollmentOffered(plain HTTP) = %v, %v; want false", offered, err)
	}
	if _, err := app.BeginPairedPasskeyRegistration(plainCtx, "Plain"); err == nil {
		t.Fatal("BeginPairedPasskeyRegistration succeeded on plain HTTP origin")
	}
	if _, err := app.BeginPasskeyRegistration(plainCtx, "Plain"); err == nil {
		t.Fatal("BeginPasskeyRegistration succeeded on plain HTTP origin")
	}
	if _, err := app.BeginPasskeyStepUp(plainCtx); err == nil {
		t.Fatal("BeginPasskeyStepUp succeeded on plain HTTP origin")
	}

	// HTTPS origin on the canonical domain is admitted.
	httpsCtxA := ctxOrigin(sessA, "https://ao.example.test", true)
	httpsCtxB := ctxOrigin(sessB, "https://ao.example.test", true)
	hosts, err = app.ListPasskeyHosts(httpsCtxA)
	if err != nil || len(hosts) != 1 || !hosts[0].Current {
		t.Fatalf("ListPasskeyHosts(HTTPS) = %+v, %v; want Current=true", hosts, err)
	}
	keys, err = app.ListPasskeys(httpsCtxA)
	if err != nil || len(keys) != 1 || !keys[0].UsableHere {
		t.Fatalf("ListPasskeys(HTTPS) = %+v, %v; want UsableHere=true", keys, err)
	}
	offered, err = app.PasskeyEnrollmentOffered(httpsCtxA)
	if err != nil || !offered {
		t.Fatalf("PasskeyEnrollmentOffered(HTTPS) = %v, %v; want true", offered, err)
	}
	challenge, err := app.BeginPasskeyStepUp(httpsCtxA)
	if err != nil {
		t.Fatalf("BeginPasskeyStepUp(HTTPS): %v", err)
	}

	// Session B calling App.FinishPasskeyStepUp with session A's ceremony ID
	// must be refused AND must not burn session A's ceremony.
	if _, err := app.FinishPasskeyStepUp(httpsCtxB, challenge.CeremonyID, []byte(`{}`)); err == nil {
		t.Fatal("App.FinishPasskeyStepUp succeeded for wrong session")
	}
	// Session A's ceremony is still intact (calling with invalid JSON fails on
	// assertion parsing/verification with passkey_refused rather than
	// passkey_challenge_unknown).
	_, err = app.FinishPasskeyStepUp(httpsCtxA, challenge.CeremonyID, []byte(`{}`))
	if err == nil || strings.Contains(err.Error(), "passkey_challenge_unknown") {
		t.Fatalf("owner FinishPasskeyStepUp after wrong-session attempt = %v, want non-unknown error (ceremony still present)", err)
	}
}
