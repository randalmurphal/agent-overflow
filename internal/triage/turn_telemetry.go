package triage

import (
	"context"
	"errors"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/stringsx"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// turnTelemetry is one telemetry configuration of the Router. It is
// immutable once published; SetTelemetry replaces it whole.
type turnTelemetry struct {
	// ctx carries the owner's values to every span and counter. It is
	// detached from the owner's cancellation: shutdown cancels the owner
	// before it drains the router, and that drain still records.
	ctx     context.Context
	tracer  trace.Tracer
	metrics TurnMetrics
}

// SetTelemetry turns on the router's turn spans and counters under the
// owner's ctx. A nil tracer records counters without exporting spans. A
// nil instrument in m keeps the one an earlier call set, or records
// nothing.
func (r *Router) SetTelemetry(ctx context.Context, tracer trace.Tracer, m TurnMetrics) {
	if tracer == nil {
		// Turn outcome counters are recorded where the turn's span ends,
		// so a turn still needs a span when no tracer is wired.
		tracer = tracenoop.NewTracerProvider().Tracer("triage/router")
	}
	next := &turnTelemetry{ctx: context.WithoutCancel(ctx), tracer: tracer, metrics: m}
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev := r.telemetry.Load(); prev != nil {
		next.metrics = mergeTurnMetrics(prev.metrics, m)
	}
	r.telemetry.Store(next)
}

// mergeTurnMetrics returns prev with every non-nil instrument of next.
func mergeTurnMetrics(prev, next TurnMetrics) TurnMetrics {
	pick := func(p, n metric.Int64Counter) metric.Int64Counter {
		if n != nil {
			return n
		}
		return p
	}
	return TurnMetrics{
		TurnsStarted:      pick(prev.TurnsStarted, next.TurnsStarted),
		TurnsCompleted:    pick(prev.TurnsCompleted, next.TurnsCompleted),
		TurnsErrored:      pick(prev.TurnsErrored, next.TurnsErrored),
		ItemsPersisted:    pick(prev.ItemsPersisted, next.ItemsPersisted),
		PayloadsPersisted: pick(prev.PayloadsPersisted, next.PayloadsPersisted),
	}
}

// The event methods below record nothing on a nil *turnTelemetry
// (telemetry off) or for a nil instrument.

// itemPersisted counts one written row of kind.
func (t *turnTelemetry) itemPersisted(kind string) {
	if t != nil {
		t.add(t.metrics.ItemsPersisted, attribute.String("kind", kind))
	}
}

// payloadPersisted counts one written payload of kind.
func (t *turnTelemetry) payloadPersisted(kind string) {
	if t != nil {
		t.add(t.metrics.PayloadsPersisted, attribute.String("kind", kind))
	}
}

// turnStarted counts one opened turn span of provider.
func (t *turnTelemetry) turnStarted(provider string) {
	if t != nil {
		t.add(t.metrics.TurnsStarted, attribute.String("provider", provider))
	}
}

// turnEnded counts one ended turn span as errored or completed.
func (t *turnTelemetry) turnEnded(errored bool) {
	if t == nil {
		return
	}
	if errored {
		t.add(t.metrics.TurnsErrored)
	} else {
		t.add(t.metrics.TurnsCompleted)
	}
}

// add adds one to c with attrs; t is not nil.
func (t *turnTelemetry) add(c metric.Int64Counter, attrs ...attribute.KeyValue) {
	if c == nil {
		return
	}
	if len(attrs) == 0 {
		c.Add(t.ctx, 1)
		return
	}
	c.Add(t.ctx, 1, metric.WithAttributes(attrs...))
}

type turnOutcomeKind uint8

const (
	turnOutcomeCompleted turnOutcomeKind = iota
	turnOutcomeProviderError
	turnOutcomeInterrupted
	turnOutcomePersistenceFailure
	turnOutcomeCleanup
)

type turnOutcome struct {
	kind        turnOutcomeKind
	description string
}

func completedTurnOutcome(meta turnCompleteMeta, persistErr error) turnOutcome {
	if persistErr != nil {
		return turnOutcome{kind: turnOutcomePersistenceFailure, description: persistErr.Error()}
	}
	if meta.Aborted {
		return turnOutcome{kind: turnOutcomeInterrupted, description: stringsx.FirstNonEmpty(meta.Error, "turn aborted")}
	}
	if meta.Truncated {
		return turnOutcome{kind: turnOutcomeInterrupted, description: stringsx.FirstNonEmpty(meta.Error, "turn truncated")}
	}
	switch canonicalStopReason(meta) {
	case "interrupted":
		return turnOutcome{kind: turnOutcomeInterrupted, description: stringsx.FirstNonEmpty(meta.Error, "turn interrupted")}
	case "error":
		return turnOutcome{kind: turnOutcomeProviderError, description: stringsx.FirstNonEmpty(meta.Error, "provider turn failed")}
	}
	if meta.Error != "" {
		return turnOutcome{kind: turnOutcomeProviderError, description: meta.Error}
	}
	return turnOutcome{kind: turnOutcomeCompleted}
}

func providerErrorTurnOutcome(description string) turnOutcome {
	return turnOutcome{
		kind:        turnOutcomeProviderError,
		description: stringsx.FirstNonEmpty(description, "provider turn failed"),
	}
}

func cleanupTurnOutcome() turnOutcome {
	return turnOutcome{kind: turnOutcomeCleanup, description: "turn ended during thread cleanup"}
}

func (o turnOutcome) errored() bool {
	return o.kind != turnOutcomeCompleted
}

// openTurnSpan begins a turn.lifecycle span for the incoming turn. Any
// existing span for the thread is closed first because a provider can re-send
// EventTurnStart after reinitializing. The replacement is a lifecycle
// transition, not a terminal turn outcome, so it does not increment either
// terminal counter.
func (r *Router) openTurnSpan(evt provider.ProviderEvent, turnIndex int) {
	r.mu.Lock()
	id := r.identity(evt.ThreadID)
	id.turnSpanGeneration++
	generation := id.turnSpanGeneration
	st := r.state(evt.ThreadID)
	existing := st.turnSpan
	st.turnSpan = nil
	r.mu.Unlock()
	if existing != nil {
		existing.End()
	}
	tel := r.telemetry.Load()
	if tel == nil {
		return
	}
	thread, err := r.store.GetThread(evt.ThreadID)
	if err != nil {
		// Provider and model attributes require the thread row. Dropping the
		// span is preferable to exporting a span with misleading identity.
		return
	}
	_, span := tel.tracer.Start(tel.ctx, "turn.lifecycle",
		trace.WithAttributes(
			attribute.String("thread.id", evt.ThreadID),
			attribute.String("provider", thread.Provider),
			attribute.String("model", thread.Model),
			attribute.Int("turn.index", turnIndex),
		),
	)
	r.mu.Lock()
	if r.identity(evt.ThreadID).turnSpanGeneration != generation {
		r.mu.Unlock()
		span.End()
		return
	}
	r.state(evt.ThreadID).turnSpan = span
	r.mu.Unlock()
	tel.turnStarted(thread.Provider)
}

// finishTurnSpan atomically claims the thread's active span. Exactly one
// terminal path records an outcome even when a synthetic completion races a
// later provider completion.
func (r *Router) finishTurnSpan(threadID string, outcome turnOutcome) {
	r.mu.Lock()
	r.identity(threadID).turnSpanGeneration++
	var span trace.Span
	if st := r.threadStateIfPresent(threadID); st != nil {
		span, st.turnSpan = st.turnSpan, nil
	}
	r.mu.Unlock()
	if span == nil {
		return
	}
	r.recordTurnSpanOutcome(span, outcome)
}

// recordTurnSpanOutcome is also used by cleanup after it detaches an orphan
// span while holding the router lock. Recording and End stay outside that
// lock because an exporter callback may acquire unrelated application locks.
func (r *Router) recordTurnSpanOutcome(span trace.Span, outcome turnOutcome) {
	if outcome.errored() {
		err := errors.New(outcome.description)
		span.RecordError(err)
		span.SetStatus(codes.Error, outcome.description)
	}
	r.telemetry.Load().turnEnded(outcome.errored())
	span.End()
}
