package app

// What the app runs when a provider turn ends, per kind of end: which frames
// reach the turn observers, how many receipt settlement passes run, and which
// turn ends retry an echo, drop a held read mark, converge a Claude peer
// rename and settle a pending ExitWorktree. Every frame goes through the
// session's own event handler, as production delivers it.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
)

const claudeErrorResultLine = `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["request failed after retries"]}`

// claudeWireFrames is what the Claude parser emits for lines, read in order
// by one parser as a session's read loop does.
func claudeWireFrames(t *testing.T, threadID string, lines ...string) []provider.ProviderEvent {
	t.Helper()
	parser := claude.NewParser()
	var out []provider.ProviderEvent
	for _, line := range lines {
		events, err := parser.ParseLine(threadID, []byte(line))
		if err != nil {
			t.Fatalf("parse %s: %v", line, err)
		}
		out = append(out, events...)
	}
	return out
}

// codexTurnCompleted is Codex's turn/completed as its parser emits it: a
// failed turn is an error and then the turn's completion, both marked fatal.
func codexTurnCompleted(failed bool) []provider.ProviderEvent {
	if !failed {
		return []provider.ProviderEvent{{Kind: provider.EventTurnComplete, TurnID: "codex-turn", TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}}}
	}
	return []provider.ProviderEvent{
		{Kind: provider.EventError, TurnID: "codex-turn", Content: "the model failed",
			Failure: &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryTurn}},
		{Kind: provider.EventTurnComplete, TurnID: "codex-turn",
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "error", ErrorMessage: "the model failed"},
			Failure:      &provider.FailureMeta{Class: provider.FailureFatal}},
	}
}

// sessionDeath is what a session's read loop emits when its process exits
// without the host closing it.
func sessionDeath() []provider.ProviderEvent {
	return []provider.ProviderEvent{
		{Kind: provider.EventSessionStatus, Content: "error"},
		{Kind: provider.EventSessionStatus, Content: "disconnected"},
	}
}

// turnEndKind is one way a provider turn or session ends, as the frames the
// provider emits for it.
type turnEndKind struct {
	name     string
	provider provider.ProviderKind
	frames   func(t *testing.T, threadID string) []provider.ProviderEvent
}

func claudeTurnEnd(name string, lines ...string) turnEndKind {
	return turnEndKind{name: name, provider: provider.Claude, frames: func(t *testing.T, threadID string) []provider.ProviderEvent {
		return claudeWireFrames(t, threadID, lines...)
	}}
}

var (
	claudeResultEnd    = claudeTurnEnd("claude result", mockClaudeResultLine)
	claudeErrorEnd     = claudeTurnEnd("claude error result", claudeErrorResultLine)
	claudeSoftCloseEnd = claudeTurnEnd("claude soft close then result", softCloseLine, mockClaudeResultLine)
	claudeDeathEnd     = turnEndKind{name: "claude session death", provider: provider.Claude, frames: func(*testing.T, string) []provider.ProviderEvent { return sessionDeath() }}
	codexCompletedEnd  = turnEndKind{name: "codex completed turn", provider: provider.Codex, frames: func(*testing.T, string) []provider.ProviderEvent { return codexTurnCompleted(false) }}
	codexFailedEnd     = turnEndKind{name: "codex failed turn", provider: provider.Codex, frames: func(*testing.T, string) []provider.ProviderEvent { return codexTurnCompleted(true) }}
	codexDeathEnd      = turnEndKind{name: "codex session death", provider: provider.Codex, frames: func(*testing.T, string) []provider.ProviderEvent { return sessionDeath() }}
)

// observedFrame is what a test compares of a frame a turn observer saw.
type observedFrame struct {
	kind    provider.EventKind
	content string
	end     string
}

func observe(evt provider.ProviderEvent) observedFrame {
	end := ""
	if evt.TurnComplete != nil {
		end = fmt.Sprintf("%T", evt.TurnComplete)
	}
	return observedFrame{kind: evt.Kind, content: evt.Content, end: end}
}

// Every frame a current session emits reaches the turn observers exactly
// once and in order, and nothing else does: a Claude soft close and the
// result after it are two turn ends, a Codex failure is an error and then a
// turn end, and a session death is its two status frames with no turn end,
// although triage closes the open turn with a truncated end of its own.
func TestTurnObserversSeeEachTurnEndFrameOnce(t *testing.T) {
	t.Parallel()
	for _, kind := range []turnEndKind{claudeResultEnd, claudeErrorEnd, claudeSoftCloseEnd, claudeDeathEnd, codexCompletedEnd, codexFailedEnd, codexDeathEnd} {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			app := newTestAppWithTriage(t)
			thread := testThread("thread-observed-ends")
			thread.Provider = string(kind.provider)
			if err := app.store.CreateThread(thread); err != nil {
				t.Fatal(err)
			}
			if kind.provider == provider.Claude {
				openClaudeTurn(t, app, thread.ID)
			} else {
				openCodexTurn(t, app, thread.ID)
			}
			var mu sync.Mutex
			var seen []observedFrame
			truncated := 0
			app.triageRouter().SetEventHook(func(evt provider.ProviderEvent) {
				if _, ok := evt.TurnComplete.(*provider.TruncatedTurnCompleteMeta); ok {
					mu.Lock()
					truncated++
					mu.Unlock()
				}
			})
			t.Cleanup(app.subscribeGlobalTurnObserver(func(threadID string, evt provider.ProviderEvent) {
				if threadID != thread.ID {
					return
				}
				mu.Lock()
				seen = append(seen, observe(evt))
				mu.Unlock()
			}))

			frames := kind.frames(t, thread.ID)
			handle := startedSessionEventHandler(app, thread.ID, "tok-observed", string(kind.provider))
			want := make([]observedFrame, 0, len(frames))
			for _, evt := range frames {
				evt.ThreadID = thread.ID
				evt.Timestamp = time.Now()
				handle(evt)
				want = append(want, observe(evt))
			}
			waitProviderEvents(t, app, thread.ID)

			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(seen, want) {
				t.Fatalf("turn observers saw %+v, want each frame once: %+v", seen, want)
			}
			ends := slices.DeleteFunc(slices.Clone(seen), func(f observedFrame) bool { return f.kind != provider.EventTurnComplete })
			switch kind.name {
			case claudeSoftCloseEnd.name:
				if len(ends) != 2 || ends[0].end != "*provider.SoftRoundCloseMeta" || ends[1].end != "*provider.WireTurnCompleteMeta" {
					t.Fatalf("turn ends = %+v, want the soft close and then the result", ends)
				}
			case claudeDeathEnd.name, codexDeathEnd.name:
				if len(ends) != 0 || truncated != 1 {
					t.Fatalf("turn ends observed = %+v with %d truncated ends in triage, want none observed and one in triage", ends, truncated)
				}
			default:
				if len(ends) != 1 || ends[0].end != "*provider.WireTurnCompleteMeta" {
					t.Fatalf("turn ends = %+v, want the one wire completion", ends)
				}
			}
		})
	}
}

// Each top-level turn end runs one receipt settlement pass on a thread with a
// running request, whatever its outcome, so a Claude soft close and its
// result run two. A session death runs none: its "error" runs nothing, and
// its "disconnected" settles the request through the session's end instead.
func TestEachTurnEndRunsOneReceiptSettlementPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind   turnEndKind
		passes int32
	}{
		{claudeResultEnd, 1},
		{claudeErrorEnd, 1},
		{claudeSoftCloseEnd, 2},
		{claudeDeathEnd, 0},
		{codexCompletedEnd, 1},
		{codexFailedEnd, 1},
	} {
		t.Run(tc.kind.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			var threadID string
			var frame func(*testing.T, provider.ProviderEvent)
			var token string
			if tc.kind.provider == provider.Claude {
				callerMidTurn(t, f)
				h := newHeldRequestTarget(t, f)
				tokens, uuid := h.send(t, "check the changelog")
				threadID, frame, token = h.thread.ID, h.frame, tokens[0]
				if tc.kind.name == claudeDeathEnd.name {
					// The CLI read the request and holds it for a turn of
					// its own, which the death means it never opens: the
					// session's end, not a restore, settles it.
					h.turnComplete(t)
					h.lifecycle(t, uuid, provider.CommandStarted)
				}
			} else {
				c := newCodexRequestTarget(t, f)
				token, _ = c.steer(t)
				threadID, frame = c.thread.ID, c.frame
			}
			f.app.threadRequestsWG.Wait()
			var passes atomic.Int32
			f.app.turnEndSettledForTest = func(id string) {
				if id == threadID {
					passes.Add(1)
				}
			}

			for _, evt := range tc.kind.frames(t, threadID) {
				frame(t, evt)
			}
			if got := passes.Load(); got != tc.passes {
				t.Fatalf("settlement passes = %d, want %d", got, tc.passes)
			}
			if tc.kind.name == claudeDeathEnd.name {
				f.awaitRequestState(t, token, store.ThreadRequestInterrupted)
			}
		})
	}
}

// An echo whose confirmation failed to write is written again by the
// thread's next top-level turn end, a soft close included, or by its
// session's end; a session's "error" status alone does not retry it.
func TestATurnEndRetriesAnEchoWhoseConfirmationFailed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		frames  func(t *testing.T, threadID string) []provider.ProviderEvent
		retried bool
	}{
		{"claude result", claudeResultEnd.frames, true},
		{"claude soft close", func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, softCloseLine)
		}, true},
		{"session disconnected", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "disconnected"}}
		}, true},
		{"session error status", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "error"}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAsyncQuestionFixture(t, "echo-retry", store.PlacementOwned)
			f.app.installThreadRequestObserver()
			sendID := f.answered(t)
			execOnStore(t, f.dbPath, `CREATE TRIGGER refuse_answer_confirm BEFORE UPDATE OF state ON async_questions
				WHEN NEW.state='delivered' BEGIN SELECT RAISE(ABORT, 'injected confirm failure'); END`)
			f.echoAnswerWithItsRowFailing(t)
			if !f.app.echoed(sendID) {
				t.Fatal("the failed confirmation was not kept")
			}
			execOnStore(t, f.dbPath, `DROP TRIGGER refuse_answer_confirm`)

			handle := startedSessionEventHandler(f.app, f.worker.ID, "tok", string(provider.Claude))
			for _, evt := range tc.frames(t, f.worker.ID) {
				evt.ThreadID = f.worker.ID
				evt.Timestamp = time.Now()
				handle(evt)
			}
			waitProviderEvents(t, f.app, f.worker.ID)
			f.app.threadRequestsWG.Wait()

			if kept := f.app.echoed(sendID); kept == tc.retried {
				t.Fatalf("echo still unwritten = %v, want retried = %v", kept, tc.retried)
			}
			if tc.retried {
				f.requireTakenIn(t, sendID, "delivered")
			}
		})
	}
}

// A read mark held for a turn that has not completed stays through a turn
// end that did not complete it and through a session's "error" status; the
// session's "disconnected" drops it, since nothing will complete that turn.
func TestASessionDisconnectDropsAHeldReadMark(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		frames  func(t *testing.T, threadID string) []provider.ProviderEvent
		dropped bool
	}{
		{"claude result of another turn", claudeResultEnd.frames, false},
		{"session error status", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "error"}}
		}, false},
		{"session disconnected", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "disconnected"}}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			thread, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
			if err != nil {
				t.Fatalf("create thread: %v", err)
			}
			f.app.holdAnsweredRead(thread.ID, 3)
			handle := startedSessionEventHandler(f.app, thread.ID, "tok-read", string(provider.Claude))
			for _, evt := range tc.frames(t, thread.ID) {
				evt.ThreadID = thread.ID
				evt.Timestamp = time.Now()
				handle(evt)
			}
			waitProviderEvents(t, f.app, thread.ID)
			f.app.threadRequestsWG.Wait()
			if held := f.app.hasAnsweredReads(thread.ID); held == tc.dropped {
				t.Fatalf("read mark still held = %v, want dropped = %v", held, tc.dropped)
			}
		})
	}
}

// peerRenameTarget is a Claude thread whose live session joined the peer
// network under a stale name and records what it is sent.
type peerRenameTarget struct {
	app      *App
	thread   store.Thread
	sess     *claude.Session
	handle   func(provider.ProviderEvent)
	stdinLog string
	// sentinels counts the sentinels sent wrote.
	sentinels int
}

func newPeerRenameTarget(t *testing.T) *peerRenameTarget {
	t.Helper()
	app := newTestAppWithTriage(t)
	thread := testThread("thread-peer-rename")
	thread.Provider = string(provider.Claude)
	thread.Title = "Release notes"
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	stdinLog := filepath.Join(t.TempDir(), "claude-stdin.jsonl")
	sess, err := claude.NewSession(context.Background(), thread.ID, claude.Config{
		Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0),
		Binary: writeClaudeStdinRecorderBinary(t, stdinLog), WorkDir: t.TempDir(),
		CrossSessionEnabled: true, PeerSessionName: "old-name",
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("claude.NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude), Token: "tok-peer", Claude: sess, Liveness: newSessionLiveness(time.Now()),
	})
	return &peerRenameTarget{
		app: app, thread: thread, sess: sess, stdinLog: stdinLog,
		handle: startedSessionEventHandler(app, thread.ID, "tok-peer", string(provider.Claude)),
	}
}

func (p *peerRenameTarget) frames(t *testing.T, frames []provider.ProviderEvent) {
	t.Helper()
	for _, evt := range frames {
		evt.ThreadID = p.thread.ID
		evt.Timestamp = time.Now()
		p.handle(evt)
	}
	waitProviderEvents(t, p.app, p.thread.ID)
	p.app.bgLoops.Wait()
}

// sent returns the text of every message the session was written, up to a
// sentinel it writes last: stdin is ordered, so the sentinel's arrival means
// every message written before it has arrived too.
func (p *peerRenameTarget) sent(t *testing.T) []string {
	t.Helper()
	if err := p.sess.Send(t.Context(), "sentinel", provider.SendOptions{}); err != nil {
		t.Fatalf("send the sentinel: %v", err)
	}
	p.sentinels++
	var texts []string
	waitfor.Until(t, "the sentinel recorded", func() bool {
		texts = texts[:0]
		sentinels := 0
		for _, envelope := range recordedUserEnvelopes(t, p.stdinLog) {
			text, _ := envelopeText(t, envelope)
			texts = append(texts, text)
			if text == "sentinel" {
				sentinels++
			}
		}
		return sentinels == p.sentinels
	})
	return texts
}

// A Claude session in the peer network is renamed to its thread's name by a
// top-level turn end, whether the turn succeeded, failed or closed softly,
// and only once however many turn ends follow while the rename is pending.
// A session death renames nothing.
func TestAClaudeTurnEndConvergesThePeerSessionName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		frames  func(t *testing.T, threadID string) []provider.ProviderEvent
		renamed bool
	}{
		{"claude result", claudeResultEnd.frames, true},
		{"claude error result", claudeErrorEnd.frames, true},
		{"claude soft close", func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, softCloseLine)
		}, true},
		{"session error status", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "error"}}
		}, false},
		{"session disconnected", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "disconnected"}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPeerRenameTarget(t)
			p.frames(t, tc.frames(t, p.thread.ID))
			want := []string{"sentinel"}
			if tc.renamed {
				// A second turn end finds the rename already asked for.
				p.frames(t, claudeResultEnd.frames(t, p.thread.ID))
				want = []string{"/rename Release notes", "sentinel"}
			}
			if got := p.sent(t); !slices.Equal(got, want) {
				t.Fatalf("session was sent %q, want %q", got, want)
			}
		})
	}
}

// A peer rename is not sent while a turn is open, where it would land as a
// steer of that turn; the turn's end sends it.
func TestAPeerRenameWaitsForTheOpenTurnToEnd(t *testing.T) {
	t.Parallel()
	p := newPeerRenameTarget(t)
	openClaudeTurn(t, p.app, p.thread.ID)
	p.app.syncPeerSessionName(p.thread.ID)
	if got := p.sent(t); !slices.Equal(got, []string{"sentinel"}) {
		t.Fatalf("session was sent %q mid-turn, want only the sentinel", got)
	}
	p.frames(t, claudeResultEnd.frames(t, p.thread.ID))
	if got, want := p.sent(t), []string{"sentinel", "/rename Release notes", "sentinel"}; !slices.Equal(got, want) {
		t.Fatalf("session was sent %q, want the rename after the turn's end: %q", got, want)
	}
}

// A pending ExitWorktree that a sweep left its thread to is settled by the
// turn's end, whether it succeeded, failed or closed softly, and by the
// session's "disconnected"; each settlement sweeps the project again, which
// reattaches the thread. A session's "error" status settles nothing. Once
// settled, a later turn end finds no call and sweeps nothing.
func TestATurnEndSettlesAPendingExitWorktreeAndSweepsOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		frames  func(t *testing.T, threadID string) []provider.ProviderEvent
		settles bool
	}{
		{"claude result", claudeResultEnd.frames, true},
		{"claude error result", claudeErrorEnd.frames, true},
		{"claude soft close", func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, softCloseLine)
		}, true},
		{"session disconnected", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "disconnected"}}
		}, true},
		{"session error status", func(*testing.T, string) []provider.ProviderEvent {
			return []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "error"}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWatchFixture(t)
			worktree := f.worktree(t, "feature-exit-turn-end")
			exiting := f.thread(t, "thread-exit-turn-end", worktree, "feature-exit-turn-end")
			const token = "token-exit-turn-end"
			f.app.sessionManager().put(exiting.ID, session{Provider: string(provider.Claude), Token: token})
			f.app.stopSessionFn = func(string) error { return nil }
			handle := startedSessionEventHandler(f.app, exiting.ID, token, string(provider.Claude))
			send := func(frames []provider.ProviderEvent) {
				for _, evt := range frames {
					evt.ThreadID = exiting.ID
					evt.Timestamp = time.Now()
					handle(evt)
				}
				waitProviderEvents(t, f.app, exiting.ID)
				f.app.configReconnectLoops.Wait()
			}
			send([]provider.ProviderEvent{exitWorktreeStart(exiting.ID, "toolu_exit_turn_end", "remove")})
			testutil.RunGit(t, f.repo, "worktree", "remove", "--force", worktree)
			f.app.reconcileProjectWorktrees(f.repo, []string{worktree})
			if row := f.row(t, exiting.ID); !samePath(row.WorkspacePath, worktree) {
				t.Fatalf("exiting thread moved while its call was pending: %+v", row)
			}

			send(tc.frames(t, exiting.ID))
			_, pending := f.app.pendingWorktreeExits.toolUseID(exiting.ID, token)
			row := f.row(t, exiting.ID)
			if !tc.settles {
				if !pending || !samePath(row.WorkspacePath, worktree) {
					t.Fatalf("pending = %v, row on %q; want the call still pending and the thread left on its worktree", pending, row.WorkspacePath)
				}
				return
			}
			if pending || !samePath(row.WorkspacePath, f.repo) {
				t.Fatalf("pending = %v, row on %q; want the call settled and the thread swept to the project root", pending, row.WorkspacePath)
			}

			// A thread left on a removed worktree that no sweep has seen: a
			// sweep would reattach it.
			other := f.worktree(t, "feature-exit-turn-end-other")
			bystander := f.thread(t, "thread-exit-turn-end-bystander", other, "feature-exit-turn-end-other")
			testutil.RunGit(t, f.repo, "worktree", "remove", "--force", other)
			send(claudeResultEnd.frames(t, exiting.ID))
			if row := f.row(t, bystander.ID); !samePath(row.WorkspacePath, other) {
				t.Fatalf("a turn end after the settlement swept the project again: bystander on %q", row.WorkspacePath)
			}
		})
	}
}
