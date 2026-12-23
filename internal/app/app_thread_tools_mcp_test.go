package app

import (
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"github.com/google/uuid"
)

// threadMCPEndpoint registers a thread and returns the loopback URL its
// provider would be configured with.
func threadMCPEndpoint(t *testing.T, a *App, thread store.Thread, token string) string {
	t.Helper()
	servers, err := a.threadMCPConfigForThread(thread, token, subThreadPlace{})
	if err != nil {
		t.Fatalf("threadMCPConfigForThread: %v", err)
	}
	entry, ok := servers[threadMCPName].(map[string]any)
	if !ok {
		t.Fatalf("thread tools were not registered: %#v", servers)
	}
	url, _ := entry["url"].(string)
	if url == "" {
		t.Fatalf("thread tools entry carries no url: %#v", entry)
	}
	return url
}

// TestThreadMCPRegistersForInteractiveSessionsAndNotPhases pins who gets
// the server. Every interactive Claude and Codex conversation does;
// a workflow phase runs a scripted step and has no business driving other
// threads, and a provider that cannot host MCP gets nothing.
func TestThreadMCPRegistersForInteractiveSessionsAndNotPhases(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })

	for _, name := range []string{string(provider.Claude), string(provider.Codex)} {
		thread, token := remoteMCPThread(t, app, name)
		servers, err := app.threadMCPConfigForThread(thread, token, subThreadPlace{})
		if err != nil {
			t.Fatalf("%s: threadMCPConfigForThread: %v", name, err)
		}
		if _, ok := servers[threadMCPName]; !ok {
			t.Fatalf("%s interactive session got no thread tools: %#v", name, servers)
		}
	}

	// A workflow phase thread, wired the way the engine wires one.
	project, err := app.store.GetProject(defaultTestProjectID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	snapshot, err := json.Marshal(engine.Snapshot{Workflow: def.Workflow{
		ID: "wf", Phases: []def.Phase{{ID: "build", Driver: def.DriverAgent}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	item := store.WorkItem{
		ID: "tt-item", ProjectID: project.ID, Goal: "g", WorkflowID: "wf", WorkflowScope: "project",
		Snapshot: snapshot, State: string(engine.StateRunning), Source: "manual", CreatedAt: 1,
	}
	if err := app.store.CreateWorkItem(item); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	phase := store.Thread{
		ID: "tt-phase-thread", ProjectID: project.ID, Provider: string(provider.Claude),
		Mode: threadmode.ModeWorkflow, WorkspacePath: project.Path,
	}
	if err := app.store.CreateThread(phase); err != nil {
		t.Fatalf("CreateThread(phase): %v", err)
	}
	if err := app.store.CreateWorkItemPhase(store.WorkItemPhase{
		ItemID: item.ID, PhaseID: "build", Attempt: 1, ThreadID: phase.ID, Status: "running", StartedAt: 10,
	}); err != nil {
		t.Fatalf("CreateWorkItemPhase: %v", err)
	}
	servers, err := app.threadMCPConfigForThread(phase, "phase-token", subThreadPlace{})
	if err != nil {
		t.Fatalf("threadMCPConfigForThread(phase): %v", err)
	}
	if len(servers) != 0 {
		t.Fatalf("a workflow phase session got thread tools: %#v", servers)
	}
	// And the MCP menu does not offer the row either.
	if row := findServer(app.withThreadMCPRow(phase, nil, true), threadMCPName); row.Name != "" {
		t.Fatalf("a workflow phase thread lists the thread tools row: %#v", row)
	}

	// claude-tui hosts the workflow tools and no thread tools
	// (docs/decisions.md).
	terminal, terminalToken := remoteMCPThread(t, app, string(provider.ClaudeTUI))
	servers, err = app.threadMCPConfigForThread(terminal, terminalToken, subThreadPlace{})
	if err != nil || len(servers) != 0 {
		t.Fatalf("claude-tui got thread tools: %#v, %v", servers, err)
	}
	t.Cleanup(func() { _ = app.workflowMCPServer().Close() })
	servers, err = app.workflowMCPConfigForThread(terminal, terminalToken, app.sessionScopeOf(terminal))
	if err != nil || len(servers) != 1 || servers[workflowMCPName] == nil {
		t.Fatalf("claude-tui servers = %#v, %v, want exactly %s", servers, err, workflowMCPName)
	}
}

// TestThreadMCPProviderEntriesAdmitTheToolsWithoutPrompting pins the
// per-provider decoration. Claude takes a per-server timeout in
// milliseconds (the allowlist rides argv); Codex takes seconds and
// approves the server's tools in its own entry, which is what makes these
// tools work under `never` and under the prompting policies alike.
func TestThreadMCPProviderEntriesAdmitTheToolsWithoutPrompting(t *testing.T) {
	t.Parallel()
	base := map[string]any{"type": "http", "url": "https://127.0.0.1:1/x", "headers": map[string]any{"a": "b"}}

	claudeEntry, ok := threadMCPServerConfig(string(provider.Claude), base).(map[string]any)
	if !ok {
		t.Fatalf("claude entry = %T", threadMCPServerConfig(string(provider.Claude), base))
	}
	if claudeEntry["timeout"] != threadMCPCallCeiling.Milliseconds() {
		t.Errorf("claude timeout = %v, want %d ms", claudeEntry["timeout"], threadMCPCallCeiling.Milliseconds())
	}
	if claudeEntry["url"] != base["url"] {
		t.Errorf("claude entry lost the url: %#v", claudeEntry)
	}

	codexEntry, ok := threadMCPServerConfig(string(provider.Codex), base).(map[string]any)
	if !ok {
		t.Fatalf("codex entry = %T", threadMCPServerConfig(string(provider.Codex), base))
	}
	if codexEntry["default_tools_approval_mode"] != "approve" {
		t.Errorf("codex approval mode = %v, want approve", codexEntry["default_tools_approval_mode"])
	}
	if codexEntry["tool_timeout_sec"] != int(threadMCPCallCeiling.Seconds()) {
		t.Errorf("codex tool_timeout_sec = %v, want %d", codexEntry["tool_timeout_sec"], int(threadMCPCallCeiling.Seconds()))
	}

	// The decoration never mutates the shared registration entry.
	if _, present := base["timeout"]; present {
		t.Error("threadMCPServerConfig mutated the shared entry")
	}

	// The ceiling has to sit above the longest wait a tool can park on,
	// or a parked thread_status would be killed by its own timeout.
	if threadMCPCallCeiling.Seconds() <= float64(threadtools.MaxWaitSeconds) {
		t.Errorf("call ceiling %s is not above the %ds maximum wait", threadMCPCallCeiling, threadtools.MaxWaitSeconds)
	}
	if ThreadToolsAllowedTool != "mcp__ao-thread-tools__*" {
		t.Errorf("allowlist entry = %q", ThreadToolsAllowedTool)
	}
}

// TestStartSession_ClaudeAllowsTheThreadToolsWithoutAPrompt asserts the
// whole chain (registration, Config.AllowedTools, buildArgs, argv) by
// recording the real argv the spawned binary was given.
func TestStartSession_ClaudeAllowsTheThreadToolsWithoutAPrompt(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	binary := writeArgvRecordingClaude(t, argvPath)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set binary: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	argv := spawnedClaudeArgv(t, argvPath)
	if !hasArgPair(argv, "--allowedTools", ThreadToolsAllowedTool) {
		t.Fatalf("argv has no `--allowedTools %s`: %v", ThreadToolsAllowedTool, argv)
	}
}

// writeCodexRequestLogBinary is a mock codex app-server that appends every
// request to a log and answers the handshake plus thread/start.
func writeCodexRequestLogBinary(t *testing.T, logPath string) string {
	t.Helper()
	script := "#!/bin/bash\n" +
		"while IFS= read -r line; do\n" +
		"  printf '%s\\n' \"$line\" >> '" + logPath + "'\n" +
		"  id=$(printf '%s' \"$line\" | grep -o '\"id\":[0-9]*' | head -1 | grep -o '[0-9]*')\n" +
		"  if [ -z \"$id\" ]; then continue; fi\n" +
		testutil.MockCodexUnsubscribeShell +
		"  if printf '%s' \"$line\" | grep -q '\"method\":\"config/read\"'; then\n" +
		"    printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"config\":{}}}\\n' \"$id\"\n" +
		"  else\n" +
		"    printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"thread\":{\"id\":\"mock-thread\",\"turns\":[]}}}\\n' \"$id\"\n" +
		"  fi\n" +
		"done\n"
	binary := filepath.Join(t.TempDir(), "codex-log.sh")
	mockexec.Write(t, binary, script)
	return binary
}

// waitForCodexRequest polls the request log for one method's params.
func waitForCodexRequest(t *testing.T, logPath, method string) map[string]any {
	t.Helper()
	var params map[string]any
	waitfor.Until(t, "a "+method+" request in the log", func() bool {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(raw), "\n") {
			var req struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal([]byte(line), &req) == nil && req.Method == method {
				params = req.Params
				return true
			}
		}
		return false
	})
	return params
}

// TestStartSession_CodexCarriesTheThreadToolsEntryAndGuide asserts the
// Codex half end to end: the mcp_servers entry reaches thread/start with
// the approval key and the timeout, and the decision guide rides
// developerInstructions because Codex has no server-instructions channel.
func TestStartSession_CodexCarriesTheThreadToolsEntryAndGuide(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Codex), workspace, "gpt-5", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "requests.jsonl")
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": writeCodexRequestLogBinary(t, logPath)}); err != nil {
		t.Fatalf("set binary: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	params := waitForCodexRequest(t, logPath, "thread/start")
	config, ok := params["config"].(map[string]any)
	if !ok {
		t.Fatalf("thread/start params[config] = %T", params["config"])
	}
	servers, ok := config["mcp_servers"].(map[string]any)
	if !ok {
		t.Fatalf("thread/start config[mcp_servers] = %T", config["mcp_servers"])
	}
	entry, ok := servers[threadMCPName].(map[string]any)
	if !ok {
		t.Fatalf("thread tools absent from the codex entry: %#v", servers)
	}
	if entry["default_tools_approval_mode"] != "approve" {
		t.Errorf("codex entry approval mode = %v, want approve", entry["default_tools_approval_mode"])
	}
	if entry["tool_timeout_sec"] != float64(int(threadMCPCallCeiling.Seconds())) {
		t.Errorf("codex entry tool_timeout_sec = %v", entry["tool_timeout_sec"])
	}

	guide, _ := params["developerInstructions"].(string)
	if guide == "" {
		t.Fatal("thread/start carried no developerInstructions, so the decision guide never reaches Codex")
	}
	// The app guide leads, naming the thread and workflow tools as on, and
	// each server's own guide follows it: Codex reads none from the handshake.
	want := agentGuideText(map[string]bool{threadMCPName: true, workflowMCPName: true}) + "\n\n" +
		app.threadToolsServer().Instructions(app.threadToolsShape(thread.ID, subThreadPlace{})) + "\n\n" +
		app.workflowToolsInstructions(thread.ID)
	if guide != want {
		t.Errorf("developerInstructions:\n%s\nwant:\n%s", guide, want)
	}
}

// With the app guide switched off, Codex still gets the on servers' guides;
// with the thread tools off too, only the workflow tools' guide is sent,
// because a project session always has them.
func TestStartSession_CodexDeveloperInstructionsFollowTheSwitches(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	workspace := t.TempDir()
	thread, err := createTestThread(t, app, string(provider.Codex), workspace, "gpt-5", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "requests.jsonl")
	if _, err := app.settings.Update(map[string]any{
		"codexBinaryPath":   writeCodexRequestLogBinary(t, logPath),
		"agentGuideEnabled": false,
	}); err != nil {
		t.Fatalf("set binary: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	params := waitForCodexRequest(t, logPath, "thread/start")
	workflowGuide := app.workflowToolsInstructions(thread.ID)
	if workflowGuide == "" {
		t.Fatal("a project session has no workflow tools guide")
	}
	if got := params["developerInstructions"]; got != app.threadToolsServer().Instructions(app.threadToolsShape(thread.ID, subThreadPlace{}))+"\n\n"+workflowGuide {
		t.Errorf("guide off: developerInstructions = %v, want the thread and workflow tools guides", got)
	}

	// A second, fresh thread: the first one would resume its provider thread.
	other, err := createTestThread(t, app, string(provider.Codex), workspace, "gpt-5", "chat")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatalf("reset request log: %v", err)
	}
	if _, err := app.settings.Update(map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatalf("disable thread tools: %v", err)
	}
	if err := app.startSessionTakingLock(context.Background(), other.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	params = waitForCodexRequest(t, logPath, "thread/start")
	if got := params["developerInstructions"]; got != workflowGuide {
		t.Errorf("guide and thread tools off: developerInstructions = %v, want the workflow tools guide alone", got)
	}
}

// TestThreadToolsSwitchReachesLiveSessions pins the settings switch: a
// flip walks the live sessions and applies the change through the
// provider's own live-apply mechanism, on both providers.
func TestThreadToolsSwitchReachesLiveSessions(t *testing.T) {
	t.Parallel()
	for _, name := range []string{string(provider.Claude), string(provider.Codex)} {
		t.Run(name, func(t *testing.T) {
			app, _, _ := newMCPTestApp(t)
			ctx, cancel := context.WithCancel(context.Background())
			app.appCtx = ctx
			t.Cleanup(func() { cancel(); _ = app.threadMCPServer().Close() })
			thread, token := remoteMCPThread(t, app, name)
			if _, err := app.threadMCPConfigForThread(thread, token, subThreadPlace{}); err != nil {
				t.Fatalf("register: %v", err)
			}
			capture := t.TempDir()
			if name == string(provider.Claude) {
				sess, err := claude.NewSession(ctx, thread.ID, claude.Config{
					Home:    providertest.Home(),
					Reaper:  procutiltest.Reaper(),
					Cleanup: claude.CleanupDays(0),
					Binary:  writeClaudeMcpToggleCaptureBinary(t, capture), WorkDir: thread.WorkspacePath,
				}, func(provider.ProviderEvent) {})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { closeSessionChecked(t, sess) })
				app.sessionManager().put(thread.ID, session{Token: token, Provider: name, Claude: sess})
			} else {
				sess, err := newCodexSessionForThreadTools(t, ctx, thread, capture)
				if err != nil {
					t.Fatal(err)
				}
				app.sessionManager().put(thread.ID, session{Token: token, Provider: name, Codex: sess})
			}

			// The switch is on by default, so turning it off is the change.
			if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
				t.Fatalf("UpdateSettings: %v", err)
			}
			if app.threadToolsEnabledFor(thread.ID) {
				t.Fatal("the switch is off but the thread still reports the tools enabled")
			}
			if name == string(provider.Claude) {
				envelope := readClaudeMcpToggleCapture(t, capture, 3*time.Second)
				if envelope.Request["serverName"] != threadMCPName {
					t.Fatalf("toggled server = %v, want %s", envelope.Request["serverName"], threadMCPName)
				}
				if enabled, ok := envelope.Request["enabled"].(bool); !ok || enabled {
					t.Fatalf("toggle enabled = %v, want false", envelope.Request["enabled"])
				}
			} else if got := readCodexReloadCapture(t, capture, 3*time.Second); got != "config/mcpServer/reload" {
				t.Fatalf("codex live apply = %q", got)
			}

			// The listing agrees: the row is present and disabled, which is
			// what the MCP menu draws.
			row := findServer(app.withThreadMCPRow(thread, nil, true), threadMCPName)
			if row.Name == "" || row.Disabled || row.Status != "disabled" || row.ToggleDisabledReason == "" {
				t.Fatalf("row with the switch off = %#v", row)
			}
			if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, threadMCPName, true); err == nil {
				t.Fatal("enabled thread tools while settings blocked them")
			}
		})
	}
}

// TestThreadMCPCallRefusedWhileTheSwitchIsOff pins the refusal a racing
// call gets: the registration stays live so the switch can be flipped
// back, and the call is refused with its own documented code rather than
// looking like a broken tool.
func TestThreadMCPCallRefusedWhileTheSwitchIsOff(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	endpoint := threadMCPEndpoint(t, app, thread, token)

	if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	raw := remoteMCPCall(t, endpoint, "thread_search", map[string]any{"limit": 1}, true)
	if !strings.Contains(string(raw), threadToolsDisabledCode) {
		t.Fatalf("refusal does not carry %s: %s", threadToolsDisabledCode, raw)
	}
	// The tool list is empty too, so a fresh handshake sees no tools
	// rather than tools that all refuse.
	if tools := app.threadMCPTools(threadMCPAccess{ThreadID: thread.ID}); len(tools) != 0 {
		t.Fatalf("tools listed with the switch off: %d", len(tools))
	}

	// Back on, the same call answers.
	if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": true}); err != nil {
		t.Fatalf("UpdateSettings(on): %v", err)
	}
	raw = remoteMCPCall(t, endpoint, "thread_search", map[string]any{"limit": 1}, false)
	if len(raw) == 0 {
		t.Fatal("thread_search answered nothing with the switch back on")
	}
}

// TestThreadMCPPerConversationToggleIsANDedWithTheSwitch pins the second
// half: a conversation the user opted out of stays off when the switch is
// on, and turning the switch on does not re-enable it.
func TestThreadMCPPerConversationToggleIsANDedWithTheSwitch(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Claude))

	if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, threadMCPName, false); err != nil {
		t.Fatalf("SetThreadMcpServerEnabled: %v", err)
	}
	servers, err := app.threadMCPConfigForThread(thread, token, subThreadPlace{})
	if err != nil || len(servers) != 0 {
		t.Fatalf("an opted-out conversation registered the server: %#v, %v", servers, err)
	}
	row := findServer(app.withThreadMCPRow(thread, nil, false), threadMCPName)
	if row.Name == "" || !row.Disabled {
		t.Fatalf("opted-out row = %#v", row)
	}

	// The settings switch does not overrule the conversation.
	app.setThreadToolsEnabled(true)
	if app.threadMCPServer().ThreadEnabled(thread.ID) {
		t.Fatal("the settings switch re-enabled a conversation the user turned off")
	}

	if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, threadMCPName, true); err != nil {
		t.Fatalf("SetThreadMcpServerEnabled(on): %v", err)
	}
	servers, err = app.threadMCPConfigForThread(thread, token, subThreadPlace{})
	if err != nil {
		t.Fatalf("threadMCPConfigForThread: %v", err)
	}
	if _, ok := servers[threadMCPName]; !ok {
		t.Fatalf("re-enabled conversation got no server: %#v", servers)
	}
}

// newCodexSessionForThreadTools starts a mock Codex session whose
// app-server records the live MCP reload the switch drives.
func newCodexSessionForThreadTools(t *testing.T, ctx context.Context, thread store.Thread, capture string) (*codex.Session, error) {
	t.Helper()
	sess, err := codex.NewSession(ctx, thread.ID, codex.Config{
		Home:    providertest.Home(),
		Reaper:  procutiltest.Reaper(),
		Binary:  writeCodexRefreshCaptureBinary(t, capture, "thread-tools-provider", ""),
		Model:   "gpt-5",
		WorkDir: thread.WorkspacePath,
	}, func(provider.ProviderEvent) {})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	return sess, nil
}

// postThreadToolsStreamed posts one tools/call the way a provider CLI does,
// accepting the event stream, and returns the JSON of the final message
// event. The response body stays open so the caller controls when the
// connection closes, which is what the server reads as delivery.
func postThreadToolsStreamed(t *testing.T, endpoint, name string, args any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	reader := bufio.NewReader(response.Body)
	for {
		line, err := reader.ReadString('\n')
		if data, found := strings.CutPrefix(line, "data: "); found {
			return strings.TrimSpace(data)
		}
		if err != nil {
			t.Fatalf("%s: the stream ended without a response: %v", name, err)
		}
	}
}

// TestThreadReplyAnswersBeforeItsScratchThreadIsDeleted pins the order a
// responder depends on: an ask is answered in a scratch thread, and that
// thread is deleted only once the reply's own response has reached the
// agent that wrote it. Holding the thread's action lock, which DeleteThread
// takes, stops the deletion where the response must already be out.
func TestThreadReplyAnswersBeforeItsScratchThreadIsDeleted(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })

	source, _ := remoteMCPThread(t, app, string(provider.Claude))
	scratch := store.Thread{
		ID: uuid.NewString(), ProjectID: source.ProjectID, Provider: string(provider.Claude),
		ProjectPath: source.ProjectPath, WorkspacePath: source.WorkspacePath, Mode: threadmode.ModeScratch,
	}
	if err := app.store.CreateThread(scratch); err != nil {
		t.Fatalf("CreateThread(scratch): %v", err)
	}
	sessionToken := uuid.NewString()
	app.sessionManager().put(scratch.ID, session{Token: sessionToken, Provider: string(provider.Claude)})
	if err := app.store.InsertScratchThread(store.ScratchThread{
		ThreadID: scratch.ID, SourceThreadID: source.ID, ReturnMode: threadmode.ModeChat, RequestToken: "reply-token",
	}); err != nil {
		t.Fatalf("InsertScratchThread: %v", err)
	}
	if _, _, err := app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: "reply-token", OwnerDeviceID: threadReceiptLocalOwner, Kind: store.ThreadRequestAsk,
		SourceThreadID: source.ID, TargetThreadID: scratch.ID, State: store.ThreadReceiptRunning,
	}); err != nil {
		t.Fatalf("AcceptThreadRequestReceipt: %v", err)
	}
	endpoint := threadMCPEndpoint(t, app, scratch, sessionToken)

	unlock := app.threadLocks().Lock(scratch.ID)
	var once sync.Once
	release := func() { once.Do(unlock) }
	defer release()

	data := postThreadToolsStreamed(t, endpoint, "thread_reply", map[string]any{
		"token": "reply-token", "text": "the answer",
	})
	if !strings.Contains(data, "reply-token") || strings.Contains(data, `"isError":true`) {
		t.Fatalf("thread_reply answered %s", data)
	}
	if _, err := app.store.GetThread(scratch.ID); err != nil {
		t.Fatalf("the scratch thread went away while its deletion was blocked: %v", err)
	}

	release()
	waitfor.Until(t, "the reply to delete its scratch thread", func() bool {
		_, err := app.store.GetThread(scratch.ID)
		return err != nil
	})
	row, found, err := app.store.GetThreadRequestReceipt("reply-token")
	if err != nil || !found || row.State != store.ThreadReceiptReplied || string(row.Answer) != "the answer" {
		t.Fatalf("receipt after the reply: %+v, found=%v, %v", row, found, err)
	}
}

// pairedComputersStub answers PairedComputers and nothing else; computing
// the shape's computer list touches no other adapter method.
type pairedComputersStub struct {
	threadtools.App
	computers []threadtools.Computer
	err       error
}

func (s pairedComputersStub) PairedComputers(context.Context) ([]threadtools.Computer, error) {
	return s.computers, s.err
}

// TestThreadToolsShapeKeepsTheKnownComputersWhenThePairingReadFails pins
// the shape to the reach the calls actually have. Server.Call refuses a
// call whose pairing read fails, so a shape that answered the same failure
// with the single-computer form would drop computer_id from every schema
// while the refusals still demand one.
func TestThreadToolsShapeKeepsTheKnownComputersWhenThePairingReadFails(t *testing.T) {
	t.Parallel()
	a := &App{}
	paired := []threadtools.Computer{{ID: "c1", Name: "laptop"}, {ID: "c2", Name: "desk"}}

	if got := a.threadToolsShapeComputers(pairedComputersStub{err: errors.New("pairing unreadable")}); len(got) != 0 {
		t.Fatalf("a first failing read invented computers: %#v", got)
	}
	if got := a.threadToolsShapeComputers(pairedComputersStub{computers: paired}); !slices.Equal(got, paired) {
		t.Fatalf("read paired computers = %#v, want %#v", got, paired)
	}
	if got := a.threadToolsShapeComputers(pairedComputersStub{err: errors.New("pairing unreadable")}); !slices.Equal(got, paired) {
		t.Fatalf("a failing read published %#v, want the last known %#v", got, paired)
	}
	if got := a.threadToolsShapeComputers(pairedComputersStub{}); len(got) != 0 {
		t.Fatalf("an empty read kept %#v, want the single-computer shape", got)
	}
}

// While thread tools are off, a call is refused as off before its arguments
// are read: a malformed call gets the same answer.
func TestACallWhileOffIsRefusedBeforeItIsRead(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Claude))
	app.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude)})
	servers, err := app.threadMCPServer().RegisterThread(thread.ID, token, threadMCPAccess{ThreadID: thread.ID, SessionToken: token})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := servers[threadMCPName].(map[string]any)["url"].(string)
	if _, err := app.UpdateSettings(context.Background(), map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatal(err)
	}
	status, reply := remoteMCPRequest(t, endpoint, "tools/call", map[string]any{"arguments": map[string]any{}})
	if status != http.StatusOK || reply["error"] != nil || !strings.Contains(string(reply["result"]), threadToolsDisabledCode) {
		t.Fatalf("malformed call while off: %d %s", status, reply)
	}
}
