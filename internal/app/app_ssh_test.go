package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// ListSSHConfigHosts reads the isolated boot's home and never this user's:
// an isolated App with no home suggests nothing, and one that was never
// isolated is refused inside a test binary instead of reading ~/.ssh.
func TestListSSHConfigHostsReadsTheIsolatedHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "Host fixture-gpu *.wild\n  HostName 192.0.2.7\n  User root\nHost fixture-db\n"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	isolated := &App{}
	ConfigureIsolation(isolated, IsolationConfig{SSHHome: home})
	hosts, err := isolated.ListSSHConfigHosts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"fixture-gpu", "fixture-db"}; !slices.Equal(hosts, want) {
		t.Fatalf("hosts = %#v, want %#v", hosts, want)
	}

	empty := &App{}
	ConfigureIsolation(empty, IsolationConfig{})
	hosts, err = empty.ListSSHConfigHosts(t.Context())
	if err != nil || hosts == nil || len(hosts) != 0 {
		t.Fatalf("an isolated App with no SSH home = %#v, %v; want an empty list", hosts, err)
	}

	if hosts, err := (&App{}).ListSSHConfigHosts(t.Context()); err == nil {
		t.Fatalf("an App that was never isolated read this user's SSH configuration: %#v", hosts)
	}
}
