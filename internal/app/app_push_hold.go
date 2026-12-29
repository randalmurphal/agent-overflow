package app

import (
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
// with osidle.ActiveNow; left nil in headless/harness/unit-test boots unless
// explicitly injected).
func SetOSIdleProbe(a *App, probe func() bool) {
	a.push.mu.Lock()
	a.push.osIdleActive = probe
	a.push.mu.Unlock()
}

// hasActivePersonalDesktop reports whether the owner is currently active at
// any personal desktop or browser (either a connected personal-desktop peer
// reporting active=true on its presence frame, or this local desktop when a
// local client is connected and OS input is recent and unlocked).
func (a *App) hasActivePersonalDesktop() bool {
	bus := a.eventBus.Load()
	if bus == nil {
		return false
	}
	if bus.HasActivePersonalDesktop() {
		return true
	}
	a.push.mu.Lock()
	probe := a.push.osIdleActive
	a.push.mu.Unlock()
	return probe != nil && bus.HasLoopbackPersonalDesktop() && probe()
}

// onPersonalDesktopInactive is called by EventBus when the last active
// personal-desktop subscriber goes inactive or disconnects.
func (a *App) onPersonalDesktopInactive() {
	if a.store == nil || a.currentPushSender() == nil {
		return
	}
	a.push.queue.Go(a.checkHeldPushActivity)
}

// holdPushLocked stores a presentation on the push queue until retracted,
// escalated (60s for Needs-you kinds), or flushed when the desktop goes idle.
// Runs exclusively on a.push.queue.
func (a *App) holdPush(backendID, backendName string, send notify.Send) {
	if a.push.held == nil {
		a.push.held = make(map[string]*heldPush)
	}
	if prev, exists := a.push.held[send.ID]; exists {
		if prev.escalate != nil {
			prev.escalate.Stop()
		}
		delete(a.push.held, send.ID)
		a.push.heldOrder = slices.DeleteFunc(a.push.heldOrder, func(id string) bool { return id == send.ID })
	}
	for len(a.push.held) >= maxHeldPushes && len(a.push.heldOrder) > 0 {
		oldestID := a.push.heldOrder[0]
		a.push.heldOrder = a.push.heldOrder[1:]
		if oldest, ok := a.push.held[oldestID]; ok {
			if oldest.escalate != nil {
				oldest.escalate.Stop()
			}
			delete(a.push.held, oldestID)
			a.dispatchPushNow(oldest.backendID, oldest.backendName, oldest.send, false)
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
	clock := a.pushClock()
	if isUrgentPushKind(send.Kind) {
		id := send.ID
		entry.escalate = clock.AfterFunc(urgentPushHoldCap, func() {
			a.push.queue.Go(func() { a.escalateHeldPush(id, gen) })
		})
	}
	a.push.held[send.ID] = entry
	a.push.heldOrder = append(a.push.heldOrder, send.ID)
	a.ensureHeldIdlePoll()
}

// cancelHeldPush removes a held presentation when a retraction arrives before
// it was ever pushed. Returns true if an unsent held entry was cancelled.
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
	a.dispatchPushNow(entry.backendID, entry.backendName, entry.send, false)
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
	a.flushAllHeldPushes()
}

func (a *App) flushAllHeldPushes() {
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
		a.dispatchPushNow(entry.backendID, entry.backendName, entry.send, false)
	}
}

func (a *App) cancelAllHeldPushes() {
	a.stopHeldIdlePoll()
	for _, entry := range a.push.held {
		if entry.escalate != nil {
			entry.escalate.Stop()
		}
	}
	a.push.held = nil
	a.push.heldOrder = nil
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
