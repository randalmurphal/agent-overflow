package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"

	"github.com/google/uuid"
)

// agyMCPFixture is an app whose agy threads share one fake process per
// access kind, as production's do, with the browser tools on.
type agyMCPFixture struct{ readOnlyAgyFixture }

func newAgyMCPFixture(t *testing.T) agyMCPFixture {
	t.Helper()
	f := agyMCPFixture{newReadOnlyAgyFixture(t, "")}
	a := f.app
	manager := appbrowser.NewManager(t.TempDir(), appbrowser.Config{Enabled: true}, appbrowser.ManagerOptions{FakeEngine: true})
	a.browser.manager, a.browser.mcp = manager, appbrowser.NewMCPServer(manager, true)
	a.browser.liveEnabled.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	a.appCtx = ctx
	a.sessionManager().runtime.SetConfigReconnectOverrides(time.Millisecond, time.Millisecond)
	a.triageRouter().SetFlushDispatcher(a.enqueueFlushDispatch)
	t.Cleanup(func() {
		cancel()
		a.remoteMCP.wg.Wait()
		a.configReconnectLoops.Wait()
		_ = a.browser.mcp.Close()
		_ = manager.Close()
		_ = a.threadMCPServer().Close()
		_ = a.remoteMCPServer().Close()
		_ = a.workflowMCPServer().Close()
		_ = a.readonlyMCPServer().Close()
	})
	return f
}

// agyOpen is one session AO opened on the fake agy, as agy was told.
type agyOpen struct {
	pid, method string
	raw         string
	Params      struct {
		CWD        string                `json:"cwd"`
		MCPServers []acp.MCPServerConfig `json:"mcpServers"`
		Meta       struct {
			Antigravity struct {
				SystemPrompt struct {
					Append string `json:"append"`
				} `json:"systemPrompt"`
			} `json:"antigravity"`
		} `json:"_meta"`
	} `json:"params"`
}

// server is the server AO calls name, as the session was given it.
func (o agyOpen) server(t *testing.T, name string) acp.MCPServerConfig {
	t.Helper()
	server, ok := o.find(name)
	if !ok {
		t.Fatalf("the session was not given %s: %s", name, o.names())
	}
	return server
}

func (o agyOpen) find(name string) (acp.MCPServerConfig, bool) {
	for _, server := range o.Params.MCPServers {
		if parsed, ok := agy.ParseMCPServerName(server.Name); ok && parsed.Server == name {
			return server, true
		}
	}
	return acp.MCPServerConfig{}, false
}

func (o agyOpen) names() []string {
	names := make([]string, 0, len(o.Params.MCPServers))
	for _, server := range o.Params.MCPServers {
		names = append(names, server.Name)
	}
	return names
}

// opens is every thread session opened so far, without the hook folders'.
func (f agyMCPFixture) opens(t *testing.T) []agyOpen {
	t.Helper()
	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		t.Fatal(err)
	}
	var opens []agyOpen
	for line := range strings.SplitSeq(string(raw), "\n") {
		pid, frame, _ := strings.Cut(line, " ")
		for _, method := range []string{"session/new", "session/resume"} {
			if !strings.Contains(frame, `"method":"`+method+`"`) {
				continue
			}
			open := agyOpen{pid: pid, method: method, raw: frame}
			if err := json.Unmarshal([]byte(frame), &open); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(open.Params.CWD, f.gatesRoot()) {
				opens = append(opens, open)
			}
		}
	}
	return opens
}

// start starts threadID's session and returns how it was opened and the
// conversation agy has it under.
func (f agyMCPFixture) start(t *testing.T, threadID string) (agyOpen, string) {
	t.Helper()
	if err := f.app.startSessionTakingLock(context.Background(), threadID); err != nil {
		t.Fatalf("start %s: %v", threadID, err)
	}
	return f.lastOpen(t), f.conversation(t, threadID)
}

func (f agyMCPFixture) lastOpen(t *testing.T) agyOpen {
	t.Helper()
	opens := f.opens(t)
	return opens[len(opens)-1]
}

func (f agyMCPFixture) conversation(t *testing.T, threadID string) string {
	t.Helper()
	sess, ok := f.app.sessionManager().get(threadID)
	if !ok || sess.ACP == nil {
		t.Fatalf("no live agy session on %s", threadID)
	}
	return sess.ACP.SessionID()
}

func (f agyMCPFixture) set(t *testing.T, patch map[string]any) {
	t.Helper()
	if _, err := f.app.UpdateSettings(context.Background(), patch); err != nil {
		t.Fatal(err)
	}
}

// agyRPC sends one request to a server as agy does, with the headers it was
// given.
func agyRPC(t *testing.T, server acp.MCPServerConfig, method string, params any) (int, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, header := range server.Headers {
		req.Header.Set(header.Name, header.Value)
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeChecked(t, "response body", resp.Body)
	var answer bytes.Buffer
	if _, err := answer.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, answer.String()
}

// agyLineage is the metadata agy puts on a call: the calling conversation,
// and for a subagent its parent and root.
func agyLineage(conversation, parent, root string) map[string]any {
	meta := map[string]any{"progressToken": "p:1"}
	for key, value := range map[string]string{"conversation_id": conversation, "parent_conversation_id": parent, "root_conversation_id": root} {
		if value != "" {
			meta["antigravity.google/"+key] = value
		}
	}
	return meta
}

// agyCall makes a tool call as conversation's main agent.
func agyCall(t *testing.T, server acp.MCPServerConfig, conversation, tool string, args map[string]any) string {
	t.Helper()
	return agyCallAs(t, server, agyLineage(conversation, "", conversation), tool, args)
}

func agyCallAs(t *testing.T, server acp.MCPServerConfig, meta map[string]any, tool string, args map[string]any) string {
	t.Helper()
	params := map[string]any{"name": tool, "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	status, answer := agyRPC(t, server, "tools/call", params)
	if status != http.StatusOK {
		t.Fatalf("%s: status %d", tool, status)
	}
	return answer
}

const agyCallRefused = "mcp_session_inactive"

// needleThread is a read-only agy thread whose workspace holds one file
// with "needle" and mark in it, so a grep names whose call it was.
func (f agyMCPFixture) needleThread(t *testing.T, mark string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("needle "+mark+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f.threadAt(t, provider.RuntimeReadOnly, dir)
}

func grepAs(t *testing.T, server acp.MCPServerConfig, meta map[string]any) string {
	t.Helper()
	return agyCallAs(t, server, meta, "grep", map[string]any{"pattern": "needle"})
}

// Sessions of one process that get one tool list are given one server: the
// same name, URL and bearer, so agy neither reconnects it nor renames its
// tools. A session with another list gets its own name, and what each name
// lists does not depend on which session came first.
func TestAgySessionsOfOneProcessShareEachServersSpec(t *testing.T) {
	t.Parallel()
	listings := map[bool]map[string]string{}
	for _, leafFirst := range []bool{false, true} {
		f := newAgyMCPFixture(t)
		f.set(t, map[string]any{"subThreadLevels": 1})
		chain := subThreadChain(t, f.app, string(provider.Agy), "gemini-3.1-pro-high", 1)
		order := []string{chain[0].ID, chain[1].ID, f.thread(t, provider.RuntimeFullAccess)}
		if leafFirst {
			slices.Reverse(order)
			order[0], order[1] = order[1], order[0]
		}
		opens := map[string]agyOpen{}
		for _, threadID := range order {
			opens[threadID], _ = f.start(t, threadID)
		}
		lead, leaf := opens[chain[0].ID], opens[chain[1].ID]
		specs, listed := map[string]acp.MCPServerConfig{}, map[string]string{}
		for _, open := range opens {
			if open.pid != lead.pid {
				t.Fatal("the sessions run on different processes")
			}
			for _, server := range open.Params.MCPServers {
				if earlier, ok := specs[server.Name]; ok && !reflect.DeepEqual(earlier, server) {
					t.Errorf("%s has two specs on one process", server.Name)
				}
				specs[server.Name] = server
				_, listed[server.Name] = agyRPC(t, server, "tools/list", nil)
			}
		}
		if want := []string{"ao-browser-tools", "ao-thread-tools", "ao-workflow-tools"}; !slices.Equal(lead.names(), want) {
			t.Errorf("the standard session has %v, want %v", lead.names(), want)
		}
		if want := []string{"ao-browser-tools", "ao-thread-tools-l", "ao-workflow-tools"}; !slices.Equal(leaf.names(), want) {
			t.Errorf("the session at the spawn limit has %v, want %v", leaf.names(), want)
		}
		if strings.Contains(listed["ao-thread-tools-l"], `"thread_spawn"`) || !strings.Contains(listed["ao-thread-tools"], `"thread_spawn"`) {
			t.Error("thread_spawn is not listed exactly where the session may spawn")
		}
		listings[leafFirst] = listed
	}
	if !reflect.DeepEqual(listings[false], listings[true]) {
		t.Error("what a name lists depends on the order the sessions opened in")
	}
}

// agy is given no instructions on the MCP handshake. The session's prompt
// states each guide once and names the servers as agy has them.
func TestAgyGuidesComeOnceInThePromptWithTheServersWireNames(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	f.set(t, map[string]any{"assistantsEnabled": true})
	first, _ := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	f.app.drainAgyConnections()
	open, _ := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	if first.pid == open.pid {
		t.Fatal("the drained process took another session")
	}
	prompt := open.Params.Meta.Antigravity.SystemPrompt.Append
	for _, server := range open.Params.MCPServers {
		if !strings.Contains(prompt, "`"+server.Name+"`") {
			t.Errorf("the prompt does not name %s", server.Name)
		}
		if status, answer := agyRPC(t, server, "initialize", nil); status != http.StatusOK || strings.Contains(answer, "instructions") {
			t.Errorf("%s: initialize = %d %s", server.Name, status, answer)
		}
		if _, answer := agyRPC(t, server, "tools/list", nil); !strings.Contains(answer, `"_meta":{"antigravity/alwaysLoad":true}`) {
			t.Errorf("%s: a listed tool is not always loaded", server.Name)
		}
	}
	if want := []string{"ao-browser-tools-2", "ao-thread-tools-a-2", "ao-workflow-tools-2"}; !slices.Equal(open.names(), want) {
		t.Errorf("servers %v, want %v", open.names(), want)
	}
	for _, own := range []string{"`ao-browser-tools`", "`ao-thread-tools`", "`ao-workflow-tools`"} {
		if strings.Contains(prompt, own) {
			t.Errorf("the prompt names %s, which agy does not have", own)
		}
	}
	for what, guide := range map[string]string{
		"app": agentGuideRendering, "browser": appbrowser.Instructions(),
		"thread":   f.app.threadToolsServer().Instructions(f.app.threadToolsShape("", subThreadPlace{}))[:120],
		"workflow": "These tools start, watch and steer Agent Overflow workflow runs",
	} {
		if n := strings.Count(prompt, guide); n != 1 {
			t.Errorf("the prompt states the %s guide %d times", what, n)
		}
	}
}

// Processes that run at once never share a server name. A name is free
// again only when its process exits, not when a session leaves it.
func TestAgyProcessesRunningAtOnceNameTheirServersApart(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	threadName := func(open agyOpen) string { return open.server(t, threadMCPName).Name }
	firstThread := f.thread(t, provider.RuntimeFullAccess)
	first, _ := f.start(t, firstThread)
	readOnly, _ := f.start(t, f.needleThread(t, "a"))
	f.app.sessionManager().runtime.Connections().DrainConn(f.conn(t, firstThread))
	second, _ := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	if got := []string{threadName(first), threadName(readOnly), threadName(second)}; !slices.Equal(got, []string{"ao-thread-tools", "ao-thread-tools-ro", "ao-thread-tools-2"}) {
		t.Fatalf("names %v", got)
	}
	if name := readOnly.server(t, readonlyMCPName).Name; name != "ao-readonly-tools" {
		t.Errorf("the read-only tools are called %s", name)
	}

	// The second process stays warm without a session and keeps its names.
	conn := f.conn(t, f.threadOf(t, second))
	if err := f.app.StopSession(f.threadOf(t, second)); err != nil {
		t.Fatal(err)
	}
	f.app.agyProcesses.mu.Lock()
	held := f.app.agyProcesses.mcpNames["ao-thread-tools-2"]
	f.app.agyProcesses.mu.Unlock()
	if !held {
		t.Fatal("a session that left its process freed the process's names")
	}
	f.app.sessionManager().runtime.Connections().DrainConn(conn)

	// The first process exits with its last session, and its name is free.
	server := first.server(t, threadMCPName)
	if err := f.app.StopSession(firstThread); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the exited processes' names to be free", func() bool {
		f.app.agyProcesses.mu.Lock()
		defer f.app.agyProcesses.mu.Unlock()
		return !f.app.agyProcesses.mcpNames["ao-thread-tools"] && !f.app.agyProcesses.mcpNames["ao-thread-tools-2"]
	})
	if status, _ := agyRPC(t, server, "tools/list", nil); status != http.StatusNotFound {
		t.Errorf("an exited process's endpoint answered %d", status)
	}
	third, _ := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	if threadName(third) != "ao-thread-tools" || reflect.DeepEqual(third.server(t, threadMCPName), server) {
		t.Errorf("the next process has %s, want the freed name with a new endpoint", threadName(third))
	}
}

func (f agyMCPFixture) conn(t *testing.T, threadID string) *acp.Conn {
	t.Helper()
	sess, ok := f.app.sessionManager().get(threadID)
	if !ok {
		t.Fatalf("no live session on %s", threadID)
	}
	return sess.Conn.(*acp.Conn)
}

// threadOf is the live thread whose workspace open was opened in.
func (f agyMCPFixture) threadOf(t *testing.T, open agyOpen) string {
	t.Helper()
	for threadID := range f.app.sessionManager().snapshot() {
		if thread, err := f.app.store.GetThread(threadID); err == nil && thread.WorkspacePath == open.Params.CWD {
			return threadID
		}
	}
	t.Fatal("no live thread has the session")
	return ""
}

// A call over the shared endpoint runs as the session whose conversation
// agy names, and every call that names none, or one it does not belong to,
// is refused.
func TestAgyCallsRunOnlyAsTheSessionThatMadeThem(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	threadA, threadB := f.needleThread(t, "from-a"), f.needleThread(t, "from-b")
	open, a := f.start(t, threadA)
	other, b := f.start(t, threadB)
	server := open.server(t, readonlyMCPName)
	if !reflect.DeepEqual(server, other.server(t, readonlyMCPName)) {
		t.Fatal("the sessions do not share the endpoint")
	}
	ordinary, c := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	for name, tc := range map[string]struct {
		meta map[string]any
		want string
	}{
		"a":                          {agyLineage(a, "", a), "from-a"},
		"b":                          {agyLineage(b, "", b), "from-b"},
		"a's subagent":               {agyLineage("child", a, a), "from-a"},
		"no metadata":                {nil, ""},
		"no conversation":            {agyLineage("", "", ""), ""},
		"unknown":                    {agyLineage("unknown", "", "unknown"), ""},
		"unknown parent":             {agyLineage("child", "unknown", "unknown"), ""},
		"a subagent's subagent":      {agyLineage("grandchild", "child", a), ""},
		"parent and root disagree":   {agyLineage("child", a, b), ""},
		"b claiming to be a's child": {agyLineage(b, a, a), ""},
		"another process's session":  {agyLineage(c, "", c), ""},
	} {
		answer := grepAs(t, server, tc.meta)
		if tc.want == "" && (!strings.Contains(answer, agyCallRefused) || strings.Contains(answer, "from-")) ||
			tc.want != "" && !strings.Contains(answer, tc.want) {
			t.Errorf("%s: %s, want %q", name, answer, tc.want)
		}
	}
	// A session on another process is unknown to this one's endpoint, and
	// so is this one's to that process.
	if answer := agyCall(t, ordinary.server(t, threadMCPName), a, "thread_options", map[string]any{"what": "groups"}); !strings.Contains(answer, agyCallRefused) {
		t.Errorf("a call crossed processes: %s", answer)
	}

	// The next session of the thread resumes the conversation: the calls
	// are its own, and end with it.
	_, resumed := f.start(t, threadA)
	if resumed != a {
		t.Fatalf("the restart runs conversation %s, want %s", resumed, a)
	}
	if answer := grepAs(t, server, agyLineage(a, "", a)); !strings.Contains(answer, "from-a") {
		t.Errorf("after the restart: %s", answer)
	}
	if err := f.app.StopSession(threadA); err != nil {
		t.Fatal(err)
	}
	for name, meta := range map[string]map[string]any{"session": agyLineage(a, "", a), "subagent": agyLineage("child", a, a)} {
		if answer := grepAs(t, server, meta); !strings.Contains(answer, agyCallRefused) {
			t.Errorf("a stopped %s was answered: %s", name, answer)
		}
	}
	if answer := grepAs(t, server, agyLineage(b, "", b)); !strings.Contains(answer, "from-b") {
		t.Errorf("stopping one session took the other's tools: %s", answer)
	}
}

// Workflow phases with different grants share a process, each under the name
// of its own tool list, and a phase's calls run on its own grants whichever
// of the process's lists they are sent to.
func TestAgyPhasesKeepTheirGrantsOnASharedProcess(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	runner := newWorkflowAppRunner(f.app, t.TempDir(), workflowResumeProfiles{})
	f.app.workflowApplication().SetRunnerForTesting(runner)
	phase := func(grants ...string) (agyOpen, string, []string) {
		thread, _ := workflowPhaseThreadInMode(t, f.app, def.AccessWrite, provider.RuntimeFullAccess, grants...)
		f.app.sessionManager().take(thread.ID)
		thread.Provider, thread.Model = string(provider.Agy), "gemini-3.1-pro-high"
		mustDo(t, f.app.store.UpdateThread(thread))
		// A phase the person took over starts without the runner.
		item, err := f.app.store.GetWorkItemByPhaseThread(thread.ID)
		mustDo(t, err)
		mustDo(t, f.app.store.UpdateWorkItemState(item.ID, string(engine.StateNeedsHuman), string(engine.ReasonTakenOver), 0))
		mustDo(t, runner.RegisterTakeover(context.Background(), item.ID, thread.ID))
		open, conversation := f.start(t, thread.ID)
		status, answer := agyRPC(t, open.server(t, workflowMCPName), "tools/list", nil)
		if status != http.StatusOK {
			t.Fatalf("tools/list: status %d", status)
		}
		var listed struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		mustDo(t, json.Unmarshal([]byte(answer), &listed))
		var names []string
		for _, tool := range listed.Result.Tools {
			names = append(names, tool.Name)
		}
		return open, conversation, names
	}
	full, person := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	resolving, resolver, resolverTools := phase(string(def.GrantResolve))
	bare, plain, plainTools := phase()
	if full.pid != resolving.pid || full.pid != bare.pid {
		t.Fatal("the sessions run on different processes")
	}
	if slices.Contains(plainTools, "run_resolve") || !slices.Contains(resolverTools, "run_resolve") {
		t.Fatalf("listed %v without the grant and %v with it", plainTools, resolverTools)
	}
	servers := map[string]acp.MCPServerConfig{"full": full.server(t, workflowMCPName), "resolving": resolving.server(t, workflowMCPName), "bare": bare.server(t, workflowMCPName)}
	if servers["full"].Name != workflowMCPName || servers["resolving"].Name == servers["bare"].Name || servers["bare"].Name == workflowMCPName {
		t.Fatalf("server names %q, %q and %q", servers["full"].Name, servers["resolving"].Name, servers["bare"].Name)
	}
	if _, ok := bare.find(threadMCPName); ok {
		t.Error("a phase got the thread tools")
	}
	resolve := func(server, conversation string) string {
		return agyCall(t, servers[server], conversation, "run_resolve", map[string]any{"run_id": "none", "decision": "approve"})
	}
	for server, conversation := range map[string]string{"full": person, "resolving": resolver} {
		if answer := resolve(server, conversation); strings.Contains(answer, agyCallRefused) || strings.Contains(answer, "grant") {
			t.Errorf("%s: a session with the tool was refused it: %s", server, answer)
		}
	}
	if answer := resolve("bare", plain); !strings.Contains(answer, `grant`) {
		t.Errorf("a phase without the grant resolved a run: %s", answer)
	}
	for _, server := range []string{"full", "resolving"} {
		if answer := resolve(server, plain); !strings.Contains(answer, agyCallRefused) {
			t.Errorf("a phase used the %s list, which it was not given: %s", server, answer)
		}
	}
}

// A call needs a session that is running now: one made before the session
// is published, or after it left the registry, is refused even while its
// grant stands. The browser tools do no check of their own.
func TestAgyCallsNeedARunningSession(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	threadID := f.thread(t, provider.RuntimeFullAccess)
	listPages := func(server acp.MCPServerConfig, conversation string) string {
		return agyCall(t, server, conversation, "browser_page", map[string]any{"action": "list"})
	}
	var early string
	f.app.providerSessionSpawnedForTest = func(_ string, sess session) {
		early = listPages(f.lastOpen(t).server(t, appbrowser.ServerName), sess.ACP.SessionID())
	}
	open, conversation := f.start(t, threadID)
	f.app.providerSessionSpawnedForTest = nil
	if !strings.Contains(early, agyCallRefused) {
		t.Errorf("a call before the session was published was answered: %s", early)
	}
	server := open.server(t, appbrowser.ServerName)
	if answer := listPages(server, conversation); strings.Contains(answer, `"isError":true`) {
		t.Fatalf("browser_page: %s", answer)
	}
	sess, _ := f.app.sessionManager().take(threadID)
	if answer := listPages(server, conversation); !strings.Contains(answer, agyCallRefused) {
		t.Errorf("a call after the session left the registry was answered: %s", answer)
	}
	if err := f.app.closeProviderSession(threadID, sess); err != nil {
		t.Fatal(err)
	}
}

// A session whose conversation cannot be made its own is closed on agy, and
// keeps no grant.
func TestAgySessionThatCannotBeBoundDoesNotStart(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	holder := f.thread(t, provider.RuntimeFullAccess)
	f.start(t, holder)
	threadID := f.thread(t, provider.RuntimeFullAccess)
	const conversation = "11111111-2222-3333-4444-555555555555"
	thread, err := f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	thread.SessionRef = conversation
	if err := f.app.store.UpdateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := f.app.bindAgyMCP(f.conn(t, holder), conversation, "elsewhere", "elsewhere"); err != nil {
		t.Fatal(err)
	}
	if err := f.app.startSessionTakingLock(context.Background(), threadID); err == nil {
		t.Fatal("a session started on a conversation another holds")
	}
	if f.app.threadMCPServer().HasThread(threadID) || f.app.browser.mcp.HasThread(threadID) || f.app.workflowMCPServer().HasThread(threadID) {
		t.Error("the failed start left a grant")
	}
	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"method":"session/close","params":{"sessionId":"`+conversation+`"}`) {
		t.Error("the session stayed open on agy")
	}
}

// A session agy did not confirm closed is resumed on another process, where
// no call of its earlier run can arrive.
func TestAgyResumesOnAnotherProcessWhenTheCloseWasNotConfirmed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refusal string
		// confirmed is a refusal that says agy has no such session, which
		// ends it as a close does.
		confirmed bool
	}{
		"busy":       {refusal: `{"code":-32000,"message":"busy"}`},
		"unreadable": {refusal: `{"code":-32603,"message":"failed to read session"}`},
		"missing":    {refusal: `{"code":-32002,"message":"session not found"}`, confirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAgyMCPFixture(t)
			binary := f.app.providerBinaryPath(string(provider.Agy))
			script, err := os.ReadFile(binary + ".payload")
			if err != nil {
				t.Fatal(err)
			}
			const closed = `"method":"session/close"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"`
			refusing := strings.Replace(string(script), closed, strings.Replace(closed, `"result":{}`, `"error":`+tc.refusal, 1), 1)
			if refusing == string(script) {
				t.Fatal("the fake agy no longer answers session/close as expected")
			}
			mockexec.Write(t, binary, refusing)
			thread, sibling := f.thread(t, provider.RuntimeFullAccess), f.thread(t, provider.RuntimeFullAccess)
			stop := func(threadID string) {
				t.Helper()
				if err := f.app.StopSession(threadID); (err == nil) != tc.confirmed {
					t.Errorf("stopping %s reported %v", threadID, err)
				}
			}
			first, conversation := f.start(t, thread)
			f.start(t, sibling)
			token := f.liveToken(sibling)
			stop(thread)
			second, resumed := f.start(t, thread)
			if resumed != conversation || second.method != "session/resume" {
				t.Fatalf("the restart opened %s with %s", resumed, second.method)
			}
			if (second.pid == first.pid) != tc.confirmed {
				t.Fatalf("resumed on the same process: %v, want %v", second.pid == first.pid, tc.confirmed)
			}
			if f.liveToken(sibling) != token {
				t.Error("the other session on the process was stopped")
			}
			stop(thread)
			stop(sibling)
		})
	}
}

// The bearer reaches agy in the session frame alone: no URL and no guide
// has it.
func TestAgyBearerIsOnlyInTheServerHeaders(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	open, conversation := f.start(t, f.thread(t, provider.RuntimeFullAccess))
	secrets := map[string]bool{}
	for _, server := range open.Params.MCPServers {
		if len(server.Headers) != 1 || server.Headers[0].Name != "Authorization" {
			t.Fatalf("%s headers: %d", server.Name, len(server.Headers))
		}
		secret, ok := strings.CutPrefix(server.Headers[0].Value, "Bearer ")
		if !ok || len(secret) < 26 || secrets[secret] {
			t.Fatalf("%s: the bearer is short or shared with another server", server.Name)
		}
		secrets[secret] = true
		if strings.Count(open.raw, secret) != 1 {
			t.Errorf("%s: the secret is in the session frame %d times", server.Name, strings.Count(open.raw, secret))
		}
		if answer := agyCall(t, server, "unknown", "x", nil); strings.Contains(answer, secret) || strings.Contains(answer, conversation) {
			t.Errorf("%s: a refusal repeats a secret or an id: %s", server.Name, answer)
		}
	}
}

// waitReopened waits for threadID's session to be another than token and
// returns how it was opened.
func (f agyMCPFixture) waitReopened(t *testing.T, threadID, token string) agyOpen {
	t.Helper()
	waitSessionReplaced(t, f.app, threadID, token)
	return f.lastOpen(t)
}

// A change of the tools a thread gets refuses the lost ones at once and
// reopens its quiet session with the new servers. Changing back gives the
// session the servers it had, unchanged.
func TestAgySessionFollowsTheToolsItsThreadGets(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	peers := t.TempDir()
	var err error
	if f.app.backends, err = newTestBackends(t, peers, "source", "test"); err != nil {
		t.Fatal(err)
	}
	f.app.startRemoteMCPRefresh()
	threadID := f.thread(t, provider.RuntimeFullAccess)
	thread, err := f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	standard, conversation := f.start(t, threadID)
	listThreads := func() string {
		return agyCall(t, standard.server(t, threadMCPName), conversation, "thread_options", map[string]any{"what": "groups"})
	}
	if answer := listThreads(); strings.Contains(answer, `"isError":true`) {
		t.Fatalf("thread_options: %s", answer)
	}
	for _, step := range []struct {
		name    string
		on, off func()
		names   []string
		refused func() bool
	}{
		{"the thread tools setting",
			func() { f.set(t, map[string]any{"threadToolsEnabled": false}) },
			func() { f.set(t, map[string]any{"threadToolsEnabled": true}) },
			[]string{"ao-browser-tools", "ao-workflow-tools"},
			func() bool { return strings.Contains(listThreads(), `"isError":true`) }},
		{"the thread's own thread tools switch",
			func() { mustDo(t, f.app.setThreadToolsThreadMCPEnabled(thread, false)) },
			func() { mustDo(t, f.app.setThreadToolsThreadMCPEnabled(thread, true)) },
			[]string{"ao-browser-tools", "ao-workflow-tools"},
			func() bool { return strings.Contains(listThreads(), `"isError":true`) }},
		{"the browser setting",
			func() { f.set(t, map[string]any{"browserEnabled": false}) },
			func() { f.set(t, map[string]any{"browserEnabled": true}) },
			[]string{"ao-thread-tools", "ao-workflow-tools"}, nil},
		{"the thread's own browser switch",
			func() { mustDo(t, f.app.setBrowserThreadMCPEnabled(thread, false)) },
			func() { mustDo(t, f.app.setBrowserThreadMCPEnabled(thread, true)) },
			[]string{"ao-thread-tools", "ao-workflow-tools"}, nil},
		{"assistants",
			func() { f.set(t, map[string]any{"assistantsEnabled": true}); f.app.onAssistantsSettingChanged() },
			func() { f.set(t, map[string]any{"assistantsEnabled": false}); f.app.onAssistantsSettingChanged() },
			[]string{"ao-browser-tools", "ao-thread-tools-a", "ao-workflow-tools"}, nil},
	} {
		token := f.liveToken(threadID)
		step.on()
		if step.refused != nil && !step.refused() {
			t.Errorf("%s: a call was answered after the tools were turned off", step.name)
		}
		if open := f.waitReopened(t, threadID, token); !slices.Equal(open.names(), step.names) {
			t.Errorf("%s: reopened with %v, want %v", step.name, open.names(), step.names)
		}
		token = f.liveToken(threadID)
		step.off()
		if open := f.waitReopened(t, threadID, token); !reflect.DeepEqual(open.Params.MCPServers, standard.Params.MCPServers) {
			t.Errorf("%s: changing back gave %v and not the first servers", step.name, open.names())
		}
	}

	// Pairing the first computer changes the list; a second one does not.
	token := f.liveToken(threadID)
	savePeer(t, peers)
	f.app.signalRemotePeers()
	if open := f.waitReopened(t, threadID, token); !slices.Contains(open.names(), "ao-thread-tools-p") {
		t.Errorf("after pairing: %v", open.names())
	}
	token = f.liveToken(threadID)
	savePeer(t, peers)
	thread, err = f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	live, _ := f.app.sessionManager().get(threadID)
	if live.Token != token || !f.app.agyMCPMatchesSession(thread, live, live.LaunchOptions.RuntimeMode) {
		t.Error("a second paired computer asks for a restart")
	}
}

// A session keeps the remote tools after the last computer is turned off,
// so its jobs stay inspectable, and loses them to the thread's own switch.
func TestAgyRemoteToolsOutliveTheOptOutOnly(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	f := newAgyMCPFixture(t)
	peer := remoteToolsPeer(t, f.app, t.TempDir())
	f.app.startRemoteMCPRefresh()
	threadID := f.thread(t, provider.RuntimeFullAccess)
	thread, err := f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	open, conversation := f.start(t, threadID)
	if _, ok := open.find(remoteMCPName); ok {
		t.Fatal("a session got the remote tools with no computer enabled")
	}
	token := f.liveToken(threadID)
	setAgentAccess(t, f.app, peer, true)
	f.app.signalRemotePeers()
	open = f.waitReopened(t, threadID, token)
	server := open.server(t, remoteMCPName)
	jobs := func() string { return agyCall(t, server, conversation, "remote_jobs", map[string]any{}) }
	if answer := jobs(); strings.Contains(answer, `"isError":true`) {
		t.Fatalf("remote_jobs: %s", answer)
	}
	setAgentAccess(t, f.app, peer, false)
	live, _ := f.app.sessionManager().get(threadID)
	if !f.app.agyMCPMatchesSession(thread, live, live.LaunchOptions.RuntimeMode) {
		t.Error("the opt-out asks for a restart")
	}
	if answer := jobs(); strings.Contains(answer, `"isError":true`) {
		t.Errorf("remote_jobs after the opt-out: %s", answer)
	}
	token = f.liveToken(threadID)
	if err := f.app.setRemoteThreadMCPEnabled(thread, false); err != nil {
		t.Fatal(err)
	}
	if answer := jobs(); !strings.Contains(answer, `"isError":true`) {
		t.Errorf("remote_jobs with the thread's switch off: %s", answer)
	}
	if _, ok := f.waitReopened(t, threadID, token).find(remoteMCPName); ok {
		t.Error("the thread's switch left the server on the session")
	}
}

// A change that lands while a turn runs waits for the turn.
func TestAgyToolChangeNeverCutsATurn(t *testing.T) {
	t.Parallel()
	f := newAgyMCPFixture(t)
	threadID := f.thread(t, provider.RuntimeFullAccess)
	f.start(t, threadID)
	f.beginWaitingTurn(t, threadID)
	token := f.liveToken(threadID)
	f.set(t, map[string]any{"browserEnabled": false})
	waitfor.Until(t, "the reopen to be asked for", func() bool { return f.reopenPending(threadID) })
	unlock := f.app.threadLocks().Lock(threadID)
	reopened := f.app.fireDeferredConfigReconnectLocked(threadID)
	unlock()
	if reopened || f.liveToken(threadID) != token {
		t.Fatal("the session was reopened during its turn")
	}
	f.releaseTurn(t)
	if _, ok := f.waitReopened(t, threadID, token).find(appbrowser.ServerName); ok {
		t.Error("the reopened session has the browser tools")
	}
}

func (f agyMCPFixture) reopenPending(threadID string) bool {
	return f.app.sessionManager().runtime.PendingConfigReconnect(threadID)
}

func (f agyMCPFixture) beginWaitingTurn(t *testing.T, threadID string) {
	t.Helper()
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please wait", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
}

func (f agyMCPFixture) releaseTurn(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// receiveRequest accepts a request a thread on another computer made of
// threadID and delivers its message, as the thread tools do.
func (f agyMCPFixture) receiveRequest(t *testing.T, threadID, text string) string {
	t.Helper()
	token := uuid.NewString()
	if _, _, err := f.app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: token, OwnerDeviceID: "device-desk", SourceComputerID: "c-desk", SourceComputerName: "desk",
		SourceThreadID: "t-lead", SourceThreadTitle: "Lead", Kind: store.ThreadRequestSend, TargetThreadID: threadID,
	}); err != nil {
		t.Fatal(err)
	}
	f.app.refreshThreadToolsAdmission(threadID)
	origin := threadRequestOrigin{
		ownerDevice: "device-desk", foreign: true,
		caller: threadtools.Caller{ThreadID: "t-lead", Title: "Lead", ComputerID: "c-desk", ComputerName: "desk"},
	}
	if err := f.app.threadTools().dispatchRequest(context.Background(), origin, token, store.ThreadRequestSend, threadID, text, true); err != nil {
		t.Fatal(err)
	}
	return token
}

// holds reports whether the message of request may not be sent to threadID's
// session yet.
func (f agyMCPFixture) holds(t *testing.T, threadID, request string) bool {
	t.Helper()
	thread, err := f.app.store.GetThread(threadID)
	mustDo(t, err)
	defer f.app.threadLocks().Lock(threadID)()
	held, err := f.app.attachReplyToolsLocked(thread, []string{threadRequestSendID(request)})
	mustDo(t, err)
	return held
}

// requirePromptAfterReopen checks that text reached agy once, after the
// session was opened with the thread tools.
func (f agyMCPFixture) requirePromptAfterReopen(t *testing.T, text string) {
	t.Helper()
	waitfor.Until(t, text+" to reach agy", func() bool { return len(f.promptPIDs(t, text)) > 0 })
	if n := len(f.promptPIDs(t, text)); n != 1 {
		t.Fatalf("%q reached agy %d times", text, n)
	}
	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := strings.Cut(string(raw), text)
	last := max(strings.LastIndex(before, `"method":"session/resume"`), strings.LastIndex(before, `"method":"session/new"`))
	if line, _, _ := strings.Cut(before[last:], "\n"); !strings.Contains(line, `"ao-thread-tools"`) {
		t.Errorf("%q reached a session without the thread tools", text)
	}
}

// With this computer's thread tools off, the first request of a paired
// computer reaches agy only once the session has the tools to answer it.
// Settling the request takes them away again.
func TestAForeignRequestReachesAgyWithTheReplyTools(t *testing.T) {
	t.Parallel()
	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		f := newAgyMCPFixture(t)
		f.set(t, map[string]any{"threadToolsEnabled": false})
		threadID := f.thread(t, provider.RuntimeFullAccess)
		open, _ := f.start(t, threadID)
		if _, ok := open.find(threadMCPName); ok {
			t.Fatal("the session has the thread tools with the setting off")
		}
		f.receiveRequest(t, threadID, "check the build")
		f.requirePromptAfterReopen(t, "check the build")
	})
	t.Run("busy", func(t *testing.T) {
		t.Parallel()
		f := newAgyMCPFixture(t)
		f.set(t, map[string]any{"threadToolsEnabled": false})
		threadID := f.thread(t, provider.RuntimeFullAccess)
		f.start(t, threadID)
		f.beginWaitingTurn(t, threadID)
		token := f.receiveRequest(t, threadID, "check the build")
		// agy takes a message into a running turn, so nothing but the hold
		// keeps this one back.
		f.app.triageRouter().FlushQueuedItems(threadID)
		waitfor.Until(t, "the request to be held", func() bool {
			return f.app.triageRouter().HasQueuedFlushItems(threadID) && f.app.flushDispatchItemCount(threadID) == 0
		})
		if rows, err := f.app.store.ListFlushQueueItems(threadID); err != nil || len(rows) != 1 {
			t.Fatalf("durable rows %d, %v; want the held request", len(rows), err)
		}
		if n := len(f.promptPIDs(t, "check the build")); n != 0 {
			t.Fatal("the request reached a session without the thread tools")
		}
		f.releaseTurn(t)
		f.requirePromptAfterReopen(t, "check the build")

		live := f.liveToken(threadID)
		if err := f.app.settleThreadReceipt(token, []string{store.ThreadReceiptAccepted, store.ThreadReceiptRunning}, store.ThreadRequestSettlement{State: store.ThreadReceiptFinished}); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.waitReopened(t, threadID, live).find(threadMCPName); ok {
			t.Error("the settled request left the thread tools on the session")
		}
	})
	t.Run("background work", func(t *testing.T) {
		t.Parallel()
		f := newAgyMCPFixture(t)
		f.set(t, map[string]any{"threadToolsEnabled": false})
		threadID := f.thread(t, provider.RuntimeFullAccess)
		f.send(t, threadID, "hello", "")
		token := f.liveToken(threadID)
		end := runningBackgroundRow(t, f.app, threadID)
		request := f.receiveRequest(t, threadID, "check the build")
		if !f.holds(t, threadID, request) || len(f.promptPIDs(t, "check the build")) != 0 || f.liveToken(threadID) != token {
			t.Fatal("the request did not wait for the background work")
		}
		waitfor.Until(t, "the request to be held", func() bool { return f.app.triageRouter().HasHeldFlushItems(threadID) })
		// It ends without a turn, which would have flushed the queue.
		end()
		f.requirePromptAfterReopen(t, "check the build")
		if f.app.triageRouter().HasHeldFlushItems(threadID) {
			t.Error("the sent request left its hold")
		}
	})
	t.Run("another message that failed", func(t *testing.T) {
		t.Parallel()
		f := newAgyMCPFixture(t)
		var attempts atomic.Int32
		f.app.flushGroupCommitForTest = func(_ string, committed bool) {
			if committed {
				attempts.Add(1)
			}
		}
		threadID := f.thread(t, provider.RuntimeFullAccess)
		f.start(t, threadID)
		token := f.liveToken(threadID)
		item := triage.QueuedFlushItem{ID: "queue:unreadable", Message: "see the picture", Payload: flushQueuePayloadJSON(t, flushQueuePayload{
			SendID: uuid.NewString(), AttachmentIDs: []string{"att-gone"},
		})}
		mustDo(t, f.app.store.InsertFlushQueueItem(store.FlushQueueItem{ID: item.ID, ThreadID: threadID, Message: item.Message, Payload: item.Payload, EnqueuedAt: 1}))
		f.app.triageRouter().DispatchQueueItem(threadID, item)
		returned := func() bool {
			return f.app.triageRouter().HasQueuedFlushItems(threadID) && f.app.flushDispatchItemCount(threadID) == 0
		}
		waitfor.Until(t, "the message to fail", returned)
		// The queued message keeps the thread too busy for the reopen, so
		// the watcher ticks on with it.
		f.set(t, map[string]any{"browserEnabled": false})
		waitfor.Until(t, "the reopen to be asked for", func() bool { return f.reopenPending(threadID) })
		for range 3 {
			f.app.flushHeldForReplyTools(threadID)
			waitfor.Until(t, "the queue to rest", returned)
		}
		if n := attempts.Load(); n != 1 || f.liveToken(threadID) != token {
			t.Errorf("the failed message was sent %d times by the wait for the thread tools, want its one attempt", n)
		}
	})
	t.Run("the thread's own switch off", func(t *testing.T) {
		t.Parallel()
		f := newAgyMCPFixture(t)
		threadID := f.thread(t, provider.RuntimeFullAccess)
		thread, err := f.app.store.GetThread(threadID)
		if err != nil {
			t.Fatal(err)
		}
		mustDo(t, f.app.setThreadToolsThreadMCPEnabled(thread, false))
		f.start(t, threadID)
		token := f.liveToken(threadID)
		f.receiveRequest(t, threadID, "check the build")
		waitfor.Until(t, "the request to reach agy", func() bool { return len(f.promptPIDs(t, "check the build")) == 1 })
		if f.liveToken(threadID) != token {
			t.Error("a thread that has the tools switched off was reopened for them")
		}
	})
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// savePeer pairs a computer that is not enabled for agent tools.
func savePeer(t *testing.T, dir string) {
	t.Helper()
	mustDo(t, deviceclient.SaveSession(dir, deviceclient.Session{BackendID: uuid.NewString(), SessionID: "test", Credential: "test", Endpoint: "https://127.0.0.1:1"}))
}

// runningBackgroundRow gives threadID a running background command and
// returns what ends it.
func runningBackgroundRow(t *testing.T, app *App, threadID string) (end func()) {
	t.Helper()
	now := time.Now().UnixMilli()
	row := store.Item{
		ID: "background-" + threadID, ThreadID: threadID, TurnIndex: 0, ItemIndex: 50, Kind: "tool_call", Role: "assistant",
		ToolName: "Bash", Status: "running", IsBackground: true, Summary: "sleep 30", CreatedAt: now, UpdatedAt: now,
	}
	mustDo(t, app.store.InsertItem(row))
	return func() {
		status := "completed"
		_, err := app.store.UpdateItemFields(threadID, row.ID, store.ItemPartialUpdate{Status: &status})
		mustDo(t, err)
	}
}
