package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Remote workflow placement records (migration v183). The initiating
// computer's dispatch rows and the destination's receipts are authoritative:
// they are promises between two computers that no provider history can
// reconstruct, so a restore leaves them alone (restoreSkipsTable).

// Dispatch states on the initiating computer.
const (
	// WorkflowDispatchPrepared is written before anything is sent. The
	// destination may or may not hold a receipt for it.
	WorkflowDispatchPrepared = "prepared"
	// WorkflowDispatchAccepted is a dispatch the destination answered with
	// a receipt.
	WorkflowDispatchAccepted = "accepted"
	// WorkflowDispatchFinished holds the destination's outcome, not yet
	// adopted into the run.
	WorkflowDispatchFinished = "finished"
	// WorkflowDispatchSettled is an outcome the run consumed.
	WorkflowDispatchSettled = "settled"
	// WorkflowDispatchStopped is a dispatch the run stopped; the
	// destination's answer to the stop may still be owed (StopOwed).
	WorkflowDispatchStopped = "stopped"
	// WorkflowDispatchAbandoned is a dispatch the destination never
	// accepted and never will: refused before acceptance, or never sent.
	WorkflowDispatchAbandoned = "abandoned"
)

// WorkflowRemoteDispatch is one element sent to another computer.
type WorkflowRemoteDispatch struct {
	DispatchID string `json:"dispatchId"`
	ItemID     string `json:"itemId"`
	PhaseID    string `json:"phaseId"`
	// Attempt and UnitTry name the element attempt the dispatch serves now.
	Attempt         int             `json:"attempt"`
	UnitID          string          `json:"unitId,omitempty"`
	UnitTry         int             `json:"unitTry,omitempty"`
	ComputerID      string          `json:"computerId"`
	State           string          `json:"state"`
	StopOwed        bool            `json:"stopOwed,omitempty"`
	CollectOwed     bool            `json:"collectOwed,omitempty"`
	UsageRecorded   bool            `json:"usageRecorded,omitempty"`
	ProjectID       string          `json:"projectId,omitempty"`
	Provider        string          `json:"provider,omitempty"`
	InputCommit     string          `json:"inputCommit,omitempty"`
	ElementDigest   string          `json:"-"`
	DeliveryDigest  string          `json:"-"`
	OutputCommit    string          `json:"outputCommit,omitempty"`
	RemoteThreadID  string          `json:"remoteThreadId,omitempty"`
	Outcome         json.RawMessage `json:"outcome,omitempty"`
	Detail          string          `json:"detail,omitempty"`
	RetainedBranch  string          `json:"retainedBranch,omitempty"`
	RetainedChanges int             `json:"retainedChanges,omitempty"`
	CreatedAt       int64           `json:"createdAt"`
	UpdatedAt       int64           `json:"updatedAt"`
}

// Live reports whether the destination may still be running the dispatch or
// may still hold an outcome the run has not consumed.
func (d WorkflowRemoteDispatch) Live() bool {
	switch d.State {
	case WorkflowDispatchPrepared, WorkflowDispatchAccepted, WorkflowDispatchFinished:
		return true
	}
	return false
}

var ErrWorkflowRemoteDispatchNotFound = errors.New("workflow remote dispatch not found")

const workflowRemoteDispatchColumns = `dispatch_id, item_id, phase_id, attempt, unit_id, unit_try,
 computer_id, state, stop_owed, collect_owed, usage_recorded, project_id, provider,
 input_commit, element_digest, delivery_digest, output_commit, remote_thread_id, outcome, detail, created_at, updated_at, retained_branch, retained_changes`

func scanWorkflowRemoteDispatch(row interface{ Scan(...any) error }) (WorkflowRemoteDispatch, error) {
	var dispatch WorkflowRemoteDispatch
	var outcome string
	err := row.Scan(&dispatch.DispatchID, &dispatch.ItemID, &dispatch.PhaseID, &dispatch.Attempt,
		&dispatch.UnitID, &dispatch.UnitTry, &dispatch.ComputerID, &dispatch.State, &dispatch.StopOwed,
		&dispatch.CollectOwed, &dispatch.UsageRecorded, &dispatch.ProjectID, &dispatch.Provider, &dispatch.InputCommit, &dispatch.ElementDigest, &dispatch.DeliveryDigest, &dispatch.OutputCommit, &dispatch.RemoteThreadID, &outcome, &dispatch.Detail,
		&dispatch.CreatedAt, &dispatch.UpdatedAt, &dispatch.RetainedBranch, &dispatch.RetainedChanges)
	if err != nil {
		return WorkflowRemoteDispatch{}, err
	}
	if outcome != "" {
		dispatch.Outcome = json.RawMessage(outcome)
	}
	return dispatch, nil
}

func validWorkflowDispatchState(state string) bool {
	switch state {
	case WorkflowDispatchPrepared, WorkflowDispatchAccepted, WorkflowDispatchFinished,
		WorkflowDispatchSettled, WorkflowDispatchStopped, WorkflowDispatchAbandoned:
		return true
	}
	return false
}

// CreateWorkflowRemoteDispatch records a dispatch in the prepared state. It is
// the step that must precede every send of the dispatch.
func (s *Store) CreateWorkflowRemoteDispatch(dispatch WorkflowRemoteDispatch) (WorkflowRemoteDispatch, error) {
	if dispatch.DispatchID == "" || dispatch.ItemID == "" || dispatch.PhaseID == "" || dispatch.Attempt < 1 ||
		dispatch.ComputerID == "" || dispatch.UnitTry < 0 || (dispatch.UnitID == "") != (dispatch.UnitTry == 0) {
		return WorkflowRemoteDispatch{}, errors.New("workflow remote dispatch: invalid element")
	}
	now := time.Now().UnixMilli()
	dispatch.State, dispatch.StopOwed, dispatch.CollectOwed, dispatch.UsageRecorded = WorkflowDispatchPrepared, false, false, false
	dispatch.CreatedAt, dispatch.UpdatedAt = now, now
	dispatch.RetainedBranch, dispatch.RetainedChanges = "", 0
	dispatch.OutputCommit, dispatch.RemoteThreadID, dispatch.Outcome, dispatch.Detail = "", "", nil, ""
	_, err := s.db.Exec(`INSERT INTO workflow_remote_dispatches (`+workflowRemoteDispatchColumns+`)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, ?, ?, ?, '', '', '', '', ?, ?, '', 0)`,
		dispatch.DispatchID, dispatch.ItemID, dispatch.PhaseID, dispatch.Attempt, dispatch.UnitID, dispatch.UnitTry,
		dispatch.ComputerID, dispatch.State, dispatch.ProjectID, dispatch.Provider, dispatch.InputCommit, dispatch.ElementDigest,
		dispatch.DeliveryDigest, now, now)
	if err != nil {
		return WorkflowRemoteDispatch{}, fmt.Errorf("store: create workflow remote dispatch %s: %w", dispatch.DispatchID, err)
	}
	return dispatch, nil
}

func (s *Store) GetWorkflowRemoteDispatch(dispatchID string) (WorkflowRemoteDispatch, error) {
	dispatch, err := scanWorkflowRemoteDispatch(s.reader().QueryRow(
		`SELECT `+workflowRemoteDispatchColumns+` FROM workflow_remote_dispatches WHERE dispatch_id = ?`, dispatchID))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowRemoteDispatch{}, ErrWorkflowRemoteDispatchNotFound
	}
	if err != nil {
		return WorkflowRemoteDispatch{}, fmt.Errorf("store: get workflow remote dispatch %s: %w", dispatchID, err)
	}
	return dispatch, nil
}

// LatestWorkflowRemoteDispatch returns the newest dispatch of one element
// (a phase, or one unit of a phase) across all of its attempts.
func (s *Store) LatestWorkflowRemoteDispatch(itemID, phaseID, unitID string) (WorkflowRemoteDispatch, bool, error) {
	dispatch, err := scanWorkflowRemoteDispatch(s.reader().QueryRow(
		`SELECT `+workflowRemoteDispatchColumns+` FROM workflow_remote_dispatches
 WHERE item_id = ? AND phase_id = ? AND unit_id = ?
 ORDER BY created_at DESC, rowid DESC LIMIT 1`, itemID, phaseID, unitID))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowRemoteDispatch{}, false, nil
	}
	if err != nil {
		return WorkflowRemoteDispatch{}, false, fmt.Errorf("store: latest workflow remote dispatch %s/%s/%s: %w", itemID, phaseID, unitID, err)
	}
	return dispatch, true, nil
}

// ListWorkflowRemoteDispatches returns one run's dispatches, oldest first.
func (s *Store) ListWorkflowRemoteDispatches(itemID string) ([]WorkflowRemoteDispatch, error) {
	return s.queryWorkflowRemoteDispatches(`SELECT `+workflowRemoteDispatchColumns+`
 FROM workflow_remote_dispatches WHERE item_id = ? ORDER BY created_at, rowid`, itemID)
}

// ListWorkflowRemoteDispatchesForItems returns the dispatches of several
// runs, oldest first.
func (s *Store) ListWorkflowRemoteDispatchesForItems(itemIDs []string) ([]WorkflowRemoteDispatch, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	ids, err := json.Marshal(itemIDs)
	if err != nil {
		return nil, err
	}
	return s.queryWorkflowRemoteDispatches(`SELECT `+workflowRemoteDispatchColumns+`
 FROM workflow_remote_dispatches WHERE item_id IN (SELECT value FROM json_each(?)) ORDER BY created_at, rowid`, string(ids))
}

// ListOutstandingWorkflowRemoteDispatches returns every dispatch that still
// owes the destination a status read, a stop or a collect.
func (s *Store) ListOutstandingWorkflowRemoteDispatches() ([]WorkflowRemoteDispatch, error) {
	return s.queryWorkflowRemoteDispatches(`SELECT ` + workflowRemoteDispatchColumns + `
 FROM workflow_remote_dispatches
 WHERE state IN ('prepared','accepted','finished') OR stop_owed = 1 OR collect_owed = 1
 ORDER BY created_at, rowid`)
}

func (s *Store) queryWorkflowRemoteDispatches(query string, args ...any) ([]WorkflowRemoteDispatch, error) {
	rows, err := s.reader().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list workflow remote dispatches: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var dispatches []WorkflowRemoteDispatch
	for rows.Next() {
		dispatch, err := scanWorkflowRemoteDispatch(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan workflow remote dispatch: %w", err)
		}
		dispatches = append(dispatches, dispatch)
	}
	return dispatches, rows.Err()
}

// WorkflowRemoteDispatchAdvance is one compare-and-set transition of a
// dispatch: From lists the states it may leave, and the remaining fields are
// written only when set. Usage is the destination's spend, appended to the
// ledger in the same transaction when this call moves the dispatch and its
// spend was not counted before.
type WorkflowRemoteDispatchAdvance struct {
	From            []string
	State           string
	StopOwed        *bool
	CollectOwed     *bool
	OutputCommit    string
	RemoteThreadID  string
	Outcome         json.RawMessage
	Detail          string
	RetainedBranch  string
	RetainedChanges int
	Usage           []UsageLedgerRow
	// Fence, when set, moves the dispatch only while it still serves that
	// element attempt and unit try, so a settlement for an attempt a resume
	// replaced never settles the dispatch the replacement now serves.
	Fence *WorkflowRemoteDispatchFence
}

// WorkflowRemoteDispatchFence names the element attempt a transition is for.
type WorkflowRemoteDispatchFence struct {
	Attempt int
	UnitTry int
}

// AdvanceWorkflowRemoteDispatch applies advance when the dispatch is in one of
// its From states. It reports the row as it now stands and whether this call
// moved it; a stale caller (a reply for a dispatch another path already
// settled) is told so instead of overwriting the newer state.
func (s *Store) AdvanceWorkflowRemoteDispatch(dispatchID string, advance WorkflowRemoteDispatchAdvance) (WorkflowRemoteDispatch, bool, error) {
	if len(advance.From) == 0 || (advance.State != "" && !validWorkflowDispatchState(advance.State)) {
		return WorkflowRemoteDispatch{}, false, errors.New("workflow remote dispatch: invalid transition")
	}
	for _, state := range advance.From {
		if !validWorkflowDispatchState(state) {
			return WorkflowRemoteDispatch{}, false, errors.New("workflow remote dispatch: invalid transition")
		}
	}
	if len(advance.Outcome) > 0 && !json.Valid(advance.Outcome) {
		return WorkflowRemoteDispatch{}, false, errors.New("workflow remote dispatch: outcome is not JSON")
	}
	from, err := json.Marshal(advance.From)
	if err != nil {
		return WorkflowRemoteDispatch{}, false, err
	}
	fenced, fenceAttempt, fenceTry := 0, 0, 0
	if advance.Fence != nil {
		fenced, fenceAttempt, fenceTry = 1, advance.Fence.Attempt, advance.Fence.UnitTry
	}
	stopOwed, collectOwed := -1, -1
	if advance.StopOwed != nil {
		stopOwed = boolToInt(*advance.StopOwed)
	}
	if advance.CollectOwed != nil {
		collectOwed = boolToInt(*advance.CollectOwed)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return WorkflowRemoteDispatch{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.Exec(`UPDATE workflow_remote_dispatches SET
 state = CASE WHEN ?1 = '' THEN state ELSE ?1 END,
 stop_owed = CASE WHEN ?2 < 0 THEN stop_owed ELSE ?2 END,
 collect_owed = CASE WHEN ?10 < 0 THEN collect_owed ELSE ?10 END,
 output_commit = CASE WHEN ?3 = '' THEN output_commit ELSE ?3 END,
 remote_thread_id = CASE WHEN ?4 = '' THEN remote_thread_id ELSE ?4 END,
 outcome = CASE WHEN ?5 = '' THEN outcome ELSE ?5 END,
 detail = CASE WHEN ?6 = '' THEN detail ELSE ?6 END,
 retained_branch = CASE WHEN ?14 > 0 THEN ?15 ELSE retained_branch END,
 retained_changes = CASE WHEN ?14 > 0 THEN ?14 ELSE retained_changes END,
 updated_at = ?7
 WHERE dispatch_id = ?8 AND state IN (SELECT value FROM json_each(?9))
   AND (?11 = 0 OR (attempt = ?12 AND unit_try = ?13))`,
		advance.State, stopOwed, advance.OutputCommit, advance.RemoteThreadID, jsonText(advance.Outcome),
		advance.Detail, time.Now().UnixMilli(), dispatchID, string(from), collectOwed, fenced, fenceAttempt, fenceTry, advance.RetainedChanges, advance.RetainedBranch)
	if err != nil {
		return WorkflowRemoteDispatch{}, false, fmt.Errorf("store: advance workflow remote dispatch %s: %w", dispatchID, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return WorkflowRemoteDispatch{}, false, err
	}
	if changed == 1 && len(advance.Usage) > 0 {
		if err := recordWorkflowRemoteUsageTx(tx, dispatchID, advance.Usage); err != nil {
			return WorkflowRemoteDispatch{}, false, err
		}
	}
	current, err := scanWorkflowRemoteDispatch(tx.QueryRow(
		`SELECT `+workflowRemoteDispatchColumns+` FROM workflow_remote_dispatches WHERE dispatch_id = ?`, dispatchID))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowRemoteDispatch{}, false, ErrWorkflowRemoteDispatchNotFound
	}
	if err != nil {
		return WorkflowRemoteDispatch{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkflowRemoteDispatch{}, false, err
	}
	return current, changed == 1, nil
}

// recordWorkflowRemoteUsageTx appends a dispatch's spend once.
func recordWorkflowRemoteUsageTx(tx *sql.Tx, dispatchID string, rows []UsageLedgerRow) error {
	result, err := tx.Exec(`UPDATE workflow_remote_dispatches SET usage_recorded = 1
 WHERE dispatch_id = ? AND usage_recorded = 0`, dispatchID)
	if err != nil {
		return fmt.Errorf("store: record workflow remote usage %s: %w", dispatchID, err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return err
	}
	return appendUsageTx(tx, rows)
}

// RecordWorkflowRemoteUsage counts a dispatch's spend against its run once,
// whatever state the dispatch is in. It reports whether this call counted it.
func (s *Store) RecordWorkflowRemoteUsage(dispatchID string, rows []UsageLedgerRow) (recorded bool, err error) {
	if len(rows) == 0 {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var already bool
	if err := tx.QueryRow(`SELECT usage_recorded FROM workflow_remote_dispatches WHERE dispatch_id = ?`, dispatchID).Scan(&already); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrWorkflowRemoteDispatchNotFound
		}
		return false, err
	}
	if already {
		return false, nil
	}
	if err := recordWorkflowRemoteUsageTx(tx, dispatchID, rows); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RebindWorkflowRemoteDispatch moves a live dispatch from the element attempt
// it served to the attempt that continues it. It refuses (false) when the
// dispatch is no longer live or no longer serves the expected attempt, so two
// resumes cannot both claim it.
func (s *Store) RebindWorkflowRemoteDispatch(dispatchID string, fromAttempt, fromTry, attempt, unitTry int) (bool, error) {
	result, err := s.db.Exec(`UPDATE workflow_remote_dispatches SET attempt = ?, unit_try = ?, updated_at = ?
 WHERE dispatch_id = ? AND attempt = ? AND unit_try = ? AND state IN ('prepared','accepted','finished')`,
		attempt, unitTry, time.Now().UnixMilli(), dispatchID, fromAttempt, fromTry)
	if err != nil {
		return false, fmt.Errorf("store: rebind workflow remote dispatch %s: %w", dispatchID, err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// Receipt states on the destination.
const (
	WorkflowReceiptAccepted = "accepted"
	WorkflowReceiptRunning  = "running"
	WorkflowReceiptFinished = "finished"
	WorkflowReceiptStopped  = "stopped"
)

// WorkflowRemoteReceipt is the destination's acceptance of one dispatch.
type WorkflowRemoteReceipt struct {
	CallerDeviceID string          `json:"-"`
	DispatchID     string          `json:"dispatchId"`
	RequestDigest  string          `json:"-"`
	ProjectID      string          `json:"projectId"`
	Origin         json.RawMessage `json:"origin,omitempty"`
	InputCommit    string          `json:"inputCommit"`
	WorktreePath   string          `json:"-"`
	Branch         string          `json:"branch,omitempty"`
	// JoinBranches are the exact branches the receipt made for a join's units.
	JoinBranches     []WorkflowRemoteJoinBranch `json:"-"`
	State            string                     `json:"state"`
	StopRequested    bool                       `json:"stopRequested,omitempty"`
	ThreadID         string                     `json:"threadId,omitempty"`
	FeedbackRendered bool                       `json:"feedbackRendered,omitempty"`
	Outcome          json.RawMessage            `json:"outcome,omitempty"`
	Narrative        string                     `json:"narrative,omitempty"`
	OutputCommit     string                     `json:"outputCommit,omitempty"`
	Artifacts        json.RawMessage            `json:"artifacts,omitempty"`
	Collected        bool                       `json:"collected,omitempty"`
	RetainedChanges  int                        `json:"retainedChanges,omitempty"`
	CreatedAt        int64                      `json:"createdAt"`
	UpdatedAt        int64                      `json:"updatedAt"`
}

// WorkflowRemoteJoinBranch is one branch a receipt made at a unit's head.
type WorkflowRemoteJoinBranch struct {
	Name string `json:"name"`
	Head string `json:"head"`
}

// Tombstone reports a receipt that records only a stop which arrived before
// its dispatch: it holds no request, ran nothing and has nothing to retire.
func (r WorkflowRemoteReceipt) Tombstone() bool { return r.RequestDigest == "" }

// Terminal reports whether the receipt holds its final answer.
func (r WorkflowRemoteReceipt) Terminal() bool {
	return r.State == WorkflowReceiptFinished || r.State == WorkflowReceiptStopped
}

var (
	ErrWorkflowRemoteReceiptNotFound = errors.New("workflow remote receipt not found")
	// ErrWorkflowRemoteReceiptConflict is a dispatch ID this caller already
	// used for a different request.
	ErrWorkflowRemoteReceiptConflict = errors.New("workflow remote dispatch ID already belongs to another request")
)

// WorkflowRemoteNarrativeLimit bounds the narrative a receipt keeps.
const WorkflowRemoteNarrativeLimit = 256 << 10

const workflowRemoteReceiptColumns = `caller_device_id, dispatch_id, request_digest, project_id, origin,
 input_commit, worktree_path, branch, join_branches, state, stop_requested, thread_id, feedback_rendered, outcome, narrative,
 output_commit, artifacts, collected, created_at, updated_at, retained_changes`

func scanWorkflowRemoteReceipt(row interface{ Scan(...any) error }) (WorkflowRemoteReceipt, error) {
	var receipt WorkflowRemoteReceipt
	var origin, outcome, artifacts, joins string
	err := row.Scan(&receipt.CallerDeviceID, &receipt.DispatchID, &receipt.RequestDigest, &receipt.ProjectID,
		&origin, &receipt.InputCommit, &receipt.WorktreePath, &receipt.Branch, &joins, &receipt.State,
		&receipt.StopRequested, &receipt.ThreadID, &receipt.FeedbackRendered, &outcome, &receipt.Narrative, &receipt.OutputCommit,
		&artifacts, &receipt.Collected, &receipt.CreatedAt, &receipt.UpdatedAt, &receipt.RetainedChanges)
	if err != nil {
		return WorkflowRemoteReceipt{}, err
	}
	if joins != "" {
		if err := json.Unmarshal([]byte(joins), &receipt.JoinBranches); err != nil {
			return WorkflowRemoteReceipt{}, fmt.Errorf("decode the join branches of receipt %s: %w", receipt.DispatchID, err)
		}
	}
	for _, field := range []struct {
		text   string
		target *json.RawMessage
	}{{origin, &receipt.Origin}, {outcome, &receipt.Outcome}, {artifacts, &receipt.Artifacts}} {
		if field.text != "" {
			*field.target = json.RawMessage(field.text)
		}
	}
	return receipt, nil
}

// AcceptWorkflowRemoteReceipt durably claims a dispatch ID for its caller
// before anything runs. A matching retry returns the existing receipt with
// fresh false, whatever state it reached; a different request under the same
// ID is ErrWorkflowRemoteReceiptConflict.
func (s *Store) AcceptWorkflowRemoteReceipt(receipt WorkflowRemoteReceipt) (WorkflowRemoteReceipt, bool, error) {
	if strings.TrimSpace(receipt.CallerDeviceID) == "" || len(receipt.CallerDeviceID) > 128 ||
		receipt.DispatchID == "" || len(receipt.DispatchID) > 64 || !validTransferDigest(receipt.RequestDigest) ||
		receipt.ProjectID == "" || receipt.InputCommit == "" ||
		(len(receipt.Origin) > 0 && !json.Valid(receipt.Origin)) {
		return WorkflowRemoteReceipt{}, false, errors.New("workflow remote receipt: invalid request")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return WorkflowRemoteReceipt{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	previous, err := scanWorkflowRemoteReceipt(tx.QueryRow(`SELECT `+workflowRemoteReceiptColumns+`
 FROM workflow_remote_receipts WHERE caller_device_id = ? AND dispatch_id = ?`, receipt.CallerDeviceID, receipt.DispatchID))
	if err == nil {
		if previous.Tombstone() {
			// The caller stopped this dispatch before it arrived.
			return previous, false, nil
		}
		if previous.RequestDigest != receipt.RequestDigest {
			return WorkflowRemoteReceipt{}, false, ErrWorkflowRemoteReceiptConflict
		}
		return previous, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return WorkflowRemoteReceipt{}, false, err
	}
	now := time.Now().UnixMilli()
	receipt.State, receipt.CreatedAt, receipt.UpdatedAt = WorkflowReceiptAccepted, now, now
	receipt.WorktreePath, receipt.Branch, receipt.ThreadID, receipt.Narrative, receipt.OutputCommit = "", "", "", "", ""
	receipt.RetainedChanges = 0
	receipt.Outcome, receipt.Artifacts, receipt.StopRequested, receipt.Collected = nil, nil, false, false
	receipt.JoinBranches, receipt.FeedbackRendered = nil, false
	_, err = tx.Exec(`INSERT INTO workflow_remote_receipts (`+workflowRemoteReceiptColumns+`)
 VALUES (?, ?, ?, ?, ?, ?, '', '', '', ?, 0, '', 0, '', '', '', '', 0, ?, ?, 0)`,
		receipt.CallerDeviceID, receipt.DispatchID, receipt.RequestDigest, receipt.ProjectID, jsonText(receipt.Origin),
		receipt.InputCommit, receipt.State, now, now)
	if err != nil {
		return WorkflowRemoteReceipt{}, false, fmt.Errorf("store: accept workflow remote receipt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return WorkflowRemoteReceipt{}, false, err
	}
	return receipt, true, nil
}

func (s *Store) GetWorkflowRemoteReceipt(callerDeviceID, dispatchID string) (WorkflowRemoteReceipt, error) {
	receipt, err := scanWorkflowRemoteReceipt(s.reader().QueryRow(`SELECT `+workflowRemoteReceiptColumns+`
 FROM workflow_remote_receipts WHERE caller_device_id = ? AND dispatch_id = ?`, callerDeviceID, dispatchID))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowRemoteReceipt{}, ErrWorkflowRemoteReceiptNotFound
	}
	if err != nil {
		return WorkflowRemoteReceipt{}, fmt.Errorf("store: get workflow remote receipt %s: %w", dispatchID, err)
	}
	return receipt, nil
}

// ListActiveWorkflowRemoteReceipts returns every receipt whose execution has
// not reached a final answer, for boot recovery.
func (s *Store) ListActiveWorkflowRemoteReceipts() ([]WorkflowRemoteReceipt, error) {
	rows, err := s.reader().Query(`SELECT ` + workflowRemoteReceiptColumns + `
 FROM workflow_remote_receipts WHERE state IN ('accepted','running') ORDER BY created_at, rowid`)
	if err != nil {
		return nil, fmt.Errorf("store: list active workflow remote receipts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var receipts []WorkflowRemoteReceipt
	for rows.Next() {
		receipt, err := scanWorkflowRemoteReceipt(rows)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

// StartWorkflowRemoteReceipt records the workspace and join branches an
// accepted receipt will make, before it makes them, and moves it to running.
// It reports false when the receipt already left the accepted state (a stop
// arrived first, or another start won).
func (s *Store) StartWorkflowRemoteReceipt(callerDeviceID, dispatchID, worktreePath, branch string, joins []WorkflowRemoteJoinBranch) (bool, error) {
	encoded := ""
	if len(joins) > 0 {
		raw, err := json.Marshal(joins)
		if err != nil {
			return false, err
		}
		encoded = string(raw)
	}
	result, err := s.db.Exec(`UPDATE workflow_remote_receipts SET state = 'running', worktree_path = ?, branch = ?, join_branches = ?, updated_at = ?
 WHERE caller_device_id = ? AND dispatch_id = ? AND state = 'accepted' AND stop_requested = 0`,
		worktreePath, branch, encoded, time.Now().UnixMilli(), callerDeviceID, dispatchID)
	if err != nil {
		return false, fmt.Errorf("store: start workflow remote receipt %s: %w", dispatchID, err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// RecordWorkflowRemoteStopTombstone records that the caller stopped a
// dispatch this computer never received, so the dispatch, should it arrive
// later, runs nothing. A receipt already there is returned unchanged.
func (s *Store) RecordWorkflowRemoteStopTombstone(callerDeviceID, dispatchID string) (WorkflowRemoteReceipt, error) {
	if strings.TrimSpace(callerDeviceID) == "" || len(callerDeviceID) > 128 || dispatchID == "" || len(dispatchID) > 64 {
		return WorkflowRemoteReceipt{}, errors.New("workflow remote receipt: invalid stop")
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.Exec(`INSERT INTO workflow_remote_receipts (`+workflowRemoteReceiptColumns+`)
 VALUES (?, ?, '', '', '', '', '', '', '', 'stopped', 1, '', 0, '', '', '', '', 1, ?, ?, 0)
 ON CONFLICT(caller_device_id, dispatch_id) DO NOTHING`, callerDeviceID, dispatchID, now, now); err != nil {
		return WorkflowRemoteReceipt{}, fmt.Errorf("store: record workflow remote stop %s: %w", dispatchID, err)
	}
	return s.GetWorkflowRemoteReceipt(callerDeviceID, dispatchID)
}

// SetWorkflowRemoteReceiptThread records the thread a running receipt's turn
// occupies, so a status read can name it.
func (s *Store) SetWorkflowRemoteReceiptThread(callerDeviceID, dispatchID, threadID string) error {
	_, err := s.db.Exec(`UPDATE workflow_remote_receipts SET thread_id = ?, updated_at = ?
 WHERE caller_device_id = ? AND dispatch_id = ? AND state IN ('accepted','running')`,
		threadID, time.Now().UnixMilli(), callerDeviceID, dispatchID)
	if err != nil {
		return fmt.Errorf("store: record workflow remote receipt thread %s: %w", dispatchID, err)
	}
	return nil
}

// SetWorkflowRemoteReceiptFeedbackRendered records that a running receipt's
// prompt, with the feedback it carried, reached a provider.
func (s *Store) SetWorkflowRemoteReceiptFeedbackRendered(callerDeviceID, dispatchID string) error {
	_, err := s.db.Exec(`UPDATE workflow_remote_receipts SET feedback_rendered = 1, updated_at = ?
 WHERE caller_device_id = ? AND dispatch_id = ? AND state IN ('accepted','running') AND feedback_rendered = 0`,
		time.Now().UnixMilli(), callerDeviceID, dispatchID)
	if err != nil {
		return fmt.Errorf("store: record workflow remote receipt feedback %s: %w", dispatchID, err)
	}
	return nil
}

// RequestWorkflowRemoteReceiptStop marks a stop. It reports the receipt as it
// now stands. A receipt that already holds its answer keeps it.
func (s *Store) RequestWorkflowRemoteReceiptStop(callerDeviceID, dispatchID string) (WorkflowRemoteReceipt, error) {
	if _, err := s.db.Exec(`UPDATE workflow_remote_receipts SET stop_requested = 1, updated_at = ?
 WHERE caller_device_id = ? AND dispatch_id = ? AND state IN ('accepted','running')`,
		time.Now().UnixMilli(), callerDeviceID, dispatchID); err != nil {
		return WorkflowRemoteReceipt{}, fmt.Errorf("store: stop workflow remote receipt %s: %w", dispatchID, err)
	}
	return s.GetWorkflowRemoteReceipt(callerDeviceID, dispatchID)
}

// WorkflowRemoteReceiptResult is a receipt's final answer.
type WorkflowRemoteReceiptResult struct {
	State        string
	Outcome      json.RawMessage
	Narrative    string
	OutputCommit string
	Artifacts    json.RawMessage
}

// FinishWorkflowRemoteReceipt writes a receipt's final answer once. A second
// finish of the same receipt is a no-op reporting false, so a late callback
// cannot replace the answer a status read may already have returned.
func (s *Store) FinishWorkflowRemoteReceipt(callerDeviceID, dispatchID string, result WorkflowRemoteReceiptResult) (bool, error) {
	if result.State != WorkflowReceiptFinished && result.State != WorkflowReceiptStopped {
		return false, errors.New("workflow remote receipt: invalid final state")
	}
	if (len(result.Outcome) > 0 && !json.Valid(result.Outcome)) || (len(result.Artifacts) > 0 && !json.Valid(result.Artifacts)) {
		return false, errors.New("workflow remote receipt: result is not JSON")
	}
	narrative := result.Narrative
	if len(narrative) > WorkflowRemoteNarrativeLimit {
		narrative = narrative[len(narrative)-WorkflowRemoteNarrativeLimit:]
	}
	outcome, err := s.db.Exec(`UPDATE workflow_remote_receipts SET state = ?, outcome = ?, narrative = ?, output_commit = ?,
 artifacts = ?, updated_at = ? WHERE caller_device_id = ? AND dispatch_id = ? AND state IN ('accepted','running')`,
		result.State, jsonText(result.Outcome), narrative, result.OutputCommit, jsonText(result.Artifacts),
		time.Now().UnixMilli(), callerDeviceID, dispatchID)
	if err != nil {
		return false, fmt.Errorf("store: finish workflow remote receipt %s: %w", dispatchID, err)
	}
	changed, err := outcome.RowsAffected()
	return changed == 1, err
}

// MarkWorkflowRemoteReceiptCollected records that a final receipt's
// workspace was retired after its caller took the answer. The caller marks it
// only once the cleanup is done, so a cleanup a crash interrupted runs again.
func (s *Store) MarkWorkflowRemoteReceiptCollected(callerDeviceID, dispatchID string, retainedChanges int) (bool, error) {
	result, err := s.db.Exec(`UPDATE workflow_remote_receipts SET collected = 1, retained_changes = ?, updated_at = ?
 WHERE caller_device_id = ? AND dispatch_id = ? AND state IN ('finished','stopped') AND collected = 0`,
		retainedChanges, time.Now().UnixMilli(), callerDeviceID, dispatchID)
	if err != nil {
		return false, fmt.Errorf("store: collect workflow remote receipt %s: %w", dispatchID, err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}
