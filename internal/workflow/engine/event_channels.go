package engine

import "agent-overflow/internal/eventchan"

const (
	EngineStateChannel = eventchan.Typed[EngineState](eventchan.WorkflowEngineState)
	ErrorChannel       = eventchan.Typed[ErrorEvent](eventchan.WorkflowError)
	GateNotifyChannel  = eventchan.Typed[NotifyEvent](eventchan.WorkflowGateNotify)
	ItemStateChannel   = eventchan.Typed[StateEvent](eventchan.WorkflowItemState)
	// phaseStateChannel is unexported so every workflow:phase-state frame goes
	// through Engine.emitPhaseState, which guarantees OccurredAt is set.
	phaseStateChannel = eventchan.Typed[PhaseEvent](eventchan.WorkflowPhaseState)
	SoftStopChannel   = eventchan.Typed[SoftStopEvent](eventchan.WorkflowSoftStop)
)
