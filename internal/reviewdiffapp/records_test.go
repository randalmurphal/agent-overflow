package reviewdiffapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
)

// The open never waits for the pin: it answers its chunk and handle while
// the pin is held; a file read waits for the pin and then answers; the
// snapshot outlives the diff until the pin exits, then is removed once.
func TestTheOpenDoesNotWaitForThePin(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	fresh := []byte("fresh bytes\n")
	writeRepoBytes(t, repo, "fresh.png", fresh)
	ctx, _ := newConn(t)
	started, release := ts.heldPins()
	defer release()

	opened, err := ts.openWorktree(ctx, repo)
	handle := filesHandle(t, opened, err)
	<-started
	if !strings.Contains(opened.Chunk.Data, "b/fresh.png") || opened.ID != "" {
		t.Fatalf("the open answered %q (id %q) while the pin was held", opened.Chunk.Data, opened.ID)
	}
	// The diff fit its first chunk and is closed; the pin still holds the
	// snapshot.
	if n := ts.snapshotDirs(t); n != 1 {
		t.Fatalf("%d snapshots while the pin is held, want 1", n)
	}
	answered := make(chan []ReviewDiffFileSizes, 1)
	go func() {
		sizes, err := ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}})
		if err != nil {
			t.Error(err)
		}
		answered <- sizes
	}()
	select {
	case <-answered:
		t.Fatal("a sizes read answered before the pin settled")
	default:
	}
	release()
	sizes := <-answered
	if len(sizes) != 1 || sizes[0].New != (ReviewDiffFileSide{true, int64(len(fresh))}) {
		t.Fatalf("sizes after the pin = %+v", sizes)
	}
	if n := ts.snapshotDirs(t); n != 0 {
		t.Fatalf("%d snapshots after the pin exited, want 0", n)
	}
}

// A pin that fails answers its own coded refusal on every file read, and
// the patch reads on.
func TestAFailedPinIsAnUnreadableRefusal(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "fresh.png", []byte("fresh bytes\n"))
	writeRepoBytes(t, repo, "big.txt", []byte(strings.Repeat("line\n", 400_000)))
	ctx, _ := newConn(t)
	ts.pinTimeout = time.Millisecond
	ts.pinHook = func(ctx context.Context) { <-ctx.Done() }
	opened, err := ts.openWorktree(ctx, repo)
	handle := filesHandle(t, opened, err)
	_, err = ts.Image(ctx, ref(repo), handle, ReviewDiffFile{Path: "fresh.png"})
	wantCode(t, err, filesUnreadableCode, "This diff's files cannot be read: listing them took longer than 1ms.")
	_, err = ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}})
	wantCode(t, err, filesUnreadableCode, "This diff's files cannot be read: listing them took longer than 1ms.")
	if opened.ID == "" {
		t.Fatal("the big diff holds no id")
	}
	patch, err := ts.readOpened(t, ctx, opened)
	if err != nil || !strings.Contains(patch, "b/fresh.png") {
		t.Fatalf("the patch after a failed pin (err %v)", err)
	}
}

// A files handle is as strict as a diff id: another connection, or the
// same connection in another workspace, is told only that it is not held;
// a read rechecks the scope the open required.
func TestAFilesHandleBelongsToItsConnectionAndWorkspace(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "fresh.png", []byte("fresh bytes\n"))
	ctx, _ := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	handle := filesHandle(t, opened, err)
	if _, err := ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}}); err != nil {
		t.Fatalf("the owner reading its handle: %v", err)
	}
	other, _ := newConn(t)
	_, err = ts.FileSizes(other, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}})
	wantCode(t, err, filesGoneCode, filesGoneMessage)
	_, err = ts.FileSizes(ctx, ref(t.TempDir()), handle, []ReviewDiffFile{{Path: "fresh.png"}})
	wantCode(t, err, filesGoneCode, filesGoneMessage)

	refusal := errors.New("scope refused")
	ts.requireScope = func(_ context.Context, scope transport.Scope, detail string) error {
		if scope != transport.ScopeFilesRead || detail != "reading a review diff's files" {
			t.Errorf("checked %s for %q", scope, detail)
		}
		return refusal
	}
	if _, err := ts.Image(ctx, ref(repo), handle, ReviewDiffFile{Path: "fresh.png"}); !errors.Is(err, refusal) {
		t.Fatalf("a read after the scope was withdrawn: %v, want the refusal", err)
	}
}

// The owner's teardown removes its records, a held diff's and a
// single-chunk diff's alike, with their pins and snapshots, and frees
// their bounds; an open racing teardown keeps nothing.
func TestTeardownRemovesTheOwnersRecords(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "fresh.png", []byte("fresh bytes\n"))
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	started, release := ts.heldPins()
	defer release()

	single, err := ts.openWorktree(ctx, repo)
	filesHandle(t, single, err)
	<-started
	writeRepoBytes(t, repo, "big.txt", []byte(strings.Repeat("line\n", 400_000)))
	held, err := ts.openWorktree(ctx, repo)
	filesHandle(t, held, err)
	<-started
	if held.ID == "" || single.ID != "" {
		t.Fatalf("ids %q and %q, want one held diff and one single chunk", single.ID, held.ID)
	}
	if ts.records.len() != 2 {
		t.Fatalf("%d records before teardown", ts.records.len())
	}
	state.RunCleanups()
	ts.records.pins.Wait()
	if n := ts.records.len(); n != 0 {
		t.Fatalf("%d records after the owner left", n)
	}
	// Closing a held diff's snapshot is asynchronous on teardown.
	waitfor.Until(t, "the snapshots to close after the owner left", func() bool { return ts.snapshotDirs(t) == 0 })
	if ts.records.bindings != 0 || ts.records.pathBytes != 0 {
		t.Fatalf("bounds not freed: %d bindings, %d path bytes", ts.records.bindings, ts.records.pathBytes)
	}

	late, lateState := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	lateState.RunCleanups()
	if _, err := ts.openWorktree(late, repo); err == nil {
		t.Fatal("an open on a closed connection answered")
	}
	ts.records.pins.Wait()
	if n := ts.records.len(); n != 0 || ts.snapshotDirs(t) != 0 {
		t.Fatalf("an open racing teardown kept %d records, %d snapshots", n, ts.snapshotDirs(t))
	}
}

// Eviction and the harness reset stop a held pin: a read waiting on it
// answers that the files are no longer held, and no record, snapshot or
// goroutine is left; the pin publishes nothing.
func TestEvictionAndResetStopAHeldPin(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"eviction", "reset"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			ts := newTestService(t)
			repo := testutil.InitGitRepo(t)
			writeRepoBytes(t, repo, "fresh.png", []byte("fresh bytes\n"))
			ctx, _ := newConn(t)
			// Only a cancel ends the held pin: its own bound is far away.
			ts.pinTimeout = time.Hour
			var pins atomic.Int32
			first := make(chan struct{})
			ts.pinHook = func(ctx context.Context) {
				if pins.Add(1) == 1 {
					close(first)
					<-ctx.Done()
				}
			}
			opened, err := ts.openWorktree(ctx, repo)
			handle := filesHandle(t, opened, err)
			<-first
			waiting := make(chan struct{})
			ts.readHook = func() { close(waiting) }
			read := make(chan error, 1)
			go func() {
				_, err := ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}})
				read <- err
			}()
			<-waiting
			ts.readHook = nil
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				switch how {
				case "eviction":
					for range maxReviewDiffRecords - 1 {
						elsewhere, _ := newConn(t)
						record, _, _ := ts.records.reserve("/elsewhere", callerConn(t, elsewhere), transport.ScopeFilesRead, func() {})
						close(record.done)
					}
					// The next open pushes the held record out and stops its pin.
					opened, err := ts.openCommit(ctx, repo, revParse(t, repo, "HEAD"))
					filesHandle(t, opened, err)
				case "reset":
					ts.Reset()
				}
			}()
			select {
			case <-stopped:
			case <-time.After(10 * time.Second):
				t.Fatalf("the %s did not stop the held pin", how)
			}
			select {
			case err := <-read:
				wantCode(t, err, filesGoneCode, filesGoneMessage)
			case <-time.After(10 * time.Second):
				t.Fatalf("a read waiting on the pin kept waiting after the %s", how)
			}
			_, err = ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}})
			wantCode(t, err, filesGoneCode, filesGoneMessage)
			if n := ts.snapshotDirs(t); n != 0 {
				t.Fatalf("%d snapshots after the %s", n, how)
			}
			done := make(chan struct{})
			go func() { ts.records.pins.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("a pin outlived the %s", how)
			}
		})
	}
}

// The store keeps at most its count, least recently used first out, and a
// settling pin past the per-record or total bound fails with a sentence.
func TestReviewDiffRecordsAreBounded(t *testing.T) {
	t.Parallel()
	var r records
	ctx, _ := newConn(t)
	owner := callerConn(t, ctx)
	reserve := func() *filesRecord {
		record, evicted, err := r.reserve("/w", owner, transport.ScopeFilesRead, func() {})
		if err != nil {
			t.Fatal(err)
		}
		close(record.done)
		for _, gone := range evicted {
			stopRecords(gone)
		}
		return record
	}
	committed := gitdiff.Pin{Old: strings.Repeat("a", 40), New: strings.Repeat("b", 40)}
	worktree := gitdiff.Pin{Old: strings.Repeat("a", 40)}
	first := reserve()
	for i := 1; i < maxReviewDiffRecords; i++ {
		reserve()
	}
	if _, err := r.get(first.id, "/w", owner); err != nil {
		t.Fatalf("the first record went before the bound: %v", err)
	}
	reserve()
	if r.len() != maxReviewDiffRecords {
		t.Fatalf("%d records, want %d", r.len(), maxReviewDiffRecords)
	}
	if _, err := r.get(first.id, "/w", owner); err != nil {
		t.Fatalf("the recently used record was evicted: %v", err)
	}
	if _, err := r.get(first.id, "/other", owner); !errors.Is(err, errFilesGone) {
		t.Fatalf("another workspace = %v, want the same refusal as a missing handle", err)
	}
	r.settle(first, committed, nil, false, "")
	if first.failure != "" {
		t.Fatalf("a committed pin failed: %s", first.failure)
	}

	many := func(n int) []gitdiff.WorktreeBlob {
		blobs := make([]gitdiff.WorktreeBlob, n)
		for i := range blobs {
			blobs[i] = gitdiff.WorktreeBlob{Path: fmt.Sprintf("f%d", i), Mode: "100644"}
		}
		return blobs
	}
	truncated := reserve()
	r.settle(truncated, worktree, many(maxPinnedWorktreeBlobs), true, "")
	if truncated.failure != fmt.Sprintf("it changes more than %d files", maxPinnedWorktreeBlobs) {
		t.Fatalf("a pin past the per-record bound = %q", truncated.failure)
	}
	var full []*filesRecord
	for range maxReviewDiffRecordBindings / maxPinnedWorktreeBlobs {
		record := reserve()
		stopRecords(r.settle(record, worktree, many(maxPinnedWorktreeBlobs), false, "")...)
		if record.failure != "" {
			t.Fatalf("a pin within the total bound failed: %s", record.failure)
		}
		full = append(full, record)
	}
	over := reserve()
	stopRecords(r.settle(over, worktree, many(1), false, "")...)
	if over.failure != "" || r.bindings > maxReviewDiffRecordBindings || r.holds(full[0]) || !r.holds(over) {
		t.Fatalf("a pin past the total bound = %q with %d bindings; the oldest held: %v", over.failure, r.bindings, r.holds(full[0]))
	}

	stopRecords(r.removeAll()...)
	if r.len() != 0 || r.bindings != 0 {
		t.Fatal("removeAll kept records or bindings")
	}
	r.settle(over, worktree, many(1), false, "")
	if r.bindings != 0 {
		t.Fatal("a pin that settled after its record was removed published")
	}
}

// The reported sequence: one connection opens a 1,000-path diff 21 times.
// The 21st pins and reads; the oldest record made room and answers that
// its files are no longer held.
func TestTheBindingBudgetEvictsTheOldestRecords(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	for i := range 1000 {
		writeRepoBytes(t, repo, fmt.Sprintf("f%04d.txt", i), []byte{byte(i)})
	}
	ctx, _ := newConn(t)
	var handles []string
	for range 21 {
		opened, err := ts.openWorktree(ctx, repo)
		handle := filesHandle(t, opened, err)
		if _, err := ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "f0000.txt"}}); err != nil {
			t.Fatalf("open %d: %v", len(handles)+1, err)
		}
		handles = append(handles, handle)
	}
	sizes, err := ts.FileSizes(ctx, ref(repo), handles[20], []ReviewDiffFile{{Path: "f0999.txt"}})
	if err != nil || sizes[0].New != (ReviewDiffFileSide{true, 1}) {
		t.Fatalf("the 21st diff's files = %+v, %v", sizes, err)
	}
	_, err = ts.FileSizes(ctx, ref(repo), handles[0], []ReviewDiffFile{{Path: "f0000.txt"}})
	wantCode(t, err, filesGoneCode, filesGoneMessage)
	if _, err := ts.FileSizes(ctx, ref(repo), handles[1], []ReviewDiffFile{{Path: "f0000.txt"}}); err != nil {
		t.Fatalf("the second diff's files went too: %v", err)
	}
	if ts.records.bindings > maxReviewDiffRecordBindings {
		t.Fatalf("%d bindings held", ts.records.bindings)
	}
}

// The name budget makes room the same way; only a record whose names pass
// it on their own fails.
func TestTheNameBudgetEvictsTheOldestRecords(t *testing.T) {
	t.Parallel()
	var r records
	width := 2000
	perRecord := (maxReviewDiffRecordPathBytes / width) / 4 // four records fill it
	var held []*filesRecord
	for i := range 5 {
		record := reserveSettled(t, &r, manyPaths(fmt.Sprintf("r%d-", i), perRecord, width))
		if record.failure != "" {
			t.Fatalf("record %d failed: %s", i, record.failure)
		}
		held = append(held, record)
	}
	if r.holds(held[0]) || !r.holds(held[1]) || !r.holds(held[4]) || r.pathBytes > maxReviewDiffRecordPathBytes {
		t.Fatalf("held %v %v %v with %d name bytes; want the oldest out", r.holds(held[0]), r.holds(held[1]), r.holds(held[4]), r.pathBytes)
	}
	alone := reserveSettled(t, &r, manyPaths("big", maxPinnedWorktreeBlobs, width))
	if alone.failure != fmt.Sprintf("its file names exceed %d MiB", maxReviewDiffRecordPathBytes>>20) {
		t.Fatalf("a record past the name budget on its own = %q", alone.failure)
	}
	if !r.holds(held[4]) {
		t.Fatal("a record that failed on its own evicted others")
	}
	stopRecords(r.removeAll()...)
	if r.bindings != 0 || r.pathBytes != 0 {
		t.Fatalf("totals after removing everything: %d bindings, %d name bytes", r.bindings, r.pathBytes)
	}
}

// A pending record that a settling pin evicts to make room has its pin
// cancelled and joined: no goroutine, git process or snapshot directory is
// left.
func TestEvictingAPendingRecordStopsItsPin(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "fresh.png", []byte("fresh bytes\n"))
	ctx, _ := newConn(t)
	ts.pinTimeout = time.Hour
	held := make(chan struct{})
	var calls atomic.Int32
	ts.pinHook = func(ctx context.Context) {
		if calls.Add(1) == 1 {
			close(held)
			<-ctx.Done()
		}
	}
	opened, err := ts.openWorktree(ctx, repo)
	pending := filesHandle(t, opened, err)
	<-held
	if n := ts.snapshotDirs(t); n != 1 {
		t.Fatalf("%d snapshots while the pin is held", n)
	}
	for range maxReviewDiffRecordBindings / maxPinnedWorktreeBlobs {
		reserveSettled(t, &ts.records, manyPaths("p", maxPinnedWorktreeBlobs, 8))
	}
	opened, err = ts.openWorktree(ctx, repo)
	settled := filesHandle(t, opened, err)
	done := make(chan struct{})
	go func() { ts.records.pins.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the evicted pin outlived its eviction")
	}
	if n := ts.snapshotDirs(t); n != 0 {
		t.Fatalf("%d snapshots after the pending record was evicted", n)
	}
	_, err = ts.FileSizes(ctx, ref(repo), pending, []ReviewDiffFile{{Path: "fresh.png"}})
	wantCode(t, err, filesGoneCode, filesGoneMessage)
	if _, err := ts.FileSizes(ctx, ref(repo), settled, []ReviewDiffFile{{Path: "fresh.png"}}); err != nil {
		t.Fatalf("the pin that made room: %v", err)
	}
}

// A settling record makes room from the others; it never evicts itself,
// even when it is the least recently used.
func TestASettlingRecordNeverEvictsItself(t *testing.T) {
	t.Parallel()
	var r records
	ctx, _ := newConn(t)
	oldest, evicted, _ := r.reserve("/w", callerConn(t, ctx), transport.ScopeFilesRead, func() {})
	stopRecords(evicted...)
	close(oldest.done)
	var newer []*filesRecord
	for range maxReviewDiffRecordBindings / maxPinnedWorktreeBlobs {
		newer = append(newer, reserveSettled(t, &r, manyPaths("n", maxPinnedWorktreeBlobs, 8)))
	}
	stopRecords(r.settle(oldest, gitdiff.Pin{Old: strings.Repeat("a", 40)}, manyPaths("o", 1, 8), false, "")...)
	if !r.holds(oldest) || r.holds(newer[0]) || !r.holds(newer[1]) || r.bindings != maxReviewDiffRecordBindings-maxPinnedWorktreeBlobs+1 {
		t.Fatalf("held oldest %v, next %v, then %v with %d bindings", r.holds(oldest), r.holds(newer[0]), r.holds(newer[1]), r.bindings)
	}
	stopRecords(r.removeAll()...)
	if r.bindings != 0 || r.pathBytes != 0 {
		t.Fatalf("totals after removing everything: %d bindings, %d name bytes", r.bindings, r.pathBytes)
	}
}

// A read in progress when its record is evicted refuses cleanly; it never
// reads another record's bindings.
func TestAReadWhoseRecordIsEvictedRefuses(t *testing.T) {
	t.Parallel()
	ts := newTestService(t)
	repo := testutil.InitGitRepo(t)
	writeRepoBytes(t, repo, "fresh.png", []byte("fresh bytes\n"))
	ctx, _ := newConn(t)
	opened, err := ts.openWorktree(ctx, repo)
	handle := filesHandle(t, opened, err)
	if _, err := ts.FileSizes(ctx, ref(repo), handle, []ReviewDiffFile{{Path: "fresh.png"}}); err != nil {
		t.Fatal(err)
	}
	reached, proceed := make(chan struct{}), make(chan struct{})
	ts.readHook = func() {
		close(reached)
		<-proceed
	}
	read := make(chan error, 1)
	go func() {
		_, err := ts.Image(ctx, ref(repo), handle, ReviewDiffFile{Path: "fresh.png"})
		read <- err
	}()
	<-reached
	ts.readHook = nil
	// Others take every path, with a record binding the same path.
	for range maxReviewDiffRecordBindings / maxPinnedWorktreeBlobs {
		reserveSettled(t, &ts.records, append(manyPaths("q", maxPinnedWorktreeBlobs-1, 8), gitdiff.WorktreeBlob{Path: "fresh.png", Mode: "100644", Blob: strings.Repeat("e", 40), Size: 9}))
	}
	close(proceed)
	wantCode(t, <-read, filesGoneCode, filesGoneMessage)
}

// Pins settling at once never take the store past its bounds and never
// deadlock; the totals return to zero once everything is removed.
func TestConcurrentSettlesStayWithinTheBounds(t *testing.T) {
	t.Parallel()
	var r records
	var over atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 20 {
					reserveSettled(t, &r, manyPaths(fmt.Sprintf("g%d-%d-", g, i), 3000, 16))
					r.mu.Lock()
					if r.bindings > maxReviewDiffRecordBindings || r.pathBytes > maxReviewDiffRecordPathBytes {
						over.Add(1)
					}
					r.mu.Unlock()
				}
			}()
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent settles deadlocked")
	}
	if over.Load() != 0 {
		t.Fatalf("the bounds were passed %d times", over.Load())
	}
	stopRecords(r.removeAll()...)
	if r.len() != 0 || r.bindings != 0 || r.pathBytes != 0 {
		t.Fatalf("totals after removing everything: %d records, %d bindings, %d name bytes", r.len(), r.bindings, r.pathBytes)
	}
}
