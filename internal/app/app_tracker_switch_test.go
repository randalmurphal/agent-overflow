package app

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/trackerapp"
	"agent-overflow/internal/transport"
)

func TestIssueTrackersDefaultOffRefusesRPCsAndSkipsMCPAndPRTickets(t *testing.T) {
	t.Parallel()
	st := storetest.Clone(t)
	a := &App{store: st, configDir: t.TempDir(), version: "1.2.3", appCtx: t.Context()}
	a.setSettingsService(settings.NewService(t.TempDir()))
	if err := a.initTrackers(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.trackers.Stop)
	nine := time.Date(2026, 11, 24, 9, 0, 0, 0, time.Local)
	a.activityTiming.Now = func() time.Time { return nine }
	a.initActivity()
	t.Cleanup(func() {
		if err := a.activity.Close(); err != nil {
			t.Error(err)
		}
	})

	if a.trackersEnabled() {
		t.Fatal("trackersEnabled = true by default, want false")
	}

	ctx := context.Background()
	if _, err := a.TrackerConnections(ctx); !errors.Is(err, errTrackersOff) {
		t.Fatalf("TrackerConnections while off = %v, want errTrackersOff", err)
	}
	if _, err := a.GetActivityRecording(); !errors.Is(err, errTrackersOff) {
		t.Fatalf("GetActivityRecording while off = %v, want errTrackersOff", err)
	}
	if _, err := a.ThreadsForTicket(ctx, ThreadTicketRef{Kind: store.TrackerKindJira, Site: "https://example.atlassian.net", IssueID: "1"}); !errors.Is(err, errTrackersOff) {
		t.Fatalf("ThreadsForTicket while off = %v, want errTrackersOff", err)
	}

	// Even if a Jira connection already exists in SQLite, MCP tools are not
	// offered and PR rows receive no ticket annotations while the flag is off.
	if _, err := st.CreateTrackerConnection(store.NewTrackerConnection{
		Kind: store.TrackerKindJira, Site: "https://example.atlassian.net", Account: "user1@example.com", CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	project, err := st.CreateProject(store.Project{Name: "repo", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	thread := store.Thread{ID: "t1", ProjectID: project.ID, Title: "t1", Provider: string(provider.Claude), WorkspacePath: project.Path, Mode: threadmode.ModeChat, RuntimeMode: "approval-required", CreatedAt: 1, UpdatedAt: 1}
	if err := st.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	given, withTime, err := a.trackerToolsFor(thread, func() (transport.CallerScope, bool, error) {
		return transport.CallerScope{}, true, nil
	})
	if err != nil || given || withTime {
		t.Fatalf("trackerToolsFor while off = (%v, %v, %v), want (false, false, nil)", given, withTime, err)
	}

	// Activity recorder stays off while the feature flag is off, even with an
	// enabled Jira connection in SQLite.
	a.activity.Follow()
	a.activity.Ran(thread.ID, nine.UnixMilli())
	a.activity.Flush()
	if days, err := st.ThreadDays("2026-11-24", "2026-11-24"); err != nil || len(days) != 0 {
		t.Fatalf("activity thread days while off = (%+v, %v), want none", days, err)
	}

	// PR ticket lookup returns empty rows without touching the store.
	rows := []gitops.PRListRow{{Title: "WEB-1 Fix", HeadRefName: "web-1"}}
	if got := a.prRowTickets("github:org/repo", project.ID, rows); len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("prRowTickets while off = %+v, want one empty slice", got)
	}

	// Enabling the flag unlocks RPCs, MCP tools, and activity recording.
	if _, err := a.settings.Update(map[string]any{"issueTrackersEnabled": true}); err != nil {
		t.Fatal(err)
	}
	conns, err := a.TrackerConnections(ctx)
	if err != nil || len(conns) != 1 {
		t.Fatalf("TrackerConnections after enabling = %+v, %v; want 1 connection", conns, err)
	}
	given, withTime, err = a.trackerToolsFor(thread, func() (transport.CallerScope, bool, error) {
		return transport.CallerScope{}, true, nil
	})
	if err != nil || !given || !withTime {
		t.Fatalf("trackerToolsFor after enabling = (%v, %v, %v), want (true, true, nil)", given, withTime, err)
	}
	if _, err := a.GetActivityRecording(); err != nil {
		t.Fatalf("GetActivityRecording after enabling = %v, want nil", err)
	}
	a.activity.Ran(thread.ID, nine.Add(time.Minute).UnixMilli())
	a.activity.Flush()
	if days, err := st.ThreadDays("2026-11-24", "2026-11-24"); err != nil || len(days) == 0 {
		t.Fatalf("activity thread days after enabling = (%+v, %v), want recorded activity", days, err)
	}
}

func TestTurningIssueTrackersOffEndsSubscriptionsAndPreservesStoredData(t *testing.T) {
	t.Parallel()
	f := newTrackerBoardFixture(t)
	ctx, _ := newTestConnection(t, transport.ConnPrincipal{})
	f.subscribe(t, ctx)
	f.boardEvent(t, "for the first read", func(e trackerapp.BoardEvent) bool { return slices.Contains(e.Changed, "10101") })

	if handles, pumps := f.boardHandles(); handles == 0 || pumps == 0 {
		t.Fatalf("before toggle off: handles=%d pumps=%d, want >0", handles, pumps)
	}

	// Turning issueTrackersEnabled off ends active subscriptions and stops
	// activity recording without deleting stored connections or boards.
	if _, err := f.a.settings.Update(map[string]any{"issueTrackersEnabled": false}); err != nil {
		t.Fatal(err)
	}
	if handles, pumps := f.boardHandles(); handles != 0 || pumps != 0 {
		t.Fatalf("after toggle off: handles=%d pumps=%d, want 0", handles, pumps)
	}
	if _, err := f.a.GetActivityRecording(); !errors.Is(err, errTrackersOff) {
		t.Fatalf("GetActivityRecording after toggle off = %v, want errTrackersOff", err)
	}
	if _, err := f.a.TrackerConnections(ctx); !errors.Is(err, errTrackersOff) {
		code, _, _ := errorsx.PublicDetails(err)
		t.Fatalf("TrackerConnections after toggle off = %v (code %q), want errTrackersOff", err, code)
	}

	// Turning it back on restores access to the preserved connections and boards.
	if _, err := f.a.settings.Update(map[string]any{"issueTrackersEnabled": true}); err != nil {
		t.Fatal(err)
	}
	conns, err := f.a.TrackerConnections(ctx)
	if err != nil || len(conns) != 1 || conns[0].ID != f.conn.ID {
		t.Fatalf("TrackerConnections after toggle back on = %+v, %v; want preserved connection %s", conns, err, f.conn.ID)
	}
	boards, err := f.a.ProjectTrackerBoards(ctx, f.project)
	if err != nil || len(boards) == 0 {
		t.Fatalf("ProjectTrackerBoards after toggle back on = %+v, %v; want preserved boards", boards, err)
	}
	if _, err := f.a.GetActivityRecording(); err != nil {
		t.Fatalf("GetActivityRecording after toggle back on = %v, want nil", err)
	}
	// Re-subscribing and refreshing after toggling back on must rebuild closed
	// clients cleanly rather than reusing stale provider holds.
	sub := f.subscribe(t, ctx)
	if handles, pumps := f.boardHandles(); handles == 0 || pumps == 0 {
		t.Fatalf("after re-subscribing: handles=%d pumps=%d, want >0", handles, pumps)
	}
	if err := f.a.RefreshTrackerSubscription(ctx, sub.ID); err != nil {
		t.Fatalf("RefreshTrackerSubscription after toggle back on = %v, want nil", err)
	}
	f.boardEvent(t, "after re-enabling and refreshing", func(e trackerapp.BoardEvent) bool {
		return !e.Ended && e.Sync.Failure == nil
	})
}
