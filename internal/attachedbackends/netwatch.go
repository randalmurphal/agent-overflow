//go:build !noremote

package attachedbackends

import (
	"context"
	"log"

	"tailscale.com/net/netmon"
	"tailscale.com/types/logger"
	"tailscale.com/util/eventbus"
)

// StartNetworkWatch monitors OS network-interface changes and sleep/wake time
// jumps via tailscale.com/net/netmon so unreachable paired computers probe
// immediately on wake or network transition. Falls back to a wall-clock jump
// ticker if netmon cannot initialize. Stopped by Close.
func (m *Manager) StartNetworkWatch() {
	m.netWatchMu.Lock()
	defer m.netWatchMu.Unlock()
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed || m.netWatchStop != nil {
		return
	}
	bus := eventbus.New()
	mon, err := netmon.New(bus, logger.Discard)
	if err != nil {
		bus.Close()
		log.Printf("attachedbackends: network monitor unavailable, falling back to sleep watcher: %v", err)
		ctx, cancel := context.WithCancel(context.Background())
		m.netWatchStop = cancel
		runClockJumpWatch(ctx, &m.renewals, m.NotifyNetworkChange)
		return
	}
	unregister := mon.RegisterChangeCallback(func(delta *netmon.ChangeDelta) {
		if shouldNotifyNetworkDelta(delta) {
			m.NotifyNetworkChange()
		}
	})
	mon.Start()
	m.netWatchStop = func() {
		unregister()
		_ = mon.Close()
		bus.Close()
	}
}

func shouldNotifyNetworkDelta(delta *netmon.ChangeDelta) bool {
	if delta == nil || delta.IsInitialState {
		return false
	}
	return delta.TimeJumped() || delta.DefaultInterfaceChanged || delta.InterfaceIPsChanged || delta.RebindLikelyRequired
}
