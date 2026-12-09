//go:build !noremote

package tailnet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func machineNamed(name string) func() (string, error) {
	return func() (string, error) { return name, nil }
}

func TestAFreshStateDirectoryRecordsTheMachineNameOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)

	got, err := nodeHostname(dir, machineNamed("Macaroni-Air.local"))
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	if got != "ao-macaroni-air" {
		t.Fatalf("fresh node name = %q, want ao-macaroni-air", got)
	}
	info, err := os.Stat(filepath.Join(dir, hostnameFile))
	if err != nil {
		t.Fatalf("the chosen name was not recorded: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the recorded name is mode %v, want 0600", perm)
	}

	// tsnet has since written its state, and the machine was renamed.
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("node key"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := nodeHostname(dir, machineNamed("renamed-laptop"))
	if err != nil {
		t.Fatalf("later start: %v", err)
	}
	if again != got {
		t.Errorf("a later start presented %q after the node enrolled as %q; tsnet would rename it", again, got)
	}
}

func TestStateFromBeforeRecordedNamesKeepsTheDefaultName(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("node key"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := nodeHostname(dir, machineNamed("macaroni-air"))
	if err != nil {
		t.Fatalf("start over existing state: %v", err)
	}
	if got != DefaultHostname {
		t.Errorf("an existing node would be renamed to %q; it enrolled as %q", got, DefaultHostname)
	}
}

func TestForgettingTheNodeChoosesANameAgain(t *testing.T) {
	root := t.TempDir()
	dir := StateDir(root)
	if _, err := nodeHostname(dir, machineNamed("old-name")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("node key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Forget(root); err != nil {
		t.Fatalf("forget: %v", err)
	}
	got, err := nodeHostname(dir, machineNamed("new-name"))
	if err != nil {
		t.Fatalf("start after forget: %v", err)
	}
	if got != "ao-new-name" {
		t.Errorf("node name after forget = %q, want ao-new-name", got)
	}
}

func TestAnUnreadableMachineNameRecordsTheDefault(t *testing.T) {
	dir := t.TempDir()
	got, err := nodeHostname(dir, func() (string, error) { return "", errors.New("no hostname") })
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if got != DefaultHostname {
		t.Errorf("node name = %q, want %q", got, DefaultHostname)
	}
	if again, err := nodeHostname(dir, machineNamed("readable-now")); err != nil || again != DefaultHostname {
		t.Errorf("later start = %q, %v; want the recorded %q", again, err, DefaultHostname)
	}
}

func TestARecordedNameThatIsNotALabelIsRefused(t *testing.T) {
	for _, recorded := range []string{"", "\n", "Has Space", "-lead", "trail-", strings.Repeat("a", 64)} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, hostnameFile), []byte(recorded), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := nodeHostname(dir, machineNamed("machine")); err == nil {
			t.Errorf("recorded %q: presented %q, want a refusal naming the record", recorded, got)
		}
	}
}

func TestHostnameForProducesOneDNSLabel(t *testing.T) {
	long := strings.Repeat("x", 59) + "-yz"
	cases := []struct{ machine, want string }{
		{"macaroni-air", "ao-macaroni-air"},
		{"Macaroni-Air.local", "ao-macaroni-air"},
		{"ryzen-shine.example.com", "ao-ryzen-shine"},
		{"Alex's MacBook Pro", "ao-alex-s-macbook-pro"},
		{"build_box__02", "ao-build-box-02"},
		{"--edge--", "ao-edge"},
		{"Mäc_Ünï", "ao-m-c-n"},
		{"日本語", DefaultHostname},
		{"", DefaultHostname},
		{"...", DefaultHostname},
		{"!!!", DefaultHostname},
		{"localhost", DefaultHostname},
		{"LOCALHOST.localdomain", DefaultHostname},
		{strings.Repeat("a", 80), "ao-" + strings.Repeat("a", 60)},
		// Truncation that ends on a hyphen drops it.
		{long, "ao-" + strings.Repeat("x", 59)},
	}
	for _, tc := range cases {
		got := hostnameFor(tc.machine)
		if got != tc.want {
			t.Errorf("hostnameFor(%q) = %q, want %q", tc.machine, got, tc.want)
		}
		if !validLabel(got) {
			t.Errorf("hostnameFor(%q) = %q, which is not a DNS label", tc.machine, got)
		}
	}
}
