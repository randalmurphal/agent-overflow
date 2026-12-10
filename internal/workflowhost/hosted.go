package workflowhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	workflowrunner "agent-overflow/internal/workflow/runner"
	"agent-overflow/internal/worktreesetup"
)

// Hosted execution: the destination half of remote placement.
//
// A paired computer sends one element of its run here. The element runs
// through the same start path as local work, so it gets this computer's
// provider driver, session admission, tool supervision, reliability profile
// and envelope validation. What differs is that the run is not here: there
// is no work item, no engine and no run tree, so the workspace is the
// receipt's own worktree, the prompt's ancestry is what the sender rendered,
// the thread is recorded on the receipt, and the engine-side effects
// (feedback acknowledgement, campaign memory, artifact capture into a run,
// unit worktree retirement) belong to the sending computer, which receives
// the outcome and applies them to its own run.

// HostedItemPrefix prefixes the item id of a hosted element's key, so its
// attempt files and usage attribution can never collide with a local run.
const HostedItemPrefix = "remote-"

// HostedItemID is the item id a hosted element runs under. It names the
// calling device as well as the dispatch: dispatch IDs are chosen by callers,
// so two callers' elements must never share attempt files, narrative,
// artifacts or usage.
func HostedItemID(callerDeviceID, dispatchID string) string {
	sum := sha256.Sum256([]byte(callerDeviceID))
	return HostedItemPrefix + hex.EncodeToString(sum[:16]) + "-" + dispatchID
}

// HostedElement is one element a paired computer sent here, resolved against
// this computer: its project, and the worktree cut at the input commit.
type HostedElement struct {
	CallerDeviceID string
	DispatchID     string
	ProjectID      string
	Element        RemoteElement
	Workspace      PreparedWorkspace
	// OnThread records the thread the element's turn runs on.
	OnThread func(threadID string) error
	// OnRendered records that the element's prompt, and any feedback it
	// carried, reached a provider session.
	OnRendered func()
}

// hostedElement is the runner's own view of a hosted start, held for the
// length of Start.
type hostedElement struct {
	workspace  PreparedWorkspace
	prompt     workflowrunner.PromptContext
	onThread   func(string) error
	onRendered func()
	rendered   sync.Once
}

// markRendered records, once, that the element's prompt reached a provider.
func (h *hostedElement) markRendered() { h.rendered.Do(h.onRendered) }

// HostedKey is the key a hosted element runs under.
func HostedKey(callerDeviceID, dispatchID string, element RemoteElement) (engine.RunKey, error) {
	if strings.TrimSpace(callerDeviceID) == "" {
		return engine.RunKey{}, errors.New("a remote element arrived without its calling device")
	}
	key := engine.RunKey{ItemID: HostedItemID(callerDeviceID, dispatchID), PhaseID: element.Phase.ID, Attempt: 1}
	switch element.Kind {
	case RemoteElementPhase:
	case RemoteElementUnit, RemoteElementJoin:
		if element.Unit == nil || strings.TrimSpace(element.Unit.ID) == "" {
			return engine.RunKey{}, errors.New("a remote unit arrived without its definition")
		}
		key.UnitID = element.Unit.ID
	default:
		return engine.RunKey{}, fmt.Errorf("unknown remote element kind %q", element.Kind)
	}
	return key, nil
}

// HostedNarrativePath is where a hosted element's account is written.
func (r *Runner) HostedNarrativePath(callerDeviceID, dispatchID string, element RemoteElement) (string, error) {
	key, err := HostedKey(callerDeviceID, dispatchID, element)
	if err != nil {
		return "", err
	}
	if key.UnitID == "" {
		return workflowrunner.NarrativePath(r.dataRoot, key.ItemID, key.PhaseID, key.Attempt)
	}
	return workflowrunner.UnitNarrativePath(r.dataRoot, key.ItemID, key.PhaseID, key.Attempt, key.UnitID, 1)
}

// StartHosted runs one hosted element. complete receives exactly one outcome,
// as it would for local work. A refusal before anything ran is returned.
func (r *Runner) StartHosted(ctx context.Context, element HostedElement, complete func(engine.Outcome)) error {
	key, err := HostedKey(element.CallerDeviceID, element.DispatchID, element.Element)
	if err != nil {
		return errors.Join(engine.ErrWiringFailed, err)
	}
	if element.OnThread == nil || element.OnRendered == nil || strings.TrimSpace(element.Workspace.Path) == "" {
		return errors.New("a hosted phase or unit needs a workspace, a thread recorder and a feedback recorder")
	}
	if len(element.Element.Phase.Grants) > 0 {
		return errors.Join(engine.ErrWiringFailed, errors.New(
			"grants are scoped to the run on the sending computer and cannot be held here"))
	}
	request := hostedRequest(key, element)
	hosted := &hostedElement{
		workspace: element.Workspace, onThread: element.OnThread, onRendered: element.OnRendered,
		prompt: workflowrunner.PromptContext{
			Goals: element.Element.Goals.GoalChain(), Memory: workflowrunner.MemoryDigest(element.Element.Memory),
			EnvelopeMemory: true,
		},
	}
	runKey := workflowRunKey(key)
	r.mu.Lock()
	if _, exists := r.hosted[runKey]; exists {
		r.mu.Unlock()
		return fmt.Errorf("%s is already starting on this computer", runKey)
	}
	r.hosted[runKey] = hosted
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.hosted, runKey)
		r.mu.Unlock()
	}()
	return r.Start(ctx, request, func() {}, complete)
}

// hostedRequest is the local request a hosted element runs as. It never
// crosses the wire: the sender's request stays on the sender.
func hostedRequest(key engine.RunKey, element HostedElement) engine.RunRequest {
	remote := element.Element
	request := engine.RunRequest{
		Key:  key,
		Item: store.WorkItem{ID: key.ItemID, ProjectID: element.ProjectID, WorkflowID: remote.WorkflowID},
		Workflow: def.Workflow{
			ID: remote.WorkflowID, Inputs: remote.WorkflowInputs, Phases: []def.Phase{remote.Phase},
		},
		WorkspaceNeed: def.WorkspaceWorktree,
		Phase:         remote.Phase, Vars: remote.Vars, Feedback: remote.Feedback, Guidance: remote.Guidance,
		Launch: engine.FreshTurn(),
	}
	if key.UnitID != "" {
		unit := *remote.Unit
		request.Unit, request.UnitIndex, request.UnitAttempt = &unit, remote.UnitIndex, 1
		request.UnitKind = engine.UnitWork
		if remote.Kind == RemoteElementJoin {
			request.UnitKind = engine.UnitJoin
		}
	}
	return request
}

// hostedFor reports the hosted start key belongs to, nil for local work.
func (r *Runner) hostedFor(key engine.RunKey) *hostedElement {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosted[workflowRunKey(key)]
}

// promptAncestry is the prompt context an element's run supplies: the run's
// ancestry here, or what the sending computer rendered for a hosted one.
func (r *Runner) promptAncestry(request engine.RunRequest) workflowrunner.PromptContext {
	if hosted := r.hostedFor(request.Key); hosted != nil {
		return hosted.prompt
	}
	return r.host.WorkflowPromptAncestry(request.Key.ItemID, request.Workflow)
}

// attachRun records where an element's work can be read: on the run's rows,
// or on the hosted element's receipt.
func (r *Runner) attachRun(key engine.RunKey, threadID string, local func() error) error {
	if hosted := r.hostedFor(key); hosted != nil {
		return hosted.onThread(threadID)
	}
	return local()
}

// HostedWorktreeSetup is the project's worktree setup recipe, which a hosted
// element's worktree runs as a local run's worktree does.
func (r *Runner) HostedWorktreeSetup(projectID string) (worktreesetup.Config, error) {
	return r.worktreeSetup(projectID)
}

// RunHostedWorktreeSetup runs the project's setup recipe in a hosted
// element's worktree, under ctx.
func (r *Runner) RunHostedWorktreeSetup(ctx context.Context, projectPath, worktree string, setup worktreesetup.Config) error {
	return worktreesetup.Run(ctx, r.host.ProcessReaper(), projectPath, worktree, setup)
}

// StopHosted stops a hosted element and returns once what it ran has ended:
// a tool command's process is reaped, so its worktree and commits are final
// when the receipt reads them. A command another stop already claimed, such
// as a cancelled start's or an earlier StopHosted whose wait expired, is
// waited for the same way. ctx bounds the wait.
func (r *Runner) StopHosted(ctx context.Context, key engine.RunKey) error {
	runKey := workflowRunKey(key)
	attempt, stopped := r.stopToolAttempt(runKey, workflowToolTornDown)
	if !stopped {
		attempt = r.stoppingToolAttempt(runKey)
	}
	if attempt != nil {
		select {
		case <-attempt.reaped:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("the command did not exit before the stop's answer was due: %w", ctx.Err())
		}
	}
	_, err := r.Stop(ctx, key)
	return err
}
