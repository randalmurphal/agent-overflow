package readonlytools

import (
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/errorsx"
)

func TestOpenRootRequiresADirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "file.txt", "x")
	for _, bad := range []string{"", "  ", filepath.Join(dir, "missing"), filepath.Join(dir, "file.txt")} {
		if _, err := OpenRoot(bad); err == nil {
			t.Errorf("OpenRoot(%q) succeeded", bad)
		}
	}
	root := openRoot(t, dir)
	want, _ := filepath.EvalSymlinks(dir)
	if root.Path() != want {
		t.Errorf("Path = %q, want resolved %q", root.Path(), want)
	}
}

// Every way out of the workspace is refused: `..`, an absolute path
// elsewhere, and a file or directory symlink whose target is outside.
// Paths inside resolve to a slash path relative to the root.
func TestRelKeepsPathsInsideTheRoot(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writeFile(t, outside, "secret.txt", "secret")
	dir := t.TempDir()
	writeFile(t, dir, "src/a.go", "package a")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leakdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("src", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, dir)

	for arg, want := range map[string]string{
		"":                                ".",
		".":                               ".",
		"src":                             "src",
		"src/a.go":                        "src/a.go",
		"./src/../src/a.go":               "src/a.go",
		filepath.Join(root.Path(), "src"): "src",
		"alias/a.go":                      "src/a.go",
		filepath.Join(dir, "src", "a.go"): "src/a.go",
	} {
		rel, err := root.Rel(arg)
		if err != nil || rel.String() != want {
			t.Errorf("Rel(%q) = %q, %v; want %q", arg, rel, err, want)
		}
	}
	for _, arg := range []string{
		"..",
		"../",
		"src/../..",
		filepath.Join("..", filepath.Base(outside), "secret.txt"),
		filepath.Join(outside, "secret.txt"),
		"/",
		"leak.txt",
		"leakdir",
		"leakdir/secret.txt",
		"missing/../../x",
	} {
		_, err := root.Rel(arg)
		if code, _, ok := errorsx.PublicDetails(err); !ok || code != codeInvalid {
			t.Errorf("Rel(%q) = %v, want a public refusal", arg, err)
		}
		if err == nil {
			t.Errorf("Rel(%q) escaped the root", arg)
		}
	}
	if _, err := root.Rel("missing.txt"); err == nil {
		t.Error("Rel of a missing path succeeded")
	}
}

// A pathspec may name a file that no longer exists, but the existing part
// of it is resolved, so a symlinked directory cannot lead out.
func TestRelPathspecAllowsDeletedFilesInsideOnly(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	dir := t.TempDir()
	writeFile(t, dir, "src/a.go", "package a")
	if err := os.Symlink("a.go", filepath.Join(dir, "src", "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leakdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, dir)
	for arg, want := range map[string]string{
		"src/deleted.go":          "src/deleted.go",
		"gone/dir/file.go":        "gone/dir/file.go",
		"src":                     "src",
		"src/link.go":             "src/link.go",
		".":                       ".",
		filepath.Join(dir, "src"): "src",
	} {
		rel, err := root.RelPathspec(arg)
		if err != nil || rel.String() != want {
			t.Errorf("RelPathspec(%q) = %q, %v; want %q", arg, rel, err, want)
		}
	}
	for _, arg := range []string{"", "..", "../x", "gone/../../x", "leak.txt", "leakdir/new.go", "leakdir", filepath.Join(outside, "x"), "/"} {
		if _, err := root.RelPathspec(arg); err == nil {
			t.Errorf("RelPathspec(%q) succeeded", arg)
		}
	}
}
