package workflowhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	workflowrunner "agent-overflow/internal/workflow/runner"
)

// The contract between the computer that owns a workflow run and the paired
// computer one of its elements is placed on. It carries one element's work,
// never the run: no engine.RunRequest, store row, filesystem path or profile
// secret crosses. The destination resolves its own project (by verified
// repository ID), accounts, commands, secrets and runtime mode, and builds
// the element's prompt with its own paths.

// Element kinds a dispatch can carry.
const (
	RemoteElementPhase = "phase"
	RemoteElementUnit  = "unit"
	RemoteElementJoin  = "join"
)

// RemoteDispatchRequest is one element sent to another computer. DispatchID
// is persisted on the sending computer before the request is sent; the
// destination keys its receipt by it and by the authenticated caller, so a
// repeat is answered with the receipt it already holds.
type RemoteDispatchRequest struct {
	DispatchID   string        `json:"dispatchId"`
	RepositoryID string        `json:"repositoryId"`
	InputCommit  string        `json:"inputCommit"`
	Origin       RemoteOrigin  `json:"origin"`
	Element      RemoteElement `json:"element"`
}

// RemoteOrigin attributes the work on the destination. It is display only.
type RemoteOrigin struct {
	RunID      string `json:"runId"`
	WorkflowID string `json:"workflowId"`
	PhaseID    string `json:"phaseId"`
	Attempt    int    `json:"attempt"`
	UnitID     string `json:"unitId,omitempty"`
	UnitTry    int    `json:"unitTry,omitempty"`
}

// RemoteElement is the work: the frozen definition fragment, the values the
// engine resolved for it, and the context blocks its prompt renders.
type RemoteElement struct {
	Kind string `json:"kind"`
	// WorkflowID and WorkflowInputs are what a unit's declarations resolve
	// against (def.ResolveUnitDeclarations reads the workflow's inputs).
	WorkflowID     string                  `json:"workflowId"`
	WorkflowInputs map[string]def.Variable `json:"workflowInputs,omitempty"`
	Phase          def.Phase               `json:"phase"`
	Unit           *def.Unit               `json:"unit,omitempty"`
	UnitIndex      int                     `json:"unitIndex,omitempty"`
	Vars           map[string]any          `json:"vars,omitempty"`
	Feedback       *engine.Feedback        `json:"feedback,omitempty"`
	Guidance       []engine.GuidanceEntry  `json:"guidance,omitempty"`
	Goals          RemoteGoals             `json:"goals"`
	Memory         string                  `json:"memory,omitempty"`
	// Artifacts are the workflow outputs declared `artifact: true` that this
	// element's envelope sources, for the destination to capture.
	Artifacts []RemoteArtifactOutput `json:"artifacts,omitempty"`
	// UnitBranches are a join's unit heads, which the destination makes
	// branches of so the join merges them there. The `units` binding names
	// them by the branch names the destination creates.
	UnitBranches []RemoteUnitBranch `json:"unitBranches,omitempty"`
}

// RemoteArtifactOutput is one artifact workflow output: its name, and the
// `<phase>.<output>` reference its file path is read from.
type RemoteArtifactOutput struct {
	Name string `json:"name"`
	From string `json:"from"`
}

// RemoteUnitBranch is one unit's committed result a join consolidates.
type RemoteUnitBranch struct {
	UnitID string `json:"unitId"`
	Head   string `json:"head"`
}

// RemoteGoals is workflowrunner.GoalChain on the wire.
type RemoteGoals struct {
	Links          []RemoteGoalLink `json:"links,omitempty"`
	NonGoals       []string         `json:"nonGoals,omitempty"`
	WorkflowID     string           `json:"workflowId,omitempty"`
	RootNonGoals   []string         `json:"rootNonGoals,omitempty"`
	RootWorkflowID string           `json:"rootWorkflowId,omitempty"`
}

type RemoteGoalLink struct {
	RunID      string `json:"runId"`
	WorkflowID string `json:"workflowId"`
	Goal       string `json:"goal"`
	Root       bool   `json:"root,omitempty"`
	Current    bool   `json:"current,omitempty"`
}

func remoteGoalsFrom(chain workflowrunner.GoalChain) RemoteGoals {
	goals := RemoteGoals{NonGoals: chain.NonGoals, WorkflowID: chain.WorkflowID,
		RootNonGoals: chain.RootNonGoals, RootWorkflowID: chain.RootWorkflowID}
	for _, link := range chain.Links {
		goals.Links = append(goals.Links, RemoteGoalLink{RunID: link.RunID, WorkflowID: link.WorkflowID,
			Goal: link.Goal, Root: link.Root, Current: link.Current})
	}
	return goals
}

// GoalChain converts the wire form back.
func (g RemoteGoals) GoalChain() workflowrunner.GoalChain {
	chain := workflowrunner.GoalChain{NonGoals: g.NonGoals, WorkflowID: g.WorkflowID,
		RootNonGoals: g.RootNonGoals, RootWorkflowID: g.RootWorkflowID}
	for _, link := range g.Links {
		chain.Links = append(chain.Links, workflowrunner.GoalLink{RunID: link.RunID, WorkflowID: link.WorkflowID,
			Goal: link.Goal, Root: link.Root, Current: link.Current})
	}
	return chain
}

// RemoteDispatchReply answers a dispatch: either the receipt the destination
// holds for it, or, before any receipt exists, the committed input it lacks.
type RemoteDispatchReply struct {
	Receipt *RemoteReceipt `json:"receipt,omitempty"`
	// NeedObjects lists commits the destination holds, for the sender to
	// build a pack of the input commit's missing history against.
	NeedObjects *RemoteNeedObjects `json:"needObjects,omitempty"`
}

type RemoteNeedObjects struct {
	Haves []string `json:"haves"`
}

// Remote receipt states, as the destination reports them.
const (
	RemoteReceiptAccepted = "accepted"
	RemoteReceiptRunning  = "running"
	RemoteReceiptFinished = "finished"
	RemoteReceiptStopped  = "stopped"
)

// RemoteReceipt is the destination's record of one dispatch.
type RemoteReceipt struct {
	DispatchID string `json:"dispatchId"`
	// Known is false for a dispatch ID this caller never had accepted there.
	Known    bool   `json:"known"`
	State    string `json:"state,omitempty"`
	ThreadID string `json:"threadId,omitempty"`
	// FeedbackRendered reports that the element's prompt, with the feedback
	// and guidance the dispatch carried, reached a provider there.
	FeedbackRendered bool `json:"feedbackRendered,omitempty"`
	// Outcome, Narrative, OutputCommit and Artifacts are set once State is
	// finished.
	Outcome      *RemoteOutcome   `json:"outcome,omitempty"`
	Narrative    string           `json:"narrative,omitempty"`
	OutputCommit string           `json:"outputCommit,omitempty"`
	Artifacts    []RemoteArtifact `json:"artifacts,omitempty"`
	// Usage is what the element's turns spent there, grouped by model and
	// day, so the run's budget here counts it.
	Usage []RemoteUsage `json:"usage,omitempty"`
}

// RemoteUsage is one group of an element's provider usage.
type RemoteUsage struct {
	Day                      int64   `json:"day"`
	Model                    string  `json:"model"`
	CostSource               string  `json:"costSource"`
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CacheReadInputTokens     int64   `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64   `json:"cacheCreationInputTokens"`
	ReasoningOutputTokens    int64   `json:"reasoningOutputTokens"`
	CostUSD                  float64 `json:"costUsd"`
}

// Terminal reports whether the receipt holds its final answer.
func (r RemoteReceipt) Terminal() bool {
	return r.State == RemoteReceiptFinished || r.State == RemoteReceiptStopped
}

// RemoteOutcome is engine.Outcome without the destination's usage scope, which
// names a row of that computer's store.
type RemoteOutcome struct {
	Kind     engine.OutcomeKind `json:"kind"`
	Envelope json.RawMessage    `json:"envelope,omitempty"`
	Detail   string             `json:"detail,omitempty"`
}

// RemoteArtifact is one captured artifact a finished receipt offers.
type RemoteArtifact struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// RemoteFailure classifies a failed peer call by what the caller may assume.
type RemoteFailure int

const (
	// RemoteNotSent: the destination certainly did not receive the call
	// (offline, unpaired, refused before sending).
	RemoteNotSent RemoteFailure = iota + 1
	// RemoteUnsupported: the destination predates remote workflow execution.
	RemoteUnsupported
	// RemoteRefused: the destination answered with a refusal.
	RemoteRefused
	// RemoteUnanswered: the call may have reached the destination and its
	// answer was lost.
	RemoteUnanswered
	// RemoteNotPaired: this computer holds no pairing with the destination
	// that can carry the call. Nothing was sent.
	RemoteNotPaired
)

// RemoteCallError is a peer call's failure, classified by the app adapter.
type RemoteCallError struct {
	Kind    RemoteFailure
	Code    string
	Message string
	Err     error
}

func (e *RemoteCallError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "remote workflow call failed"
}

func (e *RemoteCallError) Unwrap() error { return e.Err }

func remoteFailureKind(err error) (RemoteFailure, *RemoteCallError) {
	var call *RemoteCallError
	if errors.As(err, &call) {
		return call.Kind, call
	}
	// An unclassified failure might have been sent.
	return RemoteUnanswered, nil
}

// RemoteCollectResult identifies a dirty checkout kept at collection.
// The destination's filesystem paths stay local.
type RemoteCollectResult struct {
	Branch  string `json:"branch,omitempty"`
	Changes int    `json:"changes,omitempty"`
}

// RemotePeer is how the runner reaches paired computers. `internal/app`
// implements it over the paired RPC surface.
type RemotePeer interface {
	// LocalComputerID is this computer's backend ID. An element placed on it
	// runs here.
	LocalComputerID() string
	// ComputerName is the nickname a person knows the computer by, for
	// messages; it falls back to the ID.
	ComputerName(computerID string) string
	// RepositoryID is the verified repository identity of a project root,
	// empty when the project has none.
	RepositoryID(ctx context.Context, projectPath string) (string, error)
	Dispatch(ctx context.Context, computerID string, request RemoteDispatchRequest) (RemoteDispatchReply, error)
	Status(ctx context.Context, computerID, dispatchID string) (RemoteReceipt, error)
	Stop(ctx context.Context, computerID, dispatchID string) (RemoteReceipt, error)
	// Collect tells the destination the caller adopted a finished receipt,
	// so it may retire the receipt's worktree.
	Collect(ctx context.Context, computerID, dispatchID string) (RemoteCollectResult, error)
	// SendObjects streams a pack of committed objects into the repository
	// with that verified ID on the destination.
	SendObjects(ctx context.Context, computerID, repositoryID string, pack io.Reader) error
	// FetchObjects streams a pack of a finished receipt's output history,
	// built against haves, into the writer.
	FetchObjects(ctx context.Context, computerID, dispatchID string, haves []string, into io.Writer) error
	// FetchArtifact streams one captured artifact.
	FetchArtifact(ctx context.Context, computerID, dispatchID, name string, into io.Writer) (RemoteArtifact, error)
}

// RemoteRequestDigest identifies the work a dispatch asks for: the element's
// definition and values and the commit and repository it runs at. Feedback,
// guidance and attribution are excluded, so a resume that re-sends a dispatch
// with a new resume note asks for the same work. Both computers compute it:
// the destination refuses a different request under a dispatch ID it holds.
func RemoteRequestDigest(request RemoteDispatchRequest) (string, error) {
	stable := struct {
		RepositoryID   string                  `json:"repositoryId"`
		InputCommit    string                  `json:"inputCommit"`
		Kind           string                  `json:"kind"`
		WorkflowID     string                  `json:"workflowId"`
		WorkflowInputs map[string]def.Variable `json:"workflowInputs,omitempty"`
		Phase          def.Phase               `json:"phase"`
		Unit           *def.Unit               `json:"unit,omitempty"`
		UnitIndex      int                     `json:"unitIndex,omitempty"`
		Vars           map[string]any          `json:"vars,omitempty"`
		UnitBranches   []RemoteUnitBranch      `json:"unitBranches,omitempty"`
		Artifacts      []RemoteArtifactOutput  `json:"artifacts,omitempty"`
	}{
		request.RepositoryID, request.InputCommit, request.Element.Kind, request.Element.WorkflowID,
		request.Element.WorkflowInputs, request.Element.Phase, request.Element.Unit, request.Element.UnitIndex,
		request.Element.Vars, request.Element.UnitBranches, request.Element.Artifacts,
	}
	encoded, err := json.Marshal(stable)
	if err != nil {
		return "", fmt.Errorf("digest remote workflow request: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// RemoteDeliveryDigest identifies the feedback and guidance a dispatch's
// prompt carried. A resume that continues a dispatch with different ones
// delivers none of them through it, so it acknowledges none.
func RemoteDeliveryDigest(element RemoteElement) (string, error) {
	encoded, err := json.Marshal(struct {
		Feedback any `json:"feedback,omitempty"`
		Guidance any `json:"guidance,omitempty"`
	}{element.Feedback, element.Guidance})
	if err != nil {
		return "", fmt.Errorf("digest remote workflow delivery: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
