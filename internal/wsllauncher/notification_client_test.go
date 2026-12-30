package wsllauncher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/notify"

	"github.com/coder/websocket"
)

func TestNotificationClientReconnectsReplaysAndPostsActivation(t *testing.T) {
	target := notify.Target{Kind: "thread", ThreadID: "thread-123"}
	presented := make(chan notify.Send, 2)
	activation := make(chan notify.Target, 1)
	serverErrors := make(chan error, 4)
	var connections atomic.Int32
	var replayMu sync.Mutex
	var replaySeqs []uint64

	stub := &wsStub{t: t}
	server := httptest.NewServer(stub.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		conn, err := stub.accept(w, r)
		if err != nil {
			if !errors.Is(err, errStubClosed) {
				serverErrors <- err
			}
			return
		}
		defer closeStubConn(t, conn)
		connection := connections.Add(1)

		_, raw, err := conn.Read(r.Context())
		if err != nil {
			serverErrors <- err
			return
		}
		var subscribe notificationClientFrame
		if err := json.Unmarshal(raw, &subscribe); err != nil {
			serverErrors <- err
			return
		}
		if subscribe.Type != "subscribe" || len(subscribe.Channels) != 1 || subscribe.Channels[0] != notify.PresentChannel {
			serverErrors <- &testNotificationClientError{"unexpected notification subscription"}
			return
		}
		_, raw, err = conn.Read(r.Context())
		if err != nil {
			serverErrors <- err
			return
		}
		var replay notificationClientFrame
		if err := json.Unmarshal(raw, &replay); err != nil {
			serverErrors <- err
			return
		}
		replayMu.Lock()
		replaySeqs = append(replaySeqs, replay.LastSeqByChannel[notify.PresentChannel])
		replayMu.Unlock()

		sequence := uint64(connection)
		payload, _ := json.Marshal(notify.Send{
			ID:     "notification-" + string(rune('0'+connection)),
			Kind:   notify.KindTurnComplete,
			Title:  "Ready",
			Body:   "Open it",
			Target: target,
		})
		frame, _ := json.Marshal(notificationServerFrame{
			notificationEvent: notificationEvent{
				Channel: notify.PresentChannel,
				Seq:     sequence,
				Data:    payload,
			},
			Type: "event",
		})
		if err := conn.Write(r.Context(), websocket.MessageText, frame); err != nil {
			serverErrors <- err
			return
		}
		replayComplete, _ := json.Marshal(notificationServerFrame{Type: "replay"})
		if err := conn.Write(r.Context(), websocket.MessageText, replayComplete); err != nil {
			serverErrors <- err
			return
		}
		if connection == 1 {
			return
		}

		_, raw, err = conn.Read(r.Context())
		if err != nil {
			serverErrors <- err
			return
		}
		var rpc notificationClientFrame
		if err := json.Unmarshal(raw, &rpc); err != nil {
			serverErrors <- err
			return
		}
		if rpc.Type != "rpc" || rpc.Method != "NotificationActivated" || len(rpc.Params) != 1 {
			serverErrors <- &testNotificationClientError{"unexpected activation RPC"}
			return
		}
		var gotTarget notify.Target
		if err := json.Unmarshal(rpc.Params[0], &gotTarget); err != nil {
			serverErrors <- err
			return
		}
		activation <- gotTarget
		response, _ := json.Marshal(notificationServerFrame{Type: "rpc", ID: rpc.ID})
		if err := conn.Write(r.Context(), websocket.MessageText, response); err != nil {
			serverErrors <- err
		}
	}))
	t.Cleanup(func() {
		server.Close()
		stub.close()
	})

	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL:      "ws" + strings.TrimPrefix(server.URL, "http"),
		Token:      "test-token",
		Present:    func(send notify.Send) error { presented <- send; return nil },
		MinBackoff: time.Millisecond,
		MaxBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNotificationClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(ctx)

	for want := 1; want <= 2; want++ {
		select {
		case got := <-presented:
			if got.Target != target {
				t.Fatalf("presented target = %#v, want %#v", got.Target, target)
			}
		case err := <-serverErrors:
			t.Fatalf("stub server: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for presentation %d", want)
		}
	}

	activateCtx, activateCancel := context.WithTimeout(context.Background(), time.Second)
	defer activateCancel()
	if err := client.Activate(activateCtx, target); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	select {
	case got := <-activation:
		if got != target {
			t.Fatalf("activation target = %#v, want %#v", got, target)
		}
	case <-time.After(time.Second):
		t.Fatal("stub server did not receive activation RPC")
	}

	replayMu.Lock()
	defer replayMu.Unlock()
	if len(replaySeqs) < 2 || replaySeqs[0] != 0 || replaySeqs[1] != 1 {
		t.Fatalf("replay sequences = %v, want prefix [0 1]", replaySeqs)
	}
}

func TestNotificationClientSequenceGapKeepsReplayCheckpoint(t *testing.T) {
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL:   "ws://127.0.0.1/ws",
		Token:   "test-token",
		Present: func(notify.Send) error { return nil },
		Logf:    t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.cursor.SetLastSeq(4)
	err = client.handleEvent(notificationEvent{
		Channel: notify.PresentChannel,
		Seq:     6,
		Data:    json.RawMessage(`null`),
	})
	if err == nil || !strings.Contains(err.Error(), "sequence gap") {
		t.Fatalf("handleEvent error = %v, want sequence gap", err)
	}
	if client.cursor.LastSeq() != 4 {
		t.Fatalf("last sequence = %d, want checkpoint 4 preserved", client.cursor.LastSeq())
	}
}

func TestNotificationClientAcceptsReplayGapWithoutWedging(t *testing.T) {
	presented := make([]string, 0, 2)
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL: "ws://127.0.0.1/ws",
		Token: "test-token",
		Present: func(send notify.Send) error {
			presented = append(presented, send.ID)
			return nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Evicted replay ring: server reports standalone Gap at head=20 after lastSeq=4.
	client.cursor.SetLastSeq(4)
	if err := client.handleReplayEvents([]notificationEvent{{
		Channel: notify.PresentChannel,
		Seq:     20,
		Gap:     true,
		Data:    json.RawMessage(`null`),
	}}); err != nil {
		t.Fatalf("evicted replay gap returned error (would wedge bridge): %v", err)
	}
	if client.cursor.LastSeq() != 20 {
		t.Fatalf("lastSeq = %d, want 20", client.cursor.LastSeq())
	}
	payload21, _ := json.Marshal(notify.Send{
		ID: "after-eviction", Kind: notify.KindTurnComplete, Title: "Ready", Target: notify.Target{Kind: "none"},
	})
	if err := client.handleEvent(notificationEvent{
		Channel: notify.PresentChannel, Seq: 21, Data: payload21,
	}); err != nil {
		t.Fatalf("live frame after evicted gap: %v", err)
	}

	// Restarted backend ring-absent reset: Gap at seq=0 resets lastSeq so seq=1 passes.
	if err := client.handleReplayEvents([]notificationEvent{{
		Channel: notify.PresentChannel,
		Seq:     0,
		Gap:     true,
	}}); err != nil {
		t.Fatalf("ring-absent gap reset returned error: %v", err)
	}
	if client.cursor.LastSeq() != 0 {
		t.Fatalf("lastSeq after reset = %d, want 0", client.cursor.LastSeq())
	}
	payload1, _ := json.Marshal(notify.Send{
		ID: "after-restart", Kind: notify.KindTurnComplete, Title: "Ready", Target: notify.Target{Kind: "none"},
	})
	if err := client.handleEvent(notificationEvent{
		Channel: notify.PresentChannel, Seq: 1, Data: payload1,
	}); err != nil {
		t.Fatalf("live frame after restart gap: %v", err)
	}
	if got := strings.Join(presented, ","); got != "after-eviction,after-restart" {
		t.Fatalf("presented = %q, want after-eviction,after-restart", got)
	}
}

func TestNotificationClientReplayGapEdgeCases(t *testing.T) {
	t.Run("interleaved live frame at gap head presents in either arrival order", func(t *testing.T) {
		payload20, _ := json.Marshal(notify.Send{
			ID: "live-at-20", Kind: notify.KindTurnComplete, Title: "Ready", Target: notify.Target{Kind: "none"},
		})
		gap20 := notificationEvent{Channel: notify.PresentChannel, Seq: 20, Gap: true, Data: json.RawMessage(`null`)}
		live20 := notificationEvent{Channel: notify.PresentChannel, Seq: 20, Data: payload20}

		for _, tc := range []struct {
			name   string
			events []notificationEvent
		}{
			{"live before gap", []notificationEvent{live20, gap20}},
			{"gap before live", []notificationEvent{gap20, live20}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var presented []string
				client, err := NewNotificationClient(NotificationClientConfig{
					WSURL: "ws://127.0.0.1/ws", Token: "test-token",
					Present: func(send notify.Send) error { presented = append(presented, send.ID); return nil },
					Logf:    t.Logf,
				})
				if err != nil {
					t.Fatal(err)
				}
				client.cursor.SetLastSeq(4)
				if err := client.handleReplayEvents(tc.events); err != nil {
					t.Fatalf("handleReplayEvents: %v", err)
				}
				if got := strings.Join(presented, ","); got != "live-at-20" {
					t.Fatalf("presented = %q, want live-at-20", got)
				}
				if client.cursor.LastSeq() != 20 {
					t.Fatalf("lastSeq = %d, want 20", client.cursor.LastSeq())
				}
			})
		}
	})

	t.Run("cursor above restarted backend head resets to 0 for reconnect replay", func(t *testing.T) {
		client, err := NewNotificationClient(NotificationClientConfig{
			WSURL: "ws://127.0.0.1/ws", Token: "test-token",
			Present: func(notify.Send) error { return nil },
			Logf:    t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.cursor.SetLastSeq(50)
		err = client.handleReplayEvents([]notificationEvent{{
			Channel: notify.PresentChannel, Seq: 3, Gap: true, Data: json.RawMessage(`null`),
		}})
		if err == nil {
			t.Fatal("expected error forcing reconnect replay from 0")
		}
		if client.cursor.LastSeq() != 0 {
			t.Fatalf("lastSeq = %d, want 0", client.cursor.LastSeq())
		}
	})

	t.Run("live subscriber overflow gap returns error to reconnect and replay", func(t *testing.T) {
		client, err := NewNotificationClient(NotificationClientConfig{
			WSURL: "ws://127.0.0.1/ws", Token: "test-token",
			Present: func(notify.Send) error { return nil },
			Logf:    t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.cursor.SetLastSeq(10)
		err = client.handleEvent(notificationEvent{
			Channel: notify.PresentChannel, Seq: 25, Gap: true, Data: json.RawMessage(`null`),
		})
		if err == nil {
			t.Fatal("expected live overflow gap to force reconnect replay")
		}
		if client.cursor.LastSeq() != 10 {
			t.Fatalf("lastSeq = %d, want 10 preserved for replay", client.cursor.LastSeq())
		}
	})
}

func TestNotificationClientOrdersLiveEventBehindReplayEvent(t *testing.T) {
	presented := make([]string, 0, 2)
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL: "ws://127.0.0.1/ws",
		Token: "test-token",
		Present: func(send notify.Send) error {
			presented = append(presented, send.ID)
			return nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	event := func(seq uint64) notificationEvent {
		payload, marshalErr := json.Marshal(notify.Send{
			ID:     "notification-" + string(rune('0'+seq)),
			Kind:   notify.KindTurnComplete,
			Title:  "Ready",
			Target: notify.Target{Kind: "none"},
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return notificationEvent{Channel: notify.PresentChannel, Seq: seq, Data: payload}
	}

	if err := client.handleReplayEvents([]notificationEvent{event(2), event(1)}); err != nil {
		t.Fatalf("handleReplayEvents: %v", err)
	}
	if got, want := strings.Join(presented, ","), "notification-1,notification-2"; got != want {
		t.Fatalf("presentation order = %q, want %q", got, want)
	}
}

// The banner's sound answer crosses the process boundary INTACT. The backend
// resolves it against its own screen's settings (App.notifyOS) and this side
// only carries it, so a frame that loses `silent` on the way through would
// make every bridged toast play the Windows sound on top of the app's cue.
//
// Raw JSON rather than a marshalled notify.Send: the wire is what the
// launcher decodes, and a round-trip through the Go shape would pass even if
// the field were dropped from the struct tag.
func TestABridgedNotificationCarriesItsSilentAnswer(t *testing.T) {
	presented := make([]notify.Send, 0, 2)
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL: "ws://127.0.0.1/ws",
		Token: "test-token",
		Present: func(send notify.Send) error {
			presented = append(presented, send)
			return nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}

	silent := `{"id":"thread:t1","kind":"turn-complete","title":"Ready","body":"Completed",` +
		`"target":{"kind":"none"},"silent":true}`
	if err := client.handleEvent(notificationEvent{
		Channel: notify.PresentChannel, Seq: 1, Data: json.RawMessage(silent),
	}); err != nil {
		t.Fatalf("handleEvent: %v", err)
	}
	// An absent field is the other answer, not a missing one: the banner
	// carries the platform's default sound.
	audible := `{"id":"thread:t2","kind":"turn-complete","title":"Ready","body":"Completed",` +
		`"target":{"kind":"none"}}`
	if err := client.handleEvent(notificationEvent{
		Channel: notify.PresentChannel, Seq: 2, Data: json.RawMessage(audible),
	}); err != nil {
		t.Fatalf("handleEvent: %v", err)
	}

	if len(presented) != 2 {
		t.Fatalf("presented %d notifications, want 2", len(presented))
	}
	if !presented[0].Silent {
		t.Fatalf("presented[0] = %+v, want Silent", presented[0])
	}
	if presented[1].Silent {
		t.Fatalf("presented[1] = %+v, want the platform sound", presented[1])
	}
}

// A retraction carrying the field is refused by the shared admission check
// rather than presented: there is no banner for a sound to ride on.
func TestABridgedRetractionCarryingSilentIsDropped(t *testing.T) {
	presented := 0
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL:   "ws://127.0.0.1/ws",
		Token:   "test-token",
		Present: func(notify.Send) error { presented++; return nil },
		Logf:    t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	frame := `{"id":"thread:t1","kind":"turn-complete","retract":true,"silent":true}`
	if err := client.handleEvent(notificationEvent{
		Channel: notify.PresentChannel, Seq: 1, Data: json.RawMessage(frame),
	}); err != nil {
		t.Fatalf("handleEvent = %v, want nil (an invalid payload must not kill the connection)", err)
	}
	if presented != 0 {
		t.Fatalf("presented %d notifications, want none", presented)
	}
}

type testNotificationClientError struct{ message string }

func (e *testNotificationClientError) Error() string { return e.message }
