package app

import (
	"agent-overflow/internal/accountswitch"
	"agent-overflow/internal/activity"
	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/devscan"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/providerstatus"
	"agent-overflow/internal/providerupdate"
	"agent-overflow/internal/store"
	"agent-overflow/internal/tasktail"
	"agent-overflow/internal/trackerapp"
	"agent-overflow/internal/webview2host"
)

// Typed event channels owned by internal/app. Every eventchan.Channel without a
// narrower owning package is bound to its single Go payload type here so
// emitting any other type is a compile error and eventgen can derive the
// complete Go->TS event contract from one scan.
const (
	activityRecordingChannel            = eventchan.Typed[activity.Status](eventchan.ActivityRecording)
	browserPreviewChannel               = eventchan.Typed[appbrowser.PreviewOffer](eventchan.BrowserPreview)
	browserCompanionStateChannel        = eventchan.Typed[appbrowser.CompanionEvent](eventchan.BrowserCompanionState)
	browserHostChannel                  = eventchan.Typed[webview2host.Directive](eventchan.BrowserHost)
	chatBarNewThreadDefaultsChannel     = eventchan.Typed[NewThreadDefaultsChangedEvent](eventchan.ChatBarNewThreadDefaults)
	devServerListChannel                = eventchan.Typed[devscan.DevServerList](eventchan.DevServerList)
	draftUpdatedChannel                 = eventchan.Typed[DraftUpdatedEvent](eventchan.DraftUpdated)
	gitStatusChannel                    = eventchan.Typed[GitStatusEvent](eventchan.GitStatus)
	highlightDiffSeedChannel            = eventchan.Typed[HighlightDiffSeedEvent](eventchan.HighlightDiffSeed)
	highlightLiveChannel                = eventchan.Typed[HighlightLiveCodeEvent](eventchan.HighlightLive)
	notificationActivatedChannel        = eventchan.Typed[notify.Target](eventchan.NotificationActivated)
	notificationPresentChannel          = eventchan.Typed[notify.Send](eventchan.NotificationPresent)
	notificationSendChannel             = eventchan.Typed[notify.Send](eventchan.NotificationSend)
	notificationSoundChannel            = eventchan.Typed[notify.SoundCue](eventchan.NotificationSound)
	prCILogChannel                      = eventchan.Typed[PRCILogEvent](eventchan.PRCILog)
	prCIUpdatedChannel                  = eventchan.Typed[PRCIUpdatedEvent](eventchan.PRCIUpdated)
	prUpdatedChannel                    = eventchan.Typed[PRUpdatedEvent](eventchan.PRUpdated)
	pipelineUpdatedChannel              = eventchan.Typed[PipelineUpdatedEvent](eventchan.PipelineUpdated)
	windowBackgroundChannel             = eventchan.Typed[string](eventchan.WindowBackground)
	powerKeepAwakeChannel               = eventchan.Typed[keepAwakeDirective](eventchan.PowerKeepAwake)
	providerAccountChannel              = eventchan.Typed[ProviderAccountEvent](eventchan.ProviderAccount)
	providerAccountAutoSwitchChannel    = eventchan.Typed[accountswitch.Report](eventchan.ProviderAccountAutoSwitch)
	providerAccountSignInChannel        = eventchan.Typed[provideraccountapp.SignIn](eventchan.ProviderAccountSignIn)
	providerAccountUsageErrorChannel    = eventchan.Typed[ProviderAccountUsageErrorEvent](eventchan.ProviderAccountUsageError)
	providerBackgroundTaskOutputChannel = eventchan.Typed[tasktail.Event](eventchan.ProviderBackgroundTaskOutput)
	providerLoginChannel                = eventchan.Typed[provideraccountapp.LoginState](eventchan.ProviderLogin)
	providerQueueFlushedChannel         = eventchan.Typed[QueueFlushedEvent](eventchan.ProviderQueueFlushed)
	providerQueueRestoredChannel        = eventchan.Typed[QueueRestoredEvent](eventchan.ProviderQueueRestored)
	providerQueueStateChangedChannel    = eventchan.Typed[QueueStateChangedEvent](eventchan.ProviderQueueStateChanged)
	providerSendsPendingChannel         = eventchan.Typed[SendsPendingEvent](eventchan.ProviderSendsPending)
	providerSessionAccountChannel       = eventchan.Typed[ProviderSessionAccountEvent](eventchan.ProviderSessionAccount)
	providerStatusChannel               = eventchan.Typed[providerstatus.Event](eventchan.ProviderStatus)
	providerTerminalOutputChannel       = eventchan.Typed[ProviderTerminalOutputEvent](eventchan.ProviderTerminalOutput)
	providerUpdatesChannel              = eventchan.Typed[[]providerupdate.Status](eventchan.ProviderUpdates)
	pullsUpdatedChannel                 = eventchan.Typed[PRListSnapshot](eventchan.PullsUpdated)
	reviewCommentsChangedChannel        = eventchan.Typed[ReviewCommentsChangedEvent](eventchan.ReviewCommentsChanged)
	serviceUpdateOutcomeChannel         = eventchan.Typed[ServiceUpdateOutcome](eventchan.ServiceUpdateOutcome)
	serviceUpdateStatusChannel          = eventchan.Typed[ServiceUpdateStatus](eventchan.ServiceUpdateStatus)
	sessionImportProgressChannel        = eventchan.Typed[SessionImportProgressEvent](eventchan.SessionImportProgress)
	settingsUpdatedChannel              = eventchan.Typed[SettingsUpdatedEvent](eventchan.SettingsUpdated)
	shellCommandChannel                 = eventchan.Typed[ShellCommandEvent](eventchan.ShellCommand)
	systemStatsChannel                  = eventchan.Typed[SystemStats](eventchan.SystemStats)
	terminalEndFailedChannel            = eventchan.Typed[TerminalEndFailedEvent](eventchan.TerminalEndFailed)
	terminalExitChannel                 = eventchan.Typed[TerminalExitEvent](eventchan.TerminalExit)
	terminalOpenedChannel               = eventchan.Typed[TerminalHandle](eventchan.TerminalOpened)
	terminalOutputChannel               = eventchan.Typed[TerminalOutputEvent](eventchan.TerminalOutput)
	threadAgentRowsChangedChannel       = eventchan.Typed[ThreadAgentRowChange](eventchan.ThreadAgentRowsChanged)
	threadGroupUpdatedChannel           = eventchan.Typed[ThreadGroupUpdateEvent](eventchan.ThreadGroupUpdated)
	threadModeChangedChannel            = eventchan.Typed[ThreadModeChangedEvent](eventchan.ThreadModeChanged)
	threadRuntimeModeChangedChannel     = eventchan.Typed[ThreadRuntimeModeChangedEvent](eventchan.ThreadRuntimeModeChanged)
	threadTitleGenerationChannel        = eventchan.Typed[ThreadTitleGenerationEvent](eventchan.ThreadTitleGeneration)
	threadTransferChannel               = eventchan.Typed[store.ThreadTransfer](eventchan.ThreadTransfer)
	threadUnsavedRowsChannel            = eventchan.Typed[UnsavedThreadRowsEvent](eventchan.ThreadUnsavedRows)
	threadWakesChangedChannel           = eventchan.Typed[ThreadWakeChange](eventchan.ThreadWakesChanged)
	trackerBoardUpdatedChannel          = eventchan.Typed[trackerapp.BoardEvent](eventchan.TrackerBoardUpdated)
	trackerIssueUpdatedChannel          = eventchan.Typed[trackerapp.IssueEvent](eventchan.TrackerIssueUpdated)
	trackerTimeEntriesUpdatedChannel    = eventchan.Typed[trackerapp.TimeEntriesEvent](eventchan.TrackerTimeEntriesUpdated)
	updaterRestartChannel               = eventchan.Typed[RestartUpdateStatus](eventchan.UpdaterRestart)
	userMessageRevertedChannel          = eventchan.Typed[UserMessageRevertedEvent](eventchan.UserMessageReverted)
	webviewTrimChannel                  = eventchan.Typed[webviewTrimDirective](eventchan.WebviewTrim)
	worktreeRemovedChannel              = eventchan.Typed[WorktreeRemovedEvent](eventchan.WorktreeRemoved)
	worktreeSetupChannel                = eventchan.Typed[WorktreeSetupEvent](eventchan.WorktreeSetup)
)
