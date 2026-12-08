package sshsetup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/testutil/mockexec"
)

// shellRunner stands in for sshd: it hands the remote command to a login
// shell's -c, as sshd does, with a private HOME and PATH.
type shellRunner struct {
	shell string
	home  string
	path  string
}

func (r shellRunner) Run(ctx context.Context, _ string, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, r.shell, "-c", command)
	cmd.Env = []string{"HOME=" + r.home, "PATH=" + r.path, "USER=ao-test", "LC_ALL=C"}
	cmd.Dir = r.home
	return runCommand(cmd, stdin, stdout, stderr)
}

// A remote console that exits while the setup still holds its stdin open
// (it never needed the number) ends the run with its own status.
func TestARunEndsWhenTheProcessExitsWithStdinOpen(t *testing.T) {
	for command, wantErr := range map[string]bool{"exit 0": false, "exit 3": true} {
		input, writer := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- runCommand(exec.CommandContext(t.Context(), "/bin/sh", "-c", command), input, io.Discard, io.Discard)
		}()
		select {
		case err := <-done:
			if (err != nil) != wantErr {
				t.Fatalf("%s: %v", command, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the run outlived its process", command)
		}
		_ = writer.Close()
	}
}

// loginShells are the login shells present here; the scripts are written to
// pass through each one's -c unchanged.
func loginShells(t *testing.T) []string {
	var shells []string
	for _, shell := range []string{"/bin/sh", "/bin/dash", "/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/csh", "/usr/bin/tcsh"} {
		if _, err := os.Stat(shell); err == nil {
			shells = append(shells, shell)
		}
	}
	if len(shells) == 0 {
		t.Skip("no POSIX shell")
	}
	return shells
}

// systemPath keeps the tools the scripts use and drops anything the
// developer added.
const systemPath = "/usr/local/bin:/usr/bin:/bin"

// fakeCLI writes an executable that answers the three probe commands the
// way the current CLI does.
func fakeCLI(t *testing.T, path string) {
	t.Helper()
	script := `#!/bin/sh
case "$1 $2" in
"help "*) echo "  network tailnet enable|disable" ;;
"service status") echo '{"manager":"systemd","installed":true,"enabled":true,"running":false}'; exit 1 ;;
"network status") echo '{"route":"lan","url":"http://192.0.2.4:8123/","https":false,"tailnet":false}' ;;
*) echo "unexpected $*" >&2; exit 2 ;;
esac
`
	mockexec.Write(t, path, script)
}

func probeWith(t *testing.T, runner Runner, binary string) Probe {
	t.Helper()
	parsed, err := parseBinary(binary)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := runProbe(t.Context(), runner, "gpu", parsed)
	if err != nil {
		t.Fatal(err)
	}
	return probe
}

func TestProbeFindsTheDefaultExecutableOffPATH(t *testing.T) {
	for _, shell := range loginShells(t) {
		home := t.TempDir()
		runner := shellRunner{shell: shell, home: home, path: systemPath}
		if probe := probeWith(t, runner, ""); probe.Executable != ExecutableMissing || probe.OS == "" {
			t.Fatalf("%s: empty host = %+v", shell, probe)
		}
		fakeCLI(t, filepath.Join(home, ".local/bin/agent-overflow"))
		probe := probeWith(t, runner, "")
		if probe.Executable != ExecutableReady || probe.Service != ServiceStopped || !probe.Backend || probe.Route != RouteLAN {
			t.Fatalf("%s: installed host = %+v", shell, probe)
		}
		if probe.Path != filepath.Join(home, ".local/bin/agent-overflow") {
			t.Fatalf("%s: path = %q", shell, probe.Path)
		}
	}
}

// A ~/ path expands only its home component; the rest is data, so quotes,
// spaces and command substitutions in it name a file and run nothing.
func TestProbeTreatsTheExecutablePathAsData(t *testing.T) {
	for _, shell := range loginShells(t) {
		home := t.TempDir()
		marker := filepath.Join(home, "ran")
		dir := `it's $(touch ` + marker + `) "x"`
		fakeCLI(t, filepath.Join(home, dir, "ao"))
		runner := shellRunner{shell: shell, home: home, path: systemPath}
		probe := probeWith(t, runner, "~/"+dir+"/ao")
		if probe.Executable != ExecutableReady {
			t.Fatalf("%s: %+v", shell, probe)
		}
		absolute := probeWith(t, runner, filepath.Join(home, dir, "ao"))
		if absolute.Executable != ExecutableReady {
			t.Fatalf("%s: absolute %+v", shell, absolute)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("%s: the path was evaluated", shell)
		}
	}
}

// A file that exists but cannot run is reported as what is wrong with it,
// never as missing.
func TestProbeTellsAnUnrunnableExecutableFromAMissingOne(t *testing.T) {
	home := t.TempDir()
	runner := shellRunner{shell: "/bin/sh", home: home, path: systemPath}
	write := func(name, body string, mode os.FileMode) string {
		return mockexec.WriteFile(t, filepath.Join(home, name), []byte(body), mode)
	}
	for _, tc := range []struct {
		name, body string
		mode       os.FileMode
		want       string
	}{
		{"not-executable", "#!/bin/sh\n", 0o644, ExecutablePermissionDenied},
		{"no-interpreter", "#!/nonexistent/loader\n", 0o755, ExecutableLoaderError},
		{"older", "#!/bin/sh\necho 'Usage: agent-overflow <command>'\necho '  pair --lan   Connect a device'\n", 0o755, ExecutableUnsupportedCLI},
	} {
		probe := probeWith(t, runner, write(tc.name, tc.body, tc.mode))
		if probe.Executable != tc.want {
			t.Errorf("%s = %+v, want %s", tc.name, probe, tc.want)
		}
	}
	if older := probeWith(t, runner, filepath.Join(home, "older")); older.Detail != "" {
		t.Errorf("an older CLI's usage text reached the probe: %q", older.Detail)
	}
	if loader := probeWith(t, runner, filepath.Join(home, "no-interpreter")); loader.Detail == "" {
		t.Error("a loader failure lost its detail")
	}
	if probe := probeWith(t, runner, filepath.Join(home, "absent")); probe.Executable != ExecutableMissing {
		t.Errorf("absent = %+v", probe)
	}
	if probe := probeWith(t, runner, home); probe.Executable != ExecutableMissing {
		t.Errorf("a directory = %+v", probe)
	}
}

func TestInstallScriptVerifiesAndNeverReplaces(t *testing.T) {
	artifact := []byte("#!/bin/sh\necho installed\n")
	sum := sha256.Sum256(artifact)
	digest := hex.EncodeToString(sum[:])
	for _, shell := range loginShells(t) {
		home := t.TempDir()
		runner := shellRunner{shell: shell, home: home, path: systemPath}
		dest := filepath.Join(home, installedBinary)
		var stderr bytes.Buffer
		if err := runner.Run(t.Context(), "gpu", installCommand(strings.Repeat("0", 64)), bytes.NewReader(artifact), io.Discard, &stderr); err == nil {
			t.Fatalf("%s: accepted a wrong digest", shell)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("%s: published a file that failed its digest", shell)
		}
		if err := runner.Run(t.Context(), "gpu", installCommand(digest), bytes.NewReader(artifact), io.Discard, &stderr); err != nil {
			t.Fatalf("%s: install: %v %s", shell, err, stderr.String())
		}
		info, err := os.Stat(dest)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("%s: installed %v, %v", shell, info, err)
		}
		if err := runner.Run(t.Context(), "gpu", installCommand(digest), bytes.NewReader([]byte("other")), io.Discard, &stderr); err == nil {
			t.Fatalf("%s: replaced an installed binary", shell)
		}
		if got, _ := os.ReadFile(dest); !bytes.Equal(got, artifact) {
			t.Fatalf("%s: the installed binary changed", shell)
		}
		leftovers, _ := filepath.Glob(filepath.Join(home, ".local/bin/.agent-overflow.tmp.*"))
		if len(leftovers) != 0 {
			t.Fatalf("%s: left %v", shell, leftovers)
		}
	}
}

func TestCLICommandPassesArgumentsAsData(t *testing.T) {
	home := t.TempDir()
	out := filepath.Join(home, "args")
	mockexec.Write(t, filepath.Join(home, ".local/bin/agent-overflow"), "#!/bin/sh\nfor a in \"$@\"; do printf '[%s]' \"$a\"; done > \""+out+"\"\n")
	for _, shell := range loginShells(t) {
		runner := shellRunner{shell: shell, home: home, path: systemPath}
		if err := runner.Run(t.Context(), "gpu", pairCommand(installedRemoteBinary, true, "lan"), nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("%s: %v", shell, err)
		}
		if got, _ := os.ReadFile(out); string(got) != "[pair][--json][--class][desktop][--wait][30s][--lan][--network][lan]" {
			t.Fatalf("%s: argv %s", shell, got)
		}
	}
}

// The probe asks only `help`. An older release boots its desktop app for a
// verb it does not know, so anything else would open a window over SSH.
func TestProbeNeverRunsAVerbAnOlderReleaseLacks(t *testing.T) {
	home := t.TempDir()
	booted := filepath.Join(home, "desktop-booted")
	mockexec.Write(t, filepath.Join(home, ".local/bin/agent-overflow"), "#!/bin/sh\n"+
		"case \"$1\" in help|pair|service) echo 'Usage: agent-overflow pair --lan'; exit 0;; esac\n"+
		"touch \""+booted+"\"\n")
	runner := shellRunner{shell: "/bin/sh", home: home, path: systemPath}
	if probe := probeWith(t, runner, ""); probe.Executable != ExecutableUnsupportedCLI || probe.Detail != "" {
		t.Fatalf("older release probe = %+v", probe)
	}
	if _, err := os.Stat(booted); !os.IsNotExist(err) {
		t.Fatal("the probe started the older release's desktop app")
	}
}
