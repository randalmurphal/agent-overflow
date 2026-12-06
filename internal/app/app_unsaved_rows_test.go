package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/triage"
)

// A thread error or notice AO cannot save still reaches the user: live on
// thread:unsaved_rows and in GetThreadLiveState, never in history.

func newUnsavedRowApp(t *testing.T, threadID string) (*App, string, *emitRecorder) {
	t.Helper()
	app, dbPath := newTestAppWithStorePath(t)
	rec := &emitRecorder{}
	app.setTestEmitHook(rec.capture)
	app.ensureTriageRouter()
	if err := app.store.CreateThread(testThread(threadID)); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	return app, dbPath, rec
}

func failErrorRowWrites(t *testing.T, dbPath string) {
	t.Helper()
	execOnFile(t, dbPath, `CREATE TRIGGER fail_error_row BEFORE INSERT ON items WHEN NEW.kind = 'error' BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
}

func unsavedRowFrames(rec *emitRecorder) []UnsavedThreadRowsEvent {
	var frames []UnsavedThreadRowsEvent
	for _, call := range rec.snapshot() {
		if call.Channel != eventchan.ThreadUnsavedRows.String() {
			continue
		}
		if evt, ok := call.Data.(UnsavedThreadRowsEvent); ok {
			frames = append(frames, evt)
		}
	}
	return frames
}

// liveUnsavedRows reads the thread's list the way a client that opens the
// thread does, nil when it is empty.
func liveUnsavedRows(t *testing.T, app *App, threadID string) *UnsavedThreadRowsEvent {
	t.Helper()
	got, err := app.GetThreadUnsavedRows(threadID)
	if err != nil {
		t.Fatalf("GetThreadUnsavedRows: %v", err)
	}
	if got.ThreadID != threadID || got.Rows == nil {
		t.Fatalf("GetThreadUnsavedRows = %+v, want the thread's list, never a nil one", got)
	}
	if len(got.Rows) == 0 && got.Omitted == 0 {
		return nil
	}
	return &got
}

func TestUnsavedThreadErrorIsDeliveredLive(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-unsaved")
	failErrorRowWrites(t, dbPath)

	app.emitErrorToThread("thread-unsaved", "session could not be resumed automatically: boom")

	frames := unsavedRowFrames(rec)
	if len(frames) != 1 {
		t.Fatalf("thread:unsaved_rows frames = %+v, want one", frames)
	}
	frame := frames[0]
	if frame.ThreadID != "thread-unsaved" || len(frame.Rows) != 1 {
		t.Fatalf("frame = %+v, want one error on thread-unsaved", frame)
	}
	got := frame.Rows[0]
	if got.Message != "session could not be resumed automatically: boom" {
		t.Fatalf("message = %q", got.Message)
	}
	if !strings.Contains(got.SaveError, "database or disk is full") {
		t.Fatalf("saveError = %q, want the write failure", got.SaveError)
	}
	if got.Severity != "error" {
		t.Fatalf("severity = %q, want error", got.Severity)
	}
	if got.ID == "" || got.OccurredAt == 0 {
		t.Fatalf("error = %+v, want an id and a time", got)
	}
	if rows := threadErrorRows(t, app.store, "thread-unsaved", ""); len(rows) != 0 {
		t.Fatalf("error rows = %q, want none: an unsaved error is not history", rows)
	}
	live := liveUnsavedRows(t, app, "thread-unsaved")
	if live == nil || len(live.Rows) != 1 || live.Rows[0] != got {
		t.Fatalf("live state unsaved errors = %+v, want the delivered error", live)
	}
}

// The provider's own wire errors take the same path: the event worker's
// triage.Handle reaches the observer the router was built with.
func TestUnsavedWireErrorIsDeliveredLive(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-wire")
	failErrorRowWrites(t, dbPath)

	app.emitWireErrorToThread("thread-wire", "discussion sync failed: boom")

	frames := unsavedRowFrames(rec)
	if len(frames) != 1 || frames[0].Rows[0].Message != "discussion sync failed: boom" {
		t.Fatalf("thread:unsaved_rows frames = %+v, want the wire error", frames)
	}
}

func TestSavedThreadErrorDeliversNoUnsavedRow(t *testing.T) {
	t.Parallel()
	app, _, rec := newUnsavedRowApp(t, "thread-saved")

	app.emitErrorToThread("thread-saved", "reconnect failed")

	if frames := unsavedRowFrames(rec); len(frames) != 0 {
		t.Fatalf("thread:unsaved_rows frames = %+v, want none for a saved error", frames)
	}
	if rows := threadErrorRows(t, app.store, "thread-saved", "reconnect failed"); len(rows) != 1 {
		t.Fatalf("error rows = %q, want the saved row", rows)
	}
	if live := liveUnsavedRows(t, app, "thread-saved"); live != nil {
		t.Fatalf("live state unsaved errors = %+v, want none", live)
	}
}

func TestUnsavedThreadRowsStayBounded(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-bounded")
	failErrorRowWrites(t, dbPath)

	total := maxUnsavedThreadRows + 3
	for i := range total {
		app.emitErrorToThread("thread-bounded", fmt.Sprintf("failure %d", i))
	}

	frames := unsavedRowFrames(rec)
	if len(frames) != total {
		t.Fatalf("frames = %d, want one per failure (%d)", len(frames), total)
	}
	last := frames[len(frames)-1]
	if len(last.Rows) != maxUnsavedThreadRows || last.Omitted != 3 {
		t.Fatalf("last frame errors = %d omitted = %d, want %d and 3", len(last.Rows), last.Omitted, maxUnsavedThreadRows)
	}
	if last.Rows[0].Message != "failure 3" || last.Rows[len(last.Rows)-1].Message != fmt.Sprintf("failure %d", total-1) {
		t.Fatalf("kept errors = %+v, want the newest %d in order", last.Rows, maxUnsavedThreadRows)
	}
	live := liveUnsavedRows(t, app, "thread-bounded")
	if live == nil || len(live.Rows) != maxUnsavedThreadRows || live.Omitted != 3 {
		t.Fatalf("live state = %+v, want the same bounded list", live)
	}
}

// A dismiss removes only the rows the client displayed: one that arrived
// after the click is not named, so it stays for every client.
func TestDismissRemovesOnlyTheNamedRows(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-dismiss")
	failErrorRowWrites(t, dbPath)
	app.emitErrorToThread("thread-dismiss", "shown")
	shown := liveUnsavedRows(t, app, "thread-dismiss").Rows[0].ID
	app.emitErrorToThread("thread-dismiss", "arrived after the click")
	rec.reset()

	if err := app.DismissUnsavedThreadRows("thread-dismiss", []string{shown}); err != nil {
		t.Fatalf("DismissUnsavedThreadRows: %v", err)
	}

	frames := unsavedRowFrames(rec)
	if len(frames) != 1 || len(frames[0].Rows) != 1 || frames[0].Rows[0].Message != "arrived after the click" {
		t.Fatalf("dismiss frames = %+v, want the newer row left for every client", frames)
	}
	live := liveUnsavedRows(t, app, "thread-dismiss")
	if live == nil || len(live.Rows) != 1 || live.Rows[0].Message != "arrived after the click" {
		t.Fatalf("after dismiss = %+v, want the newer row", live)
	}

	// The last row named empties the list; a dismiss naming nothing kept
	// pushes nothing.
	rec.reset()
	if err := app.DismissUnsavedThreadRows("thread-dismiss", []string{live.Rows[0].ID}); err != nil {
		t.Fatalf("second DismissUnsavedThreadRows: %v", err)
	}
	frames = unsavedRowFrames(rec)
	if len(frames) != 1 || frames[0].Rows == nil || len(frames[0].Rows) != 0 {
		t.Fatalf("frames = %+v, want one empty list", frames)
	}
	if live := liveUnsavedRows(t, app, "thread-dismiss"); live != nil {
		t.Fatalf("after the last dismiss = %+v, want none", live)
	}
	rec.reset()
	if err := app.DismissUnsavedThreadRows("thread-dismiss", []string{shown}); err != nil {
		t.Fatalf("stale DismissUnsavedThreadRows: %v", err)
	}
	if frames := unsavedRowFrames(rec); len(frames) != 0 {
		t.Fatalf("a dismiss of rows no longer kept emitted %+v", frames)
	}
}

// A dismiss clears the omitted count with the rows it names.
func TestDismissClearsTheOmittedCount(t *testing.T) {
	t.Parallel()
	app, dbPath, _ := newUnsavedRowApp(t, "thread-omitted")
	failErrorRowWrites(t, dbPath)
	for i := range maxUnsavedThreadRows + 2 {
		app.emitErrorToThread("thread-omitted", fmt.Sprintf("failure %d", i))
	}
	live := liveUnsavedRows(t, app, "thread-omitted")
	ids := []string{live.Rows[0].ID}

	if err := app.DismissUnsavedThreadRows("thread-omitted", ids); err != nil {
		t.Fatalf("DismissUnsavedThreadRows: %v", err)
	}

	after := liveUnsavedRows(t, app, "thread-omitted")
	if after == nil || after.Omitted != 0 || len(after.Rows) != maxUnsavedThreadRows-1 {
		t.Fatalf("after = %+v, want the other rows and no omitted count", after)
	}
}

// Unsaved rows are not a session claim, so the session banner dismiss does
// not take their kind.
func TestSessionBannerDismissDoesNotTakeUnsavedRows(t *testing.T) {
	t.Parallel()
	app := &App{}
	if err := app.DismissSessionBanner("thread-1", "unsaved_rows"); err == nil {
		t.Fatal("DismissSessionBanner accepted unsaved_rows")
	}
}

// A row refused once and saved by a later write leaves the list, so a
// notice that is in history no longer reads as not saved.
func TestARowThatLaterSavesLeavesTheList(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-saved-later")
	execOnFile(t, dbPath, `CREATE TRIGGER refuse_notice BEFORE INSERT ON items WHEN NEW.kind = 'notification' BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	exitMeta, _ := json.Marshal(provider.ProcessExitInfo{ExitCode: 1})
	death := provider.ProviderEvent{Kind: provider.EventSessionStatus, ThreadID: "thread-saved-later", Content: "error", Meta: exitMeta, Timestamp: time.Now()}
	if err := app.triageRouter().Handle(death); err != nil {
		t.Fatalf("session death: %v", err)
	}
	if live := liveUnsavedRows(t, app, "thread-saved-later"); live == nil || len(live.Rows) != 1 {
		t.Fatalf("setup: unsaved = %+v, want the death notice", live)
	}
	execOnFile(t, dbPath, `DROP TRIGGER refuse_notice`)
	rec.reset()

	if err := app.triageRouter().Handle(death); err != nil {
		t.Fatalf("replayed session death: %v", err)
	}

	if live := liveUnsavedRows(t, app, "thread-saved-later"); live != nil {
		t.Fatalf("unsaved after the row saved = %+v, want none", live)
	}
	frames := unsavedRowFrames(rec)
	if len(frames) != 1 || len(frames[0].Rows) != 0 {
		t.Fatalf("frames = %+v, want the emptied list pushed", frames)
	}
}

func TestDeletingAThreadForgetsItsUnsavedRows(t *testing.T) {
	t.Parallel()
	app, dbPath, _ := newUnsavedRowApp(t, "thread-deleted")
	failErrorRowWrites(t, dbPath)
	app.emitErrorToThread("thread-deleted", "reconnect failed")
	if live := liveUnsavedRows(t, app, "thread-deleted"); live == nil {
		t.Fatal("setup: no unsaved error retained")
	}

	if err := app.deleteThread("thread-deleted"); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}

	if retained := app.unsavedRows.snapshot("thread-deleted"); retained != nil {
		t.Fatalf("retained after delete = %+v, want none", retained)
	}
}

// A turn whose end the store refuses shows one error entry, saying what the
// open row means, however often its end fails: a second failure of the
// same turn replaces the entry.
func TestAnUnsavedTurnEndIsOneEntry(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-turn-end")
	execOnFile(t, dbPath, `CREATE TRIGGER fail_turn_end BEFORE UPDATE OF completed_at ON turns WHEN NEW.completed_at IS NOT NULL BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	start := provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "thread-turn-end", TurnIndex: 1}
	complete := provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "thread-turn-end", TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}}

	// The provider re-initialises the same turn and completes it again, so
	// the same turn's end is written, and refused, twice.
	for range 2 {
		start.Timestamp, complete.Timestamp = time.Now(), time.Now()
		if err := app.triageRouter().Handle(start); err != nil {
			t.Fatalf("turn start: %v", err)
		}
		if err := app.triageRouter().Handle(complete); err != nil {
			t.Fatalf("turn complete: %v", err)
		}
	}

	if frames := unsavedRowFrames(rec); len(frames) != 2 {
		t.Fatalf("thread:unsaved_rows frames = %d, want one per failure", len(frames))
	}
	live := liveUnsavedRows(t, app, "thread-turn-end")
	if live == nil || len(live.Rows) != 1 {
		t.Fatalf("live unsaved rows = %+v, want one entry for the turn", live)
	}
	got := live.Rows[0]
	if got.Severity != "error" || got.Message != triage.UnsavedTurnEndSummary || !strings.Contains(got.SaveError, "database or disk is full") {
		t.Fatalf("entry = %+v, want the unsaved turn end as an error with its reason", got)
	}
}

// handleTurn starts and completes turn turnIndex of threadID.
func handleTurn(t *testing.T, app *App, threadID string, turnIndex int) {
	t.Helper()
	for _, evt := range []provider.ProviderEvent{
		{Kind: provider.EventTurnStart, ThreadID: threadID, TurnIndex: turnIndex},
		{Kind: provider.EventTurnComplete, ThreadID: threadID, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}},
	} {
		evt.Timestamp = time.Now()
		if err := app.triageRouter().Handle(evt); err != nil {
			t.Fatalf("%s: %v", evt.Kind, err)
		}
	}
}

// A turn whose end saves after an earlier end of it failed leaves the
// list: the provider re-initialises the turn and completes it once the
// fault cleared.
func TestASavedTurnEndLeavesTheList(t *testing.T) {
	t.Parallel()
	app, dbPath, _ := newUnsavedRowApp(t, "thread-turn-end")
	execOnFile(t, dbPath, `CREATE TRIGGER fail_turn_end BEFORE UPDATE OF completed_at ON turns WHEN NEW.completed_at IS NOT NULL BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	handleTurn(t, app, "thread-turn-end", 1)
	if live := liveUnsavedRows(t, app, "thread-turn-end"); live == nil || len(live.Rows) != 1 {
		t.Fatalf("live unsaved rows = %+v, want the unsaved turn end", live)
	}
	execOnFile(t, dbPath, `DROP TRIGGER fail_turn_end`)

	handleTurn(t, app, "thread-turn-end", 1)

	if live := liveUnsavedRows(t, app, "thread-turn-end"); live != nil && len(live.Rows) != 0 {
		t.Fatalf("live unsaved rows = %+v, want the saved turn end gone", live)
	}
}

// Two turns whose ends fail are two entries.
func TestTwoUnsavedTurnEndsAreTwoEntries(t *testing.T) {
	t.Parallel()
	app, dbPath, _ := newUnsavedRowApp(t, "thread-turn-ends")
	execOnFile(t, dbPath, `CREATE TRIGGER fail_turn_end BEFORE UPDATE OF completed_at ON turns WHEN NEW.completed_at IS NOT NULL BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)

	handleTurn(t, app, "thread-turn-ends", 1)
	handleTurn(t, app, "thread-turn-ends", 2)

	if live := liveUnsavedRows(t, app, "thread-turn-ends"); live == nil || len(live.Rows) != 2 {
		t.Fatalf("live unsaved rows = %+v, want one entry for each turn", live)
	}
}

func failNoticeRowWrites(t *testing.T, dbPath string) {
	t.Helper()
	execOnFile(t, dbPath, `CREATE TRIGGER fail_notice_row BEFORE INSERT ON items WHEN NEW.kind = 'notification' BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
}

// A saved row whose id was never refused leaves the kept rows alone and
// pushes nothing.
func TestASavedRowNeverRefusedPushesNothing(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-other-saved")
	failErrorRowWrites(t, dbPath)
	app.emitErrorToThread("thread-other-saved", "refused")
	rec.reset()

	if err := app.emitNoticeToThread("thread-other-saved", noticeKindWorktreeCleanup, "Removed worktree feature."); err != nil {
		t.Fatalf("emitNoticeToThread: %v", err)
	}

	if frames := unsavedRowFrames(rec); len(frames) != 0 {
		t.Fatalf("frames = %+v, want none for a row that was never refused", frames)
	}
	if live := liveUnsavedRows(t, app, "thread-other-saved"); live == nil || len(live.Rows) != 1 {
		t.Fatalf("unsaved = %+v, want the refused error kept", live)
	}
}

// The app's notices reach the same list as warnings, from every caller,
// because the refusal is handled where the row is written.
func TestUnsavedAppNoticesAreDeliveredLiveAsWarnings(t *testing.T) {
	t.Parallel()
	app, dbPath, rec := newUnsavedRowApp(t, "thread-notice")
	failNoticeRowWrites(t, dbPath)

	if err := app.emitNoticeToThread("thread-notice", noticeKindWorktreeCleanup, "Removed worktree feature."); err == nil {
		t.Fatal("emitNoticeToThread returned nil for a refused notice")
	}
	app.noticeClaudeTUIDiscardedMessage("thread-notice")
	app.postMergedPRKept([]string{"thread-notice"}, "PR !7", "feature", "2 uncommitted files")

	frames := unsavedRowFrames(rec)
	if len(frames) != 3 {
		t.Fatalf("thread:unsaved_rows frames = %d, want one per notice", len(frames))
	}
	rows := frames[len(frames)-1].Rows
	want := []string{"Removed worktree feature.", claudeTUIDiscardedMessageNotice, "PR !7 merged. Kept worktree feature: 2 uncommitted files."}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v, want %d notices", rows, len(want))
	}
	for i, row := range rows {
		if row.Message != want[i] || row.Severity != "warning" || !strings.Contains(row.SaveError, "database or disk is full") {
			t.Fatalf("row %d = %+v, want %q as a warning with the write failure", i, row, want[i])
		}
	}
}

// One list holds both: an error and a notice keep their own severities.
func TestUnsavedErrorsAndNoticesShareOneList(t *testing.T) {
	t.Parallel()
	app, dbPath, _ := newUnsavedRowApp(t, "thread-mixed")
	failErrorRowWrites(t, dbPath)
	failNoticeRowWrites(t, dbPath)

	app.emitErrorToThread("thread-mixed", "reconnect failed")
	_ = app.emitNoticeToThread("thread-mixed", noticeKindWarning, "Auto is back on.")

	live := liveUnsavedRows(t, app, "thread-mixed")
	if live == nil || len(live.Rows) != 2 || live.Rows[0].Severity != "error" || live.Rows[1].Severity != "warning" {
		t.Fatalf("live = %+v, want the error then the notice", live)
	}
}

// A refused retry of the same row (a replayed session death) replaces its
// entry instead of filling the list, under the id the client already has.
func TestARetriedUnsavedRowReplacesItsEntry(t *testing.T) {
	t.Parallel()
	app := &App{}
	row := triage.UnsavedRow{ThreadID: "thread-retry", ItemID: "session_died:3", Severity: triage.UnsavedSeverityWarning, Summary: "Provider session exited with code 1"}

	app.deliverUnsavedThreadRow(row, errors.New("full"))
	first := app.unsavedRows.snapshot("thread-retry").Rows[0].ID
	app.deliverUnsavedThreadRow(triage.UnsavedRow{ThreadID: "thread-retry", ItemID: "error:3:0", Severity: triage.UnsavedSeverityError, Summary: "boom"}, errors.New("full"))
	app.deliverUnsavedThreadRow(row, errors.New("still full"))

	retained := app.unsavedRows.snapshot("thread-retry")
	if retained == nil || len(retained.Rows) != 2 || retained.Rows[0].Message != "boom" ||
		retained.Rows[1].ID != first || retained.Rows[1].SaveError != "still full" {
		t.Fatalf("retained = %+v, want the error then the one death entry %q with the latest failure", retained, first)
	}
}

// Row ids repeat: a turn's id counters restart with the session, so a
// different row can arrive under the id of one kept here. It neither
// withdraws that entry when it saves nor replaces it when it is refused,
// and a dismiss sent for the first does not take the second.
func TestADifferentRowUnderAReusedIDLeavesTheEntryAlone(t *testing.T) {
	t.Parallel()
	app := &App{}
	const thread = "thread-reused"
	first := triage.UnsavedRow{ThreadID: thread, ItemID: "notification:3:0", Severity: triage.UnsavedSeverityWarning, Summary: "first notice"}
	second := triage.UnsavedRow{ThreadID: thread, ItemID: "notification:3:0", Severity: triage.UnsavedSeverityWarning, Summary: "second notice"}
	messages := func() []string {
		retained := app.unsavedRows.snapshot(thread)
		if retained == nil {
			return nil
		}
		out := make([]string, 0, len(retained.Rows))
		for _, row := range retained.Rows {
			out = append(out, row.Message)
		}
		return out
	}

	app.deliverUnsavedThreadRow(first, errors.New("full"))
	shown := app.unsavedRows.snapshot(thread).Rows[0].ID
	app.withdrawSavedThreadRow(second)
	if got := messages(); !slices.Equal(got, []string{"first notice"}) {
		t.Fatalf("after a different row saved under the id = %v, want the first notice kept", got)
	}

	app.deliverUnsavedThreadRow(second, errors.New("full"))
	if got := messages(); !slices.Equal(got, []string{"first notice", "second notice"}) {
		t.Fatalf("after a different row was refused under the id = %v, want both", got)
	}
	if err := app.DismissUnsavedThreadRows(thread, []string{shown}); err != nil {
		t.Fatalf("DismissUnsavedThreadRows: %v", err)
	}
	if got := messages(); !slices.Equal(got, []string{"second notice"}) {
		t.Fatalf("after dismissing the first = %v, want the second kept", got)
	}

	app.withdrawSavedThreadRow(second)
	if got := messages(); got != nil {
		t.Fatalf("after the second saved = %v, want none", got)
	}
}

// Before the router is wired there is no store write to try; the error
// is still kept for the client that opens the thread.
func TestErrorBeforeTriageIsWiredIsKeptLive(t *testing.T) {
	t.Parallel()
	app := &App{}

	app.emitErrorToThread("thread-early", "fell back")
	if err := app.emitNoticeToThread("thread-early", noticeKindWarning, "noted"); err == nil {
		t.Fatal("emitNoticeToThread returned nil without a router")
	}

	retained := app.unsavedRows.snapshot("thread-early")
	if retained == nil || len(retained.Rows) != 2 ||
		retained.Rows[0].Message != "fell back" || retained.Rows[0].Severity != "error" ||
		retained.Rows[1].Message != "noted" || retained.Rows[1].Severity != "warning" ||
		!strings.Contains(retained.Rows[0].SaveError, "not wired") {
		t.Fatalf("retained = %+v, want the error and the notice with the reason they were not saved", retained)
	}
}
