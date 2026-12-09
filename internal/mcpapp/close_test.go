package mcpapp

import (
	"context"
	"errors"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/testutil/waitfor"
)

// Close joins a workspace sign-in and an OAuth poll that wait on the
// backend's lifetime, the sign-in's provider process closed before Close
// returns, and refuses every later sign-in, poll and reload.
func TestCloseJoinsSignInsAndPollsAndRefusesNewOnes(t *testing.T) {
	life, end := context.WithCancel(context.Background())
	t.Cleanup(end)
	errShutdown := errors.New("shutting down")
	processClosed := make(chan struct{})
	service := New(Deps{
		Context:       func() context.Context { return life },
		Reaper:        procutiltest.Reaper(),
		ShutdownError: errShutdown,
		WorkspaceAuthStarter: func(context.Context, string, string, string) (*WorkspaceAuthHandle, error) {
			return &WorkspaceAuthHandle{
				Result: MCPAuthInitResult{AuthURL: "https://example.test/oauth", Provider: "codex", RequiresUserAction: true},
				Wait: func(ctx context.Context) WorkspaceAuthOutcome {
					<-ctx.Done()
					return WorkspaceAuthOutcome{}
				},
				Close: func() error {
					close(processClosed)
					return nil
				},
			}, nil
		},
	})

	if _, err := service.TriggerWorkspaceMcpAuth("codex", t.TempDir(), "linear"); err != nil {
		t.Fatalf("TriggerWorkspaceMcpAuth: %v", err)
	}
	// No live session answers the poll, so it waits out its first interval
	// on the lifetime.
	service.startClaudeMCPOAuthPoll("thread-1", "linear")
	if got := service.work.Members(); got != 2 {
		t.Fatalf("members = %d, want the sign-in's wait and the poll", got)
	}

	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	waitfor.Until(t, "Close to wait on the sign-in and the poll or return", func() bool {
		select {
		case <-closed:
			return true
		default:
			return service.work.Waiting()
		}
	})
	select {
	case <-closed:
		t.Fatal("Close returned while the sign-in and the poll still ran")
	default:
	}
	end()
	waitfor.Until(t, "Close to return once the lifetime ended", func() bool {
		select {
		case <-closed:
			return true
		default:
			return false
		}
	})
	select {
	case <-processClosed:
	default:
		t.Fatal("Close returned before the sign-in closed its provider process")
	}

	if _, err := service.TriggerWorkspaceMcpAuth("codex", t.TempDir(), "github"); !errors.Is(err, errShutdown) {
		t.Fatalf("a sign-in after Close = %v, want the shutdown error", err)
	}
	service.startClaudeMCPOAuthPoll("thread-1", "github")
	service.requestCodexMCPReload("thread-1", "github")
	service.claudeOAuthPollsMu.Lock()
	polls := len(service.claudeOAuthPolls)
	service.claudeOAuthPollsMu.Unlock()
	service.codexReloadsMu.Lock()
	reloads := len(service.codexReloads)
	service.codexReloadsMu.Unlock()
	if polls != 0 || reloads != 0 || service.work.Members() != 0 {
		t.Fatalf("after Close: %d polls, %d reloads, %d members; want none admitted", polls, reloads, service.work.Members())
	}
}
