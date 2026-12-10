package app

import (
	"log"
	"path/filepath"

	"agent-overflow/internal/forgeapp"
)

// The forge pumps' wire shapes, owned by internal/forgeapp and named here
// so the bound methods and the event channels keep their Go and TS names.
type (
	// PRUpdateSubscriptionResult answers SubscribePRUpdates.
	PRUpdateSubscriptionResult = forgeapp.PRUpdateSubscriptionResult
	// PRUpdatedEvent is the "pr:updated" frame.
	PRUpdatedEvent = forgeapp.PRUpdatedEvent
	// PRCIUpdatedEvent is the "pr:ci_updated" frame.
	PRCIUpdatedEvent = forgeapp.PRCIUpdatedEvent
	// PRCILogEvent is the "pr:ci_log" frame.
	PRCILogEvent = forgeapp.PRCILogEvent
	// PRCILogState is one followed job's log as the pump holds it.
	PRCILogState = forgeapp.PRCILogState
	// PRCILogFollowResult answers SetPRCILogFollows and SetPipelineFollows.
	PRCILogFollowResult = forgeapp.PRCILogFollowResult
	// PipelineSubscriptionResult answers SubscribePipeline.
	PipelineSubscriptionResult = forgeapp.PipelineSubscriptionResult
	// PipelineUpdatedEvent is the "ci:pipeline_updated" frame.
	PipelineUpdatedEvent = forgeapp.PipelineUpdatedEvent
	// CIActionRequest is one CI action on the caller's pipeline.
	CIActionRequest = forgeapp.CIActionRequest
	// CIActionResult answers RunPRCIAction and RunPipelineAction.
	CIActionResult = forgeapp.CIActionResult
	// PRListSubscriptionResult answers SubscribePRList.
	PRListSubscriptionResult = forgeapp.PRListSubscriptionResult
	// PRListSnapshot is the "pulls:updated" frame and SubscribePRList's
	// snapshot.
	PRListSnapshot = forgeapp.PRListSnapshot
	// ProjectPRList is one project's rows of the PR list.
	ProjectPRList = forgeapp.ProjectPRList
	// PRListItem is one row of the PR list.
	PRListItem = forgeapp.PRListItem
	// PRApprovals is a PR list row's approvals given and required.
	PRApprovals = forgeapp.PRApprovals
	// PRReason is why a PR list row is in its attention state.
	PRReason = forgeapp.PRReason
	// ForgeProject is one project whose origin is a forge repository.
	ForgeProject = forgeapp.ForgeProject
	// ForgeErrorDetail is a forge read failure's diagnostic record.
	ForgeErrorDetail = forgeapp.ForgeErrorDetail
)

// MaxPRUpdateInterval is the longest IsolationConfig.PRUpdateInterval and
// MaxPRCILiveInterval the longest IsolationConfig.PRCILiveInterval: the
// pumps' retries double a delay they cap.
const (
	MaxPRUpdateInterval = forgeapp.MaxPRUpdateInterval
	MaxPRCILiveInterval = forgeapp.MaxPRCILiveInterval
)

// forgeService returns the owner of the forge pumps: PR, pipeline and PR
// list pumps, their CI phases and followed logs, the PR list's stored copy
// and the CI log cache. Every dependency is read when it is used, since
// Start sets the store, the git core and the data directory after a bare
// App may have built the service.
func (a *App) forgeService() *forgeapp.Service {
	a.forgeOnce.Do(func() {
		a.forge = forgeapp.New(forgeapp.Deps{
			Context:       a.lifeCtx,
			Git:           a.gitCore,
			Store:         func() forgeapp.PRListStore { return a.store },
			Projects:      a.forgeProjects,
			RowTickets:    a.prRowTickets,
			Emit:          a.emitForgeEvent,
			ShuttingDown:  a.shuttingDown.Load,
			CILogDir:      a.ciLogDir,
			ShutdownError: ErrShuttingDown,
		})
	})
	return a.forge
}

// ciLogDir is <data dir>/ci-logs, "" before the data directory is known.
// Saved logs are written in it beside the service's cache.
func (a *App) ciLogDir() string {
	if a.configDir == "" {
		return ""
	}
	return filepath.Join(a.configDir, "ci-logs")
}

// emitForgeEvent binds a pump frame to its channel.
func (a *App) emitForgeEvent(evt forgeapp.Event) {
	switch e := evt.(type) {
	case forgeapp.PRUpdatedEvent:
		a.emit(prUpdatedChannel.With(e))
	case forgeapp.PRCIUpdatedEvent:
		a.emit(prCIUpdatedChannel.With(e))
	case forgeapp.PRCILogEvent:
		a.emit(prCILogChannel.With(e))
	case forgeapp.PipelineUpdatedEvent:
		a.emit(pipelineUpdatedChannel.With(e))
	case forgeapp.PRListSnapshot:
		a.emit(pullsUpdatedChannel.With(e))
	default:
		log.Printf("forge pumps: frame of unknown type %T not emitted", evt)
	}
}
