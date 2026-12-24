package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/readonlytools"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
)

// Every server the app registers on a session itself must have a line in
// the guide, or a new server ships with tools the model is never told about.
func TestAgentGuideNamesEveryAppManagedServer(t *testing.T) {
	t.Parallel()
	named := make(map[string]bool, len(agentGuideServers))
	for _, server := range agentGuideServers {
		if !strings.Contains(server.sentence, "`"+server.name+"`") {
			t.Errorf("guide sentence for %s does not name the server: %q", server.name, server.sentence)
		}
		named[server.name] = true
	}
	for _, name := range appManagedMCPServers {
		if !named[name] {
			t.Errorf("app-managed server %s has no sentence in the agent guide", name)
		}
	}
	if len(agentGuideServers) != len(appManagedMCPServers) {
		t.Errorf("guide lists %d servers, app manages %d", len(agentGuideServers), len(appManagedMCPServers))
	}
}

// The tools paragraph names exactly the servers that are on, in the guide's
// order, and disappears entirely when none is.
func TestAgentGuideTextListsOnlyTheServersThatAreOn(t *testing.T) {
	t.Parallel()
	none := agentGuideText(nil)
	if none != agentGuideRendering {
		t.Fatalf("guide with no servers = %q, want the rendering paragraph alone", none)
	}
	for _, name := range appManagedMCPServers {
		if strings.Contains(none, name) {
			t.Errorf("guide with no servers still names %s", name)
		}
	}

	browserOnly := agentGuideText(map[string]bool{appbrowser.ServerName: true})
	if !strings.HasPrefix(browserOnly, agentGuideRendering+"\n\n"+agentGuideToolsOpening) {
		t.Fatalf("guide does not open its tools paragraph after the rendering one:\n%s", browserOnly)
	}
	if !strings.HasSuffix(browserOnly, agentGuideToolsClosing) {
		t.Fatalf("guide does not close its tools paragraph:\n%s", browserOnly)
	}
	if !strings.Contains(browserOnly, "`"+appbrowser.ServerName+"`") {
		t.Errorf("browser-only guide does not name the browser server:\n%s", browserOnly)
	}
	for _, name := range []string{threadMCPName, remoteMCPName, workflowMCPName, trackerMCPName, readonlyMCPName} {
		if strings.Contains(browserOnly, name) {
			t.Errorf("browser-only guide names %s:\n%s", name, browserOnly)
		}
	}

	all := agentGuideText(map[string]bool{appbrowser.ServerName: true, threadMCPName: true, remoteMCPName: true, workflowMCPName: true, trackerMCPName: true, readonlyMCPName: true})
	last := -1
	for _, server := range agentGuideServers {
		at := strings.Index(all, server.sentence)
		if at < 0 {
			t.Fatalf("full guide lacks the %s sentence:\n%s", server.name, all)
		}
		if at < last {
			t.Errorf("full guide lists %s out of order", server.name)
		}
		last = at
	}
	if strings.Count(all, agentGuideToolsOpening) != 1 {
		t.Errorf("full guide opens its tools paragraph %d times", strings.Count(all, agentGuideToolsOpening))
	}
}

// The on set is the effective one, not the registered one: the browser
// entry is registered while its switch is off so the list can be turned on
// live, and the thread-tools entry stays through its switch too.
func TestAgentGuideServersOnFollowTheEffectiveSwitches(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	app.browser.mcp = appbrowser.NewMCPServer(nil, true)
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	registered := map[string]any{
		appbrowser.ServerName: map[string]any{"url": "http://127.0.0.1/browser/" + token},
		threadMCPName:         map[string]any{"url": "http://127.0.0.1/threads/" + token},
		remoteMCPName:         map[string]any{"url": "http://127.0.0.1/remote/" + token},
		workflowMCPName:       map[string]any{"url": "http://127.0.0.1/workflows/" + token},
		trackerMCPName:        map[string]any{"url": "http://127.0.0.1/tickets/" + token},
		readonlyMCPName:       map[string]any{"url": "http://127.0.0.1/readonly/" + token},
	}

	on := app.agentGuideServersOn(thread.ID, registered)
	for _, name := range appManagedMCPServers {
		if !on[name] {
			t.Errorf("%s registered and switched on, but not in the guide", name)
		}
	}

	if _, err := app.settings.Update(map[string]any{"browserEnabled": false}); err != nil {
		t.Fatalf("disable browser: %v", err)
	}
	if app.agentGuideServersOn(thread.ID, registered)[appbrowser.ServerName] {
		t.Error("browser named in the guide while the global switch is off")
	}
	if _, err := app.settings.Update(map[string]any{"browserEnabled": true}); err != nil {
		t.Fatalf("enable browser: %v", err)
	}
	app.browser.mcp.SetThreadEnabled(thread.ID, false)
	if app.agentGuideServersOn(thread.ID, registered)[appbrowser.ServerName] {
		t.Error("browser named in the guide while the thread switch is off")
	}

	if _, err := app.settings.Update(map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatalf("disable thread tools: %v", err)
	}
	if app.agentGuideServersOn(thread.ID, registered)[threadMCPName] {
		t.Error("thread tools named in the guide while the switch is off")
	}

	if on := app.agentGuideServersOn(thread.ID, nil); len(on) != 0 {
		t.Errorf("nothing registered, yet the guide names %v", on)
	}
}

// The setting is the master switch, and a workflow session never carries
// the guide: it runs under its workflow's own prompt and structured output,
// and the exclusion is by mode so a thread whose attempt row is not attached
// yet is excluded too.
func TestAgentGuideForHonorsTheSettingAndSkipsWorkflowThreads(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, _ := remoteMCPThread(t, app, string(provider.Claude))

	guide, err := app.agentGuideFor(thread, sessionToolServers{})
	if err != nil {
		t.Fatalf("agentGuideFor: %v", err)
	}
	if guide != agentGuideRendering {
		t.Fatalf("default guide = %q, want the rendering paragraph", guide)
	}

	tui := thread
	tui.Provider = string(provider.ClaudeTUI)
	if guide, err := app.agentGuideFor(tui, sessionToolServers{}); err != nil || guide != agentGuideRendering {
		t.Fatalf("claude-tui guide = %q, %v; want the rendering paragraph", guide, err)
	}

	if _, err := app.settings.Update(map[string]any{"agentGuideEnabled": false}); err != nil {
		t.Fatalf("disable guide: %v", err)
	}
	if guide, err := app.agentGuideFor(thread, sessionToolServers{}); err != nil || guide != "" {
		t.Fatalf("guide with the setting off = %q, %v; want none", guide, err)
	}
	if _, err := app.settings.Update(map[string]any{"agentGuideEnabled": true}); err != nil {
		t.Fatalf("enable guide: %v", err)
	}

	phase := store.Thread{ID: "phase-thread", ProjectID: thread.ProjectID, Provider: string(provider.Claude), Mode: threadmode.ModeWorkflow}
	if _, ok, err := app.deriveCallerScope(phase); err != nil || ok {
		t.Fatalf("unattached workflow thread scope: ok=%t err=%v; the fixture must not resolve a phase", ok, err)
	}
	if guide, err := app.agentGuideFor(phase, sessionToolServers{}); err != nil || guide != "" {
		t.Fatalf("workflow thread guide = %q, %v; want none", guide, err)
	}
}

// Codex reads no server instructions from the handshake, so its developer
// instructions carry the app guide and then each on server's own guide.
func TestCodexDeveloperInstructionsComposeTheGuides(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	app.browser.mcp = appbrowser.NewMCPServer(nil, true)
	thread, token := remoteMCPThread(t, app, string(provider.Codex))
	registered := map[string]any{
		appbrowser.ServerName: map[string]any{"url": "http://127.0.0.1/browser/" + token},
		threadMCPName:         map[string]any{"url": "http://127.0.0.1/threads/" + token},
	}

	got := app.sessionToolServersFor(thread.ID, registered, subThreadPlace{}).guidesPrompt("APP GUIDE")
	want := strings.Join([]string{
		"APP GUIDE",
		appbrowser.Instructions(),
		app.threadToolsServer().Instructions(app.threadToolsShape(thread.ID, subThreadPlace{})),
	}, "\n\n")
	if got != want {
		t.Fatalf("composed developer instructions:\n%s\nwant:\n%s", got, want)
	}

	app.browser.mcp.SetThreadEnabled(thread.ID, false)
	if got := app.sessionToolServersFor(thread.ID, registered, subThreadPlace{}).guidesPrompt("APP GUIDE"); strings.Contains(got, appbrowser.Instructions()) {
		t.Error("browser guide composed while the thread's browser switch is off")
	}

	if got := app.sessionToolServersFor(thread.ID, nil, subThreadPlace{}).guidesPrompt(""); got != "" {
		t.Fatalf("nothing on and no app guide, yet developer instructions = %q", got)
	}
	app.browser.mcp.SetThreadEnabled(thread.ID, true)
	if got := app.sessionToolServersFor(thread.ID, registered, subThreadPlace{}).guidesPrompt(""); !strings.HasPrefix(got, appbrowser.Instructions()) {
		t.Fatalf("with the app guide off the server guides must still ride alone; got %q", got)
	}
}

// agy writes a server's MCP `instructions` to a file and never shows them
// to the model, so an agy session's appended system prompt carries the
// guide of each server registered for it, the same text Codex receives,
// and nothing of a server it was not given. A resume with the same
// servers sends the same bytes.
func TestAgySessionAppendCarriesTheRegisteredServersGuides(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	attachFileAccountStoresForTest(t, app)
	t.Cleanup(func() { _ = app.readonlyMCPServer().Close() })
	logPath := filepath.Join(t.TempDir(), "wire.log")
	if _, err := app.settings.Update(map[string]any{"agyBinaryPath": writeSharedPoolAgyBinary(t, logPath)}); err != nil {
		t.Fatal(err)
	}
	thread, err := createTestThread(t, app, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.store.UpdateRuntimeMode(thread.ID, string(provider.RuntimeReadOnly)); err != nil {
		t.Fatal(err)
	}
	open := func(wantMethod string) string {
		t.Helper()
		if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
			t.Fatalf("start session: %v", err)
		}
		method, appended := lastAgySessionAppend(t, logPath)
		if method != wantMethod {
			t.Fatalf("session opened with %s, want %s", method, wantMethod)
		}
		if err := app.StopSession(thread.ID); err != nil {
			t.Fatal(err)
		}
		return appended
	}
	threadGuide := app.threadToolsServer().Instructions(app.threadToolsShape(thread.ID, subThreadPlace{}))
	workflowGuide := app.workflowToolsInstructions(thread.ID)
	if threadGuide == "" || workflowGuide == "" {
		t.Fatal("test app composes no thread or workflow tools guide")
	}

	first := open("session/new")
	for name, guide := range map[string]string{threadMCPName: threadGuide, workflowMCPName: workflowGuide, readonlyMCPName: readonlytools.Instructions} {
		if !strings.Contains(first, guide) {
			t.Errorf("append lacks the %s guide:\n%s", name, first)
		}
	}
	if resumed := open("session/resume"); resumed != first {
		t.Fatalf("resume with the same servers changed the append:\n%s\nwant:\n%s", resumed, first)
	}

	app.threadMCPServer().SetThreadEnabled(thread.ID, false)
	if off := open("session/resume"); strings.Contains(off, threadGuide) || !strings.Contains(off, workflowGuide) {
		t.Fatalf("with the thread tools off the append must drop only their guide:\n%s", off)
	}
}

// lastAgySessionAppend is the method and `_meta.antigravity.systemPrompt.append`
// of the last session open the fake agy logged.
func lastAgySessionAppend(t *testing.T, logPath string) (string, string) {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `"method":"session/new"`) || strings.Contains(line, `"method":"session/resume"`) {
			last = line
		}
	}
	var frame struct {
		Method string `json:"method"`
		Params struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(last), &frame); err != nil {
		t.Fatalf("session open frame %q: %v", last, err)
	}
	return frame.Method, frame.Params.Meta.Antigravity.SystemPrompt.Append
}
