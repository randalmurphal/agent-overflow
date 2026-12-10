package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/gitapp"
	"agent-overflow/internal/remotejobs"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
)

type RemoteCommandRequest = remotejobs.Request
type RemoteCommand = store.RemoteJob

func (a *App) initRemoteJobs(st *store.Store, dataDir string) error {
	manager, err := remotejobs.New(a.lifeCtx(), st, remotejobs.ProcessRunner(a.groupReaper("remote job"), func() []string {
		env := os.Environ()
		out := make([]string, 0, len(env))
		for _, entry := range env {
			if !strings.HasPrefix(entry, "AO_") {
				out = append(out, entry)
			}
		}
		return out
	}), remotejobs.Options{LogDir: filepath.Join(dataDir, "remote-jobs")})
	if err == nil {
		a.remoteJobs = manager
	}
	return err
}

// remoteCommandOwner uses the authenticated device, never the caller-supplied
// screen ID. Rotation and re-pairing with the same device key retain the owner;
// a different device key cannot read the former device's command output.
func (a *App) remoteCommandOwner(ctx context.Context) (string, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return "local", nil
	}
	state := a.identityState()
	if state == nil {
		return "", errors.New("computer identity is not ready")
	}
	session, reason := state.sessions.Live(sessionID)
	if reason.Refused() {
		return "", transport.AuthRefused(reason.Code())
	}
	return session.DeviceID, nil
}

// RemoteCommandStart acknowledges a durable request before execution. Closing
// the requesting screen or its WebSocket does not cancel the command.
//
//ao:scope terminal:operate
//ao:remote
func (a *App) RemoteCommandStart(ctx context.Context, workspace gitapp.WorkspaceRef, request RemoteCommandRequest) (RemoteCommand, error) {
	endAdmission, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return RemoteCommand{}, errorsx.Public("remote_not_accepted", "The destination could not process this attempt because it stopped or the request ended. Check status, then retry the identical request with the same request_id when connected.", admitErr)
	}
	defer endAdmission()

	if a.remoteJobs == nil {
		return RemoteCommand{}, errorsx.Public("remote_not_ready", "Remote commands are not ready on this computer. Wait for startup to finish and retry with the same request_id.", nil)
	}
	if !entityid.Valid(workspace.ProjectID) {
		return RemoteCommand{}, errorsx.Public("remote_invalid_project", "project_id must be a destination project UUID from remote_computers.", nil)
	}
	_, cwd, err := a.gitApplication().ResolveWorkspace(workspace)
	if errors.Is(err, store.ErrNotFound) {
		return RemoteCommand{}, a.remoteProjectNotFound(workspace.ProjectID, err)
	}
	if err != nil {
		return RemoteCommand{}, err
	}
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return RemoteCommand{}, err
	}
	return a.remoteJobs.Start(owner, workspace.ProjectID, cwd, request)
}

//ao:scope terminal:operate
//ao:route selected
func (a *App) RemoteCommandStatus(ctx context.Context, id string) (RemoteCommand, error) {
	if a.remoteJobs == nil {
		return RemoteCommand{}, errorsx.Public("remote_not_ready", "Remote commands are not ready on this computer. Wait for startup to finish and retry with the same request_id.", nil)
	}
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return RemoteCommand{}, err
	}
	return a.remoteJobs.Get(owner, id)
}

//ao:scope terminal:operate
//ao:route selected
func (a *App) RemoteCommandCancel(ctx context.Context, id string) (RemoteCommand, error) {
	if a.remoteJobs == nil {
		return RemoteCommand{}, errorsx.Public("remote_not_ready", "Remote commands are not ready on this computer. Wait for startup to finish and retry with the same request_id.", nil)
	}
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return RemoteCommand{}, err
	}
	return a.remoteJobs.Cancel(owner, id)
}

// RemoteCommandProjects advertises registered checkouts only, not arbitrary
// files. The receiving computer still validates membership before each start.
//
//ao:scope terminal:operate
//ao:route selected
func (a *App) RemoteCommandProjects(ctx context.Context) ([]RemoteCommandProject, error) {
	rows, err := a.store.ListProjects()
	if err != nil {
		return nil, err
	}
	out := make([]RemoteCommandProject, 0, len(rows))
	scan, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, row := range rows {
		project := RemoteCommandProject{ID: row.ID, Name: row.Name, Path: row.Path}
		if _, err := os.Lstat(filepath.Join(row.Path, ".git")); err == nil {
			worktrees, err := a.gitCore().ListWorktreesContext(scan, row.Path)
			if err != nil {
				project.WorktreesError = remoteErrorText(a.remoteOperationError("inspect project worktrees", "", "", err))
			}
			for _, worktree := range worktrees {
				if info, err := os.Stat(worktree.Path); err != nil || !info.IsDir() {
					continue
				}
				_, path, err := a.gitApplication().ResolveWorkspace(gitapp.WorkspaceRef{ProjectID: row.ID, WorkspacePath: worktree.Path})
				if err == nil {
					project.Worktrees = append(project.Worktrees, RemoteCommandWorktree{Path: path, Branch: worktree.Branch, HEAD: worktree.HEAD})
				}
			}
		}
		out = append(out, project)
	}
	return out, nil
}

type RemoteCommandProject struct {
	ID             string                  `json:"id"`
	Name           string                  `json:"name"`
	Path           string                  `json:"path"`
	Worktrees      []RemoteCommandWorktree `json:"worktrees,omitempty"`
	WorktreesError string                  `json:"worktreesError,omitempty"`
}

type RemoteCommandWorktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
	HEAD   string `json:"head,omitempty"`
}

type AgentComputer struct {
	ID               string                    `json:"id"`
	Name             string                    `json:"name"`
	Enabled          bool                      `json:"enabled"`
	Projects         []RemoteCommandProject    `json:"projects"`
	Error            string                    `json:"error,omitempty"`
	Environment      *RemoteCommandEnvironment `json:"environment,omitempty"`
	EnvironmentError string                    `json:"environmentError,omitempty"`
}

// PairAgentComputer enrolls the selected originating computer with a peer.
// Confirmation still belongs to the destination's existing pairing ceremony;
// this call cannot grant access or enable agent commands by itself.
//
//ao:scope access:admin
//ao:route selected
//ao:stepup
//ao:remote
func (a *App) PairAgentComputer(ctx context.Context, pairingLink string) (BackendAttachment, error) {
	if err := a.requireStepUp(ctx, "pair another computer for agent commands"); err != nil {
		return BackendAttachment{}, err
	}
	return a.AddBackend(pairingLink)
}

// ListAgentComputers is the opt-in configuration on the selected originating
// computer. It does not probe sleeping computers merely to draw settings.
//
//ao:scope terminal:operate
//ao:route selected
func (a *App) ListAgentComputers() ([]AgentComputer, error) {
	if a.backends == nil {
		return []AgentComputer{}, nil
	}
	rows, err := a.backends.List()
	if err != nil {
		return nil, err
	}
	access, err := a.backends.AgentAccess()
	if err != nil {
		return nil, err
	}
	out := make([]AgentComputer, 0, len(rows))
	for _, row := range rows {
		out = append(out, AgentComputer{ID: row.ID, Name: row.Name, Enabled: access[row.ID], Projects: []RemoteCommandProject{}})
	}
	return out, nil
}

//ao:scope terminal:operate
//ao:route selected
//ao:remote
func (a *App) SetAgentComputerEnabled(ctx context.Context, id string, enabled bool) error {
	if a.backends == nil {
		return errNoBackendProfiles
	}
	if enabled {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := a.backends.CheckAgentPeer(probe, id); err != nil {
			return fmt.Errorf("cannot enable agent commands: %w", err)
		}
	}
	if err := a.backends.SetAgentAccess(id, enabled); err != nil {
		return err
	}
	a.signalRemotePeers()
	a.emit(eventchan.AgentComputersChangedSignal.Event())
	return nil
}

func (a *App) remoteAgentScope(ctx context.Context) (transport.CallerScope, error) {
	scope, ok := transport.CallerScopeFrom(ctx)
	if !ok {
		return scope, errorsx.Public("remote_session_required", "Remote tools require an active Agent Overflow agent session. Reopen the conversation and try again.", nil)
	}
	if scope.IsPhase() && !scope.HasGrant("remote-commands") {
		return scope, errorsx.Public("remote_grant_required", "This workflow phase does not grant remote-commands. Ask the user to update the workflow definition before starting a new phase.", nil)
	}
	if !a.remoteMCPServer().ThreadEnabled(scope.ThreadID) {
		return scope, errorsx.Public("remote_tools_disabled", "Remote tools are disabled for this conversation. The user can enable ao-remote-tools in the composer’s MCP menu.", nil)
	}
	if a.backends == nil {
		return scope, errNoBackendProfiles
	}
	return scope, nil
}

// AgentRemoteComputers lists only explicitly enabled peers and checks each
// one's identity/capability over its real connection. Offline peers return an
// error row, never redirect execution to a different computer.
//
// The ao-remote-tools MCP server calls it in-process (app_remote_mcp.go);
// it is no wire method.
//
//wails:ignore
func (a *App) AgentRemoteComputers(ctx context.Context) ([]AgentComputer, error) {
	if _, err := a.remoteAgentScope(ctx); err != nil {
		return nil, err
	}
	rows, err := a.ListAgentComputers()
	if err != nil {
		return nil, a.remoteOperationError("discover", "", "", err)
	}
	return a.probeAgentComputers(ctx, rows), nil
}

func (a *App) probeAgentComputers(ctx context.Context, rows []AgentComputer) []AgentComputer {
	out := make([]AgentComputer, 0, len(rows))
	for _, row := range rows {
		if row.Enabled {
			out = append(out, row)
		}
	}
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for i := range out {
		wg.Go(func() {
			select {
			case limit <- struct{}{}:
			case <-ctx.Done():
				out[i].Error = "request canceled"
				return
			}
			defer func() { <-limit }()
			probe, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := a.backends.CallAgentPeer(probe, out[i].ID, "RemoteCommandProjects", &out[i].Projects); err != nil {
				out[i].Error = remoteErrorText(a.remoteOperationError("discover", out[i].ID, "", err))
				return
			}
			var environment RemoteCommandEnvironment
			if err := a.backends.CallAgentPeer(probe, out[i].ID, "RemoteCommandEnvironment", &environment); err == nil {
				out[i].Environment = &environment
			} else {
				var remote *rpcclient.Error
				if !errors.As(err, &remote) || !remote.Unsupported() {
					out[i].EnvironmentError = remoteErrorText(a.remoteOperationError("inspect environment", out[i].ID, "", err))
				}
			}
		})
	}
	wg.Wait()
	return out
}

type AgentRemoteRequest struct {
	ComputerID string               `json:"computerId"`
	Workspace  gitapp.WorkspaceRef  `json:"workspace"`
	Request    RemoteCommandRequest `json:"request"`
	Label      string               `json:"label,omitempty"`
}

// AgentRemoteStart starts a command on an enabled paired computer for the
// calling thread.
//
// The ao-remote-tools MCP server calls it in-process (app_remote_mcp.go);
// it is no wire method.
//
//wails:ignore
func (a *App) AgentRemoteStart(ctx context.Context, input AgentRemoteRequest) (RemoteCommand, error) {
	scope, err := a.remoteAgentScope(ctx)
	if err != nil {
		return RemoteCommand{}, err
	}
	// A retry under an ID whose watch this conversation holds stands for a
	// start that may have run. Every refusal of this attempt says so and
	// names that start, whatever refuses it, so the watch is read before
	// anything is checked.
	earlier, err := a.heldRemoteStart(input.ComputerID, input.Request.ID, scope.ThreadID)
	if err != nil {
		return RemoteCommand{}, err
	}
	refuse := func(err error) error {
		if !earlier {
			return err
		}
		ref := a.remoteRef(input.ComputerID, input.Request.ID)
		ref.EarlierStart = true
		return remoteOperationErrorFor("run", ref, rpcclient.NotSentError{Err: err})
	}
	// A request_id names one command on one computer. One this
	// conversation may already have started elsewhere is never started
	// here too: a computer named by name can name another one on the
	// retry, after a lost reply and a renamed computer.
	if err := a.refuseRequestStartedElsewhere(input.ComputerID, input.Request.ID, scope.ThreadID); err != nil {
		return RemoteCommand{}, err
	}
	// The authenticated source session owns this provenance, not argv/JSON.
	input.Request.SourceThreadID = scope.ThreadID
	// Older destinations refuse a zero timeout without this flag; newer ones
	// ignore it. Derived here so every caller and retry encodes it alike.
	input.Request.Unlimited = input.Request.TimeoutSeconds == 0
	if err := remotejobs.Validate(input.Request); err != nil {
		return RemoteCommand{}, refuse(err)
	}
	if !entityid.Valid(input.ComputerID) {
		return RemoteCommand{}, errorsx.Public("remote_invalid_computer", "computer_id must be a UUID from remote_computers.", nil)
	}
	if !entityid.Valid(input.Workspace.ProjectID) {
		projectID, err := a.remoteProjectArg(ctx, input.ComputerID, input.Workspace.ProjectID)
		if err != nil {
			return RemoteCommand{}, refuse(err)
		}
		input.Workspace.ProjectID = projectID
	}
	// Serialize identical network attempts, not threads: a refused attempt must
	// settle before a retry can become uncertain or accepted under the same ID.
	// Admitted from the watch to the destination's answer, so a rest of the
	// thread cancels a command the destination has, never one it is still
	// being asked to start.
	done, err := a.admitWork(scope.ThreadID, scope.Session)
	if err != nil {
		return RemoteCommand{}, refuse(err)
	}
	defer done()
	unlock, err := a.remoteStartLocks().LockCtx(ctx, input.ComputerID+":"+input.Request.ID)
	if err != nil {
		return RemoteCommand{}, refuse(err)
	}
	defer unlock()
	freshWatch, err := a.registerRemoteWatch(input)
	if err != nil {
		return RemoteCommand{}, refuse(err)
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var result RemoteCommand
	err = a.backends.CallAgentPeer(call, input.ComputerID, "RemoteCommandStart", &result, input.Workspace, input.Request)
	if err == nil {
		if saveErr := a.observeRemoteCommand(input.ComputerID, input.Request.ID, scope.ThreadID, result); saveErr != nil {
			return result, saveErr
		}
	}
	if err != nil {
		// A watch kept from an earlier attempt stands for a start that may
		// have run, whatever became of this one.
		ref := a.remoteRef(input.ComputerID, input.Request.ID)
		ref.EarlierStart = !freshWatch
		publicErr := remoteOperationErrorFor("run", ref, err)
		if freshWatch && remoteStartNeverRan(publicErr) {
			if refuseErr := a.refuseRemoteWatch(input.ComputerID, input.Request.ID, scope.ThreadID, publicErr); refuseErr != nil {
				return result, errors.Join(publicErr, refuseErr)
			}
		}
		return result, publicErr
	}
	return result, nil
}

// remoteProjectArg resolves a project_id that is not an id against the
// projects the destination lists (RemoteCommandProjects), by name as
// threadtools.MatchRef reads one, and returns the id. Only a reference that
// is not an id costs the extra call, and the start that follows carries an
// id, which every destination version accepts. The listing goes through
// the same opt-in check as the start, so a computer whose agent commands
// are off is refused before anything is listed.
func (a *App) remoteProjectArg(ctx context.Context, computerID, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errorsx.Public("remote_invalid_project", "project_id is required: a destination project id or unique project name from remote_computers.", nil)
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var projects []RemoteCommandProject
	if err := a.backends.CallAgentPeer(call, computerID, "RemoteCommandProjects", &projects); err != nil {
		// Reviewed text with no operation context of its own: the run
		// names its computer and request_id, and an earlier start under
		// that id, around it (AgentRemoteStart's refuse). The listing is
		// not the start, so it never reads as one that may have run.
		code, message, _ := remoteErrorDetails("project lookup", err)
		return "", errorsx.Public(code, "Listing the destination's projects to resolve project_id failed: "+message, err)
	}
	candidates := remoteProjectCandidates(projects)
	match, tied, ok := threadtools.MatchRef(ref, candidates)
	switch {
	case ok:
		return match.ID, nil
	case len(tied) > 0:
		return "", errorsx.Public("remote_invalid_project", fmt.Sprintf("project_id %q matches %d projects on the destination: %s. Pass one of those ids as project_id.", ref, len(tied), threadtools.RefList(tied)), nil)
	}
	return "", remoteProjectNotFoundError(ref, candidates, nil)
}

// remoteProjectNotFound is a destination's refusal of a project id it does
// not hold, listing the projects it advertises beside the id it received.
func (a *App) remoteProjectNotFound(projectID string, cause error) error {
	rows, err := a.store.ListProjects()
	if err != nil {
		return errors.Join(cause, err)
	}
	projects := make([]RemoteCommandProject, 0, len(rows))
	for _, row := range rows {
		projects = append(projects, RemoteCommandProject{ID: row.ID, Name: row.Name})
	}
	return remoteProjectNotFoundError(projectID, remoteProjectCandidates(projects), cause)
}

// remoteProjectCandidates is a destination's project listing as references.
// It carries no slug: RemoteCommandProjects does not advertise one, so a
// slug could not be resolved on the computer that asks.
func remoteProjectCandidates(projects []RemoteCommandProject) []threadtools.RefCandidate {
	out := make([]threadtools.RefCandidate, 0, len(projects))
	for _, project := range projects {
		out = append(out, threadtools.RefCandidate{ID: project.ID, Name: project.Name})
	}
	return out
}

func remoteProjectNotFoundError(ref string, candidates []threadtools.RefCandidate, cause error) error {
	return errorsx.Public("remote_project_not_found", fmt.Sprintf("No project on the destination matches project_id %q. Its projects: %s. Pass one of those ids, or a unique project name.", ref, threadtools.RefList(candidates)), cause)
}

// remoteComputerArg resolves the computer_id a remote tool call names, on
// this computer and before anything is sent: a paired computer's id, or a
// unique name as remote_computers shows it (threadtools.MatchRef). Every
// paired computer is a candidate, so a computer resolved by name meets the
// same opt-in checks as one named by id. A miss and an ambiguity are
// refusals that list the paired computers.
func (a *App) remoteComputerArg(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if _, err := a.remoteAgentScope(ctx); err != nil {
		return ref, err
	}
	rows, err := a.backends.List()
	if err != nil {
		return ref, err
	}
	access, err := a.backends.AgentAccess()
	if err != nil {
		return ref, err
	}
	candidates := make([]threadtools.RefCandidate, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, threadtools.RefCandidate{ID: row.ID, Name: remoteProfileName(row)})
	}
	match, tied, ok := threadtools.MatchRef(ref, candidates)
	switch {
	case ok:
		return match.ID, nil
	case len(tied) > 0:
		listed := enabledRefs(tied, access)
		return ref, errorsx.Public("remote_invalid_computer", fmt.Sprintf("computer_id %q matches %d paired computers%s. Pass a computer id from remote_computers as computer_id.", ref, len(tied), refListing(listed)), nil)
	case entityid.Valid(ref):
		// An id no pairing holds: mistyped, or a computer since unpaired.
		return ref, errorsx.Public("remote_not_paired", fmt.Sprintf("No paired computer has computer_id %q. Computers with agent commands enabled: %s. If it was unpaired, reconnect it in Settings → Devices → Computers.", ref, threadtools.RefList(enabledRefs(candidates, access))), nil)
	}
	return ref, errorsx.Public("remote_invalid_computer", fmt.Sprintf("No paired computer matches computer_id %q. Computers with agent commands enabled: %s. Pass one of those ids, or a unique computer name.", ref, threadtools.RefList(enabledRefs(candidates, access))), nil)
}

// enabledRefs keeps the computers whose agent commands are enabled: the
// ones remote_computers lists, and the only ones a refusal may name. A
// computer that is off still resolves when the call names it, and is then
// refused for being off.
func enabledRefs(candidates []threadtools.RefCandidate, access map[string]bool) []threadtools.RefCandidate {
	out := make([]threadtools.RefCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if access[candidate.ID] {
			out = append(out, candidate)
		}
	}
	return out
}

func refListing(candidates []threadtools.RefCandidate) string {
	if len(candidates) == 0 {
		return ""
	}
	return "; those with agent commands enabled: " + threadtools.RefList(candidates)
}

// refuseRequestStartedElsewhere refuses requestID on computerID when threadID
// holds the watch of a start under it on another computer that may have
// run. The read is the conversation's most recent 256 watches, the ones
// remote_jobs lists, which an identical retry's first attempt is among.
func (a *App) refuseRequestStartedElsewhere(computerID, requestID, threadID string) error {
	watches, err := a.store.ListRemoteWatches(threadID, 0, 256)
	if err != nil {
		return err
	}
	for _, w := range watches {
		if w.RequestID != requestID || w.ComputerID == computerID || w.Refused() {
			continue
		}
		name := remoteWatchComputerName(a.remoteComputers(), w)
		if name == "" {
			name = "computer " + w.ComputerID
		} else {
			name += " (computer " + w.ComputerID + ")"
		}
		return errorsx.Public("remote_request_conflict", fmt.Sprintf("request_id %s already names a command this conversation started on %s, which may have run there. Check it with remote_status on computer_id %s; to run on this computer, choose a new request_id.", requestID, name, w.ComputerID), nil)
	}
	return nil
}

// heldRemoteStart reports whether threadID already holds the watch of a
// start under requestID that may have run: any but one its destination
// refused before accepting it (store.RemoteWatch.Refused).
func (a *App) heldRemoteStart(computerID, requestID, threadID string) (bool, error) {
	w, err := a.store.GetRemoteWatch(computerID, requestID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return w.ThreadID == threadID && !w.Refused(), nil
}

// remoteStartNeverRan reports whether a failed RemoteCommandStart cannot
// have started its command: the carrier never sent it, or the destination
// answered with a refusal it gives only before accepting anything. Any other
// failure may be a lost reply, whose watch the poller verifies against the
// destination instead.
func remoteStartNeverRan(err error) bool {
	if rpcclient.NotSent(err) {
		return true
	}
	code, _, _ := errorsx.PublicDetails(err)
	switch code {
	case "remote_invalid_request", "remote_invalid_project", "remote_project_not_found", "workspace_not_registered", "remote_capacity", "remote_request_conflict", "remote_log_unavailable",
		"remote_not_ready", "remote_shutting_down", "remote_not_accepted", "remote_unsupported", transport.ErrCodeScopeRequired, transport.ErrCodeAuthFailed:
		return true
	}
	return false
}

// AgentRemoteStatus reads a remote command the calling thread started.
//
// The ao-remote-tools MCP server calls it in-process (app_remote_mcp.go);
// it is no wire method.
//
//wails:ignore
func (a *App) AgentRemoteStatus(ctx context.Context, computerID, id string) (RemoteCommand, error) {
	return a.agentRemoteResult(ctx, computerID, id, false)
}

// AgentRemoteCancel cancels a remote command the calling thread started.
//
// The ao-remote-tools MCP server calls it in-process (app_remote_mcp.go);
// it is no wire method.
//
//wails:ignore
func (a *App) AgentRemoteCancel(ctx context.Context, computerID, id string) (RemoteCommand, error) {
	return a.agentRemoteResult(ctx, computerID, id, true)
}

func (a *App) agentRemoteResult(ctx context.Context, computerID, id string, cancelJob bool) (RemoteCommand, error) {
	scope, err := a.remoteAgentScope(ctx)
	if err != nil {
		return RemoteCommand{}, err
	}
	if !entityid.Valid(id) {
		return RemoteCommand{}, errorsx.Public("remote_invalid_request", "request_id must be the UUID returned for the original command.", nil)
	}
	action := "status"
	if cancelJob {
		action = "cancel"
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var result RemoteCommand
	if err = a.backends.CallAgentPeer(call, computerID, "RemoteCommandStatus", &result, id); err != nil {
		return result, a.remoteOperationError(action, computerID, id, err)
	}
	if err = a.observeRemoteCommand(computerID, id, scope.ThreadID, result); err != nil {
		return RemoteCommand{}, err
	}
	if cancelJob {
		err = a.backends.CallAgentPeer(call, computerID, "RemoteCommandCancel", &result, id)
		if err == nil {
			err = a.observeRemoteCommand(computerID, id, scope.ThreadID, result)
		}
	}
	return result, a.remoteOperationError(action, computerID, id, err)
}
