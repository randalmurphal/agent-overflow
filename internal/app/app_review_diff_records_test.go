package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// wantCode asserts err carries the public code and message.
func wantCode(t *testing.T, err error, code, message string) {
	t.Helper()
	gotCode, gotMessage, ok := errorsx.PublicDetails(err)
	if !ok || gotCode != code || gotMessage != message {
		t.Fatalf("err = %v (code %q, message %q), want %q: %q", err, gotCode, gotMessage, code, message)
	}
}

// A files handle is as strict as a diff id: another connection cannot
// read it and is told only that it is not held; a read rechecks the scope
// the open required.
func TestAFilesHandleBelongsToItsConnection(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	app.configDir = t.TempDir()
	h := newImageHistory(t)
	ref := testWorkspaceRef(t, app, h.repo)
	session := pairSessionWithScopes(t, app, "thumb-files", []identity.Scope{identity.ScopeFilesRead})
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{SessionID: session.ID})
	t.Cleanup(state.RunCleanups)

	opened, err := app.OpenCommitDiff(ctx, ref, h.head, false)
	handle := filesHandle(t, opened, err)
	if _, err := app.GetReviewDiffFileSizes(ctx, ref, handle, []ReviewDiffFile{{Path: "added.png"}}); err != nil {
		t.Fatalf("the owner reading its handle: %v", err)
	}
	other, otherState := transport.WithConnState(context.Background(), transport.ConnPrincipal{SessionID: session.ID})
	t.Cleanup(otherState.RunCleanups)
	_, err = app.GetReviewDiffFileSizes(other, ref, handle, []ReviewDiffFile{{Path: "added.png"}})
	wantCode(t, err, reviewDiffFilesGoneCode, "This diff's files are no longer held; reload the diff.")

	// The PR open requires git:operate, which this session does not hold:
	// its handle is refused as a diff id read is.
	rev := gitops.PRRevision{BaseRef: "main", BaseSHA: h.base, HeadSHA: h.head}
	opened, err = app.OpenPRDiff(ctx, ref, prRef(), rev, false, false)
	prHandle := filesHandle(t, opened, err)
	_, err = app.GetReviewDiffFileSizes(ctx, ref, prHandle, []ReviewDiffFile{{Path: "added.png"}})
	wantScopeRefusal(t, err, transport.ScopeGitOperate)
	_, err = app.GetReviewDiffImage(ctx, ref, prHandle, ReviewDiffFile{Path: "added.png"})
	wantScopeRefusal(t, err, transport.ScopeGitOperate)
}

// An edit image read always reads the snapshot row: an overwritten
// snapshot serves the new content, a cleared one is unavailable whatever
// the cache holds, and an unchanged one is decompressed once.
func TestEditImagesFollowTheirSnapshotRow(t *testing.T) {
	t.Parallel()
	app, base := reviewDiffFilesApp(t)
	ctx, _ := reviewDiffConn(t)
	threadID := editThread(t, app, "thread-edit-snapshot-row", "payload-row")
	put := func(content string) {
		t.Helper()
		if err := app.store.PutEditFileSnapshot(threadID, "payload-row", "diagram.svg", content, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() ReviewDiffImageSide {
		t.Helper()
		got, err := app.GetEditDiffImage(ctx, threadID, EditDiffImageRequest{Path: "diagram.svg", EditPayloadID: "payload-row"})
		if err != nil {
			t.Fatal(err)
		}
		return got.New
	}
	contentID := func(side ReviewDiffImageSide) string {
		id, _, _ := strings.Cut(strings.TrimPrefix(side.URL, "/attachments/image/"), "?")
		return id
	}
	a := diagramSVG
	b := strings.Replace(diagramSVG, "alert(1)", "alert(2)", 1)
	put(a)
	first := read()
	expectSide(t, base, "A", first, []byte(a), "image/svg+xml")
	again := read()
	if contentID(again) != contentID(first) {
		t.Fatal("an unchanged snapshot was decompressed again")
	}
	put(b)
	expectSide(t, base, "B over A", read(), []byte(b), "image/svg+xml")

	thread, err := app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	// Rewriting the payload clears its snapshots.
	if _, err := app.store.UpsertItem(store.Item{ID: "item-payload-row", ThreadID: thread.ID, Kind: "tool_call", Role: "assistant", Status: "completed", PayloadID: "payload-row", CreatedAt: now, UpdatedAt: now},
		&store.Payload{ID: "payload-row", Kind: "tool_result", Data: []byte("diff --git a/diagram.svg b/diagram.svg\n"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != (ReviewDiffImageSide{Unavailable: "This edit's file content was not recorded."}) {
		t.Fatalf("a cleared snapshot = %+v, want unavailable", got)
	}
}
