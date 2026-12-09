package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/closer"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/eventscope"
	"agent-overflow/internal/observability/replay"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/transport"
)

// emit publishes a typed eventchan.Event onto the transport's event bus.
// The bus assigns a per-channel monotonic seq when it accepts the event; the
// frontend's WS client peels seq + data back out of the wire frame.
//
// The App's emit taps (runEmitTaps) see every event first. When a.eventBus
// is unset AND no test hook is installed, nothing is published: the
// pre-Startup boot path may have no bus, and tests construct an App with
// just the fields they need. Tests that want to observe emissions install
// testEmitHook; it sees the same (name, data) pair the bus would have
// published, with the channel in its wire spelling.
func (a *App) emit(evt eventchan.Event) {
	a.emitKeyed(evt)
}

// emitRaw publishes an untyped channel and payload. Reserved for the harness
// escape hatches (HarnessEmit and recorded event-log replay).
func (a *App) emitRaw(name eventchan.Channel, data any) {
	a.emitKeyed(eventchan.Raw(name, data))
}

// entityFilteredChannels is the set of channels whose frames are addressed
// per entity on the wire (transport's EntityFiltered column). Built once
// from transport's own list rather than restated, so a row added there
// starts having its key derived here with no second edit.
var entityFilteredChannels = func() map[string]bool {
	names := transport.EntityFilteredChannels()
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}()

// transcriptScopeFilteredChannels is transport's TranscriptScopeFiltered
// column, built the same way: the channels whose frames also carry a
// transcript scope attribution.
var transcriptScopeFilteredChannels = func() map[string]bool {
	names := transport.TranscriptScopeFilteredChannels()
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}()

// emitKeyed is emit plus the entity key it derived and the payload JSON the
// bus encoded, returned so the one caller that needs them (emitWithReplay)
// derives and encodes neither a second time. wire is nil when no bus took
// the event: none is set, it is closed, or the payload failed to encode.
//
// The derivation is a reflect walk with a JSON round-trip fallback
// (internal/eventscope), which is why it is conditional and why it happens
// exactly once. Two consumers want it and they want it for different frames:
// the transport bus needs it on EntityFiltered channels so a watching
// connection can be narrowed, and the NDJSON replay log needs it on EVERY
// thread-scoped channel. The condition is therefore their union, not the
// bus's half: narrowing it to EntityFiltered channels alone would silently
// stop attributing replay records for everything else, which is the whole
// content of that log.
func (a *App) emitKeyed(evt eventchan.Event) (entityKey string, wire json.RawMessage) {
	name, data := evt.Name(), evt.Data()
	a.runEmitTaps(evt)
	if entityFilteredChannels[string(name)] || (a.replay != nil && a.replay.Enabled()) {
		entityKey = eventscope.ThreadIDFromEvent(data)
	}
	// The scope attribution is the bus's alone, so it is derived only where
	// the bus narrows by it, and only for a frame that has a thread to be
	// scoped within.
	entityScope := ""
	if entityKey != "" && transcriptScopeFilteredChannels[string(name)] {
		entityScope = eventscope.ScopeRootIDFromEvent(data)
	}
	// Snapshot the bus pointer once so a concurrent SetEventBus cannot
	// flip nil/non-nil between the guard and the Emit call. Deliberately
	// AFTER the derivation: the replay log is written by a caller of this
	// function and does not depend on a bus existing, so bailing first
	// would stop attributing replay records during the pre-Startup window.
	bus := a.eventBus.Load()
	hook := a.loadTestEmitHook()
	if bus == nil && hook == nil {
		return entityKey, nil
	}
	if bus != nil {
		sent, err := bus.EmitScopedEvent(evt, entityKey, entityScope)
		if err != nil {
			// json.Marshal failure on a payload we own: log and drop.
			// The bus is best-effort by design (drops on full subscriber
			// channels) so we don't propagate an error to callers.
			log.Printf("emit: bus marshal %s: %v", name, err)
		}
		wire = sent.Data
	}
	if hook != nil {
		hook(string(name), data)
	}
	return entityKey, wire
}

// runEmitTaps runs the App's observers of its own emit funnel, in this
// order, on the emitting goroutine: before the event is published, and
// whether or not a bus or test hook takes it, so an event a tap emits
// reaches clients ahead of the one it observed. Each tap switches on the
// channel or payload first, so the hot channels cost a comparison, and none
// blocks or does I/O; work that must wait is queued off this goroutine.
// The one order between them: tapAgentWakeTurns writes the tick mark a turn
// start's notification reads (agentWakeTickStarted), so it runs before
// tapNotification.
func (a *App) runEmitTaps(evt eventchan.Event) {
	// The last quota each account reported (app_ratelimits.go).
	a.rememberRateLimitsEvent(evt)
	// The marks of which turns are ticks (app_agent_wakes.go).
	a.tapAgentWakeTurns(evt)
	// A turn start names its thread's day for the time draft, and a change
	// of the tracker connections turns the recorder on or off
	// (app_activity.go).
	a.tapActivity(evt)
	// The four moments worth interrupting a person for
	// (app_notification_mapping.go).
	a.tapNotification(evt)
	// Prompt delivery to a worker's spawner (app_worker_prompts.go).
	a.tapWorkerPrompt(evt)
	// Agent rows and worker liveness (app_thread_agent_rows_emit.go).
	a.tapThreadAgentRows(evt)
	// A turn's end may be what a merged pull request's worktree cleanup is
	// waiting for (app_worktree_merge_cleanup.go).
	a.tapMergedPRCleanup(evt)
	// A tray delta that ends a launch ends the live tail of its output
	// (app_background_task_output.go).
	a.tapBackgroundTaskTail(evt)
}

func (a *App) setTestEmitHook(fn func(name string, data any)) {
	if fn == nil {
		a.testEmitHook.Store(nil)
		return
	}
	a.testEmitHook.Store(&fn)
}

func (a *App) loadTestEmitHook() func(name string, data any) {
	if p := a.testEmitHook.Load(); p != nil {
		return *p
	}
	return nil
}

// emitRateLimitsSnapshot publishes an account-scoped rate-limit
// snapshot onto the `provider:usage` channel, matching the wire shape
// `triage.Router.handleRateLimits` produces for notification-driven
// updates. Both the Claude periodic probe loop and the Codex startup
// probe route through this helper so the two providers stay in lock-
// step on the action string ("rate_limits") and ThreadID convention
// (empty: rate limits are account-scoped and the frontend store keys by
// provider, account, limit ID, and duration).
//
// The shutting-down guard mirrors the Claude periodic-probe pattern:
// `a.emit` itself publishes nothing once the bus is torn down, but
// returning early here also skips JSON marshalling and the test-hook
// fan-out for an emission that has nowhere to land.
func (a *App) emitRateLimitsSnapshot(snap provider.RateLimitsSnapshot) {
	a.providerLifecycleService().EmitSnapshot(snap)
}

// emitWithReplay returns an event emitter that both publishes to the
// transport bus and mirrors the event into the per-thread replay log
// when the event is thread-scoped. We inspect the payload for a
// `threadId` field so we don't introduce a hard dependency on any
// single event shape.
//
// The emission goes through a.emitKeyed so the bus stamps its per-channel
// seq; the replay log receives the same payload because the replay
// format records provider events, not wire envelopes. The record reuses
// the payload JSON the bus encoded, which nothing mutates after the emit,
// and encodes the payload itself only when no bus took the event.
//
// The thread id comes BACK from that call rather than being extracted
// again. There is one derivation per emit and this is the only place that
// could have made it two: the bus wants the same value for entity
// addressing, and eventscope's lookup ends in a JSON round trip for the
// anonymous-struct payloads that dominate this funnel.
func (a *App) emitWithReplay() func(eventchan.Event) {
	return func(evt eventchan.Event) {
		threadID, wire := a.emitKeyed(evt)
		if a.replay == nil || !a.replay.Enabled() {
			return
		}
		if threadID == "" {
			return
		}
		data := evt.Data()
		if len(wire) > 0 {
			data = wire
		}
		rec, err := replay.NewRecord(time.Now(), threadID, evt.Name().String(), data)
		if err != nil {
			log.Printf("replay: NewRecord failed: %v", err)
			return
		}
		if a.replay.Enqueue(rec) {
			if telemetryMetrics := a.telemetry.Metrics(); telemetryMetrics.ReplayEventsQueued != nil {
				telemetryMetrics.ReplayEventsQueued.Add(context.Background(), 1)
			}
		}
	}
}

// closeSessionsParallel closes every session concurrently, bounded by the
// given timeout. Any session whose Close does not return in time is
// abandoned: the teardown emits a timeout error for it and moves on.
func closeSessionsParallel(a *App, sessions map[string]session, timeout time.Duration) []error {
	if len(sessions) == 0 {
		return nil
	}
	tasks := make([]closer.Task, 0, len(sessions))
	for threadID, s := range sessions {
		tasks = append(tasks, sessionCloseTask(a, threadID, s))
	}
	return closer.RunParallel(tasks, timeout)
}

// sessionCloseTask bundles provider Close for one thread into a closer.Task.
func sessionCloseTask(a *App, threadID string, s session) closer.Task {
	return closer.Task{
		Label: fmt.Sprintf("session for thread %s", threadID),
		Close: func() error {
			// Routes through closeProviderSession, the teardown every
			// other path uses.
			return a.closeProviderSession(threadID, s)
		},
	}
}
