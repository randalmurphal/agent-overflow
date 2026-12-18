package triage

import "agent-overflow/internal/eventchan"

// Typed event channels owned by internal/triage.
//
// thread:updated is deliberately omitted here: its unexported token lives in
// thread_announce.go so only ThreadAnnouncer can construct a thread:updated
// event under the announce lock (internal/treecheck's
// TestThreadUpdatedFramesComeFromTheAnnouncer).
const (
	ProjectUpdatedChannel         = eventchan.Typed[ProjectUpdateEvent](eventchan.ProjectUpdated)
	AsyncQuestionsChangedChannel  = eventchan.Typed[AsyncQuestionsChangedEvent](eventchan.ProviderAsyncQuestionsChanged)
	BackgroundTaskStateChannel    = eventchan.Typed[BackgroundTaskStateEvent](eventchan.ProviderBackgroundTaskState)
	BackgroundTasksChangedChannel = eventchan.Typed[BackgroundTasksChangedEvent](eventchan.ProviderBackgroundTasksChanged)
	BackgroundTrayChannel         = eventchan.Typed[BackgroundTrayEvent](eventchan.ProviderBackgroundTray)
	CommandLifecycleChannel       = eventchan.Typed[CommandLifecycleEvent](eventchan.ProviderCommandLifecycle)
	ProviderCommandsChannel       = eventchan.Typed[ProviderCommandsEvent](eventchan.ProviderCommands)
	CompactingChannel             = eventchan.Typed[CompactingStateEvent](eventchan.ProviderCompacting)
	FastModeChannel               = eventchan.Typed[FastModeStateEvent](eventchan.ProviderFastMode)
	ItemStreamChannel             = eventchan.Typed[ItemStreamEvent](eventchan.ProviderItemEvent)
	ModelFallbackChannel          = eventchan.Typed[ModelFallbackEvent](eventchan.ProviderModelFallback)
	SessionDiedChannel            = eventchan.Typed[SessionDiedEvent](eventchan.ProviderSessionDied)
	SubagentProgressChannel       = eventchan.Typed[SubagentProgressEvent](eventchan.ProviderSubagentProgress)
	TodoUpdateChannel             = eventchan.Typed[TodoUpdateEvent](eventchan.ProviderTodoUpdate)
	TurnCompletedChannel          = eventchan.Typed[TurnCompletedEvent](eventchan.ProviderTurnCompleted)
	TurnStoppingChannel           = eventchan.Typed[TurnStoppingEvent](eventchan.ProviderTurnStopping)
	TurnStartedChannel            = eventchan.Typed[TurnStartedEvent](eventchan.ProviderTurnStarted)
	ThreadErrorNoticeChannel      = eventchan.Typed[ThreadErrorNoticeEvent](eventchan.ThreadErrorNotice)
)
