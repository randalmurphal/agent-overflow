package app

import (
	"encoding/json"
	"strings"
	"testing"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/network"
)

// The console's patch changes only the toggle it names: a configured domain
// and the tailnet stay as saved, and the answer is the purpose-built status,
// which has no field a launch credential could ride.
func TestSetHostNetworkAccessChangesOnlyTheNamedToggle(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app, _ := newNetworkTestApp(t)
	app.tailnet.mu.Lock()
	app.tailnet.dir = t.TempDir()
	app.tailnet.mu.Unlock()
	if _, err := app.SetNetworkSettings(atTheMachine(), network.Settings{
		CanonicalDomain: "backend.example",
		ACMEDNSHook:     []string{"dnstool"},
	}); err != nil {
		t.Fatalf("SetNetworkSettings: %v", err)
	}

	lan, err := app.SetHostNetworkAccess(atTheMachine(), hostNetworkLAN, true)
	if err != nil {
		t.Fatalf("enable LAN: %v", err)
	}
	stored := app.settings.Get().Network
	if !stored.BindAll || stored.TailnetEnabled || stored.CanonicalDomain != "backend.example" || len(stored.ACMEDNSHook) != 1 {
		t.Fatalf("stored after LAN enable = %+v", stored)
	}
	if !lan.LAN || lan.Route != "lan" || !strings.HasPrefix(lan.URL, "http://") || lan.HTTPS {
		t.Fatalf("LAN status = %+v", lan)
	}

	tailnet, err := app.SetHostNetworkAccess(atTheMachine(), hostNetworkTailnet, true)
	if err != nil {
		t.Fatalf("enable tailnet: %v", err)
	}
	stored = app.settings.Get().Network
	if !stored.BindAll || !stored.TailnetEnabled || stored.CanonicalDomain != "backend.example" {
		t.Fatalf("stored after tailnet enable = %+v", stored)
	}
	if !tailnet.Tailnet || !tailnet.LAN {
		t.Fatalf("tailnet status = %+v", tailnet)
	}

	off, err := app.SetHostNetworkAccess(atTheMachine(), hostNetworkLAN, false)
	if err != nil {
		t.Fatalf("disable LAN: %v", err)
	}
	if stored = app.settings.Get().Network; stored.BindAll || !stored.TailnetEnabled {
		t.Fatalf("stored after LAN disable = %+v", stored)
	}
	if off.LAN || off.LANURL != "" || off.Route != "local" || off.URL != "" {
		t.Fatalf("status after LAN disable = %+v", off)
	}

	read, err := app.GetHostNetworkStatus(atTheMachine())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(read)
	if err != nil || strings.Contains(string(encoded), "test-network-token") || strings.Contains(strings.ToLower(string(encoded)), "token") {
		t.Fatalf("status record = %s, %v", encoded, err)
	}

	if _, err := app.SetHostNetworkAccess(atTheMachine(), "wifi", true); err == nil {
		t.Fatal("accepted an unknown access kind")
	}
}

// The tailnet answers first when it runs, then an https share URL, then the
// cleartext LAN; a sign-in link is carried only while the tailnet is on.
func TestHostNetworkStatusPicksTheAuthenticatedRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		in    network.Settings
		route string
		https bool
	}{
		{name: "local", in: network.Settings{}, route: "local"},
		{name: "lan", in: network.Settings{BindAll: true, URL: "http://192.0.2.4:8123/"}, route: "lan"},
		{name: "domain", in: network.Settings{URL: "https://backend.example/"}, route: "https", https: true},
		{name: "tailnet", in: network.Settings{BindAll: true, URL: "http://192.0.2.4:8123/", TailnetEnabled: true,
			Tailnet: network.TailnetStatus{Running: true, URL: "https://box.example.ts.net"}}, route: "tailnet", https: true},
		{name: "sign-in while off", in: network.Settings{Tailnet: network.TailnetStatus{AuthURL: "https://login.example/x"}}, route: "local"},
	} {
		got := hostNetworkStatus(tc.in)
		if got.Route != tc.route || got.HTTPS != tc.https {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if got.SignInURL != "" && !tc.in.TailnetEnabled {
			t.Errorf("%s carried a sign-in link for a tailnet that is off", tc.name)
		}
	}
}
