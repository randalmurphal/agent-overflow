package threadmcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// sharedCallers places a call by its params' caller field and marks nothing.
type sharedCallers map[string][2]string

func (sharedCallers) Mark() uint64 { return 7 }

// Live answers for every session but the one named ended.
func (sharedCallers) Live(_, session string) bool { return session != "session-ended" }

func (c sharedCallers) Resolve(params json.RawMessage, mark uint64) (string, string, error) {
	if mark != 7 {
		return "", "", errors.New("the call was not marked")
	}
	var call struct {
		Caller string `json:"caller"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return "", "", err
	}
	placed, ok := c[call.Caller]
	if !ok {
		return "", "", errors.New("secret-caller-detail")
	}
	return placed[0], placed[1], nil
}

func sharedServer(t *testing.T, call func(http.ResponseWriter, context.Context, Request, string)) *Server[string] {
	t.Helper()
	if call == nil {
		call = func(w http.ResponseWriter, _ context.Context, req Request, access string) {
			WriteResult(w, req.ID, map[string]any{"ran_as": access})
		}
	}
	server := New("test-tools", "server-guide", func(string) []map[string]any { return nil }, call)
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func openShared(t *testing.T, server *Server[string], callers CallResolver) *SharedEndpoint {
	t.Helper()
	endpoint, err := server.OpenShared([]map[string]any{{"name": "act"}}, callers)
	if err != nil {
		t.Fatal(err)
	}
	return endpoint
}

func registerShared(t *testing.T, server *Server[string], thread, session string, endpoint *SharedEndpoint) (threadURL string) {
	t.Helper()
	config, err := server.RegisterThread(thread, session, thread+"-access")
	if err != nil {
		t.Fatal(err)
	}
	if err := server.ShareThread(thread, session, endpoint); err != nil {
		t.Fatal(err)
	}
	return config["test-tools"].(map[string]any)["url"].(string)
}

// sharedPost sends one request with the endpoint's own configuration, or
// with other Authorization values.
func sharedPost(t *testing.T, endpoint *SharedEndpoint, method, params string, authorization ...string) (int, string) {
	t.Helper()
	config := endpoint.Config()
	req, err := http.NewRequest(http.MethodPost, config["url"].(string), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization == nil {
		authorization = []string{config["headers"].(map[string]string)["Authorization"]}
	}
	req.Header["Authorization"] = authorization
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestSharedEndpointListsWithoutASessionAndStatesNoGuide(t *testing.T) {
	server := sharedServer(t, nil)
	endpoint := openShared(t, server, sharedCallers{})
	if !reflect.DeepEqual(endpoint.Config(), endpoint.Config()) {
		t.Fatal("the endpoint's configuration changes")
	}
	status, body := sharedPost(t, endpoint, "initialize", `{}`)
	if status != http.StatusOK || !strings.Contains(body, "protocolVersion") || strings.Contains(body, "instructions") {
		t.Fatalf("initialize = %d %s", status, body)
	}
	if status, _ := sharedPost(t, endpoint, "notifications/initialized", `{}`); status != http.StatusNoContent {
		t.Fatalf("initialized = %d", status)
	}
	_, before := sharedPost(t, endpoint, "tools/list", `{}`)
	if !strings.Contains(before, `"act"`) || !strings.Contains(before, `"antigravity/alwaysLoad":true`) {
		t.Fatalf("tools/list = %s", before)
	}
	// The list stays the same whatever sessions and switches do.
	registerShared(t, server, "thread", "session", endpoint)
	server.SetThreadEnabled("thread", false)
	server.SetEnabled(false)
	if _, after := sharedPost(t, endpoint, "tools/list", `{}`); after != before {
		t.Fatalf("tools/list changed to %s", after)
	}
}

func TestSharedEndpointIsOpenedOnlyByItsOneBearer(t *testing.T) {
	server := sharedServer(t, nil)
	endpoint := openShared(t, server, sharedCallers{})
	own := endpoint.Config()["headers"].(map[string]string)["Authorization"]
	secret := strings.TrimPrefix(own, "Bearer ")
	if strings.Contains(endpoint.Config()["url"].(string), secret) || len(secret) < 26 {
		t.Fatalf("the secret is in the URL or short: %d characters", len(secret))
	}
	for name, authorization := range map[string][]string{
		"none": {""}, "empty": {"Bearer "}, "unknown": {"Bearer nope"}, "no scheme": {secret}, "twice": {own, own}, "basic": {"Basic " + secret},
	} {
		if status, body := sharedPost(t, endpoint, "tools/list", `{}`, authorization...); status != http.StatusNotFound || strings.Contains(body, secret) {
			t.Errorf("%s: %d %s, want 404", name, status, body)
		}
	}
	server.CloseShared(endpoint)
	if status, _ := sharedPost(t, endpoint, "tools/list", `{}`); status != http.StatusNotFound {
		t.Fatalf("a closed endpoint answered %d", status)
	}
	if err := server.ShareThread("thread", "session", endpoint); err == nil {
		t.Fatal("a grant moved to a closed endpoint")
	}
}

func TestSharedCallRunsAsTheSessionThatMadeIt(t *testing.T) {
	server := sharedServer(t, nil)
	callers := sharedCallers{
		"a": {"thread-a", "session-a"}, "b": {"thread-b", "session-b"}, "stale": {"thread-a", "session-old"},
		"elsewhere": {"thread-c", "session-c"}, "own-url": {"thread-d", "session-d"}, "gone": {"thread-x", "session-x"},
		"ended": {"thread-e", "session-ended"}, "no-session": {"thread-a", ""},
	}
	endpoint, other := openShared(t, server, callers), openShared(t, server, callers)
	threadURL := registerShared(t, server, "thread-a", "session-a", endpoint)
	registerShared(t, server, "thread-b", "session-b", endpoint)
	registerShared(t, server, "thread-c", "session-c", other)
	registerShared(t, server, "thread-e", "session-ended", endpoint)
	if _, err := server.RegisterThread("thread-d", "session-d", "d-access"); err != nil {
		t.Fatal(err)
	}
	for caller, access := range map[string]string{"a": "thread-a-access", "b": "thread-b-access"} {
		if _, body := sharedPost(t, endpoint, "tools/call", `{"caller":"`+caller+`"}`); !strings.Contains(body, `"ran_as":"`+access+`"`) {
			t.Errorf("caller %s: %s", caller, body)
		}
	}
	for _, caller := range []string{"nobody", "stale", "elsewhere", "own-url", "gone", "ended", "no-session"} {
		_, body := sharedPost(t, endpoint, "tools/call", `{"caller":"`+caller+`"}`)
		if strings.Contains(body, "ran_as") || !strings.Contains(body, "mcp_session_inactive") || strings.Contains(body, "secret-caller-detail") {
			t.Errorf("caller %s was answered %s", caller, body)
		}
	}
	// The thread's own URL no longer opens the grant.
	if status := listStatus(t, threadURL); status != http.StatusNotFound {
		t.Fatalf("the shared grant's own URL answered %d", status)
	}
	// Switches and revocation reach the grant.
	server.SetThreadEnabled("thread-a", false)
	if _, body := sharedPost(t, endpoint, "tools/call", `{"caller":"a"}`); strings.Contains(body, "ran_as") || strings.Contains(body, "mcp_session_inactive") {
		t.Fatalf("a switched-off thread was answered %s", body)
	}
	server.SetThreadEnabled("thread-a", true)
	server.RevokeThread("thread-a", "session-a")
	if _, body := sharedPost(t, endpoint, "tools/call", `{"caller":"a"}`); !strings.Contains(body, "mcp_session_inactive") {
		t.Fatalf("a revoked session was answered %s", body)
	}
	if err := server.ShareThread("thread-b", "session-other", endpoint); err == nil {
		t.Fatal("another session's grant moved")
	}
}

func TestRetireWaitsForASharedCall(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	server := sharedServer(t, func(w http.ResponseWriter, _ context.Context, req Request, _ string) {
		close(entered)
		<-release
		WriteResult(w, req.ID, map[string]any{})
	})
	endpoint := openShared(t, server, sharedCallers{"a": {"thread", "session"}})
	registerShared(t, server, "thread", "session", endpoint)
	answered := make(chan struct{})
	go func() { defer close(answered); sharedPost(t, endpoint, "tools/call", `{"caller":"a"}`) }()
	<-entered
	retired := make(chan struct{})
	go func() { server.Retire("thread"); close(retired) }()
	select {
	case <-retired:
		t.Fatal("Retire returned while a shared call was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-retired
	<-answered
}

// markSignal is sharedCallers that says when a call was marked.
type markSignal struct {
	sharedCallers
	marked chan struct{}
}

func (c markSignal) Mark() uint64 { close(c.marked); return c.sharedCallers.Mark() }

// A call is marked when it arrives, before its body is read, so the resolver
// can refuse one that a new session overtook while it was sent.
func TestSharedCallIsMarkedBeforeItsBodyArrives(t *testing.T) {
	server := sharedServer(t, nil)
	marked := make(chan struct{})
	endpoint := openShared(t, server, markSignal{sharedCallers{"a": {"thread", "session"}}, marked})
	registerShared(t, server, "thread", "session", endpoint)
	body, send := io.Pipe()
	config := endpoint.Config()
	req, err := http.NewRequest(http.MethodPost, config["url"].(string), body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", config["headers"].(map[string]string)["Authorization"])
	sent := make(chan error, 1)
	go func() {
		if _, err := io.WriteString(send, `{"jsonrpc":"2.0","id":1,`); err != nil {
			sent <- err
			return
		}
		select {
		case <-marked:
		case <-time.After(10 * time.Second):
			sent <- send.CloseWithError(errors.New("the call was not marked before its body"))
			return
		}
		_, err := io.WriteString(send, `"method":"tools/call","params":{"caller":"a"}}`)
		sent <- errors.Join(err, send.Close())
	}()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(answer), "ran_as") {
		t.Fatalf("answered %s", answer)
	}
}
