package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"github.com/google/uuid"
)

// Only an Antigravity session running read-only gets the tools; any other
// start forgets an earlier registration of the thread.
func TestReadonlyToolsAttachOnlyToReadOnlyAgySessions(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	t.Cleanup(func() { _ = app.readonlyMCPServer().Close() })
	workDir := t.TempDir()
	for _, providerName := range []provider.ProviderKind{provider.Claude, provider.ClaudeTUI, provider.Codex, provider.Agy} {
		for _, mode := range provider.AllRuntimeModes {
			thread := store.Thread{ID: uuid.NewString(), Provider: string(providerName)}
			token := uuid.NewString()
			if _, err := app.readonlyMCPServer().RegisterThread(thread.ID, "earlier", readonlyMCPAccess{}); err != nil {
				t.Fatal(err)
			}
			config, err := app.readonlyMCPConfigForThread(thread, token, mode, workDir)
			if err != nil {
				t.Fatalf("%s/%s: %v", providerName, mode, err)
			}
			want := providerName == provider.Agy && mode == provider.RuntimeReadOnly
			if got := config[readonlyMCPName] != nil; got != want {
				t.Errorf("%s/%s: attached = %v, want %v", providerName, mode, got, want)
			}
			if app.readonlyMCPServer().HoldsSession(thread.ID, token) != want || app.readonlyMCPServer().HoldsSession(thread.ID, "earlier") {
				t.Errorf("%s/%s: registration not replaced or forgotten", providerName, mode)
			}
		}
	}
}

// The full path through a live agy session: a read-only start carries the
// server and its tools answer; leaving read-only asks for the restart that
// drops the server and leaves the session read-only until then, because it
// runs on a read-only agy process; coming back asks for the restart that
// restores it; a round trip without a restart needs none.
func TestReadonlyToolsFollowAnAgySessionsRuntimeMode(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	attachFileAccountStoresForTest(t, app)
	t.Cleanup(func() { _ = app.readonlyMCPServer().Close() })
	logPath := filepath.Join(t.TempDir(), "wire.log")
	if _, err := app.settings.Update(map[string]any{"agyBinaryPath": writeSharedPoolAgyBinary(t, logPath)}); err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "notes.txt"), []byte("find the needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	thread, err := createTestThread(t, app, string(provider.Agy), workspace, "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	setMode := func(mode provider.RuntimeMode) {
		t.Helper()
		if err := app.store.UpdateRuntimeMode(thread.ID, string(mode)); err != nil {
			t.Fatal(err)
		}
	}
	start := func() string {
		t.Helper()
		if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
			t.Fatalf("start session: %v", err)
		}
		sess, ok := app.sessionManager().get(thread.ID)
		if !ok {
			t.Fatal("no live session")
		}
		return sess.Token
	}

	setMode(provider.RuntimeReadOnly)
	token := start()
	server := lastAgyMCPServer(t, logPath, readonlyMCPName)
	if server.URL == "" {
		t.Fatal("read-only session started without the read-only tools")
	}
	sess, _ := app.sessionManager().get(thread.ID)
	conversation := sess.ACP.SessionID()
	call := func(wantRefused bool) string {
		t.Helper()
		answer := agyCall(t, server, conversation, "grep", map[string]any{"pattern": "needle"})
		if refused := strings.Contains(answer, `"isError":true`); refused != wantRefused {
			t.Fatalf("grep refused = %v, want %v: %s", refused, wantRefused, answer)
		}
		return answer
	}
	if text := call(false); !strings.Contains(text, "notes.txt:1:find the needle") {
		t.Fatalf("grep reply: %q", text)
	}

	// Leaving read-only: nothing applies live, the session stays read-only
	// with its tools, and the reconciler is told to restart.
	setMode(provider.RuntimeAuto)
	if app.liveApplySessionConfig(thread.ID, false) {
		t.Fatal("leaving read-only did not ask for a restart")
	}
	if sess, _ := app.sessionManager().get(thread.ID); sess.Token != token || sess.LaunchOptions.RuntimeMode != provider.RuntimeReadOnly {
		t.Fatalf("leaving read-only changed the live session: token %q mode %q", sess.Token, sess.LaunchOptions.RuntimeMode)
	}
	call(false)
	// A round trip back to read-only before the restart needs none.
	setMode(provider.RuntimeReadOnly)
	if !app.liveApplySessionConfig(thread.ID, false) {
		t.Fatal("returning to read-only with the tools still held asked for a restart")
	}
	call(false)

	// The restart a write mode asks for drops the server.
	setMode(provider.RuntimeAuto)
	if app.liveApplySessionConfig(thread.ID, false) {
		t.Fatal("leaving read-only did not ask for a restart")
	}
	start()
	if got := lastAgyMCPServer(t, logPath, readonlyMCPName); got.URL != "" {
		t.Fatal("a write session started with the read-only tools")
	}
	call(true)
	if !app.liveApplySessionConfig(thread.ID, false) {
		t.Fatal("a write session without the tools asked for a restart")
	}

	// Entering read-only asks for the restart that attaches them.
	setMode(provider.RuntimeReadOnly)
	if app.liveApplySessionConfig(thread.ID, false) {
		t.Fatal("entering read-only did not ask for a restart")
	}
	start()
	server = lastAgyMCPServer(t, logPath, readonlyMCPName)
	if server.URL == "" {
		t.Fatal("the read-only restart did not attach the tools")
	}
	call(false)
	if err := app.StopSession(thread.ID); err != nil {
		t.Fatal(err)
	}
	call(true)
}

// readonlyCall greps for "needle" and returns the reply text.
func readonlyCall(t *testing.T, url string, wantError bool) string {
	t.Helper()
	return string(remoteMCPCall(t, url, "grep", map[string]any{"pattern": "needle"}, wantError))
}

// lastAgyMCPServer is the server AO calls server in the last session frame
// the fake agy logged with an MCP server list (session/new, or the load or
// resume of a restart), zero when that frame did not carry it.
func lastAgyMCPServer(t *testing.T, logPath, server string) acp.MCPServerConfig {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `"mcpServers"`) {
			last = line
		}
	}
	var frame struct {
		Params struct {
			MCPServers []acp.MCPServerConfig `json:"mcpServers"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(last), &frame); err != nil {
		t.Fatalf("session frame: %v", err)
	}
	for _, s := range frame.Params.MCPServers {
		if name, ok := agy.ParseMCPServerName(s.Name); ok && name.Server == server {
			return s
		}
	}
	return acp.MCPServerConfig{}
}

// A tools call is refused unless the session it was issued to is still the
// live one, still read-only.
func TestReadonlyToolsRefuseAnotherOrAWriteSession(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	t.Cleanup(func() { _ = app.readonlyMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Agy))
	config, err := app.readonlyMCPConfigForThread(thread, token, provider.RuntimeReadOnly, thread.WorkspacePath)
	if err != nil {
		t.Fatal(err)
	}
	url := config[readonlyMCPName].(map[string]any)["url"].(string)
	for _, live := range []session{
		{Token: token, Provider: string(provider.Agy)},
		{Token: "other", Provider: string(provider.Agy), LaunchOptions: provider.SessionOptions{RuntimeMode: provider.RuntimeReadOnly}},
	} {
		app.sessionManager().put(thread.ID, live)
		if text := readonlyCall(t, url, true); !strings.Contains(text, "readonly_session_inactive") {
			t.Errorf("session %+v: %q", live, text)
		}
	}
	app.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Agy), LaunchOptions: provider.SessionOptions{RuntimeMode: provider.RuntimeReadOnly}})
	if text := readonlyCall(t, url, false); text != "0 matches" {
		t.Errorf("live read-only session: %q", text)
	}
}

// The menu shows the server without a toggle for a thread whose session has
// it or whose next one would, and the toggle and reconnect paths refuse.
func TestReadonlyMCPRowFollowsTheMode(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	t.Cleanup(func() { _ = app.readonlyMCPServer().Close() })
	thread, token := remoteMCPThread(t, app, string(provider.Agy))

	thread.RuntimeMode = string(provider.RuntimeAuto)
	if row := findServer(app.withReadonlyMCPRow(thread, []ThreadMCPServer{{Name: readonlyMCPName}}, ""), readonlyMCPName); row.Name != "" {
		t.Fatalf("write thread row = %#v", row)
	}
	thread.RuntimeMode = string(provider.RuntimeReadOnly)
	row := findServer(app.withReadonlyMCPRow(thread, nil, ""), readonlyMCPName)
	if row.Name != readonlyMCPName || row.Source != mcpRowSourceConfig || row.ToggleDisabledReason == "" {
		t.Fatalf("stopped read-only row = %#v", row)
	}
	// A live session's row is what that session holds, whatever the mode now.
	if row := findServer(app.withReadonlyMCPRow(thread, nil, token), readonlyMCPName); row.Name != "" {
		t.Fatalf("live session without the tools: row = %#v", row)
	}
	if _, err := app.readonlyMCPConfigForThread(thread, token, provider.RuntimeReadOnly, thread.WorkspacePath); err != nil {
		t.Fatal(err)
	}
	thread.RuntimeMode = string(provider.RuntimeAuto)
	if row := findServer(app.withReadonlyMCPRow(thread, nil, token), readonlyMCPName); row.Source != mcpRowSourceSession || row.Disabled {
		t.Fatalf("live session with the tools: row = %#v", row)
	}

	if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, readonlyMCPName, false); !errors.Is(err, errReadonlyToolsAlwaysOn) {
		t.Fatalf("switching the read-only tools off = %v", err)
	}
	if err := app.ReconnectMcpServer(thread.ID, readonlyMCPName); !errors.Is(err, errReadonlyToolsReconnect) {
		t.Fatalf("reconnecting the read-only tools = %v", err)
	}
}
