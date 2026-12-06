package app

import (
	"errors"
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// The group bindings are pure persistence plus an emit, and the emit is
// the whole reason a second connected client stays current. These tests
// pin the frames: one whole-row thread:updated "full" per touched thread,
// one thread-group:updated per group write, and nothing on a refusal.

func newAppForThreadGroups(t *testing.T) (*App, *emitRecorder) {
	t.Helper()
	app := newTestAppWithStore(t)
	rec := &emitRecorder{}
	app.setTestEmitHook(rec.capture)
	return app, rec
}

func emittedThreadRows(rec *emitRecorder) []store.Thread {
	out := make([]store.Thread, 0)
	for _, c := range rec.snapshot() {
		if c.Channel != eventchan.ThreadUpdated.String() {
			continue
		}
		evt, ok := c.Data.(triage.ThreadUpdateEvent)
		if !ok {
			continue
		}
		// A group move announces with AnnouncePlaced, `listed` for a row the
		// sidebar lists; a pin is `full`. Never `unlisted`, which closes panes.
		if (evt.Action != triage.ThreadActionFull && evt.Action != triage.ThreadActionListed) || evt.Thread == nil {
			panic("thread:updated from a group/pin binding must be a whole-row \"full\" or \"listed\" frame")
		}
		out = append(out, *evt.Thread)
	}
	return out
}

func emittedGroupFrames(rec *emitRecorder) []ThreadGroupUpdateEvent {
	out := make([]ThreadGroupUpdateEvent, 0)
	for _, c := range rec.snapshot() {
		if c.Channel != eventchan.ThreadGroupUpdated.String() {
			continue
		}
		if evt, ok := c.Data.(ThreadGroupUpdateEvent); ok {
			out = append(out, evt)
		}
	}
	return out
}

func TestPinBindingsEmitTheWholeRow(t *testing.T) {
	t.Parallel()
	app, rec := newAppForThreadGroups(t)
	if err := app.store.CreateThread(testThread("t-pin")); err != nil {
		t.Fatalf("create thread: %v", err)
	}

	pinned, err := app.PinThread("t-pin")
	if err != nil {
		t.Fatalf("PinThread: %v", err)
	}
	rows := emittedThreadRows(rec)
	if len(rows) != 1 || rows[0].ID != "t-pin" || rows[0].PinnedAt == nil {
		t.Fatalf("PinThread frames = %+v, want one pinned row", rows)
	}
	if pinned.PinnedAt == nil || *pinned.PinnedAt != *rows[0].PinnedAt {
		t.Errorf("returned row %+v disagrees with the emitted row %+v", pinned, rows[0])
	}

	rec.reset()
	if _, err := app.SetThreadPinGroup("t-pin", store.PinGroupBack); err != nil {
		t.Fatalf("SetThreadPinGroup: %v", err)
	}
	rows = emittedThreadRows(rec)
	if len(rows) != 1 || rows[0].PinGroup == nil || *rows[0].PinGroup != store.PinGroupBack {
		t.Fatalf("SetThreadPinGroup frames = %+v, want one back-burner row", rows)
	}

	rec.reset()
	if _, err := app.UnpinThread("t-pin"); err != nil {
		t.Fatalf("UnpinThread: %v", err)
	}
	rows = emittedThreadRows(rec)
	if len(rows) != 1 || rows[0].PinnedAt != nil || rows[0].PinGroup != nil {
		t.Fatalf("UnpinThread frames = %+v, want one unpinned row", rows)
	}
}

func TestSetThreadGroupEmitsEveryTouchedRowAndDeleteEmitsTheGroup(t *testing.T) {
	t.Parallel()
	app, rec := newAppForThreadGroups(t)
	if err := app.store.CreateThread(testThread("t-root")); err != nil {
		t.Fatalf("create root: %v", err)
	}
	if err := app.store.CreateThread(testThread("t-other")); err != nil {
		t.Fatalf("create other: %v", err)
	}

	group, err := app.CreateThreadGroup(defaultTestProjectID, "Port work")
	if err != nil {
		t.Fatalf("CreateThreadGroup: %v", err)
	}
	frames := emittedGroupFrames(rec)
	if len(frames) != 1 || frames[0].Action != "create" || frames[0].Group.ID != group.ID {
		t.Fatalf("create frames = %+v, want one create for %s", frames, group.ID)
	}

	rec.reset()
	moved, err := app.SetThreadGroup([]string{"t-root", "t-other"}, group.ID)
	if err != nil {
		t.Fatalf("SetThreadGroup: %v", err)
	}
	rows := emittedThreadRows(rec)
	if len(rows) != 2 || len(moved) != 2 {
		t.Fatalf("SetThreadGroup emitted %d rows and returned %d, want both named threads on both", len(rows), len(moved))
	}
	for _, row := range rows {
		if row.GroupID != group.ID {
			t.Errorf("emitted row %s groupId = %q, want %q", row.ID, row.GroupID, group.ID)
		}
	}

	// A refused move emits nothing: the second client's state was right.
	rec.reset()
	if _, err := app.SetThreadGroup([]string{"t-other"}, "no-such-group"); !errors.Is(err, store.ErrThreadGroupGone) {
		t.Fatalf("moving into a missing group: error = %v, want ErrThreadGroupGone", err)
	}
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("a refused move emitted %+v", got)
	}
	// A grouped row pins like any other.
	pinned, err := app.PinThread("t-root")
	if err != nil {
		t.Fatalf("pinning a grouped row: %v", err)
	}
	if pinned.PinnedAt == nil || pinned.GroupID != group.ID {
		t.Fatalf("pinned grouped row = %+v, want pinned inside the group", pinned)
	}
	if rows := emittedThreadRows(rec); len(rows) != 1 || rows[0].PinnedAt == nil {
		t.Fatalf("pin on a grouped row emitted %+v, want the pinned row", rows)
	}

	// Delete announces every former member, ungrouped and unpinned, before
	// the group frame, which carries the row as it was so it still names
	// the group.
	rec.reset()
	if err := app.DeleteThreadGroup(group.ID); err != nil {
		t.Fatalf("DeleteThreadGroup: %v", err)
	}
	frames = emittedGroupFrames(rec)
	if len(frames) != 1 || frames[0].Action != "delete" || frames[0].Group.Name != "Port work" {
		t.Fatalf("delete frames = %+v, want one delete carrying the row", frames)
	}
	rows = emittedThreadRows(rec)
	if len(rows) != 2 {
		t.Fatalf("delete emitted thread rows %+v, want both members", rows)
	}
	for _, row := range rows {
		if row.GroupID != "" || row.PinnedAt != nil || row.PinGroup != nil {
			t.Errorf("emitted member %s = %+v, want ungrouped and unpinned", row.ID, row)
		}
	}
	if calls := rec.snapshot(); calls[len(calls)-1].Channel != eventchan.ThreadGroupUpdated.String() {
		t.Errorf("the group frame is not last: %+v", calls)
	}
	after, err := app.store.GetThread("t-other")
	if err != nil {
		t.Fatalf("get member: %v", err)
	}
	if after.GroupID != "" {
		t.Errorf("member still grouped as %q after the group was deleted", after.GroupID)
	}
}
