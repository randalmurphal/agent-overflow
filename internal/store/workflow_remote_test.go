package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestMigrationV183KeepsExistingRunsOnTheirOwnComputer drives v183 over a run
// written before placement existed: it keeps running where it always ran.
func TestMigrationV183KeepsExistingRunsOnTheirOwnComputer(t *testing.T) {
	db := migrateThrough(t, 182)
	mustExec(t, db, `INSERT INTO work_items (id, project_id, goal, workflow_id, workflow_scope, state, reason, source,
		origin_thread_id, reports_owed, pending_guidance, created_at)
		VALUES ('old-run', 'p', 'goal', 'build', 'project', 'needs-human', 'paused', 'manual', 'thread', 2, '[]', 1)`)
	indexes := func() map[string]string {
		rows, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'work_items' AND sql IS NOT NULL`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		found := map[string]string{}
		for rows.Next() {
			var name, sql string
			if err := rows.Scan(&name, &sql); err != nil {
				t.Fatal(err)
			}
			found[name] = sql
		}
		return found
	}
	before := indexes()
	migrateFrom(t, db, 182)
	after := indexes()
	for name, sql := range before {
		if after[name] != sql {
			t.Errorf("index %s changed or was lost by the rebuild:\nbefore: %s\nafter:  %s", name, sql, after[name])
		}
	}
	var computer, reason, origin, guidance string
	var owed int
	if err := db.QueryRow(`SELECT computer, reason, origin_thread_id, reports_owed, pending_guidance FROM work_items WHERE id = 'old-run'`).
		Scan(&computer, &reason, &origin, &owed, &guidance); err != nil {
		t.Fatal(err)
	}
	if computer != "" || reason != "paused" || origin != "thread" || owed != 2 || guidance != "[]" {
		t.Fatalf("migrated run = computer %q reason %q origin %q owed %d guidance %q", computer, reason, origin, owed, guidance)
	}
	mustExec(t, db, `UPDATE work_items SET reason = 'computer-unavailable' WHERE id = 'old-run'`)
	if _, err := db.Exec(`UPDATE work_items SET reason = 'offline' WHERE id = 'old-run'`); err == nil {
		t.Fatal("a reason outside the vocabulary was accepted")
	}
	for _, table := range []string{"workflow_remote_dispatches", "workflow_remote_receipts"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO workflow_remote_dispatches (dispatch_id, item_id, phase_id, attempt, computer_id, state, created_at, updated_at)
		VALUES ('d', 'old-run', 'build', 1, 'c', 'lost', 1, 1)`); err == nil {
		t.Fatal("a dispatch state outside the vocabulary was accepted")
	}
}

func TestWorkItemComputerRoundTrips(t *testing.T) {
	s := newTestStore(t)
	item := testWorkItem("child", "project-a", "running", 1)
	item.Computer = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
	if err := s.CreateWorkItem(item); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetWorkItem("child")
	if err != nil {
		t.Fatal(err)
	}
	if got.Computer != item.Computer {
		t.Fatalf("computer = %q, want %q", got.Computer, item.Computer)
	}
	summaries, err := s.ListWorkItemSummaries(WorkItemListFilter{ProjectID: "project-a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Computer != item.Computer {
		t.Fatalf("summaries = %+v", summaries)
	}
}

func testDispatch(id string, attempt int, unitID string, unitTry int) WorkflowRemoteDispatch {
	return WorkflowRemoteDispatch{
		DispatchID: id, ItemID: "run", PhaseID: "build", Attempt: attempt,
		UnitID: unitID, UnitTry: unitTry, ComputerID: "computer", InputCommit: strings.Repeat("a", 40),
	}
}

func TestWorkflowRemoteDispatchTransitionsAreCompareAndSet(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.CreateWorkflowRemoteDispatch(testDispatch("d1", 1, "", 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateWorkflowRemoteDispatch(testDispatch("d1", 1, "", 0)); err == nil {
		t.Fatal("a dispatch ID was recorded twice")
	}
	if _, err := s.CreateWorkflowRemoteDispatch(testDispatch("bad", 1, "unit", 0)); err == nil {
		t.Fatal("a unit dispatch without a try was accepted")
	}

	accepted, moved, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchPrepared}, State: WorkflowDispatchAccepted, RemoteThreadID: "remote-thread",
	})
	if err != nil || !moved || accepted.State != WorkflowDispatchAccepted || accepted.RemoteThreadID != "remote-thread" {
		t.Fatalf("accept = %+v moved=%v err=%v", accepted, moved, err)
	}
	// A late acceptance reply for a dispatch already accepted changes nothing.
	again, moved, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchPrepared}, State: WorkflowDispatchAccepted, RemoteThreadID: "other",
	})
	if err != nil || moved || again.RemoteThreadID != "remote-thread" {
		t.Fatalf("stale accept = %+v moved=%v err=%v", again, moved, err)
	}
	outcome := json.RawMessage(`{"kind":"done"}`)
	finished, moved, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchPrepared, WorkflowDispatchAccepted}, State: WorkflowDispatchFinished,
		Outcome: outcome, OutputCommit: strings.Repeat("b", 40),
	})
	if err != nil || !moved || string(finished.Outcome) != string(outcome) || !finished.Live() {
		t.Fatalf("finish = %+v moved=%v err=%v", finished, moved, err)
	}
	owed := true
	stopped, moved, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchPrepared, WorkflowDispatchAccepted}, State: WorkflowDispatchStopped, StopOwed: &owed,
	})
	if err != nil || moved || stopped.State != WorkflowDispatchFinished || stopped.StopOwed {
		t.Fatalf("a stop overwrote a finished dispatch: %+v moved=%v err=%v", stopped, moved, err)
	}
	if _, _, err := s.AdvanceWorkflowRemoteDispatch("missing", WorkflowRemoteDispatchAdvance{From: []string{WorkflowDispatchPrepared}}); !errors.Is(err, ErrWorkflowRemoteDispatchNotFound) {
		t.Fatalf("missing dispatch err = %v", err)
	}

	outstanding, err := s.ListOutstandingWorkflowRemoteDispatches()
	if err != nil || len(outstanding) != 1 || outstanding[0].DispatchID != "d1" {
		t.Fatalf("outstanding = %+v err=%v", outstanding, err)
	}
	usage := []UsageLedgerRow{{CreatedAt: 1, ProjectID: "project", WorkItemID: "run", TurnID: "remote:d1:0",
		Provider: "claude", Model: "m", InputTokens: 10, OutputTokens: 5, CostUSD: 0.5, CostSource: "wire"}}
	// Settling appends the destination's spend in the same transaction, once.
	settled, moved, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchFinished}, State: WorkflowDispatchSettled, CollectOwed: &owed, Usage: usage,
	})
	if err != nil || !moved || !settled.UsageRecorded || !settled.CollectOwed {
		t.Fatalf("settle = %+v moved=%v err=%v", settled, moved, err)
	}
	if _, moved, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchFinished}, State: WorkflowDispatchSettled, Usage: usage,
	}); err != nil || moved {
		t.Fatalf("a second settle moved=%v err=%v", moved, err)
	}
	if recorded, err := s.RecordWorkflowRemoteUsage("d1", usage); err != nil || recorded {
		t.Fatalf("the spend was counted twice: recorded=%v err=%v", recorded, err)
	}
	if rows, err := s.QueryWorkItemUsageDetail("run"); err != nil || len(rows) != 1 || rows[0].InputTokens != 10 {
		t.Fatalf("usage = %+v err=%v", rows, err)
	}
	// The owed collect keeps it outstanding until it is delivered.
	if outstanding, err := s.ListOutstandingWorkflowRemoteDispatches(); err != nil || len(outstanding) != 1 {
		t.Fatalf("the owed collect is not outstanding: %+v err=%v", outstanding, err)
	}
	delivered := false
	if _, _, err := s.AdvanceWorkflowRemoteDispatch("d1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchSettled}, CollectOwed: &delivered,
	}); err != nil {
		t.Fatal(err)
	}
	if outstanding, err := s.ListOutstandingWorkflowRemoteDispatches(); err != nil || len(outstanding) != 0 {
		t.Fatalf("a settled, collected dispatch is outstanding: %+v err=%v", outstanding, err)
	}
	// A stop's spend is counted once too.
	if _, err := s.CreateWorkflowRemoteDispatch(testDispatch("d2", 1, "", 0)); err != nil {
		t.Fatal(err)
	}
	usage[0].TurnID = "remote:d2:0"
	if recorded, err := s.RecordWorkflowRemoteUsage("d2", usage); err != nil || !recorded {
		t.Fatalf("stop spend recorded=%v err=%v", recorded, err)
	}
	if recorded, err := s.RecordWorkflowRemoteUsage("d2", usage); err != nil || recorded {
		t.Fatalf("stop spend counted twice: recorded=%v err=%v", recorded, err)
	}
	if many, err := s.ListWorkflowRemoteDispatchesForItems([]string{"run", "other"}); err != nil || len(many) != 2 {
		t.Fatalf("dispatches of the runs = %+v err=%v", many, err)
	}
}

func TestWorkflowRemoteDispatchRebindClaimsOnce(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.CreateWorkflowRemoteDispatch(testDispatch("u1", 2, "alpha", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateWorkflowRemoteDispatch(testDispatch("u0", 1, "alpha", 1)); err != nil {
		t.Fatal(err)
	}
	latest, found, err := s.LatestWorkflowRemoteDispatch("run", "build", "alpha")
	if err != nil || !found || latest.DispatchID != "u0" && latest.DispatchID != "u1" {
		t.Fatalf("latest = %+v found=%v err=%v", latest, found, err)
	}
	if moved, err := s.RebindWorkflowRemoteDispatch("u1", 2, 1, 2, 2); err != nil || !moved {
		t.Fatalf("rebind moved=%v err=%v", moved, err)
	}
	// The second resume holds the stale binding and loses.
	if moved, err := s.RebindWorkflowRemoteDispatch("u1", 2, 1, 2, 3); err != nil || moved {
		t.Fatalf("a stale rebind claimed the dispatch: moved=%v err=%v", moved, err)
	}
	got, err := s.GetWorkflowRemoteDispatch("u1")
	if err != nil || got.UnitTry != 2 {
		t.Fatalf("rebound dispatch = %+v err=%v", got, err)
	}
	if _, _, err := s.AdvanceWorkflowRemoteDispatch("u1", WorkflowRemoteDispatchAdvance{
		From: []string{WorkflowDispatchPrepared}, State: WorkflowDispatchAbandoned,
	}); err != nil {
		t.Fatal(err)
	}
	if moved, err := s.RebindWorkflowRemoteDispatch("u1", 2, 2, 2, 3); err != nil || moved {
		t.Fatalf("an abandoned dispatch was rebound: moved=%v err=%v", moved, err)
	}
	none, found, err := s.LatestWorkflowRemoteDispatch("run", "build", "beta")
	if err != nil || found {
		t.Fatalf("latest of an element never dispatched = %+v found=%v err=%v", none, found, err)
	}
}

func testReceipt(device, dispatch, digest string) WorkflowRemoteReceipt {
	return WorkflowRemoteReceipt{
		CallerDeviceID: device, DispatchID: dispatch, RequestDigest: digest, ProjectID: "project",
		Origin: json.RawMessage(`{"run":"r"}`), InputCommit: strings.Repeat("c", 40),
	}
}

func TestWorkflowRemoteReceiptIsIdempotentPerCaller(t *testing.T) {
	s := newTestStore(t)
	digest := strings.Repeat("0", 64)
	first, fresh, err := s.AcceptWorkflowRemoteReceipt(testReceipt("device-a", "d1", digest))
	if err != nil || !fresh || first.State != WorkflowReceiptAccepted {
		t.Fatalf("accept = %+v fresh=%v err=%v", first, fresh, err)
	}
	duplicate, fresh, err := s.AcceptWorkflowRemoteReceipt(testReceipt("device-a", "d1", digest))
	if err != nil || fresh || duplicate.CreatedAt != first.CreatedAt {
		t.Fatalf("duplicate = %+v fresh=%v err=%v", duplicate, fresh, err)
	}
	if _, _, err := s.AcceptWorkflowRemoteReceipt(testReceipt("device-a", "d1", strings.Repeat("1", 64))); !errors.Is(err, ErrWorkflowRemoteReceiptConflict) {
		t.Fatalf("a different request under one ID was not refused: %v", err)
	}
	// Another caller's dispatch ID is another receipt; it never reads device-a's.
	if _, fresh, err := s.AcceptWorkflowRemoteReceipt(testReceipt("device-b", "d1", strings.Repeat("1", 64))); err != nil || !fresh {
		t.Fatalf("device-b accept fresh=%v err=%v", fresh, err)
	}
	if _, err := s.GetWorkflowRemoteReceipt("device-c", "d1"); !errors.Is(err, ErrWorkflowRemoteReceiptNotFound) {
		t.Fatalf("an unknown caller read a receipt: %v", err)
	}

	joins := []WorkflowRemoteJoinBranch{{Name: "b-unit-a", Head: strings.Repeat("a", 40)}}
	if started, err := s.StartWorkflowRemoteReceipt("device-a", "d1", "/w", "b", joins); err != nil || !started {
		t.Fatalf("start = %v err=%v", started, err)
	}
	if started, err := s.StartWorkflowRemoteReceipt("device-a", "d1", "/other", "b", nil); err != nil || started {
		t.Fatalf("a second start claimed the receipt: %v err=%v", started, err)
	}
	if err := s.SetWorkflowRemoteReceiptThread("device-a", "d1", "thread"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetWorkflowRemoteReceiptFeedbackRendered("device-a", "d1"); err != nil {
		t.Fatal(err)
	}
	if running, err := s.GetWorkflowRemoteReceipt("device-a", "d1"); err != nil || !running.FeedbackRendered ||
		len(running.JoinBranches) != 1 || running.JoinBranches[0] != joins[0] {
		t.Fatalf("running receipt = %+v err=%v", running, err)
	}
	active, err := s.ListActiveWorkflowRemoteReceipts()
	if err != nil || len(active) != 2 {
		t.Fatalf("active = %+v err=%v", active, err)
	}
	finished, err := s.FinishWorkflowRemoteReceipt("device-a", "d1", WorkflowRemoteReceiptResult{
		State: WorkflowReceiptFinished, Outcome: json.RawMessage(`{"kind":"done"}`), Narrative: "did it",
		OutputCommit: strings.Repeat("d", 40),
	})
	if err != nil || !finished {
		t.Fatalf("finish = %v err=%v", finished, err)
	}
	// A late stop callback does not replace the answer.
	if late, err := s.FinishWorkflowRemoteReceipt("device-a", "d1", WorkflowRemoteReceiptResult{State: WorkflowReceiptStopped}); err != nil || late {
		t.Fatalf("a late finish replaced the answer: %v err=%v", late, err)
	}
	stopped, err := s.RequestWorkflowRemoteReceiptStop("device-a", "d1")
	if err != nil || stopped.StopRequested || stopped.State != WorkflowReceiptFinished || stopped.ThreadID != "thread" {
		t.Fatalf("stop after finish = %+v err=%v", stopped, err)
	}
	if moved, err := s.MarkWorkflowRemoteReceiptCollected("device-a", "d1", 0); err != nil || !moved {
		t.Fatalf("collect moved=%v err=%v", moved, err)
	}
	if moved, err := s.MarkWorkflowRemoteReceiptCollected("device-a", "d1", 0); err != nil || moved {
		t.Fatalf("collected twice: moved=%v err=%v", moved, err)
	}
	// A receipt still running is not collected.
	if moved, err := s.MarkWorkflowRemoteReceiptCollected("device-b", "d1", 0); err != nil || moved {
		t.Fatalf("an active receipt was collected: moved=%v err=%v", moved, err)
	}

	// A stop that arrives before the start wins: the start is refused.
	stoppedEarly, err := s.RequestWorkflowRemoteReceiptStop("device-b", "d1")
	if err != nil || !stoppedEarly.StopRequested {
		t.Fatalf("early stop = %+v err=%v", stoppedEarly, err)
	}
	if started, err := s.StartWorkflowRemoteReceipt("device-b", "d1", "/w", "b", nil); err != nil || started {
		t.Fatalf("a stopped receipt started: %v err=%v", started, err)
	}
}

func TestRestoreLeavesRemoteWorkflowRecordsAlone(t *testing.T) {
	for _, table := range []string{"workflow_remote_dispatches", "workflow_remote_receipts"} {
		if !restoreSkipsTable(table) {
			t.Fatalf("restore copies %s", table)
		}
	}
}
