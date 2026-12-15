package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/entityid"
)

// ThreadTransfer is the durable coordination record, not a copy of provider
// runtime state. PrivateState is never serialized onto an ordinary status RPC:
// it may hold a one-operation destination grant or the source activation secret.
type ThreadTransfer struct {
	ID               string          `json:"id"`
	ThreadID         string          `json:"threadId"`
	TargetThreadID   string          `json:"targetThreadId"`
	PeerBackendID    string          `json:"peerBackendId"`
	ProjectID        string          `json:"-"` // Destination reservation; never inferred from private app JSON.
	Kind             string          `json:"kind"`
	Direction        string          `json:"direction"`
	Phase            string          `json:"phase"`
	ManifestHash     string          `json:"manifestHash,omitempty"`
	ArchiveSize      int64           `json:"archiveSize,omitempty"`
	ActivationHash   string          `json:"-"`
	PrivateState     json.RawMessage `json:"-"`
	PeerState        json.RawMessage `json:"-"`
	CancelRequested  bool            `json:"cancelRequested,omitempty"`
	NeedsDestination bool            `json:"needsDestination,omitempty"`
	OwnershipEpoch   int64           `json:"ownershipEpoch"`
	Error            string          `json:"error,omitempty"`
	CreatedAt        int64           `json:"createdAt"`
	UpdatedAt        int64           `json:"updatedAt"`
}

const transferColumns = `id, thread_id, target_thread_id, peer_backend_id, kind, direction, phase,
manifest_hash, archive_size, activation_hash, private_state, peer_state, cancel_requested, ownership_epoch, error, created_at, updated_at, project_id`

func scanThreadTransfer(scanner interface{ Scan(...any) error }) (ThreadTransfer, error) {
	var row ThreadTransfer
	var peer []byte
	err := scanner.Scan(&row.ID, &row.ThreadID, &row.TargetThreadID, &row.PeerBackendID, &row.Kind, &row.Direction, &row.Phase,
		&row.ManifestHash, &row.ArchiveSize, &row.ActivationHash, &row.PrivateState, &peer, &row.CancelRequested, &row.OwnershipEpoch, &row.Error, &row.CreatedAt, &row.UpdatedAt, &row.ProjectID)
	row.PeerState = peer
	row.NeedsDestination = row.Direction == "outgoing" && row.Phase == "preparing" && len(peer) == 0
	return row, err
}

func validTransferDigest(value string) bool {
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == value
}

// CreateThreadTransfer is idempotent only for the SAME immutable request. A
// reused operation ID must not authorize another host, conversation or secret.
// The caller holds the thread action lock while proving it is quiescent.
func (s *Store) CreateThreadTransfer(request ThreadTransfer) (_ ThreadTransfer, err error) {
	if !entityid.Valid(request.ID) || !entityid.Valid(request.PeerBackendID) || request.ThreadID == "" || len(request.ThreadID) > 128 ||
		len(request.ProjectID) > 128 || (request.Direction != "incoming" && request.ProjectID != "") ||
		(request.Kind != "move" && request.Kind != "copy") || (request.Direction != "incoming" && request.Direction != "outgoing") ||
		!validTransferDigest(request.ActivationHash) || !json.Valid(request.PrivateState) || len(request.PrivateState) > 1<<20 {
		return ThreadTransfer{}, errors.New("transfer: invalid request")
	}
	if request.TargetThreadID == "" {
		request.TargetThreadID = request.ThreadID
		if request.Direction == "outgoing" && request.Kind == "copy" {
			request.TargetThreadID = entityid.CopiedThread(request.ID)
		}
	}
	if len(request.TargetThreadID) > 128 ||
		((request.Direction == "incoming" || request.Kind == "move") && request.TargetThreadID != request.ThreadID) ||
		(request.Direction == "outgoing" && request.Kind == "copy" && request.TargetThreadID == request.ThreadID) {
		return ThreadTransfer{}, errors.New("transfer: invalid destination conversation identity")
	}
	tx, release, err := s.beginDurableTx(context.Background())
	if err != nil {
		return ThreadTransfer{}, err
	}
	defer release()
	defer rollbackTx(tx, "store: create thread transfer", &err)
	previous, err := scanThreadTransfer(tx.QueryRow(`SELECT `+transferColumns+` FROM thread_transfers WHERE id = ?`, request.ID))
	if err == nil {
		if previous.ThreadID != request.ThreadID || previous.TargetThreadID != request.TargetThreadID || previous.PeerBackendID != request.PeerBackendID || previous.ProjectID != request.ProjectID || previous.Kind != request.Kind || previous.Direction != request.Direction || previous.ActivationHash != request.ActivationHash || !bytes.Equal(previous.PrivateState, request.PrivateState) {
			return ThreadTransfer{}, errors.New("transfer: operation ID already belongs to a different request")
		}
		if (request.Direction == "incoming" || request.OwnershipEpoch != 0) && request.OwnershipEpoch != previous.OwnershipEpoch {
			return ThreadTransfer{}, errors.New("transfer: operation ID already names another ownership epoch")
		}
		return previous, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ThreadTransfer{}, err
	}
	if request.ProjectID != "" {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM projects WHERE id = ?)`, request.ProjectID).Scan(&exists); err != nil {
			return ThreadTransfer{}, err
		}
		if !exists {
			return ThreadTransfer{}, errors.New("The destination project is no longer available. Add it again before transferring.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
		}
	}
	accessErr := checkThreadTransferAccess(tx, request.ThreadID)
	if accessErr != nil {
		// An explicitly authorized incoming move may return an old thread,
		// including A → B → C → A. The source must commit its own retirement
		// before destination activation. A copy has a new thread identity;
		// it cannot supersede an ownership tombstone.
		var moved *ThreadTransferError
		if request.Direction != "incoming" || request.Kind != "move" || !errors.As(accessErr, &moved) || !moved.Moved {
			return ThreadTransfer{}, accessErr
		}
	}
	if request.Direction == "outgoing" && request.Kind == "move" {
		if err := refuseAssistantMoveTx(tx, request.ThreadID); err != nil {
			return ThreadTransfer{}, err
		}
	}
	if request.Direction == "outgoing" && accessErr == nil {
		// A conversation whose delete has begun is gone to a transfer too:
		// with no transfer in the way, a row owned_threads leaves out is one
		// being deleted. A conversation bound to a dedicated account stays
		// here with its account.
		var gone bool
		var accountID string
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM threads WHERE id = ?1)
		    AND NOT EXISTS(SELECT 1 FROM owned_threads WHERE id = ?1),
		    COALESCE((SELECT account_id FROM threads WHERE id = ?1), '')`, request.ThreadID).Scan(&gone, &accountID); err != nil {
			return ThreadTransfer{}, err
		}
		if gone {
			return ThreadTransfer{}, fmt.Errorf("transfer: conversation %s: %w", request.ThreadID, sql.ErrNoRows)
		}
		if accountID != "" {
			return ThreadTransfer{}, ErrThreadAccountStaysHere
		}
		// A delete's claim fences it as well: the delete verifies no
		// transfer is under way before it commits.
		if err := checkThreadNotDeleting(tx, request.ThreadID); err != nil {
			return ThreadTransfer{}, fmt.Errorf("transfer: conversation %s: %w", request.ThreadID, err)
		}
	}
	if request.Direction == "incoming" && accessErr == nil {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM threads WHERE id = ?)`, request.ThreadID).Scan(&exists); err != nil {
			return ThreadTransfer{}, err
		}
		if exists {
			return ThreadTransfer{}, errors.New("transfer: destination conversation already exists")
		}
	}
	if err := assignTransferEpoch(tx, &request); err != nil {
		return ThreadTransfer{}, err
	}
	request.Phase, request.ManifestHash, request.Error = "preparing", "", ""
	request.ArchiveSize = 0
	request.PeerState = nil
	request.CancelRequested = false
	request.NeedsDestination = request.Direction == "outgoing"
	request.CreatedAt = time.Now().UnixMilli()
	request.UpdatedAt = request.CreatedAt
	_, err = tx.Exec(`INSERT INTO thread_transfers (`+transferColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		request.ID, request.ThreadID, request.TargetThreadID, request.PeerBackendID, request.Kind, request.Direction, request.Phase,
		request.ManifestHash, request.ArchiveSize, request.ActivationHash, []byte(request.PrivateState), nil, false, request.OwnershipEpoch, "", request.CreatedAt, request.UpdatedAt, request.ProjectID)
	if err != nil {
		return ThreadTransfer{}, fmt.Errorf("transfer: begin: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ThreadTransfer{}, err
	}
	return request, nil
}

func (s *Store) GetThreadTransfer(id string) (ThreadTransfer, error) {
	return scanThreadTransfer(s.reader().QueryRow(`SELECT `+transferColumns+` FROM thread_transfers WHERE id = ?`, id))
}

// GetThreadTransferStatus reads one operation without loading its private archive
// or draft metadata. It remains available after it leaves the recent list.
func (s *Store) GetThreadTransferStatus(id string) (ThreadTransfer, error) {
	row, err := scanThreadTransfer(s.reader().QueryRow(`SELECT `+transferStatusColumns+` FROM thread_transfers WHERE id = ?`, id))
	row.PeerState = nil
	return row, err
}

const transferStatusColumns = `id,thread_id,target_thread_id,peer_backend_id,kind,direction,phase,manifest_hash,archive_size,'',x'',CASE WHEN peer_state IS NULL THEN NULL ELSE x'7b7d' END,cancel_requested,ownership_epoch,error,created_at,updated_at,''`

// nextTransferStamp is the updated_at of a write that changes a transfer's
// published status (phase, error, cancellation, offer, archive identity),
// given the stamp the row holds. A status is published after its write
// commits and outside any lock, so two can arrive out of order; a reader
// orders them by updated_at, which therefore rises with every such write even
// inside one millisecond or across a clock step back. A write with no row in
// hand states the same rule in SQL: MAX(now, updated_at + 1).
func nextTransferStamp(previous int64) int64 {
	return max(time.Now().UnixMilli(), previous+1)
}

// ListRecentThreadTransfers contains no private state and bounds both row count
// and query payload. Pending operations sort first so failures remain visible.
func (s *Store) ListRecentThreadTransfers() (_ []ThreadTransfer, err error) {
	rows, err := s.reader().Query(`SELECT ` + transferStatusColumns + ` FROM thread_transfers ORDER BY phase NOT IN ('complete','canceled') DESC,updated_at DESC,id LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows, "store: list recent thread transfers", &err)
	result := make([]ThreadTransfer, 0)
	for rows.Next() {
		row, err := scanThreadTransfer(rows)
		if err != nil {
			return nil, err
		}
		row.PeerState = nil // The query carries only presence, never the offer.
		result = append(result, row)
	}
	return result, rows.Err()
}

// BindThreadTransferPeer records the destination's one-operation offer after
// the frontend has authorized both ends. The source's immutable request and
// activation secret are already durable. Binding is once-only and idempotent,
// so a lost Begin reply cannot redirect an accepted move to another recipient.
func (s *Store) BindThreadTransferPeer(id string, peer json.RawMessage) (_ ThreadTransfer, err error) {
	if !json.Valid(peer) || len(peer) > 1<<20 {
		return ThreadTransfer{}, errors.New("transfer: invalid peer offer")
	}
	tx, release, err := s.beginDurableTx(context.Background())
	if err != nil {
		return ThreadTransfer{}, err
	}
	defer release()
	defer rollbackTx(tx, "store: bind thread transfer peer", &err)
	row, err := scanThreadTransfer(tx.QueryRow(`SELECT `+transferColumns+` FROM thread_transfers WHERE id = ?`, id))
	if err != nil {
		return ThreadTransfer{}, err
	}
	if len(row.PeerState) != 0 {
		if !bytes.Equal(row.PeerState, peer) {
			return ThreadTransfer{}, errors.New("transfer: destination offer is already bound")
		}
		return row, nil
	}
	if row.Direction != "outgoing" || row.Phase != "preparing" {
		return ThreadTransfer{}, errors.New("transfer: this operation cannot accept a destination offer")
	}
	row.PeerState = append(json.RawMessage(nil), peer...)
	row.NeedsDestination = false
	row.UpdatedAt = nextTransferStamp(row.UpdatedAt)
	if _, err := tx.Exec(`UPDATE thread_transfers SET peer_state = ?,updated_at = ? WHERE id = ?`, []byte(peer), row.UpdatedAt, id); err != nil {
		return ThreadTransfer{}, err
	}
	if err := tx.Commit(); err != nil {
		return ThreadTransfer{}, err
	}
	return row, nil
}

// AdvanceThreadTransfer commits a monotonic phase transition. Retries may
// restate the current phase and digest; they cannot erase a commit or change
// the prepared content. Only pre-commit work can be canceled unilaterally.
func (s *Store) AdvanceThreadTransfer(id, phase, manifestHash string) (_ ThreadTransfer, err error) {
	tx, release, err := s.beginDurableTx(context.Background())
	if err != nil {
		return ThreadTransfer{}, err
	}
	defer release()
	defer rollbackTx(tx, "store: advance thread transfer", &err)
	row, err := scanThreadTransfer(tx.QueryRow(`SELECT `+transferColumns+` FROM thread_transfers WHERE id = ?`, id))
	if err != nil {
		return ThreadTransfer{}, err
	}
	if row.ManifestHash != "" && manifestHash != row.ManifestHash {
		return ThreadTransfer{}, errors.New("transfer: prepared content cannot change")
	}
	if row.Direction == "incoming" && (phase == "committed" || phase == "complete" || phase == "canceled") {
		return ThreadTransfer{}, errors.New("transfer: destination completion requires activation and installed history")
	}
	if phase == "committed" && row.CancelRequested {
		return ThreadTransfer{}, errors.New("transfer: cancellation was requested before retirement")
	}
	if phase != "canceled" && !validTransferDigest(manifestHash) {
		return ThreadTransfer{}, errors.New("transfer: missing content digest")
	}
	if row.Phase == phase {
		return row, nil
	}
	allowed := (row.Phase == "preparing" && phase == "prepared") || (row.Phase == "prepared" && phase == "committed") ||
		(row.Phase == "committed" && phase == "complete") || ((row.Phase == "preparing" || row.Phase == "prepared") && phase == "canceled")
	if !allowed {
		return ThreadTransfer{}, fmt.Errorf("transfer: cannot change %s to %s", row.Phase, phase)
	}
	if phase == "complete" {
		if err := consumeTransferredDraft(tx, row); err != nil {
			return ThreadTransfer{}, err
		}
	}
	// A move retires the thread here, and an assistant's home stays on this
	// computer: an assistant's current thread does not move
	// (ErrAssistantThreadStays, refused at the begin as well), and a past
	// thread or a helper arrives as an ordinary thread and stops being one
	// here. Its loops were cancelled when the move began.
	if phase == "committed" && row.Kind == "move" {
		if err := refuseAssistantMoveTx(tx, row.ThreadID); err != nil {
			return ThreadTransfer{}, err
		}
		if _, err := tx.Exec(`DELETE FROM agent_past_threads WHERE thread_id = ?`, row.ThreadID); err != nil {
			return ThreadTransfer{}, err
		}
		if _, err := tx.Exec(`DELETE FROM agent_helpers WHERE thread_id = ?`, row.ThreadID); err != nil {
			return ThreadTransfer{}, err
		}
	}
	row.Phase, row.ManifestHash, row.Error, row.UpdatedAt = phase, manifestHash, "", nextTransferStamp(row.UpdatedAt)
	row.NeedsDestination = phase == "preparing" && row.Direction == "outgoing" && len(row.PeerState) == 0
	_, err = tx.Exec(`UPDATE thread_transfers SET phase = ?, manifest_hash = ?, error = '', updated_at = ? WHERE id = ?`, phase, manifestHash, row.UpdatedAt, id)
	if err != nil {
		return ThreadTransfer{}, err
	}
	if err := tx.Commit(); err != nil {
		return ThreadTransfer{}, err
	}
	return row, nil
}

// ThreadTransferError carries enough identity for a stale client to find the
// operation/new owner. No credential or source-local path belongs in this error.
type ThreadTransferError struct {
	OperationID, BackendID string
	Moved                  bool
}

// ThreadTransferRef is the transport-neutral error boundary. The dispatcher
// supplies fixed user-facing prose instead of exposing wrapped internal errors.
func (e *ThreadTransferError) ThreadTransferRef() (operationID, backendID string, moved bool) {
	return e.OperationID, e.BackendID, e.Moved
}

func (e *ThreadTransferError) Error() string {
	if e.Moved {
		return fmt.Sprintf("This conversation moved to another computer (%s). Transfer: %s", e.BackendID, e.OperationID)
	}
	return fmt.Sprintf("This conversation has a pending transfer (%s). Resume or cancel the transfer before continuing.", e.OperationID)
}

// CheckThreadTransferAccess gates execution under the caller's action lock.
// Move tombstones survive both completion and source history deletion.
func (s *Store) CheckThreadTransferAccess(threadID string) error {
	return checkThreadTransferAccess(s.reader(), threadID)
}

type transferQuerier interface{ QueryRow(string, ...any) *sql.Row }

func checkThreadTransferAccess(q transferQuerier, threadID string) error {
	var id, backend, direction, kind, phase string
	var archiveSize int64
	var draftMove bool
	err := q.QueryRow(`SELECT id, peer_backend_id, direction, kind, phase, archive_size, json_type(private_state, '$.draftToConsume') IS NOT NULL FROM thread_transfers
WHERE thread_id = ? AND phase <> 'canceled'
ORDER BY rowid DESC LIMIT 1`, threadID).Scan(&id, &backend, &direction, &kind, &phase, &archiveSize, &draftMove)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if phase == "complete" && (direction != "outgoing" || kind != "move") {
		return nil
	}
	// A sealed copy has private native identities and immutable archive bytes.
	// Its upload/recovery no longer needs to hold the original conversation.
	if direction == "outgoing" && kind == "copy" && archiveSize > 0 && !draftMove {
		return nil
	}
	return &ThreadTransferError{OperationID: id, BackendID: backend, Moved: direction == "outgoing" && kind == "move" && (phase == "committed" || phase == "complete")}
}

// threadTransferReadableExpr is checkThreadTransferAccess as a SQL
// predicate, for the queries that filter many threads at once instead of
// probing one. alias is the qualified thread-row prefix ("t." or
// "threads.").
//
// `owned_threads` is the weaker rule: it drops a thread this computer gave
// away, and keeps one whose handover is still in flight. Both must agree
// with the probe, so a listing never offers a row a read would refuse;
// TestThreadTransferFilterMatchesTheAccessProbe pins the two together.
func threadTransferReadableExpr(alias string) string {
	return `COALESCE((SELECT CASE
		      WHEN phase = 'complete' AND NOT (direction = 'outgoing' AND kind = 'move') THEN 1
		      WHEN direction = 'outgoing' AND kind = 'copy' AND archive_size > 0 AND json_type(private_state, '$.draftToConsume') IS NULL THEN 1
		      ELSE 0
		    END
		    FROM thread_transfers
		   WHERE thread_transfers.thread_id = ` + alias + `id AND phase <> 'canceled'
		   ORDER BY rowid DESC LIMIT 1), 1) = 1`
}
