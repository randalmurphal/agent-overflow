package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/coder/websocket"
)

// serverFixture wires a real listener + dispatcher + bus so tests
// exercise the same boot path production uses. Caller invokes Close
// via t.Cleanup; tests that crash midway leak the goroutine, which
// the test runner reports as still-running on completion.
type serverFixture struct {
	t   *testing.T
	srv *Server
	app *fakeApp
	bus *EventBus
}

func newServerFixture(t *testing.T) *serverFixture {
	return newServerFixtureWith(t, nil)
}

// getBootstrap fetches /bootstrap.json the way a client that is not a
// browser does: the session token in an Authorization header. The query
// slot on this route belongs to the one-time page ticket, so a
// non-browser caller that put its token there would be presenting a
// ticket that was never minted.
func getBootstrap(t *testing.T, addr string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/bootstrap.json", nil)
	if err != nil {
		t.Fatalf("build bootstrap request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("bootstrap request: %v", err)
	}
	return resp
}

// newServerFixtureWith lets a test adjust the server Config (e.g. the
// keepalive timing knobs) before Start.
func newServerFixtureWith(t *testing.T, mutate func(*Config)) *serverFixture {
	t.Helper()
	return newServerFixtureTuned(t, mutate, nil)
}

// newServerFixtureTuned is newServerFixtureWith that also lets a test set
// the server's own fields, such as a shortened window, before Start.
func newServerFixtureTuned(t *testing.T, mutate func(*Config), tune func(*Server)) *serverFixture {
	t.Helper()
	d := NewDispatcher()
	app := &fakeApp{}
	if _, err := d.Register(app, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	bus := NewEventBus(20)
	cfg := Config{
		Dispatcher: d,
		EventBus:   bus,
		Token:      "test-token",
	}
	if mutate != nil {
		mutate(&cfg)
		// A mutate may swap the bus (ring capacity is a per-bus knob);
		// the fixture must hand back the one the server actually runs.
		bus = cfg.EventBus
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if tune != nil {
		tune(srv)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})
	return &serverFixture{t: t, srv: srv, app: app, bus: bus}
}

func (f *serverFixture) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	url := "ws://" + f.srv.Addr() + "/ws?token=test-token"
	conn, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return conn
}

// rpc sends an RPC request and returns the matching response frame.
// Doesn't filter event frames — caller arranges that no events arrive
// during the test or buffers them separately.
func (f *serverFixture) rpc(t *testing.T, conn *websocket.Conn, methodID uint32, methodName string, params ...any) ServerFrame {
	t.Helper()
	rawParams := make([]json.RawMessage, len(params))
	for i, p := range params {
		buf, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal param %d: %v", i, err)
		}
		rawParams[i] = buf
	}
	frame := ClientFrame{
		Type:     frameTypeRPC,
		ID:       fmt.Sprintf("req-%d", time.Now().UnixNano()),
		MethodID: methodID,
		Method:   methodName,
		Params:   rawParams,
	}
	buf, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("ws write: %v", err)
	}

	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var resp ServerFrame
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Type == frameTypeRPC && resp.ID == frame.ID {
			return resp
		}
	}
}

func TestServer_RPCRoundTrip(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)

	// Greet method via name lookup.
	resp := f.rpc(t, conn, 0, "Greet", "world")
	if resp.Error != nil {
		t.Fatalf("rpc error: %+v", resp.Error)
	}
	if string(resp.Result) != `"hello, world"` {
		t.Fatalf("unexpected result: %s", string(resp.Result))
	}

	// Same method via ID lookup. fakeApp registers under main.App.Greet.
	id := fnvHash("main.App.Greet")
	resp = f.rpc(t, conn, id, "", "again")
	if resp.Error != nil {
		t.Fatalf("rpc error: %+v", resp.Error)
	}
	if string(resp.Result) != `"hello, again"` {
		t.Fatalf("unexpected result: %s", string(resp.Result))
	}
}

func TestServer_AuthRequiresToken(t *testing.T) {
	f := newServerFixture(t)
	for _, tc := range []struct{ name, query string }{
		{"no token", ""},
		{"wrong token", "?token=wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := websocket.Dial(context.Background(), "ws://"+f.srv.Addr()+"/ws"+tc.query, nil); err == nil {
				t.Fatal("dial should fail")
			}
		})
	}
}

func TestServer_BootstrapEndpoint(t *testing.T) {
	f := newServerFixture(t)
	resp := getBootstrap(t, f.srv.Addr())
	defer closeT(t, resp.Body, "resp.Body")
	if resp.StatusCode != 200 {
		t.Fatalf("bootstrap status: %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	// The manifest is the page's only server answer, and it must hand
	// the page nothing it could read back out: the credential is the
	// cookie, which script cannot see.
	if strings.Contains(string(raw), "test-token") {
		t.Fatalf("bootstrap body carries the session token: %s", raw)
	}
	var b Bootstrap
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	if b.LaunchID == "" {
		t.Fatal("bootstrap carries no launch id")
	}
	if !strings.HasPrefix(b.WSURL, "ws://") || !strings.HasSuffix(b.WSURL, "/ws") {
		t.Fatalf("bootstrap WS URL malformed: %s", b.WSURL)
	}
	// The wsUrl host MUST be derived from the request, not from the
	// server's bind. Even on a 0.0.0.0 bind, hitting bootstrap from a
	// real client gives that client's resolved host back.
	if !strings.Contains(b.WSURL, f.srv.Addr()) {
		t.Fatalf("wsUrl should reflect request Host, got %q (server addr %q)", b.WSURL, f.srv.Addr())
	}
	if b.Remote {
		t.Fatal("loopback bootstrap marked remote")
	}
}

// The loopback peer is TestServer_BootstrapEndpoint, over a real socket.
func TestServer_BootstrapRemoteUsesPeerLocality(t *testing.T) {
	f := newServerFixture(t)
	req := httptest.NewRequest(http.MethodGet, "http://example.test/bootstrap.json", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	req.RemoteAddr = "192.168.1.25:54321"
	recorder := httptest.NewRecorder()

	f.srv.handleBootstrap(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var bootstrap Bootstrap
	if err := json.NewDecoder(recorder.Body).Decode(&bootstrap); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	if !bootstrap.Remote {
		t.Fatal("non-loopback peer's bootstrap not marked remote")
	}
}

// TestWorkflowReadsAndPauseSplitOnScope re-states at the scope gate what
// the origin partition used to say by receiver: a remote client may WATCH
// a campaign it is not on the machine for, and may not pause the engine
// for everybody. `threads:read` carries the reads; the global pause is
// `threads:autonomy`, so a read-only session is told which grant it
// lacks rather than that the method does not exist.
func TestWorkflowReadsAndPauseSplitOnScope(t *testing.T) {
	readOnly := []string{string(ScopeThreadsRead)}

	for _, name := range []string{
		"WorkflowListItems",
		"WorkflowGetItem",
		"WorkflowListItemCosts",
		"WorkflowListDefinitions",
		"WorkflowGetEngineState",
	} {
		if frameErr := AuthorizeSessionMethod(readOnly, name, CallerProof{}); frameErr != nil {
			t.Errorf("off-host read-only session refused %s: %+v", name, frameErr)
		}
	}

	frameErr := AuthorizeSessionMethod(readOnly, "WorkflowSetGlobalPause", CallerProof{})
	if frameErr == nil {
		t.Fatal("a read-only session paused the whole engine")
	}
	if frameErr.Code != ErrCodeScopeRequired || frameErr.Scope != string(ScopeThreadsAutonomy) {
		t.Fatalf("refusal = {%s, %s}, want {%s, %s}", frameErr.Code, frameErr.Scope, ErrCodeScopeRequired, ScopeThreadsAutonomy)
	}
}

func TestServer_BootstrapStartupFailureBeatsReadinessGate(t *testing.T) {
	d := NewDispatcher()
	bus := NewEventBus(20)
	srv, err := New(Config{
		Dispatcher:               d,
		EventBus:                 bus,
		Token:                    "test-token",
		RequireReadyForBootstrap: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})

	srv.MarkStartupFailed()
	resp := getBootstrap(t, srv.Addr())
	defer closeT(t, resp.Body, "resp.Body")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("bootstrap status after startup failure = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
	}
}

// TestServer_BootstrapReportsARefusalToMigrateLive: a boot that refused its
// pending migrations answers the refusal, not the starting report or the
// startup failure, to an authenticated request only.
func TestServer_BootstrapReportsARefusalToMigrateLive(t *testing.T) {
	d := NewDispatcher()
	bus := NewEventBus(20)
	srv, err := New(Config{
		Dispatcher:               d,
		EventBus:                 bus,
		Token:                    "test-token",
		RequireReadyForBootstrap: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})

	srv.SetStartupProgress(startupprogress.Progress{Phase: "app.init_stores"})
	want := startupprogress.MigrationsPending{Database: 118, Build: 119, Pending: 1}
	srv.MarkMigrationsPending(want)
	srv.MarkStartupFailed()
	resp := getBootstrap(t, srv.Addr())
	body, err := io.ReadAll(resp.Body)
	closeT(t, resp.Body, "resp.Body")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := startupprogress.ParseMigrationsPending(resp.StatusCode, body); !ok || got != want {
		t.Fatalf("bootstrap = %d %q, want the refusal %+v", resp.StatusCode, body, want)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("Cache-Control = %q", got)
	}

	unauthenticated, err := http.Get(fmt.Sprintf("http://%s/bootstrap.json", srv.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	closeT(t, unauthenticated.Body, "unauthenticated.Body")
	if unauthenticated.StatusCode != http.StatusNotFound {
		t.Fatalf("unauthenticated bootstrap = %d, want 404", unauthenticated.StatusCode)
	}
}

func TestServer_BootstrapRejectsBadToken(t *testing.T) {
	f := newServerFixture(t)
	for _, tc := range []struct{ name, query string }{
		{"wrong ticket", "?t=wrong"},
		{"no credential", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get(fmt.Sprintf("http://%s/bootstrap.json%s", f.srv.Addr(), tc.query))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			// Indistinguishable from "no such path": 404, not 401, so a LAN
			// scanner can't fingerprint the agent-overflow server.
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("expected 404, got %d", resp.StatusCode)
			}
		})
	}
}

// The manifest must not be stricter than the /ws upgrade it describes:
// a request presenting a live durable session (a paired device's header)
// is served even when it holds no page credential — its one-time ticket
// is long spent and its cookie died with the backend launch. A presented
// credential the core refuses still 404s, and the fallback path never
// plants the local page channel's session cookie.
func TestServer_BootstrapAdmitsALiveSessionWithoutAPageCredential(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		sessionAuthorityForTest(cfg).resolve = func(r *http.Request) (string, bool) {
			switch r.Header.Get(SessionCredentialHeader) {
			case "cred-live":
				return "ses-1", true
			case "":
				return "", true
			default:
				return "", false
			}
		}
		cfg.PageSessionCredential = func() string { return "local-channel-cred" }
	})

	get := func(credential string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/bootstrap.json", f.srv.Addr()), nil)
		if err != nil {
			t.Fatal(err)
		}
		if credential != "" {
			req.Header.Set(SessionCredentialHeader, credential)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	live := get("cred-live")
	defer closeT(t, live.Body, "live.Body")
	if live.StatusCode != http.StatusOK {
		t.Fatalf("live session bootstrap = %d, want 200", live.StatusCode)
	}
	for _, cookie := range live.Cookies() {
		if cookie.Value == "local-channel-cred" {
			t.Fatalf("session-admitted bootstrap planted the local page channel's credential")
		}
	}

	refused := get("cred-unknown")
	defer closeT(t, refused.Body, "refused.Body")
	if refused.StatusCode != http.StatusNotFound {
		t.Fatalf("refused session bootstrap = %d, want 404", refused.StatusCode)
	}
}

func TestServer_EventLiveDelivery(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)

	// Wait for pump-events goroutine to attach via the public
	// SubscriberCount accessor — no reaching into private fields.
	waitfor.Until(t, "the server registering the subscriber", func() bool {
		return f.bus.SubscriberCount() >= 1
	})

	want := map[string]string{"hello": "world"}
	emitT(t, f.bus, "ch1", want)

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var frame ServerFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if frame.Type != frameTypeEvent {
			continue
		}
		if frame.Channel != "ch1" {
			t.Fatalf("wrong channel: %s", frame.Channel)
		}
		var got map[string]string
		if err := json.Unmarshal(frame.Data, &got); err != nil {
			t.Fatalf("decode event payload: %v", err)
		}
		if got["hello"] != "world" {
			t.Fatalf("payload lost: %+v", got)
		}
		if frame.Seq != 1 {
			t.Fatalf("first event should be seq=1, got %d", frame.Seq)
		}
		return
	}
}

func TestServer_EventSubscriptionFiltersLiveDelivery(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)
	frame, err := json.Marshal(ClientFrame{
		Type:     frameTypeSubscribe,
		Channels: []string{"notification:send"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, frame); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the server applying the event subscription", func() bool {
		return f.bus.ChannelSubscriberCount("notification:send") == 1
	})
	if _, err := f.bus.Emit("provider:item_event", "ignored"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.bus.Emit("notification:send", "wanted"); err != nil {
		t.Fatal(err)
	}
	var got ServerFrame
	if err := json.Unmarshal(readPastHello(t, conn), &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != frameTypeEvent || got.Channel != "notification:send" {
		t.Fatalf("filtered event = %#v, want notification:send event", got)
	}
}

// replayResult is what drainReplay observed on the wire between the
// replay request and its completion marker.
type replayResult struct {
	// events are the replayed entries in wire order, flattened across
	// batch frames. Watermarks are collected apart, in watermarks.
	events     []batchEventEntry
	watermarks []batchEventEntry
	// batchFrames / eventFrames count the wire frames the entries
	// arrived in, so a test can pin the batching contract itself.
	batchFrames int
	eventFrames int
}

// add files one replayed entry under events or watermarks.
func (r *replayResult) add(entry batchEventEntry) {
	if entry.Watermark {
		r.watermarks = append(r.watermarks, entry)
		return
	}
	r.events = append(r.events, entry)
}

// requestReplay writes a replay frame and drains the response up to and
// including the completion marker. Both frame shapes are accepted —
// handleReplay chunks into batch frames but a chunk of exactly one
// event falls through to a plain event frame.
func requestReplay(t *testing.T, conn *websocket.Conn, lastSeqByChannel map[string]uint64) replayResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	buf, err := json.Marshal(ClientFrame{
		Type:             frameTypeReplay,
		LastSeqByChannel: lastSeqByChannel,
	})
	if err != nil {
		t.Fatalf("marshal replay frame: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("ws write: %v", err)
	}

	var out replayResult
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var probe ServerFrame
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		switch probe.Type {
		case frameTypeReplay:
			return out
		case frameTypeEvent:
			out.eventFrames++
			out.add(batchEventEntry{
				Channel:   probe.Channel,
				Seq:       probe.Seq,
				Data:      probe.Data,
				Gap:       probe.Gap,
				Watermark: probe.Watermark,
			})
		case frameTypeBatch:
			var batch batchFrame
			if err := json.Unmarshal(raw, &batch); err != nil {
				t.Fatalf("decode batch frame: %v", err)
			}
			out.batchFrames++
			for _, entry := range batch.Events {
				out.add(entry)
			}
		}
	}
}

func TestServer_ReplayMissedEvents(t *testing.T) {
	f := newServerFixture(t)

	// Emit some events BEFORE any client connects. They fill the ring
	// but never go to a live subscriber.
	for i := 0; i < 3; i++ {
		emitT(t, f.bus, "ch1", i)
	}

	conn := f.dial(t)

	// Ask for everything since seq 0: three events, in order, followed
	// by the completion marker.
	got := requestReplay(t, conn, map[string]uint64{"ch1": 0})
	if len(got.events) != 3 {
		t.Fatalf("replayed %d events, want 3", len(got.events))
	}
	for i, evt := range got.events {
		if evt.Channel != "ch1" {
			t.Fatalf("event %d wrong channel: %s", i, evt.Channel)
		}
		if evt.Seq != uint64(i+1) {
			t.Fatalf("event %d wrong seq: %d", i, evt.Seq)
		}
		if evt.Gap {
			t.Fatalf("event %d unexpectedly gap-flagged", i)
		}
	}
}

// Live delivery can win the race against the client's replay request. The
// replay cursor still names the outage, not the newest live frame written on
// this socket. Clients must reconcile both streams before advancing it.
func TestServer_ReplayIncludesMissedEventsAfterNewerLiveDelivery(t *testing.T) {
	f := newServerFixture(t)
	const channel = "ch1"
	for _, value := range []string{"upsert", "delta during outage"} {
		if _, err := f.bus.Emit(channel, value); err != nil {
			t.Fatal(err)
		}
	}
	conn := f.dial(t)
	readFirstFrame(t, conn)
	if _, err := f.bus.Emit(channel, "live delta"); err != nil {
		t.Fatal(err)
	}
	live := wireEntries(t, readPastHello(t, conn))
	if len(live) != 1 || live[0].Seq != 3 {
		t.Fatalf("live events = %+v, want sequence 3", live)
	}
	replay := requestReplay(t, conn, map[string]uint64{channel: 0})
	if len(replay.events) != 3 {
		t.Fatalf("replay = %+v, want the full missed interval", replay.events)
	}
	for i, event := range replay.events {
		if event.Seq != uint64(i+1) || event.Gap {
			t.Fatalf("replay event %d = %+v, want sequence %d without gap", i, event, i+1)
		}
	}
}

// A reconnect during heavy streaming is the worst case for per-event
// frames: the ring can hold DefaultRingCapacity entries. Replay ships
// them through the same batch envelope the live pump uses, chunked at
// DefaultCoalesceMaxEvents, preserving order.
func TestServer_ReplayChunksIntoBatchFrames(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.EventBus = NewEventBus(4 * DefaultCoalesceMaxEvents)
	})

	const total = 2*DefaultCoalesceMaxEvents + 7
	for i := 0; i < total; i++ {
		if _, err := f.bus.Emit("ch1", i); err != nil {
			t.Fatalf("emit %d: %v", i, err)
		}
	}

	conn := f.dial(t)
	got := requestReplay(t, conn, map[string]uint64{"ch1": 0})

	if len(got.events) != total {
		t.Fatalf("replayed %d events, want %d", len(got.events), total)
	}
	// Two full chunks plus the trailing partial — and nothing shipped
	// as a standalone event frame, which is what the pre-batching loop
	// would have produced `total` of.
	if got.batchFrames != 3 || got.eventFrames != 0 {
		t.Fatalf("frames = %d batch / %d event, want 3 batch / 0 event",
			got.batchFrames, got.eventFrames)
	}
	for i, evt := range got.events {
		if evt.Channel != "ch1" {
			t.Fatalf("event %d wrong channel: %s", i, evt.Channel)
		}
		if evt.Seq != uint64(i+1) {
			t.Fatalf("event %d seq = %d, want %d (order must survive batching)",
				i, evt.Seq, i+1)
		}
		var payload int
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("event %d payload decode: %v", i, err)
		}
		if payload != i {
			t.Fatalf("event %d payload = %d, want %d", i, payload, i)
		}
	}
}

// A replay whose cursor sits ABOVE the server's head means the client's
// sequence space is not ours — a restarted backend re-seeds every
// channel from 1. Silently replaying nothing would leave the client
// dropping every live event below its stale cursor forever, so the
// server answers with the gap marker that resyncs it.
func TestServer_ReplayCursorAboveHeadGetsGapMarker(t *testing.T) {
	f := newServerFixture(t)
	for i := 0; i < 3; i++ {
		emitT(t, f.bus, "ch1", i)
	}
	conn := f.dial(t)

	got := requestReplay(t, conn, map[string]uint64{"ch1": 9999})
	if len(got.events) != 1 {
		t.Fatalf("replayed %d frames, want exactly one gap marker: %+v", len(got.events), got.events)
	}
	if !got.events[0].Gap {
		t.Fatalf("cursor above head must produce a gap marker, got %+v", got.events[0])
	}
	if got.events[0].Seq != 3 {
		t.Fatalf("gap marker seq = %d, want the server's head seq 3", got.events[0].Seq)
	}
}

// Same invalid cursor on a latest-only channel: the eviction-side gap
// is deliberately answered with the newest frame instead of a marker,
// but that frame's seq sits BELOW the stale cursor and the client would
// discard it as a duplicate. The marker has to win here.
func TestServer_ReplayCursorAboveHeadGapsLatestOnlyChannel(t *testing.T) {
	f := newServerFixture(t)
	const channel = "system:stats"
	if channelRetention(channel) != RetentionLatestOnly {
		t.Fatalf("%s is no longer a latest-only channel; pick another fixture", channel)
	}
	for i := 0; i < 3; i++ {
		emitT(t, f.bus, eventchan.Channel(channel), i)
	}
	conn := f.dial(t)

	got := requestReplay(t, conn, map[string]uint64{channel: 9999})
	if len(got.events) != 1 || !got.events[0].Gap {
		t.Fatalf("cursor above head on a latest-only channel must gap, got %+v", got.events)
	}

	// The eviction-side gap on the same channel keeps its newest-frame
	// answer — the two causes must not collapse into one behavior.
	evicted := requestReplay(t, conn, map[string]uint64{channel: 1})
	if len(evicted.events) != 1 {
		t.Fatalf("in-window replay = %+v, want the newest frame", evicted.events)
	}
	if evicted.events[0].Gap {
		t.Fatalf("eviction-side replay on a latest-only channel must not gap: %+v", evicted.events[0])
	}
	if evicted.events[0].Seq != 3 {
		t.Fatalf("newest frame seq = %d, want 3", evicted.events[0].Seq)
	}
}

func attachedSingleSubscriber(t *testing.T, conn *websocket.Conn, bus *EventBus) *Subscriber {
	t.Helper()
	// runConnHandler subscribes before sending the opening hello frame, so
	// reading hello guarantees the subscriber is attached without polling.
	_ = readFirstFrame(t, conn)
	bus.mu.RLock()
	defer bus.mu.RUnlock()
	if len(bus.subList) != 1 {
		t.Fatalf("subscriber count after hello = %d, want 1", len(bus.subList))
	}
	return bus.subList[0]
}

func forEachFrameEvent(t *testing.T, raw []byte, visit func(ch string, seq uint64, gap bool, data json.RawMessage) bool) bool {
	t.Helper()
	var env struct {
		Type    string            `json:"type"`
		Channel string            `json:"channel"`
		Seq     uint64            `json:"seq"`
		Data    json.RawMessage   `json:"data"`
		Gap     bool              `json:"gap"`
		Events  []batchEventEntry `json:"events"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	switch env.Type {
	case frameTypeEvent:
		return visit(env.Channel, env.Seq, env.Gap, env.Data)
	case frameTypeBatch:
		for _, e := range env.Events {
			if visit(e.Channel, e.Seq, e.Gap, e.Data) {
				return true
			}
		}
	}
	return false
}

// TestServer_LatestOnlyStateDropDeliversFinalToggleOverWebSocket verifies that
// when a live WebSocket subscriber's buffer overflows during an unrelated burst
// and a final RetentionLatestOnly state toggle drops, the connection pump still
// delivers that real toggle payload once the queue drains with zero subsequent
// emissions.
func TestServer_LatestOnlyStateDropDeliversFinalToggleOverWebSocket(t *testing.T) {
	bus := NewEventBus(DefaultRingCapacity)
	bus.subBuf = 2
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.EventBus = bus
	})
	conn := f.dial(t)
	sub := attachedSingleSubscriber(t, conn, bus)

	// Saturate sub.ch and emit a two-step toggle (paused=true -> paused=false).
	// The live pump may drain a slot concurrently while we deliver, so the client
	// must observe either the final coalesced seq=2 alone or seq=1 followed by
	// seq=2, never a gap or out-of-order toggle.
	var order uint64
	deliver := func(ch eventchan.Channel, seq uint64, raw string) {
		order++
		data := json.RawMessage(raw)
		wire, err := encodeEventFrame(Event{Channel: string(ch), Seq: seq, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		sub.deliver(Event{
			Channel:   string(ch),
			Seq:       seq,
			Data:      data,
			WireBytes: wire,
			emitOrder: order,
		}, deliveryPolicyForChannel(string(ch)))
	}
	for i := range 4 {
		deliver(eventchan.ProviderItemEvent, uint64(i+1), `{"action":"delta"}`)
	}
	deliver(eventchan.WorkflowEngineState, 1, `{"paused":true}`)
	deliver(eventchan.WorkflowEngineState, 2, `{"paused":false}`)

	readWorkflowState := func(ctx context.Context, wantSeq uint64, wantData string) {
		var lastSeq uint64
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("did not receive workflow:engine-state seq=%d: %v", wantSeq, err)
			}
			done := forEachFrameEvent(t, raw, func(ch string, seq uint64, gap bool, data json.RawMessage) bool {
				if ch != string(eventchan.WorkflowEngineState) {
					return false
				}
				if gap {
					t.Fatalf("expected real payload without gap marker, got gap=true seq=%d", seq)
				}
				if seq <= lastSeq {
					t.Fatalf("workflow:engine-state out of order: seq=%d after seq=%d", seq, lastSeq)
				}
				lastSeq = seq
				if seq == 1 && string(data) != `{"paused":true}` {
					t.Fatalf("got seq=1 data=%s, want {\"paused\":true}", data)
				}
				if seq == wantSeq {
					if string(data) != wantData {
						t.Fatalf("got seq=%d data=%s, want %s", seq, data, wantData)
					}
					return true
				}
				if seq > wantSeq {
					t.Fatalf("got unexpected seq=%d > wantSeq=%d data=%s", seq, wantSeq, data)
				}
				return false
			})
			if done {
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	readWorkflowState(ctx, 2, `{"paused":false}`)

	// Deterministically verify that a coalesced deferred frame wakes an idle pump
	// and arrives over the WebSocket with no subsequent emissions.
	order++
	idleData := json.RawMessage(`{"paused":true}`)
	idleWire, err := encodeEventFrame(Event{Channel: string(eventchan.WorkflowEngineState), Seq: 3, Data: idleData})
	if err != nil {
		t.Fatal(err)
	}
	sub.noteLatestDrop(Event{
		Channel:   string(eventchan.WorkflowEngineState),
		Seq:       3,
		Data:      idleData,
		WireBytes: idleWire,
		emitOrder: order,
	})
	readWorkflowState(ctx, 3, `{"paused":true}`)
}

// TestServer_LatestOnlyOverflowPreservesOrderingOnOneSlotQueue exercises the
// live WebSocket pump with a one-slot subscriber queue under both cross-channel
// (updater:progress -> updater:ready) and same-channel (power:keepawake) bursts.
// Stale pending frames must never arrive after newer frames, and the final
// RetentionLatestOnly value must still arrive without further emissions.
func TestServer_LatestOnlyOverflowPreservesOrderingOnOneSlotQueue(t *testing.T) {
	bus := NewEventBus(DefaultRingCapacity)
	bus.subBuf = 1
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.EventBus = bus
	})
	conn := f.dial(t)
	_ = attachedSingleSubscriber(t, conn, bus)

	const rounds = 80
	go func() {
		for i := 1; i <= rounds; i++ {
			_, _ = bus.Emit(eventchan.ProviderItemEvent, map[string]any{"round": i})
			_, _ = bus.Emit(eventchan.UpdaterProgress, map[string]any{"written": i, "total": rounds, "rate": 1})
			_, _ = bus.Emit(eventchan.UpdaterReady, map[string]any{"version": fmt.Sprintf("v%d", i)})
			mode := "off"
			if i%2 == 0 {
				mode = "on"
			}
			_, _ = bus.Emit(eventchan.PowerKeepAwake, map[string]any{"mode": mode})
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var maxReadySeq, lastReadySeq, lastKeepAwakeSeq uint64
	var lastKeepAwakeMode string

	for lastKeepAwakeSeq < rounds || lastReadySeq < rounds {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read ws frame (lastKeepAwakeSeq=%d lastReadySeq=%d): %v", lastKeepAwakeSeq, lastReadySeq, err)
		}
		forEachFrameEvent(t, raw, func(ch string, seq uint64, gap bool, data json.RawMessage) bool {
			switch ch {
			case string(eventchan.UpdaterProgress):
				if gap {
					t.Fatalf("unexpected gap on updater:progress seq=%d", seq)
				}
				var p struct {
					Written uint64 `json:"written"`
				}
				if err := json.Unmarshal(data, &p); err != nil {
					t.Fatalf("unmarshal updater:progress: %v", err)
				}
				if p.Written <= maxReadySeq {
					t.Fatalf("stale updater:progress written=%d arrived after updater:ready seq=%d", p.Written, maxReadySeq)
				}
			case string(eventchan.UpdaterReady):
				if seq > lastReadySeq {
					lastReadySeq = seq
				}
				if seq > maxReadySeq {
					maxReadySeq = seq
				}
				if len(data) == 0 {
					return false
				}
				var r struct {
					Version string `json:"version"`
				}
				if err := json.Unmarshal(data, &r); err != nil {
					t.Fatalf("unmarshal updater:ready: %v", err)
				}
				var round uint64
				if _, err := fmt.Sscanf(r.Version, "v%d", &round); err == nil && round > maxReadySeq {
					maxReadySeq = round
				}
			case string(eventchan.PowerKeepAwake):
				if gap {
					t.Fatalf("unexpected gap on power:keepawake seq=%d", seq)
				}
				if seq <= lastKeepAwakeSeq {
					t.Fatalf("power:keepawake delivered out of order: seq=%d after seq=%d", seq, lastKeepAwakeSeq)
				}
				var k struct {
					Mode string `json:"mode"`
				}
				if err := json.Unmarshal(data, &k); err != nil {
					t.Fatalf("unmarshal power:keepawake: %v", err)
				}
				lastKeepAwakeSeq = seq
				lastKeepAwakeMode = k.Mode
			}
			return false
		})
	}
	if lastKeepAwakeSeq != rounds || lastKeepAwakeMode != "on" {
		t.Fatalf("final power:keepawake = (seq=%d mode=%q), want (seq=%d mode=\"on\")", lastKeepAwakeSeq, lastKeepAwakeMode, rounds)
	}
	if lastReadySeq != rounds {
		t.Fatalf("final updater:ready seq = %d, want %d (payload or gap recovery trigger)", lastReadySeq, rounds)
	}
}

// A client that vanishes mid-replay must tear the connection down, not
// wedge the handler: every write goes through writeRaw's bound and the
// read loop owns teardown. The connection's subscriber going away is
// the observable proof — it is released by runConnHandler's defer.
func TestServer_ClientDropsDuringReplay(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.EventBus = NewEventBus(DefaultRingCapacity)
	})
	// Payloads big enough that the replay can't complete inside one
	// write, so the close lands mid-stream.
	payload := strings.Repeat("x", 8*1024)
	for i := 0; i < 1000; i++ {
		if _, err := f.bus.Emit("ch1", payload); err != nil {
			t.Fatalf("emit %d: %v", i, err)
		}
	}

	url := "ws://" + f.srv.Addr() + "/ws?token=test-token"
	conn, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	buf, err := json.Marshal(ClientFrame{
		Type:             frameTypeReplay,
		LastSeqByChannel: map[string]uint64{"ch1": 0},
	})
	if err != nil {
		t.Fatalf("marshal replay: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	// Rip the socket away without reading the replay out.
	_ = conn.CloseNow()

	waitfor.Until(t, "the connection handler detaching after the client dropped mid-replay", func() bool {
		return f.bus.SubscriberCount() == 0
	})
}

func TestServer_ReplayGapMarker(t *testing.T) {
	d := NewDispatcher()
	app := &fakeApp{}
	if _, err := d.Register(app, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	bus := NewEventBus(2) // tiny ring forces eviction
	srv, err := New(Config{Dispatcher: d, EventBus: bus, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})

	// Emit 5 events into a 2-cap ring — oldest 3 evicted.
	for i := 0; i < 5; i++ {
		emitT(t, bus, "ch1", i)
	}

	url := "ws://" + srv.Addr() + "/ws?token=test-token"
	conn, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWebSocketT(t, conn)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	frame := ClientFrame{
		Type:             frameTypeReplay,
		LastSeqByChannel: map[string]uint64{"ch1": 0}, // out of window
	}
	buf, _ := json.Marshal(frame)
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatal(err)
	}

	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var f ServerFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		if f.Type != frameTypeEvent {
			continue
		}
		if !f.Gap {
			t.Fatalf("expected gap=true marker, got %+v", f)
		}
		if f.Seq != 5 {
			t.Fatalf("gap should carry head seq=5, got %d", f.Seq)
		}
		return
	}
}

// Replay frames with too many channels must be rejected at the wire
// before reaching the bus, bounding memory use for oversized input.
func TestServer_ReplayMapTooLarge(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)

	huge := make(map[string]uint64, MaxReplayChannels+1)
	for i := 0; i <= MaxReplayChannels; i++ {
		huge[fmt.Sprintf("ch%d", i)] = 0
	}
	frame := ClientFrame{
		Type:             frameTypeReplay,
		LastSeqByChannel: huge,
	}
	buf, _ := json.Marshal(frame)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("ws write: %v", err)
	}

	var resp ServerFrame
	if err := json.Unmarshal(readPastHello(t, conn), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error == nil || resp.Error.Code != ErrCodeBadParams {
		t.Fatalf("expected bad_params error frame, got %+v", resp)
	}
}

func TestServer_ConcurrentRPCs(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)

	// Drive 50 concurrent Add calls on the same connection. Each
	// expects a unique (id, result) — we serialize writes via the
	// websocket library but issue from a worker pool to exercise the
	// per-RPC goroutine in handleRPC.
	const n = 50
	type result struct {
		id   string
		val  int
		fail bool
	}
	requests := make(chan int, n)
	results := make(chan result, n)
	var wg sync.WaitGroup

	// Single reader goroutine because the WS lib doesn't support
	// concurrent reads. It collects responses and routes them by id.
	pending := make(map[string]chan ServerFrame)
	var pendingMu sync.Mutex

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var resp ServerFrame
			if err := json.Unmarshal(raw, &resp); err != nil {
				continue
			}
			if resp.Type != frameTypeRPC {
				continue
			}
			pendingMu.Lock()
			ch, ok := pending[resp.ID]
			pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}()

	// 4 workers driving the request channel.
	var writeMu sync.Mutex
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for x := range requests {
				id := fmt.Sprintf("req-%d", x)
				ch := make(chan ServerFrame, 1)
				pendingMu.Lock()
				pending[id] = ch
				pendingMu.Unlock()

				params := []json.RawMessage{
					json.RawMessage(fmt.Sprintf("%d", x)),
					json.RawMessage(fmt.Sprintf("%d", x)),
				}
				frame := ClientFrame{
					Type:     frameTypeRPC,
					ID:       id,
					MethodID: fnvHash("main.App.Add"),
					Params:   params,
				}
				buf, _ := json.Marshal(frame)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				writeMu.Lock()
				err := conn.Write(ctx, websocket.MessageText, buf)
				writeMu.Unlock()
				cancel()
				if err != nil {
					results <- result{id: id, fail: true}
					continue
				}

				select {
				case resp := <-ch:
					if resp.Error != nil {
						results <- result{id: id, fail: true}
						continue
					}
					var v int
					if err := json.Unmarshal(resp.Result, &v); err != nil {
						t.Errorf("decode result %s: %v", id, err)
						results <- result{id: id, fail: true}
						continue
					}
					results <- result{id: id, val: v}
				case <-time.After(2 * time.Second):
					results <- result{id: id, fail: true}
				}
			}
		}()
	}

	for i := 0; i < n; i++ {
		requests <- i
	}
	close(requests)
	wg.Wait()
	close(results)

	got := 0
	for r := range results {
		if r.fail {
			t.Errorf("request %s failed", r.id)
		} else {
			got++
		}
	}
	if got != n {
		t.Fatalf("got %d successes, want %d", got, n)
	}
}

func TestServer_BadFrameReturnsError(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte("not-json")); err != nil {
		t.Fatal(err)
	}
	var resp ServerFrame
	if err := json.Unmarshal(readPastHello(t, conn), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error == nil {
		t.Fatalf("expected error frame for malformed input")
	}
	if resp.Error.Code != ErrCodeBadParams {
		t.Fatalf("expected bad_params, got %s", resp.Error.Code)
	}
}

func TestServer_MethodNotFound(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)
	resp := f.rpc(t, conn, 0, "DoesNotExist")
	if resp.Error == nil {
		t.Fatalf("expected error frame")
	}
	if resp.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("expected method_not_found, got %s", resp.Error.Code)
	}
}

// Server.Start is one-shot — a second call must error rather than
// installing a parallel listener. Without this, double-Start leaked
// the first listener's goroutine and Shutdown couldn't clean it up.
func TestServer_StartTwiceIsError(t *testing.T) {
	d := NewDispatcher()
	app := &fakeApp{}
	if _, err := d.Register(app, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	bus := NewEventBus(10)
	srv, err := New(Config{Dispatcher: d, EventBus: bus, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})

	if err := srv.Start(); err == nil {
		t.Fatalf("second Start should error")
	}
	// First listener still serving.
	if !strings.Contains(srv.Addr(), ":") {
		t.Fatalf("Addr corrupted after second Start: %q", srv.Addr())
	}
}

// TestServer_AppURL_PreStartIsEmpty pins the documented contract on
// the pre-Start path: AppURL returns the empty string so callers can
// detect the not-ready state. main.go fatals on empty AppURL — that
// path stays meaningful only if AppURL really returns "" before Start
// rather than emitting a port-less fallback (which earlier code did,
// hitting port 80 and confusing users).
func TestServer_AppURL_PreStartIsEmpty(t *testing.T) {
	d := NewDispatcher()
	bus := NewEventBus(10)
	srv, err := New(Config{Dispatcher: d, EventBus: bus, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.AppURL(); got != "" {
		t.Fatalf("AppURL pre-Start = %q, want empty (so callers can fatal on missing URL)", got)
	}
}

// TestServer_AppURL_PostStartIncludesPort guarantees that the URL the
// webview actually loads always carries the resolved port. The caller
// (main.go) hands this to Wails verbatim; a port-less URL would hit
// port 80, which is unrelated to our listener.
func TestServer_AppURL_PostStartIncludesPort(t *testing.T) {
	f := newServerFixture(t)
	url := f.srv.AppURL()
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("AppURL %q does not start with http://127.0.0.1:<port>", url)
	}
	// The actual addr's port must appear in the URL.
	_, port, err := net.SplitHostPort(f.srv.Addr())
	if err != nil {
		t.Fatalf("SplitHostPort %q: %v", f.srv.Addr(), err)
	}
	if !strings.Contains(url, ":"+port+"/") {
		t.Fatalf("AppURL %q does not embed live port %q", url, port)
	}
	// The URL carries a one-time page ticket, never the session token:
	// a page URL travels through window history, shell arguments and
	// launcher logs, and what travels there must buy one cookie and
	// nothing more.
	ticket := ticketFromURL(t, url)
	if ticket == "test-token" {
		t.Fatal("AppURL put the session token on the page URL")
	}
	// Every call mints its own, so opening one URL never invalidates
	// another (the reload keybinding and `ao-harness open` both depend
	// on this).
	if second := ticketFromURL(t, f.srv.AppURL()); second == ticket {
		t.Fatal("two AppURL calls handed out the same ticket")
	}
}

// ticketFromURL pulls the page ticket out of a page URL.
func ticketFromURL(t *testing.T, pageURL string) string {
	t.Helper()
	parsed, err := neturl.Parse(pageURL)
	if err != nil {
		t.Fatalf("parse page url %q: %v", pageURL, err)
	}
	ticket := parsed.Query().Get(PageTicketParam)
	if ticket == "" {
		t.Fatalf("page url %q carries no ticket", pageURL)
	}
	return ticket
}

// TestRebind_NewAddrAccepts verifies that after Rebind, new WS
// connections route to the new listener. We rebind to a fresh ephemeral
// loopback port and confirm an RPC over the new addr succeeds.
func TestRebind_NewAddrAccepts(t *testing.T) {
	f := newServerFixture(t)
	originalAddr := f.srv.Addr()

	if err := f.srv.Rebind("127.0.0.1:0", nil); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if f.srv.Addr() == originalAddr {
		t.Fatalf("Addr did not change after rebind: %q", f.srv.Addr())
	}

	url := "ws://" + f.srv.Addr() + "/ws?token=test-token"
	conn, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatalf("dial new addr: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })

	resp := f.rpc(t, conn, 0, "Greet", "rebind")
	if resp.Error != nil {
		t.Fatalf("rpc on new addr error: %+v", resp.Error)
	}
	if string(resp.Result) != `"hello, rebind"` {
		t.Fatalf("unexpected result on new addr: %s", string(resp.Result))
	}
}

// TestRebind_OldAddrStopsAccepting verifies that after Rebind, the
// previous listener stops accepting new connections. The old listener's
// http.Server is gracefully shut down and the kernel surrenders the
// port (or, at minimum, refuses to upgrade).
func TestRebind_OldAddrStopsAccepting(t *testing.T) {
	f := newServerFixture(t)
	oldAddr := f.srv.Addr()

	if err := f.srv.Rebind("127.0.0.1:0", nil); err != nil {
		t.Fatalf("rebind: %v", err)
	}

	// Wait for the old listener's serve goroutine to wind down. The
	// retired http.Server.Shutdown is async — give it up to 2s to
	// release the port. Looping with short sleeps keeps the test fast
	// when shutdown is quick.
	waitfor.Until(t, "the old addr refusing new WS connections after rebind", func() bool {
		dialCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		// We dial bare TCP rather than a full WS handshake — even if
		// the kernel hasn't fully released the port, a conn that
		// closes immediately on accept is enough to prove the old
		// http.Server stopped serving requests.
		conn, dialErr := (&net.Dialer{}).DialContext(dialCtx, "tcp", oldAddr)
		if dialErr != nil {
			return true
		}
		// If we did connect, attempt a WS upgrade — if that fails,
		// new accepts on the old port are no longer being routed
		// through our handler stack.
		_ = conn.Close()
		wsCtx, wsCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer wsCancel()
		c, _, wsErr := websocket.Dial(wsCtx, "ws://"+oldAddr+"/ws?token=test-token", nil)
		if wsErr != nil {
			return true
		}
		_ = c.Close(websocket.StatusNormalClosure, "")
		return false
	})
}

// TestRebind_RetiredServerRefusesKeptAliveConnections verifies that a
// client holding an idle keep-alive connection to the old listener cannot
// keep issuing requests to the retired server once Rebind returns. Closing
// the listener refuses new dials, but an accepted connection is served
// until the server itself stops, and the graceful shutdown runs on its own
// goroutine. Repeated because the leak depends on that goroutine's timing.
func TestRebind_RetiredServerRefusesKeptAliveConnections(t *testing.T) {
	for iteration := 0; iteration < 50; iteration++ {
		f := newServerFixture(t)
		transport := &http.Transport{}
		client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
		oldURL := "http://" + f.srv.Addr() + HealthPath
		get := func() error {
			resp, err := client.Get(oldURL)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			return resp.Body.Close()
		}
		if err := get(); err != nil {
			t.Fatalf("iteration %d: warm keep-alive connection: %v", iteration, err)
		}
		if err := f.srv.Rebind("127.0.0.1:0", nil); err != nil {
			t.Fatalf("iteration %d: rebind: %v", iteration, err)
		}
		if err := get(); err == nil {
			t.Fatalf("iteration %d: retired server answered on a kept-alive connection", iteration)
		}
		transport.CloseIdleConnections()
	}
}

// TestRebind_ExistingWSContinues verifies that a WebSocket connection
// established before Rebind keeps working after the rebind. The
// hijacked TCP connection is owned by the handleWS goroutine; the
// old http.Server.Shutdown does not sever it.
func TestRebind_ExistingWSContinues(t *testing.T) {
	f := newServerFixture(t)
	conn := f.dial(t)

	// Confirm the connection works pre-rebind.
	resp := f.rpc(t, conn, 0, "Greet", "before")
	if resp.Error != nil {
		t.Fatalf("rpc pre-rebind: %+v", resp.Error)
	}

	if err := f.srv.Rebind("127.0.0.1:0", nil); err != nil {
		t.Fatalf("rebind: %v", err)
	}

	// Same connection, same RPC. Must succeed — the WS conn is hijacked
	// off the old listener and lives independently of the listener's
	// http.Server lifecycle.
	resp = f.rpc(t, conn, 0, "Greet", "after")
	if resp.Error != nil {
		t.Fatalf("rpc post-rebind: %+v", resp.Error)
	}
	if string(resp.Result) != `"hello, after"` {
		t.Fatalf("unexpected post-rebind result: %s", string(resp.Result))
	}
}

// TestRebind_ConcurrentWithShutdown verifies that running Rebind and
// Shutdown concurrently doesn't corrupt server state. Either the
// rebind wins and Shutdown cleans up the new listener too, or the
// shutdown wins and Rebind drops with an error.
func TestRebind_ConcurrentWithShutdown(t *testing.T) {
	d := NewDispatcher()
	app := &fakeApp{}
	if _, err := d.Register(app, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	bus := NewEventBus(10)
	srv, err := New(Config{Dispatcher: d, EventBus: bus, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}

	var rebindErr, shutdownErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		rebindErr = srv.Rebind("127.0.0.1:0", nil)
	}()
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutdownErr = srv.Shutdown(ctx)
	}()
	wg.Wait()

	// Whatever the ordering, Shutdown must complete cleanly. Rebind
	// either succeeded (and Shutdown then cleaned up its listener via
	// formerSrvs) or returned the "shut down" sentinel.
	if shutdownErr != nil {
		t.Fatalf("shutdown returned error: %v", shutdownErr)
	}
	if rebindErr != nil && !strings.Contains(rebindErr.Error(), "shut down") {
		t.Fatalf("rebind returned unexpected error: %v", rebindErr)
	}

	// A second Shutdown call must remain a no-op regardless of which
	// branch ran first, proving stopOnce / shutDown stayed coherent.
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// Shutdown without Start must not panic and must be a clean no-op.
func TestServer_ShutdownWithoutStart(t *testing.T) {
	d := NewDispatcher()
	bus := NewEventBus(10)
	srv, err := New(Config{Dispatcher: d, EventBus: bus, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown without Start should not error: %v", err)
	}
	// Idempotent.
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown should not error: %v", err)
	}
}

// TestRebind_InvalidAddrLeavesStateIntact pins the state-intact
// contract: a Rebind that fails to acquire its listener MUST leave the
// server's observable state exactly as it was. Without the contract,
// callers would have to maintain their own rollback bookkeeping on top of
// a partially-mutated server.
func TestRebind_InvalidAddrLeavesStateIntact(t *testing.T) {
	// A foreign holder on a fresh ephemeral port, different from any
	// fixture's, so the bind returns EADDRINUSE.
	foreign, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("stage foreign listener: %v", err)
	}
	defer closeT(t, foreign, "foreign")

	for _, tc := range []struct{ name, addr string }{
		// Not a valid IPv4: net.Listen rejects it before any state is mutated.
		{"invalid host", "999.999.999.999:0"},
		{"held by a foreign listener", foreign.Addr().String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServerFixture(t)
			preAddr := f.srv.Addr()
			conn := f.dial(t)
			if resp := f.rpc(t, conn, 0, "Greet", "before"); resp.Error != nil {
				t.Fatalf("rpc pre-rebind: %+v", resp.Error)
			}

			if err := f.srv.Rebind(tc.addr, nil); err == nil {
				t.Fatalf("expected rebind to %s to fail", tc.addr)
			}
			if got := f.srv.Addr(); got != preAddr {
				t.Fatalf("Addr changed after failed rebind: pre=%q post=%q", preAddr, got)
			}
			// The original WS connection still works: the failed rebind did
			// not touch the live http.Server / listener pair.
			resp := f.rpc(t, conn, 0, "Greet", "still-alive")
			if resp.Error != nil {
				t.Fatalf("rpc on original conn errored after failed rebind: %+v", resp.Error)
			}
			if string(resp.Result) != `"hello, still-alive"` {
				t.Fatalf("unexpected result on original conn: %s", string(resp.Result))
			}
		})
	}
}

// TestRebind_SamePortHostFlip pins the LAN-bind toggle's shape: from
// 127.0.0.1:N to 0.0.0.0:N and back. Linux refuses the wildcard beside
// the loopback socket unless both share the port (shareport_linux.go);
// macOS admits it. Both directions keep existing connections.
func TestRebind_SamePortHostFlip(t *testing.T) {
	remotetest.Require(t)
	f := newServerFixture(t)
	conn := f.dial(t)

	// Confirm the pre-rebind connection works.
	resp := f.rpc(t, conn, 0, "Greet", "before")
	if resp.Error != nil {
		t.Fatalf("rpc pre-rebind: %+v", resp.Error)
	}

	// Capture the live port and rebind to 0.0.0.0:<same-port>. This is
	// the exact shape SetNetworkSettings uses for the LAN-bind toggle:
	// the port is preserved across the host flip so any URL the user
	// already shared keeps working.
	_, port, err := net.SplitHostPort(f.srv.Addr())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}

	if err := f.srv.Rebind("0.0.0.0:"+port, nil); err != nil {
		t.Fatalf("rebind 127.0.0.1:%s -> 0.0.0.0:%s: %v", port, port, err)
	}

	// Existing WS connection survives — hijacked goroutines don't depend
	// on the listener.
	resp = f.rpc(t, conn, 0, "Greet", "after")
	if resp.Error != nil {
		t.Fatalf("rpc post-rebind: %+v", resp.Error)
	}
	if string(resp.Result) != `"hello, after"` {
		t.Fatalf("unexpected post-rebind result: %s", string(resp.Result))
	}

	// Flip back to loopback on the same port — the reverse direction
	// also works without leaking listeners.
	if err := f.srv.Rebind("127.0.0.1:"+port, nil); err != nil {
		t.Fatalf("rebind 0.0.0.0:%s -> 127.0.0.1:%s: %v", port, port, err)
	}
	resp = f.rpc(t, conn, 0, "Greet", "after-back")
	if resp.Error != nil {
		t.Fatalf("rpc post-second-rebind: %+v", resp.Error)
	}
}

// TestRebind_SameAddrIsNoOp documents the no-op shortcut: passing the
// current addr with no opts changes returns nil without churning the
// listener. Callers can fire Rebind blindly when settings change
// without comparing addrs themselves.
func TestRebind_SameAddrIsNoOp(t *testing.T) {
	f := newServerFixture(t)
	preAddr := f.srv.Addr()

	// Pre-rebind connection — must continue working untouched after
	// the no-op call.
	conn := f.dial(t)
	resp := f.rpc(t, conn, 0, "Greet", "before")
	if resp.Error != nil {
		t.Fatalf("rpc pre-noop: %+v", resp.Error)
	}

	if err := f.srv.Rebind(preAddr, nil); err != nil {
		t.Fatalf("rebind to same addr should be a no-op: %v", err)
	}

	if got := f.srv.Addr(); got != preAddr {
		t.Fatalf("Addr mutated on no-op rebind: pre=%q post=%q", preAddr, got)
	}

	// Same connection, same RPC.
	resp = f.rpc(t, conn, 0, "Greet", "after")
	if resp.Error != nil {
		t.Fatalf("rpc post-noop: %+v", resp.Error)
	}
}

// TestRebind_OriginPatternsTakeEffect verifies that the WS upgrader
// reads the live (post-rebind) origin allow-list, not the static
// Config value frozen at New(). This is the CSWSH guard for the
// LAN-bind toggle.
func TestRebind_OriginPatternsTakeEffect(t *testing.T) {
	f := newServerFixture(t)

	// Default (loopback) bind has no origin patterns → InsecureSkipVerify
	// → any Origin header is accepted. Tighten the policy to a single
	// allowed origin and prove the upgrader rejects everything else.
	if err := f.srv.Rebind("127.0.0.1:0", &RebindOptions{
		OriginPatterns: []string{"http://allowed.example:*"},
	}); err != nil {
		t.Fatalf("rebind with origin patterns: %v", err)
	}

	wsURL := "ws://" + f.srv.Addr() + "/ws?token=test-token"

	// Browsers send Origin on cross-origin upgrades. The websocket lib
	// uses Host as a default; we explicitly set Origin to a disallowed
	// value to drive the rejection branch.
	disallowedHeader := http.Header{}
	disallowedHeader.Set("Origin", "http://foreign.example")
	_, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: disallowedHeader,
	})
	if err == nil {
		t.Fatalf("upgrade with disallowed Origin should have been rejected")
	}

	// Sanity check: an allowed Origin still goes through.
	allowedHeader := http.Header{}
	allowedHeader.Set("Origin", "http://allowed.example:8080")
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: allowedHeader,
	})
	if err != nil {
		t.Fatalf("upgrade with allowed Origin failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
}

// TestServer_BootstrapRejectsRebindHost pins the Host check on the HTTP
// side. In loopback mode (the default) a request whose Host names
// anything but a loopback alias gets 404, so a foreign origin whose DNS
// name resolves to 127.0.0.1 cannot reach the credential exchange by
// navigating the user there — the packets arrive locally, and the Host
// gives it away.
func TestServer_BootstrapRejectsRebindHost(t *testing.T) {
	f := newServerFixture(t)

	// Forge a request with a non-loopback Host. http.Get sets Host
	// from the URL, so we go through the lower-level NewRequest path
	// to override.
	req, err := http.NewRequest("GET", "http://"+f.srv.Addr()+"/bootstrap.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "foreign.test"

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer closeT(t, resp.Body, "resp.Body")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for rebind Host, got %d", resp.StatusCode)
	}
}

// TestServer_BootstrapAcceptsLoopbackHosts walks the small set of
// loopback host names the rebind defence whitelists. All three
// canonical forms (127.0.0.1, localhost, [::1]) must reach the
// handler — the guard is for non-loopback Hosts, not all-Hosts.
func TestServer_BootstrapAcceptsLoopbackHosts(t *testing.T) {
	f := newServerFixture(t)
	cases := []string{
		"127.0.0.1",
		"localhost",
		"[::1]",
	}
	for _, host := range cases {
		t.Run(host, func(t *testing.T) {
			req, err := http.NewRequest("GET", "http://"+f.srv.Addr()+"/bootstrap.json", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			req.Header.Set("Authorization", "Bearer test-token")

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer closeT(t, resp.Body, "resp.Body")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Host %q got %d, want 200", host, resp.StatusCode)
			}
		})
	}
}

// A configured canonical domain adds exactly one accepted name. The
// proxy case is why: a TLS terminator on this machine forwards to the
// loopback bind and sends the domain in the Host header, which the
// rebind defence refused before there was a name to compare it against.
// Every other DNS name is still refused, including one that differs by a
// label, so this is an admission of the user's name and not of names.
func TestServer_BootstrapAcceptsTheCanonicalDomainAndNoOtherName(t *testing.T) {
	f := newServerFixture(t)
	f.srv.SetCanonicalHost("Backend.Example")

	get := func(t *testing.T, host string) int {
		t.Helper()
		req, err := http.NewRequest("GET", "http://"+f.srv.Addr()+"/bootstrap.json", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Authorization", "Bearer test-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer closeT(t, resp.Body, "resp.Body")
		return resp.StatusCode
	}

	// The name itself, its spelling variants, and with the port the
	// proxy dialed.
	for _, host := range []string{"backend.example", "BACKEND.example", "backend.example.", "backend.example:8443"} {
		if got := get(t, host); got != http.StatusOK {
			t.Fatalf("Host %q got %d, want 200", host, got)
		}
	}
	for _, host := range []string{"other.example", "untrusted.backend.example", "backend.example.untrusted.test"} {
		if got := get(t, host); got != http.StatusNotFound {
			t.Fatalf("Host %q got %d, want 404", host, got)
		}
	}

	// Clearing the name returns the guard to loopback-only, so a domain
	// the user removed stops being answered without a rebind.
	f.srv.SetCanonicalHost("")
	if got := get(t, "backend.example"); got != http.StatusNotFound {
		t.Fatalf("after clearing the domain, Host %q got %d, want 404", "backend.example", got)
	}
}

// TestServer_BootstrapAcceptsAnyHostInLANMode pins the LAN-bind
// release: a listener bound where the network can reach it answers any
// Host, because the user shares whatever spelling routes to it. The BIND
// is what decides that, not the origin allow-list — a boot that honored
// a persisted LAN preference set no patterns at all and answered its own
// share URL with 404 for as long as that inference stood.
func TestServer_BootstrapAcceptsAnyHostInLANMode(t *testing.T) {
	remotetest.Require(t)
	f := newServerFixture(t)

	get := func(t *testing.T) int {
		t.Helper()
		_, port, err := net.SplitHostPort(f.srv.Addr())
		if err != nil {
			t.Fatalf("split addr: %v", err)
		}
		req, err := http.NewRequest("GET", "http://127.0.0.1:"+port+"/bootstrap.json", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Non-loopback Host: on a loopback bind this is the rebind
		// defence's case and 404s.
		req.Host = "10.0.0.5"
		req.Header.Set("Authorization", "Bearer test-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer closeT(t, resp.Body, "resp.Body")
		return resp.StatusCode
	}

	if got := get(t); got != http.StatusNotFound {
		t.Fatalf("loopback bind: Host %q got %d, want 404", "10.0.0.5", got)
	}

	// An origin allow-list alone does NOT release the guard. It is not a
	// statement about who can reach this listener.
	f.srv.SetOriginPatterns([]string{"http://10.0.0.5:*"})
	if got := get(t); got != http.StatusNotFound {
		t.Fatalf("origin patterns alone released the Host guard: got %d, want 404", got)
	}

	_, port, err := net.SplitHostPort(f.srv.Addr())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	if err := f.srv.Rebind("0.0.0.0:"+port, nil); err != nil {
		t.Fatalf("rebind to the LAN bind: %v", err)
	}
	if got := f.srv.Addr(); got != "0.0.0.0:"+port {
		t.Fatalf("explicit IPv4 rebind changed socket family: %s", got)
	}
	if got := get(t); got != http.StatusOK {
		t.Fatalf("LAN bind: Host %q got %d, want 200", "10.0.0.5", got)
	}

	// And back: the guard returns with the loopback bind.
	if err := f.srv.Rebind("127.0.0.1:"+port, nil); err != nil {
		t.Fatalf("rebind back to loopback: %v", err)
	}
	if got := get(t); got != http.StatusNotFound {
		t.Fatalf("after rebinding to loopback: Host %q got %d, want 404", "10.0.0.5", got)
	}
}

// TestRebind_FormerSrvsBounded pins the cap on retained retired
// http.Servers. A pathological rebind storm (e.g. a UI bug that toggles
// BindAll repeatedly) must not accumulate http.Server instances
// indefinitely; the slice is capped at MaxRetainedFormerSrvs. We rebind
// past the cap synchronously so the goroutine that drains old entries
// after their graceful Shutdown can't beat us to the assertion.
func TestRebind_FormerSrvsBounded(t *testing.T) {
	f := newServerFixture(t)
	for i := 0; i < MaxRetainedFormerSrvs+2; i++ {
		if err := f.srv.Rebind("127.0.0.1:0", nil); err != nil {
			t.Fatalf("rebind %d: %v", i, err)
		}
	}
	f.srv.mu.Lock()
	got := len(f.srv.formerSrvs)
	f.srv.mu.Unlock()
	if got > MaxRetainedFormerSrvs {
		t.Fatalf("formerSrvs len = %d, want <= %d", got, MaxRetainedFormerSrvs)
	}
}

// TestRebind_FormerSrvsDrainsOnShutdownComplete pins the natural drain
// path: when the deferred graceful shutdown returns, the entry is
// removed from formerSrvs. Real apps spend most of their time in this
// regime — graceful shutdown completes well within 5s, the slice goes
// back to empty, and the cap is only reached when repeated rebinds outpace
// shutdown completion.
func TestRebind_FormerSrvsDrainsOnShutdownComplete(t *testing.T) {
	f := newServerFixture(t)

	if err := f.srv.Rebind("127.0.0.1:0", nil); err != nil {
		t.Fatalf("rebind: %v", err)
	}

	// The graceful shutdown the rebind kicked off runs on its own
	// goroutine. Poll until the slice drains; bounded retry so a
	// regression doesn't hang the test.
	waitfor.Until(t, "formerSrvs draining after graceful shutdown", func() bool {
		f.srv.mu.Lock()
		defer f.srv.mu.Unlock()
		return len(f.srv.formerSrvs) == 0
	})
}

// TestServer_SetOriginPatterns_LiveRotation pins the helper that
// updates the allow-list without rebinding. Callers (e.g. a future
// "trusted origins" UI) can flip the policy mid-session.
func TestServer_SetOriginPatterns_LiveRotation(t *testing.T) {
	f := newServerFixture(t)

	// Tighten the policy without rebinding.
	f.srv.SetOriginPatterns([]string{"http://only.example:*"})
	wsURL := "ws://" + f.srv.Addr() + "/ws?token=test-token"
	hdr := http.Header{}
	hdr.Set("Origin", "http://foreign.example")
	if _, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: hdr,
	}); err == nil {
		t.Fatalf("upgrade should fail under tightened policy")
	}

	// Loosen back to "any origin" by clearing.
	f.srv.SetOriginPatterns(nil)
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("upgrade should succeed under cleared policy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
}

// TestServer_HostToolingReceiverAnswersALoopbackPeer proves the
// wire-level dispatch routes a call on a RegisterOptions{LocalOnly}
// receiver from a real loopback peer through to that receiver. The
// serverFixture binds on 127.0.0.1, so any connection it accepts is by
// definition loopback — dialling it via websocket.Dial drives the same
// RemoteAddr capture path production uses.
//
// The receiver-level option is the ONLY locality gate left on the
// dispatcher (wave 6d2 deleted the per-method partition), and the
// harness is its only user, so this is the whole of what the origin
// rule now decides on a live connection.
func TestServer_HostToolingReceiverAnswersALoopbackPeer(t *testing.T) {
	d := NewDispatcher()
	if _, err := d.Register(&localOnlyReceiver{}, RegisterOptions{Package: "main", TypeName: "Harness", LocalOnly: true}); err != nil {
		t.Fatalf("register: %v", err)
	}
	bus := NewEventBus(20)
	srv, err := New(Config{Dispatcher: d, EventBus: bus, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})

	conn, _, err := websocket.Dial(context.Background(), "ws://"+srv.Addr()+"/ws?token=test-token", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })

	frame := ClientFrame{
		Type:     frameTypeRPC,
		ID:       "loopback-1",
		MethodID: fnvHash("main.Harness.Ping"),
	}
	buf, _ := json.Marshal(frame)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var resp ServerFrame
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Type != frameTypeRPC || resp.ID != "loopback-1" {
			continue
		}
		if resp.Error != nil {
			t.Fatalf("loopback peer refused a host-tooling method: %+v", resp.Error)
		}
		return
	}
}

func readAllAndClose(resp *http.Response) (_ string, err error) {
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestServer_CrossOriginIsolationHeaders(t *testing.T) {
	d := NewDispatcher()
	srv, err := New(Config{
		Dispatcher:         d,
		EventBus:           NewEventBus(20),
		Token:              "test-token",
		CrossOriginIsolate: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(ctx)
	})

	for _, path := range []string{"/"} {
		resp, err := http.Get("http://" + srv.Addr() + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = readAllAndClose(resp)
		for header, want := range map[string]string{
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Embedder-Policy": "require-corp",
			"Cross-Origin-Resource-Policy": "same-origin",
		} {
			if got := resp.Header.Get(header); got != want {
				t.Errorf("GET %s: %s = %q, want %q", path, header, got, want)
			}
		}
	}
}

func TestServer_CrossOriginIsolationOffByDefault(t *testing.T) {
	f := newServerFixture(t)
	resp, err := http.Get("http://" + f.srv.Addr() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_, _ = readAllAndClose(resp)
	for _, header := range []string{
		"Cross-Origin-Opener-Policy",
		"Cross-Origin-Embedder-Policy",
		"Cross-Origin-Resource-Policy",
	} {
		if got := resp.Header.Get(header); got != "" {
			t.Errorf("GET /: %s = %q, want unset (isolation is diagnostic opt-in)", header, got)
		}
	}
}

func TestWithAssetHeadersCachePolicy(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := withAssetHeaders(inner, CSPProduction)
	cases := []struct {
		name       string
		path       string
		remoteAddr string
		want       string
	}{
		// Loopback peers are the embedded webview: it never renavigates,
		// so caching can't pay off but WOULD pin decoded script text in
		// the renderer's in-memory HTTP cache.
		{"loopback asset v4", "/assets/index-abc.js", "127.0.0.1:54321", "no-store"},
		{"loopback asset v6", "/assets/index-abc.js", "[::1]:54321", "no-store"},
		// Remote clients reload across sessions; hashed assets are
		// content-addressed forever.
		{"remote asset", "/assets/index-abc.js", "192.168.1.50:54321", "public, max-age=31536000, immutable"},
		// The SPA shell must never be shadowed by a stale copy.
		{"shell root", "/", "127.0.0.1:54321", "no-cache, must-revalidate"},
		{"shell index", "/index.html", "192.168.1.50:54321", "no-cache, must-revalidate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.path, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.RemoteAddr = tc.remoteAddr
			rec := newHeaderRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Cache-Control"); got != tc.want {
				t.Errorf("Cache-Control = %q, want %q", got, tc.want)
			}
		})
	}
}

// headerRecorder is the minimal ResponseWriter these header tests need;
// the full httptest.ResponseRecorder would work too but the package
// currently doesn't import net/http/httptest.
type headerRecorder struct {
	h http.Header
}

func newHeaderRecorder() *headerRecorder              { return &headerRecorder{h: make(http.Header)} }
func (r *headerRecorder) Header() http.Header         { return r.h }
func (r *headerRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *headerRecorder) WriteHeader(int)             {}

// TestServer_KeepaliveHeartbeat verifies the per-connection keepalive
// loop delivers client-visible ping frames at its cadence, and that a
// healthy connection survives past a protocol-ping tick (tick 3 —
// coder/websocket answers the ping automatically inside our Read
// loop). The short cadence is fixture-scoped via Config, so parallel
// runs don't interfere.
func TestServer_KeepaliveHeartbeat(t *testing.T) {
	t.Parallel()
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.KeepaliveInterval = 30 * time.Millisecond
	})
	conn := f.dial(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pings := 0
	for pings < 4 {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read after %d pings: %v", pings, err)
		}
		var frame ServerFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if frame.Type == frameTypePing {
			pings++
		}
	}
}

func TestServer_KeepalivePongTimeoutTearsDownConnection(t *testing.T) {
	t.Parallel()
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.KeepaliveInterval = 25 * time.Millisecond
		cfg.KeepalivePongTimeout = 100 * time.Millisecond
	})
	conn := f.dial(t)

	// Don't read: coder/websocket only answers protocol pings from
	// inside Read, so a non-reading client never pongs — the half-open
	// signature from the server's perspective. The server's keepalive
	// must CloseNow the connection after its pong timeout; once it
	// does, our own reads (which first drain the buffered heartbeat
	// frames) terminate with a close error instead of running to the
	// outer deadline. Once we start reading we answer pings again, so
	// the teardown, which detaches the connection's subscriber, has to
	// have happened before then.
	waitfor.Until(t, "the server registering the subscriber", func() bool {
		return f.bus.SubscriberCount() >= 1
	})
	waitfor.Until(t, "the server tearing down the unresponsive connection", func() bool {
		return f.bus.SubscriberCount() == 0
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if err == nil {
			continue // buffered heartbeat frame
		}
		if ctx.Err() != nil {
			t.Fatalf("server never tore down the unresponsive connection: %v", err)
		}
		return // closed by the server — the behavior under test
	}
}

// newPortTestServer builds a minimal server for the bind-path tests.
func newPortTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	cfg.Dispatcher = NewDispatcher()
	cfg.EventBus = NewEventBus(10)
	cfg.Token = "t"
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv
}

// Without EphemeralPortFallback, an unavailable port is a hard failure:
// an operator who named a port must not silently land somewhere else.
func TestServer_PortInUseFailsWithoutFallback(t *testing.T) {
	squatter, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closeT(t, squatter, "squatter")

	srv := newPortTestServer(t, Config{BindAddr: "127.0.0.1", Port: squatter.Addr().(*net.TCPAddr).Port})
	if err := srv.Start(); err == nil {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
		t.Fatal("Start succeeded on an occupied port without EphemeralPortFallback")
	}
	if srv.Addr() != "" {
		t.Fatalf("failed Start left an address behind: %q", srv.Addr())
	}
}

// With the fallback opted in, an occupied port retries once on an
// ephemeral one and the caller learns where it landed from Addr().
func TestServer_PortInUseFallsBackToEphemeral(t *testing.T) {
	squatter, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closeT(t, squatter, "squatter")
	taken := squatter.Addr().(*net.TCPAddr).Port

	srv := newPortTestServer(t, Config{BindAddr: "127.0.0.1", Port: taken, EphemeralPortFallback: true})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start with fallback: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
	})

	_, portStr, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		t.Fatalf("split %q: %v", srv.Addr(), err)
	}
	got, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	if got == taken || got == 0 {
		t.Fatalf("fallback bound port %d (occupied port was %d)", got, taken)
	}
}

// The fallback is scoped to port-attributable failures. A bind address
// this host does not own must still fail loudly — retrying it on port 0
// would fail identically and only bury the cause.
func TestServer_UnusableBindAddrFailsDespiteFallback(t *testing.T) {
	srv := newPortTestServer(t, Config{BindAddr: "203.0.113.1", Port: 45123, EphemeralPortFallback: true})
	err := srv.Start()
	if err == nil {
		shutCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutCtx)
		t.Fatal("Start succeeded on an unassigned bind address")
	}
	if !strings.Contains(err.Error(), "203.0.113.1") {
		t.Fatalf("error should name the bind address, got %v", err)
	}
}

// TestAddrInUseIsNarrowerThanPortUnavailable pins the split between the
// two bind predicates. portUnavailable answers "would port 0 do better?"
// (the ephemeral fallback's question) and therefore includes EACCES;
// addrInUse answers "would another probed port help?" (the WSL probe
// loop's question) and therefore must not.
func TestAddrInUseIsNarrowerThanPortUnavailable(t *testing.T) {
	bindErr := func(errno syscall.Errno) error {
		return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)}
	}
	cases := []struct {
		name            string
		err             error
		wantInUse       bool
		wantUnavailable bool
	}{
		{"address in use", bindErr(syscall.EADDRINUSE), true, true},
		{"permission denied", bindErr(syscall.EACCES), false, true},
		{"address not available", bindErr(syscall.EADDRNOTAVAIL), false, false},
		{"not a syscall error", errors.New("dial tcp: lookup failed"), false, false},
		{"nil", nil, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := addrInUse(c.err); got != c.wantInUse {
				t.Errorf("addrInUse(%v) = %v, want %v", c.err, got, c.wantInUse)
			}
			if got := portUnavailable(c.err); got != c.wantUnavailable {
				t.Errorf("portUnavailable(%v) = %v, want %v", c.err, got, c.wantUnavailable)
			}
		})
	}
}

// TestRebind_PermissionErrorKeepsOldListener pins that a permission or
// reservation refusal fails the rebind with the live listener serving.
func TestRebind_PermissionErrorKeepsOldListener(t *testing.T) {
	const privilegedAddr = "127.0.0.1:80"
	probe, probeErr := net.Listen("tcp", privilegedAddr)
	if probeErr == nil {
		_ = probe.Close()
		t.Skip("this host lets an unprivileged process bind :80; no permission-shaped bind error available")
	}
	if !portUnavailable(probeErr) || addrInUse(probeErr) {
		t.Skipf("binding %s did not produce a permission-shaped error: %v", privilegedAddr, probeErr)
	}

	f := newServerFixture(t)
	preAddr := f.srv.Addr()
	if err := f.srv.Rebind(privilegedAddr, nil); err == nil {
		t.Fatal("Rebind bound a privileged port")
	}
	if got := f.srv.Addr(); got != preAddr {
		t.Fatalf("Addr changed after failed rebind: pre=%q post=%q", preAddr, got)
	}
	resp, err := http.Get("http://" + preAddr + HealthPath)
	if err != nil {
		t.Fatalf("live listener stopped serving after a refused rebind: %v", err)
	}
	_ = resp.Body.Close()
}

func TestServer_BootstrapAnnouncesHarnessMode(t *testing.T) {
	// The SPA keys its harness bridge on this flag, so it must be absent
	// (not false-y-but-present-and-wrong) on an ordinary boot and true on
	// a harness one.
	plain := newServerFixture(t)
	if bootstrapDoc(t, plain).Harness {
		t.Error("an ordinary boot advertised harness mode")
	}

	harness := newServerFixtureWith(t, func(cfg *Config) { cfg.Harness = true })
	if !bootstrapDoc(t, harness).Harness {
		t.Error("a harness boot did not advertise harness mode")
	}
}

// TestServer_BootstrapServesFrontendTimingOnlyInHarnessMode: a harness boot
// serves its frontend timer overrides; a harness or soak boot with none
// serves no field, and no other boot can be configured to serve one.
func TestServer_BootstrapServesFrontendTimingOnlyInHarnessMode(t *testing.T) {
	callers := map[string]int64{"unreachable-settle": 2000}
	timed := newServerFixtureWith(t, func(cfg *Config) {
		cfg.Harness = true
		cfg.FrontendTiming = callers
	})
	// The server serves what it was built with, not the caller's map.
	callers["unreachable-settle"] = 1
	callers["agent-row-linger"] = 1
	if got := bootstrapDoc(t, timed).HarnessTiming; len(got) != 1 || got["unreachable-settle"] != 2000 {
		t.Fatalf("harness manifest timing = %v, want unreachable-settle 2000", got)
	}
	longest := newServerFixtureWith(t, func(cfg *Config) {
		cfg.Harness = true
		cfg.FrontendTiming = map[string]int64{"agent-row-linger": MaxFrontendTimingMs}
	})
	if got := bootstrapDoc(t, longest).HarnessTiming["agent-row-linger"]; got != MaxFrontendTimingMs {
		t.Fatalf("the longest page timer served as %d, want %d", got, MaxFrontendTimingMs)
	}

	empty := func(cfg *Config) { cfg.FrontendTiming = map[string]int64{} }
	for name, cfg := range map[string]func(*Config){
		"ordinary":           func(*Config) {},
		"ordinary empty map": empty,
		"soak":               func(cfg *Config) { cfg.Harness = true },
		"soak empty map": func(cfg *Config) {
			cfg.Harness = true
			empty(cfg)
		},
	} {
		f := newServerFixtureWith(t, cfg)
		resp := getBootstrap(t, f.srv.Addr())
		var raw map[string]json.RawMessage
		err := json.NewDecoder(resp.Body).Decode(&raw)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: decode manifest: %v", name, err)
		}
		if timing, ok := raw["harnessTiming"]; ok {
			t.Errorf("%s boot served harnessTiming %s", name, timing)
		}
	}

	for name, cfg := range map[string]Config{
		"without harness":  {FrontendTiming: map[string]int64{"agent-row-linger": 3000}},
		"nonpositive time": {Harness: true, FrontendTiming: map[string]int64{"agent-row-linger": 0}},
		"past setTimeout":  {Harness: true, FrontendTiming: map[string]int64{"agent-row-linger": MaxFrontendTimingMs + 1}},
		"unnamed":          {Harness: true, FrontendTiming: map[string]int64{" ": 3000}},
	} {
		cfg.Dispatcher = NewDispatcher()
		cfg.EventBus = NewEventBus(20)
		if _, err := New(cfg); err == nil {
			t.Errorf("New accepted frontend timing %s", name)
		}
	}
}

func bootstrapDoc(t *testing.T, f *serverFixture) Bootstrap {
	t.Helper()
	resp := getBootstrap(t, f.srv.Addr())
	defer closeT(t, resp.Body, "resp.Body")
	if resp.StatusCode != 200 {
		t.Fatalf("bootstrap status: %d", resp.StatusCode)
	}
	var b Bootstrap
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	return b
}

// TestBootstrapCarriesTheBackendName pins the display name onto the
// manifest as well as the hello frame.
//
// Both, deliberately, and they are not redundant: a page decides what to
// label a backend before it has opened a socket, and the manifest is the
// only thing a page holding no credential can read. The hello frame is
// what a LIVE connection re-reads on every reconnect.
//
// Display only, so the assertion covers the identity beside it staying
// the identity — and the omission case, since an unreadable hostname is
// an empty answer rather than a failure.
func TestBootstrapCarriesTheBackendName(t *testing.T) {
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.BackendName = "workshop-mini"
		cfg.BackendIdentity = func() (string, string) { return "backend-1", "gen-1" }
	})
	resp := getBootstrap(t, f.srv.Addr())
	defer closeT(t, resp.Body, "resp.Body")
	var manifest Bootstrap
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if manifest.BackendName != "workshop-mini" {
		t.Fatalf("backendName = %q, want %q", manifest.BackendName, "workshop-mini")
	}
	if manifest.BackendID != "backend-1" {
		t.Fatalf("backendId = %q, want %q — the name must not displace the identity", manifest.BackendID, "backend-1")
	}
}

func TestBootstrapOmitsAnUnknownBackendName(t *testing.T) {
	f := newServerFixture(t)
	resp := getBootstrap(t, f.srv.Addr())
	defer closeT(t, resp.Body, "resp.Body")
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if strings.Contains(string(body), "backendName") {
		t.Fatalf("manifest names an unset backendName: %s", body)
	}
}

func TestRebind_RapidLANTogglesReleaseRetiredListeners(t *testing.T) {
	remotetest.Require(t)
	f := newServerFixture(t)
	conn := f.dial(t)
	// The client sees 101 before net/http marks the connection hijacked,
	// and closing an evicted former server closes what it still tracks.
	// The hello is written after the hijack, so the WebSocket exists.
	readFrameOfType(t, conn, frameTypeHello)
	_, port, err := net.SplitHostPort(f.srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	for range 25 {
		for _, host := range []string{"0.0.0.0", "127.0.0.1"} {
			if err := f.srv.Rebind(net.JoinHostPort(host, port), nil); err != nil {
				t.Fatalf("toggle to %s: %v", host, err)
			}
		}
	}
	if response := f.rpc(t, conn, 0, "Greet", "still connected"); response.Error != nil {
		t.Fatalf("existing WebSocket was lost across LAN toggles: %+v", response.Error)
	}
}

// closeT closes c and reports a failure without stopping the test, so it
// serves deferred closes and goroutines alike.
func closeT(t testing.TB, c io.Closer, what string) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close %s: %v", what, err)
	}
}

// closeWebSocketT ends a test's socket with a close handshake. A socket the
// peer already closed reports net.ErrClosed.
func closeWebSocketT(t testing.TB, conn *websocket.Conn) {
	t.Helper()
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Errorf("close websocket: %v", err)
	}
}

// closeNowT ends a test's socket without a handshake. A socket the peer
// already closed reports net.ErrClosed.
func closeNowT(t testing.TB, conn *websocket.Conn) {
	t.Helper()
	if err := conn.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Errorf("close websocket: %v", err)
	}
}
