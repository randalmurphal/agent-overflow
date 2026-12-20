package app

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/attachment"
	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/gitapp"
	"agent-overflow/internal/remotejobs"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"

	"github.com/google/uuid"
)

// A job an assistant's thread A launched on a paired computer, after two
// handoffs (A to B to C): C reads and cancels it and the cancel reaches the
// destination, A and B are refused, and the completion lands on C once.
func TestAJobOverAPairedDestinationFollowsTwoHandOffs(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	backend := newPairedBackend(t)
	source := identityApp(t)
	manager, err := newTestBackends(t, t.TempDir(), "workhorse", "linux")
	if err != nil {
		t.Fatal(err)
	}
	source.backends = manager
	invite, _ := backend.mintLink(t, "full")
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	attached, err := manager.Add(ctx, invite.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.app.ConfirmDevicePairing(context.Background(), invite.LinkID); err != nil {
		t.Fatal(err)
	}
	if err := manager.Await(ctx, attached.ID, attached.SessionID); err != nil {
		t.Fatal(err)
	}
	project, err := backend.app.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "GPU repo", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var canceled atomic.Bool
	backend.app.remoteJobs, err = remotejobs.New(context.Background(), backend.app.store, func(ctx context.Context, cwd string, argv []string, out io.Writer) (remotejobs.Outcome, error) {
		close(started)
		<-ctx.Done()
		canceled.Store(true)
		return remotejobs.Outcome{ExitCode: -1}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(backend.app.remoteJobs.Close)

	source.setStartSessionFn(func(string) error { return nil })
	a := remoteWatchThread(t, source, "claude")
	a.Model = "claude-opus-4-7"
	if err := source.store.UpdateThread(a); err != nil {
		t.Fatal(err)
	}
	testAssistant(t, source, a.ID)
	if err := source.SetAgentComputerEnabled(context.Background(), attached.ID, true); err != nil {
		t.Fatal(err)
	}
	scope := func(thread string) context.Context {
		return transport.WithCallerScope(ctx, transport.CallerScope{Kind: transport.ScopeKindInteractive, ThreadID: thread, ProjectID: a.ProjectID})
	}
	input := AgentRemoteRequest{ComputerID: attached.ID, Workspace: gitapp.WorkspaceRef{ProjectID: project.ID}, Request: remotejobs.Request{ID: uuid.NewString(), Argv: []string{"train", "--gpu"}, TimeoutSeconds: 120}}
	job, err := source.AgentRemoteStart(scope(a.ID), input)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	b, err := source.handOffNowForTest(ctx, a.ID)
	if err != nil {
		t.Fatalf("first handoff: %v", err)
	}
	c, err := source.handOffNowForTest(ctx, b.ID)
	if err != nil {
		t.Fatalf("second handoff: %v", err)
	}
	source.waitAgentNoticeWork()
	w, err := source.store.GetRemoteWatch(attached.ID, job.ID)
	if err != nil || w.ThreadID != c.ID || w.LaunchedIn != a.ID {
		t.Fatalf("watch = thread %s launched %s %v; want %s / %s", w.ThreadID, w.LaunchedIn, err, c.ID, a.ID)
	}
	for name, id := range map[string]string{"A (launcher)": a.ID, "B (past)": b.ID} {
		if _, err := source.AgentRemoteStatus(scope(id), attached.ID, job.ID); err == nil {
			t.Errorf("%s read the moved job's status", name)
		}
		if _, err := source.AgentRemoteCancel(scope(id), attached.ID, job.ID); err == nil {
			t.Errorf("%s canceled the moved job", name)
		}
	}
	if canceled.Load() {
		t.Fatal("a refused cancel reached the destination")
	}
	if got, err := source.AgentRemoteStatus(scope(c.ID), attached.ID, job.ID); err != nil || got.State != "running" {
		t.Fatalf("C's status = %+v %v", got, err)
	}
	got, err := source.AgentRemoteCancel(scope(c.ID), attached.ID, job.ID)
	if err != nil {
		t.Fatalf("C's cancel = %v", err)
	}
	waitfor.Until(t, "C's cancel (receipt "+got.State+") to reach the destination", canceled.Load)
	// The watcher delivers the finished job to C once, never to A or B.
	waitfor.Until(t, "the canceled job to leave running", func() bool {
		cur, _ := source.store.GetRemoteWatch(attached.ID, job.ID)
		if cur.Receipt.State != "" && cur.Receipt.State != "running" {
			return true
		}
		s, err := source.AgentRemoteStatus(scope(c.ID), attached.ID, job.ID)
		return err == nil && s.State != "running"
	})
	for range 2 {
		cur, _ := source.store.GetRemoteWatch(attached.ID, job.ID)
		source.checkRemoteWatch(cur)
		source.waitAgentNoticeWork()
	}
	final, _ := source.store.GetRemoteWatch(attached.ID, job.ID)
	count := func(id string) int {
		n := 0
		for _, row := range durableQueueRows(t, source, id) {
			if row.SendID == remoteCompletionSendID(final) {
				n++
			}
		}
		return n
	}
	if count(c.ID) != 1 || count(a.ID) != 0 || count(b.ID) != 0 || strings.Contains(final.Error, "different conversation") {
		t.Fatalf("completion rows A %d B %d C %d, error %q", count(a.ID), count(b.ID), count(c.ID), final.Error)
	}
}

// A second handoff while the first still runs is refused: from the old
// thread, which is no longer current, and from the successor the first
// already committed, whose own next thread opens but does not take the
// assistant until the first ends.
func TestASecondHandOffWhileOneRunsIsRefused(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok", "ok")
	f.assistantCaller(t)
	before := threadCount(t, f.app)
	var fromOld, fromSuccessor error
	var tried atomic.Bool
	f.app.handOffCommittedForTest = func(old, successor string) {
		if tried.CompareAndSwap(false, true) {
			_, fromOld = f.app.handOffNowForTest(t.Context(), old)
			_, fromSuccessor = f.app.handOffNowForTest(t.Context(), successor)
		}
	}
	successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	f.app.waitAgentNoticeWork()
	if code, _, _ := errorsx.PublicDetails(fromSuccessor); code != transport.ErrCodeAssistantHandOffRunning {
		t.Fatalf("second handoff from the successor = %v, want %s", fromSuccessor, transport.ErrCodeAssistantHandOffRunning)
	}
	if fromOld == nil {
		t.Fatal("second handoff from the old thread succeeded")
	}
	next, err := f.app.store.AssistantNextThread(successor.ID)
	if err != nil || next == "" {
		t.Fatalf("the successor's next thread = %q, %v, want the one the refused handoff opened", next, err)
	}
	if made := threadCount(t, f.app) - before; made != 2 {
		t.Fatalf("the handoffs made %d threads, want the successor and its next thread", made)
	}
	f.app.handOffCommittedForTest = nil
	if third, err := f.app.handOffNowForTest(t.Context(), successor.ID); err != nil || third.ID != next {
		t.Fatalf("handoff after the first ended = %q, %v, want it to the next thread %s", third.ID, err, next)
	}
}

// A session-loss handoff and New Thread, Same Assistant share the one
// running handoff an assistant has.
func TestAHandOffIsRefusedWhileASessionLossHandOffRuns(t *testing.T) {
	t.Parallel()
	f, threadID, _ := lostSessionAssistant(t)
	before := threadCount(t, f.app)
	var manual error
	release := holdSessionLossHandOff(t, f.app, func() {
		_, manual = f.app.handOffNowForTest(t.Context(), threadID)
	})
	sendFindingTheSessionGone(t, f.app, threadID, "first message")
	release()
	awaitCurrentThread(t, f.app, threadID)
	f.app.waitAgentNoticeWork()
	if code, _, _ := errorsx.PublicDetails(manual); code != transport.ErrCodeAssistantHandOffRunning {
		t.Fatalf("handoff during the session-loss one = %v, want %s", manual, transport.ErrCodeAssistantHandOffRunning)
	}
	// The refused handoff's next thread waits for the person's send.
	if made := threadCount(t, f.app) - before; made != 2 {
		t.Fatalf("the handoffs made %d threads, want the successor and the next thread", made)
	}
}

// threadCount counts every thread, archived ones included.
func threadCount(t *testing.T, a *App) int {
	t.Helper()
	open, err := a.store.ListThreads()
	if err != nil {
		t.Fatal(err)
	}
	archived, err := a.store.ListArchivedThreads()
	if err != nil {
		t.Fatal(err)
	}
	return len(open) + len(archived)
}

// A rename of the assistant while New Thread, Same Assistant creates the
// successor is kept, even when another assistant takes the old name
// meanwhile: the handoff names the successor from the old thread as it
// stands in its transaction, not from the snapshot it was created with.
func TestAHandOffKeepsARenameMadeWhileItRuns(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok")
	f.assistantCaller(t)
	oldName := f.caller.Title
	var hookErr error
	f.app.handOffSuccessorMadeForTest = func(old, _ string) {
		if hookErr = f.app.RenameThread(old, "Release"); hookErr != nil {
			return
		}
		rival := store.Thread{ID: "rival", Title: oldName, Provider: "claude", Model: "claude-opus-4-7", WorkspacePath: t.TempDir(),
			CreatedAt: 1, UpdatedAt: 1}
		if hookErr = f.app.store.CreateThread(rival); hookErr == nil {
			testAssistant(t, f.app, rival.ID)
		}
	}
	successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if hookErr != nil {
		t.Fatalf("rename and rival during the handoff: %v", hookErr)
	}
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	f.app.waitAgentNoticeWork()
	if successor.Title != "Release" {
		t.Fatalf("successor title = %q, want the rename made during the handoff", successor.Title)
	}
	listed, err := f.app.store.ListAssistants()
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]int{}
	for _, l := range listed {
		held[strings.ToLower(l.Name)]++
	}
	if held["release"] != 1 || held[strings.ToLower(oldName)] != 1 {
		t.Fatalf("assistant names = %v, want each held once", held)
	}
}

// An archive while the person's first send hands the assistant off to its
// next thread refuses the handoff at its transaction: the record stays, and
// so does the next thread.
func TestAHandOffOfAnAssistantArchivedWhileItRunsIsRefused(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok")
	f.assistantCaller(t)
	before := threadCount(t, f.app)
	var made string
	f.app.handOffSuccessorMadeForTest = func(old, successor string) {
		made = successor
		if err := archiveThread(f.app, old); err != nil {
			t.Error(err)
		}
	}
	if _, err := f.app.handOffNowForTest(t.Context(), f.caller.ID); !errors.Is(err, store.ErrAssistantArchived) {
		t.Fatalf("handoff of an assistant archived meanwhile = %v, want ErrAssistantArchived", err)
	}
	if _, found, err := f.app.store.GetStandingAgent(f.caller.ID); err != nil || !found {
		t.Fatalf("the record after the refusal = %v %v, want it on the old thread", found, err)
	}
	// The next thread stays the person's, with what they typed there.
	if kept, err := f.app.store.GetThread(made); err != nil || kept.NextOfAgentID == "" {
		t.Fatalf("the refused next thread %q = %+v, %v, want it kept as the assistant's next thread", made, kept, err)
	}
	if got := threadCount(t, f.app); got != before+1 {
		t.Fatalf("threads = %d, want %d and the next thread", got, before)
	}
}

// A draft move that fails (an attachment the store cannot copy) leaves the
// draft in the previous thread and moves nothing, and the successor says
// where the text is, once.
func TestAFailedDraftMoveLeavesTheDraftInPlace(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok")
	f.assistantCaller(t)
	if _, err := f.app.store.UpsertThreadDraft(store.ThreadDraft{ThreadID: f.caller.ID, Content: "half-typed note", Attachments: `["no-such-attachment"]`, TerminalChips: "[]", UpdatedAt: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	f.app.waitAgentNoticeWork()
	assertDraftMoveFailed(t, f.app, f.caller.ID, successor.ID, "half-typed note")
}

// A draft move whose clear of the previous thread's draft fails writes
// nothing to the successor and deletes the attachment copies it made: the
// text is in one composer, the previous one, and the successor says so once.
func TestADraftMoveWhoseClearFailsMovesNothing(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok")
	f.assistantCaller(t)
	attStore, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, f.app.store)
	if err != nil {
		t.Fatal(err)
	}
	f.app.attachments = attStore
	att := uploadTestAttachment(t, f.app, f.caller.ID, "note.txt", "text/plain", []byte("hello"))
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "half-typed note", []string{att.ID}, nil, nil); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER refuse_draft_clear BEFORE DELETE ON thread_drafts WHEN OLD.thread_id = '` + f.caller.ID + `' BEGIN SELECT RAISE(ABORT, 'clear refused'); END`); err != nil {
		t.Fatal(err)
	}
	successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	f.app.waitAgentNoticeWork()
	assertDraftMoveFailed(t, f.app, f.caller.ID, successor.ID, "half-typed note")
	old, _, err := f.app.store.GetThreadDraft(f.caller.ID)
	if err != nil || old.Attachments != `["`+att.ID+`"]` {
		t.Fatalf("previous draft attachments = %s %v, want the original", old.Attachments, err)
	}
	if copies, err := f.app.store.ListAttachments(successor.ID); err != nil || len(copies) != 0 {
		t.Fatalf("successor attachments = %+v %v, want the copies deleted", copies, err)
	}
}

func assertDraftMoveFailed(t *testing.T, a *App, oldID, successorID, text string) {
	t.Helper()
	old, next := draftContent(t, a, oldID), draftContent(t, a, successorID)
	items, err := a.store.ListItems(successorID)
	if err != nil {
		t.Fatal(err)
	}
	notices := 0
	for _, it := range items {
		if strings.Contains(it.Summary, "could not be moved") {
			notices++
		}
	}
	if old != text || strings.Contains(next, text) || notices != 1 {
		t.Fatalf("failed move: previous draft %q, successor draft %q, %d notices; want the text in the previous one only and one notice", old, next, notices)
	}
}

// A send of the saved draft racing the handoff: the text ends in one place,
// sent or in a composer. A send that ends before the handoff begins is sent.
// A send between the handoff's commit and its move of the composer goes
// through, and leaves the move nothing to take. A send that arrives after the
// move is refused, naming where the text went. The other runs start the send
// with the handoff, or as the handoff makes its successor, and race it.
func TestASendRacingTheDraftMoveLandsOnce(t *testing.T) {
	t.Parallel()
	for run := range 10 {
		f := newAssistantFixture(t)
		f.mockClaude(t, "ok", "ok", "ok")
		f.assistantCaller(t)
		if err := f.app.SaveDraft(t.Context(), f.caller.ID, "typed note", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		var sendErr error
		done := make(chan struct{})
		before, atSuccessor, between, late := run == 1, run == 3, run == 4, run >= 5
		committed, successorMade, moved := make(chan struct{}), make(chan struct{}), make(chan struct{})
		// A handoff that returns without reaching its point, as one that
		// fails does, lets the send go so the handoff's error is reported.
		returned := make(chan struct{})
		at := func(point <-chan struct{}) {
			select {
			case <-point:
			case <-returned:
			}
		}
		go func() {
			defer close(done)
			switch {
			case atSuccessor:
				at(successorMade)
			case between:
				at(committed)
			case late:
				// The handoff ends once the composer moved and the move
				// recorded the text it took (MovedDraftOf), which is what
				// the refusal reads.
				at(moved)
			}
			_, sendErr = f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "typed note", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "typed note"}})
		}()
		switch {
		case before:
			<-done
		case atSuccessor:
			made := sync.OnceFunc(func() { close(successorMade) })
			f.app.handOffSuccessorMadeForTest = func(string, string) { made() }
		case late:
			ended := sync.OnceFunc(func() { close(moved) })
			f.app.assistantHandOffEndedForTest = func(string) { ended() }
		}
		if between {
			// The handoff waits, committed, for the send to end.
			f.app.handOffCommittedForTest = func(string, string) {
				close(committed)
				<-done
			}
		}
		successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
		close(returned)
		<-done
		if err != nil {
			t.Fatalf("run %d: handoff: %v", run, err)
		}
		f.app.waitAgentNoticeWork()
		sent := sentTexts(t, f.app, f.caller.ID, "typed note") + sentTexts(t, f.app, successor.ID, "typed note")
		total := sent + strings.Count(draftContent(t, f.app, f.caller.ID), "typed note") + strings.Count(draftContent(t, f.app, successor.ID), "typed note")
		if total != 1 {
			t.Errorf("run %d: send err %v; the text is in %d places", run, sendErr, total)
		}
		if between && sendErr != nil {
			t.Errorf("run %d: a send between the commit and the composer's move = %v, want it sent", run, sendErr)
		}
		code, message, _ := errorsx.PublicDetails(sendErr)
		if (late || sendErr != nil) && (code != transport.ErrCodeAssistantDraftMoved || message != "Your unsent text moved to "+successor.Title+"; send it from there.") {
			t.Errorf("run %d (late %v): send = %v, want the draft-moved refusal", run, late, sendErr)
		}
	}
}

// Sends racing a failed handoff's end: every carried message ends in an
// open composer once. The second send finds the session gone while the end
// waits on the composer, so the end keeps it with the first. The third
// finds the session gone after the end took them and while it writes them
// back; it starts the next handoff, whose composer move waits for that
// write. The successor's composer reads third, first, second: a handoff puts
// the sends it carried ahead of the old composer's text, and what the
// failed handoff wrote back is that text, the person's draft, once it is in
// a composer they see.
func TestSendsDuringAFailedReturnAreEachKeptOnce(t *testing.T) {
	t.Parallel()
	f, threadID, _ := lostSessionAssistant(t)
	agentID := assistantIDOf(t, f.app, threadID)
	if !f.app.assistantHandOffs.begin(agentID, threadID) {
		t.Fatal("begin")
	}
	sendFindingTheSessionGone(t, f.app, threadID, "first message")
	committed := make(chan struct{})
	f.app.handOffCommittedForTest = func(old, _ string) {
		if old == threadID {
			close(committed)
		}
	}
	third := make(chan error, 1)
	// The failed handoff's end holds in its write-back until the test has
	// seen the third send's handoff reach the composer.
	thirdSent, writeBack := make(chan struct{}), make(chan struct{})
	releaseWriteBack := sync.OnceFunc(func() { close(writeBack) })
	t.Cleanup(releaseWriteBack)
	var once sync.Once
	f.app.assistantHandOffEndedForTest = func(string) {
		once.Do(func() {
			go func() {
				_, err := f.app.SendMessageWithOptions(t.Context(), threadID, "third message", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "third message"}})
				third <- err
			}()
			close(thirdSent)
			<-writeBack
		})
	}
	// The failed handoff's end waits on the composer, and the second send
	// finds the session gone meanwhile.
	var unlockOnce sync.Once
	locked := f.app.threadApplication().LockMutations(threadID)
	unlock := func() { unlockOnce.Do(locked) }
	t.Cleanup(unlock)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		f.app.endAssistantHandOff(agentID, threadID)
	}()
	waitUntil(t, 20*time.Second, func() bool {
		return f.app.threadApplication().MutationRefs(threadID) >= 2
	})
	second := make(chan error, 1)
	go func() {
		_, err := f.app.SendMessageWithOptions(t.Context(), threadID, "second message", SendMessageOptions{SendID: uuid.NewString()})
		second <- err
	}()
	select {
	case err := <-second:
		if !isSessionGone(err) {
			t.Fatalf("second send = %v, want %s", err, transport.ErrCodeAssistantSessionGone)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the second send never returned: another handoff began before the failed one wrote its messages back")
	}
	unlock()
	<-thirdSent
	// The handoff the third send starts waits on this composer, or, were the
	// write not under its lock, moves it first.
	waitfor.Until(t, "the handoff the third send started to reach the composer", func() bool {
		select {
		case <-committed:
			return true
		default:
		}
		return handOffRunning(f.app, agentID) && f.app.threadApplication().MutationRefs(threadID) >= 2
	})
	releaseWriteBack()
	<-ended
	if err := <-third; !isSessionGone(err) {
		t.Fatalf("third send = %v, want %s", err, transport.ErrCodeAssistantSessionGone)
	}
	successor := awaitCurrentThread(t, f.app, threadID)
	f.app.waitAgentNoticeWork()
	if got, want := draftContent(t, f.app, successor), "third message\n\nfirst message\n\nsecond message"; got != want {
		t.Errorf("successor's composer = %q, want %q", got, want)
	}
	if got := draftContent(t, f.app, threadID); got != "" {
		t.Errorf("past thread's composer = %q, want it empty", got)
	}
	threads, err := f.app.store.ListThreads()
	if err != nil {
		t.Fatal(err)
	}
	total := map[string]int{}
	for _, th := range threads {
		d := draftContent(t, f.app, th.ID)
		for _, text := range []string{"first message", "second message", "third message"} {
			total[text] += strings.Count(d, text)
		}
	}
	if total["first message"] != 1 || total["second message"] != 1 || total["third message"] != 1 {
		t.Errorf("totals in open composers %v; successor's %q, past thread's %q", total, draftContent(t, f.app, successor), draftContent(t, f.app, threadID))
	}
}

// A queued send from the past thread of the draft the handoff moved is
// refused the same way, and nothing is queued there.
func TestAQueuedSendOfAMovedDraftIsRefused(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok")
	f.assistantCaller(t)
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "typed note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	f.app.waitAgentNoticeWork()
	_, err = f.app.RegisterQueueItem(t.Context(), f.caller.ID, "typed note", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "typed note"}})
	if code, _, _ := errorsx.PublicDetails(err); code != transport.ErrCodeAssistantDraftMoved {
		t.Fatalf("queued send = %v, want %s", err, transport.ErrCodeAssistantDraftMoved)
	}
	if rows := durableQueueRows(t, f.app, f.caller.ID); len(rows) != 0 {
		t.Fatalf("past thread's queue = %+v, want nothing", rows)
	}
	if got := draftContent(t, f.app, successor.ID); got != "typed note" {
		t.Fatalf("successor's composer = %q", got)
	}
	// A send that consumes nothing goes through to the past thread.
	if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "a later note", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{}}); err != nil {
		t.Fatalf("queued send with nothing to consume = %v", err)
	}
}

// An unarchived past thread whose draft a second client saved over: the
// first client's send of its own text is sent, as on any thread, because
// the handoff never moved that text.
func TestASendFromAPastThreadAfterAnotherClientsSaveIsSent(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok", "ok", "ok")
	f.assistantCaller(t)
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "moved note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	successor, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.app.waitAgentNoticeWork()
	if _, err := f.app.UnarchiveThread(f.caller.ID); err != nil {
		t.Fatalf("unarchive the past thread: %v", err)
	}
	past := f.caller.ID
	if err := f.app.SaveDraft(t.Context(), past, "client one text", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), past, "client two text", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SendMessageWithOptions(t.Context(), past, "client one text", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "client one text"}}); err != nil {
		t.Fatalf("send = %v, want it sent", err)
	}
	if n := sentTexts(t, f.app, past, "client one text"); n != 1 {
		t.Fatalf("client one's text sent %d times", n)
	}
	if got := draftContent(t, f.app, past); got != "client two text" {
		t.Fatalf("past thread's draft = %q, want client two's", got)
	}
	// The text the handoff moved is still refused from the past thread.
	_, err = f.app.SendMessageWithOptions(t.Context(), past, "moved note", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "moved note"}})
	if code, _, _ := errorsx.PublicDetails(err); code != transport.ErrCodeAssistantDraftMoved {
		t.Fatalf("send of the moved text = %v, want %s", err, transport.ErrCodeAssistantDraftMoved)
	}
	if got := draftContent(t, f.app, successor.ID); got != "moved note" {
		t.Fatalf("successor's composer = %q", got)
	}
	// The same text typed again in the past thread and queued from there is
	// that thread's own draft, and goes.
	if err := f.app.SaveDraft(t.Context(), past, "moved note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.RegisterQueueItem(t.Context(), past, "moved note", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "moved note"}}); err != nil {
		t.Fatalf("queued send of the retyped text = %v, want it queued", err)
	}
	if got := draftContent(t, f.app, past); got != "" {
		t.Fatalf("past thread's draft = %q, want the queued text consumed", got)
	}
}

func sentTexts(t *testing.T, a *App, threadID, text string) int {
	t.Helper()
	items, err := a.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, it := range items {
		if it.Role == "user" && strings.Contains(it.Summary, text) {
			n++
		}
	}
	// The mock records the write but never replays it. Its durable
	// dispatch is the only copy until the provider confirms it.
	rows, err := a.store.ListFlushRecoveryItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.DispatchItemID != "" && strings.Contains(row.Message, text) {
			n++
		}
	}
	return n
}

// A session loss found while a manual handoff runs: the send that found it
// is carried by that handoff, once, into its successor, and no second
// thread is made.
func TestASessionLossDuringAManualHandOffIsCarriedOnce(t *testing.T) {
	t.Parallel()
	for run := range 5 {
		f, threadID, _ := lostSessionAssistant(t)
		before := threadCount(t, f.app)
		// The send lands while the handoff holds the assistant, before it
		// takes the old thread's action lock.
		var sendErr error
		f.app.handOffSuccessorMadeForTest = func(old, _ string) {
			_, sendErr = f.app.SendMessageWithOptions(t.Context(), old, "lost-session message", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "lost-session message"}})
		}
		successor, err := f.app.handOffNowForTest(t.Context(), threadID)
		if err != nil {
			t.Fatalf("run %d: manual handoff: %v", run, err)
		}
		f.app.waitAgentNoticeWork()
		if code, _, _ := errorsx.PublicDetails(sendErr); code != transport.ErrCodeAssistantSessionGone {
			t.Fatalf("run %d: send = %v, want %s", run, sendErr, transport.ErrCodeAssistantSessionGone)
		}
		threads, err := f.app.store.ListThreads()
		if err != nil {
			t.Fatal(err)
		}
		archived, err := f.app.store.ListArchivedThreads()
		if err != nil {
			t.Fatal(err)
		}
		copies := 0
		for _, th := range append(threads, archived...) {
			copies += strings.Count(draftContent(t, f.app, th.ID), "lost-session message")
		}
		if next := draftContent(t, f.app, successor.ID); copies != 1 || next != "lost-session message" {
			t.Errorf("run %d: carried text in %d drafts, successor's %q", run, copies, next)
		}
		if made := len(threads) + len(archived) - before; made != 1 {
			t.Errorf("run %d: %d threads made, want 1", run, made)
		}
	}
}

// handedOffDraft hands off an assistant thread whose draft is content with
// attachments uploaded files, and returns the past thread, its successor
// and the attachment ids in their draft order.
func handedOffDraft(t *testing.T, content string, attachments int) (f *requestFixture, past, successor string, ids []string) {
	t.Helper()
	f = newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok", "ok", "ok")
	f.assistantCaller(t)
	if attachments > 0 {
		attStore, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, f.app.store)
		if err != nil {
			t.Fatal(err)
		}
		f.app.attachments = attStore
		for i := range attachments {
			ids = append(ids, uploadTestAttachment(t, f.app, f.caller.ID, "note-"+string(rune('a'+i))+".txt", "text/plain", []byte("x")).ID)
		}
	}
	if content != "" || len(ids) > 0 {
		if err := f.app.SaveDraft(t.Context(), f.caller.ID, content, ids, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	next, err := f.app.handOffNowForTest(t.Context(), f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.app.waitAgentNoticeWork()
	return f, f.caller.ID, next.ID, ids
}

// sendConsuming sends text with ids from threadID, consuming the snapshot
// a client holds of them, and returns the refusal's code.
func sendConsuming(t *testing.T, a *App, threadID, text string, ids []string) string {
	t.Helper()
	_, err := a.SendMessageWithOptions(t.Context(), threadID, text, SendMessageOptions{
		SendID: uuid.NewString(), AttachmentIDs: ids, ConsumeDraft: &DraftSnapshot{Content: text, AttachmentIDs: ids},
	})
	if err == nil {
		return ""
	}
	code, _, _ := errorsx.PublicDetails(err)
	if code == "" {
		t.Fatalf("send = %v, want a coded refusal or none", err)
	}
	return code
}

// The moved text typed again in the unarchived past thread and saved there
// is that thread's own draft: it is sent and consumed.
func TestTheMovedTextRetypedInThePastThreadIsSent(t *testing.T) {
	t.Parallel()
	f, past, successor, _ := handedOffDraft(t, "moved note", 0)
	if _, err := f.app.UnarchiveThread(past); err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), past, "moved note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if code := sendConsuming(t, f.app, past, "moved note", nil); code != "" {
		t.Fatalf("send refused with %s", code)
	}
	if n := sentTexts(t, f.app, past, "moved note"); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if got := draftContent(t, f.app, past); got != "" {
		t.Fatalf("past thread's draft = %q, want it consumed", got)
	}
	if got := draftContent(t, f.app, successor); got != "moved note" {
		t.Fatalf("successor's composer = %q", got)
	}
}

// The record is the moved draft with its attachments in their order. A
// stale client's send of it is refused; the same files in another order are
// not that draft, so the send goes and the successor's composer keeps its
// copy.
func TestTheMovedDraftIsRefusedOnlyWithItsAttachmentsInOrder(t *testing.T) {
	t.Parallel()
	f, past, successor, ids := handedOffDraft(t, "two files", 2)
	if code := sendConsuming(t, f.app, past, "two files", ids); code != transport.ErrCodeAssistantDraftMoved {
		t.Fatalf("send of the moved draft: code %q, want %s", code, transport.ErrCodeAssistantDraftMoved)
	}
	if code := sendConsuming(t, f.app, past, "two files", []string{ids[1], ids[0]}); code != "" {
		t.Fatalf("send with the files swapped refused with %s", code)
	}
	if n := sentTexts(t, f.app, past, "two files"); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if got := draftContent(t, f.app, successor); got != "two files" {
		t.Fatalf("successor's composer = %q", got)
	}
}

// A handoff with an empty draft records nothing and refuses nothing.
func TestAHandOffOfAnEmptyDraftRecordsNothing(t *testing.T) {
	t.Parallel()
	f, past, _, _ := handedOffDraft(t, "", 0)
	moved, found, err := f.app.store.MovedDraftOf(past)
	if err != nil || !found || moved.Content != "" || moved.Attachments != "[]" {
		t.Fatalf("MovedDraftOf = %+v, %v, %v; want an empty record", moved, found, err)
	}
	if _, err := f.app.UnarchiveThread(past); err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), past, "later note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if code := sendConsuming(t, f.app, past, "later note", nil); code != "" {
		t.Fatalf("send refused with %s", code)
	}
	acknowledgeMockClaudeSend(t, f.app, past)
	if n := sentTexts(t, f.app, past, "later note"); n != 1 {
		t.Fatalf("sent %d times", n)
	}
}

// The moved text retyped by one client while another saved other text over
// it is the recorded draft and no longer the stored one, so it is refused;
// the text is still in the successor's composer and the other client's
// draft stays.
func TestTheMovedTextRetypedAfterAnotherClientsSaveIsRefused(t *testing.T) {
	t.Parallel()
	f, past, successor, _ := handedOffDraft(t, "moved note", 0)
	if _, err := f.app.UnarchiveThread(past); err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), past, "moved note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.app.SaveDraft(t.Context(), past, "client two text", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if code := sendConsuming(t, f.app, past, "moved note", nil); code != transport.ErrCodeAssistantDraftMoved {
		t.Fatalf("code %q, want %s", code, transport.ErrCodeAssistantDraftMoved)
	}
	if n := sentTexts(t, f.app, past, "moved note"); n != 0 {
		t.Fatalf("sent %d times", n)
	}
	if got := draftContent(t, f.app, past); got != "client two text" {
		t.Fatalf("past thread's draft = %q, want client two's", got)
	}
	if got := draftContent(t, f.app, successor); got != "moved note" {
		t.Fatalf("successor's composer = %q", got)
	}
}

// A repeated frame of a queued message the past thread accepted is
// answered as accepted, even though the message consumed text that reads
// as the draft the handoff moved: the refusal of a moved draft is for a
// fresh message, after the replay lookup.
func TestARepeatedQueueFrameOfAMovedDraftsTextIsAnsweredAsAccepted(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "ok", "ok")
	f.assistantCaller(t)
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "typed note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.handOffNowForTest(t.Context(), f.caller.ID); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	f.app.waitAgentNoticeWork()
	// The person types the same text again in the past thread's composer
	// and queues it from there: the draft it consumes is the one stored.
	if err := f.app.SaveDraft(t.Context(), f.caller.ID, "typed note", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	opts := SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "typed note"}}
	first, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "typed note", opts)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	again, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "typed note", opts)
	if err != nil {
		t.Fatalf("the repeated frame = %v; want the accepted message", err)
	}
	if again.SendID != first.SendID {
		t.Fatalf("the repeated frame answered %+v, want the message the first frame queued", again)
	}
	_, err = f.app.RegisterQueueItem(t.Context(), f.caller.ID, "typed note", SendMessageOptions{SendID: uuid.NewString(), ConsumeDraft: &DraftSnapshot{Content: "typed note"}})
	if code, _, _ := errorsx.PublicDetails(err); code != transport.ErrCodeAssistantDraftMoved {
		t.Fatalf("a fresh send of the moved text = %v, want %s", err, transport.ErrCodeAssistantDraftMoved)
	}
}
