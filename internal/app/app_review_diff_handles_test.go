package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/reviewdiffapp"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/transport"
)

// newReviewDiffTestApp is newTestAppWithStore with the data directory the
// review diffs keep their worktree snapshots in.
func newReviewDiffTestApp(t *testing.T) *App {
	t.Helper()
	app := newTestAppWithStore(t)
	app.configDir = t.TempDir()
	return app
}

// reviewDiffConn returns a call context on a fresh connection, and ends that
// connection when the test does.
func reviewDiffConn(t *testing.T) (context.Context, *transport.ConnState) {
	t.Helper()
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	t.Cleanup(state.RunCleanups)
	return ctx, state
}

// readOpenedReviewDiff reads the rest of an opened diff on ctx's
// connection and releases it.
func readOpenedReviewDiff(t *testing.T, app *App, ctx context.Context, opened ReviewDiffOpened) (string, error) {
	t.Helper()
	patch := opened.Chunk.Data
	if opened.ID == "" {
		if !opened.Chunk.EOF {
			t.Fatal("an opened diff with more to read must hold a handle")
		}
		return patch, nil
	}
	defer func() {
		if err := app.ReleaseReviewDiff(ctx, opened.ID); err != nil {
			t.Errorf("ReleaseReviewDiff: %v", err)
		}
	}()
	for chunk := opened.Chunk; !chunk.EOF; {
		var err error
		chunk, err = app.ReadReviewDiff(ctx, opened.ID, chunk.NextOffset, 4<<20)
		if err != nil {
			return "", err
		}
		patch += chunk.Data
	}
	return patch, nil
}

func openWorkspacePatch(t *testing.T, app *App, ref WorkspaceRef) (string, error) {
	t.Helper()
	ctx, _ := reviewDiffConn(t)
	opened, err := app.OpenWorkspaceDiff(ctx, ref, false)
	if err != nil {
		return "", err
	}
	return readOpenedReviewDiff(t, app, ctx, opened)
}

func openBranchBasePatch(t *testing.T, app *App, ref WorkspaceRef, base string, ignoreWhitespace bool) (string, error) {
	t.Helper()
	ctx, _ := reviewDiffConn(t)
	opened, err := app.OpenBranchBaseDiff(ctx, ref, base, ignoreWhitespace)
	if err != nil {
		return "", err
	}
	return readOpenedReviewDiff(t, app, ctx, opened)
}

func openPRCommitPatch(t *testing.T, app *App, ref WorkspaceRef, rev gitops.PRRevision, sha string) (string, error) {
	t.Helper()
	ctx, _ := reviewDiffConn(t)
	opened, err := app.OpenPRCommitDiff(ctx, ref, prRef(), rev, sha, sha, false, true)
	if err != nil {
		return "", err
	}
	return readOpenedReviewDiff(t, app, ctx, opened)
}

func snapshotEntries(t *testing.T, app *App) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(app.configDir, reviewdiffapp.SnapshotDir))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("read snapshot dir: %v", err)
	}
	return len(entries)
}

func openReviewDiffCount(app *App) int {
	return app.reviewDiffService().Holds().Diffs
}

// largeWorkspace returns a workspace whose uncommitted patch is several
// first chunks long.
func largeWorkspace(t *testing.T, app *App) (WorkspaceRef, string) {
	t.Helper()
	repo := initMainGitRepo(t)
	var b strings.Builder
	for b.Len() < 3*reviewdiffapp.FirstChunkBytes {
		b.WriteString("a line of generated content that goes on for a while\n")
	}
	if err := os.WriteFile(filepath.Join(repo, "generated.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write generated file: %v", err)
	}
	return testWorkspaceRef(t, app, repo), b.String()
}

// The forge's base tip has moved on past the clone's origin/main: the read
// fetches it, and the three-dot diff leaves the base's own commit out.
func TestOpenPRDiffIsTheThreeDotDiffAtTheRevision(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, clone, prSHAs := prCloneFixture(t, app)
	origin := moveOriginMainOn(t, clone)
	rev := gitops.PRRevision{BaseRef: "main", BaseSHA: revParseIn(t, origin, "main"), HeadSHA: prSHAs[0]}
	ctx, _ := reviewDiffConn(t)
	opened, err := app.OpenPRDiff(ctx, ref, prRef(), rev, false, true)
	if err != nil {
		t.Fatalf("OpenPRDiff: %v", err)
	}
	patch, err := readOpenedReviewDiff(t, app, ctx, opened)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, want := range []string{"+first.txt content", "+second.txt content"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("PR diff lacks %q:\n%s", want, patch)
		}
	}
	if strings.Contains(patch, "base moved on") {
		t.Fatalf("PR diff includes the base's own later commit:\n%s", patch)
	}
}

// A commit the clone lacks and cannot fetch fails the read with git's own
// diagnosis rather than an exit code.
func TestOpenPRDiffReportsWhyTheCommitsCouldNotBeFetched(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, clone, prSHAs := prCloneFixture(t, app)
	origin := moveOriginMainOn(t, clone)
	rev := gitops.PRRevision{BaseRef: "main", BaseSHA: revParseIn(t, origin, "main"), HeadSHA: prSHAs[0]}
	testutil.RunGit(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
	ctx, _ := reviewDiffConn(t)
	_, err := app.OpenPRDiff(ctx, ref, prRef(), rev, false, true)
	if err == nil {
		t.Fatal("OpenPRDiff succeeded without the base commit")
	}
	for _, want := range []string{"open PR diff: fetch pull request commits", "exited with code 128", "fatal:"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %q", err, want)
		}
	}
}

// moveOriginMainOn commits to the fixture origin's main after the clone
// was made and returns the origin's path.
func moveOriginMainOn(t *testing.T, clone string) string {
	t.Helper()
	origin, _, err := gitops.NewCore().Execute(clone, "remote", "get-url", "origin")
	if err != nil {
		t.Fatalf("origin url: %v", err)
	}
	origin = strings.TrimSpace(origin)
	if err := os.WriteFile(filepath.Join(origin, "base-only.txt"), []byte("base moved on\n"), 0o644); err != nil {
		t.Fatalf("write base-only: %v", err)
	}
	testutil.RunGit(t, origin, "add", "base-only.txt")
	testutil.RunGit(t, origin, "commit", "-m", "base moves on")
	return origin
}

func revParseIn(t *testing.T, repo, rev string) string {
	t.Helper()
	out, _, err := gitops.NewCore().Execute(repo, "rev-parse", rev)
	if err != nil {
		t.Fatalf("rev-parse %s: %v", rev, err)
	}
	return strings.TrimSpace(out)
}

// A handle is read under the scope its Open required, checked on every
// read, whatever the reading method's own floor admits.
func TestReadReviewDiffRequiresTheScopeItsOpenRequired(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	threadID := seedEditPayloads(t, app, 1, generatedPatch("big.go", 60000))
	session := pairSessionWithScopes(t, app, "thumb-threads", []identity.Scope{identity.ScopeThreadsRead})
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{SessionID: session.ID})
	t.Cleanup(state.RunCleanups)

	opened, err := app.OpenTurnEditsDiff(ctx, threadID, 1)
	if err != nil || opened.ID == "" {
		t.Fatalf("OpenTurnEditsDiff() = %+v, %v", opened.ID, err)
	}
	if _, err := app.ReadReviewDiff(ctx, opened.ID, opened.Chunk.NextOffset, 1<<20); err != nil {
		t.Fatalf("a session holding threads:read reading an edits diff: %v", err)
	}

	diff, err := newEditsDiff(ctx, app.store, threadID, opened.PayloadIDs)
	if err != nil {
		t.Fatalf("newEditsDiff() error = %v", err)
	}
	held, err := app.reviewDiffService().Hold(ctx, testConnection(t, ctx), "hold", transport.ScopeFilesRead, diff)
	if err != nil || held.ID == "" {
		t.Fatalf("Hold() = %+v, %v", held.ID, err)
	}
	id := held.ID
	_, err = app.ReadReviewDiff(ctx, id, 0, 1<<20)
	wantScopeRefusal(t, err, transport.ScopeFilesRead)
	if err := app.ReleaseReviewDiff(ctx, id); err != nil {
		t.Fatalf("a session releasing its own handle: %v", err)
	}
	if n := openReviewDiffCount(app); n != 1 {
		t.Fatalf("%d diffs held, want only the edits diff", n)
	}
}

// reviewDiffTieFixture is a repository the git-backed Open*Diff rows of
// connectionTieChecks all open a diff of: a feature branch one commit off
// main, with an uncommitted file.
type reviewDiffTieFixture struct {
	ref WorkspaceRef
	rev gitops.PRRevision
}

const reviewDiffTieUncommitted = "uncommitted.txt"

// gitReviewDiffConnectionTie is a git-backed Open*Diff method's row of
// connectionTieChecks: the files record every such open keeps for its
// connection, which nothing but the connection or eviction removes. The
// diffs it opens fit their first chunk, so no handle is held.
func gitReviewDiffConnectionTie(t *testing.T, open func(*App, context.Context, reviewDiffTieFixture) (ReviewDiffOpened, error)) connectionTie {
	app := newReviewDiffTestApp(t)
	t.Cleanup(func() {
		app.reviewDiffService().ClosePins()
		if err := app.reviewDiffService().CloseDiffs(); err != nil {
			t.Error(err)
		}
	})
	h := newImageHistory(t)
	writeRepoBytes(t, h.repo, reviewDiffTieUncommitted, []byte("not committed\n"))
	fixture := reviewDiffTieFixture{
		ref: testWorkspaceRef(t, app, h.repo),
		rev: gitops.PRRevision{BaseRef: "main", BaseSHA: h.base, HeadSHA: h.head},
	}
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			opened, err := open(app, ctx, fixture)
			if err == nil && opened.ID != "" {
				t.Fatal("the fixture's diff should fit its first chunk")
			}
			return opened.FilesHandle, err
		},
		held: func() int { holds := app.reviewDiffService().Holds(); return holds.Records + holds.Diffs },
	}
}

// editsReviewDiffConnectionTie is an edits Open*Diff method's row of
// connectionTieChecks: a diff too long for its first chunk, held under a
// handle only its own connection releases.
func editsReviewDiffConnectionTie(t *testing.T, open func(*App, context.Context, string) (ReviewDiffOpened, error)) connectionTie {
	app := newReviewDiffTestApp(t)
	t.Cleanup(func() {
		if err := app.reviewDiffService().CloseDiffs(); err != nil {
			t.Error(err)
		}
	})
	threadID := seedEditPayloads(t, app, 1, generatedPatch("big.go", 60000))
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			opened, err := open(app, ctx, threadID)
			if err == nil && opened.ID == "" {
				t.Fatal("the fixture's diff should be held past its first chunk")
			}
			return opened.ID, err
		},
		held:    func() int { return openReviewDiffCount(app) },
		release: app.ReleaseReviewDiff,
		key:     reviewdiffapp.CleanupKey,
	}
}
