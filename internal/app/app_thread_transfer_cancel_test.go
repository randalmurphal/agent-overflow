package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"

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

	unlock := sync.OnceFunc(source.threadLocks().Lock(thread.ID))
	t.Cleanup(unlock)
	ctx, cancel := context.WithCancel(context.Background())
	operation := uuid.NewString()
	done := make(chan error, 1)
	go func() {
		_, err := source.BeginThreadTransfer(ctx, thread.ID, operation, uuid.NewString(), "move", false)
		done <- err
	}()
	// The commands are stopped (their watch dismissed) before the lock wait.
	waitfor.Until(t, "the move to stop the thread's commands", func() bool {
		watch, err := source.store.GetRemoteWatch(computerID, requestID)
		if err != nil {
			t.Fatal(err)
		}
		return watch.Notification == "dismissed"
	})
	// The cut lands while the move waits on the held lock.
	waitfor.Until(t, "the move to wait on the thread's lock", func() bool { return source.threadLocks().Refs(thread.ID) == 2 })
	cancel()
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

	t.Run("bound_to_a_dedicated_account", func(t *testing.T) {
		t.Parallel()
		source := transferTestBackend(t)
		workspace := testutil.InitGitRepo(t)
		project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
		if err != nil {
			t.Fatal(err)
		}
		thread := store.Thread{
			ID: uuid.NewString(), ProjectID: project.ID, Title: "Bound", Provider: "claude",
			RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
		}
		if err := source.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		ref, _, err := source.store.ThreadAccount(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := source.store.BindThreadAccount(ref, "dedicated"); err != nil {
			t.Fatal(err)
		}
		cID, wID, reqTok, rcptTok := seedPendingWork(t, source, thread.ID)
		if _, err := source.BeginThreadTransfer(context.Background(), thread.ID, uuid.NewString(), uuid.NewString(), "move", false); !errors.Is(err, store.ErrThreadAccountStaysHere) {
			t.Fatalf("moving a bound thread = %v, want %v", err, store.ErrThreadAccountStaysHere)
		}
		assertUntouched(t, source, cID, wID, reqTok, rcptTok)
	})

	// A fork of a bound thread is bound too, so it stays: neither a move nor
	// a copy records a transfer whose snapshot would look for the fork's
	// transcript, which lies only in the account's home.
	t.Run("fork_of_a_bound_thread", func(t *testing.T) {
		t.Parallel()
		source := transferTestBackend(t)
		workspace := testutil.InitGitRepo(t)
		project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
		if err != nil {
			t.Fatal(err)
		}
		thread := store.Thread{
			ID: uuid.NewString(), ProjectID: project.ID, Title: "Bound", Provider: "claude",
			RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
		}
		if err := source.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		if _, err := source.store.BindThreadAccount(thread.ProviderRef(), "dedicated"); err != nil {
			t.Fatal(err)
		}
		insertUserItemWithMeta(t, source.store, thread.ID, "user:0", 0, "first", "")
		live, err := source.store.LiveSession(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		fork := store.BuildForkedThread(thread)
		if err := source.threadApplication().CreatePointerFork(fork, live, store.ForkCut{}); err != nil {
			t.Fatal(err)
		}
		if err := source.store.SetThreadForkResume(fork.ID, "dedicated-home-only", "", ""); err != nil {
			t.Fatal(err)
		}
		refused := func(kind string) {
			t.Helper()
			operationID := uuid.NewString()
			if _, err := source.BeginThreadTransfer(context.Background(), fork.ID, operationID, uuid.NewString(), kind, false); !errors.Is(err, store.ErrThreadAccountStaysHere) {
				t.Fatalf("a %s of a fork of a bound thread = %v, want %v", kind, err, store.ErrThreadAccountStaysHere)
			}
			if _, err := source.store.GetThreadTransfer(operationID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("reading the transfer of a refused %s = %v, want none recorded", kind, err)
			}
		}
		// A copy waits for pending work before the store refuses it, so it
		// goes first, with none.
		refused("copy")
		cID, wID, reqTok, rcptTok := seedPendingWork(t, source, fork.ID)
		refused("move")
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

// TestThreadWithOpenOutboundRequestCopyRefusedMoveSucceeds pins Must-Fix #2:
// an otherwise idle thread with an open outbound ask request is refused for
// "copy" (leaving the request and its receipt untouched), while "move"
// succeeds, cancels the outbound ask via stopThreadRequestsForMovedThread,
// and records the move fence.
func TestThreadWithOpenOutboundRequestCopyRefusedMoveSucceeds(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	source := transferTestBackend(t)
	workspace := testutil.InitGitRepo(t)
	project, err := source.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Source", Path: workspace})
	if err != nil {
		t.Fatal(err)
	}
	caller := store.Thread{
		ID: uuid.NewString(), ProjectID: project.ID, Title: "Caller", Provider: "claude",
		RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
	}
	scratch := store.Thread{
		ID: uuid.NewString(), ProjectID: project.ID, Title: "Scratch", Provider: "claude",
		RuntimeMode: string(provider.RuntimeApprovalRequired), WorkspacePath: workspace, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := source.store.CreateThread(caller); err != nil {
		t.Fatal(err)
	}
	if err := source.store.CreateThread(scratch); err != nil {
		t.Fatal(err)
	}
	reqToken := newThreadRequestToken()
	if err := source.store.InsertThreadRequest(store.ThreadRequest{
		Token: reqToken, CallerThreadID: caller.ID, Kind: store.ThreadRequestAsk,
		TargetThreadID: scratch.ID, State: store.ThreadRequestAccepted, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("InsertThreadRequest: %v", err)
	}
	if _, _, err := source.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: reqToken, OwnerDeviceID: threadReceiptLocalOwner, SourceThreadID: caller.ID,
		Kind: store.ThreadRequestAsk, TargetThreadID: scratch.ID,
	}); err != nil {
		t.Fatalf("AcceptThreadRequestReceipt: %v", err)
	}

	// Copy must refuse while the outbound ask is open, leaving request & receipt untouched.
	if _, err := source.BeginThreadTransfer(context.Background(), caller.ID, uuid.NewString(), uuid.NewString(), "copy", false); err == nil {
		t.Fatal("expected copy of thread with open outbound ask to be refused")
	}
	reqAfterCopy, found, err := source.store.GetThreadRequest(reqToken)
	if err != nil || !found {
		t.Fatalf("GetThreadRequest after copy: found=%v err=%v", found, err)
	}
	if reqAfterCopy.State != store.ThreadRequestAccepted {
		t.Fatalf("request state after refused copy = %q, want accepted", reqAfterCopy.State)
	}
	rcptAfterCopy, found, err := source.store.GetThreadRequestReceipt(reqToken)
	if err != nil || !found {
		t.Fatalf("GetThreadRequestReceipt after copy: found=%v err=%v", found, err)
	}
	if rcptAfterCopy.State != store.ThreadReceiptAccepted {
		t.Fatalf("receipt state after refused copy = %q, want accepted", rcptAfterCopy.State)
	}

	// Move must succeed: preflight allows open requests that move cleanup stops,
	// cancels the outbound ask (settling both receipt and request), and records the fence.
	moveOpID := uuid.NewString()
	if _, err := source.BeginThreadTransfer(context.Background(), caller.ID, moveOpID, uuid.NewString(), "move", false); err != nil {
		t.Fatalf("BeginThreadTransfer(move) failed for thread with open outbound ask: %v", err)
	}
	reqAfterMove, found, err := source.store.GetThreadRequest(reqToken)
	if err != nil || !found {
		t.Fatalf("GetThreadRequest after move: found=%v err=%v", found, err)
	}
	if reqAfterMove.State != store.ThreadRequestCancelled {
		t.Fatalf("request state after move = %q, want cancelled", reqAfterMove.State)
	}
	if row, err := source.store.GetThreadTransfer(moveOpID); err != nil || row.ThreadID != caller.ID || row.Kind != "move" {
		t.Fatalf("transfer row = %+v, %v; want recorded move fence", row, err)
	}
}
