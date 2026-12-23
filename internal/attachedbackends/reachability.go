package attachedbackends

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
)

// Two-phase backoff bounds for the single per-computer reachability prober:
// fast exponential retries (1s -> 30s) for the first five minutes (or one minute
// after an OS wake/network-change signal), then flat five-minute checks while
// dormant. Hysteresis (probeStableAfter) prevents a peer that passes /healthz
// while failing real traffic from looping at probeRetryMin. Variables so tests
// can exercise the probe loop without wall-clock waits.
var (
	probeRetryMin        = time.Second
	probeActiveMax       = 30 * time.Second
	probeDormantAfter    = 5 * time.Minute
	probeWakeActiveFor   = time.Minute
	probeDormantInterval = 5 * time.Minute
	probeStableAfter     = 30 * time.Second
	probeDemandFloor     = 30 * time.Second
	probeAttemptTimeout  = 20 * time.Second
	probeAfter           = time.After
	probeNow             = time.Now
)

// probeSignal orders pending prober control signals by priority so a passive
// nudge can never overwrite a pending active reset or OS wake signal.
type probeSignal uint8

const (
	probeSignalNone probeSignal = iota
	probeSignalPassiveNudge
	probeSignalResetActive
	probeSignalWakeNetwork
)

// markUnreachable transitions a carrier from reachable to unreachable after a
// transport-level failure. It parks background session renewal (no open socket
// needs keeping alive while the peer is offline) and starts the single
// credential-free /healthz prober. If the carrier was only reachable for less
// than probeStableAfter, it resumes the existing prober ladder so a flapping
// peer backs off instead of looping at probeRetryMin.
func (c *carrier) markUnreachable(err error) {
	if c.life != nil && c.life.Err() != nil {
		return
	}
	c.reachMu.Lock()
	if c.left {
		c.reachMu.Unlock()
		return
	}
	c.unreachableErr = err
	if c.unreachable {
		c.reachMu.Unlock()
		return
	}
	now := probeNow()
	c.unreachable = true
	c.lastProbeAt = now
	// A peer that dropped may restart onto a different protocol version. Drop
	// any cached compatible verdict and reset mismatch backoff so recovery
	// probes fresh; LastHealth is cleared below outside reachMu.
	if c.peerProtoVerdict == transport.ProtocolCompatible {
		c.peerProtoVerdict = ""
	}
	c.protoProbeAt = time.Time{}
	c.protoProbeDelay = 0
	stable := c.reachableAt.IsZero() || now.Sub(c.reachableAt) >= probeStableAfter
	if stable || c.probeDelay == 0 {
		c.probeDelay = probeRetryMin
		c.probeWindowUntil = now.Add(probeDormantAfter)
	}
	stopRenewal := c.stopRenewal
	c.stopRenewal = func() {}
	c.renewalRunning = false
	c.startProbeLocked()
	c.reachMu.Unlock()

	c.client.ClearLastHealth()
	if stopRenewal != nil {
		stopRenewal()
	}
	log.Printf("attachedbackends: computer %s unreachable: %v", c.id, err)
}

// markReachable transitions a carrier from unreachable back to reachable,
// stops its prober, restarts background session renewal, and notifies the UI
// so it reconnects immediately rather than waiting out a dormant timer.
func (c *carrier) markReachable() {
	c.reachMu.Lock()
	if !c.unreachable || c.left {
		c.reachMu.Unlock()
		return
	}
	c.unreachable = false
	c.unreachableErr = nil
	c.reachableAt = probeNow()
	c.pendingSignal = probeSignalNone
	stopProbe := c.stopProbe
	c.stopProbe = func() {}
	c.probing = false
	c.probeGen++
	c.startRenewalLocked()
	c.reachMu.Unlock()

	if stopProbe != nil {
		stopProbe()
	}
	log.Printf("attachedbackends: computer %s reachable", c.id)
	if c.onReachable != nil {
		c.onReachable()
	}
}

func (c *carrier) unreachableError() (error, bool) {
	c.reachMu.Lock()
	defer c.reachMu.Unlock()
	if !c.unreachable {
		return nil, false
	}
	return c.unreachableErr, true
}

func (c *carrier) signalProbe(sig probeSignal) {
	c.reachMu.Lock()
	if !c.unreachable || c.left {
		c.reachMu.Unlock()
		return
	}
	if sig > c.pendingSignal {
		c.pendingSignal = sig
	}
	ch := c.probeCh
	c.reachMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// nudgeProbeFromPassiveDemand nudges the prober when a passive manifest poll
// hits the unreachable cache (so connected remote browsers that cannot receive
// loopback-only SetReachable events still drive timely checks), floored by
// probeDemandFloor so background polling cannot storm.
func (c *carrier) nudgeProbeFromPassiveDemand() {
	c.reachMu.Lock()
	now := probeNow()
	if !c.unreachable || c.left || now.Sub(c.lastProbeAt) < probeDemandFloor {
		c.reachMu.Unlock()
		return
	}
	c.lastProbeAt = now
	if probeSignalPassiveNudge > c.pendingSignal {
		c.pendingSignal = probeSignalPassiveNudge
	}
	ch := c.probeCh
	c.reachMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// resetProber restarts the prober's active fast ladder (1s -> 30s for 5m)
// without firing an immediate duplicate probe, for when a live ForceProbe
// just failed.
func (c *carrier) resetProber() {
	c.signalProbe(probeSignalResetActive)
}

// startProbeLocked starts the per-carrier reachability prober. Caller holds
// c.reachMu and has verified !c.left.
func (c *carrier) startProbeLocked() {
	if c.probing || c.left || c.wg == nil {
		return
	}
	if c.probeCh == nil {
		c.probeCh = make(chan struct{}, 1)
	}
	ctx, cancel := context.WithCancel(c.life)
	gen := c.probeGen + 1
	if !c.wg.Go(func() {
		defer cancel()
		c.runProbeLoop(ctx, gen)
	}) {
		cancel()
		return
	}
	c.probing = true
	c.probeGen = gen
	c.stopProbe = cancel
}

func (c *carrier) runProbeLoop(ctx context.Context, gen uint64) {
	defer func() {
		c.reachMu.Lock()
		if c.probeGen == gen {
			c.probing = false
			c.stopProbe = func() {}
		}
		c.reachMu.Unlock()
	}()

	c.reachMu.Lock()
	probeCh := c.probeCh
	c.reachMu.Unlock()

	for {
		c.reachMu.Lock()
		// Consume any queued reset before scheduling the next wait so an
		// overlapping ForceProbe does not arm one stale wait first.
		if c.pendingSignal == probeSignalResetActive {
			c.pendingSignal = probeSignalNone
			c.probeDelay = probeRetryMin
			c.probeWindowUntil = probeNow().Add(probeDormantAfter)
			select {
			case <-probeCh:
			default:
			}
		}
		delay := c.probeDelay
		if delay == 0 {
			delay = probeRetryMin
			c.probeDelay = delay
		}
		windowUntil := c.probeWindowUntil
		c.reachMu.Unlock()

		wait := delay
		if !probeNow().Before(windowUntil) {
			wait = probeDormantInterval
		}

		fromTimer := false
		select {
		case <-ctx.Done():
			return
		case <-probeCh:
			if ctx.Err() != nil {
				return
			}
			c.reachMu.Lock()
			sig := c.pendingSignal
			c.pendingSignal = probeSignalNone
			now := probeNow()
			switch sig {
			case probeSignalResetActive:
				c.probeDelay = probeRetryMin
				c.probeWindowUntil = now.Add(probeDormantAfter)
				c.reachMu.Unlock()
				continue
			case probeSignalWakeNetwork:
				c.probeDelay = probeRetryMin
				if wakeUntil := now.Add(probeWakeActiveFor); wakeUntil.After(c.probeWindowUntil) {
					c.probeWindowUntil = wakeUntil
				}
			case probeSignalPassiveNudge:
				// Keep existing delay and window; probe once immediately.
			case probeSignalNone:
				c.reachMu.Unlock()
				continue
			}
			c.reachMu.Unlock()
		case <-probeAfter(wait):
			if ctx.Err() != nil {
				return
			}
			fromTimer = true
		}

		c.reachMu.Lock()
		c.lastProbeAt = probeNow()
		c.reachMu.Unlock()

		probeCtx, cancel := context.WithTimeout(ctx, probeAttemptTimeout)
		err := c.client.Probe(probeCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil || errors.Is(err, deviceclient.ErrPeerStarting) {
			// Update protocol compatibility only from a verified /healthz
			// observation (never when the peer is still starting with empty
			// backendId and no refreshed LastHealth).
			if err == nil {
				_ = c.recordHealthFromClient()
			}
			// Advance probeDelay before marking reachable so a flapping peer
			// that answers /healthz but immediately fails real traffic resumes
			// at the next backoff rung rather than looping at probeRetryMin.
			c.reachMu.Lock()
			if c.probeDelay == 0 {
				c.probeDelay = probeRetryMin
			}
			c.probeDelay = min(c.probeDelay*2, probeActiveMax)
			c.reachMu.Unlock()
			c.markReachable()
			return
		}
		if fromTimer {
			c.reachMu.Lock()
			if c.probeDelay == 0 {
				c.probeDelay = probeRetryMin
			}
			c.probeDelay = min(c.probeDelay*2, probeActiveMax)
			c.reachMu.Unlock()
		}
		if errors.Is(err, deviceclient.ErrSessionEnded) {
			return
		}
		c.reachMu.Lock()
		if c.unreachable {
			c.unreachableErr = err
		}
		c.reachMu.Unlock()
	}
}

// NotifyNetworkChange wakes every unreachable paired computer's prober and
// resets it to a short fast ladder (probeWakeActiveFor), for OS sleep/wake and
// network-interface changes.
func (m *Manager) NotifyNetworkChange() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	held := make([]*carrier, 0, len(m.carriers))
	for _, c := range m.carriers {
		held = append(held, c)
	}
	m.mu.Unlock()
	for _, c := range held {
		c.invalidateProtocolVerdict()
		if _, down := c.unreachableError(); down {
			c.signalProbe(probeSignalWakeNetwork)
		}
	}
}

var (
	clockWatchInterval = 10 * time.Second
	clockWatchCeiling  = 30 * time.Second
	clockWatchNow      = time.Now
)

// runClockJumpWatch runs a lightweight cross-platform wall-clock jump detector
// as a fallback when netmon is unavailable or omitted (noremote builds).
func runClockJumpWatch(ctx context.Context, wg *workgroup.Group, onJump func()) {
	interval := clockWatchInterval
	ceiling := clockWatchCeiling
	nowFn := clockWatchNow
	wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		lastWall := nowFn().Round(0)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				nowWall := nowFn().Round(0)
				elapsed := nowWall.Sub(lastWall)
				lastWall = nowWall
				if elapsed >= ceiling {
					onJump()
				}
			}
		}
	})
}

// errCachedUnreachable is the answer for a computer still marked
// unreachable: named as this installation calls it, with its stable ID for
// the log.
func errCachedUnreachable(session deviceclient.Session, cause error) error {
	if cause == nil {
		return fmt.Errorf("attachedbackends: %s (%s) is unreachable", session.DisplayName(), session.BackendID)
	}
	return fmt.Errorf("attachedbackends: %s (%s) is unreachable: %w", session.DisplayName(), session.BackendID, cause)
}
