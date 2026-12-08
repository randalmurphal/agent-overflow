package readonlytools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"agent-overflow/internal/errorsx"
)

// Root is a session's workspace directory, absolute and with every symlink
// resolved. OpenRoot is its only constructor, so a Root always names an
// existing directory.
type Root struct{ path string }

// OpenRoot resolves dir and checks that it is a directory.
func OpenRoot(dir string) (Root, error) {
	if strings.TrimSpace(dir) == "" {
		return Root{}, errors.New("readonlytools: workspace directory is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Root{}, fmt.Errorf("readonlytools: workspace %s: %w", dir, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return Root{}, fmt.Errorf("readonlytools: workspace %s: %w", dir, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return Root{}, fmt.Errorf("readonlytools: workspace %s: %w", dir, err)
	}
	if !info.IsDir() {
		return Root{}, fmt.Errorf("readonlytools: workspace %s is not a directory", dir)
	}
	return Root{path: resolved}, nil
}

// Path is the resolved workspace directory.
func (r Root) Path() string { return r.path }

// RelPath is a slash-separated path inside a Root, "." for the root itself.
// Root.Rel and Root.RelPathspec are its only constructors, so every path a
// tool hands to a child process or a walk has passed the containment check.
type RelPath struct{ slash string }

func (p RelPath) String() string { return p.slash }

func (p RelPath) isRoot() bool { return p.slash == "." }

var errOutside = errorsx.Public(codeInvalid, "That path is outside the workspace. Use a path relative to the workspace root.", nil)

// Rel resolves arg, a path relative to the root or an absolute path inside
// it, to an existing path within the root. Symlinks are resolved first, so
// one that leads outside the root is refused like a `..` escape.
func (r Root) Rel(arg string) (RelPath, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" || arg == "." {
		return RelPath{slash: "."}, nil
	}
	target := filepath.FromSlash(arg)
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.path, target)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, ok := r.contains(filepath.Clean(target)); !ok {
				return RelPath{}, errOutside
			}
			return RelPath{}, errorsx.Public(codeInvalid, "That path does not exist in the workspace.", err)
		}
		return RelPath{}, errorsx.Public(codeInvalid, "That path cannot be read.", err)
	}
	rel, ok := r.contains(resolved)
	if !ok {
		return RelPath{}, errOutside
	}
	return RelPath{slash: rel}, nil
}

// RelPathspec checks a git pathspec, which may name a file that no longer
// exists (a deleted file's history) or an in-workspace symlink tracked by git.
// The deepest existing ancestor is resolved through its symlinks and must stay
// inside the root, as must the lexical remainder. When arg itself names an
// existing in-workspace symlink, its own workspace-relative path is returned so
// git inspects the symlink entry rather than its target.
func (r Root) RelPathspec(arg string) (RelPath, error) {
	if strings.TrimSpace(arg) == "" {
		return RelPath{}, errorsx.Public(codeInvalid, "A path after -- must not be empty.", nil)
	}
	target := filepath.FromSlash(arg)
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.path, target)
	}
	target = filepath.Clean(target)
	existing, rest := target, ""
	var existingInfo os.FileInfo
	for {
		info, err := os.Lstat(existing)
		if err == nil {
			existingInfo = info
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return RelPath{}, errOutside
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return RelPath{}, errorsx.Public(codeInvalid, "That path cannot be read.", err)
	}
	rel, ok := r.contains(filepath.Join(resolved, rest))
	if !ok {
		return RelPath{}, errOutside
	}
	if rest == "" && existingInfo.Mode()&os.ModeSymlink != 0 {
		parentResolved, err := filepath.EvalSymlinks(filepath.Dir(existing))
		if err != nil {
			return RelPath{}, errorsx.Public(codeInvalid, "That path cannot be read.", err)
		}
		linkRel, ok := r.contains(filepath.Join(parentResolved, filepath.Base(existing)))
		if !ok {
			return RelPath{}, errOutside
		}
		return RelPath{slash: linkRel}, nil
	}
	return RelPath{slash: rel}, nil
}

// isRepo reports whether the root is a repository's top level: a .git
// directory, or a linked worktree's .git file.
func (r Root) isRepo() bool {
	_, err := os.Lstat(filepath.Join(r.path, ".git"))
	return err == nil
}

// contains reports abs as a slash path relative to the root when it is the
// root or lies beneath it.
func (r Root) contains(abs string) (string, bool) {
	rel, err := filepath.Rel(r.path, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}
