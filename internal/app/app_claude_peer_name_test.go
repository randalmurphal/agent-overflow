package app

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

// peerRenameTarget is a Claude thread whose live session joined the peer
// network under a stale name and records what it is sent. The mock CLI
// acknowledges nothing, so a rename it is sent stays pending.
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
	// Not t.Context: it ends before the cleanups run, which kills the
	// session's process, and the close below then reports the cancellation.
	sess, err := claude.NewSession(context.Background(), thread.ID, claude.Config{
		Home:      testHome(t, app),
		Reaper:    procutiltest.Reaper(),
		Retention: claude.HomeRetention(mustClaudeConfigHome(t, filepath.Join(testProviderHome(t, app), ".claude")), 0),
		Binary:    writeClaudeStdinRecorderBinary(t, stdinLog), WorkDir: t.TempDir(),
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

// lines hands the frames the Claude parser emits for lines to the session's
// handler and waits for every rename they started.
func (p *peerRenameTarget) lines(t *testing.T, lines ...string) {
	t.Helper()
	p.frames(t, claudeWireFrames(t, p.thread.ID, lines...))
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

// A Claude session in the peer network is renamed to its thread's name by
// the end of its open turn, whether the turn succeeded or failed. A
// session's status frames rename nothing, with no turn open to hold the
// rename back.
func TestAClaudeTurnEndConvergesThePeerSessionName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// turnEnd opens a turn that frames end.
		turnEnd bool
		frames  func(t *testing.T, threadID string) []provider.ProviderEvent
	}{
		{"claude result", true, func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, mockClaudeResultLine)
		}},
		{"claude error result", true, func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, claudeErrorResultLine)
		}},
		{"session error status", false, func(*testing.T, string) []provider.ProviderEvent { return sessionErrorStatus }},
		{"session disconnected", false, func(*testing.T, string) []provider.ProviderEvent { return sessionDisconnection }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPeerRenameTarget(t)
			want := []string{"sentinel"}
			if tc.turnEnd {
				openClaudeTurn(t, p.app, p.thread.ID)
				want = []string{"/rename Release notes", "sentinel"}
			}
			p.frames(t, tc.frames(t, p.thread.ID))
			if got := p.sent(t); !slices.Equal(got, want) {
				t.Fatalf("session was sent %q, want %q", got, want)
			}
		})
	}
}

// A soft close of the open turn renames the session on its own, and the
// result after it sends no second rename while the first awaits the CLI's
// acknowledgement.
func TestAPeerRenameIsSentOnceAcrossASoftCloseAndItsResult(t *testing.T) {
	t.Parallel()
	p := newPeerRenameTarget(t)
	openClaudeTurn(t, p.app, p.thread.ID)
	p.lines(t, softCloseLine)
	if got, want := p.sent(t), []string{"/rename Release notes", "sentinel"}; !slices.Equal(got, want) {
		t.Fatalf("session was sent %q after the soft close, want %q", got, want)
	}
	p.lines(t, mockClaudeResultLine)
	if name := p.sess.PeerSessionName(); name != "old-name" {
		t.Fatalf("peer name = %q, want the rename still unacknowledged", name)
	}
	if got, want := p.sent(t), []string{"/rename Release notes", "sentinel", "sentinel"}; !slices.Equal(got, want) {
		t.Fatalf("session was sent %q after the result, want no second rename: %q", got, want)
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
	p.lines(t, mockClaudeResultLine)
	if got, want := p.sent(t), []string{"sentinel", "/rename Release notes", "sentinel"}; !slices.Equal(got, want) {
		t.Fatalf("session was sent %q, want the rename after the turn's end: %q", got, want)
	}
}

// A posts turn's deferred soft close leaves the turn open, so it sends no
// rename; the result that ends the turn sends it.
func TestADeferredSoftCloseSendsNoPeerRename(t *testing.T) {
	t.Parallel()
	p := newPeerRenameTarget(t)
	p.app.triageRouter().AdmitPostsSession(p.thread.ID, "tok-peer")
	openClaudeTurn(t, p.app, p.thread.ID)
	p.lines(t, softCloseLine)
	if got := p.sent(t); !slices.Equal(got, []string{"sentinel"}) {
		t.Fatalf("session was sent %q at the deferred soft close, want only the sentinel", got)
	}
	p.lines(t, mockClaudeResultLine)
	if got, want := p.sent(t), []string{"sentinel", "/rename Release notes", "sentinel"}; !slices.Equal(got, want) {
		t.Fatalf("session was sent %q, want the rename at the result: %q", got, want)
	}
}

// mustClaudeConfigHome is the Claude home whose configuration directory is
// dir.
func mustClaudeConfigHome(t *testing.T, dir string) provider.Home {
	t.Helper()
	home, err := provider.DedicatedHome(provider.Claude, dir)
	if err != nil {
		t.Fatal(err)
	}
	return home
}
