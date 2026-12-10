package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/forgeapp"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/testutil"
)

// prCloneFixture builds an "origin" repo carrying refs/pull/5/head with
// two commits beyond main, clones it, and registers the clone as a project —
// the shape ListPRCommits/OpenPRCommitDiff resolve through prCloneWorkspace.
func prCloneFixture(t *testing.T, app *App) (ref WorkspaceRef, clone string, prSHAs []string) {
	t.Helper()

	origin := initMainGitRepo(t)
	testutil.RunGit(t, origin, "checkout", "-b", "feature")
	for _, name := range []string{"first.txt", "second.txt"} {
		path := filepath.Join(origin, name)
		if err := os.WriteFile(path, []byte(name+" content\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		testutil.RunGit(t, origin, "add", name)
		testutil.RunGit(t, origin, "commit", "-m", "pr commit "+name)
	}
	shaOut, _, err := gitops.NewCore().Execute(origin, "rev-list", "main..feature")
	if err != nil {
		t.Fatalf("rev-list: %v", err)
	}
	prSHAs = strings.Fields(shaOut) // newest first
	testutil.RunGit(t, origin, "update-ref", "refs/pull/5/head", prSHAs[0])
	testutil.RunGit(t, origin, "checkout", "main")

	clone = filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", origin, clone)

	return testWorkspaceRef(t, app, clone), clone, prSHAs
}

func prRef() gitops.PRReference {
	return gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 5}
}

// prRev is the revision the forge reports for prCloneFixture's PR: its head
// and the base branch's tip on origin.
func prRev(t *testing.T, clone string, head string) gitops.PRRevision {
	t.Helper()
	base, _, err := gitops.NewCore().Execute(clone, "rev-parse", "refs/remotes/origin/main")
	if err != nil {
		t.Fatalf("rev-parse origin/main: %v", err)
	}
	return gitops.PRRevision{BaseRef: "main", BaseSHA: strings.TrimSpace(base), HeadSHA: head}
}

func TestListPRCommitsFromLocalClone(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	ref, clone, prSHAs := prCloneFixture(t, app)

	list, err := app.ListPRCommits(ref, prRef(), prRev(t, clone, prSHAs[0]), true)
	if err != nil {
		t.Fatalf("ListPRCommits() error = %v", err)
	}
	commits := list.Commits
	if list.Total == nil || *list.Total != 2 {
		t.Fatalf("total = %v, want 2: the list is complete", list.Total)
	}
	if len(commits) != 2 {
		t.Fatalf("expected 2 PR commits, got %d: %+v", len(commits), commits)
	}
	if commits[0].SHA != prSHAs[0] || commits[1].SHA != prSHAs[1] {
		t.Fatalf("expected newest-first %v, got %+v", prSHAs, commits)
	}
	if commits[0].Subject != "pr commit second.txt" {
		t.Fatalf("newest subject = %q", commits[0].Subject)
	}
}

func TestListPRCommitsWithoutCloneErrors(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	noClone := testWorkspaceRef(t, app, t.TempDir()) // not a git repo
	sha := strings.Repeat("a", 40)

	_, err := app.ListPRCommits(noClone, prRef(), gitops.PRRevision{BaseRef: "main", BaseSHA: sha, HeadSHA: sha}, true)
	if err == nil || !strings.Contains(err.Error(), "workspace is not a git repository") {
		t.Fatalf("ListPRCommits() error = %v, want the not-a-repository refusal", err)
	}
}

// Every PR read whose commits are already in the clone answers without
// origin: the remote is broken, so any fetch would fail them.
func TestPRReadsSkipTheNetworkWhenCommitsAreLocal(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, clone, prSHAs := prCloneFixture(t, app)
	rev := prRev(t, clone, prSHAs[0])
	testutil.RunGit(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))

	list, err := app.ListPRCommits(ref, prRef(), rev, true)
	if err != nil {
		t.Fatalf("ListPRCommits() error = %v", err)
	}
	commits := list.Commits
	if len(commits) != 2 || commits[0].SHA != prSHAs[0] {
		t.Fatalf("expected the local listing, got %+v", commits)
	}
	patch, err := openPRCommitPatch(t, app, ref, rev, prSHAs[0])
	if err != nil {
		t.Fatalf("OpenPRCommitDiff() error = %v", err)
	}
	if !strings.Contains(patch, "+second.txt content") {
		t.Fatalf("expected the commit diff from local objects, got:\n%s", patch)
	}
	ctx, _ := reviewDiffConn(t)
	if _, err := app.OpenPRDiff(ctx, ref, prRef(), rev, false, true); err != nil {
		t.Fatalf("OpenPRDiff() error = %v", err)
	}
}

func TestPRReadsRefuseAnInvalidRevision(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, clone, prSHAs := prCloneFixture(t, app)
	valid := prRev(t, clone, prSHAs[0])
	ctx, _ := reviewDiffConn(t)
	for name, rev := range map[string]gitops.PRRevision{
		"empty base ref": {BaseRef: "  ", BaseSHA: valid.BaseSHA, HeadSHA: valid.HeadSHA},
		"no base commit": {BaseRef: "main", HeadSHA: valid.HeadSHA},
		"short head":     {BaseRef: "main", BaseSHA: valid.BaseSHA, HeadSHA: prSHAs[0][:12]},
	} {
		if _, err := app.ListPRCommits(ref, prRef(), rev, true); err == nil {
			t.Errorf("%s: ListPRCommits accepted %+v", name, rev)
		}
		if _, err := app.OpenPRDiff(ctx, ref, prRef(), rev, false, true); err == nil {
			t.Errorf("%s: OpenPRDiff accepted %+v", name, rev)
		}
	}
}

func TestOpenPRCommitDiffFromLocalClone(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, clone, prSHAs := prCloneFixture(t, app)

	patch, err := openPRCommitPatch(t, app, ref, prRev(t, clone, prSHAs[0]), prSHAs[0])
	if err != nil {
		t.Fatalf("OpenPRCommitDiff() error = %v", err)
	}
	if !strings.Contains(patch, "+second.txt content") {
		t.Fatalf("expected the newest commit's own addition, got:\n%s", patch)
	}
	if strings.Contains(patch, "first.txt content") {
		t.Fatalf("single-commit diff must not include the earlier commit:\n%s", patch)
	}
}

func TestOpenPRCommitDiffWithoutCloneErrors(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	noClone := testWorkspaceRef(t, app, t.TempDir())
	sha := strings.Repeat("a", 40)

	_, err := openPRCommitPatch(t, app, noClone, gitops.PRRevision{BaseRef: "main", BaseSHA: sha, HeadSHA: sha}, sha)
	if err == nil || !strings.Contains(err.Error(), "workspace is not a git repository") {
		t.Fatalf("OpenPRCommitDiff() error = %v, want the not-a-repository refusal", err)
	}
}

// A PR read that could not fetch its commits has the PR's pump emit its
// next successful poll even though the snapshot is unchanged: that frame is
// the pane's cue to retry. One frame per failure, then dedup resumes.
func TestFailedPRReadMakesTheNextUnchangedPollEmit(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	stubPRCIFetch(app)
	setForgeInterval(app, time.Hour)
	app.forgeService().SetFakes(forgeapp.Fakes{Snapshot: func(_ context.Context, got gitops.PRReference) (forgeapp.PRSnapshot, error) {
		return forgeapp.PRSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: "head-a"}}, nil
	}})
	events := capturePRUpdates(t, app)
	sub, err := app.SubscribePRUpdates(connCtx(t), prRef())
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = app.UnsubscribePRUpdates(context.Background(), sub.ID) })
	// A refresh is one snapshot poll, and the pump emits before it answers.
	poll := func() (PRUpdatedEvent, bool) {
		app.forgeService().RefreshPRSnapshot(context.Background(), prRef())
		select {
		case evt := <-events:
			return evt, true
		default:
			return PRUpdatedEvent{}, false
		}
	}
	if _, changed := poll(); changed {
		t.Fatal("an unchanged poll emitted before any read failed")
	}

	ref, clone, prSHAs := prCloneFixture(t, app)
	testutil.RunGit(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
	missing := gitops.PRRevision{BaseRef: "main", BaseSHA: strings.Repeat("d", 40), HeadSHA: prSHAs[0]}
	if _, err := app.ListPRCommits(ref, prRef(), missing, true); err == nil {
		t.Fatal("ListPRCommits succeeded without its base commit")
	}

	evt, changed := poll()
	if !changed || evt.Error != "" || evt.Detail.HeadSHA != "head-a" || evt.Seq <= sub.Seq {
		t.Fatalf("poll after the failed read = %+v changed=%v, want the unchanged snapshot under a new seq", evt, changed)
	}
	if _, changed := poll(); changed {
		t.Fatal("a second unchanged poll emitted; the failure should cue one frame")
	}
}

func openPRRunPatch(t *testing.T, app *App, ref WorkspaceRef, rev gitops.PRRevision, first, last string) (string, error) {
	t.Helper()
	ctx, _ := reviewDiffConn(t)
	opened, err := app.OpenPRCommitDiff(ctx, ref, prRef(), rev, first, last, false, true)
	if err != nil {
		return "", err
	}
	return readOpenedReviewDiff(t, app, ctx, opened)
}

// A run of one commit is the single-commit read; the API refuses a run whose
// ends are not the PR's commits at rev, are out of order, or cover the whole
// PR (OpenPRDiff's read).
func TestOpenPRCommitDiffReadsARunOfThePRsCommits(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, clone, prSHAs := prCloneFixture(t, app)
	rev := prRev(t, clone, prSHAs[0])
	newest, oldest := prSHAs[0], prSHAs[1]

	run, err := openPRRunPatch(t, app, ref, rev, oldest, oldest)
	if err != nil {
		t.Fatalf("one-commit run: %v", err)
	}
	ctx, _ := reviewDiffConn(t)
	opened, err := app.OpenCommitDiff(ctx, ref, oldest, false)
	if err != nil {
		t.Fatal(err)
	}
	single, err := readOpenedReviewDiff(t, app, ctx, opened)
	if err != nil {
		t.Fatal(err)
	}
	if run != single || !strings.Contains(run, "+first.txt content") {
		t.Fatalf("one-commit run:\n%s\nsingle-commit read:\n%s", run, single)
	}

	for name, ends := range map[string][2]string{
		"the whole PR":     {oldest, newest},
		"out of order":     {newest, oldest},
		"not a PR commit":  {rev.BaseSHA, newest},
		"an abbreviation":  {oldest[:12], oldest},
		"a missing commit": {strings.Repeat("e", 40), newest},
	} {
		if _, err := openPRRunPatch(t, app, ref, rev, ends[0], ends[1]); err == nil {
			t.Errorf("%s: OpenPRCommitDiff accepted %v", name, ends)
		}
	}
}

// The branch scope's list says how many commits the branch carries; a
// workspace that is not a repository carries none.
func TestListBranchCommitsCarriesItsTotal(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "checkout", "-qb", "feature")
	writeRepoBytes(t, repo, "one.txt", []byte("1\n"))
	testutil.RunGit(t, repo, "add", "-A")
	testutil.RunGit(t, repo, "commit", "-qm", "one")
	list, err := app.ListBranchCommits(t.Context(), testWorkspaceRef(t, app, repo), "main")
	if err != nil || len(list.Commits) != 1 || list.Total == nil || *list.Total != 1 {
		t.Fatalf("ListBranchCommits() = %d commits of %v, %v; want 1 of 1", len(list.Commits), list.Total, err)
	}
	none, err := app.ListBranchCommits(t.Context(), testWorkspaceRef(t, app, t.TempDir()), "main")
	if err != nil || none.Commits == nil || len(none.Commits) != 0 || none.Total == nil || *none.Total != 0 {
		t.Fatalf("a workspace that is not a repository = %+v, %v; want an empty, complete list", none, err)
	}
}
