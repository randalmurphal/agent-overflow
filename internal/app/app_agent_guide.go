package app

import (
	"strings"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/readonlytools"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/trackertools"
)

// The app guide is the short text Agent Overflow appends to an interactive
// session's system prompt (settings.AgentGuideEnabled): what the chat pane
// renders, and which of the app's own tool servers the session has on. It
// rides `--append-system-prompt-file` on both Claude providers, the
// composed `developerInstructions` on Codex and the appended system prompt
// on agy (docs/specs/prompt-tool-overrides.md).
//
// Workflow sessions (phases and units) never carry it: they run under the
// workflow's own prompt and structured output, and their tool servers are
// granted per phase rather than per conversation.

// agentGuideRendering is the first paragraph, stated against the renderer
// in frontend/src/lib/components/chat (GFM extensions, path links, local
// images, .html links through internal/filepreview).
const agentGuideRendering = "You are running inside Agent Overflow, a desktop app that shows this conversation in a chat pane. Replies render as GitHub-flavored Markdown: tables, task lists, `> [!NOTE]` alerts, footnotes, highlighted code fences, Mermaid in ```mermaid fences (openable full-screen), and LaTeX between `$` or `$$`. Raw HTML shows as text. Source paths open in the local editor (`path:line:col` works). For an interactive deliverable, bundle HTML and all assets (no external dependencies) under the workspace’s `.evidence/` folder and link `[Open preview](.evidence/index.html)`. This works across paired devices. Other hidden folders are private. `![alt](path.png)` shows a local image inline, SVG included."

// agentGuideServer is one app-managed MCP server's sentence in the guide's
// tools paragraph, listed in this order. Every name in appManagedMCPServers
// has an entry here (TestAgentGuideNamesEveryAppManagedServer).
type agentGuideServer struct {
	name     string
	sentence string
}

var agentGuideServers = []agentGuideServer{
	{appbrowser.ServerName, "`" + appbrowser.ServerName + "` is this app's built-in browser pane beside this chat; use its `browser_*` tools for all browser work here instead of other IDE or in-app browser plugins, and make a page visible when the user should see it (screenshots reach only you)."},
	{threadMCPName, "`" + threadMCPName + "` reads, starts, messages and asks threads. Prefer `thread_remind` over session timers for reminders and loops that stay visible and survive restarts."},
	{remoteMCPName, "`" + remoteMCPName + "` runs commands on the user's other computers."},
	{workflowMCPName, "`" + workflowMCPName + "` starts, watches and steers this project's workflow runs and authors its workflows."},
	{trackerMCPName, "`" + trackerMCPName + "` finds, reads, and changes tickets in the user's issue tracker."},
	{readonlyMCPName, "`" + readonlyMCPName + "` searches this workspace's files and reads its git state while the session is read-only."},
}

const (
	agentGuideToolsOpening = "App tools: "
	agentGuideToolsClosing = " Load a server's tools when the task calls for them."
)

// agentGuideText renders the guide for a session whose effective tool
// servers are the names in `on`. With none on, the tools paragraph is
// omitted rather than left as an empty heading.
func agentGuideText(on map[string]bool) string {
	sentences := make([]string, 0, len(agentGuideServers))
	for _, server := range agentGuideServers {
		if on[server.name] {
			sentences = append(sentences, server.sentence)
		}
	}
	if len(sentences) == 0 {
		return agentGuideRendering
	}
	return agentGuideRendering + "\n\n" + agentGuideToolsOpening + strings.Join(sentences, " ") + agentGuideToolsClosing
}

// agentGuideServersOn names the app-managed servers a session will actually
// have tools from. `registered` is the server map the session is spawned
// with; registration alone is not enough for the browser server, which is
// registered whenever the engine exists so the tool list can be switched on
// live, and for the thread tools, whose entry stays while the switch is off.
func (a *App) agentGuideServersOn(threadID string, registered map[string]any) map[string]bool {
	on := make(map[string]bool, len(agentGuideServers))
	if registered[appbrowser.ServerName] != nil && a.currentSettings().BrowserEnabled &&
		a.browser.mcp != nil && a.browser.mcp.ThreadEnabled(threadID) {
		on[appbrowser.ServerName] = true
	}
	if registered[threadMCPName] != nil && a.threadToolsEnabledFor(threadID) {
		on[threadMCPName] = true
	}
	if registered[remoteMCPName] != nil {
		on[remoteMCPName] = true
	}
	if registered[workflowMCPName] != nil {
		on[workflowMCPName] = true
	}
	if registered[trackerMCPName] != nil {
		on[trackerMCPName] = true
	}
	if registered[readonlyMCPName] != nil {
		on[readonlyMCPName] = true
	}
	return on
}

// agentGuideFor is the guide one session carries, or "" when the setting
// is off, the thread is a workflow session, or the provider is not one the
// guide reaches.
func (a *App) agentGuideFor(thread store.Thread, servers sessionToolServers) (string, error) {
	if !provider.CapabilitiesForProvider(thread.Provider).SupportsAppendSystemPrompt {
		return "", nil
	}
	if !a.currentSettings().AgentGuideEnabled {
		return "", nil
	}
	// Every workflow-mode thread (a phase or a unit), whether or not its
	// attempt row has been attached yet: a workflow session runs under its
	// workflow's prompt and structured output, with tool servers granted
	// per phase, so the chat-pane guide is not its contract.
	if thread.Mode == threadmode.ModeWorkflow {
		return "", nil
	}
	guide := agentGuideText(servers.on)
	for name, wireName := range servers.wireNames {
		guide = strings.ReplaceAll(guide, "`"+name+"`", "`"+wireName+"`")
	}
	return guide, nil
}

// sessionToolServers is what a session's prompt says about its tool
// servers.
type sessionToolServers struct {
	// on names the app-managed servers the session has tools from.
	on map[string]bool
	// wireNames maps a server to the name the provider was given for it,
	// where that is not the server's own.
	wireNames map[string]string
	// threadGuide and workflowGuide render the guides that depend on the
	// session.
	threadGuide, workflowGuide func() string
}

// sessionToolServersFor describes the servers a session of threadID is
// registered with, each under its own name.
func (a *App) sessionToolServersFor(threadID string, registered map[string]any, place subThreadPlace) sessionToolServers {
	return sessionToolServers{
		on:            a.agentGuideServersOn(threadID, registered),
		threadGuide:   func() string { return a.threadToolsServer().Instructions(a.threadToolsShape(threadID, place)) },
		workflowGuide: func() string { return a.workflowToolsInstructions(threadID) },
	}
}

// sessionPrompts is what one session appends to its provider's system
// prompt: claudeAppend for Claude and Claude's terminal, withServerGuides
// for Codex's developer instructions and agy's appended prompt. Both keep
// one order: the app guide, a standing agent's block, in withServerGuides
// the on servers' guides, and last the thread's spawn instructions, so a
// spawn's role follows everything the app and the person append and
// replaces none of it. The person's own system prompt override is a
// separate channel (SessionOptions.SystemPrompt) that both follow.
type sessionPrompts struct {
	claudeAppend     string
	withServerGuides string
}

// sessionPromptsFor composes a session's sessionPrompts. A standing
// agent's block (app_standing_agents.go) rides whatever the guide setting
// says, except on a provider whose memory hook carries it
// (AssistantBlockInMemoryHook). Memory rides a SessionStart hook instead (app_memory.go), so an
// edit to it leaves the prompt, and the provider's prompt cache, as they
// were.
func (a *App) sessionPromptsFor(t store.Thread, servers sessionToolServers, agentBlock string) (sessionPrompts, error) {
	guide, err := a.agentGuideFor(t, servers)
	if err != nil {
		return sessionPrompts{}, err
	}
	if !provider.CapabilitiesForProvider(t.Provider).AssistantBlockInMemoryHook {
		guide = joinPromptParts(guide, agentBlock)
	}
	prompts := sessionPrompts{claudeAppend: joinPromptParts(guide, t.SpawnInstructions)}
	if provider.CapabilitiesForProvider(t.Provider).HidesMCPInstructions {
		prompts.withServerGuides = joinPromptParts(servers.guidesPrompt(guide), t.SpawnInstructions)
	}
	return prompts, nil
}

// guidesPrompt composes the app guide, then the guide of each on server
// that Claude would read from the MCP handshake instead. Codex shows a
// server's `instructions` to no model, and agy is given none
// (threadmcp.Server.OpenShared), so this is the only way those guides reach
// either. Empty when nothing applies, and Codex then omits the field so the
// cwd's configured instructions stand unchanged.
func (s sessionToolServers) guidesPrompt(appGuide string) string {
	on := s.on
	parts := make([]string, 0, 3)
	if appGuide != "" {
		parts = append(parts, appGuide)
	}
	if on[appbrowser.ServerName] {
		parts = append(parts, appbrowser.Instructions())
	}
	if on[threadMCPName] {
		parts = append(parts, s.threadGuide())
	}
	if on[workflowMCPName] {
		parts = append(parts, s.workflowGuide())
	}
	if on[trackerMCPName] {
		parts = append(parts, trackertools.Instructions)
	}
	if on[readonlyMCPName] {
		parts = append(parts, readonlytools.Instructions)
	}
	return strings.Join(parts, "\n\n")
}

// codexDeveloperInstructionsDelivery gives a Codex session the record of
// what threadID's Codex thread last received as developer instructions,
// and the write that updates it. A resumed thread restores its context
// from the rollout and never shows a changed `developerInstructions` to
// the model, so the session injects a changed composition once
// (internal/provider/codex/developer_instructions.go).
func (a *App) codexDeveloperInstructionsDelivery(threadID, resumeRef string) (*codex.DeveloperInstructionsDelivery, error) {
	delivery := &codex.DeveloperInstructionsDelivery{
		Record: func(codexThreadID, digest string) error {
			return a.store.PutCodexDeveloperInstructionsDigest(threadID, codexThreadID, digest)
		},
	}
	if resumeRef == "" {
		return delivery, nil
	}
	received, _, err := a.store.CodexDeveloperInstructionsDigest(threadID, resumeRef)
	if err != nil {
		return nil, err
	}
	delivery.Received = received
	return delivery, nil
}
