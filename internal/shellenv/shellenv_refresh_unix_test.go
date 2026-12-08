//go:build !windows

package shellenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/testutil/mockexec"
)

// systemPath is a launch PATH a stub shell can run its own commands from.
const systemPath = "/usr/bin:/bin"

// launchedWith gives the test a launch PATH as if Sync had captured it, and
// restores the package's capture afterwards.
func launchedWith(t *testing.T, path string) {
	t.Helper()
	launch.mu.Lock()
	captured, previous := launch.captured, launch.path
	launch.captured, launch.path = true, path
	launch.mu.Unlock()
	t.Cleanup(func() {
		launch.mu.Lock()
		launch.captured, launch.path = captured, previous
		launch.mu.Unlock()
	})
}

// prependingShell is a stub login shell that prepends the entries named in
// file to the PATH it was given, the way a profile's PATH="dir:$PATH" does,
// then runs the probe's real script.
func prependingShell(t *testing.T, file string, prelude string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fakesh")
	body := "#!/bin/sh\n" + prelude + "\nPATH=\"$(cat '" + file + "'):$PATH\"; export PATH\neval \"$2\"\n"
	mockexec.WriteFile(t, path, []byte(body), 0o755)
	return path
}

func writeEntries(t *testing.T, file, entries string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(entries), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A refresh probes from the launch PATH, not the merged one, so a profile
// that extends PATH cannot fold the earlier merge back in, and an entry the
// shell no longer adds leaves PATH.
func TestRefreshPathMergesAgainstTheLaunchPath(t *testing.T) {
	launchedWith(t, systemPath)
	entries := filepath.Join(t.TempDir(), "entries")
	writeEntries(t, entries, "/tools/a")
	t.Setenv("SHELL", prependingShell(t, entries, ""))
	t.Setenv("PATH", "/stale/merged:"+systemPath)

	got, err := RefreshPath(context.Background())
	if err != nil {
		t.Fatalf("RefreshPath: %v", err)
	}
	if path := os.Getenv("PATH"); path != "/tools/a:"+systemPath {
		t.Fatalf("PATH = %q, want the login entries ahead of the launch PATH", path)
	}
	if got != (PathRefresh{Changed: true, Added: 1, Removed: 1}) {
		t.Fatalf("refresh = %+v, want one added and one removed", got)
	}

	writeEntries(t, entries, "/tools/b")
	got, err = RefreshPath(context.Background())
	if err != nil {
		t.Fatalf("second RefreshPath: %v", err)
	}
	if path := os.Getenv("PATH"); path != "/tools/b:"+systemPath {
		t.Fatalf("PATH = %q after the second refresh, want /tools/a gone", path)
	}
	if got != (PathRefresh{Changed: true, Added: 1, Removed: 1}) {
		t.Fatalf("second refresh = %+v", got)
	}
}

// A shell that only reorders PATH still changes which binary a name
// resolves to, so the refresh reports it as a change; the same PATH again
// is no change.
func TestRefreshPathReportsReordering(t *testing.T) {
	launchedWith(t, systemPath)
	entries := filepath.Join(t.TempDir(), "entries")
	writeEntries(t, entries, "/tools/a:/tools/b")
	t.Setenv("SHELL", prependingShell(t, entries, ""))
	t.Setenv("PATH", "/tools/b:/tools/a:"+systemPath)

	got, err := RefreshPath(context.Background())
	if err != nil {
		t.Fatalf("RefreshPath: %v", err)
	}
	if got != (PathRefresh{Changed: true}) {
		t.Fatalf("refresh = %+v, want a change with nothing added or removed", got)
	}
	got, err = RefreshPath(context.Background())
	if err != nil {
		t.Fatalf("second RefreshPath: %v", err)
	}
	if got != (PathRefresh{}) {
		t.Fatalf("second refresh = %+v, want no change", got)
	}
}

// A probe that fails keeps the last working PATH.
func TestRefreshPathFailureKeepsPath(t *testing.T) {
	launchedWith(t, systemPath)
	for name, body := range map[string]string{
		"exit":      "#!/bin/sh\necho noise\nexit 3\n",
		"sentinels": "#!/bin/sh\necho 'no sentinels here'\n",
	} {
		t.Run(name, func(t *testing.T) {
			shell := filepath.Join(t.TempDir(), "fakesh")
			mockexec.WriteFile(t, shell, []byte(body), 0o755)
			t.Setenv("SHELL", shell)
			t.Setenv("PATH", "/working/bin:"+systemPath)
			if _, err := RefreshPath(context.Background()); err == nil {
				t.Fatal("RefreshPath succeeded on a failing shell")
			}
			if path := os.Getenv("PATH"); path != "/working/bin:"+systemPath {
				t.Fatalf("PATH = %q, want the last working PATH kept", path)
			}
		})
	}
}

// A refresh changes PATH alone: certificate and proxy variables stay as Sync
// left them, and no loopback entries are written.
func TestRefreshPathLeavesImportedVariablesAlone(t *testing.T) {
	launchedWith(t, systemPath)
	clearEnv(t, importedVars...)
	entries := filepath.Join(t.TempDir(), "entries")
	writeEntries(t, entries, "/tools/a")
	t.Setenv("SHELL", prependingShell(t, entries,
		"export SSL_CERT_FILE=/login/bundle.pem HTTPS_PROXY=http://proxy.corp:8080 NO_PROXY=corp.example"))
	t.Setenv("PATH", systemPath)

	if _, err := RefreshPath(context.Background()); err != nil {
		t.Fatalf("RefreshPath: %v", err)
	}
	for _, name := range importedVars {
		if value, ok := os.LookupEnv(name); ok {
			t.Errorf("%s = %q after a PATH refresh, want it unset", name, value)
		}
	}
	if path := os.Getenv("PATH"); path != "/tools/a:"+systemPath {
		t.Fatalf("PATH = %q", path)
	}
}

// Concurrent refreshes run one probe at a time. The stub shell takes a lock
// directory and fails when another probe already holds it.
func TestRefreshPathRunsOneProbeAtATime(t *testing.T) {
	launchedWith(t, systemPath)
	dir := t.TempDir()
	entries := filepath.Join(dir, "entries")
	writeEntries(t, entries, "/tools/a")
	lock := filepath.Join(dir, "lock")
	t.Setenv("SHELL", prependingShell(t, entries,
		"mkdir '"+lock+"' || exit 7; trap \"rmdir '"+lock+"'\" EXIT; sleep 0.05"))
	t.Setenv("PATH", systemPath)

	const callers = 4
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			_, errs[i] = RefreshPath(context.Background())
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: %v", i, err)
		}
	}
	if path := os.Getenv("PATH"); path != "/tools/a:"+systemPath {
		t.Fatalf("PATH = %q", path)
	}
}

// A process whose boot did not read the login shell refuses, so a harness
// boot never runs a real shell.
func TestRefreshPathRefusesWithoutSync(t *testing.T) {
	launch.mu.Lock()
	captured, previous := launch.captured, launch.path
	launch.captured, launch.path = false, ""
	launch.mu.Unlock()
	t.Cleanup(func() {
		launch.mu.Lock()
		launch.captured, launch.path = captured, previous
		launch.mu.Unlock()
	})
	t.Setenv("SHELL", filepath.Join(t.TempDir(), "never-run"))
	t.Setenv("PATH", systemPath)
	if _, err := RefreshPath(context.Background()); !errors.Is(err, ErrNotSynced) {
		t.Fatalf("RefreshPath = %v, want ErrNotSynced", err)
	}
}

// Sync captures the launch PATH before it merges, once.
func TestSyncCapturesTheLaunchPathOnce(t *testing.T) {
	launch.mu.Lock()
	captured, previous := launch.captured, launch.path
	launch.captured, launch.path = false, ""
	launch.mu.Unlock()
	t.Cleanup(func() {
		launch.mu.Lock()
		launch.captured, launch.path = captured, previous
		launch.mu.Unlock()
	})
	t.Setenv("SHELL", fakeShell(t, "/login/bin"))
	t.Setenv("PATH", "/launch/bin")
	if err := Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := Sync(context.Background()); err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	launch.mu.Lock()
	got := launch.path
	launch.mu.Unlock()
	if got != "/launch/bin" {
		t.Fatalf("launch PATH = %q, want the PATH before the first merge", got)
	}
}

// RefreshTimeout, which the refresh's method budget counts, covers a probe
// of $SHELL and of every fallback shell.
func TestRefreshTimeoutCoversEveryCandidate(t *testing.T) {
	if need := time.Duration(1+len(platformFallbackShells())) * (probeTimeout + probeDrainGrace); RefreshTimeout < need {
		t.Fatalf("RefreshTimeout %s is under the %s every candidate's probe may take", RefreshTimeout, need)
	}
}
