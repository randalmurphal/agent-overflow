package transport

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"agent-overflow/internal/bundle"
)

// readFirstFrame reads exactly one message off a freshly dialled
// connection. Every assertion about hello depends on it being FIRST, so
// the helper deliberately does not skip or filter anything.
func readFirstFrame(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read first frame: %v", err)
	}
	return raw
}

// readPastHello reads frames until one is not the connection's opening
// hello. Every real client does exactly this — hello is unconditional,
// so a test that wants the answer to something it SENT must skip it.
func readPastHello(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &probe); err == nil && probe.Type == frameTypeHello {
			continue
		}
		return raw
	}
}

func TestServer_HeartbeatProbeRepliesBeforePeriodicKeepalive(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)
	var hello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, conn), &hello); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(hello.Capabilities, CapabilityHeartbeat) {
		t.Fatal("server did not advertise heartbeat probes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Repeated probes share the ordinary bounded writer and have no RPC state.
	for i := 0; i < 3; i++ {
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
			t.Fatal(err)
		}
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != string(heartbeatFrame) {
			t.Fatalf("probe reply = %s, want heartbeat", raw)
		}
	}
}

// The ordering is a contract, not an accident of goroutine scheduling: a
// client that reads hello first can seed its compatibility state before
// anything else lands, and needs no "have I been told yet" branch on
// every other frame. The same frame from a backend with nothing configured
// says "unknown" by omission, never by an empty value.
func TestServer_HelloIsTheFirstFrameOnEveryConnection(t *testing.T) {
	f := newServerFixture(t)
	// Sampled before the DIAL, not before the read: the server stamps the
	// hello while it handles the upgrade, so a window opened afterwards
	// starts later than the value it is bounding and fails whenever the
	// upgrade costs a millisecond.
	before := time.Now().UnixMilli()
	conn := f.dial(t)
	raw := readFirstFrame(t, conn)
	after := time.Now().UnixMilli()

	var hello helloFrame
	if err := json.Unmarshal(raw, &hello); err != nil {
		t.Fatalf("decode hello: %v (raw %s)", err, raw)
	}
	if hello.Type != frameTypeHello {
		t.Fatalf("first frame type = %q, want %q (raw %s)", hello.Type, frameTypeHello, raw)
	}
	if hello.ProtocolVersion != ProtocolVersion {
		t.Fatalf("protocolVersion = %d, want %d", hello.ProtocolVersion, ProtocolVersion)
	}
	// The clock reading has to be THIS connection's, not a boot-time
	// snapshot: the field exists so a client can measure its own skew,
	// and a cached value would be confidently wrong by the process uptime.
	if hello.ServerTimeMs < before || hello.ServerTimeMs > after {
		t.Fatalf("serverTimeMs = %d, want within [%d, %d]", hello.ServerTimeMs, before, after)
	}
	// Capabilities must serialize as [] and never as null. A client reads an
	// empty list without a nil check, and "advertises nothing" has to stay
	// distinguishable from "too old to send this frame at all".
	if !strings.Contains(string(raw), `"capabilities":[`) {
		t.Errorf("capabilities not encoded as a JSON array: %s", raw)
	}
	// A backend whose store has not opened yet reports an empty id rather
	// than inventing one. The client's rule is that empty means UNKNOWN and
	// never a wildcard.
	if hello.BackendID != "" {
		t.Errorf("backendId = %q, want empty with no BackendIdentity configured", hello.BackendID)
	}
	// An unreadable hostname is an empty answer rather than a failure
	// (internal/appidentity.HostDisplayName), and an omitted field has to
	// stay distinguishable from a backend too old to send one: both mean
	// "unknown", and a client falls back to the id for both. Emitting `""`
	// would say the same thing in a second spelling every consumer would
	// then owe a branch for.
	//
	// A backend that serves no bundle omits all three bundle fields rather
	// than sending empty ones. Absent is what a shell reads as "this backend
	// does not supply bundles", the same answer a backend too old to send
	// them gives, and the one that leaves the phone running what it has.
	for _, field := range []string{"backendName", "bundleId", "bundleVersion", "minShellBuild", "shellBuild"} {
		if strings.Contains(string(raw), field) {
			t.Errorf("hello names %s with nothing configured: %s", field, raw)
		}
	}
}

// Config.OmitRunMembersOnSight reaches the hello a connection reads:
// a backend standing in for an older build does not advertise the rule.
func TestServer_HelloOmitsRunMembersOnSightWhenConfigured(t *testing.T) {
	for _, omit := range []bool{false, true} {
		f := newServerFixtureWith(t, func(cfg *Config) { cfg.OmitRunMembersOnSight = omit })
		var hello helloFrame
		if err := json.Unmarshal(readFirstFrame(t, f.dial(t)), &hello); err != nil {
			t.Fatalf("decode hello: %v", err)
		}
		if got := slices.Contains(hello.Capabilities, CapabilityRunMembersOnSight); got == omit {
			t.Fatalf("omit=%v: hello advertises %s = %v", omit, CapabilityRunMembersOnSight, got)
		}
	}
}

// A successful reconnect can reuse bootstrap indefinitely. The first frame
// must therefore identify the live process's sequence space itself, including
// when a restarted backend's new sequence numbers overlap the old ones.
func TestServer_HelloLaunchIDMatchesBootstrapAndChangesOnlyAcrossBoots(t *testing.T) {
	var previousLaunch string
	for range 2 {
		f := newServerFixtureWith(t, func(cfg *Config) {
			cfg.BackendIdentity = func() (string, string) {
				return "same-installation", "same-generation"
			}
		})
		resp := getBootstrap(t, f.srv.Addr())
		var bootstrap Bootstrap
		err := json.NewDecoder(resp.Body).Decode(&bootstrap)
		closeT(t, resp.Body, "resp.Body")
		if err != nil {
			t.Fatal(err)
		}
		if bootstrap.LaunchID == "" || bootstrap.LaunchID == previousLaunch {
			t.Fatalf("new boot launch ID = %q, previous %q", bootstrap.LaunchID, previousLaunch)
		}
		for range 2 {
			conn := f.dial(t)
			var hello helloFrame
			if err := json.Unmarshal(readFirstFrame(t, conn), &hello); err != nil {
				t.Fatal(err)
			}
			if hello.BackendID != "same-installation" || hello.LaunchID != bootstrap.LaunchID {
				t.Fatalf("hello identity = (%q, %q), want (same-installation, %q)",
					hello.BackendID, hello.LaunchID, bootstrap.LaunchID)
			}
			closeNowT(t, conn)
		}
		previousLaunch = bootstrap.LaunchID
	}
}

// Every advertised capability is one a client may still be asking about
// from an older bundle, so the set is a compatibility contract. Growing
// it is fine and additive; changing what a shipped name MEANS is not,
// and this list is where that decision has to be written down.
//
// Both spellings are pinned. The browser flag is conditional, so the
// unconditional list must keep NOT carrying it — a deployment fact that
// leaked into the always-advertised set would tell every windowless
// backend it can drive a browser.
func TestServer_AdvertisedCapabilitiesAreFrozen(t *testing.T) {
	want := []string{
		"notifications.remote",
		"passkeys",
		"commands.remote.v1",
		"pairing.networks.v1",
		"pairing.nearby.v1",
		"own-devices.v1",
		"device-name.v1",
		"computer-routes.v1",
		"transport.heartbeat.v1",
		"thread-tools.v1",
		"thread-tools.v2",
		"timeline.scopes.v1",
		"timeline.digests.v1",
		"sends-pending.v1",
		"flush-settlement.v1",
		"thread-find.v1",
		"pr-review-drafts.v1",
		"pr-comment-actions.v1",
		"pr-suggestions-reactions.v1",
		"git-tags.v1",
		"activity-runs.members-on-sight.v1",
		"gap-omits-data.v1",
		"workflow.remote.v1",
	}
	assertCapabilities(t, serverCapabilities, want)
	assertCapabilities(t, serverCapabilitiesWithBrowser, append(append([]string{}, want...), "browser"))
	for _, browser := range []bool{false, true} {
		base := advertisedCapabilities(func() bool { return browser }, false, false, "", nil)
		withTransfers := advertisedCapabilities(func() bool { return browser }, true, false, "", nil)
		assertCapabilities(t, withTransfers, append(slices.Clone(base), "conversation.transfer.v1", "draft.project-transfer.v1", "draft.project-transfer.v2"))
	}
}

func TestFilePreviewCapabilityRequiresExecutionHostSupport(t *testing.T) {
	for _, browser := range []bool{false, true} {
		for _, transfers := range []bool{false, true} {
			base := advertisedCapabilities(func() bool { return browser }, transfers, false, "", nil)
			for _, flag := range base {
				if flag == CapabilityFilePreview {
					t.Fatal("frontend controller advertised file previews")
				}
			}
			withFiles := advertisedCapabilities(func() bool { return browser }, transfers, true, "", nil)
			assertCapabilities(t, withFiles, append(append([]string{}, base...), "preview.files.v1"))
		}
	}
}

// The two subtractions the set allows, and the reason they exist: an
// isolated boot standing in for an older build, so an end-to-end test can
// reach what an older destination answers. One that predates a thread peer
// protocol generation takes that generation and every later one; one that
// predates the members-on-sight rule takes that capability, also
// beside an older thread peer protocol. Each takes nothing else, in every
// deployment shape.
func TestCapabilitiesCanBeOmittedForAnOlderBuildStandIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		base    string   // the thread peer generation of the backend compared against
		standIn string   // the stand-in's thread peer generation
		omit    []string // the capabilities the stand-in omits by name
		dropped []string
	}{
		{"thread tools v1", "", CapabilityThreadTools, nil, []string{CapabilityThreadTools, CapabilityThreadToolsV2}},
		{"thread tools v2", "", CapabilityThreadToolsV2, nil, []string{CapabilityThreadToolsV2}},
		{"members on sight", "", "", []string{CapabilityRunMembersOnSight}, []string{CapabilityRunMembersOnSight}},
		{"members on sight beside thread tools v2", CapabilityThreadToolsV2, CapabilityThreadToolsV2, []string{CapabilityRunMembersOnSight}, []string{CapabilityRunMembersOnSight}},
		{"workflow remote", "", "", []string{CapabilityWorkflowRemote}, []string{CapabilityWorkflowRemote}},
		{"an older computer", CapabilityThreadToolsV2, CapabilityThreadToolsV2, Config{OmitRunMembersOnSight: true, OmitWorkflowRemote: true}.omittedCapabilities(),
			[]string{CapabilityRunMembersOnSight, CapabilityWorkflowRemote}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, browser := range []bool{false, true} {
				for _, transfers := range []bool{false, true} {
					for _, previews := range []bool{false, true} {
						full := advertisedCapabilities(func() bool { return browser }, transfers, previews, tc.base, nil)
						for _, name := range tc.dropped {
							if !slices.Contains(full, name) {
								t.Fatalf("an ordinary backend did not advertise %s", name)
							}
						}
						want := slices.DeleteFunc(slices.Clone(full), func(name string) bool {
							return slices.Contains(tc.dropped, name)
						})
						assertCapabilities(t, advertisedCapabilities(func() bool { return browser }, transfers, previews, tc.standIn, tc.omit), want)
					}
				}
			}
		})
	}
}

func assertCapabilities(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("advertised capabilities = %v, want %v — update this list and the name's doc comment in the same change",
			got, want)
	}
	for i, name := range want {
		if got[i] != name {
			t.Fatalf("capability %d = %q, want %q", i, got[i], name)
		}
	}
}

// The browser flag is advertised if and only if this backend has an
// engine. Nothing about the CALLER moves it: a serve host with no
// Chromium installed has no browser tools for anyone, and a client told
// otherwise would offer a browser surface that can never work
// (docs/specs/remote-access.md §7).
func TestServer_HelloAdvertisesBrowserOnlyWhenTheEngineExists(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available func() bool
		want      bool
	}{
		{name: "no hook wired", available: nil, want: false},
		{name: "no engine on this machine", available: func() bool { return false }, want: false},
		{name: "engine available", available: func() bool { return true }, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServerFixtureWith(t, func(cfg *Config) { cfg.BrowserAvailable = tc.available })
			var hello helloFrame
			if err := json.Unmarshal(readFirstFrame(t, f.dial(t)), &hello); err != nil {
				t.Fatalf("decode hello: %v", err)
			}
			if got := slices.Contains(hello.Capabilities, CapabilityBrowser); got != tc.want {
				t.Fatalf("capabilities = %v, browser advertised = %v, want %v", hello.Capabilities, got, tc.want)
			}
			// The rest of the set is unconditional and must be unaffected
			// either way: this flag is additive, not a replacement.
			for _, always := range []string{CapabilityRemoteNotifications, CapabilityPasskeys} {
				if !slices.Contains(hello.Capabilities, always) {
					t.Fatalf("capabilities = %v, missing %q", hello.Capabilities, always)
				}
			}
		})
	}
}

// TestServer_HelloCarriesTheBackendName pins the display name onto the
// opening frame (docs/specs/remote-access.md §10, "Machine name").
//
// A client attached to several backends has to label them, and until
// this field there was no machine name anywhere on the wire — the
// pairing payload carried one and the device discarded it. It is
// DISPLAY only: two backends may legitimately answer the same string,
// so nothing may key on it and `backendId` stays the identity. The
// assertion is on both halves of that: the configured name arrives, and
// the identity beside it is untouched by it.
func TestServer_HelloCarriesTheBackendName(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.BackendName = "workshop-mini"
		cfg.BackendIdentity = func() (string, string) { return "backend-1", "gen-1" }
	})
	var hello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, f.dial(t)), &hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if hello.BackendName != "workshop-mini" {
		t.Fatalf("backendName = %q, want %q", hello.BackendName, "workshop-mini")
	}
	if hello.BackendID != "backend-1" {
		t.Fatalf("backendId = %q, want %q — the name must not displace the identity", hello.BackendID, "backend-1")
	}
}

// TestServer_HelloCarriesTheBundleItServes pins the three additive
// fields wave 6g-a put on this frame against the manifest they come
// from (internal/bundle).
//
// They are on the FRAME rather than behind a route because the one
// client that reads them compares them against something it already
// holds on every connection, and a shell that had to fetch a document to
// learn "nothing changed" would pay a round trip per connect forever.
// The assertion is that what the frame says and what the routes serve
// are one answer, not two that happen to agree today.
func TestServer_HelloCarriesTheBundleItServes(t *testing.T) {
	tree := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<!doctype html>")},
		"assets/app.js": &fstest.MapFile{Data: []byte("export const a = 1;\n")},
	}
	spa := bundle.New(tree, "4.5.6")
	f := newServerFixtureWith(t, func(cfg *Config) { cfg.Bundle = spa })

	var hello helloFrame
	if err := json.Unmarshal(readFirstFrame(t, f.dial(t)), &hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	manifest, err := spa.Manifest()
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if hello.BundleID != manifest.ID {
		t.Errorf("bundleId = %q, want the manifest's %q", hello.BundleID, manifest.ID)
	}
	if hello.BundleVersion != "4.5.6" {
		t.Errorf("bundleVersion = %q, want the link-time stamp", hello.BundleVersion)
	}
	if hello.MinShellBuild != bundle.MinShellBuild {
		t.Errorf("minShellBuild = %d, want %d", hello.MinShellBuild, bundle.MinShellBuild)
	}
	if hello.ShellBuild != 0 {
		t.Errorf("shellBuild = %d, want omitted with no Config.ShellBuild", hello.ShellBuild)
	}
}

// The released APK build rides beside the bundle it was released with and
// only there: a backend publishing no bundle has no release a phone could
// download an APK from, so it says nothing about APKs either.
func TestServer_HelloAdvertisesShellBuildOnlyBesideABundle(t *testing.T) {
	tree := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<!doctype html>")}}
	for _, tc := range []struct {
		name   string
		bundle *bundle.Bundle
		want   int
	}{
		{"with bundle", bundle.New(tree, "4.5.6"), 23},
		{"without bundle", nil, 0},
		{"unbuildable bundle", bundle.New(fstest.MapFS{}, "4.5.6"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServerFixtureWith(t, func(cfg *Config) {
				cfg.Bundle = tc.bundle
				cfg.ShellBuild = 23
			})
			raw := readFirstFrame(t, f.dial(t))
			var hello helloFrame
			if err := json.Unmarshal(raw, &hello); err != nil {
				t.Fatalf("decode hello: %v", err)
			}
			if hello.ShellBuild != tc.want {
				t.Fatalf("shellBuild = %d, want %d", hello.ShellBuild, tc.want)
			}
			if tc.want == 0 && strings.Contains(string(raw), "shellBuild") {
				t.Fatal("hello names shellBuild without a bundle")
			}
		})
	}
}
