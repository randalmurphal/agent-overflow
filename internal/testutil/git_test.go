package testutil

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/mockexec"
)

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// checkInitialRepo fails unless repo is InitGitRepo's repository: branch
// main, the fixture identity, one commit of README.txt, no sample hooks,
// and a clean tree by the plumbing check, which does not refresh the
// index itself.
func checkInitialRepo(t *testing.T, repo string) {
	t.Helper()
	if got := gitOutput(t, repo, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Errorf("branch = %q, want main", got)
	}
	if got := gitOutput(t, repo, "config", "user.name"); got != "Agent Overflow" {
		t.Errorf("user.name = %q", got)
	}
	if got := gitOutput(t, repo, "config", "user.email"); got != "agent-overflow@example.com" {
		t.Errorf("user.email = %q", got)
	}
	if got := gitOutput(t, repo, "log", "--format=%s"); got != "initial commit" {
		t.Errorf("log = %q, want one initial commit", got)
	}
	if got := gitOutput(t, repo, "ls-files"); got != "README.txt" {
		t.Errorf("tracked files = %q, want README.txt", got)
	}
	if body, err := os.ReadFile(filepath.Join(repo, "README.txt")); err != nil || string(body) != "hello\n" {
		t.Errorf("README.txt = %q, %v", body, err)
	}
	if err := RunGitAllowError(repo, "diff-index", "--quiet", "HEAD"); err != nil {
		t.Errorf("the tree differs from HEAD before any refresh: %v", err)
	}
	if got := gitOutput(t, repo, "status", "--porcelain"); got != "" {
		t.Errorf("status = %q, want clean", got)
	}
	hooks, err := os.ReadDir(filepath.Join(repo, ".git", "hooks"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(hooks) != 0 {
		t.Errorf("the repository carries hooks: %v", hooks)
	}
}

func TestInitGitRepoBuildsTheInitialRepository(t *testing.T) {
	t.Parallel()
	checkInitialRepo(t, InitGitRepo(t))
}

// Copies share nothing: a commit in one is not in another, and each has
// its own object store.
func TestInitGitRepoCopiesAreIndependent(t *testing.T) {
	t.Parallel()
	first, second := InitGitRepo(t), InitGitRepo(t)
	if err := os.WriteFile(filepath.Join(first, "more.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	RunGit(t, first, "add", "more.txt")
	RunGit(t, first, "commit", "-m", "second commit")
	if got := gitOutput(t, second, "rev-list", "--count", "HEAD"); got != "1" {
		t.Errorf("the other copy has %s commits, want 1", got)
	}
	head := gitOutput(t, first, "rev-parse", "HEAD")
	if err := RunGitAllowError(second, "cat-file", "-e", head); err == nil {
		t.Error("a commit made in one copy is in another's object store")
	}
	checkInitialRepo(t, second)
}

func TestInitGitRepoWithOriginTracksItsOwnOrigin(t *testing.T) {
	t.Parallel()
	repo, bare := InitGitRepoWithOrigin(t)
	checkInitialRepo(t, repo)
	if got := gitOutput(t, repo, "remote", "get-url", "origin"); got != bare {
		t.Errorf("origin = %q, want %q", got, bare)
	}
	if got := gitOutput(t, repo, "rev-parse", "--abbrev-ref", "main@{upstream}"); got != "origin/main" {
		t.Errorf("upstream = %q, want origin/main", got)
	}
	if got, want := gitOutput(t, bare, "rev-parse", "main"), gitOutput(t, repo, "rev-parse", "HEAD"); got != want {
		t.Errorf("origin main = %s, want the clone's HEAD %s", got, want)
	}
	if got := gitOutput(t, bare, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Errorf("origin is bare = %q", got)
	}

	other, otherBare := InitGitRepoWithOrigin(t)
	AdvanceOriginMain(t, bare)
	RunGit(t, repo, "fetch", "origin")
	if got := gitOutput(t, repo, "rev-list", "--count", "main..origin/main"); got != "1" {
		t.Errorf("after an upstream push the clone is %s behind, want 1", got)
	}
	RunGit(t, other, "fetch", "origin")
	if got := gitOutput(t, other, "rev-list", "--count", "main..origin/main"); got != "0" {
		t.Errorf("a push to one origin reached another copy's (%s): %s behind", otherBare, got)
	}
}

// The origin path reads back whole when it holds characters git config
// treats specially: '#' and ';' start a comment, '\' and '"' escape. A
// subtest's name, '#' included, is part of its t.TempDir path.
func TestInitGitRepoWithOriginNamesAnyOriginPath(t *testing.T) {
	t.Parallel()
	t.Run("pr#7", func(t *testing.T) {
		t.Parallel()
		repo, bare := InitGitRepoWithOrigin(t)
		if !strings.Contains(bare, "#") {
			t.Fatalf("the origin path %q holds no '#'", bare)
		}
		if got := gitOutput(t, repo, "remote", "get-url", "origin"); got != bare {
			t.Errorf("origin = %q, want %q", got, bare)
		}
		RunGit(t, repo, "fetch", "origin")
	})
	t.Run("quoted", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("'\\' and '\"' are not file name characters")
		}
		files, err := originRepoSnapshot.load(t)
		if err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		bare := filepath.Join(t.TempDir(), `a\b"c#d;e`)
		if err := materializeRepo(files, repo, bare); err != nil {
			t.Fatal(err)
		}
		if got := gitOutput(t, repo, "remote", "get-url", "origin"); got != bare {
			t.Errorf("origin = %q, want %q", got, bare)
		}
	})
}

// A failed build is returned to its caller and the next load builds again.
func TestGitRepoSnapshotRetriesAFailedBuild(t *testing.T) {
	t.Parallel()
	builds := 0
	snapshot := &gitRepoSnapshot{build: func(dir string) error {
		builds++
		if builds == 1 {
			return errors.New("injected build failure")
		}
		return buildPlainRepo(dir)
	}}
	if _, err := snapshot.load(t); err == nil {
		t.Fatal("the failed build was not returned")
	}
	files, err := snapshot.load(t)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if _, err := snapshot.load(t); err != nil || builds != 2 {
		t.Fatalf("third load built again: builds = %d, err = %v", builds, err)
	}
	repo := t.TempDir()
	if err := materializeRepo(files, repo, ""); err != nil {
		t.Fatal(err)
	}
	checkInitialRepo(t, repo)
}

// After the first build each helper starts one git process: the index
// refresh. Counted through a git on PATH that logs each start, so the test
// sets the environment and stays serial.
func TestInitGitRepoStartsOneGitProcessPerCall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the counting git is a shell script")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Build both snapshots before counting.
	InitGitRepo(t)
	InitGitRepoWithOrigin(t)

	// The quote checks that the script takes both paths as data.
	dir := filepath.Join(t.TempDir(), "it's")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "starts.log")
	t.Setenv("AO_TEST_GIT_LOG", log)
	t.Setenv("AO_TEST_REAL_GIT", gitPath)
	mockexec.WriteIn(t, dir, "git", "#!/bin/sh\necho \"$*\" >> \"$AO_TEST_GIT_LOG\"\nexec \"$AO_TEST_REAL_GIT\" \"$@\"\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	starts := func() []string {
		body, err := os.ReadFile(log)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(body)), "\n")
	}

	InitGitRepo(t)
	if got := starts(); len(got) != 1 {
		t.Errorf("InitGitRepo started %d git processes, want 1: %q", len(got), got)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	InitGitRepoWithOrigin(t)
	if got := starts(); len(got) != 1 {
		t.Errorf("InitGitRepoWithOrigin started %d git processes, want 1: %q", len(got), got)
	}
}
