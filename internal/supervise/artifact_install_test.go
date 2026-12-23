package supervise

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/mockexec"
)

func TestArtifactPrepareInstallReplacesBareBinaryAtomically(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("executable modes require a Unix host")
	}
	downloaded := filepath.Join(t.TempDir(), "download-1")
	mockexec.WriteFile(t, downloaded, []byte("new-elf-bytes"), 0o700)
	artifact, err := PrepareArtifact(context.Background(), downloaded, "agent-overflow-headless-linux-amd64", "")
	if err != nil {
		t.Fatalf("PrepareArtifact: %v", err)
	}
	defer artifact.Close()

	installDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	installPath := filepath.Join(installDir, "agent-overflow")
	mockexec.WriteFile(t, installPath, []byte("old-elf-bytes"), 0o755)

	prepared, err := artifact.PrepareInstall(context.Background(), installPath, "linux", nil)
	if err != nil {
		t.Fatalf("PrepareInstall: %v", err)
	}
	defer func() { _ = prepared.Close() }()

	// Before Publish, the installed executable is untouched.
	got, err := os.ReadFile(installPath)
	if err != nil || string(got) != "old-elf-bytes" {
		t.Fatalf("installed binary changed before Publish: %q, %v", got, err)
	}

	if err := prepared.Publish(context.Background(), nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	got, err = os.ReadFile(installPath)
	if err != nil || string(got) != "new-elf-bytes" {
		t.Fatalf("installed binary after Publish = %q, %v", got, err)
	}
	info, err := os.Stat(installPath)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %v, %v; want 0755", info.Mode().Perm(), err)
	}
	// No leftover staging temp files remain beside the executable.
	entries, err := os.ReadDir(installDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "agent-overflow" {
		t.Fatalf("installDir entries = %v, %v", entries, err)
	}
}

func TestArtifactPrepareInstallCloseRemovesUnpublishedCopy(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("executable modes require a Unix host")
	}
	downloaded := filepath.Join(t.TempDir(), "download-1")
	mockexec.WriteFile(t, downloaded, []byte("new-elf-bytes"), 0o700)
	artifact, err := PrepareArtifact(context.Background(), downloaded, "agent-overflow-linux-amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	defer artifact.Close()

	installDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	installPath := filepath.Join(installDir, "agent-overflow")
	mockexec.WriteFile(t, installPath, []byte("old-elf-bytes"), 0o755)

	prepared, err := artifact.PrepareInstall(context.Background(), installPath, "linux", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	entries, err := os.ReadDir(installDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "agent-overflow" {
		t.Fatalf("Close left staging files behind: %v, %v", entries, err)
	}
	got, _ := os.ReadFile(installPath)
	if string(got) != "old-elf-bytes" {
		t.Fatalf("installed binary = %q, want old-elf-bytes", got)
	}
}

func TestArtifactPrepareInstallSwapsMacOSBundleAndRetiresUnused(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("macOS bundle modes require a Unix host")
	}
	entries := append(testBundleEntries("new-darwin-binary"),
		artifactEntry{appBundleName + "/Contents/Frameworks/F.framework/Versions/A/F", "fw-v2", 0o755},
		artifactEntry{appBundleName + "/Contents/Frameworks/F.framework/Versions/Current", "A", os.ModeSymlink | 0o777},
		artifactEntry{appBundleName + "/Contents/Frameworks/F.framework/F", "Versions/Current/F", os.ModeSymlink | 0o777},
	)
	zipPath, digest := testArtifactZIP(t, entries)
	artifact, err := PrepareArtifact(context.Background(), zipPath, "agent-overflow-darwin-arm64.zip", digest)
	if err != nil {
		t.Fatal(err)
	}
	defer artifact.Close()

	appsDir := filepath.Join(t.TempDir(), "Applications")
	bundlePath := filepath.Join(appsDir, appBundleName)
	execPath := filepath.Join(bundlePath, "Contents", "MacOS", BinaryName)
	if err := os.MkdirAll(filepath.Dir(execPath), 0o755); err != nil {
		t.Fatal(err)
	}
	mockexec.WriteFile(t, execPath, []byte("old-darwin-binary"), 0o755)

	// An older retired bundle that is no longer in use should be cleaned up.
	staleRetired := filepath.Join(appsDir, "."+appBundleName+".previous.old.app")
	if err := os.MkdirAll(staleRetired, 0o755); err != nil {
		t.Fatal(err)
	}

	var replacedWith string
	df := DesktopFiles{
		Replace: func(staged, install, previous string) error {
			replacedWith = staged
			if err := os.Rename(install, previous); err != nil {
				return err
			}
			return os.Rename(staged, install)
		},
		InUse: func(_ context.Context, path string) (bool, error) {
			// Pretend the freshly retired bundle is still held open by the
			// running process, while the older retired bundle is idle.
			return filepath.Base(path) != filepath.Base(staleRetired), nil
		},
	}

	prepared, err := artifact.PrepareInstall(context.Background(), execPath, "darwin", &df)
	if err != nil {
		t.Fatalf("PrepareInstall: %v", err)
	}
	defer func() { _ = prepared.Close() }()
	wantBundle, err := filepath.EvalSymlinks(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.InstallPath() != wantBundle {
		t.Fatalf("InstallPath = %q, want %q", prepared.InstallPath(), wantBundle)
	}

	// Before Publish, the live bundle is untouched.
	got, _ := os.ReadFile(execPath)
	if string(got) != "old-darwin-binary" {
		t.Fatalf("live bundle changed before Publish: %q", got)
	}

	var warnings []string
	if err := prepared.Publish(context.Background(), func(msg string) { warnings = append(warnings, msg) }); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	if replacedWith == "" {
		t.Fatal("DesktopFiles.Replace was not called")
	}
	got, err = os.ReadFile(execPath)
	if err != nil || string(got) != "new-darwin-binary" {
		t.Fatalf("live bundle after Publish = %q, %v", got, err)
	}
	fw, err := os.ReadFile(filepath.Join(bundlePath, "Contents", "Frameworks", "F.framework", "F"))
	if err != nil || string(fw) != "fw-v2" {
		t.Fatalf("framework symlink not preserved: %q, %v", fw, err)
	}
	// Published macOS bundle must have world-readable 0755/0644 permissions so
	// other users on a shared Mac can launch the app.
	if info, err := os.Stat(execPath); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("published bundle executable mode = %v (%v), want 0755", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Join(bundlePath, "Contents", "Info.plist")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("published Info.plist mode = %v (%v), want 0644", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Join(bundlePath, "Contents")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("published Contents dir mode = %v (%v), want 0755", info.Mode().Perm(), err)
	}
	if _, err := os.Stat(staleRetired); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unused retired bundle was not removed: %v", err)
	}
	// The newly retired bundle (reported in use) must remain intact.
	dirEntries, err := os.ReadDir(appsDir)
	if err != nil {
		t.Fatal(err)
	}
	var retained int
	for _, entry := range dirEntries {
		if strings.HasPrefix(entry.Name(), "."+appBundleName+".previous.") {
			retained++
		}
	}
	if retained != 1 {
		t.Fatalf("retained retired bundles = %d, want 1 (%v)", retained, dirEntries)
	}
}

func TestArtifactPrepareInstallResolvesSymlinkIntoMacOSBundleAndRefusesStandalone(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("symlinks and modes require a Unix host")
	}
	zipPath, digest := testArtifactZIP(t, testBundleEntries("new-darwin-binary"))
	artifact, err := PrepareArtifact(context.Background(), zipPath, "agent-overflow-darwin-arm64.zip", digest)
	if err != nil {
		t.Fatal(err)
	}
	defer artifact.Close()

	// Standalone binary on macOS cannot be replaced with a .app bundle.
	standalone := filepath.Join(t.TempDir(), "bin", "agent-overflow")
	if err := os.MkdirAll(filepath.Dir(standalone), 0o755); err != nil {
		t.Fatal(err)
	}
	mockexec.WriteFile(t, standalone, []byte("standalone"), 0o755)
	if _, err := artifact.PrepareInstall(context.Background(), standalone, "darwin", nil); err == nil || !strings.Contains(err.Error(), ".app bundle") {
		t.Fatalf("standalone macOS executable error = %v, want .app bundle refusal", err)
	}

	// Symlink pointing into a .app bundle resolves to that bundle.
	appsDir := filepath.Join(t.TempDir(), "Applications")
	bundlePath := filepath.Join(appsDir, appBundleName)
	realExec := filepath.Join(bundlePath, "Contents", "MacOS", BinaryName)
	if err := os.MkdirAll(filepath.Dir(realExec), 0o755); err != nil {
		t.Fatal(err)
	}
	mockexec.WriteFile(t, realExec, []byte("old-darwin-binary"), 0o755)
	linkPath := filepath.Join(t.TempDir(), "agent-overflow")
	if err := os.Symlink(realExec, linkPath); err != nil {
		t.Fatal(err)
	}
	prepared, err := artifact.PrepareInstall(context.Background(), linkPath, "darwin", nil)
	if err != nil {
		t.Fatalf("PrepareInstall through symlink: %v", err)
	}
	defer func() { _ = prepared.Close() }()
	wantBundle, _ := filepath.EvalSymlinks(bundlePath)
	if prepared.InstallPath() != wantBundle {
		t.Fatalf("InstallPath = %q, want %q", prepared.InstallPath(), wantBundle)
	}
}

func TestCheckInstallTargetValidatesShapesAndWritability(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("POSIX paths and symlinks require a Unix host")
	}
	dir := t.TempDir()
	binPath := filepath.Join(dir, "agent-overflow")
	mockexec.WriteFile(t, binPath, []byte("bin"), 0o755)
	if err := CheckInstallTarget(binPath, "linux", false); err != nil {
		t.Fatalf("valid linux target: %v", err)
	}
	if err := CheckInstallTarget("relative/path", "linux", false); err == nil {
		t.Fatal("accepted relative path")
	}
	if err := CheckInstallTarget(dir, "linux", false); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory target = %v, want directory error", err)
	}
	if err := CheckInstallTarget(filepath.Join(dir, "missing", "agent-overflow"), "linux", false); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("missing parent = %v, want writable error", err)
	}
	if err := CheckInstallTarget(filepath.Join(binPath, "child"), "linux", false); err == nil {
		t.Fatal("accepted path under non-directory parent")
	}
	if os.Geteuid() != 0 {
		roDir := filepath.Join(t.TempDir(), "readonly")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		roBin := filepath.Join(roDir, "agent-overflow")
		mockexec.WriteFile(t, roBin, []byte("bin"), 0o755)
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
		if err := CheckInstallTarget(roBin, "linux", false); err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("read-only dir = %v, want writable error", err)
		}
	}
	if err := CheckInstallTarget(binPath, "linux", true); err == nil {
		t.Fatal("accepted bundle install on linux")
	}
	if err := CheckInstallTarget(binPath, "darwin", true); err == nil || !strings.Contains(err.Error(), ".app bundle") {
		t.Fatalf("standalone darwin target = %v, want .app bundle refusal", err)
	}

	appsDir := filepath.Join(t.TempDir(), "Applications")
	bundlePath := filepath.Join(appsDir, appBundleName)
	execPath := filepath.Join(bundlePath, "Contents", "MacOS", BinaryName)
	if err := os.MkdirAll(filepath.Dir(execPath), 0o755); err != nil {
		t.Fatal(err)
	}
	mockexec.WriteFile(t, execPath, []byte("bin"), 0o755)
	if err := CheckInstallTarget(execPath, "darwin", true); err != nil {
		t.Fatalf("valid darwin bundle target: %v", err)
	}

	// A symlink at the .app bundle path itself is refused.
	symParent := t.TempDir()
	symBundle := filepath.Join(symParent, appBundleName)
	if err := os.Symlink(bundlePath, symBundle); err != nil {
		t.Fatal(err)
	}
	// Note: EvalSymlinks resolves through symBundle/Contents/MacOS/agent-overflow
	// to bundlePath, so test a symlinked .app whose executable is not yet present.
	danglingBundle := filepath.Join(symParent, "dangling.app")
	if err := os.Symlink(filepath.Join(symParent, "nonexistent.app"), danglingBundle); err != nil {
		t.Fatal(err)
	}
	if err := CheckInstallTarget(filepath.Join(danglingBundle, "Contents", "MacOS", BinaryName), "darwin", true); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink bundle = %v, want symlink refusal", err)
	}
}

func TestPreparedInstallClosePreservesStagedBundleAfterFailedReplace(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("macOS bundle modes require a Unix host")
	}
	zipPath, digest := testArtifactZIP(t, testBundleEntries("new-darwin-binary"))
	artifact, err := PrepareArtifact(context.Background(), zipPath, "agent-overflow-darwin-arm64.zip", digest)
	if err != nil {
		t.Fatal(err)
	}
	defer artifact.Close()

	appsDir := filepath.Join(t.TempDir(), "Applications")
	bundlePath := filepath.Join(appsDir, appBundleName)
	execPath := filepath.Join(bundlePath, "Contents", "MacOS", BinaryName)
	if err := os.MkdirAll(filepath.Dir(execPath), 0o755); err != nil {
		t.Fatal(err)
	}
	mockexec.WriteFile(t, execPath, []byte("old-darwin-binary"), 0o755)

	var stagedSeen string
	df := DesktopFiles{
		Replace: func(staged, _, _ string) error {
			stagedSeen = staged
			return errors.New("simulated second-rename failure")
		},
		InUse: func(context.Context, string) (bool, error) { return false, nil },
	}
	prepared, err := artifact.PrepareInstall(context.Background(), execPath, "darwin", &df)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Publish(context.Background(), nil); err == nil {
		t.Fatal("Publish succeeded despite Replace failure")
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(stagedSeen); err != nil {
		t.Fatalf("Close deleted staged bundle after Replace was attempted: %v", err)
	}
}
