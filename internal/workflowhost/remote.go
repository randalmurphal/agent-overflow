package workflowhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/eventchan"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/memory"
	workflowrunner "agent-overflow/internal/workflow/runner"
	"agent-overflow/internal/workgroup"
)

// Remote placement: the initiating half.
//
// An element whose effective computer is a paired computer runs there. The
// run, its budget, its gates, its fan-out and its teardown stay here; this
// runner sends the one element, waits for its outcome and applies it to the
// run exactly as a local completion would be applied.
//
// Every dispatch is persisted before it is sent (store.WorkflowRemoteDispatch)
// and identified by an ID the destination keys its receipt by, so a lost reply
// is reconciled by asking about that ID rather than by sending the work again.
// Committed input crosses as a bounded git pack, and the element runs at
// exactly that commit there; committed output comes back the same way and is
// adopted only by fast-forward from the commit the work started at. Nothing is
// pushed to a forge, no branch of a person's is moved, and no provider session
// crosses: the destination keeps its own history.

const (
	workflowStartStepRemoteInput    workflowStartStep = "reading the committed input for the other computer"
	workflowStartStepRemoteObjects  workflowStartStep = "sending committed input to the other computer"
	workflowStartStepRemoteDispatch workflowStartStep = "dispatching to the other computer"

	// remoteDispatchRetries is how many times an unanswered dispatch is sent
	// again, under the same ID, before the start gives up.
	remoteDispatchRetries = 2
	// remoteObjectPushes bounds the push/dispatch exchange: the destination
	// names what it lacks once, and once more after a racing gc.
	remoteObjectPushes = 2
	// remoteStopWait bounds one stop call made off the engine loop.
	remoteStopWait = 30 * time.Second
	// remoteStatusWait bounds one status read, so a connection that stays
	// open and never answers is silence like any other.
	remoteStatusWait = 30 * time.Second
	// RemoteArtifactMaxBytes bounds one artifact that crosses between
	// computers. Larger files stay in the destination's worktree.
	RemoteArtifactMaxBytes int64 = 512 << 20
)

// RemoteTiming is how often a remote element is polled and how long it may be
// silent before its outcome is reported unknown.
type RemoteTiming struct {
	Poll         time.Duration
	PollMax      time.Duration
	Silence      time.Duration
	RetryDelay   time.Duration
	ReconcileGap time.Duration
}

// DefaultRemoteTiming is production's pacing.
var DefaultRemoteTiming = RemoteTiming{
	Poll: 2 * time.Second, PollMax: 15 * time.Second, Silence: 2 * time.Minute,
	RetryDelay: time.Second, ReconcileGap: time.Minute,
}

// SetRemotePeer installs the paired-computer seam. It is called once, before
// the engine starts; a runner without one refuses placed elements.
func (r *Runner) SetRemotePeer(peer RemotePeer, timing RemoteTiming) {
	r.remote = peer
	r.remoteTiming = timing
}

// remoteAttempt is one element running on a paired computer.
type remoteAttempt struct {
	workflowCompletion
	computerID   string
	computerName string
	dispatchID   string
	repositoryID string
	inputCommit  string
	label        string
	contract     def.EnvelopeContract
	artifacts    []string
	provider     string
	projectID    string
	// branch is the run branch the workspace has checked out; adoption
	// moves only it.
	branch string
	// unitTry is the unit try the attempt serves, 0 for a phase.
	unitTry int
	// writes is a writing element in a run-owned worktree: the only kind
	// whose output commit is adopted. A read-only element's commit, or one
	// made over a project root, is kept pinned and never moves a branch.
	writes bool
	// uncertain is a dispatch that may have reached the destination before
	// a restart or a lost reply. Until the destination answers about it, a
	// failure to send leaves it to be asked about again, never abandoned.
	uncertain bool
	// feedbackAcked records that the destination's report that the prompt
	// reached a provider was passed on to the engine.
	feedbackAcked bool
	complete      func(engine.Outcome)
	ctx           context.Context
	cancel        context.CancelFunc
}

// placedRemotely reports whether the request runs on another computer.
func (r *Runner) placedRemotely(request engine.RunRequest) bool {
	computer := strings.TrimSpace(request.Computer)
	if computer == "" {
		return false
	}
	return r.remote == nil || computer != r.remote.LocalComputerID()
}

func remoteUnavailable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", engine.ErrComputerUnavailable, fmt.Sprintf(format, args...))
}

func (r *Runner) startRemote(ctx context.Context, request engine.RunRequest, complete func(engine.Outcome)) error {
	key := request.Key
	computer := strings.TrimSpace(request.Computer)
	if r.remote == nil {
		return remoteUnavailable("this element is placed on computer %s, and this build of Agent Overflow cannot run work on another computer", computer)
	}
	name := r.remote.ComputerName(computer)
	if request.Launch.FinalizesTakeover() {
		return errors.Join(engine.ErrWiringFailed, fmt.Errorf(
			"phase %q runs on %s, so it has no thread on this computer to take over", request.Phase.ID, name))
	}
	if len(request.Phase.Grants) > 0 {
		return errors.Join(engine.ErrWiringFailed, fmt.Errorf(
			"phase %q declares grants scoped to this computer's run and is placed on %s; remove computer: or the grants", request.Phase.ID, name))
	}
	attempt := &remoteAttempt{
		computerID: computer, computerName: name, complete: complete, unitTry: request.UnitAttempt,
		workflowCompletion: workflowCompletion{key: key, workflow: request.Workflow},
	}
	kind := RemoteElementPhase
	var workspace PreparedWorkspace
	if key.UnitID != "" {
		if request.Unit == nil || request.Phase.EffectiveShape() != def.ShapeFanOut {
			return fmt.Errorf("workflow runner: unit %q of phase %q arrived without its fan-out definition", key.UnitID, key.PhaseID)
		}
		unit := *request.Unit
		if _, runsWork := unit.EffectiveDriver(); !runsWork {
			return fmt.Errorf("workflow runner: unit %q of phase %q runs no work of its own", key.UnitID, key.PhaseID)
		}
		plan, err := r.planUnit(ctx, request, unit)
		if err != nil {
			return err
		}
		workspace, attempt.narrativePath, attempt.contract, attempt.label = plan.workspace, plan.narrativePath, plan.contract, plan.label
		attempt.unitKind = plan.kind
		kind = RemoteElementUnit
		if plan.kind == engine.UnitJoin {
			kind = RemoteElementJoin
		}
	} else {
		if request.Phase.EffectiveShape() != def.ShapeSingle {
			return fmt.Errorf("workflow runner: phase %q has shape %q and cannot run as one attempt", request.Phase.ID, request.Phase.EffectiveShape())
		}
		r.markStartStep(key, workflowStartStepWorkspace)
		prepared, err := r.prepareWorkspace(ctx, request)
		if err != nil {
			return errors.Join(engine.ErrSetupFailed, err)
		}
		r.armStartDeadline(key)
		workspace = prepared
		attempt.label = fmt.Sprintf("phase %q", request.Phase.ID)
		attempt.contract = def.PhaseEnvelope(request.Phase)
		if attempt.narrativePath, err = workflowrunner.NarrativePath(r.dataRoot, key.ItemID, key.PhaseID, key.Attempt); err != nil {
			return err
		}
	}
	attempt.workspace, attempt.projectPath, attempt.projectID = workspace.Path, workspace.Project.Path, workspace.Project.ID
	attempt.branch = workspace.Branch
	access := request.Phase.EffectiveAccess()
	attempt.provider = request.Phase.Provider
	if request.Unit != nil {
		access, attempt.provider = request.Unit.EffectiveAccess(), request.Unit.Provider
	}
	attempt.writes = access == def.AccessWrite && !gitops.SameFilesystemPath(workspace.Path, workspace.Project.Path)
	if err := os.MkdirAll(filepath.Dir(attempt.narrativePath), appdirs.PrivateDirPerm); err != nil {
		return fmt.Errorf("workflow runner: create %s narrative directory: %w", attempt.label, err)
	}

	r.markStartStep(key, workflowStartStepRemoteInput)
	core := r.host.GitCore()
	input, err := core.HeadSHA(workspace.Path)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, fmt.Errorf("read the commit %s starts at: %w", attempt.label, err))
	}
	changes, err := core.CountWorkingTreeChangesInert(ctx, workspace.Path)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, fmt.Errorf("read the workspace of %s: %w", attempt.label, err))
	}
	if changes > 0 {
		if gitops.SameFilesystemPath(workspace.Path, workspace.Project.Path) {
			return errors.Join(engine.ErrSetupFailed, fmt.Errorf(
				"%s runs on %s at a committed SHA, but the project checkout %s has %d uncommitted changes; commit or stash them, then resume",
				attempt.label, name, workspace.Path, changes))
		}
		return errors.Join(engine.ErrSetupFailed, fmt.Errorf(
			"%s runs on %s at a committed SHA, but the run's worktree %s has %d uncommitted changes; commit them in the phase or unit that made them, or discard them, then resume",
			attempt.label, name, workspace.Path, changes))
	}
	repositoryID, err := r.remote.RepositoryID(ctx, workspace.Project.Path)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, fmt.Errorf("read the repository identity of %s: %w", workspace.Project.Path, err))
	}
	if repositoryID == "" {
		return errors.Join(engine.ErrSetupFailed, fmt.Errorf(
			"%s runs on %s, but project %s has no verified repository identity to find its checkout there; give it a forge remote and refresh the project",
			attempt.label, name, workspace.Project.Path))
	}
	attempt.inputCommit, attempt.repositoryID = input, repositoryID

	element, err := r.remoteElement(ctx, request, kind, workspace)
	if err != nil {
		return err
	}
	for _, artifact := range element.Artifacts {
		attempt.artifacts = append(attempt.artifacts, artifact.Name)
	}
	dispatch := RemoteDispatchRequest{
		RepositoryID: repositoryID, InputCommit: input, Element: element,
		Origin: RemoteOrigin{RunID: key.ItemID, WorkflowID: request.Workflow.ID, PhaseID: key.PhaseID,
			Attempt: key.Attempt, UnitID: key.UnitID, UnitTry: request.UnitAttempt},
	}
	digest, err := RemoteRequestDigest(dispatch)
	if err != nil {
		return err
	}
	delivery, err := RemoteDeliveryDigest(element)
	if err != nil {
		return err
	}

	prior, found, err := r.store.LatestWorkflowRemoteDispatch(key.ItemID, key.PhaseID, key.UnitID)
	if err != nil {
		return errors.Join(engine.ErrSetupFailed, err)
	}
	if found && request.Recovery && prior.ComputerID == computer {
		continued, err := r.continueDispatch(ctx, attempt, dispatch, prior, request.UnitAttempt, delivery)
		if continued || err != nil {
			return err
		}
	}
	if found && prior.Live() {
		r.retireDispatch(prior, "a fresh entry superseded it")
	}

	attempt.dispatchID = uuid.NewString()
	dispatch.DispatchID = attempt.dispatchID
	if _, err := r.store.CreateWorkflowRemoteDispatch(store.WorkflowRemoteDispatch{
		DispatchID: attempt.dispatchID, ItemID: key.ItemID, PhaseID: key.PhaseID, Attempt: key.Attempt,
		UnitID: key.UnitID, UnitTry: request.UnitAttempt, ComputerID: computer,
		ProjectID: attempt.projectID, Provider: attempt.provider,
		InputCommit: input, ElementDigest: digest, DeliveryDigest: delivery,
	}); err != nil {
		return errors.Join(engine.ErrSetupFailed, err)
	}
	return r.sendDispatch(ctx, attempt, dispatch)
}

// continueDispatch resumes the live dispatch a recovered attempt left behind
// when it is the same work: the same element at the same input commit. A
// workspace already at the dispatch's output commit is one a settlement
// adopted before a restart, so the work started at the dispatch's input and
// the settlement finishes without running anything again.
func (r *Runner) continueDispatch(ctx context.Context, attempt *remoteAttempt, dispatch RemoteDispatchRequest, prior store.WorkflowRemoteDispatch, unitTry int, delivery string) (bool, error) {
	if !prior.Live() {
		return false, nil
	}
	start := attempt.inputCommit
	if prior.OutputCommit != "" && start == prior.OutputCommit {
		start = prior.InputCommit
	}
	if prior.InputCommit != start {
		return false, nil
	}
	dispatch.InputCommit = start
	digest, err := RemoteRequestDigest(dispatch)
	if err != nil || digest != prior.ElementDigest {
		return false, err
	}
	rebound, err := r.store.RebindWorkflowRemoteDispatch(prior.DispatchID, prior.Attempt, prior.UnitTry, attempt.key.Attempt, unitTry)
	if err != nil {
		return false, errors.Join(engine.ErrSetupFailed, err)
	}
	if !rebound {
		return false, nil
	}
	attempt.inputCommit, attempt.dispatchID, dispatch.DispatchID = start, prior.DispatchID, prior.DispatchID
	// The prompt that dispatch carried is the one that reaches a provider:
	// feedback or guidance queued since then is not delivered through it,
	// so it is not acknowledged and stays owed to the next entry.
	attempt.feedbackAcked = delivery != prior.DeliveryDigest
	log.Printf("workflow runner: %s continues dispatch %s on %s (%s)", workflowRunKey(attempt.key), prior.DispatchID, attempt.computerName, prior.State)
	if prior.State == store.WorkflowDispatchPrepared {
		attempt.uncertain = true
		return true, r.sendDispatch(ctx, attempt, dispatch)
	}
	r.installRemote(attempt)
	return true, nil
}

// remoteElement builds the element's wire form from what the engine resolved.
func (r *Runner) remoteElement(ctx context.Context, request engine.RunRequest, kind string, workspace PreparedWorkspace) (RemoteElement, error) {
	ancestry := r.host.WorkflowPromptAncestry(request.Key.ItemID, request.Workflow)
	element := RemoteElement{
		Kind: kind, WorkflowID: request.Workflow.ID, WorkflowInputs: request.Workflow.Inputs,
		Phase: request.Phase, Vars: request.Vars, Feedback: request.Feedback, Guidance: request.Guidance,
		Goals: remoteGoalsFrom(ancestry.Goals), Memory: string(ancestry.Memory),
	}
	if request.Unit != nil {
		unit := *request.Unit
		element.Unit, element.UnitIndex = &unit, request.UnitIndex
	}
	if kind != RemoteElementUnit {
		for name, output := range request.Workflow.Outputs {
			if output.Artifact && strings.HasPrefix(output.From, request.Key.PhaseID+".") {
				element.Artifacts = append(element.Artifacts, RemoteArtifactOutput{Name: name, From: output.From})
			}
		}
		sort.Slice(element.Artifacts, func(i, j int) bool { return element.Artifacts[i].Name < element.Artifacts[j].Name })
	}
	if kind == RemoteElementJoin {
		if err := r.remoteJoinUnits(ctx, &element, workspace); err != nil {
			return RemoteElement{}, err
		}
	}
	return element, nil
}

// remoteJoinUnits carries a join's unit results across without this
// computer's paths: each unit's committed head crosses as a branch the
// destination makes, and a unit worktree holding uncommitted work refuses the
// join, since that work could not reach the other computer.
func (r *Runner) remoteJoinUnits(ctx context.Context, element *RemoteElement, workspace PreparedWorkspace) error {
	core := r.host.GitCore()
	entries, _ := element.Vars[def.UnitsVariable].([]any)
	projected := make([]any, 0, len(entries))
	for _, entry := range entries {
		result, ok := entry.(map[string]any)
		if !ok {
			projected = append(projected, entry)
			continue
		}
		unitID, _ := result["id"].(string)
		if worktree, _ := result["worktree"].(string); strings.TrimSpace(worktree) != "" {
			changes, err := core.CountWorkingTreeChangesInert(ctx, worktree)
			if err != nil {
				return errors.Join(engine.ErrSetupFailed, fmt.Errorf("read the worktree of unit %q: %w", unitID, err))
			}
			if changes > 0 {
				return errors.Join(engine.ErrSetupFailed, fmt.Errorf(
					"the join runs on another computer, but unit %q left %d uncommitted changes in %s; commit them in that unit's branch, then resume",
					unitID, changes, worktree))
			}
		}
		copied := make(map[string]any, len(result))
		for field, value := range result {
			if field != "worktree" && field != "dirty" {
				copied[field] = value
			}
		}
		projected = append(projected, copied)
		branch, _ := result["branch"].(string)
		if strings.TrimSpace(branch) == "" || unitID == "" {
			continue
		}
		head, _, err := core.Execute(workspace.Project.Path, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+branch+"^{commit}")
		if err != nil {
			return errors.Join(engine.ErrSetupFailed, fmt.Errorf("read unit %q branch %q: %w", unitID, branch, err))
		}
		element.UnitBranches = append(element.UnitBranches, RemoteUnitBranch{UnitID: unitID, Head: strings.TrimSpace(head)})
	}
	if entries != nil {
		vars := make(map[string]any, len(element.Vars))
		for name, value := range element.Vars {
			vars[name] = value
		}
		vars[def.UnitsVariable] = projected
		element.Vars = vars
	}
	return nil
}

// sendDispatch sends the dispatch until the destination accepts it, pushing
// the committed input it lacks. A nil return is an accepted dispatch whose
// outcome the installed watcher reports.
//
// The attempt is bound before anything is sent, so a stop from then on
// cancels the call and records the stop as owed; that stop is sent only
// once the call has ended (sending), so it cannot overtake the work.
func (r *Runner) sendDispatch(ctx context.Context, attempt *remoteAttempt, request RemoteDispatchRequest) error {
	r.bindRemote(attempt)
	callCtx, cancel := context.WithCancel(attempt.ctx)
	defer cancel()
	stopWatching := context.AfterFunc(ctx, cancel)
	defer stopWatching()
	r.mu.Lock()
	r.sending[attempt.dispatchID] = true
	r.mu.Unlock()
	defer r.endSending(attempt.computerID, attempt.dispatchID)
	err := r.dispatchUntilAccepted(callCtx, attempt, request)
	if err == nil {
		r.watchBound(attempt)
		return nil
	}
	if !r.detachRemote(workflowRunKey(attempt.key), attempt) {
		return fmt.Errorf("%s was stopped while it was being sent to %s", attempt.label, attempt.computerName)
	}
	return err
}

// endSending ends a dispatch call and sends the stop it may owe.
func (r *Runner) endSending(computerID, dispatchID string) {
	r.mu.Lock()
	delete(r.sending, dispatchID)
	r.mu.Unlock()
	dispatch, err := r.store.GetWorkflowRemoteDispatch(dispatchID)
	if err != nil {
		log.Printf("workflow runner: read dispatch %s after sending it: %v", dispatchID, err)
		return
	}
	if dispatch.StopOwed {
		r.remoteWork.Go(func() { r.sendRemoteStop(computerID, dispatchID) })
	}
}

func (r *Runner) isSending(dispatchID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sending[dispatchID]
}

// dispatchUntilAccepted is sendDispatch's exchange with the destination.
func (r *Runner) dispatchUntilAccepted(ctx context.Context, attempt *remoteAttempt, request RemoteDispatchRequest) error {
	name := attempt.computerName
	pushes := 0
	for tries := 0; ; tries++ {
		r.markStartStep(attempt.key, workflowStartStepRemoteDispatch)
		reply, err := r.remote.Dispatch(ctx, attempt.computerID, request)
		if err != nil {
			kind, call := remoteFailureKind(err)
			if kind == RemoteUnanswered {
				// The call may have reached the computer: from here on the
				// dispatch is only ever asked about, never abandoned.
				attempt.uncertain = true
				if ctx.Err() == nil && tries < remoteDispatchRetries {
					if waitErr := r.waitRemote(ctx, r.remoteTiming.RetryDelay); waitErr == nil {
						continue
					}
				}
			}
			return r.dispatchFailed(attempt, kind, call, err)
		}
		if reply.NeedObjects != nil {
			// Only a computer holding no receipt for this ID asks for objects.
			attempt.uncertain = false
			if pushes >= remoteObjectPushes {
				r.abandonDispatch(attempt.dispatchID, "the committed input did not arrive")
				return errors.Join(engine.ErrSetupFailed, fmt.Errorf(
					"%s still lacks the committed input of %s after it was sent", name, attempt.label))
			}
			pushes++
			r.markStartStep(attempt.key, workflowStartStepRemoteObjects)
			if err := r.pushRemoteObjects(ctx, attempt, request, reply.NeedObjects.Haves); err != nil {
				kind, call := remoteFailureKind(err)
				if kind == RemoteUnanswered && ctx.Err() == nil {
					continue
				}
				r.abandonDispatch(attempt.dispatchID, err.Error())
				if kind == RemoteRefused {
					return remoteUnavailable("%s refused the committed input of %s: %s", name, attempt.label, refusalText(call, err))
				}
				return remoteUnavailable("sending the committed input of %s to %s failed: %v", attempt.label, name, err)
			}
			continue
		}
		receipt := reply.Receipt
		if receipt == nil || !receipt.Known {
			r.abandonDispatch(attempt.dispatchID, "the computer answered without a receipt")
			return remoteUnavailable("%s answered the dispatch of %s without accepting it", name, attempt.label)
		}
		if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(attempt.dispatchID, store.WorkflowRemoteDispatchAdvance{
			From: []string{store.WorkflowDispatchPrepared}, State: store.WorkflowDispatchAccepted, RemoteThreadID: receipt.ThreadID,
		}); err != nil {
			// The destination holds the work; only this record of acceptance is
			// missing, and the watcher's first status read restores it.
			log.Printf("workflow runner: record acceptance of dispatch %s: %v", attempt.dispatchID, err)
		}
		return nil
	}
}

// dispatchFailed is the park a dispatch that was not accepted leaves. A
// dispatch the destination may already hold is never abandoned: its ID stays
// prepared, and the next resume asks about it before sending anything again.
func (r *Runner) dispatchFailed(attempt *remoteAttempt, kind RemoteFailure, call *RemoteCallError, err error) error {
	name, label := attempt.computerName, attempt.label
	if kind == RemoteUnanswered || attempt.uncertain {
		why := "did not answer"
		switch kind {
		case RemoteNotPaired:
			why = "is not paired with this computer"
		case RemoteNotSent:
			why = "is offline"
		case RemoteRefused:
			why = "refused the request (" + refusalText(call, err) + ")"
		case RemoteUnsupported:
			why = "runs an older version of Agent Overflow"
		case RemoteUnanswered:
		}
		log.Printf("workflow runner: dispatch %s of %s on %s is unconfirmed: %v", attempt.dispatchID, label, name, err)
		return remoteUnavailable("%s %s, and it may already be running %s; resume asks %s about it before sending it again", name, why, label, name)
	}
	r.abandonDispatch(attempt.dispatchID, err.Error())
	switch kind {
	case RemoteUnsupported:
		return remoteUnavailable("%s runs an older version of Agent Overflow that cannot run workflow phases or units for another computer; update Agent Overflow on %s, then resume", name, name)
	case RemoteRefused:
		return remoteUnavailable("%s refused %s: %s", name, label, refusalText(call, err))
	case RemoteNotPaired:
		return remoteUnavailable("%s is not paired with this computer, so %s was not sent; pair it in Settings → Devices → Computers, or change computer:, then resume", name, label)
	case RemoteNotSent, RemoteUnanswered:
	}
	return remoteUnavailable("%s is offline, so %s was not sent; resume once it is online", name, label)
}

func refusalText(call *RemoteCallError, err error) string {
	if call != nil && call.Message != "" {
		return call.Message
	}
	return err.Error()
}

// pushRemoteObjects sends the commits a dispatch needs: the input and, for a
// join, each unit head. Each pack is built against what the destination
// already holds, plus what earlier packs sent.
func (r *Runner) pushRemoteObjects(ctx context.Context, attempt *remoteAttempt, request RemoteDispatchRequest, haves []string) error {
	core := r.host.GitCore()
	heads := []string{request.InputCommit}
	for _, branch := range request.Element.UnitBranches {
		heads = append(heads, branch.Head)
	}
	known := slices.Clone(haves)
	for _, head := range heads {
		if slices.Contains(known, head) {
			continue
		}
		bounded := known
		if len(bounded) > 127 {
			bounded = bounded[:127]
		}
		reader, writer := io.Pipe()
		var builder workgroup.Group
		var buildErr error
		builder.Go(func() {
			buildErr = core.WriteTransferObjects(ctx, attempt.projectPath, head, nil, bounded, writer)
			writer.CloseWithError(buildErr)
		})
		sendErr := r.remote.SendObjects(ctx, attempt.computerID, request.RepositoryID, reader)
		_ = reader.CloseWithError(errors.New("upload ended"))
		builder.Wait()
		if buildErr != nil && sendErr == nil {
			return &RemoteCallError{Kind: RemoteNotSent, Message: "build the committed input pack: " + buildErr.Error(), Err: buildErr}
		}
		if sendErr != nil {
			return sendErr
		}
		known = append([]string{head}, known...)
	}
	return nil
}

// installRemote registers an accepted dispatch and starts watching it.
func (r *Runner) installRemote(attempt *remoteAttempt) {
	r.bindRemote(attempt)
	r.watchBound(attempt)
}

// bindRemote registers a remote attempt under its key with a context a stop
// cancels, replacing any earlier attempt of that key.
func (r *Runner) bindRemote(attempt *remoteAttempt) {
	ctx, cancel := context.WithCancel(r.host.LifeCtx())
	attempt.ctx, attempt.cancel = ctx, cancel
	runKey := workflowRunKey(attempt.key)
	r.mu.Lock()
	if previous, exists := r.remotes[runKey]; exists && previous != attempt {
		previous.cancel()
	}
	r.remotes[runKey] = attempt
	r.mu.Unlock()
}

// watchBound starts watching a bound, accepted dispatch.
func (r *Runner) watchBound(attempt *remoteAttempt) {
	if !r.remoteWork.Go(func() { r.watchRemote(attempt) }) {
		// Shutting down: the dispatch stays accepted and a resume after the
		// restart reconciles with it.
		r.detachRemote(workflowRunKey(attempt.key), attempt)
	}
}

// detachRemote claims a remote attempt for exactly one ending.
func (r *Runner) detachRemote(runKey string, attempt *remoteAttempt) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.remotes[runKey]
	if !ok || (attempt != nil && current != attempt) {
		return false
	}
	delete(r.remotes, runKey)
	current.cancel()
	return true
}

func (r *Runner) remoteFor(runKey string) (*remoteAttempt, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	attempt, ok := r.remotes[runKey]
	return attempt, ok
}

// watchRemote polls one accepted dispatch until it is final, then applies it.
// Silence past the bound reports the outcome unknown; the dispatch stays
// accepted, so a resume reconciles with it before sending anything again.
func (r *Runner) watchRemote(attempt *remoteAttempt) {
	ctx := attempt.ctx
	timing := r.remoteTiming
	delay := timing.Poll
	lastAnswer := r.now()
	for {
		// Each read is bounded, so a connection that stays open and never
		// answers counts as silence.
		readCtx, cancel := context.WithTimeout(ctx, min(remoteStatusWait, timing.Silence))
		receipt, err := r.remote.Status(readCtx, attempt.computerID, attempt.dispatchID)
		cancel()
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil && !receipt.Known:
			r.endRemote(attempt, engine.Outcome{
				Kind:   engine.OutcomeComputerUnavailable,
				Detail: fmt.Sprintf("%s no longer has a record of %s it accepted; resume sends it again", attempt.computerName, attempt.label),
			}, store.WorkflowRemoteDispatchAdvance{
				From:  []string{store.WorkflowDispatchPrepared, store.WorkflowDispatchAccepted, store.WorkflowDispatchFinished},
				State: store.WorkflowDispatchAbandoned, Detail: "the destination lost the dispatch",
			})
			return
		case err == nil && receipt.Terminal():
			r.settleRemote(attempt, receipt)
			return
		case err == nil:
			lastAnswer, delay = r.now(), timing.Poll
			r.ackRemoteFeedback(attempt, receipt)
			if receipt.ThreadID != "" {
				if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(attempt.dispatchID, store.WorkflowRemoteDispatchAdvance{
					From:           []string{store.WorkflowDispatchPrepared, store.WorkflowDispatchAccepted},
					State:          store.WorkflowDispatchAccepted,
					RemoteThreadID: receipt.ThreadID,
				}); err != nil {
					log.Printf("workflow runner: record the thread of dispatch %s: %v", attempt.dispatchID, err)
				}
			}
		default:
			if silent := r.now().Sub(lastAnswer); silent >= timing.Silence {
				log.Printf("workflow runner: dispatch %s on %s is silent: %v", attempt.dispatchID, attempt.computerName, err)
				r.endRemote(attempt, engine.Outcome{
					Kind: engine.OutcomeComputerUnavailable,
					Detail: fmt.Sprintf("%s accepted %s and has not answered for %s, so whether it finished is unknown; resume asks %s about it before sending it again",
						attempt.computerName, attempt.label, silent.Round(time.Second), attempt.computerName),
				}, store.WorkflowRemoteDispatchAdvance{})
				return
			}
			delay = min(delay*2, timing.PollMax)
		}
		if r.waitRemote(ctx, delay) != nil {
			return
		}
	}
}

// ackRemoteFeedback passes on, once, the destination's report that the
// element's prompt reached a provider, which settles the feedback and
// guidance the dispatch carried as a local send would.
func (r *Runner) ackRemoteFeedback(attempt *remoteAttempt, receipt RemoteReceipt) {
	if !receipt.FeedbackRendered || attempt.feedbackAcked {
		return
	}
	attempt.feedbackAcked = true
	r.ackFeedbackRendered(attempt.key)
}

func (r *Runner) waitRemote(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// endRemote reports an outcome for a remote attempt still bound to its key.
// A stale end (the attempt was stopped, or a newer one replaced it) changes
// nothing, which is what keeps a late reply from settling a newer attempt.
func (r *Runner) endRemote(attempt *remoteAttempt, outcome engine.Outcome, advance store.WorkflowRemoteDispatchAdvance) bool {
	runKey := workflowRunKey(attempt.key)
	if !r.detachRemote(runKey, attempt) {
		return false
	}
	if len(advance.From) > 0 {
		if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(attempt.dispatchID, advance); err != nil {
			log.Printf("workflow runner: record dispatch %s: %v", attempt.dispatchID, err)
		}
	}
	attempt.complete(outcome)
	return true
}

// remoteUsageRows are a dispatch's spend on another computer as ledger rows
// of the run here.
func remoteUsageRows(dispatchID, itemID, projectID, provider string, usage []RemoteUsage) []store.UsageLedgerRow {
	rows := make([]store.UsageLedgerRow, 0, len(usage))
	for index, group := range usage {
		rows = append(rows, store.UsageLedgerRow{
			CreatedAt: group.Day, ProjectID: projectID, WorkItemID: itemID,
			TurnID: fmt.Sprintf("remote:%s:%d", dispatchID, index), Provider: provider, Model: group.Model,
			InputTokens: int(group.InputTokens), OutputTokens: int(group.OutputTokens),
			CacheReadInputTokens: int(group.CacheReadInputTokens), CacheCreationInputTokens: int(group.CacheCreationInputTokens),
			ReasoningOutputTokens: int(group.ReasoningOutputTokens), CostUSD: group.CostUSD, CostSource: group.CostSource,
		})
	}
	return rows
}

func (r *Runner) emitRemoteUsageError(attempt *remoteAttempt, err error) {
	log.Printf("workflow runner: record usage of dispatch %s: %v", attempt.dispatchID, err)
	r.host.Emit(engine.ErrorChannel.With(engine.ErrorEvent{
		ItemID: attempt.key.ItemID,
		Error:  fmt.Sprintf("what %s spent on %s could not be counted against the run's budget; inspect local diagnostics", attempt.label, attempt.computerName),
	}))
}

// settleRemote applies a final receipt to the run. The attempt stays bound
// while what crosses back is fetched, so a stop cancels the fetches and the
// stop owns the ending. It claims the attempt only for the local effects
// (adopting the commit, capturing artifacts, narrative, memory, worktree
// retirement), and reports the outcome only when its settlement of the
// dispatch is the one that lands.
func (r *Runner) settleRemote(attempt *remoteAttempt, receipt RemoteReceipt) {
	ctx := attempt.ctx
	outcome := engine.Outcome{Kind: engine.OutcomeComputerUnavailable,
		Detail: fmt.Sprintf("%s stopped %s before it finished; resume sends it again", attempt.computerName, attempt.label)}
	if receipt.State == RemoteReceiptFinished && receipt.Outcome != nil {
		outcome = engine.Outcome{Kind: receipt.Outcome.Kind, Envelope: receipt.Outcome.Envelope, Detail: receipt.Outcome.Detail}
	}
	recorded, err := json.Marshal(outcome)
	if err != nil {
		recorded = nil
	}
	// Every transition here is for this attempt: a resume that rebound the
	// dispatch to its own attempt owns the settlement from then on.
	fence := &store.WorkflowRemoteDispatchFence{Attempt: attempt.key.Attempt, UnitTry: attempt.unitTry}
	if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(attempt.dispatchID, store.WorkflowRemoteDispatchAdvance{
		From:  []string{store.WorkflowDispatchPrepared, store.WorkflowDispatchAccepted},
		State: store.WorkflowDispatchFinished, Outcome: recorded, OutputCommit: receipt.OutputCommit,
		RemoteThreadID: receipt.ThreadID, Fence: fence,
	}); err != nil {
		log.Printf("workflow runner: record outcome of dispatch %s: %v", attempt.dispatchID, err)
	}

	original := outcome.Envelope
	var notes []memory.Draft
	if workflowOutcomeCarriesEnvelope(outcome.Kind) {
		// The destination validated the envelope against the contract it
		// built; this run validates it against its own before acting on it.
		if err := attempt.contract.Validate(original); err != nil {
			outcome = engine.Outcome{Kind: engine.OutcomeExecutionFailure,
				Detail: fmt.Sprintf("%s returned an envelope for %s that this run's contract refuses: %v", attempt.computerName, attempt.label, err)}
		} else {
			_, stripped := def.SplitEnvelopeNarrative(original)
			notes, stripped = def.SplitEnvelopeMemory(stripped)
			outcome.Envelope = stripped
		}
	} else if outcome.Kind == engine.OutcomeProviderUsageLimited {
		// The usage scope is a row of that computer's store; this run parks
		// typed without cross-run correlation.
		outcome.ProviderUsageScopeID = 0
	}

	// What crosses back is fetched while the attempt is still bound.
	output := receipt.OutputCommit
	changed := output != "" && output != attempt.inputCommit
	adopt := changed && outcome.Kind == engine.OutcomeDone && attempt.writes
	var keepErr error
	if changed {
		keepErr = r.keepRemoteOutput(ctx, attempt.projectPath, attempt.computerID, attempt.computerName, attempt.dispatchID, attempt.inputCommit, output)
	}
	var staged []stagedRemoteArtifact
	if outcome.Kind == engine.OutcomeDone {
		staged = r.fetchRemoteArtifacts(ctx, attempt, receipt.Artifacts)
		defer removeStagedRemoteArtifacts(staged)
	}
	if ctx.Err() != nil {
		// Stopped or shutting down: the stop owns the ending, and the
		// dispatch stays finished for a resume to settle.
		return
	}
	if !r.detachRemote(workflowRunKey(attempt.key), attempt) {
		return
	}
	local := context.WithoutCancel(ctx)

	switch {
	case keepErr != nil && adopt && !errors.Is(keepErr, gitops.ErrHandoffMoved) && !errors.Is(keepErr, gitops.ErrHandoffNotDescendant):
		// The outcome is recorded here; the commit could not be fetched. The
		// dispatch stays finished and a resume adopts it.
		log.Printf("workflow runner: fetch commit %s of dispatch %s: %v", output, attempt.dispatchID, keepErr)
		attempt.complete(engine.Outcome{Kind: engine.OutcomeComputerUnavailable,
			Detail: fmt.Sprintf("%s finished %s, but its commit %s could not be fetched from it; resume fetches it", attempt.computerName, attempt.label, output)})
		return
	case keepErr != nil:
		// The outcome stands; the commit stays on that computer until a
		// collect can fetch it first.
		log.Printf("workflow runner: keep commit %s of %s from %s: %v; it is fetched before %s retires its checkout",
			output, attempt.label, attempt.computerName, keepErr, attempt.computerName)
	case adopt:
		if err := r.adoptRemoteOutput(local, attempt, output); err != nil {
			outcome = engine.Outcome{Kind: engine.OutcomeExecutionFailure, Envelope: outcome.Envelope,
				Detail: fmt.Sprintf("%s finished %s at commit %s, which this run did not adopt: %v; the commit is kept at %s",
					attempt.computerName, attempt.label, output, err, gitops.HandoffRef(attempt.dispatchID))}
		}
	case changed:
		log.Printf("workflow runner: %s on %s made commit %s, kept at %s and not adopted", attempt.label, attempt.computerName, output, gitops.HandoffRef(attempt.dispatchID))
	}
	if outcome.Kind == engine.OutcomeDone {
		r.captureStagedRemoteArtifacts(attempt, staged)
	}
	r.writeRemoteNarrative(attempt, receipt)
	r.ackRemoteFeedback(attempt, receipt)
	if workflowOutcomeCarriesEnvelope(outcome.Kind) {
		r.host.RecordEnvelopeMemory(attempt.key, notes)
	}
	if outcome.Kind == engine.OutcomeDone && attempt.unitKind == engine.UnitJoin {
		r.retireUnitWorktrees(attempt.workflowCompletion)
	}
	final, err := json.Marshal(outcome)
	if err != nil {
		final = nil
	}
	owed := true
	_, settled, err := r.store.AdvanceWorkflowRemoteDispatch(attempt.dispatchID, store.WorkflowRemoteDispatchAdvance{
		From: []string{store.WorkflowDispatchFinished}, State: store.WorkflowDispatchSettled, Outcome: final, CollectOwed: &owed,
		Usage: remoteUsageRows(attempt.dispatchID, attempt.key.ItemID, attempt.projectID, attempt.provider, receipt.Usage),
		Fence: fence,
	})
	switch {
	case err != nil:
		// The dispatch stays finished, so a resume settles it again.
		r.emitRemoteUsageError(attempt, err)
		attempt.complete(engine.Outcome{Kind: engine.OutcomeComputerUnavailable,
			Detail: fmt.Sprintf("the outcome of %s on %s could not be recorded here; resume settles it", attempt.label, attempt.computerName)})
	case settled:
		// The collect is admitted before the outcome is reported, so a
		// StopRemotes that follows the outcome joins it rather than refusing
		// it.
		computerID, dispatchID := attempt.computerID, attempt.dispatchID
		r.remoteWork.Go(func() { r.collectRemote(computerID, dispatchID) })
		attempt.complete(outcome)
	default:
		// Another path retired the dispatch, or a resume rebound it to its
		// own attempt, first; that path owns the ending.
		log.Printf("workflow runner: dispatch %s was retired or rebound before this settlement landed", attempt.dispatchID)
	}
}

// keepRemoteOutput makes sure a commit a dispatch made exists here and is
// pinned under the dispatch's handoff ref, so nothing the other computer
// committed is lost when it retires its checkout.
func (r *Runner) keepRemoteOutput(ctx context.Context, projectPath, computerID, computerName, dispatchID, input, output string) error {
	core := r.host.GitCore()
	present, err := core.CommitExists(ctx, projectPath, output)
	if err != nil {
		return err
	}
	if !present {
		haves, err := core.TransferHaves(ctx, projectPath)
		if err != nil {
			return err
		}
		if input != "" && !slices.Contains(haves, input) {
			haves = append([]string{input}, haves...)
		}
		if len(haves) > 128 {
			haves = haves[:128]
		}
		reader, writer := io.Pipe()
		var importer workgroup.Group
		var importErr error
		importer.Go(func() {
			importErr = core.ImportTransferObjects(ctx, projectPath, reader)
			_ = reader.CloseWithError(importErr)
		})
		fetchErr := r.remote.FetchObjects(ctx, computerID, dispatchID, haves, writer)
		writer.CloseWithError(fetchErr)
		importer.Wait()
		if fetchErr == nil && importErr != nil {
			return fmt.Errorf("import the commit: %w", importErr)
		}
		if fetchErr != nil {
			return fetchErr
		}
		if present, err = core.CommitExists(ctx, projectPath, output); err != nil {
			return err
		} else if !present {
			return fmt.Errorf("the commit %s was not in what %s sent", output, computerName)
		}
	}
	return core.PinHandoffCommit(ctx, projectPath, dispatchID, output)
}

// adoptRemoteOutput moves the run branch in the workspace to the kept output
// by fast-forward from the input commit, then drops the pin.
func (r *Runner) adoptRemoteOutput(ctx context.Context, attempt *remoteAttempt, output string) error {
	core := r.host.GitCore()
	if err := core.FastForwardHandoff(ctx, attempt.projectPath, attempt.workspace, attempt.branch, attempt.inputCommit, output); err != nil {
		return err
	}
	if err := core.UnpinHandoffCommit(ctx, attempt.projectPath, attempt.dispatchID); err != nil {
		log.Printf("workflow runner: unpin adopted commit of dispatch %s: %v", attempt.dispatchID, err)
	}
	return nil
}

// stagedRemoteArtifact is one artifact fetched and verified, waiting to be
// captured into the run once the settlement holds its attempt.
type stagedRemoteArtifact struct {
	name, dir string
}

// fetchRemoteArtifacts fetches the artifacts the destination captured into
// staging. A failure is reported like a local capture failure and never
// changes the outcome.
func (r *Runner) fetchRemoteArtifacts(ctx context.Context, attempt *remoteAttempt, offered []RemoteArtifact) []stagedRemoteArtifact {
	var staged []stagedRemoteArtifact
	for _, artifact := range offered {
		if !slices.Contains(attempt.artifacts, artifact.Name) {
			continue
		}
		dir, err := r.fetchRemoteArtifact(ctx, attempt, artifact)
		if err != nil {
			if ctx.Err() == nil {
				r.emitArtifactError(attempt.key.ItemID, artifact.Name, err)
			}
			continue
		}
		staged = append(staged, stagedRemoteArtifact{name: artifact.Name, dir: dir})
	}
	return staged
}

// captureStagedRemoteArtifacts copies fetched artifacts into the run's
// artifact root.
func (r *Runner) captureStagedRemoteArtifacts(attempt *remoteAttempt, staged []stagedRemoteArtifact) {
	for _, artifact := range staged {
		if err := CaptureArtifact(r.dataRoot, attempt.key.ItemID, artifact.name, artifact.dir, "artifact"); err != nil {
			r.emitArtifactError(attempt.key.ItemID, artifact.name, err)
		}
	}
}

func removeStagedRemoteArtifacts(staged []stagedRemoteArtifact) {
	for _, artifact := range staged {
		if err := os.RemoveAll(artifact.dir); err != nil {
			log.Printf("workflow runner: remove staged artifact %s: %v", artifact.dir, err)
		}
	}
}

// fetchRemoteArtifact fetches one artifact into a staging directory of its
// own and verifies it against what the destination announced.
func (r *Runner) fetchRemoteArtifact(ctx context.Context, attempt *remoteAttempt, artifact RemoteArtifact) (string, error) {
	if artifact.Size < 0 || artifact.Size > RemoteArtifactMaxBytes {
		return "", fmt.Errorf("the artifact on %s is %d bytes, over the %d bytes that cross between computers", attempt.computerName, artifact.Size, RemoteArtifactMaxBytes)
	}
	staging, err := os.MkdirTemp(r.dataRoot, ".remote-artifact-")
	if err != nil {
		return "", err
	}
	discard := func(err error) (string, error) {
		return "", errors.Join(err, os.RemoveAll(staging))
	}
	file, err := os.OpenFile(filepath.Join(staging, "artifact"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, appdirs.SensitiveFilePerm)
	if err != nil {
		return discard(err)
	}
	digest := sha256.New()
	counted := &countingWriter{writer: io.MultiWriter(file, digest), limit: artifact.Size}
	_, fetchErr := r.remote.FetchArtifact(ctx, attempt.computerID, attempt.dispatchID, artifact.Name, counted)
	if err := errors.Join(fetchErr, file.Close()); err != nil {
		return discard(err)
	}
	if counted.written != artifact.Size || hexDigest(digest) != artifact.SHA256 {
		return discard(fmt.Errorf("the artifact from %s does not match what it announced", attempt.computerName))
	}
	return staging, nil
}

// countingWriter counts what it writes and refuses past limit, so a sender
// that sends more than it announced stages no more than that.
type countingWriter struct {
	writer  io.Writer
	written int64
	limit   int64
}

var errPastAnnouncedSize = errors.New("the artifact is larger than announced")

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.written+int64(len(p)) > w.limit {
		return 0, errPastAnnouncedSize
	}
	n, err := w.writer.Write(p)
	w.written += int64(n)
	return n, err
}

func hexDigest(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// writeRemoteNarrative records the destination's account of the element as
// this attempt's narrative.
func (r *Runner) writeRemoteNarrative(attempt *remoteAttempt, receipt RemoteReceipt) {
	narrative := strings.TrimSpace(receipt.Narrative)
	if narrative == "" {
		return
	}
	if present, err := workflowNarrativeExists(attempt.narrativePath); err != nil || present {
		return
	}
	if err := atomicfile.Write(attempt.narrativePath, []byte(narrative+"\n")); err != nil {
		log.Printf("workflow narrative %s: %v", workflowRunKey(attempt.key), err)
		r.host.Emit(engine.ErrorChannel.With(engine.ErrorEvent{
			ItemID: attempt.key.ItemID,
			Error:  "the narrative from the other computer could not be written; inspect local diagnostics",
		}))
	}
}

// collectRemote tells the destination it may retire the dispatch's checkout,
// once any commit the dispatch made is kept here. A commit already here,
// adopted onto the run branch or pinned when the outcome settled, is not
// pinned again. The debt is cleared only by the destination's answer, or by
// the pairing being gone, so a collect that cannot be sent is retried by the
// reconciler.
func (r *Runner) collectRemote(computerID, dispatchID string) {
	ctx, cancel := context.WithTimeout(r.host.LifeCtx(), remoteStopWait)
	defer cancel()
	dispatch, err := r.store.GetWorkflowRemoteDispatch(dispatchID)
	if err != nil {
		log.Printf("workflow runner: read dispatch %s to collect it: %v", dispatchID, err)
		return
	}
	if !dispatch.CollectOwed {
		return
	}
	detail := ""
	var result RemoteCollectResult
	err = r.keepCollectedOutput(ctx, computerID, dispatch)
	if errors.Is(err, errOutputProjectRemoved) {
		// Collect would delete the only branch holding the output.
		detail = fmt.Sprintf("the project was removed here. Commit %s stays on %s", dispatch.OutputCommit, r.remote.ComputerName(computerID))
		log.Printf("workflow runner: dispatch %s: %s", dispatchID, detail)
		err = nil
	} else if err == nil {
		result, err = r.remote.Collect(ctx, computerID, dispatchID)
	}
	if err != nil {
		if kind, _ := remoteFailureKind(err); kind != RemoteNotPaired {
			log.Printf("workflow runner: collect dispatch %s on %s is still owed: %v", dispatchID, computerID, err)
			return
		}
		log.Printf("workflow runner: collect dispatch %s: %s is no longer paired, so the collect is dropped", dispatchID, computerID)
	}
	collected := false
	if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(dispatchID, store.WorkflowRemoteDispatchAdvance{
		From:        []string{store.WorkflowDispatchSettled, store.WorkflowDispatchStopped, store.WorkflowDispatchAbandoned},
		CollectOwed: &collected, Detail: detail, RetainedBranch: result.Branch, RetainedChanges: result.Changes,
	}); err != nil {
		log.Printf("workflow runner: record the collect of dispatch %s: %v", dispatchID, err)
	} else if result.Changes > 0 {
		r.host.Emit(eventchan.WorkflowWorktreeRetainedSignal.Event())
	}
}

var errOutputProjectRemoved = errors.New("the project receiving remote output was removed")

// keepCollectedOutput fetches and pins, before its checkout goes, a commit a
// dispatch made that is not already here.
func (r *Runner) keepCollectedOutput(ctx context.Context, computerID string, dispatch store.WorkflowRemoteDispatch) error {
	output := dispatch.OutputCommit
	if output == "" || output == dispatch.InputCommit {
		return nil
	}
	project, err := r.store.GetProject(dispatch.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return errOutputProjectRemoved
	}
	if err != nil {
		return fmt.Errorf("read the project of dispatch %s: %w", dispatch.DispatchID, err)
	}
	present, err := r.host.GitCore().CommitExists(ctx, project.Path, output)
	if err != nil || present {
		return err
	}
	return r.keepRemoteOutput(ctx, project.Path, computerID, r.remote.ComputerName(computerID), dispatch.DispatchID, dispatch.InputCommit, output)
}

// stopRemote is Runner.Stop for a remote attempt. It returns at once: the
// stop is recorded as owed before anything is sent, and a goroutine sends it.
// A stop that cannot reach the computer stays owed until it can.
func (r *Runner) stopRemote(runKey string) bool {
	attempt, ok := r.remoteFor(runKey)
	if !ok || !r.detachRemote(runKey, attempt) {
		return false
	}
	owed := true
	_, moved, err := r.store.AdvanceWorkflowRemoteDispatch(attempt.dispatchID, store.WorkflowRemoteDispatchAdvance{
		From:  []string{store.WorkflowDispatchPrepared, store.WorkflowDispatchAccepted, store.WorkflowDispatchFinished},
		State: store.WorkflowDispatchStopped, StopOwed: &owed, CollectOwed: &owed,
	})
	if err != nil {
		log.Printf("workflow runner: record the stop of dispatch %s: %v", attempt.dispatchID, err)
	}
	if moved || err != nil {
		computerID, dispatchID := attempt.computerID, attempt.dispatchID
		r.remoteWork.Go(func() { r.sendRemoteStop(computerID, dispatchID) })
	}
	return true
}

// retireDispatch stops a live dispatch the run no longer wants.
func (r *Runner) retireDispatch(dispatch store.WorkflowRemoteDispatch, why string) {
	owed := true
	if _, moved, err := r.store.AdvanceWorkflowRemoteDispatch(dispatch.DispatchID, store.WorkflowRemoteDispatchAdvance{
		From:  []string{store.WorkflowDispatchPrepared, store.WorkflowDispatchAccepted, store.WorkflowDispatchFinished},
		State: store.WorkflowDispatchStopped, StopOwed: &owed, CollectOwed: &owed, Detail: why,
	}); err != nil {
		log.Printf("workflow runner: retire dispatch %s: %v", dispatch.DispatchID, err)
	} else if moved {
		r.remoteWork.Go(func() { r.sendRemoteStop(dispatch.ComputerID, dispatch.DispatchID) })
	}
}

func (r *Runner) abandonDispatch(dispatchID, why string) {
	if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(dispatchID, store.WorkflowRemoteDispatchAdvance{
		From: []string{store.WorkflowDispatchPrepared}, State: store.WorkflowDispatchAbandoned, Detail: why,
	}); err != nil {
		log.Printf("workflow runner: record dispatch %s as not sent: %v", dispatchID, err)
	}
}

// sendRemoteStop sends one owed stop, once no dispatch call for it is in
// flight. The debt is settled only by an authoritative answer: the
// destination's receipt, a version of it too old ever to have accepted the
// dispatch, or the pairing being gone. The answer's spend is counted in the
// transaction that settles the debt, and the checkout is then collected.
func (r *Runner) sendRemoteStop(computerID, dispatchID string) {
	if r.remote == nil || computerID == "" || r.isSending(dispatchID) {
		return
	}
	ctx, cancel := context.WithTimeout(r.host.LifeCtx(), remoteStopWait)
	defer cancel()
	receipt, err := r.remote.Stop(ctx, computerID, dispatchID)
	detail := ""
	if err != nil {
		switch kind, _ := remoteFailureKind(err); kind {
		case RemoteUnsupported:
		case RemoteNotPaired:
			detail = "the computer is no longer paired; the stop was dropped"
		case RemoteNotSent, RemoteRefused, RemoteUnanswered:
			log.Printf("workflow runner: stop dispatch %s on %s is still owed: %v", dispatchID, computerID, err)
			return
		}
	}
	dispatch, err := r.store.GetWorkflowRemoteDispatch(dispatchID)
	if err != nil {
		log.Printf("workflow runner: read stopped dispatch %s: %v", dispatchID, err)
		return
	}
	settled := false
	advance := store.WorkflowRemoteDispatchAdvance{
		From: []string{store.WorkflowDispatchStopped}, StopOwed: &settled, OutputCommit: receipt.OutputCommit,
		RemoteThreadID: receipt.ThreadID, Detail: detail,
		Usage: remoteUsageRows(dispatchID, dispatch.ItemID, dispatch.ProjectID, dispatch.Provider, receipt.Usage),
	}
	if detail != "" {
		// Nothing can reach that computer to collect its checkout either.
		advance.CollectOwed = &settled
	}
	if _, _, err := r.store.AdvanceWorkflowRemoteDispatch(dispatchID, advance); err != nil {
		log.Printf("workflow runner: record the stop of dispatch %s: %v", dispatchID, err)
		return
	}
	r.collectRemote(computerID, dispatchID)
}

// ReconcileRemoteDispatches settles what dispatches still owe their
// computers: stops and collects recorded while a computer was unreachable,
// and live dispatches of runs that ended without stopping them. A dispatch of
// a parked run is left for its resume to reconcile.
func (r *Runner) ReconcileRemoteDispatches(ctx context.Context) {
	if r.remote == nil {
		return
	}
	dispatches, err := r.store.ListOutstandingWorkflowRemoteDispatches()
	if err != nil {
		log.Printf("workflow runner: list outstanding remote dispatches: %v", err)
		return
	}
	for _, dispatch := range dispatches {
		if ctx.Err() != nil {
			return
		}
		switch {
		case dispatch.StopOwed:
			r.sendRemoteStop(dispatch.ComputerID, dispatch.DispatchID)
			continue
		case !dispatch.Live():
			if dispatch.CollectOwed {
				r.collectRemote(dispatch.ComputerID, dispatch.DispatchID)
			}
			continue
		}
		key := engine.RunKey{ItemID: dispatch.ItemID, PhaseID: dispatch.PhaseID, Attempt: dispatch.Attempt, UnitID: dispatch.UnitID}
		if _, bound := r.remoteFor(workflowRunKey(key)); bound {
			continue
		}
		item, err := r.store.GetWorkItem(dispatch.ItemID)
		if errors.Is(err, store.ErrNotFound) {
			r.retireDispatch(dispatch, "its run was deleted")
			continue
		}
		if err != nil {
			log.Printf("workflow runner: read the run of dispatch %s: %v; the next reconcile reads it again", dispatch.DispatchID, err)
			continue
		}
		switch engine.State(item.State) {
		case engine.StateDone, engine.StateFailed, engine.StateCancelled:
			r.retireDispatch(dispatch, "its run ended")
		case engine.StateRunning, engine.StateNeedsHuman:
			// A running run's element is reconciled by its attempt, a parked
			// run's by its resume.
		}
	}
}

// StopRemotes refuses new remote work and joins what is running. Owed stops
// and collects stay recorded and are sent by the next boot's reconciler.
func (r *Runner) StopRemotes() {
	r.remoteWork.Stop()
	r.remoteWork.Wait()
}

// RunRemoteReconciler reconciles at boot and then periodically until ctx
// ends.
func (r *Runner) RunRemoteReconciler(ctx context.Context) {
	if r.remote == nil {
		return
	}
	for {
		r.ReconcileRemoteDispatches(ctx)
		if r.waitRemote(ctx, r.remoteTiming.ReconcileGap) != nil {
			return
		}
	}
}
