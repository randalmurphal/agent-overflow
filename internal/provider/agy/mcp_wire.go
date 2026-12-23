package agy

import (
	"strconv"
	"strings"

	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/readonlytools"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/workflowtools"
)

// agy keeps one MCP connection per server name and process, and renames a
// session's tools with a hash of the server's spec when two sessions of a
// process give one name different specs. Every `agy acp` process of a home
// also writes a connected server's schemas under one folder named for it,
// without a lock. AO therefore gives each different tool list, and each
// process running at once, its own server name (docs/references/agy-wire.md,
// "MCP server names").

// MCPServerName is the name one of AO's servers has on one agy process.
type MCPServerName struct {
	// Server is AO's own name for the server, the one the app shows.
	Server string
	// Variant names the server's tool list where it is not the standard
	// one (threadtools.ToolList.Variant, workflowtools.Caller.Variant).
	Variant string
	// ReadOnlyProcess marks a server that both kinds of process host, on a
	// read-only one.
	ReadOnlyProcess bool
	// Slot tells apart processes of one kind that run at once: 0 for the
	// first, then 2, 3 and so on.
	Slot int
}

const mcpReadOnlyProcessSuffix = "ro"

// NewMCPServerName is server's name on the first process of its kind.
func NewMCPServerName(server, variant string, readOnlyProcess bool) MCPServerName {
	// Only read-only processes host the read-only tools.
	return MCPServerName{Server: server, Variant: variant, ReadOnlyProcess: readOnlyProcess && server != readonlytools.MCPServerName}
}

// String is the name agy is given.
func (n MCPServerName) String() string {
	parts := []string{n.Server}
	if n.Variant != "" {
		parts = append(parts, n.Variant)
	}
	if n.ReadOnlyProcess {
		parts = append(parts, mcpReadOnlyProcessSuffix)
	}
	if n.Slot > 0 {
		parts = append(parts, strconv.Itoa(n.Slot))
	}
	return strings.Join(parts, "-")
}

// aoMCPServer is one of AO's servers agy sessions are given.
type aoMCPServer struct {
	name string
	// isVariant reports whether a name is one of the server's variants; nil
	// for a server with one tool list.
	isVariant func(variant string) bool
	// hasTool reports whether the list variant names has tool. It is set
	// for a server whose tools are approved without a prompt.
	hasTool func(variant, tool string) bool
	// runsReadOnly reports whether a read-only session may call tool.
	runsReadOnly func(tool string) bool
}

func (s aoMCPServer) trusted() bool { return s.hasTool != nil }

// aoMCPServers is the one list of AO's servers on agy. The trusted ones are
// approved without a prompt: session registration, collision detection and
// approval all read it. A read-only session may call every thread tool, as
// on Claude and Codex (see threadtools.ToolNames). The browser and remote
// tools always prompt.
var aoMCPServers = []aoMCPServer{
	{
		name:         threadtools.MCPServerName,
		isVariant:    func(variant string) bool { _, ok := threadtools.ParseVariant(variant); return ok },
		hasTool:      threadtools.VariantHasTool,
		runsReadOnly: threadtools.IsKnownTool,
	},
	{
		name:         workflowtools.MCPServerName,
		isVariant:    workflowtools.IsVariant,
		hasTool:      workflowtools.VariantHasTool,
		runsReadOnly: workflowtools.RunsReadOnly,
	},
	{
		name:         readonlytools.MCPServerName,
		hasTool:      func(_, tool string) bool { return readonlytools.IsKnownTool(tool) },
		runsReadOnly: readonlytools.RunsReadOnly,
	},
	{name: "ao-browser-tools"},
	{name: "ao-remote-tools"},
}

func lookupAOMCPServer(name string) (aoMCPServer, bool) {
	for _, server := range aoMCPServers {
		if server.name == name {
			return server, true
		}
	}
	return aoMCPServer{}, false
}

// ParseMCPServerName reads a name String wrote. Any other name, a server's
// own name with an unknown suffix included, is not one of AO's.
func ParseMCPServerName(name string) (MCPServerName, bool) {
	for _, server := range aoMCPServers {
		rest, ok := strings.CutPrefix(name, server.name)
		if !ok {
			continue
		}
		parsed := MCPServerName{Server: server.name}
		parts := strings.Split(rest, "-")[1:]
		if len(parts) > 0 && server.isVariant != nil && server.isVariant(parts[0]) {
			parsed.Variant, parts = parts[0], parts[1:]
		}
		if len(parts) > 0 && parts[0] == mcpReadOnlyProcessSuffix && server.name != readonlytools.MCPServerName {
			parsed.ReadOnlyProcess, parts = true, parts[1:]
		}
		if len(parts) > 0 {
			if slot, err := strconv.Atoi(parts[0]); err == nil && slot > 1 {
				parsed.Slot = slot
			}
		}
		if parsed.String() == name {
			return parsed, true
		}
	}
	return MCPServerName{}, false
}

// mcpToolCallName is an MCP tool call's name, taken apart.
type mcpToolCallName struct {
	// server is the server part as agy wrote it, and tool the rest.
	server, tool string
	// ao is set, with ours, when server is one of AO's names.
	ao   MCPServerName
	ours bool
	// renamed is set for one of AO's names followed by agy's `_<8 hex>`
	// spec hash. agy adds it only where one name has two specs, which AO
	// never gives a process, so only conversations recorded by an earlier
	// release carry it. It names the row and approves nothing.
	renamed bool
}

// parseMCPToolCallName takes apart both `mcp__<server>__<tool>` and agy's
// `mcp_<server>_<tool>`, where agy may write a server's hyphens as
// underscores.
func parseMCPToolCallName(name string) (mcpToolCallName, bool) {
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		server, tool, found := strings.Cut(rest, "__")
		if !found || server == "" || tool == "" {
			return mcpToolCallName{}, false
		}
		call, ours := aoMCPToolCall(server, tool)
		if !ours {
			call = mcpToolCallName{server: server, tool: tool}
		}
		return call, true
	}
	rest, ok := strings.CutPrefix(name, "mcp_")
	if !ok {
		return mcpToolCallName{}, false
	}
	// A server's name may hold underscores, so each split is tried. The
	// one whose server lists the tool wins, else the longest server name.
	var best mcpToolCallName
	for i := 1; i+1 < len(rest); i++ {
		if rest[i] != '_' {
			continue
		}
		call, ours := aoMCPToolCall(rest[:i], rest[i+1:])
		if !ours {
			continue
		}
		best = call
		if server, _ := lookupAOMCPServer(call.ao.Server); server.trusted() && server.hasTool(call.ao.Variant, call.tool) {
			break
		}
	}
	if best.ours {
		return best, true
	}
	server, tool, found := strings.Cut(rest, "_")
	if !found || server == "" || tool == "" {
		return mcpToolCallName{}, false
	}
	return mcpToolCallName{server: server, tool: tool}, true
}

// aoMCPToolCall is the call when server, in either spelling, is one of AO's
// names, with or without agy's spec hash.
func aoMCPToolCall(server, tool string) (mcpToolCallName, bool) {
	call := mcpToolCallName{server: server, tool: tool}
	call.ao, call.ours = ParseMCPServerName(strings.ReplaceAll(server, "_", "-"))
	if !call.ours && len(server) > 9 && server[len(server)-9] == '_' && isAgyMCPFingerprint(server[len(server)-8:]) {
		call.ao, call.ours = ParseMCPServerName(strings.ReplaceAll(server[:len(server)-9], "_", "-"))
		call.renamed = call.ours
	}
	return call, call.ours
}

// isAgyMCPFingerprint reports whether s is agy's 8-hex-char server spec hash
// (cli/acp/mcp.Fingerprint, e.g. "997288b7").
func isAgyMCPFingerprint(s string) bool {
	return len(s) == 8 && strings.Trim(s, "0123456789abcdef") == ""
}

// registeredMCPServers returns the names of f.MCPServers that servers, the
// session's own configuration, also has, and whether another server of the
// configuration could be confused with one of them.
func (f *Flavor) registeredMCPServers(servers []acp.MCPServerConfig) (registered map[MCPServerName]bool, colliding bool) {
	registered = make(map[MCPServerName]bool, len(f.MCPServers))
	given := make(map[string]MCPServerName, len(f.MCPServers))
	for _, name := range f.MCPServers {
		given[name.String()] = name
	}
	for _, server := range servers {
		if name, ok := given[strings.TrimSpace(server.Name)]; ok {
			colliding = colliding || registered[name]
			registered[name] = true
		} else if isAOMCPNameOrPrefix(server.Name) {
			colliding = true
		}
	}
	return registered, colliding
}
