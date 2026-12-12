package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sync"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmcp"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/catalog"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflowapp"
	"agent-overflow/internal/workflowtools"
)

// ao-workflow-tools: workflow runs, definitions and campaign memory for agent
// sessions (docs/specs/agent-workflow-tools.md). It rides the thread tools'
// transport and capability URLs. The caller's authority is derived once, when
// the session registers, from the same scope the session's credential carries
// (deriveCallerScope): a phase's grants come from its run's frozen snapshot,
// so a definition edited mid-run cannot widen them.

const workflowMCPName = workflowtools.MCPServerName

// workflowMCPAccess is what one capability URL acts as: the session it was
// issued to, the scope the bound workflow methods authorize rows against, and
// the caller the tool list and the grant checks are computed from.
type workflowMCPAccess struct {
	ThreadID     string
	SessionToken string
	Scope        transport.CallerScope
	Caller       workflowtools.Caller
}

type appWorkflowMCP struct {
	once   sync.Once
	server *threadmcp.Server[workflowMCPAccess]
	tools  *workflowtools.Server
}

// WorkflowToolsAllowedTool is the Claude allowlist entry that admits every
// ao-workflow-tools call without a prompt, on both Claude providers.
const WorkflowToolsAllowedTool = "mcp__" + workflowMCPName + "__*"

func (a *App) workflowMCPServer() *threadmcp.Server[workflowMCPAccess] {
	a.workflowMCP.once.Do(func() {
		a.workflowMCP.tools = workflowtools.New(workflowToolsAdapter{a})
		server := threadmcp.New(workflowMCPName, "", func(access workflowMCPAccess) []map[string]any {
			return a.workflowMCP.tools.Tools(access.Caller)
		}, a.callWorkflowMCP)
		server.SetInstructionsFunc(func(access workflowMCPAccess) string {
			return a.workflowMCP.tools.Instructions(access.Caller)
		})
		a.workflowMCP.server = server
	})
	return a.workflowMCP.server
}

func (a *App) workflowToolsServer() *workflowtools.Server {
	a.workflowMCPServer()
	return a.workflowMCP.tools
}

// workflowMCPConfigForThread registers the thread's session and returns its
// server entry. Every Claude, claude-tui and Codex session that belongs to a
// project gets one: an interactive thread with every tool, a workflow phase or
// unit with the tools its grants and access admit. A projectless thread has no
// project to run workflows in and gets none.
func (a *App) workflowMCPConfigForThread(thread store.Thread, sessionToken string, sessionScope sessionScope) (map[string]any, error) {
	if !provider.CapabilitiesForProvider(thread.Provider).SupportsWorkflowMCP {
		return nil, nil
	}
	scope, ok, err := sessionScope()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return a.workflowMCPServer().RegisterThread(thread.ID, sessionToken, workflowMCPAccess{
		ThreadID: thread.ID, SessionToken: sessionToken, Scope: scope, Caller: workflowCaller(thread, scope),
	})
}

// workflowCaller is the tool-level authority of a thread's session.
func workflowCaller(thread store.Thread, scope transport.CallerScope) workflowtools.Caller {
	return workflowtools.Caller{
		ThreadID: thread.ID, Phase: scope.IsPhase(), Grants: scope.Grants,
		// The access the phase or unit froze, not the session's runtime mode:
		// the mode can be changed on a live thread, the declaration cannot.
		ReadOnly:       scope.IsPhase() && def.Access(scope.Access) != def.AccessWrite,
		MaxWaitSeconds: provider.CapabilitiesForProvider(thread.Provider).EffectiveMaxMCPWaitSeconds(workflowtools.MaxWaitSeconds),
	}
}

// callWorkflowMCP runs one tool. The session must still be the one the
// capability was issued to; the bound workflow methods then read the
// session's scope off the context for row-level authorization.
func (a *App) callWorkflowMCP(w http.ResponseWriter, ctx context.Context, req threadmcp.Request, access workflowMCPAccess) {
	live, ok := a.sessionManager().get(access.ThreadID)
	if !ok || live.Token != access.SessionToken {
		threadmcp.WriteToolError(w, req.ID, errorsx.Public("workflow_session_inactive",
			"The agent session is no longer active. Resume the conversation before using workflow tools.", nil))
		return
	}
	call, err := threadmcp.DecodeToolCall(req.Params)
	if err != nil {
		threadmcp.WriteError(w, req.ID, http.StatusOK, -32602, "invalid tools/call params")
		return
	}
	// The work the call starts is the session's that authenticated it
	// (admitWork), however long the call takes to get there.
	scope := access.Scope
	scope.Session = access.SessionToken
	ctx = transport.WithCallerScope(ctx, scope)
	result, err := a.workflowToolsServer().Call(ctx, access.Caller, call.Name, call.Arguments)
	if err != nil {
		if _, _, public := errorsx.PublicDetails(err); !public {
			log.Printf("workflow tools: %s on %s: %v", call.Name, access.ThreadID, err)
			err = errorsx.Public(workflowtools.CodeFailed, "Workflow tools could not complete that call.", err)
		}
		threadmcp.WriteToolError(w, req.ID, err)
		return
	}
	threadmcp.WriteToolJSON(w, req.ID, result)
}

// withWorkflowMCPRow shows the workflow tools in a thread's MCP menu. They are
// part of every project session rather than a per-conversation choice, so the
// row carries no toggle.
func (a *App) withWorkflowMCPRow(thread store.Thread, rows []ThreadMCPServer, live bool, scope sessionScope) []ThreadMCPServer {
	if !provider.CapabilitiesForProvider(thread.Provider).SupportsWorkflowMCP {
		return rows
	}
	if _, ok, err := scope(); err != nil || !ok {
		return slices.DeleteFunc(rows, func(row ThreadMCPServer) bool { return row.Name == workflowMCPName })
	}
	source := mcpRowSourceConfig
	if live {
		source = mcpRowSourceSession
	}
	for i := range rows {
		if rows[i].Name != workflowMCPName {
			continue
		}
		rows[i].Source = source
		rows[i].Disabled = false
		rows[i].ToggleDisabledReason = workflowToolsAlwaysOn
		return rows
	}
	return append(rows, ThreadMCPServer{
		Provider: thread.Provider, Name: workflowMCPName, Status: string(mcpstatus.StatusNotStarted),
		Source: source, ToggleDisabledReason: workflowToolsAlwaysOn,
	})
}

const workflowToolsAlwaysOn = "Workflow tools are part of every project session."

// errWorkflowToolsAlwaysOn refuses switching the workflow tools off a thread.
var errWorkflowToolsAlwaysOn = errors.New("set thread mcp server enabled: workflow tools are part of every project session")

// workflowToolsAdapter implements workflowtools.App over the bound workflow
// methods. Every call carries the session's scope on ctx (callWorkflowMCP),
// which is what the methods authorize rows against.
type workflowToolsAdapter struct{ a *App }

func (w workflowToolsAdapter) projectSlug(ctx context.Context) (string, error) {
	scope, err := requireCallerScope(ctx)
	if err != nil {
		return "", err
	}
	project, err := w.a.store.GetProject(scope.ProjectID)
	if err != nil {
		return "", fmt.Errorf("load project %s: %w", scope.ProjectID, err)
	}
	return project.Slug, nil
}

func (w workflowToolsAdapter) ListWorkflows(ctx context.Context) (catalog.Listing, error) {
	slug, err := w.projectSlug(ctx)
	if err != nil {
		return catalog.Listing{}, err
	}
	return catalog.List(w.a.workflowDataRoot(), slug)
}

func (w workflowToolsAdapter) ValidateWorkflow(ctx context.Context, id, path string) (def.ValidationResult, error) {
	slug, err := w.projectSlug(ctx)
	if err != nil {
		return def.ValidationResult{}, err
	}
	if path != "" {
		return catalog.ValidatePath(w.a.workflowDataRoot(), slug, path)
	}
	return catalog.ValidateID(w.a.workflowDataRoot(), slug, id)
}

func (w workflowToolsAdapter) ScaffoldWorkflow(ctx context.Context, starter, id string, project bool) (catalog.ScaffoldResult, error) {
	slug, err := w.projectSlug(ctx)
	if err != nil {
		return catalog.ScaffoldResult{}, err
	}
	if !project {
		slug = ""
	}
	return catalog.Scaffold(w.a.workflowDataRoot(), starter, id, slug)
}

func (w workflowToolsAdapter) StartRun(ctx context.Context, input workflowtools.StartInput) (workflowtools.Started, error) {
	start := WorkflowAgentStartInput{
		WorkflowID: input.WorkflowID, Scope: input.Scope, Goal: input.Goal, Seeds: input.Seeds,
		BaseBranch: input.BaseBranch, StepMode: input.StepMode,
		Computer: input.Computer, Profiles: input.Profiles,
	}
	var hold workflowtools.WakeHold
	if input.HoldWake {
		start.beforeBind = func(itemID string) { hold = w.HoldWake(ctx, itemID) }
	}
	result, err := w.a.workflowAgentStartRun(ctx, start)
	if err != nil {
		if hold != nil {
			hold.Release(nil)
		}
		return workflowtools.Started{}, err
	}
	started := workflowtools.Started{RunID: result.ItemID, Result: result}
	if hold != nil {
		started.Hold = hold
	}
	return started, nil
}

func (w workflowToolsAdapter) RunStatus(ctx context.Context, runID string) (workflowtools.Observed, error) {
	view, err := w.a.workflowApplication().RunStatus(ctx, runID)
	if err != nil {
		return workflowtools.Observed{}, err
	}
	return workflowtools.Observed{
		Cursor: view.WatchCursor, Resting: view.Resting, State: view.State, Reason: view.Reason,
		PhaseID: view.CurrentPhaseID, Result: projectWorkflowRunView(view),
	}, nil
}

// HoldWake holds the run's wakes to the calling session's thread. A caller
// with no readable scope cannot be woken, so it gets a hold that holds
// nothing.
func (w workflowToolsAdapter) HoldWake(ctx context.Context, runID string) workflowtools.WakeHold {
	scope, err := requireCallerScope(ctx)
	if err != nil || !scope.IsInteractive() {
		return noWakeHold{}
	}
	return responseWakeHold{ctx: ctx, hold: w.a.workflowApplication().HoldRestWake(runID, scope.ThreadID)}
}

// responseWakeHold releases once the call's response has left the transport
// (threadmcp.AfterResponse). A returned rest is delivered only if that
// response was written: a client that hung up, a stopped session or a failed
// write never received it, so the rest the hold kept back still wakes the
// thread.
type responseWakeHold struct {
	ctx  context.Context
	hold *workflowapp.WakeHold
}

func (h responseWakeHold) Release(returned *workflowtools.Rest) {
	threadmcp.AfterResponse(h.ctx, func(written bool) {
		if returned == nil || !written {
			h.hold.Release(nil)
			return
		}
		h.hold.Release(&workflowapp.ReturnedRest{
			Cursor: returned.Cursor, State: returned.State, Reason: returned.Reason, PhaseID: returned.PhaseID,
		})
	})
}

// admitCallerWork admits a control that sets a run going again for the
// calling session's thread (admitWork), so a rest of the thread does not
// have its runs resumed under it. A caller with no readable scope is
// refused by the control itself.
func (w workflowToolsAdapter) admitCallerWork(ctx context.Context) (func(), error) {
	scope, err := requireCallerScope(ctx)
	if err != nil {
		return func() {}, nil
	}
	return w.a.admitWork(scope.ThreadID, scope.Session)
}

type noWakeHold struct{}

func (noWakeHold) Release(*workflowtools.Rest) {}

func (w workflowToolsAdapter) WatchRun(ctx context.Context, input workflowtools.WatchInput) (workflowtools.Watched, error) {
	result, err := w.a.workflowAgentWatchRun(ctx, WorkflowAgentWatchInput{
		ItemID: input.RunID, Cursor: input.Cursor, Tree: input.Tree,
		WaitMillis: max(input.Wait.Milliseconds(), 1),
	})
	if err != nil {
		return workflowtools.Watched{}, err
	}
	return workflowtools.Watched{
		Cursor: result.Cursor, Transitions: len(result.Transitions), Resting: result.Run.Resting, Result: result,
	}, nil
}

func (w workflowToolsAdapter) RunBoundThread(ctx context.Context, runID string) (string, error) {
	scope, err := requireCallerScope(ctx)
	if err != nil {
		return "", err
	}
	item, err := w.a.scopedRun(scope, runID, "workflow run notify", true)
	if err != nil {
		return "", err
	}
	return item.OriginThreadID, nil
}

func (w workflowToolsAdapter) RunOutput(ctx context.Context, runID string) (any, error) {
	return w.a.workflowAgentRunOutput(ctx, runID)
}

func (w workflowToolsAdapter) InspectRun(ctx context.Context, input workflowtools.InspectInput) (any, error) {
	return w.a.workflowAgentInspectRun(ctx, WorkflowAgentInspectInput{
		ItemID: input.RunID, PhaseID: input.PhaseID, Attempt: input.Attempt,
	})
}

func (w workflowToolsAdapter) RunNarrative(ctx context.Context, input workflowtools.NarrativeInput) (any, error) {
	return w.a.workflowAgentRunNarrative(ctx, WorkflowAgentNarrativeInput{
		ItemID: input.RunID, PhaseID: input.PhaseID, Attempt: input.Attempt, UnitID: input.UnitID,
	})
}

func (w workflowToolsAdapter) ListRuns(ctx context.Context, activeOnly bool) (any, error) {
	return w.a.workflowAgentListRuns(ctx, activeOnly)
}

func (w workflowToolsAdapter) ControlRun(ctx context.Context, input workflowtools.ControlInput) (workflowtools.ControlDone, error) {
	// Stopping a run starts no work, so only the actions that start a turn
	// are admitted as the caller's work.
	switch input.Action {
	case workflowtools.ControlActionPause, workflowtools.ControlActionCancel, workflowtools.ControlActionSoftStop,
		workflowtools.ControlActionCleanup:
	case workflowtools.ControlActionResume, workflowtools.ControlActionRerun,
		workflowtools.ControlActionRetryUnit, workflowtools.ControlActionRetryFailedUnits:
		done, err := w.admitCallerWork(ctx)
		if err != nil {
			return workflowtools.ControlDone{}, err
		}
		defer done()
	default:
		return workflowtools.ControlDone{}, fmt.Errorf("unknown run action %q", input.Action)
	}
	var err error
	switch input.Action {
	case workflowtools.ControlActionPause:
		err = w.a.WorkflowPauseItem(ctx, input.RunID)
	case workflowtools.ControlActionCancel:
		err = w.a.WorkflowCancelItem(ctx, input.RunID)
	case workflowtools.ControlActionResume:
		if input.At != "" {
			armed, err := w.a.WorkflowScheduleResume(ctx, input.RunID, input.At)
			return workflowtools.ControlDone{ArmedAt: armed}, err
		}
		err = w.a.WorkflowResumeItem(ctx, input.RunID, input.PhaseID, input.RefreshDef)
	case workflowtools.ControlActionRerun:
		err = w.a.WorkflowRerunItem(ctx, input.RunID, input.Guidance, input.RefreshDef)
	case workflowtools.ControlActionSoftStop:
		err = w.a.WorkflowRequestSoftStop(ctx, input.RunID, !input.Clear)
	case workflowtools.ControlActionRetryUnit:
		err = w.a.WorkflowRetryUnit(ctx, input.RunID, input.UnitID, input.Note)
	case workflowtools.ControlActionRetryFailedUnits:
		err = w.a.WorkflowRetryFailedUnits(ctx, input.RunID, input.Note)
	case workflowtools.ControlActionCleanup:
		result, err := w.a.WorkflowCleanupItem(ctx, input.RunID)
		if err != nil {
			return workflowtools.ControlDone{}, err
		}
		cleanup := &workflowtools.Cleanup{
			Removed: result.Removed, Retained: make([]workflowtools.KeptCheckout, 0, len(result.Retained)),
		}
		for _, kept := range result.Retained {
			cleanup.Retained = append(cleanup.Retained, workflowtools.KeptCheckout(kept))
		}
		return workflowtools.ControlDone{Cleanup: cleanup}, nil
	}
	return workflowtools.ControlDone{}, err
}

func (w workflowToolsAdapter) AmendSeeds(ctx context.Context, runID string, seeds json.RawMessage) (any, error) {
	return w.a.workflowAgentAmendSeeds(ctx, WorkflowAgentAmendSeedsInput{ItemID: runID, Seeds: seeds})
}

func (w workflowToolsAdapter) GuideRun(ctx context.Context, runID, text string) (any, error) {
	return w.a.workflowAgentGuideRun(ctx, WorkflowAgentGuideRunInput{ItemID: runID, Text: text})
}

func (w workflowToolsAdapter) SteerRun(ctx context.Context, input workflowtools.SteerInput) (any, error) {
	return w.a.workflowAgentSteerRun(ctx, WorkflowAgentSteerRunInput{
		ItemID: input.RunID, Text: input.Text, UnitIDs: input.UnitIDs,
		AllUnits: input.AllUnits, FallbackToGuide: input.FallbackToGuide,
	})
}

func (w workflowToolsAdapter) ResolveRun(ctx context.Context, input workflowtools.ResolveInput) error {
	done, err := w.admitCallerWork(ctx)
	if err != nil {
		return err
	}
	defer done()
	switch input.Decision {
	case "approve", "reject":
		return w.a.WorkflowResolveGate(ctx, input.RunID, input.Decision, input.Note)
	case "answer":
		return w.a.WorkflowAnswerQuestion(ctx, input.RunID, input.Answer)
	default:
		return errors.New("decision must be approve, reject or answer")
	}
}

func (w workflowToolsAdapter) AddMemory(ctx context.Context, input workflowtools.MemoryInput) (any, error) {
	return w.a.workflowAgentAddMemory(ctx, WorkflowAgentMemoryInput{
		ItemID: input.RunID, Kind: input.Kind, Text: input.Text, Files: input.Files,
	})
}

func (w workflowToolsAdapter) ListMemory(ctx context.Context, runID, kind string) (any, error) {
	return w.a.workflowAgentListMemory(ctx, WorkflowAgentMemoryListInput{ItemID: runID, Kind: kind})
}

var _ workflowtools.App = workflowToolsAdapter{}

// workflowToolsInstructions is the guide a Codex or agy session receives in
// its prompt (serverGuidesPrompt), computed from the same caller its
// registration carries.
func (a *App) workflowToolsInstructions(threadID string) string {
	// A guide that named tools the session does not have would be worse than
	// none, so a thread whose authority cannot be read gets none; its calls
	// are refused by the same derivation.
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		log.Printf("workflow tools: guide for %s: %v", threadID, err)
		return ""
	}
	scope, ok, err := a.workflowCallerScope(thread)
	if err != nil || !ok {
		if err != nil {
			log.Printf("workflow tools: guide for %s: %v", threadID, err)
		}
		return ""
	}
	return a.workflowToolsServer().Instructions(workflowCaller(thread, scope))
}

// claudeTUIMCPServers is what the interactive provider is handed out of the
// servers a session registered: the workflow tools and nothing else of the
// app's, with their allowlist entry. Whether claude-tui hosts the thread,
// browser or remote tools is a separate decision (docs/decisions.md).
func claudeTUIMCPServers(registered map[string]any) (map[string]any, []string) {
	entry := registered[workflowMCPName]
	if entry == nil {
		return nil, nil
	}
	return map[string]any{workflowMCPName: entry}, []string{WorkflowToolsAllowedTool}
}
