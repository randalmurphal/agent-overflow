package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// newHarnessLockDir builds an empty data dir the lock can live in.
func newHarnessLockDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "agent-overflow")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	return dir
}

// releaseForTest drops the lock the way process death would. Production
// never calls it — the lock is held for the process's whole life on
// purpose — but a test cannot fork a backend just to kill it.
func (l *harnessInstanceLock) releaseForTest(t *testing.T) {
	t.Helper()
	if heldHarnessLock == l {
		heldHarnessLock = nil
	}
	if err := l.file.Close(); err != nil {
		t.Fatalf("release harness lock: %v", err)
	}
}

func TestHarnessInstanceLockRefusesASecondBootOnOneDataRoot(t *testing.T) {
	dir := newHarnessLockDir(t)

	first, err := acquireHarnessInstanceLock(dir, "harness")
	if err != nil {
		t.Fatalf("first boot: %v", err)
	}
	defer first.releaseForTest(t)

	second, err := acquireHarnessInstanceLock(dir, "soak")
	if err == nil {
		second.releaseForTest(t)
		t.Fatal("second boot on the same data root was allowed; two backends would open one SQLite file")
	}
	// The message has to be actionable: an agent reading it needs the
	// lock path and the pid to go stop.
	for _, want := range []string{harnessLockFileName, "--data-dir"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
	if pid := os.Getpid(); !strings.Contains(err.Error(), "pid ") {
		t.Errorf("refusal %q does not name the holding pid (this process is %d)", err, pid)
	}
}

func TestHarnessInstanceLockIsFreeAfterTheHolderDies(t *testing.T) {
	dir := newHarnessLockDir(t)

	crashed, err := acquireHarnessInstanceLock(dir, "harness")
	if err != nil {
		t.Fatalf("first boot: %v", err)
	}
	// No cleanup ran, no file was removed — exactly what a SIGKILL
	// leaves behind. The kernel drops the lock with the descriptor.
	crashed.releaseForTest(t)

	next, err := acquireHarnessInstanceLock(dir, "harness")
	if err != nil {
		t.Fatalf("boot after a crashed holder: %v (a stale lock file must not brick the next boot)", err)
	}
	defer next.releaseForTest(t)
}

func TestHarnessInstanceLockNamesTheHolder(t *testing.T) {
	dir := newHarnessLockDir(t)

	held, err := acquireHarnessInstanceLock(dir, "soak")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer held.releaseForTest(t)

	raw, err := os.ReadFile(filepath.Join(dir, harnessLockFileName))
	if err != nil {
		t.Fatalf("read lock file: %v", err)
	}
	if !strings.Contains(string(raw), `"mode":"soak"`) {
		t.Errorf("lock file %q does not record the boot mode", raw)
	}
	if !strings.Contains(string(raw), `"pid":`) {
		t.Errorf("lock file %q does not record the pid", raw)
	}
}

func TestHarnessInstanceLockRefusesASymlink(t *testing.T) {
	dir := newHarnessLockDir(t)
	target := filepath.Join(t.TempDir(), "protected")
	if err := os.WriteFile(target, []byte("protected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, harnessLockFileName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if lock, err := acquireHarnessInstanceLock(dir, "harness"); err == nil {
		lock.releaseForTest(t)
		t.Fatal("acquired a symlinked harness lock")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "protected" {
		t.Fatalf("symlink target changed to %q", data)
	}
}

// TestHarnessBootModeNamesTheFlag pins that --soak and --harness share
// one lock but are told apart in the refusal message.
func TestHarnessBootModeNamesTheFlag(t *testing.T) {
	if got := harnessBootMode(cliFlags{harness: true}); got != "harness" {
		t.Errorf("harnessBootMode(--harness) = %q", got)
	}
	if got := harnessBootMode(cliFlags{soak: true}); got != "soak" {
		t.Errorf("harnessBootMode(--soak) = %q", got)
	}
	if got := harnessBootMode(cliFlags{soak: true, isolatedProfile: "perf"}); got != "perf" {
		t.Errorf("harnessBootMode(--soak --isolated-profile perf) = %q", got)
	}
}

// TestPrepareHarnessTakesTheInstanceLock proves the guard is on the BOOT
// path, not just available to it — `make harness` calls prepareHarness
// directly and has no other liveness check at all.
func TestPrepareHarnessTakesTheInstanceLock(t *testing.T) {
	// prepareHarness redirects HOME, XDG_CONFIG_HOME and, on Windows,
	// USERPROFILE for the process; restore them for the tests after this
	// one, which would otherwise write into this test's removed TempDir.
	// The check is registered first so it runs after the restores.
	before := os.Environ()
	t.Cleanup(func() {
		after := os.Environ()
		for _, entry := range after {
			if !slices.Contains(before, entry) {
				t.Errorf("the test left %q in the environment", entry)
			}
		}
		for _, entry := range before {
			if !slices.Contains(after, entry) {
				t.Errorf("the test removed %q from the environment", entry)
			}
		}
	})
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "USERPROFILE"} {
		t.Setenv(key, os.Getenv(key))
	}
	// An inherited AO_HARNESS_KEEP_HOME would skip the redirect.
	t.Setenv(harnessKeepHomeEnv, "")
	root := t.TempDir()
	// t.TempDir follows the umask, and prepareHarness refuses a group- or
	// world-writable data root before it takes the lock.
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// prepareHarness fails later (no mock provider binary resolvable in a
	// bare temp dir), but the lock is taken before that — which is the
	// point: every write below it lands in a tree a live backend may own.
	_, prepareErr := prepareHarness(cliFlags{dataDir: root, harness: true})

	dataDir := filepath.Join(root, "agent-overflow")
	held, err := acquireHarnessInstanceLock(dataDir, "harness")
	if err == nil {
		held.releaseForTest(t)
		t.Fatalf("prepareHarness left the data root unlocked (prepareHarness: %v)", prepareErr)
	}
	if !strings.Contains(err.Error(), "already holds") {
		t.Fatalf("second lock was not refused as held: %v (prepareHarness: %v)", err, prepareErr)
	}
	if heldHarnessLock == nil {
		t.Fatal("prepareHarness holds no harness lock")
	}
	heldHarnessLock.releaseForTest(t)
}
