package workflowapp

import (
	"bytes"
	"encoding/json"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/engine"
)

// afterEngineEvent runs the application reactions to engine lifecycle
// events. Rev 2 removed the drain-to-empty coalesced summary along with the
// queue; a run's resting transition is the whole surface — it wakes the thread
// the run was started from (D17) and, when it needs a human, notifies the OS.
//
// The engine emits from its command-loop goroutine, so nothing here may block
// or re-enter the engine. Everything past the classification below runs on the
// per-App serial queues.
func (s *Service) prepareEngineEvent(evt eventchan.Event) {
	if evt.Name() != eventchan.WorkflowItemState {
		return
	}
	event, ok := evt.Data().(engine.StateEvent)
	if !ok {
		return
	}
	if s.deps.Digest == nil || event.From == event.To || event.To != engine.StateNeedsHuman && event.To != engine.StateFailed {
		return
	}
	context, err := s.deps.Store.GetWorkItemAttentionContext(event.ItemID)
	if err != nil {
		s.deps.Logf("workflow digest %s: load attention context: %v", event.ItemID, err)
		return
	}
	digest := s.deps.Digest(context.Item, context.PhaseID, context.OutputEnvelope, context.Check)
	encoded, err := json.Marshal(digest)
	if err != nil {
		s.deps.Logf("workflow digest %s: encode template: %v", event.ItemID, err)
		return
	}
	if err := s.deps.Store.UpdateWorkItemDigest(event.ItemID, encoded); err != nil {
		s.deps.Logf("workflow digest %s: persist template: %v", event.ItemID, err)
	}
}

func (s *Service) afterEngineEvent(evt eventchan.Event) {
	switch evt.Name() {
	case eventchan.WorkflowItemState:
		event, ok := evt.Data().(engine.StateEvent)
		if !ok {
			return
		}
		// Recorded before the classification below, and without its
		// from == to filter: a `run_watch` reports what MOVED, and a takeover
		// re-parking an already-parked run under a new reason is a move a
		// monitor must not be blind to.
		s.recordWorkflowTransition(event)
		if event.From == event.To {
			return
		}
		s.afterWorkflowStateEvent(event)
	}
}

// AfterEngineEvent exposes the post-emission half for integration tests and
// host adapters that already emitted through another controlled path.
func (s *Service) AfterEngineEvent(evt eventchan.Event) {
	s.afterEngineEvent(evt)
}

func (s *Service) AfterStateEvent(event engine.StateEvent) {
	s.afterWorkflowStateEvent(event)
}

// recordWorkflowTransition is the App-side event adapter. It timestamps the
// engine's typed transition before handing it to the I/O-free watch ring.
func (s *Service) recordWorkflowTransition(event engine.StateEvent) {
	s.watch.Record(event, s.deps.Now().UnixMilli())
}

func (s *Service) afterWorkflowStateEvent(event engine.StateEvent) {
	// Every transition OUT of a park disarms a self-resume schedule, and this
	// is the one place that is true of: a manual resume, a cancel, a discard, a
	// rerun, and an auto-resume's own resume all pass through here. Parking is
	// the one transition that must not clear — the runner writes the schedule
	// immediately before the park that carries it — which is exactly what
	// `To != needs-human` says.
	if event.To != engine.StateNeedsHuman {
		s.ClearAutoResume(event.ItemID)
	}
	if event.To == engine.StateRunning {
		// Somebody acted on this run — a resolve, an answer, a resume, a retry,
		// a rerun all land here — so whatever its bound thread was last told is
		// spent, and the next wake delivers however familiar it looks. This is
		// the record half of the coalescing rule; the comparison half lives in
		// wakeAlreadyDelivered. Only transitions leaving an attention state
		// (needs-human or failed) withdraw the root alert, and only once no
		// sibling source in the same tree still needs attention.
		itemID, from := event.ItemID, event.From
		s.wake.Go(func() {
			s.clearTreeWorkflowAttentionForTransition(itemID, from)
			if from == engine.StateNeedsHuman || from == engine.StateFailed {
				s.retractTreeWorkflowNotification(itemID)
			}
		})
		return
	}
	if !restingWorkflowState(event.To) {
		return
	}
	if event.To == engine.StateDone {
		s.queueAutoDisposition(event.ItemID)
	}
	// The ring head now is this rest's own transition: a wake hold that keeps
	// the rest back measures later moves of the run from here.
	itemID, restAt, fromState, toState := event.ItemID, s.watch.Head(), event.From, event.To
	s.wake.Go(func() {
		defer s.settleOwedReport(itemID)
		if (toState == engine.StateDone || toState == engine.StateCancelled) &&
			(fromState == engine.StateNeedsHuman || fromState == engine.StateFailed) {
			s.retractTreeWorkflowNotification(itemID)
		}
		s.surfaceRestingWorkflowItem(itemID, restAt)
	})
}

// restingWorkflowState reports the transitions a run comes to rest on. `running`
// is the only state that is not one: it is the state a run passes through.
func restingWorkflowState(state engine.State) bool {
	switch state {
	case engine.StateNeedsHuman, engine.StateDone, engine.StateFailed, engine.StateCancelled:
		return true
	case engine.StateRunning:
		fallthrough
	default:
		return false
	}
}

// surfaceRestingWorkflowItem is the single decision point for "a run rested —
// who is told, and how". Keeping the wake and the notification on one path is
// what makes them consistent: a run cannot notify without waking its bound
// thread, and a called run cannot do either as itself. Its return value is used
// only by restart recovery to confirm that a replacement usage alert was
// accepted by the delivery path or suppressed by a concurrent claim. restAt
// is the ring head when the rest's wake was queued.
func (s *Service) surfaceRestingWorkflowItem(itemID string, restAt int64) UsageAttentionSurface {
	item, err := s.deps.Store.GetWorkItem(itemID)
	if err != nil {
		s.deps.Logf("workflow surface %s: load run: %v", itemID, err)
		return UsageAttentionSurface{}
	}
	if item.ParentItemID != "" {
		// A called run does not surface as itself (§5). A park still needs a
		// human, so it is announced at the root, which is the unit of attention
		// the overlay lists and a notification can be acted on from.
		if engine.State(item.State) == engine.StateNeedsHuman {
			return s.surfaceDescendantPark(item)
		}
		return UsageAttentionSurface{}
	}
	// Every resting transition wakes the bound thread; only the ones that need
	// a human interrupt them through the OS. A usage-limited storm shares one
	// attention generation across all affected runs watched by this thread.
	usage := s.UsageAttentionForRest(item, item)
	return s.surfaceRootRestingWorkflowItem(item, usage, restAt)
}

func (s *Service) surfaceRootRestingWorkflowItem(item store.WorkItem, usage UsageAttentionDecision, restAt int64) UsageAttentionSurface {
	if usage.Suppress {
		return usage.Surface
	}
	delivered := s.afterWorkflowResting(item, usage.Claim, restAt)
	if engine.State(item.State) == engine.StateNeedsHuman || engine.State(item.State) == engine.StateFailed {
		s.notifyWorkflowItemNeedsHuman(item)
	}
	if usage.Claim != nil && !delivered {
		return UsageAttentionSurface{}
	}
	return usage.Surface
}

func (s *Service) notifyWorkflowItemNeedsHuman(item store.WorkItem) {
	context, err := s.deps.Store.GetWorkItemAttentionContext(item.ID)
	if err != nil {
		s.deps.Logf("workflow notification %s: load attention context: %v", item.ID, err)
		return
	}
	var digest Digest
	upgrade := true
	// An absent digest is the ordinary first-rest case, not a failure: the
	// deterministic template is what the column would have been seeded with.
	// Only content that is present and unreadable is worth a log line.
	if stored := bytes.TrimSpace(context.Item.Digest); len(stored) == 0 {
		if s.deps.Digest != nil {
			digest = s.deps.Digest(context.Item, context.PhaseID, context.OutputEnvelope, context.Check)
		}
	} else if err := json.Unmarshal(stored, &digest); err != nil {
		s.deps.Logf("workflow notification %s: decode template digest: %v", item.ID, err)
		upgrade = false
		if s.deps.Digest != nil {
			digest = s.deps.Digest(context.Item, context.PhaseID, context.OutputEnvelope, context.Check)
		}
	}
	s.queueWorkflowItemNotification(item, item.ID, item.State, item.Reason)
	// Model upgrades are useful only when a transport-backed app can consume
	// the refresh event. Headless unit constructions retain the deterministic
	// template without spawning an external CLI.
	if upgrade && s.deps.Attention.CanUpgradeDigest != nil && s.deps.Attention.CanUpgradeDigest() {
		s.queueDigestUpgrade(context.Item, digest, append([]byte(nil), context.Item.Digest...))
	}
}

// ItemNeedsNotification reports whether at least one active attention source
// (the root item itself or a parked descendant) still owns rootID's alert.
func (s *Service) ItemNeedsNotification(rootID string) bool {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	return len(s.notifySources[rootID]) > 0
}

func (s *Service) addNotificationSource(rootID, sourceItemID string) {
	if sourceItemID == "" {
		sourceItemID = rootID
	}
	s.notifyMu.Lock()
	if s.notifySources == nil {
		s.notifySources = make(map[string]map[string]struct{})
	}
	sources := s.notifySources[rootID]
	if sources == nil {
		sources = make(map[string]struct{})
		s.notifySources[rootID] = sources
	}
	sources[sourceItemID] = struct{}{}
	s.notifyMu.Unlock()
}

// removeNotificationSource removes sourceItemID from rootID's active attention
// sources and reports whether any OTHER source still needs attention.
func (s *Service) removeNotificationSource(rootID, sourceItemID string) (stillActive bool) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	sources := s.notifySources[rootID]
	if sources == nil {
		return false
	}
	delete(sources, sourceItemID)
	if len(sources) == 0 {
		delete(s.notifySources, rootID)
		return false
	}
	return true
}

func (s *Service) retractTreeWorkflowNotification(itemID string) {
	rootID := itemID
	if s.deps.Store != nil {
		if item, err := s.deps.Store.GetWorkItem(itemID); err == nil && item.ParentItemID != "" {
			if chain, err := s.Ancestry(item); err == nil && len(chain) > 0 {
				rootID = chain[0].ID
			}
		}
	}
	if s.removeNotificationSource(rootID, itemID) {
		// Another parked sibling or the root itself still needs attention.
		return
	}
	if s.deps.Attention.Retract == nil {
		return
	}
	if err := s.deps.Attention.Retract(rootID); err != nil {
		s.deps.Logf("workflow notification retract item %s: %v", rootID, err)
	}
}

// queueWorkflowItemNotification sends the notification off the caller's
// goroutine. The send is a detached root that CloseEngine does not join:
// the Linux notifier is an unbounded D-Bus call that the shell can close
// only after App shutdown returns, so joining it could hang Quit.
//
// Only bounded run title and a fixed safe phrase are sent (never raw
// digest.WhatItNeeds / agent question prose), matching the lock-screen and
// push redaction contract.
func (s *Service) queueWorkflowItemNotification(root store.WorkItem, sourceItemID, state, reason string) {
	s.addNotificationSource(root.ID, sourceItemID)
	go s.sendWorkflowItemNotification(root, state, reason)
}

func (s *Service) sendWorkflowItemNotification(root store.WorkItem, state, reason string) {
	if !s.ItemNeedsNotification(root.ID) {
		return
	}
	mapped := notify.MapWorkflowAttention(root.ID, root.Goal, state, reason)
	if s.deps.Attention.Notify == nil {
		return
	}
	if err := s.deps.Attention.Notify(root.ID, mapped.Title, mapped.Body); err != nil {
		s.deps.Logf("workflow notification item %s: %v", root.ID, err)
	}
}
