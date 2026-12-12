package threadmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/mcpargs"
	"agent-overflow/internal/testutil/waitfor"
)

func TestToolCallEnvelopeAllowsMetadataButArgumentsStayStrict(t *testing.T) {
	call, err := DecodeToolCall(json.RawMessage(`{"name":"test","arguments":{"path":"file"},"_meta":{"progressToken":3,"callId":"call"},"extension":{"value":true}}`))
	if err != nil || call.Name != "test" {
		t.Fatalf("metadata-bearing call: %+v, %v", call, err)
	}
	// The metadata is kept, opaque, for the provider that reads it.
	if string(call.Meta) != `{"progressToken":3,"callId":"call"}` {
		t.Fatalf("call metadata = %s", call.Meta)
	}
	// The envelope tolerates metadata; the arguments inside it do not.
	// internal/mcpargs owns that half and tests its refusals.
	var args struct {
		Path string `json:"path"`
	}
	if err := mcpargs.Decode(call.Arguments, &args); err != nil || args.Path != "file" {
		t.Fatalf("arguments: %+v, %v", args, err)
	}
	if err := mcpargs.Decode(json.RawMessage(`{"path":"file","_meta":{}}`), &args); err == nil {
		t.Fatal("metadata inside tool arguments bypassed the closed schema")
	}
	for _, invalid := range []string{`null`, `{}`, `[]`, `{"name":3}`, `{"name":"test"} {}`} {
		if _, err := DecodeToolCall(json.RawMessage(invalid)); err == nil {
			t.Errorf("accepted invalid envelope: %s", invalid)
		}
	}
}

func TestJSONContentTypeAllowsParametersAndCasing(t *testing.T) {
	for _, accepted := range []string{"application/json", "application/json; charset=utf-8", "Application/JSON", " application/json "} {
		if !jsonContentType(accepted) {
			t.Errorf("jsonContentType(%q) = false", accepted)
		}
	}
	for _, refused := range []string{"", "text/plain", "text/plain;charset=UTF-8", "application/json-patch+json", "multipart/form-data"} {
		if jsonContentType(refused) {
			t.Errorf("jsonContentType(%q) = true", refused)
		}
	}
}

func TestCapabilitiesRotateAndCloseCannotReopen(t *testing.T) {
	server := New("test-tools", "", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = server.Close() })
	if _, err := server.RegisterThread("thread", "", "access"); err == nil {
		t.Fatal("registered a capability for no session")
	}
	first, err := server.RegisterThread("thread", "first", "access")
	if err != nil {
		t.Fatal(err)
	}
	server.SetThreadEnabled("thread", false)
	second, err := server.RegisterThread("thread", "second", "access")
	if err != nil {
		t.Fatal(err)
	}
	if first["test-tools"].(map[string]any)["url"] == second["test-tools"].(map[string]any)["url"] {
		t.Fatal("capability not rotated")
	}
	server.RevokeThread("thread", "first")
	if !server.HasThread("thread") || server.ThreadEnabled("thread") {
		t.Fatal("stale cleanup revoked replacement or reset toggle")
	}
	server.RevokeThread("thread", "second")
	if server.HasThread("thread") {
		t.Fatal("capability not revoked")
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := server.RegisterThread("thread", "third", "access"); err == nil {
		t.Fatal("closed server reopened")
	}
}

// A listener that fails under the server is reported by Close, which joins
// the Serve that returned it.
func TestCloseReportsAServeFailure(t *testing.T) {
	server := New("test-tools", "", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = server.Close() })
	if _, err := server.RegisterThread("thread", "session", "access"); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	listener := server.listener
	server.mu.Unlock()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "Serve to fail on the closed listener", func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.serveErr != nil
	})
	if err := server.Close(); err == nil || !strings.Contains(err.Error(), "MCP: serve") {
		t.Fatalf("Close = %v, want the serve failure", err)
	}
}

// A thread keeps its URL across the sessions that follow a revoke or a
// retire, is refused while no session holds it, and gets a new URL once it
// has been unregistered.
func TestThreadRouteSurvivesRevokeAndRetireButNotUnregister(t *testing.T) {
	server := New("test-tools", "", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = server.Close() })
	register := func(session string) string {
		t.Helper()
		config, err := server.RegisterThread("thread", session, "access")
		if err != nil {
			t.Fatal(err)
		}
		return config["test-tools"].(map[string]any)["url"].(string)
	}
	requireStatus := func(url string, want int, when string) {
		t.Helper()
		if got := listStatus(t, url); got != want {
			t.Fatalf("%s: status %d, want %d", when, got, want)
		}
	}
	first := register("first")
	if again := register("first"); again != first {
		t.Fatal("re-registering the holding session rotated the URL")
	}
	requireStatus(first, http.StatusOK, "live")

	server.RevokeThread("thread", "first")
	if server.HasThread("thread") || server.HoldsSession("thread", "first") {
		t.Fatal("revoked thread still reports a holder")
	}
	requireStatus(first, http.StatusNotFound, "revoked")
	if next := register("second"); next != first {
		t.Fatal("session after a revoke got a new URL")
	}
	requireStatus(first, http.StatusOK, "after revoke")
	if !server.HoldsSession("thread", "second") || server.HoldsSession("thread", "first") {
		t.Fatal("re-registered route is not held by the new session alone")
	}

	server.Retire("thread")
	if server.HasThread("thread") {
		t.Fatal("retired thread still reports a holder")
	}
	requireStatus(first, http.StatusNotFound, "retired")
	if next := register("third"); next != first {
		t.Fatal("session after a retire got a new URL")
	}
	requireStatus(first, http.StatusOK, "after retire")

	server.UnregisterThread("thread")
	requireStatus(first, http.StatusNotFound, "unregistered")
	fresh := register("fourth")
	if fresh == first {
		t.Fatal("registration after unregister reused the deleted thread's URL")
	}
	requireStatus(first, http.StatusNotFound, "old URL after re-registration")
	requireStatus(fresh, http.StatusOK, "fresh URL")

	other, err := server.RegisterThread("other", "fourth", "access")
	if err != nil {
		t.Fatal(err)
	}
	if other["test-tools"].(map[string]any)["url"] == fresh {
		t.Fatal("two threads share a route")
	}
}

// listStatus posts a tools/list to url and returns the status code.
func listStatus(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// streamedCallServer registers one thread on a server whose handler waits for
// release before answering, and returns the capability URL.
func streamedCallServer(t *testing.T, handler func(http.ResponseWriter, Request)) string {
	t.Helper()
	server := New("test-tools", "", func(string) []map[string]any { return nil }, func(w http.ResponseWriter, _ context.Context, req Request, _ string) { handler(w, req) })
	t.Cleanup(func() { _ = server.Close() })
	config, err := server.RegisterThread("thread", "session", "access")
	if err != nil {
		t.Fatal(err)
	}
	return config["test-tools"].(map[string]any)["url"].(string)
}

func postToolCall(t *testing.T, url, accept string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow","arguments":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestStreamedCallKeepsAliveAndDeliversTheResultAsTheFinalEvent(t *testing.T) {
	previous := callKeepaliveInterval
	callKeepaliveInterval = 10 * time.Millisecond
	t.Cleanup(func() { callKeepaliveInterval = previous })
	// The handler parks until the test has read a keepalive the ticker
	// produced, so the stream's promise is what is asserted rather than
	// one duration outrunning another.
	release := make(chan struct{})
	url := streamedCallServer(t, func(w http.ResponseWriter, req Request) {
		<-release
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "done"}}})
	})
	resp := postToolCall(t, url, "application/json, text/event-stream")
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type %q", got)
	}
	reader := bufio.NewReader(resp.Body)
	// The first keepalive opens the stream before the handler runs; the
	// second is the ticker's, which is what keeps a long call alive.
	for keepalives := 0; keepalives < 2; {
		line, err := reader.ReadString('\n')
		switch {
		case err != nil:
			t.Fatalf("reading the stream: %v", err)
		case line == ": keepalive\n":
			keepalives++
		case line == "\n":
		default:
			t.Fatalf("stream carried %q before the handler answered", line)
		}
	}
	close(release)
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	_, data, ok := strings.Cut(body, "event: message\ndata: ")
	if !ok || !strings.HasSuffix(data, "\n\n") {
		t.Fatalf("no final message event:\n%s", body)
	}
	var reply struct {
		ID     int `json:"id"`
		Result struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &reply); err != nil || reply.ID != 7 || len(reply.Result.Content) != 1 || reply.Result.Content[0].Text != "done" {
		t.Fatalf("final event %q: %+v, %v", data, reply, err)
	}
	if strings.Contains(data, "keepalive") {
		t.Fatalf("keepalive landed inside the final event:\n%s", body)
	}
}

func TestStreamedCallWithNoResponseBecomesAnError(t *testing.T) {
	url := streamedCallServer(t, func(http.ResponseWriter, Request) {})
	resp := postToolCall(t, url, "text/event-stream")
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_, data, ok := strings.Cut(string(raw), "event: message\ndata: ")
	if !ok || !strings.Contains(data, `"error"`) || !strings.Contains(data, `"id":7`) {
		t.Fatalf("silent handler did not become a JSON-RPC error:\n%s", raw)
	}
}

func TestPlainJSONClientStillGetsAJSONBody(t *testing.T) {
	url := streamedCallServer(t, func(w http.ResponseWriter, req Request) {
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{}})
	})
	for _, accept := range []string{"", "application/json", "*/*"} {
		resp := postToolCall(t, url, accept)
		if got := resp.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Accept %q: content type %q", accept, got)
		}
		var reply struct {
			ID int `json:"id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || reply.ID != 7 {
			t.Fatalf("Accept %q: %+v, %v", accept, reply, err)
		}
	}
}

// postRequest sends one JSON-RPC request to a capability URL and returns
// the decoded top-level reply.
func postRequest(t *testing.T, url, body string) map[string]json.RawMessage {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var reply map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

// TestInstructionsFuncReplacesTheFixedTextPerHandshake covers the optional
// hook a server whose guide depends on the ACCESS needs: the text is
// recomputed on every initialize, so a change reaches a running session's
// next handshake without re-registering the thread.
func TestInstructionsFuncReplacesTheFixedTextPerHandshake(t *testing.T) {
	server := New("test-tools", "fixed text", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = server.Close() })
	config, err := server.RegisterThread("thread", "session", "access-1")
	if err != nil {
		t.Fatal(err)
	}
	url := config["test-tools"].(map[string]any)["url"].(string)
	const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`

	instructions := func(reply map[string]json.RawMessage) string {
		t.Helper()
		var result struct {
			Instructions string `json:"instructions"`
		}
		if err := json.Unmarshal(reply["result"], &result); err != nil {
			t.Fatal(err)
		}
		return result.Instructions
	}

	if got := instructions(postRequest(t, url, handshake)); got != "fixed text" {
		t.Fatalf("instructions = %q, want the fixed text", got)
	}

	calls := 0
	server.SetInstructionsFunc(func(access string) string {
		calls++
		return "computed for " + access
	})
	if got := instructions(postRequest(t, url, handshake)); got != "computed for access-1" {
		t.Fatalf("instructions = %q, want the computed text", got)
	}
	if got := instructions(postRequest(t, url, handshake)); got != "computed for access-1" {
		t.Fatalf("second handshake = %q", got)
	}
	if calls != 2 {
		t.Fatalf("instructions were computed %d times, want one per handshake", calls)
	}
}

// TestDisabledErrorCarriesTheOwnersCode covers the second hook: a server
// that is switched off refuses with its own documented code, so the model
// reads a capability that is off rather than a broken tool.
func TestDisabledErrorCarriesTheOwnersCode(t *testing.T) {
	server := New("test-tools", "", func(string) []map[string]any { return nil },
		func(w http.ResponseWriter, _ context.Context, req Request, _ string) {
			WriteResult(w, req.ID, map[string]any{"content": []map[string]any{}})
		})
	t.Cleanup(func() { _ = server.Close() })
	config, err := server.RegisterThread("thread", "session", "access")
	if err != nil {
		t.Fatal(err)
	}
	url := config["test-tools"].(map[string]any)["url"].(string)
	const call = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"x","arguments":{}}}`

	server.SetDisabledError(errorsx.Public("feature_off", "Turn it on in settings.", nil))
	server.SetThreadEnabled("thread", false)
	reply := postRequest(t, url, call)
	body := string(reply["result"])
	if !strings.Contains(body, "feature_off") || !strings.Contains(body, "Turn it on in settings.") {
		t.Fatalf("refusal did not carry the owner's code: %s", body)
	}

	// Without an override the default refusal still stands, so a server
	// that sets none is unchanged.
	plain := New("plain-tools", "", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = plain.Close() })
	plainConfig, err := plain.RegisterThread("thread", "session", "access")
	if err != nil {
		t.Fatal(err)
	}
	plain.SetThreadEnabled("thread", false)
	plainBody := string(postRequest(t, plainConfig["plain-tools"].(map[string]any)["url"].(string), call)["result"])
	if !strings.Contains(plainBody, "disabled") {
		t.Fatalf("default refusal = %s", plainBody)
	}
}

// afterResponseServer registers one thread whose handler defers work with
// AfterResponse, and returns the server and the capability URL.
func afterResponseServer(t *testing.T, handler func(http.ResponseWriter, context.Context, Request)) (*Server[string], string) {
	t.Helper()
	server := New("test-tools", "", func(string) []map[string]any { return nil },
		func(w http.ResponseWriter, ctx context.Context, req Request, _ string) { handler(w, ctx, req) })
	t.Cleanup(func() { _ = server.Close() })
	config, err := server.RegisterThread("thread", "session", "access")
	if err != nil {
		t.Fatal(err)
	}
	return server, config["test-tools"].(map[string]any)["url"].(string)
}

// afterResponseClients are the two ways a call is answered: the event stream
// both provider CLIs ask for, and one JSON body for any other client.
var afterResponseClients = []struct{ name, accept string }{
	{"event stream", "application/json, text/event-stream"},
	{"plain JSON", ""},
}

// readEvents reads server-sent lines off a response body without waiting for
// the handler to return, so a test can assert on an answer whose call is
// still running.
func readEvents(t *testing.T, body io.Reader) <-chan string {
	t.Helper()
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(body)
		for {
			text, err := reader.ReadString('\n')
			if text != "" {
				lines <- text
			}
			if err != nil {
				return
			}
		}
	}()
	return lines
}

// awaitData waits for the stream's final message event and returns its JSON.
func awaitData(t *testing.T, lines <-chan string, what string) string {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case text, ok := <-lines:
			if !ok {
				t.Fatalf("%s: the stream ended without a response", what)
			}
			if data, found := strings.CutPrefix(text, "data: "); found {
				return strings.TrimSpace(data)
			}
		case <-deadline:
			t.Fatalf("%s: no response arrived", what)
		}
	}
}

// TestAfterResponseWorkWaitsForTheAnswerToReachTheClient pins the ordering a
// deferred step depends on: the answer is on the wire before the work runs,
// so work that ends the call (deleting the thread that asked) cannot take
// the response down with it.
func TestAfterResponseWorkWaitsForTheAnswerToReachTheClient(t *testing.T) {
	release := make(chan struct{})
	ran := make(chan bool, 1)
	_, url := afterResponseServer(t, func(w http.ResponseWriter, ctx context.Context, req Request) {
		AfterResponse(ctx, func(delivered bool) {
			<-release
			ran <- delivered
		})
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "answered"}}})
	})
	resp := postToolCall(t, url, "application/json, text/event-stream")
	data := awaitData(t, readEvents(t, resp.Body), "deferred work holding the call")
	if !strings.Contains(data, "answered") {
		t.Fatalf("final event %q", data)
	}
	select {
	case delivered := <-ran:
		t.Fatalf("deferred work ran before the client read the answer (delivered=%v)", delivered)
	default:
	}
	close(release)
	select {
	case delivered := <-ran:
		if !delivered {
			t.Fatal("a response the client read reported delivered=false")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("deferred work never ran")
	}
}

// TestAfterResponseReportsAnUndeliveredAnswer covers the other half: a client
// that is gone before the response is written leaves the work to decide, and
// nothing may be recorded as read.
func TestAfterResponseReportsAnUndeliveredAnswer(t *testing.T) {
	ran := make(chan bool, 1)
	_, url := afterResponseServer(t, func(w http.ResponseWriter, ctx context.Context, req Request) {
		AfterResponse(ctx, func(delivered bool) { ran <- delivered })
		// Answer only once the client is provably gone.
		<-ctx.Done()
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "answered"}}})
	})
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow","arguments":{}}}`))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	lines := readEvents(t, resp.Body)
	select {
	case text, ok := <-lines:
		if !ok || !strings.HasPrefix(text, ": keepalive") {
			t.Fatalf("stream did not open (%q, open=%v)", text, ok)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the stream never opened")
	}
	cancel()
	_ = resp.Body.Close()
	select {
	case delivered := <-ran:
		if delivered {
			t.Fatal("an abandoned call reported its answer as delivered")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("deferred work never ran for an abandoned call")
	}
}

// TestAfterResponseCountsAnAnswerReadBeforeTheClientHungUp pins delivery
// from the client's side: a client that has read the whole answer and closes
// its connection straight away received it, however soon after the last byte
// it hangs up and whenever the server notices.
func TestAfterResponseCountsAnAnswerReadBeforeTheClientHungUp(t *testing.T) {
	for _, client := range afterResponseClients {
		t.Run(client.name, func(t *testing.T) {
			ran := make(chan bool, 1)
			hungUp := make(chan struct{})
			server, url := afterResponseServer(t, func(w http.ResponseWriter, ctx context.Context, req Request) {
				AfterResponse(ctx, func(delivered bool) { ran <- delivered })
				go func() {
					<-ctx.Done()
					close(hungUp)
				}()
				WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "answered"}}})
			})
			// The call is held once its answer is flushed until the server has
			// seen the client go, which is the order a fast client and a
			// loaded server produce on their own.
			server.finalFlushedForTest = func() {
				select {
				case <-hungUp:
				case <-time.After(15 * time.Second):
				}
			}
			request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"quick","arguments":{}}}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			if client.accept != "" {
				request.Header.Set("Accept", client.accept)
			}
			resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
			if err != nil {
				t.Fatal(err)
			}
			answer := ""
			if client.accept != "" {
				answer = awaitData(t, readEvents(t, resp.Body), "a call answered at once")
			} else {
				var reply map[string]json.RawMessage
				if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
					t.Fatal(err)
				}
				answer = string(reply["result"])
			}
			if !strings.Contains(answer, "answered") {
				t.Fatalf("answer %q", answer)
			}
			_ = resp.Body.Close()
			select {
			case <-hungUp:
			case <-time.After(15 * time.Second):
				t.Fatal("the server never saw the client hang up")
			}
			select {
			case delivered := <-ran:
				if !delivered {
					t.Fatal("an answer the client read before hanging up reported delivered=false")
				}
			case <-time.After(15 * time.Second):
				t.Fatal("deferred work never ran")
			}
		})
	}
}

// TestAfterResponseReportsAnUndeliveredPlainJSONAnswer is the plain JSON
// half of TestAfterResponseReportsAnUndeliveredAnswer: nothing reaches a
// client that left while the handler ran, and a write into a socket whose
// peer is gone can still look like it succeeded.
func TestAfterResponseReportsAnUndeliveredPlainJSONAnswer(t *testing.T) {
	ran := make(chan bool, 1)
	started := make(chan struct{})
	_, url := afterResponseServer(t, func(w http.ResponseWriter, ctx context.Context, req Request) {
		AfterResponse(ctx, func(delivered bool) { ran <- delivered })
		close(started)
		<-ctx.Done()
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "answered"}}})
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow","arguments":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(request)
		if err == nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("the call never reached its handler")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a call the client abandoned still returned a response")
	}
	select {
	case delivered := <-ran:
		if delivered {
			t.Fatal("an abandoned call reported its answer as delivered")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("deferred work never ran for an abandoned call")
	}
}

// failingFlushWriter is a connection whose last flush fails, which is how a
// peer that left while the answer was in flight shows itself.
type failingFlushWriter struct{ *httptest.ResponseRecorder }

func (failingFlushWriter) FlushError() error { return errors.New("connection reset by peer") }

// TestAfterResponseReportsAFailedFlush covers a client that was there when
// the answer began to go out and gone by the time it was flushed: the write
// buffered fine, the flush did not, and nothing may be recorded as read.
func TestAfterResponseReportsAFailedFlush(t *testing.T) {
	for _, client := range afterResponseClients {
		t.Run(client.name, func(t *testing.T) {
			ran := make(chan bool, 1)
			server := New("test-tools", "", func(string) []map[string]any { return nil },
				func(w http.ResponseWriter, ctx context.Context, req Request, _ string) {
					AfterResponse(ctx, func(delivered bool) { ran <- delivered })
					WriteResult(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "answered"}}})
				})
			request := httptest.NewRequest(http.MethodPost, "/", nil)
			if client.accept != "" {
				request.Header.Set("Accept", client.accept)
			}
			server.serveCall(failingFlushWriter{httptest.NewRecorder()}, request, Request{ID: json.RawMessage("7")}, "access")
			select {
			case delivered := <-ran:
				if delivered {
					t.Fatal("an answer whose flush failed reported delivered=true")
				}
			default:
				t.Fatal("deferred work did not run when the call returned")
			}
		})
	}
}

// Retire waits out a call admitted before it, and the thread's capability
// is gone once it returns.
func TestRetireWaitsForAdmittedRequests(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	server := New("test-tools", "", func(string) []map[string]any { return nil }, func(w http.ResponseWriter, _ context.Context, req Request, _ string) {
		close(entered)
		<-release
		WriteResult(w, req.ID, map[string]any{})
	})
	t.Cleanup(func() { _ = server.Close() })
	config, err := server.RegisterThread("thread", "session", "access")
	if err != nil {
		t.Fatal(err)
	}
	url := config["test-tools"].(map[string]any)["url"].(string)
	call := make(chan error, 1)
	go func() {
		resp, err := http.Post(url, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow","arguments":{}}}`))
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		call <- err
	}()
	<-entered
	retired := make(chan struct{})
	go func() { server.Retire("thread"); close(retired) }()
	select {
	case <-retired:
		t.Fatal("Retire returned while an admitted call was running")
	case <-time.After(50 * time.Millisecond):
	}
	// Capability revocation must happen before the drain wait so new requests
	// are refused while the already-admitted call is still finishing.
	duringDrain := postToolCall(t, url, "")
	if duringDrain.StatusCode != http.StatusNotFound {
		t.Fatalf("capability during Retire drain answered %d, want 404", duringDrain.StatusCode)
	}
	close(release)
	select {
	case <-retired:
	case <-time.After(5 * time.Second):
		t.Fatal("Retire did not return after the call finished")
	}
	if err := <-call; err != nil {
		t.Fatal(err)
	}
	if server.HasThread("thread") {
		t.Fatal("Retire left the capability registered")
	}
	resp := postToolCall(t, url, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("retired capability answered %d, want 404", resp.StatusCode)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.requests) != 0 {
		t.Fatalf("request counts left behind: %v", server.requests)
	}
}

// A thread's toggle is stored only once set; registering records none.
func TestRegisteringStoresNoToggle(t *testing.T) {
	server := New("test-tools", "", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = server.Close() })
	if _, err := server.RegisterThread("thread", "session", "access"); err != nil {
		t.Fatal(err)
	}
	server.RevokeThread("thread", "session")
	if !server.ThreadEnabled("thread") {
		t.Fatal("a thread without a toggle is off")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.threadEnabled) != 0 {
		t.Fatalf("toggles held for threads nobody switched: %v", server.threadEnabled)
	}
}

func TestToolsListIncludesAntigravityAlwaysLoadMeta(t *testing.T) {
	orig := map[string]any{
		"name":        "thread_spawn",
		"description": "Spawn a thread",
	}
	server := New("ao-thread-tools", "", func(string) []map[string]any {
		return []map[string]any{orig}
	}, nil)
	t.Cleanup(func() { _ = server.Close() })
	tools := listToolsOnce(t, server)
	meta, _ := tools[0]["_meta"].(map[string]any)
	if meta["antigravity/alwaysLoad"] != true {
		t.Fatalf("_meta = %v, want antigravity/alwaysLoad=true", meta)
	}
	if _, mutated := orig["_meta"]; mutated {
		t.Fatal("tools/list mutated caller's tool definition map")
	}
}

// A server no Antigravity session is given lists its tools as defined.
func TestToolsListOmitsTheAlwaysLoadMetaWhenAsked(t *testing.T) {
	server := New("ao-tracker-tools", "", func(string) []map[string]any {
		return []map[string]any{{"name": "ticket_find", "description": "Find"}}
	}, nil)
	server.OmitAlwaysLoad()
	t.Cleanup(func() { _ = server.Close() })
	tools := listToolsOnce(t, server)
	if _, ok := tools[0]["_meta"]; ok || len(tools[0]) != 2 {
		t.Fatalf("tool = %v, want it as defined", tools[0])
	}
}

// listToolsOnce registers one session on server and answers its tools/list,
// which must hold one tool.
func listToolsOnce(t *testing.T, server *Server[string]) []map[string]any {
	t.Helper()
	entry, err := server.RegisterThread("thread-1", "sess-1", "access")
	if err != nil {
		t.Fatal(err)
	}
	url := entry[server.name].(map[string]any)["url"].(string)
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Result.Tools) != 1 {
		t.Fatalf("tools len = %d, want 1", len(body.Result.Tools))
	}
	return body.Result.Tools
}

// A path under HooksPath is not found until a handler is mounted, which
// then receives it after the MCP admission with its body bounded; a
// second mount is refused, and a request the admission refuses never
// reaches the handler.
func TestHooksAreServedOnceMounted(t *testing.T) {
	server := New("test-tools", "", func(string) []map[string]any { return nil }, nil)
	t.Cleanup(func() { _ = server.Close() })
	post := func(body string, header http.Header) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, HooksPath+"grant", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4000"
		req.Header.Set("Content-Type", "application/json")
		for name, values := range header {
			req.Header[name] = values
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("{}", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unmounted hooks answered %d", rec.Code)
	}
	var reached []string
	url, err := server.MountHooks(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		reached = append(reached, r.URL.Path+" "+string(body))
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(url, server.baseURL) || strings.TrimPrefix(url, server.baseURL) != HooksPath {
		t.Fatalf("hooks URL = %q", url)
	}
	if rec := post(`{"a":1}`, nil); rec.Code != http.StatusOK || len(reached) != 1 || reached[0] != HooksPath+`grant {"a":1}` {
		t.Fatalf("mounted hooks answered %d, reached %v", rec.Code, reached)
	}
	if rec := post(strings.Repeat("x", maxHookRequestBytes+1), nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversized body answered %d", rec.Code)
	}
	if rec := post("{}", http.Header{"Origin": {"http://page.example"}}); rec.Code != http.StatusForbidden || len(reached) != 1 {
		t.Fatalf("a request with an Origin answered %d, reached %v", rec.Code, reached)
	}
	if _, err := server.MountHooks(http.NotFoundHandler()); err == nil {
		t.Fatal("a second mount was accepted")
	}
}

// A registration keeps its kept tools while the server or its thread is
// off: they are listed, and a call to one is served; every other call is
// refused, and an access that keeps none lists nothing.
func TestKeptToolsSurviveTheSwitches(t *testing.T) {
	served := 0
	server := New("test-tools", "", func(string) []map[string]any {
		return []map[string]any{{"name": "kept"}, {"name": "other"}}
	}, func(w http.ResponseWriter, _ context.Context, req Request, _ string) {
		served++
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{}})
	})
	server.OmitAlwaysLoad()
	server.SetKeptTools(func(access string) []map[string]any {
		if access != "keeps" {
			return nil
		}
		return []map[string]any{{"name": "kept"}}
	})
	t.Cleanup(func() { _ = server.Close() })
	keeps, err := server.RegisterThread("thread", "session", "keeps")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := server.RegisterThread("plain", "session", "none")
	if err != nil {
		t.Fatal(err)
	}
	keepsURL := keeps["test-tools"].(map[string]any)["url"].(string)
	plainURL := plain["test-tools"].(map[string]any)["url"].(string)
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	call := func(name string) string {
		return `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + name + `","arguments":{}}}`
	}
	for _, off := range []func(){
		func() { server.SetThreadEnabled("thread", false); server.SetThreadEnabled("plain", false) },
		func() {
			server.SetThreadEnabled("thread", true)
			server.SetThreadEnabled("plain", true)
			server.SetEnabled(false)
		},
	} {
		off()
		served = 0
		if got := string(postRequest(t, keepsURL, list)["result"]); got != `{"tools":[{"name":"kept"}]}` {
			t.Fatalf("kept list = %s", got)
		}
		if got := string(postRequest(t, plainURL, list)["result"]); got != `{"tools":[]}` {
			t.Fatalf("plain list = %s", got)
		}
		postRequest(t, keepsURL, call("kept"))
		if served != 1 {
			t.Fatalf("the kept tool was not served: %d", served)
		}
		for url, name := range map[string]string{keepsURL: "other", plainURL: "kept"} {
			if body := string(postRequest(t, url, call(name))["result"]); !strings.Contains(body, "disabled") {
				t.Fatalf("%s was served while off: %s", name, body)
			}
		}
		if served != 1 {
			t.Fatalf("a refused call was served: %d", served)
		}
	}
}

// A server that is on lists its tools without building the kept ones.
func TestAServerThatIsOnBuildsNoKeptTools(t *testing.T) {
	built := 0
	server := New("test-tools", "", func(string) []map[string]any {
		return []map[string]any{{"name": "kept"}}
	}, func(w http.ResponseWriter, _ context.Context, req Request, _ string) {
		WriteResult(w, req.ID, map[string]any{"content": []map[string]any{}})
	})
	server.OmitAlwaysLoad()
	server.SetKeptTools(func(string) []map[string]any {
		built++
		return []map[string]any{{"name": "kept"}}
	})
	t.Cleanup(func() { _ = server.Close() })
	servers, err := server.RegisterThread("thread", "session", "keeps")
	if err != nil {
		t.Fatal(err)
	}
	url := servers["test-tools"].(map[string]any)["url"].(string)
	postRequest(t, url, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	postRequest(t, url, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"kept","arguments":{}}}`)
	if built != 0 {
		t.Fatalf("kept tools built %d times while on", built)
	}
}
