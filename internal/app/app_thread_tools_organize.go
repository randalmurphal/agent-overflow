package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadapp"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// The organizing half of threadtools.App: thread_update and thread_group.
//
// Both go through the bindings the sidebar itself calls, so every change a
// model makes shows up live in every attached client: one thread:updated
// frame per patched thread, a thread-group:updated frame for a group this
// call created, renamed or deleted, and the archive path's own
// session teardown. Nothing here writes a row the sidebar does not already
// know how to render.
//
// The per-id contract is the spec's: the whole patch is validated against a
// thread before that thread is touched, a refusal names the thread and the
// reason and leaves it untouched, and the other ids in the call still
// apply.

// UpdateThreads applies one organize patch to threads on this computer.
func (t threadToolsApp) UpdateThreads(ctx context.Context, caller threadtools.Caller, call threadtools.UpdateCall) (threadtools.UpdateReport, error) {
	patch := threadapp.OrganizePatch{
		Title:     call.Title,
		Archived:  call.Archived,
		Pin:       call.Pin,
		Group:     call.Group,
		Placement: call.Placement,
	}
	// A refusal that belongs to the patch itself is the same answer for
	// every id, so it refuses the call rather than filling fifty rows with
	// one sentence.
	if err := patch.Validate(); err != nil {
		return threadtools.UpdateReport{}, threadToolsOrganizeError("", err)
	}
	if len(call.ThreadIDs) == 0 {
		return threadtools.UpdateReport{}, errorsx.Public(threadtools.CodeInvalidRequest, "Name at least one thread to update.", nil)
	}

	report := threadtools.UpdateReport{Results: make([]threadtools.ThreadUpdateResult, 0, len(call.ThreadIDs))}
	for _, threadID := range call.ThreadIDs {
		report.Results = append(report.Results, t.updateOneThread(ctx, caller, threadID, patch))
	}
	return report, nil
}

// updateOneThread applies the patch to one thread and reports that thread's
// own outcome. It never returns an error: one thread's refusal is a row in
// the result, and the ids behind it are still applied.
func (t threadToolsApp) updateOneThread(ctx context.Context, caller threadtools.Caller, threadID string, patch threadapp.OrganizePatch) threadtools.ThreadUpdateResult {
	result := threadtools.ThreadUpdateResult{ThreadID: threadID}
	// Resolution already named a thread on this computer, but a thread can
	// be deleted or handed to another computer between then and now, so the
	// row is rechecked here rather than assumed.
	thread, err := t.localThread(threadID)
	if err != nil {
		result.Error, result.ErrorCode = organizeRefusal(threadID, err)
		return result
	}
	result.Title = thread.Title
	if threadID == caller.ThreadID && patch.Archived != nil && *patch.Archived {
		result.Error = "A thread cannot archive itself. Archive it from another thread, or leave it to the user."
		result.ErrorCode = threadtools.CodeIsCaller
		return result
	}
	if refusal, err := t.refuseFreeingOwnChain(caller, threadID, patch); err != nil || refusal != "" {
		result.Error, result.ErrorCode = refusal, threadtools.CodeInvalidRequest
		if err != nil {
			result.Error, result.ErrorCode = organizeRefusal(threadID, err)
		}
		return result
	}

	applied, err := t.app.applyThreadOrganizePatch(ctx, threadID, patch)
	if err != nil {
		result.Error, result.ErrorCode = organizeRefusal(threadID, err)
		return result
	}
	if applied.Thread.Title != "" {
		result.Title = applied.Thread.Title
	}
	result.Updated = true
	for _, worker := range applied.archive.workers {
		notArchived := threadtools.WorkerNotArchived{ThreadID: worker.threadID, Computer: worker.computer, Pending: worker.pending}
		if worker.computer != "" {
			// A worker on another computer: the report is this computer's own.
			notArchived.Error = worker.err.Error()
		} else {
			notArchived.Error, notArchived.ErrorCode = organizeRefusal(worker.threadID, worker.err)
		}
		result.WorkersNotArchived = append(result.WorkersNotArchived, notArchived)
	}
	if cause := applied.archive.cleanup.Unwrap(); cause != nil {
		// The patch applied; the error is what may still be running or open,
		// for the agent to pass on. The causes may name paths and queries;
		// the host log keeps them.
		log.Printf("thread tools: archive thread %s: %v", threadID, cause)
		result.Error, result.ErrorCode = applied.archive.cleanup.message(), threadtools.CodeCleanupFailed
	}
	return result
}

// refuseFreeingOwnChain refuses a placement or group change that would
// lift the sub-thread limit the caller works under: one of a thread on the
// caller's own delegation chain, itself included, that is a sub-thread. A
// move into the sidebar ends that thread's delegation (store.SubThreadLevel),
// which is the user's to decide, not the chain's.
func (t threadToolsApp) refuseFreeingOwnChain(caller threadtools.Caller, threadID string, patch threadapp.OrganizePatch) (string, error) {
	if patch.Group == nil && (patch.Placement == nil || *patch.Placement == store.PlacementOwned) {
		return "", nil
	}
	chain, err := t.app.store.DelegationChain(caller.ThreadID)
	if err != nil || !slices.Contains(chain, threadID) {
		return "", err
	}
	level, err := t.app.store.SubThreadLevel(threadID)
	if err != nil || level == 0 {
		return "", err
	}
	return "Only the user can move this thread into the sidebar or a group: it is a sub-thread on the chain that delegated your work, and the move would free that chain from the sub-thread limit.", nil
}

// applyThreadOrganizePatch is the write itself, with the locks, the events
// and the archive side effects the sidebar's own bindings carry.
//
// Archiving releases the thread's provider session (app_thread_archive.go
// says why), and that release is serialized by the ACTION lock, so a patch
// that archives takes action then mutation, the order transfer takes, and
// never the reverse. A patch that does not archive takes the mutation lock
// alone, exactly as the pin and rename bindings do.
func (a *App) applyThreadOrganizePatch(ctx context.Context, threadID string, patch threadapp.OrganizePatch) (organizeApplied, error) {
	result, work, err := a.applyThreadOrganizePatchLocked(ctx, threadID, patch)
	if err != nil {
		return organizeApplied{}, err
	}
	applied := organizeApplied{OrganizeResult: result}
	if work != nil {
		// The same cleanup and cascade the archive binding runs, through the
		// same door, for the archive this patch made: the requests this
		// thread is waiting on end, its wakes are disarmed and what the app
		// queued for it is withdrawn, the commands it started elsewhere are
		// cancelled, and its workers are archived. The archive itself is
		// already durable, so what of that failed is reported beside the
		// change that landed rather than turned into a refusal of it.
		applied.archive = a.finishArchive(*work, reachNow)
	}
	return applied, nil
}

// organizeApplied is a patch that applied, with what its archive, if it
// made one, could not finish.
type organizeApplied struct {
	threadapp.OrganizeResult
	archive archiveOutcome
}

func (a *App) applyThreadOrganizePatchLocked(ctx context.Context, threadID string, patch threadapp.OrganizePatch) (threadapp.OrganizeResult, *restingThreadWork, error) {
	archiving := patch.Archived != nil && *patch.Archived
	// Stamped before the locks, for the same reason ArchiveThread stamps it
	// there: waiting for the lock is exactly the window in which this
	// archive can go stale, and stopArchivedThreadSession re-checks against
	// this instant.
	requestedAt := time.Now().UnixMilli()
	if archiving {
		// As ArchiveThread closes it (archiveThreadLocked).
		reopen := a.resting.close(threadID)
		defer reopen()
		unlockAction := a.threadLocks().Lock(threadID)
		defer unlockAction()
	}
	result, work, err := a.applyThreadOrganizePatchMutable(ctx, threadID, patch)
	if err != nil {
		return threadapp.OrganizeResult{}, nil, err
	}
	// The session stops after the mutation lock is released, as the archive
	// binding's does: its teardown takes that lock to drop the queue, and a
	// queue write after the flip refuses the archived thread. The workers
	// to archive are read after it, under the action lock.
	if work != nil {
		a.beginArchiveWalk(threadID)
		if work.captured {
			a.stopArchivedThreadSession(work, requestedAt)
		}
		a.readArchivedWorkers(work)
	}
	return result, work, nil
}

// applyThreadOrganizePatchMutable writes the patch and announces it under
// the thread's mutation lock. A patch that archives the thread captures, in
// the same critical section, the work that archive stops
// (captureRestingThreadWork); a repeated archive captures nothing of the
// thread's own, and still goes on to its workers.
func (a *App) applyThreadOrganizePatchMutable(ctx context.Context, threadID string, patch threadapp.OrganizePatch) (threadapp.OrganizeResult, *restingThreadWork, error) {
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return threadapp.OrganizeResult{}, nil, err
	}
	defer unlock()

	result, err := a.threadApplication().ApplyOrganizePatch(threadID, patch)
	if err != nil {
		return threadapp.OrganizeResult{}, nil, err
	}
	var work *restingThreadWork
	switch {
	case result.ArchivedChanged && result.Thread.Archived:
		captured := a.captureRestingThreadWork(threadID, archiveRest)
		work = &captured
	case patch.Archived != nil && *patch.Archived && result.Thread.Archived:
		work = &restingThreadWork{threadID: threadID}
	case result.ArchivedChanged:
		// The completions the archive held are the watcher's again.
		a.nudgeRemoteWatches()
	}
	// The group frame goes first: a client that receives the thread's new
	// groupId before it has the group row has nowhere to render the thread.
	if result.CreatedGroup != nil {
		a.emitThreadGroup("create", *result.CreatedGroup)
	}
	switch {
	case !result.Changed:
	case result.ArchivedChanged && result.Thread.Archived:
		// An archive closes the panes that show the thread.
		a.announceThread(triage.ThreadActionUnlisted, result.Thread.ID)
	default:
		// An unarchive, a group move or a placement goes out by the
		// listing change its write read: an owned worker or a never-sent
		// thread nothing makes real stays off the list as `full`, and
		// anything else is a whole-row update of a row already there.
		a.announcePlacement(result.Thread.ID, result.Listing)
	}
	return result, work, nil
}

// UpdateGroup renames or deletes one group of this computer.
func (t threadToolsApp) UpdateGroup(ctx context.Context, caller threadtools.Caller, call threadtools.GroupCall) (threadtools.GroupReport, error) {
	if err := validateGroupCall(call); err != nil {
		return threadtools.GroupReport{}, err
	}
	group, err := t.resolveToolGroup(ctx, caller, call)
	if err != nil {
		return threadtools.GroupReport{}, err
	}
	report := threadtools.GroupReport{GroupID: group.ID, Group: group.Name, ProjectID: group.ProjectID}

	switch {
	case call.Delete:
		// Counted before the delete: afterwards the members carry no group
		// and there is nothing left to count.
		ungrouped, err := t.app.threadApplication().GroupMemberCount(group)
		if err != nil {
			return threadtools.GroupReport{}, threadToolsOrganizeError(group.ID, err)
		}
		if err := t.app.DeleteThreadGroup(group.ID); err != nil {
			return threadtools.GroupReport{}, threadToolsOrganizeError(group.ID, err)
		}
		report.Action, report.Ungrouped = "deleted", ungrouped
	default:
		renamed, err := t.app.RenameThreadGroup(group.ID, call.Rename)
		if err != nil {
			return threadtools.GroupReport{}, threadToolsOrganizeError(group.ID, err)
		}
		report.Group, report.Action = renamed.Name, "renamed"
	}
	return report, nil
}

// validateGroupCall repeats the tool layer's shape checks inside the API,
// so a caller that reaches this method by another route cannot skip them.
func validateGroupCall(call threadtools.GroupCall) error {
	named := 0
	if strings.TrimSpace(call.Group) != "" {
		named++
	}
	if strings.TrimSpace(call.GroupID) != "" {
		named++
	}
	if named != 1 {
		return errorsx.Public(threadtools.CodeInvalidRequest, "Name the group with group plus project_id, or with group_id, and not both.", nil)
	}
	if (strings.TrimSpace(call.Rename) != "") == call.Delete {
		return errorsx.Public(threadtools.CodeInvalidRequest, "Pass exactly one of rename or delete.", nil)
	}
	return nil
}

// resolveToolGroup finds the group a thread_group call names: by id, or by
// name inside one project. A named group with no project_id resolves in the
// CALLER's own project, which is the project the model is working in and
// the only one it can mean without saying so.
func (t threadToolsApp) resolveToolGroup(ctx context.Context, caller threadtools.Caller, call threadtools.GroupCall) (store.ThreadGroup, error) {
	if id := strings.TrimSpace(call.GroupID); id != "" {
		group, err := t.app.store.GetThreadGroup(id)
		if err != nil {
			return store.ThreadGroup{}, errorsx.Public(threadtools.CodeNotFound,
				fmt.Sprintf("No thread group %s on this computer. thread_options lists the groups of each project.", id), err)
		}
		return group, nil
	}

	name := strings.TrimSpace(call.Group)
	projectID := strings.TrimSpace(call.ProjectID)
	if projectID == "" {
		thread, err := t.localThread(caller.ThreadID)
		if err != nil {
			return store.ThreadGroup{}, errorsx.Public(threadtools.CodeInvalidRequest,
				"Name the project the group is in with project_id: a group belongs to one project.", err)
		}
		projectID = thread.ProjectID
	}
	if projectID == "" {
		return store.ThreadGroup{}, errorsx.Public(threadtools.CodeInvalidRequest,
			"Name the project the group is in with project_id: a group belongs to one project.", nil)
	}
	group, found, err := t.app.threadApplication().FindGroup(projectID, name)
	if err != nil {
		return store.ThreadGroup{}, threadToolsOrganizeError("", err)
	}
	if !found && strings.TrimSpace(call.ProjectID) != "" {
		// A group the call's own project_id cannot hold may be a
		// mistyped project id; that refusal lists the projects there are.
		if err := t.requireToolProject(ctx, projectID); err != nil {
			return store.ThreadGroup{}, err
		}
	}
	if !found {
		return store.ThreadGroup{}, errorsx.Public(threadtools.CodeNotFound,
			fmt.Sprintf("No group named %q in project %s. thread_options lists the groups of each project; thread_update with group creates one.", name, projectID), nil)
	}
	return group, nil
}

// organizeRefusal renders one thread's refusal for its result row: a code
// the model can act on and prose that says what to do instead.
func organizeRefusal(threadID string, err error) (message, code string) {
	public := threadToolsOrganizeError(threadID, err)
	code, message, _ = errorsx.PublicDetails(public)
	return message, code
}

// threadToolsOrganizeError turns a store or service failure into the public
// refusal the model reads. Everything this package knows how to explain has
// a code; an unexpected failure keeps its cause in the host log and reaches
// the model as prose with no code, because inventing one would tell the
// model a retry rule that does not exist.
func threadToolsOrganizeError(threadID string, err error) error {
	if err == nil {
		return nil
	}
	if _, _, ok := errorsx.PublicDetails(err); ok {
		return err
	}
	var moved *store.ThreadTransferError
	var taken *store.AssistantNameTakenError
	switch {
	case errors.As(err, &taken):
		return errorsx.Public(threadtools.CodeInvalidRequest, fmt.Sprintf(
			"That thread is an assistant's, and its title is its name: the assistant %q (thread %s) already has that name. Names are unique on this computer, ignoring case.",
			taken.Name, taken.ThreadID), err)
	case errors.Is(err, threadapp.ErrEmptyThreadTitle):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"A title is trimmed, and an empty title is refused. Omit title to leave it alone.", err)
	case errors.Is(err, threadapp.ErrThreadHasNoProject):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"That thread belongs to no project, and a group belongs to one project, so it cannot join a group.", err)
	case errors.Is(err, store.ErrThreadGroupGone):
		return errorsx.Public(threadtools.CodeNotFound,
			"That group is no longer in this project. Read the groups again with thread_options.", err)
	case errors.Is(err, store.ErrEmptyThreadGroupName):
		return errorsx.Public(threadtools.CodeInvalidRequest, "A group name is trimmed, and a blank one is refused.", err)
	case errors.Is(err, store.ErrStandingAgentGrouped):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"That thread is an assistant's, and an assistant is not grouped: it has a sidebar row of its own.", err)
	case errors.Is(err, store.ErrStandingAgentPlaced):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"That thread is an assistant's, and an assistant always has its own sidebar row: it takes no placement.", err)
	case errors.Is(err, store.ErrPlacementOutsideProjects):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"That thread is outside every project, a helper or past thread of an assistant, and belongs to the assistant: it takes no placement.", err)
	case errors.Is(err, store.ErrThreadNotSpawned):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"No thread on this computer spawned that thread, so no thread can own it and it keeps its sidebar row. Use standalone, or group it.", err)
	case errors.Is(err, store.ErrPlacementNeedsGroup):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"That thread is in no group, so placement grouped needs group, the name of the group to put it in.", err)
	case errors.Is(err, threadapp.ErrPlacementContradictsGroup):
		return errorsx.Public(threadtools.CodeInvalidRequest,
			"group and placement disagree: a group name means grouped, and group null cannot be grouped.", err)
	case errors.Is(err, store.ErrInvalidPlacement):
		return errorsx.Public(threadtools.CodeInvalidRequest, "placement must be owned, grouped or standalone.", err)
	case errors.Is(err, store.ErrThreadGone), errors.Is(err, store.ErrNotFound), errors.As(err, &moved):
		return threadToolsNotFound(threadID)
	}
	log.Printf("thread tools: organize %s: %v", threadID, err)
	return errorsx.Public("", "That change could not be applied on this computer, and nothing was changed.", err)
}
