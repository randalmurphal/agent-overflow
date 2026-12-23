package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/logging"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/workgroup"
)

const (
	defaultRequestTimeout = 30 * time.Second
	defaultCloseTimeout   = 5 * time.Second
)

// ConnConfig configures a multiplexed ACP subprocess connection.
type ConnConfig struct {
	Binary             string
	Args               []string
	WorkDir            string
	Env                provider.EnvInput
	EventLogger        *logging.Logger
	Reaper             procutil.Reaper
	ThreadID           string
	ProviderName       string
	ClientName         string
	ClientVersion      string
	ClientCapabilities ClientCapabilities
	RequestTimeout     time.Duration
	Flavor             Flavor
}

// ErrSessionBusy is returned by ReplayLoad when the requested native session
// ID is currently live or already being replayed on this Conn, so callers can
// fall back to an isolated one-shot connection without disturbing the live
// session.
var ErrSessionBusy = errors.New("acp: session is currently active on this connection")

const maxReplayCaptureBytes = 64 << 20 // 64 MiB byte budget per replay capture

type replayCapture struct {
	mu        sync.Mutex
	maxCount  int
	maxBytes  int64
	bytes     int64
	updates   []SessionUpdate
	truncated bool
	notify    chan struct{}
}

func estimateSessionUpdateBytes(u SessionUpdate) int64 {
	n := int64(len(u.SessionUpdate)+len(u.ToolCallID)+len(u.Title)+len(u.Name)+len(u.Kind)+len(u.Status)+len(u.CurrentModeID)+len(u.UpdatedAt)) +
		int64(len(u.Content)+len(u.Args)+len(u.RawInput)+len(u.RawOutput)+len(u.Meta)) + 128
	for _, loc := range u.Locations {
		n += int64(len(loc.Path)) + 16
	}
	for _, e := range u.Entries {
		n += int64(len(e.Content)+len(e.Priority)+len(e.Status)) + 32
	}
	for _, cmd := range u.AvailableCommands {
		n += int64(len(cmd.Name)+len(cmd.Description)) + 32
		if cmd.Input != nil {
			n += int64(len(cmd.Input.Hint)) + 16
		}
	}
	for _, opt := range u.ConfigOptions {
		n += int64(len(opt.ID)+len(opt.Name)+len(opt.Description)+len(opt.Category)+len(opt.Type)+len(opt.CurrentValue)) + 64
		for _, ch := range opt.Options {
			n += int64(len(ch.Value)+len(ch.Name)+len(ch.Description)) + 32
		}
	}
	return n
}

func (r *replayCapture) add(u SessionUpdate) {
	evBytes := estimateSessionUpdateBytes(u)
	r.mu.Lock()
	if (r.maxCount > 0 && len(r.updates) >= r.maxCount) ||
		(r.maxBytes > 0 && r.bytes+evBytes > r.maxBytes) {
		r.truncated = true
		r.mu.Unlock()
		return
	}
	r.updates = append(r.updates, u)
	r.bytes += evBytes
	ch := r.notify
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// UpdateCapture observes session/update notifications for one sessionId until
// Stop is called.
type UpdateCapture struct {
	conn      *Conn
	sessionID string
	cap       *replayCapture
}

// WaitFor blocks until an already-captured or newly arriving update matches
// pred, timeout elapses, or ctx is cancelled.
func (u *UpdateCapture) WaitFor(ctx context.Context, pred func(SessionUpdate) bool, timeout time.Duration) bool {
	if u == nil || u.cap == nil || pred == nil {
		return false
	}
	check := func() bool {
		u.cap.mu.Lock()
		defer u.cap.mu.Unlock()
		for _, upd := range u.cap.updates {
			if pred(upd) {
				return true
			}
		}
		return false
	}
	if check() {
		return true
	}
	if timeout <= 0 {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-u.cap.notify:
			if check() {
				return true
			}
		case <-timer.C:
			return check()
		case <-ctx.Done():
			return check()
		}
	}
}

// Stop unregisters the capture and returns all observed updates in order.
func (u *UpdateCapture) Stop() []SessionUpdate {
	if u == nil || u.conn == nil || u.cap == nil {
		return nil
	}
	u.conn.routesMu.Lock()
	if u.conn.replays[u.sessionID] == u.cap {
		delete(u.conn.replays, u.sessionID)
	}
	u.conn.routesMu.Unlock()
	u.cap.mu.Lock()
	out := append([]SessionUpdate(nil), u.cap.updates...)
	u.cap.mu.Unlock()
	return out
}

type pendingOpenEntry struct {
	mu        sync.Mutex
	sess      *Session
	abandoned bool
}

// Conn hosts one multiplexed ACP server subprocess and demultiplexes many
// Session conversations by sessionId. Implements provider.Connection.
type Conn struct {
	proc *provider.Process
	// procCancel ends the context the process was spawned with. Close calls
	// it only after proc.Close so the process gets its graceful stdin EOF,
	// SIGTERM, SIGKILL ladder instead of exec's immediate kill.
	procCancel context.CancelFunc
	// opCtx bounds every write and remote close the Conn makes on its own
	// and parents each Session's context. readLoop cancels it only after
	// every Session is marked closing, so a waiting prompt reports the lost
	// connection rather than a bare cancellation.
	opCtx    context.Context
	opCancel context.CancelFunc
	// workers runs the Conn's auxiliary goroutines. readLoop is not one: a
	// crash makes readLoop release pooled sessions, and the pool may call
	// Close on that same goroutine, so Close joins readLoop through
	// readDone.
	workers workgroup.Group

	binary         string
	providerName   string
	flavor         Flavor
	requestTimeout time.Duration

	caps        AgentCapabilities
	agentInfo   AgentInfo
	authMethods []AuthMethod

	nextID             atomic.Int64
	pendingMu          sync.Mutex
	pending            map[int64]chan json.RawMessage
	pendingSessionOpen map[int64]*pendingOpenEntry
	pendingOnResponse  map[int64]func(rawLine []byte)

	routesMu sync.Mutex
	sessions map[string]*Session
	replays  map[string]*replayCapture
	// lingering is the sessions the server may still run although nothing
	// here uses them (SessionLingers).
	lingering map[string]struct{}

	closing atomic.Bool
	// guardFailed is set once a session on the process ran a call its
	// access guard refuses (Session.ProcessGuardFailed).
	guardFailed           atomic.Bool
	closeOnce             sync.Once
	testWriteNotification func(ctx context.Context, method string, params any) error
	closeErr              error
	// done closes once every Session on the Conn has stopped; readDone
	// closes after they have also joined their workers and emitted their
	// teardown status.
	done     chan struct{}
	readDone chan struct{}
}

// newConn builds a Conn around proc whose operations live until parent ends
// or the connection tears down. It starts nothing.
func newConn(parent context.Context, proc *provider.Process) *Conn {
	opCtx, opCancel := context.WithCancel(parent)
	return &Conn{
		proc:               proc,
		procCancel:         func() {},
		opCtx:              opCtx,
		opCancel:           opCancel,
		requestTimeout:     defaultRequestTimeout,
		pending:            make(map[int64]chan json.RawMessage),
		pendingSessionOpen: make(map[int64]*pendingOpenEntry),
		pendingOnResponse:  make(map[int64]func(rawLine []byte)),
		sessions:           make(map[string]*Session),
		replays:            make(map[string]*replayCapture),
		lingering:          make(map[string]struct{}),
		done:               make(chan struct{}),
		readDone:           make(chan struct{}),
	}
}

var _ provider.Connection = (*Conn)(nil)

// Dial spawns an ACP subprocess, starts its readLoop, and completes the
// protocolVersion=1 initialize handshake. ctx bounds the handshake only; the
// Conn lives until Close or until the subprocess exits.
func Dial(ctx context.Context, cfg ConnConfig) (*Conn, error) {
	if ctx == nil {
		return nil, errors.New("acp: Dial requires a context")
	}
	binary := strings.TrimSpace(cfg.Binary)
	if binary == "" {
		return nil, errors.New("acp: binary path is required")
	}
	providerName := strings.TrimSpace(cfg.ProviderName)
	if providerName == "" {
		providerName = "acp"
	}
	clientName := strings.TrimSpace(cfg.ClientName)
	if clientName == "" {
		clientName = "agent-overflow"
	}
	clientVersion := strings.TrimSpace(cfg.ClientVersion)
	if clientVersion == "" {
		clientVersion = "1.0.0"
	}
	flavor := cfg.Flavor
	if flavor == nil {
		flavor = DefaultFlavor{Kind: provider.ProviderKind(providerName)}
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}

	lifetime := context.WithoutCancel(ctx)
	procCtx, procCancel := context.WithCancel(lifetime)
	proc, err := provider.Spawn(procCtx, provider.Watched(cfg.Reaper), provider.SpawnConfig{
		Binary:           binary,
		Args:             cfg.Args,
		Dir:              cfg.WorkDir,
		Env:              cfg.Env,
		EventLogger:      cfg.EventLogger,
		EventLogRedactor: redactOutboundACPFrame,
		ThreadID:         cfg.ThreadID,
		Provider:         providerName,
	})
	if err != nil {
		procCancel()
		return nil, fmt.Errorf("acp: spawn %s: %w", binary, err)
	}

	c := newConn(lifetime, proc)
	c.procCancel = procCancel
	c.binary = binary
	c.providerName = providerName
	c.flavor = flavor
	c.requestTimeout = timeout

	go c.readLoop()

	initParams := InitializeParams{
		ProtocolVersion:    ProtocolVersion,
		ClientCapabilities: cfg.ClientCapabilities,
		ClientInfo: ClientInfo{
			Name:    clientName,
			Version: clientVersion,
		},
	}
	rawInit, err := c.sendRequest(ctx, "initialize", initParams)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("acp: initialize: %w", err)
	}
	var initRes InitializeResult
	if err := json.Unmarshal(rawInit, &initRes); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("acp: decode initialize response: %w", err)
	}
	c.caps = initRes.AgentCapabilities
	c.agentInfo = initRes.AgentInfo
	c.authMethods = initRes.AuthMethods
	return c, nil
}

func (c *Conn) PID() int {
	if c == nil || c.proc == nil {
		return 0
	}
	return c.proc.PID()
}

// Done closes when the connection can no longer carry a request.
func (c *Conn) Done() <-chan struct{} {
	return c.done
}

// Exited closes once the agent process has exited.
func (c *Conn) Exited() <-chan struct{} {
	return c.proc.Done()
}

func (c *Conn) Binary() string                  { return c.binary }
func (c *Conn) Capabilities() AgentCapabilities { return c.caps }
func (c *Conn) AgentInfo() AgentInfo            { return c.agentInfo }
func (c *Conn) AuthMethods() []AuthMethod       { return append([]AuthMethod(nil), c.authMethods...) }

// Close shuts down the ACP subprocess, waits for readLoop teardown and joins
// the Conn's workers.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.closing.Store(true)
		c.workers.Stop()
		c.closeErr = c.proc.Close()
		c.procCancel()
		<-c.readDone
		c.opCancel()
		c.workers.Wait()
	})
	return c.closeErr
}

// Authenticate invokes the ACP authenticate RPC for methodID.
func (c *Conn) Authenticate(ctx context.Context, methodID string) error {
	_, err := c.sendRequest(ctx, "authenticate", map[string]any{"methodId": methodID})
	return err
}

// Logout invokes the ACP logout RPC.
func (c *Conn) Logout(ctx context.Context) error {
	_, err := c.sendRequest(ctx, "logout", map[string]any{})
	return err
}

// ListSessions calls session/list and filters client-side by cwd when non-empty
// (some ACP servers such as agy 1.5.13 ignore the server-side cwd filter).
func (c *Conn) ListSessions(ctx context.Context, cwd string) ([]SessionSummary, error) {
	params := SessionListParams{CWD: cwd}
	var all []SessionSummary
	seen := make(map[string]struct{})
	wantCWD := normalizeCleanPath(cwd)

	for range 32 {
		raw, err := c.sendRequest(ctx, "session/list", params)
		if err != nil {
			return nil, err
		}
		var res SessionListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("acp: decode session/list: %w", err)
		}
		for _, s := range res.Sessions {
			if s.SessionID == "" {
				continue
			}
			if _, dup := seen[s.SessionID]; dup {
				continue
			}
			seen[s.SessionID] = struct{}{}
			if wantCWD != "" && !pathsMatch(wantCWD, s.CWD) {
				continue
			}
			all = append(all, s)
		}
		if res.NextCursor == "" {
			return all, nil
		}
		params.Cursor = res.NextCursor
	}
	return nil, errors.New("acp: session/list exceeded 32 pagination pages without completing")
}

// ReplayResult holds the updates replayed by an agent during session/load.
type ReplayResult struct {
	SessionID string
	Updates   []SessionUpdate
	Truncated bool
	Open      SessionOpenResult
}

// ReplayLoad runs session/load to capture replayed history updates (bounded by
// maxUpdates and a 64 MiB byte budget) and immediately closes the loaded
// session on the agent. Returns ErrSessionBusy atomically if sessionId is live
// or already being replayed on this Conn.
func (c *Conn) ReplayLoad(ctx context.Context, params SessionLoadParams, maxUpdates int) (ReplayResult, error) {
	if strings.TrimSpace(params.SessionID) == "" {
		return ReplayResult{}, errors.New("acp: ReplayLoad requires sessionId")
	}
	if params.MCPServers == nil {
		params.MCPServers = []MCPServerConfig{}
	}
	cap := &replayCapture{maxCount: maxUpdates, maxBytes: maxReplayCaptureBytes}
	c.routesMu.Lock()
	if c.sessions[params.SessionID] != nil || c.replays[params.SessionID] != nil {
		c.routesMu.Unlock()
		return ReplayResult{}, ErrSessionBusy
	}
	c.replays[params.SessionID] = cap
	c.routesMu.Unlock()

	loadSucceeded := false
	defer func() {
		// Close the replayed session BEFORE releasing c.replays[sessionID] so
		// no concurrent resume or second replay can enter the close gap and
		// get closed by our cleanup.
		if loadSucceeded {
			c.discardRemoteSession(params.SessionID)
		}
		c.routesMu.Lock()
		if c.replays[params.SessionID] == cap {
			delete(c.replays, params.SessionID)
		}
		c.routesMu.Unlock()
	}()

	raw, err := c.sendRequest(ctx, "session/load", params)
	if err != nil {
		return ReplayResult{}, err
	}
	loadSucceeded = true
	var openRes SessionOpenResult
	if err := json.Unmarshal(raw, &openRes); err != nil {
		return ReplayResult{}, fmt.Errorf("acp: decode session/load result: %w", err)
	}
	if openRes.SessionID == "" {
		openRes.SessionID = params.SessionID
	}

	cap.mu.Lock()
	updates := append([]SessionUpdate(nil), cap.updates...)
	truncated := cap.truncated
	cap.mu.Unlock()

	return ReplayResult{
		SessionID: openRes.SessionID,
		Updates:   updates,
		Truncated: truncated,
		Open:      openRes,
	}, nil
}

// NewRawSession opens a lightweight ACP session (for zero-token catalog probes)
// and returns its initial SessionOpenResult plus a helper to capture usage_update
// context sizes as config options change.
func (c *Conn) NewRawSession(ctx context.Context, params SessionNewParams) (SessionOpenResult, error) {
	if params.MCPServers == nil {
		params.MCPServers = []MCPServerConfig{}
	}
	wait, err := c.startRequestWithSessionOpen(ctx, "session/new", params, c.requestTimeout, nil, true)
	if err != nil {
		return SessionOpenResult{}, err
	}
	raw, err := wait(ctx)
	if err != nil {
		return SessionOpenResult{}, err
	}
	var res SessionOpenResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return SessionOpenResult{}, fmt.Errorf("acp: decode session/new: %w", err)
	}
	return res, nil
}

// SetConfigOption invokes session/set_config_option directly on this Conn.
func (c *Conn) SetConfigOption(ctx context.Context, sessionID, configID, value string) ([]ConfigOption, error) {
	raw, err := c.sendRequest(ctx, "session/set_config_option", SessionSetConfigOptionParams{
		SessionID: sessionID,
		ConfigID:  configID,
		Value:     value,
	})
	if err != nil {
		return nil, err
	}
	var res SessionSetConfigOptionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("acp: decode session/set_config_option: %w", err)
	}
	return res.ConfigOptions, nil
}

// CloseRawSession closes a session created with NewRawSession.
func (c *Conn) CloseRawSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	_, err := c.sendRequest(ctx, "session/close", SessionCloseParams{SessionID: sessionID})
	if err != nil && (IsMethodNotFound(err) || IsSessionNotFound(err)) {
		return nil
	}
	return err
}

// HasActiveSession reports whether sessionID is currently bound to a live
// Session on this connection.
func (c *Conn) HasActiveSession(sessionID string) bool {
	if strings.TrimSpace(sessionID) == "" {
		return false
	}
	c.routesMu.Lock()
	_, ok := c.sessions[sessionID]
	c.routesMu.Unlock()
	return ok
}

// StartUpdateCapture installs a temporary update observer for sessionID with
// WaitFor/Stop controls (used by zero-token catalog probes to observe
// usage_update notifications emitted asynchronously after set_config_option).
func (c *Conn) StartUpdateCapture(sessionID string, maxUpdates int) *UpdateCapture {
	cap := &replayCapture{
		maxCount: maxUpdates,
		notify:   make(chan struct{}, 1),
	}
	c.routesMu.Lock()
	if c.replays[sessionID] != nil || c.sessions[sessionID] != nil {
		c.routesMu.Unlock()
		return &UpdateCapture{conn: c, sessionID: sessionID, cap: cap}
	}
	c.replays[sessionID] = cap
	c.routesMu.Unlock()
	return &UpdateCapture{conn: c, sessionID: sessionID, cap: cap}
}

// CaptureSessionUpdates installs a temporary update observer for sessionID
// (used by zero-token catalog probes to observe usage_update.size). Returns an
// unsubscribe function that returns all captured updates.
func (c *Conn) CaptureSessionUpdates(sessionID string, maxUpdates int) func() []SessionUpdate {
	return c.StartUpdateCapture(sessionID, maxUpdates).Stop
}

func (c *Conn) sendRequest(ctx context.Context, method string, params any) (json.RawMessage, error) {
	wait, err := c.startRequestWithTimeout(ctx, method, params, c.requestTimeout)
	if err != nil {
		return nil, err
	}
	return wait(ctx)
}

// sendSessionNewRequest sends `session/new` and registers sess on Conn's
// reader goroutine synchronously as soon as the response carries sessionId,
// preventing immediate post-open notifications (such as
// available_commands_update) from being dropped before open() returns.
func (c *Conn) sendSessionNewRequest(ctx context.Context, params SessionNewParams, sess *Session) (json.RawMessage, error) {
	wait, err := c.startRequestWithSessionOpen(ctx, "session/new", params, c.requestTimeout, sess, true)
	if err != nil {
		return nil, err
	}
	return wait(ctx)
}

// startRequestWithTimeout writes a JSON-RPC request and returns a wait function.
// A timeout <= 0 waits indefinitely until ctx cancels, the response arrives, or
// the connection closes (used for long-running session/prompt RPCs).
func (c *Conn) startRequestWithTimeout(ctx context.Context, method string, params any, timeout time.Duration) (func(context.Context) (json.RawMessage, error), error) {
	return c.startRequestWithHooks(ctx, method, params, timeout, nil, false, nil)
}

func (c *Conn) startRequestWithOnResponse(ctx context.Context, method string, params any, timeout time.Duration, onResponse func(rawLine []byte)) (func(context.Context) (json.RawMessage, error), error) {
	return c.startRequestWithHooks(ctx, method, params, timeout, nil, false, onResponse)
}

func (c *Conn) startRequestWithSessionOpen(ctx context.Context, method string, params any, timeout time.Duration, openSess *Session, trackOrphanClose bool) (func(context.Context) (json.RawMessage, error), error) {
	return c.startRequestWithHooks(ctx, method, params, timeout, openSess, trackOrphanClose, nil)
}

func (c *Conn) startRequestWithHooks(ctx context.Context, method string, params any, timeout time.Duration, openSess *Session, trackOrphanClose bool, onResponse func(rawLine []byte)) (func(context.Context) (json.RawMessage, error), error) {
	id := c.nextID.Add(1)
	ch := make(chan json.RawMessage, 1)

	var openEntry *pendingOpenEntry
	if openSess != nil || trackOrphanClose {
		openEntry = &pendingOpenEntry{sess: openSess}
	}
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pendingMu.Unlock()
		return nil, fmt.Errorf("acp: %s: connection closed", method)
	}
	c.pending[id] = ch
	if openEntry != nil {
		c.pendingSessionOpen[id] = openEntry
	}
	if onResponse != nil {
		c.pendingOnResponse[id] = onResponse
	}
	c.pendingMu.Unlock()

	abandon := func() {
		var orphanID string
		if openEntry != nil {
			// Hold openEntry.mu across marking abandoned AND draining ch so
			// dispatchLine either observes abandoned==true (and closes sid) or
			// delivers into ch before we drain it here (and we close sid).
			openEntry.mu.Lock()
			openEntry.abandoned = true
			select {
			case raw := <-ch:
				if openEntry.sess == nil && len(raw) > 0 {
					var openResp struct {
						Result *struct {
							SessionID string `json:"sessionId"`
						} `json:"result"`
					}
					if json.Unmarshal(raw, &openResp) == nil && openResp.Result != nil {
						orphanID = openResp.Result.SessionID
					}
				}
			default:
			}
			openEntry.mu.Unlock()
		} else {
			select {
			case <-ch:
			default:
			}
		}
		c.pendingMu.Lock()
		delete(c.pending, id)
		delete(c.pendingOnResponse, id)
		// Keep openEntry in c.pendingSessionOpen until dispatchLine consumes
		// the late session/new response (or readLoop tears down) so an orphaned
		// remote session created after cancellation still gets closed.
		c.pendingMu.Unlock()
		if orphanID != "" {
			c.discardRemoteSessionAsync(orphanID)
		}
	}

	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	data, err := json.Marshal(msg)
	if err != nil {
		abandon()
		return nil, fmt.Errorf("acp: marshal %s: %w", method, err)
	}
	writeCtx := ctx
	var cancelWrite context.CancelFunc
	if timeout > 0 {
		writeCtx, cancelWrite = context.WithTimeout(ctx, timeout)
	}
	err = c.writeLine(writeCtx, data)
	if cancelWrite != nil {
		cancelWrite()
	}
	if err != nil {
		abandon()
		// Nothing complete reached the wire (or the wedged process is being
		// killed), so no late session/new response can arrive for id. Remove
		// pendingSessionOpen so pre-write cancellations do not leak map entries.
		if openEntry != nil {
			c.pendingMu.Lock()
			delete(c.pendingSessionOpen, id)
			c.pendingMu.Unlock()
		}
		return nil, fmt.Errorf("acp: write %s: %w", method, err)
	}

	return func(ctx context.Context) (json.RawMessage, error) {
		var timerC <-chan time.Time
		if timeout > 0 {
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
			abandon()
			return nil, ctx.Err()
		case <-timerC:
			abandon()
			return nil, fmt.Errorf("acp: %s: timed out after %s", method, timeout)
		case resp, ok := <-ch:
			c.pendingMu.Lock()
			delete(c.pending, id)
			c.pendingMu.Unlock()
			if !ok {
				return nil, fmt.Errorf("acp: %s: connection closed before response", method)
			}
			var rpcResp struct {
				Error *struct {
					Code    int             `json:"code"`
					Message string          `json:"message"`
					Data    json.RawMessage `json:"data,omitempty"`
				} `json:"error,omitempty"`
				Result json.RawMessage `json:"result,omitempty"`
			}
			if err := json.Unmarshal(resp, &rpcResp); err == nil {
				if rpcResp.Error != nil {
					return nil, &RPCError{
						Method:  method,
						Code:    rpcResp.Error.Code,
						Message: rpcResp.Error.Message,
						Data:    rpcResp.Error.Data,
					}
				}
				if len(rpcResp.Result) > 0 {
					return rpcResp.Result, nil
				}
			}
			return resp, nil
		}
	}, nil
}

// writeLine writes one JSON-RPC frame. When ctx aborts a write partway
// through a line, stdin framing is corrupt and the subprocess is killed
// without setting closing, so readLoop reports the loss to every Session
// sharing this Conn.
func (c *Conn) writeLine(ctx context.Context, data []byte) error {
	err := c.proc.WriteLineCtx(ctx, data)
	if errors.Is(err, provider.ErrStdinWriteAborted) {
		c.workers.Go(func() { _ = c.proc.Kill() })
	}
	return err
}

// closeRemoteSession sends session/close bounded by timeout and the Conn's
// lifetime.
func (c *Conn) closeRemoteSession(sessionID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(c.opCtx, timeout)
	defer cancel()
	_, err := c.sendRequest(ctx, "session/close", SessionCloseParams{SessionID: sessionID})
	c.setLingering(sessionID, err != nil && !IsSessionNotFound(err))
	return err
}

func (c *Conn) setLingering(sessionID string, lingers bool) {
	c.routesMu.Lock()
	defer c.routesMu.Unlock()
	if lingers {
		c.lingering[sessionID] = struct{}{}
	} else {
		delete(c.lingering, sessionID)
	}
}

// SessionLingers reports whether the server may still run a session that
// ended here: its session/close was not confirmed, or a session/resume of it
// was given up on without an answer. A tool call of the earlier run could
// then arrive under the id after the session is resumed on this Conn.
func (c *Conn) SessionLingers(sessionID string) bool {
	c.routesMu.Lock()
	defer c.routesMu.Unlock()
	_, ok := c.lingering[sessionID]
	return ok
}

// discardRemoteSession closes a session nothing will use again. A server
// without session/close, an already closed session and a torn-down Conn need
// nothing more; any other failure leaves the session open on the server
// until the subprocess exits, which is logged.
func (c *Conn) discardRemoteSession(sessionID string) {
	err := c.closeRemoteSession(sessionID, defaultCloseTimeout)
	if err == nil || IsMethodNotFound(err) || IsSessionNotFound(err) || c.opCtx.Err() != nil {
		return
	}
	slog.Warn("acp: close discarded session", "provider", c.providerName, "session_id", sessionID, "error", err)
}

// discardRemoteSessionAsync runs discardRemoteSession on a worker so the
// reader goroutine and cancelled waiters never block on it.
func (c *Conn) discardRemoteSessionAsync(sessionID string) {
	c.workers.Go(func() { c.discardRemoteSession(sessionID) })
}

func (c *Conn) writeNotification(ctx context.Context, method string, params any) error {
	if c.testWriteNotification != nil {
		return c.testWriteNotification(ctx, method, params)
	}
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("acp: marshal notification %s: %w", method, err)
	}
	return c.writeLine(ctx, data)
}

func (c *Conn) writeResponse(ctx context.Context, id json.RawMessage, result any) error {
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("acp: marshal response: %w", err)
	}
	return c.writeLine(ctx, data)
}

func (c *Conn) writeErrorResponse(id json.RawMessage, code int, message string) error {
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      id,
	}
	msg.Error.Code = code
	msg.Error.Message = message
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("acp: marshal error response: %w", err)
	}
	return c.writeLine(c.opCtx, data)
}

func (c *Conn) registerSession(sessionID string, s *Session) bool {
	if sessionID == "" || s == nil {
		return false
	}
	c.routesMu.Lock()
	if c.replays[sessionID] != nil {
		c.routesMu.Unlock()
		return false
	}
	if existing, ok := c.sessions[sessionID]; ok && existing != s {
		c.routesMu.Unlock()
		return false
	}
	c.sessions[sessionID] = s
	c.routesMu.Unlock()
	return true
}

func (c *Conn) unregisterSession(sessionID string, s *Session) {
	c.routesMu.Lock()
	if c.sessions[sessionID] == s {
		delete(c.sessions, sessionID)
	}
	c.routesMu.Unlock()
}

func (c *Conn) readLoop() {
	defer func() {
		c.pendingMu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.pending = nil
		c.pendingSessionOpen = nil
		c.pendingOnResponse = nil
		c.pendingMu.Unlock()

		c.routesMu.Lock()
		sessions := make([]*Session, 0, len(c.sessions))
		for _, s := range c.sessions {
			sessions = append(sessions, s)
		}
		c.sessions = make(map[string]*Session)
		c.replays = make(map[string]*replayCapture)
		c.routesMu.Unlock()

		connClosing := c.closing.Load()
		var exitMeta json.RawMessage
		if !connClosing && c.proc != nil {
			exitErr := provider.WaitProcessExitErr(c.proc)
			exitMeta = provider.MarshalProcessExitMeta(exitErr, c.proc.StderrTail())
		}
		// Stop every Session before joining any, so one Session's slow
		// worker cannot keep a sibling running or the dead Conn looking
		// usable to the pool.
		intentional := make([]bool, len(sessions))
		for i, s := range sessions {
			intentional[i] = s.stopOnConnLost() || connClosing
		}
		c.workers.Stop()
		c.opCancel()
		close(c.done)
		for i, s := range sessions {
			s.finishOnConnLost(exitMeta, intentional[i])
		}
		close(c.readDone)
		// Release pool refs after readDone closes: the pool may call Close
		// on this goroutine, and Close waits for readDone.
		for _, s := range sessions {
			s.releasePoolRef()
		}
	}()

	for {
		line, err := c.proc.ReadLine()
		if err != nil {
			if err != io.EOF && !c.closing.Load() {
				meta, _ := json.Marshal(map[string]any{"fatal": true})
				c.routesMu.Lock()
				sessions := make([]*Session, 0, len(c.sessions))
				for _, s := range c.sessions {
					sessions = append(sessions, s)
				}
				c.routesMu.Unlock()
				for _, s := range sessions {
					s.emitEvent(provider.ProviderEvent{
						Kind:      provider.EventError,
						ThreadID:  s.threadID,
						Content:   fmt.Sprintf("acp: read error: %v", err),
						Meta:      meta,
						Failure:   &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryEvent},
						Timestamp: time.Now(),
					})
				}
			}
			return
		}
		c.dispatchLine(line)
	}
}

func (c *Conn) dispatchLine(line []byte) {
	if len(line) == 0 {
		return
	}
	var env struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return
	}
	hasID := len(env.ID) > 0 && string(env.ID) != "null"

	// Response to a client request.
	if hasID && env.Method == "" {
		var numericID int64
		if err := json.Unmarshal(env.ID, &numericID); err != nil {
			return
		}
		c.pendingMu.Lock()
		ch, ok := c.pending[numericID]
		openEntry := c.pendingSessionOpen[numericID]
		delete(c.pendingSessionOpen, numericID)
		onResp := c.pendingOnResponse[numericID]
		delete(c.pendingOnResponse, numericID)
		c.pendingMu.Unlock()
		if onResp != nil {
			onResp(line)
		}
		if openEntry != nil {
			var openResp struct {
				Result *struct {
					SessionID string `json:"sessionId"`
				} `json:"result"`
			}
			var sid string
			if json.Unmarshal(line, &openResp) == nil && openResp.Result != nil {
				sid = openResp.Result.SessionID
			}
			openEntry.mu.Lock()
			abandoned := openEntry.abandoned
			openSess := openEntry.sess
			if !abandoned && sid != "" && openSess != nil {
				openSess.mu.Lock()
				if openSess.sessionID == "" {
					openSess.sessionID = sid
				}
				openSess.mu.Unlock()
				c.registerSession(sid, openSess)
			}
			if ok && !abandoned {
				select {
				case ch <- json.RawMessage(line):
				default:
				}
			}
			openEntry.mu.Unlock()
			if abandoned && sid != "" {
				// The request was cancelled before registration; close the
				// orphaned remote session without blocking the reader loop.
				c.discardRemoteSessionAsync(sid)
			}
			return
		}
		if ok {
			select {
			case ch <- json.RawMessage(line):
			default:
			}
		}
		return
	}

	// Server-initiated request (requires a response).
	if hasID && env.Method != "" {
		c.handleServerRequest(env.ID, env.Method, env.Params)
		return
	}

	// Server notification.
	if env.Method == "session/update" {
		var params SessionUpdateParams
		if err := json.Unmarshal(env.Params, &params); err != nil || params.SessionID == "" {
			return
		}
		c.routesMu.Lock()
		replay := c.replays[params.SessionID]
		sess := c.sessions[params.SessionID]
		c.routesMu.Unlock()
		if replay != nil {
			replay.add(params.Update)
			return
		}
		if sess != nil {
			sess.handleUpdate(params.Update)
		}
	}
}

func (c *Conn) handleServerRequest(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		var req RequestPermissionParams
		if err := json.Unmarshal(params, &req); err != nil {
			_ = c.writeErrorResponse(id, ErrCodeInvalidParams, fmt.Sprintf("invalid permission params: %v", err))
			return
		}
		c.routesMu.Lock()
		sess := c.sessions[req.SessionID]
		c.routesMu.Unlock()
		if sess == nil {
			_ = c.writeResponse(c.opCtx, id, RequestPermissionResult{
				Outcome: PermissionOutcome{Outcome: "cancelled"},
			})
			return
		}
		sess.handlePermissionRequest(id, req)

	case "fs/read_text_file", "fs/write_text_file":
		_ = c.writeErrorResponse(id, ErrCodeMethodNotFound, method+" not enabled")

	default:
		if err := c.writeErrorResponse(id, ErrCodeMethodNotFound, fmt.Sprintf("unsupported client method: %s", method)); err != nil {
			log.Printf("acp: write error response for %s: %v", method, err)
		}
	}
}

func normalizeCleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func pathsMatch(wantClean, candidate string) bool {
	if wantClean == "" {
		return true
	}
	candClean := normalizeCleanPath(candidate)
	if wantClean == candClean {
		return true
	}
	return strings.TrimPrefix(wantClean, "/private") == strings.TrimPrefix(candClean, "/private")
}
