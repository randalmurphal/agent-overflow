package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"github.com/google/uuid"
)

// remoteToolsPeer saves a paired computer in dir whose agent access starts
// off, so a test turns the destination opt-in on and off itself.
func remoteToolsPeer(t *testing.T, a *App, dir string) string {
	t.Helper()
	manager, err := newTestBackends(t, dir, "source", "test")
	if err != nil {
		t.Fatal(err)
	}
	a.backends = manager
	peer := deviceclient.Session{BackendID: uuid.NewString(), SessionID: "test", Credential: "test", Endpoint: "https://127.0.0.1:1"}
	if err := deviceclient.SaveSession(dir, peer); err != nil {
		t.Fatal(err)
	}
	return peer.BackendID
}

func setAgentAccess(t *testing.T, a *App, peer string, enabled bool) {
	t.Helper()
	if err := a.backends.SetAgentAccess(peer, enabled); err != nil {
		t.Fatal(err)
	}
}

// writeClaudeControlCaptureBinary is a fake Claude CLI that records every
// control_request it reads in capture.jsonl and answers each with
// success: mcp_set_servers with the CLI's {added, removed, errors} body,
// mcp_status with no servers, anything else with an empty body.
func writeClaudeControlCaptureBinary(t *testing.T, captureDir string) string {
	t.Helper()
	return writeGatedClaudeControlCaptureBinary(t, captureDir, "")
}

// writeGatedClaudeControlCaptureBinary is writeClaudeControlCaptureBinary
// whose mcp_set_servers answer waits until the file gate exists, when gate
// is set.
func writeGatedClaudeControlCaptureBinary(t *testing.T, captureDir, gate string) string {
	t.Helper()
	wait := ""
	if gate != "" {
		wait = `while [ ! -e ` + stringsx.ShellQuote(gate) + ` ]; do ` + shellParentAlive() + ` || exit 1; sleep 0.01; done; `
	}
	script := `#!/bin/sh
set -u
while IFS= read -r line; do
    case "$line" in
        *'"type":"control_request"'*) ;;
        *) continue ;;
    esac
    printf '%s\n' "$line" >> ` + stringsx.ShellQuote(filepath.Join(captureDir, "capture.jsonl")) + `
    reqid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
    case "$line" in
        *'"subtype":"mcp_set_servers"'*) ` + wait + `body='{"added":[],"removed":[],"errors":{}}' ;;
        *'"subtype":"mcp_status"'*) body='{"mcpServers":[]}' ;;
        *) body='{}' ;;
    esac
    printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":%s}}\n' "$reqid" "$body"
done
`
	path := filepath.Join(t.TempDir(), "claude-control-capture.sh")
	mockexec.Write(t, path, script)
	return path
}

// claudeControlRequests returns the captured requests of subtype, in order.
func claudeControlRequests(t *testing.T, captureDir, subtype string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(captureDir, "capture.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []map[string]any
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var env claudeControlRequestEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("capture line %q: %v", line, err)
		}
		if env.Request["subtype"] == subtype {
			out = append(out, env.Request)
		}
	}
	return out
}

// waitClaudeControl waits for the nth request of subtype and returns it.
func waitClaudeControl(t *testing.T, captureDir, subtype string, n int) map[string]any {
	t.Helper()
	var got []map[string]any
	waitForCondition(t, subtype+" captured", func() bool {
		got = claudeControlRequests(t, captureDir, subtype)
		return len(got) >= n
	})
	return got[n-1]
}

func remoteToolsListed(t *testing.T, url string) bool {
	t.Helper()
	status, reply := remoteMCPRequest(t, url, "tools/list", nil)
	if status != http.StatusOK {
		t.Fatalf("tools/list: status %d", status)
	}
	return strings.Contains(string(reply["result"]), `"remote_run"`)
}

// A Claude session started before any computer was enabled for agent tools
// gains ao-remote-tools live through mcp_set_servers, its tools list and
// answer. Losing only the destination opt-in keeps the pushed server for the
// jobs already running; the thread's switch removes it and revokes its URL.
func TestRemoteToolsReachALiveClaudeSessionAndLeaveIt(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	a, _, _ := newMCPTestApp(t)
	peer := remoteToolsPeer(t, a, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	a.appCtx = ctx
	t.Cleanup(func() { cancel(); a.remoteMCP.wg.Wait(); _ = a.remoteMCPServer().Close() })
	thread, token := remoteMCPThread(t, a, string(provider.Claude))

	// The start: no computer is enabled, so nothing is registered.
	if config, err := a.remoteMCPConfigForThread(thread, token); err != nil || len(config) != 0 {
		t.Fatalf("ineligible start registered %v (%v)", config, err)
	}
	capture := t.TempDir()
	ps, err := claude.NewSession(ctx, thread.ID, claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeClaudeControlCaptureBinary(t, capture), WorkDir: thread.WorkspacePath}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	a.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude), Claude: ps})
	a.startRemoteMCPRefresh()

	setAgentAccess(t, a, peer, true)
	a.signalRemotePeers()
	push := waitClaudeControl(t, capture, "mcp_set_servers", 1)
	servers, _ := push["servers"].(map[string]any)
	entry, _ := servers[remoteMCPName].(map[string]any)
	if len(servers) != 1 || entry == nil {
		t.Fatalf("push named %v, want only %s", servers, remoteMCPName)
	}
	url, _ := entry["url"].(string)
	if url == "" || entry["type"] != "http" || entry["timeout"] != float64(remoteMCPCallCeiling.Milliseconds()) {
		t.Fatalf("pushed entry = %v", entry)
	}
	pushed := func() bool { return a.remoteToolsPushed(thread.ID, token) }
	waitForCondition(t, "the push to be recorded", pushed)
	if !remoteToolsListed(t, url) {
		t.Fatal("pushed server lists no remote tools")
	}
	remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)

	// Losing the destination opt-in empties the list at once and refuses
	// new runs, but keeps the pushed server, as a server the session started
	// with is kept: a job already running stays inspectable and cancellable.
	setAgentAccess(t, a, peer, false)
	if remoteToolsListed(t, url) {
		t.Fatal("tools still listed after the opt-in ended")
	}
	live, _ := a.sessionManager().get(thread.ID)
	a.reconcileRemoteToolsOnWake(thread.ID, live)
	if got := claudeControlRequests(t, capture, "mcp_set_servers"); len(got) != 1 {
		t.Fatalf("the opt-out pushed %d server sets, want the server kept", len(got)-1)
	}
	if !pushed() {
		t.Fatal("the opt-out forgot the push")
	}
	remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)
	run := map[string]any{"computer_id": peer, "project_id": uuid.NewString(), "request_id": uuid.NewString(), "argv": []string{"true"}}
	if refusal := string(remoteMCPCall(t, url, "remote_run", run, true)); !strings.Contains(refusal, "remote_access_disabled") {
		t.Fatalf("a new run after the opt-out: %s", refusal)
	}

	// Enabling again refreshes the kept server in place.
	setAgentAccess(t, a, peer, true)
	a.reconcileRemoteToolsOnWake(thread.ID, live)
	waitClaudeControl(t, capture, "mcp_reconnect", 1)
	if got := claudeControlRequests(t, capture, "mcp_set_servers"); len(got) != 1 {
		t.Fatalf("re-enabling pushed again: %d pushes", len(got))
	}
	if !remoteToolsListed(t, url) {
		t.Fatal("the kept server lists no tools after re-enabling")
	}

	// The thread's own switch removes it and revokes its URL, without
	// mcp_toggle, which would write the name into the checkout's settings.
	if err := a.setRemoteThreadMCPEnabled(thread, false); err != nil {
		t.Fatal(err)
	}
	removal := waitClaudeControl(t, capture, "mcp_set_servers", 2)
	if servers, _ := removal["servers"].(map[string]any); servers == nil || len(servers) != 0 {
		t.Fatalf("removal pushed %v, want an empty set", removal["servers"])
	}
	if got := claudeControlRequests(t, capture, "mcp_toggle"); len(got) != 0 {
		t.Fatalf("a pushed server was toggled: %v", got)
	}
	if status, _ := remoteMCPRequest(t, url, "tools/list", nil); status != http.StatusNotFound {
		t.Fatalf("pushed URL after the thread switch: status %d", status)
	}
	waitForCondition(t, "the removal to be recorded", func() bool { return !pushed() })

	// Turning it on again adds it back, and it answers again.
	if err := a.setRemoteThreadMCPEnabled(thread, true); err != nil {
		t.Fatal(err)
	}
	again := waitClaudeControl(t, capture, "mcp_set_servers", 3)
	servers, _ = again["servers"].(map[string]any)
	entry, _ = servers[remoteMCPName].(map[string]any)
	url, _ = entry["url"].(string)
	if url == "" || !remoteToolsListed(t, url) {
		t.Fatalf("second push: %v", again)
	}
	remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)
	waitForCondition(t, "the second push to be recorded", pushed)

	// The session's end forgets a push.
	a.revokeSessionMCP(thread.ID, token)
	if pushed() {
		t.Fatal("session end left the push recorded")
	}
}

// writeLoggingCodexBinary is writeSharedPoolCodexBinary that appends every
// line it reads to logPath and answers a thread/resume as a thread/start.
func writeLoggingCodexBinary(t *testing.T, logPath string) string {
	t.Helper()
	script := strings.Replace(mockScript(t, writeSharedPoolCodexBinary(t)), "while IFS= read -r line; do\n", "while IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> "+stringsx.ShellQuote(logPath)+"\n", 1)
	script = strings.Replace(script, "  if /bin/echo \"$line\" | /usr/bin/grep -q '\"method\":\"initialize\"'; then", `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/resume"'; then
    tid=$(/bin/echo "$line" | /usr/bin/grep -o '"threadId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    printf '{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"%s"}}}\n' "$id" "$tid"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then`, 1)
	if !strings.Contains(script, "thread/resume") {
		t.Fatal("the pool script changed shape; the resume answer was not added")
	}
	path := filepath.Join(t.TempDir(), "codex-logging.sh")
	mockexec.Write(t, path, script)
	return path
}

// lastThreadStartMCPURL is the URL of server in the last thread/start or
// thread/resume the fake Codex logged, "" when it did not carry it.
func lastThreadStartMCPURL(t *testing.T, logPath, server string) string {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `"method":"thread/start"`) || strings.Contains(line, `"method":"thread/resume"`) {
			last = line
		}
	}
	var frame struct {
		Params struct {
			Config struct {
				MCPServers map[string]struct {
					URL string `json:"url"`
				} `json:"mcp_servers"`
			} `json:"config"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(last), &frame); err != nil {
		t.Fatalf("thread/start frame: %v", err)
	}
	return frame.Params.Config.MCPServers[server].URL
}

// waitSessionReplaced waits for the thread's live session to carry a token
// other than old and returns it.
func waitSessionReplaced(t *testing.T, a *App, threadID, old string) string {
	t.Helper()
	var token string
	waitForCondition(t, "the session's restart", func() bool {
		sess, ok := a.sessionManager().get(threadID)
		token = sess.Token
		return ok && token != old
	})
	return token
}

// Codex and agy fix a thread's MCP servers when it starts, so a live
// session the thread may now give the tools to is restarted once it is
// quiet, and the new session lists and answers them. Losing eligibility
// needs no restart, and neither does regaining it, since the session still
// holds the server.
func TestRemoteToolsReachALiveCodexOrAgySessionAtItsNextQuietRestart(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	for _, name := range []provider.ProviderKind{provider.Codex, provider.Agy} {
		t.Run(string(name), func(t *testing.T) {
			t.Parallel()
			a, _ := setupE2EApp(t)
			attachFileAccountStoresForTest(t, a)
			ctx, cancel := context.WithCancel(context.Background())
			a.appCtx = ctx
			t.Cleanup(func() { cancel(); a.remoteMCP.wg.Wait(); _ = a.remoteMCPServer().Close() })
			a.sessionManager().runtime.SetConfigReconnectOverrides(time.Millisecond, time.Millisecond)
			peer := remoteToolsPeer(t, a, t.TempDir())
			logPath := filepath.Join(t.TempDir(), "wire.log")
			binary, key, model := writeLoggingCodexBinary(t, logPath), "codexBinaryPath", "gpt-5"
			lastURL := lastThreadStartMCPURL
			if name == provider.Agy {
				binary, key, model = writeSharedPoolAgyBinary(t, logPath), "agyBinaryPath", "gemini-3.1-pro-high"
				lastURL = lastSessionNewMCPURL
			}
			if _, err := a.settings.Update(map[string]any{key: binary}); err != nil {
				t.Fatal(err)
			}
			thread, err := createTestThread(t, a, string(name), t.TempDir(), model, "chat")
			if err != nil {
				t.Fatal(err)
			}
			if err := a.startSessionTakingLock(context.Background(), thread.ID); err != nil {
				t.Fatal(err)
			}
			sess, _ := a.sessionManager().get(thread.ID)
			if lastURL(t, logPath, remoteMCPName) != "" {
				t.Fatal("a session started with no enabled computer got the remote tools")
			}
			if !a.remoteToolsMatchSession(thread.ID, sess) {
				t.Fatal("an ineligible session without the tools asked for a restart")
			}
			a.startRemoteMCPRefresh()

			setAgentAccess(t, a, peer, true)
			if a.remoteToolsMatchSession(thread.ID, sess) {
				t.Fatal("an eligible session without the tools did not ask for a restart")
			}
			a.signalRemotePeers()
			token := waitSessionReplaced(t, a, thread.ID, sess.Token)
			url := lastURL(t, logPath, remoteMCPName)
			if url == "" || !a.remoteMCPServer().HoldsSession(thread.ID, token) {
				t.Fatal("the quiet restart did not register the remote tools")
			}
			if !remoteToolsListed(t, url) {
				t.Fatal("the restarted session lists no remote tools")
			}
			remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)

			// Losing the opt-in empties the list at once. A job already
			// started stays inspectable (a new run is refused per computer),
			// and the thread's own switch refuses every call.
			setAgentAccess(t, a, peer, false)
			if remoteToolsListed(t, url) {
				t.Fatal("tools still listed after the opt-in ended")
			}
			remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)
			a.remoteMCPServer().SetThreadEnabled(thread.ID, false)
			remoteMCPCall(t, url, "remote_jobs", map[string]any{}, true)
			a.remoteMCPServer().SetThreadEnabled(thread.ID, true)
			live, _ := a.sessionManager().get(thread.ID)
			if !a.remoteToolsMatchSession(thread.ID, live) {
				t.Fatal("losing eligibility asked for a restart")
			}
			setAgentAccess(t, a, peer, true)
			remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)
			if live, _ := a.sessionManager().get(thread.ID); live.Token != token {
				t.Fatal("regaining eligibility restarted a session that holds the tools")
			}
		})
	}
}

// A workflow phase without the remote-commands grant is never given the
// tools, and a stale or read-only session's call is refused.
func TestRemoteToolsRefuseUngrantedPhasesStaleAndReadOnlySessions(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	a := identityApp(t)
	peer := remoteToolsPeer(t, a, t.TempDir())
	setAgentAccess(t, a, peer, true)
	t.Cleanup(func() { _ = a.remoteMCPServer().Close() })

	thread, token := remoteMCPThread(t, a, string(provider.Agy))
	url := remoteMCPEndpoint(t, a, thread, token)
	remoteMCPCall(t, url, "remote_jobs", map[string]any{}, false)

	// Read-only refuses the call, however the provider lists the tools.
	a.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Agy), LaunchOptions: provider.SessionOptions{RuntimeMode: provider.RuntimeReadOnly}})
	if text := string(remoteMCPCall(t, url, "remote_jobs", map[string]any{}, true)); !strings.Contains(text, "remote_tools_read_only") {
		t.Fatalf("read-only call: %s", text)
	}
	// A replaced session's URL is refused.
	a.sessionManager().put(thread.ID, session{Token: uuid.NewString(), Provider: string(provider.Agy)})
	if text := string(remoteMCPCall(t, url, "remote_jobs", map[string]any{}, true)); !strings.Contains(text, "remote_session_inactive") {
		t.Fatalf("stale call: %s", text)
	}

	phase := remoteToolsPhaseThread(t, a, false)
	if refusal, err := a.remoteToolsEligibility(phase); err != nil || refusal != errRemotePermission {
		t.Fatalf("ungranted phase: refusal %v, err %v", refusal, err)
	}
	if config, err := a.remoteMCPConfigForThread(phase, uuid.NewString()); err != nil || len(config) != 0 {
		t.Fatalf("ungranted phase registered %v (%v)", config, err)
	}
	granted := remoteToolsPhaseThread(t, a, true)
	if refusal, err := a.remoteToolsEligibility(granted); err != nil || refusal != nil {
		t.Fatalf("granted phase: refusal %v, err %v", refusal, err)
	}
}

// remoteToolsPhaseThread is a thread running a workflow phase that does or
// does not grant remote-commands.
func remoteToolsPhaseThread(t *testing.T, a *App, granted bool) store.Thread {
	t.Helper()
	thread, _ := remoteMCPThread(t, a, string(provider.Claude))
	thread.Mode = threadmode.ModeWorkflow
	if err := a.store.UpdateThread(thread); err != nil {
		t.Fatal(err)
	}
	phase := def.Phase{ID: "build", Driver: def.DriverAgent}
	if granted {
		phase.Grants = []string{string(def.GrantRemoteCommands)}
	}
	snapshot, err := json.Marshal(engine.Snapshot{Workflow: def.Workflow{ID: "remote-wf", Phases: []def.Phase{phase}}})
	if err != nil {
		t.Fatal(err)
	}
	item := store.WorkItem{ID: uuid.NewString(), ProjectID: thread.ProjectID, Goal: "build", WorkflowID: "remote-wf", WorkflowScope: "project", Snapshot: snapshot, State: string(engine.StateRunning), Source: "manual", CreatedAt: time.Now().UnixMilli()}
	if err := a.store.CreateWorkItem(item); err != nil {
		t.Fatal(err)
	}
	if err := a.store.CreateWorkItemPhase(store.WorkItemPhase{ItemID: item.ID, PhaseID: "build", Attempt: 1, ThreadID: thread.ID, Status: "running", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	updated, err := a.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

// A reconcile that read a session the thread has since replaced never
// registers or pushes for it: the replacement keeps its grant and URL.
// Both orders are covered: the replacement already running, and the
// replacement registered while the old session is still the one recorded.
func TestRemoteToolsStaleReconcileLeavesTheReplacementsGrant(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	a, _, _ := newMCPTestApp(t)
	peer := remoteToolsPeer(t, a, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	a.appCtx = ctx
	t.Cleanup(func() { cancel(); _ = a.remoteMCPServer().Close() })
	thread, oldToken := remoteMCPThread(t, a, string(provider.Claude))
	setAgentAccess(t, a, peer, true)
	capture := t.TempDir()
	ps, err := claude.NewSession(ctx, thread.ID, claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeClaudeControlCaptureBinary(t, capture), WorkDir: thread.WorkspacePath}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	old := session{Token: oldToken, Provider: string(provider.Claude), Claude: ps}

	// The replacement started (and registered) while the old session is
	// still the one recorded for the thread.
	a.sessionManager().put(thread.ID, old)
	newToken := uuid.NewString()
	config, err := a.remoteMCPConfigForThread(thread, newToken)
	if err != nil || config[remoteMCPName] == nil {
		t.Fatalf("replacement registration: %v %v", config, err)
	}
	url := config[remoteMCPName].(map[string]any)["url"].(string)
	a.reconcileRemoteToolsOnWake(thread.ID, old)
	if !a.remoteMCPServer().HoldsSession(thread.ID, newToken) || !remoteToolsListed(t, url) {
		t.Fatal("a stale reconcile took the replacement's grant")
	}

	// The replacement is now the thread's session, and the old one was
	// pushed: the old reconcile neither registers nor revokes.
	a.sessionManager().put(thread.ID, session{Token: newToken, Provider: string(provider.Claude)})
	a.setRemoteToolsPushed(thread.ID, oldToken, true)
	a.reconcileRemoteToolsOnWake(thread.ID, old)
	if err := a.setRemoteThreadMCPEnabled(thread, false); err != nil {
		t.Fatal(err)
	}
	a.reconcileRemoteToolsOnWake(thread.ID, old)
	if err := a.setRemoteThreadMCPEnabled(thread, true); err != nil {
		t.Fatal(err)
	}
	if !a.remoteMCPServer().HoldsSession(thread.ID, newToken) || !remoteToolsListed(t, url) {
		t.Fatal("a stale reconcile revoked the replacement's grant")
	}
	if got := claudeControlRequests(t, capture, "mcp_set_servers"); len(got) != 0 {
		t.Fatalf("the replaced session was pushed %d server sets", len(got))
	}
}

// A thread toggle while a live push is still in flight sees the server as
// pushed: it never sends mcp_toggle, which would write the name into the
// checkout's settings, and leaves the removal to the refresh worker.
func TestRemoteToolsToggleDuringALivePushSendsNoToggle(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	a, _, _ := newMCPTestApp(t)
	peer := remoteToolsPeer(t, a, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	a.appCtx = ctx
	t.Cleanup(func() { cancel(); a.remoteMCP.wg.Wait(); _ = a.remoteMCPServer().Close() })
	thread, token := remoteMCPThread(t, a, string(provider.Claude))
	capture := t.TempDir()
	gate := filepath.Join(t.TempDir(), "answer")
	ps, err := claude.NewSession(ctx, thread.ID, claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeGatedClaudeControlCaptureBinary(t, capture, gate), WorkDir: thread.WorkspacePath}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	a.sessionManager().put(thread.ID, session{Token: token, Provider: string(provider.Claude), Claude: ps})
	a.startRemoteMCPRefresh()

	setAgentAccess(t, a, peer, true)
	a.signalRemotePeers()
	waitClaudeControl(t, capture, "mcp_set_servers", 1)
	if err := a.setRemoteThreadMCPEnabled(thread, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The worker removes the server it pushed once the push lands.
	waitClaudeControl(t, capture, "mcp_set_servers", 2)
	if got := claudeControlRequests(t, capture, "mcp_toggle"); len(got) != 0 {
		t.Fatalf("a toggle during the push sent mcp_toggle: %v", got)
	}
}
