package harnessrpc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
)

// newUIQueryHarness builds the smallest Harness that can emit through its
// production Host seam. Nothing here touches the store or a provider.
func newUIQueryHarness(t *testing.T) (*Harness, *testHost, <-chan harnessUIQueryEvent) {
	t.Helper()
	emitted := make(chan harnessUIQueryEvent, 8)
	host := &testHost{}
	host.emit = func(channel eventchan.Channel, data any) {
		if channel != eventchan.HarnessUIQuery {
			return
		}
		event, ok := data.(harnessUIQueryEvent)
		if !ok {
			t.Errorf("harness:ui-query carried %T, want harnessUIQueryEvent", data)
			return
		}
		emitted <- event
	}
	return New(Config{Host: host}), host, emitted
}

func mustEmittedQuery(t *testing.T, emitted <-chan harnessUIQueryEvent) harnessUIQueryEvent {
	t.Helper()
	select {
	case event := <-emitted:
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("no harness:ui-query event was emitted")
		return harnessUIQueryEvent{}
	}
}

func TestHarnessUIQueryResolvesOnItsReply(t *testing.T) {
	h, _, emitted := newUIQueryHarness(t)

	type answer struct {
		result json.RawMessage
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		result, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport"}`))
		done <- answer{result: result, err: err}
	}()

	event := mustEmittedQuery(t, emitted)
	if string(event.Spec) != `{"v":1,"kind":"viewport"}` {
		t.Errorf("spec forwarded as %s, want it verbatim", event.Spec)
	}
	if err := h.HarnessUIQueryReply("", event.ID, json.RawMessage(`{"v":1,"panes":[]}`)); err != nil {
		t.Fatalf("HarnessUIQueryReply: %v", err)
	}

	got := <-done
	if got.err != nil {
		t.Fatalf("HarnessUIQuery: %v", got.err)
	}
	if string(got.result) != `{"v":1,"panes":[]}` {
		t.Errorf("result = %s, want it verbatim", got.result)
	}
	if h.ui.pending() != 0 {
		t.Errorf("%d waiters left parked after an answered query", h.ui.pending())
	}
}

// The timeout message names the two states a caller can actually fix.
func TestHarnessUIQueryTimesOutNamingTheMissingBridge(t *testing.T) {
	h, _, emitted := newUIQueryHarness(t)

	_, err := h.queryUI(json.RawMessage(`{"v":1,"kind":"viewport"}`), 40*time.Millisecond)
	if err == nil {
		t.Fatal("a query nobody answers must fail")
	}
	if !strings.Contains(err.Error(), "no frontend attached or harness bridge inactive") {
		t.Errorf("timeout error = %q, want it to name the missing bridge", err)
	}
	mustEmittedQuery(t, emitted) // the directive still went out
	if h.ui.pending() != 0 {
		t.Errorf("%d waiters left parked after a timeout", h.ui.pending())
	}
}

// A reply arriving after its caller gave up names an id with no waiter. It
// is dropped silently: the replying bridge did nothing wrong, and erroring
// would turn a lost race into a red test in the frontend.
func TestHarnessUIQueryReplyAfterTimeoutIsDropped(t *testing.T) {
	h, _, emitted := newUIQueryHarness(t)

	if _, err := h.queryUI(json.RawMessage(`{"v":1,"kind":"viewport"}`), 30*time.Millisecond); err == nil {
		t.Fatal("expected a timeout")
	}
	event := mustEmittedQuery(t, emitted)

	if err := h.HarnessUIQueryReply("", event.ID, json.RawMessage(`{"v":1}`)); err != nil {
		t.Errorf("a late reply must be dropped silently, got %v", err)
	}
	if err := h.HarnessUIQueryReply("", "uq-never-issued", json.RawMessage(`{}`)); err != nil {
		t.Errorf("a reply for an unknown id must be dropped silently, got %v", err)
	}
}

// Several frontends may be attached to one backend. The first reply wins;
// the second finds no waiter and is dropped, rather than blocking on a
// channel nobody is reading or overwriting an answer already returned.
func TestHarnessUIQueryFirstReplyWinsAndTheSecondIsDropped(t *testing.T) {
	h, _, emitted := newUIQueryHarness(t)

	done := make(chan json.RawMessage, 1)
	go func() {
		result, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport"}`))
		if err != nil {
			t.Errorf("HarnessUIQuery: %v", err)
		}
		done <- result
	}()
	event := mustEmittedQuery(t, emitted)

	// Both replies race the same id, exactly as two attached tabs would.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, body := range []string{`{"from":"first"}`, `{"from":"second"}`} {
		wg.Add(1)
		go func(slot int, payload string) {
			defer wg.Done()
			errs[slot] = h.HarnessUIQueryReply("", event.ID, json.RawMessage(payload))
		}(i, body)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("reply %d errored: %v", i, err)
		}
	}

	select {
	case result := <-done:
		body := string(result)
		if body != `{"from":"first"}` && body != `{"from":"second"}` {
			t.Errorf("result = %s, want one of the two replies", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the query never resolved")
	}
	if h.ui.pending() != 0 {
		t.Errorf("%d waiters left parked", h.ui.pending())
	}
}

// `{"error": "..."}` is the bridge's one reserved answer shape, so a
// refusal (unknown kind, unwhitelisted global) reads as a failed RPC rather
// than a successful empty one.
func TestHarnessUIQuerySurfacesABridgeError(t *testing.T) {
	h, _, emitted := newUIQueryHarness(t)

	done := make(chan error, 1)
	go func() {
		_, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"nope"}`))
		done <- err
	}()
	event := mustEmittedQuery(t, emitted)
	if err := h.HarnessUIQueryReply("", event.ID, json.RawMessage(`{"error":"unknown query kind \"nope\""}`)); err != nil {
		t.Fatalf("HarnessUIQueryReply: %v", err)
	}

	err := <-done
	if err == nil || !strings.Contains(err.Error(), `unknown query kind "nope"`) {
		t.Fatalf("error = %v, want the bridge's own message", err)
	}
}

func TestHarnessUIQueryRefusesMalformedInput(t *testing.T) {
	h, _, _ := newUIQueryHarness(t)

	if _, err := h.HarnessUIQuery(nil); err == nil {
		t.Error("an empty spec must be refused")
	}
	if _, err := h.HarnessUIQuery(json.RawMessage(`{oops`)); err == nil {
		t.Error("a non-JSON spec must be refused")
	}
	if err := h.HarnessUIQueryReply("", "  ", json.RawMessage(`{}`)); err == nil {
		t.Error("an empty id must be refused")
	}
	if err := h.HarnessUIQueryReply("", "uq-1", json.RawMessage(`{oops`)); err == nil {
		t.Error("a non-JSON result must be refused")
	}
}

// newBusBackedUIQueryHarness is newUIQueryHarness with a REAL event bus,
// so connectedClients answers from actual subscriber state rather than
// the no-bus fixture default.
func newBusBackedUIQueryHarness(t *testing.T) (*Harness, *transport.EventBus) {
	t.Helper()
	h, host, _ := newUIQueryHarness(t)
	bus := transport.NewEventBus(16)
	t.Cleanup(bus.Close)
	host.eventBus = bus
	return h, bus
}

// TestHarnessUIQueryFailsFastWithNoClientAttached: a bridge command run
// against a headless instance used to burn the whole 10s timeout per
// call, so a script probing twenty things waited four minutes for an
// answer the backend had at millisecond zero.
func TestHarnessUIQueryFailsFastWithNoClientAttached(t *testing.T) {
	h, bus := newBusBackedUIQueryHarness(t)
	if bus.SubscriberCount() != 0 {
		t.Fatalf("fixture has %d subscribers, want a headless bus", bus.SubscriberCount())
	}

	started := time.Now()
	_, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport"}`))
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("a query with no client attached must fail")
	}
	// Same sentence the timeout produces — it names the two states a
	// caller can fix, and only the latency changed.
	if !strings.Contains(err.Error(), "no frontend attached or harness bridge inactive") {
		t.Errorf("error = %q, want it to name the missing bridge", err)
	}
	if elapsed >= harnessUIQueryTimeout {
		t.Fatalf("query took %s — it waited out the full %s timeout", elapsed, harnessUIQueryTimeout)
	}
	if elapsed > 2*time.Second {
		t.Errorf("query took %s, want the ~%s grace", elapsed, harnessUIQueryNoClientGrace)
	}
	if h.ui.pending() != 0 {
		t.Errorf("%d waiters left parked after a fast fail", h.ui.pending())
	}
}

// TestHarnessUIQueryWaitsWhileAClientIsAttached: a connected client whose
// bundle carries no bridge is indistinguishable from a slow one, so the
// fast path must not fire — shortening THAT wait would break a query
// issued against a page still hydrating its panes.
func TestHarnessUIQueryWaitsWhileAClientIsAttached(t *testing.T) {
	h, bus := newBusBackedUIQueryHarness(t)
	sub := bus.Subscribe()
	defer sub.Close()

	started := time.Now()
	_, err := h.queryUI(json.RawMessage(`{"v":1,"kind":"viewport"}`), 2*harnessUIQueryNoClientGrace)
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("a query nobody answers must still fail")
	}
	if !strings.Contains(err.Error(), "timed out after") {
		t.Errorf("error = %q, want the ordinary timeout", err)
	}
	if elapsed < harnessUIQueryNoClientGrace {
		t.Fatalf("query returned in %s — the fast path fired with a client attached", elapsed)
	}
}

// TestHarnessUIQueryAnswersInsideTheGrace: a client that attaches during
// page load, or a bridge quick enough to answer within the grace, must
// get its answer rather than a refusal.
func TestHarnessUIQueryAnswersInsideTheGrace(t *testing.T) {
	h, host, _ := newUIQueryHarness(t)
	bus := transport.NewEventBus(16)
	t.Cleanup(bus.Close)
	host.eventBus = bus

	// Re-hook the emitter so the reply can be sent from the emit itself,
	// which lands inside the grace window.
	host.emit = func(channel eventchan.Channel, data any) {
		if channel != eventchan.HarnessUIQuery {
			return
		}
		event, ok := data.(harnessUIQueryEvent)
		if !ok {
			return
		}
		go func() {
			_ = h.HarnessUIQueryReply("", event.ID, json.RawMessage(`{"v":1,"panes":[]}`))
		}()
	}

	result, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport"}`))
	if err != nil {
		t.Fatalf("a reply inside the grace was refused: %v", err)
	}
	if string(result) != `{"v":1,"panes":[]}` {
		t.Fatalf("result = %s", result)
	}
}

func TestHarnessRegisterPageRejectsWrongMarker(t *testing.T) {
	h, _, _ := newUIQueryHarness(t)
	h.pageMarker = "instance-marker"
	if _, err := h.HarnessRegisterPage(pageConnection(t), "page-1", "other-marker", "http://127.0.0.1:4321"); err == nil {
		t.Fatal("a page from another harness instance must be refused")
	}
}

func TestHarnessUIQueryTargetsOneRegisteredPage(t *testing.T) {
	h, host, emitted := newUIQueryHarness(t)
	bus := transport.NewEventBus(16)
	t.Cleanup(bus.Close)
	host.eventBus = bus
	h.pageMarker = "instance-marker"
	for _, id := range []string{"page-1", "page-2"} {
		if _, err := h.HarnessRegisterPage(pageConnection(t), id, h.pageMarker, "http://127.0.0.1:4321"); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	done := make(chan json.RawMessage, 1)
	go func() {
		result, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport","pageId":"page-1"}`))
		if err != nil {
			t.Errorf("HarnessUIQuery: %v", err)
		}
		done <- result
	}()
	event := mustEmittedQuery(t, emitted)
	if event.PageID != "page-1" {
		t.Fatalf("query targeted page %q, want page-1", event.PageID)
	}
	if err := h.HarnessUIQueryReply("page-2", event.ID, json.RawMessage(`{"from":"wrong"}`)); err != nil {
		t.Fatalf("wrong page reply: %v", err)
	}
	select {
	case result := <-done:
		t.Fatalf("wrong page resolved query with %s", result)
	case <-time.After(20 * time.Millisecond):
	}
	if err := h.HarnessUIQueryReply("page-1", event.ID, json.RawMessage(`{"from":"right"}`)); err != nil {
		t.Fatalf("right page reply: %v", err)
	}
	select {
	case result := <-done:
		if string(result) != `{"from":"right"}` {
			t.Fatalf("result = %s", result)
		}
	case <-time.After(time.Second):
		t.Fatal("right page did not resolve query")
	}
}

// TestHarnessUIQueryNamingALoadingPageWaitsForItsRegistration: a caller
// can read a page id from the URL before that page's socket registers it.
// The named query waits the same grace an unnamed one does, then fails
// naming the page.
func TestHarnessUIQueryNamingALoadingPageWaitsForItsRegistration(t *testing.T) {
	h, host, emitted := newUIQueryHarness(t)
	bus := transport.NewEventBus(16)
	t.Cleanup(bus.Close)
	host.eventBus = bus
	h.pageMarker = "instance-marker"

	done := make(chan error, 1)
	go func() {
		_, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport","pageId":"page-1"}`))
		done <- err
	}()
	// The query waits on pageChanged, which no page has made yet.
	waitfor.Until(t, "the query to wait for its page", func() bool {
		h.ui.mu.Lock()
		defer h.ui.mu.Unlock()
		return h.ui.pageChanged != nil
	})
	if _, err := h.HarnessRegisterPage(pageConnection(t), "page-1", h.pageMarker, "http://127.0.0.1:4321"); err != nil {
		t.Fatalf("register page-1: %v", err)
	}
	event := mustEmittedQuery(t, emitted)
	if event.PageID != "page-1" {
		t.Fatalf("query targeted page %q, want page-1", event.PageID)
	}
	if err := h.HarnessUIQueryReply("page-1", event.ID, json.RawMessage(`{"v":1}`)); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("query naming a page that registered inside the grace: %v", err)
	}

	start := time.Now()
	_, err := h.HarnessUIQuery(json.RawMessage(`{"v":1,"kind":"viewport","pageId":"page-2"}`))
	if err == nil || !strings.Contains(err.Error(), `frontend page "page-2" is not registered`) {
		t.Fatalf("query naming an absent page: err = %v", err)
	}
	if elapsed := time.Since(start); elapsed < harnessUIQueryNoClientGrace || elapsed > 5*harnessUIQueryNoClientGrace {
		t.Fatalf("absent page failed after %s, want the ~%s grace", elapsed, harnessUIQueryNoClientGrace)
	}
}

// pageConnection is a call context on a connection of its own, which ends
// with the test, as a page's socket does.
func pageConnection(t *testing.T) context.Context {
	t.Helper()
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	t.Cleanup(state.RunCleanups)
	return ctx
}

// TestHarnessRegisterPageBelongsToItsConnection: a page registered over a
// connection is removed when that connection ends; one that came over no
// connection, or over a connection already closing, records nothing, since
// nothing would remove it; and a page whose socket reconnected and
// registered again is the new connection's alone, so the old one's end
// leaves it registered.
func TestHarnessRegisterPageBelongsToItsConnection(t *testing.T) {
	h, _, _ := newUIQueryHarness(t)
	h.pageMarker = "instance-marker"
	register := func(ctx context.Context) error {
		_, err := h.HarnessRegisterPage(ctx, "page-1", h.pageMarker, "http://127.0.0.1:4321")
		return err
	}
	registered := func() bool {
		for _, page := range h.ui.pageIDs() {
			if page.PageID == "page-1" {
				return true
			}
		}
		return false
	}

	if err := register(context.Background()); !errors.Is(err, transport.ErrNoConnection) {
		t.Fatalf("register over no connection = %v, want ErrNoConnection", err)
	}
	closing, closingState := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	closingState.RunCleanups()
	if err := register(closing); !errors.Is(err, transport.ErrConnectionClosing) {
		t.Fatalf("register over a closing connection = %v, want ErrConnectionClosing", err)
	}
	if registered() {
		t.Fatal("a refused registration recorded the page")
	}

	first, firstState := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	if err := register(first); err != nil {
		t.Fatal(err)
	}
	firstState.RunCleanups()
	if registered() {
		t.Fatal("the page outlived its connection")
	}

	old, oldState := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	reconnected, reconnectedState := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	if err := register(old); err != nil {
		t.Fatal(err)
	}
	if err := register(reconnected); err != nil {
		t.Fatal(err)
	}
	if oldState.Bound("harness-page:page-1") {
		t.Fatal("the connection the page moved away from still holds its release")
	}
	oldState.RunCleanups()
	if !registered() {
		t.Fatal("the old connection's end removed a page the new one holds")
	}
	reconnectedState.RunCleanups()
	if registered() {
		t.Fatal("the page outlived the connection that holds it")
	}
}

// pending reports how many queries are parked.
func (b *harnessUIBridge) pending() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.waiters)
}
