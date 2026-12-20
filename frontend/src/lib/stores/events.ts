// Composition root for backend event wiring. `setupEventListeners()` is the
// single place that subscribes to every Wails channel and fans events out
// into the domain modules that actually own the reaction:
//
//   - eventsThreadRows.ts       - cached Thread row projections (shared leaf)
//   - eventsItemStream.ts       - provider:item_event batching/upsert dispatch
//   - eventsProvider.ts         - approvals, usage, turn/session lifecycle
//   - eventsTerminal.ts         - backgrounded-terminal output/exit
//   - eventsQueue.ts            - send-queue mirror (state/flushed/restored, sends pending)
//   - eventsMessageRevert.ts    - user-message revert (edit-and-resend)
//   - eventsDraftRows.ts        - composer-draft convergence across clients
//   - eventsProjectRows.ts      - project row projections (sidebar list)
//   - eventsTransportGap.ts     - missed-seq resync
//   - eventsNotification.ts     - OS activation routing + cold-start queue
//   - eventsHighlight.ts        - highlight:live / highlight:diff_seed span ingest
//   - eventsWorktreeSetup.ts    - worktree:setup run stream + snapshot resync
//   - eventsWorktreeRemoved.ts  - worktree:removed, drafts leave a removed worktree
//   - eventsSessionImport.ts    - session-import:progress run frames
//   - eventsReviewComments.ts   - inline plan / diff-review comment sets
//   - eventsBackgroundTray.ts   - background tray deltas for the thread's tray controller
//
// Channel payload types are inferred directly from `wailsEventOn` via
// `frontend/src/lib/generated/eventContracts.ts`.
import { projectTurnStopping } from './threadStatuses.svelte';
import { browserEventForWindow } from './browserOwner';
import { refreshAsyncQuestions } from './asyncQuestions.svelte';
import { invalidateClaudeProbeCommands, applyProviderCommands } from './providerCommands.svelte';
import { applyDictationSourcesChanged } from './dictation.svelte';
import { applyReadAloudSourceChanged } from './readAloudSource.svelte';
import { refreshProviderMemory } from './providerMemory.svelte';
import { providerLabel } from '../providers/catalog';
import { installComputerHydration } from './computerHydration';
import { initProtocolMismatchAutoReload } from './protocolMismatch.svelte';
import { applyProviderUpdatesEvent } from './providerUpdates.svelte';
import { setSystemStats } from './systemStats.svelte';
import { applyThreadGroupUpdated } from './threadGroups.svelte';
import { transportGapChannel } from '../transport/wsClient';
import { attachedBackends, backendKeyForOrigin } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { onBackendHelloChange } from './transportStatus.svelte';
import {
  forgetBackendTerminals,
  forgetTerminal,
  noteProject,
  noteTerminal,
  noteThread,
  noteThreadGroup,
} from '../transport/entityIndex';
import { wailsEventOn } from './wailsEvents';
import {
  applyItemStreamEvent,
  flushItemEventQueue,
  resetItemEventQueue,
} from './eventsItemStream';
import { applyBackendAttach, applyBackendSetChange } from './systems.svelte';
import { applyNewThreadDefaults } from './newThreadDefaults';
import {
  applyProviderAccountsChanged,
  applyProviderLogin,
  applyProviderAccountSignIn,
  applyProviderAccountAutoSwitch,
  hydrateProviderLogins,
} from './providerAccounts.svelte';
import { applyTrackerConnectionsChanged } from './trackerConnections.svelte';
import { resyncKeybindings } from './keybindings.svelte';
import { resyncEditorPreference } from './editors.svelte';
import { applyReviewCommentsChanged } from './eventsReviewComments';
import {
  applyThreadErrorNotice,
  applyThreadUpdated,
  applyModeChanged,
  applyRuntimeModeChanged,
} from './eventsThreadRows';
import { publishThreadPlacementFrame } from './threadPlacementFrames';
import { applyProjectUpdated } from './eventsProjectRows';
import { applyDraftUpdated } from './eventsDraftRows';
import {
  applyApprovalEvent,
  applyUserInputEvent,
  applyUsageEvent,
  applyProviderStatus,
  applyProviderAccount,
  hydrateProviderAccounts,
  applyProviderSessionAccount,
  applyThreadUnsavedRows,
  applyTurnStarted,
  applyTurnCompleted,
  applySessionDied,
  applyTodoUpdate,
  applyModelFallback,
} from './eventsProvider';
import {
  applyTerminalOutput,
  applyTerminalExit,
  applyTerminalOpened,
  applyTerminalEndFailed,
  reconcileTerminalSurfaces,
} from './eventsTerminal';
import { evictWarmTerminals } from './terminalStore.svelte';
import { onBackendRecovery } from './transportRecovery';
import {
  applyQueueStateChanged,
  applyQueueFlushed,
  applyQueueRestored,
  applyCommandLifecycle,
  applySendsPendingEvent,
} from './eventsQueue';
import { applyFastModeState } from './fastModeState.svelte';
import { applyCompactingState } from './compactingState.svelte';
import { applySubagentProgress, clearSubagentProgressForThread } from './subagentProgress.svelte';
import { applyBackgroundTrayEvent } from './eventsBackgroundTray';
import { applyThreadWakesChanged } from './eventsThreadWakes';
import { applyThreadAgentRowsChanged } from './eventsThreadAgentRows';
import { applyBackgroundTaskOutputEvent } from './eventsBackgroundTaskOutput';
import { resyncSettings } from './settings.svelte';
import { bumpUsageRefresh } from './usageRefresh.svelte';
import { applyUserMessageReverted } from './eventsMessageRevert';
import { applyTransportGap } from './eventsTransportGap';
import { applyWorktreeSetup } from './eventsWorktreeSetup';
import { applyShellCommandEvent } from './shellCommands.svelte';
import { applyWorktreeRemoved, revalidateDraftWorktrees } from './eventsWorktreeRemoved';
import { applyThreadTitleGeneration } from './threadTitleGeneration.svelte';
import { applyPRReviewCILog, applyPRReviewCIUpdated, applyPRReviewUpdated } from './eventsPRReview';
import { applyPipelineUpdated, applyPullsUpdated } from './eventsPulls';
import {
  applyTrackerBoardUpdated,
  applyTrackerIssueUpdated,
  applyTrackerSetupUpdated,
  applyTrackerTimeEntriesUpdated,
} from './eventsTracker';
import { setupSessionImportEvents } from './eventsSessionImport';
import { applyHighlightDiffSeed, setupHighlightLiveEvents } from './eventsHighlight';
import { hydrateRateLimitsSnapshots } from './eventsRateLimits';
import { applyNotificationActivated } from './eventsNotification';
import { parseNotificationTarget } from './notificationActivationQueue';
import { applyNotificationSoundEvent, installNotificationSoundUnlock } from './notificationSound';
import { startBrowserNotificationPresenter } from './browserNotificationPresenter.svelte';
import { resyncWorkflowRunMaps } from './workflowRunMap.svelte';
import {
  applyWorkflowDefinitionsChangedEvent,
  applyWorkflowEngineStateEvent,
  applyWorkflowErrorEvent,
  applyWorkflowItemStateEvent,
  applyWorkflowPhaseStateEvent,
  applyWorkflowSoftStopEvent,
} from './eventsWorkflow';
import { addToast } from './toast.svelte';
import { applyBrowserCompanionState } from './browserCompanion.svelte';
import { announceBrowserDownload, isBrowserDownloadAnnouncement } from './browserDownloads.svelte';

/**
 * Set up the app's Wails event listeners.
 * Returns a cleanup function that removes all listeners.
 */
export function setupEventListeners(): () => void {
  resetItemEventQueue();
  const cleanups: Array<() => void> = [];
  const track = (cleanup: () => void): void => {
    cleanups.push(cleanup);
  };

  track(installComputerHydration());
  track(initProtocolMismatchAutoReload());

  track(
    wailsEventOn('browser:companion-state', (raw) => {
      const event = browserEventForWindow(raw);
      if (!event) return;
      if (isBrowserDownloadAnnouncement(event)) announceBrowserDownload(event);
      else applyBrowserCompanionState(event);
    }),
  );

  // provider:item_event is the canonical ordered timeline mutation stream.
  // Upserts and deltas share one channel so streaming text cannot race
  // lifecycle snapshots across separate event names. Unsubscribe and flush
  // queued deltas together on teardown so no buffered batch is dropped or
  // races a subsequent teardown step.
  const cancelItemEvent = wailsEventOn('provider:item_event', (evt, _origin, sequence) =>
    applyItemStreamEvent(evt, sequence));
  track(() => {
    cancelItemEvent();
    flushItemEventQueue();
  });

  track(wailsEventOn('provider:approval', applyApprovalEvent));
  track(
    wailsEventOn('notification:activated', (value) => {
      const target = parseNotificationTarget(value);
      if (target) applyNotificationActivated(target);
      else console.warn('notification:activated: invalid target', value);
    }),
  );
  // The cue that rides an OS notification the host already decided to raise.
  // The unlock arms playback on the first interaction with the page; every
  // engine refuses audio started before one. See stores/notificationSound.ts.
  track(installNotificationSoundUnlock());
  track(wailsEventOn('notification:sound', applyNotificationSoundEvent));
  // The remote screen's own presenter (runs on non-loopback browsers off
  // `notification:send`).
  track(startBrowserNotificationPresenter());
  track(
    wailsEventOn('provider:async_questions_changed', (evt, origin) => {
      if (evt?.threadId) refreshAsyncQuestions(evt.threadId, backendKeyForOrigin(origin.backendId));
    }),
  );
  track(wailsEventOn('provider:user_input', applyUserInputEvent));

  track(
    wailsEventOn('provider:usage', (evt, origin) =>
      applyUsageEvent(evt, backendKeyForOrigin(origin.backendId))),
  );
  // Startup probes can finish before a first websocket connection has any
  // provider:usage sequence to replay. Install the live listener first, then
  // hydrate the backend's retained last-known account snapshots.
  if (attachedBackends().some((entry) => entry.home)) {
    void hydrateRateLimitsSnapshots().catch((error) => {
      console.warn('events: hydrate rate-limit snapshots failed', error);
    });
  }
  track(wailsEventOn('provider:updates', applyProviderUpdatesEvent));
  track(wailsEventOn('provider:model_fallback', applyModelFallback));
  track(
    wailsEventOn('provider:status', (evt, origin) =>
      applyProviderStatus(evt, backendKeyForOrigin(origin.backendId))),
  );

  // provider:account: install the live listener before pulling the current
  // selection so startup-probe cache hits never race live transitions.
  track(
    wailsEventOn('provider:account', (evt, origin) =>
      applyProviderAccount(evt, backendKeyForOrigin(origin.backendId))),
  );
  void hydrateProviderAccounts().catch((error) => {
    console.warn('events: hydrate provider accounts failed', error);
  });
  track(wailsEventOn('provider:session_account', applyProviderSessionAccount));
  // provider:login is ephemeral; install the live listener before hydrating.
  track(
    wailsEventOn('provider:login', (evt, origin) =>
      applyProviderLogin(evt, backendKeyForOrigin(origin.backendId))),
  );
  if (attachedBackends().some((entry) => entry.home)) {
    void hydrateProviderLogins().catch((error) => {
      console.warn('events: hydrate provider sign-in state failed', error);
    });
  }
  track(
    wailsEventOn('provider:account_signin', (evt, origin) =>
      applyProviderAccountSignIn(evt, backendKeyForOrigin(origin.backendId))),
  );
  track(
    wailsEventOn('provider:account_auto_switch', (evt, origin) =>
      applyProviderAccountAutoSwitch(evt, backendKeyForOrigin(origin.backendId))),
  );
  track(
    wailsEventOn('provider:account_usage_error', (evt) => {
      if (!evt?.provider || !evt.accountId) return;
      const label = providerLabel(evt.provider);
      addToast('warning', evt.message || `${label} connected, but usage could not be refreshed.`);
    }),
  );

  track(
    wailsEventOn('system:stats', (evt, origin) => {
      if (
        !evt
        || typeof evt.isWsl !== 'boolean'
        || typeof evt.cpuPercent !== 'number'
        || typeof evt.memUsedBytes !== 'number'
        || typeof evt.memTotalBytes !== 'number'
      ) {
        return;
      }
      setSystemStats(evt, backendKeyForOrigin(origin.backendId));
    }),
  );

  track(
    wailsEventOn('provider:turn_started', (evt, _origin, sequence) =>
      applyTurnStarted(evt, sequence)),
  );
  track(
    wailsEventOn('provider:turn_stopping', (evt) => projectTurnStopping(evt?.threadId, evt?.turnId)),
  );
  track(
    wailsEventOn('provider:turn_completed', (evt, _origin, sequence) =>
      applyTurnCompleted(evt, sequence)),
  );
  track(
    wailsEventOn('usage:thread_cost', (payload) => {
      const threadId = payload?.threadId;
      if (threadId) bumpUsageRefresh(threadId);
    }),
  );
  track(
    wailsEventOn('settings:updated', (payload, origin) => {
      const backend = backendKeyForOrigin(origin.backendId);
      void resyncSettings(backend);
      if (payload?.keys?.includes('editor')) void resyncEditorPreference(backend);
      if (payload?.keys?.some((key) => key === 'dictationSubscriptionEnabled' || key === 'dictationAPIEnabled')) {
        applyDictationSourcesChanged(backend);
      }
      if (payload?.keys?.includes('readAloudAPIEnabled')) applyReadAloudSourceChanged(backend);
      refreshProviderMemory(backend);
    }),
  );
  track(
    wailsEventOn('keybindings:updated', () => {
      void resyncKeybindings();
    }),
  );
  track(
    wailsEventOn('chatbar:new-thread-defaults', (evt, origin) => {
      applyNewThreadDefaults(evt, backendKeyForOrigin(origin.backendId));
    }),
  );
  track(
    wailsEventOn('provider:accounts_changed', (_evt, origin) => {
      const backend = backendKeyForOrigin(origin.backendId);
      invalidateClaudeProbeCommands(backend);
      applyProviderAccountsChanged(backend);
      applyDictationSourcesChanged(backend);
    }),
  );
  track(
    wailsEventOn('provider:account_listing', (_evt, origin) => {
      applyProviderAccountsChanged(backendKeyForOrigin(origin.backendId));
    }),
  );
  track(
    wailsEventOn('tracker:connections_updated', (_evt, origin) => {
      applyTrackerConnectionsChanged(backendKeyForOrigin(origin.backendId));
    }),
  );
  track(wailsEventOn('review:comments-changed', applyReviewCommentsChanged));
  track(wailsEventOn('provider:session_died', applySessionDied));
  track(wailsEventOn('provider:todo_update', applyTodoUpdate));
  track(wailsEventOn('terminal:output', applyTerminalOutput));
  track(
    wailsEventOn('terminal:exit', (evt, origin) => {
      if (evt?.terminalID) forgetTerminal(evt.terminalID, backendKeyForOrigin(origin.backendId));
      applyTerminalExit(evt);
    }),
  );
  track(
    wailsEventOn('terminal:opened', (evt, origin) => {
      if (evt?.terminalID) noteTerminal(evt.terminalID, backendKeyForOrigin(origin.backendId));
      applyTerminalOpened(evt);
    }),
  );
  track(wailsEventOn('terminal:end_failed', applyTerminalEndFailed));

  // A computer's shutdown reports no exits, so a new launch is what ends the
  // terminals it was running.
  const terminalLaunches = new Map<BackendKey, string>();
  track(
    onBackendHelloChange((backend, hello) => {
      if (hello === null) {
        terminalLaunches.delete(backend);
        evictWarmTerminals((warm) => warm.backend === backend);
        return;
      }
      const launch = hello.launchId;
      if (!launch) return;
      const previous = terminalLaunches.get(backend);
      terminalLaunches.set(backend, launch);
      if (previous !== undefined && previous !== launch) {
        forgetBackendTerminals(backend);
        evictWarmTerminals((warm) => warm.backend === backend);
      }
    }),
  );
  track(
    onBackendRecovery((backend, phase) => {
      if (phase === 'complete') reconcileTerminalSurfaces(backend);
    }),
  );

  track(wailsEventOn('provider:queue_state_changed', applyQueueStateChanged));
  track(
    wailsEventOn('provider:queue_flushed', (evt, origin, sequence) =>
      applyQueueFlushed(evt, backendKeyForOrigin(origin.backendId), sequence)),
  );
  track(wailsEventOn('provider:queue_restored', applyQueueRestored));
  track(
    wailsEventOn('provider:sends_pending', (evt, origin, sequence) =>
      applySendsPendingEvent(evt, backendKeyForOrigin(origin.backendId), sequence)),
  );
  track(wailsEventOn('provider:command_lifecycle', applyCommandLifecycle));
  track(wailsEventOn('provider:fast_mode', applyFastModeState));
  track(wailsEventOn('provider:compacting', applyCompactingState));
  track(
    wailsEventOn('provider:background_tasks_changed', (evt) => {
      if (evt?.resetCodexAgents) clearSubagentProgressForThread(evt.threadId);
    }),
  );
  track(wailsEventOn('provider:subagent_progress', applySubagentProgress));
  track(wailsEventOn('provider:background_tray', applyBackgroundTrayEvent));
  track(
    wailsEventOn('thread:wakes_changed', (evt, origin) =>
      applyThreadWakesChanged(evt, backendKeyForOrigin(origin.backendId))),
  );
  track(
    wailsEventOn('thread:agent_rows_changed', (evt, origin) =>
      applyThreadAgentRowsChanged(evt, backendKeyForOrigin(origin.backendId))),
  );
  track(
    wailsEventOn('provider:background_task_output', (evt, origin) =>
      applyBackgroundTaskOutputEvent(evt, origin)),
  );
  track(wailsEventOn('provider:commands', applyProviderCommands));
  track(
    wailsEventOn('user_message:reverted', (evt) => {
      applyUserMessageReverted(evt);
      if (evt?.threadId) refreshAsyncQuestions(evt.threadId);
    }),
  );

  track(
    wailsEventOn('thread:updated', (evt, origin) => {
      const id = evt?.thread?.id ?? evt?.id;
      if (id) {
        const backend = backendKeyForOrigin(origin.backendId);
        if (!noteThread(id, backend, evt.thread ? (evt.thread.ownershipEpoch ?? 0) : undefined)) return;
      }
      applyThreadUpdated(evt);
      if (id && evt.action !== 'deleted' && typeof evt.thread?.placement === 'string') {
        publishThreadPlacementFrame(id, evt.thread.placement, backendKeyForOrigin(origin.backendId));
      }
    }),
  );
  track(wailsEventOn('thread:error_notice', applyThreadErrorNotice));
  track(
    wailsEventOn('thread:unsaved_rows', (evt, origin) =>
      applyThreadUnsavedRows(evt, backendKeyForOrigin(origin.backendId))),
  );
  track(
    wailsEventOn('backend:attach', (evt, origin) =>
      applyBackendAttach(evt, backendKeyForOrigin(origin.backendId))),
  );
  track(
    wailsEventOn('backend:set-changed', (evt, origin) => {
      applyBackendSetChange(evt, backendKeyForOrigin(origin.backendId));
    }),
  );
  track(
    wailsEventOn('project:updated', (evt, origin) => {
      const id = evt?.project?.id ?? evt?.id;
      if (id) noteProject(id, backendKeyForOrigin(origin.backendId));
      applyProjectUpdated(evt);
    }),
  );
  track(wailsEventOn('draft:updated', applyDraftUpdated));
  track(
    wailsEventOn('thread-group:updated', (evt, origin) => {
      const id = evt?.group?.id;
      if (id) noteThreadGroup(id, backendKeyForOrigin(origin.backendId));
      applyThreadGroupUpdated(evt);
    }),
  );
  track(wailsEventOn('thread:title_generation', applyThreadTitleGeneration));
  track(wailsEventOn('worktree:setup', applyWorktreeSetup));
  track(wailsEventOn('shell:command', applyShellCommandEvent));
  track(wailsEventOn('worktree:removed', applyWorktreeRemoved));
  track(
    onBackendRecovery((backend, phase) => {
      if (phase === 'complete') void revalidateDraftWorktrees(backend);
    }),
  );
  track(wailsEventOn(transportGapChannel, applyTransportGap));
  track(wailsEventOn('thread:runtime_mode_changed', applyRuntimeModeChanged));
  track(wailsEventOn('thread:mode_changed', applyModeChanged));
  track(wailsEventOn('pr:updated', applyPRReviewUpdated));
  track(wailsEventOn('pr:ci_updated', applyPRReviewCIUpdated));
  track(wailsEventOn('pr:ci_log', applyPRReviewCILog));
  track(wailsEventOn('pulls:updated', applyPullsUpdated));
  track(wailsEventOn('ci:pipeline_updated', applyPipelineUpdated));
  track(wailsEventOn('tracker:board_updated', applyTrackerBoardUpdated));
  track(wailsEventOn('tracker:issue_updated', applyTrackerIssueUpdated));
  track(wailsEventOn('tracker:setup_updated', applyTrackerSetupUpdated));
  track(wailsEventOn('tracker:time_entries_updated', applyTrackerTimeEntriesUpdated));
  track(wailsEventOn('workflow:error', applyWorkflowErrorEvent));
  track(wailsEventOn('workflow:item-state', applyWorkflowItemStateEvent));
  track(wailsEventOn('workflow:phase-state', applyWorkflowPhaseStateEvent));
  track(wailsEventOn('workflow:engine-state', applyWorkflowEngineStateEvent));
  track(wailsEventOn('workflow:soft-stop', applyWorkflowSoftStopEvent));
  track(wailsEventOn('workflow:worktree-retained', resyncWorkflowRunMaps));
  track(wailsEventOn('workflow:definitions-changed', applyWorkflowDefinitionsChangedEvent));
  track(setupSessionImportEvents());
  track(setupHighlightLiveEvents());
  track(wailsEventOn('highlight:diff_seed', applyHighlightDiffSeed));

  return () => {
    for (const cleanup of cleanups) {
      cleanup();
    }
  };
}
