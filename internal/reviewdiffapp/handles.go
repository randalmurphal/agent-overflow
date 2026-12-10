package reviewdiffapp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/google/uuid"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/jstext"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
)

// maxReviewDiffHandles bounds the review diffs held open across the app.
// Each can hold a git process and a worktree snapshot on disk, so an
// unbounded map is a resource-exhaustion surface for a caller that opens in
// a loop and never releases. Review panes and gate diffs are counted in
// single digits, and a diff read to the end in its first chunk holds no
// handle at all.
const maxReviewDiffHandles = 256

// FirstChunkBytes is the part of a diff an Open* call returns with the
// handle: most diffs fit, so they cost one call and hold nothing.
const FirstChunkBytes = 1 << 20

// SnapshotDir is the directory under the data root that holds
// worktree diff snapshots. The backend lock makes this process its only
// user, so boot removes whatever an earlier process left.
const SnapshotDir = "review-diffs"

// ErrTooManyReviewDiffs is returned once maxReviewDiffHandles diffs are open.
var ErrTooManyReviewDiffs = errors.New("review diff: too many open diffs")

// ErrReviewDiffNotFound answers a read or release of a handle this
// connection does not hold: never opened, already released, or released
// with the connection that opened it.
var ErrReviewDiffNotFound = errors.New("review diff: not open")

// ReviewDiffChunk is patch bytes [Offset, NextOffset) of an open review
// diff; EOF marks the end of the patch.
type ReviewDiffChunk struct {
	// Data is the chunk's text: what a JSON client receives for its bytes
	// (jstext).
	Data       string `json:"data"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"nextOffset"`
	EOF        bool   `json:"eof"`
	// Key is the key of the patch text [0, NextOffset). No key is zero,
	// so every chunk carries one; omitzero makes the generated binding
	// leave a chunk from an older backend without a key instead of
	// filling in a zero one.
	Key jstext.Key `json:"key,omitzero"`
}

// plainChunk answers a chunk as text.
func plainChunk(chunk gitdiff.Chunk) ReviewDiffChunk {
	return ReviewDiffChunk{Data: chunk.Data, Offset: chunk.Offset, NextOffset: chunk.NextOffset, EOF: chunk.EOF, Key: chunk.Key}
}

// EmptyOpened answers an open of a diff that has no patch.
func EmptyOpened() ReviewDiffOpened {
	return ReviewDiffOpened{Chunk: ReviewDiffChunk{EOF: true, Key: jstext.EmptyKey}}
}

// ReviewDiffOpened answers an Open*Diff call: the diff's first chunk, and
// the handle that reads the rest with ReadReviewDiff. ID is empty when the
// first chunk already reaches the end, in which case nothing is held.
type ReviewDiffOpened struct {
	ID    string          `json:"id"`
	Chunk ReviewDiffChunk `json:"chunk"`
	// PayloadIDs are the edit payloads an edits diff joins, in patch
	// order; GetPayloadPatchSpans returns each one's highlight spans.
	// Empty for every other diff.
	PayloadIDs []string `json:"payloadIds,omitempty"`
	// FilesHandle names what a git-backed open pinned for its file reads
	// (GetReviewDiffFileSizes, GetReviewDiffImage), held on the server for
	// the connection that opened it (records.go). Every git-backed open
	// answers one; empty for an edits diff.
	FilesHandle string `json:"filesHandle,omitempty"`
}

// Reader is an open review diff: a git diff or a thread's edit payloads.
// Read keeps gitdiff.Diff.Read's contract: offset is 0 or a NextOffset an
// earlier read returned, chunks end where gitdiff.ChunkCut puts them, each
// carries the key of the patch text up to its end, and re-reads that no
// longer match what was served fail with an error that says the diff
// changed since it was opened. Reads may run concurrently.
type Reader interface {
	Read(ctx context.Context, offset int64, maxBytes int) (gitdiff.Chunk, error)
	Close() error
}

// handles holds the review diffs clients have open. Each belongs to the
// connection that opened it and is closed when that connection ends;
// shutdown closes the rest and joins every close (CloseDiffs).
type handles struct {
	mu    sync.Mutex
	diffs map[string]*heldDiff
	// closed refuses new handles once shutdown has closed the held ones.
	closed bool
	// closing counts the closes in progress and the connection cleanups
	// that start them. A close enters under mu while its diff is still in
	// diffs, so none starts after shutdown has emptied the map. Never
	// stopped, so Go and Enter always admit.
	closing workgroup.Group
}

type heldDiff struct {
	diff Reader
	// tie binds the diff's close to the connection that opened it; every
	// removal of the diff unties it.
	tie transport.Tie
	// scope is the one the Open method required. Reading the handle
	// requires it again, so a session narrowed after the Open stops
	// reading.
	scope transport.Scope
}

func (h *handles) len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.diffs)
}

// Open opens the patch between the sides open resolves, returns its first
// chunk and a files handle at once, and keeps the diff open under an id
// conn owns when there is more to read. The handle's record is pinned in
// the background (startPin); the open never waits for it. scope is the
// calling Open method's //ao:scope.
func (s *Service) Open(ctx context.Context, conn *transport.ConnState, action string, scope transport.Scope, opts gitdiff.Options, open func(tempRoot string) (*gitdiff.Sides, error)) (ReviewDiffOpened, error) {
	tempRoot, err := s.SnapshotRoot()
	if err != nil {
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, err)
	}
	sides, err := open(tempRoot)
	if err != nil {
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, err)
	}
	// The pin holds the snapshot until it exits, whenever the diff closes.
	releasePin := sides.Hold()
	diff := sides.OpenDiff(opts)
	// The pin outlives this call, so it ends with the application, not the
	// request.
	pinCtx, cancelPin := context.WithTimeout(s.deps.Context(), s.pinWait())
	record, evicted, err := s.records.reserve(sides.Workspace(), conn, scope, cancelPin)
	if err != nil {
		cancelPin()
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, errors.Join(err, diff.Close(), releasePin()))
	}
	s.startPin(pinCtx, record, sides, releasePin)
	stopRecords(evicted...)
	opened, err := s.Hold(ctx, conn, action, scope, diff)
	if err != nil {
		stopRecords(s.records.remove(record.id))
		return ReviewDiffOpened{}, err
	}
	opened.FilesHandle = record.id
	return opened, nil
}

// Hold reads an open diff's first chunk and, when there is more, keeps the
// diff under a handle conn owns. The diff is closed otherwise.
func (s *Service) Hold(ctx context.Context, conn *transport.ConnState, action string, scope transport.Scope, diff Reader) (ReviewDiffOpened, error) {
	chunk, err := diff.Read(ctx, 0, FirstChunkBytes)
	if err != nil || chunk.EOF {
		closeErr := diff.Close()
		if err != nil {
			return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, errors.Join(err, closeErr))
		}
		logCloseError(closeErr)
		return ReviewDiffOpened{Chunk: plainChunk(chunk)}, nil
	}
	id, err := s.hold(conn, diff, scope)
	if err != nil {
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, err)
	}
	return ReviewDiffOpened{ID: id, Chunk: plainChunk(chunk)}, nil
}

// hold registers diff under a new handle conn owns, tied to conn's
// connection as it is published. On failure, a connection that is closing
// among them, the diff is closed before it returns and the close's error is
// joined to the refusal.
func (s *Service) hold(conn *transport.ConnState, diff Reader, scope transport.Scope) (string, error) {
	state := &s.diffs
	id := uuid.NewString()
	state.mu.Lock()
	if state.closed {
		state.mu.Unlock()
		return "", errors.Join(s.deps.ShutdownError, diff.Close())
	}
	if len(state.diffs) >= maxReviewDiffHandles {
		state.mu.Unlock()
		return "", errors.Join(ErrTooManyReviewDiffs, diff.Close())
	}
	// Closing removes the snapshot directory, which connection teardown
	// should not wait on.
	tie, err := conn.Bind(CleanupKey(id), func() {
		state.closing.Go(func() { logCloseError(s.drop(id)) })
	})
	if err != nil {
		state.mu.Unlock()
		return "", errors.Join(err, diff.Close())
	}
	if state.diffs == nil {
		state.diffs = make(map[string]*heldDiff)
	}
	state.diffs[id] = &heldDiff{diff: diff, tie: tie, scope: scope}
	state.mu.Unlock()
	return id, nil
}

// Read reads up to maxBytes of a diff the calling connection holds from
// offset, under the scope its Open required.
func (s *Service) Read(ctx context.Context, id string, offset int64, maxBytes int) (ReviewDiffChunk, error) {
	if s.deps.ShuttingDown() {
		return ReviewDiffChunk{}, s.deps.ShutdownError
	}
	open, err := s.owned(ctx, id)
	if err != nil {
		return ReviewDiffChunk{}, err
	}
	if err := s.deps.RequireScope(ctx, open.scope, "reading a review diff"); err != nil {
		return ReviewDiffChunk{}, err
	}
	chunk, err := open.diff.Read(ctx, offset, maxBytes)
	if errors.Is(err, gitdiff.ErrDiffClosed) {
		// Released while this read ran.
		return ReviewDiffChunk{}, ErrReviewDiffNotFound
	}
	if err != nil {
		return ReviewDiffChunk{}, fmt.Errorf("read review diff: %w", err)
	}
	return plainChunk(chunk), nil
}

// Release closes a diff the calling connection holds. Releasing a handle
// the connection no longer holds is a no-op.
func (s *Service) Release(ctx context.Context, id string) error {
	if _, err := s.owned(ctx, id); err != nil {
		return nil
	}
	if err := s.drop(id); err != nil {
		return fmt.Errorf("release review diff: %w", err)
	}
	return nil
}

func (s *Service) owned(ctx context.Context, id string) (*heldDiff, error) {
	state := &s.diffs
	state.mu.Lock()
	defer state.mu.Unlock()
	open, ok := state.diffs[id]
	if !ok || !open.tie.HeldBy(transport.ConnStateFromContext(ctx)) {
		return nil, ErrReviewDiffNotFound
	}
	return open, nil
}

// drop forgets and closes one diff and unties its connection.
func (s *Service) drop(id string) error {
	state := &s.diffs
	state.mu.Lock()
	open, ok := state.diffs[id]
	if !ok {
		state.mu.Unlock()
		return nil
	}
	delete(state.diffs, id)
	open.tie.Untie()
	leave, _ := state.closing.Enter()
	state.mu.Unlock()
	defer leave()
	return open.diff.Close()
}

// CloseDiffs closes every held review diff, waits for the closes their
// connections started, and refuses handles from then on: shutdown. It
// returns what the closes it ran reported; a connection's close logs its
// own.
func (s *Service) CloseDiffs() error {
	state := &s.diffs
	state.mu.Lock()
	state.closed = true
	held := state.diffs
	state.diffs = nil
	state.mu.Unlock()
	var errs []error
	for _, open := range held {
		open.tie.Untie()
		errs = append(errs, open.diff.Close())
	}
	state.closing.Wait()
	return errors.Join(errs...)
}

// CleanupKey is the connection cleanup key of diff handle id.
func CleanupKey(id string) string { return "review-diff:" + id }

// logCloseError records a failed snapshot removal that no caller is
// waiting on. Boot removes the directory the next time either way.
func logCloseError(err error) {
	if err != nil {
		log.Printf("review diff: close: %v", err)
	}
}
