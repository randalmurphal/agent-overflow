package testutil

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// InitGitRepo creates a temporary git repository with an initial commit and
// returns its path. The repo uses "main" as the default branch.
//
// The repository is a copy of one built once per process (gitRepoSnapshot),
// so a call starts one git process, the index refresh, instead of five.
// Every copy holds the same commit.
func InitGitRepo(t *testing.T) string {
	t.Helper()
	files, err := plainRepoSnapshot.load(t)
	if err != nil {
		t.Fatalf("build template repository: %v", err)
	}
	repo := t.TempDir()
	if err := materializeRepo(files, repo, ""); err != nil {
		t.Fatalf("copy template repository: %v", err)
	}
	return repo
}

// InitGitRepoWithOrigin creates a bare repository plus a working clone
// that has it as `origin` with `main` pushed and tracking. Returns
// (workingRepo, barePath).
//
// The bare repo is a local path, so nothing here touches a network: it
// behaves like a real remote for fetch/push/ahead-behind purposes while
// staying inside t.TempDir(). Both are copies of a pair built once per
// process, as InitGitRepo's repository is.
func InitGitRepoWithOrigin(t *testing.T) (string, string) {
	t.Helper()
	files, err := originRepoSnapshot.load(t)
	if err != nil {
		t.Fatalf("build template repository with origin: %v", err)
	}
	bare := t.TempDir()
	if err := os.CopyFS(bare, subFS(files, snapshotBare)); err != nil {
		t.Fatalf("copy template origin: %v", err)
	}
	repo := t.TempDir()
	if err := materializeRepo(files, repo, bare); err != nil {
		t.Fatalf("copy template repository: %v", err)
	}
	return repo, bare
}

// gitRepoSnapshot is a repository, and for InitGitRepoWithOrigin its bare
// origin, held in memory: the first load builds them with git in a
// directory of the calling test's and reads every file but the sample
// hooks; later loads return the same files. A failed build is returned
// and the next load builds again. The files live in memory rather than in
// a fixturedir directory so the packages that call these helpers need no
// fixturedir.Guard.
type gitRepoSnapshot struct {
	mu    sync.Mutex
	files fstest.MapFS
	// build writes the repository at dir/snapshotRepo and, when the
	// snapshot has one, its origin at dir/snapshotBare.
	build func(dir string) error
}

const (
	snapshotRepo = "repo"
	snapshotBare = "bare"
	// originToken is the clone's remote.origin.url in the snapshot;
	// materializeRepo writes each copy's own bare path in its place.
	originToken = "@@testutil-origin-path@@"
)

var (
	plainRepoSnapshot  = &gitRepoSnapshot{build: buildPlainRepo}
	originRepoSnapshot = &gitRepoSnapshot{build: buildOriginRepo}
)

func (s *gitRepoSnapshot) load(t *testing.T) (fstest.MapFS, error) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files != nil {
		return s.files, nil
	}
	dir := t.TempDir()
	if err := s.build(dir); err != nil {
		return nil, err
	}
	files, err := readRepoSnapshot(dir)
	if err != nil {
		return nil, err
	}
	s.files = files
	return files, nil
}

func buildPlainRepo(dir string) error {
	repo := filepath.Join(dir, snapshotRepo)
	if err := os.Mkdir(repo, 0o755); err != nil {
		return err
	}
	if err := RunGitAllowError(repo, "init", "-b", "main"); err != nil {
		if err := RunGitAllowError(repo, "init"); err != nil {
			return err
		}
		if err := RunGitAllowError(repo, "checkout", "-b", "main"); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.txt"), []byte("hello\n"), 0o644); err != nil {
		return fmt.Errorf("write repo file: %w", err)
	}
	for _, args := range [][]string{
		{"config", "user.name", "Agent Overflow"},
		{"config", "user.email", "agent-overflow@example.com"},
		{"add", "README.txt"},
		{"commit", "-m", "initial commit"},
	} {
		if err := RunGitAllowError(repo, args...); err != nil {
			return err
		}
	}
	return nil
}

func buildOriginRepo(dir string) error {
	bare := filepath.Join(dir, snapshotBare)
	if err := os.Mkdir(bare, 0o755); err != nil {
		return err
	}
	if err := RunGitAllowError(bare, "init", "--bare", "-b", "main"); err != nil {
		if err := RunGitAllowError(bare, "init", "--bare"); err != nil {
			return err
		}
	}
	if err := buildPlainRepo(dir); err != nil {
		return err
	}
	repo := filepath.Join(dir, snapshotRepo)
	for _, args := range [][]string{
		{"remote", "add", "origin", bare},
		{"push", "-u", "origin", "main"},
		// Each copy names its own origin here (materializeRepo).
		{"config", "remote.origin.url", originToken},
	} {
		if err := RunGitAllowError(repo, args...); err != nil {
			return err
		}
	}
	return nil
}

// readRepoSnapshot reads the tree under dir, leaving out the sample hooks
// git init writes. It fails when a file names the build directory, which
// would leave every copy pointing at a removed directory.
func readRepoSnapshot(dir string) (fstest.MapFS, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	files := fstest.MapFS{}
	err = filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || file == dir {
			return err
		}
		name, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if entry.IsDir() {
			files[name] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", name)
		}
		if strings.HasSuffix(name, ".sample") && path.Base(path.Dir(name)) == "hooks" {
			return nil
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(dir)) || bytes.Contains(data, []byte(resolved)) {
			return fmt.Errorf("%s names the build directory %s", name, dir)
		}
		files[name] = &fstest.MapFile{Data: data, Mode: 0o644}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// materializeRepo copies the snapshot's repository into dir, which must
// be empty, naming bare as its origin, and refreshes the index so git
// sees the copied files, which have new inodes and times, as clean.
func materializeRepo(files fstest.MapFS, dir, bare string) error {
	repo := subFS(files, snapshotRepo)
	if bare != "" {
		// subFS's map is this call's own; the files are shared.
		config := *repo[".git/config"]
		config.Data = bytes.ReplaceAll(config.Data, []byte(originToken), []byte(gitConfigString(bare)))
		repo[".git/config"] = &config
	}
	if err := os.CopyFS(dir, repo); err != nil {
		return err
	}
	return RunGitAllowError(dir, "update-index", "-q", "--refresh")
}

// gitConfigString is value as a quoted git config value, so a path holding
// '#' or ';' (which start a comment), '\' or '"' reads back whole.
func gitConfigString(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

// subFS is the part of files under prefix, as its own MapFS.
func subFS(files fstest.MapFS, prefix string) fstest.MapFS {
	sub := fstest.MapFS{}
	for name, file := range files {
		if rest, ok := strings.CutPrefix(name, prefix+"/"); ok {
			sub[rest] = file
		}
	}
	return sub
}

// AdvanceOriginMain pushes one commit to bare's main branch through a
// throwaway sibling clone, simulating a collaborator pushing while the
// app's clone isn't looking. Returns once the bare repo has the new tip;
// clones of it are one commit behind until they fetch.
func AdvanceOriginMain(t *testing.T, bare string) {
	t.Helper()

	sibling := t.TempDir()
	RunGit(t, sibling, "clone", bare, ".")
	// Fixed filename (tests assert on it), fresh content every call so a
	// second advance against the same bare still has something to commit.
	const name = "outside.txt"
	body := fmt.Sprintf("upstream %d\n", time.Now().UnixNano())
	if err := os.WriteFile(filepath.Join(sibling, name), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	RunGit(t, sibling, "add", name)
	RunGit(t, sibling, "-c", "user.email=outside@example.com", "-c", "user.name=Outside",
		"commit", "-m", "upstream commit")
	RunGit(t, sibling, "push", "origin", "main")
}

// RunGit executes a git command and fails the test if it returns an error.
func RunGit(t *testing.T, cwd string, args ...string) {
	t.Helper()

	if err := RunGitAllowError(cwd, args...); err != nil {
		t.Fatalf("git %v failed: %v", args, err)
	}
}

// isolatedGitEnv drops inherited GIT_* variables. Git exports GIT_DIR to the
// processes it spawns from a linked worktree (hooks, aliases, `git bisect
// run`), and a test repo initialized under it would reinitialize that
// worktree and write into its shared config instead.
//
// It also hides the user's global and the system git config, so a url
// rewrite, identity or hook on the machine cannot change a fixture. A
// fixture that needs an identity or a setting carries its own and behaves
// the same on a machine that has neither.
func isolatedGitEnv() []string {
	env := os.Environ()
	kept := env[:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_") {
			kept = append(kept, kv)
		}
	}
	return append(kept, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
}

// RunGitAllowError executes a git command, returning any error instead of
// failing the test.
func RunGitAllowError(cwd string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	cmd.Env = isolatedGitEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w\n%s", err, string(output))
	}
	return nil
}

// GonePruneRepo builds a repo with a local bare "origin" so upstream
// tracking (and its "gone" state after remote deletion) behaves exactly
// as against a real remote:
//
//	merged-gone    pushed, merged into main (merge commit), deleted on remote
//	squashed-gone  pushed, remote deleted WITHOUT merging (tip not on main)
//	local-only     never pushed — has no upstream to be "gone"
//	main           default (origin/HEAD set); checked out
func GonePruneRepo(t *testing.T) string {
	t.Helper()
	repo := InitGitRepo(t)
	origin := t.TempDir()
	RunGit(t, origin, "init", "--bare")
	RunGit(t, repo, "remote", "add", "origin", origin)
	RunGit(t, repo, "push", "-u", "origin", "main")
	RunGit(t, repo, "remote", "set-head", "origin", "main")

	addBranchCommit := func(branch, file, subject string) {
		RunGit(t, repo, "checkout", "-b", branch, "main")
		if err := os.WriteFile(filepath.Join(repo, file), []byte(file), 0o644); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
		RunGit(t, repo, "add", file)
		RunGit(t, repo, "commit", "-m", subject)
	}

	addBranchCommit("merged-gone", "merged.txt", "work on merged-gone")
	RunGit(t, repo, "push", "-u", "origin", "merged-gone")
	RunGit(t, repo, "checkout", "main")
	RunGit(t, repo, "merge", "--no-ff", "merged-gone")
	RunGit(t, repo, "push", "origin", "--delete", "merged-gone")

	// Subject carries a '|' so delimiter handling in ref-listing parsers
	// stays exercised.
	addBranchCommit("squashed-gone", "squashed.txt", "squash | pipes kept")
	RunGit(t, repo, "push", "-u", "origin", "squashed-gone")
	RunGit(t, repo, "push", "origin", "--delete", "squashed-gone")

	addBranchCommit("local-only", "local.txt", "work on local-only")
	RunGit(t, repo, "checkout", "main")
	return repo
}

// CanonicalPath resolves symlinks and cleans the path; a path that does not
// exist resolves through its longest existing ancestor.
//
// This duplicates git.CanonicalPath intentionally to avoid a circular import
// (internal/git test files import testutil, so testutil cannot import
// internal/git). Production code should use git.CanonicalPath or
// git.SameFilesystemPath directly.
func CanonicalPath(t *testing.T, path string) string {
	if t != nil {
		t.Helper()
	}
	path = filepath.Clean(path)
	rest := ""
	for current := path; ; {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return path
		}
		rest = filepath.Join(filepath.Base(current), rest)
		current = parent
	}
}
