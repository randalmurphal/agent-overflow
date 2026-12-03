package codexthread

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

// TestReconcileSessionBeginStoreWorkGuardsProveBarriers verifies both
// BeginStoreWork gates independently of IsShuttingDown (which returns false
// here, matching the race where the boolean check passed right before store
// teardown closed activeStoreWG). Removing either BeginStoreWork call in
// reconcileSession causes these tests to fail with "database is closed" or a
// missed gate entry.
func TestReconcileSessionBeginStoreWorkGuardsProveBarriers(t *testing.T) {
	t.Parallel()
	sentinelShutdown := errors.New("shutting down")

	t.Run("refuses_post_probe_count_when_store_gate_closed_even_if_flag_false", func(t *testing.T) {
		t.Parallel()
		st := storetest.Clone(t)
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		var gateCalls atomic.Int32
		svc := New(Deps{
			Context:        context.Background,
			IsShuttingDown: func() bool { return false },
			ShutdownError:  sentinelShutdown,
			Store:          st,
			BeginStoreWork: func(context.Context) (func(), bool) {
				gateCalls.Add(1)
				return nil, false
			},
		})
		sess := LiveSession{
			Token: "tok-1",
			Session: codex.NewProbeAndResumeTestSession(func(context.Context) (codex.ProbeResult, error) {
				return codex.ProbeResult{Status: codex.ThreadStatusIdle}, nil
			}, nil),
		}
		_, err := svc.reconcileSession(context.Background(), "thread-closed-count", sess)
		if !errors.Is(err, sentinelShutdown) {
			t.Fatalf("reconcileSession err = %v, want sentinelShutdown (must not hit closed store)", err)
		}
		if gateCalls.Load() != 1 {
			t.Fatalf("BeginStoreWork calls = %d, want 1", gateCalls.Load())
		}
	})

	t.Run("refuses_system_error_retirement_when_second_gate_closed_and_holds_first_admitted_read", func(t *testing.T) {
		t.Parallel()
		st := storetest.Clone(t)
		now := time.Now().UnixMilli()
		proj, err := st.CreateProject(store.Project{ID: "proj-gate", Name: "Gate", Path: t.TempDir(), CreatedAt: now})
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		const threadID = "thread-gate-retire"
		if err := st.CreateThread(store.Thread{
			ID:            threadID,
			ProjectID:     proj.ID,
			Title:         "Gate",
			Provider:      "codex",
			WorkspacePath: proj.Path,
			Model:         "gpt-5.4",
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		firstReleased := make(chan struct{})
		var gateCalls atomic.Int32
		liveSess := LiveSession{
			Token: "tok-2",
			Session: codex.NewProbeAndResumeTestSession(func(context.Context) (codex.ProbeResult, error) {
				return codex.ProbeResult{Status: codex.ThreadStatusSystemError}, nil
			}, nil),
		}
		svc := New(Deps{
			Context:        context.Background,
			IsShuttingDown: func() bool { return false },
			ShutdownError:  sentinelShutdown,
			Store:          st,
			Session: func(id string) (LiveSession, bool) {
				if id == threadID {
					return liveSess, true
				}
				return LiveSession{}, false
			},
			LockThread: func(context.Context, string) (func(), error) {
				// First gate must already have released (closing st) before we
				// acquire the thread lock for systemError retirement.
				<-firstReleased
				return func() {}, nil
			},
			BeginStoreWork: func(context.Context) (func(), bool) {
				n := gateCalls.Add(1)
				if n == 1 {
					// Closing st inside the release callback proves the first
					// store read (CountItems) runs strictly BEFORE release;
					// releasing early fails CountItems with "database is closed".
					return func() {
						_ = st.Close()
						close(firstReleased)
					}, true
				}
				return nil, false
			},
		})

		_, err = svc.reconcileSession(context.Background(), threadID, liveSess)
		if !errors.Is(err, sentinelShutdown) {
			if err != nil && strings.Contains(err.Error(), "database is closed") {
				t.Fatalf("store read or retirement touched closed SQLite outside BeginStoreWork gate: %v", err)
			}
			t.Fatalf("reconcileSession err = %v, want sentinelShutdown", err)
		}
		if gateCalls.Load() != 2 {
			t.Fatalf("BeginStoreWork calls = %d, want 2 (post-probe count + retirement)", gateCalls.Load())
		}
	})
}
