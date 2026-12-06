//go:build noremote

package attachedbackends

import "context"

// StartNetworkWatch runs the wall-clock sleep-jump watcher in noremote builds
// without linking tailscale.com/net/netmon. Stopped by Close.
func (m *Manager) StartNetworkWatch() {
	m.netWatchMu.Lock()
	defer m.netWatchMu.Unlock()
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed || m.netWatchStop != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.netWatchStop = cancel
	runClockJumpWatch(ctx, &m.renewals, m.NotifyNetworkChange)
}
