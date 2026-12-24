package sessionruntime

import (
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
)

func TestStartStateDeduplicatesByThread(t *testing.T) {
	manager := New()
	first, leader := manager.BeginStart("thread")
	if !leader {
		t.Fatal("first start did not lead")
	}
	second, leader := manager.BeginStart("thread")
	if leader || second != first {
		t.Fatal("second start did not join the existing state")
	}
	manager.FinishStart("thread", first)
	if _, ok := manager.StartState("thread"); ok {
		t.Fatal("finished start remained registered")
	}
}

func TestNormalizeCodexBinaryFoldsTheUnsetSetting(t *testing.T) {
	if normalizeCodexBinary("") != "codex" || normalizeCodexBinary("  ") != "codex" {
		t.Fatal("empty binary must fold onto the NewSession default")
	}
	if normalizeCodexBinary(" /usr/bin/codex ") != "/usr/bin/codex" {
		t.Fatal("a configured binary must be trimmed, not rewritten")
	}
}

func TestRecordActivityRejectsAStaleSessionToken(t *testing.T) {
	now := time.Unix(100, 0)
	manager := New()
	manager.Put("thread", Entry{Token: "current", Liveness: NewLiveness(now)})

	manager.RecordActivity("thread", "stale", provider.EventTurnStart, "", now.Add(time.Minute))
	entry, _ := manager.Get("thread")
	if got := entry.Liveness.ActiveTurns.Load(); got != 0 {
		t.Fatalf("active turns after stale token = %d, want 0", got)
	}
	manager.RecordActivity("thread", "current", provider.EventTurnStart, "", now.Add(time.Minute))
	if got := entry.Liveness.ActiveTurns.Load(); got != 1 {
		t.Fatalf("active turns after current token = %d, want 1", got)
	}
}

func TestUnregisterStaleTokenPreservesReplacement(t *testing.T) {
	manager := New()
	manager.Put("thread", Entry{Token: "fresh"})

	if _, ok := manager.Unregister("thread", "stale"); ok {
		t.Fatal("stale unregister removed a replacement")
	}
	entry, ok := manager.Get("thread")
	if !ok || entry.Token != "fresh" {
		t.Fatalf("replacement = (%+v, %v), want fresh session", entry, ok)
	}
}

func TestThreadIDsForProviderOrStartingCoversHandoffOnce(t *testing.T) {
	manager := New()
	start, leader := manager.BeginStart("handoff")
	if !leader {
		t.Fatal("first start did not lead")
	}
	manager.Put("handoff", Entry{Provider: string(provider.Claude)})

	ids := manager.ThreadIDsForProviderOrStarting(string(provider.Claude))
	if len(ids) != 1 || ids[0] != "handoff" {
		t.Fatalf("handoff ids = %v, want exactly one", ids)
	}
	manager.FinishStart("handoff", start)
}

func TestThreadIDsForProviderOrStartingIncludesStartingOnly(t *testing.T) {
	manager := New()
	manager.Put("live-claude", Entry{Provider: string(provider.Claude)})
	manager.Put("live-codex", Entry{Provider: string(provider.Codex)})
	start, leader := manager.BeginStart("starting-only")
	if !leader {
		t.Fatal("fresh start did not lead")
	}
	defer manager.FinishStart("starting-only", start)

	ids := manager.ThreadIDsForProviderOrStarting(string(provider.Claude))
	want := map[string]bool{"live-claude": true, "starting-only": true}
	if len(ids) != len(want) {
		t.Fatalf("thread ids = %v, want Claude session and starting thread", ids)
	}
	for _, id := range ids {
		if !want[id] {
			t.Fatalf("unexpected thread %q in %v", id, ids)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatalf("missing thread ids: %v", want)
	}
}

// StartsInFlight lists a start from its begin until its finish, and the
// caller's copy does not reach the manager's record.
func TestStartsInFlightListsAStartUntilItFinishes(t *testing.T) {
	manager := New()
	start, _ := manager.BeginStart("starting")
	starts := manager.StartsInFlight()
	if len(starts) != 1 || starts["starting"] != start {
		t.Fatalf("starts in flight = %v, want the one begun", starts)
	}
	delete(starts, "starting")
	if _, ok := manager.StartState("starting"); !ok {
		t.Fatal("deleting from the returned map removed the manager's start")
	}
	manager.FinishStart("starting", start)
	if starts := manager.StartsInFlight(); len(starts) != 0 {
		t.Fatalf("starts in flight after the finish = %v, want none", starts)
	}
}

func TestSnapshotAndClearRemovesAllEntries(t *testing.T) {
	manager := New()
	manager.Put("claude", Entry{Provider: string(provider.Claude)})
	manager.Put("codex", Entry{Provider: string(provider.Codex)})

	if got := len(manager.SnapshotAndClear()); got != 2 {
		t.Fatalf("snapshot size = %d, want 2", got)
	}
	if got := len(manager.Snapshot()); got != 0 {
		t.Fatalf("remaining sessions = %d, want 0", got)
	}
}

func TestCloseAndSnapshotRefusesLaterPutIfOpen(t *testing.T) {
	manager := New()
	if !manager.PutIfOpen("live", Entry{Provider: string(provider.Claude), Token: "tok-1"}) {
		t.Fatal("PutIfOpen refused before CloseAndSnapshot")
	}
	snap := manager.CloseAndSnapshot()
	if len(snap) != 1 || snap["live"].Token != "tok-1" {
		t.Fatalf("CloseAndSnapshot = %+v, want live tok-1", snap)
	}
	if manager.PutIfOpen("late", Entry{Provider: string(provider.Claude), Token: "tok-2"}) {
		t.Fatal("PutIfOpen admitted late registration after CloseAndSnapshot")
	}
	if got := len(manager.Snapshot()); got != 0 {
		t.Fatalf("remaining sessions after late PutIfOpen = %d, want 0", got)
	}
}

func TestMCPSnapshotsRespectProviderAndWorkspaceOwnership(t *testing.T) {
	manager := New()
	manager.Put("claude-root", Entry{
		Provider:      string(provider.Claude),
		Claude:        &claude.Session{},
		LaunchOptions: provider.SessionOptions{WorkDir: "/repo"},
	})
	manager.Put("claude-worktree", Entry{
		Provider:      string(provider.Claude),
		Claude:        &claude.Session{},
		LaunchOptions: provider.SessionOptions{WorkDir: "/repo/.wt/a"},
	})
	manager.Put("codex", Entry{Provider: string(provider.Codex), Codex: &codex.Session{}})

	claudeSessions := manager.ClaudeMCPSessions("/repo")
	if len(claudeSessions) != 1 || claudeSessions[0].ThreadID != "claude-root" {
		t.Fatalf("Claude MCP sessions = %+v, want matching workspace only", claudeSessions)
	}
	codexSessions := manager.CodexMCPSessions()
	if len(codexSessions) != 1 || codexSessions[0].ThreadID != "codex" {
		t.Fatalf("Codex MCP sessions = %+v, want every Codex process", codexSessions)
	}
}

func TestRemovalPurgesClaudeApplyDegradation(t *testing.T) {
	manager := New()
	manager.Put("thread", Entry{Token: "session"})
	manager.RegisterClaudeLiveApplies(map[string]ClaudeLiveApply{
		"command": {SessionToken: "session", Axis: "effort", SentAt: time.Now()},
	}, time.Now(), time.Hour)
	manager.MarkClaudeLiveApplyDegraded("session", "effort")

	manager.Take("thread")
	if _, ok := manager.TakeClaudeLiveApply("command"); ok {
		t.Fatal("pending live apply survived session removal")
	}
	if manager.ClaudeLiveApplyIsDegraded("session", claude.LiveUpdate{Effort: "low"}, "effort", "fast") {
		t.Fatal("degraded mark survived session removal")
	}
}

func TestConcurrentActivityAndSnapshot(t *testing.T) {
	manager := New()
	manager.Put("thread", Entry{Token: "token", Liveness: NewLiveness(time.Now())})
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range 100 {
				manager.RecordActivity("thread", "token", provider.EventTurnStart, "", time.Now())
				manager.RecordActivity("thread", "token", provider.EventTurnComplete, "", time.Now())
				manager.Snapshot()
			}
		}()
	}
	wait.Wait()
	entry, _ := manager.Get("thread")
	if got := entry.Liveness.ActiveTurns.Load(); got != 0 {
		t.Fatalf("active turns = %d, want 0", got)
	}
}

// A change asked for after the config watcher's last check keeps the
// watcher running; one asked for before it does not.
func TestConfigWatcherSeesAChangeMadeAfterItsLastCheck(t *testing.T) {
	t.Parallel()
	m := New()
	if !m.BeginPendingConfigReconnect("t") || m.BeginPendingConfigReconnect("t") {
		t.Fatal("want one watcher for two changes")
	}
	m.CheckPendingConfigReconnect("t")
	m.BeginPendingConfigReconnect("t")
	if !m.FinishPendingConfigReconnect("t") {
		t.Fatal("the change made after the check was dropped")
	}
	m.CheckPendingConfigReconnect("t")
	if m.FinishPendingConfigReconnect("t") || m.PendingConfigReconnect("t") {
		t.Fatal("the watcher did not end")
	}
	if !m.BeginPendingConfigReconnect("t") {
		t.Fatal("the next change started no watcher")
	}
}
