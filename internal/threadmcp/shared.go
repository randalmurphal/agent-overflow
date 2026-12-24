package threadmcp

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"agent-overflow/internal/errorsx"
)

// SharedPath is the one path every shared endpoint answers on. The path is
// no secret; the bearer header says which endpoint a request is for.
const SharedPath = "/shared"

// CallResolver says which session makes a tools/call on a shared endpoint.
type CallResolver interface {
	// Mark is read when a call arrives, before its body.
	Mark() uint64
	// Resolve returns the thread and session that made the call with these
	// params. It refuses a call it cannot place, and one whose session took
	// the caller over after mark.
	Resolve(params json.RawMessage, mark uint64) (threadID, session string, err error)
	// Live reports whether session is still the thread's running one. It is
	// read once the call holds the session's grant.
	Live(threadID, session string) bool
}

// SharedEndpoint is one MCP server as a provider process that connects to a
// server once, for all its sessions, is given it. Its configuration and its
// tool list never change. Listing the tools is open to whoever holds the
// bearer secret and names no thread; a tools/call runs as the session the
// resolver names, which must hold a grant on this endpoint (ShareThread).
type SharedEndpoint struct {
	url, secret string
	// tools is the marshaled tools/list result.
	tools   json.RawMessage
	callers CallResolver
}

// Config is the endpoint's MCP server configuration, equal on every call.
func (e *SharedEndpoint) Config() map[string]any {
	return map[string]any{"url": e.url, "headers": map[string]string{"Authorization": "Bearer " + e.secret}}
}

// errSharedCaller refuses a call no live session on the endpoint's process
// made. The cause is not told apart, to the model or in a log.
var errSharedCaller = errorsx.Public("mcp_session_inactive",
	"This call does not belong to an active Agent Overflow session that has these tools. Do not retry it.", nil)

// OpenShared opens an endpoint that lists tools and takes the calls callers
// places. The server's instructions are not stated on it: they can differ
// per session.
func (s *Server[T]) OpenShared(tools []map[string]any, callers CallResolver) (*SharedEndpoint, error) {
	if len(tools) == 0 || callers == nil {
		return nil, errors.New("MCP: a shared endpoint needs tools and a caller resolver")
	}
	if !s.omitAlwaysLoad {
		tools = withAlwaysLoadMeta(tools)
	}
	list, err := json.Marshal(map[string]any{"tools": tools})
	if err != nil {
		return nil, err
	}
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("MCP server is closed")
	}
	endpoint := &SharedEndpoint{url: s.baseURL + SharedPath, secret: rand.Text(), tools: list, callers: callers}
	s.shared[endpoint.secret] = endpoint
	return endpoint, nil
}

// CloseShared refuses every later request on endpoint. Calls already
// admitted keep running.
func (s *Server[T]) CloseShared(endpoint *SharedEndpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.shared, endpoint.secret)
}

// ShareThread moves the grant RegisterThread gave session from the thread's
// own URL, which stops answering, to endpoint. The grant is otherwise the
// same one: RevokeThread, Retire, UnregisterThread and the thread toggle
// apply to it.
func (s *Server[T]) ShareThread(threadID, session string, endpoint *SharedEndpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, granted, active := s.heldLocked(threadID)
	if !active || granted.session != session {
		return errors.New("MCP: the session does not hold the thread's grant")
	}
	if s.shared[endpoint.secret] != endpoint {
		return errors.New("MCP: the shared endpoint is closed")
	}
	granted.shared = endpoint
	s.capabilities[token] = granted
	return nil
}

// sharedEndpoint is the endpoint a request's bearer header opens, or nil.
func (s *Server[T]) sharedEndpoint(r *http.Request) *SharedEndpoint {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return nil
	}
	secret, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shared[secret]
}

// serveShared answers a request on SharedPath.
func (s *Server[T]) serveShared(w http.ResponseWriter, r *http.Request) {
	endpoint := s.sharedEndpoint(r)
	if endpoint == nil {
		http.NotFound(w, r)
		return
	}
	mark := endpoint.callers.Mark()
	req, ok := readRequest(w, r)
	if !ok {
		return
	}
	if s.answerSetup(w, req, nil) {
		return
	}
	switch req.Method {
	case "tools/list":
		WriteResult(w, req.ID, endpoint.tools)
	case "tools/call":
		s.serveSharedCall(w, r, req, endpoint, mark)
	default:
		writeUnknownMethod(w, req)
	}
}

// serveSharedCall runs a call as the session that made it. A session that
// ended or was replaced after the resolver named it is refused: its grant is
// gone, or it is no longer live once the call holds the grant.
func (s *Server[T]) serveSharedCall(w http.ResponseWriter, r *http.Request, req Request, endpoint *SharedEndpoint, mark uint64) {
	threadID, session, err := endpoint.callers.Resolve(req.Params, mark)
	if err != nil {
		WriteToolError(w, req.ID, errSharedCaller)
		return
	}
	access, done, ok := s.admitShared(endpoint, threadID, session)
	if !ok {
		WriteToolError(w, req.ID, errSharedCaller)
		return
	}
	defer done()
	if !endpoint.callers.Live(threadID, session) {
		WriteToolError(w, req.ID, errSharedCaller)
		return
	}
	s.answerCall(w, r, req, threadID, access)
}

// admitShared takes the grant session holds on endpoint and counts the call
// as running on its thread in the same step, so Retire waits for a call it
// did not refuse.
func (s *Server[T]) admitShared(endpoint *SharedEndpoint, threadID, session string) (access T, done func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, granted, active := s.heldLocked(threadID)
	if !active || session == "" || granted.session != session || granted.shared != endpoint {
		return access, nil, false
	}
	return granted.access, s.countRequestLocked(threadID), true
}
