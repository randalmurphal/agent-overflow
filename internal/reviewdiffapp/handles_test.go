package reviewdiffapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
)

// The worst case for a chunk's frame: every byte a six-byte escape.
func TestReviewDiffChunkAtTheCeilingFitsTheReadLimit(t *testing.T) {
	t.Parallel()
	raw := strings.Repeat("\x01", gitdiff.MaxChunkBytes)
	buf, err := json.Marshal(ReviewDiffChunk{Data: raw, Offset: 1 << 40, NextOffset: 1<<40 + gitdiff.MaxChunkBytes})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(buf) < 6*gitdiff.MaxChunkBytes {
		t.Fatalf("a %d-byte chunk is a %d-byte result: not the worst case", len(raw), len(buf))
	}
	// Room for the reply envelope around the result.
	if len(buf)+4096 > transport.DefaultReadLimit {
		t.Fatalf("a %d-byte chunk is a %d-byte result, past the %d-byte read limit", len(raw), len(buf), transport.DefaultReadLimit)
	}
}

func TestOpenReviewDiffHoldsNothingForAPatchThatFitsTheFirstChunk(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "README.txt", []byte("hello\nedited\n"))
	ctx, _ := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if opened.ID != "" || !opened.Chunk.EOF || !strings.Contains(opened.Chunk.Data, "+edited") {
		t.Fatalf("opened = %+v; want the whole patch and no handle", opened)
	}
	if n := ts.Holds().Diffs; n != 0 {
		t.Fatalf("%d diffs held after a one-chunk patch", n)
	}
	// The files pin holds the snapshot until it settles, then lets go.
	ts.records.pins.Wait()
	if n := ts.snapshotDirs(t); n != 0 {
		t.Fatalf("%d snapshots left after a one-chunk patch", n)
	}
}

func TestReviewDiffHandleReadsTheRestOnlyOnItsConnection(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo, content := largeRepo(t)
	ctx, _ := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if opened.ID == "" || opened.Chunk.EOF {
		t.Fatalf("a %d-byte patch must hold a handle past its first chunk", len(content))
	}

	otherCtx, _ := newConn(t)
	if _, err := ts.Read(otherCtx, opened.ID, opened.Chunk.NextOffset, 1<<20); !errors.Is(err, ErrReviewDiffNotFound) {
		t.Fatalf("read on another connection: err = %v, want ErrReviewDiffNotFound", err)
	}
	if err := ts.Release(otherCtx, opened.ID); err != nil {
		t.Fatalf("release on another connection: %v", err)
	}
	if n := ts.Holds().Diffs; n != 1 {
		t.Fatalf("another connection's release closed the diff: %d held", n)
	}

	patch, err := ts.readOpened(t, ctx, opened)
	if err != nil {
		t.Fatalf("read the rest: %v", err)
	}
	if want := "+" + strings.ReplaceAll(strings.TrimSuffix(content, "\n"), "\n", "\n+") + "\n"; !strings.Contains(patch, want) {
		t.Fatal("the reassembled patch does not hold the whole file")
	}
	if n := ts.Holds().Diffs; n != 0 {
		t.Fatalf("%d diffs held after release", n)
	}
	ts.records.pins.Wait()
	if n := ts.snapshotDirs(t); n != 0 {
		t.Fatalf("%d snapshots left after release", n)
	}
	if _, err := ts.Read(ctx, opened.ID, 0, 1<<20); !errors.Is(err, ErrReviewDiffNotFound) {
		t.Fatalf("read after release: err = %v, want ErrReviewDiffNotFound", err)
	}
}

func TestReviewDiffIsReleasedWithItsConnection(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo, _ := largeRepo(t)
	ctx, state := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	if err != nil || opened.ID == "" {
		t.Fatalf("open: %+v, %v", opened.ID, err)
	}
	state.RunCleanups()
	waitfor.Until(t, "the diff to close with its connection", func() bool {
		return ts.Holds().Diffs == 0 && ts.snapshotDirs(t) == 0
	})
}

func TestReviewDiffBootSweepRemovesSnapshotsFromTheLastRun(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	left := filepath.Join(ts.dataDir, SnapshotDir, "snapshot-123", "objects")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(left, "blob"), []byte("left behind"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := ts.SweepSnapshots(); err != nil {
		t.Fatalf("SweepSnapshots: %v", err)
	}
	if n := ts.snapshotDirs(t); n != 0 {
		t.Fatalf("%d snapshots survived the boot sweep", n)
	}
}

// A handle is read under the scope its Open required, checked on every
// read.
func TestReadReviewDiffRechecksTheScopeItsOpenRequired(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	refusal := errors.New("scope refused")
	var checked []transport.Scope
	ts.requireScope = func(_ context.Context, scope transport.Scope, detail string) error {
		checked = append(checked, scope)
		if detail != "reading a review diff" {
			t.Errorf("scope detail = %q", detail)
		}
		if scope == transport.ScopeGitOperate {
			return refusal
		}
		return nil
	}
	repo, _ := largeRepo(t)
	ctx, _ := newConn(t)
	conn := callerConn(t, ctx)
	for _, scope := range []transport.Scope{transport.ScopeFilesRead, transport.ScopeGitOperate} {
		opened, err := ts.Open(ctx, conn, "open", scope, gitdiff.Options{}, func(tempRoot string) (*gitdiff.Sides, error) {
			return gitdiff.WorktreeSides(ctx, repo, tempRoot)
		})
		if err != nil || opened.ID == "" {
			t.Fatalf("open under %s: %+v, %v", scope, opened.ID, err)
		}
		_, err = ts.Read(ctx, opened.ID, opened.Chunk.NextOffset, 1<<20)
		if want := scope == transport.ScopeGitOperate; errors.Is(err, refusal) != want {
			t.Fatalf("read under %s: err = %v, refused want %v", scope, err, want)
		}
	}
	if len(checked) != 2 || checked[0] != transport.ScopeFilesRead || checked[1] != transport.ScopeGitOperate {
		t.Fatalf("checked scopes %v, want each open's own", checked)
	}
}

// A read that finds its diff closed under it answers "not open", the one
// error the client retries from a fresh Open.
func TestReadReviewDiffOfAClosedDiffIsNotOpen(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo, _ := largeRepo(t)
	ctx, _ := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	if err != nil || opened.ID == "" {
		t.Fatalf("open: %+v, %v", opened.ID, err)
	}
	open, err := ts.owned(ctx, opened.ID)
	if err != nil {
		t.Fatalf("owned: %v", err)
	}
	if err := open.diff.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := ts.Read(ctx, opened.ID, opened.Chunk.NextOffset, 1<<20); !errors.Is(err, ErrReviewDiffNotFound) {
		t.Fatalf("read of a closed diff: err = %v, want ErrReviewDiffNotFound", err)
	}
}

// A read or file read after shutdown began is refused with the shutdown
// error.
func TestReadsAfterShutdownBeganAreRefused(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo, _ := largeRepo(t)
	ctx, _ := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	handle := filesHandle(t, opened, err)
	ts.shuttingDown.Store(true)
	if _, err := ts.Read(ctx, opened.ID, opened.Chunk.NextOffset, 1<<20); !errors.Is(err, errShuttingDown) {
		t.Fatalf("read after shutdown began: %v, want the shutdown error", err)
	}
	if _, err := ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "generated.txt"}}); !errors.Is(err, errShuttingDown) {
		t.Fatalf("file sizes after shutdown began: %v, want the shutdown error", err)
	}
	ts.ClosePins()
	if err := ts.CloseDiffs(); err != nil {
		t.Fatal(err)
	}
}

// A diff whose hold is refused, on a connection that is closing or on none
// at all, is closed before the refusal returns, its close's failure joins
// the refusal, and nothing is held: the refusal does not hand the close to
// a release that runs later.
func TestARefusedHoldClosesTheDiffBeforeItReturns(t *testing.T) {
	t.Parallel()
	closing, state := newConn(t)
	state.RunCleanups()
	errClosing := errors.New("closing the diff failed")
	for _, tc := range []struct {
		name string
		conn *transport.ConnState
		want error
	}{
		{"a closing connection", callerConn(t, closing), transport.ErrConnectionClosing},
		{"no connection", nil, transport.ErrNoConnection},
	} {
		ts := newTestService(t)
		diff := &closingDiff{err: errClosing}
		_, err := ts.hold(tc.conn, diff, transport.ScopeFilesRead)
		if !errors.Is(err, tc.want) || !errors.Is(err, errClosing) {
			t.Fatalf("%s: hold = %v, want %v joined with the close's failure", tc.name, err, tc.want)
		}
		if got := diff.closes.Load(); got != 1 {
			t.Fatalf("%s: the refused diff was closed %d times by the time the refusal returned, want 1", tc.name, got)
		}
		if n := ts.Holds().Diffs; n != 0 {
			t.Fatalf("%s: a refused hold left %d diffs held", tc.name, n)
		}
	}
}

// A record is tied to its connection from the moment it is reserved, so an
// eviction that lands before its open finishes unties what it removes,
// and a record evicted from under its open leaves nothing bound.
func TestAReviewDiffRecordIsTiedWhenItIsReserved(t *testing.T) {
	t.Parallel()
	ctx, state := newConn(t)
	conn := callerConn(t, ctx)
	r := &records{}
	first, _, err := r.reserve("/w", conn, transport.ScopeFilesRead, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !state.Bound(filesCleanupKey(first.id)) {
		t.Fatal("a reserved record is not tied to its connection yet")
	}
	close(first.done)
	var evicted []*filesRecord
	for range maxReviewDiffRecords {
		record, pushed, err := r.reserve("/w", conn, transport.ScopeFilesRead, func() {})
		if err != nil {
			t.Fatal(err)
		}
		close(record.done)
		evicted = append(evicted, pushed...)
	}
	if len(evicted) != 1 || evicted[0] != first {
		t.Fatalf("evicted %d records, want the first", len(evicted))
	}
	stopRecords(evicted...)
	if state.Bound(filesCleanupKey(first.id)) {
		t.Fatal("an evicted record left its release bound on its connection")
	}
	none, _, err := r.reserve("/w", nil, transport.ScopeFilesRead, func() {})
	if !errors.Is(err, transport.ErrNoConnection) || none != nil {
		t.Fatalf("reserve with no connection = %v, %v; want ErrNoConnection and no record", none, err)
	}
	if n := r.len(); n != maxReviewDiffRecords {
		t.Fatalf("%d records after a refused reserve, want %d", n, maxReviewDiffRecords)
	}
}

// An open refused after its record was reserved (the handle cap is
// reached) removes the record and leaves nothing bound on its connection.
func TestAnOpenRefusedAfterItsRecordLeavesNothingTied(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	t.Cleanup(ts.ClosePins)
	repo, _ := largeRepo(t)
	ts.diffs.diffs = make(map[string]*heldDiff, maxReviewDiffHandles)
	for i := range maxReviewDiffHandles {
		ts.diffs.diffs[fmt.Sprint("held-", i)] = &heldDiff{}
	}
	t.Cleanup(func() { ts.diffs.diffs = nil })
	ctx, state := newConn(t)
	// The handle registry's lock holds the open at its hold, after its
	// record was reserved, so the record's tie is seen before the refusal
	// rolls it back: the rollback is proven only if there was a release.
	ts.diffs.mu.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(ts.diffs.mu.Unlock) }
	t.Cleanup(unlock)
	refused := make(chan error, 1)
	go func() {
		_, err := ts.openWorktree(ctx, repo)
		refused <- err
	}()
	waitfor.Until(t, "the open to bind its reserved record", func() bool { return len(state.BoundKeys()) != 0 })
	tied := state.BoundKeys()
	unlock()
	if err := <-refused; !errors.Is(err, ErrTooManyReviewDiffs) {
		t.Fatalf("open past the handle cap = %v, want ErrTooManyReviewDiffs", err)
	}
	if len(tied) != 1 {
		t.Fatalf("the open's reserved record had %d releases bound before its refusal, want 1: %v", len(tied), tied)
	}
	if n := ts.records.len(); n != 0 {
		t.Fatalf("the refused open left %d records", n)
	}
	if keys := state.BoundKeys(); len(keys) != 0 {
		t.Fatalf("the refused open left releases bound on its connection: %v", keys)
	}
	if n := ts.snapshotDirs(t); n != 0 {
		t.Fatalf("a refused open left %d snapshots", n)
	}
}

// An open that reaches the file records after shutdown removed them is
// refused and leaves no pin, diff or snapshot behind.
func TestOpenReviewDiffIsRefusedOnceItsRecordsAreClosed(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo, _ := largeRepo(t)
	ctx, _ := newConn(t)
	ts.ClosePins()
	if _, err := ts.openWorktree(ctx, repo); !errors.Is(err, errShuttingDown) {
		t.Fatalf("open after the records closed: err = %v, want the shutdown error", err)
	}
	ts.records.pins.Wait()
	if n := ts.records.len(); n != 0 {
		t.Fatalf("%d file records held after a refused open", n)
	}
	if ts.Holds().Diffs != 0 || ts.snapshotDirs(t) != 0 {
		t.Fatal("the refused open left a diff or a snapshot")
	}
}

func TestCloseDiffsReportsACloseFailureAndRefusesNewHandles(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	failure := errors.New("snapshot not removed")
	held := &closingDiff{err: failure}
	ctx, _ := newConn(t)
	if _, err := ts.hold(callerConn(t, ctx), held, transport.ScopeFilesRead); err != nil {
		t.Fatalf("hold: %v", err)
	}
	if err := ts.CloseDiffs(); !errors.Is(err, failure) {
		t.Fatalf("CloseDiffs: err = %v, want the close's failure", err)
	}
	if n := held.closes.Load(); n != 1 {
		t.Fatalf("the held diff was closed %d times", n)
	}

	late := &closingDiff{}
	if _, err := ts.hold(callerConn(t, ctx), late, transport.ScopeFilesRead); !errors.Is(err, errShuttingDown) {
		t.Fatalf("hold after shutdown closed the diffs: err = %v, want the shutdown error", err)
	}
	if n := late.closes.Load(); n != 1 {
		t.Fatalf("the refused diff was closed %d times, want once", n)
	}
	if n := ts.Holds().Diffs; n != 0 {
		t.Fatalf("%d diffs held after a refused hold", n)
	}
	if err := ts.CloseDiffs(); err != nil {
		t.Fatalf("CloseDiffs twice: %v", err)
	}
}

// A connection's teardown closes its diffs on a goroutine nothing else
// waits for; shutdown returns only once such a close has finished.
func TestCloseDiffsWaitsForACloseAConnectionStarted(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	ctx, conn := newConn(t)
	diff := &closingDiff{entered: make(chan struct{}), release: make(chan struct{})}
	if _, err := ts.hold(callerConn(t, ctx), diff, transport.ScopeFilesRead); err != nil {
		t.Fatalf("hold: %v", err)
	}
	conn.RunCleanups()
	select {
	case <-diff.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection's teardown never closed its diff")
	}

	done := make(chan error, 1)
	go func() { done <- ts.CloseDiffs() }()
	select {
	case err := <-done:
		t.Fatalf("CloseDiffs returned %v while a close was running", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(diff.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CloseDiffs: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CloseDiffs did not return after the close finished")
	}
	if n := diff.closes.Load(); n != 1 {
		t.Fatalf("the diff was closed %d times", n)
	}
}
