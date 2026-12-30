package app

import (
	"context"
	"slices"
	"time"

	"agent-overflow/internal/notify"
)

// Active-desktop phone push holding:
//
//   - Away (no active personal desktop): push to phones immediately (0s).
//   - Active at a personal desktop (OS-level input within 2 min on macOS or
//     Windows, or recent in-page input on a browser/Linux desktop):
//       * Finished / Problems notifications hold in memory until the user
//         reads/retracts them (dropped with zero relay traffic) OR the last
//         active personal desktop goes idle, locks, or disconnects (flushed
//         immediately).
//       * Needs-you notifications (approvals, attention flags, workflow
//         attention) hold for at most urgentPushHoldCap (60s), escalating to
//         phones if still unresolved, or flushing immediately on departure.
//         Replacements for the same ID preserve the original 60s deadline so
//         repeated flags cannot postpone escalation.
//
// All hold map mutations run exclusively on `a.push.queue`, so timers and
// activity edges never race with delivery or retraction.

const (
	urgentPushHoldCap     = 60 * time.Second
	localIdlePollInterval = 5 * time.Second
	maxHeldPushes         = 128
)

type pushTimer interface {
	Stop() bool
}

type pushClock interface {
	AfterFunc(d time.Duration, f func()) pushTimer
}

type realPushClock struct{}

func (realPushClock) AfterFunc(d time.Duration, f func()) pushTimer {
	return time.AfterFunc(d, f)
}

type heldPush struct {
	gen         uint64
	backendID   string
	backendName string
	send        notify.Send
	escalate    pushTimer
}

func isUrgentPushKind(kind notify.Kind) bool {
	switch kind {
	case notify.KindApprovalNeeded, notify.KindThreadAttention, notify.KindWorkflowAttention:
		return true
	case notify.KindTurnComplete, notify.KindError, notify.KindProviderSignedOut, notify.KindAppUpdate:
		return false
	default:
		return false
	}
}

func (a *App) pushClock() pushClock {
	a.push.mu.Lock()
	c := a.push.clock
	a.push.mu.Unlock()
	if c != nil {
		return c
	}
	return realPushClock{}
}

// SetOSIdleProbe installs the platform OS-idle probe (called by desktop boot
// with osidle.ActiveNow when osidle.Supported() is true; left nil on platforms
// without an OS idle source or in headless/harness/unit-test boots unless
// explicitly injected).
func SetOSIdleProbe(a *App, probe func() bool) {
	a.push.mu.Lock()
	a.push.osIdleActive = probe
	a.push.mu.Unlock()
}

// HasOSIdleProbe reports whether an authoritative OS-idle probe is installed.
func HasOSIdleProbe(a *App) bool {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	return a.push.osIdleActive != nil
}

// localDesktopActive reports whether THIS desktop machine itself is actively
// attended by the user (never consulting remote peer subscribers, so two
// paired computers can never keep each other active in a cycle):
//   - When a native OS-idle probe is installed (macOS/Windows desktop), the OS
//     probe is authoritative for this machine: locking the screen or idling
//     past 2 minutes overrides any lingering in-page active bit immediately.
//   - Otherwise (WSL backend where the Windows launcher sends OS-idle over
//     loopback, or Linux desktop where the SPA sends in-page input), loopback
//     personal-desktop subscriber activity answers.
func (a *App) localDesktopActive() bool {
	bus := a.eventBus.Load()
	if bus == nil {
		return false
	}
	a.push.mu.Lock()
	probe := a.push.osIdleActive
	a.push.mu.Unlock()
	if probe != nil {
		return bus.HasLoopbackPersonalDesktop() && probe()
	}
	return bus.HasActiveLoopbackPersonalDesktop()
}

// hasActivePersonalDesktop reports whether the owner is currently active at
// any personal desktop or browser (local desktop OR a paired own-device peer).
func (a *App) hasActivePersonalDesktop() bool {
	if a.localDesktopActive() {
		return true
	}
	bus := a.eventBus.Load()
	return bus != nil && bus.HasActiveRemotePersonalDesktop()
}

// onPersonalDesktopInactive is called by EventBus when the last active
// personal-desktop subscriber goes inactive, loses personal membership, or
// disconnects.
func (a *App) onPersonalDesktopInactive() {
	if a.store == nil || a.currentPushSender() == nil {
		return
	}
	a.push.queue.Go(a.checkHeldPushActivity)
}

// holdPush stores a presentation on the push queue until retracted, escalated
// (60s for Needs-you kinds), or flushed when the desktop goes idle.
// Runs exclusively on a.push.queue.
func (a *App) holdPush(backendID, backendName string, send notify.Send) {
	if a.push.held == nil {
		a.push.held = make(map[string]*heldPush)
	}
	// If an entry for this ID is already held, update its content in place and
	// preserve any already-running urgent escalation timer so repeated flags on
	// the same ID cannot indefinitely reset the 60s urgent deadline.
	if prev, exists := a.push.held[send.ID]; exists {
		prev.backendID = backendID
		prev.backendName = backendName
		prev.send = send
		if isUrgentPushKind(send.Kind) && prev.escalate == nil {
			id := send.ID
			gen := prev.gen
			prev.escalate = a.pushClock().AfterFunc(urgentPushHoldCap, func() {
				a.push.queue.Go(func() { a.escalateHeldPush(id, gen) })
			})
		} else if !isUrgentPushKind(send.Kind) && prev.escalate != nil {
			prev.escalate.Stop()
			prev.escalate = nil
		}
		a.ensureHeldIdlePoll()
		return
	}

	for len(a.push.held) >= maxHeldPushes && len(a.push.heldOrder) > 0 {
		oldestID := a.push.heldOrder[0]
		a.push.heldOrder = a.push.heldOrder[1:]
		if oldest, ok := a.push.held[oldestID]; ok {
			if oldest.escalate != nil {
				oldest.escalate.Stop()
			}
			delete(a.push.held, oldestID)
			a.dispatchPushNow(a.pushDeliveryCtx(), oldest.backendID, oldest.backendName, oldest.send, false)
		}
	}

	a.push.heldGen++
	gen := a.push.heldGen
	entry := &heldPush{
		gen:         gen,
		backendID:   backendID,
		backendName: backendName,
		send:        send,
	}
	if isUrgentPushKind(send.Kind) {
		id := send.ID
		entry.escalate = a.pushClock().AfterFunc(urgentPushHoldCap, func() {
			a.push.queue.Go(func() { a.escalateHeldPush(id, gen) })
		})
	}
	a.push.held[send.ID] = entry
	a.push.heldOrder = append(a.push.heldOrder, send.ID)
	a.ensureHeldIdlePoll()
}

// cancelHeldPush removes a held presentation when a retraction or newer
// immediate send supersedes it. Returns true if a held entry was removed.
// Runs exclusively on a.push.queue.
func (a *App) cancelHeldPush(sendID string) bool {
	if a.push.held == nil {
		return false
	}
	entry, ok := a.push.held[sendID]
	if !ok {
		return false
	}
	if entry.escalate != nil {
		entry.escalate.Stop()
	}
	delete(a.push.held, sendID)
	a.push.heldOrder = slices.DeleteFunc(a.push.heldOrder, func(id string) bool { return id == sendID })
	if len(a.push.held) == 0 {
		a.stopHeldIdlePoll()
	}
	return true
}

func (a *App) escalateHeldPush(sendID string, gen uint64) {
	entry, ok := a.push.held[sendID]
	if !ok || entry.gen != gen {
		return
	}
	delete(a.push.held, sendID)
	a.push.heldOrder = slices.DeleteFunc(a.push.heldOrder, func(id string) bool { return id == sendID })
	if len(a.push.held) == 0 {
		a.stopHeldIdlePoll()
	}
	a.dispatchPushNow(a.pushDeliveryCtx(), entry.backendID, entry.backendName, entry.send, false)
}

func (a *App) checkHeldPushActivity() {
	if len(a.push.held) == 0 {
		a.stopHeldIdlePoll()
		return
	}
	if a.hasActivePersonalDesktop() {
		a.armHeldIdlePoll()
		return
	}
	a.flushAllHeldPushes(a.pushDeliveryCtx())
}

func (a *App) flushAllHeldPushes(ctx context.Context) {
	a.stopHeldIdlePoll()
	if len(a.push.held) == 0 {
		return
	}
	order := a.push.heldOrder
	held := a.push.held
	a.push.held = nil
	a.push.heldOrder = nil
	for _, id := range order {
		entry, ok := held[id]
		if !ok {
			continue
		}
		if entry.escalate != nil {
			entry.escalate.Stop()
		}
		if ctx.Err() != nil {
			continue
		}
		a.dispatchPushNow(ctx, entry.backendID, entry.backendName, entry.send, false)
	}
}

func (a *App) ensureHeldIdlePoll() {
	if a.push.idlePoll != nil {
		return
	}
	a.armHeldIdlePoll()
}

func (a *App) armHeldIdlePoll() {
	a.stopHeldIdlePoll()
	a.push.idlePollGen++
	gen := a.push.idlePollGen
	a.push.idlePoll = a.pushClock().AfterFunc(localIdlePollInterval, func() {
		a.push.queue.Go(func() {
			if a.push.idlePollGen != gen {
				return
			}
			a.push.idlePoll = nil
			a.checkHeldPushActivity()
		})
	})
}

func (a *App) stopHeldIdlePoll() {
	a.push.idlePollGen++
	if a.push.idlePoll != nil {
		a.push.idlePoll.Stop()
		a.push.idlePoll = nil
	}
}
