package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/gitapp"
	"agent-overflow/internal/mcpapp"
	"agent-overflow/internal/mcpargs"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/remotejobs"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmcp"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
)

const remoteMCPName = "ao-remote-tools"

type remoteMCPAccess struct {
	ThreadID, SessionToken string
	MaxWaitSeconds         int
}

func (a remoteMCPAccess) maxWaitSeconds() int {
	if a.MaxWaitSeconds > 0 && a.MaxWaitSeconds < maxRemoteWaitSeconds {
		return a.MaxWaitSeconds
	}
	return maxRemoteWaitSeconds
}

type appRemoteMCP struct {
	revision atomic.Uint64
	wakeOnce sync.Once
	wake     chan struct{}
	// wg joins the refresh worker (startRemoteMCPRefresh).
	wg     workgroup.Group
	once   sync.Once
	server *threadmcp.Server[remoteMCPAccess]
	// pushed maps a thread to the Claude session token ao-remote-tools was
	// added to live (mcp_set_servers), as opposed to at spawn.
	pushedMu sync.Mutex
	pushed   map[string]string
	// registerMu orders a session start's registration with a live push's.
	// RegisterThread replaces whichever session holds the grant, so a push
	// for a session that was replaced must see the replacement first.
	registerMu sync.Mutex
}

func (a *App) remoteMCPServer() *threadmcp.Server[remoteMCPAccess] {
	a.remoteMCP.once.Do(func() {
		a.remoteMCP.server = threadmcp.New(remoteMCPName, "", a.remoteMCPTools, a.callRemoteMCP)
	})
	return a.remoteMCP.server
}

// remoteMCPConfigForThread registers a starting session for
// ao-remote-tools when the thread may use them now (remoteToolsEligibility).
// A session started without them gains them later through
// reconcileRemoteToolsOnWake.
func (a *App) remoteMCPConfigForThread(thread store.Thread, sessionToken string) (map[string]any, error) {
	refusal, err := a.remoteToolsEligibility(thread)
	if err != nil || refusal != nil {
		return nil, err
	}
	return a.registerRemoteMCP(thread, sessionToken)
}

func (a *App) registerRemoteMCP(thread store.Thread, sessionToken string) (map[string]any, error) {
	a.remoteMCP.registerMu.Lock()
	defer a.remoteMCP.registerMu.Unlock()
	return a.registerRemoteMCPLocked(thread, sessionToken)
}

// errRemoteToolsStale refuses a live push for a session the thread no
// longer runs, or whose thread's grant another session holds. It is not
// reported: the current session's own reconcile acts for it.
var errRemoteToolsStale = errors.New("remote tools: the session was replaced")

// registerLiveRemoteMCP registers live, the thread's running session, for a
// live push. Under the same lock as a session start's registration it
// proves live is still the thread's session and that no other session
// holds the grant, so a stale push never rotates a replacement's grant away.
func (a *App) registerLiveRemoteMCP(thread store.Thread, live session) (map[string]any, error) {
	a.remoteMCP.registerMu.Lock()
	defer a.remoteMCP.registerMu.Unlock()
	server := a.remoteMCPServer()
	if !a.liveSessionIs(thread.ID, live.Token) || (server.HasThread(thread.ID) && !server.HoldsSession(thread.ID, live.Token)) {
		return nil, errRemoteToolsStale
	}
	servers, err := a.registerRemoteMCPLocked(thread, live.Token)
	if err != nil {
		return nil, err
	}
	// Recorded as pushed before the push is sent, under the lock: a thread
	// toggle meanwhile must see a pushed server, never take it for one the
	// session started with and write mcp_toggle into the checkout's
	// settings. A push that fails clears it.
	a.setRemoteToolsPushed(thread.ID, live.Token, true)
	return servers, nil
}

// liveSessionIs reports whether token is the thread's running session.
func (a *App) liveSessionIs(threadID, token string) bool {
	current, ok := a.sessionManager().get(threadID)
	return ok && token != "" && current.Token == token
}

func (a *App) registerRemoteMCPLocked(thread store.Thread, sessionToken string) (map[string]any, error) {
	maxWait := provider.CapabilitiesForProvider(thread.Provider).EffectiveMaxMCPWaitSeconds(maxRemoteWaitSeconds)
	return a.remoteMCPServer().RegisterThread(thread.ID, sessionToken, remoteMCPAccess{
		ThreadID:       thread.ID,
		SessionToken:   sessionToken,
		MaxWaitSeconds: maxWait,
	})
}

func (a *App) remoteMCPTools(access remoteMCPAccess) []map[string]any {
	thread, err := a.store.GetThread(access.ThreadID)
	if err != nil {
		return nil
	}
	if refusal, err := a.remoteToolsAvailability(thread); err != nil || refusal != nil {
		return nil
	}
	return remoteToolDefinitionsFor(access.maxWaitSeconds())
}

var (
	errRemoteToolsUnsupported = errorsx.Public("remote_tools_unavailable", "This conversation's provider cannot use remote tools.", nil)
	errRemoteToolsOff         = errorsx.Public("remote_tools_off", "Agent remote access is off: no computer is enabled for it. The user can enable one in Settings → Devices → Computers → Agent remote access.", nil)
	errRemotePermission       = errorsx.Public("remote_permission_required", "This conversation does not have permission to use remote commands. Check its workflow grants and enable ao-remote-tools in the MCP menu.", nil)
	errRemoteToolsDisabled    = errorsx.Public("remote_tools_disabled", "Remote tools are disabled for this conversation. The user can enable ao-remote-tools in the composer’s MCP menu.", nil)
	errRemoteToolsReadOnly    = errorsx.Public("remote_tools_read_only", "Remote tools are not available while this conversation runs read-only.", nil)
)

// remoteToolsEligibility is the one answer to whether thread's session may
// use ao-remote-tools now: remoteToolsAvailability plus the thread's own
// switch. refusal names the first condition that fails; err is a failure
// to read one. Pairing alone never qualifies: a computer must be enabled
// for agent tools. Whether a session already holds the server
// (threadmcp.Server.HasThread) is a fact about an earlier registration,
// never an admission.
func (a *App) remoteToolsEligibility(thread store.Thread) (refusal, err error) {
	if refusal, err = a.remoteToolsAvailability(thread); err != nil || refusal != nil {
		return refusal, err
	}
	if !a.remoteMCPServer().ThreadEnabled(thread.ID) {
		return errRemoteToolsDisabled, nil
	}
	return nil, nil
}

// remoteToolsAvailability is remoteToolsEligibility without the thread's
// switch, which the MCP menu row toggles and so must outlive. It checks the
// build, the provider, the session's scope and workflow grant, and the
// destination opt-in. A read-only runtime is refused per call
// (callRemoteMCP), since a mode change applies to a running session.
func (a *App) remoteToolsAvailability(thread store.Thread) (refusal, err error) {
	if a.backends == nil || !buildvariant.RemoteAccess || !provider.CapabilitiesForProvider(thread.Provider).SupportsAppManagedMCP {
		return errRemoteToolsUnsupported, nil
	}
	scope, ok, err := a.deriveCallerScope(thread)
	if err != nil {
		return nil, err
	}
	if !ok || (scope.IsPhase() && !scope.HasGrant("remote-commands")) {
		return errRemotePermission, nil
	}
	enabled, err := a.remoteMCPEnabled()
	if err != nil {
		return nil, err
	}
	if !enabled {
		return errRemoteToolsOff, nil
	}
	return nil, nil
}

// An explicit destination opt-in controls registration and discovery. A saved
// pairing alone is insufficient; temporary network outages retain the opt-in.
// A build without remote access never offers the remote tools.
func (a *App) remoteMCPEnabled() (bool, error) {
	if !buildvariant.RemoteAccess {
		return false, nil
	}
	rows, err := a.ListAgentComputers()
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.Enabled {
			return true, nil
		}
	}
	return false, nil
}

// remoteMCPContext admits one tool call: the thread may still execute here,
// its scope and workflow grant allow remote commands, and the session is
// not running read-only. The thread's switch is the transport's check
// (threadmcp), and a computer's opt-in is checked per computer when a run
// starts, so a job already running stays inspectable and cancellable after
// its computer is turned off. The context carries the calling session's
// scope, naming the session (CallerScope.Session), so the work the call
// starts is that session's alone (admitWork).
func (a *App) remoteMCPContext(ctx context.Context, access remoteMCPAccess, live session) (context.Context, error) {
	thread, err := a.store.GetThread(access.ThreadID)
	if err != nil {
		return nil, err
	}
	if err = a.store.CheckThreadExecutionAccess(thread); err != nil {
		return nil, err
	}
	scope, ok, err := a.deriveCallerScope(thread)
	if err != nil {
		return nil, err
	}
	if !ok || (scope.IsPhase() && !scope.HasGrant("remote-commands")) {
		return nil, errRemotePermission
	}
	if provider.CapabilitiesForProvider(live.Provider).EnforcesRuntimeMode && live.LaunchOptions.RuntimeMode == provider.RuntimeReadOnly {
		return nil, errRemoteToolsReadOnly
	}
	scope.Session = access.SessionToken
	return transport.WithCallerScope(ctx, scope), nil
}

var remoteToolActions = map[string]string{"remote_computers": "discover", "remote_run": "run", "remote_status": "status", "remote_cancel": "cancel", "remote_fetch_artifact": "fetch artifact", "remote_fetch_log": "fetch log", "remote_jobs": "list jobs", "remote_read_log": "read", "remote_search_log": "read"}

// remoteMCPCallCeiling is what each provider is told to tolerate for one
// ao-remote-tools call: the longest wait plus destination round trips. Claude
// otherwise moves a call to its own background task after two minutes and
// aborts a silent one after five; Codex fails one after five minutes. Both
// would hand the agent a second, contradictory account of a job AO already
// tracks. The loopback server's write timeout stays above this value.
const remoteMCPCallCeiling = 20 * time.Minute

// remoteMCPServerConfig decorates the shared server entry with the
// provider's own per-server call limit. Names and units differ per provider;
// the ceiling does not.
func remoteMCPServerConfig(providerName string, config any) any {
	entry, ok := config.(map[string]any)
	if !ok {
		return config
	}
	out := make(map[string]any, len(entry)+1)
	for key, value := range entry {
		out[key] = value
	}
	switch providerName {
	case string(provider.Claude):
		out["timeout"] = remoteMCPCallCeiling.Milliseconds()
	case string(provider.Codex):
		out["tool_timeout_sec"] = int(remoteMCPCallCeiling.Seconds())
		// agy 1.5.16 ACP session/new has no timeoutSeconds override and enforces
		// a hardcoded 180s default; provider.Capabilities.MaxMCPWaitSeconds caps
		// wait_seconds at 150s for agy threads instead.
	}
	return out
}

// withRemoteMCPClaudeEnv defaults Claude Code's threshold for moving an MCP
// call into its own background task above the ceiling, so AO's wait, not
// Claude's task list, owns a parked remote_run. A custom value wins.
func withRemoteMCPClaudeEnv(env provider.EnvInput) provider.EnvInput {
	return env.Default(provider.ClaudeMCPAutoBackgroundEnv, strconv.FormatInt(remoteMCPCallCeiling.Milliseconds(), 10))
}

// Every tool refusal leaves through remoteOperationError: reviewed public
// codes keep their prose, and any other cause stays in host logs behind a
// reference. Curated argument errors are public by construction.
func (a *App) callRemoteMCP(w http.ResponseWriter, ctx context.Context, req threadmcp.Request, access remoteMCPAccess) {
	live, ok := a.sessionManager().get(access.ThreadID)
	if !ok || live.Token != access.SessionToken {
		threadmcp.WriteToolError(w, req.ID, a.remoteOperationError("authorize", "", "", errorsx.Public("remote_session_inactive", "The agent session is no longer active. Resume the conversation before using remote tools. Accepted remote jobs keep running.", nil)))
		return
	}
	ctx, err := a.remoteMCPContext(ctx, access, live)
	if err != nil {
		threadmcp.WriteToolError(w, req.ID, a.remoteOperationError("authorize", "", "", err))
		return
	}
	call, err := threadmcp.DecodeToolCall(req.Params)
	if err != nil {
		threadmcp.WriteError(w, req.ID, http.StatusOK, -32602, "invalid tools/call params")
		return
	}
	var result any
	// Every refusal names the computer and request it addressed, so the model
	// can inspect or retry the right job.
	var computerID, requestID string
	maxWait := access.maxWaitSeconds()
	decode := func(args any) bool {
		if err = mcpargs.Decode(call.Arguments, args); err == nil {
			if options, ok := args.(interface{ validateWithMaxWait(int) error }); ok {
				err = options.validateWithMaxWait(maxWait)
			}
		}
		if err != nil {
			err = errorsx.Public("remote_invalid_request", err.Error(), nil)
		}
		return err == nil
	}
	// target records the job a call addresses and resolves its computer_id
	// to the id of a paired computer before anything else reads it
	// (remoteComputerArg).
	target := func(computer *string, request string) bool {
		requestID = request
		*computer, err = a.remoteComputerArg(ctx, *computer)
		computerID = *computer
		return err == nil
	}
	// A reply carrying the settled receipt is the delivery. Once the reply
	// has gone out, a delivered one dismisses the watch and an undelivered
	// one leaves it pending for the watcher. The wait stays registered until
	// then, because the watcher leaves a job alone only while a call is parked
	// on it. Delivery is the transport's answer (threadmcp.AfterResponse), not
	// the request context: a client that reads the reply and hangs up at once
	// has received it.
	var settled *remoteMCPResult
	backgrounded := false
	endWait := func() {}
	defer threadmcp.AfterResponse(ctx, func(delivered bool) {
		if settled != nil && delivered {
			if err := a.store.DismissRemoteWatch(computerID, requestID); err != nil {
				log.Printf("remote job %s: dismiss delivered completion: %v", requestID, err)
			} else {
				a.emitBackgroundChanged(access.ThreadID)
			}
		}
		if a.remoteReplySettledForTest != nil {
			a.remoteReplySettledForTest()
		}
		endWait()
		// The wait's end is what moves a running job into the background:
		// the tray row changes state without the job itself changing.
		if backgrounded {
			a.emitBackgroundChanged(access.ThreadID)
		}
	})
	waitFor := func(command RemoteCommand, options remoteResultOptions) {
		var waitCtx context.Context
		waitCtx, endWait = a.beginRemoteWait(ctx, access.ThreadID, computerID, requestID)
		var reply remoteMCPResult
		reply, err = a.waitRemoteResult(ctx, waitCtx, computerID, command, options)
		if err == nil {
			if reply.State != "running" && reply.Notification == "pending" {
				// This reply is the delivery; say so instead of promising a
				// message that its dismissal prevents.
				reply.Notification = "dismissed"
			}
			result = reply
			if reply.State != "running" {
				settled = &reply
			} else {
				backgrounded = true
			}
		}
	}
	switch call.Name {
	case "remote_computers":
		if decode(&struct{}{}) {
			result, err = a.AgentRemoteComputers(ctx)
		}
	case "remote_run":
		var args struct {
			remoteResultOptions
			ComputerID     string   `json:"computer_id"`
			RequestID      string   `json:"request_id"`
			ProjectID      string   `json:"project_id"`
			WorkspacePath  string   `json:"workspace_path"`
			Label          string   `json:"label"`
			Argv           []string `json:"argv"`
			TimeoutSeconds int      `json:"timeout_seconds"`
			Script         string   `json:"script"`
			Interpreter    []string `json:"interpreter"`
		}
		if decode(&args) && target(&args.ComputerID, args.RequestID) {
			if args.WaitSeconds == nil {
				wait := float64(min(defaultRemoteRunWaitSeconds, maxWait))
				args.WaitSeconds = &wait
			}
			var command RemoteCommand
			command, err = a.AgentRemoteStart(ctx, AgentRemoteRequest{
				ComputerID: args.ComputerID,
				Label:      args.Label,
				Workspace:  gitapp.WorkspaceRef{ProjectID: args.ProjectID, WorkspacePath: args.WorkspacePath},
				Request:    remotejobs.Request{ID: args.RequestID, Argv: args.Argv, TimeoutSeconds: args.TimeoutSeconds, Script: args.Script, Interpreter: args.Interpreter},
			})
			if err == nil {
				waitFor(command, args.remoteResultOptions)
			}
		}
	case "remote_status", "remote_cancel":
		var args struct {
			remoteResultOptions
			ComputerID string `json:"computer_id"`
			RequestID  string `json:"request_id"`
		}
		if decode(&args) && target(&args.ComputerID, args.RequestID) {
			var command RemoteCommand
			command, err = a.agentRemoteResult(ctx, args.ComputerID, args.RequestID, call.Name == "remote_cancel")
			if err == nil {
				waitFor(command, args.remoteResultOptions)
			}
		}
	case "remote_fetch_artifact":
		var args struct {
			ComputerID string `json:"computer_id"`
			RequestID  string `json:"request_id"`
			Path       string `json:"path"`
		}
		if decode(&args) && target(&args.ComputerID, args.RequestID) {
			result, err = a.AgentRemoteFetchArtifact(ctx, args.ComputerID, args.RequestID, args.Path)
		}
	case "remote_fetch_log":
		var args struct {
			ComputerID string `json:"computer_id"`
			RequestID  string `json:"request_id"`
		}
		if decode(&args) && target(&args.ComputerID, args.RequestID) {
			result, err = a.AgentRemoteFetchLog(ctx, args.ComputerID, args.RequestID)
		}
	case "remote_jobs":
		if decode(&struct{}{}) {
			result, err = a.ListThreadRemoteCommands(access.ThreadID)
		}
	case "remote_read_log", "remote_search_log":
		var args struct {
			ComputerID string `json:"computer_id"`
			RequestID  string `json:"request_id"`
			Offset     *int64 `json:"offset"`
			MaxBytes   int    `json:"max_bytes"`
			Query      string `json:"query"`
		}
		if decode(&args) && target(&args.ComputerID, args.RequestID) {
			if args.MaxBytes == 0 {
				args.MaxBytes = 16384
			}
			offset := int64(-1)
			if args.Offset != nil {
				offset = *args.Offset
			}
			if call.Name == "remote_read_log" {
				result, err = a.ReadThreadRemoteLog(ctx, access.ThreadID, args.ComputerID, args.RequestID, offset, args.MaxBytes)
			} else {
				if args.Offset == nil {
					offset = 0
				}
				var found RemoteLogSearch
				err = a.callThreadRemoteJob(ctx, access.ThreadID, args.ComputerID, args.RequestID, "RemoteCommandSearchLog", &found, args.RequestID, args.Query, offset, args.MaxBytes)
				result = found
			}
		}
	default:
		threadmcp.WriteError(w, req.ID, http.StatusOK, -32602, "unknown tool")
		return
	}
	if err != nil {
		threadmcp.WriteToolError(w, req.ID, a.remoteOperationError(remoteToolActions[call.Name], computerID, requestID, err))
		return
	}
	threadmcp.WriteToolJSON(w, req.ID, result)
}

func remoteToolWithMaxWait(name, description string, maxWait int, properties map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	if maxWait <= 0 || maxWait > maxRemoteWaitSeconds {
		maxWait = maxRemoteWaitSeconds
	}
	if name == "remote_run" || name == "remote_status" || name == "remote_cancel" {
		properties["max_output_bytes"] = map[string]any{"type": "integer", "minimum": 0, "maximum": store.RemoteJobOutputLimit, "default": defaultRemoteOutputBytes, "description": "Max output tail bytes (0 = metadata only)."}
		waitDefault := 0
		waitDescription := "Wait seconds before returning running receipt."
		if name == "remote_run" {
			waitDefault = min(defaultRemoteRunWaitSeconds, maxWait)
			waitDescription = "Wait seconds (0 = return now; running jobs return backgrounded and message on finish)."
		}
		properties["wait_seconds"] = map[string]any{"type": "number", "minimum": 0, "maximum": maxWait, "default": waitDefault, "description": waitDescription}
	}
	return map[string]any{"name": name, "description": description, "inputSchema": map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}}
}

func remoteToolDefinitionsFor(maxWait int) []map[string]any {
	if maxWait <= 0 || maxWait >= maxRemoteWaitSeconds {
		return remoteToolDefinitions
	}
	return buildRemoteToolDefinitions(maxWait)
}

var remoteToolDefinitions = buildRemoteToolDefinitions(maxRemoteWaitSeconds)

func buildRemoteToolDefinitions(maxWait int) []map[string]any {
	return []map[string]any{
		remoteToolWithMaxWait("remote_computers", "List enabled computers, OS/arch (Windows vs WSL), executables and projects/worktrees; computer_id and project_id take their ids or unique names. Never substitute offline destinations.", maxWait, map[string]any{}),
		remoteToolWithMaxWait("remote_run", "Run exact argv or script in a remote workspace (sync checkout first; literal argv unless invoking a shell; foreground only, no &/nohup; 4 jobs/computer). Reuse request_id on retry. Backgrounded jobs message on finish; do not poll.", maxWait, map[string]any{
			"computer_id":     map[string]any{"type": "string"},
			"project_id":      map[string]any{"type": "string"},
			"workspace_path":  map[string]any{"type": "string"},
			"request_id":      map[string]any{"type": "string", "format": "uuid", "description": "UUID; reuse on retries."},
			"label":           map[string]any{"type": "string", "maxLength": remoteJobLabelMaxRunes},
			"argv":            map[string]any{"type": "array", "minItems": 1, "maxItems": 256, "description": "Executable + args (<=64 KiB).", "items": map[string]any{"type": "string"}},
			"script":          map[string]any{"type": "string", "description": "Script text (<=1 MiB); requires interpreter."},
			"interpreter":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Interpreter + flags."},
			"timeout_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": remotejobs.MaxTimeoutSeconds, "default": 0},
		}, "computer_id", "project_id", "request_id"),
		remoteToolWithMaxWait("remote_status", "Read receipt and retained output for this conversation's remote job.", maxWait, map[string]any{"computer_id": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string", "format": "uuid"}}, "computer_id", "request_id"),
		remoteToolWithMaxWait("remote_cancel", "Stop this conversation's remote job (SIGTERM then SIGKILL).", maxWait, map[string]any{"computer_id": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string", "format": "uuid"}}, "computer_id", "request_id"),
		remoteToolWithMaxWait("remote_jobs", "List tracked remote jobs for this conversation (pending first) to recover IDs/status.", maxWait, map[string]any{}),
		remoteToolWithMaxWait("remote_read_log", "Read a bounded log range or tail (offset=-1). Use remote_search_log/remote_fetch_log for large logs.", maxWait, remoteLogProperties(false), "computer_id", "request_id"),
		remoteToolWithMaxWait("remote_search_log", "Case-sensitive literal search in a log page; continue at nextOffset.", maxWait, remoteLogProperties(true), "computer_id", "request_id", "query"),
		remoteToolWithMaxWait("remote_fetch_log", "Download a finished job's full log locally (returns path, size, SHA-256).", maxWait, map[string]any{"computer_id": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string", "format": "uuid"}}, "computer_id", "request_id"),
		remoteToolWithMaxWait("remote_fetch_artifact", "Download one relative-path workspace file (<=1 GiB) locally (returns path, size, SHA-256).", maxWait, map[string]any{"computer_id": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string", "format": "uuid"}, "path": map[string]any{"type": "string", "description": "Relative workspace path."}}, "computer_id", "request_id", "path"),
	}
}

func (a *App) withRemoteMCPRow(thread store.Thread, rows []ThreadMCPServer, live bool) []ThreadMCPServer {
	if a.backends == nil || !provider.CapabilitiesForProvider(thread.Provider).SupportsAppManagedMCP {
		return rows
	}
	if len(a.remoteMCPTools(remoteMCPAccess{ThreadID: thread.ID})) == 0 {
		return slices.DeleteFunc(rows, func(row ThreadMCPServer) bool { return row.Name == remoteMCPName })
	}
	enabled := a.remoteMCPServer().ThreadEnabled(thread.ID)
	source := mcpRowSourceConfig
	if live {
		source = mcpRowSourceSession
	}
	for i := range rows {
		if rows[i].Name != remoteMCPName {
			continue
		}
		rows[i].Source = source
		rows[i].ToggleDisabledReason = ""
		rows[i].Disabled = !enabled
		if !enabled {
			rows[i].Disabled = true
			rows[i].Status = string(mcpstatus.StatusDisabled)
			rows[i].Tools = nil
		}
		return rows
	}
	status := mcpstatus.StatusNotStarted
	if !enabled {
		status = mcpstatus.StatusDisabled
	}
	return append(rows, ThreadMCPServer{Provider: thread.Provider, Name: remoteMCPName, Status: string(status), Disabled: !enabled, Source: source})
}

func (a *App) setRemoteThreadMCPEnabled(thread store.Thread, enabled bool) error {
	if a.backends == nil {
		return errNoBackendProfiles
	}
	if enabled {
		available, err := a.remoteMCPEnabled()
		if err != nil {
			return err
		}
		if !available {
			return fmt.Errorf("agent remote access is off: enable a computer in Settings → Devices → Computers → Agent remote access")
		}
	}
	server := a.remoteMCPServer()
	previous := server.ThreadEnabled(thread.ID)
	server.SetThreadEnabled(thread.ID, enabled)
	// A server the session was started with toggles in place. One pushed
	// live, or none, is reconciled by the refresh worker below, which adds
	// or removes it.
	if live, ok := a.sessionManager().get(thread.ID); ok && server.HoldsSession(thread.ID, live.Token) && !a.remoteToolsPushed(thread.ID, live.Token) {
		if err := a.mcpService().ApplyManagedServerEnabled(thread.ID, remoteMCPName, enabled); err != nil {
			server.SetThreadEnabled(thread.ID, previous)
			return err
		}
	}
	if !enabled {
		a.cancelRemoteWaits(thread.ID)
	}
	a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.Provider(thread.Provider), Name: remoteMCPName})
	a.signalRemotePeers()
	return nil
}

// Configuration changes refresh tool discovery without injecting instructions,
// polling peers, or restarting a provider turn. Disabled thread tools stay off.
func (a *App) signalRemotePeers() {
	a.remoteMCP.revision.Add(1)
	select {
	case a.remoteMCPWake() <- struct{}{}:
	default:
	}
}

// revokeRemoteMCP ends a session's grant when the session ends or fails to
// start, and forgets a live push made to it.
func (a *App) revokeRemoteMCP(threadID, token string) {
	a.remoteMCPServer().RevokeThread(threadID, token)
	a.cancelRemoteWaits(threadID)
	a.remoteMCP.pushedMu.Lock()
	if a.remoteMCP.pushed[threadID] == token {
		delete(a.remoteMCP.pushed, threadID)
	}
	a.remoteMCP.pushedMu.Unlock()
}

// remoteToolsPushed reports whether ao-remote-tools reached the thread's
// session token through mcp_set_servers rather than at spawn.
func (a *App) remoteToolsPushed(threadID, token string) bool {
	a.remoteMCP.pushedMu.Lock()
	defer a.remoteMCP.pushedMu.Unlock()
	return token != "" && a.remoteMCP.pushed[threadID] == token
}

func (a *App) setRemoteToolsPushed(threadID, token string, pushed bool) {
	a.remoteMCP.pushedMu.Lock()
	defer a.remoteMCP.pushedMu.Unlock()
	if pushed {
		if a.remoteMCP.pushed == nil {
			a.remoteMCP.pushed = make(map[string]string)
		}
		a.remoteMCP.pushed[threadID] = token
	} else if a.remoteMCP.pushed[threadID] == token {
		delete(a.remoteMCP.pushed, threadID)
	}
}

// Refreshes are event-driven and coalesced. They never probe peers or restart
// an active turn, and the worker exits before provider/credential teardown.
func (a *App) startRemoteMCPRefresh() {
	if a.backends == nil {
		return
	}
	a.remoteMCP.wg.Go(func() {
		for {
			select {
			case <-a.lifeCtx().Done():
				return
			case <-a.remoteMCPWake():
				for id, live := range a.sessionManager().snapshot() {
					if a.shuttingDown.Load() {
						return
					}
					// The thread server's schemas and guide follow the
					// same pairing change, and its registration is
					// independent of the remote server's.
					a.refreshThreadMCPOnWake(id, live)
					a.reconcileRemoteToolsOnWake(id, live)
				}
			}
		}
	})
}

// reconcileRemoteToolsOnWake converges one live session on
// remoteToolsEligibility.
//
//   - Losing eligibility refuses new calls at once (remoteMCPContext) and
//     cancels the thread's parked remote waits, whatever the provider
//     still lists. A server pushed live is removed and its grant revoked.
//   - Gaining it reaches the session through the provider's own boundary:
//     Claude takes the server live (mcp_set_servers). Codex fixes a
//     thread's MCP servers when it starts (a reload keeps a thread's
//     unchanged inline servers), so its session is restarted once it is
//     quiet (remoteToolsMatchSession), never during a turn. agy does too,
//     through refreshAgyMCP, which compares every server of a session.
//   - A session that holds the server and stays eligible refreshes its tool
//     list in place, as before.
func (a *App) reconcileRemoteToolsOnWake(threadID string, live session) {
	if !provider.CapabilitiesForProvider(live.Provider).SupportsAppManagedMCP {
		return
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("remote tools: thread %s: read thread: %v", threadID, err)
		}
		return
	}
	refusal, err := a.remoteToolsEligibility(thread)
	if err != nil {
		log.Printf("remote tools: thread %s: eligibility: %v", threadID, err)
		return
	}
	eligible := refusal == nil
	server := a.remoteMCPServer()
	held := server.HoldsSession(threadID, live.Token)
	if !eligible {
		a.cancelRemoteWaits(threadID)
	}
	var apply error
	switch {
	case live.Claude != nil:
		// The destination opt-in alone keeps a pushed server, as it keeps
		// one the session started with: a job already running stays
		// inspectable and cancellable, and new runs are refused per
		// computer (remoteMCPContext). The thread's switch or its
		// permission removes it.
		keep := errors.Is(refusal, errRemoteToolsOff) && server.ThreadEnabled(threadID)
		apply = a.reconcileClaudeRemoteTools(thread, live, eligible, held, keep)
	case provider.CapabilitiesForProvider(live.Provider).SharesMCPConnections:
		a.refreshAgyMCP(threadID)
	case !eligible:
	case !held:
		// The deferred restart re-checks remoteToolsMatchSession when the
		// thread is quiet and starts a session that registers the server.
		a.schedulePendingConfigReconnect(threadID)
	case live.Codex != nil:
		apply = a.mcpService().ApplyManagedServerEnabled(threadID, remoteMCPName, true)
	}
	if apply != nil && a.lifeCtx().Err() == nil {
		a.emitWireErrorToThread(threadID, "Remote tools could not refresh: "+mcpapp.SanitizeError(apply.Error()))
	}
}

// reconcileClaudeRemoteTools adds or removes ao-remote-tools on a live
// Claude session. mcp_set_servers names only the servers AO pushed, so the
// --mcp-config servers and the user's own stay as they are
// (claude.Session.SetMCPServers); a server the session was started with is
// refreshed in place and never pushed. keep holds a pushed server the
// session is no longer eligible for. A session the thread no longer runs is
// left to its replacement's reconcile.
func (a *App) reconcileClaudeRemoteTools(thread store.Thread, live session, eligible, held, keep bool) error {
	if !a.liveSessionIs(thread.ID, live.Token) {
		return nil
	}
	pushed := a.remoteToolsPushed(thread.ID, live.Token)
	switch {
	case eligible && held:
		return a.ReconnectMcpServer(thread.ID, remoteMCPName)
	case eligible && !held:
		servers, err := a.registerLiveRemoteMCP(thread, live)
		if errors.Is(err, errRemoteToolsStale) {
			return nil
		}
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(a.lifeCtx(), remoteMCPPushTimeout)
		defer cancel()
		if err := live.Claude.SetMCPServers(ctx, map[string]any{remoteMCPName: remoteMCPServerConfig(thread.Provider, servers[remoteMCPName])}); err != nil {
			a.remoteMCPServer().RevokeThread(thread.ID, live.Token)
			a.setRemoteToolsPushed(thread.ID, live.Token, false)
			return err
		}
	case !eligible && pushed && !keep:
		// The grant goes first, so a provider that still lists the tools
		// reaches a 404 even if the removal below fails.
		a.remoteMCPServer().RevokeThread(thread.ID, live.Token)
		a.setRemoteToolsPushed(thread.ID, live.Token, false)
		ctx, cancel := context.WithTimeout(a.lifeCtx(), remoteMCPPushTimeout)
		defer cancel()
		return live.Claude.SetMCPServers(ctx, map[string]any{})
	}
	return nil
}

// remoteMCPPushTimeout bounds one mcp_set_servers round trip, which
// includes the CLI's connection to the server it adds.
const remoteMCPPushTimeout = 30 * time.Second

// remoteToolsMatchSession reports whether a live Codex session's
// server set suits remoteToolsEligibility: a thread that may use the tools
// holds them. Claude adds and removes them live, and a session holding
// them after losing eligibility is refused per call, so both match.
func (a *App) remoteToolsMatchSession(threadID string, sess session) bool {
	if sess.Claude != nil || !provider.CapabilitiesForProvider(sess.Provider).SupportsAppManagedMCP || a.remoteMCPServer().HoldsSession(threadID, sess.Token) {
		return true
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return true
	}
	refusal, err := a.remoteToolsEligibility(thread)
	return err != nil || refusal != nil
}

func (a *App) remoteMCPWake() chan struct{} {
	a.remoteMCP.wakeOnce.Do(func() { a.remoteMCP.wake = make(chan struct{}, 1) })
	return a.remoteMCP.wake
}

func remoteLogProperties(search bool) map[string]any {
	p := map[string]any{"computer_id": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string", "format": "uuid"}, "offset": map[string]any{"type": "integer", "minimum": -1}, "max_bytes": map[string]any{"type": "integer", "minimum": 1, "maximum": remotejobs.MaxLogReadBytes, "default": 16384}}
	if search {
		p["query"] = map[string]any{"type": "string", "description": "Literal text to search for."}
	}
	return p
}
