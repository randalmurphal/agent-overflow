import { refreshAsyncQuestions } from './asyncQuestions.svelte';
import { applyThreadWakesGap } from './eventsThreadWakes';
import { refreshProviderMemory } from './providerMemory.svelte';
import { applyThreadAgentRowsGap } from './eventsThreadAgentRows';
import { refreshTimelineSurfaces } from './timelineSurfaces';
import {
  invalidateProposedPlansLoaded,
  resyncHeldPlanComments,
} from './proposedPlans.svelte';
import { resyncHeldDiffReviewComments } from './diffReviewComments.svelte';
import type { EventOrigin } from '../transport/handle';
import { backendKeyForOrigin } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { projectBackend, threadBackend } from '../transport/entityIndex';
import { threadClaimant } from '../transport/threadOwner';
import type { TransportGap } from '../transport/wsClient';
import { pendingItemEventsSettled } from './itemEventSettlement';
import { isKnownEventChannel } from '../generated/eventContracts';
// Transport-gap recovery event domain: coarse-grained resync when
// wsClient.ts detects a missed seq on a channel. Re-fetches authoritative
// state for whichever projection the dropped channel owns.
//
// Two producers reach here:
// 1. Reconnect: the server's explicit `gap:true` marker when the replay ring
//    cannot cover the client's cursor.
// 2. Mid-connection: the bus drops events into a full subscriber buffer while
//    the socket stays up, announced by a marker or forward-seq skip.
//
// Only the server's mid-connection marker can name affected threads
// (`TransportGap.threads`); `provider:item_event` uses that when present, and
// every other gap recovers as if any entity on the origin computer missed a
// frame.
//
// The switch over known channels is compile-time exhaustive over
// `EventChannel` from `generated/eventContracts.ts`. Adding a Go event channel
// without classifying its gap behavior fails `svelte-check`.
import type { Thread } from '../types/models';
import { iterPanes } from './panes.svelte';
import { GetQueueState, GetThread } from './bindings';
import { applyQueueStateChanged } from './eventsQueue';
import { getQueueRevisionForThread } from './sendQueue.svelte';
import { refreshSidebarProjections, syncThreadRow } from './eventsThreadRows';
import {
  clearLiveUsageSnapshot,
  liveUsageSnapshotRevision,
} from './threadContextWindow';
import { hydrateProviderAccounts } from './eventsProvider';
import { hydrateRateLimitsSnapshots } from './eventsRateLimits';
import { resyncWorktreeSetups } from './eventsWorktreeSetup';
import { resyncShellRuns } from './shellCommands.svelte';
import { revalidateDraftWorktrees } from './eventsWorktreeRemoved';
import { markImportConnectionLost } from './sessionImport.svelte';
import { releaseThreadTitleGenerationPending } from './threadTitleGeneration.svelte';
import { getThreadById, getThreads } from './threads.svelte';
import { threadReplyRow, threadRowFrameMark } from './threadRowFrames';
import { threadHasScope } from '../transport/entityScopes';
import { resyncGitStatusAfterGap } from './gitStatusStore.svelte';
import { resyncPRReviewAfterGap } from './prReviewStore.svelte';
import { resendPRCILogFollowsForBackend } from './prReviewCIFollows.svelte';
import { resyncPipelinesAfterGap, resyncPullsAfterGap } from './pullsStore.svelte';
import { resyncMcpServersAfterGap } from './mcpServers.svelte';
import { resyncProviderUpdatesAfterGap } from './providerUpdates.svelte';
import { applyTrackerConnectionsChanged } from './trackerConnections.svelte';
import { getComposerDraftForPane } from './composerDraftRegistry.svelte';
import { hasRememberedDraftSnapshot } from './composerDraftSnapshots';
import { resyncSettings } from './settings.svelte';
import { resyncEditorPreference } from './editors.svelte';
import { applyDictationSourcesChanged } from './dictation.svelte';
import { applyReadAloudSourceChanged } from './readAloudSource.svelte';
import { resyncKeybindings } from './keybindings.svelte';
import { resyncNewThreadDefaultsAfterGap } from './newThreadDefaults';
import { resyncUpdaterAfterGap } from './updates.svelte';
import { invalidateClaudeProbeCommands } from './providerCommands.svelte';
import {
  applyProviderAccountsChanged,
  hydrateProviderLogins,
} from './providerAccounts.svelte';
import { loadProviderStatuses } from './providerStatus.svelte';
import { bumpAllUsageRefresh } from './usageRefresh.svelte';
import { refreshComputerTransfers } from './conversationTransfers.svelte';
import { resyncRemoteJobsAfterGap } from './remoteJobs.svelte';
import { resyncWorkspaceChangeLockAfterGap } from './workspaceChangeLock.svelte';
import { loadDevServers } from './devServers.svelte';
import { loadMachineUpdate } from './serviceUpdate.svelte';
import { resyncWorkflowRunMapAfterGap } from './workflowRunMap.svelte';
import { resourceBackgroundTaskOutput } from './backgroundTaskOutput.svelte';
import {
  applyWorkflowDefinitionsChanged,
  refreshWorkflowRunsSoon,
  resyncWorkflowEngineState,
} from './workflowRuns.svelte';

import { threadItemCache } from './threadItemCache';
import type { ThreadPaneIngest } from './threadPaneRoles';
import { holdBackendRecovery, isBackendRecovering } from './transportRecovery';
import {
  trackerBoardsGap,
  trackerSetupUpdated,
  trackerTicketsGap,
  trackerTimeEntriesGap,
} from './trackerBoardEvents';
import { reconcileTerminalSurfaces, resyncTerminalOutputs } from './eventsTerminal';
import { threadMachine } from './attachedBackends.svelte';
import { applyBackendSetChange } from './systems.svelte';
import { reconcileThreadLiveActivity } from './threadLiveActivity';
import { reconcileSettledFlushes } from './flushSettlement';
import { recoverThreadWindows } from './threadWindowRecovery';
import { resyncLiveCodeRows } from '../components/chat/markdown/liveCodeSpans.svelte';
import { flushPendingHighlightLive } from './eventsHighlight';

// Narrow ThreadPanes to the ingest surface at the single acquisition point so
// any new pane member use here fails compilation until threadPaneRoles.ts lists it.
function ingestPanes(): Iterable<ThreadPaneIngest> {
  return iterPanes();
}

/**
 * Whether a cached thread entry should be invalidated for a gap on `backend`.
 * Entries with unknown owner (`undefined`) invalidate defensively; entries
 * known to belong to another computer stay intact.
 */
function threadBelongsToBackend(threadId: string, backend: BackendKey): boolean {
  const owner = threadBackend(threadId);
  return owner === undefined || owner === backend;
}

/** Cached windows may retain only stamps that attest their own rows. */
function dropStampsAfterGap(backend: BackendKey): void {
  threadItemCache.dropUnattestedStamps((threadId) => threadBelongsToBackend(threadId, backend));
}

/** Run-record channels: a dropped frame means some run's rows moved. */
function resyncWorkflowRunRecords(): void {
  resyncWorkflowRunMapAfterGap();
  refreshWorkflowRunsSoon();
}

/** Rolling-upgrade fallback for a `workflow:*` channel unknown to this build. */
function applyUnknownWorkflowGap(channel: string, origin?: EventOrigin): void {
  console.warn(`events: transport gap on unknown workflow channel "${channel}" - resyncing every workflow surface`);
  resyncWorkflowRunRecords();
  void resyncWorkflowEngineState(backendKeyForOrigin(origin?.backendId ?? ''));
  applyWorkflowDefinitionsChanged();
}

/** Reconcile global live-activity registries for threads without an open pane. */
function resyncThreadLiveActivity(origin?: EventOrigin): void {
  const backend = backendKeyForOrigin(origin?.backendId ?? '');
  holdBackendRecovery(backend, reconcileThreadLiveActivity(backend).catch((err: unknown) => {
    console.warn(`events: refresh conversation activity after transport gap: ${err}`);
  }));
}

function paneOwner(pane: ThreadPaneIngest): BackendKey | undefined {
  if (!pane.threadId) return undefined;
  return threadClaimant(pane.threadId) ?? (pane.thread?.projectId ? projectBackend(pane.thread.projectId) : undefined);
}

/**
 * Refresh open panes owned by `backend`, narrowed to `threads` when named.
 * Panes whose owner is not yet indexed (`undefined`) refresh defensively so
 * remote `--connect` or pre-catalog panes are not skipped across a gap.
 */
function refreshBackendPanes(backend: BackendKey, threads?: readonly string[]): void {
  const filter = threads ? new Set(threads) : null;
  for (const pane of ingestPanes()) {
    if (!pane.threadId) continue;
    if (filter && !filter.has(pane.threadId)) continue;
    const owner = paneOwner(pane);
    if (owner !== undefined && owner !== backend) continue;
    let refresh: Promise<void>;
    try {
      refresh = pane.refreshFromBackend();
    } catch (err: unknown) {
      if (owner !== undefined) throw err;
      console.warn(`events: refresh unowned pane ${pane.threadId} after transport gap: ${err}`);
      continue;
    }
    holdBackendRecovery(backend, owner === undefined
      ? refresh.catch((err: unknown) => {
          console.warn(`events: refresh unowned pane ${pane.threadId} after transport gap: ${err}`);
        })
      : refresh);
  }
}

/** Forget unattested stamps, re-read sidebar projections for `backend`, and refresh open panes on `backend`. */
function refreshEverything(backend: BackendKey): void {
  refreshTimelineSurfaces({ backend, includeUnowned: true });
  invalidateProposedPlansLoaded((threadId) => threadBelongsToBackend(threadId, backend));
  dropStampsAfterGap(backend);
  refreshSidebarProjections(backend);
  refreshBackendPanes(backend);
}

export function applyTransportGap(gap: TransportGap, origin?: EventOrigin): void {
  const mutations = pendingItemEventsSettled();
  if (mutations) {
    holdBackendRecovery(backendKeyForOrigin(origin?.backendId ?? ''),
      mutations.then(() => applySettledTransportGap(gap, origin)));
  } else applySettledTransportGap(gap, origin);
}

function applySettledTransportGap(gap: TransportGap, origin?: EventOrigin): void {
  if (!gap || typeof gap.channel !== 'string') return;
  const backend = backendKeyForOrigin(origin?.backendId ?? '');

  // Rolling-upgrade safety: handle channels emitted by a newer backend before
  // narrowing to the compile-time exhaustive switch over known EventChannels.
  if (!isKnownEventChannel(gap.channel)) {
    if (gap.channel.startsWith('workflow:')) {
      applyUnknownWorkflowGap(gap.channel, origin);
      return;
    }
    console.warn(
      `events: transport gap on unknown channel "${gap.channel}" - refreshing active panes`,
    );
    refreshEverything(backend);
    return;
  }

  switch (gap.channel) {
    // --- Workflow channels ---
    case 'workflow:item-state':
    case 'workflow:phase-state':
    case 'workflow:soft-stop':
      resyncWorkflowRunRecords();
      return;
    case 'workflow:engine-state':
      void resyncWorkflowEngineState(backend);
      return;
    case 'workflow:definitions-changed':
      applyWorkflowDefinitionsChanged();
      return;
    case 'workflow:error':
    case 'workflow:gate-notify':
      // workflow:error frames are transient toasts; workflow:gate-notify has no
      // frontend consumer (consumed server-side by workflowapp).
      return;

    // --- Thread coordination, wakes, transfers, and async questions ---
    case 'provider:async_questions_changed':
      refreshAsyncQuestions(undefined, backend);
      return;
    case 'thread:wakes_changed':
      applyThreadWakesGap(backend);
      return;
    case 'thread:agent_rows_changed':
      applyThreadAgentRowsGap(backend);
      return;
    case 'thread:transfer':
      holdBackendRecovery(backend, refreshComputerTransfers(backend));
      return;
    case 'provider:background_task_output':
      resourceBackgroundTaskOutput(gap.threads, backend);
      return;
    case 'provider:background_tasks_changed':
      // Re-list held remote jobs, re-check workspace change locks, and
      // re-hydrate open panes on this computer through revision-guarded
      // GetThreadLiveState so quiet active Claude subagents and Codex agents
      // stay intact while settled ones clear cleanly. Open EnvPicker popovers
      // subscribe to transport:gap directly.
      resyncRemoteJobsAfterGap(backend);
      resyncWorkspaceChangeLockAfterGap(backend);
      refreshBackendPanes(backend);
      return;
    case 'provider:background_task_state':
      // Open EnvPicker popovers subscribe to transport:gap directly.
      resyncWorkspaceChangeLockAfterGap(backend);
      return;

    // --- Computer membership ---
    case 'backend:attach':
    case 'backend:set-changed':
      applyBackendSetChange({ action: 'membership', id: '' }, backend);
      return;

    // --- Live turn / approval / activity lifecycle ---
    case 'provider:turn_started':
    case 'provider:turn_completed':
      resyncThreadLiveActivity(origin);
      resyncWorkspaceChangeLockAfterGap(backend);
      refreshEverything(backend);
      return;
    case 'provider:approval':
    case 'provider:user_input':
      resyncThreadLiveActivity(origin);
      refreshEverything(backend);
      return;
    case 'provider:compacting':
      resyncThreadLiveActivity(origin);
      return;
    case 'provider:sends_pending':
      resyncThreadLiveActivity(origin);
      holdBackendRecovery(backend, reconcileSettledFlushes(backend).catch((err: unknown) => {
        console.warn(`events: refresh pending messages after transport gap: ${err}`);
      }));
      return;

    // --- Timeline, thread rows, and broad pane state ---
    case 'user_message:reverted':
      refreshAsyncQuestions(undefined, backend);
      refreshEverything(backend);
      return;
    case 'provider:item_event':
      if (gap.threads) {
        recoverThreadWindows(new Set(gap.threads));
        return;
      }
      refreshEverything(backend);
      return;
    case 'provider:subagent_progress':
      // EntityFiltered: mid-connection gaps carry `gap.threads`, while
      // reconnect gaps omit it and re-hydrate mounted panes on this computer.
      refreshBackendPanes(backend, gap.threads);
      return;
    case 'provider:todo_update':
      // Not EntityFiltered, so production gaps arrive without `gap.threads`;
      // re-hydrate mounted panes on this computer through revision-guarded
      // GetThreadLiveState without triggering sidebar projections or other
      // computers (still narrowing to `gap.threads` if supplied).
      refreshBackendPanes(backend, gap.threads);
      return;
    case 'thread:updated':
    case 'provider:session_died':
    case 'provider:model_fallback':
    case 'provider:session_account':
    case 'thread:unsaved_rows':
    case 'thread:error_notice':
    case 'thread:mode_changed':
    case 'thread:runtime_mode_changed':
      refreshEverything(backend);
      return;
    case 'provider:status':
      void loadProviderStatuses(backend);
      refreshEverything(backend);
      return;

    // --- Provider accounts, login, usage, and cost ---
    case 'provider:account':
      void hydrateProviderAccounts().catch((err: unknown) => {
        console.warn(`events: refresh provider accounts after provider:account gap: ${err}`);
      });
      return;
    case 'provider:accounts_changed':
      invalidateClaudeProbeCommands(backend);
      applyProviderAccountsChanged(backend);
      applyDictationSourcesChanged(backend);
      return;
    case 'provider:account_listing':
      applyProviderAccountsChanged(backend);
      return;
    case 'provider:login':
      void hydrateProviderLogins(backend).catch((err: unknown) => {
        console.warn(`events: refresh provider login state after provider:login gap: ${err}`);
      });
      return;
    case 'usage:thread_cost':
      bumpAllUsageRefresh();
      return;
    case 'provider:usage': {
      void hydrateRateLimitsSnapshots(backend).catch((err: unknown) => {
        console.warn(`events: refresh rate limits after provider:usage gap: ${err}`);
      });
      const seen = new Set<string>();
      for (const pane of ingestPanes()) {
        if (!pane.threadId || seen.has(pane.threadId)) continue;
        const threadId = pane.threadId;
        if (threadMachine(threadId, pane.thread?.projectId) !== backend) continue;
        if (!threadHasScope('threads:operate', threadId)) continue;
        seen.add(threadId);
        const mark = threadRowFrameMark();
        const usageRev = liveUsageSnapshotRevision(threadId);
        void GetThread(threadId).then((thread) => {
          const read = thread as Thread | null;
          if (!read) return;
          // If a live usage tick, reset, or turn completion ran while GetThread
          // was in flight, do not install the older row's lastTokenUsage.
          if (liveUsageSnapshotRevision(threadId) !== usageRev) return;
          const held = getThreadById(threadId) ?? (pane.thread?.id === threadId ? pane.thread : undefined);
          if (!held) return;
          const t = threadReplyRow(read, mark, held) ?? held;
          clearLiveUsageSnapshot(threadId);
          syncThreadRow(t);
        }).catch((err: unknown) => {
          console.warn(`events: refresh thread ${threadId} after provider:usage gap: ${err}`);
        });
      }
      return;
    }

    // --- Entity-backed git, PR, CI, tracker, MCP, and update channels ---
    case 'git:status':
      resyncGitStatusAfterGap(backend);
      return;
    case 'pr:updated':
    case 'pr:ci_updated':
      resyncPRReviewAfterGap(backend);
      return;
    case 'pr:ci_log': {
      resendPRCILogFollowsForBackend(backend);
      const resync = resyncPipelinesAfterGap(backend);
      if (resync) holdBackendRecovery(backend, resync);
      return;
    }
    case 'pulls:updated': {
      const resync = resyncPullsAfterGap(backend);
      if (resync) holdBackendRecovery(backend, resync);
      return;
    }
    case 'ci:pipeline_updated': {
      const resync = resyncPipelinesAfterGap(backend);
      if (resync) holdBackendRecovery(backend, resync);
      return;
    }
    case 'tracker:board_updated': {
      const resync = trackerBoardsGap(backend);
      if (resync) holdBackendRecovery(backend, resync);
      return;
    }
    case 'tracker:issue_updated': {
      const resync = trackerTicketsGap(backend);
      if (resync) holdBackendRecovery(backend, resync);
      return;
    }
    case 'tracker:time_entries_updated': {
      const resync = trackerTimeEntriesGap(backend);
      if (resync) holdBackendRecovery(backend, resync);
      return;
    }
    case 'tracker:connections_updated':
      applyTrackerConnectionsChanged(backend);
      return;
    case 'tracker:setup_updated':
      trackerSetupUpdated(backend);
      return;
    case 'mcp:status':
    case 'mcp:oauth-completed':
      resyncMcpServersAfterGap(backend);
      return;
    case 'provider:updates':
      resyncProviderUpdatesAfterGap(backend);
      return;
    case 'devserver:list':
      void loadDevServers(backend);
      return;
    case 'service:update-status':
    case 'service:update-outcome':
      void loadMachineUpdate(backend);
      return;

    // --- Sidebar catalogs, inline review comments, drafts, and defaults ---
    case 'project:updated':
    case 'thread-group:updated':
      refreshSidebarProjections(backend);
      return;
    case 'review:comments-changed':
      holdBackendRecovery(
        backend,
        Promise.all([
          resyncHeldDiffReviewComments(backend),
          resyncHeldPlanComments(backend),
        ]).then(() => undefined),
      );
      return;
    case 'chatbar:new-thread-defaults':
      resyncNewThreadDefaultsAfterGap(backend);
      return;

    // --- Send queue ---
    case 'provider:queue_state_changed': {
      const seen = new Set<string>();
      for (const pane of ingestPanes()) {
        const threadId = pane.threadId;
        if (!threadHasScope('threads:operate', threadId)) continue;
        if (!threadId || seen.has(threadId)) continue;
        seen.add(threadId);
        const revisionAtRequest = getQueueRevisionForThread(threadId);
        void GetQueueState(threadId).then((items) => {
          if (getQueueRevisionForThread(threadId) !== revisionAtRequest) return;
          applyQueueStateChanged({ threadId, items: items ?? [] });
        }).catch((err: unknown) => {
          console.warn(`events: refresh queue for ${threadId} after transport gap: ${err}`);
        });
      }
      return;
    }
    case 'provider:queue_flushed':
    case 'provider:queue_restored':
      dropStampsAfterGap(backend);
      refreshBackendPanes(backend);
      return;

    // --- Drafts, settings, and keybindings ---
    case 'draft:updated':
      for (const pane of ingestPanes()) {
        const threadId = pane.threadId;
        if (!threadHasScope('threads:operate', threadId)) continue;
        if (!threadId || hasRememberedDraftSnapshot(threadId)) continue;
        void getComposerDraftForPane(pane.paneId)?.reloadFromBackend(threadId);
      }
      return;
    case 'settings:updated':
      void resyncSettings(backend);
      void resyncEditorPreference(backend);
      applyDictationSourcesChanged(backend);
      applyReadAloudSourceChanged(backend);
      refreshProviderMemory(backend);
      return;
    case 'keybindings:updated':
      void resyncKeybindings();
      return;

    // --- Terminals, highlighting, worktrees, shell, import, and title gen ---
    case 'terminal:output':
      resyncTerminalOutputs(backend);
      return;
    case 'terminal:opened':
    case 'terminal:exit':
      if (!isBackendRecovering(backend)) reconcileTerminalSurfaces(backend);
      return;
    case 'highlight:live':
      flushPendingHighlightLive();
      resyncLiveCodeRows(backend);
      return;
    case 'worktree:removed':
      if (!isBackendRecovering(backend)) void revalidateDraftWorktrees(backend);
      return;
    case 'worktree:setup':
      resyncWorktreeSetups(getThreads());
      return;
    case 'shell:command':
      resyncShellRuns();
      return;
    case 'session-import:progress':
      markImportConnectionLost(backend);
      return;
    case 'thread:title_generation':
      releaseThreadTitleGenerationPending();
      return;

    // --- Owner-handled gap subscribers (no central recovery needed) ---
    case 'provider:terminal_output':
    case 'provider:background_tray':
    case 'computer-routes:changed':
    case 'own-devices:changed':
      // Each channel's owning surface or store (TakeControlTerminal,
      // activityRailBackground, computerRouteUpdates, ownDevices) subscribes
      // directly to transport:gap.
      return;

    // --- Self-repairing, latest-only, ephemeral, transient, or host-only ---
    case 'system:stats':
    case 'highlight:diff_seed':
    case 'provider:command_lifecycle':
    case 'provider:fast_mode':
    case 'provider:commands':
    case 'provider:account_signin':
    case 'provider:account_auto_switch':
    case 'provider:account_usage_error':
    case 'agent-computers:changed':
    case 'access:devices-changed':
    case 'backend:name-changed':
    case 'activity:recording':
    case 'chatbar:favorites':
    case 'theme:changed':
    case 'sound:changed':
    case 'spinner:changed':
    case 'terminal:end_failed':
    case 'browser:companion-state':
    case 'browser:host':
    case 'power:keepawake':
    case 'webview:trim':
    case 'notification:activated':
    case 'notification:send':
    case 'notification:sound':
      return;

    case 'updater:download-started':
    case 'updater:progress':
    case 'updater:verifying':
    case 'updater:installing':
    case 'updater:ready':
    case 'updater:restart':
    case 'updater:error':
      if (backend === HOME_BACKEND) {
        void resyncUpdaterAfterGap();
      }
      return;

    // Host-internal Windows launcher directive and harness-only diagnostics.
    case 'updater:install':
    case 'harness:forge':
    case 'harness:mock':
    case 'harness:perf':
    case 'harness:replay':
    case 'harness:ui-query':
      return;

    default: {
      const _exhaustive: never = gap.channel;
      return _exhaustive;
    }
  }
}
