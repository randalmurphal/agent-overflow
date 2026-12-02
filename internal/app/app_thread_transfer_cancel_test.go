package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"

	"github.com/google/uuid"
)

// A move stops the thread's remote commands before it fences the thread.
// A caller that stops waiting after that, while the move waits for the
// thread's lock, still gets the fence: the commands are not stopped for a
// move that never happened.
func TestThreadMoveCancelledAfterStoppingItsCommandsStillRecordsTheFence(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	source := transferTestBackend(t)
	workspace := testutil.InitGitRepo(t)
	project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
	if err != nil {
		t.Fatal(err)
	}
	thread := store.Thread{ID: uuid.NewString(), ProjectID: project.ID, Title: "Moving", Provider: "claude", RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1}
	if err := source.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	computerID, requestID := uuid.NewString(), uuid.NewString()
	if _, err := source.store.RegisterRemoteWatch(store.RemoteWatch{
		ComputerID: computerID, RequestID: requestID, ThreadID: thread.ID, Fingerprint: strings.Repeat("ab", 32), Label: "build",
		Command: "make", CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}

	unlock := source.threadLocks().Lock(thread.ID)
	ctx, cancel := context.WithCancel(context.Background())
	operation := uuid.NewString()
	done := make(chan error, 1)
	go func() {
		_, err := source.BeginThreadTransfer(ctx, thread.ID, operation, uuid.NewString(), "move", false)
		done <- err
	}()
	// The commands are stopped (their watch dismissed) before the lock wait.
	deadline := time.Now().Add(testutil.WaitBudget(t))
	for {
		watch, err := source.store.GetRemoteWatch(computerID, requestID)
		if err != nil {
			t.Fatal(err)
		}
		if watch.Notification == "dismissed" {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("the move never stopped the thread's commands")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	unlock()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("BeginThreadTransfer did not return")
	}
	if err != nil {
		t.Fatalf("move cancelled after stopping its commands = %v, want the fence recorded", err)
	}
	if row, err := source.store.GetThreadTransfer(operation); err != nil || row.ThreadID != thread.ID || row.Kind != "move" {
		t.Fatalf("transfer row = %+v, %v; want the move's fence", row, err)
	}
}

// TestIneligibleThreadMoveDoesNotCancelRemoteCommandsOrSettleRequests pins C11-c:
// validation (unsupported provider, conflicting operationID, active turn) must
// reject a move BEFORE cancelling remote commands or settling agent requests.
func TestIneligibleThreadMoveDoesNotCancelRemoteCommandsOrSettleRequests(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)

	seedPendingWork := func(t *testing.T, source *App, threadID string) (computerID, watchReqID, reqToken, receiptToken string) {
		t.Helper()
		computerID, watchReqID = uuid.NewString(), uuid.NewString()
		if _, err := source.store.RegisterRemoteWatch(store.RemoteWatch{
			ComputerID: computerID, RequestID: watchReqID, ThreadID: threadID,
			Fingerprint: strings.Repeat("cd", 32), Label: "build", Command: "make", CreatedAt: 1,
		}); err != nil {
			t.Fatalf("RegisterRemoteWatch: %v", err)
		}
		reqToken = uuid.NewString()
		if err := source.store.InsertThreadRequest(store.ThreadRequest{
			Token: reqToken, CallerThreadID: threadID, Kind: store.ThreadRequestSend,
			TargetThreadID: threadID, State: store.ThreadRequestRunning, CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatalf("InsertThreadRequest: %v", err)
		}
		receiptToken = uuid.NewString()
		if _, _, err := source.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
			Token: receiptToken, OwnerDeviceID: "owner-dev", Kind: store.ThreadRequestSend,
			TargetThreadID: threadID, State: store.ThreadRequestRunning, CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatalf("AcceptThreadRequestReceipt: %v", err)
		}
		return computerID, watchReqID, reqToken, receiptToken
	}

	assertUntouched := func(t *testing.T, source *App, computerID, watchReqID, reqToken, receiptToken string) {
		t.Helper()
		watch, err := source.store.GetRemoteWatch(computerID, watchReqID)
		if err != nil {
			t.Fatalf("GetRemoteWatch: %v", err)
		}
		if watch.Notification != "pending" {
			t.Errorf("remote watch notification = %q, want pending (ineligible move must not cancel remote commands)", watch.Notification)
		}
		req, found, err := source.store.GetThreadRequest(reqToken)
		if err != nil || !found {
			t.Fatalf("GetThreadRequest: found=%v err=%v", found, err)
		}
		if req.State != store.ThreadRequestRunning {
			t.Errorf("thread request state = %q, want running (ineligible move must not cancel requests)", req.State)
		}
		rcpt, found, err := source.store.GetThreadRequestReceipt(receiptToken)
		if err != nil || !found {
			t.Fatalf("GetThreadRequestReceipt: found=%v err=%v", found, err)
		}
		if rcpt.State != store.ThreadRequestRunning {
			t.Errorf("thread request receipt state = %q, want running (ineligible move must not settle receipts)", rcpt.State)
		}
	}

	t.Run("unsupported_provider_claude_tui", func(t *testing.T) {
		t.Parallel()
		source := transferTestBackend(t)
		workspace := testutil.InitGitRepo(t)
		project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
		if err != nil {
			t.Fatal(err)
		}
		thread := store.Thread{
			ID: uuid.NewString(), ProjectID: project.ID, Title: "TUI", Provider: "claude-tui",
			RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
		}
		if err := source.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		cID, wID, reqTok, rcptTok := seedPendingWork(t, source, thread.ID)
		if _, err := source.BeginThreadTransfer(context.Background(), thread.ID, uuid.NewString(), uuid.NewString(), "move", false); err == nil {
			t.Fatal("expected unsupported provider move to fail")
		}
		assertUntouched(t, source, cID, wID, reqTok, rcptTok)
	})

	t.Run("conflicting_operation_id", func(t *testing.T) {
		t.Parallel()
		source := transferTestBackend(t)
		workspace := testutil.InitGitRepo(t)
		project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
		if err != nil {
			t.Fatal(err)
		}
		other := store.Thread{
			ID: uuid.NewString(), ProjectID: project.ID, Title: "Other", Provider: "claude",
			RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
		}
		target := store.Thread{
			ID: uuid.NewString(), ProjectID: project.ID, Title: "Target", Provider: "claude",
			RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
		}
		if err := source.store.CreateThread(other); err != nil {
			t.Fatal(err)
		}
		if err := source.store.CreateThread(target); err != nil {
			t.Fatal(err)
		}
		sharedOpID := uuid.NewString()
		if _, err := source.BeginThreadTransfer(context.Background(), other.ID, sharedOpID, uuid.NewString(), "copy", false); err != nil {
			t.Fatalf("seed existing transfer: %v", err)
		}
		cID, wID, reqTok, rcptTok := seedPendingWork(t, source, target.ID)
		if _, err := source.BeginThreadTransfer(context.Background(), target.ID, sharedOpID, uuid.NewString(), "move", false); err == nil {
			t.Fatal("expected conflicting operationID move to fail")
		}
		assertUntouched(t, source, cID, wID, reqTok, rcptTok)
	})

	t.Run("active_turn", func(t *testing.T) {
		t.Parallel()
		source := transferTestBackend(t)
		workspace := testutil.InitGitRepo(t)
		project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
		if err != nil {
			t.Fatal(err)
		}
		thread := store.Thread{
			ID: uuid.NewString(), ProjectID: project.ID, Title: "Busy", Provider: "claude",
			RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
		}
		if err := source.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		if err := source.store.InsertTurn(store.Turn{
			TurnID: uuid.NewString(), ThreadID: thread.ID, TurnIndex: 0, StartedAt: 1,
		}); err != nil {
			t.Fatalf("InsertTurn: %v", err)
		}
		cID, wID, reqTok, rcptTok := seedPendingWork(t, source, thread.ID)
		if _, err := source.BeginThreadTransfer(context.Background(), thread.ID, uuid.NewString(), uuid.NewString(), "move", false); err == nil {
			t.Fatal("expected active-turn move to fail")
		}
		assertUntouched(t, source, cID, wID, reqTok, rcptTok)
	})
}
