package ownedtemp

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	childEnv = "AO_OWNEDTEMP_CHILD_PARENT"
	// holderEnv makes the test binary a process that was passed a Shared
	// directory's lock and holds it until its stdin closes.
	holderEnv = "AO_OWNEDTEMP_HOLDER"
)

// TestMain lets the test binary stand in for a process that makes a
// directory and exits without releasing it.
func TestMain(m *testing.M) {
	if os.Getenv(holderEnv) != "" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if parent := os.Getenv(childEnv); parent != "" {
		dir, _, err := Make(parent, "ownedtemp-test-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(dir)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// TestSweepRemovesOnlyDirectoriesWhoseOwnerIsGone: a process that exits
// without its release leaves a directory the next sweep removes; a held
// directory, one without a lock file and other names stay.
func TestSweepRemovesOnlyDirectoriesWhoseOwnerIsGone(t *testing.T) {
	parent := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self, "-test.run=^$")
	child.Env = append(os.Environ(), childEnv+"="+parent)
	out, err := child.Output()
	if err != nil {
		t.Fatalf("child: %v", err)
	}
	exited := strings.TrimSpace(string(out))
	if !exists(t, exited) {
		t.Fatalf("child's directory %q missing", exited)
	}

	held, release, err := Make(parent, "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	unlocked := filepath.Join(parent, "ownedtemp-test-unlocked")
	other := filepath.Join(parent, "other-prefix")
	for _, dir := range []string{unlocked, other} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(parent, "ownedtemp-test-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Sweep(parent, "ownedtemp-test-"); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{exited: false, held: true, unlocked: true, other: true, file: true} {
		if got := exists(t, dir); got != want {
			t.Fatalf("%s present = %v, want %v", filepath.Base(dir), got, want)
		}
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if exists(t, held) {
		t.Fatal("release left the directory")
	}
}

// TestSharedDirectoryOutlivesNoneOfItsHolders: a process the lock was
// passed to keeps the directory owned after this process releases it, so
// a sweep leaves it; once that process exits, the next sweep removes it.
func TestSharedDirectoryOutlivesNoneOfItsHolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exec.Cmd.ExtraFiles is Unix-only")
	}
	parent := t.TempDir()
	shared, err := MakeShared(parent, "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(self, "-test.run=^$")
	holder.Env = append(os.Environ(), holderEnv+"=1")
	holder.ExtraFiles = []*os.File{shared.Lock}
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = holder.Wait()
	})

	if err := shared.Release(); !errors.Is(err, ErrInUse) {
		t.Fatalf("Release while another process holds the lock = %v, want ErrInUse", err)
	}
	if err := Sweep(parent, "ownedtemp-test-"); err != nil {
		t.Fatal(err)
	}
	if !exists(t, shared.Dir) {
		t.Fatal("a sweep removed a directory a process still holds")
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("holder: %v", err)
	}
	if err := Sweep(parent, "ownedtemp-test-"); err != nil {
		t.Fatal(err)
	}
	if exists(t, shared.Dir) {
		t.Fatal("the sweep after the last holder exited left the directory")
	}
}

// TestHeldCountsOnlyDirectoriesAProcessHolds: a directory this process
// holds counts, one whose owner exited is removed and not counted, and
// one without a lock file stays uncounted.
func TestHeldCountsOnlyDirectoriesAProcessHolds(t *testing.T) {
	parent := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self, "-test.run=^$")
	child.Env = append(os.Environ(), childEnv+"="+parent)
	out, err := child.Output()
	if err != nil {
		t.Fatalf("child: %v", err)
	}
	exited := strings.TrimSpace(string(out))
	first, err := MakeShared(parent, "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	second, err := MakeShared(parent, "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	unlocked := filepath.Join(parent, "ownedtemp-test-unlocked")
	if err := os.Mkdir(unlocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := Held(parent, "ownedtemp-test-"); err != nil || n != 2 {
		t.Fatalf("Held = %d, %v; want the 2 held directories", n, err)
	}
	if exists(t, exited) || !exists(t, unlocked) {
		t.Fatal("Held kept a directory whose owner exited or removed one without a lock")
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if n, err := Held(parent, "ownedtemp-test-"); err != nil || n != 1 {
		t.Fatalf("Held after a release = %d, %v; want 1", n, err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestSharedReleaseRemovesAnUnsharedDirectory: with no other holder,
// Release removes the directory itself.
func TestSharedReleaseRemovesAnUnsharedDirectory(t *testing.T) {
	shared, err := MakeShared(t.TempDir(), "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	if err := shared.Release(); err != nil {
		t.Fatal(err)
	}
	if exists(t, shared.Dir) {
		t.Fatal("Release left the directory")
	}
}

// readOnlyTree fills dir with a tree whose directories are read-only, as
// the go command leaves its module cache.
func readOnlyTree(t *testing.T, dir string) {
	t.Helper()
	leaf := filepath.Join(dir, "home", "go", "pkg", "mod", "example.com", "m@v1.0.0")
	if err := os.MkdirAll(leaf, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaf, "go.mod"), []byte("module example.com/m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for path := leaf; path != dir; path = filepath.Dir(path) {
		if err := os.Chmod(path, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	// A failed test leaves no tree its TempDir cannot remove.
	t.Cleanup(func() { _ = makeDirsWritable(dir) })
}

// TestReleaseRemovesReadOnlyDirectories: a release removes a directory a
// read-only tree is in, which os.RemoveAll alone cannot do.
func TestReleaseRemovesReadOnlyDirectories(t *testing.T) {
	dir, release, err := Make(t.TempDir(), "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	readOnlyTree(t, dir)
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if exists(t, dir) {
		t.Fatal("release left the directory")
	}
}

// TestAFailedReleaseLeavesTheDirectoryToSweep: a release that cannot
// remove everything keeps the lock file, unheld, so the next sweep removes
// the directory instead of leaving one it cannot tell is abandoned.
func TestAFailedReleaseLeavesTheDirectoryToSweep(t *testing.T) {
	parent := t.TempDir()
	dir, release, err := Make(parent, "ownedtemp-test-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "content"), 0o700); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused")
	removeEntry = func(string) error { return refused }
	err = release()
	removeEntry = removeAll
	if !errors.Is(err, refused) {
		t.Fatalf("release = %v, want the refusal", err)
	}
	if !exists(t, filepath.Join(dir, lockName)) {
		t.Fatal("the failed release removed the lock file")
	}
	if err := Sweep(parent, "ownedtemp-test-"); err != nil {
		t.Fatal(err)
	}
	if exists(t, dir) {
		t.Fatal("the sweep after a failed release left the directory")
	}
}

// TestSweepRemovesAbandonedDirectoriesWithoutALock: a directory that lost
// its lock file goes once it has been unchanged for abandonedAge, read-only
// tree and all; a younger one, and an old file, stay.
func TestSweepRemovesAbandonedDirectoriesWithoutALock(t *testing.T) {
	parent := t.TempDir()
	old := time.Now().Add(-abandonedAge - time.Hour)
	abandonedDir := filepath.Join(parent, "ownedtemp-test-abandoned")
	recent := filepath.Join(parent, "ownedtemp-test-recent")
	for _, dir := range []string{abandonedDir, recent} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	readOnlyTree(t, abandonedDir)
	if err := os.Chtimes(abandonedDir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(recent, time.Now().Add(-abandonedAge+time.Hour), time.Now().Add(-abandonedAge+time.Hour)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "ownedtemp-test-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}

	if err := Sweep(parent, "ownedtemp-test-"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{abandonedDir: false, recent: true, file: true} {
		if got := exists(t, path); got != want {
			t.Fatalf("%s present = %v, want %v", filepath.Base(path), got, want)
		}
	}
	if n, err := Held(parent, "ownedtemp-test-"); err != nil || n != 0 {
		t.Fatalf("Held = %d, %v; want no held directory", n, err)
	}
}

// TestSweepDoesNotFollowASymbolicLink: a link named like an owned
// directory stays, and so does everything in the directory it points to,
// whether that has an unheld lock file or is old enough to be abandoned;
// Held counts no link.
func TestSweepDoesNotFollowASymbolicLink(t *testing.T) {
	parent := t.TempDir()
	targets := t.TempDir()
	old := time.Now().Add(-abandonedAge - time.Hour)
	var kept []string
	for _, name := range []string{"unheld", "abandoned"} {
		target := filepath.Join(targets, name)
		content := filepath.Join(target, "content")
		if err := os.MkdirAll(content, 0o700); err != nil {
			t.Fatal(err)
		}
		if name == "unheld" {
			if err := os.WriteFile(filepath.Join(target, lockName), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(target, old, old); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(parent, "ownedtemp-test-"+name)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		kept = append(kept, link, content)
	}

	if n, err := Held(parent, "ownedtemp-test-"); err != nil || n != 0 {
		t.Errorf("Held = %d, %v; want no link counted", n, err)
	}
	if err := Sweep(parent, "ownedtemp-test-"); err != nil {
		t.Fatal(err)
	}
	for _, path := range kept {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("the sweep removed %s: %v", path, err)
		}
	}
}
