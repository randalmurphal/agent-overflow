package app

import (
	"context"
	"errors"
	"testing"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/transport"
)

// Shutdown ends the git process and removes the snapshot of every diff
// still open, though the connections holding them are still open, and
// leaves nothing that would take another.
func TestShutdownClosesHeldReviewDiffs(t *testing.T) {
	t.Parallel()
	app := newReviewDiffTestApp(t)
	ref, _ := largeWorkspace(t, app)
	workspace, err := app.reviewWorkspace("open", ref)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := reviewDiffConn(t)
	second, _ := reviewDiffConn(t)
	for name, callCtx := range map[string]context.Context{"one connection": first, "another connection": second} {
		opened, err := app.OpenWorkspaceDiff(callCtx, ref, false)
		if err != nil || opened.ID == "" {
			t.Fatalf("OpenWorkspaceDiff for %s: %+v, %v", name, opened.ID, err)
		}
	}
	if n := openReviewDiffCount(app); n != 2 {
		t.Fatalf("%d diffs held, want 2", n)
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if n := openReviewDiffCount(app); n != 0 {
		t.Fatalf("%d diffs held after shutdown", n)
	}
	if holds := app.reviewDiffService().Holds(); holds.Records != 0 {
		t.Fatalf("%d file records held after shutdown", holds.Records)
	}
	if n := snapshotEntries(t, app); n != 0 {
		t.Fatalf("%d snapshots left after shutdown", n)
	}
	// What would take another refuses: the records and the handles alike.
	ctx := connCtx(t)
	opened := false
	_, err = app.reviewDiffService().Open(ctx, testConnection(t, ctx), "open", transport.ScopeFilesRead, gitdiff.Options{}, func(tempRoot string) (*gitdiff.Sides, error) {
		opened = true
		return gitdiff.WorktreeSides(ctx, workspace, tempRoot)
	})
	if !opened || !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("open after shutdown (sides opened %v): err = %v, want ErrShuttingDown", opened, err)
	}
	if n := snapshotEntries(t, app); n != 0 {
		t.Fatalf("a refused open left %d snapshots", n)
	}
}
