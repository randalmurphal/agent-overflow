package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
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
// A desktop host with an active desktop/launcher presenter subscribes over one
// narrow WebSocket (`channels: ["notification:send"]`) to each personal paired
// computer (`ConnectedOwnDeviceIDs`). Incoming canonical facts are reconciled
// through the shared `notify.StreamCursor` (handling live-before-replay, gap
// ties, restart baselines, and silent folded catch-up), origin-authenticated
// (`Target.BackendID` forced to the dialed peer), namespaced with
// `notify.ScopedID`, attributed with the computer's current display name, and
// routed through `a.notifyOS`.
//
// The same lightweight connection reports `a.localDesktopActive()` on its
// `presence` frame so the paired computer holds phone pushes while the owner
// is active on this desktop (native OS idle on macOS/Windows, or loopback
// launcher/SPA activity on WSL/Linux) without ever feeding remote activity
// back in a cycle.

const (
	peerNotifyMinBackoff    = 1 * time.Second
	peerNotifyMaxBackoff    = 30 * time.Second
	peerNotifyOfflineWait   = 5 * time.Minute
	peerNotifyIdlePoll      = 10 * time.Second
	peerNotifyWriteTimeout  = 10 * time.Second
	peerNotifyReplayTimeout = 15 * time.Second
	maxPendingPeerNotifies  = 64
)

type peerNotificationFeed struct {
	mu       sync.Mutex
	eligible bool
	started  bool
	ctx      context.Context
	cancel   context.CancelFunc
	wg       workgroup.Group
	workers  map[string]*peerNotifyWorker
	dialHook func(ctx context.Context, id string) (*attachedbackends.PeerNotificationConn, error)
	listHook func() []transport.AttachedProfile
	idlePoll time.Duration
	pending  chan struct{}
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

// SetPeerNotificationsEnabled marks this process as owning a real desktop
// notification surface (native desktop window in boot/desktop.go or the WSL
// launcher's headless backend in boot/boot.go), as opposed to standalone
// headless `serve` (boot/serve.go) or test harnesses.
func SetPeerNotificationsEnabled(a *App, enabled bool) {
	a.peerNotify.mu.Lock()
	a.peerNotify.eligible = enabled
	a.peerNotify.mu.Unlock()
}

// startPeerNotifications starts lightweight `notification:send` subscriptions
// to all personal paired computers. Runs inside startUnattendedWork (after the
// supervisor activation gate commits), never during initStores.
func (a *App) startPeerNotifications() {
	if a.osNotifications == nil {
		return
	}
	a.peerNotify.mu.Lock()
	hasHooks := a.peerNotify.dialHook != nil && a.peerNotify.listHook != nil
	if !hasHooks && (!a.peerNotify.eligible || a.backends == nil || a.netReach.LoopbackOnly()) {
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
	a.peerNotify.pending = make(chan struct{}, maxPendingPeerNotifies)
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
	selfID := a.notificationBackendID()
	var wanted map[string]struct{}
	if listFn != nil {
		profiles := listFn()
		wanted = make(map[string]struct{}, len(profiles))
		for _, p := range profiles {
			if p.BackendID != "" && p.BackendID != selfID {
				wanted[p.BackendID] = struct{}{}
			}
		}
	} else if a.backends != nil {
		// Only dial personal own-device computers — never shared/guest pairings.
		ids, err := a.backends.ConnectedOwnDeviceIDs()
		if err != nil {
			a.peerNotify.mu.Unlock()
			log.Printf("notifications: list personal paired computers: %v", err)
			return
		}
		wanted = make(map[string]struct{}, len(ids))
		for _, id := range ids {
			if id != "" && id != selfID {
				wanted[id] = struct{}{}
			}
		}
	} else {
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
	cursor := notify.NewStreamCursor(true)

	for ctx.Err() == nil {
		started := time.Now()
		connected, err := a.runPeerNotificationConn(ctx, backendID, cursor)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("notifications: paired computer %s feed disconnected: %v", backendID, err)
		}
		// Never exit permanently on transient session errors while the worker
		// is still registered; membership changes own worker cancellation.
		// When the peer is offline or protocol-mismatched, park on SetReachable
		// wakes (with a 5m fallback) instead of hammering every 30s.
		nextWait := wait
		if !connected && (deviceclient.IsUnreachable(err) || isProtocolMismatch(err)) {
			nextWait = peerNotifyOfflineWait
		} else if connected && time.Since(started) >= 5*time.Second {
			wait = peerNotifyMinBackoff
			nextWait = wait
		} else if errors.Is(err, notify.ErrStreamReconnect) {
			nextWait = peerNotifyMinBackoff
		}
		timer := time.NewTimer(nextWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
			wait = peerNotifyMinBackoff
		case <-timer.C:
			if nextWait == wait && wait < peerNotifyMaxBackoff {
				wait = min(wait*2, peerNotifyMaxBackoff)
			}
		}
	}
}

func isProtocolMismatch(err error) bool {
	_, ok := transport.AsProtocolMismatch(err)
	return ok
}

func (a *App) runPeerNotificationConn(
	ctx context.Context,
	backendID string,
	cursor *notify.StreamCursor,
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
	var connWG workgroup.Group
	defer func() {
		cancelConn()
		_ = peerConn.Conn.Close(websocket.StatusNormalClosure, "")
		connWG.Wait()
	}()
	if peerConn.Leave != nil {
		connWG.Go(func() {
			select {
			case <-peerConn.Leave:
				cancelConn()
			case <-connCtx.Done():
			}
		})
	}

	var writeMu sync.Mutex
	writeFrame := func(frame peerNotifyClientFrame) error {
		payload, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		wCtx, wCancel := context.WithTimeout(connCtx, peerNotifyWriteTimeout)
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

	replayFrom := cursor.BeginConnection(peerConn.LaunchID, peerConn.ReplayBaseline[notify.SendChannel])
	if err := writeFrame(peerNotifyClientFrame{
		Type:             "replay",
		LastSeqByChannel: map[string]uint64{notify.SendChannel: replayFrom},
	}); err != nil {
		return true, err
	}

	// Report THIS desktop's own local activity (OS-idle probe on macOS/Windows,
	// or loopback launcher/SPA activity on WSL/Linux — never remote peers) so
	// the paired computer holds/flushes phone pushes accurately.
	connWG.Go(func() {
		last := a.localDesktopActive()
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
				cur := a.localDesktopActive()
				if cur == last {
					continue
				}
				last = cur
				if err := writeFrame(peerNotifyClientFrame{Type: "presence", Active: cur}); err != nil {
					return
				}
			}
		}
	})

	dispatchSends := func(sends []notify.Send) {
		for _, send := range sends {
			// Bind accepted frames to the pairing/worker context (ctx), not the
			// single socket (connCtx), so an ordinary disconnect right after the
			// cursor advances does not drop already-accepted notifications while
			// unpair or shutdown still cancels queued presentations immediately.
			a.presentPeerNotification(ctx, peerConn.BackendID, peerConn.BackendName, send)
		}
	}

	replayDone := false
	replayDeadline := time.Now().Add(peerNotifyReplayTimeout)
	for {
		readCtx := connCtx
		var readCancel context.CancelFunc
		if !replayDone {
			readCtx, readCancel = context.WithDeadline(connCtx, replayDeadline)
		}
		_, raw, err := peerConn.Conn.Read(readCtx)
		if readCancel != nil {
			readCancel()
		}
		if err != nil {
			return true, err
		}
		var frame peerNotifyServerFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "replay":
			replayDone = true
			sends, err := cursor.EndReplay()
			if err != nil {
				return true, err
			}
			dispatchSends(sends)
		case "event":
			if frame.Channel != notify.SendChannel {
				continue
			}
			sends, err := cursor.Push(notify.StreamEvent{
				Seq:  frame.Seq,
				Data: frame.Data,
				Gap:  frame.Gap,
			})
			if err != nil {
				return true, err
			}
			dispatchSends(sends)
		case "batch":
			for _, ev := range frame.Events {
				if ev.Channel != notify.SendChannel {
					continue
				}
				sends, err := cursor.Push(notify.StreamEvent{
					Seq:  ev.Seq,
					Data: ev.Data,
					Gap:  ev.Gap,
				})
				if err != nil {
					return true, err
				}
				dispatchSends(sends)
			}
		}
	}
}

func (a *App) currentPeerDisplayName(backendID, fallback string) string {
	if a.backends != nil {
		if profile, ok, err := a.backends.Lookup(backendID); err == nil && ok && profile.Name != "" {
			return profile.Name
		}
	}
	return fallback
}

// presentPeerNotification authenticates, namespaces, attributes, and routes a
// paired computer's notification through this desktop's local presenter gate.
func (a *App) presentPeerNotification(connCtx context.Context, backendID, fallbackName string, send notify.Send) {
	if connCtx.Err() != nil {
		return
	}
	if err := notify.ValidateSend(send); err != nil {
		log.Printf("notifications: drop invalid frame from paired computer %s: %v", backendID, err)
		return
	}
	send.ID = notify.ScopedID(backendID, send.ID)
	if !send.Retract {
		// Origin authentication: never let a paired computer target another backend.
		send.Target.BackendID = backendID
		if name := a.currentPeerDisplayName(backendID, fallbackName); name != "" {
			if send.Body == "" {
				send.Body = name
			} else {
				send.Body = name + " · " + send.Body
			}
		}
	}
	if err := notify.ValidateSend(send); err != nil {
		log.Printf("notifications: drop invalid scoped frame from paired computer %s: %v", backendID, err)
		return
	}

	// Bound queued peer work so a misbehaving peer cannot flood the shared
	// local notification queue.
	pending := a.peerNotify.pending
	if pending != nil {
		select {
		case pending <- struct{}{}:
		default:
			log.Printf("notifications: peer notification queue saturated; dropping frame from %s", backendID)
			return
		}
	}
	a.notifications.queue.Go(func() {
		if pending != nil {
			defer func() { <-pending }()
		}
		if connCtx.Err() != nil {
			return
		}
		a.logNotificationFailure(a.notifyOS(send))
	})
}
