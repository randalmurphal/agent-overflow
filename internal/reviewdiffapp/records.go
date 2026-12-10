package reviewdiffapp

import (
	"container/list"
	"context"
	"fmt"
	"sync"

	"github.com/google/uuid"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
)

// The record store keeps what each git-backed review diff open pinned, so
// its file reads name only a handle and a path: the workspace, the two
// sides, and for a working-tree side what the open's snapshot recorded for
// each changed path. A record is as strict as a diff id: it belongs to the
// connection that opened it, a read rechecks the scope the open required,
// and the owner's teardown removes it. The open reserves a record and
// returns its handle at once; pinning settles it in the background, and a
// file read waits for that.

// Bounds of the record store: at most maxReviewDiffRecords records,
// counted from reservation, and maxReviewDiffRecordBindings paths and
// maxReviewDiffRecordPathBytes of their names across all records; the
// least recently used records go first to keep a new one within them. A
// pin binding more than maxPinnedWorktreeBlobs paths, or more than the
// name budget on its own, fails with a sentence.
const (
	maxReviewDiffRecords         = 64
	maxPinnedWorktreeBlobs       = 5000
	maxReviewDiffRecordBindings  = 20000
	maxReviewDiffRecordPathBytes = 8 << 20
)

// The file reads' refusals the client acts on, each with its own code: a
// handle this caller does not hold (evicted, cleared, released with its
// connection, another connection's, or never made); a record whose pin
// failed, which reopening the same diff would not change; a working-tree
// file that is no longer what the diff read, which a reload of the diff
// shows; and a file the diff cannot answer for (not a path, not a file, or
// not one it changes), which neither a retry nor a reload changes. Any other
// failure is the read's own and may pass on a retry.
const (
	filesGoneCode       = "review_diff_files_gone"
	filesUnreadableCode = "review_diff_files_unreadable"
	filesChangedCode    = "review_diff_files_changed"
	fileRefusedCode     = "review_diff_file_refused"
)

var errFilesGone = errorsx.Public(filesGoneCode, "This diff's files are no longer held; reload the diff.", nil)

func filesUnreadable(why string) error {
	return errorsx.Public(filesUnreadableCode, "This diff's files cannot be read: "+why+".", nil)
}

// filesChanged is the refusal of a working-tree file that is no
// longer the blob the diff recorded (gitdiff.ErrChangedSinceRead, its cause).
func filesChanged(cause error) error {
	return errorsx.Public(filesChangedCode, "This file changed since the diff was read; reload the diff.", cause)
}

// fileRefused is the refusal of a file the diff cannot answer
// for; why is the reason, which names only the caller's own path.
func fileRefused(why string) error {
	return errorsx.Public(fileRefusedCode, why, nil)
}

type filesRecord struct {
	id        string
	workspace string
	// tie binds the record's removal to the connection that opened it;
	// stopping the record unties it.
	tie transport.Tie
	// scope is the one the Open method required; every read requires it
	// again.
	scope transport.Scope
	// cancel stops the pin; done closes when it has exited, after it
	// let go of the snapshot.
	cancel context.CancelFunc
	done   chan struct{}

	// Set by settle, under the store's lock, before done closes.
	pin gitdiff.Pin
	// blobs binds each path a working-tree side changes; nil for committed
	// sides.
	blobs     map[string]gitdiff.WorktreeBlob
	failure   string
	pathBytes int
	elem      *list.Element
}

type records struct {
	mu        sync.Mutex
	lru       *list.List // front is most recently used; values are *filesRecord
	byID      map[string]*filesRecord
	bindings  int
	pathBytes int
	// pins counts pin goroutines, which start from any request while
	// shutdown or the harness reset waits on them; shutdown joins them. It
	// is never closed (closed refuses the records), so Go always starts its
	// member.
	pins workgroup.Group
	// closed refuses new records, with closedErr, once shutdown has
	// removed them all (close).
	closed    bool
	closedErr error
}

// reserve makes a pending record for owner, tied to owner's connection as
// it is published, so the connection's end removes it however soon it
// comes; the caller starts its pin, which must close done. evicted are the
// records it pushed out, still to be stopped outside the lock. It refuses
// with closedErr once the records are closed, and with the tie's
// refusal when owner is closing; either way nothing is reserved.
func (r *records) reserve(workspace string, owner *transport.ConnState, scope transport.Scope, cancel context.CancelFunc) (record *filesRecord, evicted []*filesRecord, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, r.closedErr
	}
	id := uuid.NewString()
	tie, err := owner.Bind(filesCleanupKey(id), func() { stopRecords(r.remove(id)) })
	if err != nil {
		return nil, nil, err
	}
	record = &filesRecord{id: id, workspace: workspace, tie: tie, scope: scope, cancel: cancel, done: make(chan struct{})}
	if r.byID == nil {
		r.byID = map[string]*filesRecord{}
		r.lru = list.New()
	}
	for r.lru.Len() >= maxReviewDiffRecords {
		evicted = append(evicted, r.removeLocked(r.lru.Back().Value.(*filesRecord)))
	}
	record.elem = r.lru.PushFront(record)
	r.byID[record.id] = record
	return record, evicted, nil
}

// settle publishes a pin's outcome on its record, unless the record was
// removed meanwhile: then it publishes nothing. A record that needs path
// or name budget makes room by evicting the least recently used other
// records, as the count bound does; evicted are those records, still to
// be stopped outside the lock. Only a record past a per-record bound on
// its own fails.
func (r *records) settle(record *filesRecord, pin gitdiff.Pin, blobs []gitdiff.WorktreeBlob, truncated bool, failure string) (evicted []*filesRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byID[record.id] != record {
		return nil
	}
	pathBytes := 0
	for _, blob := range blobs {
		pathBytes += len(blob.Path)
	}
	switch {
	case failure != "":
	case truncated:
		failure = fmt.Sprintf("it changes more than %d files", maxPinnedWorktreeBlobs)
	case pathBytes > maxReviewDiffRecordPathBytes:
		failure = fmt.Sprintf("its file names exceed %d MiB", maxReviewDiffRecordPathBytes>>20)
	}
	if failure != "" {
		record.failure = failure
		return nil
	}
	for element := r.lru.Back(); element != nil &&
		(r.bindings+len(blobs) > maxReviewDiffRecordBindings || r.pathBytes+pathBytes > maxReviewDiffRecordPathBytes); {
		previous := element.Prev()
		if victim := element.Value.(*filesRecord); victim != record {
			evicted = append(evicted, r.removeLocked(victim))
		}
		element = previous
	}
	record.pin = pin
	if pin.New == "" {
		record.blobs = make(map[string]gitdiff.WorktreeBlob, len(blobs))
		for _, blob := range blobs {
			record.blobs[blob.Path] = blob
		}
		record.pathBytes = pathBytes
		r.bindings += len(blobs)
		r.pathBytes += pathBytes
	}
	return evicted
}

// get answers the record under id when owner holds it and it was opened
// in workspace; any other answer is the same refusal, so a caller learns
// nothing of another connection's handles.
func (r *records) get(id, workspace string, owner *transport.ConnState) (*filesRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.byID[id]
	if !ok || !record.tie.HeldBy(owner) || record.workspace != workspace {
		return nil, errFilesGone
	}
	r.lru.MoveToFront(record.elem)
	return record, nil
}

// holds reports whether record is still held.
func (r *records) holds(record *filesRecord) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byID[record.id] == record
}

// remove takes the record under id out, when held; the caller stops it.
func (r *records) remove(id string) *filesRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.byID[id]
	if !ok {
		return nil
	}
	return r.removeLocked(record)
}

// close is removeAll that refuses new records from then on.
func (r *records) close() []*filesRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.removeAllLocked()
}

// removeAll takes every record out; the caller stops them.
func (r *records) removeAll() []*filesRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.removeAllLocked()
}

func (r *records) removeAllLocked() []*filesRecord {
	var removed []*filesRecord
	for r.lru != nil && r.lru.Len() > 0 {
		removed = append(removed, r.removeLocked(r.lru.Back().Value.(*filesRecord)))
	}
	return removed
}

func (r *records) removeLocked(record *filesRecord) *filesRecord {
	r.lru.Remove(record.elem)
	delete(r.byID, record.id)
	r.bindings -= len(record.blobs)
	r.pathBytes -= record.pathBytes
	return record
}

// stopRecords cancels and joins the pins of removed records and
// unties their owners' connections, so nothing of theirs outlives the
// call. It is the one stop of a removed record, however it was removed.
func stopRecords(removed ...*filesRecord) {
	for _, record := range removed {
		if record == nil {
			continue
		}
		record.tie.Untie()
		record.cancel()
		<-record.done
	}
}

// filesCleanupKey is the connection cleanup key of files record id.
func filesCleanupKey(id string) string { return "review-diff-files:" + id }

func (r *records) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byID)
}
