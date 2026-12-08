package git

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
)

func gitOutput(t *testing.T, repo string, args ...string) string {
	t.Helper()
	stdout, _, err := NewCore().Execute(repo, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(stdout)
}

func currentBranch(t *testing.T, repo string) string {
	t.Helper()
	return gitOutput(t, repo, "symbolic-ref", "--short", "HEAD")
}

func handoffCommit(t *testing.T, core *Core, repo, name, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, repo, "add", name)
	testutil.RunGit(t, repo, "commit", "-m", "add "+name)
	head, err := core.HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// TestHandoffRoundTripsAnUnpublishedCommit is the whole handoff on real
// repositories: a commit that exists only on the source crosses with the
// haves the destination advertised, the destination builds on it, and the
// result comes back and is adopted by fast-forward.
func TestHandoffRoundTripsAnUnpublishedCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	core := NewCore()
	source := initGitRepo(t)
	destination := t.TempDir()
	testutil.RunGit(t, destination, "clone", "--no-checkout", source, ".")
	testutil.RunGit(t, destination, "config", "user.name", "Destination")
	testutil.RunGit(t, destination, "config", "user.email", "destination@example.invalid")
	input := handoffCommit(t, core, source, "local.txt", "only on the source\n")

	if exists, err := core.CommitExists(ctx, destination, input); err != nil || exists {
		t.Fatalf("destination already has the unpublished commit: %v %v", exists, err)
	}
	haves, err := core.TransferHaves(ctx, destination)
	if err != nil || len(haves) == 0 {
		t.Fatalf("haves = %v err=%v", haves, err)
	}
	var pack bytes.Buffer
	if err := core.WriteTransferObjects(ctx, source, input, nil, haves, &pack); err != nil {
		t.Fatal(err)
	}
	if err := core.ImportTransferObjects(ctx, destination, &pack); err != nil {
		t.Fatal(err)
	}
	if exists, err := core.CommitExists(ctx, destination, input); err != nil || !exists {
		t.Fatalf("input commit did not arrive: %v %v", exists, err)
	}

	// The destination works in its own worktree at exactly the input commit.
	work := filepath.Join(t.TempDir(), "work")
	testutil.RunGit(t, destination, "worktree", "add", "-b", "remote-work", work, input)
	output := handoffCommit(t, core, work, "remote.txt", "made on the destination\n")
	if ok, err := core.IsAncestor(ctx, work, input, output); err != nil || !ok {
		t.Fatalf("output does not descend from input: %v %v", ok, err)
	}
	sourceHaves, err := core.TransferHaves(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	pack.Reset()
	if err := core.WriteTransferObjects(ctx, work, output, nil, append(sourceHaves, input), &pack); err != nil {
		t.Fatal(err)
	}
	if err := core.ImportTransferObjects(ctx, source, &pack); err != nil {
		t.Fatal(err)
	}
	if err := core.PinHandoffCommit(ctx, source, "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f", output); err != nil {
		t.Fatal(err)
	}
	branch := currentBranch(t, source)
	if err := core.FastForwardHandoff(ctx, source, source, branch, input, output); err != nil {
		t.Fatal(err)
	}
	if head, _ := core.HeadSHA(source); head != output {
		t.Fatalf("source HEAD = %s, want %s", head, output)
	}
	if _, err := os.Stat(filepath.Join(source, "remote.txt")); err != nil {
		t.Fatalf("adopted file missing: %v", err)
	}
	// Adopting again is a no-op, so a retried adoption after a crash is safe.
	if err := core.FastForwardHandoff(ctx, source, source, branch, input, output); err != nil {
		t.Fatalf("repeat adoption: %v", err)
	}
	if err := core.UnpinHandoffCommit(ctx, source, "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"); err != nil {
		t.Fatal(err)
	}
}

func TestFastForwardHandoffRefusesAMovedOrForeignResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	core := NewCore()
	repo := initGitRepo(t)
	base, err := core.HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, repo, "branch", "side")
	ahead := handoffCommit(t, core, repo, "ahead.txt", "a\n")
	testutil.RunGit(t, repo, "checkout", "-q", "side")
	foreign := handoffCommit(t, core, repo, "foreign.txt", "f\n")
	testutil.RunGit(t, repo, "checkout", "-q", "-")
	branch := currentBranch(t, repo)

	// HEAD moved past the commit the work started at.
	if err := core.FastForwardHandoff(ctx, repo, repo, branch, base, foreign); !errors.Is(err, ErrHandoffMoved) {
		t.Fatalf("moved workspace err = %v", err)
	}
	// A result that does not build on the start commit.
	if err := core.FastForwardHandoff(ctx, repo, repo, branch, ahead, foreign); !errors.Is(err, ErrHandoffNotDescendant) {
		t.Fatalf("foreign result err = %v", err)
	}
	// Uncommitted changes are never overwritten.
	testutil.RunGit(t, repo, "reset", "-q", "--hard", base)
	if err := os.WriteFile(filepath.Join(repo, "README.txt"), []byte("local edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := core.FastForwardHandoff(ctx, repo, repo, branch, base, ahead); !errors.Is(err, ErrHandoffMoved) {
		t.Fatalf("dirty workspace err = %v", err)
	}
	if body, _ := os.ReadFile(filepath.Join(repo, "README.txt")); string(body) != "local edit\n" {
		t.Fatalf("local edit was lost: %q", body)
	}
	if head, _ := core.HeadSHA(repo); head != base {
		t.Fatalf("a refused handoff moved HEAD to %s", head)
	}
	if err := core.PinHandoffCommit(ctx, repo, "../escape", ahead); err == nil {
		t.Fatal("a ref name with a path was accepted")
	}
	if exists, err := core.CommitExists(ctx, repo, strings.Repeat("e", 40)); err != nil || exists {
		t.Fatalf("an unknown commit exists: %v %v", exists, err)
	}
}

// A run worktree switched to a person's branch while the other computer
// worked: adoption refuses and moves neither branch.
func TestFastForwardHandoffNeverMovesABranchTheWorktreeSwitchedTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	core := NewCore()
	repo := initGitRepo(t)
	input, err := core.HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "run")
	testutil.RunGit(t, repo, "worktree", "add", "-q", "-b", "ao/run", work, input)
	testutil.RunGit(t, repo, "branch", "mine", input)
	output := handoffCommit(t, core, work, "remote.txt", "made elsewhere\n")
	testutil.RunGit(t, work, "reset", "-q", "--hard", input)

	testutil.RunGit(t, work, "checkout", "-q", "mine")
	if err := core.FastForwardHandoff(ctx, repo, work, "ao/run", input, output); !errors.Is(err, ErrHandoffMoved) {
		t.Fatalf("switched worktree err = %v", err)
	}
	for _, branch := range []string{"mine", "ao/run"} {
		if tip := gitOutput(t, repo, "rev-parse", "refs/heads/"+branch); tip != input {
			t.Fatalf("%s moved to %s", branch, tip)
		}
	}
	// A path git does not list as a worktree is refused the same way.
	if err := core.FastForwardHandoff(ctx, repo, t.TempDir(), "ao/run", input, output); !errors.Is(err, ErrHandoffMoved) {
		t.Fatalf("unregistered worktree err = %v", err)
	}

	testutil.RunGit(t, work, "checkout", "-q", "ao/run")
	if err := core.FastForwardHandoff(ctx, repo, work, "ao/run", input, output); err != nil {
		t.Fatal(err)
	}
	if head, _ := core.HeadSHA(work); head != output {
		t.Fatalf("run worktree HEAD = %s, want %s", head, output)
	}
	if _, err := os.Stat(filepath.Join(work, "remote.txt")); err != nil {
		t.Fatalf("adopted file missing: %v", err)
	}
	if tip := gitOutput(t, repo, "rev-parse", "refs/heads/mine"); tip != input {
		t.Fatalf("mine moved to %s", tip)
	}
}

// Content another computer chose is checked out without running anything
// configuration attaches to it: not a post-checkout or reference-transaction
// hook, even with the repository's hooksPath pointing inside the checkout,
// and not a checkout filter the repository configures.
func TestCreateInertWorktreeAtCommitRunsNoHookOrFilter(t *testing.T) {
	t.Parallel()
	core := NewCore()
	repo := initGitRepo(t)
	markers := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The hooks' own bytes are committed, so they are written as themselves.
	for _, hook := range []string{"post-checkout", "reference-transaction"} {
		mockexec.WriteFile(t, filepath.Join(repo, "hooks", hook), []byte("#!/bin/sh\ntouch '"+filepath.Join(markers, hook)+"'\n"), 0o755)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=probe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "data.txt"), []byte("data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, repo, "add", "hooks", ".gitattributes", "data.txt")
	testutil.RunGit(t, repo, "commit", "-q", "-m", "ship a hook and a filtered file")
	commit, err := core.HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	// A checkout-relative hooks directory, and a filter driver the
	// repository's own configuration defines.
	testutil.RunGit(t, repo, "config", "core.hooksPath", "hooks")
	testutil.RunGit(t, repo, "config", "filter.probe.smudge", "touch '"+filepath.Join(markers, "smudge")+"'; cat")
	testutil.RunGit(t, repo, "config", "filter.probe.required", "true")

	inert := filepath.Join(t.TempDir(), "inert")
	if _, err := core.CreateInertWorktreeAtCommit(context.Background(), repo, inert, commit, "ao/remote-inert"); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(inert, "data.txt")); err != nil || string(body) != "data\n" {
		t.Fatalf("the checkout is incomplete: %q %v", body, err)
	}
	for _, marker := range []string{"post-checkout", "reference-transaction", "smudge"} {
		if _, err := os.Stat(filepath.Join(markers, marker)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the inert checkout ran %s: %v", marker, err)
		}
	}
	// The same checkout through the ordinary path runs each of them, so the
	// test observes them rather than ones that never could run.
	ordinary := filepath.Join(t.TempDir(), "ordinary")
	if _, err := core.CreateWorktreeFromRef(repo, ordinary, CommitRef(commit), "ao/ordinary"); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"post-checkout", "reference-transaction", "smudge"} {
		if _, err := os.Stat(filepath.Join(markers, marker)); err != nil {
			t.Fatalf("the ordinary checkout did not run %s: %v", marker, err)
		}
	}
}

// An adoption whose files cannot follow the branch moves the branch back, and
// a worktree already at the target is done only when its files match it.
func TestFastForwardHandoffRollsBackAndChecksTheTargetFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	core := NewCore()
	repo := initGitRepo(t)
	input, err := core.HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "run")
	testutil.RunGit(t, repo, "worktree", "add", "-q", "-b", "ao/run", work, input)
	output := handoffCommit(t, core, work, "remote.txt", "made elsewhere\n")
	testutil.RunGit(t, work, "reset", "-q", "--hard", input)

	// A held index lock makes the file update fail after the ref moved.
	gitDir := gitOutput(t, work, "rev-parse", "--absolute-git-dir")
	lock := filepath.Join(gitDir, "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := core.FastForwardHandoff(ctx, repo, work, "ao/run", input, output); err == nil {
		t.Fatal("an adoption whose files could not follow succeeded")
	}
	if tip := gitOutput(t, repo, "rev-parse", "refs/heads/ao/run"); tip != input {
		t.Fatalf("the run branch was left at %s, want it back at %s", tip, input)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	// The branch already at the target, its files not: refused.
	testutil.RunGit(t, repo, "update-ref", "refs/heads/ao/run", output, input)
	if err := core.FastForwardHandoff(ctx, repo, work, "ao/run", input, output); !errors.Is(err, ErrHandoffMoved) {
		t.Fatalf("a worktree whose files are not the target's err = %v", err)
	}
	testutil.RunGit(t, work, "reset", "-q", "--hard", output)
	if err := core.FastForwardHandoff(ctx, repo, work, "ao/run", input, output); err != nil {
		t.Fatalf("an adopted, clean worktree err = %v", err)
	}
}

// Status over another computer's commits, and the adoption that runs it,
// execute no fsmonitor and no clean filter the repository configures.
func TestInertStatusAndAdoptionRunNoFsmonitorOrCleanFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	core := NewCore()
	repo := initGitRepo(t)
	markers := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=probe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(repo, "data.txt")
	if err := os.WriteFile(data, []byte("data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, repo, "add", ".gitattributes", "data.txt")
	testutil.RunGit(t, repo, "commit", "-q", "-m", "a filtered file")
	input, err := core.HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	fsmonitor := mockexec.WriteFile(t, filepath.Join(t.TempDir(), "fsmonitor"), []byte("#!/bin/sh\ntouch '"+filepath.Join(markers, "fsmonitor")+"'\n"), 0o755)
	testutil.RunGit(t, repo, "config", "core.fsmonitor", fsmonitor)
	testutil.RunGit(t, repo, "config", "filter.probe.clean", "touch '"+filepath.Join(markers, "clean")+"'; cat")
	// A changed stat makes status hash the file again, through its filter.
	restat := func(offset time.Duration) {
		at := time.Now().Add(offset)
		if err := os.Chtimes(data, at, at); err != nil {
			t.Fatal(err)
		}
	}
	noMarkers := func(what string) {
		for _, marker := range []string{"fsmonitor", "clean"} {
			if _, err := os.Stat(filepath.Join(markers, marker)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s ran %s: %v", what, marker, err)
			}
		}
	}

	restat(time.Hour)
	if changes, err := core.CountWorkingTreeChangesInert(ctx, repo); err != nil || changes != 0 {
		t.Fatalf("inert status = %d err=%v", changes, err)
	}
	noMarkers("inert status")

	work := filepath.Join(t.TempDir(), "run")
	testutil.RunGit(t, repo, "worktree", "add", "-q", "-b", "ao/run", work, input)
	output := handoffCommit(t, core, work, "more.txt", "more\n")
	testutil.RunGit(t, work, "reset", "-q", "--hard", input)
	for _, marker := range []string{"fsmonitor", "clean"} {
		if err := os.Remove(filepath.Join(markers, marker)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := core.FastForwardHandoff(ctx, repo, work, "ao/run", input, output); err != nil {
		t.Fatal(err)
	}
	noMarkers("adoption")

	// The ordinary status runs both, so the test observes them.
	restat(2 * time.Hour)
	if _, err := core.CountWorkingTreeChanges(repo); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"fsmonitor", "clean"} {
		if _, err := os.Stat(filepath.Join(markers, marker)); err != nil {
			t.Fatalf("the ordinary status did not run %s: %v", marker, err)
		}
	}
}
