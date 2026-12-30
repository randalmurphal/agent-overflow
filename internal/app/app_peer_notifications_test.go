package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/transport"

	"github.com/coder/websocket"
)

func TestPeerNotificationFeedPresentsAttributedAndAuthenticatesOriginAndReportsOSIdle(t *testing.T) {
	t.Parallel()

	const peerID = "11111111-1111-4111-8111-111111111111"
	const spoofedID = "22222222-2222-4222-8222-222222222222"

	var (
		mu             sync.Mutex
		subscribed     []string
		presenceStates []bool
		presenceCh     = make(chan bool, 4)
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

		// Read subscribe + replay frames from the desktop peer subscriber.
		ctx := r.Context()
		for range 2 {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var f struct {
				Type     string   `json:"type"`
				Channels []string `json:"channels"`
			}
			if err := json.Unmarshal(raw, &f); err == nil && f.Type == "subscribe" {
				mu.Lock()
				subscribed = append(subscribed, f.Channels...)
				mu.Unlock()
			}
		}

		// Complete replay handshake before streaming live frames.
		replayDone, _ := json.Marshal(map[string]any{"type": "replay"})
		_ = conn.Write(ctx, websocket.MessageText, replayDone)

		// Emit a presentation carrying a spoofed target.backendId, followed by
		// its retraction.
		sendPayload, _ := json.Marshal(notify.Send{
			ID:     "thread:t-remote",
			Kind:   notify.KindTurnComplete,
			Title:  "Fix deploy",
			Body:   "Completed",
			Target: notify.Target{Kind: notify.TargetThread, ThreadID: "t-remote", BackendID: spoofedID},
		})
		ev1, _ := json.Marshal(map[string]any{
			"type":    "event",
			"channel": notify.SendChannel,
			"seq":     11,
			"data":    json.RawMessage(sendPayload),
		})
		_ = conn.Write(ctx, websocket.MessageText, ev1)

		retractPayload, _ := json.Marshal(notify.Send{
			ID:      "thread:t-remote",
			Kind:    notify.KindTurnComplete,
			Retract: true,
		})
		ev2, _ := json.Marshal(map[string]any{
			"type":    "event",
			"channel": notify.SendChannel,
			"seq":     12,
			"data":    json.RawMessage(retractPayload),
		})
		_ = conn.Write(ctx, websocket.MessageText, ev2)

		// Read incoming presence frames carrying this desktop's OS-idle state.
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var f struct {
				Type   string `json:"type"`
				Active bool   `json:"active"`
			}
			if err := json.Unmarshal(raw, &f); err == nil && f.Type == "presence" {
				mu.Lock()
				presenceStates = append(presenceStates, f.Active)
				mu.Unlock()
				select {
				case presenceCh <- f.Active:
				default:
				}
			}
		}
	}))
	defer server.Close()

	app, recorder := newNotificationMappingApp(t)
	sendCh := make(chan notify.Send, 8)
	app.osNotifications = &signalingNotificationSender{next: recorder, ch: sendCh}
	bus := transport.NewEventBus(32)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	localSub := bus.Subscribe()
	defer localSub.Close()
	localSub.SetOriginLoopback(true)
	localSub.SetPersonalDesktop(true)
	var osActive atomic.Bool
	osActive.Store(true)
	SetOSIdleProbe(app, osActive.Load)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	leaveCh := make(chan struct{})
	app.peerNotify.idlePoll = 15 * time.Millisecond
	app.peerNotify.listHook = func() []transport.AttachedProfile {
		return []transport.AttachedProfile{{ID: peerID, BackendID: peerID, Name: "Workstation"}}
	}
	app.peerNotify.dialHook = func(ctx context.Context, id string) (*attachedbackends.PeerNotificationConn, error) {
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			return nil, err
		}
		return &attachedbackends.PeerNotificationConn{
			Conn:           conn,
			BackendID:      id,
			BackendName:    "Workstation",
			LaunchID:       "launch-1",
			ReplayBaseline: map[string]uint64{notify.SendChannel: 10},
			Leave:          leaveCh,
		}, nil
	}

	app.startPeerNotifications()
	defer app.stopPeerNotifications()

	// Wait for both presentation and retraction to land on local osNotifications.
	for i := range 2 {
		select {
		case <-sendCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for peer notification %d/2", i+1)
		}
	}
	app.notifications.queue.Wait()

	sends := recorder.snapshot()
	if len(sends) != 2 {
		t.Fatalf("recorded sends = %d (%+v), want 2", len(sends), sends)
	}
	gotPresent := sends[0]
	if gotPresent.ID != peerID+"|thread:t-remote" {
		t.Fatalf("present ID = %q, want prefixed with peerID", gotPresent.ID)
	}
	if gotPresent.Target.BackendID != peerID {
		t.Fatalf("present Target.BackendID = %q, want authenticated %q (must reject spoofed %q)", gotPresent.Target.BackendID, peerID, spoofedID)
	}
	if gotPresent.Body != "Workstation · Completed" {
		t.Fatalf("present Body = %q, want %q", gotPresent.Body, "Workstation · Completed")
	}
	gotRetract := sends[1]
	if !gotRetract.Retract || gotRetract.ID != peerID+"|thread:t-remote" {
		t.Fatalf("retract = %+v, want prefixed retraction", gotRetract)
	}

	// Verify initial active=true presence arrived, then flip to false and verify transition.
	select {
	case first := <-presenceCh:
		if !first {
			t.Fatalf("first presence active = false, want true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial presence active=true")
	}
	osActive.Store(false)
	select {
	case second := <-presenceCh:
		if second {
			t.Fatalf("second presence active = true, want false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for presence transition active=false")
	}

	mu.Lock()
	gotSub := append([]string(nil), subscribed...)
	mu.Unlock()
	if len(gotSub) != 1 || gotSub[0] != notify.SendChannel {
		t.Fatalf("subscribed channels = %v, want [%s]", gotSub, notify.SendChannel)
	}
	close(leaveCh)
}

func TestPeerNotificationFeedSkipsHeadlessServeWithoutDesktopEligibility(t *testing.T) {
	t.Parallel()
	app, _ := newNotificationMappingApp(t)
	// Simulate headless serve: osNotifications is non-nil, backends nil/ineligible,
	// eligible flag stays false.
	app.startPeerNotifications()
	defer app.stopPeerNotifications()
	app.peerNotify.mu.Lock()
	started := app.peerNotify.started
	app.peerNotify.mu.Unlock()
	if started {
		t.Fatal("headless non-eligible host started peer notification feeds")
	}
}

type signalingNotificationSender struct {
	next osNotificationSender
	ch   chan notify.Send
}

func (s *signalingNotificationSender) send(msg notify.Send) error {
	err := s.next.send(msg)
	s.ch <- msg
	return err
}
