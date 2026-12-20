package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transferfiles"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowhost"
	"agent-overflow/internal/workgroup"
)

// The destination half of remote workflow placement: the methods a paired
// computer calls to run one element of its run here (docs/specs/
// workflows-system.md, "Placement on another computer").
//
// Authorization is the calling device's session, as for remote commands and
// thread tools. The method scope is the floor; each element is judged by what
// it will actually do here: a tool element runs a shell command
// (terminal:operate), a writing agent element runs at full access
// (threads:autonomy), and every element cuts a worktree and takes objects
// (git:operate). A pairing granted only reads therefore cannot run anything,
// whatever a workflow definition says.
//
// The element runs through this computer's own runner (workflowhost
// StartHosted): its accounts, providers, project profile, commands and
// secrets. The project is found by its verified repository ID, and the work
// runs in a worktree this receipt owns, cut at exactly the input commit.

const (
	workflowRemoteChunkBytes = 256 << 10
	// workflowRemoteCallerStagingBytes bounds what one calling computer's
	// unfinished uploads may hold here at once.
	workflowRemoteCallerStagingBytes = 2 * transferfiles.MaxFileBytes
	// workflowRemotePacksPerDispatch bounds the output packs kept for one
	// receipt, one per set of haves a caller asked with.
	workflowRemotePacksPerDispatch = 4
	// workflowRemoteCallerUploads bounds one calling computer's unfinished
	// uploads, empty ones included.
	workflowRemoteCallerUploads = 8
)

// workflowRemoteHosting is the receipts running here.
type workflowRemoteHosting struct {
	mu      sync.Mutex
	running map[string]*workflowRemoteRun
	uploads sync.Mutex
	packs   sync.Mutex
	collect sync.Mutex
	work    workgroup.Group
	// hook, set only by tests, runs at the named step: "setup" before the
	// start checks out the worktree, "started" once StartHosted returned,
	// "stop" when a stop starts waiting on a start or another stop, and
	// "tombstone" before a stop that found no receipt records its tombstone.
	hook func(step string)
}

func (h *workflowRemoteHosting) at(step string) {
	if h.hook != nil {
		h.hook(step)
	}
}

// workflowRemoteRun is one receipt from acceptance until its element has
// started or its start was given up. The start runs under ctx, which a stop
// cancels; started and stopped, read and written under the hosting lock,
// decide which of the start and the stop stops the runner's attempt, so a
// stop that arrives at any point of the start stops it. A stop that finds
// the element not started leaves the stop to the start and waits for done.
type workflowRemoteRun struct {
	key    engine.RunKey
	ctx    context.Context
	cancel context.CancelFunc
	// done is closed when the start has returned: the element started, or
	// what the start made has ended and the run was released.
	done    chan struct{}
	started bool
	stopped bool
	// stopping is the stop in flight; a stop that overlaps it waits on it.
	stopping *workflowRemoteStopFlight
}

// workflowRemoteStopFlight is one stop's wait for what the element ran to
// end. done is closed once err holds the wait's result; a stop retried after
// a failed wait gets a flight of its own, so it never changes what an
// earlier flight's waiters read.
type workflowRemoteStopFlight struct {
	done chan struct{}
	err  error
}

// releaseWorkflowRemoteRun forgets run, if it is still the receipt's entry.
func (a *App) releaseWorkflowRemoteRun(receiptKey string, run *workflowRemoteRun) {
	a.workflowRemote.mu.Lock()
	defer a.workflowRemote.mu.Unlock()
	if a.workflowRemote.running[receiptKey] == run {
		delete(a.workflowRemote.running, receiptKey)
		run.cancel()
	}
}

// workflowRemoteRunning reports whether a receipt's start or element is
// still running here.
func (a *App) workflowRemoteRunning(receiptKey string) bool {
	a.workflowRemote.mu.Lock()
	defer a.workflowRemote.mu.Unlock()
	_, ok := a.workflowRemote.running[receiptKey]
	return ok
}

func workflowRemoteReceiptKey(owner, dispatchID string) string { return owner + "\x00" + dispatchID }

var workflowRemoteOID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// WorkflowRemoteDispatch accepts one workflow element a paired computer
// placed here, or names the committed input this computer lacks. A repeat
// of an accepted dispatch answers with its receipt; nothing runs twice.
//
//ao:scope threads:operate
//ao:route selected
//ao:remote
//ao:budget 1m
func (a *App) WorkflowRemoteDispatch(ctx context.Context, request workflowhost.RemoteDispatchRequest) (workflowhost.RemoteDispatchReply, error) {
	endAdmission, err := a.workAdmission.begin(ctx)
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, errorsx.Public("workflow_remote_not_accepted",
			"it is shutting down and did not accept the work; resume the run once it is back", err)
	}
	defer endAdmission()
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	if err := validateWorkflowRemoteRequest(request); err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	if err := a.authorizeWorkflowRemoteElement(ctx, request.Element); err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	digest, err := workflowhost.RemoteRequestDigest(request)
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	if existing, err := a.store.GetWorkflowRemoteReceipt(owner, request.DispatchID); err == nil {
		if !existing.Tombstone() && existing.RequestDigest != digest {
			return workflowhost.RemoteDispatchReply{}, errorsx.Public("workflow_remote_conflict",
				"it already holds different work under that dispatch ID", nil)
		}
		receipt, err := a.workflowRemoteReceiptView(existing)
		if err != nil {
			return workflowhost.RemoteDispatchReply{}, err
		}
		return workflowhost.RemoteDispatchReply{Receipt: &receipt}, nil
	} else if !errors.Is(err, store.ErrWorkflowRemoteReceiptNotFound) {
		return workflowhost.RemoteDispatchReply{}, err
	}
	project, err := a.workflowRemoteProject(request.RepositoryID)
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	if err := a.authorizeWorkflowRemoteSetup(ctx, project); err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	if err := a.precheckWorkflowRemoteElement(request.Element); err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	core := a.gitCore()
	needed := []string{request.InputCommit}
	for _, branch := range request.Element.UnitBranches {
		needed = append(needed, branch.Head)
	}
	for _, commit := range needed {
		present, err := core.CommitExists(ctx, project.Path, commit)
		if err != nil {
			return workflowhost.RemoteDispatchReply{}, err
		}
		if !present {
			haves, err := core.TransferHaves(ctx, project.Path)
			if err != nil {
				return workflowhost.RemoteDispatchReply{}, err
			}
			return workflowhost.RemoteDispatchReply{NeedObjects: &workflowhost.RemoteNeedObjects{Haves: haves}}, nil
		}
	}
	origin, err := json.Marshal(request.Origin)
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	accepted, fresh, err := a.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: owner, DispatchID: request.DispatchID, RequestDigest: digest,
		ProjectID: project.ID, Origin: origin, InputCommit: request.InputCommit,
	})
	if errors.Is(err, store.ErrWorkflowRemoteReceiptConflict) {
		return workflowhost.RemoteDispatchReply{}, errorsx.Public("workflow_remote_conflict",
			"it already holds different work under that dispatch ID", err)
	}
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	if fresh {
		if err := a.startWorkflowRemoteReceipt(owner, request, project); err != nil {
			a.finishWorkflowRemoteReceipt(owner, request.DispatchID, store.WorkflowReceiptFinished, workflowhost.RemoteOutcome{
				Kind: engine.OutcomeComputerUnavailable, Detail: "the computer began shutting down as it accepted the work",
			}, "", "", nil)
		}
		if accepted, err = a.store.GetWorkflowRemoteReceipt(owner, request.DispatchID); err != nil {
			return workflowhost.RemoteDispatchReply{}, err
		}
	}
	receipt, err := a.workflowRemoteReceiptView(accepted)
	if err != nil {
		return workflowhost.RemoteDispatchReply{}, err
	}
	return workflowhost.RemoteDispatchReply{Receipt: &receipt}, nil
}

func validateWorkflowRemoteRequest(request workflowhost.RemoteDispatchRequest) error {
	invalid := func(message string) error {
		return errorsx.Public("workflow_remote_invalid", "the request is invalid: "+message, nil)
	}
	element := request.Element
	switch {
	case !entityid.Valid(request.DispatchID):
		return invalid("the dispatch ID is not a UUID")
	case !workflowRemoteOID.MatchString(request.InputCommit):
		return invalid("the input commit is not a commit ID")
	case strings.TrimSpace(request.RepositoryID) == "":
		return invalid("it names no repository")
	case strings.TrimSpace(element.Phase.ID) == "":
		return invalid("it names no phase")
	}
	switch element.Kind {
	case workflowhost.RemoteElementPhase:
		if element.Unit != nil || element.Phase.EffectiveShape() != def.ShapeSingle {
			return invalid("a phase element is not a single-shape phase")
		}
	case workflowhost.RemoteElementUnit, workflowhost.RemoteElementJoin:
		if element.Unit == nil || element.Phase.EffectiveShape() != def.ShapeFanOut || !workflowRemoteUnitID.MatchString(element.Unit.ID) {
			return invalid("a unit element has no fan-out unit")
		}
		if _, runsWork := element.Unit.EffectiveDriver(); !runsWork {
			return invalid("a call unit runs no work of its own")
		}
	default:
		return invalid("unknown element kind")
	}
	if len(element.UnitBranches) > 0 && element.Kind != workflowhost.RemoteElementJoin {
		return invalid("only a join carries unit branches")
	}
	for _, branch := range element.UnitBranches {
		if !workflowRemoteUnitID.MatchString(branch.UnitID) || !workflowRemoteOID.MatchString(branch.Head) {
			return invalid("a unit branch is malformed")
		}
	}
	for _, artifact := range element.Artifacts {
		if !workflowRemoteUnitID.MatchString(artifact.Name) || !strings.HasPrefix(artifact.From, element.Phase.ID+".") {
			return invalid("an artifact output is malformed")
		}
	}
	return nil
}

var workflowRemoteUnitID = regexp.MustCompile(`^[a-z0-9-]{1,128}$`)

// workflowRemoteElementDriver is what the element runs here and the access it
// runs with.
func workflowRemoteElementDriver(element workflowhost.RemoteElement) (def.Driver, def.Access, string) {
	if element.Unit != nil {
		driver, _ := element.Unit.EffectiveDriver()
		return driver, element.Unit.EffectiveAccess(), element.Unit.Provider
	}
	return element.Phase.Driver, element.Phase.EffectiveAccess(), element.Phase.Provider
}

// authorizeWorkflowRemoteElement judges the element by what it will do here.
func (a *App) authorizeWorkflowRemoteElement(ctx context.Context, element workflowhost.RemoteElement) error {
	if err := a.requireScope(ctx, transport.ScopeGitOperate, "check out a workflow phase's commit for another computer"); err != nil {
		return err
	}
	driver, access, _ := workflowRemoteElementDriver(element)
	if driver == def.DriverTool {
		return a.requireScope(ctx, transport.ScopeTerminalOperate, "run a workflow command for another computer")
	}
	// The element's thread does not exist yet; the mode it will run in is
	// the selection judged.
	return a.requireAutonomyForThread(ctx, "", string(workflowPhaseRuntimeMode(access)))
}

// precheckWorkflowRemoteElement refuses, before accepting, an element this
// computer's own configuration cannot run, so the sending run parks with the
// reason instead of failing after acceptance.
func (a *App) precheckWorkflowRemoteElement(element workflowhost.RemoteElement) error {
	if len(element.Phase.Grants) > 0 {
		return errorsx.Public("workflow_remote_grants",
			"the phase declares grants scoped to the run on the sending computer, which it cannot hold", nil)
	}
	driver, _, providerName := workflowRemoteElementDriver(element)
	if driver != def.DriverAgent {
		return nil
	}
	model := element.Phase.Model
	if element.Unit != nil {
		model = element.Unit.Model
	}
	if providerName == string(provider.Agy) && !a.currentSettings().AgyEnabled {
		return errorsx.Public("workflow_remote_provider_disabled",
			"Antigravity is turned off there; turn it on in that computer's Settings, then resume the run", nil)
	}
	if err := a.poolModels().validateModelChoice(providerName, model); err != nil {
		return errorsx.Public("workflow_remote_model_unavailable",
			fmt.Sprintf("it cannot run %s model %q (%v); install or sign in to it on that computer, then resume the run", providerName, model, err), err)
	}
	return nil
}

// workflowRemoteProject is this computer's checkout of the repository with
// that verified ID.
func (a *App) workflowRemoteProject(repositoryID string) (store.Project, error) {
	projects, err := a.store.ListProjects()
	if err != nil {
		return store.Project{}, err
	}
	for _, project := range projects {
		if project.RepositoryID == repositoryID && project.IdentityError == "" {
			return project, nil
		}
	}
	return store.Project{}, errorsx.Public("workflow_remote_no_checkout",
		fmt.Sprintf("it has no project with the verified repository %s; add or clone that repository on that computer, then resume the run", repositoryID), nil)
}

// authorizeWorkflowRemoteSetup requires terminal:operate when the project's
// worktree setup runs commands: the hosted worktree runs them as a local run's
// worktree would.
func (a *App) authorizeWorkflowRemoteSetup(ctx context.Context, project store.Project) error {
	setup, _, err := a.store.ProjectWorktreeSetup(project.ID)
	if err != nil {
		return err
	}
	if len(setup.Run) == 0 {
		return nil
	}
	return a.requireScope(ctx, transport.ScopeTerminalOperate, "run this project's worktree setup commands for another computer")
}

// startWorkflowRemoteReceipt registers a fresh receipt's start, so a stop
// finds it from the moment the dispatch is answered, and starts it.
func (a *App) startWorkflowRemoteReceipt(owner string, request workflowhost.RemoteDispatchRequest, project store.Project) error {
	key, err := workflowhost.HostedKey(owner, request.DispatchID, request.Element)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(a.lifeCtx())
	run := &workflowRemoteRun{key: key, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	receiptKey := workflowRemoteReceiptKey(owner, request.DispatchID)
	a.workflowRemote.mu.Lock()
	if a.workflowRemote.running == nil {
		a.workflowRemote.running = map[string]*workflowRemoteRun{}
	}
	a.workflowRemote.running[receiptKey] = run
	a.workflowRemote.mu.Unlock()
	if !a.workflowRemote.work.Go(func() { a.runWorkflowRemoteReceipt(owner, request, project, run) }) {
		a.releaseWorkflowRemoteRun(receiptKey, run)
		close(run.done)
		return errors.New("the computer is shutting down")
	}
	return nil
}

// runWorkflowRemoteReceipt cuts the receipt's worktree and starts its
// element. Every failure finishes the receipt with an outcome the sending
// run can act on. The worktree, its branch and the join branches are
// recorded on the receipt before they are made, so its collect retires
// exactly what it made.
func (a *App) runWorkflowRemoteReceipt(owner string, request workflowhost.RemoteDispatchRequest, project store.Project, run *workflowRemoteRun) {
	defer close(run.done)
	receiptKey := workflowRemoteReceiptKey(owner, request.DispatchID)
	ctx := run.ctx
	stopped := func() bool {
		a.workflowRemote.mu.Lock()
		defer a.workflowRemote.mu.Unlock()
		return run.stopped
	}
	end := func() {
		// A stop finishes the receipt; what was made is retired by its collect.
		a.releaseWorkflowRemoteRun(receiptKey, run)
	}
	finish := func(kind engine.OutcomeKind, detail string) {
		if stopped() {
			// The stop answers; a failure its cancel caused is not the answer.
			end()
			return
		}
		a.finishWorkflowRemoteReceipt(owner, request.DispatchID, store.WorkflowReceiptFinished,
			workflowhost.RemoteOutcome{Kind: kind, Detail: detail}, "", "", nil)
		a.releaseWorkflowRemoteRun(receiptKey, run)
	}
	runner := a.workflowApplication().Runner()
	if runner == nil {
		finish(engine.OutcomeComputerUnavailable, "the workflow runner is not running on that computer")
		return
	}
	prefix := a.worktreeBranchPrefix() + "remote-"
	branch := gitops.BuildTemporaryWorktreeBranchNameWithPrefix(prefix)
	worktree, err := a.defaultWorktreePath(project.Path, branch)
	if err != nil {
		finish(engine.OutcomeSetupFailure, "choosing a worktree there failed: "+err.Error())
		return
	}
	var joins []store.WorkflowRemoteJoinBranch
	for _, unit := range request.Element.UnitBranches {
		joins = append(joins, store.WorkflowRemoteJoinBranch{Name: branch + "-" + unit.UnitID, Head: unit.Head})
	}
	started, err := a.store.StartWorkflowRemoteReceipt(owner, request.DispatchID, worktree, branch, joins)
	if err != nil {
		finish(engine.OutcomeSetupFailure, "recording the start failed: "+err.Error())
		return
	}
	if !started || stopped() {
		end()
		return
	}
	a.workflowRemote.at("setup")
	// Content another computer chose runs no hook by being checked out.
	if _, err := a.gitCore().CreateInertWorktreeAtCommit(ctx, project.Path, worktree, request.InputCommit, branch); err != nil {
		finish(engine.OutcomeSetupFailure, "checking out the input commit there failed: "+err.Error())
		return
	}
	element := request.Element
	if element.Kind == workflowhost.RemoteElementJoin {
		if element, err = a.workflowRemoteJoinBranches(ctx, project.Path, joins, element); err != nil {
			finish(engine.OutcomeSetupFailure, "preparing the unit branches of the join failed: "+err.Error())
			return
		}
	}
	setup, err := runner.HostedWorktreeSetup(project.ID)
	if err == nil {
		err = runner.RunHostedWorktreeSetup(ctx, project.Path, worktree, setup)
	}
	if stopped() {
		end()
		return
	}
	if err != nil {
		finish(engine.OutcomeSetupFailure, "the project's worktree setup failed there: "+err.Error())
		return
	}
	hosted := workflowhost.HostedElement{
		CallerDeviceID: owner, DispatchID: request.DispatchID, ProjectID: project.ID, Element: element,
		Workspace: workflowhost.PreparedWorkspace{Path: worktree, Branch: branch, BaseBranch: request.InputCommit, Project: project},
		OnThread: func(threadID string) error {
			return a.store.SetWorkflowRemoteReceiptThread(owner, request.DispatchID, threadID)
		},
		OnRendered: func() {
			if err := a.store.SetWorkflowRemoteReceiptFeedbackRendered(owner, request.DispatchID); err != nil {
				log.Printf("workflow remote %s: %v", request.DispatchID, err)
			}
		},
	}
	err = runner.StartHosted(ctx, hosted, func(outcome engine.Outcome) {
		a.releaseWorkflowRemoteRun(receiptKey, run)
		a.completeWorkflowRemoteReceipt(owner, request, worktree, outcome)
	})
	a.workflowRemote.at("started")
	a.workflowRemote.mu.Lock()
	stoppedDuringStart := run.stopped
	run.started = err == nil && !stoppedDuringStart
	a.workflowRemote.mu.Unlock()
	switch {
	case stoppedDuringStart:
		// The stop arrived while the start ran and waits on done; the start
		// stops what it made and waits for it to end, a command its
		// cancelled start already stopped included.
		if stopErr := runner.StopHosted(context.WithoutCancel(ctx), run.key); stopErr != nil {
			log.Printf("workflow remote %s: stop the element: %v", request.DispatchID, stopErr)
		}
		end()
	case err != nil:
		kind := engine.OutcomeExecutionFailure
		if errors.Is(err, engine.ErrWiringFailed) || errors.Is(err, engine.ErrSetupFailed) {
			kind = engine.OutcomeSetupFailure
		}
		finish(kind, "starting it there failed: "+err.Error())
	}
}

// workflowRemoteJoinBranches makes the recorded branch of each unit head the
// join consolidates and points the join's `units` binding at them. A branch
// of that name already there fails the start rather than being reused.
func (a *App) workflowRemoteJoinBranches(ctx context.Context, projectPath string, joins []store.WorkflowRemoteJoinBranch, element workflowhost.RemoteElement) (workflowhost.RemoteElement, error) {
	core := a.gitCore()
	names := map[string]string{}
	for index, unit := range element.UnitBranches {
		name := joins[index].Name
		// Inert: the branch is another computer's content (git inert.go).
		if _, _, err := core.ExecuteInert(ctx, projectPath, "branch", "--no-track", "--", name, unit.Head); err != nil {
			return element, err
		}
		names[unit.UnitID] = name
	}
	entries, _ := element.Vars[def.UnitsVariable].([]any)
	rewritten := make([]any, 0, len(entries))
	for _, entry := range entries {
		result, ok := entry.(map[string]any)
		if !ok {
			rewritten = append(rewritten, entry)
			continue
		}
		copied := make(map[string]any, len(result))
		for field, value := range result {
			copied[field] = value
		}
		id, _ := copied["id"].(string)
		if name, ok := names[id]; ok {
			copied["branch"] = name
		} else {
			delete(copied, "branch")
		}
		delete(copied, "worktree")
		delete(copied, "dirty")
		rewritten = append(rewritten, copied)
	}
	vars := make(map[string]any, len(element.Vars))
	for name, value := range element.Vars {
		vars[name] = value
	}
	if entries != nil {
		vars[def.UnitsVariable] = rewritten
	}
	element.Vars = vars
	return element, nil
}

// completeWorkflowRemoteReceipt records a finished element's answer: its
// outcome, account, output commit and captured artifacts.
func (a *App) completeWorkflowRemoteReceipt(owner string, request workflowhost.RemoteDispatchRequest, worktree string, outcome engine.Outcome) {
	narrative := ""
	if runner := a.workflowApplication().Runner(); runner != nil {
		if path, err := runner.HostedNarrativePath(owner, request.DispatchID, request.Element); err == nil {
			if body, err := os.ReadFile(path); err == nil {
				narrative = string(body)
			}
		}
	}
	var artifacts []workflowhost.RemoteArtifact
	if outcome.Kind == engine.OutcomeDone {
		artifacts = a.captureWorkflowRemoteArtifacts(owner, request, worktree, outcome.Envelope)
	}
	a.finishWorkflowRemoteReceipt(owner, request.DispatchID, store.WorkflowReceiptFinished, workflowhost.RemoteOutcome{
		Kind: outcome.Kind, Envelope: outcome.Envelope, Detail: outcome.Detail,
	}, narrative, a.workflowRemoteOutput(worktree, request.InputCommit), artifacts)
}

// workflowRemoteOutput is the commit a receipt's worktree moved to, "" when
// it did not move.
func (a *App) workflowRemoteOutput(worktree, input string) string {
	if worktree == "" {
		return ""
	}
	head, err := a.gitCore().HeadSHA(worktree)
	if err != nil || head == input {
		return ""
	}
	return head
}

// captureWorkflowRemoteArtifacts copies the declared artifact files the
// envelope names into this receipt's artifact directory.
func (a *App) captureWorkflowRemoteArtifacts(owner string, request workflowhost.RemoteDispatchRequest, worktree string, envelope json.RawMessage) []workflowhost.RemoteArtifact {
	if len(request.Element.Artifacts) == 0 {
		return nil
	}
	var control struct {
		Outputs map[string]any `json:"outputs"`
	}
	if err := json.Unmarshal(envelope, &control); err != nil {
		return nil
	}
	itemID := workflowhost.HostedItemID(owner, request.DispatchID)
	vars := make(map[string]any, len(control.Outputs))
	for name, value := range control.Outputs {
		vars[request.Element.Phase.ID+"."+name] = value
	}
	var captured []workflowhost.RemoteArtifact
	for _, artifact := range request.Element.Artifacts {
		name := artifact.Name
		value, found := def.LookupVariable(vars, artifact.From)
		path, isPath := value.(string)
		if !found || !isPath || path == "" {
			continue
		}
		// Refused before a byte is copied: a file too large to cross stays
		// in the worktree.
		if info, err := os.Stat(filepath.Join(worktree, filepath.FromSlash(path))); err == nil && info.Size() > workflowhost.RemoteArtifactMaxBytes {
			log.Printf("workflow remote %s: artifact %q is %d bytes, over the %d that cross between computers", request.DispatchID, name, info.Size(), workflowhost.RemoteArtifactMaxBytes)
			continue
		}
		if err := workflowhost.CaptureArtifact(a.workflowDataRoot(), itemID, name, worktree, path); err != nil {
			log.Printf("workflow remote %s: capture artifact %q: %v", request.DispatchID, name, err)
			continue
		}
		info, err := workflowRemoteArtifactInfo(a.workflowDataRoot(), itemID, name)
		if err != nil {
			log.Printf("workflow remote %s: read artifact %q: %v", request.DispatchID, name, err)
			continue
		}
		captured = append(captured, info)
	}
	return captured
}

func workflowRemoteArtifactInfo(dataRoot, itemID, name string) (workflowhost.RemoteArtifact, error) {
	artifacts, err := workflowhost.ListArtifacts(dataRoot, itemID)
	if err != nil {
		return workflowhost.RemoteArtifact{}, err
	}
	for _, artifact := range artifacts {
		if artifact.Name != name {
			continue
		}
		digest, err := fileSHA256(artifact.Path)
		if err != nil {
			return workflowhost.RemoteArtifact{}, err
		}
		return workflowhost.RemoteArtifact{Name: name, Size: artifact.Size, SHA256: digest}, nil
	}
	return workflowhost.RemoteArtifact{}, fmt.Errorf("artifact %q was not captured", name)
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	// Read only: a close failure cannot lose anything the read returned.
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (a *App) finishWorkflowRemoteReceipt(owner, dispatchID, state string, outcome workflowhost.RemoteOutcome, narrative, output string, artifacts []workflowhost.RemoteArtifact) {
	result := store.WorkflowRemoteReceiptResult{State: state, Narrative: narrative, OutputCommit: output}
	if state == store.WorkflowReceiptFinished {
		encoded, err := json.Marshal(outcome)
		if err != nil {
			log.Printf("workflow remote %s: encode outcome: %v", dispatchID, err)
			return
		}
		result.Outcome = encoded
	}
	if len(artifacts) > 0 {
		encoded, err := json.Marshal(artifacts)
		if err != nil {
			log.Printf("workflow remote %s: encode artifacts: %v", dispatchID, err)
			return
		}
		result.Artifacts = encoded
	}
	if _, err := a.store.FinishWorkflowRemoteReceipt(owner, dispatchID, result); err != nil {
		log.Printf("workflow remote %s: record the final answer: %v", dispatchID, err)
	}
}

// workflowRemoteReceiptView is the wire answer for a receipt. A receipt
// whose stored answer or spend cannot be read fails the call, so the caller
// asks again rather than settling without them.
func (a *App) workflowRemoteReceiptView(receipt store.WorkflowRemoteReceipt) (workflowhost.RemoteReceipt, error) {
	view := workflowhost.RemoteReceipt{
		DispatchID: receipt.DispatchID, Known: true, State: receipt.State, ThreadID: receipt.ThreadID,
		FeedbackRendered: receipt.FeedbackRendered, Narrative: receipt.Narrative, OutputCommit: receipt.OutputCommit,
	}
	if len(receipt.Outcome) > 0 {
		var outcome workflowhost.RemoteOutcome
		if err := json.Unmarshal(receipt.Outcome, &outcome); err != nil {
			return workflowhost.RemoteReceipt{}, fmt.Errorf("decode the outcome of dispatch %s: %w", receipt.DispatchID, err)
		}
		view.Outcome = &outcome
	}
	if len(receipt.Artifacts) > 0 {
		if err := json.Unmarshal(receipt.Artifacts, &view.Artifacts); err != nil {
			return workflowhost.RemoteReceipt{}, fmt.Errorf("decode the artifacts of dispatch %s: %w", receipt.DispatchID, err)
		}
	}
	if receipt.Terminal() {
		// Triage records a turn's usage before the turn's observers see it
		// end, so a finished element's spend is all in the ledger.
		groups, err := a.store.QueryWorkItemUsageDetail(workflowhost.HostedItemID(receipt.CallerDeviceID, receipt.DispatchID))
		if err != nil {
			return workflowhost.RemoteReceipt{}, fmt.Errorf("read the usage of dispatch %s: %w", receipt.DispatchID, err)
		}
		for _, group := range groups {
			view.Usage = append(view.Usage, workflowhost.RemoteUsage{
				Day: group.Day, Model: group.Model, CostSource: group.CostSource,
				InputTokens: group.InputTokens, OutputTokens: group.OutputTokens,
				CacheReadInputTokens: group.CacheReadInputTokens, CacheCreationInputTokens: group.CacheCreationInputTokens,
				ReasoningOutputTokens: group.ReasoningOutputTokens, CostUSD: group.CostUSD,
			})
		}
	}
	return view, nil
}

// WorkflowRemoteStatus reports one dispatch this caller sent here.
//
//ao:scope threads:read
//ao:route selected
//ao:remote
//ao:budget 1m
func (a *App) WorkflowRemoteStatus(ctx context.Context, dispatchID string) (workflowhost.RemoteReceipt, error) {
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return workflowhost.RemoteReceipt{}, err
	}
	receipt, err := a.store.GetWorkflowRemoteReceipt(owner, dispatchID)
	if errors.Is(err, store.ErrWorkflowRemoteReceiptNotFound) {
		return workflowhost.RemoteReceipt{DispatchID: dispatchID}, nil
	}
	if err != nil {
		return workflowhost.RemoteReceipt{}, err
	}
	return a.workflowRemoteReceiptView(receipt)
}

// WorkflowRemoteStop stops one dispatch this caller sent here. A receipt
// that already holds its answer keeps it. A commit the stopped work made is
// reported with the answer, so the caller keeps it before collecting.
//
//ao:scope threads:operate
//ao:route selected
//ao:remote
//ao:budget 1m
func (a *App) WorkflowRemoteStop(ctx context.Context, dispatchID string) (workflowhost.RemoteReceipt, error) {
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return workflowhost.RemoteReceipt{}, err
	}
	receipt, err := a.store.RequestWorkflowRemoteReceiptStop(owner, dispatchID)
	if errors.Is(err, store.ErrWorkflowRemoteReceiptNotFound) {
		if !entityid.Valid(dispatchID) {
			return workflowhost.RemoteReceipt{DispatchID: dispatchID}, nil
		}
		// The stop overtook its dispatch: the tombstone keeps the dispatch,
		// should it still arrive, from running anything.
		a.workflowRemote.at("tombstone")
		if receipt, err = a.store.RecordWorkflowRemoteStopTombstone(owner, dispatchID); err != nil {
			return workflowhost.RemoteReceipt{}, err
		}
		if receipt.Terminal() {
			return a.workflowRemoteReceiptView(receipt)
		}
		// The dispatch was accepted in between; it is stopped as any other.
		receipt, err = a.store.RequestWorkflowRemoteReceiptStop(owner, dispatchID)
	}
	if err != nil {
		return workflowhost.RemoteReceipt{}, err
	}
	if receipt.Terminal() {
		return a.workflowRemoteReceiptView(receipt)
	}
	if err := a.stopWorkflowRemoteRun(ctx, workflowRemoteReceiptKey(owner, dispatchID)); err != nil {
		return workflowhost.RemoteReceipt{}, err
	}
	a.finishWorkflowRemoteReceipt(owner, dispatchID, store.WorkflowReceiptStopped, workflowhost.RemoteOutcome{}, "",
		a.workflowRemoteOutput(receipt.WorktreePath, receipt.InputCommit), nil)
	if receipt, err = a.store.GetWorkflowRemoteReceipt(owner, dispatchID); err != nil {
		return workflowhost.RemoteReceipt{}, err
	}
	return a.workflowRemoteReceiptView(receipt)
}

// stopWorkflowRemoteRun stops a receipt's start or element once and returns
// when what it ran has ended: the first stop cancels the start and stops an
// element that started, or waits for the start to stop what it made; a stop
// that overlaps it waits for that. A failed wait is returned and leaves the
// receipt unfinished, so a later stop waits again.
func (a *App) stopWorkflowRemoteRun(ctx context.Context, receiptKey string) error {
	a.workflowRemote.mu.Lock()
	run := a.workflowRemote.running[receiptKey]
	if run == nil {
		a.workflowRemote.mu.Unlock()
		return nil
	}
	if flight := run.stopping; flight != nil {
		a.workflowRemote.mu.Unlock()
		a.workflowRemote.at("stop")
		select {
		case <-flight.done:
			return flight.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &workflowRemoteStopFlight{done: make(chan struct{})}
	run.stopping, run.stopped = flight, true
	started := run.started
	run.cancel()
	a.workflowRemote.mu.Unlock()
	var err error
	if started {
		if runner := a.workflowApplication().Runner(); runner != nil {
			// Returns once what the element ran has ended, so the stopped
			// answer reads the worktree's final commit.
			err = runner.StopHosted(ctx, run.key)
		}
	} else {
		a.workflowRemote.at("stop")
		select {
		case <-run.done:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		err = fmt.Errorf("stop the work: %w", err)
		a.workflowRemote.mu.Lock()
		run.stopping = nil
		a.workflowRemote.mu.Unlock()
	}
	flight.err = err
	close(flight.done)
	if err != nil {
		return err
	}
	if started {
		a.releaseWorkflowRemoteRun(receiptKey, run)
	}
	return nil
}

// WorkflowRemoteCollect retires a final receipt's worktree and branches once
// its caller holds the answer. It is marked collected only after the cleanup,
// so a cleanup a crash interrupted runs again on the caller's next collect.
//
//ao:scope threads:operate
//ao:route selected
//ao:remote
//ao:budget 1m
func (a *App) WorkflowRemoteCollect(ctx context.Context, dispatchID string) (workflowhost.RemoteCollectResult, error) {
	var result workflowhost.RemoteCollectResult
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return result, err
	}
	if err := a.requireScope(ctx, transport.ScopeGitOperate, "remove a workflow phase's worktree and branches for another computer"); err != nil {
		return result, err
	}
	a.workflowRemote.collect.Lock()
	defer a.workflowRemote.collect.Unlock()
	receipt, err := a.store.GetWorkflowRemoteReceipt(owner, dispatchID)
	if errors.Is(err, store.ErrWorkflowRemoteReceiptNotFound) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if receipt.Collected {
		if receipt.RetainedChanges > 0 {
			result = workflowhost.RemoteCollectResult{Branch: receipt.Branch, Changes: receipt.RetainedChanges}
		}
		return result, nil
	}
	if !receipt.Terminal() || a.workflowRemoteRunning(workflowRemoteReceiptKey(owner, dispatchID)) {
		return result, errorsx.Public("workflow_remote_still_running", "the work is still stopping; collect it again shortly", nil)
	}
	if receipt.WorktreePath != "" || len(receipt.JoinBranches) > 0 {
		project, err := a.store.GetProject(receipt.ProjectID)
		if err != nil {
			return result, err
		}
		result, err = a.removeWorkflowRemoteWorktree(ctx, project.Path, receipt)
		if err != nil {
			return result, err
		}
	}
	if err := os.RemoveAll(a.workflowRemoteDownloadDir(owner, dispatchID)); err != nil {
		return result, err
	}
	_, err = a.store.MarkWorkflowRemoteReceiptCollected(owner, dispatchID, result.Changes)
	return result, err
}

// removeWorkflowRemoteWorktree retires what a receipt made: its worktree and
// branch, and each join branch while it still points where the receipt made
// it. A worktree holding uncommitted work is kept and reported, and counts as
// retired: the caller already took every commit.
//
// The receipt's own branch is deleted only while it is at the commit the
// receipt answered with, so a branch someone built on keeps its commits.
func (a *App) removeWorkflowRemoteWorktree(ctx context.Context, projectPath string, receipt store.WorkflowRemoteReceipt) (workflowhost.RemoteCollectResult, error) {
	core := a.gitCore()
	if receipt.WorktreePath != "" {
		if _, err := os.Stat(receipt.WorktreePath); err == nil {
			changes, err := core.CountWorkingTreeChangesInert(ctx, receipt.WorktreePath)
			if err != nil {
				return workflowhost.RemoteCollectResult{}, err
			}
			if changes > 0 {
				log.Printf("workflow remote %s: keep worktree %s: %d uncommitted changes", receipt.DispatchID, receipt.WorktreePath, changes)
				return workflowhost.RemoteCollectResult{Branch: receipt.Branch, Changes: changes}, nil
			}
			if err := a.removeHostedWorkflowWorktree(ctx, projectPath, receipt.WorktreePath); err != nil {
				return workflowhost.RemoteCollectResult{}, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return workflowhost.RemoteCollectResult{}, err
		}
	}
	if receipt.Branch != "" {
		tip := receipt.OutputCommit
		if tip == "" {
			tip = receipt.InputCommit
		}
		if err := deleteWorkflowRemoteBranch(ctx, core, projectPath, receipt.Branch, tip); err != nil {
			return workflowhost.RemoteCollectResult{}, err
		}
	}
	for _, join := range receipt.JoinBranches {
		if err := deleteWorkflowRemoteBranch(ctx, core, projectPath, join.Name, join.Head); err != nil {
			return workflowhost.RemoteCollectResult{}, err
		}
	}
	return workflowhost.RemoteCollectResult{}, nil
}

// deleteWorkflowRemoteBranch deletes one branch a receipt made, only while it
// still points at head, by compare-and-set. A branch already gone is done, and
// one moved since is someone's work and is kept.
func deleteWorkflowRemoteBranch(ctx context.Context, core *gitops.Core, projectPath, name, head string) error {
	ref := "refs/heads/" + name
	tip, _, err := core.Execute(projectPath, "rev-parse", "--verify", "--quiet", "--end-of-options", ref)
	if err != nil {
		return nil
	}
	if strings.TrimSpace(tip) != head {
		log.Printf("workflow remote: keep branch %s: it moved from %s", name, head)
		return nil
	}
	if _, _, err := core.ExecuteInert(ctx, projectPath, "update-ref", "-d", ref, head); err != nil {
		return fmt.Errorf("delete branch %s: %w", name, err)
	}
	return nil
}

// WorkflowRemoteObjectChunk is one chunk of a committed-object pack a caller
// sends for the repository with that verified ID. Offset is where Data
// belongs; the final chunk carries the whole pack's size and digest.
type WorkflowRemoteObjectChunk struct {
	RepositoryID string `json:"repositoryId"`
	Upload       string `json:"upload"`
	Offset       int64  `json:"offset"`
	Data         []byte `json:"data,omitempty"`
	Final        bool   `json:"final,omitempty"`
	Size         int64  `json:"size,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

// WorkflowRemoteObjectAck is how much of an upload this computer holds.
type WorkflowRemoteObjectAck struct {
	Received int64 `json:"received"`
	Imported bool  `json:"imported,omitempty"`
}

// WorkflowRemoteObjects receives a pack of committed objects chunk by chunk
// and, on the final chunk, verifies and imports it. Objects only: no ref,
// branch or checkout changes. A chunk sent again after a lost reply is
// acknowledged without being written twice.
//
//ao:scope git:operate
//ao:route selected
//ao:remote
//ao:budget 3m
func (a *App) WorkflowRemoteObjects(ctx context.Context, chunk WorkflowRemoteObjectChunk) (ack WorkflowRemoteObjectAck, err error) {
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	if !entityid.Valid(chunk.Upload) || chunk.Offset < 0 || len(chunk.Data) > workflowRemoteChunkBytes {
		return WorkflowRemoteObjectAck{}, errorsx.Public("workflow_remote_invalid", "the object chunk is invalid", nil)
	}
	project, err := a.workflowRemoteProject(chunk.RepositoryID)
	if err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	a.workflowRemote.uploads.Lock()
	defer a.workflowRemote.uploads.Unlock()
	dir := a.workflowRemoteUploadDir(owner)
	if err := os.MkdirAll(dir, appdirs.PrivateDirPerm); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	sweepWorkflowRemoteFiles(dir, time.Hour)
	path := filepath.Join(dir, chunk.Upload+".pack")
	imported := filepath.Join(dir, chunk.Upload+".imported")
	if _, err := os.Stat(imported); err == nil {
		// Imported already: a chunk sent again after its answer was lost is
		// acknowledged as what it was.
		return WorkflowRemoteObjectAck{Received: chunk.Offset + int64(len(chunk.Data)), Imported: chunk.Final}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return WorkflowRemoteObjectAck{}, err
	}
	if err := admitWorkflowRemoteUpload(dir, path, chunk); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, appdirs.SensitiveFilePerm)
	if err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	// The chunk written here is acknowledged only once it is closed.
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			ack, err = WorkflowRemoteObjectAck{}, closeErr
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	received := info.Size()
	switch {
	case chunk.Offset > received:
		return WorkflowRemoteObjectAck{}, errorsx.Public("workflow_remote_upload_gap",
			fmt.Sprintf("the upload skipped bytes: it holds %d", received), nil)
	case chunk.Offset == received && len(chunk.Data) > 0:
		if received+int64(len(chunk.Data)) > transferfiles.MaxFileBytes {
			return WorkflowRemoteObjectAck{}, errors.Join(errorsx.Public("workflow_remote_upload_too_large", "the committed input is larger than it accepts", nil), os.Remove(path))
		}
		if _, err := file.WriteAt(chunk.Data, received); err != nil {
			return WorkflowRemoteObjectAck{}, err
		}
		received += int64(len(chunk.Data))
	}
	if !chunk.Final {
		return WorkflowRemoteObjectAck{Received: received}, nil
	}
	if received != chunk.Size {
		return WorkflowRemoteObjectAck{Received: received}, errorsx.Public("workflow_remote_upload_incomplete",
			fmt.Sprintf("the upload ended at %d bytes, not the announced %d", received, chunk.Size), nil)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	if hex.EncodeToString(digest.Sum(nil)) != chunk.SHA256 {
		return WorkflowRemoteObjectAck{}, errors.Join(errorsx.Public("workflow_remote_upload_corrupt", "the committed input did not match its digest; send it again", nil), os.Remove(path))
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	if err := a.gitCore().ImportTransferObjects(ctx, project.Path, file); err != nil {
		return WorkflowRemoteObjectAck{}, errorsx.Public("workflow_remote_import_failed", "it could not import the committed input: "+err.Error(), err)
	}
	// The marker answers a final chunk sent again after this answer is lost;
	// the sweep removes it with the abandoned uploads.
	if err := atomicfile.Write(imported, nil); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	if err := os.Remove(path); err != nil {
		return WorkflowRemoteObjectAck{}, err
	}
	return WorkflowRemoteObjectAck{Received: received, Imported: true}, nil
}

// admitWorkflowRemoteUpload refuses a chunk before anything is written: a
// new upload must start at offset 0 and fit the caller's count of unfinished
// uploads, and every chunk must fit the caller's byte quota.
func admitWorkflowRemoteUpload(dir, path string, chunk WorkflowRemoteObjectChunk) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var staged int64
	uploads, exists := 0, false
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".pack" {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		uploads++
		staged += info.Size()
		exists = exists || entry.Name() == filepath.Base(path)
	}
	busy := errorsx.Public("workflow_remote_upload_busy",
		"it already holds as much unfinished committed input from this computer as it accepts; resume once those transfers finish", nil)
	switch {
	case !exists && chunk.Offset != 0:
		return errorsx.Public("workflow_remote_upload_gap", "the upload skipped bytes: it holds none of it", nil)
	case !exists && uploads >= workflowRemoteCallerUploads:
		return busy
	case staged+int64(len(chunk.Data)) > workflowRemoteCallerStagingBytes:
		return busy
	}
	return nil
}

// WorkflowRemoteDownloadRequest asks for a chunk of a finished receipt's
// output: its commit history as a pack built against Haves, or one artifact.
type WorkflowRemoteDownloadRequest struct {
	DispatchID string   `json:"dispatchId"`
	Kind       string   `json:"kind"`
	Name       string   `json:"name,omitempty"`
	Haves      []string `json:"haves,omitempty"`
	Offset     int64    `json:"offset"`
}

// WorkflowRemoteChunk is one chunk of a download, with the whole file's size
// and digest.
type WorkflowRemoteChunk struct {
	Data   []byte `json:"data,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

const (
	workflowRemoteDownloadObjects  = "objects"
	workflowRemoteDownloadArtifact = "artifact"
)

// WorkflowRemoteDownload serves a finished receipt's output to the caller
// that dispatched it.
//
//ao:scope threads:read
//ao:route selected
//ao:remote
//ao:budget 3m
func (a *App) WorkflowRemoteDownload(ctx context.Context, request WorkflowRemoteDownloadRequest) (WorkflowRemoteChunk, error) {
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return WorkflowRemoteChunk{}, err
	}
	if request.Offset < 0 || len(request.Haves) > 128 {
		return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_invalid", "the download request is invalid", nil)
	}
	receipt, err := a.store.GetWorkflowRemoteReceipt(owner, request.DispatchID)
	if err != nil {
		return WorkflowRemoteChunk{}, err
	}
	// A stopped receipt's commit is downloaded too, so it is kept before the
	// checkout goes; once collected there is nothing left to serve.
	if !receipt.Terminal() || receipt.Collected {
		return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_not_finished", "the work has not finished", nil)
	}
	var path, digest string
	switch request.Kind {
	case workflowRemoteDownloadObjects:
		if receipt.OutputCommit == "" {
			return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_no_output", "the work made no commit", nil)
		}
		for _, have := range request.Haves {
			if !workflowRemoteOID.MatchString(have) {
				return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_invalid", "the download request is invalid", nil)
			}
		}
		a.workflowRemote.packs.Lock()
		path, digest, err = a.workflowRemoteOutputPack(ctx, owner, receipt, request.Haves)
		a.workflowRemote.packs.Unlock()
		if err != nil {
			return WorkflowRemoteChunk{}, err
		}
	case workflowRemoteDownloadArtifact:
		var artifacts []workflowhost.RemoteArtifact
		if len(receipt.Artifacts) > 0 {
			if err := json.Unmarshal(receipt.Artifacts, &artifacts); err != nil {
				return WorkflowRemoteChunk{}, fmt.Errorf("decode the artifacts of dispatch %s: %w", receipt.DispatchID, err)
			}
		}
		index := slices.IndexFunc(artifacts, func(artifact workflowhost.RemoteArtifact) bool { return artifact.Name == request.Name })
		if index < 0 {
			return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_no_artifact", "it captured no artifact by that name", nil)
		}
		// The digest was taken when the artifact was captured.
		digest = artifacts[index].SHA256
		listed, err := workflowhost.ListArtifacts(a.workflowDataRoot(), workflowhost.HostedItemID(owner, receipt.DispatchID))
		if err != nil {
			return WorkflowRemoteChunk{}, err
		}
		for _, artifact := range listed {
			if artifact.Name == request.Name {
				path = artifact.Path
			}
		}
		if path == "" {
			return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_no_artifact", "it captured no artifact by that name", nil)
		}
	default:
		return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_invalid", "the download request is invalid", nil)
	}
	return readWorkflowRemoteChunk(path, digest, request.Offset)
}

// readWorkflowRemoteChunk reads one chunk of an immutable file whose digest
// was taken when it was made.
func readWorkflowRemoteChunk(path, digest string, offset int64) (WorkflowRemoteChunk, error) {
	file, err := os.Open(path)
	if err != nil {
		return WorkflowRemoteChunk{}, err
	}
	// Read only: a close failure cannot lose anything the read returned.
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return WorkflowRemoteChunk{}, err
	}
	if offset > info.Size() {
		return WorkflowRemoteChunk{}, errorsx.Public("workflow_remote_invalid", "the download offset is past the end", nil)
	}
	length := min(int64(workflowRemoteChunkBytes), info.Size()-offset)
	data := make([]byte, length)
	if _, err := file.ReadAt(data, offset); err != nil && !errors.Is(err, io.EOF) {
		return WorkflowRemoteChunk{}, err
	}
	return WorkflowRemoteChunk{Data: data, Size: info.Size(), SHA256: digest}, nil
}

// workflowRemoteOutputPack builds, once per set of haves, the pack of the
// receipt's output history, with its digest taken once beside it. A receipt
// keeps at most workflowRemotePacksPerDispatch packs; the oldest goes first.
func (a *App) workflowRemoteOutputPack(ctx context.Context, owner string, receipt store.WorkflowRemoteReceipt, haves []string) (string, string, error) {
	dir := a.workflowRemoteDownloadDir(owner, receipt.DispatchID)
	if err := os.MkdirAll(dir, appdirs.PrivateDirPerm); err != nil {
		return "", "", err
	}
	key := sha256.Sum256([]byte(strings.Join(haves, ",")))
	path := filepath.Join(dir, hex.EncodeToString(key[:8])+".pack")
	if digest, err := os.ReadFile(path + ".sha256"); err == nil {
		if _, err := os.Stat(path); err == nil {
			return path, string(digest), nil
		}
	}
	if err := pruneWorkflowRemotePacks(dir, workflowRemotePacksPerDispatch-1); err != nil {
		return "", "", err
	}
	project, err := a.store.GetProject(receipt.ProjectID)
	if err != nil {
		return "", "", err
	}
	staging, err := os.CreateTemp(dir, ".pack-")
	if err != nil {
		return "", "", err
	}
	defer func() { _ = os.Remove(staging.Name()) }()
	hash := sha256.New()
	writeErr := a.gitCore().WriteTransferObjects(ctx, project.Path, receipt.OutputCommit, nil, haves, io.MultiWriter(staging, hash))
	if err := errors.Join(writeErr, staging.Close()); err != nil {
		return "", "", err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if err := atomicfile.Write(path+".sha256", []byte(digest)); err != nil {
		return "", "", err
	}
	if err := os.Rename(staging.Name(), path); err != nil {
		return "", "", err
	}
	return path, digest, nil
}

// pruneWorkflowRemotePacks removes the oldest packs of a receipt until at most
// keep remain.
func pruneWorkflowRemotePacks(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type pack struct {
		path    string
		modTime time.Time
	}
	var packs []pack
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".pack" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		packs = append(packs, pack{filepath.Join(dir, entry.Name()), info.ModTime()})
	}
	slices.SortFunc(packs, func(x, y pack) int { return x.modTime.Compare(y.modTime) })
	for len(packs) > keep {
		for _, file := range []string{packs[0].path, packs[0].path + ".sha256"} {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		packs = packs[1:]
	}
	return nil
}

func (a *App) workflowRemoteDir() string { return filepath.Join(a.configDir, "workflow-remote") }

func workflowRemoteCallerDir(owner string) string {
	sum := sha256.Sum256([]byte(owner))
	return hex.EncodeToString(sum[:8])
}

func (a *App) workflowRemoteUploadDir(owner string) string {
	return filepath.Join(a.workflowRemoteDir(), "uploads", workflowRemoteCallerDir(owner))
}

func (a *App) workflowRemoteDownloadDir(owner, dispatchID string) string {
	return filepath.Join(a.workflowRemoteDir(), "downloads", workflowRemoteCallerDir(owner), filepath.Base(dispatchID))
}

// sweepWorkflowRemoteFiles removes uploads a caller abandoned.
func sweepWorkflowRemoteFiles(dir string, olderThan time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > olderThan {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// recoverWorkflowRemoteReceipts answers the receipts a restart interrupted:
// their provider turns or commands died with the process, so each is
// finished as lost, and the sending run resumes it with a new dispatch.
func (a *App) recoverWorkflowRemoteReceipts() {
	if a.store == nil {
		return
	}
	receipts, err := a.store.ListActiveWorkflowRemoteReceipts()
	if err != nil {
		log.Printf("workflow remote: list active receipts: %v", err)
		return
	}
	for _, receipt := range receipts {
		// The worktree's commit is what the work left; the caller keeps it
		// before the checkout is collected.
		a.finishWorkflowRemoteReceipt(receipt.CallerDeviceID, receipt.DispatchID, store.WorkflowReceiptFinished, workflowhost.RemoteOutcome{
			Kind:   engine.OutcomeComputerUnavailable,
			Detail: "that computer restarted while running the work, so it stopped; resume the run to send it again",
		}, "", a.workflowRemoteOutput(receipt.WorktreePath, receipt.InputCommit), nil)
	}
}

// startWorkflowRemoteReconciler runs the initiating half's reconciler for the
// life of the app. A build without remote access has no peer to reconcile.
func (a *App) startWorkflowRemoteReconciler() {
	runner := a.workflowApplication().Runner()
	if runner == nil || !buildvariant.RemoteAccess {
		return
	}
	ctx := a.lifeCtx()
	a.unattendedLoops.Go(func() { runner.RunRemoteReconciler(ctx) })
}

// stopWorkflowRemoteHosting refuses new receipts and joins the starts in
// flight. The elements themselves are runner attempts, stopped with it.
func (a *App) stopWorkflowRemoteHosting() {
	a.workflowRemote.work.Stop()
	a.workflowRemote.work.Wait()
}
