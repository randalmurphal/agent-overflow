package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agent-overflow/internal/eventchan"
)

func readNextServerFrame(t *testing.T, conn *websocket.Conn) ServerFrame {
	t.Helper()
	var frame ServerFrame
	if err := json.Unmarshal(readPastHello(t, conn), &frame); err != nil {
		t.Fatalf("decode server frame: %v", err)
	}
	return frame
}

func TestDefaultInboundReadLimitIsSmallerThanOutboundLimit(t *testing.T) {
	t.Parallel()
	if DefaultInboundReadLimit <= 0 || DefaultInboundReadLimit >= DefaultReadLimit {
		t.Fatalf("DefaultInboundReadLimit = %d, DefaultReadLimit = %d; want 0 < inbound < outbound", DefaultInboundReadLimit, DefaultReadLimit)
	}
}

func TestInboundWSFrameExceedingReadLimitIsRejected(t *testing.T) {
	t.Parallel()
	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.ReadLimit = 4096
	})

	conn := f.dial(t)

	// A small valid frame within ReadLimit succeeds.
	sendFrame(t, conn, ClientFrame{Type: frameTypeReplay, ID: "ok-1"})
	got := readNextServerFrame(t, conn)
	if got.Type != frameTypeReplay || got.ID != "ok-1" {
		t.Fatalf("got frame %+v, want replay ack ok-1", got)
	}

	// An inbound frame past ReadLimit must be rejected by the server and
	// close the connection.
	oversized, err := json.Marshal(ClientFrame{
		Type:   frameTypeRPC,
		ID:     "too-big",
		Method: "Echo",
		Params: []json.RawMessage{json.RawMessage(`"` + strings.Repeat("a", 8192) + `"`)},
	})
	if err != nil {
		t.Fatalf("marshal oversized frame: %v", err)
	}
	writeCtx, writeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer writeCancel()
	if err := conn.Write(writeCtx, websocket.MessageText, oversized); err != nil {
		t.Fatalf("write oversized frame: %v", err)
	}

	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	_, _, err = conn.Read(readCtx)
	if err == nil {
		t.Fatal("connection remained open after oversized inbound frame")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed out waiting for close frame after oversized inbound frame: %v", err)
	}
	if status := websocket.CloseStatus(err); status != websocket.StatusMessageTooBig {
		t.Fatalf("close status = %v (err=%v), want %v", status, err, websocket.StatusMessageTooBig)
	}
}

func TestHandleReplayPreFiltersUnsubscribedAndUnscopedChannels(t *testing.T) {
	t.Parallel()
	allowedChan := eventchan.ProviderItemEvent    // ScopeThreadsRead (granted + subscribed)
	unsubscribedChan := eventchan.SettingsUpdated // ScopeSettingsRead (granted, not subscribed)
	unscopedChan := eventchan.TerminalOutput      // ScopeTerminalOperate (not granted)

	f := newServerFixtureWith(t, func(cfg *Config) {
		cfg.Sessions = &testSessionAuthority{
			resolve: func(r *http.Request) (string, bool) {
				for _, cred := range SessionCredentials(r) {
					if cred == "replay-filter-cred" {
						return "sess-replay-filter", true
					}
				}
				return "", len(SessionCredentials(r)) == 0
			},
			check: func(id string) SessionStatus {
				if id == "sess-replay-filter" {
					return SessionStatus{Scopes: []string{string(ScopeThreadsRead), string(ScopeSettingsRead)}}
				}
				return SessionStatus{Refusal: "unknown_session"}
			},
			admits: func(string, string) bool { return true },
		}
	})

	var replayMu sync.Mutex
	var requestedByBus [][]string
	f.bus.onReplay = func(m map[string]uint64) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		replayMu.Lock()
		requestedByBus = append(requestedByBus, keys)
		replayMu.Unlock()
	}

	if _, err := f.bus.Emit(allowedChan, "visible-1"); err != nil {
		t.Fatalf("emit allowed: %v", err)
	}
	if _, err := f.bus.Emit(unsubscribedChan, "unsub-1"); err != nil {
		t.Fatalf("emit unsubscribed: %v", err)
	}
	if _, err := f.bus.Emit(unscopedChan, "secret-terminal-1"); err != nil {
		t.Fatalf("emit unscoped: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws://"+f.srv.Addr()+"/ws?token=test-token", &websocket.DialOptions{
		HTTPHeader: http.Header{
			SessionCredentialHeader: []string{"replay-filter-cred"},
		},
	})
	if err != nil {
		t.Fatalf("dial: %v (resp=%v)", err, resp)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })

	// Narrow subscription to allowedChan only.
	sendFrame(t, conn, ClientFrame{Type: frameTypeSubscribe, ID: "sub-1", Channels: []string{string(allowedChan)}})

	// Request replay for all three channels, including unsubscribed and
	// unscoped channels. Because handleReplay pre-filters before calling
	// EventBus.Replay, only allowedChan is replayed; the others produce
	// neither events nor gap markers.
	sendFrame(t, conn, ClientFrame{
		Type: frameTypeReplay,
		ID:   "rep-1",
		LastSeqByChannel: map[string]uint64{
			string(allowedChan):      0,
			string(unsubscribedChan): 0,
			string(unscopedChan):     999,
		},
	})

	var replayed []string
	for {
		raw := readPastHello(t, conn)
		var envelope struct {
			Type    string        `json:"type"`
			ID      string        `json:"id"`
			Channel string        `json:"channel"`
			Events  []ServerFrame `json:"events"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatalf("decode server frame: %v", err)
		}
		if envelope.Type == frameTypeEvent {
			replayed = append(replayed, envelope.Channel)
		} else if envelope.Type == frameTypeBatch {
			for _, ev := range envelope.Events {
				replayed = append(replayed, ev.Channel)
			}
		} else if envelope.Type == frameTypeReplay && envelope.ID == "rep-1" {
			break
		}
	}
	if len(replayed) != 1 || replayed[0] != string(allowedChan) {
		t.Fatalf("replayed channels = %v, want [%s]", replayed, allowedChan)
	}
	replayMu.Lock()
	defer replayMu.Unlock()
	if len(requestedByBus) != 1 || !slices.Equal(requestedByBus[0], []string{string(allowedChan)}) {
		t.Fatalf("channels passed to EventBus.Replay = %v, want [[%s]] (unscoped/unsubscribed channels must be filtered before Replay)", requestedByBus, allowedChan)
	}
}

func TestHandleReplayRateLimitsStormsWithoutBlockingEmptyBarriers(t *testing.T) {
	t.Parallel()
	f := newServerFixture(t)
	if _, err := f.bus.Emit(eventchan.ProviderItemEvent, "payload"); err != nil {
		t.Fatalf("emit item event: %v", err)
	}

	conn := f.dial(t)

	// Empty replay frames (synchronization barriers) are never rate-limited.
	for i := range defaultReplayBurst + 4 {
		id := "empty-" + string(rune('a'+i))
		barrier(t, conn, id)
	}

	// Non-empty replays succeed up to defaultReplayBurst, then a tight
	// cursor=0 storm is refused with ErrCodeClientOverloaded.
	var refused bool
	for i := range defaultReplayBurst + 3 {
		id := "storm-" + string(rune('a'+i))
		sendFrame(t, conn, ClientFrame{
			Type:             frameTypeReplay,
			ID:               id,
			LastSeqByChannel: map[string]uint64{string(eventchan.ProviderItemEvent): 0},
		})
		for {
			frame := readNextServerFrame(t, conn)
			if frame.Type == frameTypeReplay && frame.ID == id {
				break
			}
			if frame.Error != nil && frame.ID == id {
				if frame.Error.Code != ErrCodeClientOverloaded {
					t.Fatalf("unexpected error frame: %+v", frame.Error)
				}
				refused = true
				break
			}
		}
		if refused {
			break
		}
	}
	if !refused {
		t.Fatalf("tight cursor=0 replay loop was not rate-limited after %d requests", defaultReplayBurst+3)
	}
}
