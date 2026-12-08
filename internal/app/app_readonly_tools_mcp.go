package app

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"sync"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/readonlytools"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmcp"
)

// ao-readonly-tools: search and git inspection of the session's workspace
// for an Antigravity session running read-only, whose shell tool the
// read-only policy refuses (internal/readonlytools). Only such a session is
// given the server, so no other session pays for its schemas.
//
// agy fixes a session's MCP servers at session/new, while it applies a
// runtime mode change live. The server's capability therefore marks the
// sessions started with it: a call is refused once the session's mode is no
// longer read-only, and a mode change that leaves the server set wrong
// for the new mode restarts the session when it is quiet
// (readonlyToolsMatchSession).

const readonlyMCPName = readonlytools.MCPServerName

// readonlyMCPAccess is what one capability URL acts as: the session it was
// issued to and that session's workspace.
type readonlyMCPAccess struct {
	ThreadID     string
	SessionToken string
	Root         readonlytools.Root
}

type appReadonlyMCP struct {
	once   sync.Once
	server *threadmcp.Server[readonlyMCPAccess]
}

func (a *App) readonlyMCPServer() *threadmcp.Server[readonlyMCPAccess] {
	a.readonlyMCP.once.Do(func() {
		a.readonlyMCP.server = threadmcp.New(readonlyMCPName, readonlytools.Instructions, func(readonlyMCPAccess) []map[string]any {
			return readonlytools.Tools()
		}, a.callReadonlyMCP)
	})
	return a.readonlyMCP.server
}

// readonlyToolsFor reports whether a session of providerName in mode gets
// the read-only tools.
func readonlyToolsFor(providerName string, mode provider.RuntimeMode) bool {
	return providerName == string(provider.Agy) && mode == provider.RuntimeReadOnly
}

// readonlyMCPConfigForThread registers the thread's session and returns its
// server entry when the session gets the tools. Otherwise it forgets any
// earlier session's registration and returns none.
func (a *App) readonlyMCPConfigForThread(thread store.Thread, sessionToken string, mode provider.RuntimeMode, workDir string) (map[string]any, error) {
	if !readonlyToolsFor(thread.Provider, mode) {
		a.readonlyMCPServer().UnregisterThread(thread.ID)
		return nil, nil
	}
	root, err := readonlytools.OpenRoot(workDir)
	if err != nil {
		return nil, err
	}
	return a.readonlyMCPServer().RegisterThread(thread.ID, sessionToken, readonlyMCPAccess{ThreadID: thread.ID, SessionToken: sessionToken, Root: root})
}

// readonlyToolsMatchSession reports whether the live session's server set
// suits mode: it holds the read-only tools exactly when mode gets them.
func (a *App) readonlyToolsMatchSession(threadID string, sess session, mode provider.RuntimeMode) bool {
	return a.readonlyMCPServer().HoldsSession(threadID, sess.Token) == readonlyToolsFor(sess.Provider, mode)
}

var errReadonlySessionInactive = errorsx.Public("readonly_session_inactive",
	"These tools are available only while the session runs read-only. Use the session's own tools.", nil)

// callReadonlyMCP runs one tool. The session must still be the one the
// capability was issued to, and still read-only. A running search or git
// child ends when the client hangs up or the app shuts down.
func (a *App) callReadonlyMCP(w http.ResponseWriter, ctx context.Context, req threadmcp.Request, access readonlyMCPAccess) {
	live, ok := a.sessionManager().get(access.ThreadID)
	if !ok || live.Token != access.SessionToken || !readonlyToolsFor(live.Provider, live.LaunchOptions.RuntimeMode) {
		threadmcp.WriteToolError(w, req.ID, errReadonlySessionInactive)
		return
	}
	call, err := threadmcp.DecodeToolCall(req.Params)
	if err != nil {
		threadmcp.WriteError(w, req.ID, http.StatusOK, -32602, "invalid tools/call params")
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(a.lifeCtx(), cancel)
	defer stop()
	text, err := readonlytools.Call(ctx, access.Root, call.Name, call.Arguments)
	if err != nil {
		if _, _, public := errorsx.PublicDetails(err); !public {
			log.Printf("readonly tools: %s on %s: %v", call.Name, access.ThreadID, err)
			err = errorsx.Public("readonly_failed", "The call did not complete.", err)
		}
		threadmcp.WriteToolError(w, req.ID, err)
		return
	}
	threadmcp.WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
}

// withReadonlyMCPRow shows the read-only tools in a thread's MCP menu: for
// the running session liveSession ("" when none runs), whether that
// session was given them; otherwise, whether its next session would be.
// They follow the runtime mode, so the row carries no toggle.
func (a *App) withReadonlyMCPRow(thread store.Thread, rows []ThreadMCPServer, liveSession string) []ThreadMCPServer {
	has, source := readonlyToolsFor(thread.Provider, provider.NormalizeRuntimeMode(thread.RuntimeMode)), mcpRowSourceConfig
	if liveSession != "" {
		has, source = a.readonlyMCPServer().HoldsSession(thread.ID, liveSession), mcpRowSourceSession
	}
	if !has {
		return slices.DeleteFunc(rows, func(row ThreadMCPServer) bool { return row.Name == readonlyMCPName })
	}
	for i := range rows {
		if rows[i].Name != readonlyMCPName {
			continue
		}
		rows[i].Source = source
		rows[i].Disabled = false
		rows[i].ToggleDisabledReason = readonlyToolsAlwaysOn
		return rows
	}
	return append(rows, ThreadMCPServer{
		Provider: thread.Provider, Name: readonlyMCPName, Status: string(mcpstatus.StatusNotStarted),
		Source: source, ToggleDisabledReason: readonlyToolsAlwaysOn,
	})
}

const readonlyToolsAlwaysOn = "Read-only search and git tools are part of every read-only Antigravity session."

// errReadonlyToolsAlwaysOn refuses switching the read-only tools off a thread.
var errReadonlyToolsAlwaysOn = errors.New("set thread mcp server enabled: read-only search and git tools are part of every read-only Antigravity session")

// errReadonlyToolsReconnect refuses a reconnect: the tools need no
// connection of their own and come and go with the session's mode.
var errReadonlyToolsReconnect = errors.New("reconnect mcp server: read-only search and git tools follow the session's runtime mode")
