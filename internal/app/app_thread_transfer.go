package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"

	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtransfer"
	"agent-overflow/internal/transferclient"
	"agent-overflow/internal/transferwire"
	"agent-overflow/internal/transport"
)

// ThreadTransferIntent is a public challenge, not authority to resume a thread.
// The source keeps the activation secret until its retirement is durable.
type ThreadTransferIntent struct {
	OperationID          string `json:"operationId"`
	SourceBackendID      string `json:"sourceBackendId"`
	DestinationBackendID string `json:"destinationBackendId"`
	SourceThreadID       string `json:"sourceThreadId"`
	TargetThreadID       string `json:"targetThreadId"`
	Kind                 string `json:"kind"`
	Provider             string `json:"provider"`
	RuntimeMode          string `json:"runtimeMode"`
	IncludeWorkspace     bool   `json:"includeWorkspace"`
	OwnershipEpoch       int64  `json:"ownershipEpoch"`
	ActivationHash       string `json:"activationHash"`
}

// errAssistantStays refuses a move of an assistant's current thread, before
// the move stops anything (store.ErrAssistantThreadStays refuses its
// transfer row as well). Its code is method_error, the refusal the transfer
// dialog reopens its choices on.
var errAssistantStays = errorsx.Public(transport.ErrCodeMethodError, "This conversation is an assistant, which stays on this computer with its home, memory, loops and watches. Copy it instead: the copy is an ordinary conversation.", nil)

type transferSourceDetails struct {
	DraftMCP         *draftMCPPreferences `json:"draftMcp,omitempty"`
	Provider         string               `json:"provider"`
	RuntimeMode      string               `json:"runtimeMode"`
	IncludeWorkspace bool                 `json:"includeWorkspace"`
}

type transferDestinationDetails struct {
	Intent        ThreadTransferIntent `json:"intent"`
	ProjectID     string               `json:"projectId"`
	WorkspacePath string               `json:"workspacePath"`
	Branch        string               `json:"branch"`
	Grant         string               `json:"grant"`
}

// BeginThreadTransfer reserves the idle source. The caller supplies a stable
// operation ID so a lost response can retry without creating another copy.
//
//ao:scope threads:operate
//ao:remote
func (a *App) BeginThreadTransfer(ctx context.Context, threadID, operationID, destinationBackendID, kind string, includeWorkspace bool) (ThreadTransferIntent, error) {
	return a.beginThreadTransfer(ctx, threadID, operationID, destinationBackendID, kind, includeWorkspace, nil)
}

// BeginDraftProjectTransfer copies a draft through the durable transfer journal.
// Completion consumes its exact source snapshot without retiring the worktree.
//
//ao:scope threads:operate
//ao:remote
func (a *App) BeginDraftProjectTransfer(ctx context.Context, threadID, operationID, destinationBackendID string, snapshot DraftSnapshot) (ThreadTransferIntent, error) {
	draft, err := encodeThreadDraft(threadID, snapshot)
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	draft.UpdatedAt = 0
	return a.beginThreadTransfer(ctx, threadID, operationID, destinationBackendID, "copy", false, &draft)
}

func (a *App) beginThreadTransfer(ctx context.Context, threadID, operationID, destinationBackendID, kind string, includeWorkspace bool, draft *store.ThreadDraft) (ThreadTransferIntent, error) {
	release, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return ThreadTransferIntent{}, admitErr
	}
	defer release()

	if !entityid.Valid(operationID) || !entityid.Valid(destinationBackendID) || (kind != "move" && kind != "copy") {
		return ThreadTransferIntent{}, errors.New("Choose Move or Copy and a connected destination computer.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	if err := a.transfers.available(); err != nil {
		return ThreadTransferIntent{}, err
	}
	backendID, _ := a.backendIdentity()
	if destinationBackendID == backendID {
		return ThreadTransferIntent{}, errors.New("Choose another computer for this transfer.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	if a.backends != nil {
		if err := a.backends.CheckPeerProtocol(ctx, destinationBackendID); err != nil {
			if mismatch, ok := transport.AsProtocolMismatch(err); ok {
				return ThreadTransferIntent{}, errorsx.Public("protocol_mismatch", mismatch.Error(), mismatch)
			}
		}
	}
	// A paused assistant's thread neither moves nor is copied; refused before
	// a move's stops below change anything.
	if _, err := a.admitPersonOperation(ctx, threadID); err != nil {
		return ThreadTransferIntent{}, err
	}
	// Check operation-id conflicts/retries, thread existence, access, and
	// eligibility BEFORE a move cancels remote commands or settles agent
	// requests, then re-verify under the thread and mutation locks below.
	if intent, found, err := a.checkExistingTransfer(operationID, threadID, destinationBackendID, kind, includeWorkspace, draft); err != nil || found {
		return intent, err
	}
	preThread, err := a.store.GetThread(threadID)
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	if includeWorkspace && preThread.ProjectID == "" {
		// A thread outside every project runs in its assistant's home,
		// which stays on this computer: there is no workspace to carry.
		return ThreadTransferIntent{}, errorsx.Public(transport.ErrCodeMethodError, "This conversation has no project workspace to include. Transfer it without workspace changes.", nil)
	}
	if err := a.store.CheckThreadExecutionAccess(preThread); err != nil {
		return ThreadTransferIntent{}, err
	}
	// A move takes the conversation away from the computer that owns its
	// remote commands; stop them before fencing the thread. A copy leaves
	// the original in place and waits for them like any other pending work.
	// Stopping them is the move's first effect, so from there the fence is
	// recorded whether or not the caller still waits.
	if kind == "move" {
		// An assistant stays on this computer, so its current thread does
		// not move. Refused before the stops below change anything; the
		// store refuses the transfer row as well.
		if _, found, err := a.store.GetStandingAgent(threadID); err != nil {
			return ThreadTransferIntent{}, err
		} else if found {
			return ThreadTransferIntent{}, errAssistantStays
		}
		// Reject ineligible or busy threads (unsupported provider, workflow
		// mode, active turn, open terminal, etc.) before cancelling remote
		// commands or settling agent requests; remote watches and open
		// outgoing thread requests are exempted here because move cleanup
		// stops both next.
		if err := a.checkMovePreflightIdle(preThread); err != nil {
			return ThreadTransferIntent{}, err
		}
		ctx = context.WithoutCancel(ctx)
		// Work whose stop could not be delivered does not hold the move: a
		// command's cancel is owed to its computer, and an ask's scratch
		// thread is swept at that computer's next boot. It is logged before a
		// store failure returns, which may come with it.
		undelivered, err := a.cancelThreadRemoteCommands(ctx, threadID, false)
		if undelivered != nil {
			log.Printf("transfer: move thread %s: %v", threadID, undelivered)
		}
		if err != nil {
			return ThreadTransferIntent{}, err
		}
		// The thread stops being answerable here, so open receipts against it
		// settle and the requests it made are cancelled. The receipts stay on
		// this computer and their callers collect them as usual.
		undelivered, err = a.stopThreadRequestsForMovedThread(ctx, threadID, a.threadRequestDestinationName(destinationBackendID))
		if undelivered != nil {
			log.Printf("transfer: move thread %s: %v", threadID, undelivered)
		}
		if err != nil {
			return ThreadTransferIntent{}, err
		}
	}
	unlock, err := a.threadLocks().LockCtx(ctx, threadID)
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	defer unlock()
	if intent, found, err := a.checkExistingTransfer(operationID, threadID, destinationBackendID, kind, includeWorkspace, draft); err != nil || found {
		return intent, err
	}
	// Freeze ordinary edits and queue admission while recording the fence.
	// They intentionally do not wait for sends/reverts on the action lock.
	unlockMutations, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	defer unlockMutations()
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	if err := a.store.CheckThreadExecutionAccess(thread); err != nil {
		return ThreadTransferIntent{}, err
	}
	if err := a.checkTransferIdle(thread); err != nil {
		return ThreadTransferIntent{}, err
	}
	if draft != nil {
		if err := a.store.CheckUnsentDraft(threadID); err != nil {
			return ThreadTransferIntent{}, err
		}
		current, _, err := a.store.GetThreadDraft(threadID)
		if err != nil {
			return ThreadTransferIntent{}, err
		}
		current.UpdatedAt = 0
		if current != *draft {
			return ThreadTransferIntent{}, errors.New("The draft changed while switching projects. Try again.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
		}
	}
	details := transferSourceDetails{Provider: thread.Provider, RuntimeMode: thread.RuntimeMode, IncludeWorkspace: includeWorkspace}
	if draft != nil {
		preferences := a.draftMCPPreferences(threadID)
		details.DraftMCP = &preferences
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	secret, hash, err := newTransferSecret()
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	private, err := json.Marshal(threadtransfer.SourceData{ActivationSecret: secret, Details: encoded, DraftToConsume: draft})
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	row, err := a.store.CreateThreadTransfer(store.ThreadTransfer{ID: operationID, ThreadID: threadID, PeerBackendID: destinationBackendID, Kind: kind, Direction: "outgoing", ActivationHash: hash, PrivateState: private})
	if err != nil {
		return ThreadTransferIntent{}, err
	}
	a.transfers.wake(row.ID)
	a.emit(threadTransferChannel.With(row))
	return a.transferIntent(row, details), nil
}

func (a *App) checkExistingTransfer(operationID, threadID, destinationBackendID, kind string, includeWorkspace bool, draft *store.ThreadDraft) (ThreadTransferIntent, bool, error) {
	previous, err := a.store.GetThreadTransfer(operationID)
	if errors.Is(err, store.ErrNotFound) {
		return ThreadTransferIntent{}, false, nil
	}
	if err != nil {
		return ThreadTransferIntent{}, false, err
	}
	var data threadtransfer.SourceData
	var details transferSourceDetails
	if previous.ThreadID != threadID || previous.PeerBackendID != destinationBackendID || previous.Kind != kind || previous.Direction != "outgoing" ||
		json.Unmarshal(previous.PrivateState, &data) != nil || json.Unmarshal(data.Details, &details) != nil || details.IncludeWorkspace != includeWorkspace || !reflect.DeepEqual(data.DraftToConsume, draft) {
		return ThreadTransferIntent{}, false, errors.New("This transfer ID already belongs to a different request.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	return a.transferIntent(previous, details), true, nil
}

func (a *App) transferIntent(row store.ThreadTransfer, details transferSourceDetails) ThreadTransferIntent {
	backendID, _ := a.backendIdentity()
	return ThreadTransferIntent{OperationID: row.ID, SourceBackendID: backendID, DestinationBackendID: row.PeerBackendID, SourceThreadID: row.ThreadID, TargetThreadID: row.TargetThreadID, Kind: row.Kind, Provider: details.Provider, RuntimeMode: details.RuntimeMode, IncludeWorkspace: details.IncludeWorkspace, OwnershipEpoch: row.OwnershipEpoch, ActivationHash: row.ActivationHash}
}

// CreateThreadTransferOffer authorizes only one incoming conversation into the
// selected local project. The returned one-operation grant is private: do not
// persist it in frontend preferences, log it, or attach it to status events.
//
//ao:scope threads:operate
//ao:route selected
//ao:remote
func (a *App) CreateThreadTransferOffer(ctx context.Context, intent ThreadTransferIntent, projectID, workspacePath, branch string) (transferclient.Offer, error) {
	release, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return transferclient.Offer{}, admitErr
	}
	defer release()

	if err := a.transfers.available(); err != nil {
		return transferclient.Offer{}, err
	}
	backendID, _ := a.backendIdentity()
	if intent.DestinationBackendID != backendID || !entityid.Valid(intent.SourceBackendID) || intent.SourceBackendID == backendID || !entityid.Valid(intent.OperationID) ||
		intent.SourceThreadID == "" || intent.TargetThreadID == "" || !transferwire.ValidDigest(intent.ActivationHash) || (intent.Kind != "move" && intent.Kind != "copy") ||
		(intent.Provider != "codex" && intent.Provider != "claude" && intent.Provider != "agy") || (intent.Kind == "move" && intent.SourceThreadID != intent.TargetThreadID) || (intent.Kind == "copy" && intent.SourceThreadID == intent.TargetThreadID) {
		return transferclient.Offer{}, errors.New("The transfer request does not match this computer.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	mode, err := threadmode.ParseRuntime(intent.RuntimeMode)
	if err != nil {
		return transferclient.Offer{}, err
	}
	if err := a.requireAutonomy(ctx, string(mode)); err != nil {
		return transferclient.Offer{}, err
	}
	if intent.IncludeWorkspace {
		if err := a.requireScope(ctx, transport.ScopeGitOperate, "Create the transferred workspace"); err != nil {
			return transferclient.Offer{}, err
		}
	}
	project, err := a.store.GetProject(projectID)
	if err != nil {
		return transferclient.Offer{}, err
	}
	defaultWorkspace, defaultBranch := workspacePath == "", branch == ""
	if intent.IncludeWorkspace {
		if branch == "" {
			branch = "conversation-" + intent.OperationID[:8]
		}
		if err := gitops.ValidateBranchName(branch); err != nil {
			return transferclient.Offer{}, err
		}
		if workspacePath == "" {
			workspacePath, err = a.defaultWorktreePath(project.Path, branch)
			if err != nil {
				return transferclient.Offer{}, err
			}
		}
	}
	if workspacePath == "" {
		workspacePath = project.Path
	}
	if !filepath.IsAbs(workspacePath) {
		return transferclient.Offer{}, errors.New("Choose an absolute destination workspace path.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	workspacePath = filepath.Clean(workspacePath)
	if !intent.IncludeWorkspace && workspacePath != filepath.Clean(project.Path) {
		// Existing linked worktrees are checked through Git, not path prefixes.
		if err := a.validateTransferCheckout(ctx, project.Path, workspacePath); err != nil {
			return transferclient.Offer{}, err
		}
	}
	unlock, err := a.threadLocks().LockCtx(ctx, intent.TargetThreadID)
	if err != nil {
		return transferclient.Offer{}, err
	}
	defer unlock()
	details := transferDestinationDetails{Intent: intent, ProjectID: projectID, WorkspacePath: workspacePath, Branch: branch}
	if row, err := a.store.GetThreadTransfer(intent.OperationID); err == nil {
		var data threadtransfer.DestinationData
		var previous transferDestinationDetails
		if row.Direction != "incoming" || json.Unmarshal(row.PrivateState, &data) != nil || json.Unmarshal(data.Details, &previous) != nil {
			return transferclient.Offer{}, errors.New("This transfer ID is already in use.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
		}
		details.Grant = previous.Grant
		if defaultWorkspace {
			details.WorkspacePath = previous.WorkspacePath
		}
		if defaultBranch {
			details.Branch = previous.Branch
		}
		if details != previous {
			return transferclient.Offer{}, errors.New("This transfer already names a different destination.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
		}
		return a.makeTransferOffer(row, details.Grant)
	} else if !errors.Is(err, store.ErrNotFound) {
		return transferclient.Offer{}, err
	}
	grant, hash, err := newTransferSecret()
	if err != nil {
		return transferclient.Offer{}, err
	}
	details.Grant = grant
	encoded, err := json.Marshal(details)
	if err != nil {
		return transferclient.Offer{}, err
	}
	private, err := json.Marshal(threadtransfer.DestinationData{GrantHash: hash, Details: encoded})
	if err != nil {
		return transferclient.Offer{}, err
	}
	row, err := a.store.CreateThreadTransfer(store.ThreadTransfer{ID: intent.OperationID, ThreadID: intent.TargetThreadID, TargetThreadID: intent.TargetThreadID, PeerBackendID: intent.SourceBackendID, ProjectID: projectID, Kind: intent.Kind, Direction: "incoming", OwnershipEpoch: intent.OwnershipEpoch, ActivationHash: intent.ActivationHash, PrivateState: private})
	if err != nil {
		return transferclient.Offer{}, err
	}
	a.emit(threadTransferChannel.With(row))
	return a.makeTransferOffer(row, grant)
}

func (a *App) makeTransferOffer(row store.ThreadTransfer, grant string) (transferclient.Offer, error) {
	_, endpoint, fingerprint, err := a.pairingPageURL("")
	if err != nil {
		return transferclient.Offer{}, err
	}
	backendID, _ := a.backendIdentity()
	offer := transferclient.Offer{Version: transferwire.Version, OwnershipEpoch: row.OwnershipEpoch, BackendID: backendID, OperationID: row.ID, Endpoint: endpoint, CertFingerprint: fingerprint, Grant: grant, SpawnInstructions: true}
	client, err := transferclient.New(offer, a.dialComputer)
	if err != nil {
		return transferclient.Offer{}, err
	}
	client.Close()
	return offer, nil
}

// BindThreadTransferDestination accepts the destination offer once. Transfer
// work then belongs to the host and continues when the frontend disconnects.
//
//ao:scope threads:operate
//ao:remote
func (a *App) BindThreadTransferDestination(ctx context.Context, threadID string, offer transferclient.Offer) (store.ThreadTransfer, error) {
	release, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return store.ThreadTransfer{}, admitErr
	}
	defer release()

	if err := a.transfers.available(); err != nil {
		return store.ThreadTransfer{}, err
	}
	row, err := a.store.GetThreadTransfer(offer.OperationID)
	if err != nil {
		return row, err
	}
	if row.ThreadID != threadID || row.Direction != "outgoing" || row.PeerBackendID != offer.BackendID || row.OwnershipEpoch != offer.OwnershipEpoch {
		return row, errors.New("The destination offer belongs to another transfer.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	if a.backends != nil {
		if err := a.backends.CheckPeerProtocol(ctx, offer.BackendID); err != nil {
			if mismatch, ok := transport.AsProtocolMismatch(err); ok {
				return row, errorsx.Public("protocol_mismatch", mismatch.Error(), mismatch)
			}
		}
	}
	if err := a.refuseTransferDroppingInstructions(threadID, offer); err != nil {
		return row, err
	}
	client, err := transferclient.New(offer, a.dialComputer)
	if err != nil {
		return row, err
	}
	client.Close()
	encoded, err := json.Marshal(offer)
	if err != nil {
		return row, err
	}
	row, err = a.store.BindThreadTransferPeer(row.ID, encoded)
	if err == nil {
		a.transfers.wake(row.ID)
		a.emit(threadTransferChannel.With(row))
	}
	return row, err
}

// refuseTransferDroppingInstructions refuses a destination that would drop
// the instructions a spawn gave the thread: a computer from before them
// reads the manifest's thread without that field and keeps nothing of it.
// The refusal comes before any byte is uploaded or the source is retired.
// The sub-thread level needs no such check, because a transferred thread
// keeps none (store.CommitIncomingThreadTransfer).
func (a *App) refuseTransferDroppingInstructions(threadID string, offer transferclient.Offer) error {
	if offer.SpawnInstructions {
		return nil
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return err
	}
	if thread.SpawnInstructions == "" {
		return nil
	}
	name := a.threadRequestDestinationName(offer.BackendID)
	if name == "" {
		name = "The destination computer"
	}
	return errorsx.Public(transport.ErrCodeMethodError, fmt.Sprintf(
		"%s runs an older version that would drop the instructions this conversation's spawn added to its system prompt. Update it first, then transfer the conversation again.", name), nil)
}

// RetryThreadTransfer wakes a durable operation without minting another copy.
//
//ao:scope threads:operate
//ao:route selected
func (a *App) RetryThreadTransfer(operationID string) error {
	release, admitErr := a.workAdmission.begin(a.lifeCtx())
	if admitErr != nil {
		return admitErr
	}
	defer release()

	if err := a.transfers.available(); err != nil {
		return err
	}
	if _, err := a.store.GetThreadTransfer(operationID); err != nil {
		return err
	}
	a.transfers.wake(operationID)
	return nil
}

// DiscardUnpreparedThreadTransfer removes an orphaned destination offer. After
// preparation, only the source can decide whether retirement already occurred.
//
//ao:scope threads:operate
//ao:route selected
func (a *App) DiscardUnpreparedThreadTransfer(ctx context.Context, operationID string) error {
	release, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return admitErr
	}
	defer release()

	if err := a.transfers.available(); err != nil {
		return err
	}
	if err := a.transfers.live.Load().destination.DiscardUnprepared(ctx, operationID); err != nil {
		return err
	}
	row, err := a.store.GetThreadTransfer(operationID)
	if err != nil {
		return err
	}
	a.emit(threadTransferChannel.With(row))
	return nil
}

// CancelThreadTransfer keeps the source fenced until the destination confirms
// it cannot activate. A committed move can only finish, never reopen its source.
//
//ao:scope threads:operate
func (a *App) CancelThreadTransfer(threadID, operationID string) error {
	release, admitErr := a.workAdmission.begin(a.lifeCtx())
	if admitErr != nil {
		return admitErr
	}
	defer release()

	if err := a.transfers.available(); err != nil {
		return err
	}
	row, err := a.store.GetThreadTransfer(operationID)
	if err != nil {
		return err
	}
	if row.ThreadID != threadID || row.Direction != "outgoing" {
		return errors.New("Cancel this transfer from its source computer.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	row, err = a.store.RequestThreadTransferCancellation(operationID)
	if err != nil {
		return err
	}
	a.transfers.wake(operationID)
	a.emit(threadTransferChannel.With(row))
	return nil
}

func newTransferSecret() (string, string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", "", err
	}
	hash := sha256.Sum256(secret)
	return base64.RawURLEncoding.EncodeToString(secret), hex.EncodeToString(hash[:]), nil
}
