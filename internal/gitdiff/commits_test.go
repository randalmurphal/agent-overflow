package gitdiff

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/testutil"
)

func writeFile(t *testing.T, repo, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func commitFile(t *testing.T, repo, name, content, message string) {
	t.Helper()
	writeFile(t, repo, name, content)
	testutil.RunGit(t, repo, "add", name)
	testutil.RunGit(t, repo, "commit", "-m", message)
}

func headSHA(t *testing.T, repo string) string {
	t.Helper()
	out, _, _, err := runGit(context.Background(), repo, nil, false, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	return strings.TrimSpace(out)
}

func TestListCommitsReturnsBranchCommitsNewestFirst(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "feature")
	commitFile(t, repo, "a.txt", "a\n", "first change")
	commitFile(t, repo, "b.txt", "b\n", "second change")

	commits, err := commitsOf(ListCommits(context.Background(), repo, "main"))
	if err != nil {
		t.Fatalf("ListCommits: %v", err)
	}
	if len(commits) != 2 {
		t.Fatalf("expected 2 commits, got %d: %+v", len(commits), commits)
	}
	if commits[0].Subject != "second change" || commits[1].Subject != "first change" {
		t.Fatalf("expected newest first, got %q then %q", commits[0].Subject, commits[1].Subject)
	}
	for _, commit := range commits {
		if len(commit.SHA) != 40 {
			t.Errorf("commit %q: SHA %q is not a full hash", commit.Subject, commit.SHA)
		}
		if !strings.HasPrefix(commit.SHA, commit.ShortSHA) || commit.ShortSHA == "" {
			t.Errorf("commit %q: short SHA %q is not a prefix of %q", commit.Subject, commit.ShortSHA, commit.SHA)
		}
		if commit.Author != "Agent Overflow" {
			t.Errorf("commit %q: author = %q", commit.Subject, commit.Author)
		}
		if commit.AuthoredAt <= 0 || commit.AuthoredAt%1000 != 0 {
			t.Errorf("commit %q: authoredAt %d is not epoch milliseconds", commit.Subject, commit.AuthoredAt)
		}
	}
}

func TestListCommitsEmptyRange(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)

	commits, err := commitsOf(ListCommits(context.Background(), repo, "main"))
	if err != nil {
		t.Fatalf("ListCommits: %v", err)
	}
	if len(commits) != 0 {
		t.Fatalf("expected no commits on main..HEAD, got %+v", commits)
	}
}

func TestListCommitsKeepsSeparatorCharactersInSubject(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "feature")
	subject := `fix: handle "quotes" | pipes %s and unicode ✓`
	commitFile(t, repo, "a.txt", "a\n", subject)

	commits, err := commitsOf(ListCommits(context.Background(), repo, "main"))
	if err != nil {
		t.Fatalf("ListCommits: %v", err)
	}
	if len(commits) != 1 || commits[0].Subject != subject {
		t.Fatalf("expected subject %q round-tripped, got %+v", subject, commits)
	}
}

func TestListCommitsSurvivesControlBytesInSubject(t *testing.T) {
	t.Parallel()
	// %s emits raw subject bytes, so a subject holding the parser's own
	// field separator (or any other control byte) must not break the
	// record framing — the NUL record lead is the only unforgeable byte.
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "feature")
	commitFile(t, repo, "a.txt", "a\n", "sep \x1f and \x1e inside")
	commitFile(t, repo, "b.txt", "b\n", "clean subject\n\nA body with \x1f inside,\nand a second line.\n\n")

	commits, err := commitsOf(ListCommits(context.Background(), repo, "main"))
	if err != nil {
		t.Fatalf("ListCommits: %v", err)
	}
	if len(commits) != 2 {
		t.Fatalf("expected 2 commits despite control bytes, got %+v", commits)
	}
	if commits[0].Subject != "clean subject" || commits[1].Subject != "sep \x1f and \x1e inside" {
		t.Fatalf("subjects mangled: %+v", commits)
	}
	if commits[1].AuthoredAt <= 0 {
		t.Fatalf("fields shifted by control bytes: %+v", commits[1])
	}
	if commits[0].Body != "A body with \x1f inside,\nand a second line." || commits[1].Body != "" {
		t.Fatalf("bodies mangled: %q %q", commits[0].Body, commits[1].Body)
	}
}

// cloneWithRemoteOnlyBranch builds an origin whose "release" branch is
// one commit behind main, clones it, and adds a commit on the clone's
// main — the shape the branch picker produces when it projects
// origin/release to the bare name "release" with no local branch.
func cloneWithRemoteOnlyBranch(t *testing.T) string {
	t.Helper()
	origin := testutil.InitGitRepo(t)
	testutil.RunGit(t, origin, "branch", "release")
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", origin, clone)
	testutil.RunGit(t, clone, "config", "user.name", "Agent Overflow")
	testutil.RunGit(t, clone, "config", "user.email", "agent-overflow@example.com")
	commitFile(t, clone, "local.txt", "local work\n", "local commit")
	return clone
}

func TestListCommitsResolvesRemoteOnlyBaseBranch(t *testing.T) {
	t.Parallel()
	clone := cloneWithRemoteOnlyBranch(t)

	commits, err := commitsOf(ListCommits(context.Background(), clone, "release"))
	if err != nil {
		t.Fatalf("ListCommits with remote-only base: %v", err)
	}
	if len(commits) != 1 || commits[0].Subject != "local commit" {
		t.Fatalf("expected the clone's local commit vs origin/release, got %+v", commits)
	}
}

func TestListCommitsUnknownBaseBranchErrors(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	if _, err := ListCommits(context.Background(), repo, "no-such-branch"); err == nil {
		t.Fatal("expected error for a branch that exists nowhere")
	}
}

func TestListCommitsRangeRejectsBadRefs(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	cases := []struct {
		name, base, head string
	}{
		{"empty base", "", "HEAD"},
		{"flag-shaped base", "--all", "HEAD"},
		{"non-sha head", "main", "feature"},
		{"flag-shaped head", "main", "--all"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ListCommitsRange(context.Background(), repo, tc.base, tc.head); err == nil {
				t.Fatalf("expected error for base=%q head=%q", tc.base, tc.head)
			}
		})
	}
}

func TestListCommitsRangeToExplicitHeadSHA(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "feature")
	commitFile(t, repo, "a.txt", "a\n", "first change")
	fetchedHead := headSHA(t, repo)
	commitFile(t, repo, "b.txt", "b\n", "past the fetched head")

	commits, err := commitsOf(ListCommitsRange(context.Background(), repo, "main", fetchedHead))
	if err != nil {
		t.Fatalf("ListCommitsRange: %v", err)
	}
	if len(commits) != 1 || commits[0].Subject != "first change" {
		t.Fatalf("expected only the commit at the pinned head, got %+v", commits)
	}
}

func TestCommitDiffRegularCommit(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "add a")
	commitFile(t, repo, "a.txt", "one\ntwo\n", "extend a")

	patch, err := commitPatch(t, repo, headSHA(t, repo), Options{})
	if err != nil {
		t.Fatalf("commitPatch: %v", err)
	}
	text := string(patch)
	if !strings.Contains(text, "+two") {
		t.Fatalf("expected the commit's own addition, got:\n%s", text)
	}
	if strings.Contains(text, "+one\n+two") {
		t.Fatalf("diff should be against the parent, not the root:\n%s", text)
	}
}

func TestCommitDiffRootCommit(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	root, _, _, err := runGit(context.Background(), repo, nil, false, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		t.Fatalf("find root commit: %v", err)
	}

	patch, err := commitPatch(t, repo, strings.TrimSpace(root), Options{})
	if err != nil {
		t.Fatalf("commitPatch root: %v", err)
	}
	if !strings.Contains(string(patch), "+hello") {
		t.Fatalf("expected the initial commit's content as additions, got:\n%s", patch)
	}
}

func TestCommitDiffMergeCommitUsesFirstParent(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "feature")
	commitFile(t, repo, "feature.txt", "from feature\n", "feature work")
	testutil.RunGit(t, repo, "checkout", "main")
	commitFile(t, repo, "main.txt", "from main\n", "main work")
	testutil.RunGit(t, repo, "merge", "--no-ff", "-m", "merge feature", "feature")

	patch, err := commitPatch(t, repo, headSHA(t, repo), Options{})
	if err != nil {
		t.Fatalf("commitPatch merge: %v", err)
	}
	text := string(patch)
	if !strings.Contains(text, "from feature") {
		t.Fatalf("first-parent diff should show what the merge brought in:\n%s", text)
	}
	if strings.Contains(text, "from main") {
		t.Fatalf("first-parent diff must not include first-parent-side changes:\n%s", text)
	}
}

func TestCommitDiffRejectsNonSHA(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	for _, sha := range []string{"", "HEAD", "main", "--all", "zzzzzzzz"} {
		if _, err := commitPatch(t, repo, sha, Options{}); err == nil {
			t.Errorf("expected error for sha %q", sha)
		}
	}
}

func TestShowFileAtCommit(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	commitFile(t, repo, "a.txt", "old content\n", "add a")
	older := headSHA(t, repo)
	commitFile(t, repo, "a.txt", "new content\n", "change a")

	content, err := ShowFileAtCommit(context.Background(), repo, older, "a.txt", 0)
	if err != nil {
		t.Fatalf("ShowFileAtCommit: %v", err)
	}
	if content != "old content\n" {
		t.Fatalf("expected content at the older commit, got %q", content)
	}

	if _, err := ShowFileAtCommit(context.Background(), repo, older, "missing.txt", 0); err == nil {
		t.Fatal("expected error for a path absent at the commit")
	}
	if _, err := ShowFileAtCommit(context.Background(), repo, "HEAD", "a.txt", 0); err == nil {
		t.Fatal("expected error for a non-SHA revision")
	}
	if _, err := ShowFileAtCommit(context.Background(), repo, older, "a\x00.txt", 0); err == nil {
		t.Fatal("expected error for a NUL in the path")
	}

	// Bounded streaming read stops and rejects blobs larger than maxBytes.
	large := strings.Repeat("line of text\n", 1024)
	commitFile(t, repo, "big.txt", large, "add big")
	bigSHA := headSHA(t, repo)
	if _, err := ShowFileAtCommit(context.Background(), repo, bigSHA, "big.txt", 64); err == nil || !errors.Is(err, ErrOutputLimitExceeded) {
		t.Fatalf("ShowFileAtCommit(oversized) error = %v, want ErrOutputLimitExceeded", err)
	}
	// Exact boundary succeeds.
	got, err := ShowFileAtCommit(context.Background(), repo, bigSHA, "big.txt", int64(len(large)))
	if err != nil || got != large {
		t.Fatalf("ShowFileAtCommit(exact cap) len=%d err=%v, want %d", len(got), err, len(large))
	}

	// Direct limitedWriter check: never retains more than limit bytes and fires onExceed once.
	exceedCalls := 0
	lw := &limitedWriter{limit: 16, onExceed: func() { exceedCalls++ }}
	for range 10 {
		if n, err := lw.Write([]byte("0123456789")); err != nil || n != 10 {
			t.Fatalf("limitedWriter.Write = (%d, %v), want (10, nil)", n, err)
		}
	}
	if !lw.exceeded || exceedCalls != 1 || lw.buf.Len() != 16 {
		t.Fatalf("limitedWriter state = {exceeded:%v calls:%d len:%d}, want {true, 1, 16}", lw.exceeded, exceedCalls, lw.buf.Len())
	}
}

func TestShowFileAtCommitEnforcesDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub for hanging git")
	}
	binDir := t.TempDir()
	fakeGit := filepath.Join(binDir, "git")
	if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ws := t.TempDir()
	const sha = "0123456789abcdef0123456789abcdef01234567"

	// Caller-provided deadline cancels a hanging git show promptly.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ShowFileAtCommit(ctx, ws, sha, "a.txt", 1024)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ShowFileAtCommit(ctx deadline) err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("ShowFileAtCommit(ctx deadline) took %v, expected prompt cancellation", elapsed)
	}

	// Default subprocess timeout applies even when caller passes context.Background().
	prevTimeout := defaultGitTimeout
	defaultGitTimeout = 150 * time.Millisecond
	t.Cleanup(func() { defaultGitTimeout = prevTimeout })
	start = time.Now()
	_, err = ShowFileAtCommit(context.Background(), ws, sha, "a.txt", 1024)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ShowFileAtCommit(default timeout) err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("ShowFileAtCommit(default timeout) took %v, expected prompt cancellation", elapsed)
	}
}

// The discard loss preview measures a unit branch against its run's branch, so
// both ends are names and neither is the checked-out HEAD.
func TestListBranchCommitsMeasuresTwoNamedBranches(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "run")
	commitFile(t, repo, "run.txt", "run\n", "run change")
	testutil.RunGit(t, repo, "checkout", "-b", "unit")
	commitFile(t, repo, "unit.txt", "unit\n", "unit change")
	// Back to a third branch: neither end of the range is HEAD.
	testutil.RunGit(t, repo, "checkout", "main")

	commits, err := ListBranchCommits(context.Background(), repo, "run", "unit")
	if err != nil {
		t.Fatalf("ListBranchCommits: %v", err)
	}
	if len(commits) != 1 || commits[0].Subject != "unit change" {
		t.Fatalf("unit vs run = %+v, want only the unit's own commit", commits)
	}
	// Measured against the repo base instead, the run's commit counts too —
	// which is exactly the double-count the unit's own base avoids.
	fromMain, err := ListBranchCommits(context.Background(), repo, "main", "unit")
	if err != nil {
		t.Fatalf("ListBranchCommits from main: %v", err)
	}
	if len(fromMain) != 2 {
		t.Fatalf("unit vs main = %d commits, want 2", len(fromMain))
	}
	if merged, err := ListBranchCommits(context.Background(), repo, "unit", "run"); err != nil {
		t.Fatalf("ListBranchCommits landed direction: %v", err)
	} else if len(merged) != 0 {
		t.Fatalf("run vs unit = %+v, want none: everything on run is already on unit", merged)
	}
}

// A ref git cannot resolve must fail loudly: reporting "no unmerged commits"
// would tell a human nothing would be lost by deleting the branch.
func TestListBranchCommitsRefusesUnresolvableRefs(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-b", "known")
	commitFile(t, repo, "a.txt", "a\n", "change")

	if _, err := ListBranchCommits(context.Background(), repo, "main", "ghost"); err == nil {
		t.Fatal("ListBranchCommits accepted an unknown branch")
	}
	if _, err := ListBranchCommits(context.Background(), repo, "ghost", "known"); err == nil {
		t.Fatal("ListBranchCommits accepted an unknown base")
	}
}

// The `/review` commit completion mirrors codex's own picker: plain
// recent history from HEAD, merges included — NOT a base..HEAD range,
// so a checkout on the default branch still lists commits.
func TestListRecentCommitsListsHeadHistoryIncludingMerges(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	commitFile(t, repo, "a.txt", "a\n", "first change")
	testutil.RunGit(t, repo, "checkout", "-b", "feature")
	commitFile(t, repo, "b.txt", "b\n", "feature change")
	testutil.RunGit(t, repo, "checkout", "main")
	testutil.RunGit(t, repo, "merge", "--no-ff", "-m", "merge feature", "feature")

	commits, err := ListRecentCommits(context.Background(), repo, 100)
	if err != nil {
		t.Fatalf("ListRecentCommits: %v", err)
	}
	if len(commits) < 4 {
		t.Fatalf("commits = %d, want the full history incl. the merge: %+v", len(commits), commits)
	}
	if commits[0].Subject != "merge feature" {
		t.Fatalf("newest = %q, want the merge commit first", commits[0].Subject)
	}

	limited, err := ListRecentCommits(context.Background(), repo, 2)
	if err != nil {
		t.Fatalf("ListRecentCommits limited: %v", err)
	}
	if len(limited) != 2 {
		t.Fatalf("limited = %d commits, want 2", len(limited))
	}
}

// An unborn HEAD (fresh repo, no commits) is a real empty answer — the
// completion shows no commit rows — never an error toast.
func TestListRecentCommitsEmptyForUnbornHead(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	testutil.RunGit(t, repo, "init")

	commits, err := ListRecentCommits(context.Background(), repo, 100)
	if err != nil {
		t.Fatalf("ListRecentCommits: %v", err)
	}
	if len(commits) != 0 {
		t.Fatalf("commits = %+v, want empty", commits)
	}
}
