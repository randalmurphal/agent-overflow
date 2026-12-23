package aocli

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/testutil/mockexec"
)

// recordingRunner answers every service-manager command without running one.
// hostServiceEnv is never called in this file: a test that reached the real
// machine would enable a service on the developer's own login.
type recordingRunner struct {
	calls   []string
	answers map[string]struct {
		output string
		code   int
	}
	preflight func(binary string) (string, int, error)
}

func (r *recordingRunner) Run(_ context.Context, name string, args ...string) (string, int, error) {
	key := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, key)
	if len(args) == 1 && args[0] == supervise.PreflightSubcommand && r.preflight != nil {
		return r.preflight(name)
	}
	if a, ok := r.answers[key]; ok {
		return a.output, a.code, nil
	}
	return "", 0, nil
}

func (r *recordingRunner) answer(key, output string, code int) {
	if r.answers == nil {
		r.answers = map[string]struct {
			output string
			code   int
		}{}
	}
	r.answers[key] = struct {
		output string
		code   int
	}{output, code}
}

func testServiceEnv(t *testing.T, runner *recordingRunner) serviceEnv {
	t.Helper()
	home := t.TempDir()
	return serviceEnv{
		goos:       "linux",
		goarch:     "amd64",
		headless:   true,
		executable: filepath.Join(home, "bin", "agent-overflow"),
		home:       home,
		uid:        "1000",
		configRoot: filepath.Join(home, "config", "agent-overflow"),
		runner:     runner,
	}
}

func runService(t *testing.T, env serviceEnv, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = serviceCommand(args, env, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestServiceIsATopLevelCommand(t *testing.T) {
	remotetest.Require(t)
	if !IsCommand("service") {
		t.Fatal("service is not a top-level command")
	}
	var found bool
	for _, name := range Commands() {
		if name == "service" {
			found = true
		}
	}
	if !found {
		t.Error("Commands() does not name service")
	}
	if !strings.Contains(rootUsage, "service install") {
		t.Error("the root usage does not name the service command")
	}
}

func TestServiceWithNoCommandPrintsUsage(t *testing.T) {
	code, stdout, stderr := runService(t, testServiceEnv(t, &recordingRunner{}))
	if code != exitError {
		t.Errorf("exit = %d, want %d", code, exitError)
	}
	if stdout != "" {
		t.Errorf("usage went to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "Usage: agent-overflow service") {
		t.Errorf("stderr does not carry the usage: %q", stderr)
	}
}

func TestServiceHelpGoesToStdout(t *testing.T) {
	for _, arg := range []string{"help", "--help", "-h"} {
		code, stdout, _ := runService(t, testServiceEnv(t, &recordingRunner{}), arg)
		if code != exitOK {
			t.Errorf("%s exit = %d, want %d", arg, code, exitOK)
		}
		if !strings.Contains(stdout, "Usage: agent-overflow service") {
			t.Errorf("%s printed no usage: %q", arg, stdout)
		}
	}
}

func TestServiceRefusesAnUnknownSubcommand(t *testing.T) {
	code, _, stderr := runService(t, testServiceEnv(t, &recordingRunner{}), "restart")
	if code != exitError {
		t.Errorf("exit = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr, `unknown command "restart"`) {
		t.Errorf("stderr does not name the unknown command: %q", stderr)
	}
}

func TestServiceInstallWritesTheUnitAndSaysWhatItDid(t *testing.T) {
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)

	code, stdout, stderr := runService(t, env, "install")
	if code != exitOK {
		t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitOK, stderr)
	}

	unit := filepath.Join(env.home, ".config", "systemd", "user", "agent-overflow.service")
	body, err := os.ReadFile(unit)
	if err != nil {
		t.Fatalf("read the unit: %v", err)
	}
	// The unit starts the SUPERVISOR, not the backend directly: it is what
	// owns which version runs, and it spawns `serve` itself.
	if !strings.Contains(string(body), "ExecStart="+env.executable+" supervise\n") {
		t.Errorf("the unit does not start the supervisor:\n%s", body)
	}

	for _, want := range []string{"Installed the Agent Overflow service.", unit, env.executable + " supervise"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not mention %q:\n%s", want, stdout)
		}
	}
	// Lingering is named, never run.
	if !strings.Contains(stdout, "loginctl enable-linger") {
		t.Errorf("stdout does not explain lingering:\n%s", stdout)
	}
	if len(runner.calls) != 2 {
		t.Errorf("commands = %v, want daemon-reload then enable", runner.calls)
	}
}

// --binary exists because the default resolves symlinks: an operator who
// upgrades by replacing a symlink target needs the service to name the
// symlink, not today's file.
func TestServiceInstallCarriesItsFlagsIntoTheUnit(t *testing.T) {
	for _, tc := range []struct {
		name, unitLine, stdout string
		args                   []string
	}{
		{"listen", "supervise --listen 0.0.0.0:7777\n", "supervise --listen 0.0.0.0:7777", []string{"--listen", "0.0.0.0:7777"}},
		{"binary", "ExecStart=/opt/agent-overflow/current supervise\n", "/opt/agent-overflow/current supervise", []string{"--binary", "/opt/agent-overflow/current"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testServiceEnv(t, &recordingRunner{})
			code, stdout, stderr := runService(t, env, append([]string{"install"}, tc.args...)...)
			if code != exitOK {
				t.Fatalf("exit = %d (stderr: %s)", code, stderr)
			}
			body, err := os.ReadFile(filepath.Join(env.home, ".config", "systemd", "user", "agent-overflow.service"))
			if err != nil {
				t.Fatalf("read the unit: %v", err)
			}
			if !strings.Contains(string(body), tc.unitLine) {
				t.Errorf("the unit does not carry %q:\n%s", tc.unitLine, body)
			}
			if !strings.Contains(stdout, tc.stdout) {
				t.Errorf("stdout does not echo the command it installed:\n%s", stdout)
			}
		})
	}
}

func TestServiceInstallRefusesARelativeBinary(t *testing.T) {
	code, _, stderr := runService(t, testServiceEnv(t, &recordingRunner{}), "install", "--binary", "agent-overflow")
	if code != exitError {
		t.Errorf("exit = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr, "absolute") {
		t.Errorf("stderr does not explain the refusal: %q", stderr)
	}
}

func TestServiceUninstallSaysWhatItLeftAlone(t *testing.T) {
	env := testServiceEnv(t, &recordingRunner{})
	if code, _, stderr := runService(t, env, "install"); code != exitOK {
		t.Fatalf("install: exit = %d (stderr: %s)", code, stderr)
	}

	code, stdout, stderr := runService(t, env, "uninstall")
	if code != exitOK {
		t.Fatalf("exit = %d (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "Removed the Agent Overflow service") {
		t.Errorf("stdout does not confirm the removal:\n%s", stdout)
	}
	// An operator running uninstall must not have to wonder about their data.
	if !strings.Contains(stdout, "credentials are still there") {
		t.Errorf("stdout does not say the data survives:\n%s", stdout)
	}
	unit := filepath.Join(env.home, ".config", "systemd", "user", "agent-overflow.service")
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Errorf("the unit survived: %v", err)
	}
}

// status is meant to read in a shell conditional, so "not running" is an
// answer with a non-zero exit rather than an error.
func TestServiceStatusExitsOnWhetherItIsRunning(t *testing.T) {
	cases := []struct {
		name     string
		active   string
		code     int
		wantExit int
		wantLine string
	}{
		{name: "running", active: "active", wantExit: exitOK, wantLine: "Running:   yes (active)"},
		{name: "stopped", active: "inactive", code: 3, wantExit: exitFindings, wantLine: "Running:   no (inactive)"},
		{name: "crashed", active: "failed", code: 3, wantExit: exitFindings, wantLine: "Running:   no (failed)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingRunner{}
			runner.answer("systemctl --user is-enabled agent-overflow.service", "enabled", 0)
			runner.answer("systemctl --user is-active agent-overflow.service", tc.active, tc.code)

			code, stdout, stderr := runService(t, testServiceEnv(t, runner), "status")
			if code != tc.wantExit {
				t.Errorf("exit = %d, want %d (stderr: %s)", code, tc.wantExit, stderr)
			}
			if !strings.Contains(stdout, tc.wantLine) {
				t.Errorf("stdout does not carry %q:\n%s", tc.wantLine, stdout)
			}
			if !strings.Contains(stdout, "Starts up: yes") {
				t.Errorf("stdout does not report the enabled state:\n%s", stdout)
			}
		})
	}
}

// Windows is not a failure of this machine, it is an answer about it — and the
// answer has to name the thing that IS the supervisor there.
func TestServiceOnWindowsNamesTheLauncher(t *testing.T) {
	env := testServiceEnv(t, &recordingRunner{})
	env.goos = "windows"
	for _, command := range []string{"install", "uninstall", "status"} {
		code, _, stderr := runService(t, env, command)
		if code != exitFindings {
			t.Errorf("%s exit = %d, want %d", command, code, exitFindings)
		}
		if !strings.Contains(stderr, "WSL") {
			t.Errorf("%s does not name WSL: %q", command, stderr)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

// A result or diagnostic that cannot be written is an operational error: the
// exit status is then the only report the command has left.
func TestServiceReportsUnwritableOutput(t *testing.T) {
	var stderr bytes.Buffer
	if code := serviceCommand([]string{"uninstall"}, testServiceEnv(t, &recordingRunner{}), failingWriter{}, &stderr); code != exitError {
		t.Errorf("uninstall with a failing stdout exit = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr.String(), "write command output") {
		t.Errorf("stderr does not report the failed write: %q", stderr.String())
	}
	env := testServiceEnv(t, &recordingRunner{})
	env.goos = "windows"
	var stdout bytes.Buffer
	if code := serviceCommand([]string{"status"}, env, &stdout, failingWriter{}); code != exitError {
		t.Errorf("unsupported host with a failing stderr exit = %d, want %d", code, exitError)
	}
}

func TestServiceReportsAHostItCannotDescribe(t *testing.T) {
	env := testServiceEnv(t, &recordingRunner{})
	env.home = ""
	env.homeErr = os.ErrNotExist
	code, _, stderr := runService(t, env, "status")
	if code != exitError {
		t.Errorf("exit = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr, "home directory") {
		t.Errorf("stderr does not name the missing fact: %q", stderr)
	}
}

// --help must work even where os.Executable() does not, which is why the env's
// two failures are carried rather than resolved eagerly.
func TestServiceSubcommandHelpWorksWithoutAResolvableBinary(t *testing.T) {
	env := testServiceEnv(t, &recordingRunner{})
	env.executable = ""
	env.executableErr = os.ErrNotExist
	code, stdout, _ := runService(t, env, "install", "--help")
	if code != exitOK {
		t.Errorf("exit = %d, want %d", code, exitOK)
	}
	if !strings.Contains(stdout, "Usage: agent-overflow service install") {
		t.Errorf("no usage printed:\n%s", stdout)
	}
}

func TestServiceRefusesPositionalArguments(t *testing.T) {
	for _, command := range []string{"install", "uninstall", "status"} {
		code, _, stderr := runService(t, testServiceEnv(t, &recordingRunner{}), command, "extra")
		if code != exitError {
			t.Errorf("%s exit = %d, want %d", command, code, exitError)
		}
		if !strings.Contains(stderr, "unexpected positional arguments") {
			t.Errorf("%s stderr = %q", command, stderr)
		}
	}
}

// `service update` is the LOCAL update path: the operator is standing there, so
// there is no trial and no rollback. What it must do is stop the unit, stage
// the binary under its own reported version, select it, and start the unit
// again — in that order, because staging into a version directory while the
// supervisor is running would race the file it may be about to spawn.
func TestServiceUpdateStagesTheBinaryAndRestartsTheUnit(t *testing.T) {
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)
	writeFakeBinary(t, env.executable, "9.9.9")
	runner.answer(env.executable+" "+supervise.PreflightSubcommand,
		`{"protocolVersion":1,"version":"9.9.9"}`, 0)

	code, stdout, stderr := runService(t, env, "update")
	if code != exitOK {
		t.Fatalf("exit = %d, stderr = %s", code, stderr)
	}
	if !strings.Contains(stdout, "version 9.9.9") {
		t.Errorf("stdout does not name the installed version:\n%s", stdout)
	}

	// The staged copy is the operator's binary, under the version it reported.
	layout, err := supervise.NewLayout(env.configRoot)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	staged, err := layout.VersionBinary("9.9.9")
	if err != nil {
		t.Fatalf("VersionBinary: %v", err)
	}
	source, err := os.ReadFile(env.executable)
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	copied, err := os.ReadFile(staged)
	if err != nil {
		t.Fatalf("read staged: %v", err)
	}
	if string(copied) != string(source) {
		t.Error("the staged file is not the binary that was installed")
	}

	// And it is what the supervisor will select on its next boot.
	state, found, err := supervise.LoadState(layout)
	if err != nil || !found {
		t.Fatalf("LoadState = (found %t, %v)", found, err)
	}
	if state.ActiveVersion != "9.9.9" || state.Update != nil {
		t.Fatalf("state = %+v, want 9.9.9 active with no update in flight", state)
	}

	// Stop before start, with the staging between them.
	var stopAt, startAt = -1, -1
	for i, call := range runner.calls {
		switch {
		case strings.Contains(call, " stop "):
			stopAt = i
		case strings.Contains(call, " start "):
			startAt = i
		}
	}
	if stopAt < 0 || startAt < 0 || stopAt > startAt {
		t.Fatalf("calls = %v, want a stop before a start", runner.calls)
	}
}

// A binary that cannot answer the preflight is not one this can install, and
// the refusal happens BEFORE the unit is stopped: an operator whose new binary
// is broken must still have the running one.
func TestServiceUpdateRefusesABinaryThatDoesNotAnswerAndLeavesTheUnitRunning(t *testing.T) {
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)
	writeFakeBinary(t, env.executable, "unused")
	runner.answer(env.executable+" "+supervise.PreflightSubcommand, "not an agent-overflow binary", 127)

	code, _, stderr := runService(t, env, "update")
	if code == exitOK {
		t.Fatal("update accepted a binary that could not answer the preflight")
	}
	if !strings.Contains(stderr, supervise.PreflightSubcommand) {
		t.Errorf("stderr does not say what was asked:\n%s", stderr)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, " stop ") {
			t.Fatalf("the unit was stopped for an update that was refused: %v", runner.calls)
		}
	}
	layout, err := supervise.NewLayout(env.configRoot)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	if _, found, err := supervise.LoadState(layout); err != nil || found {
		t.Fatalf("a refused update wrote launch state (found %t, %v)", found, err)
	}
}

// A version string that cannot name a directory is refused with the version in
// the message, because the operator's own build stamped it.
func TestServiceUpdateRefusesAVersionThatCannotNameADirectory(t *testing.T) {
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)
	writeFakeBinary(t, env.executable, "unused")
	runner.answer(env.executable+" "+supervise.PreflightSubcommand,
		`{"protocolVersion":1,"version":"../escape"}`, 0)

	code, _, stderr := runService(t, env, "update")
	if code == exitOK {
		t.Fatal("update accepted a version that escapes the versions directory")
	}
	if !strings.Contains(stderr, "../escape") {
		t.Errorf("stderr does not name the version it refused:\n%s", stderr)
	}
}

// `service update` is documented where every other verb is, so an operator
// finds it without reading source.
func TestServiceUpdateIsDocumented(t *testing.T) {
	if !strings.Contains(serviceUsage, "update") {
		t.Errorf("the service usage does not list update:\n%s", serviceUsage)
	}
	if !strings.Contains(serviceUpdateUsage, "supervisor") {
		t.Errorf("the update usage does not explain what it replaces:\n%s", serviceUpdateUsage)
	}
}

// writeFakeBinary is a file to be COPIED, never one to be run: every command
// this package issues goes through the injected Runner.
func writeFakeBinary(t *testing.T, path, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mockexec.WriteFile(t, path, []byte("fake agent-overflow "+marker), 0o700)
}

func TestServiceStartStopPreserveInstalledUnit(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			runner := &recordingRunner{}
			env := testServiceEnv(t, runner)
			env.goos = goos
			if code, _, stderr := runService(t, env, "install"); code != exitOK {
				t.Fatal(stderr)
			}
			manager, _, _ := serviceManager(env, "", "", &bytes.Buffer{})
			before, err := os.ReadFile(manager.UnitPath())
			if err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"stop", "start"} {
				if code, _, stderr := runService(t, env, action); code != exitOK {
					t.Fatalf("%s: %s", action, stderr)
				}
			}
			after, err := os.ReadFile(manager.UnitPath())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("service control changed the unit: %v", err)
			}
		})
	}
}

func TestServiceStartExplainsMissingInstallation(t *testing.T) {
	env := testServiceEnv(t, &recordingRunner{})
	code, _, stderr := runService(t, env, "start")
	if code == exitOK || !strings.Contains(stderr, "service install") {
		t.Fatalf("start = %d, %s", code, stderr)
	}
}

// --json is the SSH probe's record: the same exit codes, no manager prose.
func TestServiceStatusJSONRecord(t *testing.T) {
	runner := &recordingRunner{}
	runner.answer("systemctl --user is-enabled agent-overflow.service", "enabled", 0)
	runner.answer("systemctl --user is-active agent-overflow.service", "inactive", 3)
	code, stdout, stderr := runService(t, testServiceEnv(t, runner), "status", "--json")
	if code != exitFindings {
		t.Fatalf("exit = %d (stderr: %s)", code, stderr)
	}
	var record struct {
		Manager                     string
		Installed, Enabled, Running bool
	}
	if err := json.Unmarshal([]byte(stdout), &record); err != nil {
		t.Fatalf("record %q: %v", stdout, err)
	}
	if !record.Enabled || record.Running || record.Manager == "" || strings.Contains(stdout, "inactive") {
		t.Fatalf("record = %q", stdout)
	}
}

type fakeRelease struct {
	tag        string
	prerelease bool
	assets     map[string][]byte
	corruptSum bool
}

// newFakeReleaseServer serves the GitHub Releases API over loopback so tests
// exercise the real appupdate.ReleaseSource, matchReleaseAsset, and SHA-256
// verification inside the isolated network namespace.
func newFakeReleaseServer(t *testing.T, releases []fakeRelease) *httptest.Server {
	t.Helper()
	const repo = "test-owner/agent-overflow"
	var srv *httptest.Server
	byTag := map[string]fakeRelease{}
	for _, rel := range releases {
		byTag[rel.tag] = rel
	}

	buildJSON := func(rel fakeRelease) map[string]any {
		assets := make([]map[string]any, 0, len(rel.assets)+1)
		for name, body := range rel.assets {
			dl := fmt.Sprintf("%s/downloads/%s/%s", srv.URL, rel.tag, name)
			assets = append(assets, map[string]any{
				"name":                 name,
				"content_type":         "application/octet-stream",
				"size":                 len(body),
				"url":                  dl,
				"browser_download_url": dl,
			})
		}
		sumsURL := fmt.Sprintf("%s/downloads/%s/SHASUMS256", srv.URL, rel.tag)
		assets = append(assets, map[string]any{
			"name":                 "SHASUMS256",
			"content_type":         "text/plain",
			"size":                 256,
			"url":                  sumsURL,
			"browser_download_url": sumsURL,
		})
		return map[string]any{
			"tag_name":     rel.tag,
			"name":         rel.tag,
			"prerelease":   rel.prerelease,
			"draft":        false,
			"published_at": time.Unix(1_700_000_000, 0).UTC().Format(time.RFC3339),
			"assets":       assets,
		}
	}

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/"+repo+"/releases":
			list := make([]map[string]any, 0, len(releases))
			for _, rel := range releases {
				list = append(list, buildJSON(rel))
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(list)
		case strings.HasPrefix(r.URL.Path, "/repos/"+repo+"/releases/tags/"):
			tag := strings.TrimPrefix(r.URL.Path, "/repos/"+repo+"/releases/tags/")
			rel, ok := byTag[tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(buildJSON(rel))
		case strings.HasPrefix(r.URL.Path, "/downloads/"):
			parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/downloads/"), "/", 2)
			if len(parts) != 2 {
				http.NotFound(w, r)
				return
			}
			rel, ok := byTag[parts[0]]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if parts[1] == "SHASUMS256" {
				var buf strings.Builder
				for name, body := range rel.assets {
					sum := sha256.Sum256(body)
					hexSum := hex.EncodeToString(sum[:])
					if rel.corruptSum {
						hexSum = strings.Repeat("0", 64)
					}
					fmt.Fprintf(&buf, "%s  %s\n", hexSum, name)
				}
				_, _ = w.Write([]byte(buf.String()))
				return
			}
			body, ok := rel.assets[parts[1]]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func injectReleaseServer(env *serviceEnv, srv *httptest.Server) {
	env.releaseSource = func(platform, arch, currentVersion string) (*appupdate.ReleaseSource, error) {
		return appupdate.NewReleaseSource(appupdate.Config{
			CurrentVersion: currentVersion,
			Platform:       platform,
			Arch:           arch,
			Repository:     "test-owner/agent-overflow",
			ChecksumAsset:  "SHASUMS256",
			BaseURL:        srv.URL,
			HTTPClient:     srv.Client(),
		})
	}
}

func installServiceUnit(t *testing.T, env serviceEnv, runner *recordingRunner) {
	t.Helper()
	code, _, stderr := runService(t, env, "install")
	if code != exitOK {
		t.Fatalf("install unit: exit = %d (stderr: %s)", code, stderr)
	}
	runner.calls = nil
}

func buildMacOSBundleZIP(t *testing.T, binaryBytes []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	entries := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"agent-overflow.app/Contents/MacOS/agent-overflow", binaryBytes, 0o755},
		{"agent-overflow.app/Contents/Info.plist", []byte("plist-v2"), 0o644},
		{"agent-overflow.app/Contents/_CodeSignature/CodeResources", []byte("sig-v2"), 0o644},
	}
	for _, entry := range entries {
		h := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		h.SetMode(entry.mode)
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestServiceUpdateLatestLinuxHeadlessAndDesktopVariants(t *testing.T) {
	headlessBytes := []byte("headless-elf-0.2.0")
	desktopBytes := []byte("desktop-elf-0.2.0")
	srv := newFakeReleaseServer(t, []fakeRelease{
		{
			tag:        "v0.3.0-rc1",
			prerelease: true,
			assets: map[string][]byte{
				"agent-overflow-headless-linux-amd64": []byte("rc-headless"),
				"agent-overflow-linux-amd64":          []byte("rc-desktop"),
			},
		},
		{
			tag: "v0.2.0",
			assets: map[string][]byte{
				"agent-overflow-headless-linux-amd64": headlessBytes,
				"agent-overflow-linux-amd64":          desktopBytes,
			},
		},
	})

	for _, tc := range []struct {
		name      string
		headless  bool
		wantBytes []byte
		wantAsset string
	}{
		{"headless nogui", true, headlessBytes, "agent-overflow-headless-linux-amd64"},
		{"desktop gui", false, desktopBytes, "agent-overflow-linux-amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingRunner{
				preflight: func(binary string) (string, int, error) {
					got, err := os.ReadFile(binary)
					if err != nil {
						return "", 1, err
					}
					if !bytes.Equal(got, tc.wantBytes) {
						return "", 1, fmt.Errorf("preflighted %q, want %q", got, tc.wantBytes)
					}
					return `{"protocolVersion":2,"version":"0.2.0"}`, 0, nil
				},
			}
			env := testServiceEnv(t, runner)
			env.headless = tc.headless
			writeFakeBinary(t, env.executable, "0.1.0")
			installServiceUnit(t, env, runner)
			injectReleaseServer(&env, srv)

			code, stdout, stderr := runService(t, env, "update", "--latest")
			if code != exitOK {
				t.Fatalf("exit = %d, stderr = %s", code, stderr)
			}
			if !strings.Contains(stderr, "Downloading v0.2.0...") {
				t.Errorf("stderr = %q, want Downloading v0.2.0... status line", stderr)
			}
			if !strings.Contains(stdout, "version 0.2.0") || !strings.Contains(stdout, tc.wantAsset) {
				t.Errorf("stdout = %q, want version 0.2.0 and %s", stdout, tc.wantAsset)
			}

			// Both the installed supervisor executable AND the staged version
			// directory hold the downloaded bytes.
			gotSupervisor, err := os.ReadFile(env.executable)
			if err != nil || !bytes.Equal(gotSupervisor, tc.wantBytes) {
				t.Fatalf("supervisor executable = %q (%v), want %q", gotSupervisor, err, tc.wantBytes)
			}
			if info, err := os.Stat(env.executable); err != nil || info.Mode().Perm() != 0o755 {
				t.Fatalf("supervisor executable mode = %v (%v), want 0755", info.Mode().Perm(), err)
			}

			layout, err := supervise.NewLayout(env.configRoot)
			if err != nil {
				t.Fatal(err)
			}
			stagedPath, err := layout.VersionBinary("0.2.0")
			if err != nil {
				t.Fatal(err)
			}
			gotStaged, err := os.ReadFile(stagedPath)
			if err != nil || !bytes.Equal(gotStaged, tc.wantBytes) {
				t.Fatalf("staged binary = %q (%v), want %q", gotStaged, err, tc.wantBytes)
			}
			state, found, err := supervise.LoadState(layout)
			if err != nil || !found || state.ActiveVersion != "0.2.0" || state.Update != nil {
				t.Fatalf("state = (%+v, found=%t, err=%v), want 0.2.0 active", state, found, err)
			}

			// Preflight ran before stop, and stop ran before start.
			var preflightAt, stopAt, startAt = -1, -1, -1
			for i, call := range runner.calls {
				switch {
				case strings.Contains(call, supervise.PreflightSubcommand):
					preflightAt = i
				case strings.Contains(call, " stop "):
					stopAt = i
				case strings.Contains(call, " start "):
					startAt = i
				}
			}
			if preflightAt < 0 || stopAt < 0 || startAt < 0 || preflightAt >= stopAt || stopAt >= startAt {
				t.Fatalf("calls = %v, want preflight < stop < start", runner.calls)
			}
		})
	}
}

func TestServiceUpdateVersionSelectsExactTagWithOrWithoutV(t *testing.T) {
	v1Bytes := []byte("headless-0.1.0")
	v2Bytes := []byte("headless-0.2.0")
	srv := newFakeReleaseServer(t, []fakeRelease{
		{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": v2Bytes}},
		{tag: "v0.1.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": v1Bytes}},
	})

	for _, flagArg := range []string{"v0.1.0", "0.1.0"} {
		t.Run(flagArg, func(t *testing.T) {
			runner := &recordingRunner{
				preflight: func(string) (string, int, error) {
					return `{"protocolVersion":1,"version":"0.1.0"}`, 0, nil
				},
			}
			env := testServiceEnv(t, runner)
			writeFakeBinary(t, env.executable, "0.2.0")
			installServiceUnit(t, env, runner)
			injectReleaseServer(&env, srv)

			code, stdout, stderr := runService(t, env, "update", "--version", flagArg)
			if code != exitOK {
				t.Fatalf("exit = %d, stderr = %s", code, stderr)
			}
			if !strings.Contains(stdout, "v0.1.0") {
				t.Errorf("stdout = %q, want v0.1.0", stdout)
			}
			got, err := os.ReadFile(env.executable)
			if err != nil || !bytes.Equal(got, v1Bytes) {
				t.Fatalf("supervisor executable = %q (%v), want %q", got, err, v1Bytes)
			}
		})
	}
}

func TestServiceUpdateReleaseFailureLeavesServiceAndFilesUntouched(t *testing.T) {
	cases := []struct {
		name         string
		corruptSum   bool
		preflightErr bool
		wantStderr   string
	}{
		{name: "corrupt sha256", corruptSum: true, wantStderr: "published checksum"},
		{name: "failing preflight", preflightErr: true, wantStderr: supervise.PreflightSubcommand},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeReleaseServer(t, []fakeRelease{
				{
					tag:        "v0.2.0",
					corruptSum: tc.corruptSum,
					assets:     map[string][]byte{"agent-overflow-headless-linux-amd64": []byte("candidate-bytes")},
				},
			})
			runner := &recordingRunner{
				preflight: func(string) (string, int, error) {
					if tc.preflightErr {
						return "broken binary", 1, nil
					}
					return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
				},
			}
			env := testServiceEnv(t, runner)
			writeFakeBinary(t, env.executable, "0.1.0")
			installServiceUnit(t, env, runner)
			origExec, err := os.ReadFile(env.executable)
			if err != nil {
				t.Fatal(err)
			}
			layout, err := supervise.NewLayout(env.configRoot)
			if err != nil {
				t.Fatal(err)
			}
			origState, err := supervise.Adopt("0.1.0")
			if err != nil {
				t.Fatal(err)
			}
			if err := supervise.SaveState(layout, origState); err != nil {
				t.Fatal(err)
			}
			injectReleaseServer(&env, srv)

			code, _, stderr := runService(t, env, "update", "--latest")
			if code != exitError {
				t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitError, stderr)
			}
			if !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("stderr = %q, want %q", stderr, tc.wantStderr)
			}
			for _, call := range runner.calls {
				if strings.Contains(call, " stop ") || strings.Contains(call, " start ") {
					t.Fatalf("service was touched on failed update: %v", runner.calls)
				}
			}
			afterExec, err := os.ReadFile(env.executable)
			if err != nil || !bytes.Equal(afterExec, origExec) {
				t.Fatalf("config.Executable changed on failed update: %q vs %q", afterExec, origExec)
			}
			afterState, found, err := supervise.LoadState(layout)
			if err != nil || !found || afterState.ActiveVersion != "0.1.0" {
				t.Fatalf("service-state.json changed on failed update: %+v, %t, %v", afterState, found, err)
			}
			leftDownloads, _ := filepath.Glob(filepath.Join(layout.Root(), "download-*"))
			if len(leftDownloads) != 0 {
				t.Errorf("leftover temp downloads: %v", leftDownloads)
			}
		})
	}
}

func TestServiceUpdateReleaseRefusesUnwritableExecutableBeforeStopping(t *testing.T) {
	srv := newFakeReleaseServer(t, []fakeRelease{
		{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": []byte("candidate")}},
	})
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)
	// Point executable inside a path whose parent is a regular file so the
	// write check fails deterministically under every UID (including root).
	blocker := filepath.Join(env.home, "not-a-dir")
	mockexec.WriteFile(t, blocker, []byte("file"), 0o600)
	env.executable = filepath.Join(blocker, "agent-overflow")
	installServiceUnit(t, env, runner)
	injectReleaseServer(&env, srv)

	code, _, stderr := runService(t, env, "update", "--latest")
	if code != exitError {
		t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitError, stderr)
	}
	if !strings.Contains(stderr, "writable") && !strings.Contains(stderr, "cannot replace") {
		t.Errorf("stderr = %q, want actionable writability error", stderr)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, " stop ") || strings.Contains(call, " start ") {
			t.Fatalf("service stop/start ran despite unwritable executable: %v", runner.calls)
		}
	}
}

func TestServiceUpdateRejectsInvalidAndMutuallyExclusiveFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"latest and version", []string{"update", "--latest", "--version", "v0.1.0"}, "mutually exclusive"},
		{"latest and binary", []string{"update", "--latest", "--binary", "/usr/bin/ao"}, "mutually exclusive"},
		{"version and binary", []string{"update", "--version", "v0.1.0", "--binary", "/usr/bin/ao"}, "mutually exclusive"},
		{"all three", []string{"update", "--latest", "--version", "v0.1.0", "--binary", "/usr/bin/ao"}, "mutually exclusive"},
		{"blank version", []string{"update", "--version", "   "}, "--version requires a release tag"},
		{"unsafe version", []string{"update", "--version", "../etc/passwd"}, "invalid release tag"},
		{"blank binary", []string{"update", "--binary", " "}, "--binary requires a path"},
		{"duplicate version", []string{"update", "--version", "v0.1.0", "--version", "v0.2.0"}, "only be provided once"},
		{"duplicate binary", []string{"update", "--binary", "/a", "--binary", "/b"}, "only be provided once"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingRunner{}
			env := testServiceEnv(t, runner)
			code, stdout, stderr := runService(t, env, tc.args...)
			if code != exitError {
				t.Errorf("exit = %d, want %d (stderr: %s)", code, exitError, stderr)
			}
			if stdout != "" {
				t.Errorf("unexpected stdout: %q", stdout)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr = %q, want %q", stderr, tc.want)
			}
			if len(runner.calls) != 0 {
				t.Errorf("flag error still ran commands: %v", runner.calls)
			}
		})
	}
}

func TestServiceUpdateLatestMacOSBundle(t *testing.T) {
	newBin := []byte("macos-macho-0.2.0")
	zipBytes := buildMacOSBundleZIP(t, newBin)
	srv := newFakeReleaseServer(t, []fakeRelease{
		{
			tag: "v0.2.0",
			assets: map[string][]byte{
				"agent-overflow-darwin-arm64.zip":     zipBytes,
				"agent-overflow-headless-linux-amd64": []byte("linux-bytes"),
			},
		},
	})

	runner := &recordingRunner{
		preflight: func(binary string) (string, int, error) {
			if !strings.HasSuffix(binary, filepath.Join("agent-overflow.app", "Contents", "MacOS", "agent-overflow")) {
				return "", 1, fmt.Errorf("unexpected preflight path %s", binary)
			}
			return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
		},
	}
	// launchd Stop calls `launchctl print` after SIGTERM; answer non-zero /
	// stopped so Stop returns immediately.
	runner.answer("launchctl print gui/501/com.agentoverflow.serve", "state = not running", 0)

	env := testServiceEnv(t, runner)
	env.goos = "darwin"
	env.goarch = "arm64"
	env.headless = false
	env.uid = "501"
	bundlePath := filepath.Join(env.home, "Applications", "agent-overflow.app")
	env.executable = filepath.Join(bundlePath, "Contents", "MacOS", "agent-overflow")
	writeFakeBinary(t, env.executable, "0.1.0")
	installServiceUnit(t, env, runner)
	injectReleaseServer(&env, srv)

	var swapped bool
	df := supervise.DesktopFiles{
		Replace: func(staged, install, previous string) error {
			swapped = true
			if err := os.Rename(install, previous); err != nil {
				return err
			}
			return os.Rename(staged, install)
		},
		InUse: func(context.Context, string) (bool, error) {
			return true, nil
		},
	}
	env.desktopFiles = &df

	code, stdout, stderr := runService(t, env, "update", "--latest")
	if code != exitOK {
		t.Fatalf("exit = %d, stderr = %s", code, stderr)
	}
	if !swapped {
		t.Fatal("macOS bundle swap was not invoked")
	}
	if !strings.Contains(stdout, "agent-overflow-darwin-arm64.zip") {
		t.Errorf("stdout = %q, want macOS bundle asset name", stdout)
	}
	got, err := os.ReadFile(env.executable)
	if err != nil || !bytes.Equal(got, newBin) {
		t.Fatalf("installed macOS binary = %q (%v), want %q", got, err, newBin)
	}
	layout, err := supervise.NewLayout(env.configRoot)
	if err != nil {
		t.Fatal(err)
	}
	stagedLauncher, err := layout.VersionBinary("0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	launcherBytes, err := os.ReadFile(stagedLauncher)
	if err != nil || !strings.Contains(string(launcherBytes), "agent-overflow.app/Contents/MacOS/agent-overflow") {
		t.Fatalf("staged macOS launcher = %q (%v)", launcherBytes, err)
	}
	state, found, err := supervise.LoadState(layout)
	if err != nil || !found || state.ActiveVersion != "0.2.0" {
		t.Fatalf("state = (%+v, found=%t, err=%v)", state, found, err)
	}
}

func TestServiceUpdateMacOSRejectsStandaloneExecutableBeforeStopping(t *testing.T) {
	srv := newFakeReleaseServer(t, []fakeRelease{
		{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-darwin-arm64.zip": buildMacOSBundleZIP(t, []byte("bin"))}},
	})
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)
	env.goos = "darwin"
	env.goarch = "arm64"
	env.headless = false
	env.uid = "501"
	writeFakeBinary(t, env.executable, "0.1.0")
	installServiceUnit(t, env, runner)
	injectReleaseServer(&env, srv)

	code, _, stderr := runService(t, env, "update", "--latest")
	if code != exitError {
		t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitError, stderr)
	}
	if !strings.Contains(stderr, ".app bundle") {
		t.Errorf("stderr = %q, want .app bundle explanation", stderr)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, " stop ") || strings.Contains(call, " start ") {
			t.Fatalf("service stop/start ran for standalone macOS binary: %v", runner.calls)
		}
	}
}

func TestServiceUpdateLatestSkipsWhenAlreadyCurrentOrAhead(t *testing.T) {
	downloads := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/downloads/") {
			downloads++
			http.Error(w, "should not download", http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/repos/test-owner/agent-overflow/releases" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"tag_name":     "v0.2.0",
					"name":         "v0.2.0",
					"prerelease":   false,
					"draft":        false,
					"published_at": time.Unix(1_700_000_000, 0).UTC().Format(time.RFC3339),
					"assets": []map[string]any{
						{"name": "agent-overflow-headless-linux-amd64", "size": 10, "url": srv.URL + "/downloads/bin"},
						{"name": "SHASUMS256", "size": 10, "url": srv.URL + "/downloads/sums"},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name          string
		activeVersion string
		wantStdout    string
	}{
		{"already current", "0.2.0", "Pass --version v0.2.0 to reinstall or replace the supervisor"},
		{"ahead dev build", "0.2.1-dev.gabc1234", "ahead of the latest published release (v0.2.0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			downloads = 0
			runner := &recordingRunner{}
			env := testServiceEnv(t, runner)
			writeFakeBinary(t, env.executable, tc.activeVersion)
			installServiceUnit(t, env, runner)
			layout, err := supervise.NewLayout(env.configRoot)
			if err != nil {
				t.Fatal(err)
			}
			state, err := supervise.Adopt(tc.activeVersion)
			if err != nil {
				t.Fatal(err)
			}
			if err := supervise.SaveState(layout, state); err != nil {
				t.Fatal(err)
			}
			injectReleaseServer(&env, srv)

			code, stdout, stderr := runService(t, env, "update", "--latest")
			if code != exitOK {
				t.Fatalf("exit = %d, stderr = %s", code, stderr)
			}
			if !strings.Contains(stdout, tc.wantStdout) {
				t.Errorf("stdout = %q, want %q", stdout, tc.wantStdout)
			}
			if downloads != 0 {
				t.Errorf("downloads = %d, want 0", downloads)
			}
			for _, call := range runner.calls {
				if strings.Contains(call, " stop ") || strings.Contains(call, " start ") {
					t.Fatalf("service was stopped/started when no update was needed: %v", runner.calls)
				}
			}
		})
	}
}

func TestServiceUpdateVersionAllowsExplicitDowngradeFromDevBuild(t *testing.T) {
	v2Bytes := []byte("headless-0.2.0")
	srv := newFakeReleaseServer(t, []fakeRelease{
		{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": v2Bytes}},
	})
	runner := &recordingRunner{
		preflight: func(string) (string, int, error) {
			return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
		},
	}
	env := testServiceEnv(t, runner)
	writeFakeBinary(t, env.executable, "0.2.1-dev.gabc1234")
	installServiceUnit(t, env, runner)
	layout, err := supervise.NewLayout(env.configRoot)
	if err != nil {
		t.Fatal(err)
	}
	state, err := supervise.Adopt("0.2.1-dev.gabc1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := supervise.SaveState(layout, state); err != nil {
		t.Fatal(err)
	}
	injectReleaseServer(&env, srv)

	code, _, stderr := runService(t, env, "update", "--version", "0.2.0")
	if code != exitOK {
		t.Fatalf("exit = %d, stderr = %s", code, stderr)
	}
	after, found, err := supervise.LoadState(layout)
	if err != nil || !found || after.ActiveVersion != "0.2.0" {
		t.Fatalf("state = (%+v, found=%t, err=%v), want 0.2.0", after, found, err)
	}
}

func TestServiceUpdateVersionRecoversCorruptServiceState(t *testing.T) {
	v2Bytes := []byte("headless-0.2.0")
	srv := newFakeReleaseServer(t, []fakeRelease{
		{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": v2Bytes}},
	})
	runner := &recordingRunner{
		preflight: func(string) (string, int, error) {
			return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
		},
	}
	env := testServiceEnv(t, runner)
	writeFakeBinary(t, env.executable, "0.1.0")
	installServiceUnit(t, env, runner)
	layout, err := supervise.NewLayout(env.configRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.Root(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.StatePath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	injectReleaseServer(&env, srv)

	code, _, stderr := runService(t, env, "update", "--version", "v0.2.0")
	if code != exitOK {
		t.Fatalf("exit = %d, stderr = %s", code, stderr)
	}
	after, found, err := supervise.LoadState(layout)
	if err != nil || !found || after.ActiveVersion != "0.2.0" {
		t.Fatalf("state = (%+v, found=%t, err=%v), want recovered 0.2.0", after, found, err)
	}
}

func TestServiceUpdateReleaseRequiresInstalledMatchingUnit(t *testing.T) {
	srv := newFakeReleaseServer(t, []fakeRelease{
		{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": []byte("bin")}},
	})

	t.Run("missing unit", func(t *testing.T) {
		runner := &recordingRunner{}
		env := testServiceEnv(t, runner)
		writeFakeBinary(t, env.executable, "0.1.0")
		injectReleaseServer(&env, srv)

		code, _, stderr := runService(t, env, "update", "--latest")
		if code != exitError {
			t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitError, stderr)
		}
		if !strings.Contains(stderr, "service install") {
			t.Errorf("stderr = %q, want service install guidance", stderr)
		}
	})

	t.Run("mismatched executable", func(t *testing.T) {
		runner := &recordingRunner{}
		env := testServiceEnv(t, runner)
		otherExec := filepath.Join(env.home, "other", "agent-overflow")
		writeFakeBinary(t, otherExec, "0.1.0")
		writeFakeBinary(t, env.executable, "0.1.0")
		// Install the unit pointing at otherExec, then invoke update from env.executable.
		code, _, stderr := runService(t, env, "install", "--binary", otherExec)
		if code != exitOK {
			t.Fatalf("install: %s", stderr)
		}
		runner.calls = nil
		injectReleaseServer(&env, srv)

		code, _, stderr = runService(t, env, "update", "--latest")
		if code != exitError {
			t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitError, stderr)
		}
		if !strings.Contains(stderr, otherExec+" service update --latest") {
			t.Errorf("stderr = %q, want installed executable command with --latest", stderr)
		}
		for _, call := range runner.calls {
			if strings.Contains(call, " stop ") || strings.Contains(call, " start ") {
				t.Fatalf("service was touched for mismatched executable: %v", runner.calls)
			}
		}
	})
}

func TestServiceUpdateReleasePostStopFailuresReportServiceStopped(t *testing.T) {
	t.Run("start failure", func(t *testing.T) {
		srv := newFakeReleaseServer(t, []fakeRelease{
			{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-headless-linux-amd64": []byte("new-0.2.0")}},
		})
		runner := &recordingRunner{
			preflight: func(string) (string, int, error) {
				return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
			},
		}
		env := testServiceEnv(t, runner)
		writeFakeBinary(t, env.executable, "0.1.0")
		installServiceUnit(t, env, runner)
		runner.answer("systemctl --user start agent-overflow.service", "unit failed to start", 1)
		injectReleaseServer(&env, srv)

		code, _, stderr := runService(t, env, "update", "--latest")
		if code != exitError {
			t.Fatalf("exit = %d, want %d", code, exitError)
		}
		if !strings.Contains(stderr, "the service is stopped") || !strings.Contains(stderr, "unit failed to start") {
			t.Errorf("stderr = %q, want stopped notice + start failure", stderr)
		}
	})

	t.Run("publish failure preserves state file", func(t *testing.T) {
		zipBytes := buildMacOSBundleZIP(t, []byte("new-macos"))
		srv := newFakeReleaseServer(t, []fakeRelease{
			{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-darwin-arm64.zip": zipBytes}},
		})
		runner := &recordingRunner{
			preflight: func(string) (string, int, error) {
				return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
			},
		}
		runner.answer("launchctl print gui/501/com.agentoverflow.serve", "state = not running", 0)
		env := testServiceEnv(t, runner)
		env.goos = "darwin"
		env.goarch = "arm64"
		env.headless = false
		env.uid = "501"
		bundlePath := filepath.Join(env.home, "Applications", "agent-overflow.app")
		env.executable = filepath.Join(bundlePath, "Contents", "MacOS", "agent-overflow")
		writeFakeBinary(t, env.executable, "0.1.0")
		installServiceUnit(t, env, runner)

		layout, err := supervise.NewLayout(env.configRoot)
		if err != nil {
			t.Fatal(err)
		}
		origState, err := supervise.Adopt("0.1.0")
		if err != nil {
			t.Fatal(err)
		}
		if err := supervise.SaveState(layout, origState); err != nil {
			t.Fatal(err)
		}

		df := supervise.DesktopFiles{
			Replace: func(string, string, string) error { return os.ErrPermission },
			InUse:   func(context.Context, string) (bool, error) { return false, nil },
		}
		env.desktopFiles = &df
		injectReleaseServer(&env, srv)

		code, _, stderr := runService(t, env, "update", "--latest")
		if code != exitError {
			t.Fatalf("exit = %d, want %d", code, exitError)
		}
		if !strings.Contains(stderr, "the service is stopped") {
			t.Errorf("stderr = %q, want stopped notice", stderr)
		}
		afterState, found, err := supervise.LoadState(layout)
		if err != nil || !found || afterState.ActiveVersion != "0.1.0" {
			t.Fatalf("state changed after Publish failure: %+v, %t, %v", afterState, found, err)
		}
	})

	t.Run("stage failure preserves executable and cleans staged temp", func(t *testing.T) {
		zipBytes := buildMacOSBundleZIP(t, []byte("different-macos-build"))
		srv := newFakeReleaseServer(t, []fakeRelease{
			{tag: "v0.2.0", assets: map[string][]byte{"agent-overflow-darwin-arm64.zip": zipBytes}},
		})
		runner := &recordingRunner{
			preflight: func(string) (string, int, error) {
				return `{"protocolVersion":1,"version":"0.2.0"}`, 0, nil
			},
		}
		runner.answer("launchctl print gui/501/com.agentoverflow.serve", "state = not running", 0)
		env := testServiceEnv(t, runner)
		env.goos = "darwin"
		env.goarch = "arm64"
		env.headless = false
		env.uid = "501"
		appsDir := filepath.Join(env.home, "Applications")
		bundlePath := filepath.Join(appsDir, "agent-overflow.app")
		env.executable = filepath.Join(bundlePath, "Contents", "MacOS", "agent-overflow")
		writeFakeBinary(t, env.executable, "0.1.0")
		installServiceUnit(t, env, runner)

		// Pre-populate versions/0.2.0 with a conflicting digest so Stage fails.
		layout, err := supervise.NewLayout(env.configRoot)
		if err != nil {
			t.Fatal(err)
		}
		vDir, err := layout.VersionDir("0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(vDir, 0o700); err != nil {
			t.Fatal(err)
		}
		mockexec.WriteFile(t, filepath.Join(vDir, "artifact.sha256"), []byte(strings.Repeat("a", 64)), 0o600)
		injectReleaseServer(&env, srv)

		code, _, stderr := runService(t, env, "update", "--latest")
		if code != exitError {
			t.Fatalf("exit = %d, want %d", code, exitError)
		}
		if !strings.Contains(stderr, "the service is stopped") {
			t.Errorf("stderr = %q, want stopped notice", stderr)
		}
		gotExec, _ := os.ReadFile(env.executable)
		if !strings.Contains(string(gotExec), "0.1.0") {
			t.Fatalf("executable changed despite Stage failure: %q", gotExec)
		}
		leftovers, _ := filepath.Glob(filepath.Join(appsDir, ".agent-overflow.app.previous.*"))
		if len(leftovers) != 0 {
			t.Fatalf("Stage failure left staged bundle behind: %v", leftovers)
		}
	})
}

func TestServiceUpdateReleaseRefusesUnsupportedPlatformAndWindows(t *testing.T) {
	t.Run("darwin nogui", func(t *testing.T) {
		env := testServiceEnv(t, &recordingRunner{})
		env.goos = "darwin"
		env.goarch = "arm64"
		env.headless = true
		env.uid = "501"
		code, _, stderr := runService(t, env, "update", "--latest")
		if code != exitError || !strings.Contains(stderr, "no release artifact is published") {
			t.Fatalf("darwin nogui = (%d, %q)", code, stderr)
		}
	})

	t.Run("windows", func(t *testing.T) {
		env := testServiceEnv(t, &recordingRunner{})
		env.goos = "windows"
		code, _, stderr := runService(t, env, "update", "--latest")
		if code != exitFindings || !strings.Contains(stderr, "WSL") {
			t.Fatalf("windows update --latest = (%d, %q), want exitFindings naming WSL", code, stderr)
		}
	})
}

func TestServiceUpdateAllowsLatestFalseWithBinary(t *testing.T) {
	runner := &recordingRunner{}
	env := testServiceEnv(t, runner)
	other := filepath.Join(env.home, "other", "agent-overflow")
	writeFakeBinary(t, other, "3.0.0")
	runner.answer(other+" "+supervise.PreflightSubcommand, `{"protocolVersion":1,"version":"3.0.0"}`, 0)

	code, stdout, stderr := runService(t, env, "update", "--latest=false", "--binary", other)
	if code != exitOK {
		t.Fatalf("exit = %d, stderr = %s", code, stderr)
	}
	if !strings.Contains(stdout, "version 3.0.0") {
		t.Errorf("stdout = %q, want version 3.0.0", stdout)
	}
}
