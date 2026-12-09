package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/appdirs"
)

// configRootFixture returns (configRoot, realAppDataDir): the two paths an
// isolated boot must refuse, because it seeds and wipes its data root
// wholesale. TestMain points the OS config lookup at a private temp tree for
// the whole process, so these name that tree, never the developer's.
func configRootFixture(t *testing.T) (string, string) {
	t.Helper()
	realAppData, err := appdirs.Root()
	if err != nil {
		t.Fatalf("resolve fixture app data: %v", err)
	}
	if testConfigBase == "" || !strings.HasPrefix(realAppData, testConfigBase+string(filepath.Separator)) {
		t.Fatalf("app data %s is outside the test config root %q", realAppData, testConfigBase)
	}
	return filepath.Dir(realAppData), realAppData
}

func TestUpRefusesTheRealAppDataDirAndItsParent(t *testing.T) {
	configRoot, appData := configRootFixture(t)

	for _, root := range []string{configRoot, appData} {
		err := refuseUnsafeDataRoot(root)
		if err == nil {
			t.Fatalf("--data-dir %s was accepted", root)
		}
		if !strings.Contains(err.Error(), "where the real app data lives") {
			t.Errorf("refusal for %s does not say why: %v", root, err)
		}
	}
}

func TestUpRefusesASymlinkedDataRoot(t *testing.T) {
	configRootFixture(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := refuseUnsafeDataRoot(link)
	if err == nil {
		t.Fatal("a symlinked data root was accepted")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error = %v", err)
	}
}

// The app directory INSIDE the root is the second planted-link shape: the
// root itself is an ordinary directory, and `<root>/agent-overflow` aims
// the seed-and-wipe somewhere else.
func TestUpRefusesASymlinkedAppDirectoryInsideTheRoot(t *testing.T) {
	configRootFixture(t)
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, appDataDirName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := refuseUnsafeDataRoot(root)
	if err == nil {
		t.Fatal("a symlinked app directory was accepted")
	}
	if !strings.Contains(err.Error(), appDataDirName) {
		t.Fatalf("error = %v", err)
	}
}

func TestUpAcceptsAScratchRootThatDoesNotExistYet(t *testing.T) {
	configRootFixture(t)
	root := filepath.Join(t.TempDir(), "not-created-yet")
	if err := refuseUnsafeDataRoot(root); err != nil {
		t.Fatalf("a fresh scratch root was refused: %v", err)
	}
}

// The refusal has to run BEFORE anything is created. `up` used to
// MkdirAll a log directory into a root the backend was about to refuse,
// so a mistyped --data-dir left a half-made tree inside the real config
// root and then failed with a message about the boot.
// A scan scope that names no process is a usage error, raised before the
// data root is touched.
func TestUpRefusesAScanScopeThatIsNotAProcessID(t *testing.T) {
	for _, value := range []string{"0", "-3", "41,", "self"} {
		root := filepath.Join(t.TempDir(), "fresh")
		e, _, _ := testEnv(t.TempDir())
		err := runUp(e, []string{"--data-dir", root, "--scan-scope-pid", value})
		if _, ok := errors.AsType[usageErr](err); !ok {
			t.Fatalf("--scan-scope-pid %q: err = %v, want a usage error", value, err)
		}
		if _, statErr := os.Stat(root); statErr == nil {
			t.Fatalf("--scan-scope-pid %q: up created %s before refusing", value, root)
		}
	}
	pids, err := parsePIDList("41, 42")
	if err != nil || !slices.Equal(pids, []int{41, 42}) {
		t.Fatalf("parsePIDList(\"41, 42\") = %v, %v", pids, err)
	}
}

// --foreground only says how a window is shown, so it needs --window.
func TestUpRefusesForegroundWithoutWindow(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fresh")
	e, _, _ := testEnv(t.TempDir())
	err := runUp(e, []string{"--data-dir", root, "--foreground"})
	if _, ok := errors.AsType[usageErr](err); !ok {
		t.Fatalf("--foreground without --window: err = %v, want a usage error", err)
	}
	if _, statErr := os.Stat(root); statErr == nil {
		t.Fatalf("up created %s before refusing", root)
	}
}

func TestUpCreatesNothingInsideARootItRefuses(t *testing.T) {
	_, appData := configRootFixture(t)

	e, _, _ := testEnv(t.TempDir())
	err := runUp(e, []string{"--data-dir", appData})
	if err == nil {
		t.Fatal("up booted onto the real app data dir")
	}
	if _, statErr := os.Stat(appData); statErr == nil {
		t.Fatalf("up created %s before refusing it", appData)
	}
}
