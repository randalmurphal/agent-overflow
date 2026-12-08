package aocli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type networkScript struct {
	calls    []string
	params   [][]any
	statuses []hostNetworkStatus
	err      error
}

func (s *networkScript) Call(_ context.Context, method string, result any, params ...any) error {
	s.calls = append(s.calls, method)
	s.params = append(s.params, params)
	if s.err != nil {
		return s.err
	}
	next := hostNetworkStatus{Route: "local"}
	if len(s.statuses) > 0 {
		next, s.statuses = s.statuses[0], s.statuses[1:]
	}
	if out, ok := result.(*hostNetworkStatus); ok {
		*out = next
	}
	return nil
}

func TestNetworkConsoleChangesOnlyTheNamedToggle(t *testing.T) {
	for _, tc := range []struct {
		access string
		enable bool
	}{{"lan", true}, {"lan", false}, {"tailnet", false}} {
		script := &networkScript{}
		if _, err := runNetworkConsole(t.Context(), script, tc.access, tc.enable, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if strings.Join(script.calls, ",") != "SetHostNetworkAccess" {
			t.Fatalf("%s %v called %v", tc.access, tc.enable, script.calls)
		}
		if got := script.params[0]; len(got) != 2 || got[0] != tc.access || got[1] != tc.enable {
			t.Fatalf("params = %v", got)
		}
	}
	status := &networkScript{}
	if _, err := runNetworkConsole(t.Context(), status, "", false, time.Millisecond); err != nil || strings.Join(status.calls, ",") != "GetHostNetworkStatus" {
		t.Fatalf("status called %v: %v", status.calls, err)
	}
}

// Enabling the tailnet waits for the node's next actionable fact: the
// sign-in link, a running address or an error.
func TestNetworkConsoleWaitsForTheTailnetSignInLink(t *testing.T) {
	script := &networkScript{statuses: []hostNetworkStatus{
		{Tailnet: true, TailnetState: "Starting"},
		{Tailnet: true, TailnetState: "Starting"},
		{Tailnet: true, TailnetState: "NeedsLogin", SignInURL: "https://login.example.test/a/1"},
	}}
	got, err := runNetworkConsole(t.Context(), script, "tailnet", true, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got.SignInURL == "" || strings.Join(script.calls, ",") != "SetHostNetworkAccess,GetHostNetworkStatus,GetHostNetworkStatus" {
		t.Fatalf("status %+v after %v", got, script.calls)
	}
	if text := describeHostNetwork(got); !strings.Contains(text, "login.example.test") || !strings.Contains(text, "this computer only") {
		t.Fatalf("description = %q", text)
	}
}

func TestNetworkConsoleSurfacesBackendRefusal(t *testing.T) {
	script := &networkScript{err: errors.New("the backend refused")}
	if _, err := runNetworkConsole(t.Context(), script, "tailnet", true, time.Millisecond); err == nil {
		t.Fatal("a refusal reported success")
	}
}

func TestNetworkDescriptionQuotesBackendValues(t *testing.T) {
	text := describeHostNetwork(hostNetworkStatus{
		Route: "tailnet", URL: "https://box.example.ts.net", HTTPS: true,
		LAN: true, LANError: "bind\nforged line", Tailnet: true, TailnetURL: "https://box.example.ts.net",
	})
	if strings.Contains(text, "\nforged line") || !strings.Contains(text, "HTTPS:    yes") {
		t.Fatalf("description = %q", text)
	}
	encoded, err := json.Marshal(hostNetworkStatus{Route: "local"})
	if err != nil || strings.Contains(strings.ToLower(string(encoded)), "token") {
		t.Fatalf("record = %s, %v", encoded, err)
	}
}

func TestNetworkCommandRefusesMalformedForms(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"tailnet"},
		{"tailnet", "on"},
		{"wifi", "enable"},
		{"status", "extra"},
		{"status", "--bogus"},
		{"lan", "enable", "--wait", "3m"},
	} {
		var stdout, stderr bytes.Buffer
		if code := networkCommand(args, t.TempDir(), &stdout, &stderr); code != exitError {
			t.Errorf("%v exited %d", args, code)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := networkCommand([]string{"--help"}, t.TempDir(), &stdout, &stderr); code != exitOK || !strings.Contains(stdout.String(), "network tailnet enable") {
		t.Fatalf("help: %d %q", code, stdout.String())
	}
	// No backend runs in the temporary root: the console says so and exits 2.
	stdout.Reset()
	stderr.Reset()
	if code := networkCommand([]string{"status", "--json"}, t.TempDir(), &stdout, &stderr); code != exitError || !strings.Contains(stderr.String(), "no running backend") {
		t.Fatalf("no backend: %d %q", code, stderr.String())
	}
}
