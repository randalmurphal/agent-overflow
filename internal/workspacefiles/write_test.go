package workspacefiles

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(data)
}

func assertOnlyEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if len(got) != len(want) {
		t.Fatalf("entries in %s = %v, want %v (temporary file left behind?)", dir, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entries in %s = %v, want %v", dir, got, want)
		}
	}
}

func TestWriteRegularInRootCreatesPrivateFileAndParents(t *testing.T) {
	root := t.TempDir()
	if err := WriteRegularInRoot(root, filepath.Join("plans", "ship.md"), []byte("# Ship\n"), 0o600); err != nil {
		t.Fatalf("WriteRegularInRoot: %v", err)
	}
	target := filepath.Join(root, "plans", "ship.md")
	if got := readString(t, target); got != "# Ship\n" {
		t.Fatalf("content = %q", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("mode = %o, want 600", got)
		}
	}
	assertOnlyEntries(t, filepath.Join(root, "plans"), "ship.md")
}

func TestWriteRegularInRootOverwritePreservesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	root := t.TempDir()
	target := filepath.Join(root, "run.sh")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteRegularInRoot(root, "run.sh", []byte("new"), 0o600); err != nil {
		t.Fatalf("WriteRegularInRoot: %v", err)
	}
	if got := readString(t, target); got != "new" {
		t.Fatalf("content = %q", got)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("mode = %o, want existing 755 kept", got)
	}
	assertOnlyEntries(t, root, "run.sh")
}

// Every symlink shape that leads outside the root must be refused without
// creating or changing anything outside it.
func TestWriteRegularInRootRefusesSymlinkEscapes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
		rel   string
	}{
		{
			name: "intermediate directory symlink",
			setup: func(t *testing.T, root string) {
				if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
					t.Fatal(err)
				}
			},
			rel: filepath.Join("out", "victim.txt"),
		},
		{
			name: "intermediate symlink to create a new directory",
			setup: func(t *testing.T, root string) {
				if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
					t.Fatal(err)
				}
			},
			rel: filepath.Join("out", "made", "new.txt"),
		},
		{
			name: "leaf symlink to an outside file",
			setup: func(t *testing.T, root string) {
				if err := os.Symlink(victim, filepath.Join(root, "leaf.txt")); err != nil {
					t.Fatal(err)
				}
			},
			rel: "leaf.txt",
		},
		{
			name: "dangling leaf symlink",
			setup: func(t *testing.T, root string) {
				if err := os.Symlink(filepath.Join(outside, "created.txt"), filepath.Join(root, "dangling.txt")); err != nil {
					t.Fatal(err)
				}
			},
			rel: "dangling.txt",
		},
		{
			name:  "parent traversal",
			setup: func(*testing.T, string) {},
			rel:   filepath.Join("..", filepath.Base(outside), "victim.txt"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			if err := WriteRegularInRoot(root, tc.rel, []byte("pwned"), 0o600); err == nil {
				t.Fatal("expected refusal")
			}
			if got := readString(t, victim); got != "keep" {
				t.Fatalf("outside file changed to %q", got)
			}
			assertOnlyEntries(t, outside, "victim.txt")
		})
	}
}

func TestWriteRegularInRootRefusesNonRegularLeaf(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := WriteRegularInRoot(root, "dir", []byte("x"), 0o600)
	if !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("err = %v, want ErrNotRegularFile", err)
	}
}

// A write that fails after staging leaves the original file untouched and
// no temporary file behind.
func TestWriteRegularInRootFailedWriteKeepsOriginal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "locked")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "note.md")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if err := WriteRegularInRoot(root, filepath.Join("locked", "note.md"), []byte("replacement"), 0o600); err == nil {
		t.Fatal("expected a write into a read-only directory to fail")
	}
	if got := readString(t, target); got != "original" {
		t.Fatalf("original changed to %q", got)
	}
	assertOnlyEntries(t, dir, "note.md")
}

// A name at the filesystem's 255-byte limit is written: the temporary
// name beside it does not grow with it.
func TestWriteRegularInRootWritesANameAtTheLengthLimit(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("n", 240) + ".md"
	if err := WriteRegularInRoot(root, name, []byte("long"), 0o600); err != nil {
		t.Fatalf("WriteRegularInRoot(%d-byte name): %v", len(name), err)
	}
	if got := readString(t, filepath.Join(root, name)); got != "long" {
		t.Fatalf("content = %q", got)
	}
	assertOnlyEntries(t, root, name)
}
