package triage

import (
	"context"
	"log"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/keyedlock"
	"agent-overflow/internal/store"
)

// threadUpdatedChannel is unexported and confined to this file so every
// thread:updated frame is constructed under ThreadAnnouncer's per-thread lock.
const threadUpdatedChannel = eventchan.Typed[ThreadUpdateEvent](eventchan.ThreadUpdated)

// ThreadAnnouncer builds every thread:updated frame.
//
// Clients keep the last row they receive and apply a patch over it, so no
// frame may leave after a frame that describes a later state. A writer that
// emitted on its own could break that whatever lock it took: a row it read
// before another writer's commit, or a patch it sent while another frame
// carrying the row from before that patch was still on its way. Every frame
// therefore leaves through one per-thread lock, held from the read (for a
// row frame) or after the commit (for a patch or a deletion) until the emit.
// Frames then leave in the order their rows were read, a row frame read
// before a patch's commit leaves before that patch, and the last row frame
// for a thread is read after the last write that announced. The lock is a
// leaf: nothing else is taken while it is held, so a caller may hold any
// other lock.
//
// One announcer serves the whole process (the App's, shared with the
// Router), because two would order frames only among their own callers.
type ThreadAnnouncer struct {
	read   func(threadID string) (store.Thread, error)
	listed func(threadID string) (bool, error)
	locks  *keyedlock.Registry
}

// NewThreadAnnouncer returns an announcer that reads rows with read and
// whether the sidebar lists a thread with listed (store.Store.ThreadListed).
func NewThreadAnnouncer(read func(threadID string) (store.Thread, error), listed func(threadID string) (bool, error)) *ThreadAnnouncer {
	return &ThreadAnnouncer{read: read, listed: listed, locks: keyedlock.New()}
}

// Announce emits threadID's current row with action (ThreadActionFull,
// Listed or Unlisted). A read failure is logged: the write that prompted the
// frame already succeeded, and the client converges on its next list read.
func (an *ThreadAnnouncer) Announce(emit func(eventchan.Event), action, threadID string) {
	if threadID == "" {
		return
	}
	defer an.locks.Lock(threadID)()
	an.announceLocked(emit, action, threadID)
}

// AnnounceWithin is Announce for a caller whose wait for the lock ctx bounds:
// a ctx that ends first emits nothing, logged. Callers pass a context that
// ends only at shutdown, when no client is left to read the frame.
func (an *ThreadAnnouncer) AnnounceWithin(ctx context.Context, emit func(eventchan.Event), action, threadID string) {
	if threadID == "" {
		return
	}
	release, err := an.locks.LockCtx(ctx, threadID)
	if err != nil {
		log.Printf("announce thread %s: %v", threadID, err)
		return
	}
	defer release()
	an.announceLocked(emit, action, threadID)
}

// announceLocked is the body of Announce and AnnounceWithin; the caller
// holds threadID's lock.
func (an *ThreadAnnouncer) announceLocked(emit func(eventchan.Event), action, threadID string) {
	row, err := an.read(threadID)
	if err != nil {
		log.Printf("announce thread %s: %v", threadID, err)
		return
	}
	emit(threadUpdatedChannel.With(ThreadUpdateEvent{Action: action, Thread: &row}))
}

// AnnouncePlaced emits threadID's current row after a write that may have
// moved it into or out of the sidebar and reports no listing change of its
// own (a send's first item, the delete of a spawner that returned its owned
// threads to standalone), its action following the listing read under the
// lock: `listed` while the sidebar
// lists it (store.ThreadListed: unarchived, not owned and real), so a client
// that lacks the row inserts it, and `full` otherwise, so a client holding it
// converges in place and drops an owned row from its sidebar. A never-sent
// thread with nothing that makes it real is listed by the write that does.
// Never `unlisted`, which is an archive's frame and closes the panes that
// show the thread; a pane on a worker stays open.
func (an *ThreadAnnouncer) AnnouncePlaced(emit func(eventchan.Event), threadID string) {
	if threadID == "" {
		return
	}
	defer an.locks.Lock(threadID)()
	row, err := an.read(threadID)
	if err != nil {
		log.Printf("announce thread %s placement: %v", threadID, err)
		return
	}
	action := ThreadActionFull
	if an.placedListed(row) {
		action = ThreadActionListed
	}
	emit(threadUpdatedChannel.With(ThreadUpdateEvent{Action: action, Thread: &row}))
}

// placedListed reports whether the sidebar lists row. A failed listing read
// is logged and answered from the row: listed when unarchived and not owned.
// A row shown early is corrected by the next catalog read, a real one hidden
// is not, and an owned one is never listed.
func (an *ThreadAnnouncer) placedListed(row store.Thread) bool {
	listed, err := an.listed(row.ID)
	if err == nil {
		return listed
	}
	log.Printf("announce thread %s placement: read its listing: %v", row.ID, err)
	return !row.Archived && row.Placement != store.PlacementOwned
}

// AnnounceHandOff emits threadID's current row with HandOffTo naming
// successorID: an assistant moved from this thread to successorID, so a
// client moves the panes showing it there instead of closing them. The
// action follows the row read: `unlisted` while it is archived, as the
// handoff leaves it, and `full` once an unarchive landed after the handoff,
// so the frame never takes a listed row out of the sidebar. Announce after
// the successor's `listed` frame, so a client has the row it moves to.
func (an *ThreadAnnouncer) AnnounceHandOff(emit func(eventchan.Event), threadID, successorID string) {
	if threadID == "" {
		return
	}
	defer an.locks.Lock(threadID)()
	row, err := an.read(threadID)
	if err != nil {
		log.Printf("announce thread %s handoff: %v", threadID, err)
		return
	}
	action := ThreadActionFull
	if row.Archived {
		action = ThreadActionUnlisted
	}
	emit(threadUpdatedChannel.With(ThreadUpdateEvent{Action: action, Thread: &row, HandOffTo: successorID}))
}

// AnnouncePatch emits the named fields of a write the caller has committed,
// as a `patch` frame. Call it after the commit: a row frame read before the
// commit then leaves before the patch, and one read after it carries the
// patched fields already. The Title, Model and SessionRef it names carry
// the stored values, read under the lock, not the caller's: two writers of
// one field can announce in the opposite order to their commits, and the
// last frame must carry the last write. patch carries no row; its Action
// and ID are set here.
func (an *ThreadAnnouncer) AnnouncePatch(emit func(eventchan.Event), threadID string, patch ThreadUpdateEvent) {
	if threadID == "" {
		return
	}
	patch.Action = ThreadActionPatch
	patch.ID = threadID
	patch.Thread = nil
	defer an.locks.Lock(threadID)()
	if patch.Title != nil || patch.Model != nil || patch.SessionRef != nil {
		row, err := an.read(threadID)
		if err != nil {
			log.Printf("announce thread %s patch: %v", threadID, err)
			return
		}
		if patch.Title != nil {
			patch.Title = &row.Title
		}
		if patch.Model != nil {
			patch.Model = &row.Model
		}
		if patch.SessionRef != nil {
			patch.SessionRef = &row.SessionRef
		}
	}
	emit(threadUpdatedChannel.With(patch))
}

// AnnounceDeleted emits the id-only `deleted` frame for a row the caller has
// deleted. A row frame read before the delete leaves before it; one that
// reads after it finds no row and emits nothing.
func (an *ThreadAnnouncer) AnnounceDeleted(emit func(eventchan.Event), threadID string) {
	if threadID == "" {
		return
	}
	defer an.locks.Lock(threadID)()
	emit(threadUpdatedChannel.With(ThreadUpdateEvent{Action: ThreadActionDeleted, ID: threadID}))
}

// Hold takes threadID's announce lock and returns its release. Tests use it
// to keep an announcement waiting while a later write lands.
func (an *ThreadAnnouncer) Hold(threadID string) func() {
	return an.locks.Lock(threadID)
}

// Refs is how many holders and waiters threadID's announce lock has.
func (an *ThreadAnnouncer) Refs(threadID string) int {
	return an.locks.Refs(threadID)
}
