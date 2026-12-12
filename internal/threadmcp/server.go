// Package threadmcp owns the thread-scoped HTTP transport shared by built-in MCP tools.
package threadmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/loopback"
	"agent-overflow/internal/workgroup"
	"github.com/google/uuid"
)

const mcpProtocolVersion = "2025-03-26"

// A 1 MiB script can expand sixfold in JSON (for example HTML escapes).
// Tool argument validation still enforces the smaller decoded limits.
const maxMCPRequestBytes = 8 << 20

type Server[T any] struct {
	name         string
	instructions string
	// instructionsFunc, when set, replaces the fixed instructions string on
	// every initialize. A server whose instructions depend on state the
	// caller recomputes per handshake (ao-thread-tools follows the paired
	// computer list) sets it; the others keep passing a constant.
	instructionsFunc func(T) string
	// disabledErr is the refusal a tools/call gets while this server or
	// this thread is switched off. Nil means the generic uncoded message;
	// a server with a documented refusal code supplies its own.
	disabledErr error
	// omitAlwaysLoad drops Antigravity's always-load marker from tools/list,
	// for a server no Antigravity session is given.
	omitAlwaysLoad bool
	tools          func(T) []map[string]any
	// kept, when set, is the tools an access keeps while the server or its
	// thread is off: listed and callable whatever the switches say.
	kept    func(T) []map[string]any
	call    func(http.ResponseWriter, context.Context, Request, T)
	enabled atomic.Bool

	mu       sync.Mutex
	closed   bool
	server   *http.Server
	listener net.Listener
	// serving runs the listener's Serve; Close joins it after Shutdown.
	serving workgroup.Group
	// serveErr is Serve's failure other than the shutdown it expects.
	serveErr      error
	baseURL       string
	threadToToken map[string]string
	capabilities  map[string]capability[T]
	threadEnabled map[string]bool
	// hooks serves HooksPath once MountHooks mounted it; nil until then,
	// and every request under the path is not found.
	hooks http.Handler
	// requests counts each thread's admitted requests still running; an
	// entry exists only while its count is positive. requestsDone is
	// broadcast on mu when a count reaches zero.
	requests     map[string]int
	requestsDone sync.Cond
	// finalFlushedForTest, when set, runs after a call's response has been
	// flushed and before its after-response work, so a test can hold the
	// call there while the client reads the answer and hangs up.
	finalFlushedForTest func()
}

// capability is what one token grants: the thread it acts for, the provider
// session it was issued to, and the caller's access value.
type capability[T any] struct {
	threadID, session string
	access            T
}

func New[T any](name, instructions string, tools func(T) []map[string]any, call func(http.ResponseWriter, context.Context, Request, T)) *Server[T] {
	s := &Server[T]{name: name, instructions: instructions, tools: tools, call: call, threadToToken: make(map[string]string), capabilities: make(map[string]capability[T]), threadEnabled: make(map[string]bool), requests: make(map[string]int)}
	s.requestsDone.L = &s.mu
	s.enabled.Store(true)
	return s
}

func (s *Server[T]) SetEnabled(enabled bool) { s.enabled.Store(enabled) }

// SetInstructionsFunc makes the initialize instructions a function of the
// calling thread's access value. Call it before the first registration; it is
// not safe to change once threads are serving.
func (s *Server[T]) SetInstructionsFunc(fn func(T) string) { s.instructionsFunc = fn }

// SetDisabledError names the error a tools/call is refused with while the
// server or the thread is off, so a documented public code reaches the model
// instead of the generic message. Call it before the first registration.
func (s *Server[T]) SetDisabledError(err error) { s.disabledErr = err }

// SetKeptTools names, per access value, the tools a registration keeps
// while the server or its thread is off: tools/list lists them, and
// tools/call serves a call to one of them, instead of refusing. Call it
// before the first registration.
func (s *Server[T]) SetKeptTools(kept func(T) []map[string]any) { s.kept = kept }

// keptTools are access's kept tools; nil when it keeps none.
func (s *Server[T]) keptTools(access T) []map[string]any {
	if s.kept == nil {
		return nil
	}
	return s.kept(access)
}

// keepsTool reports whether access keeps the tool params calls. An access
// that keeps none decodes nothing.
func (s *Server[T]) keepsTool(access T, params json.RawMessage) bool {
	kept := s.keptTools(access)
	if len(kept) == 0 {
		return false
	}
	call, err := DecodeToolCall(params)
	if err != nil {
		return false
	}
	for _, tool := range kept {
		if tool["name"] == call.Name {
			return true
		}
	}
	return false
}

// OmitAlwaysLoad lists the tools as the caller defines them, without
// Antigravity's always-load marker, for a server no Antigravity session is
// given. Call it before the first RegisterThread.
func (s *Server[T]) OmitAlwaysLoad() { s.omitAlwaysLoad = true }

// RegisterThread issues the thread's capability URL to one provider
// session, replacing any earlier session's grant. The URL is the thread's
// route for as long as the thread is registered: a session that follows a
// revoked or retired one gets the same URL, so a client that keys its tool
// names on the URL (agy fingerprints it) keeps them across idle reaps and
// restarts. While another session still holds the grant the route rotates,
// so the overlapping session's URL stops working at once.
func (s *Server[T]) RegisterThread(threadID, session string, access T) (map[string]any, error) {
	if strings.TrimSpace(threadID) == "" || session == "" {
		return nil, fmt.Errorf("MCP: thread and session are required")
	}
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("MCP server is closed")
	}
	token, granted, active := s.heldLocked(threadID)
	if token == "" || active && granted.session != session {
		delete(s.capabilities, token)
		token = uuid.NewString()
		s.threadToToken[threadID] = token
	}
	s.capabilities[token] = capability[T]{threadID: threadID, session: session, access: access}
	return map[string]any{s.name: map[string]any{"url": s.baseURL + "/mcp/" + token}}, nil
}

// HooksPath is where a handler MountHooks mounted is reached: a provider's
// hook command posts to a path under it.
const HooksPath = "/hooks/"

// maxHookRequestBytes bounds a hook request's body. A provider's hook
// input carries the model's last message, so the bound is generous.
const maxHookRequestBytes = 8 << 20

// MountHooks serves handler under HooksPath on the server's listener,
// starting the listener if it has not started, and returns the path's URL.
// A request passes the admission every MCP call passes (validMCPRequest)
// and has its body bounded before handler runs; handler authenticates it.
// One handler serves for the server's life: a second mount fails.
func (s *Server[T]) MountHooks(handler http.Handler) (string, error) {
	if err := s.ensureStarted(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", fmt.Errorf("MCP server is closed")
	}
	if s.hooks != nil {
		return "", fmt.Errorf("MCP: hooks are already mounted")
	}
	s.hooks = handler
	return s.baseURL + HooksPath, nil
}

// UnregisterThread revokes the thread's capability, whichever session holds
// it, and forgets the thread's route and toggle, so a later registration of
// the same id never reuses a deleted thread's URL. Requests already admitted
// keep running; Retire is the revocation that waits for them.
func (s *Server[T]) UnregisterThread(threadID string) {
	s.mu.Lock()
	delete(s.capabilities, s.threadToToken[threadID])
	delete(s.threadToToken, threadID)
	delete(s.threadEnabled, threadID)
	s.mu.Unlock()
}

// RevokeThread revokes the thread's capability if session holds it, so a
// late teardown of an old session never revokes its replacement. The route
// and the thread toggle survive for the next session; UnregisterThread
// forgets both.
func (s *Server[T]) RevokeThread(threadID, session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token, granted, active := s.heldLocked(threadID); active && granted.session == session {
		delete(s.capabilities, token)
	}
}

// Retire revokes the thread's capability, whichever session holds it, and
// returns once no request admitted under any of the thread's capabilities
// is still running. The caller keeps the thread from registering again
// until it has released what those requests used; a new capability would
// admit requests Retire does not refuse. The route and toggle are kept.
func (s *Server[T]) Retire(threadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.capabilities, s.threadToToken[threadID])
	for s.requests[threadID] > 0 {
		s.requestsDone.Wait()
	}
}

// heldLocked returns the thread's route token and, when a session currently
// holds it, that session's capability.
func (s *Server[T]) heldLocked(threadID string) (token string, granted capability[T], active bool) {
	token = s.threadToToken[threadID]
	granted, active = s.capabilities[token]
	return token, granted, active
}

// Access is the access value of the thread's live registration; false
// when the thread holds none.
func (s *Server[T]) Access(threadID string) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, granted, active := s.heldLocked(threadID)
	return granted.access, active
}

func (s *Server[T]) SetThreadEnabled(threadID string, enabled bool) {
	s.mu.Lock()
	s.threadEnabled[strings.TrimSpace(threadID)] = enabled
	s.mu.Unlock()
}

func (s *Server[T]) ThreadEnabled(threadID string) bool {
	s.mu.Lock()
	enabled, ok := s.threadEnabled[strings.TrimSpace(threadID)]
	s.mu.Unlock()
	return !ok || enabled
}

// HoldsSession reports whether session holds the thread's capability: it
// was registered for that session and not revoked or replaced since.
func (s *Server[T]) HoldsSession(threadID, session string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, granted, active := s.heldLocked(threadID)
	return active && session != "" && granted.session == session
}

// HasThread reports whether some session currently holds the thread's
// capability. A revoked or retired thread keeps its route but reports false.
func (s *Server[T]) HasThread(threadID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, active := s.heldLocked(threadID)
	return active
}

func (s *Server[T]) Close() error {
	s.mu.Lock()
	s.closed = true
	server, listener := s.server, s.listener
	s.server, s.listener, s.baseURL = nil, nil, ""
	s.threadToToken = make(map[string]string)
	s.capabilities = make(map[string]capability[T])
	s.threadEnabled = make(map[string]bool)
	s.mu.Unlock()
	if server != nil {
		// Root: Close takes no context from its callers; the timeout alone
		// bounds how long open calls may drain.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := server.Shutdown(ctx)
		s.serving.Close()
		s.mu.Lock()
		err = errors.Join(err, s.serveErr)
		s.mu.Unlock()
		return err
	}
	if listener != nil {
		return listener.Close()
	}
	return nil
}

// ensureStarted binds the loopback listener on first thread
// registration. It cannot defer the bind until a tool is called: the
// endpoint URL rides the provider CLI's argv at spawn, so the listener
// has to exist before the process starts.
func (s *Server[T]) ensureStarted() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("MCP server is closed")
	}
	if s.server != nil {
		return nil
	}
	listener, err := loopback.ListenEphemeral()
	if err != nil {
		return fmt.Errorf("MCP: listen: %w", err)
	}
	server := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 35 * time.Second, WriteTimeout: 35 * time.Minute, IdleTimeout: 60 * time.Second}
	s.server, s.listener = server, listener
	s.baseURL = "http://" + listener.Addr().String()
	// ensureStarted holds mu and found the server open, so Close has not
	// stopped the group yet.
	s.serving.Go(func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			s.mu.Lock()
			s.serveErr = fmt.Errorf("MCP: serve: %w", err)
			s.mu.Unlock()
		}
	})
	return nil
}

func (s *Server[T]) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// An OPTIONS preflight lands here too, and answering it with 405
		// and no CORS headers is what the content-type check below relies
		// on: the browser stops before it sends the real request.
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !validMCPRequest(w, r) {
		return
	}
	if strings.HasPrefix(r.URL.Path, HooksPath) {
		s.mu.Lock()
		hooks := s.hooks
		s.mu.Unlock()
		if hooks == nil {
			http.NotFound(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxHookRequestBytes)
		hooks.ServeHTTP(w, r)
		return
	}
	threadID, access, done, ok := s.admit(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	defer done()
	// The server closes the request body after the handler returns.
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPRequestBytes)
	var req Request
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		WriteError(w, req.ID, http.StatusBadRequest, -32700, "invalid JSON")
		return
	}
	if err := ensureJSONEOF(decoder); err != nil {
		WriteError(w, req.ID, http.StatusBadRequest, -32700, "invalid JSON")
		return
	}
	switch req.Method {
	case "initialize":
		WriteResult(w, req.ID, map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": s.name, "version": "1.0.0"}, "instructions": s.instructionsFor(access)})
	case "notifications/initialized":
		w.WriteHeader(http.StatusNoContent)
	case "tools/list":
		tools := []map[string]any{}
		var available []map[string]any
		if s.enabled.Load() && s.ThreadEnabled(threadID) {
			available = s.tools(access)
		} else {
			available = s.keptTools(access)
		}
		if available != nil {
			tools = available
			if !s.omitAlwaysLoad {
				tools = withAlwaysLoadMeta(available)
			}
		}
		WriteResult(w, req.ID, map[string]any{"tools": tools})
	case "tools/call":
		if (!s.enabled.Load() || !s.ThreadEnabled(threadID)) && !s.keepsTool(access, req.Params) {
			WriteToolError(w, req.ID, s.disabledError())
			return
		}
		s.serveCall(w, r, req, access)
	default:
		WriteError(w, req.ID, http.StatusOK, -32601, "method not found")
	}
}

func (s *Server[T]) instructionsFor(access T) string {
	if s.instructionsFunc != nil {
		return s.instructionsFunc(access)
	}
	return s.instructions
}

func (s *Server[T]) disabledError() error {
	if s.disabledErr != nil {
		return s.disabledErr
	}
	return fmt.Errorf("MCP tools are disabled")
}

// withAlwaysLoadMeta clones tool definitions and attaches Antigravity's
// documented `_meta: {"antigravity/alwaysLoad": true}` extension so agy loads
// AO's built-in tools directly instead of deferring/omitting larger schemas.
func withAlwaysLoadMeta(tools []map[string]any) []map[string]any {
	out := make([]map[string]any, len(tools))
	for i, tool := range tools {
		cloned := make(map[string]any, len(tool)+1)
		for k, v := range tool {
			cloned[k] = v
		}
		meta := map[string]any{"antigravity/alwaysLoad": true}
		if existing, ok := tool["_meta"].(map[string]any); ok {
			for k, v := range existing {
				meta[k] = v
			}
			meta["antigravity/alwaysLoad"] = true
		}
		cloned["_meta"] = meta
		out[i] = cloned
	}
	return out
}

// callKeepaliveInterval paces the comment lines a streamed call emits while
// its handler runs. Claude Code's HTTP client abandons a call whose response
// has not started after six minutes, whatever timeouts its configuration
// names (verified 2026-09-19, claude 2.1.261, with the server `timeout`,
// MCP_TOOL_TIMEOUT and CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT all raised); a
// response that is already streaming with a comment every fifteen seconds
// survives the full call ceiling. Codex reads the same stream.
var callKeepaliveInterval = 15 * time.Second

// serveCall runs the tool handler. A client that accepts text/event-stream
// (both provider CLIs do) gets the response as one event stream: headers and
// a keepalive comment before the handler starts, a comment every
// callKeepaliveInterval while it runs, and the JSON-RPC response the handler
// wrote as the final message event. Any other client gets the handler's JSON
// body unchanged.
//
// Work the handler deferred with AfterResponse runs here, after the last
// byte of the response has been written and flushed. On the streamed path
// the handler's body reaches the socket in finish and not before, so a
// handler that ran its own after-response work inline would run it while
// its answer was still in a buffer. The response counts as delivered when
// the client was still connected as each part of it began to go out and
// every write and the flush succeeded. The context is not read afterwards: a
// client that hangs up once it holds the answer has received it, and the
// server can notice that hang-up before this line runs.
func (s *Server[T]) serveCall(w http.ResponseWriter, r *http.Request, req Request, access T) {
	ctx, hook := withAfterResponse(r.Context())
	flusher, ok := w.(http.Flusher)
	if !ok || !acceptsEventStream(r.Header.Get("Accept")) {
		tracked := &trackedWriter{ResponseWriter: w, ctx: r.Context()}
		s.call(tracked, ctx, req, access)
		if ok {
			tracked.note(http.NewResponseController(w).Flush())
		}
		if s.finalFlushedForTest != nil {
			s.finalFlushedForTest()
		}
		hook.run(tracked.err == nil)
		return
	}
	stream := newCallStream(r.Context(), w, flusher)
	s.call(stream, ctx, req, access)
	err := stream.finish(req.ID)
	if s.finalFlushedForTest != nil {
		s.finalFlushedForTest()
	}
	hook.run(err == nil)
}

// trackedWriter remembers whether the response went out to a client that was
// still there. A client gone before a write begins cannot hold what that
// write carries, so the request context is read as each write begins. net/http
// buffers, and a write into a socket whose peer has just left can succeed, so
// a write or flush error is the other half of what this side can observe.
type trackedWriter struct {
	http.ResponseWriter
	ctx context.Context
	err error
}

func (t *trackedWriter) Write(p []byte) (int, error) {
	t.note(t.ctx.Err())
	n, err := t.ResponseWriter.Write(p)
	t.note(err)
	return n, err
}

// note keeps the first failure.
func (t *trackedWriter) note(err error) {
	if err != nil && t.err == nil {
		t.err = err
	}
}

// afterResponse collects the work one call deferred until its response has
// been written.
type afterResponse struct {
	mu  sync.Mutex
	fns []func(bool)
}

type afterResponseKey struct{}

// withAfterResponse arms a call context to collect after-response work.
func withAfterResponse(ctx context.Context) (context.Context, *afterResponse) {
	hook := &afterResponse{}
	return context.WithValue(ctx, afterResponseKey{}, hook), hook
}

// AfterResponse registers work to run once this call's response has left the
// transport, in registration order.
//
// The hook is told whether the response was delivered: false means the final
// write failed or the client was already gone, so nothing may be recorded as
// read by a model that never received it. Outside a call, where there is no
// response to wait for, the work runs immediately and reports delivered,
// because deferring it would drop it.
func AfterResponse(ctx context.Context, fn func(delivered bool)) {
	if hook, ok := ctx.Value(afterResponseKey{}).(*afterResponse); ok {
		hook.add(fn)
		return
	}
	fn(true)
}

func (a *afterResponse) add(fn func(bool)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fns = append(a.fns, fn)
}

func (a *afterResponse) run(delivered bool) {
	a.mu.Lock()
	fns := a.fns
	a.fns = nil
	a.mu.Unlock()
	for _, fn := range fns {
		fn(delivered)
	}
}

// acceptsEventStream reports whether an Accept header lists
// text/event-stream. Both provider clients send it beside application/json;
// a wildcard alone does not opt in, so a plain JSON client keeps JSON.
func acceptsEventStream(accept string) bool {
	for _, item := range strings.Split(accept, ",") {
		mediaType, _, _ := strings.Cut(item, ";")
		if strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
			return true
		}
	}
	return false
}

// callStream is the ResponseWriter a streamed tools/call handler writes to.
// The handler's status and headers are irrelevant once the stream has
// started (every handler answers 200 with a JSON-RPC body); its body is
// buffered and sent as the final event. Writes to the underlying connection
// are serialized so a keepalive never lands inside the final event.
type callStream struct {
	ctx     context.Context
	w       http.ResponseWriter
	flusher http.Flusher
	header  http.Header
	body    bytes.Buffer
	mu      sync.Mutex
	stop    chan struct{}
	// keepalives runs the keepalive loop; finish joins it.
	keepalives workgroup.Group
}

func newCallStream(ctx context.Context, w http.ResponseWriter, flusher http.Flusher) *callStream {
	c := &callStream{ctx: ctx, w: w, flusher: flusher, header: make(http.Header), stop: make(chan struct{})}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	c.keepalive()
	c.keepalives.Go(c.run) // A new group admits its first member.
	return c
}

func (c *callStream) run() {
	ticker := time.NewTicker(callKeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-c.ctx.Done():
			// The client is gone; the handler still runs to completion
			// under its own context and finish writes into the void.
			return
		case <-ticker.C:
			c.keepalive()
		}
	}
}

func (c *callStream) keepalive() {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.WriteString(c.w, ": keepalive\n\n")
	c.flusher.Flush()
}

func (c *callStream) Header() http.Header { return c.header }

func (c *callStream) WriteHeader(int) {}

func (c *callStream) Write(p []byte) (int, error) { return c.body.Write(p) }

// finish stops the keepalives and sends the buffered response as the final
// event. A handler that wrote nothing would leave the client waiting for a
// reply that never comes, so that becomes a JSON-RPC error instead.
//
// It reports a client that was gone before the event began, or the first
// write or flush failure, which is what tells the caller the response never
// reached the client. A client that hangs up after the event has gone out
// may already hold it, so the context is read only before the first byte.
func (c *callStream) finish(id json.RawMessage) error {
	close(c.stop)
	c.keepalives.Wait()
	body := bytes.TrimSpace(c.body.Bytes())
	if len(body) == 0 {
		body, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": "tool produced no response"}})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	failure := c.ctx.Err()
	send := func(_ int, err error) {
		if err != nil && failure == nil {
			failure = err
		}
	}
	send(io.WriteString(c.w, "event: message\n"))
	// One `data:` line per line of the body, written straight out of the
	// buffer: a result is megabytes of JSON and splitting it would hold a
	// second copy of every line at once.
	for rest := body; ; {
		line, remainder, more := bytes.Cut(rest, []byte("\n"))
		send(io.WriteString(c.w, "data: "))
		send(c.w.Write(line))
		send(io.WriteString(c.w, "\n"))
		if !more {
			break
		}
		rest = remainder
	}
	send(io.WriteString(c.w, "\n"))
	send(0, http.NewResponseController(c.w).Flush())
	return failure
}

// validMCPRequest applies the request checks every request clears before
// any method dispatch — initialize, notifications, tools/list and
// tools/call alike — and writes the refusal itself when one fails.
//
// The only client of this endpoint is a provider CLI
// this app spawned, which pins what a genuine request looks like: it
// arrives from a loopback peer, carries no Origin, and declares JSON.
// Both real clients match (verified 2026-08-30): Claude Code's HTTP
// transport and the Codex app-server's rmcp adapter each set
// `content-type: application/json` on every POST and neither sets Origin
// — Codex goes further and rejects a user-configured Origin header
// outright (codex-rs/rmcp-client/src/http_headers.rs).
//
// The per-thread UUID in the path is the only other credential, and it
// rides provider argv, so it is readable by any process of the same
// user. Same-user is already the trust boundary; these checks are what
// keeps a document in a browser — which is not the same user's
// process — from reaching the endpoint.
func validMCPRequest(w http.ResponseWriter, r *http.Request) bool {
	// Peer verification off the accepting socket, matching the claudetui
	// gateway's check (isLoopback, internal/provider/claudetui/hookrelay.go
	// — that copy also accepts the literal "localhost", which an accepted
	// connection's RemoteAddr never carries). Go fills RemoteAddr from the
	// accepted socket, so a request header cannot set it.
	if !loopback.PeerAddress(r.RemoteAddr) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	// A local process sends no Origin. A document always sends one on a
	// POST, cross-origin or same-origin, so refusing the header refuses
	// the page without touching the provider CLI.
	if r.Header.Get("Origin") != "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	// Requiring JSON before the body is decoded is more than hygiene. A
	// POST declaring text/plain is a CORS simple request: it is sent with
	// no preflight, so a page could invoke a tool the browser never asked
	// permission for — it could not read the reply, but the page
	// evaluation or workspace file read would already have run. JSON is
	// not a simple content type, so the browser must preflight first, and
	// the method check in handle refuses that preflight.
	if !jsonContentType(r.Header.Get("Content-Type")) {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

// jsonContentType reports whether a Content-Type header declares JSON.
// Parameters are allowed: both provider clients send the bare type, but
// a charset is legal and some MCP clients attach one.
func jsonContentType(value string) bool {
	mediaType, _, _ := strings.Cut(value, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "application/json")
}

// admit resolves a capability path and counts the request as running on its
// thread until done is called; Retire waits for that count.
func (s *Server[T]) admit(path string) (threadID string, access T, done func(), ok bool) {
	token, found := strings.CutPrefix(path, "/mcp/")
	if !found || token == "" || strings.Contains(token, "/") {
		return "", access, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	granted, ok := s.capabilities[token]
	if !ok {
		return "", access, nil, false
	}
	threadID, access = granted.threadID, granted.access
	s.requests[threadID]++
	return threadID, access, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.requests[threadID]--; s.requests[threadID] == 0 {
			delete(s.requests, threadID)
			s.requestsDone.Broadcast()
		}
	}, true
}

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type ToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	// Meta is the call's params._meta as the client sent it, opaque here:
	// a provider package reads its own keys from it (the caller's identity,
	// such as provider.ToolCaller). Nil when the call carries none.
	Meta json.RawMessage `json:"_meta,omitempty"`
}

// MCP envelopes may carry client metadata and protocol extensions. Only the
// tool's arguments use the closed schema mcpargs.Decode enforces.
func DecodeToolCall(raw json.RawMessage) (ToolCall, error) {
	var call ToolCall
	if err := json.Unmarshal(raw, &call); err != nil || call.Name == "" {
		return ToolCall{}, fmt.Errorf("invalid tools/call params")
	}
	return call, nil
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err == io.EOF {
		return nil
	}
	return fmt.Errorf("extra JSON value")
}

func WriteResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeRPC(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}
func WriteError(w http.ResponseWriter, id json.RawMessage, status, code int, message string) {
	writeRPC(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}
func writeRPC(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func WriteToolError(w http.ResponseWriter, id json.RawMessage, err error) {
	message := err.Error()
	if code, safe, ok := errorsx.PublicDetails(err); ok {
		message = "[" + code + "] " + safe
	}
	WriteResult(w, id, map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": message}}})
}
func WriteToolJSON(w http.ResponseWriter, id json.RawMessage, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		WriteToolError(w, id, err)
		return
	}
	WriteResult(w, id, map[string]any{"content": []map[string]any{{"type": "text", "text": string(data)}}})
}
