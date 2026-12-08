//go:build !windows

package wsllauncher

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestParentDir(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"/home/user/.local/bin/agent-overflow", "/home/user/.local/bin"},
		{"/agent-overflow", "/"},
		{"agent-overflow", "."},
		{"/", "/"},
	}
	for _, c := range cases {
		got := parentDir(c.in)
		if got != c.want {
			t.Errorf("parentDir(%q) = %q; want %q", c.in, got, c.want)
		}
	}
}

// runInstallPayload runs the install command line with this host's /bin/sh,
// the same shell the distro runs it with, from dir so an injected relative
// command lands there.
func runInstallPayload(t *testing.T, dir, hostPath, wslPath, tmpPath string) error {
	t.Helper()
	argv := installPayloadArgv(hostPath, wslPath, tmpPath)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("install output: %s", out)
	}
	return err
}

// hostileName is a path segment that runs a command if any step splices it
// into shell source instead of passing it as an argument.
const hostileName = "pay load'; touch pwned; echo '$(touch pwned2)"

func assertNotInjected(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"pwned", "pwned2"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Fatalf("install script executed a path as shell: %s exists", name)
		}
	}
}

func TestInstallPayloadInstallsAtomicallyWithHostilePaths(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source "+hostileName)
	if err := os.WriteFile(source, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	installDir := filepath.Join(dir, "bin dir")
	wslPath := filepath.Join(installDir, "agent "+hostileName)
	tmpPath := wslPath + ".tmp.1"

	if err := runInstallPayload(t, dir, source, wslPath, tmpPath); err != nil {
		t.Fatalf("install: %v", err)
	}
	data, err := os.ReadFile(wslPath)
	if err != nil {
		t.Fatalf("installed payload: %v", err)
	}
	if string(data) != "payload" {
		t.Fatalf("installed payload = %q", data)
	}
	info, err := os.Stat(wslPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("installed payload mode = %v, want executable", info.Mode())
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("temporary payload left behind: %v", err)
	}
	assertNotInjected(t, dir)
}

// A failing copy runs the EXIT trap, which must remove the temporary path
// as an argument too.
func TestInstallPayloadFailureCleansUpWithoutInjection(t *testing.T) {
	dir := t.TempDir()
	wslPath := filepath.Join(dir, "agent")
	tmpPath := filepath.Join(dir, "tmp "+hostileName)

	if err := runInstallPayload(t, dir, filepath.Join(dir, "missing source"), wslPath, tmpPath); err == nil {
		t.Fatal("install of a missing source succeeded")
	}
	if _, err := os.Stat(wslPath); !os.IsNotExist(err) {
		t.Fatalf("destination created by a failed install: %v", err)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("temporary payload left behind: %v", err)
	}
	assertNotInjected(t, dir)
}
