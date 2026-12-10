package forgeapp

// Event is one frame a pump emits through Deps.Emit: PRUpdatedEvent
// (pr:updated), PRCIUpdatedEvent (pr:ci_updated), PRCILogEvent
// (pr:ci_log), PipelineUpdatedEvent (ci:pipeline_updated) or
// PRListSnapshot (pulls:updated). The application binds each payload to
// its channel and emits it.
type Event interface {
	forgeEvent()
}

func (PRUpdatedEvent) forgeEvent()       {}
func (PRCIUpdatedEvent) forgeEvent()     {}
func (PRCILogEvent) forgeEvent()         {}
func (PipelineUpdatedEvent) forgeEvent() {}
func (PRListSnapshot) forgeEvent()       {}
