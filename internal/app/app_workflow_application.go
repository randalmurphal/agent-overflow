package app

import (
	"context"
	"encoding/json"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/eventchan"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/store"
	"agent-overflow/internal/usermessage"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/memory"
	"agent-overflow/internal/workflow/wake"
	"agent-overflow/internal/workflowapp"

	"github.com/google/uuid"
)

func (a *App) workflowApplication() *workflowapp.Service {
	a.workflowAppOnce.Do(func() {
		a.workflowApp = workflowapp.New(workflowapp.Deps{
			Store:             a.store,
			DataRoot:          a.workflowDataRoot,
			Memory:            workflowMemory{app: a},
			Git:               func() workflowapp.Git { return workflowGit{Core: a.gitCore(), app: a} },
			Context:           a.lifeCtx,
			ListBranchCommits: gitdiff.ListBranchCommits,
			ProjectProfile: func(projectID string) (workflowapp.DispositionProfile, error) {
				value, err := a.workflowProjectProfile(projectID)
				if err != nil {
					return workflowapp.DispositionProfile{}, err
				}
				return workflowapp.DispositionProfile{
					BaseBranch: value.BaseBranch, Disposition: string(value.Disposition),
				}, nil
			},
			Runs: workflowRuns{app: a},
			RemoveWorktreeKeepingBranch: func(projectID, projectPath, path string) (bool, error) {
				_, err := a.removeProjectWorktree(projectID, projectPath, path, worktreeRemovalPolicy{keepsBranch: true})
				return worktreeRemoved(err), err
			},
			InvalidateWorkspace: func(path string) {
				if a.workspaceFiles != nil {
					a.workspaceFiles.Invalidate(path)
				}
			},
			EmitState: func(event engine.StateEvent) {
				a.emit(engine.ItemStateChannel.With(event))
			},
			EmitError: func(event engine.ErrorEvent) {
				a.emit(engine.ErrorChannel.With(event))
			},
			TriageThreads: workflowTriageThreads{app: a},
			Digest: func(item store.WorkItem, phaseID string, output json.RawMessage, check string) workflowapp.Digest {
				value := workflowTemplateDigest(item, phaseID, output, check)
				return workflowapp.Digest{WhatHappened: value.WhatHappened, WhatItNeeds: value.WhatItNeeds}
			},
			// The ports that act outside the database (the digest generator,
			// auto-disposition, notifications and wakes) wait for the boot's
			// steps before clients: the engine rebuild runs before a trial's
			// commit, and what its transitions owe are provider turns, forge
			// writes and banners a rollback cannot take back. Every caller is
			// off the engine goroutine, which the boot steps call into.
			GenerateDigest: func(_ context.Context, item store.WorkItem, template workflowapp.Digest) (workflowapp.Digest, error) {
				generated, err := a.generateWorkflowDigest(item, WorkflowDigest{
					WhatHappened: template.WhatHappened, WhatItNeeds: template.WhatItNeeds,
				})
				return workflowapp.Digest{WhatHappened: generated.WhatHappened, WhatItNeeds: generated.WhatItNeeds}, err
			},
			Lifecycle: workflowapp.LifecyclePorts{
				AutoDispose: a.autoDisposeWorkflowItem,
			},
			OriginChanged: a.noteWorkflowOriginChange,
			// The thread the run reports to may rest now that its report
			// is in its hands, or will not come.
			ReportSettled: a.noteWorkflowRunChanged,
			Attention: workflowapp.AttentionPorts{
				Notify: func(itemID, title, body string) error {
					if err := a.waitForBootSteps(a.lifeCtx()); err != nil {
						return err
					}
					// Route through the notification queue so concurrent
					// workflow rests serialize with every other publish across
					// socket, OS, and push, and failures log once. Re-check
					// that the run still needs attention so a late detached
					// raise can never overtake a resume/answer/cancel retract.
					a.notifications.queue.Go(func() {
						if !a.workflowApplication().ItemNeedsNotification(itemID) {
							return
						}
						// Keyed on the item, so a run that rests twice replaces
						// its own notification instead of stacking a second one
						// beside a state that is no longer true.
						_ = a.publishNotification(notify.Send{
							ID:    notify.WorkflowNotificationID(itemID),
							Kind:  notify.KindWorkflowAttention,
							Title: title,
							Body:  body,
							Target: notify.Target{
								Kind:       notify.TargetWorkflowItem,
								WorkItemID: itemID,
								BackendID:  a.notificationBackendID(),
							},
						})
					})
					return nil
				},
				Retract: func(itemID string) error {
					if err := a.waitForBootSteps(a.lifeCtx()); err != nil {
						return err
					}
					a.notifications.queue.Go(func() {
						_ = a.publishNotification(notify.MapWorkflowAttentionCleared(itemID))
					})
					return nil
				},
				CanUpgradeDigest: func() bool {
					return a.eventBus.Load() != nil && a.osNotifications != nil
				},
			},
			WakeDelivery: workflowapp.WakeDeliveryPorts{
				// A run's wake is the workflow's report, not the person's. It
				// waits for the boot steps a trial defers, so a run the rebuild
				// resumes reaches a session only once the boot has finished.
				QueueMessage: func(threadID, workflowID string, composed wake.Message, onDurable func()) error {
					if err := a.waitForBootSteps(a.lifeCtx()); err != nil {
						return err
					}
					return a.queueWorkflowWake(threadID, workflowID, composed, onDurable)
				},
			},
			RunBudget: func(ctx context.Context, item store.WorkItem) (*workflowapp.Budget, error) {
				budget, err := a.workflowRunBudget(ctx, item)
				if err != nil || budget == nil {
					return nil, err
				}
				return &workflowapp.Budget{
					Kind: budget.Kind, CeilingTokens: budget.CeilingTokens,
					CeilingUSD: budget.CeilingUSD, CeilingMillis: budget.CeilingMillis,
					SpentTokens: budget.SpentTokens, SpentUSD: budget.SpentUSD,
					ElapsedMillis: budget.ElapsedMillis, Percent: budget.Percent,
					Estimated: budget.Estimated, UnpricedRows: budget.UnpricedRows,
					Exhausted: budget.Exhausted, RootItemID: budget.RootItemID,
				}, nil
			},
		})
	})
	return a.workflowApp
}

// The definitions watcher is workflow runtime state; App only adapts its
// callback onto the stable typed frontend event channel.
func (a *App) startWorkflowDefinitionsWatcher(root string) {
	a.workflowApplication().StartDefinitionsWatcher(root, func() {
		a.emit(eventchan.WorkflowDefinitionsChangedSignal.Event())
	})
}

func projectWorkflowRunView(view workflowapp.RunView) WorkflowAgentRunView {
	out := WorkflowAgentRunView{
		ItemID: view.ItemID, WorkflowID: view.WorkflowID, Goal: view.Goal,
		State: view.State, Reason: view.Reason, CurrentPhaseID: view.CurrentPhaseID,
		CurrentPhaseOrdinal: view.CurrentPhaseOrdinal, PhaseCount: view.PhaseCount,
		ParentItemID: view.ParentItemID, Resting: view.Resting,
		StartedAt: view.StartedAt, EndedAt: view.EndedAt, Seeds: view.Seeds,
		PendingGuidance: view.PendingGuidance,
	}
	if view.Budget != nil {
		out.Budget = &WorkflowAgentRunBudget{
			Kind: view.Budget.Kind, CeilingTokens: view.Budget.CeilingTokens,
			CeilingUSD: view.Budget.CeilingUSD, CeilingMillis: view.Budget.CeilingMillis,
			SpentTokens: view.Budget.SpentTokens, SpentUSD: view.Budget.SpentUSD,
			ElapsedMillis: view.Budget.ElapsedMillis, Percent: view.Budget.Percent,
			Estimated: view.Budget.Estimated, UnpricedRows: view.Budget.UnpricedRows,
			Exhausted: view.Budget.Exhausted, RootItemID: view.Budget.RootItemID,
		}
	}
	if view.FailedUnits != nil {
		out.FailedUnits = make([]WorkflowAgentFailedUnit, 0, len(view.FailedUnits))
		for _, unit := range view.FailedUnits {
			out.FailedUnits = append(out.FailedUnits, WorkflowAgentFailedUnit{
				UnitID: unit.UnitID, UnitAttempt: unit.UnitAttempt, Note: unit.Note,
			})
		}
	}
	if view.Phases != nil {
		out.Phases = make([]WorkflowAgentPhaseAttempt, 0, len(view.Phases))
		for _, phase := range view.Phases {
			out.Phases = append(out.Phases, projectWorkflowPhaseAttempt(phase))
		}
	}
	return out
}

func projectWorkflowPhaseAttempt(phase workflowapp.PhaseAttempt) WorkflowAgentPhaseAttempt {
	out := WorkflowAgentPhaseAttempt{
		PhaseID: phase.PhaseID, Attempt: phase.Attempt, Status: phase.Status,
		Provider: phase.Provider, Model: phase.Model, Effort: phase.Effort,
		Cause: phase.Cause, Session: phase.Session, Decision: phase.Decision,
		DecisionTarget: phase.DecisionTarget, ExhaustedLoops: phase.ExhaustedLoops,
		OutputOverflow: phase.OutputOverflow,
	}
	if phase.Outputs != nil {
		out.Outputs = make([]WorkflowAgentOutputDigest, 0, len(phase.Outputs))
		for _, digest := range phase.Outputs {
			out.Outputs = append(out.Outputs, WorkflowAgentOutputDigest{Name: digest.Name, Value: digest.Value})
		}
	}
	return out
}

func projectWorkflowInspection(value workflowapp.RunInspection) WorkflowAgentRunInspection {
	out := WorkflowAgentRunInspection{
		Run: projectWorkflowRunView(value.Run), WorktreePath: value.WorktreePath,
		Branch: value.Branch, BaseBranch: value.BaseBranch,
	}
	if value.Children != nil {
		out.Children = make([]WorkflowAgentChildRun, 0, len(value.Children))
		for _, child := range value.Children {
			out.Children = append(out.Children, WorkflowAgentChildRun{
				ItemID: child.ItemID, WorkflowID: child.WorkflowID, Goal: child.Goal,
				State: child.State, Reason: child.Reason, ParentPhaseID: child.ParentPhaseID,
				ParentUnitID: child.ParentUnitID, ParentAttempt: child.ParentAttempt,
			})
		}
	}
	if value.Guidance != nil {
		out.Guidance = make([]WorkflowAgentGuidanceEntry, 0, len(value.Guidance))
		for _, guidance := range value.Guidance {
			out.Guidance = append(out.Guidance, WorkflowAgentGuidanceEntry{
				Text: guidance.Text, At: guidance.At, AgeSeconds: guidance.AgeSeconds,
				By: guidance.By, ByRun: guidance.ByRun,
			})
		}
	}
	if value.Phase != nil {
		phase := value.Phase
		out.Phase = &WorkflowAgentPhaseDetail{
			PhaseID: phase.PhaseID, Attempt: phase.Attempt, Status: phase.Status,
			Provider: phase.Provider, Model: phase.Model, Effort: phase.Effort,
			Cause: phase.Cause, Outputs: phase.Outputs, Decision: phase.Decision,
			DecisionTarget: phase.DecisionTarget, ExhaustedLoops: phase.ExhaustedLoops,
			Units: make([]WorkflowAgentUnitView, 0, len(phase.Units)),
		}
		for _, unit := range phase.Units {
			out.Phase.Units = append(out.Phase.Units, WorkflowAgentUnitView{
				UnitID: unit.UnitID, Kind: unit.Kind, Status: unit.Status,
				UnitAttempt: unit.UnitAttempt, Note: unit.Note, Branch: unit.Branch,
				WorktreePath: unit.WorktreePath, ThreadID: unit.ThreadID,
			})
		}
	}
	return out
}

func projectWorkflowNarrative(value workflowapp.Narrative) WorkflowAgentNarrative {
	return WorkflowAgentNarrative{
		ItemID: value.ItemID, PhaseID: value.PhaseID, Attempt: value.Attempt,
		UnitID: value.UnitID, UnitAttempt: value.UnitAttempt, Path: value.Path,
		Present: value.Present, Bytes: value.Bytes, Truncated: value.Truncated,
		Content: value.Content,
	}
}

func projectWorkflowMemoryLog(value workflowapp.MemoryLog) WorkflowAgentMemoryLog {
	return WorkflowAgentMemoryLog{
		ItemID: value.ItemID, RootID: value.RootID, Path: value.Path,
		Notes: value.Notes, Total: value.Total, Skipped: value.Skipped,
	}
}

// workflowRuns drives runs through the workflow engine for workflowapp.
type workflowRuns struct{ app *App }

func (r workflowRuns) Ready() error {
	_, err := r.app.requireWorkflowEngine()
	return err
}

func (r workflowRuns) ParkDisposition(itemID string) error {
	workflowEngine, err := r.app.requireWorkflowEngine()
	if err != nil {
		return err
	}
	return workflowEngine.ParkDisposition(itemID)
}

func (r workflowRuns) ResolveDisposition(itemID string) error {
	workflowEngine, err := r.app.requireWorkflowEngine()
	if err != nil {
		return err
	}
	return workflowEngine.ResolveDisposition(itemID)
}

func (r workflowRuns) Cancel(itemID string) error {
	workflowEngine, err := r.app.requireWorkflowEngine()
	if err != nil {
		return err
	}
	return workflowEngine.Cancel(itemID)
}

func (r workflowRuns) Resume(ctx context.Context, itemID string) error {
	return r.app.WorkflowResumeItem(ctx, itemID, "", false)
}

// workflowTriageThreads opens and drives a run's PR follow-up thread.
type workflowTriageThreads struct{ app *App }

func (t workflowTriageThreads) Lock(itemID string) func() {
	return t.app.threadLocks().Lock("workflow-item-triage:" + itemID)
}

func (t workflowTriageThreads) Create(input workflowapp.TriageThreadInput) store.Thread {
	return t.app.newWorkflowTriageThread(
		input.ID, input.Project, input.Workspace, input.Branch,
		input.Title, input.Provider, input.Model,
	)
}

func (t workflowTriageThreads) Send(threadID, message string) error {
	_, err := t.app.sendMessageWithOptions(t.app.lifeCtx(), threadID, message, sendMessageOptions{})
	return err
}

func (t workflowTriageThreads) Delete(threadID string) error { return t.app.deleteThread(threadID) }

// workflowMemory is a run's campaign memory for workflowapp.
type workflowMemory struct{ app *App }

func (m workflowMemory) Provenance(threadID, phaseID string) memory.Provenance {
	return m.app.workflowMemoryProvenance(threadID, phaseID)
}

func (m workflowMemory) Record(item store.WorkItem, provenance memory.Provenance, drafts []memory.Draft) (int, error) {
	return m.app.recordWorkflowMemory(item, provenance, drafts)
}

func (m workflowMemory) Tree(item store.WorkItem) (workflowapp.MemoryTree, error) {
	tree, err := m.app.workflowMemoryTreeFor(item)
	return workflowapp.MemoryTree{RootID: tree.RootID, NotesPath: tree.NotesPath, Wave: tree.Wave}, err
}

// workflowGit is the git surface workflow disposition and discard use. Its
// worktree removal is the app's (removeWorkflowWorktree), so the checkouts a
// workflow cleans up are never reported as removed outside the app.
type workflowGit struct {
	*gitops.Core
	app *App
}

func (g workflowGit) RemoveWorktreeForce(projectPath, worktreePath string, force bool) error {
	return g.app.removeWorkflowWorktree(projectPath, worktreePath, force)
}

func projectWorkflowWatch(value workflowapp.WatchResult) WorkflowAgentWatchResult {
	out := WorkflowAgentWatchResult{
		ItemID: value.ItemID, Cursor: value.Cursor, Gap: value.Gap,
		Transitions: make([]WorkflowAgentTransition, 0, len(value.Transitions)),
		Run: WorkflowAgentWatchRunState{
			ItemID: value.Run.ItemID, WorkflowID: value.Run.WorkflowID,
			Goal: value.Run.Goal, State: value.Run.State, Reason: value.Run.Reason,
			PhaseID: value.Run.PhaseID, Resting: value.Run.Resting, Repair: value.Run.Repair,
		},
	}
	for _, transition := range value.Transitions {
		out.Transitions = append(out.Transitions, WorkflowAgentTransition{
			Seq: transition.Seq, At: transition.At, ItemID: transition.ItemID,
			PhaseID: transition.PhaseID, Attempt: transition.Attempt,
			From: transition.From, To: transition.To, Reason: transition.Reason,
			Cause: transition.Cause, Resting: transition.Resting,
		})
	}
	return out
}

// workflowWakeSendIDRoot opens a workflow run's queued wake's send id, so
// its incoming row is withdrawn by send id as every other message the app
// queues for an agent is.
const workflowWakeSendIDRoot = "workflow-wake:"

// queueWorkflowWake queues a run's wake for the thread's agent, and starts
// the thread's session for it when it has none, as a notice's start does
// (startAgentNoticeSession). onDurable runs once the message reaches the
// provider or the composer. The wake is the workflow's report, so a thread a
// delete claimed takes it and its start waits for the decision. An archive
// or a Stop's rest does not refuse it: the engine settles what its wake
// becomes (workflowapp.resolveWakeThread), and neither starts the thread
// for it.
func (a *App) queueWorkflowWake(threadID, workflowID string, composed wake.Message, onDurable func()) error {
	var settled func(string)
	if onDurable != nil {
		settled = func(string) { onDurable() }
	}
	message, err := workflowWakeMessage(workflowID, composed)
	if err != nil {
		return err
	}
	sendID := workflowWakeSendIDRoot + uuid.NewString()
	if _, err := a.registerQueueItem(
		threadID, message.Text(), SendMessageOptions{SendID: sendID},
		injectedQueueOptions{
			preserveDraft: true, onDurable: settled, appWritten: true,
			// The start below is the wake's, as a notice's is: the
			// dispatcher does not start a second one.
			noticeStarts: true,
			origin:       message.Origin(), originWake: message.Attribution().Wake,
		},
	); err != nil {
		return err
	}
	if _, live := a.sessionManager().get(threadID); live {
		return nil
	}
	notice := agentNotice{
		threadID: threadID,
		sendID:   sendID,
		startFailed: func(err error) string {
			return "A workflow run's report is queued for this thread, but the agent could not start: " + err.Error()
		},
	}
	// Refused only once shutdown began: the durable row is the next boot's.
	a.goAgentNoticeWork(threadID, func() { a.startAgentNoticeSession(a.lifeCtx(), notice, false) })
	return nil
}

// workflowWakeMessage is a run's wake (wake.Compose, wake.ComposeProgress),
// attributed to its workflow: the data notice it was composed with, written
// for the agent, then what the row shows, headed by its first line, the
// run's headline.
func workflowWakeMessage(workflowID string, composed wake.Message) (usermessage.AgentMessage, error) {
	return usermessage.Report(agentmeta.ReportWorkflow, usermessage.Reporter{Label: workflowID}, composed.Notice, composed.Data, "")
}
