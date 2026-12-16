package app

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/mcpapp"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmcp"
	"agent-overflow/internal/threadtools"
)

const threadMCPName = threadtools.MCPServerName

// threadToolsDisabledCode is the refusal a call gets while the switch or
// the per-conversation toggle is off. It is a documented code so the
// model reads it as a capability that is off rather than a broken call.
const threadToolsDisabledCode = "thread_tools_disabled"

// threadMCPAccess is one session's registration: its thread, its token and
// its sub-thread place when it started, which fixes whether its tool list
// has thread_spawn for the session's life.
type threadMCPAccess struct {
	ThreadID, SessionToken string
	Place                  subThreadPlace
	// Posts is a posts session's registration: it has the posts tools,
	// which it keeps while thread tools are switched off, until the next
	// registration.
	Posts bool
}

// postsKeptTools are the tools access keeps whatever the switches say: the
// posts tools of a posts session's registration.
func postsKeptTools(access threadMCPAccess) []map[string]any {
	if !access.Posts {
		return nil
	}
	return threadtools.PostsTools()
}

// threadMCPKeepsPosts reports whether the thread's live registration is a
// posts session's, whose provider-side server stays on whatever the
// switches say so it can still post.
func (a *App) threadMCPKeepsPosts(threadID string) bool {
	access, ok := a.threadMCPServer().Access(threadID)
	return ok && access.Posts
}

// threadMCPServerOn is whether threadID's provider-side thread tools server
// is on, with this computer's switch at switchOn: the tools are open to the
// thread and its conversation toggle is on, or its registration is a posts
// session's, which keeps its output tools whatever the switches say.
func (a *App) threadMCPServerOn(threadID string, switchOn bool) bool {
	open := switchOn || a.threadToolsOpenForeign(threadID)
	return open && a.threadMCPServer().ThreadEnabled(threadID) || a.threadMCPKeepsPosts(threadID)
}

type appThreadMCP struct {
	once   sync.Once
	server *threadmcp.Server[threadMCPAccess]
	tools  *threadtools.Server

	// computers is the last pairing list a shape was computed from. The
	// schemas and the guide are recomputed per handshake and per call, and
	// a read that fails must not answer them with the single-computer
	// shape: that would take computer_id out of every schema mid-session
	// while the calls that need it still refuse without one.
	computersMu sync.Mutex
	computers   []threadtools.Computer
}

// threadMCPCallCeiling is what each provider is told to tolerate for one
// ao-thread-tools call. A wait tops out at threadtools.MaxWaitSeconds and
// the transport keeps the response streaming throughout, so the ceiling
// only has to sit above that with room for the destination round trips.
const threadMCPCallCeiling = 20 * time.Minute

func (a *App) threadMCPServer() *threadmcp.Server[threadMCPAccess] {
	a.threadMCP.once.Do(func() {
		a.threadMCP.tools = threadtools.New(a.threadToolsAdapter())
		a.threadMCP.tools.SetWakeFloor(int(math.Ceil(a.agentWakeFloor().Seconds())))
		server := threadmcp.New(threadMCPName, "", a.threadMCPTools, a.callThreadMCP)
		// The tool list and the guide both follow the shape, which is
		// recomputed per handshake: pairing a computer changes what a
		// running session sees without adding or removing a tool.
		server.SetInstructionsFunc(func(access threadMCPAccess) string {
			return a.threadMCP.tools.Instructions(a.threadToolsShape(access.ThreadID, access.Place, access.Posts))
		})
		server.SetKeptTools(postsKeptTools)
		server.SetDisabledError(errorsx.Public(threadToolsDisabledCode,
			"Thread tools are turned off for this conversation. Turn them on in Settings → Agents → Thread tools, or in this conversation's MCP menu.", nil))
		a.threadMCP.server = server
	})
	return a.threadMCP.server
}

func (a *App) threadToolsServer() *threadtools.Server {
	a.threadMCPServer()
	return a.threadMCP.tools
}

// threadToolsShape is what the schemas and the guide are computed from:
// the computers this one is paired with, the calling thread's own live
// provider settings, which a spawn inherits, what it may spawn (its place
// when its session started, and the providers and profiles this computer
// offers), and whether its registration is a posts session's.
func (a *App) threadToolsShape(threadID string, place subThreadPlace, posts bool) threadtools.Shape {
	shape := threadtools.Shape{AssistantsOff: !a.currentSettings().AssistantsEnabled, Posts: posts}
	adapter := a.threadToolsAdapter()
	shape.Computers = a.threadToolsShapeComputers(adapter)
	thread, err := adapter.Thread(a.lifeCtx(), threadID)
	if err != nil {
		shape.Spawn = threadtools.SpawnShape{Level: place.level, Limit: place.limit}
		return shape
	}
	shape.Defaults = threadtools.SpawnDefaults{
		Provider:    thread.Provider,
		Model:       thread.Model,
		Effort:      thread.Effort,
		Mode:        thread.Mode,
		RuntimeMode: thread.RuntimeMode,
	}
	shape.MaxWaitSeconds = provider.CapabilitiesForProvider(thread.Provider).EffectiveMaxMCPWaitSeconds(threadtools.MaxWaitSeconds)
	shape.Spawn = a.spawnShape(threadID, place, shape.Defaults)
	return shape
}

// threadToolsShapeComputers answers with the pairing list, or with the
// last one a read succeeded with when this read failed.
//
// A failure here is transient: threadtools.Server.Call refuses the call
// that hits it, which is how the model learns the reach is unreadable. The
// shape it publishes must not disagree with that refusal by quietly
// dropping the computers a working session was already told about.
func (a *App) threadToolsShapeComputers(adapter threadtools.App) []threadtools.Computer {
	computers, err := adapter.PairedComputers(a.lifeCtx())
	a.threadMCP.computersMu.Lock()
	defer a.threadMCP.computersMu.Unlock()
	if err != nil {
		log.Printf("thread tools: list paired computers for the tool shape: %v", err)
		return a.threadMCP.computers
	}
	a.threadMCP.computers = computers
	return computers
}

func (a *App) threadMCPTools(access threadMCPAccess) []map[string]any {
	if !a.threadToolsEnabledFor(access.ThreadID) {
		return postsKeptTools(access)
	}
	return a.threadToolsServer().Tools(a.threadToolsShape(access.ThreadID, access.Place, access.Posts))
}

// threadToolsEnabledFor is the effective per-thread answer. The settings
// switch governs this computer's own sessions; an open request from a
// paired computer is the other half, so a switched-off computer still
// answers calls that arrive from elsewhere.
func (a *App) threadToolsEnabledFor(threadID string) bool {
	return a.threadToolsSwitchOn() || a.threadToolsOpenForeign(threadID)
}

// threadReadToolsOn reports whether thread's sessions have the thread
// tools that read threads, thread_show and thread_search: its provider
// takes the app's MCP servers, and its thread tools are on.
func (a *App) threadReadToolsOn(thread store.Thread) bool {
	return provider.CapabilitiesForProvider(thread.Provider).SupportsAppManagedMCP &&
		a.threadMCPServer().ThreadEnabled(thread.ID) && a.threadToolsEnabledFor(thread.ID)
}

func (a *App) threadToolsSwitchOn() bool {
	if a.settings == nil {
		return true
	}
	return a.settings.BackendScreen().Get().ThreadToolsEnabled
}

// threadToolsOpenForeign reports whether this thread must keep serving
// thread tools regardless of the switch.
//
// A thread answering a paired computer's request has the tools on for that
// request's life, so it can reply to what it was asked: the sender's own
// computer said yes by making the request, and this computer's switch
// governs what its own agents may start, not whether they may answer.
func (a *App) threadToolsOpenForeign(threadID string) bool {
	if threadID == "" || a.store == nil {
		return false
	}
	receipts, err := a.store.ListThreadRequestReceiptsForThread(threadID)
	if err != nil {
		log.Printf("thread tools: read receipts for %s: %v", threadID, err)
		return false
	}
	for _, receipt := range receipts {
		if receipt.OwnerDeviceID == threadReceiptLocalOwner {
			continue
		}
		switch receipt.State {
		case store.ThreadReceiptAccepted, store.ThreadReceiptRunning:
			return true
		}
	}
	return false
}

// refreshThreadToolsAdmission re-applies the effective switch to one live
// session. A thread that has just taken a paired computer's request serves
// the tools whether or not this computer's own switch is on, and that
// change has to reach a session that is already running.
func (a *App) refreshThreadToolsAdmission(threadID string) {
	if threadID == "" || a.threadToolsSwitchOn() {
		return
	}
	server := a.threadMCPServer()
	if !server.HasThread(threadID) || !server.ThreadEnabled(threadID) {
		return
	}
	// The switch is read again here: it may have been turned on since.
	if err := a.mcpService().ApplyManagedServerEnabled(threadID, threadMCPName, a.threadMCPServerOn(threadID, a.threadToolsSwitchOn())); err != nil && a.lifeCtx().Err() == nil {
		log.Printf("thread tools: admit foreign request on %s: %v", threadID, err)
	}
}

// threadMCPConfigForThread registers the calling thread and returns its
// MCP server entry. Every interactive Claude and Codex session gets one
// whether or not the switch is on: the switch is applied to the live
// server, so flipping it reaches a running session without a restart.
// Workflow phase sessions are excluded; they run a scripted step and have
// no business driving other threads.
func (a *App) threadMCPConfigForThread(thread store.Thread, sessionToken string, place subThreadPlace) (map[string]any, error) {
	if !provider.CapabilitiesForProvider(thread.Provider).SupportsAppManagedMCP {
		return nil, nil
	}
	scope, ok, err := a.deriveCallerScope(thread)
	if err != nil {
		return nil, err
	}
	if !ok || scope.IsPhase() {
		return nil, nil
	}
	if !a.threadMCPServer().ThreadEnabled(thread.ID) {
		return nil, nil
	}
	return a.threadMCPServer().RegisterThread(thread.ID, sessionToken, threadMCPAccess{ThreadID: thread.ID, SessionToken: sessionToken, Place: place})
}

// registerPostsTools gives sessionToken's registration of thread the posts
// tools for its life (threadMCPAccess.Posts). The registration keeps the
// route its first registration (threadMCPConfigForThread) gave the
// session's provider.
func (a *App) registerPostsTools(thread store.Thread, sessionToken string, place subThreadPlace) error {
	_, err := a.threadMCPServer().RegisterThread(thread.ID, sessionToken, threadMCPAccess{ThreadID: thread.ID, SessionToken: sessionToken, Place: place, Posts: true})
	return err
}

// threadMCPServerConfig decorates the shared entry with what each provider
// needs to run these tools without prompting the user for every call and
// without failing a parked one. Claude, on either provider, takes a
// per-server timeout in milliseconds and the allowlist through argv; Codex
// takes seconds and approves the server's tools in its own entry. The
// workflow tools ride the same transport and park calls as long, so they
// take the same decoration.
func threadMCPServerConfig(providerName string, config any) any {
	entry, ok := config.(map[string]any)
	if !ok {
		return config
	}
	out := make(map[string]any, len(entry)+2)
	for key, value := range entry {
		out[key] = value
	}
	switch providerName {
	case string(provider.Claude), string(provider.ClaudeTUI):
		out["timeout"] = threadMCPCallCeiling.Milliseconds()
	case string(provider.Codex):
		out["tool_timeout_sec"] = int(threadMCPCallCeiling.Seconds())
		// `approve` short-circuits Codex's approval check before the
		// policy or the sandbox is consulted, so these tools work under
		// `never` and under the prompting policies alike.
		out["default_tools_approval_mode"] = "approve"
	}
	return out
}

// ThreadToolsAllowedTool is the Claude allowlist entry that admits every
// ao-thread-tools call without a prompt. One argv value, wildcarded over
// the server's tools so adding a tool needs no second edit.
const ThreadToolsAllowedTool = "mcp__" + threadMCPName + "__*"

func (a *App) revokeThreadMCP(threadID, token string) {
	a.threadMCPServer().RevokeThread(threadID, token)
}

// callThreadMCP runs one tool. Argument validation, rendering and refusal
// prose all belong to threadtools; this maps the call onto the calling
// thread and turns a public error into a tool error with its code.
func (a *App) callThreadMCP(w http.ResponseWriter, ctx context.Context, req threadmcp.Request, access threadMCPAccess) {
	live, ok := a.sessionManager().get(access.ThreadID)
	if !ok || live.Token != access.SessionToken {
		// A posts session's output call can come before its session is
		// published (a turn the provider starts during its start), and is
		// told to call again, as when no turn of it is open.
		if call, err := threadmcp.DecodeToolCall(req.Params); err == nil && access.Posts && threadtools.IsPostsTool(call.Name) {
			threadmcp.WriteToolError(w, req.ID, postNoTurnRefusal(call.Name))
			return
		}
		threadmcp.WriteToolError(w, req.ID, errorsx.Public("thread_session_inactive",
			"The agent session is no longer active. Resume the conversation before using thread tools.", nil))
		return
	}
	// While thread tools are off, only a posts session's posts tools run.
	on := a.threadToolsEnabledFor(access.ThreadID)
	disabled := func() {
		threadmcp.WriteToolError(w, req.ID, errorsx.Public(threadToolsDisabledCode,
			"Thread tools are turned off for this conversation.", nil))
	}
	if !on && !access.Posts {
		disabled()
		return
	}
	call, err := threadmcp.DecodeToolCall(req.Params)
	if err != nil {
		threadmcp.WriteError(w, req.ID, http.StatusOK, -32602, "invalid tools/call params")
		return
	}
	if !on && !threadtools.IsPostsTool(call.Name) {
		disabled()
		return
	}
	caller, err := a.threadToolsCaller(access.ThreadID)
	if err != nil {
		threadmcp.WriteToolError(w, req.ID, err)
		return
	}
	// The work the call starts is the session's that authenticated it
	// (admitWork), however long the call takes to get there.
	caller.Session = access.SessionToken
	caller.Posts, caller.Meta = access.Posts, call.Meta
	// Work a call defers until its answer is written: the inline delivery
	// marks, and the deletion of a scratch thread whose own agent is still
	// inside this call.
	// Handed to the transport rather than run here: on the streamed path the
	// body is still in a buffer when this returns, and deleting a scratch
	// thread or marking an answer read before its own response is on the
	// wire would act on work the model has not received. Registered before
	// the call so a failed call still releases the waits it holds; an error
	// carries no answer, so it delivers nothing.
	ctx, pending := withThreadToolsPending(ctx)
	answered := false
	threadmcp.AfterResponse(ctx, func(delivered bool) { pending.run(delivered && answered) })
	result, err := a.threadToolsServer().Call(ctx, caller, call.Name, call.Arguments)
	if err != nil {
		if _, _, public := errorsx.PublicDetails(err); !public {
			log.Printf("thread tools: %s on %s: %v", call.Name, access.ThreadID, err)
			err = errorsx.Public(threadtools.CodeInvalidRequest, "Thread tools could not complete that call on this computer.", err)
		}
		threadmcp.WriteToolError(w, req.ID, err)
		return
	}
	answered = true
	threadmcp.WriteToolJSON(w, req.ID, result)
}

// threadToolsCaller names the calling thread. Everything a result, a
// footer or an attribution chip says about the sender comes from here.
func (a *App) threadToolsCaller(threadID string) (threadtools.Caller, error) {
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return threadtools.Caller{}, errorsx.Public(threadtools.CodeNotFound, "Thread tools could not read the calling thread.", err)
	}
	backendID, _ := a.backendIdentity()
	return threadtools.Caller{
		ThreadID:       thread.ID,
		Title:          thread.Title,
		ComputerID:     backendID,
		ComputerName:   a.backendDisplayName(),
		MaxWaitSeconds: provider.CapabilitiesForProvider(thread.Provider).EffectiveMaxMCPWaitSeconds(threadtools.MaxWaitSeconds),
	}, nil
}

// withThreadMCPRow adds or corrects the thread tools row of thread's MCP
// menu. A posts session whose switches turned the tools off keeps its
// server on and its row says so (UntilRestart).
func (a *App) withThreadMCPRow(thread store.Thread, rows []ThreadMCPServer, live bool) []ThreadMCPServer {
	if !provider.CapabilitiesForProvider(thread.Provider).SupportsAppManagedMCP {
		return rows
	}
	scope, ok, err := a.deriveCallerScope(thread)
	if err != nil || !ok || scope.IsPhase() {
		return slices.DeleteFunc(rows, func(row ThreadMCPServer) bool { return row.Name == threadMCPName })
	}
	enabled := a.threadMCPServer().ThreadEnabled(thread.ID)
	available := enabled && a.threadToolsEnabledFor(thread.ID)
	untilRestart := !available && a.threadMCPKeepsPosts(thread.ID)
	toggleDisabledReason := ""
	switch {
	case a.threadToolsEnabledFor(thread.ID):
	case untilRestart:
		toggleDisabledReason = threadToolsOffPostsKept
	default:
		toggleDisabledReason = threadToolsOff
	}
	source := mcpRowSourceConfig
	if live {
		source = mcpRowSourceSession
	}
	for i := range rows {
		if rows[i].Name != threadMCPName {
			continue
		}
		rows[i].Source = source
		rows[i].ToggleDisabledReason = toggleDisabledReason
		rows[i].UntilRestart = untilRestart
		rows[i].Disabled = !enabled
		if !available {
			rows[i].Status = string(mcpstatus.StatusDisabled)
			rows[i].Tools = nil
		}
		return rows
	}
	status := mcpstatus.StatusNotStarted
	if !available {
		status = mcpstatus.StatusDisabled
	}
	return append(rows, ThreadMCPServer{Provider: thread.Provider, Name: threadMCPName, Status: string(status), Disabled: !enabled, Source: source, ToggleDisabledReason: toggleDisabledReason, UntilRestart: untilRestart})
}

// Why the thread tools row's toggle is disabled: the Settings switch is
// off, and for a posts session, which keeps its posts tools, that it can
// still post until it restarts.
const (
	threadToolsOff          = "Thread tools are disabled in Settings."
	threadToolsOffPostsKept = "Thread tools are disabled in Settings. This session can still post until it restarts."
)

// setThreadToolsThreadMCPEnabled is the per-conversation toggle in the MCP
// menu. It is ANDed with the settings switch: a conversation the user
// turned off stays off when the switch is on.
func (a *App) setThreadToolsThreadMCPEnabled(thread store.Thread, enabled bool) error {
	if !a.threadToolsEnabledFor(thread.ID) {
		return errors.New("thread tools are disabled in Settings")
	}
	server := a.threadMCPServer()
	previous := server.ThreadEnabled(thread.ID)
	server.SetThreadEnabled(thread.ID, enabled)
	if server.HasThread(thread.ID) {
		if err := a.mcpService().ApplyManagedServerEnabled(thread.ID, threadMCPName, a.threadMCPServerOn(thread.ID, a.threadToolsSwitchOn())); err != nil {
			server.SetThreadEnabled(thread.ID, previous)
			return err
		}
	}
	a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.Provider(thread.Provider), Name: threadMCPName})
	return nil
}

// setThreadToolsEnabled applies a change to the settings switch to every
// live session. The server-wide flag stays on for the process lifetime:
// the effective answer is per thread, because a paired computer's reach
// keeps a thread open when this computer's own switch is off.
func (a *App) setThreadToolsEnabled(on bool) {
	server := a.threadMCPServer()
	for threadID := range a.sessionManager().snapshot() {
		if !server.HasThread(threadID) {
			continue
		}
		// The per-conversation toggle is the other half; a conversation
		// the user turned off must not come back on with the switch.
		if err := a.mcpService().ApplyManagedServerEnabled(threadID, threadMCPName, a.threadMCPServerOn(threadID, on)); err != nil && a.lifeCtx().Err() == nil {
			log.Printf("thread tools: apply switch on %s: %v", threadID, err)
		}
	}
}

// refreshThreadMCPOnWake re-publishes the thread tools on one live
// session after a pairing change. The schemas and the guide are computed
// from the shape, so a computer appearing or leaving changes what a
// running session sees; the tool list reloads in place and no turn is
// restarted.
func (a *App) refreshThreadMCPOnWake(threadID string, live session) {
	server := a.threadMCPServer()
	if !server.HasThread(threadID) || !server.ThreadEnabled(threadID) || !a.threadToolsEnabledFor(threadID) {
		return
	}
	var err error
	switch {
	case live.Claude != nil:
		err = a.ReconnectMcpServer(threadID, threadMCPName)
	case live.Codex != nil:
		err = a.mcpService().ApplyManagedServerEnabled(threadID, threadMCPName, true)
	default:
		// Upstream ACP v1 (agy 1.5.16) has no reconnect_mcp_server RPC;
		// paired-computer tool list updates apply on next session open.
		return
	}
	if err != nil && a.lifeCtx().Err() == nil {
		a.emitWireErrorToThread(threadID, "Thread tools could not refresh: "+mcpapp.SanitizeError(err.Error()))
	}
}
