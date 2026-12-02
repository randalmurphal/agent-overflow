package workspacefiles

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestOpenRegularInPinnedRootAbsoluteSymlinkIgnoresPathnameSwap deterministically
// proves that resolving an in-workspace absolute symlink uses the already-pinned
// *os.Root handle instead of reopening rootDir by pathname.
func TestOpenRegularInPinnedRootAbsoluteSymlinkIgnoresPathnameSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink + live directory rename test requires Unix semantics")
	}
	parent := t.TempDir()
	origDir := filepath.Join(parent, "workspace")
	movedDir := filepath.Join(parent, "workspace-moved")

	if err := os.MkdirAll(filepath.Join(origDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	targetInOrig := filepath.Join(origDir, "sub", "real.txt")
	if err := os.WriteFile(targetInOrig, []byte("from-pinned-root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetInOrig, filepath.Join(origDir, "abs-link.txt")); err != nil {
		t.Fatal(err)
	}

	prefixes := rootPrefixesForDir(origDir)
	root, err := os.OpenRoot(origDir)
	if err != nil {
		t.Fatalf("os.OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	// Move the original directory aside and plant a completely different
	// directory at origDir with the same relative structure.
	if err := os.Rename(origDir, movedDir); err != nil {
		t.Fatalf("rename origDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(origDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origDir, "sub", "real.txt"), []byte("from-swapped-pathname"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(origDir, "sub", "real.txt"), filepath.Join(origDir, "abs-link.txt")); err != nil {
		t.Fatal(err)
	}

	file, info, err := openRegularInPinnedRoot(root, prefixes, "abs-link.txt")
	if err != nil {
		t.Fatalf("openRegularInPinnedRoot(abs-link.txt): %v", err)
	}
	defer func() { _ = file.Close() }()
	data, err := ReadOpened(file, info, 1024)
	if err != nil {
		t.Fatalf("ReadOpened: %v", err)
	}
	if string(data) != "from-pinned-root" {
		t.Fatalf("read %q, want %q from pinned *os.Root handle", string(data), "from-pinned-root")
	}
}

func TestOpenRegularInRootAbsoluteSymlinksAndEscapes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix symlink permissions")
	}
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "nested", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(ws, "nested", "dir", "ok.txt")
	if err := os.WriteFile(realFile, []byte("inside-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Chained in-workspace absolute symlinks: dir-link -> ws/nested/dir, leaf-link -> ws/dir-link/ok.txt.
	if err := os.Symlink(filepath.Join(ws, "nested", "dir"), filepath.Join(ws, "dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ws, "dir-link", "ok.txt"), filepath.Join(ws, "leaf-link.txt")); err != nil {
		t.Fatal(err)
	}
	// Escaping absolute symlink and symlink loop.
	if err := os.Symlink(outsideFile, filepath.Join(ws, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ws, "loop-b"), filepath.Join(ws, "loop-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ws, "loop-a"), filepath.Join(ws, "loop-b")); err != nil {
		t.Fatal(err)
	}

	data, err := ReadRegularInRoot(ws, "leaf-link.txt", 1024)
	if err != nil {
		t.Fatalf("ReadRegularInRoot(chained in-workspace abs symlink): %v", err)
	}
	if string(data) != "inside-ok" {
		t.Fatalf("got %q, want %q", string(data), "inside-ok")
	}

	if _, err := ReadRegularInRoot(ws, "escape.txt", 1024); err == nil {
		t.Fatal("ReadRegularInRoot(escape.txt) succeeded, want error")
	}
	if _, err := ReadRegularInRoot(ws, "loop-a", 1024); err == nil {
		t.Fatal("ReadRegularInRoot(loop-a) succeeded, want loop error")
	}
}
