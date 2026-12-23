package app

import (
	"errors"
	"fmt"
	"log"
	"maps"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/readonlytools"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmcp"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/workflowtools"
)

// AO's MCP servers on agy (docs/references/agy-wire.md, "MCP server
// names"). An agy process connects to a server once for all its sessions,
// so a process is given one endpoint per tool list, under a name that
// stands for that list and that no other running process has
// (agy.MCPServerName). The endpoint and its bearer secret last as long as
// the process. A tool call runs as the session whose conversation agy names
// in it (agy.MCPCallers), on the grant that session registered.
//
// agy fixes the servers of an open session, so a change of what tools a
// thread gets reopens its session once the thread is quiet (refreshAgyMCP).
// A tool that was turned off is refused at once, as on every provider.

// agyMCPProcess is AO's MCP servers on one agy process.
type agyMCPProcess struct {
	readOnly bool
	callers  *agy.MCPCallers
	// routes is the open endpoints by their name without a slot; nil once
	// the process exited. appAgyProcessState.mu guards it.
	routes map[agy.MCPServerName]agyMCPRoute
}

type agyMCPRoute struct {
	name     agy.MCPServerName
	server   agySharedMCPServer
	endpoint *threadmcp.SharedEndpoint
}

// agySharedMCPServer is a threadmcp.Server of any access type.
type agySharedMCPServer interface {
	OpenShared(tools []map[string]any, callers threadmcp.CallResolver) (*threadmcp.SharedEndpoint, error)
	CloseShared(endpoint *threadmcp.SharedEndpoint)
	ShareThread(threadID, session string, endpoint *threadmcp.SharedEndpoint) error
}

func newAgyMCPProcess(readOnly bool) *agyMCPProcess {
	return &agyMCPProcess{readOnly: readOnly, callers: &agy.MCPCallers{}, routes: map[agy.MCPServerName]agyMCPRoute{}}
}

// agyMCPCallers is a process's callers, checked against the running
// sessions.
type agyMCPCallers struct {
	*agy.MCPCallers
	app *App
}

func (c agyMCPCallers) Live(threadID, session string) bool {
	return c.app.liveSessionIs(threadID, session)
}

// agyMCPServerFor returns the server called name and the tools its list
// variant has. The tools depend on nothing else.
func (a *App) agyMCPServerFor(name, variant string) (agySharedMCPServer, []map[string]any, error) {
	capabilities := provider.CapabilitiesForProvider(string(provider.Agy))
	switch name {
	case appbrowser.ServerName:
		if server := a.browserMCPServer(); server != nil {
			return server, appbrowser.ToolDefinitions(), nil
		}
	case threadMCPName:
		if list, ok := threadtools.ParseVariant(variant); ok {
			return a.threadMCPServer(), a.threadToolsServer().ListTools(list, capabilities.EffectiveMaxMCPWaitSeconds(threadtools.MaxWaitSeconds)), nil
		}
	case remoteMCPName:
		return a.remoteMCPServer(), remoteToolDefinitionsFor(capabilities.EffectiveMaxMCPWaitSeconds(maxRemoteWaitSeconds)), nil
	case workflowMCPName:
		if tools := a.workflowToolsServer().VariantTools(variant, capabilities.EffectiveMaxMCPWaitSeconds(workflowtools.MaxWaitSeconds)); tools != nil {
			return a.workflowMCPServer(), tools, nil
		}
	case readonlyMCPName:
		return a.readonlyMCPServer(), readonlytools.Tools(), nil
	}
	return nil, nil, fmt.Errorf("agy MCP: %s has no tool list %q", name, variant)
}

// agyMCPCatalogs is the servers a session of t has tools from now, with the
// tool list each has. threadList is the thread tools' list.
func (a *App) agyMCPCatalogs(t store.Thread, mode provider.RuntimeMode, threadList threadtools.ToolList, scope sessionScope) (map[string]string, error) {
	catalogs := map[string]string{}
	if server := a.browserMCPServer(); server != nil && a.currentSettings().BrowserEnabled && server.ThreadEnabled(t.ID) {
		catalogs[appbrowser.ServerName] = ""
	}
	threadTools, err := a.threadToolsWanted(t)
	if err != nil {
		return nil, err
	}
	if threadTools {
		catalogs[threadMCPName] = threadList.Variant()
	}
	refusal, err := a.remoteToolsEligibility(t)
	if err != nil {
		return nil, err
	}
	if refusal == nil {
		catalogs[remoteMCPName] = ""
	}
	workflowScope, ok, err := scope()
	if err != nil {
		return nil, err
	}
	if ok {
		// A phase whose grants admit no tool has no list to name.
		if variant := workflowCaller(t, workflowScope).Variant(); workflowtools.IsVariant(variant) {
			catalogs[workflowMCPName] = variant
		}
	}
	if readonlyToolsFor(t.Provider, mode) {
		catalogs[readonlyMCPName] = ""
	}
	return catalogs, nil
}

// threadToolsWanted reports whether a session of t has the thread tools
// now: this computer's switch or an open request of a paired computer has
// them on, and the thread's own switch does not have them off.
func (a *App) threadToolsWanted(t store.Thread) (bool, error) {
	caller, ok, err := a.deriveCallerScope(t)
	if err != nil || !ok || caller.IsPhase() || !a.threadMCPServer().ThreadEnabled(t.ID) {
		return false, err
	}
	if a.threadToolsSwitchOn() {
		return true, nil
	}
	return a.readThreadToolsOpenForeign(t.ID)
}

// agyMCPSession is what one session is given of AO's MCP servers.
type agyMCPSession struct {
	// servers is the configuration of each, by the name agy is given.
	servers  map[string]any
	names    []agy.MCPServerName
	catalogs map[string]string
	guide    sessionToolServers
}

// attachAgyMCP gives the session of t that is about to open on conn the
// servers it has tools from, out of those it registered, and moves its
// grants to the process's endpoints. A server it has no tools from is left
// out of the session. The guide states the same reading.
func (a *App) attachAgyMCP(conn *acp.Conn, t store.Thread, token string, mode provider.RuntimeMode, place subThreadPlace, scope sessionScope, registered map[string]any) (agyMCPSession, error) {
	shape := a.threadToolsShape(t.ID, place)
	catalogs, err := a.agyMCPCatalogs(t, mode, shape.ToolList(), scope)
	if err != nil {
		return agyMCPSession{}, err
	}
	maps.DeleteFunc(catalogs, func(name, _ string) bool { return registered[name] == nil })
	attached := agyMCPSession{servers: map[string]any{}, names: []agy.MCPServerName{}, catalogs: catalogs, guide: sessionToolServers{
		on: map[string]bool{}, wireNames: map[string]string{},
		threadGuide: func() string { return a.threadToolsServer().Instructions(shape) },
	}}
	if workflowScope, ok, err := scope(); err == nil && ok {
		attached.guide.workflowGuide = func() string {
			return a.workflowToolsServer().Instructions(workflowCaller(t, workflowScope))
		}
	}
	mcp := a.agyProcessOf(conn).mcp
	if mcp == nil {
		return agyMCPSession{}, errors.New("agy MCP: the agy process exited")
	}
	for name, variant := range catalogs {
		route, err := a.agyMCPRouteFor(mcp, name, variant)
		if err != nil {
			return agyMCPSession{}, err
		}
		if err := route.server.ShareThread(t.ID, token, route.endpoint); err != nil {
			return agyMCPSession{}, fmt.Errorf("agy MCP: %s: %w", name, err)
		}
		wireName := route.name.String()
		attached.servers[wireName] = route.endpoint.Config()
		attached.names = append(attached.names, route.name)
		attached.guide.on[name] = true
		attached.guide.wireNames[name] = wireName
	}
	return attached, nil
}

// agyMCPRouteFor is the process's endpoint for one tool list of a server,
// opened at its first use under the lowest slot no running process holds.
func (a *App) agyMCPRouteFor(mcp *agyMCPProcess, name, variant string) (agyMCPRoute, error) {
	server, tools, err := a.agyMCPServerFor(name, variant)
	if err != nil {
		return agyMCPRoute{}, err
	}
	p := &a.agyProcesses
	p.mu.Lock()
	defer p.mu.Unlock()
	if mcp.routes == nil {
		return agyMCPRoute{}, errors.New("agy MCP: the agy process exited")
	}
	key := agy.NewMCPServerName(name, variant, mcp.readOnly)
	if route, ok := mcp.routes[key]; ok {
		return route, nil
	}
	endpoint, err := server.OpenShared(tools, agyMCPCallers{MCPCallers: mcp.callers, app: a})
	if err != nil {
		return agyMCPRoute{}, fmt.Errorf("agy MCP: open %s: %w", name, err)
	}
	route := agyMCPRoute{name: key, server: server, endpoint: endpoint}
	for p.mcpNames[route.name.String()] {
		// The first slot has no number, so the second is 2.
		route.name.Slot = max(route.name.Slot, 1) + 1
	}
	if p.mcpNames == nil {
		p.mcpNames = map[string]bool{}
	}
	p.mcpNames[route.name.String()] = true
	mcp.routes[key] = route
	return route, nil
}

// closeAgyMCP closes the endpoints of a process that exited and frees its
// names.
func (a *App) closeAgyMCP(mcp *agyMCPProcess) {
	p := &a.agyProcesses
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, route := range mcp.routes {
		route.server.CloseShared(route.endpoint)
		delete(p.mcpNames, route.name.String())
	}
	mcp.routes = nil
}

// bindAgyMCP makes the calls of conversation, the session agy just opened
// on conn, the app session token's.
func (a *App) bindAgyMCP(conn *acp.Conn, conversation, threadID, token string) error {
	mcp := a.agyProcessOf(conn).mcp
	if mcp == nil {
		return errors.New("agy MCP: the agy process exited")
	}
	return mcp.callers.Bind(conversation, threadID, token)
}

// releaseAgyMCP ends the calls of the app session token on every process.
func (a *App) releaseAgyMCP(token string) {
	p := &a.agyProcesses
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, process := range p.processes {
		process.mcp.callers.Release(token)
	}
}

// agyMCPMatchesSession reports whether live, a session of t in mode, has
// the servers and tool lists a session opened now would get. What a session
// keeps for its life is left out: its workflow tools, whether it may spawn,
// and remote tools it already has, which still inspect and cancel its jobs
// after the last computer is turned off. The thread's own switch takes
// those away. A failed read matches, so it never reopens a session.
func (a *App) agyMCPMatchesSession(t store.Thread, live session, mode provider.RuntimeMode) bool {
	threadList, _ := threadtools.ParseVariant(live.MCPCatalogs[threadMCPName])
	threadList.Paired = len(a.threadToolsShapeComputers(a.threadToolsAdapter())) > 0
	threadList.Assistants = a.currentSettings().AssistantsEnabled
	wanted, err := a.agyMCPCatalogs(t, mode, threadList, a.sessionScopeOf(t))
	if err != nil {
		log.Printf("agy MCP: read the tools thread %s gets: %v", t.ID, err)
		return true
	}
	delete(wanted, workflowMCPName)
	if variant, ok := live.MCPCatalogs[workflowMCPName]; ok {
		wanted[workflowMCPName] = variant
	}
	if _, ok := live.MCPCatalogs[remoteMCPName]; ok && a.remoteMCPServer().ThreadEnabled(t.ID) {
		wanted[remoteMCPName] = ""
	}
	return maps.Equal(wanted, live.MCPCatalogs)
}

// refreshAgyMCP reopens threadID's agy session, once the thread is quiet,
// when the tools the thread gets are not the ones the session was opened
// with. Any other session is left alone.
func (a *App) refreshAgyMCP(threadID string) {
	live, ok := a.sessionManager().get(threadID)
	if !ok || !provider.CapabilitiesForProvider(live.Provider).SharesMCPConnections {
		return
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("agy MCP: read thread %s: %v", threadID, err)
		}
		return
	}
	if !a.agyMCPMatchesSession(thread, live, live.LaunchOptions.RuntimeMode) {
		a.schedulePendingConfigReconnect(threadID)
	}
}

// refreshAllAgyMCP is refreshAgyMCP for every running agy session.
func (a *App) refreshAllAgyMCP() {
	for threadID, live := range a.sessionManager().snapshot() {
		if provider.CapabilitiesForProvider(live.Provider).SharesMCPConnections {
			a.refreshAgyMCP(threadID)
		}
	}
}
