package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

type fakeController struct {
	openedURL   string
	openedFile  string
	openOptions OpenOptions
	lastCall    string
	access      Access
	evaluations []fakeEvaluation
	// evaluated, evaluateNote and evaluateErr answer every evaluate call.
	evaluated    any
	evaluateNote string
	evaluateErr  error
}

// fakeEvaluation is one evaluate call as the controller received it.
type fakeEvaluation struct {
	readOnly bool
	code     string
	argument string
}

func (f *fakeController) Open(_ context.Context, a Access, u string, opts OpenOptions) (PageInfo, error) {
	f.access = a
	f.openedURL = u
	f.openOptions = opts
	return PageInfo{ID: "p", URL: u}, nil
}

// Bind binds caller to a lifetime of its own, which no close detaches.
func (f *fakeController) Bind(caller Caller) Access {
	return Access{caller: caller, tb: newThreadBrowser(caller.ThreadID)}
}
func (f *fakeController) NewPage(context.Context, Access) (PageInfo, error) {
	f.lastCall = "NewPage"
	return PageInfo{}, nil
}
func (f *fakeController) OpenFile(_ context.Context, _ Access, path string, opts OpenOptions) (PageInfo, error) {
	f.lastCall = "OpenFile"
	f.openedFile = path
	f.openOptions = opts
	return PageInfo{ID: "p", URL: "file://" + path}, nil
}
func (f *fakeController) Pages(context.Context, Access) ([]PageInfo, error) {
	f.lastCall = "Pages"
	return []PageInfo{}, nil
}
func (f *fakeController) SelectPage(context.Context, Access, PageID) (PageInfo, error) {
	f.lastCall = "SelectPage"
	return PageInfo{}, nil
}
func (f *fakeController) LabelPage(context.Context, Access, PageID, string) (PageInfo, error) {
	f.lastCall = "LabelPage"
	return PageInfo{}, nil
}
func (f *fakeController) NameSession(context.Context, Access, string) (SessionInfo, error) {
	f.lastCall = "NameSession"
	return SessionInfo{}, nil
}
func (f *fakeController) Visibility(context.Context, Access, *bool, PageID) (SessionInfo, error) {
	f.lastCall = "Visibility"
	return SessionInfo{}, nil
}
func (f *fakeController) Viewport(_ context.Context, _ Access, opts ViewportOptions) (SessionInfo, error) {
	f.lastCall = "Viewport:" + opts.Action
	return SessionInfo{}, nil
}
func (f *fakeController) ClosePage(context.Context, Access, PageID) error {
	f.lastCall = "ClosePage"
	return nil
}
func (f *fakeController) Snapshot(context.Context, Access, PageID) (Snapshot, error) {
	return Snapshot{}, nil
}
func (f *fakeController) Screenshot(context.Context, Access, ScreenshotOptions) ([]byte, error) {
	return []byte("jpg"), nil
}
func (f *fakeController) Locator(context.Context, Access, LocatorOptions) (LocatorResult, error) {
	return LocatorResult{}, nil
}
func (f *fakeController) Pointer(context.Context, Access, PointerOptions) (PageInfo, error) {
	return PageInfo{}, nil
}
func (f *fakeController) DOMAction(context.Context, Access, DOMActionOptions) (any, error) {
	f.lastCall = "DOMAction"
	return nil, nil
}
func (f *fakeController) Clipboard(context.Context, Access, ClipboardOptions) (any, error) {
	return nil, nil
}
func (f *fakeController) ConsoleLogs(context.Context, Access, ConsoleOptions) ([]ConsoleLog, error) {
	return nil, nil
}
func (f *fakeController) Downloads(context.Context, Access, DownloadOptions) (any, error) {
	return nil, nil
}
func (f *fakeController) Assets(context.Context, Access, AssetOptions) (any, error) { return nil, nil }
func (f *fakeController) WaitAdvanced(context.Context, Access, WaitOptions) (PageInfo, error) {
	return PageInfo{}, nil
}
func (f *fakeController) Click(context.Context, Access, PageID, string) (PageInfo, error) {
	f.lastCall = "Click"
	return PageInfo{}, nil
}
func (f *fakeController) Type(_ context.Context, _ Access, opts TypeOptions) (PageInfo, error) {
	if opts.Clear {
		f.lastCall = "Type:clear"
	} else {
		f.lastCall = "Type"
	}
	return PageInfo{}, nil
}
func (f *fakeController) Press(_ context.Context, _ Access, _ PageID, key string) (PageInfo, error) {
	f.lastCall = "Press:" + key
	return PageInfo{}, nil
}
func (f *fakeController) Scroll(context.Context, Access, PageID, string, float64, float64) (PageInfo, error) {
	f.lastCall = "Scroll"
	return PageInfo{}, nil
}
func (f *fakeController) History(_ context.Context, _ Access, _ PageID, action string) (PageInfo, error) {
	f.lastCall = "History:" + action
	return PageInfo{}, nil
}
func (f *fakeController) Evaluate(_ context.Context, _ Access, _ PageID, code string, argument json.RawMessage) (any, string, error) {
	f.evaluations = append(f.evaluations, fakeEvaluation{code: code, argument: string(argument)})
	return f.evaluated, f.evaluateNote, f.evaluateErr
}
func (f *fakeController) EvaluateReadOnly(_ context.Context, _ Access, _ PageID, code string, argument json.RawMessage) (any, string, error) {
	f.evaluations = append(f.evaluations, fakeEvaluation{readOnly: true, code: code, argument: string(argument)})
	return f.evaluated, f.evaluateNote, f.evaluateErr
}

func TestMCPServerDisabledIsConnectedButAdvertisesNoTools(t *testing.T) {
	fake := &fakeController{}
	server := NewMCPServer(fake, false)
	url := registerTestThread(t, server)
	response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	tools := response["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 0 {
		t.Fatalf("disabled tools = %d", len(tools))
	}
	server.SetEnabled(true)
	response = postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	tools = response["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 15 {
		t.Fatalf("enabled tools = %d, want 15", len(tools))
	}
}

func TestMCPInitializeExplainsSafeParallelPageUsage(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	url := registerTestThread(t, server)
	response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	result := response["result"].(map[string]any)
	instructions, _ := result["instructions"].(string)
	for _, required := range []string{"page_id", "browser_page", "browser_pane"} {
		if !strings.Contains(instructions, required) {
			t.Fatalf("MCP instructions omit %q: %q", required, instructions)
		}
	}
}

func TestMCPServerThreadToggleIsScopedAndDefaultsOn(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	first := registerTestThread(t, server)
	secondConfig, err := server.RegisterThread(Caller{ThreadID: "second", Workspace: "/repo"}, "session-2")
	if err != nil {
		t.Fatal(err)
	}
	second := secondConfig[ServerName].(map[string]any)["url"].(string)

	server.SetThreadEnabled("thread", false)
	if server.ThreadEnabled("thread") || !server.ThreadEnabled("second") {
		t.Fatalf("thread toggles leaked: first=%v second=%v", server.ThreadEnabled("thread"), server.ThreadEnabled("second"))
	}
	firstTools := postRPC(t, first, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})["result"].(map[string]any)["tools"].([]any)
	secondTools := postRPC(t, second, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})["result"].(map[string]any)["tools"].([]any)
	if len(firstTools) != 0 || len(secondTools) != 15 {
		t.Fatalf("thread tool lists = %d, %d; want 0, 15", len(firstTools), len(secondTools))
	}
}

func TestMCPServerRoutesCapabilityScopedCalls(t *testing.T) {
	fake := &fakeController{}
	server := NewMCPServer(fake, true)
	url := registerTestThread(t, server)
	response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "browser_open", "arguments": map[string]any{"url": "https://example.com"}}})
	if response["error"] != nil {
		t.Fatalf("response = %#v", response)
	}
	if fake.openedURL != "https://example.com" || fake.access.ThreadID() != "thread" || fake.access.Workspace() != "/repo" {
		t.Fatalf("route = %q %#v", fake.openedURL, fake.access)
	}
	if fake.openOptions.PageID != "" {
		t.Fatalf("open without page_id unexpectedly targeted %q", fake.openOptions.PageID)
	}
	server.UnregisterThread("thread")
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close resp.Body: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked capability status = %d", resp.StatusCode)
	}
}

func TestMCPRevokeThreadRetiresOnlyThatSessionsURL(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	t.Cleanup(func() { _ = server.Close() })
	register := func(session string) string {
		t.Helper()
		config, err := server.RegisterThread(Caller{ThreadID: "thread", Workspace: "/repo"}, session)
		if err != nil {
			t.Fatal(err)
		}
		return config[ServerName].(map[string]any)["url"].(string)
	}
	status := func(url string) int {
		t.Helper()
		resp, err := http.Post(url, "application/json", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close resp.Body: %v", err)
		}
		return resp.StatusCode
	}
	server.SetThreadEnabled("thread", false)
	old := register("old")
	replacement := register("new")
	server.RevokeThread("thread", "old")
	if got := status(old); got != http.StatusNotFound {
		t.Fatalf("old session URL status = %d, want 404", got)
	}
	if got := status(replacement); got != http.StatusOK {
		t.Fatalf("a late teardown of the old session revoked its replacement: status %d", got)
	}
	server.RevokeThread("thread", "new")
	if got := status(replacement); got != http.StatusNotFound {
		t.Fatalf("ended session URL status = %d, want 404", got)
	}
	if server.ThreadEnabled("thread") {
		t.Fatal("revoking a session forgot the thread's browser toggle")
	}
	if got := status(register("next")); got != http.StatusOK {
		t.Fatalf("a restarted session's URL status = %d, want 200", got)
	}
}

// The evaluate tools hand the code and the argument's JSON text to the
// controller untouched: the engine alone reads the code, and the argument
// never becomes source.
func TestMCPEvaluationPassesCodeAndArgumentVerbatim(t *testing.T) {
	fake := &fakeController{}
	server := NewMCPServer(fake, true)
	url := registerTestThread(t, server)
	call := func(tool string, arguments map[string]any) {
		t.Helper()
		response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
		if response["error"] != nil || response["result"].(map[string]any)["isError"] == true {
			t.Fatalf("%s %v: response=%#v", tool, arguments, response)
		}
	}
	hostile := map[string]any{"value": "safe\") ; document.body.remove(); //"}
	call("browser_evaluate", map[string]any{"expression": "arg => arg.value", "argument": hostile})
	call("browser_evaluate", map[string]any{"expression": "document.title"})
	call("browser_evaluate_readonly", map[string]any{"expression": "arg => arg.value", "argument": hostile})
	call("browser_evaluate_readonly", map[string]any{"expression": "arg => arg === null", "argument": nil})
	call("browser_evaluate_readonly", map[string]any{"expression": "() => document.title"})
	hostileJSON := `{"value":"safe\") ; document.body.remove(); //"}`
	want := []fakeEvaluation{
		{code: "arg => arg.value", argument: hostileJSON},
		{code: "document.title"},
		{readOnly: true, code: "arg => arg.value", argument: hostileJSON},
		{readOnly: true, code: "arg => arg === null", argument: "null"},
		{readOnly: true, code: "() => document.title"},
	}
	if !reflect.DeepEqual(fake.evaluations, want) {
		t.Fatalf("evaluations = %#v\nwant %#v", fake.evaluations, want)
	}
}

// An agent can pass an argument only to a tool whose schema declares it: the
// schemas forbid properties they do not list.
func TestMCPEvaluateSchemasDeclareTheArgument(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	url := registerTestThread(t, server)
	response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	declared := map[string]bool{}
	for _, tool := range response["result"].(map[string]any)["tools"].([]any) {
		definition := tool.(map[string]any)
		schema := definition["inputSchema"].(map[string]any)
		_, ok := schema["properties"].(map[string]any)["argument"]
		declared[definition["name"].(string)] = ok
	}
	if !declared["browser_evaluate"] || !declared["browser_evaluate_readonly"] {
		t.Fatalf("argument declared = %v", declared)
	}
}

// Agents read a tool's JSON as text, so markup in it stays as written, and a
// long error is cut on a character boundary.
func TestMCPToolTextReadsAsWritten(t *testing.T) {
	fake := &fakeController{evaluated: map[string]any{"html": "<p>a & b</p>"}}
	server := NewMCPServer(fake, true)
	url := registerTestThread(t, server)
	text := func() string {
		t.Helper()
		response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "browser_evaluate", "arguments": map[string]any{"expression": "1"}}})
		return response["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	if got := text(); got != `{"html":"<p>a & b</p>"}` {
		t.Fatalf("text = %q", got)
	}
	fake.evaluateErr = errors.New("x" + strings.Repeat("é", 600))
	got := text()
	if len(got) > 1000 || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) || !strings.HasPrefix(got, "xé") {
		t.Fatalf("error text of %d bytes = %q", len(got), got)
	}
}

// Each evaluate tool's note follows its JSON payload as a second entry.
func TestMCPEvaluateCarriesTheNoteBesideThePayload(t *testing.T) {
	fake := &fakeController{evaluateNote: "the note"}
	server := NewMCPServer(fake, true)
	url := registerTestThread(t, server)
	for _, tool := range []string{"browser_evaluate", "browser_evaluate_readonly"} {
		response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": map[string]any{"expression": "1"}}})
		content := response["result"].(map[string]any)["content"].([]any)
		if len(content) != 2 || content[0].(map[string]any)["text"] != "null" || content[1].(map[string]any)["text"] != "the note" {
			t.Fatalf("%s content = %#v, want the payload and then the note", tool, content)
		}
	}
}

func registerTestThread(t *testing.T, server *MCPServer) string {
	t.Helper()
	config, err := server.RegisterThread(Caller{ThreadID: "thread", Workspace: "/repo", ProjectRoot: "/project"}, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	spec := config[ServerName].(map[string]any)
	return spec["url"].(string)
}

func postRPC(t *testing.T, url string, request map[string]any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(request)
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close resp.Body: %v", err)
		}
	}()
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

// TestMCPRequestChecksApplyToEveryMethod locks the request checks onto
// every method the endpoint dispatches, not just tools/call: an Origin
// header or a non-JSON content type is refused before the body is
// decoded, on initialize and tools/list too.
func TestMCPRequestChecksApplyToEveryMethod(t *testing.T) {
	fake := &fakeController{}
	server := NewMCPServer(fake, true)
	url := registerTestThread(t, server)
	bodies := map[string]string{
		"initialize": `{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		"tools/list": `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		"tools/call": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"browser_open","arguments":{"url":"https://example.com"}}}`,
	}
	refusals := []struct {
		name        string
		contentType string
		headers     map[string]string
		want        int
	}{
		{"cross-origin header", "application/json", map[string]string{"Origin": "https://example.com"}, http.StatusForbidden},
		{"same-origin header", "application/json", map[string]string{"Origin": "http://127.0.0.1:1234"}, http.StatusForbidden},
		{"simple content type", "text/plain;charset=UTF-8", nil, http.StatusUnsupportedMediaType},
		{"form content type", "application/x-www-form-urlencoded", nil, http.StatusUnsupportedMediaType},
		{"absent content type", "", nil, http.StatusUnsupportedMediaType},
	}
	for method, body := range bodies {
		for _, refusal := range refusals {
			resp := postMCPRequest(t, url, refusal.contentType, refusal.headers, body)
			if resp.StatusCode != refusal.want {
				t.Errorf("%s with %s: status = %d, want %d", method, refusal.name, resp.StatusCode, refusal.want)
			}
		}
	}
	if fake.openedURL != "" {
		t.Fatalf("a refused request reached the controller: opened %q", fake.openedURL)
	}

	// The same bodies still work end to end once they declare JSON.
	for method, body := range bodies {
		resp := postMCPRequest(t, url, "application/json", nil, body)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", method, resp.StatusCode)
		}
	}
	if fake.openedURL != "https://example.com" {
		t.Fatalf("accepted tools/call did not reach the controller: opened %q", fake.openedURL)
	}
}

// TestMCPRequestChecksRefuseNonLoopbackPeer drives handle through a
// recorder because the peer address is the one input a request over the
// loopback listener cannot vary.
func TestMCPRequestChecksRefuseNonLoopbackPeer(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	endpoint, err := neturl.Parse(registerTestThread(t, server))
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range []struct {
		remoteAddr string
		want       int
	}{
		{"127.0.0.1:51000", http.StatusOK},
		{"[::1]:51000", http.StatusOK},
		{"192.0.2.10:51000", http.StatusForbidden},
		{"[2001:db8::1]:51000", http.StatusForbidden},
		{"", http.StatusForbidden},
	} {
		request := httptest.NewRequest(http.MethodPost, endpoint.Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = peer.remoteAddr
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		if recorder.Code != peer.want {
			t.Errorf("peer %q: status = %d, want %d", peer.remoteAddr, recorder.Code, peer.want)
		}
	}
}

// TestMCPPreflightIsRefusedWithoutCORSHeaders locks the property the
// content-type check depends on: requiring JSON makes a browser
// preflight first, and the preflight gets nothing it can act on.
func TestMCPPreflightIsRefusedWithoutCORSHeaders(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	url := registerTestThread(t, server)
	request, err := http.NewRequest(http.MethodOptions, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "https://example.com")
	request.Header.Set("Access-Control-Request-Method", "POST")
	request.Header.Set("Access-Control-Request-Headers", "content-type")
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close resp.Body: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("preflight status = %d, want 405", resp.StatusCode)
	}
	for _, header := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
		if value := resp.Header.Get(header); value != "" {
			t.Errorf("preflight answered %s: %q", header, value)
		}
	}
}

func postMCPRequest(t *testing.T, url, contentType string, headers map[string]string, body string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestMCPConsolidatedToolValidationAndRouting(t *testing.T) {
	fake := &fakeController{}
	server := NewMCPServer(fake, true)
	url := registerTestThread(t, server)

	call := func(name string, args map[string]any) (bool, string) {
		t.Helper()
		fake.lastCall = ""
		resp := postRPC(t, url, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		if resp["error"] != nil {
			t.Fatalf("%s(%v): rpc error = %#v", name, args, resp["error"])
		}
		res := resp["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		text := res["content"].([]any)[0].(map[string]any)["text"].(string)
		return isErr, text
	}

	// Valid consolidated routes.
	routes := []struct {
		name     string
		args     map[string]any
		wantCall string
	}{
		{"browser_open", map[string]any{"path": "/repo/index.html"}, "OpenFile"},
		{"browser_page", map[string]any{"action": "list"}, "Pages"},
		{"browser_page", map[string]any{"action": "new"}, "NewPage"},
		{"browser_page", map[string]any{"action": "select", "page_id": "p1"}, "SelectPage"},
		{"browser_page", map[string]any{"action": "label", "page_id": "p1", "label": "docs"}, "LabelPage"},
		{"browser_page", map[string]any{"action": "close", "page_id": "p1"}, "ClosePage"},
		{"browser_page", map[string]any{"action": "reload", "page_id": "p1"}, "History:reload"},
		{"browser_pane", map[string]any{"action": "session", "name": "QA"}, "NameSession"},
		{"browser_pane", map[string]any{"action": "visibility", "visible": true, "page_id": "p1"}, "Visibility"},
		{"browser_pane", map[string]any{"action": "viewport_get"}, "Viewport:get"},
		{"browser_pane", map[string]any{"action": "viewport_set", "width": 390, "height": 844}, "Viewport:set"},
		{"browser_pane", map[string]any{"action": "viewport_reset"}, "Viewport:reset"},
		{"browser_dom", map[string]any{"action": "click", "selector": "#go"}, "Click"},
		{"browser_dom", map[string]any{"action": "type", "selector": "#q", "text": "hi", "clear": true}, "Type:clear"},
		{"browser_dom", map[string]any{"action": "scroll", "selector": "#list", "y": 100}, "Scroll"},
		{"browser_dom", map[string]any{"action": "keypress", "keys": []string{"Control", "L"}}, "Press:Control+L"},
		{"browser_dom", map[string]any{"action": "keypress", "node_id": "n1", "key": "Enter"}, "DOMAction"},
	}
	for _, tc := range routes {
		isErr, text := call(tc.name, tc.args)
		if isErr {
			t.Errorf("%s(%v) unexpected error: %s", tc.name, tc.args, text)
		}
		if fake.lastCall != tc.wantCall {
			t.Errorf("%s(%v) routed to %q, want %q", tc.name, tc.args, fake.lastCall, tc.wantCall)
		}
	}

	// Refused invalid combinations.
	invalid := []struct {
		name        string
		args        map[string]any
		wantContain string
	}{
		{"browser_open", map[string]any{}, "url or path is required"},
		{"browser_open", map[string]any{"url": "https://a.test", "path": "/repo/a.html"}, "pass either url or path, not both"},
		{"browser_page", map[string]any{"action": "select"}, "page_id is required"},
		{"browser_page", map[string]any{"action": "label"}, "page_id is required"},
		{"browser_page", map[string]any{"action": "close"}, "page_id is required"},
		{"browser_page", map[string]any{"action": "bogus"}, "unknown action \"bogus\""},
		{"browser_pane", map[string]any{"action": "bogus"}, "unknown action \"bogus\""},
		{"browser_dom", map[string]any{"action": "click", "node_id": "n1", "selector": "#go"}, "pass either node_id or selector, not both"},
		{"browser_dom", map[string]any{"action": "double_click", "selector": "#go"}, "selector is supported for click, type, and scroll"},
	}
	for _, tc := range invalid {
		isErr, text := call(tc.name, tc.args)
		if !isErr || !strings.Contains(text, tc.wantContain) {
			t.Errorf("%s(%v) => isErr=%v text=%q, want error containing %q", tc.name, tc.args, isErr, text, tc.wantContain)
		}
		if fake.lastCall != "" {
			t.Errorf("%s(%v) reached controller method %q despite validation error", tc.name, tc.args, fake.lastCall)
		}
	}
}
