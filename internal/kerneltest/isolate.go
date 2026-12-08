package kerneltest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/codexmodels"
	"agent-overflow/internal/ownedtemp"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/providerupdate"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/textgen"
)

// SentinelName is the file the poisoned provider binary appends every spawn
// attempt to. Exported so a fixture that needs to inspect the record (rather
// than only fail on it) does not have to hardcode the name.
const SentinelName = "real-provider-spawn-attempted"

// Isolation is what IsolateSpawns installed: the empty HOME every provider
// lookup now resolves against, and the poison script both provider binary
// settings must point at.
type Isolation struct {
	// Home is the temp directory HOME and USERPROFILE point at: empty and
	// owned by this test under IsolateSpawns, shared by the whole process
	// under IsolateProcessSpawns.
	Home string
	// PoisonedBinary is the script to install as claudeBinaryPath and
	// codexBinaryPath. Spawning it records the argv and exits 127; the
	// registered tripwire then fails the test.
	PoisonedBinary string
	// Sentinel is the file PoisonedBinary appends spawn attempts to.
	Sentinel string
}

// IsolateSpawns makes it structurally impossible for a test to reach a real
// provider binary or the developer's real provider homes. Mocking is NOT
// opt-in: before this guard existed, any code path that started a session
// without an explicit mock (the workflow wake delivery was the live example)
// silently resolved `claude` from PATH and ran a real, billed API turn against
// the developer's real `~/.claude` credentials — then test teardown killed it,
// sometimes mid token-refresh, which consumes the single-use refresh token
// without persisting the rotation and destroys the login hours later (incident
// 2026-08-03; 143 leaked sessions since Jul 25).
//
// Two layers, so a miss in one is caught by the other:
//
//  1. Both provider binary settings point at a poison script that records the
//     spawn and exits. The test then FAILS from cleanup with instructions —
//     a test that needs a live session must install a mock
//     (testutil.WriteMockClaudeScript / WriteMockCodexSession) over the poison.
//  2. HOME/USERPROFILE point at an empty temp dir and the provider-home
//     override variables (CLAUDE_CONFIG_DIR, CLAUDE_SECURESTORAGE_CONFIG_DIR,
//     CODEX_HOME) are unset, so anything that still reaches a real binary (or
//     reads a provider home directly) finds no credentials and no session
//     history — even under a developer shell that exports an override.
//
// Installing the returned PoisonedBinary into whatever settings/config the
// fixture's subject resolves its binaries from is the caller's job — that is
// the only part of the guard this package cannot do for you. Stubbing the
// side-effect spawn paths (DisabledCodexModelCatalog,
// StubTextGenerationExecutor) is likewise caller-side, because the seams live
// on the subject.
func IsolateSpawns(t testing.TB) Isolation {
	t.Helper()

	home := DetachHome(t)
	poison, sentinel := PoisonProviderBinary(t)
	return Isolation{Home: home, PoisonedBinary: poison, Sentinel: sentinel}
}

// DetachHome points HOME and USERPROFILE at an empty temp dir for the rest of
// the test, so anything reading a provider home directly (credentials, session
// history, ~/.claude.json) finds nothing rather than the developer's real one.
// Returns the directory.
//
// The provider-home OVERRIDE variables are unset outright, not pointed at the
// temp dir: they repoint a provider home AWAY from $HOME (see
// settings/providerenv.go), so a developer shell that exports
// CLAUDE_CONFIG_DIR would hand every spawned child the real credentials no
// matter where HOME points. On macOS, Claude >= 2.1.220 keys its Keychain
// service off the variable's PRESENCE, so even an empty value is not
// equivalent to absence. t.Setenv first so the original value is restored
// after the test.
//
// XDG_*/APPDATA are detached to the temp dir for the same reason at one
// remove: os.UserConfigDir honors them, so a fixture exercising the real boot
// path would otherwise read and write the developer's live agent-overflow
// settings and database.
//
// The go command's module and build caches stay where they were
// (goCacheVars), so a test that runs go does not download modules into the
// detached home.
//
// t.Setenv rules out t.Parallel. A package whose TestMain calls
// DetachProcessHome needs this only in a test that must give its code its
// own HOME.
func DetachHome(t testing.TB) string {
	t.Helper()

	home := t.TempDir()
	if err := detachEnv(home, func(key, value string) error {
		t.Setenv(key, value)
		return nil
	}); err != nil {
		t.Fatalf("detach test home: %v", err)
	}
	return home
}

// homeVars are pointed at the detached home; providerHomeOverrideVars are
// removed. DetachHome documents why each is in its list.
var (
	homeVars = []string{
		"HOME", "USERPROFILE",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "APPDATA", "LOCALAPPDATA",
	}
	providerHomeOverrideVars = []string{
		"CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR", "CODEX_HOME",
		"GEMINI_HOME", "AGY_APP_DATA_DIR",
	}
	providerIsolationEnv = map[string]string{
		"AGY_ACP_FORCE_FILE_STORAGE":  "1",
		"AGY_CLI_DISABLE_AUTO_UPDATE": "1",
	}
)

// goCacheVars are the go command's directories that default to places
// under HOME or the user cache directory. detachEnv pins each one the
// environment does not set to what it resolved to before the first detach:
// in the detached home the go command would download a fresh module cache,
// whose read-only directories outlive a plain os.RemoveAll, and rebuild
// every package.
var goCacheVars = []string{"GOPATH", "GOMODCACHE", "GOCACHE"}

// goCaches resolves goCacheVars once per process, through the go command
// so that the developer's Go environment file counts. Without a go command
// on PATH nothing a test runs can use them, and there is nothing to pin.
var goCaches = sync.OnceValues(func() (map[string]string, error) {
	goCmd, err := exec.LookPath("go")
	if err != nil {
		return nil, nil
	}
	out, err := exec.Command(goCmd, append([]string{"env", "-json"}, goCacheVars...)...).Output()
	if exitErr := (*exec.ExitError)(nil); errors.As(err, &exitErr) {
		return nil, fmt.Errorf("resolve the Go caches: %w: %s", err, bytes.TrimSpace(exitErr.Stderr))
	}
	if err != nil {
		return nil, fmt.Errorf("resolve the Go caches: %w", err)
	}
	var caches map[string]string
	if err := json.Unmarshal(out, &caches); err != nil {
		return nil, fmt.Errorf("resolve the Go caches: %w", err)
	}
	return caches, nil
})

// detachEnv applies the DetachHome environment through setenv. Each override
// variable is set before it is unset so a t.Setenv registers its restore.
func detachEnv(home string, setenv func(key, value string) error) error {
	caches, err := goCaches()
	if err != nil {
		return err
	}
	// The module cache of a GOPATH the environment sets is under it.
	explicitGOPATH := os.Getenv("GOPATH") != ""
	for _, key := range goCacheVars {
		if os.Getenv(key) != "" || key == "GOMODCACHE" && explicitGOPATH {
			continue
		}
		if value := caches[key]; value != "" {
			if err := setenv(key, value); err != nil {
				return err
			}
		}
	}
	for _, key := range homeVars {
		if err := setenv(key, home); err != nil {
			return err
		}
	}
	for _, key := range providerHomeOverrideVars {
		if err := setenv(key, ""); err != nil {
			return err
		}
		if err := os.Unsetenv(key); err != nil {
			return fmt.Errorf("unset %s: %w", key, err)
		}
	}
	for key, val := range providerIsolationEnv {
		if err := setenv(key, val); err != nil {
			return err
		}
	}
	return nil
}

// processHome is the home DetachProcessHome installed, or empty when this
// test binary never called it. Written in TestMain before any test runs and
// only read afterwards.
var processHome string

// DetachProcessHome applies the DetachHome environment to the whole test
// process with os.Setenv, pointing it at a new temp dir, so nothing in the
// binary can reach the developer's provider homes or live settings. TestMain
// calls it before m.Run and calls the returned remove after; tests may then
// use IsolateProcessSpawns, which leaves the environment alone and so allows
// t.Parallel.
//
// The home is shared by every test in the process. A test that writes
// provider state passes its own directory through the subject's home seam,
// or calls DetachHome and stays serial.
func DetachProcessHome() (remove func() error, err error) {
	if processHome != "" {
		return nil, errors.New("kerneltest: DetachProcessHome called twice")
	}
	sweepProcessHomes()
	owned, release, err := ownedtemp.Make("", processHomePrefix)
	if err != nil {
		return nil, fmt.Errorf("create detached test home: %w", err)
	}
	// The home itself starts empty; the owned directory holds its lock.
	home := filepath.Join(owned, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return nil, errors.Join(fmt.Errorf("create detached test home: %w", err), release())
	}
	if err := detachEnv(home, os.Setenv); err != nil {
		return nil, errors.Join(fmt.Errorf("detach test home: %w", err), release())
	}
	processHome = home
	return func() error {
		err := release()
		sweepProcessHomes()
		return err
	}, nil
}

// processHomePrefix names the detached homes, one per test process.
const processHomePrefix = "agent-overflow-test-home-"

// sweepProcessHomes removes the detached homes of test processes that exited
// without removing theirs: killed, timed out, or a helper process that ended
// in os.Exit. A failure leaves a directory, not a wrong result.
func sweepProcessHomes() {
	if err := ownedtemp.Sweep("", processHomePrefix); err != nil {
		fmt.Fprintln(os.Stderr, "kerneltest: remove the homes of exited test processes:", err)
	}
}

// IsolateProcessSpawns is IsolateSpawns for a test binary whose TestMain
// called DetachProcessHome. It poisons the provider binaries and returns the
// shared process home without touching the environment, so the calling test
// may run in parallel. It fails the test when the process home is not
// detached or a provider-home override variable is present.
func IsolateProcessSpawns(t testing.TB) Isolation {
	t.Helper()

	if processHome == "" {
		t.Fatal("kerneltest.IsolateProcessSpawns requires TestMain to call kerneltest.DetachProcessHome; " +
			"use IsolateSpawns in a package that does not")
	}
	for _, key := range providerHomeOverrideVars {
		if value, present := os.LookupEnv(key); present {
			t.Fatalf("%s=%q is set in a test process whose home is detached; it would repoint a provider home", key, value)
		}
	}
	poison, sentinel := PoisonProviderBinary(t)
	return Isolation{Home: processHome, PoisonedBinary: poison, Sentinel: sentinel}
}

// PoisonProviderBinary writes an executable script that records its argv and
// exits 127, and registers the tripwire that fails the test if anything ever
// spawned it. Returns the script path and the sentinel file it records to.
//
// The tripwire is registered here, before the caller registers its own session
// teardown, so (LIFO) it runs after every session is closed and no spawn is
// still in flight.
func PoisonProviderBinary(t testing.TB) (poison, sentinel string) {
	t.Helper()

	dir := t.TempDir()
	sentinel = filepath.Join(dir, SentinelName)
	poison = filepath.Join(dir, "poisoned-provider-binary")
	script := "#!/bin/sh\n" +
		"echo \"argv: $0 $*\" >> '" + sentinel + "'\n" +
		"echo 'agent-overflow tests: refused to spawn a provider binary without a mock' >&2\n" +
		"exit 127\n"
	mockexec.WriteFile(t, poison, []byte(script), 0o755)

	t.Cleanup(func() {
		invocations, err := os.ReadFile(sentinel)
		if err != nil {
			return
		}
		t.Errorf(
			"test spawned a provider binary without a mock; install one over the poisoned default "+
				"(testutil.WriteMockClaudeScript / WriteMockCodexSession via settings claudeBinaryPath/codexBinaryPath) "+
				"— tests must never resolve real provider CLIs (see internal/AGENTS.md 'Testing bar')\nspawns:\n%s",
			invocations,
		)
	})
	return poison, sentinel
}

// ProviderBinarySettings is the settings patch that points all provider
// binaries at the poison script. One helper so no fixture can poison one
// provider and forget another.
func ProviderBinarySettings(poison string) map[string]any {
	return map[string]any{
		"claudeBinaryPath": poison,
		"codexBinaryPath":  poison,
		"agyBinaryPath":    poison,
	}
}

// DisabledAgyModelCatalog returns an Antigravity model catalog cache whose
// live probes are disabled so tests fall back to shipped models without
// spawning agy.
func DisabledAgyModelCatalog() *agy.CatalogCache {
	return agy.NewDisabledCatalogCache()
}

// DisabledCodexModelCatalog returns a Codex model catalog whose lookups fail
// instead of spawning. The live catalog spawns `codex app-server` for
// `model/list` as a side effect of ordinary thread creation; a test asserting
// catalog behavior assigns its own codexmodels.NewWith over this.
func DisabledCodexModelCatalog() *codexmodels.Cache {
	return codexmodels.NewWith(
		time.Minute,
		func(context.Context, string, procutil.Reaper) ([]provider.ModelInfo, error) {
			return nil, errors.New("live Codex catalog disabled in App tests")
		},
		time.Now,
	)
}

// StubTextGenerationExecutor returns an executor that always errors. Text
// generation (thread titles, commit messages) shells out to a real provider
// CLI as a side effect of ordinary sends — it must never do so incidentally
// from a test. The flows treat an executor error as a failed generation and
// carry on; a test asserting generated text installs its own fake over this,
// exactly as the textgen tests already do.
func StubTextGenerationExecutor() textgen.CLIExecutor {
	return func(context.Context, textgen.CLISpec) (textgen.CLIResult, error) {
		return textgen.CLIResult{}, errors.New(
			"text generation is stubbed in tests; assign app.textGenerationExecutor a fake to exercise it",
		)
	}
}

// StubProviderUpdateRunner returns a provider update runner that always
// errors. A provider update check runs `claude doctor` and a run replaces
// the provider CLI on the machine, so neither may reach a real binary from
// a test; a check records the error as its CheckError. A test of update
// runs installs its own fake over this.
func StubProviderUpdateRunner() providerupdate.Runner {
	return func(context.Context, providerupdate.Command) (providerupdate.Output, error) {
		return providerupdate.Output{}, errors.New(
			"provider update commands are stubbed in tests; assign app.providerUpdateRunner a fake to exercise them",
		)
	}
}
