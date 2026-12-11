package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestCreateRepoBuildsHistoryAndDirtyState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	err := CreateRepo(dir, RepoSpec{
		Commits: []CommitSpec{
			{Message: "first", Files: map[string]string{"src/main.go": "package main\n"}},
			{Message: "second", Files: map[string]string{"src/main.go": "package main // v2\n", "README.md": "hi\n"}},
		},
		Dirty: map[string]string{"src/main.go": "package main // dirty\n"},
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}

	log := gitOut(t, dir, "log", "--format=%s")
	if !strings.Contains(log, "second") || !strings.Contains(log, "first") {
		t.Fatalf("log = %q", log)
	}
	branch := gitOut(t, dir, "branch", "--show-current")
	if strings.TrimSpace(branch) != "main" {
		t.Fatalf("branch = %q, want main", branch)
	}
	status := gitOut(t, dir, "status", "--porcelain")
	if !strings.Contains(status, "src/main.go") {
		t.Fatalf("dirty file missing from status: %q", status)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src/main.go"))
	if err != nil || !strings.Contains(string(data), "dirty") {
		t.Fatalf("dirty content = %q, %v", data, err)
	}
}

func TestCreateRepoExtraBranchesExistUncheckedOut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	err := CreateRepo(dir, RepoSpec{
		Commits:  []CommitSpec{{Message: "first", Files: map[string]string{"a.txt": "a\n"}}},
		Branches: []string{"existing-work", "feature/nested"},
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	branches := gitOut(t, dir, "branch", "--format=%(refname:short)")
	for _, want := range []string{"main", "existing-work", "feature/nested"} {
		if !strings.Contains(branches, want) {
			t.Fatalf("branch %q missing from %q", want, branches)
		}
	}
	// The point of the field: the extra branches are attachable, which
	// means nothing may have them checked out.
	if current := strings.TrimSpace(gitOut(t, dir, "branch", "--show-current")); current != "main" {
		t.Fatalf("current branch = %q, want main", current)
	}
}

func TestCreateRepoRejectsBlankBranchName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	if err := CreateRepo(dir, RepoSpec{Branches: []string{"  "}}); err == nil {
		t.Fatal("CreateRepo accepted a blank branch name")
	}
}

func TestCreateRepoEmptySpecStillHasHead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	if err := CreateRepo(dir, RepoSpec{}); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if out := gitOut(t, dir, "rev-parse", "HEAD"); strings.TrimSpace(out) == "" {
		t.Fatal("no HEAD commit")
	}
}

func TestCreateRepoRejectsEscapingPathsAndExistingRepo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	err := CreateRepo(dir, RepoSpec{Commits: []CommitSpec{{Files: map[string]string{"../escape.txt": "x"}}}})
	if err == nil {
		t.Fatal("CreateRepo accepted a parent-escaping path")
	}
	if err := CreateRepo(dir, RepoSpec{}); err == nil {
		// dir now has a .git from the failed attempt's init; a second
		// CreateRepo must refuse rather than layer histories.
		t.Fatal("CreateRepo re-initialised an existing repository")
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

// Git exports GIT_DIR to the processes it spawns from a linked worktree
// (hooks, aliases, `git bisect run`). A fixture created under that
// environment must still be its own repository: the enclosing worktree's
// history and shared config stay untouched.
func TestCreateRepoIgnoresInheritedGitDir(t *testing.T) {
	outer := filepath.Join(t.TempDir(), "outer")
	if err := CreateRepo(outer, RepoSpec{Commits: []CommitSpec{{Message: "outer", Files: map[string]string{"outer.txt": "x"}}}}); err != nil {
		t.Fatal(err)
	}
	outerHead := strings.TrimSpace(gitOut(t, outer, "rev-parse", "HEAD"))
	outerConfig, err := os.ReadFile(filepath.Join(outer, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(outer, ".git"))
	t.Setenv("GIT_WORK_TREE", outer)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(outer, ".git", "index"))

	dir := filepath.Join(t.TempDir(), "fixture")
	if err := CreateRepo(dir, RepoSpec{Commits: []CommitSpec{{Message: "init", Files: map[string]string{"README.md": "# fixture\n"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "HEAD")); err != nil {
		t.Fatalf("fixture has no repository of its own: %v", err)
	}
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
	if got := strings.TrimSpace(gitOut(t, outer, "rev-parse", "HEAD")); got != outerHead {
		t.Fatalf("fixture committed onto the enclosing repository: %s -> %s", outerHead, got)
	}
	if got, err := os.ReadFile(filepath.Join(outer, ".git", "config")); err != nil || string(got) != string(outerConfig) {
		t.Fatalf("fixture rewrote the enclosing repository config:\n%s", got)
	}
	if log := gitOut(t, dir, "log", "--format=%s"); strings.TrimSpace(log) != "init" {
		t.Fatalf("fixture history = %q, want init", log)
	}
}

func TestAddWorktreeLinksToTheSourceRepository(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "workspaces", "app")
	if err := CreateRepo(repo, RepoSpec{}); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(root, "worktrees", "app", "feature-x")
	if err := AddWorktree(repo, worktree, "feature-x"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	common := strings.TrimSpace(gitOut(t, worktree, "rev-parse", "--git-common-dir"))
	resolved, err := filepath.EvalSymlinks(common)
	if err != nil {
		t.Fatal(err)
	}
	wantCommon, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if resolved != wantCommon {
		t.Fatalf("--git-common-dir = %s, want %s", resolved, wantCommon)
	}
	if branch := strings.TrimSpace(gitOut(t, worktree, "branch", "--show-current")); branch != "feature-x" {
		t.Fatalf("worktree branch = %q, want feature-x", branch)
	}
	if branch := strings.TrimSpace(gitOut(t, repo, "branch", "--show-current")); branch != "main" {
		t.Fatalf("source repo moved off main: %q", branch)
	}
	if head := strings.TrimSpace(gitOut(t, worktree, "rev-parse", "HEAD")); head == "" {
		t.Fatal("worktree has no HEAD commit")
	}
}

func TestAddWorktreeRefusesBlankBranchExistingPathAndNonRepo(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := CreateRepo(repo, RepoSpec{}); err != nil {
		t.Fatal(err)
	}
	if err := AddWorktree(repo, filepath.Join(root, "wt"), "  "); err == nil {
		t.Fatal("AddWorktree accepted a blank branch name")
	}
	occupied := filepath.Join(root, "occupied")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := AddWorktree(repo, occupied, "b1"); err == nil {
		t.Fatal("AddWorktree accepted an existing worktree path")
	}
	if err := AddWorktree(filepath.Join(root, "missing"), filepath.Join(root, "wt2"), "b2"); err == nil {
		t.Fatal("AddWorktree accepted a directory that is not a repository")
	}
}

// createRepoShapes are the RepoSpec shapes seeds use: the empty default
// (ao-harness clone-workspaces, most seeds), history on a custom branch,
// and history with extra branches and dirty files.
var createRepoShapes = []struct {
	name string
	spec RepoSpec
	// The repository CreateRepo must leave: HEAD's branch, every local
	// branch, the subjects newest first, and `git status --porcelain`.
	head, branches, log, status string
}{
	{
		name: "default", spec: RepoSpec{},
		head: "main", branches: "main\n", log: "initial commit\n",
	},
	{
		name: "custom-branch", spec: RepoSpec{DefaultBranch: "release/v1"},
		head: "release/v1", branches: "release/v1\n", log: "initial commit\n",
	},
	{
		name: "commits", spec: RepoSpec{Commits: []CommitSpec{
			{Message: "first", Files: map[string]string{"a.txt": "a\n", "src/b.go": "package b\n"}},
			{Files: map[string]string{"a.txt": "a2\n", "docs/c.md": "c\n"}},
			{Message: "third", Files: map[string]string{"src/b.go": "package b // v3\n"}},
		}},
		head: "main", branches: "main\n", log: "third\ncommit 2\nfirst\n",
	},
	{
		name: "branches-dirty", spec: RepoSpec{
			Commits:  []CommitSpec{{Message: "first", Files: map[string]string{"a.txt": "a\n"}}},
			Branches: []string{"existing-work", "feature/nested"},
			Dirty:    map[string]string{"a.txt": "dirty\n", "new.txt": "new\n"},
		},
		head: "main", branches: "existing-work\nfeature/nested\nmain\n", log: "first\n",
		status: " M a.txt\n?? new.txt\n",
	},
	{
		name: "default-branches-dirty", spec: RepoSpec{
			Branches: []string{"existing-work"},
			Dirty:    map[string]string{"notes/todo.md": "todo\n"},
		},
		head: "main", branches: "existing-work\nmain\n", log: "initial commit\n",
		status: "?? notes/\n",
	},
}

// Every shape is a sound repository holding exactly its spec, with the
// harness identity in repo-local config.
func TestCreateRepoShapes(t *testing.T) {
	for _, shape := range createRepoShapes {
		t.Run(shape.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "repo")
			if err := CreateRepo(dir, shape.spec); err != nil {
				t.Fatalf("CreateRepo: %v", err)
			}
			gitOut(t, dir, "fsck", "--strict", "--no-progress")
			for _, check := range []struct {
				args []string
				want string
			}{
				{[]string{"symbolic-ref", "--short", "HEAD"}, shape.head + "\n"},
				{[]string{"branch", "--format=%(refname:short)"}, shape.branches},
				{[]string{"log", "--format=%s"}, shape.log},
				{[]string{"status", "--porcelain"}, shape.status},
				{[]string{"log", "-1", "--format=%an <%ae>|%cn <%ce>"}, "Agent Overflow Harness <harness@agent-overflow.invalid>|Agent Overflow Harness <harness@agent-overflow.invalid>\n"},
				{[]string{"config", "--local", "--get-regexp", "^(user|commit|maintenance|gc)\\."}, "user.name Agent Overflow Harness\nuser.email harness@agent-overflow.invalid\ncommit.gpgsign false\nmaintenance.auto false\ngc.auto 0\n"},
			} {
				if got := gitOut(t, dir, check.args...); got != check.want {
					t.Errorf("git %s = %q, want %q", strings.Join(check.args, " "), got, check.want)
				}
			}
		})
	}
}

// symbolic-ref gates DefaultBranch as `git init -b` did.
func TestCreateRepoRejectsInvalidDefaultBranch(t *testing.T) {
	for _, branch := range []string{"  ", "a..b", "bad name", "x.lock", "x/", "a@{b"} {
		if err := CreateRepo(filepath.Join(t.TempDir(), "repo"), RepoSpec{DefaultBranch: branch}); err == nil {
			t.Errorf("CreateRepo accepted default branch %q", branch)
		}
	}
}

// The default spec copies the committed template, so it needs no git
// once the template exists; dirty files are written, not committed.
func TestCreateRepoDefaultSpecStartsNoGit(t *testing.T) {
	if _, err := repoTemplates.load(); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	dir := filepath.Join(t.TempDir(), "repo")
	err := CreateRepo(dir, RepoSpec{Dirty: map[string]string{"a.txt": "a\n"}})
	t.Setenv("PATH", path)
	if err != nil {
		t.Fatalf("CreateRepo without git on PATH: %v", err)
	}
	if got := gitOut(t, dir, "status", "--porcelain"); got != "?? a.txt\n" {
		t.Fatalf("status = %q", got)
	}
}

// Concurrent first calls build one template between them, and the build
// leaves nothing in the temporary directory.
func TestCreateRepoConcurrentCallsAndTemplateCleanup(t *testing.T) {
	saved := repoTemplates
	repoTemplates = &repoTemplateCache{}
	t.Cleanup(func() { repoTemplates = saved })
	root := t.TempDir()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	errs := make([]error, 2*len(createRepoShapes))
	var wg sync.WaitGroup
	for i := range errs {
		spec := createRepoShapes[i%len(createRepoShapes)].spec
		wg.Go(func() { errs[i] = CreateRepo(filepath.Join(root, strconv.Itoa(i)), spec) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("CreateRepo %d: %v", i, err)
		}
		gitOut(t, filepath.Join(root, strconv.Itoa(i)), "rev-parse", "--verify", "HEAD")
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatalf("template build left %v in TMPDIR (%v)", entries, err)
	}
}

func TestCreateRepoRefusesExistingRepository(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	if err := CreateRepo(dir, RepoSpec{Branches: []string{"keep"}}); err != nil {
		t.Fatal(err)
	}
	head := gitOut(t, dir, "rev-parse", "HEAD")
	if err := CreateRepo(dir, RepoSpec{}); err == nil {
		t.Fatal("CreateRepo re-initialised an existing repository")
	}
	if err := CreateRepo(dir, RepoSpec{DefaultBranch: "other", Commits: []CommitSpec{{Message: "x"}}}); err == nil {
		t.Fatal("CreateRepo layered a history onto an existing repository")
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved from %s to %s", head, got)
	}
	if got := gitOut(t, dir, "branch", "--format=%(refname:short)"); got != "keep\nmain\n" {
		t.Fatalf("branches = %q", got)
	}
}

// A template file naming its build directory would point every copy at
// a removed path.
func TestReadGitDirRejectsBuildDirectoryPaths(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[core]\n\tworktree = " + root + "\n"
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readGitDir(root); err == nil || !strings.Contains(err.Error(), "names the build directory") {
		t.Fatalf("readGitDir = %v, want a build-directory error", err)
	}
}

func BenchmarkCreateRepo(b *testing.B) {
	for _, shape := range createRepoShapes {
		b.Run(shape.name, func(b *testing.B) {
			root := b.TempDir()
			for i := range b.N {
				if err := CreateRepo(filepath.Join(root, strconv.Itoa(i)), shape.spec); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
