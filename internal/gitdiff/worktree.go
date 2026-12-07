package gitdiff

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// syntheticWorktreeTree is a temp-index tree object of the current
// worktree (committed + staged + unstaged + untracked-not-ignored),
// written into a temp object dir with the repo's objects as alternates
// so nothing lands in the user's .git.
type syntheticWorktreeTree struct {
	oid string
	env []string
	// head is the commit HEAD named when the snapshot was taken, or ""
	// when HEAD has no commit yet. The old side of a worktree diff is this
	// OID rather than HEAD, so a commit made while the diff is read cannot
	// change what a re-read returns.
	head    string
	release func() error
}

// IsGitRepository reports whether workspace is inside a (non-bare) git work
// tree. It answers false with no error for every case in which a diff would
// be invalid: no git binary, not a repo, a bare repo, a detached file system.
// The one error is ctx ending, because a killed probe is not a negative
// answer.
func IsGitRepository(ctx context.Context, workspace string) (bool, error) {
	stdout, _, code, err := runGit(ctx, workspace, nil, true, "rev-parse", "--is-inside-work-tree")
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("gitdiff: probe git repository: %w", ctxErr)
	}
	if err != nil || code != 0 {
		return false, nil
	}
	return strings.TrimSpace(stdout) == "true", nil
}

// headCommit returns the commit HEAD names, or "" on a fresh-init repo
// with no commits yet.
func headCommit(ctx context.Context, workspace string) (string, error) {
	stdout, _, code, err := runGit(ctx, workspace, nil, true, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", nil
	}
	return strings.TrimSpace(stdout), nil
}

// emptyTreeOID writes (into the temp object dir the env points at) and
// returns the empty tree, the old side of a fresh-init workspace diff.
func emptyTreeOID(ctx context.Context, workspace string, env []string) (string, error) {
	stdout, _, _, err := runGitWithStdin(ctx, workspace, env, nil, false, "mktree")
	if err != nil {
		return "", fmt.Errorf("gitdiff: write empty tree: %w", err)
	}
	oid := strings.TrimSpace(stdout)
	if oid == "" {
		return "", errors.New("gitdiff: mktree returned empty oid")
	}
	return oid, nil
}

func captureSyntheticWorktreeTree(ctx context.Context, workspace, tempRoot string) (syntheticWorktreeTree, error) {
	if tempRoot == "" {
		return syntheticWorktreeTree{}, errors.New("gitdiff: snapshot directory is required")
	}
	tempDir, err := os.MkdirTemp(tempRoot, "snapshot-")
	if err != nil {
		return syntheticWorktreeTree{}, fmt.Errorf("gitdiff: create snapshot dir: %w", err)
	}
	release := func() error {
		if err := os.RemoveAll(tempDir); err != nil {
			return fmt.Errorf("gitdiff: remove snapshot dir: %w", err)
		}
		return nil
	}
	fail := func(err error) (syntheticWorktreeTree, error) {
		return syntheticWorktreeTree{}, errors.Join(err, release())
	}

	indexPath := filepath.Join(tempDir, "index")
	objectPath := filepath.Join(tempDir, "objects")
	if err := os.MkdirAll(objectPath, 0o755); err != nil {
		return fail(fmt.Errorf("gitdiff: create temp object dir: %w", err))
	}
	repoObjectPath, err := gitObjectPath(ctx, workspace)
	if err != nil {
		return fail(err)
	}
	env := []string{
		"GIT_INDEX_FILE=" + indexPath,
		"GIT_OBJECT_DIRECTORY=" + objectPath,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + repoObjectPath,
	}
	head, err := headCommit(ctx, workspace)
	if err != nil {
		return fail(fmt.Errorf("gitdiff: probe HEAD: %w", err))
	}
	treeOID, err := writeWorktreeTree(ctx, workspace, env, head)
	if err != nil {
		return fail(err)
	}
	return syntheticWorktreeTree{
		oid:     treeOID,
		env:     env,
		head:    head,
		release: release,
	}, nil
}

func writeWorktreeTree(ctx context.Context, workspace string, env []string, head string) (string, error) {
	if !hasGitIndexFileEnv(env) {
		return "", errors.New("gitdiff: refusing to snapshot without temporary GIT_INDEX_FILE")
	}
	if head != "" {
		// Fast path: ask git against the real index (read-only via
		// --no-optional-locks) so clean tracked files use the warm stat cache
		// instead of reading and hashing every file in the repository against
		// a cold temp index. Fall back to the cold temp-index scan on any error.
		changed, fastOK := listWorktreeChangesWarm(ctx, workspace, head)
		if fastOK && len(changed) == 0 && beforeWorktreeHash == nil {
			// Worktree matches HEAD exactly: no temp index or write-tree needed.
			return head, nil
		}
		if _, _, _, err := runGit(ctx, workspace, env, false, "read-tree", head); err != nil {
			return "", fmt.Errorf("gitdiff: read-tree HEAD: %w", err)
		}
		if fastOK {
			if err := stageWorktreePathsNoFilters(ctx, workspace, env, changed); err != nil {
				return "", err
			}
		} else {
			if err := stageWorktreeNoFilters(ctx, workspace, env); err != nil {
				return "", err
			}
		}
	} else {
		// Fresh-init repo with no HEAD: stage untracked-not-ignored files.
		if err := stageWorktreeNoFilters(ctx, workspace, env); err != nil {
			return "", err
		}
	}

	tree, _, _, err := runGit(ctx, workspace, env, false, "write-tree")
	if err != nil {
		return "", fmt.Errorf("gitdiff: write-tree: %w", err)
	}
	treeOID := strings.TrimSpace(tree)
	if treeOID == "" {
		return "", errors.New("gitdiff: write-tree returned empty oid")
	}
	return treeOID, nil
}

func hasGitIndexFileEnv(env []string) bool {
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_INDEX_FILE=") && strings.TrimPrefix(entry, "GIT_INDEX_FILE=") != "" {
			return true
		}
	}
	return false
}

func gitObjectPath(ctx context.Context, workspace string) (string, error) {
	stdout, _, _, err := runGit(ctx, workspace, nil, false, "rev-parse", "--git-path", "objects")
	if err != nil {
		return "", fmt.Errorf("gitdiff: locate git object dir: %w", err)
	}
	path := strings.TrimSpace(stdout)
	if path == "" {
		return "", errors.New("gitdiff: git object dir was empty")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("gitdiff: resolve git object dir %q: %w", path, err)
	}
	return abs, nil
}

// beforeWorktreeHash, set only by serial tests, runs after the snapshot has
// listed and inspected the changed paths and before it reads any of them.
var beforeWorktreeHash func()

// listWorktreeChangesWarm lists every path where the working tree may differ
// from head by reading the repository's own index with --no-optional-locks.
// That leverages the warm stat cache so clean tracked files only lstat()
// instead of being read and hashed from scratch. Returns ok=false if any
// read-only probe fails (e.g. corrupt/missing real index), in which case the
// caller falls back to scanning against the cold temporary index.
func listWorktreeChangesWarm(ctx context.Context, workspace, head string) ([]string, bool) {
	// 1. Tracked worktree modifications, deletions, mode changes, and moved
	//    submodule HEADs relative to the real index (--ignore-submodules=dirty
	//    overrides diff.ignoreSubmodules=all so moved gitlinks are never
	//    hidden while dirty-only submodule worktrees keep the clean fast path).
	wdTracked, _, _, err := runGit(ctx, workspace, nil, false,
		"--no-optional-locks", "diff-files", "--ignore-submodules=dirty", "--name-only", "-z")
	if err != nil {
		return nil, false
	}
	// 2. Staged differences between the real index and HEAD.
	staged, _, _, err := runGit(ctx, workspace, nil, false,
		"--no-optional-locks", "diff-index", "--ignore-submodules=dirty", "--cached", "--name-only", "-z", head)
	if err != nil {
		return nil, false
	}
	// 3. Untracked, non-ignored files in the working tree.
	untracked, _, _, err := runGit(ctx, workspace, nil, false,
		"--no-optional-locks", "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, false
	}
	if wdTracked == "" && staged == "" && untracked == "" {
		return nil, true
	}
	var out []string
	for _, chunk := range [3]string{wdTracked, staged, untracked} {
		if chunk == "" {
			continue
		}
		for _, p := range strings.Split(chunk, "\x00") {
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out, true
}

func stageWorktreeNoFilters(ctx context.Context, workspace string, env []string) error {
	changed, _, _, err := runGit(ctx, workspace, env, false,
		"ls-files", "-z", "--modified", "--deleted", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("gitdiff: list worktree changes: %w", err)
	}
	return stageWorktreePathsNoFilters(ctx, workspace, env, strings.Split(changed, "\x00"))
}

func stageWorktreePathsNoFilters(ctx context.Context, workspace string, env []string, paths []string) error {
	// Partition once: deletions, repositories and symlinks need per-path
	// handling; the (overwhelmingly common) regular files batch into ONE
	// hash-object and ONE update-index so a large worktree doesn't fan out
	// O(files) subprocesses.
	//
	// A path can be removed after git lists it or after it is inspected
	// here, before git reads it. Such a path is staged as it now is, a
	// removal (a no-op for an untracked one); any other failure to read a
	// path fails the snapshot.
	seen := map[string]struct{}{}
	var deleted []string // batched `update-index --force-remove --stdin`
	var regular, repositories, singles []worktreePath
	var indexInfo strings.Builder // NUL-terminated `<mode> <oid>\t<path>` records
	writeIndexInfo := func(mode, oid, path string) {
		indexInfo.WriteString(mode)
		indexInfo.WriteByte(' ')
		indexInfo.WriteString(oid)
		indexInfo.WriteByte('\t')
		indexInfo.WriteString(path)
		indexInfo.WriteByte(0)
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		info, statErr := os.Lstat(filepath.Join(workspace, p))
		if isAbsent(statErr) {
			deleted = append(deleted, p)
			continue
		}
		if statErr != nil {
			return fmt.Errorf("gitdiff: inspect %s: %w", p, statErr)
		}
		switch {
		case info.IsDir():
			// A directory here is a repository of its own: a submodule, or
			// an untracked nested repository (listed with a trailing
			// slash). It is recorded as `git add` records it, a gitlink to
			// the commit it has checked out.
			repositories = append(repositories, worktreePath{path: strings.TrimSuffix(p, "/")})
		case info.Mode()&os.ModeSymlink != 0 || strings.ContainsRune(p, '\n'):
			// Symlinks hash their target text via stdin, and a path holding
			// a newline can't ride the LF-separated --stdin-paths batch.
			singles = append(singles, worktreePath{path: p, mode: info.Mode()})
		default:
			regular = append(regular, worktreePath{path: p, mode: info.Mode()})
		}
	}
	if beforeWorktreeHash != nil {
		beforeWorktreeHash()
	}
	for _, repository := range repositories {
		oid, err := nestedRepositoryHead(ctx, filepath.Join(workspace, repository.path))
		if (err != nil || oid == "") && removedFromWorktree(workspace, repository.path) {
			deleted = append(deleted, repository.path)
			continue
		}
		if err != nil {
			return fmt.Errorf("gitdiff: read repository %s: %w", repository.path, err)
		}
		if oid != "" {
			writeIndexInfo("160000", oid, repository.path)
		}
	}
	for _, single := range singles {
		oid, err := hashWorktreePathNoFilters(ctx, workspace, single.path, single.mode, env)
		if err != nil && removedFromWorktree(workspace, single.path) {
			deleted = append(deleted, single.path)
			continue
		}
		if err != nil {
			return fmt.Errorf("gitdiff: hash %s: %w", single.path, err)
		}
		if oid == "" {
			return fmt.Errorf("gitdiff: hash %s returned empty oid", single.path)
		}
		writeIndexInfo(gitIndexMode(single.mode), oid, single.path)
	}
	hashed, oids, removed, err := hashWorktreeFiles(ctx, workspace, env, regular)
	if err != nil {
		return err
	}
	deleted = append(deleted, removed...)
	for i, file := range hashed {
		writeIndexInfo(gitIndexMode(file.mode), oids[i], file.path)
	}
	if indexInfo.Len() > 0 {
		if _, _, _, err := runGitWithStdin(ctx, workspace, env, []byte(indexInfo.String()), false,
			"update-index", "-z", "--index-info"); err != nil {
			return fmt.Errorf("gitdiff: stage worktree changes: %w", err)
		}
	}
	if len(deleted) > 0 {
		stdin := strings.Join(deleted, "\x00") + "\x00"
		if _, _, _, err := runGitWithStdin(ctx, workspace, env, []byte(stdin), false,
			"update-index", "-z", "--force-remove", "--stdin"); err != nil {
			return fmt.Errorf("gitdiff: stage deletions: %w", err)
		}
	}
	return nil
}

// worktreePath is one listed path and the mode it was inspected with.
type worktreePath struct {
	path string
	mode os.FileMode
}

// hashWorktreeFiles writes the blobs of the regular files in one
// `hash-object --stdin-paths` batch and returns the files it hashed with
// their oids, in order. A file removed before git read it fails the batch;
// it is returned in removed and the batch runs again without it. A failure
// with no file removed is an error.
func hashWorktreeFiles(ctx context.Context, workspace string, env []string, files []worktreePath) (hashed []worktreePath, oids, removed []string, err error) {
	for len(files) > 0 {
		var stdin strings.Builder
		for _, file := range files {
			stdin.WriteString(file.path)
			stdin.WriteByte('\n')
		}
		stdout, _, _, runErr := runGitWithStdin(ctx, workspace, env, []byte(stdin.String()), false,
			"hash-object", "-w", "--no-filters", "--stdin-paths")
		if runErr == nil {
			oids = strings.Fields(stdout)
			if len(oids) != len(files) {
				return nil, nil, nil, fmt.Errorf("gitdiff: hash-object returned %d oids for %d paths", len(oids), len(files))
			}
			return files, oids, removed, nil
		}
		present := files[:0:0]
		for _, file := range files {
			if removedFromWorktree(workspace, file.path) {
				removed = append(removed, file.path)
			} else {
				present = append(present, file)
			}
		}
		if len(present) == len(files) {
			return nil, nil, nil, fmt.Errorf("gitdiff: hash worktree files: %w", runErr)
		}
		files = present
	}
	return nil, nil, removed, nil
}

// removedFromWorktree reports whether the listed path p is gone from the
// working tree.
func removedFromWorktree(workspace, p string) bool {
	_, err := os.Lstat(filepath.Join(workspace, p))
	return isAbsent(err)
}

// isAbsent reports a stat or open error that means the path names nothing:
// it does not exist, or a directory above it is no longer a directory
// (ENOTDIR), as when a tracked dir/a.txt's dir became a file.
func isAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// nestedRepositoryHead returns the commit the repository at dir has checked
// out, or "" when dir holds no repository of its own or one with no commit
// yet, neither of which git can record.
func nestedRepositoryHead(ctx context.Context, dir string) (string, error) {
	// Without its own .git, rev-parse would answer for the enclosing
	// repository.
	if _, err := os.Lstat(filepath.Join(dir, ".git")); isAbsent(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return headCommit(ctx, dir)
}

func hashWorktreePathNoFilters(ctx context.Context, workspace, p string, mode os.FileMode, env []string) (string, error) {
	if mode&os.ModeSymlink != 0 {
		target, err := os.Readlink(filepath.Join(workspace, p))
		if err != nil {
			return "", err
		}
		stdout, _, _, err := runGitWithStdin(ctx, workspace, env, []byte(target), false,
			"hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(stdout), nil
	}
	oid, _, _, err := runGit(ctx, workspace, env, false,
		"hash-object", "--no-filters", "-w", "--", p)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(oid), nil
}

func gitIndexMode(mode os.FileMode) string {
	if mode&os.ModeSymlink != 0 {
		return "120000"
	}
	if mode&0o111 != 0 {
		return "100755"
	}
	return "100644"
}
