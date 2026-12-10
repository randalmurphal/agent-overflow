package boot

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/selfupdate"
	"agent-overflow/internal/wsldistro"
)

// TestHoldBackendLockKeepsTheLockThisBootTook: the desktop boot takes the
// lock to reconcile its update record, and bootTransport keeps that one
// rather than refusing on its own lock.
func TestHoldBackendLockKeepsTheLockThisBootTook(t *testing.T) {
	previous := heldBackendLock
	heldBackendLock = nil
	t.Cleanup(func() {
		if heldBackendLock != nil {
			heldBackendLock.releaseForTest(t)
		}
		heldBackendLock = previous
	})
	root := filepath.Join(t.TempDir(), "agent-overflow")
	if err := holdBackendLock(root); err != nil {
		t.Fatal(err)
	}
	held := heldBackendLock
	if err := holdBackendLock(root); err != nil || heldBackendLock != held {
		t.Fatalf("the second hold = %v, lock kept %v", err, heldBackendLock == held)
	}
	if other, err := acquireBackendInstanceLock(root); err == nil {
		other.releaseForTest(t)
		t.Fatal("the held lock admitted another backend")
	}
}

func TestBackendDataRootHasOneOwnerAcrossBootModesAndRecoversAfterExit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent-overflow")
	first, err := acquireBackendInstanceLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := acquireBackendInstanceLock(root); err == nil {
		second.releaseForTest(t)
		t.Fatal("a second backend entered the same root")
	}
	first.releaseForTest(t)
	next, err := acquireBackendInstanceLock(root)
	if err != nil {
		t.Fatal(err)
	}
	next.releaseForTest(t)
}

func TestCompetingBootRefusedBeforeWSLUpdaterMarkerReconciliation(t *testing.T) {
	previousLock := heldBackendLock
	previousVersion := version
	heldBackendLock = nil
	version = "0.0.10"
	t.Cleanup(func() {
		if heldBackendLock != nil {
			heldBackendLock.releaseForTest(t)
		}
		heldBackendLock = previousLock
		version = previousVersion
	})

	root := filepath.Join(t.TempDir(), "data-root")
	appData := t.TempDir()
	// Set both WSL-exported AppData and native Windows APPDATA so wsldistro's
	// resolver points at the fixture on every platform.
	t.Setenv(wsldistro.AppDataEnv, appData)
	t.Setenv("APPDATA", appData)

	// Active installation owns the data-root lock and has saved a live install
	// marker plus its verified staged executable under this root's scope.
	ownerLock, err := acquireBackendInstanceLock(root)
	if err != nil {
		t.Fatalf("acquire owner lock: %v", err)
	}
	t.Cleanup(func() { ownerLock.releaseForTest(t) })

	if err := selfupdate.SaveMarker(root, selfupdate.Marker{
		ExpectedVersion: "0.0.11",
		PriorVersion:    "0.0.10",
		StagedAt:        time.Now(),
	}); err != nil {
		t.Fatalf("SaveMarker: %v", err)
	}
	scope := selfupdate.StagingScopeDir(os.Getenv("WSL_DISTRO_NAME"), root)
	stagedPath := filepath.Join(appData, "agent-overflow", selfupdate.StagingDirName, scope, "agent-overflow-wsl-amd64.exe")
	if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	payload := []byte("verified-wsl-update-bytes")
	if err := os.WriteFile(stagedPath, payload, 0o600); err != nil {
		t.Fatalf("WriteFile staged: %v", err)
	}

	// Competing boot targeting the same data root must be refused on the lock
	// BEFORE InitWSLUpdater reconciles the marker or sweeps the staged file.
	competing := newApp()
	if err := initWSLUpdaterForBoot(competing, root, appupdate.LauncherFailure{}, false); err == nil {
		t.Fatal("initWSLUpdaterForBoot succeeded while another backend held the data-root lock")
	}

	marker, err := selfupdate.LoadMarker(root)
	if err != nil || marker == nil || marker.ExpectedVersion != "0.0.11" {
		t.Fatalf("marker after refused competing boot = (%+v, %v), want preserved 0.0.11 marker", marker, err)
	}
	gotBytes, err := os.ReadFile(stagedPath)
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("staged executable after refused competing boot = (%q, %v), want preserved payload", gotBytes, err)
	}

	// Serve-mode child whose supervisor already holds the data-root lock must
	// bypass re-locking; when the build has a configured release feed it also
	// reconciles the marker and clears this scope's staged file.
	supervised := newApp()
	if err := initWSLUpdaterForBoot(supervised, root, appupdate.LauncherFailure{}, true); err != nil {
		t.Fatalf("initWSLUpdaterForBoot with lockHeldBySupervisor=true: %v", err)
	}
	if buildvariant.RemoteAccess || appupdate.ReleaseProjectLinked() {
		marker, err = selfupdate.LoadMarker(root)
		if err != nil || marker != nil {
			t.Fatalf("marker after supervised boot reconciliation = (%+v, %v), want cleared", marker, err)
		}
		if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
			t.Fatalf("staged executable after supervised reconciliation: err=%v, want not exist", err)
		}
	}
}
