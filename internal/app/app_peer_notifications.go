package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"

	"github.com/coder/websocket"
)

// Multi-desktop paired notification feed:
//
// A desktop host with an OS notification presenter subscribes over a single
// narrow WebSocket (`channels: ["notification:send"]`) to each paired personal
// computer. Incoming canonical facts are origin-authenticated (`Target.BackendID`
// forced to the dialed peer), namespaced as `<backendId>|<id>`, attributed with
// the computer name, and routed through `a.notifyOS` so this machine's own
// preferences, sounds, and attended-screen presence apply uniformly to local
// and remote threads alike.
//
// The same lightweight connection reports this desktop's OS-level activity
// (`presence` frame with `active: true/false`) so the paired computer holds
// phone pushes while the owner is actively working on this desktop and flushes
// them promptly when this desktop goes idle, locks, or disconnects.

const (
	peerNotifyMinBackoff  = 1 * time.Second
	peerNotifyMaxBackoff  = 30 * time.Second
	peerNotifyIdlePoll    = 10 * time.Second
	peerNotifyWriteTimout = 10 * time.Second
)

type peerNotificationFeed struct {
	mu       sync.Mutex
	started  bool
	ctx      context.Context
	cancel   context.CancelFunc
	wg       workgroup.Group
	workers  map[string]*peerNotifyWorker
	dialHook func(ctx context.Context, id string) (*attachedbackends.PeerNotificationConn, error)
	listHook func() []transport.AttachedProfile
	idlePoll time.Duration
}

type peerNotifyWorker struct {
	cancel context.CancelFunc
	wake   chan struct{}
}

type peerNotifyClientFrame struct {
	Type             string            `json:"type"`
	Channels         []string          `json:"channels,omitempty"`
	LastSeqByChannel map[string]uint64 `json:"lastSeqByChannel,omitempty"`
	Active           bool              `json:"active,omitempty"`
}

type peerNotifyEvent struct {
	Channel string          `json:"channel"`
	Seq     uint64          `json:"seq"`
	Data    json.RawMessage `json:"data"`
	Gap     bool            `json:"gap,omitempty"`
}

type peerNotifyServerFrame struct {
	Type    string            `json:"type"`
	Channel string            `json:"channel,omitempty"`
	Seq     uint64            `json:"seq,omitempty"`
	Data    json.RawMessage   `json:"data,omitempty"`
	Gap     bool              `json:"gap,omitempty"`
	Events  []peerNotifyEvent `json:"events,omitempty"`
}

// startPeerNotifications starts lightweight `notification:send` subscriptions
// to all paired computers on desktop hosts that own an OS presenter.
func (a *App) startPeerNotifications() {
	if a.osNotifications == nil {
		return
	}
	a.peerNotify.mu.Lock()
	hasHooks := a.peerNotify.dialHook != nil && a.peerNotify.listHook != nil
	if !hasHooks && (a.backends == nil || a.netReach.LoopbackOnly()) {
		a.peerNotify.mu.Unlock()
		return
	}
	if a.peerNotify.started {
		a.peerNotify.mu.Unlock()
		a.reconcilePeerNotifications()
		return
	}
	ctx, cancel := context.WithCancel(a.lifeCtx())
	a.peerNotify.ctx = ctx
	a.peerNotify.cancel = cancel
	a.peerNotify.workers = make(map[string]*peerNotifyWorker)
	a.peerNotify.started = true
	a.peerNotify.mu.Unlock()

	a.reconcilePeerNotifications()
}

func (a *App) stopPeerNotifications() {
	a.peerNotify.mu.Lock()
	if !a.peerNotify.started {
		a.peerNotify.mu.Unlock()
		return
	}
	cancel := a.peerNotify.cancel
	a.peerNotify.started = false
	a.peerNotify.workers = nil
	a.peerNotify.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.peerNotify.wg.Wait()
}

func (a *App) reconcilePeerNotifications() {
	a.peerNotify.mu.Lock()
	if !a.peerNotify.started {
		a.peerNotify.mu.Unlock()
		return
	}
	listFn := a.peerNotify.listHook
	if listFn == nil && a.backends != nil {
		listFn = a.backends.Attached
	}
	a.peerNotify.mu.Unlock()
	if listFn == nil {
		return
	}

	selfID := a.notificationBackendID()
	attached := listFn()
	wanted := make(map[string]struct{}, len(attached))
	for _, profile := range attached {
		if profile.BackendID == "" || profile.BackendID == selfID {
			continue
		}
		wanted[profile.BackendID] = struct{}{}
	}

	a.peerNotify.mu.Lock()
	if !a.peerNotify.started {
		a.peerNotify.mu.Unlock()
		return
	}
	for id, worker := range a.peerNotify.workers {
		if _, keep := wanted[id]; !keep {
			worker.cancel()
			delete(a.peerNotify.workers, id)
		}
	}
	for id := range wanted {
		if _, running := a.peerNotify.workers[id]; running {
			continue
		}
		wCtx, wCancel := context.WithCancel(a.peerNotify.ctx)
		worker := &peerNotifyWorker{
			cancel: wCancel,
			wake:   make(chan struct{}, 1),
		}
		a.peerNotify.workers[id] = worker
		peerID := id
		a.peerNotify.wg.Go(func() {
			defer wCancel()
			a.runPeerNotificationWorker(wCtx, peerID, worker.wake)
		})
	}
	a.peerNotify.mu.Unlock()
}

func (a *App) wakePeerNotification(backendID string) {
	a.peerNotify.mu.Lock()
	worker := a.peerNotify.workers[backendID]
	a.peerNotify.mu.Unlock()
	if worker != nil {
		select {
		case worker.wake <- struct{}{}:
		default:
		}
	}
}

func (a *App) runPeerNotificationWorker(ctx context.Context, backendID string, wake <-chan struct{}) {
	wait := peerNotifyMinBackoff
	var lastLaunchID string
	var lastSeq uint64

	for ctx.Err() == nil {
		started := time.Now()
		connected, err := a.runPeerNotificationConn(ctx, backendID, &lastLaunchID, &lastSeq)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, deviceclient.ErrSessionEnded) || errors.Is(err, deviceclient.ErrNoSession) {
			return
		}
		if err != nil {
			log.Printf("notifications: paired computer %s feed disconnected: %v", backendID, err)
		}
		if connected && time.Since(started) >= 5*time.Second {
			wait = peerNotifyMinBackoff
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
			wait = peerNotifyMinBackoff
		case <-timer.C:
			if wait < peerNotifyMaxBackoff {
				wait = min(wait*2, peerNotifyMaxBackoff)
			}
		}
	}
}

func (a *App) runPeerNotificationConn(
	ctx context.Context,
	backendID string,
	lastLaunchID *string,
	lastSeq *uint64,
) (bool, error) {
	a.peerNotify.mu.Lock()
	dialFn := a.peerNotify.dialHook
	idleInterval := a.peerNotify.idlePoll
	a.peerNotify.mu.Unlock()
	if dialFn == nil {
		if a.backends == nil {
			return false, errors.New("attached backends unavailable")
		}
		dialFn = a.backends.DialNotificationStream
	}
	if idleInterval <= 0 {
		idleInterval = peerNotifyIdlePoll
	}

	peerConn, err := dialFn(ctx, backendID)
	if err != nil {
		return false, err
	}
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	defer func() {
		_ = peerConn.Conn.Close(websocket.StatusNormalClosure, "")
	}()
	if peerConn.Leave != nil {
		go func() {
			select {
			case <-peerConn.Leave:
				cancelConn()
			case <-connCtx.Done():
			}
		}()
	}

	var writeMu sync.Mutex
	writeFrame := func(frame peerNotifyClientFrame) error {
		payload, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		wCtx, wCancel := context.WithTimeout(connCtx, peerNotifyWriteTimout)
		defer wCancel()
		writeMu.Lock()
		defer writeMu.Unlock()
		return peerConn.Conn.Write(wCtx, websocket.MessageText, payload)
	}

	if err := writeFrame(peerNotifyClientFrame{
		Type:     "subscribe",
		Channels: []string{notify.SendChannel},
	}); err != nil {
		return true, err
	}

	// On first connect or peer restart (LaunchID changed), seed lastSeq from
	// the peer's current head so cold-booting a laptop does not replay a
	// storm of historical toasts. On reconnect within the same launch, replay
	// from the last seen sequence so alerts missed during a brief drop arrive.
	if peerConn.LaunchID != "" && peerConn.LaunchID != *lastLaunchID {
		*lastLaunchID = peerConn.LaunchID
		*lastSeq = peerConn.ReplayBaseline[notify.SendChannel]
	}
	if err := writeFrame(peerNotifyClientFrame{
		Type:             "replay",
		LastSeqByChannel: map[string]uint64{notify.SendChannel: *lastSeq},
	}); err != nil {
		return true, err
	}

	// Report this desktop's OS-level activity to the paired computer so it
	// holds/flushes phone pushes accurately while we are working here.
	a.push.mu.Lock()
	idleProbe := a.push.osIdleActive
	a.push.mu.Unlock()
	if idleProbe != nil {
		go func() {
			last := idleProbe()
			if err := writeFrame(peerNotifyClientFrame{Type: "presence", Active: last}); err != nil {
				return
			}
			ticker := time.NewTicker(idleInterval)
			defer ticker.Stop()
			for {
				select {
				case <-connCtx.Done():
					return
				case <-ticker.C:
					cur := idleProbe()
					if cur == last {
						continue
					}
					last = cur
					if err := writeFrame(peerNotifyClientFrame{Type: "presence", Active: cur}); err != nil {
						return
					}
				}
			}
		}()
	}

	handleEvent := func(ev peerNotifyEvent) {
		if ev.Channel != notify.SendChannel {
			return
		}
		if ev.Gap {
			if ev.Seq > *lastSeq {
				*lastSeq = ev.Seq
			}
			if len(ev.Data) == 0 {
				return
			}
		}
		if ev.Seq > 0 && ev.Seq <= *lastSeq {
			return
		}
		if ev.Seq > *lastSeq {
			*lastSeq = ev.Seq
		}
		if len(ev.Data) == 0 {
			return
		}
		var send notify.Send
		if err := json.Unmarshal(ev.Data, &send); err != nil {
			log.Printf("notifications: ignore malformed frame from paired computer %s: %v", backendID, err)
			return
		}
		a.presentPeerNotification(peerConn.BackendID, peerConn.BackendName, send)
	}

	for {
		_, raw, err := peerConn.Conn.Read(connCtx)
		if err != nil {
			return true, err
		}
		var frame peerNotifyServerFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "event":
			handleEvent(peerNotifyEvent{
				Channel: frame.Channel,
				Seq:     frame.Seq,
				Data:    frame.Data,
				Gap:     frame.Gap,
			})
		case "batch":
			for _, ev := range frame.Events {
				handleEvent(ev)
			}
		}
	}
}

// presentPeerNotification authenticates, namespaces, attributes, and routes a
// paired computer's notification through this desktop's local presenter gate.
func (a *App) presentPeerNotification(backendID, backendName string, send notify.Send) {
	if err := notify.ValidateSend(send); err != nil {
		return
	}
	send.ID = backendID + "|" + send.ID
	if !send.Retract {
		// Origin authentication: never let a paired computer target another backend.
		send.Target.BackendID = backendID
		if backendName != "" {
			switch {
			case send.Body == "":
				send.Body = backendName
			case !strings.Contains(send.Body, backendName):
				send.Body = backendName + " · " + send.Body
			}
		}
	}
	if err := notify.ValidateSend(send); err != nil {
		return
	}
	a.notifications.queue.Go(func() {
		a.logNotificationFailure(a.notifyOS(send))
	})
}
