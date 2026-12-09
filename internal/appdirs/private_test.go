package appdirs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func skipWithoutUnixModes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits")
	}
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func TestEnsurePrivateDirCreatesMissingParents(t *testing.T) {
	skipWithoutUnixModes(t)
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("EnsurePrivateDir: %v", err)
	}
	if got := mode(t, dir); got != PrivateDirPerm {
		t.Fatalf("mode = %v, want %v", got, PrivateDirPerm)
	}
}

func TestEnsurePrivateDirTightensAnExistingDirectory(t *testing.T) {
	skipWithoutUnixModes(t)
	dir := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("EnsurePrivateDir: %v", err)
	}
	if got := mode(t, dir); got != PrivateDirPerm {
		t.Fatalf("mode = %v, want %v", got, PrivateDirPerm)
	}
}

func TestEnsurePrivateDirRefusesAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(path); err == nil {
		t.Fatal("EnsurePrivateDir on a regular file succeeded, want an error")
	}
}

func TestChmodSensitiveFileTightensARegularFile(t *testing.T) {
	skipWithoutUnixModes(t)
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ChmodSensitiveFile(path); err != nil {
		t.Fatalf("ChmodSensitiveFile: %v", err)
	}
	if got := mode(t, path); got != SensitiveFilePerm {
		t.Fatalf("mode = %v, want %v", got, SensitiveFilePerm)
	}
}

func TestChmodSensitiveFileLeavesASymlinkTargetAlone(t *testing.T) {
	skipWithoutUnixModes(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ChmodSensitiveFile(link); err != nil {
		t.Fatalf("ChmodSensitiveFile: %v", err)
	}
	if got := mode(t, target); got != 0o644 {
		t.Fatalf("target mode = %v, want it unchanged at 0644", got)
	}
}

func TestChmodSensitiveFileLeavesADirectoryAlone(t *testing.T) {
	skipWithoutUnixModes(t)
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ChmodSensitiveFile(dir); err != nil {
		t.Fatalf("ChmodSensitiveFile: %v", err)
	}
	if got := mode(t, dir); got != 0o755 {
		t.Fatalf("mode = %v, want it unchanged at 0755", got)
	}
}

func TestChmodSensitiveFileReportsAMissingFile(t *testing.T) {
	err := ChmodSensitiveFile(filepath.Join(t.TempDir(), "absent"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
}
