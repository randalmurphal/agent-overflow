import {
  ListThreadSliceAround as ListThreadSliceAroundRaw,
  ListItemsBeforeCursor as ListItemsBeforeCursorRaw,
  ListItemsAfterCursor as ListItemsAfterCursorRaw,
} from '../../../bindings/agent-overflow/app.js';
import type { TimelineSelection, TimelineScopeContext, TimelineCursor, ThreadFindSince } from '../../../bindings/agent-overflow/internal/store/models';
import { GetThreadUserMessageTicks as GetThreadUserMessageTicksRaw } from '../../../bindings/agent-overflow/app.js';
import { GetTimelineUserMessageTicks as GetTimelineUserMessageTicksRaw } from '../../../bindings/agent-overflow/app.js';
import {
  SearchThreadItems as SearchThreadItemsRaw,
  SearchTimelineItems as SearchTimelineItemsRaw,
} from '../../../bindings/agent-overflow/app.js';
import { requireThreadFindSupport, requireTimelineSelectionSupport } from './timelineSelectionSupport';
import { membersOnSightField, requestActivityRunRule } from './activityRunRule';
import type { ActivityRunRule } from '../utils/activityRunSpans';

/**
 * A history answer with the activity-run rule its request was grouped by
 * (`requestActivityRunRule`, read once when the call is issued). Whatever
 * installs the answer labels what it installs with this rule, never with
 * the rule current when it lands.
 */
export type RuledRead<T> = T & { activityRunRule: ActivityRunRule };
// Re-export Wails v3 generated bindings used by components.
//
// Every entry here is produced by `wails3 generate bindings -ts`. When
// a new App method is added on the Go side, run
// `wails3 task common:generate:bindings` and re-export it from this file
// -- do not hand-wrap bindings.
//
// Every call below lands on the transport `lib/transport/handle.ts`
// resolves: the generated wrappers call the runtime shim's `Call.ByID`,
// which asks for the connection per call instead of importing the WS
// singleton, so a second attached backend is a change to that resolution
// and not to this file (docs/specs/remote-access.md §10).
export {
  VerifyBrowserUnlock,
  GetProjectNewThreadDefaults,
  MintOwnDevicePairingOnNetwork,
  OpenOwnComputerPairing,
  ListOwnDevices,
  SyncOwnDevices,
  IntroduceOwnDevice,
  MintOwnDeviceIntroduction,
  AcceptOwnDeviceIntroduction,
  GetComputerRoutes,
  GetDeviceName,
  SetDeviceName,
  UpdateClientDeviceName,
	ListAgentComputers,
	SetAgentComputerEnabled,
	PairAgentComputer,
  // Thread management
  UnarchiveThread,
  ForkThread,
  ForkThreadFromMessage,
  ForkSideChat,
  PromoteScratchThread,
  BeginThreadTransfer,
  GetThreadTransferDestinationProject,
  BindThreadTransferDestination,
  CreateThreadTransferOffer,
  GetThreadTransfers,
  GetThreadTransferStatus,
  GetThreadTransferIntent,
  RetryThreadTransfer,
  CancelThreadTransfer,
  DiscardUnpreparedThreadTransfer,
  RevertConversationAndResendMessage,
  GetThread,
  ListArchivedThreads,
  ListThreads,
  MarkThreadUnread,
  PinThread,
  SetThreadPinGroup,
  UnpinThread,
  RenameThread,
  RegenerateThreadTitle,
  SwitchThread,
  UpdateThreadModelSelection,
  UpdateThreadMode,
  UpdateThreadReasoningEffort,
  UpdateThreadFastMode,
  UpdateThreadContextWindow,
  UpdateThreadRuntimeMode,
  UpdateThreadBranch,
  UpdateThreadWorkspace,

  // Thread groups (sidebar grouping rows; docs/specs/sidebar-thread-groups.md)
  ListThreadGroups,
  ListAssistantPastThreads,
  CreateAssistant,
  SetAssistantProjects,
  StartNextAssistantThread,
  CreateThreadGroup,
  RenameThreadGroup,
  DeleteThreadGroup,
  SetThreadGroup,
  SetThreadPlacement,

  // Session management
  AutoResumeThread,
  ReconnectSession,
  DismissSessionBanner,
  DismissUnsavedThreadRows,
  GetThreadUnsavedRows,
  InterruptTurn,
  GetConversationMutationState,
  GetThreadLiveState,
  ListThreadLiveActivity,
  ListUnsettledFlushes,
  ListPendingInteractiveRequests,
  RespondToApproval,
  RespondToUserInput,
  SendPlanRevisionComments,

  // Background tasks. The per-row stops are deliberately separate
  // bindings: they take different id namespaces (Claude task id vs Codex
  // PTY process id vs Codex subagent launch id) and drive different
  // provider RPCs, so callers branch on provider. Stop All is one
  // thread-level call naming the launches, with a result per launch.
  StopClaudeTask,
  TerminateCodexBackgroundTerminal,
  StopCodexSubagent,
  StopBackgroundTasks,
  // The opposite direction, Claude only: detach a running foreground
  // subagent / Bash from the turn instead of killing it. Keyed by
  // tool_use_id (the launch ROW id), not the task id StopClaudeTask
  // takes — Codex has no equivalent.
  BackgroundClaudeTask,
  // The live tail of a running Claude background command's output file,
  // for the tray row a user expanded: one watch per launch per client,
  // released on collapse (stores/backgroundTaskOutput.svelte.ts owns both).
  WatchBackgroundTaskOutput,
  UnwatchBackgroundTaskOutput,

  // Codex thread operations the composer's `/compact` and `/review`
  // commands drive. Both are LOCAL-ONLY, both need a live session, and
  // both start a NON-STEERABLE turn — callers must refuse on a busy
  // thread rather than queue.
  CompactCodexThread,

  // Live-session context breakdown (Claude's canonical /context read).
  // On-demand only — the always-on meter is fed by streaming usage events.
  GetThreadContextUsage,

  // Data access
  GetPayloadPreview,
  GetPayloadChunk,
  GetPayloadData,

  // Settings (GetSettings and UpdateSettings are below: answers as sent)
  GetClaudeTranscriptRetention,
  ClearBrowserSiteData,
  BrowserCompanionDo,
  BrowserCompanionFind,
  BrowserCompanionThreadState,
  BrowserCompanionPaneAttach,
  BrowserCompanionPaneDetach,
  BrowserCompanionPaneRect,
  BrowserCompanionRecentAddresses,
  BrowserCompanionRevealPageFile,

  // Per-project worktree setup (Settings -> Projects). Dedicated
  // read/write pair rather than settings keys: the recipe lives on the
  // project row, and the setter validates before persisting because the
  // argv commands it stores run unattended on every worktree the project
  // cuts. See app_projects.go.
  GetProjectWorktreeSetup,
  SetProjectWorktreeSetup,

  // Chat-thread worktree setup runs. The snapshot is the reconnect
  // companion to the worktree:setup event stream (a client that missed
  // every frame converges on the same state); the retry re-reads the
  // project's recipe, so fixing it in Settings and pressing Retry does
  // what the user means; dismiss retires a failure in every client. See
  // app_worktree_setup.go.
  DismissThreadWorktreeSetup,
  GetThreadWorktreeSetup,
  RetryThreadWorktreeSetup,

  // Composer shell commands (`!command`, and Run on a shell code block).
  // The snapshot is the reconnect companion of the shell:command stream;
  // the output read serves a sent command's timeline row; the answer types
  // a line into a running command's terminal and is never retried. See
  // app_shell_command.go.
  AnswerThreadShellCommand,
  RunThreadShellCommand,
  StopThreadShellCommand,
  GetThreadShellCommands,
  ReadShellAttachmentOutput,

  // Usage accounting (append-only ledger aggregates; costs are
  // wire-true for Claude, table-priced at read time for Codex /
  // claude-tui — see internal/usagecost).
  GetUsageStats,
  // Codex's OWN account-level token report, not the AO ledger. Returns
  // null when there is nothing to report (older codex, an API-key login,
  // a brand-new account) — absence, never zeros. See app_codex_bindings.go.
  GetCodexAccountUsage,
  GetRateLimitsSnapshots,
  ListProviderAccounts,
  // A provider sign-in is a session, not one blocking call: it may be
  // finished on a different device than the one that started it, so the
  // link goes out and the answer comes back through four fast calls plus
  // the `provider:login` push. See internal/provideraccountapp/loginsession.go.
  StartProviderLogin,
  GetProviderLoginState,
  SubmitProviderLoginCode,
  CancelProviderLogin,
  SwitchProviderAccount,
  RemoveProviderAccount,
  ReorderProviderAccounts,
  SetProviderAccountAutoSwitch,
  RefreshProviderAccountUsage,
  // Spend one of an account's usage resets, or finish the one Codex has not
  // confirmed, then read its usage again. A computer on an older release
  // lists no resets and no unconfirmed one, so nothing offers either there.
  // See internal/provideraccountapp/usage_resets.go.
  SpendProviderAccountReset,
  FinishProviderAccountReset,

  // Per-client UI view state (ui_state table) behind stores/appStorage.ts.
  GetUIState,

  // Network bindings (LAN-bind toggle, canonical domain and its
  // certificate, for the embedded transport). RenewCanonicalDomainCert
  // kicks the reconciler and returns immediately: obtaining a
  // certificate outlives an RPC, so the screen polls
  // GetNetworkSettings while `tls.renewing` is set.
  GetNetworkSettings,
  SetNetworkSettings,
  RenewCanonicalDomainCert,

  // The tailnet node rides the same two calls: the toggle and its
  // coordination server are fields on the network record, so turning it
  // on is one step-up-gated write. ForgetTailnetNode is the separate act
  // that deletes the node's identity, and the backend refuses it until
  // the feature is off.
  ForgetTailnetNode,

  // Device access (Settings → Devices → Access & network): the paired-device
  // list, the pairing lifecycle, and revocation. Every one needs
  // `access:admin`; MintDevicePairing also needs a host-presence proof,
  // so a link can only be created from the backend's own screen.
  GetAccessOverview,
  MintDevicePairing,
  MintDevicePairingOnNetwork,
  DiscoverComputers,
  OpenComputerPairing,
  ComputerPairingStatus,
  CloseComputerPairing,
  DevicePairingStatus,
  ConfirmDevicePairing,
  CancelDevicePairing,
  RevokeAccessDevice,
  RevokeAccessSession,
  RestoreAccessDevice,
  ForgetAccessDevice,

  // Phone push (docs/specs/remote-access.md §9). The two registrations
  // are at the SESSION FLOOR because each reaches the calling device's own
  // row and no other; the status read and the credential pair are
  // `access:admin`, the pair step-up gated on top, so both "my phone
  // stopped buzzing" and "install the key on the serve host" are done from
  // somewhere other than the machine.
  RegisterPushToken,
  UnregisterPushToken,
  GetPushSenderStatus,
  SetPushSenderCredential,
  ClearPushSenderCredential,

  // Passkeys, on the same `access:admin` surface. Registration is
  // additionally step-up gated, because it issues something that admits a
  // future caller; the two ceremony calls below are the FLOOR, since they
  // are how a session satisfies that gate rather than something it is
  // granted. Signing IN has no binding at all — its caller holds no
  // session, so it is an HTTP route (transport/deviceSession.ts).
  BeginPasskeyRegistration,
  BeginPairedPasskeyRegistration,
  FinishPasskeyRegistration,
  ListPasskeys,
  ListPasskeyHosts,
  PasskeyEnrollmentOffered,
  MintPasskeySetupPairing,
  DeletePasskey,
  BeginPasskeyStepUp,
  DeviceStepUpStatus,
  BeginDeviceStepUpEnrollment,
  FinishDeviceStepUpEnrollment,
  RemoveDeviceStepUpKey,

  // WSL distro switcher — exposed only when the backend is running
  // inside a WSL distribution spawned by the Windows launcher. The
  // setter mutates %APPDATA%\agent-overflow\wsl.json so the next
  // launcher boot picks the new distro.
  IsWSL,
  ListWSLDistros,
  GetWSLDistroPreference,
  SetWSLDistroPreference,
  // Launcher GPU vsync preference (Settings → Performance), stored in the
  // same wsl.json; the launcher reads it on its next start.
  GetWebviewGPUVsyncDisabled,
  SetWebviewGPUVsyncDisabled,
  // OTLP tracing as saved and as this session started with it (Settings →
  // Observability); tracing is wired once at start.
  GetObservabilityTracing,

  // Host app launchers: editor, browser URL opener, catalog, persistence.
  OpenInEditor,
  OpenExternalURL,
  ListAvailableEditors,
  GetEditorSettings,
  SetEditorSettings,

  // The port gateway (docs/specs/remote-access.md §7): one machine's
  // shareable dev-server ports, and a single-use URL to open one from
  // another device. Read through stores/devServers.svelte.ts.
  GetDevServers,
  AllowPreviewPort,
  DisallowPreviewPort,
  MintPreviewURL,
  MintFilePreviewURL,

  // The other machines this installation drives. Host-scoped: attaching
  // one is something only the person at this keyboard does.
  ListBackends,
  AddBackend,
  RemoveBackend,
  RepairBackendAddress,
  CheckBackendRoutes,
  ProbeSSHHost,
  StartSSHConnection,
  GetSSHConnection,
  ConfirmSSHConnection,
  CancelSSHConnection,
  StartSSHComputer,

  // Provider detection
  GetProviderStatuses,
  GetModelsForProvider,
  // What the computer would make of each agent profile (Settings, Agents).
  // Whether each provider's own memory is on as the user configured it
  // (Settings, Memory).
  // Composer command menu sources. GetClaudeSlashCommands is a pure read
  // of what the zero-token account probe left behind (never spawns) and
  // is available on a cold thread; GetCodexSkills and GetClaudeSkills
  // are LOCAL-ONLY and directory-scoped, so callers pass the thread's
  // workspace path and must tolerate a remote-client refusal.
  GetClaudeSlashCommands,
  GetClaudeSkills,
  GetCodexSkills,
  RecheckClaudeAccount,
  RecheckCodexAccount,
  RecheckAgyAccount,

  // Git operations
  GenerateCommitMessage,
  GetGitStatus,
  GitStatusSubscribe,
  GitStatusUnsubscribe,
  GitListBranches,
  GitListTags,
  GitRefreshTags,
  GitListWorktrees,
  GitCommit,
  GetGitActionOutcome,
  ListCommitFiles,
  GitPush,
  GitPull,
  GitFetchOrigin,
  GitCheckout,
  GitCreateBranchFrom,
  GitCreatePR,
  GitMaybeFetchRemotes,
  GitListBranchPruneCandidates,
  GitPruneBranches,
  GitSyncBranch,
  GitWorktreeStatus,
  PrepareThreadWorktree,
  AttachThreadWorktree,
  RemoveOtherWorktree,

  // Terminal operations
  CloseTerminal,
  CloseThreadTerminals,
  GetTerminalReplay,
  ListTerminals,
  OpenTerminal,
  MoveThreadTerminals,
  RefreshTerminal,
  ResizeTerminal,
  WriteTerminal,

  // Provider terminal (claude-tui take-control)
  ProviderTerminalAttach,
  ProviderTerminalDetach,
  ProviderTerminalReplay,
  ProviderTerminalInput,
  ProviderTerminalResize,
  ProviderTerminalSetControl,

  // Composer enhancements.
  //
  // Attachment BYTES do not cross here: they ride HTTP, admitted by a
  // single-use ticket whose Mint call lib/transport/attachmentTransfer.ts
  // makes itself. GetAttachmentThumbnail is the deliberate exception:
  // ~10-30 KB is not a large body, and a grid would pay a mint round trip
  // per tile.
  //
  // Dictation: a recording opened on the composer's computer, its pieces
  // uploaded over HTTP under single-use tickets, transcribed on finish
  // (lib/dictation/, lib/transport/attachmentTransfer.ts).
  DictationSources,
  BeginDictation,
  FinishDictation,
  CancelDictation,
  // Live dictation: PCM streamed to the composer's computer, which relays
  // it to OpenAI with its API key and answers with the text heard so far.
  BeginLiveDictation,
  AppendLiveDictation,
  FinishLiveDictation,
  CancelLiveDictation,
  // The OpenAI API key file Settings > Voice describes and opens.
  OpenAIKeyFile,
  EditOpenAIKeyFile,
  // Read aloud in OpenAI voices: a section admitted on the reply's
  // computer, its WAV fetched over HTTP under a single-use ticket, and
  // given back when a skip or a stop abandons it.
  ReadAloudSource,
  MintReadAloudTicket,
  ReleaseReadAloudTicket,
  // Writes an image attachment into the owning computer's Downloads folder,
  // for a client that cannot run a browser download (utils/fileSaveAction.ts).
  SaveAttachment,
  ListAttachments,
  DeleteAttachment,
  GetAttachmentThumbnail,
  GetLocalImage,
  SaveLocalImage,
  // A repository image; a computer without them refuses, which says so.
  GetGitBlobImage,
  SaveGitBlobImage,
  SaveDraft,
  GetDraft,
  DeleteEmptyDraftThread,
  SearchWorkspaceFiles,
  WriteWorkspaceFile,
  ListChatBarFavorites,

  // Message search
  SearchThreadMessages,

  // Keybindings
  GetKeybindings,
  UpdateKeybindings,
  ResetKeybindings,

  // Theme files + appearance selection (<configDir>/themes). The read
  // is LAN-allowed like GetKeybindings; both writers are local-only.
  GetThemeFiles,
  GetSpinnerFiles,
  SetAppearance,
  SetWindowBackgroundColor,

  // The system-sound audition: a real banner on the host's own screen,
  // host-scoped for the reason SetAppearance is.
  PreviewNotificationSound,

  // The custom notification-cue library (<configDir>/sounds). Unlike themes
  // and working sprites it belongs to the backend host, not to this screen: the
  // machine that raises the notification is the one holding the file.
  GetSoundFiles,
  PutSoundFile,
  DeleteSoundFile,

  // Review pane diffs (workspace / branch / per-commit / edits). An Open*
  // call returns a connection-owned handle and the first chunk; the rest
  // is read by offset and the handle released at the end
  // (stores/reviewDiffStream.ts).
  OpenWorkspaceDiff,
  OpenCommitFileDiff,
  OpenBranchBaseDiff,
  OpenCommitDiff,
  ReadReviewDiff,
  ReleaseReviewDiff,
  ListBranchCommits,
  ListRecentCommits,
  GetDiffContextLines,
  GetEditDiffContextLines,
  // A review diff file's sizes, and its image bytes behind a single-use URL
  // (the local-image byte route, utils/mediaBlobCache.ts).
  GetReviewDiffFileSizes,
  GetReviewDiffImage,
  GetEditDiffImage,
  VerifyEditDiffs,
  ListThreadEditDiffs,
  OpenEditDiff,
  OpenTurnEditsDiff,
  GetPayloadPatchSpans,

  // Syntax-highlight span metadata (backend tree-sitter)
  HighlightClassNames,
  HighlightSchemaVersion,
  HighlightCode,
  HighlightPatch,
  HighlightPatchWithContext,
  ResyncLiveCode,
  HighlightEditPatchWithContext,

  // Dev-only UI render tracing
  AppendUIRenderTraceBatch,
  BookmarkUIRenderTrace,

  // Always-on frontend runtime-error log
  ReportFrontendErrorBatch,

  // Idle renderer memory trim (stores/idleMemoryTrim.ts)
  RequestWebviewMemoryTrim,

  // Turn lifecycle
  ListRecentTurns,

  // Windowed history + thread-wide aggregates. See /app_paging.go.
  // Active panes load a bounded slice and page by item-coordinate
  // cursor; there is no turn-based pager.
  //
  // Recovery route out of the wire projection: returns the complete
  // stored `meta` / `payloadMeta` / `payloadPreviewSpans` for one item,
  // for a consumer that reached a projection marker and now needs the
  // value behind it. Fetched on expand, never on arrival.
  GetThreadItemProjectionSource,
  ListThreadProposedPlans,
  ListProposedPlanComments,
  CountRunningBackgroundTasks,
  CreateProposedPlanComment,
  UpdateProposedPlanComment,
  DeleteProposedPlanComment,
  ListDiffReviewComments,
  CreateDiffReviewComment,
  UpdateDiffReviewComment,
  DeleteDiffReviewComment,
  MarkDiffReviewCommentsSent,
  SendDiffReviewComments,
  GetPRDetail,
  OpenPRDiff,
  ListPRCommits,
  OpenPRCommitDiff,
  GetPRMergeConflicts,
  GetMergeConflictFile,
  SavePRCIJobLog,
  SavePRCIJobLogSection,
  // A window of a followed CI job log, read from the backend cache by the
  // log view's block cache (ciLogBlocks.svelte.ts).
  GetPRCILogLines,
  // The review pane's find over a CI job log, on the backend cache.
  SearchPRCILog,
  // Forge-hosted attachments referenced by PR/MR content: one mints a
  // single-use ticketed URL for the bytes, the other writes the file into
  // the owning computer's Downloads folder.
  FetchForgeAttachment,
  SaveForgeAttachment,
  ListPRReviewThreads,
  SubmitPRReview,
  // What a submit attempt did, asked after its answer was lost.
  GetPRReviewSubmitOutcome,
  ReplyToPRThread,
  SetPRThreadResolved,
  // The comment actions (docs/specs/pull-requests.md): a comment posted
  // now on a line or on the PR itself, and an edit or delete of a sent
  // one. Each success has the PR's pump poll at once.
  PostPRLineComment,
  PostPRComment,
  EditPRComment,
  DeletePRComment,
  // A comment's reactions and its suggestions' apply: each success has
  // the PR's pump poll at once.
  SetPRCommentReaction,
  ApplyPRSuggestion,
  // An editor's preview: where the backend reads suggestion fences.
  ParseCommentSuggestions,
  // The Merge section's actions (docs/specs/pull-requests.md): each is the
  // user's own, and a success has the PR's pump poll at once.
  ApprovePR,
  UnapprovePR,
  MergePR,
  CancelPRAutoMerge,
  UpdatePRBranch,
  MarkPRReady,
  // Managing the PR (stores/prManage.svelte.ts): its text, people, labels,
  // state and reviews, each confirmed by the pump as the merge actions
  // are, and the two reads outside the tick (a picker's search, the
  // default merge commit message).
  EditPR,
  SetPRReviewers,
  SetPRAssignees,
  SetPRLabels,
  SetPRState,
  RerequestPRReview,
  DismissPRReview,
  BypassPRRequestedChanges,
  SearchPRCandidates,
  GetPRMergeMessage,
  SubscribePRUpdates,
  UnsubscribePRUpdates,
  SetPRUpdatesActive,
  SetPRCILogFollows,
  RefreshPRCI,
  // The CI actions on a subscribed PR's or pipeline's CI (stores/ciActions.svelte.ts),
  // and the artifacts download beside the CI log save.
  RunPRCIAction,
  RunPipelineAction,
  SaveCIArtifacts,
  // The Pull requests page (docs/specs/pull-requests.md): the forge
  // projects, the list pump, what the user saw of each PR, opening a
  // thread on a PR's head, the drafts a PR owns, and the Pipelines tab's
  // reads and pipeline pump. Handle calls are pinned to the computer
  // whose subscribe answered.
  ListForgeProjects,
  SubscribePRList,
  SetPRListActive,
  RefreshPRList,
  UnsubscribePRList,
  ListThreadsOnPR,
  OpenPRThread,
  ListPRDiffReviewComments,
  CreatePRDiffReviewComment,
  UpdatePRDiffReviewComment,
  DeletePRDiffReviewComment,
  MarkPRDiffReviewCommentsSent,
  SendPRDiffReviewComments,
  ListProjectPipelines,
  ReadPipelineStages,
  SubscribePipeline,
  SetPipelineActive,
  SetPipelineFollows,
  RefreshPipeline,
  UnsubscribePipeline,
  // A tracker board's subscription (stores/trackerBoard.svelte.ts).
  SubscribeTrackerBoard,
  TrackerBoard,
  TrackerSectionRows,
  TrackerBoardPatch,
  SetTrackerSubscriptionVisible,
  RefreshTrackerSubscription,
  ReleaseTrackerSubscription,
  // A subscribed board's dashboards (stores/trackerDashboard.svelte.ts);
  // TrackerDashboards is below.
  EvaluateTrackerDashboard,
  TrackerDashboardDrill,
  KeepTrackerWidget,
  DismissTrackerWidget,
  RemoveTrackerWidget,
  SetTrackerWidgetLimit,
  PinTrackerWidget,
  // A ticket's subscription, its writes and the reads its pickers make
  // (stores/trackerTicket.svelte.ts, stores/trackerTicketWrites.svelte.ts).
  SubscribeTrackerTicket,
  TrackerTicket,
  TrackerComments,
  TrackerAssignableUsers,
  TrackerChoices,
  TrackerSprintChoices,
  EditTrackerIssue,
  MoveTrackerIssue,
  SetTrackerEstimate,
  AddTrackerComment,
  EditTrackerComment,
  DeleteTrackerComment,
  // What a card on the Board changes besides those: the moves its carry
  // and Move to… read, its rank and its sprint
  // (stores/trackerBoardCarry.svelte.ts).
  TrackerMoves,
  RankTrackerIssues,
  MoveTrackerIssuesToSprint,
  // What the Backlog screen writes besides those: a ticket made in a
  // section, with the board's projects, the types and the fields its form
  // asks, and a board's sprints (stores/trackerTicketWrites.svelte.ts).
  CreateTrackerIssue,
  TrackerBoardProjects,
  TrackerIssueTypes,
  TrackerCreateFields,
  // The types a project has, which the Credit group picks support
  // types from (stores/trackerTicketWrites.svelte.ts).
  TrackerProjectIssueTypes,
  CreateTrackerSprint,
  EditTrackerSprint,
  StartTrackerSprint,
  CompleteTrackerSprint,
  // A ticket's attachments, links and planning poker
  // (stores/trackerTicketWrites.svelte.ts, stores/trackerTicket.svelte.ts;
  // the bytes' tickets are minted by transport/attachmentTransfer.ts).
  SaveTrackerAttachment,
  TrackerLinkTypes,
  LinkTrackerIssues,
  UnlinkTrackerIssues,
  TrackerPokerSupport,
  FollowTrackerPoker,
  TrackerPoker,
  VoteTrackerPoker,
  RevealTrackerPoker,
  ClearTrackerPokerVotes,
  // A thread's ticket link (stores/threadTicketLinks.svelte.ts).
  ClearThreadTicket,
  SetThreadTicket,
  // A ticket's Work: its pull requests and branches, and the threads of
  // its Ask and Start work (stores/ticketWork.svelte.ts).
  GetTicketWork,
  // A project's tracker setup file, its statuses, its boards' pace, its
  // fields to pin by site and a board's support tickets
  // (stores/trackerSetup.svelte.ts).
  ProjectTrackerSetup,
  ProjectTrackerStatuses,
  ProjectTrackerPace,
  ProjectTrackerSiteFields,
  ProjectTrackerSupport,
  SetProjectTrackerSetup,
  // Who each forge account is in a connection's tracker, a person's word
  // on one, and the people that word picks from
  // (stores/trackerSetup.svelte.ts).
  TrackerForgeAccounts,
  SetTrackerForgeAccount,
  TrackerPeople,
  // A person's logged time and its writes (stores/trackerTime.svelte.ts,
  // stores/trackerTimeWrites.svelte.ts).
  TrackerWorklogs,
  RefreshTrackerWorklogs,
  // The reads of your logged time a dashboard's widgets need
  // (stores/trackerDashboard.svelte.ts).
  ReadTrackerWorklogDays,
  AddTrackerWorklog,
  EditTrackerWorklog,
  DeleteTrackerWorklog,
  // An agent's time draft: a call's entries, and the person's changes,
  // removals and approvals of entries (stores/trackerTimeDraft.svelte.ts,
  // stores/trackerTimeWrites.svelte.ts).
  ThreadTimeEntries,
  EditTrackerTimeEntry,
  RemoveTrackerTimeEntries,
  PostTrackerTimeEntries,
  // The tickets a person finds by key or by words (components/issues/TicketFinder.svelte).
  TrackerLookup,
  TrackerSearch,
  ListLiveBackgroundTasks,
  GetThreadWakeDetail,
  WakeThreadWakeNow,
  CancelThreadWake,
  StopThreadAgentIncoming,
  StopThreadAgentRow,
  StopThreadAgentRows,
  CancelThreadRemoteCommand,
  ListThreadRemoteCommands,
  ReadThreadRemoteLog,
  GetWorkspaceActivity,
  GetThreadItem,
  GetThreadUserMessageHistory,
  GetThreadTurnPreview,

  // Projects + directory browser
  ArchiveProject,
  BrowseDirectory,
  CreateProject,
  DeleteProject,
  InspectProjectFolder,
  RefreshProjectIdentity,
  CreateProjectCheckout,
  ProjectDeletionPreview,
  ListProjects,
  RenameProject,
  UpdateProjectSortPositions,

  // Session import (provider session files → AO threads). All five ride
  // `threads:operate`: they read the provider homes and name file paths,
  // so a session without that grant is refused and the surface has to
  // stay disabled there (stores/sessionImport.svelte.ts refuses first).
  // ImportSessions starts an ASYNC run — progress arrives on the
  // `session-import:progress` channel, never as a return value.
  ListImportableSessions,
  ImportSessions,
  CancelSessionImport,
  CheckThreadImportUpdates,
  ImportThreadUpdates,

  // MCP (provider-native state: live session truth per thread, config
  // + status cache for threads without a session)
  ListThreadMcpServers,
  ListWorkspaceMcpServers,
  SetThreadMcpServerEnabled,
  SetWorkspaceMcpServerEnabled,
  ReconnectMcpServer,
  GetMcpServerStatus,
  RefreshMcpServerStatus,
  TriggerMcpAuth,
  TriggerWorkspaceMcpAuth,

  // In-app self-update (internal/appupdate, via root bindings). `host`-scoped — no grant reaches them.
  CheckForUpdate,
  GetUpdaterStatus,
  ListReleases,
  DownloadUpdate,
  RestartToUpdate,
  CancelRestartToUpdate,

  // Updating a SUPERVISED serve host from wherever you are
  // (docs/architecture/serve-mode.md § Updating over the wire). All are
  // `access:admin` and `route selected`; the request is step-up gated on
  // top, and the interception in the dispatch path collects that proof.
  // CloseTerminalsForUpdate also needs `terminal:operate`, and is offered
  // only by a status whose `waitingKind` is `terminals`, which no computer
  // that lacks it sends.
  GetServiceUpdateStatus,
  ListServiceReleases,
  RequestServiceUpdate,
  CancelServiceUpdate,
  CloseTerminalsForUpdate,

  // Provider CLI updates on the selected computer. All four are
  // `access:admin`; RunProviderUpdate is step-up gated on top.
  GetProviderUpdates,
  CheckProviderUpdates,
  GetProviderUpdateNotes,
  RunProviderUpdate,

  // Workflows
  WorkflowAnswerQuestion,
  WorkflowCancelItem,
  WorkflowCleanupItem,
  WorkflowCompleteTakeover,
  WorkflowCreateItemPR,
  WorkflowDiscussPR,
  WorkflowDiscardItem,
  WorkflowDiscardPreview,
  WorkflowDropUnit,
  WorkflowFetchPRReviewComments,
  WorkflowGetEngineState,
  WorkflowGetItem,
  WorkflowGetRunMap,
  WorkflowListDefinitions,
  WorkflowListItemCosts,
  WorkflowListItems,
  WorkflowListUnresolvedItems,
  WorkflowMergeItem,
  WorkflowPauseItem,
  WorkflowRequestSoftStop,
  WorkflowResolveGate,
  WorkflowResumeItem,
  WorkflowRerunItem,
  WorkflowRetryFailedUnits,
  WorkflowRetryUnit,
  WorkflowSendPRReviewCommentsToThread,
  WorkflowSetGlobalPause,
  WorkflowStartRun,
  WorkflowTakeOverUnit,

  // Build-time stamped binary version (Settings footer).
  Version,

  // Error reports: the backend log lines leading up to a failure.
  GetErrorLogLines,
} from '../../../bindings/agent-overflow/app.js';

// Model classes needed for constructing RPC parameters.
export {
  ApprovalResponse,
  ElicitationResolution,
  PermissionProfile,
  UserInputResponse,
} from '../../../bindings/agent-overflow/internal/provider/models.js';

// Structured response types surfaced to components.
export type { PastThreadsCursor } from '../../../bindings/agent-overflow/internal/store/models.js';
export {
  ChatBarFavorite,
  ThreadFindSince,
  ThreadMessageHit,
} from '../../../bindings/agent-overflow/internal/store/models.js';
export {
  ServerStatus as MCPServerStatus,
} from '../../../bindings/agent-overflow/internal/mcpstatus/models.js';
export {
  LoginMethod as ProviderLoginMethod,
  LoginPhase as ProviderLoginPhase,
  LoginState as ProviderLoginState,
  ResetSpendResult as ProviderAccountResetResult,
} from '../../../bindings/agent-overflow/internal/provideraccountapp/models.js';
export {
  UsageResetOption as ProviderAccountResetOption,
} from '../../../bindings/agent-overflow/internal/provideraccounts/models.js';
export { EditorSettings } from '../../../bindings/agent-overflow/internal/settings/models.js';
export {
  Attached as AttachedBackend,
} from '../../../bindings/agent-overflow/internal/attachedbackends/models.js';
export {
  ManagedProviderAccount,
  CodexAccountUsage,
  EditorInfo,
  GitStatusSubscriptionResult,
  MCPAuthInitResult,
  ReleaseSummary,
  RemoteJobRecord,
  TerminalOpenOptions,
  ThreadMCPServer,
  BrowserCompanionAction,
  BrowserFindAction,
  BusyThread,
  WorkspaceActivity,
  WorktreeStatus,
  ThreadWakeRow,
  ThreadWakes,
  ThreadAgentRow,
  ThreadAgentStop,
  StandingAgentWakes,
  ThreadWakeDetail,
  ThreadWorkerSummary,
  ThreadWorkerSummaryPage,
} from '../../../bindings/agent-overflow/internal/app/models.js';
export {
  CompanionEvent as BrowserCompanionEvent,
  FindState as BrowserFindState,
  PageInfo as BrowserPageInfo,
  PaneRect as BrowserPaneRect,
  RecentAddress as BrowserRecentAddress,
  ThreadDownload as BrowserDownload,
} from '../../../bindings/agent-overflow/internal/browser/models.js';
export {
  Keybinding,
} from '../../../bindings/agent-overflow/internal/keybindings/models.js';
export {
  Appearance as ThemeAppearance,
  Files as ThemeFiles,
} from '../../../bindings/agent-overflow/internal/theme/models.js';
export {
  Settings as NetworkSettings,
} from '../../../bindings/agent-overflow/internal/network/models.js';
// One result per launch a Stop All named; read, never constructed.
export type { BackgroundTaskStop } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { DictationSources as DictationSourceSet } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { OpenAIKeyFile as OpenAIKeyFileStatus } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { ReadAloudSourceStatus, ReadAloudVoice } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { ReviewDiffChunk, ReviewDiffOpened } from '../../../bindings/agent-overflow/internal/app/models.js';
export type {
  ForgeProject,
  PipelineListResult,
  PipelineStages,
  PRThread,
} from '../../../bindings/agent-overflow/internal/app/models.js';
export type {
  PRListItem,
  PRListSnapshot,
  ProjectPRList,
} from '../../../bindings/agent-overflow/internal/forgeapp/models.js';
export type {
  Notes as ProviderUpdateNotes,
  Status as ProviderUpdateStatus,
} from '../../../bindings/agent-overflow/internal/providerupdate/models.js';
export type { Snapshot as BackgroundTaskOutputSnapshot } from '../../../bindings/agent-overflow/internal/tasktail/models.js';// Dev-server rows are read-only views of one machine's scan, never
// constructed by a component.
export type {
  DevServer,
  DevServerList,
} from '../../../bindings/agent-overflow/internal/devscan/models.js';
// Device-access DTOs are read-only views; components never construct
// one, so type-only exports keep the classes out of the bundle.
export type {
  AccessOverview,
  AccessDevice,
  AccessSession,
  PendingPairing,
  PairingInvite,
  PairingStatusView,
  DeviceRevocationResult,
  PasskeyHost,
  PasskeySummary,
  PushSenderStatus,
  ServiceUpdateStatus,
} from '../../../bindings/agent-overflow/internal/app/models.js';
export {
  Distro as WSLDistro,
} from '../../../bindings/agent-overflow/internal/wsllauncher/models.js';

// CreateThread wrapper. The generated `CreateThread(opts: CreateThreadOptions)`
// types `opts` as a class instance; callers pass partial literals like
// `{ projectId }` which TS accepts structurally at the function boundary
// but trips when callers assign to a variable typed as the class. Keeping
// a thin interface + wrapper here lets every call site hand a plain
// object and cast the result without going through the class ceremony.
import {
  CreateThread as CreateThreadRaw,
  MoveDraftToThread as MoveDraftToThreadRaw,
  BeginDraftProjectTransfer as BeginDraftProjectTransferRaw,
  GetThreadDefaults as GetThreadDefaultsRaw,
  SendMessageWithOptions as SendMessageWithOptionsRaw,
  StartTerminal as StartTerminalRaw,
  StartTicketThread as StartTicketThreadRaw,
  StartTicketsThread as StartTicketsThreadRaw,
  StartTrackerDashboardThread as StartTrackerDashboardThreadRaw,
  UpdateNewThreadDefaults as UpdateNewThreadDefaultsRaw,
} from '../../../bindings/agent-overflow/app.js';
import {
  CreateThreadOptions as CreateThreadOptionsClass,
  DraftSnapshot as DraftSnapshotClass,
  NewThreadDefaultsUpdate as NewThreadDefaultsUpdateClass,
  SendMessageOptions as SendMessageOptionsClass,
  StartTerminalOptions as StartTerminalOptionsClass,
  StartTicketThreadRequest as StartTicketThreadRequestClass,
  StartTicketsThreadRequest as StartTicketsThreadRequestClass,
} from '../../../bindings/agent-overflow/internal/app/models.js';
import type { SourceDiffReview, SourceProposedPlan, Thread } from '../types/models';
import type { DraftSnapshot } from '../types/draft';
import type { ReasoningEffort } from '../types/settings';

export interface CreateThreadOptions {
  projectId: string;
  groupId?: string;
  title?: string;
  provider?: 'claude' | 'claude-tui' | 'codex' | 'agy' | string;
  model?: string;
  mode?: 'chat' | 'plan' | string;
  // `| string` keeps a slug this build does not know from failing to
  // compile; the union is the canonical set (see types/settings.ts).
  reasoningEffort?: ReasoningEffort | string;
  fastMode?: boolean | null;
  contextWindow?: number;
  autoCompactStandardPercent?: number | null;
  autoCompactExtendedPercent?: number | null;
  runtimeMode?: string;
  worktreeBranch?: string;
  workspaceOverride?: string;
  worktreePath?: string;
  branch?: string;
}

export interface NewThreadDefaultsUpdateInput {
  projectId: string;
  provider?: 'claude' | 'claude-tui' | 'codex' | 'agy' | string;
  model?: string;
  reasoningEffort?: string;
  fastMode?: boolean | null;
  contextWindow?: number;
  autoCompactStandardPercent?: number | null;
  autoCompactExtendedPercent?: number | null;
  runtimeMode?: string;
}

export function UpdateNewThreadDefaults(
  update: NewThreadDefaultsUpdateInput,
): Promise<ThreadDefaults> {
  return UpdateNewThreadDefaultsRaw(
    new NewThreadDefaultsUpdateClass(update),
  ) as unknown as Promise<ThreadDefaults>;
}

export function CreateThread(opts: CreateThreadOptions): Promise<Thread> {
  return CreateThreadRaw(new CreateThreadOptionsClass(opts)) as unknown as Promise<Thread>;
}

/** The thread of a ticket's Ask or Start work (stores/ticketWork.svelte.ts):
 * its row, as CreateThread answers one. */
export function StartTicketThread(
  projectId: string,
  req: { connectionId: string; issueId: string; origin: 'ask' | 'start_work'; branch?: string },
): Promise<Thread> {
  return StartTicketThreadRaw(projectId, new StartTicketThreadRequestClass(req)) as unknown as Promise<Thread>;
}

/** The thread on tickets selected together (stores/ticketWork.svelte.ts,
 * `askAboutTickets`): its row, as CreateThread answers one. */
export function StartTicketsThread(
  projectId: string,
  req: { connectionId: string; issueIds: string[]; text?: string },
): Promise<Thread> {
  return StartTicketsThreadRaw(projectId, new StartTicketsThreadRequestClass(req)) as unknown as Promise<Thread>;
}

/** The thread of a board's Ask your agent (stores/trackerDashboard.svelte.ts):
 * its row, as CreateThread answers one. */
export function StartTrackerDashboardThread(subscriptionId: string, rowWidget: string): Promise<Thread> {
  return StartTrackerDashboardThreadRaw(subscriptionId, rowWidget) as unknown as Promise<Thread>;
}

export function MoveDraftToThread(threadId: string, destinationThreadId: string, snapshot: DraftSnapshot) {
  return MoveDraftToThreadRaw(threadId, destinationThreadId, new DraftSnapshotClass(snapshot));
}

export function BeginDraftProjectTransfer(threadId: string, operationId: string, destinationBackendId: string, snapshot: DraftSnapshot) {
  return BeginDraftProjectTransferRaw(threadId, operationId, destinationBackendId, new DraftSnapshotClass(snapshot));
}

// StartTerminal wrapper. Same plain-object-in / class-wrap pattern as
// CreateThread. projectId empty roots a standalone "home" terminal; cwd
// overrides the resolved root; title defaults to "Terminal" backend-side.
interface StartTerminalOptions {
  projectId?: string;
  cwd?: string;
  title?: string;
}

export function StartTerminal(opts: StartTerminalOptions): Promise<Thread> {
  return StartTerminalRaw(new StartTerminalOptionsClass(opts)) as unknown as Promise<Thread>;
}

export interface ThreadDefaults {
  provider: string;
  model: string;
  reasoningEffort: string;
  fastMode: boolean;
  contextWindow: number;
  runtimeMode: string;
  branch: string;
  workspacePath: string;
  defaultsRevision?: number;
}

export function GetThreadDefaults(opts: CreateThreadOptions): Promise<ThreadDefaults> {
  return GetThreadDefaultsRaw(new CreateThreadOptionsClass(opts)) as unknown as Promise<ThreadDefaults>;
}

interface SendMessageOptions {
  attachmentIds?: string[];
  consumeDraft?: DraftSnapshot;
  /**
   * Idempotency id for this send, minted by
   * `utils/sendOptions.ts#buildSendOptions` and by nothing else. Optional
   * on the wire because it is optional on the backend: an empty one simply
   * does not dedupe. Every call site that a person can trigger twice
   * should carry one.
   */
  sendId?: string;
  runtimeMode?: string;
  sourceProposedPlan?: SourceProposedPlan;
  revisionSourceProposedPlan?: SourceProposedPlan;
  revisionSourceCommentIds?: string[];
  revisionSourceDiffReview?: SourceDiffReview;
  revisionSourceDiffCommentIds?: string[];
}

export function SendMessageWithOptions(
  threadId: string,
  content: string,
  opts: SendMessageOptions,
): Promise<Thread> {
  return SendMessageWithOptionsRaw(
    threadId,
    content,
    new SendMessageOptionsClass(opts),
  ) as unknown as Promise<Thread>;
}

/**
 * Send-queue surface — backend-owned per-thread queue for messages
 * the user submits while a wire round is in flight. The backend dispatch
 * worker delivers each queued message to the provider as soon as possible;
 * `GetQueueState` is the bootstrap snapshot for remote / re-attached
 * clients.
 */
import {
  RegisterQueueItem as RegisterQueueItemRaw,
  GetQueueState as GetQueueStateRaw,
} from '../../../bindings/agent-overflow/app.js';
import type {
  QueuedItem as WireQueuedItem,
  RegisteredQueueItem as WireRegisteredQueueItem,
} from '../../../bindings/agent-overflow/internal/app/models';

/** A backend without `sends-pending.v1` answers without `sendsPending`. */
type RegisteredQueueItem = WireQueuedItem & Partial<Pick<WireRegisteredQueueItem, 'sendsPending'>>;

export function RegisterQueueItem(
  threadId: string,
  message: string,
  opts: SendMessageOptions,
): Promise<RegisteredQueueItem> {
  return RegisterQueueItemRaw(
    threadId,
    message,
    new SendMessageOptionsClass(opts),
  ) as unknown as Promise<RegisteredQueueItem>;
}

export function GetQueueState(threadId: string): Promise<WireQueuedItem[]> {
  return GetQueueStateRaw(threadId) as unknown as Promise<WireQueuedItem[]>;
}

// Usage-accounting models. `GetUsageStats` takes a `UsageQuery` class
// instance (construct with `new UsageQuery({...})` — omitted fields
// default to zero values / '') and returns `UsageBucket[]`.
export { UsageBucket, UsageQuery } from '../../../bindings/agent-overflow/internal/store/models.js';

// Picker-facing worktree model. Unlike the lower-level internal/git shape,
// this includes backend-computed delete availability.
export { WorktreeListItem } from '../../../bindings/agent-overflow/internal/app/models.js';

// Composer command-menu wire shapes. `SlashCommand.name` never carries a
// leading slash on any of the three surfaces that report one, and
// `ClaudeSlashCommands.probed === false` means UNKNOWN — a menu must not
// render it as "this binary has none".
export type { ClaudeSlashCommands } from '../../../bindings/agent-overflow/internal/app/models';
export type { SlashCommand } from '../../../bindings/agent-overflow/internal/provider/models';
export type {
  CwdSkills as CodexCwdSkills,
  Skill as CodexSkill,
} from '../../../bindings/agent-overflow/internal/codexskills/models';
export type { Skill as ClaudeSkill } from '../../../bindings/agent-overflow/internal/claudeconfig/models';

// SyncThreadWindow wrapper. Same plain-object-in / class-wrap pattern as
// CreateThread: the generated signature types the request as a class
// instance and every call site wants to hand a literal. The response's
// `status` names the four answers the store defines
// (SyncThreadWindowStatus, docs/architecture/thread-replica-sync.md §5) and
// stays typed as an open string.
import {
  SyncThreadWindow as SyncThreadWindowRaw,
} from '../../../bindings/agent-overflow/app.js';
import {
  SyncThreadWindowRequest as SyncThreadWindowRequestClass,
} from '../../../bindings/agent-overflow/internal/app/models.js';
import type {
  HeldWindow,
  PagedItems,
} from '../../../bindings/agent-overflow/internal/store/models';

type SyncThreadWindowStatus = 'fresh' | 'stale' | 'rewritten' | 'gone';

interface SyncThreadWindowInput {
  selection?: TimelineSelection;
  /** Saved scroll anchor; empty resolves to the thread's tail. */
  anchorItemId: string;
  itemBudget: number;
  /** -1 when no cached window backs the stamp. */
  haveEpoch: number;
  haveRev: number;
  /**
   * The page shape this pane asks every other history page for —
   * `threadPaneShared.timelinePageShape()`, spread in, never literals.
   *
   * Required here although the generated request class types each field
   * optional (Go's `omitempty`): the positional item-window bindings make
   * the shape impossible to omit, and the one path that passes a request
   * object should be no easier to under-specify. A sync page composed
   * under a different shape than the pane's other pages would ship a
   * different projection and a different run window, and the rows it
   * replaced would not match the ones around them.
   */
  inlinePreviews: boolean;
  runWindowRows: number;
  maxBytes: number;
  /**
   * The rows the caller already holds, or omitted when it holds none
   * (`stores/threadWindowDigest.ts#heldWindowOf`). Optional because most
   * of the value is in the stamp: the window is the second route to a
   * page-less `fresh`, for the case a turn on the open thread made the
   * caller's stamp stale while leaving every row it holds current
   * (docs/architecture/thread-replica-sync.md §3.4).
   */
  haveWindow?: HeldWindow;
  /**
   * The rule the held evidence (`haveWindow`, and the rows the stamp
   * attests) was read under, or null for none. The evidence is sent only
   * when it is this request's rule: the server checks rows and stamps, not
   * grouping, and would answer `fresh` to a window of the other rule.
   */
  heldRule: ActivityRunRule | null;
}

export interface SyncThreadWindowResult {
  scope?: TimelineScopeContext | null;
  status: SyncThreadWindowStatus | string;
  epoch: number;
  rev: number;
  generation: string;
  /** Null for `fresh` and `gone`. */
  page?: PagedItems | null;
}

/** A sync answer with the rule its request asked for, on it and on its page. */
export type RuledSyncThreadWindowResult = RuledRead<Omit<SyncThreadWindowResult, 'page'> & {
  page?: RuledRead<PagedItems> | null;
}>;

export function SyncThreadWindow(
  threadId: string,
  req: SyncThreadWindowInput,
): Promise<RuledSyncThreadWindowResult> {
  requireTimelineSelectionSupport(threadId, req.selection);
  const rule = requestActivityRunRule(threadId);
  const { heldRule, ...request } = req;
  const evidence = heldRule === rule ? {} : { haveEpoch: -1, haveRev: -1, haveWindow: undefined };
  return (SyncThreadWindowRaw(
    threadId,
    new SyncThreadWindowRequestClass({ ...request, ...evidence, ...membersOnSightField(rule) }),
  ) as unknown as Promise<SyncThreadWindowResult>).then(response => ({
    ...response,
    page: response.page ? { ...response.page, activityRunRule: rule } : response.page,
    activityRunRule: rule,
  }));
}

// ListActivityRunMembers wrapper. Same plain-object-in / class-wrap
// pattern as SyncThreadWindow: the generated signature types the request
// as a class instance and every call site wants to hand a literal
// (docs/architecture/timeline-window-pages.md §3).
import {
  ListActivityRunMembers as ListActivityRunMembersRaw,
} from '../../../bindings/agent-overflow/app.js';
import {
  ActivityRunMembersRequest as ActivityRunMembersRequestClass,
} from '../../../bindings/agent-overflow/internal/app/models.js';
import type { PageShape } from '../../../bindings/agent-overflow/internal/app/models';
import type { ActivityRunMembers } from '../../../bindings/agent-overflow/internal/store/models';

/** Which members of a run the caller wants, relative to the span it holds. */
export type ActivityRunMembersDirection = 'before' | 'after' | 'around';

interface ActivityRunMembersInput {
  selection?: TimelineSelection;
  /** The run's first physical member; the call is refused if it moved. */
  runFirstItemId: string;
  /** The span the caller already holds. Both empty when it holds none. */
  loadedFirstItemId?: string;
  loadedLastItemId?: string;
  direction: ActivityRunMembersDirection;
  /** Required for `around`: the member the replacement span centers on. */
  aroundItemId?: string;
  /** 0 returns no rows and refreshes the stub for the span already held. */
  limit?: number;
  /**
   * The pane's page shape — `timelinePageShape()` in threadPaneShared,
   * never a literal. `runWindowRows` has no meaning here (the caller
   * names the count with `limit`); `inlinePreviews` and `maxBytes` apply
   * exactly as they do to a page, so a members response cannot arrive in
   * a different projection than the window it mounts into.
   */
  shape: PageShape;
}

export function ListActivityRunMembers(
  threadId: string,
  req: ActivityRunMembersInput,
): Promise<RuledRead<ActivityRunMembers>> {
  requireTimelineSelectionSupport(threadId, req.selection);
  const rule = requestActivityRunRule(threadId);
  return (ListActivityRunMembersRaw(
    threadId,
    new ActivityRunMembersRequestClass({
      ...req,
      shape: { ...req.shape, ...membersOnSightField(rule) },
    }),
  ) as unknown as Promise<ActivityRunMembers>).then(answer => ({ ...answer, activityRunRule: rule }));
}

/** A page of history, read under the rule its request asked for. */
function ruledPage(threadId: string, read: (field: { membersOnSight?: true }) => Promise<PagedItems>): Promise<RuledRead<PagedItems>> {
  const rule = requestActivityRunRule(threadId);
  return read(membersOnSightField(rule)).then(page => ({ ...page, activityRunRule: rule }));
}

export function ListThreadSliceAround(threadId: string, anchor: string, budget: number, shape: PageShape, selection: TimelineSelection = {}) {
  requireTimelineSelectionSupport(threadId, selection);
  return ruledPage(threadId, field => ListThreadSliceAroundRaw(threadId, anchor, budget, { ...shape, selection, ...field }));
}
export function ListItemsBeforeCursor(threadId: string, cursor: TimelineCursor, budget: number, shape: PageShape, selection: TimelineSelection = {}) {
  requireTimelineSelectionSupport(threadId, selection);
  return ruledPage(threadId, field => ListItemsBeforeCursorRaw(threadId, cursor, budget, { ...shape, selection, ...field }));
}
export function ListItemsAfterCursor(threadId: string, cursor: TimelineCursor, budget: number, shape: PageShape, selection: TimelineSelection = {}) {
  requireTimelineSelectionSupport(threadId, selection);
  return ruledPage(threadId, field => ListItemsAfterCursorRaw(threadId, cursor, budget, { ...shape, selection, ...field }));
}

export function GetThreadUserMessageTicks(threadId: string, selection: TimelineSelection = {}) {
  requireTimelineSelectionSupport(threadId, selection);
  return selection.scopeRootId || selection.tools
    ? GetTimelineUserMessageTicksRaw(threadId, selection)
    : GetThreadUserMessageTicksRaw(threadId);
}

/** Find candidates in the selected transcript of one thread, in document
 * order; with `since`, an earlier answer's state, only what changed after
 * it when the store can answer so. */
export function SearchThreadItems(
  threadId: string,
  query: string,
  limit: number,
  selection: TimelineSelection = {},
  since: ThreadFindSince | null = null,
) {
  requireThreadFindSupport(threadId);
  requireTimelineSelectionSupport(threadId, selection);
  return selection.scopeRootId || selection.tools || selection.digestItemId
    ? SearchTimelineItemsRaw(threadId, query, selection, limit, since)
    : SearchThreadItemsRaw(threadId, query, limit, since);
}

export { ListAsyncQuestions, SubmitAsyncAnswers, SetAsyncQuestionDismissed } from '../../../bindings/agent-overflow/app.js';
export { AsyncQuestion, AsyncQuestionAnswer } from '../../../bindings/agent-overflow/internal/store/models';

// Calls a computer on an older release may not answer as this build does
// (stores/olderComputer.ts). Archive and delete answer null on a release
// whose method returned nothing, and the generated decoders throw on null,
// so those two are called by id here. An action the older release has goes
// through its own method; a read of a feature it lacks answers empty, so
// its surface shows nothing and reports nothing.
import { Call } from '@wailsio/runtime';
import {
  AgentRosterSeeds as AgentRosterSeedsRaw,
  CheckAgentProfiles as CheckAgentProfilesRaw,
  GetStandingAgent as GetStandingAgentRaw,
  TrackerBoardChoices as TrackerBoardChoicesRaw,
  ListThreadRecurringJobs as ListThreadRecurringJobsRaw,
  DeleteThreads as DeleteThreadsRaw,
  GetDeleteDependents as GetDeleteDependentsRaw,
  GetNativeMemoryStatus as GetNativeMemoryStatusRaw,
  GetThreadAgentRows as GetThreadAgentRowsRaw,
  GetThreadRequestStates as GetThreadRequestStatesRaw,
  GetThreadWorkerSummary as GetThreadWorkerSummaryRaw,
  ListStandingAgentWakes as ListStandingAgentWakesRaw,
  ListThreadAgentRows as ListThreadAgentRowsRaw,
  ListThreadPastAgentRows as ListThreadPastAgentRowsRaw,
  ListThreadWakes as ListThreadWakesRaw,
  ListThreadWorkerSummaries as ListThreadWorkerSummariesRaw,
  MarkThreadRead as MarkThreadReadRaw,
  MarkThreadReadShown as MarkThreadReadShownRaw,
  MarkThreadsRead as MarkThreadsReadRaw,
  ResolveForgeFacts as ResolveForgeFactsRaw,
  GetClientPreferences as GetClientPreferencesRaw,
  SetClientPreferences as SetClientPreferencesRaw,
  SyncDeviceSettings as SyncDeviceSettingsRaw,
  WorkflowPauseItemAndEndSessions as WorkflowPauseItemAndEndSessionsRaw,
} from '../../../bindings/agent-overflow/app.js';
import {
  ForgeFacts as ForgeFactsClass,
  type PRReference as GitPRReference,
  type PRRevision as GitPRRevision,
} from '../../../bindings/agent-overflow/internal/git/models.js';
import {
  ArchiveThreadResult,
  DeleteDependents,
  DeleteThreadResult,
  PastAgentRows as PastAgentRowsClass,
  ThreadAgentRows as ThreadAgentRowsClass,
  ThreadWakes as ThreadWakesClass,
  ThreadWorkerSummary as ThreadWorkerSummaryClass,
  ThreadWorkerSummaryPage as ThreadWorkerSummaryPageClass,
  type AgentProfileCheck,
  type AgentRosterSeeds as AgentRosterSeedsAnswer,
  type NativeMemoryStatus,
  type ServiceUpdateStatus as ServiceUpdateStatusRow,
  type StandingAgentWakes as StandingAgentWakesRow,
  type ThreadAgentRowRead as ThreadAgentRowReadRow,
  type ThreadRecurringJob as ThreadRecurringJobRow,
  type ThreadRequestState as ThreadRequestStateRow,
} from '../../../bindings/agent-overflow/internal/app/models.js';
import type {
  AgentProfile,
  Settings as SettingsSnapshot,
  SyncDeviceResult,
} from '../../../bindings/agent-overflow/internal/settings/models.js';
import type { PastAgentRowsCursor, StandingAgent as StandingAgentRow, Thread as StoreThread } from '../../../bindings/agent-overflow/internal/store/models.js';
import { methodId } from '../transport/methodId';
import { orOlder, ThreadsPartlyDeleted, withNote } from './olderComputer';
import {
  TrackerConnections as TrackerConnectionsRaw,
  ProjectTrackerBoards as ProjectTrackerBoardsRaw,
  TrackerDashboards as TrackerDashboardsRaw,
  SearchTicketWork as SearchTicketWorkRaw,
  RecordActivity as RecordActivityRaw,
  CheckServiceUpdate as CheckServiceUpdateRaw,
  ListSSHConfigHosts as ListSSHConfigHostsRaw,
} from '../../../bindings/agent-overflow/app.js';
import type { TrackerConnection as TrackerConnectionRow, TicketWork as TicketWorkAnswer, TrackerDashboardsView } from '../../../bindings/agent-overflow/internal/app/models.js';
import type { BoardChoice as TrackerBoardChoiceRow } from '../../../bindings/agent-overflow/internal/trackerapp/models.js';

export { ArchiveThreadResult, DeleteDependents, DeleteThreadResult };

const ARCHIVE_THREAD = methodId('ArchiveThread');
const DELETE_THREAD = methodId('DeleteThread');

/** ArchiveThread; a release that answers a success with null left nothing behind. */
export async function ArchiveThread(id: string): Promise<ArchiveThreadResult> {
  const answer = await Call.ByID(ARCHIVE_THREAD, id);
  return answer == null ? new ArchiveThreadResult() : ArchiveThreadResult.createFrom(answer);
}

/** DeleteThread; a release that answers a success with null left nothing behind. */
export async function DeleteThread(id: string): Promise<DeleteThreadResult> {
  const answer = await Call.ByID(DELETE_THREAD, id);
  return answer == null ? new DeleteThreadResult() : DeleteThreadResult.createFrom(answer);
}

// The settings snapshots come back as the computer sent them. The generated
// Settings class gives every key it declares a zero value, which would hide
// that the computer's release has no such key (settings.svelte.ts,
// computerHasSetting).
const GET_SETTINGS = methodId('GetSettings');
const UPDATE_SETTINGS = methodId('UpdateSettings');
const SET_PROVIDER_CUSTOM_ENV_VAR = methodId('SetProviderCustomEnvVar');
const DELETE_PROVIDER_CUSTOM_ENV_VAR = methodId('DeleteProviderCustomEnvVar');

export async function GetSettings(): Promise<SettingsSnapshot> {
  return await Call.ByID(GET_SETTINGS) as SettingsSnapshot;
}

export async function UpdateSettings(patch: { [_ in string]?: unknown }): Promise<SettingsSnapshot> {
  return await Call.ByID(UPDATE_SETTINGS, patch) as SettingsSnapshot;
}

export function SyncDeviceSettings(values: { [_ in string]?: unknown }): Promise<SyncDeviceResult> {
  return orOlder(
    () => SyncDeviceSettingsRaw(values),
    async (same) => {
      await same(() => UpdateSettings(values));
      return { skipped: [] };
    },
  );
}

export function GetClientPreferences(): Promise<string> {
  return orOlder(
    () => GetClientPreferencesRaw(),
    async () => '',
  );
}

export function SetClientPreferences(raw: string): Promise<void> {
  return orOlder(
    () => SetClientPreferencesRaw(raw),
    async () => {},
  );
}

/** Dedicated mutator rather than an UpdateSettings key: GetSettings redacts sensitive values (app_provider_env.go). */
export async function SetProviderCustomEnvVar(providerName: string, name: string, value: string, sensitive: boolean): Promise<SettingsSnapshot> {
  return await Call.ByID(SET_PROVIDER_CUSTOM_ENV_VAR, providerName, name, value, sensitive) as SettingsSnapshot;
}

export async function DeleteProviderCustomEnvVar(providerName: string, name: string): Promise<SettingsSnapshot> {
  return await Call.ByID(DELETE_PROVIDER_CUSTOM_ENV_VAR, providerName, name) as SettingsSnapshot;
}

/**
 * DeleteThreads. A computer without it deletes them one at a time with
 * DeleteThread, as that release deletes several: one thread's failure is
 * its own, and of several, the ones that went stay deleted and the rest
 * fail as ThreadsPartlyDeleted.
 */
export function DeleteThreads(threadIds: string[]): Promise<DeleteThreadResult> {
  return orOlder(() => DeleteThreadsRaw(threadIds), async (same) => {
    if (threadIds.length === 1) return same(() => DeleteThread(threadIds[0]));
    const deleted: string[] = [];
    const failures: { threadId: string; error: unknown }[] = [];
    const workersNotDeleted: NonNullable<DeleteThreadResult['workersNotDeleted']> = [];
    for (const threadId of threadIds) {
      try {
        const result = await same(() => DeleteThread(threadId));
        workersNotDeleted.push(...(result.workersNotDeleted ?? []));
        deleted.push(threadId);
      } catch (error) {
        failures.push({ threadId, error });
      }
    }
    if (failures.length > 0) throw new ThreadsPartlyDeleted(deleted, failures);
    return new DeleteThreadResult({ workersNotDeleted });
  });
}

/** What deleting the threads takes with them; nothing on a computer without the read. */
export function GetDeleteDependents(threadIds: string[]): Promise<DeleteDependents> {
  return orOlder(() => GetDeleteDependentsRaw(threadIds), () => new DeleteDependents());
}

/**
 * MarkThreadReadShown: the read a pane makes, whose stamp never passes the
 * newest time the pane held. A computer without it marks the thread read with
 * MarkThreadRead, which stamps through its newest news when the write
 * runs, as that release always has.
 */
export function MarkThreadReadShown(threadID: string, shownAt: number): Promise<void> {
  return orOlder(() => MarkThreadReadShownRaw(threadID, shownAt), (same) => same(() => MarkThreadReadRaw(threadID)));
}

/**
 * MarkThreadsRead. A computer without it marks each thread with
 * MarkThreadRead, which answers no rows; its thread:updated frames carry
 * them. Fails with the first failure after trying every thread.
 */
export function MarkThreadsRead(ids: string[]): Promise<StoreThread[]> {
  return orOlder(() => MarkThreadsReadRaw(ids), async (same) => {
    let failure: { error: unknown } | null = null;
    for (const id of ids) {
      try {
        await same(() => MarkThreadReadRaw(id));
      } catch (error) {
        failure ??= { error };
      }
    }
    if (failure !== null) throw failure.error;
    return [];
  });
}

/** Pause and End Sessions; a computer without it refuses, and its Pause still pauses. */
export function WorkflowPauseItemAndEndSessions(itemId: string): Promise<void> {
  return orOlder(() => WorkflowPauseItemAndEndSessionsRaw(itemId), (_same, refusal) => {
    throw withNote(refusal, 'Pause still pauses the run.');
  });
}

/** Null on a computer without assistants: it has no standing agent. */
export function GetStandingAgent(threadID: string): Promise<StandingAgentRow | null> {
  return orOlder(() => GetStandingAgentRaw(threadID), () => null);
}

/** Empty on a computer without the Issues pane's board list. */
export function TrackerBoardChoices(): Promise<TrackerBoardChoiceRow[]> {
  return orOlder(() => TrackerBoardChoicesRaw(), () => []);
}

/** Empty on a computer without recurring jobs. */
export function ListThreadRecurringJobs(threadID: string): Promise<ThreadRecurringJobRow[]> {
  return orOlder(() => ListThreadRecurringJobsRaw(threadID), () => []);
}

/**
 * Null on a computer that predates model families: it cannot say which
 * roster it starts with, and reads a family as an exact model ID.
 */
export function AgentRosterSeeds(): Promise<AgentRosterSeedsAnswer | null> {
  return orOlder(() => AgentRosterSeedsRaw(), () => null);
}

/** Null when the computer cannot check profiles: it predates model families too. */
export function CheckAgentProfiles(profiles: AgentProfile[]): Promise<AgentProfileCheck[] | null> {
  return orOlder(() => CheckAgentProfilesRaw(profiles), () => null);
}

/** Null when the computer cannot say whether the providers' own memory is on. */
export function GetNativeMemoryStatus(): Promise<NativeMemoryStatus | null> {
  return orOlder(() => GetNativeMemoryStatusRaw(), () => null);
}

/**
 * Null on a computer that predates the manual check. It still checks on
 * its own, at boot and hourly, and its status carries that answer.
 */
export function CheckServiceUpdate(): Promise<ServiceUpdateStatusRow | null> {
  return orOlder(() => CheckServiceUpdateRaw(), () => null);
}

/** Empty on a computer that does not suggest its SSH config's aliases. */
export function ListSSHConfigHosts(): Promise<string[]> {
  return orOlder(() => ListSSHConfigHostsRaw(), () => []);
}

export function ListThreadWakes(threadId: string): Promise<ThreadWakesClass> {
  return orOlder(() => ListThreadWakesRaw(threadId), () => new ThreadWakesClass());
}

export function ListStandingAgentWakes(): Promise<StandingAgentWakesRow[]> {
  return orOlder(() => ListStandingAgentWakesRaw(), () => []);
}

export function ListThreadWorkerSummaries(after: string): Promise<ThreadWorkerSummaryPageClass> {
  return orOlder(() => ListThreadWorkerSummariesRaw(after), () => new ThreadWorkerSummaryPageClass());
}

export function GetThreadWorkerSummary(threadId: string): Promise<ThreadWorkerSummaryClass> {
  return orOlder(() => GetThreadWorkerSummaryRaw(threadId), () => new ThreadWorkerSummaryClass({ threadId }));
}

export function ListThreadAgentRows(threadId: string): Promise<ThreadAgentRowsClass> {
  return orOlder(() => ListThreadAgentRowsRaw(threadId), () => new ThreadAgentRowsClass());
}

export function GetThreadAgentRows(threadId: string, tokens: string[]): Promise<ThreadAgentRowReadRow[]> {
  return orOlder(() => GetThreadAgentRowsRaw(threadId, tokens), () => []);
}

export function ListThreadPastAgentRows(threadId: string, after: PastAgentRowsCursor, limit: number): Promise<PastAgentRowsClass> {
  return orOlder(() => ListThreadPastAgentRowsRaw(threadId, after, limit), () => new PastAgentRowsClass());
}

export function GetThreadRequestStates(threadId: string, tokens: string[]): Promise<ThreadRequestStateRow[]> {
  return orOlder(() => GetThreadRequestStatesRaw(threadId, tokens), () => []);
}

/**
 * ResolveForgeFacts; null from a computer without it, which the facts
 * store remembers so it stops asking that computer. `fresh` reads the
 * answers that can change from the forge rather than the computer's cache.
 */
export function ResolveForgeFacts(
  ws: Parameters<typeof ResolveForgeFactsRaw>[0],
  pr: GitPRReference,
  rev: GitPRRevision,
  keys: string[],
  fresh: boolean,
): Promise<ForgeFactsClass | null> {
  return orOlder(() => ResolveForgeFactsRaw(ws, pr, rev, keys, fresh), () => null);
}

// Issue tracker connections and a project's boards (Settings > Issues).
// A call that names a connection reaches the computer whose answer named
// it: every caller pins it (stores/trackerConnections.svelte.ts,
// stores/trackerProjectBoards.svelte.ts). A computer whose release has no
// tracker reads none.

export {
  AddTrackerConnection,
  RenameTrackerConnection,
  SetTrackerConnectionEnabled,
  SetTrackerConnectionTokenExpiry,
  RemoveTrackerConnection,
  VerifyTrackerConnection,
  EditTrackerKeyFile,
  OpenTrackerTokenPage,
  TrackerProjects,
  TrackerBoards,
  SetProjectTrackerBoards,
} from '../../../bindings/agent-overflow/app.js';
export type { TrackerConnection, NewTrackerConnection } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { TicketWork, TicketPullRequest, TicketBranch, TicketForgeProblem } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { BoardChoice as TrackerBoardChoice, BoardRef as TrackerBoardRef, ProjectBoard as TrackerProjectBoard, ProjectView as TrackerProjectView, BoardInfoView as TrackerBoardInfo } from '../../../bindings/agent-overflow/internal/trackerapp/models.js';

/** This computer's tracker connections; null on a computer whose release has no trackers. */
export function TrackerConnections(): Promise<TrackerConnectionRow[] | null> {
  return orOlder(() => TrackerConnectionsRaw(), () => null);
}

/** What a subscribed board's Dashboards screen lays out; null on a
 * computer whose release has no dashboards. */
export function TrackerDashboards(subscriptionId: string): Promise<TrackerDashboardsView | null> {
  return orOlder(() => TrackerDashboardsRaw(subscriptionId), () => null);
}

/** A ticket's Work with the forge searched by its key
 * (stores/ticketWork.svelte.ts); null on a computer without the search,
 * whose Work read answers alone. */
export function SearchTicketWork(connectionId: string, issueId: string): Promise<TicketWorkAnswer | null> {
  return orOlder(() => SearchTicketWorkRaw(connectionId, issueId), () => null);
}

/** Input on this screen now, on the thread its focused pane shows, to
 * every attached computer (stores/activityRecorder.ts); a computer
 * without the recorder takes nothing. */
export function RecordActivity(focused: string, phone: boolean, sinceInputMs: number): Promise<void> {
  return orOlder(() => RecordActivityRaw(focused, phone, sinceInputMs), () => undefined);
}

/** The boards a project lists; none on a computer without trackers. */
export function ProjectTrackerBoards(projectId: string): Promise<TrackerBoardChoiceRow[]> {
  return orOlder(() => ProjectTrackerBoardsRaw(projectId), () => []);
}

// Computer setup (stores/computerSetup.svelte.ts). A computer on a release
// without the setup methods refuses each step with its own message; nothing
// falls back to a broader read or an unchecked write.
import {
  ApplyPortableSettings as ApplyPortableSettingsRaw,
  ExportPortableSettings as ExportPortableSettingsRaw,
} from '../../../bindings/agent-overflow/app.js';
import type { PortableSettings } from '../../../bindings/agent-overflow/internal/settings/models.js';
import { isPortableSetting } from './portableSettings';
import type { PortableSettingsApplied } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { PortableSettings, PortableSettingsApplied };

/** The source's copyable preferences; an older source refuses, since only this method limits the copy to the reviewed list. */
export function ExportPortableSettings(): Promise<PortableSettings> {
  return orOlder(() => ExportPortableSettingsRaw(), (_same, refusal) => {
    throw withNote(refusal, 'Update it to copy its preferences to another computer.');
  });
}

/**
 * Copied preferences. A destination without the method has no allowlist of
 * its own, so this window enforces its own before anything is sent: a key
 * outside it refuses the whole copy, and the rest go through that
 * computer's ordinary settings write, which validates the patch. The caller
 * has already left out every key that computer's settings do not name
 * (computerHasSetting), so none is reset to a default.
 */
export function ApplyPortableSettings(values: Record<string, unknown>): Promise<PortableSettingsApplied> {
  return orOlder(() => ApplyPortableSettingsRaw(values), async (same, refusal) => {
    const refused = Object.keys(values).filter((key) => !isPortableSetting(key)).sort();
    if (refused.length) throw withNote(refusal, `These preferences cannot be copied: ${refused.join(', ')}.`);
    await same(() => UpdateSettings(values));
    return { applied: Object.keys(values).sort(), skipped: [] };
  });
}

import {
  CloneProjects as CloneProjectsRaw,
  RefreshInstalledTools as RefreshInstalledToolsRaw,
} from '../../../bindings/agent-overflow/app.js';
import type { CloneRequest, CloneResult } from '../../../bindings/agent-overflow/internal/projectapp/models.js';
import type { InstalledToolsRefresh } from '../../../bindings/agent-overflow/internal/app/models.js';
export type { CloneRequest, CloneResult, InstalledToolsRefresh };

/** Clones verified repositories on the computer; an older one refuses rather than creating folders unchecked. */
export function CloneProjects(request: CloneRequest): Promise<CloneResult[]> {
  return orOlder(() => CloneProjectsRaw(request), (_same, refusal) => {
    throw withNote(refusal, 'Update it to clone projects there from another computer.');
  });
}

/** Re-reads the computer's installed tools; an older one refuses, and restarting it reads them again. */
export function RefreshInstalledTools(): Promise<InstalledToolsRefresh> {
  return orOlder(() => RefreshInstalledToolsRaw(), (_same, refusal) => {
    throw withNote(refusal, 'Restart Agent Overflow there to pick up newly installed tools.');
  });
}
