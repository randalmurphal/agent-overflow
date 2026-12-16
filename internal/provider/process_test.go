//go:build !windows

package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/logging"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// The newline is the write's own: a caller's buffer with spare capacity
// keeps its bytes past the line.
func TestWriteLineLeavesTheCallersBufferAlone(t *testing.T) {
	p, err := Spawn(context.Background(), testLifetime, SpawnConfig{Binary: "cat"})
	if err != nil {
		t.Fatalf("spawn cat: %v", err)
	}
	// Kill reports the SIGKILL exit it caused.
	t.Cleanup(func() { _ = p.Kill() })

	backing := []byte("lineXYZ")
	if err := p.WriteLine(backing[:4]); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(line) != "line" || string(backing) != "lineXYZ" {
		t.Errorf("read %q, caller's buffer %q; want %q and %q", line, backing, "line", "lineXYZ")
	}
}

func TestSpawnMultipleLines(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "cat"})
	if err != nil {
		t.Fatalf("spawn cat: %v", err)
	}
	defer killProcess(t, p)

	lines := []string{"first", "second", "third"}
	for _, l := range lines {
		if err := p.WriteLine([]byte(l)); err != nil {
			t.Fatalf("write %q: %v", l, err)
		}
	}

	for _, want := range lines {
		got, err := p.ReadLine()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(got) != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestCloseGraceful(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "cat"})
	if err != nil {
		t.Fatalf("spawn cat: %v", err)
	}

	// cat exits when stdin closes, so Close should succeed via step 1 (stdin close).
	if err := p.Close(); err != nil {
		// cat returns exit status 0 on stdin close, so err should be nil
		t.Logf("close returned: %v (expected for cat)", err)
	}

	// Done channel should be closed after Close.
	select {
	case <-p.Done():
		// ok
	case <-time.After(5 * time.Second):
		t.Fatal("Done channel not closed after Close()")
	}
}

// killProcess kills p. The leader's exit status is expected, since the
// kill or the child's own exit ends it, as is the cancellation of a test
// that ended it through its context; anything else is reported.
func killProcess(t testing.TB, p *Process) {
	t.Helper()
	if err := p.Kill(); err != nil && !errors.Is(err, context.Canceled) {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Errorf("kill process: %v", err)
		}
	}
}

func TestKillImmediate(t *testing.T) {
	ctx := context.Background()
	// sleep won't exit on stdin close, so Kill is the only way.
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "sleep", Args: []string{"60"}})
	if err != nil {
		t.Fatalf("spawn sleep: %v", err)
	}

	start := time.Now()
	killProcess(t, p)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Errorf("Kill took %v, expected < 2s", elapsed)
	}

	select {
	case <-p.Done():
		// ok
	default:
		t.Fatal("Done channel not closed after Kill()")
	}
}

func TestReadLineEOFAfterExit(t *testing.T) {
	ctx := context.Background()
	// echo outputs one line then exits.
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "echo", Args: []string{"hello"}})
	if err != nil {
		t.Fatalf("spawn echo: %v", err)
	}

	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if string(line) != "hello" {
		t.Errorf("got %q, want %q", line, "hello")
	}

	// Next read should return EOF.
	_, err = p.ReadLine()
	if err != io.EOF {
		t.Errorf("expected io.EOF, got %v", err)
	}

	// Wait for process to finish.
	<-p.Done()
}

func TestWriteLineAfterExit(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "true"})
	if err != nil {
		t.Fatalf("spawn true: %v", err)
	}

	// Wait for process to exit.
	<-p.Done()

	err = p.WriteLine([]byte("should fail"))
	if err == nil {
		t.Fatal("expected error writing to exited process, got nil")
	}
}

func TestSetpgid(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "cat"})
	if err != nil {
		t.Fatalf("spawn cat: %v", err)
	}
	defer killProcess(t, p)

	// Verify Setpgid was configured by checking the SysProcAttr.
	if p.cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !p.cmd.SysProcAttr.Setpgid {
		t.Error("Setpgid not set")
	}
}

func TestSpawnWithEnv(t *testing.T) {
	ctx := context.Background()
	// Use env to print a specific variable.
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "echo $TEST_VAR"},
		Env:    EnvInput{Custom: map[string]string{"TEST_VAR": "hello_from_test"}},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if string(line) != "hello_from_test" {
		t.Errorf("got %q, want %q", line, "hello_from_test")
	}

	<-p.Done()
}

func TestSpawnWithDir(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "pwd",
		Dir:    "/tmp",
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	// /tmp might resolve to /private/tmp on macOS.
	got := string(line)
	if got != "/tmp" && got != "/private/tmp" {
		t.Errorf("got %q, want /tmp or /private/tmp", got)
	}

	<-p.Done()
}

func TestSpawnInvalidBinary(t *testing.T) {
	ctx := context.Background()
	_, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "/nonexistent/binary"})
	if err == nil {
		t.Fatal("expected error for nonexistent binary, got nil")
	}
}

func envValues(env []string) map[string]string {
	values := make(map[string]string, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			if _, dup := values[key]; dup {
				panic("duplicate variable " + key)
			}
			values[key] = value
		}
	}
	return values
}

// One input of each kind against an inherited value of each name shows the
// whole precedence: clears remove an inherited value but not the user's own,
// defaults sit under the user's custom value and over an inherited one, and
// pins sit over both. A name is its exact spelling.
func TestBuildEnvironmentAppliesEachKindInPrecedenceOrder(t *testing.T) {
	for name, value := range map[string]string{
		CodexHomeEnv.Name():                 "/inherited/codex-home",
		ClaudeTodoToolsEnv.Name():           "inherited",
		ClaudeTodoReminderModeEnv.Name():    "inherited",
		ClaudeBaseURLEnv.Name():             "inherited",
		AgyAmbientCredentialEnvs[0].Name():  "inherited-key",
		AgyAmbientCredentialEnvs[1].Name():  "inherited-key",
		"AGENT_OVERFLOW_ENV_TEST_INHERITED": "kept",
	} {
		t.Setenv(name, value)
	}

	values := envValues(BuildEnvironment(EnvInput{
		Custom: map[string]string{
			ClaudeTodoReminderModeEnv.Name(): "user",
			// The pin outranks the user's value for its own name; another
			// spelling is another variable, which the pin leaves alone.
			ClaudeBaseURLEnv.Name():            "user",
			"anthropic_base_url":               "user",
			AgyAmbientCredentialEnvs[1].Name(): "user-key",
		},
		Defaults: map[ReservedEnv]string{
			ClaudeTodoToolsEnv:        "default",
			ClaudeTodoReminderModeEnv: "default",
		},
		Pins:   map[ReservedEnv]string{ClaudeBaseURLEnv: "pinned"},
		Clears: []ReservedEnv{CodexHomeEnv, AgyAmbientCredentialEnvs[0], AgyAmbientCredentialEnvs[1]},
	}))

	want := map[string]string{
		ClaudeTodoToolsEnv.Name():           "default",
		ClaudeTodoReminderModeEnv.Name():    "user",
		ClaudeBaseURLEnv.Name():             "pinned",
		"anthropic_base_url":                "user",
		AgyAmbientCredentialEnvs[1].Name():  "user-key",
		"AGENT_OVERFLOW_ENV_TEST_INHERITED": "kept",
	}
	for name, value := range want {
		if got, ok := values[name]; !ok || got != value {
			t.Errorf("%s = %q (present %v), want %q", name, got, ok, value)
		}
	}
	for _, name := range []string{CodexHomeEnv.Name(), AgyAmbientCredentialEnvs[0].Name()} {
		if got, ok := values[name]; ok {
			t.Errorf("%s = %q, want it absent", name, got)
		}
	}
}

// A default the input also pins is the pin; the variable appears once.
func TestBuildEnvironmentPinOverridesItsOwnDefault(t *testing.T) {
	values := envValues(BuildEnvironment(EnvInput{}.
		Default(ClaudeTodoToolsEnv, "default").
		Pin(ClaudeTodoToolsEnv, "pinned")))
	if got := values[ClaudeTodoToolsEnv.Name()]; got != "pinned" {
		t.Fatalf("%s = %q, want pinned", ClaudeTodoToolsEnv.Name(), got)
	}
}

// Pin, Default and Clear return a copy: a derived input never writes into the
// input it came from, including a Clears slice with spare capacity.
func TestEnvInputBuildersLeaveTheOriginalAlone(t *testing.T) {
	backing := []ReservedEnv{CodexHomeEnv, ClaudeConfigDirEnv}
	base := EnvInput{
		Pins:     map[ReservedEnv]string{ClaudeBaseURLEnv: "base"},
		Defaults: map[ReservedEnv]string{ClaudeTodoToolsEnv: "base"},
		Clears:   backing[:1],
	}
	derived := base.Pin(ClaudeBaseURLEnv, "derived").
		Default(ClaudeTodoToolsEnv, "derived").
		Clear(ClaudeSecureStorageConfigDirEnv)

	if backing[1] != ClaudeConfigDirEnv {
		t.Fatalf("caller's Clears backing = %v, want its second entry untouched", backing)
	}
	if base.Pins[ClaudeBaseURLEnv] != "base" || base.Defaults[ClaudeTodoToolsEnv] != "base" {
		t.Fatalf("base input changed: pins %v, defaults %v", base.Pins, base.Defaults)
	}
	if derived.Pins[ClaudeBaseURLEnv] != "derived" || derived.Defaults[ClaudeTodoToolsEnv] != "derived" || len(derived.Clears) != 2 {
		t.Fatalf("derived input = %+v", derived)
	}
}

// A pool key must not let two sessions share a process whose environments
// differ, and the same name and value under two kinds builds two different
// environments.
func TestEnvInputFingerprintSeparatesKinds(t *testing.T) {
	inputs := map[string]EnvInput{
		"empty":   {},
		"custom":  {Custom: map[string]string{ClaudeTodoToolsEnv.Name(): "1"}},
		"default": EnvInput{}.Default(ClaudeTodoToolsEnv, "1"),
		"pin":     EnvInput{}.Pin(ClaudeTodoToolsEnv, "1"),
		"clear":   EnvInput{}.Clear(ClaudeTodoToolsEnv),
		"path":    {PathPrepend: "/opt/ao/bin"},
	}
	seen := map[string]string{}
	for label, in := range inputs {
		fp := in.Fingerprint()
		if other, dup := seen[fp]; dup {
			t.Errorf("%s and %s share fingerprint %q", label, other, fp)
		}
		seen[fp] = label
	}
	again := EnvInput{}.Default(ClaudeTodoToolsEnv, "1")
	if again.Fingerprint() != inputs["default"].Fingerprint() {
		t.Error("equal inputs have different fingerprints")
	}
}

// PathPrepend goes in front of whatever PATH the child would inherit.
// Serial: it sets the process environment.
func TestBuildEnvironmentPrependsToTheInheritedPath(t *testing.T) {
	separator := string(os.PathListSeparator)
	unset := func(t *testing.T, name string) {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name    string
		inherit map[string]string
		want    string
	}{
		{name: "no inherited PATH gets one", want: "/cfg/bin"},
		{name: "an inherited PATH keeps its entries behind ours", inherit: map[string]string{"PATH": "/usr/bin" + separator + "/bin"}, want: "/cfg/bin" + separator + "/usr/bin" + separator + "/bin"},
		// Path is another variable on every system a provider runs on.
		{name: "a differently cased Path is left alone", inherit: map[string]string{"Path": "/usr/bin"}, want: "/cfg/bin"},
		{name: "an empty PATH is replaced rather than left with a trailing separator", inherit: map[string]string{"PATH": ""}, want: "/cfg/bin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			unset(t, "PATH")
			unset(t, "Path")
			for name, value := range test.inherit {
				t.Setenv(name, value)
			}
			var paths []string
			for _, entry := range BuildEnvironment(EnvInput{PathPrepend: "/cfg/bin"}) {
				if name, value, _ := strings.Cut(entry, "="); name == "PATH" {
					paths = append(paths, name+"="+value)
				}
			}
			if !slices.Equal(paths, []string{"PATH=" + test.want}) {
				t.Fatalf("PATH entries = %q, want only PATH=%s", paths, test.want)
			}
		})
	}
}

// The environment a spawned child actually receives, read back by env(1) on
// a case-sensitive system: two spellings of one name are two variables, each
// set by its own kind, a clear removes only its exact name, and PATH arrives
// once. Serial: it sets the process environment.
func TestSpawnedChildReceivesEachNameOnce(t *testing.T) {
	separator := string(os.PathListSeparator)
	inheritedPath := "/usr/bin" + separator + "/bin"
	t.Setenv("PATH", inheritedPath)
	t.Setenv(ClaudeConfigDirEnv.Name(), "/inherited/claude")
	t.Setenv("claude_config_dir", "/inherited/lowercase")

	p, err := Spawn(context.Background(), testLifetime, SpawnConfig{
		Binary: "env",
		Env: EnvInput{
			Custom:      map[string]string{"bash_max_timeout_ms": "1000"},
			PathPrepend: "/opt/ao-test/bin",
		}.
			Default(ClaudeBashMaxTimeoutEnv, "600000").
			Pin(AOEnv("AO_case_test"), "lower").
			Pin(AOEnv("AO_CASE_TEST"), "upper").
			Clear(ClaudeConfigDirEnv),
	})
	if err != nil {
		t.Fatalf("spawn env: %v", err)
	}
	t.Cleanup(func() { _ = p.Kill() })

	want := map[string]string{
		"bash_max_timeout_ms":          "1000",
		ClaudeBashMaxTimeoutEnv.Name(): "600000",
		"AO_case_test":                 "lower",
		"AO_CASE_TEST":                 "upper",
		"claude_config_dir":            "/inherited/lowercase",
		"PATH":                         "/opt/ao-test/bin" + separator + inheritedPath,
	}
	absent := ClaudeConfigDirEnv.Name()
	// Only these names are recorded, so a failure never prints the rest of
	// the environment.
	got := map[string][]string{}
	for {
		line, err := p.ReadLine()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read the child's environment: %v", err)
		}
		name, value, _ := strings.Cut(string(line), "=")
		if _, tracked := want[name]; tracked || name == absent {
			got[name] = append(got[name], value)
		}
	}
	for name, value := range want {
		if !slices.Equal(got[name], []string{value}) {
			t.Errorf("child %s = %q, want exactly [%q]", name, got[name], value)
		}
	}
	if values, present := got[absent]; present {
		t.Errorf("child %s = %q, want it cleared", absent, values)
	}
}

// TestProviderEnvironmentAppliesTheAppImageScrub pins the integration with
// internal/appimage at the env entry point, including the one place the
// mount could re-enter after the scrub: BuildEnvironment's additive PATH
// merge, which must read the inherited half back off the SCRUBBED base.
// (The scrub's own semantics are covered in internal/appimage.)
func TestProviderEnvironmentAppliesTheAppImageScrub(t *testing.T) {
	const mount = "/tmp/.mount_agent1A2B3C"
	t.Setenv("APPDIR", mount)
	t.Setenv("APPIMAGE", "/home/dev/Apps/agent-overflow.AppImage")
	t.Setenv("ARGV0", "./agent-overflow.AppImage")
	t.Setenv("OWD", "/home/dev/projects")
	t.Setenv("PATH", mount+"/usr/bin:/usr/bin")

	assertScrubbed := func(t *testing.T, label string, env []string, wantPath string) {
		t.Helper()
		for _, marker := range []string{"APPDIR", "APPIMAGE", "ARGV0", "OWD"} {
			if slices.ContainsFunc(env, func(entry string) bool {
				key, _, ok := strings.Cut(entry, "=")
				return ok && key == marker
			}) {
				t.Errorf("%s retained the %s marker", label, marker)
			}
		}
		if got := envValues(env)["PATH"]; got != wantPath {
			t.Errorf("%s PATH = %q, want %q", label, got, wantPath)
		}
	}

	assertScrubbed(t, "BuildEnvironment(empty)", BuildEnvironment(EnvInput{}), "/usr/bin")
	assertScrubbed(t,
		"BuildEnvironment(PathPrepend)",
		BuildEnvironment(EnvInput{PathPrepend: "/opt/ao/bin"}),
		"/opt/ao/bin"+string(os.PathListSeparator)+"/usr/bin",
	)
}

func TestProviderEventLoggingCapturesInputAndOutput(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "provider-events.ndjson")
	logger, err := logging.NewLogger(logPath, 0)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			t.Errorf("close event logger: %v", err)
		}
	}()

	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary:      "cat",
		EventLogger: logger,
		ThreadID:    "thread-123",
		Provider:    "claude",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer killProcess(t, p)

	if err := p.WriteLine([]byte(`{"hello":"world"}`)); err != nil {
		t.Fatalf("WriteLine: %v", err)
	}
	if _, err := p.ReadLine(); err != nil {
		t.Fatalf("ReadLine: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	lines := splitNonEmptyLines(string(data))
	if len(lines) != 2 {
		t.Fatalf("log lines = %d, want 2", len(lines))
	}

	var first, second logging.ProviderEventEntry
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal first log entry: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("unmarshal second log entry: %v", err)
	}

	if first.Direction != "out" || second.Direction != "in" {
		t.Fatalf("directions = %q then %q, want out then in", first.Direction, second.Direction)
	}
	if first.ThreadID != "thread-123" || second.ThreadID != "thread-123" {
		t.Fatalf("thread IDs = %q and %q, want thread-123", first.ThreadID, second.ThreadID)
	}
	if first.Provider != "claude" || second.Provider != "claude" {
		t.Fatalf("providers = %q and %q, want claude", first.Provider, second.Provider)
	}
}

func TestProviderEventLoggingUsesRedactor(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "provider-events.ndjson")
	logger, err := logging.NewLogger(logPath, 0)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			t.Errorf("close event logger: %v", err)
		}
	}()

	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary:      "cat",
		EventLogger: logger,
		EventLogRedactor: func(_ string, data []byte) []byte {
			return []byte(strings.ReplaceAll(string(data), "secret-token", "[redacted]"))
		},
		ThreadID: "thread-123",
		Provider: "codex",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer killProcess(t, p)

	if err := p.WriteLine([]byte(`{"token":"secret-token"}`)); err != nil {
		t.Fatalf("WriteLine: %v", err)
	}
	if _, err := p.ReadLine(); err != nil {
		t.Fatalf("ReadLine: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(data), "secret-token") {
		t.Fatalf("provider event log contains unredacted secret: %s", data)
	}
	if count := strings.Count(string(data), "[redacted]"); count != 2 {
		t.Fatalf("redacted marker count = %d, want 2 in out/in log entries: %s", count, data)
	}
}

func splitNonEmptyLines(data string) []string {
	raw := strings.Split(data, "\n")
	lines := make([]string, 0, len(raw))
	for _, line := range raw {
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

func TestReadLineReturnsCopy(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "cat"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer killProcess(t, p)

	if err := p.WriteLine([]byte("first")); err != nil {
		t.Fatalf("write: %v", err)
	}

	line1, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	// Save the content before next read.
	saved := string(line1)

	if err := p.WriteLine([]byte("second")); err != nil {
		t.Fatalf("write: %v", err)
	}

	_, err = p.ReadLine()
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	// The first line's data should still be intact (not overwritten by scanner reuse).
	if string(line1) != saved {
		t.Errorf("ReadLine did not return a copy: first line mutated from %q to %q", saved, string(line1))
	}
}

func TestMarshalProcessExitMetaForExitCode(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "false"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	<-p.Done()

	data := MarshalProcessExitMeta(p.Err(), "")
	var meta ProcessExitInfo
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if meta.ExitCode != 1 {
		t.Fatalf("ExitCode = %d, want 1", meta.ExitCode)
	}
	if meta.Reason == "" {
		t.Fatal("Reason should not be empty")
	}
}

func TestMarshalProcessExitMetaForSignal(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "kill -TERM $$"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	<-p.Done()

	data := MarshalProcessExitMeta(p.Err(), "")
	var meta ProcessExitInfo
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if meta.Signal == "" {
		t.Fatal("Signal should not be empty")
	}
	if meta.Reason == "" {
		t.Fatal("Reason should not be empty")
	}
}

func TestMarshalProcessExitMetaForNilError(t *testing.T) {
	data := MarshalProcessExitMeta(nil, "")
	var meta ProcessExitInfo
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if meta.Reason != "provider process exited unexpectedly" {
		t.Fatalf("Reason = %q, want generic fallback", meta.Reason)
	}
}

func TestMarshalProcessExitMetaForNonExitError(t *testing.T) {
	// Simulate a fork/exec error that would leak a filesystem path
	// if passed through verbatim.
	err := fmt.Errorf("fork/exec /home/user/.local/bin/claude: no such file or directory")
	data := MarshalProcessExitMeta(err, "")
	var meta ProcessExitInfo
	if jsonErr := json.Unmarshal(data, &meta); jsonErr != nil {
		t.Fatalf("unmarshal: %v", jsonErr)
	}
	if meta.Reason != "provider failed to start" {
		t.Fatalf("Reason = %q, want generic; raw error must not leak paths", meta.Reason)
	}
	if strings.Contains(string(data), "/home/") {
		t.Fatal("marshaled metadata leaks filesystem path")
	}
}

func TestStderrTailCapturesFinalOutput(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", `echo "error: unknown option '--thinking-display'" >&2; exit 1`},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	<-p.Done()

	// The drain goroutine signals stderrDrained when it reaches EOF.
	select {
	case <-p.stderrDrained:
	case <-time.After(2 * time.Second):
		t.Fatal("stderr drain did not finish")
	}
	tail := p.StderrTail()
	if !strings.Contains(tail, "unknown option '--thinking-display'") {
		t.Fatalf("StderrTail = %q, want captured stderr line", tail)
	}

	data := MarshalProcessExitMeta(p.Err(), tail)
	var meta ProcessExitInfo
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if meta.ExitCode != 1 {
		t.Fatalf("ExitCode = %d, want 1", meta.ExitCode)
	}
	if !strings.Contains(meta.StderrTail, "unknown option") {
		t.Fatalf("StderrTail meta = %q, want sanitized stderr", meta.StderrTail)
	}
}

func TestStderrTailKeepsMostRecentBytes(t *testing.T) {
	tee := &stderrTee{}
	if _, err := tee.Write([]byte(strings.Repeat("x", stderrTailCap))); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := tee.Write([]byte("THE-END")); err != nil {
		t.Fatalf("write: %v", err)
	}
	tail := tee.Tail()
	if len(tail) != stderrTailCap {
		t.Fatalf("tail len = %d, want cap %d", len(tail), stderrTailCap)
	}
	if !strings.HasSuffix(tail, "THE-END") {
		t.Fatalf("tail should keep the most recent bytes, got suffix %q", tail[len(tail)-16:])
	}
}

func TestSanitizeChildStderrBoundsAndFlattens(t *testing.T) {
	short := SanitizeChildStderr("  ENOENT: no such file\n  ")
	if short != "ENOENT: no such file" {
		t.Fatalf("short trim got %q", short)
	}
	multiline := SanitizeChildStderr("line one\nline two\r\nline three")
	if strings.ContainsAny(multiline, "\n\r") {
		t.Fatalf("newlines not collapsed: %q", multiline)
	}
	long := SanitizeChildStderr(strings.Repeat("A", 1024))
	if !strings.HasSuffix(long, "…(truncated)") {
		t.Fatalf("expected truncation marker, got %q (len=%d)", long, len(long))
	}
	// Cap is 256B + the truncation marker.
	if len(long) > 256+len("…(truncated)") {
		t.Fatalf("oversized output: len=%d", len(long))
	}
}

func TestWaitProcessExitErr(t *testing.T) {
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "false"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	// The exit itself is the wait: WaitProcessExitErr's 100 ms window is
	// for callers that cannot block, and is not what this test checks.
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the process did not exit")
	}

	if WaitProcessExitErr(p) == nil {
		t.Fatal("expected non-nil exit error")
	}
}

func TestWaitProcessExitErrDoesNotReadUnpublishedStatus(t *testing.T) {
	// The waiter publishes its write by closing done. Before that close,
	// reading err is unsafe even if the waiter already assigned a value.
	p := &Process{done: make(chan struct{}), err: fmt.Errorf("unpublished exit")}
	if err := WaitProcessExitErr(p); err != nil {
		t.Fatalf("read an exit status before publication: %v", err)
	}
	close(p.done)
	if err := WaitProcessExitErr(p); err != p.err {
		t.Fatalf("published exit status = %v, want %v", err, p.err)
	}
}

// TestIsClosedPipeErr feeds the predicate errors produced by the real
// syscalls rather than hand-written sentences: the point of matching on
// identity is that the classification survives any rewording, and a test
// built from strings could not tell the two apart.
func TestIsClosedPipeErr(t *testing.T) {
	// The reachable case: ReadLine's own shape, a read on a closed *os.File.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			t.Errorf("close pipe writer: %v", err)
		}
	}()
	if err := r.Close(); err != nil {
		t.Fatalf("close pipe reader: %v", err)
	}
	if _, readErr := r.Read(make([]byte, 8)); !isClosedPipeErr(readErr) {
		t.Fatalf("read on closed pipe: isClosedPipeErr(%v) = false, want true", readErr)
	}

	// A real EPIPE, wrapped in *fs.PathError exactly as the write side
	// produces it.
	epipeR, epipeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer func() {
		if err := epipeW.Close(); err != nil {
			t.Errorf("close broken pipe writer: %v", err)
		}
	}()
	if err := epipeR.Close(); err != nil {
		t.Fatalf("close broken pipe reader: %v", err)
	}
	if _, writeErr := epipeW.Write([]byte("x")); !isClosedPipeErr(writeErr) {
		t.Fatalf("write to broken pipe: isClosedPipeErr(%v) = false, want true", writeErr)
	}

	if !isClosedPipeErr(fmt.Errorf("read stdout: %w", io.ErrClosedPipe)) {
		t.Fatal("expected a wrapped io.ErrClosedPipe to match")
	}

	// Text that merely CONTAINS the old matcher's words is not a closed
	// pipe — this is the class of false positive identity matching removes.
	if isClosedPipeErr(errors.New("provider said: broken pipe detected upstream")) {
		t.Fatal("unstructured text naming a broken pipe must not match")
	}
	if isClosedPipeErr(errors.New("permission denied")) {
		t.Fatal("unexpected closed-pipe match")
	}
}

func TestCloseEscalatesToSignal(t *testing.T) {
	shortenGraces(t, 100*time.Millisecond, 2*time.Second)
	ctx := context.Background()
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "sleep", Args: []string{"60"}})
	if err != nil {
		t.Fatalf("spawn sleep: %v", err)
	}

	err = p.Close()
	if err != nil {
		t.Fatalf("Close returned %v, want nil (signal-terminated subprocess is still a successful close)", err)
	}

	select {
	case <-p.Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Done channel should be closed after Close")
	}

	// Diagnostic exit details (signal name, exit code) must remain
	// accessible on Err() — Close swallows the exit for return-value
	// semantics, not for diagnostics. The child honours SIGTERM, so Close
	// must not have needed SIGKILL.
	if got := exitSignal(t, p.Err()); got != syscall.SIGTERM {
		t.Fatalf("exit signal = %v, want SIGTERM before any SIGKILL", got)
	}
}

// A child that ignores SIGTERM is killed once killGrace passes after it.
func TestCloseEscalatesToKillWhenTermIsIgnored(t *testing.T) {
	shortenGraces(t, 100*time.Millisecond, 200*time.Millisecond)
	p, err := Spawn(context.Background(), testLifetime, SpawnConfig{Binary: writeSignalIgnoringScript(t)})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer killProcess(t, p)
	waitForScriptReady(t, p)

	start := time.Now()
	if err := p.Close(); err != nil {
		t.Fatalf("Close returned %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed < shutdownGrace+killGrace {
		t.Fatalf("Close returned after %v, want both graces served before SIGKILL", elapsed)
	}
	if got := exitSignal(t, p.Err()); got != syscall.SIGKILL {
		t.Fatalf("exit signal = %v, want SIGKILL", got)
	}
}

// shortenGraces lowers the Close and GracefulCancel escalation graces for one
// test. Tests in this package do not run in parallel, so the swap is safe.
func shortenGraces(t *testing.T, shutdown, kill time.Duration) {
	t.Helper()
	prevShutdown, prevKill := shutdownGrace, killGrace
	shutdownGrace, killGrace = shutdown, kill
	t.Cleanup(func() { shutdownGrace, killGrace = prevShutdown, prevKill })
}

// exitSignal returns the signal that terminated a child, failing the test when
// err is not a signal exit.
func exitSignal(t *testing.T, err error) syscall.Signal {
	t.Helper()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Err() = %v, want a signal-terminated exit", err)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		t.Fatalf("Err() = %v, want a signal-terminated exit", err)
	}
	return status.Signal()
}

// TestCloseSwallowsExitCodeOnIntentionalShutdown is the regression for
// the interrupt-then-revert "Revert failed: Exit status 1" bug. When
// callers (revert, thread delete, shutdown) intentionally tear down a
// session whose subprocess exited non-zero, Close must treat "process
// is gone" as success. The exit details stay on Err() for the
// read-loop's unexpected-exit banner path, which gates on
// `!closing.Load()` so it doesn't fire for intentional teardown.
func TestCloseSwallowsExitCodeOnIntentionalShutdown(t *testing.T) {
	var logs bytes.Buffer
	prior := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prior)

	ctx := context.Background()
	// `false` exits with code 1 immediately. By the time Close runs
	// the Wait goroutine has already captured the *exec.ExitError into
	// p.err and closed p.done.
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: "false", Provider: "claude", ThreadID: "closing-thread"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	// Ensure the Wait goroutine has run so Close hits the first
	// `case <-p.done` arm with a non-nil p.err.
	<-p.Done()

	if err := p.Close(); err != nil {
		t.Fatalf("Close returned %v, want nil (subprocess exit is the close goal, not a failure)", err)
	}

	for _, want := range []string{`provider="claude"`, `thread="closing-thread"`, fmt.Sprintf("pid=%d", p.PID()), "intentional close"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing %q in close diagnostic: %s", want, logs.String())
		}
	}

	// The exit error must remain available for callers that want it
	// (session-died banner, exit-meta marshaller).
	if p.Err() == nil {
		t.Fatal("Err() should still surface the non-zero exit for diagnostics")
	}
}

// TestReadLineOversizedKillsProcess exercises Bug B1: a line larger than the
// configured cap used to leave readLoop exiting while the subprocess kept
// running. With the fix in place the process must terminate (reaping its
// file descriptors) and the returned error must be recognisable as an
// oversized-line failure.
func TestReadLineOversizedKillsProcess(t *testing.T) {
	ctx := context.Background()
	// Emit more than the cap without a newline, then sleep so the subprocess
	// stays alive until the reader kills it. The excess spans several reader
	// buffers: the cap is checked as each full buffer arrives, so a short tail
	// past the cap would wait for EOF, which the sleep withholds.
	script := fmt.Sprintf(
		`perl -e 'print "x" x %d'; sleep 60`,
		maxLineSize+256*1024,
	)
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", script},
	})
	if err != nil {
		t.Fatalf("spawn oversize emitter: %v", err)
	}

	t.Cleanup(func() { _ = p.Kill() })

	_, err = p.ReadLine()
	if err == nil {
		t.Fatal("expected error on oversized line, got nil")
	}
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("expected ErrLineTooLong, got %v", err)
	}

	// After an oversized line, the process must have been terminated by
	// ReadLine so no orphan remains. Done() will close only after Wait()
	// completes; we give it a short window to finish SIGKILL.
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("process not reaped after oversized line; readLoop orphaned it")
	}
}

// TestReadLineJustUnderCapSucceeds exercises a line sized just below the cap
// to prove the boundary check does not fire one byte early. The child emits
// one long stdout line and then stays alive, which avoids the bidirectional
// pipe deadlock a cat/stdin fixture can hit before the test starts reading.
func TestReadLineJustUnderCapSucceeds(t *testing.T) {
	ctx := context.Background()
	// 128 KiB is safely under the cap (32 MiB) yet large enough to span many
	// bufio refills so a bogus size counter would trip.
	payloadLen := 128 * 1024
	script := fmt.Sprintf(`perl -e 'print "x" x %d; print "\n"'; sleep 60`, payloadLen)
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", script},
	})
	if err != nil {
		t.Fatalf("spawn under-cap emitter: %v", err)
	}
	defer killProcess(t, p)

	line, err := p.ReadLine()
	if err != nil {
		t.Fatalf("read line: %v", err)
	}
	if len(line) != payloadLen {
		t.Fatalf("line len = %d, want %d", len(line), payloadLen)
	}
}

// TestReadLineManyUnderCap proves the new reader handles an arbitrary number
// of normal-sized lines without accumulating state or tripping the cap.
func TestReadLineManyUnderCap(t *testing.T) {
	ctx := context.Background()
	// Emit 50 lines, each a few hundred bytes. None individually exceeds
	// the cap; the regression would be a new path that counts bytes across
	// lines or forgets to reset per-line buffers.
	script := `for i in $(seq 1 50); do perl -e 'print "y" x 500'; echo; done`
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", script},
	})
	if err != nil {
		t.Fatalf("spawn many-lines emitter: %v", err)
	}
	defer killProcess(t, p)

	for i := 0; i < 50; i++ {
		line, err := p.ReadLine()
		if err != nil {
			t.Fatalf("read line %d: %v", i, err)
		}
		if len(line) != 500 {
			t.Fatalf("line %d len = %d, want 500", i, len(line))
		}
	}
}

// boundedLineReader builds a Process whose stdout reader wraps the given
// input with the same 64 KiB buffer Spawn configures. It exercises
// readBoundedLine directly — no subprocess — so the byte-level contract
// edges (cap boundary, EOF-with-partial-line, multi-chunk lines) are cheap
// to pin.
func boundedLineReader(input string) *Process {
	return &Process{stdout: bufio.NewReaderSize(strings.NewReader(input), 64*1024)}
}

// TestReadBoundedLineSingleRead pins the cap boundary on both the newline and
// the EOF branch: content of exactly maxLineSize bytes succeeds, one byte more
// trips ErrLineTooLong whether or not the line is terminated (an oversized
// unterminated final line must error, not be returned as content).
func TestReadBoundedLineSingleRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		wantLen int
		wantErr error
	}{
		{"exact cap succeeds", strings.Repeat("a", maxLineSize) + "\n", maxLineSize, nil},
		{"one over cap fails", strings.Repeat("a", maxLineSize+1) + "\n", 0, ErrLineTooLong},
		{"unterminated over cap fails", strings.Repeat("a", maxLineSize+1), 0, ErrLineTooLong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, err := boundedLineReader(tc.input).readBoundedLine()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(line) != tc.wantLen {
				t.Fatalf("line len = %d, want %d", len(line), tc.wantLen)
			}
		})
	}
}

// TestReadBoundedLineEOFPartialLine pins the EOF-with-partial-line contract:
// a final line without a trailing newline is returned intact, and the NEXT
// call reports io.EOF.
func TestReadBoundedLineEOFPartialLine(t *testing.T) {
	p := boundedLineReader("complete\npartial")

	line, err := p.readBoundedLine()
	if err != nil {
		t.Fatalf("first line: %v", err)
	}
	if string(line) != "complete" {
		t.Fatalf("first line = %q, want %q", line, "complete")
	}

	line, err = p.readBoundedLine()
	if err != nil {
		t.Fatalf("partial final line: %v", err)
	}
	if string(line) != "partial" {
		t.Fatalf("partial line = %q, want %q", line, "partial")
	}

	if _, err := p.readBoundedLine(); err != io.EOF {
		t.Fatalf("after partial line: err = %v, want io.EOF", err)
	}
}

// TestReadBoundedLineEOFOnly proves a reader with no pending bytes returns
// io.EOF and no line.
func TestReadBoundedLineEOFOnly(t *testing.T) {
	p := boundedLineReader("")
	if _, err := p.readBoundedLine(); err != io.EOF {
		t.Fatalf("empty input: err = %v, want io.EOF", err)
	}
}

// TestReadBoundedLineSpansManyChunks pins byte-identity for a line that
// spans several ReadSlice chunks (ErrBufferFull iterations): the assembled
// line must match the input exactly, and the following line must still
// parse.
func TestReadBoundedLineSpansManyChunks(t *testing.T) {
	// ~300 KiB spans five 64 KiB bufio chunks. Vary the content so a chunk
	// stitched in the wrong order or with an off-by-one would not compare
	// equal.
	var b strings.Builder
	for i := 0; b.Len() < 300*1024; i++ {
		fmt.Fprintf(&b, "%d:", i)
	}
	long := b.String()
	p := boundedLineReader(long + "\nnext\n")

	line, err := p.readBoundedLine()
	if err != nil {
		t.Fatalf("long line: %v", err)
	}
	if string(line) != long {
		t.Fatalf("long line mismatch: len %d vs %d", len(line), len(long))
	}

	next, err := p.readBoundedLine()
	if err != nil {
		t.Fatalf("next line: %v", err)
	}
	if string(next) != "next" {
		t.Fatalf("next line = %q, want %q", next, "next")
	}
}

// writeSignalTrapScript writes a shell script that records the signal it was
// asked to stop with. It stands in for a provider CLI holding a credential it
// has not written yet: SIGTERM leaves the marker, SIGKILL cannot.
func writeSignalTrapScript(t *testing.T, marker string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trap.sh")
	script := "#!/bin/sh\n" +
		"trap 'printf term > \"" + marker + "\"; exit 0' TERM\n" +
		"echo ready\n" +
		fmt.Sprintf("while kill -0 %d 2>/dev/null; do sleep 0.05; done\n", os.Getpid())
	return mockexec.Write(t, path, script)
}

// writeSignalIgnoringScript writes the same loop with SIGTERM ignored
// outright: a provider CLI that is wedged rather than merely busy. It writes
// no marker under any signal, which is the property the escalation test
// asserts — a future edit that gave this script a handler would silently turn
// that test into another graceful-exit test.
func writeSignalIgnoringScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ignore-term.sh")
	script := "#!/bin/sh\n" +
		"trap '' TERM\n" +
		"echo ready\n" +
		fmt.Sprintf("while kill -0 %d 2>/dev/null; do sleep 0.05; done\n", os.Getpid())
	return mockexec.Write(t, path, script)
}

// A probe runs under a deadline while the CLI may be mid credential write, so
// context cancellation must arrive as SIGTERM the child can act on. exec's
// default cancel is an instant SIGKILL, which is what could end an account's
// refresh chain between the token endpoint answering and the write to disk.
func TestGracefulCancelSignalsTermBeforeKilling(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "signal")
	binary := writeSignalTrapScript(t, marker)

	ctx, cancel := context.WithCancel(context.Background())
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: binary, GracefulCancel: true})
	if err != nil {
		cancel()
		t.Fatalf("spawn: %v", err)
	}
	defer killProcess(t, p)
	waitForScriptReady(t, p)

	cancel()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("process did not exit after context cancellation")
	}

	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("the child was killed without a chance to handle SIGTERM: %v", err)
	}
	if string(got) != "term" {
		t.Fatalf("signal marker = %q, want term", got)
	}
	// The child exits 0, but the cancellation is still the reason it stopped —
	// exec keeps that accounting because the Cancel hook returns nil rather
	// than an error. Callers distinguish "the deadline ended this probe" from
	// "the CLI answered and exited" through Err(), so a clean exit code must
	// not read as a clean run.
	if !errors.Is(p.Err(), context.Canceled) {
		t.Fatalf("Err() = %v, want the context cancellation reported", p.Err())
	}
}

// A child that ignores SIGTERM must not be able to outlive its context: the
// grace is a courtesy for a CLI mid credential write, not permission to stay.
// Without the WaitDelay escalation a wedged provider would hold its process
// group — and whatever it was writing — for as long as it liked, and the
// probe's deadline would guarantee nothing.
func TestGracefulCancelEscalatesToKillWhenTermIsIgnored(t *testing.T) {
	shortenGraces(t, shutdownGrace, 300*time.Millisecond)
	marker := filepath.Join(t.TempDir(), "signal")
	binary := writeSignalIgnoringScript(t)

	ctx, cancel := context.WithCancel(context.Background())
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: binary, GracefulCancel: true})
	if err != nil {
		cancel()
		t.Fatalf("spawn: %v", err)
	}
	defer killProcess(t, p)
	waitForScriptReady(t, p)

	cancel()
	start := time.Now()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a child ignoring SIGTERM was never escalated to SIGKILL")
	}
	// The lower bound is loose on purpose: what matters is that the child was
	// given its grace rather than killed outright, not the exact killGrace.
	if elapsed := time.Since(start); elapsed < killGrace/2 {
		t.Fatalf("exited %v after cancel, want the SIGTERM grace served first", elapsed)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a graceful-exit marker appeared for a child that ignores SIGTERM: %v", err)
	}
}

// The opt-in is real: without it the default instant SIGKILL still applies,
// which is what session teardown wants.
func TestSpawnWithoutGracefulCancelKillsImmediately(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "signal")
	binary := writeSignalTrapScript(t, marker)

	ctx, cancel := context.WithCancel(context.Background())
	p, err := Spawn(ctx, testLifetime, SpawnConfig{Binary: binary})
	if err != nil {
		cancel()
		t.Fatalf("spawn: %v", err)
	}
	defer killProcess(t, p)
	waitForScriptReady(t, p)

	cancel()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("process did not exit after context cancellation")
	}

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SIGTERM handler ran without GracefulCancel: %v", err)
	}
}

// waitForScriptReady blocks until the trap script has installed its handler,
// so a cancellation cannot race the trap being registered.
func waitForScriptReady(t *testing.T, p *Process) {
	t.Helper()
	ready := make(chan error, 1)
	go func() {
		_, err := p.ReadLine()
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Errorf("read from trap script: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("trap script never reported ready")
	}
}

func awaitWriteSemHeld(t *testing.T, p *Process) {
	t.Helper()
	waitfor.Within(t, 2*time.Second, "writer to acquire writeSem", func() bool {
		select {
		case p.writeSem <- struct{}{}:
			<-p.writeSem
			runtime.Gosched()
			return false
		default:
			return true
		}
	})
	// The writer holds writeSem but may not yet be blocked on the pipe
	// write. No production-observable signal exists for that transition.
	time.Sleep(10 * time.Millisecond)
}

func TestWriteLineCtxUnblocksOnCancelAndTaintsStdin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Child never reads stdin; a 512 KiB write fills the kernel pipe buffer and blocks.
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "printf 'ready\\n'; sleep 60"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer func() { _ = p.Kill() }()

	waitForScriptReady(t, p)

	writeCtx, cancelWrite := context.WithCancel(context.Background())
	writeErrCh := make(chan error, 1)
	go func() {
		writeErrCh <- p.WriteLineCtx(writeCtx, bytes.Repeat([]byte("a"), 512*1024))
	}()

	// Verify WriteLineCtx is actually blocked on the full pipe before cancelling.
	select {
	case err := <-writeErrCh:
		t.Fatalf("WriteLineCtx returned before cancel: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	cancelWrite()
	select {
	case err := <-writeErrCh:
		if !errors.Is(err, ErrStdinWriteAborted) || !errors.Is(err, context.Canceled) {
			t.Fatalf("WriteLineCtx error = %v, want ErrStdinWriteAborted + context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteLineCtx did not unblock after context cancellation")
	}

	// Subsequent writes must immediately fail with ErrStdinWriteAborted instead
	// of corrupting the partial frame or re-blocking on the wedged pipe.
	if err := p.WriteLine([]byte("after-abort")); !errors.Is(err, ErrStdinWriteAborted) {
		t.Fatalf("subsequent WriteLine = %v, want ErrStdinWriteAborted", err)
	}
}

// TestWriteLineCtxZeroByteCancelDoesNotTaintStdin verifies that when a pipe is
// temporarily full so a WriteLineCtx is cancelled with n==0 bytes written,
// stdin framing stays intact (no ErrStdinWriteAborted, stdinTainted remains
// false) and subsequent writes succeed cleanly once the child resumes reading.
func TestWriteLineCtxZeroByteCancelDoesNotTaintStdin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Child waits for a trigger file before draining stdin and echoing lines.
	trigger := filepath.Join(t.TempDir(), "resume")
	script := fmt.Sprintf(`printf 'ready\n'
while [ ! -f "$1" ]; do kill -0 %d 2>/dev/null || exit 1; sleep 0.02; done
exec cat`, os.Getpid())
	p, err := Spawn(ctx, testLifetime, SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", script, "sh", trigger},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer func() { _ = p.Kill() }()

	waitForScriptReady(t, p)

	// Fill the kernel pipe buffer with complete 4 KiB frames until a 4 KiB
	// write blocks with zero bytes written (pipe buffer completely full).
	chunk := bytes.Repeat([]byte("b"), 4095) // 4096 bytes with '\n'
	filledCount := 0
	for i := 0; i < 256; i++ {
		fillCtx, fillCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		err := p.WriteLineCtx(fillCtx, chunk)
		fillCancel()
		if err == nil {
			filledCount++
			continue
		}
		if errors.Is(err, ErrStdinWriteAborted) {
			t.Fatalf("zero-byte backpressure write #%d tainted stdin: %v", i, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected fill error at #%d: %v", i, err)
		}
		break
	}
	if filledCount == 0 {
		t.Fatal("failed to write any frame before pipe filled")
	}

	// Now explicitly cancel a WriteLineCtx while the pipe is full (n==0).
	writeCtx, cancelWrite := context.WithCancel(context.Background())
	writeErrCh := make(chan error, 1)
	go func() {
		writeErrCh <- p.WriteLineCtx(writeCtx, []byte("cancelled-zero-byte"))
	}()
	// Wait for the writer goroutine to acquire writeSem and block on the
	// pipe write. When we cannot acquire writeSem ourselves, the writer
	// holds it and is blocked on the full pipe.
	awaitWriteSemHeld(t, p)
	cancelWrite()
	select {
	case err := <-writeErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("zero-byte cancelled WriteLineCtx = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrStdinWriteAborted) {
			t.Fatalf("zero-byte cancelled WriteLineCtx unexpectedly tainted stdin: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("zero-byte WriteLineCtx did not unblock on cancel")
	}

	// Resume the child reader; drain the buffered frames and verify a fresh
	// WriteLine succeeds cleanly on the untainted pipe.
	if err := os.WriteFile(trigger, []byte("go"), 0o600); err != nil {
		t.Fatalf("write trigger: %v", err)
	}
	for i := 0; i < filledCount; i++ {
		if _, err := p.ReadLine(); err != nil {
			t.Fatalf("drain buffered frame %d: %v", i, err)
		}
	}
	if err := p.WriteLine([]byte("after-resume")); err != nil {
		t.Fatalf("WriteLine after zero-byte cancel and resume failed: %v", err)
	}
	got, err := p.ReadLine()
	if err != nil || string(got) != "after-resume" {
		t.Fatalf("ReadLine after resume = (%q, %v), want (after-resume, nil)", got, err)
	}
}

// Every name of every withheld family, and a name under each family prefix,
// is kept from the child whether inherited, defaulted or set in the custom
// environment; a pin still applies. A name a family keeps passes, and so
// does every name of an input that withholds nothing.
func TestAWithholdingKeepsEveryFamilyNameFromTheChild(t *testing.T) {
	var withheld, kept []string
	for index, family := range ClaudeOtherLogins.table.families {
		withheld = append(withheld, family.names...)
		for _, prefix := range family.prefixes {
			withheld = append(withheld, prefix+"AO_TEST_SAMPLE")
		}
		kept = append(kept, family.keepNames...)
		for _, prefix := range family.keepPrefixes {
			kept = append(kept, prefix+"AO_TEST_SAMPLE")
		}
		if len(family.names)+len(family.prefixes) == 0 {
			t.Errorf("family %d withholds nothing", index)
		}
	}
	for _, name := range append(slices.Clone(withheld), kept...) {
		t.Setenv(name, "inherited")
	}
	custom := make(map[string]string, len(withheld)+len(kept))
	for _, name := range append(slices.Clone(withheld), kept...) {
		custom[name] = "user"
	}
	in := EnvInput{
		Custom:   custom,
		Defaults: map[ReservedEnv]string{ClaudeBaseURLEnv: "default"},
	}

	values := envValues(BuildEnvironment(in.Withhold(ClaudeOtherLogins)))
	for _, name := range withheld {
		if got, ok := values[name]; ok {
			t.Errorf("%s = %q, want it withheld", name, got)
		}
	}
	if got, ok := values[ClaudeBaseURLEnv.Name()]; ok {
		t.Errorf("a withheld default reached the child as %q", got)
	}
	for _, name := range kept {
		if got := values[name]; got != "user" {
			t.Errorf("%s = %q, want the kept custom value", name, got)
		}
	}
	pinned := envValues(BuildEnvironment(in.Withhold(ClaudeOtherLogins).Pin(ClaudeBaseURLEnv, "pinned")))
	if got := pinned[ClaudeBaseURLEnv.Name()]; got != "pinned" {
		t.Errorf("a pin of a withheld name = %q, want the pin", got)
	}

	everything := envValues(BuildEnvironment(in))
	for _, name := range append(slices.Clone(withheld), kept...) {
		if _, ok := everything[name]; !ok {
			t.Errorf("%s is missing from an input that withholds nothing", name)
		}
	}
	if in.Fingerprint() == in.Withhold(ClaudeOtherLogins).Fingerprint() {
		t.Error("withholding leaves the fingerprint unchanged")
	}
	if in.Fingerprint() != in.Withhold(EnvWithholding{}).Fingerprint() {
		t.Error("the zero withholding changes the fingerprint")
	}
}
