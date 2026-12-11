// Package harness holds the backend-side engines of the agent test
// harness: workspace git fixtures, and the wire-level event replayer.
// The RPC surface that drives them lives in `internal/harnessrpc`; the
// mock-provider script format and control wire
// live in the scenario/ and control/ subpackages.
package harness

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"agent-overflow/internal/workspacepath"
)

// RepoSpec describes a throwaway git repository a seed builds for a
// project workspace, so git-dependent features (checkpoints, diffs,
// git status, branches) operate on real history instead of stubs.
type RepoSpec struct {
	// DefaultBranch defaults to "main".
	DefaultBranch string `json:"defaultBranch,omitempty"`
	// Commits apply in order; each writes its files, stages everything,
	// and commits. An empty list still produces a repo with one empty
	// initial commit so HEAD exists.
	Commits []CommitSpec `json:"commits,omitempty"`
	// Branches are extra local branches created at the final commit and
	// left UNCHECKED OUT (the repo stays on DefaultBranch). A worktree
	// attaching an existing branch needs one that no checkout holds —
	// git refuses a branch that is already checked out somewhere — so
	// this is deliberately not a checkout list.
	Branches []string `json:"branches,omitempty"`
	// Dirty files are written after the last commit and left unstaged —
	// the state diff views and git-status badges light up on.
	Dirty map[string]string `json:"dirty,omitempty"`
}

// CommitSpec is one commit: file contents by workspace-relative path.
type CommitSpec struct {
	Message string            `json:"message,omitempty"`
	Files   map[string]string `json:"files,omitempty"`
}

// CreateRepo materialises spec at dir (created; must not already
// contain a .git). Identity comes from repo-local config so the result
// is independent of the harness HOME's .gitconfig.
//
// The .git directory is a copy of a template git builds once per process
// (repoTemplates): the default spec, an empty history on main, starts no
// git process; any other history starts one per commit step, plus one to
// point HEAD at a branch other than main.
func CreateRepo(dir string, spec RepoSpec) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("harness: create repo dir: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return fmt.Errorf("harness: %s is already a git repository", dir)
	}
	template, err := repoTemplates.load()
	if err != nil {
		return err
	}

	branch := spec.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	if len(spec.Commits) == 0 && branch == "main" {
		if err := template.committed.writeTo(dir); err != nil {
			return err
		}
	} else if err := createHistory(dir, template.initialized, branch, spec.Commits); err != nil {
		return err
	}

	// After the history exists, so every extra branch points at a real
	// commit; git's own name validation is the gate on the values.
	for _, extra := range spec.Branches {
		if strings.TrimSpace(extra) == "" {
			return fmt.Errorf("harness: branch name must be non-empty")
		}
		if err := runGit(dir, "branch", extra); err != nil {
			return err
		}
	}

	if err := writeWorkspaceFiles(dir, spec.Dirty); err != nil {
		return fmt.Errorf("harness: dirty files: %w", err)
	}
	return nil
}

// createHistory writes the uncommitted template at dir, points HEAD at
// branch, and commits each of commits in order, or one empty initial
// commit when there are none. symbolic-ref refuses an invalid branch name
// as `git init -b` does.
func createHistory(dir string, initialized gitDirTemplate, branch string, commits []CommitSpec) error {
	if err := initialized.writeTo(dir); err != nil {
		return err
	}
	if branch != "main" {
		if err := runGit(dir, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
			return err
		}
	}
	if len(commits) == 0 {
		commits = []CommitSpec{{Message: initialCommitMessage}}
	}
	for i, commit := range commits {
		if err := writeWorkspaceFiles(dir, commit.Files); err != nil {
			return fmt.Errorf("harness: commit %d: %w", i+1, err)
		}
		if err := runGit(dir, "add", "-A"); err != nil {
			return err
		}
		msg := commit.Message
		if msg == "" {
			msg = fmt.Sprintf("commit %d", i+1)
		}
		if err := runGit(dir, "commit", "--allow-empty", "-m", msg); err != nil {
			return err
		}
	}
	return nil
}

const initialCommitMessage = "initial commit"

// repoTemplates holds the .git directories CreateRepo copies: initialized
// is a new repository on main with the harness identity, and committed is
// the same repository after its empty initial commit, the whole history
// of the default spec. Every copy of committed holds the same commit,
// dated when the template was built.
var repoTemplates = &repoTemplateCache{}

type repoTemplate struct {
	initialized, committed gitDirTemplate
}

// repoTemplateCache builds the template on the first load and returns the
// same one after. A failed build is returned and the next load builds
// again.
type repoTemplateCache struct {
	mu       sync.Mutex
	template *repoTemplate
}

func (c *repoTemplateCache) load() (*repoTemplate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.template != nil {
		return c.template, nil
	}
	template, err := buildRepoTemplate()
	if err != nil {
		return nil, err
	}
	c.template = template
	return template, nil
}

// buildRepoTemplate builds the template with git in a temporary directory,
// which it removes. Plain init and symbolic-ref name the branch on every
// git version, which `init -b` does not.
func buildRepoTemplate() (_ *repoTemplate, err error) {
	dir, err := os.MkdirTemp("", "ao-harness-repo-template-")
	if err != nil {
		return nil, fmt.Errorf("harness: create repo template dir: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("harness: remove repo template dir: %w", removeErr))
		}
	}()
	for _, args := range [][]string{
		{"init"},
		{"symbolic-ref", "HEAD", "refs/heads/main"},
		{"config", "user.name", "Agent Overflow Harness"},
		{"config", "user.email", "harness@agent-overflow.invalid"},
		{"config", "commit.gpgsign", "false"},
		{"config", "maintenance.auto", "false"},
		{"config", "gc.auto", "0"},
	} {
		if err := runGit(dir, args...); err != nil {
			return nil, err
		}
	}
	initialized, err := readGitDir(dir)
	if err != nil {
		return nil, err
	}
	if err := runGit(dir, "commit", "--allow-empty", "-m", initialCommitMessage); err != nil {
		return nil, err
	}
	committed, err := readGitDir(dir)
	if err != nil {
		return nil, err
	}
	return &repoTemplate{initialized: initialized, committed: committed}, nil
}

// gitDirTemplate is a .git directory held in memory, parents before
// children.
type gitDirTemplate []gitDirEntry

type gitDirEntry struct {
	// name is slash-separated and relative to the work tree: .git/...
	name string
	dir  bool
	perm fs.FileMode
	data []byte
}

// readGitDir reads root/.git, leaving out the sample hooks git init
// writes. It fails when a file names root, which would leave every copy
// pointing at the removed build directory.
func readGitDir(root string) (gitDirTemplate, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("harness: read repo template: %w", err)
	}
	var entries gitDirTemplate
	err = filepath.WalkDir(filepath.Join(root, ".git"), func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			entries = append(entries, gitDirEntry{name: name, dir: true, perm: info.Mode().Perm()})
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
		if bytes.Contains(data, []byte(root)) || bytes.Contains(data, []byte(resolved)) {
			return fmt.Errorf("%s names the build directory %s", name, root)
		}
		entries = append(entries, gitDirEntry{name: name, perm: info.Mode().Perm(), data: data})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("harness: read repo template: %w", err)
	}
	return entries, nil
}

// writeTo writes the template under root. Every directory and file must
// be new, so a copy never merges into an existing .git.
func (t gitDirTemplate) writeTo(root string) error {
	for _, entry := range t {
		full := filepath.Join(root, filepath.FromSlash(entry.name))
		if entry.dir {
			if err := os.Mkdir(full, entry.perm); err != nil {
				return fmt.Errorf("harness: write repo template: %w", err)
			}
			continue
		}
		if err := writeNewFile(full, entry.data, entry.perm); err != nil {
			return fmt.Errorf("harness: write repo template: %w", err)
		}
	}
	return nil
}

func writeNewFile(name string, data []byte, perm fs.FileMode) error {
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

// writeWorkspaceFiles writes each rel→content pair under root,
// validating every path through the shared workspace-relative rules so
// a seed spec can't escape its own repo dir.
func writeWorkspaceFiles(root string, files map[string]string) error {
	for rel, content := range files {
		clean, err := workspacepath.NormalizeRelative(rel)
		if err != nil {
			return fmt.Errorf("file %q: %w", rel, err)
		}
		full := filepath.Join(root, clean)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("file %q: %w", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return fmt.Errorf("file %q: %w", rel, err)
		}
	}
	return nil
}

// fixtureGitEnv pins a fixture git command to the repository at dir. Git
// exports GIT_DIR to processes it spawns from a linked worktree (hooks,
// aliases, `git bisect run`); inherited, it would point the fixture's init,
// config and commits at that worktree and its shared config instead of a
// new repository. Global and system config stay out for the same reason:
// the fixture must not run a developer's hooks path or signing setup.
func fixtureGitEnv(dir string) []string {
	env := os.Environ()
	kept := env[:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_") {
			kept = append(kept, kv)
		}
	}
	return append(kept,
		"GIT_DIR="+filepath.Join(dir, ".git"),
		"GIT_WORK_TREE="+dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
}

func runGit(dir string, args ...string) error {
	// Disable auto-maintenance and auto-gc so fixture git commands never detach
	// a background `git maintenance run --auto` that races readGitDir or
	// os.RemoveAll with `.git/objects/maintenance.lock`.
	fullArgs := append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = fixtureGitEnv(dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("harness: git %s in %s: %w: %s", strings.Join(args, " "), dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// AddWorktree creates a linked worktree of the repository at repoDir,
// checked out at worktreeDir on a new branch. Parent directories of
// worktreeDir are created; worktreeDir itself must not exist, because
// git refuses to attach a worktree onto occupied state and a silent
// reuse would hand back someone else's checkout.
func AddWorktree(repoDir, worktreeDir, branch string) error {
	if strings.TrimSpace(branch) == "" {
		return fmt.Errorf("harness: worktree branch must be non-empty")
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return fmt.Errorf("harness: %s is not a git repository: %w", repoDir, err)
	}
	if _, err := os.Lstat(worktreeDir); err == nil {
		return fmt.Errorf("harness: worktree path %s already exists", worktreeDir)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("harness: inspect %s: %w", worktreeDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(worktreeDir), 0o755); err != nil {
		return fmt.Errorf("harness: create worktree parent: %w", err)
	}
	return runGit(repoDir, "worktree", "add", "-b", branch, worktreeDir)
}
