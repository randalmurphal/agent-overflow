package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/reviewdiffapp"
	"agent-overflow/internal/testutil"
)

// cancelledContext is a request context that has already ended.
func cancelledContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

func wantCanceled(t *testing.T, call string, err error) {
	t.Helper()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%s error = %v, want context.Canceled", call, err)
	}
}

// The live-scope review reads run git on the request context: a context
// that ended is the caller's error, never an empty list or an unprimed
// success. Each request would succeed on a live context.
func TestReviewDiffLiveReadsHonorTheirContext(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	repo := testutil.InitGitRepo(t)
	ref := testWorkspaceRef(t, app, repo)
	head, _, err := gitops.NewCore().Execute(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	head = strings.TrimSpace(head)
	ctx := cancelledContext(t)

	if _, err := app.ListBranchCommits(t.Context(), ref, "main"); err != nil {
		t.Fatalf("ListBranchCommits(live) error = %v", err)
	}
	_, err = app.ListBranchCommits(ctx, ref, "main")
	wantCanceled(t, "ListBranchCommits", err)
	_, err = app.ListRecentCommits(ctx, ref)
	wantCanceled(t, "ListRecentCommits", err)

	// The workspace scope reads only the file on disk, and still answers
	// the ended request with its error.
	workspaceReq := DiffContextRequest{Scope: "workspace", Path: "README.txt", StartLine: 1, EndLine: 1}
	if _, err := app.GetDiffContextLines(t.Context(), ref, workspaceReq); err != nil {
		t.Fatalf("GetDiffContextLines(workspace, live) error = %v", err)
	}
	_, err = app.GetDiffContextLines(ctx, ref, workspaceReq)
	wantCanceled(t, "GetDiffContextLines(workspace)", err)

	req := DiffContextRequest{Scope: "commit", CommitSHA: head, Path: "README.txt", StartLine: 1, EndLine: 1}
	if _, err := app.GetDiffContextLines(t.Context(), ref, req); err != nil {
		t.Fatalf("GetDiffContextLines(live) error = %v", err)
	}
	_, err = app.GetDiffContextLines(ctx, ref, req)
	wantCanceled(t, "GetDiffContextLines", err)

	highlight := HighlightPatchContextRequest{Scope: "commit", CommitSHA: head, Path: "README.txt", Patch: readmePatch("README.txt")}
	if res, err := app.HighlightPatchWithContext(t.Context(), ref, highlight); err != nil || !res.Primed {
		t.Fatalf("HighlightPatchWithContext(live) = primed %v, %v; want primed", res.Primed, err)
	}
	_, err = app.HighlightPatchWithContext(ctx, ref, highlight)
	wantCanceled(t, "HighlightPatchWithContext", err)
}

// readmePatch is a one-hunk patch whose new side is testutil.InitGitRepo's
// README.txt.
func readmePatch(path string) string {
	return "diff --git a/" + path + " b/" + path + "\n--- a/" + path + "\n+++ b/" + path + "\n@@ -1 +1 @@\n-old\n+hello\n"
}

// The edits-scope reads scan the turn's edit payloads on the request
// context. A scan the context cut is not a missing snapshot: without this,
// the workspace file below would verify and be served.
func TestReviewDiffEditReadsHonorTheirContext(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	workspace := t.TempDir()
	thread := testThread("thread-edit-reads-cancel")
	thread.WorkspacePath = workspace
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "README.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := readmePatch("README.txt")
	insertDiffSpanPayload(t, app, thread.ID, "item-edit", "payload-edit", "tool_result", patch)
	ctx := cancelledContext(t)

	req := DiffContextRequest{Scope: "edits", Path: "README.txt", StartLine: 1, EndLine: 1, VerifyPatch: patch, EditTurnIndex: 0}
	if _, err := app.GetEditDiffContextLines(t.Context(), thread.ID, req); err != nil {
		t.Fatalf("GetEditDiffContextLines(live) error = %v", err)
	}
	_, err := app.GetEditDiffContextLines(ctx, thread.ID, req)
	wantCanceled(t, "GetEditDiffContextLines", err)

	highlight := HighlightPatchContextRequest{Scope: "edits", Path: "README.txt", Patch: patch, EditTurnIndex: 0}
	if res, err := app.HighlightEditPatchWithContext(t.Context(), thread.ID, highlight); err != nil || !res.Primed {
		t.Fatalf("HighlightEditPatchWithContext(live) = primed %v, %v; want primed", res.Primed, err)
	}
	_, err = app.HighlightEditPatchWithContext(ctx, thread.ID, highlight)
	wantCanceled(t, "HighlightEditPatchWithContext", err)

	// A named payload needs no scan: the read's own check refuses it, and
	// the batch answers the ended request instead of an empty verdict.
	named := req
	named.EditPayloadID = "payload-edit"
	_, err = app.GetEditDiffContextLines(ctx, thread.ID, named)
	wantCanceled(t, "GetEditDiffContextLines(named payload)", err)

	verify := VerifyEditDiffsRequest{EditPayloadID: "payload-edit", Files: []EditDiffVerifyFile{{Path: "README.txt", VerifyPatch: patch}}}
	if res, err := app.VerifyEditDiffs(t.Context(), thread.ID, verify); err != nil || len(res.ExpandablePaths) != 1 {
		t.Fatalf("VerifyEditDiffs(live) = %v, %v; want [README.txt]", res.ExpandablePaths, err)
	}
	_, err = app.VerifyEditDiffs(ctx, thread.ID, verify)
	wantCanceled(t, "VerifyEditDiffs", err)
}

// A diff's background pin outlives the open that started it, so it ends
// with the App's lifetime rather than running on a detached context.
func TestReviewDiffPinEndsWithTheApp(t *testing.T) {
	t.Parallel()
	app, _ := reviewDiffFilesApp(t)
	app.ensureLifeCtx()
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "fresh.png", sizedPNG(t, 2, 2))
	ref := testWorkspaceRef(t, app, repo)
	ctx, _ := reviewDiffConn(t)
	pinCtx := make(chan context.Context, 1)
	app.reviewDiffService().SetHooks(reviewdiffapp.Hooks{Pin: func(ctx context.Context) {
		pinCtx <- ctx
		<-ctx.Done()
	}})

	opened, err := app.OpenWorkspaceDiff(ctx, ref, false)
	filesHandle(t, opened, err)
	pin := <-pinCtx
	if err := pin.Err(); err != nil {
		t.Fatalf("the pin ended before the App did: %v", err)
	}
	app.cancelLifeCtx()
	if !errors.Is(pin.Err(), context.Canceled) {
		t.Fatalf("pin context after the App's lifetime ended: %v, want context.Canceled", pin.Err())
	}
}
