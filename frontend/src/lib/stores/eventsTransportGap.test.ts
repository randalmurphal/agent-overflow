// Transport-gap stamp discipline (docs/architecture/thread-replica-sync.md
// §3.4). A gap carries no entity key, so the only safe answer is to
// forget what we claimed to know about the backend's counters — in every
// tier that holds a stamp, not just the registry.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { applyTransportGap } from './eventsTransportGap';
import { __setTransportHelloForTest } from './transportStatus.svelte';
import type { TransportHello } from '../transport/wsClient';
import { applyShellCommandEvent, getShellRun, resetShellRunsForTest } from './shellCommands.svelte';
import { prependThread, removeThread } from './threads.svelte';
import { setPullsReceiver } from './pullsStore.svelte';
import { attachTrackerBoard } from './trackerBoard.svelte';
import { resetPanesForTest } from './panes.svelte';
import {
  registerComposerDraft,
} from './composerDraftRegistry.svelte';
import {
  rememberDraftSnapshot,
} from './composerDraftSnapshots';
import type { ComposerDraftStore } from './composerDraft.svelte';
import { buildPane, makeThread } from '../../test/helpers/chat';
import {
  getQueueForThread,
  getFlushedForThread,
} from './sendQueue.svelte';
import { applyQueueStateChanged } from './eventsQueue';

import { threadItemCache } from './threadItemCache';
import { registerTimelineSurface } from './timelineSurfaces';
import { HOME_BACKEND } from '../transport/backendKey';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';
import {
  isWorkflowEnginePaused,
  loadWorkflowsOverlayData,
} from './workflowRuns.svelte';
import {
  attachWorkflowRunMap,
} from './workflowRunMap.svelte';
import { mapRun, mapView } from '../../test/fixtures/runMap';
import { makeItem } from '../../test/helpers/chat';
import {
  regenerateThreadTitle,
  titleGenerationPending,
} from './threadTitleGeneration.svelte';
import type { ThreadItemSnapshot } from './threadItemCache';
import type { ThreadHistoryStamp } from './threadHistoryStamps';
import { itemEventQueued, itemEventsSettled } from './itemEventSettlement';

import { loadSystems } from './systems.svelte';
import { resetToLocalPage, pairViewOnly, grantBackendScopes, revokeBackendScopes } from '../../test/helpers/scopes';
import { stageBackend, resetStagedBackends, REMOTE_BACKEND_UUID } from '../../test/helpers/backends';
import { setBackendIdentityFromBootstrap } from '../transport/backendIdentity';
import { onBackendRecovery } from './transportRecovery';
import { backendById } from '../transport/backends';
import { noteProject, noteThread } from '../transport/entityIndex';
import { addProjectLocal, removeProjectLocal } from './projects.svelte';
import { openDraftThreadForProject, switchDraftProject } from './threadCreation.svelte';
import { manifestBackendDescriptors } from '../transport/manifestBackends';
import { ABSORBED_AFTER_MEMBER_RULE } from '../utils/activityRunSpans';
import {
  computerTransfers,
  resetConversationTransfersForTest,
} from './conversationTransfers.svelte';
import {
  getDiffReviewComments,
  holdDiffReviewComments,
  refreshDiffReviewComments,
  replaceDiffReviewCommentsForTest,
  resetDiffReviewCommentsForTest,
} from './diffReviewComments.svelte';
import {
  getPlanComments,
  refreshPlanComments,
  resetProposedPlanCacheForTests,
} from './proposedPlans.svelte';
import {
  liveUsageSnapshotRevision,
  resetLiveUsageSnapshotsForTest,
} from './threadContextWindow';
import { applyUsageEvent } from './eventsProvider';
import {
  applyInitialDraftDefaults,
  applyNewThreadDefaults,
  getNewThreadDefaultsTrackedProjectOpsForTest,
  resetNewThreadDefaultsForTest,
  updatePlaceholderDefaults,
} from './newThreadDefaults';
import {
  initServiceUpdates,
  loadMachineUpdate,
  machineUpdate,
  requestServiceUpdate,
  resetServiceUpdatesForTest,
} from './serviceUpdate.svelte';
import {
  getUpdateState,
  initUpdates,
  resetForTest as resetUpdatesForTest,
} from './updates.svelte';
import {
  clearProviderRateLimits,
  getProviderRateLimits,
  getRateLimitsTrackedMutationCountForTest,
  resetForTest as resetRateLimitsForTest,
  setProviderRateLimits,
} from './rateLimitsInfo.svelte';
import { emitWailsEvent } from '../../test/mocks/wailsio-runtime';
import {
  getUsageRefreshVersion,
  onThreadUsageRefresh,
  resetUsageRefreshForTest,
} from './usageRefresh.svelte';
import {
  attachMcpServers,
  __resetMcpServersStoreForTest,
} from './mcpServers.svelte';
import {
  attachRemoteJobs,
  __resetRemoteJobsForTest,
} from './remoteJobs.svelte';
import {
  applySubagentProgress,
  liveSubagentProgress,
  resetForTest as resetSubagentProgressForTest,
} from './subagentProgress.svelte';
import {
  ensureEditorsLoaded,
  resetEditorsForTest,
} from './editors.svelte';
import {
  refreshDictationSources,
} from './dictation.svelte';
import {
  refreshReadAloudSource,
  resetReadAloudSourcesForTest,
} from './readAloudSource.svelte';
import { createThreadPane } from './thread.svelte';
import { registerPaneForTest } from './panes.svelte';
import {
  getProviderStatus,
  resetForTest as resetProviderStatusForTest,
} from './providerStatus.svelte';
import { onTrackerSetupUpdated } from './trackerBoardEvents';
import { composeWorkspaceKey } from '../utils/workspaceKey';

it('starts a gap snapshot after older queued replay mutations settle', async () => {
  resetPanesForTest();
  const pane = await buildPane(makeThread({ id: 'gap-queued-replay' }), [], 'main');
  const refresh = vi.spyOn(pane, 'refreshFromBackend').mockResolvedValue();
  itemEventQueued();
  applyTransportGap({ channel: 'provider:item_event', seq: 3 });
  expect(refresh).not.toHaveBeenCalled();
  itemEventsSettled(1);
  await Promise.resolve();
  expect(refresh).toHaveBeenCalledOnce();
});

function snapshot(threadId: string, stamp: ThreadHistoryStamp): ThreadItemSnapshot {
  return {
    items: [makeItem({ id: `${threadId}-i0`, threadId })],
    oldestLoadedCursor: null,
    newestLoadedCursor: null,
    oldestLoadedTurnIndex: 0,
    newestLoadedTurnIndex: 0,
    hasMoreHistory: false,
    hasMoreNewer: false,
    latestSettledTurn: null, activityRunRule: ABSORBED_AFTER_MEMBER_RULE,
    historyStamp: stamp,
  };
}

describe('transport gap', () => {
  beforeEach(() => {
    threadItemCache.clear();
    // The gap handler resyncs the sidebar; both legs swallow their own
    // errors, but an unmocked binding would still log and toast.
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadLiveActivity', async () => []);
  });

  it('re-reads live activity for the whole computer on a live-activity channel gap', async () => {
    // A compacting gap owes no sidebar or pane refresh: the flag is read
    // from the registry the snapshot repairs.
    applyTransportGap({ channel: 'provider:compacting', seq: 3 });
    await vi.waitFor(() => expect(getBindingMock('ListThreadLiveActivity')).toHaveBeenCalledTimes(1));
    // Nor does a sends-pending gap: panes read their own queue.
    applyTransportGap({ channel: 'provider:sends_pending', seq: 3 });
    await vi.waitFor(() => expect(getBindingMock('ListThreadLiveActivity')).toHaveBeenCalledTimes(2));
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    for (const channel of ['provider:turn_started', 'provider:turn_completed', 'provider:approval', 'provider:user_input']) {
      applyTransportGap({ channel, seq: 4 });
    }
    // The burst shares the read in flight and one read after it.
    await vi.waitFor(() => expect(getBindingMock('ListThreadLiveActivity')).toHaveBeenCalledTimes(4));
    await vi.waitFor(() => expect(getBindingMock('ListThreads')).toHaveBeenCalled());
  });

  it('re-reads which flushed messages are settled on a sends-pending gap', async () => {
    const settlement = setBindingMock('ListUnsettledFlushes', async () => ({ flushedThrough: 0, unsettledThreadIds: [] }));
    const hello: TransportHello = {
      protocolVersion: 1, capabilities: ['flush-settlement.v1'], backendId: 'home', backendName: 'home', serverTimeMs: 0,
      clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, launchId: 'launch-1',
    };
    __setTransportHelloForTest(hello);
    try {
      applyTransportGap({ channel: 'provider:compacting', seq: 3 });
      await vi.waitFor(() => expect(getBindingMock('ListThreadLiveActivity')).toHaveBeenCalledTimes(1));
      expect(settlement).not.toHaveBeenCalled();
      applyTransportGap({ channel: 'provider:sends_pending', seq: 3 });
      await vi.waitFor(() => expect(settlement).toHaveBeenCalledTimes(1));
    } finally {
      __setTransportHelloForTest(null);
    }
  });

  it('re-reads a running composer shell command on a shell:command gap', async () => {
    // A lost `finished` frame is the only push that would have ended the run
    // here, so the gap asks the backend whether it is still running.
    resetShellRunsForTest();
    prependThread(makeThread({ id: 'gap-shell' }));
    applyShellCommandEvent({ phase: 'started', threadId: 'gap-shell', runId: 'run-1', command: 'make test', startedAt: 1 });
    setBindingMock('GetThreadShellCommands', async () => []);
    try {
      applyTransportGap({ channel: 'shell:command', seq: 3 });
      await vi.waitFor(() => expect(getBindingMock('GetThreadShellCommands')).toHaveBeenCalledWith('gap-shell'));
      await vi.waitFor(() => expect(getShellRun('gap-shell')).toBeNull());
      expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    } finally {
      removeThread('gap-shell');
      resetShellRunsForTest();
    }
  });

  it('coalesces a replay gap burst into one sidebar read but preserves later invalidations', async () => {
    let finishRead!: (rows: never[]) => void;
    const pendingRead = new Promise<never[]>((resolve) => { finishRead = resolve; });
    setBindingMock('ListThreads', () => pendingRead);
    setBindingMock('ListThreadGroups', async () => []);
    const channels = ['provider:item_event', 'provider:turn_started', 'provider:turn_completed', 'thread:updated'];
    try {
      for (const channel of channels) applyTransportGap({ channel, seq: 5 });
      await vi.waitFor(() => {
        for (const method of ['ListThreads', 'ListProjects', 'ListThreadGroups']) {
          expect(getBindingMock(method)).toHaveBeenCalledTimes(1);
        }
      });
      // The previous thread read is still pending. This later invalidation
      // needs a newer snapshot, not the result of the earlier request.
      for (const channel of channels) applyTransportGap({ channel, seq: 6 });
      await vi.waitFor(() => {
        for (const method of ['ListThreads', 'ListProjects', 'ListThreadGroups']) {
          expect(getBindingMock(method)).toHaveBeenCalledTimes(2);
        }
      });
    } finally {
      finishRead([]);
    }
  });

  it('strips unattested stamps from cached snapshots and keeps attested ones', () => {
    threadItemCache.set('t-event', snapshot('t-event', { epoch: 1, rev: 30, attested: false }));
    threadItemCache.set('t-sync', snapshot('t-sync', { epoch: 1, rev: 12, attested: true }));

    applyTransportGap({ channel: 'provider:item_event', seq: 7 });

    // The unattested COPY paired with L1 rows would otherwise outlive the
    // drop and name a rev whose frames this gap ate.
    expect(threadItemCache.get('t-event')?.historyStamp).toBeNull();
    expect(threadItemCache.get('t-event')?.items).toHaveLength(1);
    // An attested copy describes rows a sync returned; any mutation since
    // has advanced the backend's rev past it, so `fresh` cannot lie.
    expect(threadItemCache.get('t-sync')?.historyStamp).toEqual({
      epoch: 1,
      rev: 12,
      attested: true,
    });
  });

  it('strips them on an unknown channel too', () => {
    threadItemCache.set('t-event', snapshot('t-event', { epoch: 1, rev: 30, attested: false }));

    applyTransportGap({ channel: 'future:channel', seq: 1 });

    expect(threadItemCache.get('t-event')?.historyStamp).toBeNull();
  });

  it('thread:title_generation releases pending flags and leaves stamps alone', async () => {
    threadItemCache.set('t-event', snapshot('t-event', { epoch: 1, rev: 30, attested: false }));
    setBindingMock('RegenerateThreadTitle', async () => undefined);
    await regenerateThreadTitle('t-title');
    expect(titleGenerationPending('t-title')).toBe(true);

    // A gap on this channel means a completion frame may be lost — the flag
    // must release or the affordance spins forever. No window data rides the
    // channel, so the stamp discipline does not apply to it.
    applyTransportGap({ channel: 'thread:title_generation', seq: 2 });

    expect(titleGenerationPending('t-title')).toBe(false);
    expect(threadItemCache.get('t-event')?.historyStamp).toEqual({
      epoch: 1,
      rev: 30,
      attested: false,
    });
  });

  it('leaves stamps alone on the self-repairing channels', () => {
    threadItemCache.set('t-event', snapshot('t-event', { epoch: 1, rev: 30, attested: false }));

    applyTransportGap({ channel: 'system:stats', seq: 3 });

    expect(threadItemCache.get('t-event')?.historyStamp).toEqual({
      epoch: 1,
      rev: 30,
      attested: false,
    });
  });
});

/**
 * An item-event loss the server attributed (`TransportGap.threads`) is
 * recovered for exactly the named threads. An unattributed one still
 * recovers every thread, the sidebar included.
 */
describe('transport gap — attributed item-event loss', () => {
  const releases: Array<() => void> = [];
  beforeEach(() => {
    threadItemCache.clear();
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => []);
  });
  afterEach(() => {
    for (const release of releases.splice(0)) release();
  });

  async function twoThreads() {
    const named = await buildPane(makeThread({ id: 'named-thread' }), [], 'pane-named');
    const other = await buildPane(makeThread({ id: 'other-thread' }), [], 'pane-other');
    const paneRefresh = {
      named: vi.spyOn(named, 'refreshFromBackend').mockResolvedValue(),
      other: vi.spyOn(other, 'refreshFromBackend').mockResolvedValue(),
    };
    // An agent pane or digest over each thread, with no known owner yet.
    const surfaceRefresh = { named: vi.fn(async () => {}), other: vi.fn(async () => {}) };
    for (const threadId of ['named-thread', 'other-thread'] as const) {
      releases.push(registerTimelineSurface({
        threadId,
        backend: () => undefined,
        apply: () => {},
        refresh: threadId === 'named-thread' ? surfaceRefresh.named : surfaceRefresh.other,
      }));
    }
    threadItemCache.set('named-thread', snapshot('named-thread', { epoch: 1, rev: 30, attested: false }));
    threadItemCache.set('other-thread', snapshot('other-thread', { epoch: 1, rev: 31, attested: false }));
    return { paneRefresh, surfaceRefresh };
  }

  it('recovers only the named threads, and leaves the sidebar alone', async () => {
    const { paneRefresh, surfaceRefresh } = await twoThreads();

    applyTransportGap({ channel: 'provider:item_event', seq: 9, threads: ['named-thread', 'closed-thread'] });
    await Promise.resolve();

    expect(paneRefresh.named).toHaveBeenCalledOnce();
    expect(paneRefresh.other).not.toHaveBeenCalled();
    expect(surfaceRefresh.named).toHaveBeenCalledOnce();
    expect(surfaceRefresh.other).not.toHaveBeenCalled();
    expect(threadItemCache.get('named-thread')?.historyStamp).toBeNull();
    expect(threadItemCache.get('other-thread')?.historyStamp).toEqual({ epoch: 1, rev: 31, attested: false });
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
  });

  it('recovers every thread once for an unattributed loss', async () => {
    const { paneRefresh, surfaceRefresh } = await twoThreads();
    // A surface the gap's own computer owns, which a per-computer pass
    // ahead of the blanket one would refresh twice.
    const owned = vi.fn(async () => {});
    releases.push(registerTimelineSurface({
      threadId: 'named-thread', backend: () => HOME_BACKEND, apply: () => {}, refresh: owned,
    }));

    applyTransportGap({ channel: 'provider:item_event', seq: 9 });

    expect(paneRefresh.named).toHaveBeenCalledOnce();
    expect(paneRefresh.other).toHaveBeenCalledOnce();
    expect(surfaceRefresh.named).toHaveBeenCalledOnce();
    expect(surfaceRefresh.other).toHaveBeenCalledOnce();
    expect(owned).toHaveBeenCalledOnce();
    expect(threadItemCache.get('named-thread')?.historyStamp).toBeNull();
    expect(threadItemCache.get('other-thread')?.historyStamp).toBeNull();
    await vi.waitFor(() => expect(getBindingMock('ListThreads')).toHaveBeenCalledOnce());
  });
});

/**
 * The `workflow:` prefix branch. It exists so a channel added later cannot fall
 * through to the pane-refresh default, but the channels behind it do not all
 * carry run records: answering every one of them with the run-record resync
 * left the pause banner and the definition catalogs stale indefinitely, with
 * nothing on any surface to say so.
 */
describe('transport gap — workflow channels', () => {
  beforeEach(() => {
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
    setBindingMock('WorkflowListItems', async () => []);
    setBindingMock('WorkflowGetEngineState', async () => ({ paused: false }));
    setBindingMock('WorkflowListDefinitions', async () => ({ projectId: 'p1', workflows: [] }));
    setBindingMock('WorkflowListItemCosts', async () => ({}));
  });

  async function settle(): Promise<void> {
    for (let index = 0; index < 8; index += 1) await Promise.resolve();
  }

  const RECORD_CHANNELS = ['workflow:item-state', 'workflow:phase-state', 'workflow:soft-stop'];

  it.each(RECORD_CHANNELS)('%s re-sources the run maps', async (channel) => {
    setBindingMock('WorkflowGetRunMap', async () => mapView([mapRun('root')]));
    const attachment = attachWorkflowRunMap('root');
    await settle();
    expect(getBindingMock('WorkflowGetRunMap')).toHaveBeenCalledTimes(1);

    applyTransportGap({ channel, seq: 1 });
    await settle();
    expect(getBindingMock('WorkflowGetRunMap')).toHaveBeenCalledTimes(2);
    // Not the engine state: nothing on this channel says anything about it.
    expect(getBindingMock('WorkflowGetEngineState')).not.toHaveBeenCalled();
    attachment.release();
  });

  it('workflow:engine-state re-reads the paused flag it could not have healed', async () => {
    setBindingMock('WorkflowGetEngineState', async () => ({ paused: true }));
    expect(isWorkflowEnginePaused()).toBe(false);

    applyTransportGap({ channel: 'workflow:engine-state', seq: 2 });
    await settle();

    expect(getBindingMock('WorkflowGetEngineState')).toHaveBeenCalledTimes(1);
    expect(isWorkflowEnginePaused()).toBe(true);
  });

  it('workflow:definitions-changed re-lists the catalogs', async () => {
    await loadWorkflowsOverlayData(['p1']);
    const before = getBindingMock('WorkflowListDefinitions')?.mock.calls.length ?? 0;

    applyTransportGap({ channel: 'workflow:definitions-changed', seq: 3 });
    await settle();

    expect(getBindingMock('WorkflowListDefinitions')?.mock.calls.length).toBe(before + 1);
  });

  it('workflow:error recovers nothing — its frames are toasts, not state', async () => {
    applyTransportGap({ channel: 'workflow:error', seq: 4 });
    await settle();
    expect(getBindingMock('WorkflowGetEngineState')).not.toHaveBeenCalled();
    expect(getBindingMock('WorkflowListItems')).not.toHaveBeenCalled();
  });

  it('a workflow channel this build does not know recovers ALL of it', async () => {
    await loadWorkflowsOverlayData(['p1']);
    const definitions = getBindingMock('WorkflowListDefinitions')?.mock.calls.length ?? 0;

    applyTransportGap({ channel: 'workflow:something-new', seq: 5 });
    await settle();

    expect(getBindingMock('WorkflowGetEngineState')?.mock.calls.length).toBeGreaterThan(1);
    expect(getBindingMock('WorkflowListDefinitions')?.mock.calls.length).toBe(definitions + 1);
  });
});

// The send-queue family, which splits three ways: one channel whose whole
// state is one RPC away, one that took the timeline with it, and two that
// carry delivery badges nothing can re-derive.
describe('transport gap — the send-queue channels', () => {
  beforeEach(() => {
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
  });

  async function settle(): Promise<void> {
    for (let index = 0; index < 8; index += 1) await Promise.resolve();
  }

  it('queue_state_changed re-reads the queue and nothing else', async () => {
    setBindingMock('GetQueueState', async () => [
      { threadId: 'thread-a', id: 'q1', message: 'queued while offline', enqueuedAt: 1 },
    ]);
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [], 'main');
    const refresh = vi.spyOn(pane, 'refreshFromBackend');

    applyTransportGap({ channel: 'provider:queue_state_changed', seq: 3 });
    await settle();

    expect(getQueueForThread('thread-a').map((item) => item.message))
      .toEqual(['queued while offline']);
    // A page of timeline items is not the way to repair a handful of queue
    // rows; the targeted read exists precisely to avoid it.
    expect(refresh).not.toHaveBeenCalled();
  });

  // The queue is per thread, not per pane — unlike the item windows two panes
  // on one thread can hold different slices of.
  it('reads once for two panes on the same thread', async () => {
    setBindingMock('GetQueueState', async () => []);
    await buildPane(makeThread({ id: 'thread-a' }), [], 'main');
    await buildPane(makeThread({ id: 'thread-a' }), [], 'second');

    applyTransportGap({ channel: 'provider:queue_state_changed', seq: 3 });
    await settle();

    expect(getBindingMock('GetQueueState')?.mock.calls.length).toBe(1);
  });

  // A live frame that lands while the snapshot is in flight is newer than the
  // state we asked for, so it wins.
  it('discards a snapshot a live frame overtook', async () => {
    const inFlight: { release: () => void } = { release: () => {} };
    setBindingMock('GetQueueState', async () => {
      await new Promise<void>((resolve) => { inFlight.release = resolve; });
      return [{ threadId: 'thread-a', id: 'stale', message: 'from before', enqueuedAt: 1 }];
    });
    await buildPane(makeThread({ id: 'thread-a' }), [], 'main');

    applyTransportGap({ channel: 'provider:queue_state_changed', seq: 3 });
    await settle();
    applyQueueStateChanged({
      threadId: 'thread-a',
      items: [{ threadId: 'thread-a', id: 'live', message: 'from after', enqueuedAt: 2 }],
    });
    inFlight.release();
    await settle();

    expect(getQueueForThread('thread-a').map((item) => item.message)).toEqual(['from after']);
  });

  // A restore deletes timeline rows and hands their text back to the composer,
  // so the queue is not the only casualty of a missed frame.
  it('queue_restored refreshes the pane rather than just the queue', async () => {
    setBindingMock('GetQueueState', async () => []);
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [], 'main');
    const refresh = vi.spyOn(pane, 'refreshFromBackend');

    applyTransportGap({ channel: 'provider:queue_restored', seq: 3 });
    await settle();

    expect(refresh).toHaveBeenCalled();
    expect(getBindingMock('GetQueueState')).not.toHaveBeenCalled();
  });

  it('recovers a missed dispatch event while the provider has not consumed the message', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [], 'main');
    setBindingMock('GetThreadLiveState', async () => ({ threadId: 'thread-a', queueItems: [], flushedItems: [
      { queueItemId: 'q1', userItemId: 'user:flush:1', message: 'awaiting consumption' },
    ] }));
    applyTransportGap({ channel: 'provider:queue_flushed', seq: 3 });
    await vi.waitFor(() => expect(getFlushedForThread('thread-a').map(item => item.message)).toEqual(['awaiting consumption']));
    expect(pane.items).toHaveLength(0);
  });

  it('retries recovery when a queue event overtakes the lost-dispatch snapshot', async () => {
    await buildPane(makeThread({ id: 'thread-a' }), [], 'main');
    applyQueueStateChanged({ threadId: 'thread-a', items: [
      { threadId: 'thread-a', id: 'q1', message: 'awaiting consumption', enqueuedAt: 1 },
    ] });
    let release!: () => void;
    const held = new Promise<void>(resolve => { release = resolve; });
    const read = setBindingMock('GetThreadLiveState', async () => {
      await held;
      return { threadId: 'thread-a', queueItems: [], flushedItems: [
        { queueItemId: 'q1', userItemId: 'user:flush:1', message: 'awaiting consumption' },
      ] };
    });
    applyTransportGap({ channel: 'provider:queue_flushed', seq: 3 });
    await vi.waitFor(() => expect(read).toHaveBeenCalledOnce());
    applyQueueStateChanged({ threadId: 'thread-a', items: [] });
    release();
    await vi.waitFor(() => expect(getFlushedForThread('thread-a')).toHaveLength(1));
    expect(read).toHaveBeenCalledTimes(2);
  });

  it('optional command lifecycle badges need no history refresh', async () => {
    setBindingMock('GetQueueState', async () => []);
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [], 'main');
    const refresh = vi.spyOn(pane, 'refreshFromBackend');

    applyTransportGap({ channel: 'provider:command_lifecycle', seq: 4 });
    await settle();

    expect(refresh).not.toHaveBeenCalled();
    expect(getBindingMock('GetQueueState')).not.toHaveBeenCalled();
  });
});

// A gap on draft:updated means this client missed a write another screen
// made. Recovery is the applier's re-read minus the identity checks: after a
// gap there is no frame to read an identity from, and re-reading a draft this
// client wrote itself costs a round trip and changes nothing.
describe('transport gap — draft:updated', () => {
  beforeEach(() => {
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
  });

  async function paneWithDraft(threadId: string, paneKey: string) {
    const pane = await buildPane(makeThread({ id: threadId }), [], paneKey);
    const reloadFromBackend = vi.fn(async () => {});
    registerComposerDraft(pane.paneId, { reloadFromBackend } as unknown as ComposerDraftStore);
    return reloadFromBackend;
  }

  it('re-reads every mounted composer', async () => {
    const first = await paneWithDraft('thread-a', 'main');
    const second = await paneWithDraft('thread-b', 'second');

    applyTransportGap({ channel: 'draft:updated', seq: 9 });

    expect(first).toHaveBeenCalledWith('thread-a');
    expect(second).toHaveBeenCalledWith('thread-b');
  });

  // The guard the applier uses holds here too: reloadFromBackend discards
  // unsaved local text, and a gap is not a reason to do that to someone who
  // is mid-sentence.
  it('leaves a composer holding unsaved work alone', async () => {
    const reload = await paneWithDraft('thread-a', 'main');
    rememberDraftSnapshot('thread-a', {
      content: 'half a sentence',
      attachments: [],
      terminalChips: [],
      sourceProposedPlan: null,
    });

    applyTransportGap({ channel: 'draft:updated', seq: 9 });

    expect(reload).not.toHaveBeenCalled();
  });
});

// Membership gaps restore the connection set before thread catalog reads can
// possibly discover the computers whose attachment events were lost.
describe('transport gap — computer membership', () => {
  const LAPTOP = {
    id: 'laptop', backendId: '99999999-8888-4777-8666-555555555555',
    name: 'Laptop', nickname: '', endpoint: 'https://laptop.example:8123', lastReachedMs: 0,
  };
  beforeEach(() => {
    resetToLocalPage();
  });
  afterEach(() => {
    resetToLocalPage();
  });
  it.each(['backend:attach', 'backend:set-changed'])('repairs a %s gap and supersedes a list started before it', async (channel) => {
    let reply!: (rows: typeof LAPTOP[]) => void;
    const list = setBindingMock('ListBackends', () => new Promise<typeof LAPTOP[]>((resolve) => { reply = resolve; }));
    const loading = loadSystems();
    list.mockResolvedValue([LAPTOP]);
    applyTransportGap({ channel, seq: 4 });
    reply([]);
    await loading;
    expect(list).toHaveBeenCalledTimes(2);
    expect(manifestBackendDescriptors().map((row) => row.id)).toEqual(['laptop']);
    expect(backendById('laptop')?.backendId).toBe(LAPTOP.backendId);

    // Another computer's profile directory must never replace HOME's set,
    // nor may a paired/view-only client call its upstream host-only RPC.
    stageBackend();
    applyTransportGap({ channel, seq: 8 }, { backendId: LAPTOP.backendId });
    expect(list).toHaveBeenCalledTimes(2);
    await pairViewOnly();
    applyTransportGap({ channel, seq: 9 });
    expect(list).toHaveBeenCalledTimes(2);
  });
});

describe('transport gap — the Pull requests channels', () => {
  it.each([
    ["the list's re-subscribe settles", 'pulls:updated', 'pullsGap'],
    ["the pipelines' re-subscribes settle", 'ci:pipeline_updated', 'pipelinesGap'],
  ] as const)('holds the computer\'s recovery until %s', async (_name, channel, gap) => {
    const laptop = stageBackend();
    const phases: string[] = [];
    const off = onBackendRecovery((backend, phase) => phases.push(`${backend}:${phase}`));
    let done!: () => void;
    const resync = new Promise<void>((resolve) => {
      done = resolve;
    });
    const remove = setPullsReceiver({ [gap]: () => resync });
    try {
      laptop.replay('start');
      applyTransportGap({ channel, seq: 3 }, { backendId: backendById('laptop')!.backendId });
      laptop.replay('complete');
      for (let i = 0; i < 6; i += 1) await Promise.resolve();
      expect(phases).toEqual(['laptop:start']);
      done();
      await vi.waitFor(() => expect(phases).toEqual(['laptop:start', 'laptop:complete']));
    } finally {
      remove();
      off();
      resetStagedBackends();
    }
  });

  it('reads the list or the pipelines again on their computer', () => {
    const got: string[] = [];
    const remove = setPullsReceiver({
      pullsGap: (backend) => {
        got.push(`pulls ${backend}`);
        return undefined;
      },
      pipelinesGap: (backend) => {
        got.push(`pipelines ${backend}`);
        return undefined;
      },
    });
    try {
      applyTransportGap({ channel: 'pulls:updated', seq: 3 });
      applyTransportGap({ channel: 'ci:pipeline_updated', seq: 3 });
      // A followed log is a PR's or a pipeline's: both are re-sent.
      applyTransportGap({ channel: 'pr:ci_log', seq: 3 });
      expect(got).toEqual([`pulls ${HOME_BACKEND}`, `pipelines ${HOME_BACKEND}`, `pipelines ${HOME_BACKEND}`]);
    } finally {
      remove();
    }
  });
});

describe('transport gap — the tracker board channel', () => {
  it("reads the computer's held board whole and holds its recovery until the read settles", async () => {
    const laptop = stageBackend();
    const phases: string[] = [];
    const off = onBackendRecovery((backend, phase) => phases.push(`${backend}:${phase}`));
    const view = {
      id: '1', lifetime: 1, revision: 1, totals_revision: 1, name: 'WEB board', plans_sprints: false, estimate: { unit: 'none' }, counts: 'none',
      columns: [], sprints: [], all: { rows: 0, estimate: 0 }, backlog: { rows: 0, estimate: 0 }, sync: {}, screen: [], sections: [],
    };
    setBindingMock('SubscribeTrackerBoard', async () => ({ id: 'sub-1', seq: 4, loaded: true, view, poll_every: 10_000 }));
    setBindingMock('ReleaseTrackerSubscription', async () => undefined);
    let answer!: (value: unknown) => void;
    const read = setBindingMock('TrackerBoard', () => new Promise((resolve) => {
      answer = resolve;
    }));
    const board = attachTrackerBoard({ backend: 'laptop', projectId: 'p1', connection: 'c1', board: '1' }, true);
    try {
      await vi.waitFor(() => expect(board.current).not.toBeNull());
      laptop.replay('start');
      applyTransportGap({ channel: 'tracker:board_updated', seq: 3 }, { backendId: backendById('laptop')!.backendId });
      laptop.replay('complete');
      expect(read).toHaveBeenCalledWith('sub-1', []);
      for (let i = 0; i < 6; i += 1) await Promise.resolve();
      expect(phases).toEqual(['laptop:start']);
      answer(view);
      await vi.waitFor(() => expect(phases).toEqual(['laptop:start', 'laptop:complete']));
    } finally {
      board.release();
      off();
      resetStagedBackends();
    }
  });
});

describe('transport gap — targeted surface recovery', () => {
  beforeEach(() => {
    resetPanesForTest();
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
    setBindingMock('ListThreadGroups', async () => []);
  });

  afterEach(() => {
    resetPanesForTest();
    resetConversationTransfersForTest();
    resetDiffReviewCommentsForTest();
    resetProposedPlanCacheForTests();
    resetUsageRefreshForTest();
    __resetMcpServersStoreForTest();
    __resetRemoteJobsForTest();
    resetSubagentProgressForTest();
    resetEditorsForTest();
    resetReadAloudSourcesForTest();
    resetProviderStatusForTest();
    resetLiveUsageSnapshotsForTest();
    resetNewThreadDefaultsForTest();
    resetServiceUpdatesForTest();
    resetUpdatesForTest();
    resetRateLimitsForTest();
    __setTransportHelloForTest(null);
    resetStagedBackends();
  });

  it('thread:transfer refreshes transfers on the origin computer and holds recovery until settled', async () => {
    const laptop = stageBackend({
      hello: {
        protocolVersion: 1,
        capabilities: ['conversation.transfer.v1'],
        backendId: REMOTE_BACKEND_UUID,
        backendName: 'Laptop',
        serverTimeMs: 0,
        clockSkewMs: 0,
        bundleId: '',
        bundleVersion: '',
        minShellBuild: 0,
        launchId: 'laptop-launch-1',
      },
    });
    setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, 'generation-laptop', 'Laptop', 'laptop');
    await grantBackendScopes('laptop', ['threads:read']);
    const phases: string[] = [];
    const off = onBackendRecovery((backend, phase) => phases.push(`${backend}:${phase}`));
    let answer!: (rows: unknown[]) => void;
    const read = setBindingMock('GetThreadTransfers', () => new Promise<unknown[]>((resolve) => {
      answer = resolve;
    }));
    try {
      laptop.replay('start');
      applyTransportGap(
        { channel: 'thread:transfer', seq: 4 },
        { backendId: backendById('laptop')!.backendId },
      );
      laptop.replay('complete');
      expect(read).toHaveBeenCalledTimes(1);
      for (let i = 0; i < 6; i += 1) await Promise.resolve();
      expect(phases).toEqual(['laptop:start']);

      answer([{
        id: 'op-1',
        direction: 'outgoing',
        kind: 'move',
        threadId: 'thread-1',
        targetThreadId: 'thread-2',
        peerBackendId: 'home-id',
        phase: 'complete',
        needsDestination: false,
        ownershipEpoch: 1,
        createdAt: 100,
        updatedAt: 500,
      }]);
      await vi.waitFor(() => expect(phases).toEqual(['laptop:start', 'laptop:complete']));
      expect(computerTransfers('laptop').rows.find((row) => row.id === 'op-1')?.phase).toBe('complete');
    } finally {
      off();
      revokeBackendScopes('laptop');
    }
  });

  it('review:comments-changed re-reads held diff and plan comments without a blanket pane refresh', async () => {
    const diffRead = setBindingMock('ListDiffReviewComments', async () => [
      { id: 'c-2', threadId: 't-rev', scope: 'workspace', sourceKey: 'HEAD', filePath: 'a.ts', oldLine: 0, newLine: 5, body: 'updated', status: 'draft', createdAt: 2 },
    ]);
    const planRead = setBindingMock('ListProposedPlanComments', async () => []);

    replaceDiffReviewCommentsForTest('t-rev', 'workspace', 'HEAD', []);
    await refreshPlanComments('t-rev', 'plan-1');
    expect(planRead).toHaveBeenCalledTimes(1);

    applyTransportGap({ channel: 'review:comments-changed', seq: 2 });

    await vi.waitFor(() => expect(diffRead).toHaveBeenCalledWith('t-rev', 'workspace', 'HEAD'));
    await vi.waitFor(() => expect(planRead).toHaveBeenCalledTimes(2));
    expect(getDiffReviewComments('t-rev', 'workspace', 'HEAD').map((c) => c.id)).toEqual(['c-2']);
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
  });

  it('review:comments-changed during the first diff-comment read fences out the stale initial reply', async () => {
    let resolveFirst!: (rows: unknown[]) => void;
    let resolveSecond!: (rows: unknown[]) => void;
    let calls = 0;
    setBindingMock('ListDiffReviewComments', () => new Promise<unknown[]>((resolve) => {
      calls += 1;
      if (calls === 1) resolveFirst = resolve;
      else resolveSecond = resolve;
    }));

    const first = refreshDiffReviewComments('t-race', 'workspace', 'HEAD');
    expect(calls).toBe(1);

    // Gap lands before the initial read resolves: must see the in-flight source and start a fresher read.
    applyTransportGap({ channel: 'review:comments-changed', seq: 3 });
    await vi.waitFor(() => expect(calls).toBe(2));

    resolveSecond([
      { id: 'c-fresh', threadId: 't-race', scope: 'workspace', sourceKey: 'HEAD', filePath: 'a.ts', oldLine: 0, newLine: 5, body: 'fresh', status: 'draft', createdAt: 2 },
    ]);
    await vi.waitFor(() => expect(getDiffReviewComments('t-race', 'workspace', 'HEAD').map((c) => c.id)).toEqual(['c-fresh']));

    // Late resolution of the pre-gap read must not overwrite the fresher list.
    resolveFirst([
      { id: 'c-stale', threadId: 't-race', scope: 'workspace', sourceKey: 'HEAD', filePath: 'a.ts', oldLine: 0, newLine: 1, body: 'stale', status: 'draft', createdAt: 1 },
    ]);
    await first;
    expect(getDiffReviewComments('t-race', 'workspace', 'HEAD').map((c) => c.id)).toEqual(['c-fresh']);
  });

  it('review:comments-changed still refreshes a cached source whose hold was released during initial load', async () => {
    let resolveInitial!: (rows: unknown[]) => void;
    let calls = 0;
    setBindingMock('ListDiffReviewComments', () => {
      calls += 1;
      if (calls === 1) {
        return new Promise<unknown[]>((resolve) => {
          resolveInitial = resolve;
        });
      }
      return Promise.resolve([
        { id: 'c-after-gap', threadId: 't-hold', scope: 'workspace', sourceKey: 'HEAD', filePath: 'a.ts', oldLine: 0, newLine: 9, body: 'updated', status: 'draft', createdAt: 2 },
      ]);
    });

    const release = holdDiffReviewComments('t-hold', 'workspace', 'HEAD');
    const initial = refreshDiffReviewComments('t-hold', 'workspace', 'HEAD');
    // Unmount releases the hold while the first fetch is still in flight; the
    // entry stays in the bounded LRU cache when the fetch completes, so a later
    // gap must still know its metadata and refresh it.
    release();
    resolveInitial([
      { id: 'c-initial', threadId: 't-hold', scope: 'workspace', sourceKey: 'HEAD', filePath: 'a.ts', oldLine: 0, newLine: 1, body: 'initial', status: 'draft', createdAt: 1 },
    ]);
    await initial;
    expect(getDiffReviewComments('t-hold', 'workspace', 'HEAD').map((c) => c.id)).toEqual(['c-initial']);

    applyTransportGap({ channel: 'review:comments-changed', seq: 4 });
    await vi.waitFor(() => expect(calls).toBe(2));
    await vi.waitFor(() => expect(getDiffReviewComments('t-hold', 'workspace', 'HEAD').map((c) => c.id)).toEqual(['c-after-gap']));
  });

  it('review:comments-changed preserves already-loaded plan comments when the gap refresh fails', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const existing = [
      { id: 'pc-1', threadId: 't-plan', planItemId: 'plan-1', quote: 'step 1', body: 'keep me', status: 'draft', createdAt: 1 },
    ];
    let fail = false;
    setBindingMock('ListProposedPlanComments', async () => {
      if (fail) throw new Error('transient disconnect');
      return existing;
    });
    try {
      await refreshPlanComments('t-plan', 'plan-1');
      expect(getPlanComments('t-plan', 'plan-1').map((c) => c.id)).toEqual(['pc-1']);

      fail = true;
      applyTransportGap({ channel: 'review:comments-changed', seq: 4 });
      await vi.waitFor(() => expect(errSpy).toHaveBeenCalled());
      expect(getPlanComments('t-plan', 'plan-1').map((c) => c.id)).toEqual(['pc-1']);
    } finally {
      errSpy.mockRestore();
    }
  });

  it('usage:thread_cost bumps usage version and notifies mounted listeners without a blanket refresh', () => {
    const before = getUsageRefreshVersion();
    const notified = vi.fn();
    const stop = onThreadUsageRefresh('thread-cost', notified);
    try {
      applyTransportGap({ channel: 'usage:thread_cost', seq: 5 });
      expect(getUsageRefreshVersion()).toBe(before + 1);
      expect(notified).toHaveBeenCalledTimes(1);
      expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    } finally {
      stop();
    }
  });

  it('mcp:oauth-completed re-lists held MCP servers on the origin computer without refreshing panes', async () => {
    const list = setBindingMock('ListWorkspaceMcpServers', async () => []);
    const key = composeWorkspaceKey(HOME_BACKEND, '/repo');
    const hold = attachMcpServers(key, {
      backend: HOME_BACKEND,
      provider: 'claude',
      threadId: '',
      workspacePath: '/repo',
    });
    try {
      await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(1));
      applyTransportGap({ channel: 'mcp:oauth-completed', seq: 3 });
      await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(2));
      expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    } finally {
      hold.release();
    }
  });

  it('settings:updated re-reads editor preference, dictation, and read-aloud sources when loaded', async () => {
    setBindingMock('GetSettings', async () => ({}));
    setBindingMock('GetProviderMemory', async () => ({ files: [] }));
    setBindingMock('ListAvailableEditors', async () => []);
    const editorSettings = setBindingMock('GetEditorSettings', async () => ({ preference: 'vscode' }));
    const dictation = setBindingMock('DictationSources', async () => ({ subscription: true, live: false, chatGPTSignIn: true }));
    const readAloud = setBindingMock('ReadAloudSource', async () => ({ available: true, voices: [] }));

    await ensureEditorsLoaded(HOME_BACKEND);
    await refreshDictationSources(HOME_BACKEND);
    await refreshReadAloudSource(HOME_BACKEND);
    expect(editorSettings).toHaveBeenCalledTimes(1);
    expect(dictation).toHaveBeenCalledTimes(1);
    expect(readAloud).toHaveBeenCalledTimes(1);

    applyTransportGap({ channel: 'settings:updated', seq: 7 });

    await vi.waitFor(() => expect(editorSettings).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(dictation).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(readAloud).toHaveBeenCalledTimes(2));
  });

  it('settings:updated scopes resync to the origin computer only', async () => {
    stageBackend({
      hello: {
        protocolVersion: 1,
        capabilities: [],
        backendId: REMOTE_BACKEND_UUID,
        backendName: 'Laptop',
        serverTimeMs: 0,
        clockSkewMs: 0,
        bundleId: '',
        bundleVersion: '',
        minShellBuild: 0,
        launchId: 'laptop-settings-1',
      },
    });
    setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, 'gen-laptop', 'Laptop', 'laptop');
    setBindingMock('GetSettings', async () => ({}));
    setBindingMock('GetProviderMemory', async () => ({ files: [] }));
    setBindingMock('ListAvailableEditors', async () => []);
    const editorSettings = setBindingMock('GetEditorSettings', async () => ({ preference: 'vscode' }));
    const dictation = setBindingMock('DictationSources', async () => ({ subscription: true, live: false, chatGPTSignIn: true }));
    const readAloud = setBindingMock('ReadAloudSource', async () => ({ available: true, voices: [] }));

    await ensureEditorsLoaded(HOME_BACKEND);
    await refreshDictationSources(HOME_BACKEND);
    await refreshReadAloudSource(HOME_BACKEND);
    expect(editorSettings).toHaveBeenCalledTimes(1);
    expect(dictation).toHaveBeenCalledTimes(1);
    expect(readAloud).toHaveBeenCalledTimes(1);

    // Gap originating on the peer computer must not refetch home's loaded stores.
    applyTransportGap(
      { channel: 'settings:updated', seq: 8 },
      { backendId: backendById('laptop')!.backendId },
    );
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(editorSettings).toHaveBeenCalledTimes(1);
    expect(dictation).toHaveBeenCalledTimes(1);
    expect(readAloud).toHaveBeenCalledTimes(1);
  });

  it('provider:usage scopes recovery to the origin computer and preserves newer live usage ticks and resets', async () => {
    stageBackend({
      hello: {
        protocolVersion: 1,
        capabilities: [],
        backendId: REMOTE_BACKEND_UUID,
        backendName: 'Laptop',
        serverTimeMs: 0,
        clockSkewMs: 0,
        bundleId: '',
        bundleVersion: '',
        minShellBuild: 0,
        launchId: 'laptop-usage-1',
      },
    });
    setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, 'gen-laptop', 'Laptop', 'laptop');
    noteThread('t-usage', HOME_BACKEND);
    const thread = makeThread({ id: 't-usage', contextWindow: 200_000 });
    prependThread(thread);
    const pane = await buildPane(thread, [], 'main');

    const resolvers: Array<(row: unknown) => void> = [];
    const getThread = setBindingMock('GetThread', () => new Promise((resolve) => {
      resolvers.push(resolve);
    }));
    const getRateLimits = setBindingMock('GetRateLimitsSnapshots', async () => []);

    try {
      // A gap from the remote computer must not query home's open thread.
      applyTransportGap(
        { channel: 'provider:usage', seq: 1 },
        { backendId: backendById('laptop')!.backendId },
      );
      await vi.waitFor(() => expect(getRateLimits).toHaveBeenCalledTimes(1));
      expect(getThread).not.toHaveBeenCalled();

      // 1. Live usage tick overtakes an in-flight GetThread: late reply must not overwrite it.
      applyUsageEvent({ threadId: 't-usage', action: 'usage', usedTokens: 10_000, maxTokens: 200_000, contextPercent: 5 });
      applyTransportGap({ channel: 'provider:usage', seq: 2 });
      await vi.waitFor(() => expect(getThread).toHaveBeenCalledTimes(1));
      await vi.waitFor(() => expect(getRateLimits).toHaveBeenCalledTimes(2));

      applyUsageEvent({ threadId: 't-usage', action: 'usage', usedTokens: 90_000, maxTokens: 200_000, contextPercent: 45 });
      resolvers.shift()!({
        ...thread,
        lastTokenUsage: JSON.stringify({ usedTokens: 20_000, maxTokens: 200_000, contextPercent: 10 }),
      });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.contextWindow?.usedTokens).toBe(90_000);

      // 2. Live reset overtakes an in-flight GetThread: late reply carrying pre-reset
      // lastTokenUsage must NOT restore usage onto pane.thread or pane.contextWindow.
      applyTransportGap({ channel: 'provider:usage', seq: 3 });
      await vi.waitFor(() => expect(getThread).toHaveBeenCalledTimes(2));

      applyUsageEvent({ threadId: 't-usage', action: 'reset' });
      expect(pane.contextWindow?.usedTokens).toBe(0);
      expect(pane.thread?.lastTokenUsage).toBe('');

      resolvers.shift()!({
        ...thread,
        lastTokenUsage: JSON.stringify({ usedTokens: 95_000, maxTokens: 200_000, contextPercent: 47.5 }),
      });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.contextWindow?.usedTokens).toBe(0);
      expect(pane.thread?.lastTokenUsage).toBe('');

      // 3. Removing the thread releases its revision tracking entry.
      expect(liveUsageSnapshotRevision('t-usage')).toBeGreaterThan(0);
      removeThread('t-usage');
      expect(liveUsageSnapshotRevision('t-usage')).toBe(0);
    } finally {
      removeThread('t-usage');
    }
  });

  it('provider:background_tasks_changed re-lists held remote jobs and hydrates live agents without wiping active ones', async () => {
    await buildPane(makeThread({ id: 't-bg' }), [], 'main');
    const listJobs = setBindingMock('ListThreadRemoteCommands', async () => []);
    const liveState = setBindingMock('GetThreadLiveState', async () => ({
      threadId: 't-bg',
      subagentProgress: [
        {
          threadId: 't-bg',
          itemId: 'agent-active',
          progress: { toolUses: 2, totalTokens: 100 },
          updatedAt: 10,
        },
      ],
      codexAgents: [],
    }));
    applySubagentProgress({
      threadId: 't-bg',
      itemId: 'agent-active',
      progress: { toolUses: 2, totalTokens: 100 },
      updatedAt: 10,
    });
    applySubagentProgress({
      threadId: 't-bg',
      itemId: 'agent-settled',
      progress: { toolUses: 1, totalTokens: 50 },
      updatedAt: 9,
    });
    expect(liveSubagentProgress('t-bg', 'agent-active')).toBeDefined();
    expect(liveSubagentProgress('t-bg', 'agent-settled')).toBeDefined();

    const hold = attachRemoteJobs('t-bg');
    try {
      await vi.waitFor(() => expect(listJobs).toHaveBeenCalledTimes(1));
      applyTransportGap({ channel: 'provider:background_tasks_changed', seq: 6 });
      await vi.waitFor(() => expect(listJobs).toHaveBeenCalledTimes(2));
      await vi.waitFor(() => expect(liveState).toHaveBeenCalled());
      await vi.waitFor(() => expect(liveSubagentProgress('t-bg', 'agent-settled')).toBeUndefined());
      // Active quiet agent survives gap recovery intact.
      expect(liveSubagentProgress('t-bg', 'agent-active')).toBeDefined();
      expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    } finally {
      hold.release();
    }
  });

  it('chatbar:new-thread-defaults recovers updated project drafts while leaving unrelated projects untouched and fencing late replies', async () => {
    const paneA = createThreadPane({ paneId: 'draft-pane-a' });
    paneA.startDraftPlaceholder(
      { id: 'proj-a', path: '/repo-a', name: 'Repo A', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false },
      'chat',
      { provider: 'claude', model: 'claude-sonnet', runtimeMode: 'approval-required', workspacePath: '/repo-a', branch: 'main' },
    );
    const paneB = createThreadPane({ paneId: 'draft-pane-b' });
    paneB.startDraftPlaceholder(
      { id: 'proj-b', path: '/repo-b', name: 'Repo B', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false },
      'chat',
      { provider: 'codex', model: 'gpt-5-codex', runtimeMode: 'full-access', workspacePath: '/repo-b', branch: 'main' },
    );
    registerPaneForTest('draft-pane-a', paneA);
    registerPaneForTest('draft-pane-b', paneB);

    const recoveredDefaults = {
      provider: 'claude',
      model: 'claude-opus-4-6',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'auto',
      branch: 'main',
      workspacePath: '/repo-a',
    };
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async (projectId: string) => {
      if (projectId === 'proj-a') {
        return { projectId: 'proj-a', defaults: recoveredDefaults, revision: 1 };
      }
      return null;
    });

    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
    await vi.waitFor(() => expect(paneA.thread?.model).toBe('claude-opus-4-6'));
    expect(paneA.thread?.runtimeMode).toBe('auto');
    expect(readProjectDefaults).toHaveBeenCalledWith('proj-a');
    expect(readProjectDefaults).toHaveBeenCalledWith('proj-b');
    // Unrelated project B received null from GetProjectNewThreadDefaults and stays untouched.
    expect(paneB.thread?.model).toBe('gpt-5-codex');
    expect(paneB.thread?.runtimeMode).toBe('full-access');
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();

    // Deferred gap reply fenced by a newer live event.
    let resolveDeferredLive!: (val: unknown) => void;
    setBindingMock('GetProjectNewThreadDefaults', (projectId: string) => {
      if (projectId === 'proj-a') {
        return new Promise((resolve) => { resolveDeferredLive = resolve; });
      }
      return Promise.resolve(null);
    });
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
    await vi.waitFor(() => expect(resolveDeferredLive).toBeDefined());
    applyNewThreadDefaults({
      projectId: 'proj-a',
      revision: 3,
      defaults: { ...recoveredDefaults, model: 'claude-live-newest', runtimeMode: 'full-access' },
    });
    resolveDeferredLive({
      projectId: 'proj-a',
      revision: 2,
      defaults: { ...recoveredDefaults, model: 'claude-stale-gap', runtimeMode: 'approval-required' },
    });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(paneA.thread?.model).toBe('claude-live-newest');
    expect(paneA.thread?.runtimeMode).toBe('full-access');

    // Deferred gap reply fenced by a newer local selection write.
    let resolveDeferredLocal!: (val: unknown) => void;
    setBindingMock('GetProjectNewThreadDefaults', (projectId: string) => {
      if (projectId === 'proj-a') {
        return new Promise((resolve) => { resolveDeferredLocal = resolve; });
      }
      return Promise.resolve(null);
    });
    setBindingMock('UpdateNewThreadDefaults', async () => ({
      ...recoveredDefaults,
      model: 'claude-local-pick',
      runtimeMode: 'approval-required',
    }));
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
    await vi.waitFor(() => expect(resolveDeferredLocal).toBeDefined());
    await updatePlaceholderDefaults(paneA, { model: 'claude-local-pick', runtimeMode: 'approval-required' });
    resolveDeferredLocal({
      projectId: 'proj-a',
      revision: 4,
      defaults: { ...recoveredDefaults, model: 'claude-stale-over-local', runtimeMode: 'full-access' },
    });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(paneA.thread?.model).toBe('claude-local-pick');
    expect(paneA.thread?.runtimeMode).toBe('approval-required');
  });

  it('service:update-outcome gap recovers lastOutcome verdict without resurrecting it after a new request', async () => {
    const rollbackVerdict = {
      updateId: 'upd-rb-1',
      outcome: 'rolled-back',
      version: '1.2.0',
      target: '1.3.0',
      reason: 'health check failed',
    };
    const readStatus = setBindingMock('GetServiceUpdateStatus', async () => ({
      supervised: true,
      available: true,
      currentVersion: '1.2.0',
      phase: 'idle',
      lastOutcome: rollbackVerdict,
    }));
    setBindingMock('RequestServiceUpdate', async () => undefined);

    applyTransportGap({ channel: 'service:update-outcome', seq: 1 });
    await vi.waitFor(() => expect(readStatus).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect(machineUpdate(HOME_BACKEND).outcome).toEqual(rollbackVerdict));

    // Starting a new update clears the shown verdict; a later status read still
    // carrying the previous boot's lastOutcome must NOT resurrect it.
    await requestServiceUpdate(HOME_BACKEND, 'v1.4.0');
    expect(machineUpdate(HOME_BACKEND).outcome).toBeNull();
    await loadMachineUpdate(HOME_BACKEND);
    expect(readStatus).toHaveBeenCalledTimes(2);
    expect(machineUpdate(HOME_BACKEND).outcome).toBeNull();
  });

  it('service:update-status push cancelling a gap pull still recovers an unseen rollback verdict', async () => {
    const rollbackVerdict = {
      updateId: 'upd-rb-push',
      outcome: 'rolled-back',
      version: '1.2.0',
      target: '1.3.0',
      reason: 'boot probe failed',
    };
    let resolvePull!: (value: unknown) => void;
    setBindingMock('GetServiceUpdateStatus', () => new Promise((resolve) => {
      resolvePull = resolve;
    }));
    const stop = initServiceUpdates();
    try {
      applyTransportGap({ channel: 'service:update-outcome', seq: 1 });
      await vi.waitFor(() => expect(resolvePull).toBeDefined());

      // Status push arrives before GetServiceUpdateStatus resolves and cancels
      // the in-flight pull; the push itself must reconcile lastOutcome too.
      emitWailsEvent('service:update-status', {
        supervised: true,
        available: true,
        currentVersion: '1.2.0',
        phase: 'idle',
        lastOutcome: rollbackVerdict,
      });
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(rollbackVerdict);

      resolvePull({
        supervised: true,
        available: true,
        currentVersion: '1.2.0',
        phase: 'idle',
        lastOutcome: rollbackVerdict,
      });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(rollbackVerdict);
    } finally {
      stop();
    }
  });

  it('updater:* gap recovers authoritative terminal ready and error phases via GetUpdaterStatus', async () => {
    setBindingMock('CheckForUpdate', async () => ({ supported: true, available: true, currentVersion: '1.0.0', latestVersion: '1.1.0' }));
    let statusAnswer: Record<string, unknown> = { phase: 'ready' };
    const readUpdater = setBindingMock('GetUpdaterStatus', async () => statusAnswer);
    const stop = initUpdates();
    try {
      // Unrelated no-op channels must NOT fall through into GetUpdaterStatus.
      applyTransportGap({ channel: 'system:stats', seq: 1 });
      applyTransportGap({ channel: 'notification:sound', seq: 1 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readUpdater).not.toHaveBeenCalled();

      emitWailsEvent('updater:progress', { written: 512, total: 1024 });
      expect(getUpdateState().phase).toBe('downloading');

      // Overlapping GetUpdaterStatus pulls: an older downloading reply resolving
      // late must NOT overwrite a newer ready reply.
      let resolveOldPull!: (value: unknown) => void;
      let pullCalls = 0;
      setBindingMock('GetUpdaterStatus', () => {
        pullCalls += 1;
        if (pullCalls === 1) {
          return new Promise((resolve) => { resolveOldPull = resolve; });
        }
        return Promise.resolve(statusAnswer);
      });
      applyTransportGap({ channel: 'updater:progress', seq: 2 });
      await vi.waitFor(() => expect(resolveOldPull).toBeDefined());
      applyTransportGap({ channel: 'updater:ready', seq: 1 });
      await vi.waitFor(() => expect(getUpdateState().phase).toBe('ready'));
      resolveOldPull({ phase: 'downloading', written: 512, total: 1024 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(getUpdateState().phase).toBe('ready');

      // Dropped updater:error gap recovers 'error' and message.
      statusAnswer = { phase: 'error', errorStage: 'verify', errorMessage: 'checksum mismatch' };
      applyTransportGap({ channel: 'updater:error', seq: 2 });
      await vi.waitFor(() => expect(getUpdateState().phase).toBe('error'));
      expect(getUpdateState().error).toContain('checksum mismatch');
    } finally {
      stop();
    }
  });

  it('service:update-status idle post-restart recovers new outcome even when requesting is still true', async () => {
    const oldVerdict = { updateId: 'upd-old', outcome: 'committed', version: '1.1.0' };
    const newVerdict = { updateId: 'upd-new', outcome: 'rolled-back', version: '1.1.0', target: '1.2.0', reason: 'smoke failed' };
    setBindingMock('RequestServiceUpdate', async () => undefined);
    const stop = initServiceUpdates();
    try {
      emitWailsEvent('service:update-outcome', oldVerdict);
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(oldVerdict);

      // Start update: clears old outcome, marks upd-old seen, leaves requesting=true.
      await requestServiceUpdate(HOME_BACKEND, 'v1.2.0');
      expect(machineUpdate(HOME_BACKEND).requesting).toBe(true);
      expect(machineUpdate(HOME_BACKEND).outcome).toBeNull();

      // Intermediate pushes & outcome push were missed; first frame after restart
      // is idle status carrying the NEW boot's verdict. Must surface it!
      emitWailsEvent('service:update-status', {
        supervised: true,
        available: true,
        currentVersion: '1.1.0',
        phase: 'idle',
        lastOutcome: newVerdict,
      });
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(newVerdict);
    } finally {
      stop();
    }
  });

  it('chatbar:new-thread-defaults gap during initial draft seeding does not discard the fresh GetThreadDefaults seed', async () => {
    const project = { id: 'proj-seed', path: '/repo-seed', name: 'Repo Seed', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject('proj-seed', HOME_BACKEND);
    let resolveSeed!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      resolveSeed = resolve;
    }));
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: 'proj-seed',
      revision: 1,
      defaults: {
        provider: 'claude',
        model: 'claude-historical',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-seed',
      },
    }));

    const pane = createThreadPane({ paneId: 'draft-seeding-pane' });
    registerPaneForTest('draft-seeding-pane', pane);
    try {
      const opening = openDraftThreadForProject({ projectId: 'proj-seed', targetPane: pane });
      await vi.waitFor(() => expect(resolveSeed).toBeDefined());

      // Gap lands WHILE GetThreadDefaults is still pending. It must defer until
      // the seed lands rather than applying historical rev 1 and bumping
      // switchGeneration (which would discard the rev-2 Codex seed).
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 1 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readProjectDefaults).not.toHaveBeenCalled();

      resolveSeed({
        provider: 'codex',
        model: 'gpt-5-codex',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-seed',
        defaultsRevision: 2,
      });
      await opening;
      // Follow-up resync checks GetProjectNewThreadDefaults (rev 1 <= baseline 2) and keeps Codex.
      await vi.waitFor(() => expect(readProjectDefaults).toHaveBeenCalledTimes(1));
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.thread?.model).toBe('gpt-5-codex');
      expect(pane.thread?.runtimeMode).toBe('full-access');
    } finally {
      removeProjectLocal('proj-seed');
    }
  });

  it('stale superseded draft seed does not clear replacement draft seed guard or queued gap resync', async () => {
    const projA = { id: 'proj-replace-a', path: '/repo-ra', name: 'Repo RA', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const projB = { id: 'proj-replace-b', path: '/repo-rb', name: 'Repo RB', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(projA);
    addProjectLocal(projB);
    noteProject(projA.id, HOME_BACKEND);
    noteProject(projB.id, HOME_BACKEND);

    let resolveSeedA!: (val: unknown) => void;
    let resolveSeedB!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', (args: { projectId: string }) => new Promise((resolve) => {
      if (args.projectId === projA.id) resolveSeedA = resolve;
      else resolveSeedB = resolve;
    }));
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async (projectId: string) => ({
      projectId,
      revision: 1,
      defaults: {
        provider: 'claude',
        model: 'claude-historical',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-rb',
      },
    }));

    const pane = createThreadPane({ paneId: 'draft-replace-pane' });
    registerPaneForTest('draft-replace-pane', pane);
    try {
      const openingA = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeedA).toBeDefined());
      const openingB = openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeedB).toBeDefined());

      // Gap arrives while replacement draft B is seeding; it queues on B.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 1 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readProjectDefaults).not.toHaveBeenCalled();

      // Superseded draft A finishes first; it must NOT clear B's seed guard or
      // drop B's queued gap recovery.
      resolveSeedA({
        provider: 'claude',
        model: 'stale-a-model',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-ra',
        defaultsRevision: 1,
      });
      expect(await openingA).toBeNull();

      // A second gap arriving while B is still seeding must STILL defer.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readProjectDefaults).not.toHaveBeenCalled();

      // Now B finishes seeding at rev 2; its queued gap resync runs and keeps rev 2
      // against historical rev 1 (and would advance if the server held rev 3).
      resolveSeedB({
        provider: 'codex',
        model: 'gpt-5-codex',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-rb',
        defaultsRevision: 2,
      });
      expect(await openingB).toBe(pane);
      await vi.waitFor(() => expect(readProjectDefaults).toHaveBeenCalledWith(projB.id));
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.thread?.model).toBe('gpt-5-codex');
      expect(pane.thread?.runtimeMode).toBe('full-access');
    } finally {
      removeProjectLocal(projA.id);
      removeProjectLocal(projB.id);
    }
  });

  it('live defaults update during initial seeding still runs queued gap recovery when seed settles', async () => {
    const project = { id: 'proj-live-gap', path: '/repo-lg', name: 'Repo LG', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    let resolveSeed!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      resolveSeed = resolve;
    }));
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: project.id,
      revision: 3,
      defaults: {
        provider: 'codex',
        model: 'gpt-5-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-lg',
      },
    }));

    const pane = createThreadPane({ paneId: 'draft-live-gap-pane' });
    registerPaneForTest('draft-live-gap-pane', pane);
    try {
      const opening = openDraftThreadForProject({ projectId: project.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeed).toBeDefined());

      // Live rev 2 lands during seeding (buffered until seed settles) and rev 3 gaps.
      applyNewThreadDefaults({
        projectId: project.id,
        revision: 2,
        defaults: {
          provider: 'claude',
          model: 'claude-rev2',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'auto',
          branch: 'main',
          workspacePath: '/repo-lg',
        },
      });

      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readProjectDefaults).not.toHaveBeenCalled();

      // Older rev-1 seed returns; buffered rev 2 drains over it, and the queued
      // gap recovery runs and advances the pane to rev 3.
      resolveSeed({
        provider: 'claude',
        model: 'claude-rev1',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-lg',
        defaultsRevision: 1,
      });
      await opening;
      await vi.waitFor(() => expect(pane.thread?.model).toBe('gpt-5-rev3'));
      expect(pane.thread?.runtimeMode).toBe('full-access');
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('discarded rev-3 seed after user edit does not mark rev 3 as applied before queued gap recovery runs', async () => {
    const project = { id: 'proj-live-gap-rev3', path: '/repo-lg3', name: 'Repo LG3', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    let resolveSeed!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      resolveSeed = resolve;
    }));
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: project.id,
      revision: 3,
      defaults: {
        provider: 'codex',
        model: 'gpt-5-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-lg3',
      },
    }));

    const pane = createThreadPane({ paneId: 'draft-live-gap-rev3-pane' });
    registerPaneForTest('draft-live-gap-rev3-pane', pane);
    try {
      const opening = openDraftThreadForProject({ projectId: project.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeed).toBeDefined());

      // Live rev 2 lands, the user picks a worktree (so the initial seed will
      // be discarded), and then rev 3 gaps.
      applyNewThreadDefaults({
        projectId: project.id,
        revision: 2,
        defaults: {
          provider: 'claude',
          model: 'claude-rev2',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'auto',
          branch: 'main',
          workspacePath: '/repo-lg3',
        },
      });
      pane.applyDraftPlaceholderWorkspace({ workspacePath: '/repo-lg3-wt', worktreePath: '/repo-lg3-wt', branch: 'feat' });

      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readProjectDefaults).not.toHaveBeenCalled();

      // GetThreadDefaults read rev 3 on the backend, but its payload is
      // discarded because of the user edit; it records only baseline 3-1=2 so
      // historical rev 2 is rejected while the queued gap read at rev 3 still
      // applies and preserves the user's worktree and branch.
      resolveSeed({
        provider: 'codex',
        model: 'gpt-5-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-lg3',
        defaultsRevision: 3,
      });
      expect(await opening).toBe(pane);
      await vi.waitFor(() => expect(pane.thread?.model).toBe('gpt-5-rev3'));
      expect(pane.thread?.runtimeMode).toBe('full-access');
      expect(pane.thread?.workspacePath).toBe('/repo-lg3-wt');
      expect(pane.thread?.branch).toBe('feat');
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('delayed live rev-2 event during seeding does not override a newer rev-3 seed even with zero packet loss', async () => {
    const project = { id: 'proj-delayed-live', path: '/repo-dl', name: 'Repo DL', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    let resolveSeed!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      resolveSeed = resolve;
    }));
    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: project.id,
      revision: 2,
      defaults: {
        provider: 'claude',
        model: 'claude-rev2',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-dl',
      },
    }));

    const pane = createThreadPane({ paneId: 'draft-delayed-live-pane' });
    registerPaneForTest('draft-delayed-live-pane', pane);
    try {
      const opening = openDraftThreadForProject({ projectId: project.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeed).toBeDefined());

      // Project A's delayed rev-2 event arrives while the fresh draft's rev-3
      // seed (reflecting project B's newer Codex write) is pending. NO gap occurs.
      applyNewThreadDefaults({
        projectId: project.id,
        revision: 2,
        defaults: {
          provider: 'claude',
          model: 'claude-rev2',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: '/repo-dl',
        },
      });
      // Buffered until the seed establishes its baseline revision (no flash to rev 2).
      expect(pane.thread?.model).toBe('');

      resolveSeed({
        provider: 'codex',
        model: 'gpt-5-codex-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-dl',
        defaultsRevision: 3,
      });
      expect(await opening).toBe(pane);
      expect(pane.thread?.model).toBe('gpt-5-codex-rev3');
      expect(pane.thread?.runtimeMode).toBe('full-access');

      // Even a subsequent gap returning project A's historical rev 2 keeps rev 3.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await new Promise((resolve) => setTimeout(resolve, 15));
      expect(pane.thread?.model).toBe('gpt-5-codex-rev3');
      expect(pane.thread?.runtimeMode).toBe('full-access');
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('local picker write echo before RPC reply is not overwritten by a higher-revision machine-wide seed', async () => {
    const project = { id: 'proj-picker-echo', path: '/repo-pe', name: 'Repo PE', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    let resolveSeed!: (val: unknown) => void;
    let resolveLocalWrite!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      resolveSeed = resolve;
    }));
    setBindingMock('UpdateNewThreadDefaults', () => new Promise((resolve) => {
      resolveLocalWrite = resolve;
    }));

    const pane = createThreadPane({ paneId: 'draft-picker-echo-pane' });
    registerPaneForTest('draft-picker-echo-pane', pane);
    try {
      const opening = openDraftThreadForProject({ projectId: project.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeed).toBeDefined());

      // User explicitly picks a model/runtime mode via the picker while the
      // initial seed is still pending.
      const localWrite = updatePlaceholderDefaults(pane, {
        provider: 'claude',
        model: 'user-picked-claude',
        runtimeMode: 'approval-required',
      });
      await vi.waitFor(() => expect(resolveLocalWrite).toBeDefined());

      // Transport delivers the local write's own echo (rev 4) BEFORE the RPC
      // reply returns, while a higher-revision seed (rev 5, from another
      // project) resolves next.
      applyNewThreadDefaults({
        projectId: project.id,
        revision: 4,
        defaults: {
          provider: 'claude',
          model: 'user-picked-claude',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: '/repo-pe',
        },
      });

      resolveSeed({
        provider: 'codex',
        model: 'other-project-rev5',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-pe',
        defaultsRevision: 5,
      });
      expect(await opening).toBe(pane);

      resolveLocalWrite({
        provider: 'claude',
        model: 'user-picked-claude',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-pe',
        defaultsRevision: 4,
      });
      await localWrite;

      expect(pane.thread?.model).toBe('user-picked-claude');
      expect(pane.thread?.runtimeMode).toBe('approval-required');
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('mode-only edit during seeding preserves carried settings against a historical project gap', async () => {
    const projB = { id: 'proj-mode-b', path: '/repo-mb', name: 'Repo MB', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const projA = { id: 'proj-mode-a', path: '/repo-ma', name: 'Repo MA', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(projB);
    addProjectLocal(projA);
    noteProject(projB.id, HOME_BACKEND);
    noteProject(projA.id, HOME_BACKEND);

    let resolveSeedA!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', (args: { projectId: string }) => {
      if (args.projectId === projB.id) {
        return Promise.resolve({
          provider: 'codex',
          model: 'gpt-5-carried',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'main',
          workspacePath: '/repo-mb',
          defaultsRevision: 3,
        });
      }
      return new Promise((resolve) => {
        resolveSeedA = resolve;
      });
    });
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: projA.id,
      revision: 1,
      defaults: {
        provider: 'claude',
        model: 'claude-historical-rev1',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-ma',
      },
    }));

    const pane = createThreadPane({ paneId: 'draft-mode-edit-pane' });
    registerPaneForTest('draft-mode-edit-pane', pane);
    try {
      // Seed draft on B first so opening draft on A carries gpt-5-carried locally.
      await openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
      expect(pane.thread?.model).toBe('gpt-5-carried');

      const openingA = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeedA).toBeDefined());
      expect(pane.thread?.model).toBe('gpt-5-carried');

      // Mode-only edit while A's rev-3 seed is pending + unrelated gap queued.
      pane.setDraftPlaceholderMode('plan');
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(readProjectDefaults).not.toHaveBeenCalled();

      resolveSeedA({
        provider: 'codex',
        model: 'gpt-5-carried',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-ma',
        defaultsRevision: 3,
      });
      expect(await openingA).toBe(pane);
      await vi.waitFor(() => expect(readProjectDefaults).toHaveBeenCalledTimes(1));
      await new Promise((resolve) => setTimeout(resolve, 10));

      expect(pane.thread?.mode).toBe('plan');
      expect(pane.thread?.model).toBe('gpt-5-carried');
      expect(pane.thread?.runtimeMode).toBe('full-access');
    } finally {
      removeProjectLocal(projB.id);
      removeProjectLocal(projA.id);
    }
  });

  it('switchDraftProject returns true and reconciles historical vs newer destination pushes cleanly', async () => {
    const src = { id: 'proj-sw-src', path: '/repo-sw-src', name: 'Src', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const dstHist = { id: 'proj-sw-hist', path: '/repo-sw-hist', name: 'Dst Hist', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    const dstNew = { id: 'proj-sw-new', path: '/repo-sw-new', name: 'Dst New', sortPosition: 2, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(src);
    addProjectLocal(dstHist);
    addProjectLocal(dstNew);
    noteProject(src.id, HOME_BACKEND);
    noteProject(dstHist.id, HOME_BACKEND);
    noteProject(dstNew.id, HOME_BACKEND);

    const pane = createThreadPane({ paneId: 'draft-switch-push-pane' });
    registerPaneForTest('draft-switch-push-pane', pane);
    try {
      setBindingMock('GetThreadDefaults', async () => ({
        provider: 'claude',
        model: 'claude-carried',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-sw-src',
        defaultsRevision: 1,
      }));
      await openDraftThreadForProject({ projectId: src.id, targetPane: pane });
      expect(pane.thread?.model).toBe('claude-carried');

      // 1. Historical rev-2 destination push during switch to baseline rev 3:
      // switchDraftProject MUST return true AND preserve carried selection.
      let resolveHist!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
        resolveHist = resolve;
      }));
      const switchHist = switchDraftProject(pane, dstHist);
      await vi.waitFor(() => expect(resolveHist).toBeDefined());

      applyNewThreadDefaults({
        projectId: dstHist.id,
        revision: 2,
        defaults: {
          provider: 'codex',
          model: 'historical-dest-rev2',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'stale-branch',
          workspacePath: '/repo-sw-hist',
        },
      });
      resolveHist({
        provider: 'codex',
        model: 'dest-seed-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'dst-main',
        workspacePath: '/repo-sw-hist',
        defaultsRevision: 3,
      });
      expect(await switchHist).toBe(true);
      expect(pane.thread?.projectId).toBe(dstHist.id);
      expect(pane.thread?.model).toBe('claude-carried');
      expect(pane.thread?.branch).toBe('dst-main');

      // 2. Genuinely newer rev-4 destination push during switch to baseline rev 3:
      // switchDraftProject MUST still return true (so pickers update backend state)
      // AND apply the newer rev-4 defaults.
      let resolveNew!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
        resolveNew = resolve;
      }));
      const switchNew = switchDraftProject(pane, dstNew);
      await vi.waitFor(() => expect(resolveNew).toBeDefined());

      applyNewThreadDefaults({
        projectId: dstNew.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'newer-dest-rev4',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'dst-new-branch',
          workspacePath: '/repo-sw-new',
        },
      });
      resolveNew({
        provider: 'codex',
        model: 'dest-seed-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'dst-new-branch',
        workspacePath: '/repo-sw-new',
        defaultsRevision: 3,
      });
      expect(await switchNew).toBe(true);
      expect(pane.thread?.projectId).toBe(dstNew.id);
      expect(pane.thread?.model).toBe('newer-dest-rev4');
      expect(pane.thread?.runtimeMode).toBe('full-access');
    } finally {
      removeProjectLocal(src.id);
      removeProjectLocal(dstHist.id);
      removeProjectLocal(dstNew.id);
    }
  });

  it('materializing a seeding draft settles live updates, standalone gaps, and cold-client historical pushes before CreateThread', async () => {
    const projB = { id: 'proj-mat-b', path: '/repo-mat-b', name: 'Mat B', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const projA = { id: 'proj-mat-a', path: '/repo-mat-a', name: 'Mat A', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(projB);
    addProjectLocal(projA);
    noteProject(projB.id, HOME_BACKEND);
    noteProject(projA.id, HOME_BACKEND);

    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: `real-thread-${createdCalls.length}`,
        projectId: String(opts.projectId),
        projectPath: projA.path,
        workspacePath: projA.path,
        provider: (opts.provider as 'codex' | 'claude') ?? 'codex',
        model: String(opts.model ?? ''),
        runtimeMode: opts.runtimeMode as 'full-access' | 'approval-required',
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'draft-materialize-live-pane' });
    registerPaneForTest('draft-materialize-live-pane', pane);
    try {
      // Case 1: Cold client (maxObservedRev === 0) with a held rev-3 seed and
      // a delayed historical rev-2 event. Typing before the seed settles must
      // wait for the authoritative seed and reject rev 2 rather than passing
      // rev 2's approval-required to CreateThread.
      let resolveColdSeed!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
        resolveColdSeed = resolve;
      }));
      const openingCold = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveColdSeed).toBeDefined());
      applyNewThreadDefaults({
        projectId: projA.id,
        revision: 2,
        defaults: {
          provider: 'claude',
          model: 'historical-rev2',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: projA.path,
        },
      });
      const matCold = pane.ensureMaterializedThread();
      // CreateThread must not freeze stale/unverified arguments yet.
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(createdCalls).toHaveLength(0);

      resolveColdSeed({
        provider: 'codex',
        model: 'gpt-5-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: projA.path,
        defaultsRevision: 3,
      });
      expect(await matCold).toBe('real-thread-1');
      await openingCold;
      expect(createdCalls[0]).toMatchObject({
        projectId: projA.id,
        provider: 'codex',
        model: 'gpt-5-rev3',
        runtimeMode: 'full-access',
      });

      // Case 2: Carried full-access draft + standalone gap marker (no payload)
      // while seed is held -> typing must await seed + gap recovery and pass
      // the recovered rev-4 approval-required settings to CreateThread.
      let resolveGapSeed!: (val: unknown) => void;
      let resolveGapRead!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', (args: { projectId: string }) => {
        if (args.projectId === projB.id) {
          return Promise.resolve({
            provider: 'codex',
            model: 'gpt-5-carried',
            reasoningEffort: 'high',
            fastMode: false,
            contextWindow: 0,
            runtimeMode: 'full-access',
            branch: 'main',
            workspacePath: projB.path,
            defaultsRevision: 3,
          });
        }
        return new Promise((resolve) => {
          resolveGapSeed = resolve;
        });
      });
      setBindingMock('GetProjectNewThreadDefaults', () => new Promise((resolve) => {
        resolveGapRead = resolve;
      }));

      await openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
      expect(pane.thread?.runtimeMode).toBe('full-access');

      const openingGap = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveGapSeed).toBeDefined());

      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      const matGap = pane.ensureMaterializedThread();
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(createdCalls).toHaveLength(1);

      resolveGapSeed({
        provider: 'codex',
        model: 'gpt-5-carried',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: projA.path,
        defaultsRevision: 3,
      });
      await vi.waitFor(() => expect(resolveGapRead).toBeDefined());
      // Still waiting on the gap-recovery read before calling CreateThread.
      expect(createdCalls).toHaveLength(1);

      resolveGapRead({
        projectId: projA.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-gap-rev4',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: projA.path,
        },
      });
      expect(await matGap).toBe('real-thread-2');
      await openingGap;
      expect(createdCalls[1]).toMatchObject({
        projectId: projA.id,
        provider: 'codex',
        model: 'gpt-5-gap-rev4',
        runtimeMode: 'approval-required',
      });

      // Case 3: Genuinely newer live rev-5 update during held rev-4 seed ->
      // typing awaits seed, applies rev 5, and passes rev-5 args to CreateThread.
      let resolveLiveSeed!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
        resolveLiveSeed = resolve;
      }));
      const openingLive = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveLiveSeed).toBeDefined());
      applyNewThreadDefaults({
        projectId: projA.id,
        revision: 5,
        defaults: {
          provider: 'claude',
          model: 'claude-rev5',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: projA.path,
        },
      });
      const matLive = pane.ensureMaterializedThread();
      resolveLiveSeed({
        provider: 'codex',
        model: 'gpt-5-rev4',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: projA.path,
        defaultsRevision: 4,
      });
      expect(await matLive).toBe('real-thread-3');
      await openingLive;
      expect(createdCalls[2]).toMatchObject({
        projectId: projA.id,
        provider: 'claude',
        model: 'claude-rev5',
        runtimeMode: 'approval-required',
      });
    } finally {
      removeProjectLocal(projB.id);
      removeProjectLocal(projA.id);
    }
  });

  it('late GetThreadDefaults does not revert an explicit same-workspace branch checkout before CreateThread', async () => {
    const project = { id: 'proj-branch-co', path: '/repo-bco', name: 'Repo BCO', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    let resolveSeed!: (val: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      resolveSeed = resolve;
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: 'real-branch-thread',
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        branch: String(opts.branch ?? ''),
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'draft-branch-co-pane' });
    registerPaneForTest('draft-branch-co-pane', pane);
    try {
      const opening = openDraftThreadForProject({ projectId: project.id, targetPane: pane });
      await vi.waitFor(() => expect(resolveSeed).toBeDefined());

      // Branch checkout completes in the SAME directory while seed reporting
      // root branch 'main' is still pending.
      pane.applyDraftPlaceholderWorkspace({
        workspacePath: project.path,
        worktreePath: '',
        branch: 'feature',
      });
      expect(pane.thread?.branch).toBe('feature');

      resolveSeed({
        provider: 'codex',
        model: 'gpt-5-codex',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: project.path,
        defaultsRevision: 2,
      });
      await opening;

      expect(pane.thread?.model).toBe('gpt-5-codex');
      expect(pane.thread?.branch).toBe('feature');

      await pane.ensureMaterializedThread();
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        model: 'gpt-5-codex',
        branch: 'feature',
      });
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('rejected local picker write preserves pending seed and buffered live event on every seeding pane', async () => {
    const project = { id: 'proj-reject-picker', path: '/repo-rp', name: 'Repo RP', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    const seedResolvers: Array<(val: unknown) => void> = [];
    setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
      seedResolvers.push(resolve);
    }));
    let rejectLocalWrite!: (err: Error) => void;
    setBindingMock('UpdateNewThreadDefaults', () => new Promise((_resolve, reject) => {
      rejectLocalWrite = reject;
    }));

    const pane1 = createThreadPane({ paneId: 'draft-reject-1' });
    const pane2 = createThreadPane({ paneId: 'draft-reject-2' });
    registerPaneForTest('draft-reject-1', pane1);
    registerPaneForTest('draft-reject-2', pane2);
    try {
      const open1 = openDraftThreadForProject({ projectId: project.id, targetPane: pane1 });
      const open2 = openDraftThreadForProject({ projectId: project.id, targetPane: pane2 });
      await vi.waitFor(() => expect(seedResolvers).toHaveLength(2));

      // Start a picker write on pane1 that will fail, receive a valid live rev 4
      // update from another client, then settle both seeds BEFORE the rejection.
      const failingWrite = updatePlaceholderDefaults(pane1, {
        provider: 'claude',
        model: 'rejected-choice',
        runtimeMode: 'approval-required',
      });
      await vi.waitFor(() => expect(rejectLocalWrite).toBeDefined());

      applyNewThreadDefaults({
        projectId: project.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'live-rev4-model',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      });

      const seedPayload = {
        provider: 'codex',
        model: 'seed-rev3-model',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: project.path,
        defaultsRevision: 3,
      };
      seedResolvers[0](seedPayload);
      seedResolvers[1](seedPayload);
      await Promise.all([open1, open2]);

      rejectLocalWrite(new Error('server rejected write'));
      await expect(failingWrite).rejects.toThrow('server rejected write');

      // Both seeding panes must reconcile the parked seed AND buffered rev 4.
      expect(pane1.thread?.model).toBe('live-rev4-model');
      expect(pane1.thread?.runtimeMode).toBe('approval-required');
      expect(pane2.thread?.model).toBe('live-rev4-model');
      expect(pane2.thread?.runtimeMode).toBe('approval-required');
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('switchDraftProject completes the move and retains the observed revision floor when destination GetThreadDefaults rejects', async () => {
    const src = { id: 'proj-sw-err-src', path: '/repo-swe-src', name: 'Src', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const dst = { id: 'proj-sw-err-dst', path: '/repo-swe-dst', name: 'Dst', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(src);
    addProjectLocal(dst);
    noteProject(src.id, HOME_BACKEND);
    noteProject(dst.id, HOME_BACKEND);

    const pane = createThreadPane({ paneId: 'draft-switch-err-pane' });
    registerPaneForTest('draft-switch-err-pane', pane);
    try {
      setBindingMock('GetThreadDefaults', async () => ({
        provider: 'claude',
        model: 'claude-carried',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: src.path,
        defaultsRevision: 3,
      }));
      await openDraftThreadForProject({ projectId: src.id, targetPane: pane });

      let rejectDstSeed!: (err: Error) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((_resolve, reject) => {
        rejectDstSeed = reject;
      }));
      const readDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
        projectId: dst.id,
        revision: 1,
        defaults: {
          provider: 'codex',
          model: 'historical-dst-rev1',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'main',
          workspacePath: dst.path,
        },
      }));

      // The placeholder moves to dst with carried settings; a gap queues while
      // the destination seed is pending and then the seed rejects.
      const switching = switchDraftProject(pane, dst);
      await vi.waitFor(() => expect(rejectDstSeed).toBeDefined());
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 5 });

      rejectDstSeed(new Error('destination defaults timed out'));
      await expect(switching).resolves.toBe(true);
      await vi.waitFor(() => expect(readDefaults).toHaveBeenCalledTimes(1));
      await new Promise((resolve) => setTimeout(resolve, 10));

      // The previously observed rev-3 floor must reject historical rev 1 both
      // for the gap queued during the failed seed AND for a later gap.
      expect(pane.thread?.projectId).toBe(dst.id);
      expect(pane.thread?.model).toBe('claude-carried');
      expect(pane.thread?.runtimeMode).toBe('approval-required');

      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 6 });
      await vi.waitFor(() => expect(readDefaults).toHaveBeenCalledTimes(2));
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.thread?.model).toBe('claude-carried');
      expect(pane.thread?.runtimeMode).toBe('approval-required');
    } finally {
      removeProjectLocal(src.id);
      removeProjectLocal(dst.id);
    }
  });

  it('equal-revision historical project snapshot after mode toggle on carried switch does not replace carried settings', async () => {
    const src = { id: 'proj-eq-src', path: '/repo-eq-src', name: 'Eq Src', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const dst3 = { id: 'proj-eq-dst3', path: '/repo-eq-dst3', name: 'Eq Dst 3', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    const dst1 = { id: 'proj-eq-dst1', path: '/repo-eq-dst1', name: 'Eq Dst 1', sortPosition: 2, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(src);
    addProjectLocal(dst3);
    addProjectLocal(dst1);
    noteProject(src.id, HOME_BACKEND);
    noteProject(dst3.id, HOME_BACKEND);
    noteProject(dst1.id, HOME_BACKEND);

    const pane = createThreadPane({ paneId: 'draft-eq-hist-pane' });
    registerPaneForTest('draft-eq-hist-pane', pane);
    try {
      setBindingMock('GetThreadDefaults', async () => ({
        provider: 'claude',
        model: 'claude-carried',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: src.path,
        defaultsRevision: 2,
      }));
      await openDraftThreadForProject({ projectId: src.id, targetPane: pane });

      // Case A: destination project's existing historical revision IS 3, equal
      // to GetThreadDefaults's defaultsRevision 3. Mode toggle + unrelated gap
      // must keep carried settings AND plan mode.
      let resolveDst3!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
        resolveDst3 = resolve;
      }));
      const readDefaults = setBindingMock('GetProjectNewThreadDefaults', async (projectId: string) => ({
        projectId,
        revision: projectId === dst3.id ? 3 : 1,
        defaults: {
          provider: 'codex',
          model: 'historical-equal-rev',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'main',
          workspacePath: projectId === dst3.id ? dst3.path : dst1.path,
        },
      }));

      const sw3 = switchDraftProject(pane, dst3);
      await vi.waitFor(() => expect(resolveDst3).toBeDefined());
      pane.setDraftPlaceholderMode('plan');
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 10 });
      resolveDst3({
        provider: 'codex',
        model: 'historical-equal-rev',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'dst3-main',
        workspacePath: dst3.path,
        defaultsRevision: 3,
      });
      await expect(sw3).resolves.toBe(true);
      await vi.waitFor(() => expect(readDefaults).toHaveBeenCalledWith(dst3.id));
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.thread?.mode).toBe('plan');
      expect(pane.thread?.model).toBe('claude-carried');
      expect(pane.thread?.runtimeMode).toBe('approval-required');
      expect(pane.thread?.branch).toBe('dst3-main');

      // Case B: same check at revision 1 (baseline 1 rejects equal historical rev 1).
      let resolveDst1!: (val: unknown) => void;
      setBindingMock('GetThreadDefaults', () => new Promise((resolve) => {
        resolveDst1 = resolve;
      }));
      const sw1 = switchDraftProject(pane, dst1);
      await vi.waitFor(() => expect(resolveDst1).toBeDefined());
      pane.setDraftPlaceholderMode('chat');
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 11 });
      resolveDst1({
        provider: 'codex',
        model: 'historical-equal-rev',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'dst1-main',
        workspacePath: dst1.path,
        defaultsRevision: 1,
      });
      await expect(sw1).resolves.toBe(true);
      await vi.waitFor(() => expect(readDefaults).toHaveBeenCalledWith(dst1.id));
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(pane.thread?.mode).toBe('chat');
      expect(pane.thread?.model).toBe('claude-carried');
      expect(pane.thread?.runtimeMode).toBe('approval-required');
      expect(pane.thread?.branch).toBe('dst1-main');
    } finally {
      removeProjectLocal(src.id);
      removeProjectLocal(dst3.id);
      removeProjectLocal(dst1.id);
    }
  });

  it('already-seeded draft awaits an in-flight local picker write from another pane before CreateThread', async () => {
    const project = { id: 'proj-seeded-write', path: '/repo-sw', name: 'Repo SW', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-codex',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));
    let resolveLocalWrite!: (val: unknown) => void;
    setBindingMock('UpdateNewThreadDefaults', () => new Promise((resolve) => {
      resolveLocalWrite = resolve;
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: 'created-after-picker',
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
        isDraft: true,
      });
    });

    const paneA = createThreadPane({ paneId: 'seeded-write-a' });
    const paneB = createThreadPane({ paneId: 'seeded-write-b' });
    registerPaneForTest('seeded-write-a', paneA);
    registerPaneForTest('seeded-write-b', paneB);
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: paneA });
      await openDraftThreadForProject({ projectId: project.id, targetPane: paneB });
      expect(paneB.thread?.runtimeMode).toBe('full-access');

      const writing = updatePlaceholderDefaults(paneA, { runtimeMode: 'approval-required' });
      await vi.waitFor(() => expect(resolveLocalWrite).toBeDefined());

      // Typing in pane B before pane A's write resolves must wait for the write.
      const matB = paneB.ensureMaterializedThread();
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(createdCalls).toHaveLength(0);

      resolveLocalWrite({
        provider: 'codex',
        model: 'gpt-5-codex',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: project.path,
        defaultsRevision: 3,
      });
      await writing;
      expect(await matB).toBe('created-after-picker');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        runtimeMode: 'approval-required',
      });
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('rejected picker write does not discard a successful revisioned gap recovery on a seeded pane', async () => {
    const project = { id: 'proj-rej-gap', path: '/repo-rg', name: 'Repo RG', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-old',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));
    let resolveGapRead!: (val: unknown) => void;
    setBindingMock('GetProjectNewThreadDefaults', () => new Promise((resolve) => {
      resolveGapRead = resolve;
    }));
    let rejectWrite!: (err: Error) => void;
    setBindingMock('UpdateNewThreadDefaults', () => new Promise((_resolve, reject) => {
      rejectWrite = reject;
    }));

    const pane = createThreadPane({ paneId: 'seeded-rej-gap-pane' });
    registerPaneForTest('seeded-rej-gap-pane', pane);
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: pane });

      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await vi.waitFor(() => expect(resolveGapRead).toBeDefined());

      const failingWrite = updatePlaceholderDefaults(pane, { model: 'rejected-model' });
      await vi.waitFor(() => expect(rejectWrite).toBeDefined());
      rejectWrite(new Error('write rejected'));
      await expect(failingWrite).rejects.toThrow('write rejected');

      resolveGapRead({
        projectId: project.id,
        revision: 3,
        defaults: {
          provider: 'claude',
          model: 'recovered-rev3',
          reasoningEffort: '',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      await vi.waitFor(() => expect(pane.thread?.model).toBe('recovered-rev3'));
      expect(pane.thread?.runtimeMode).toBe('approval-required');
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('failed gap read surfaces an error instead of creating with stale settings and retries on the next attempt', async () => {
    const project = { id: 'proj-gap-err', path: '/repo-ge', name: 'Repo GE', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-stale',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));
    let rejectGapRead!: (err: Error) => void;
    setBindingMock('GetProjectNewThreadDefaults', () => new Promise((_resolve, reject) => {
      rejectGapRead = reject;
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: 'created-after-retry',
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'gap-err-retry-pane' });
    registerPaneForTest('gap-err-retry-pane', pane);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const errLog = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: pane });

      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await vi.waitFor(() => expect(rejectGapRead).toBeDefined());

      const firstAttempt = pane.ensureMaterializedThread();
      rejectGapRead(new Error('transient store failure'));
      expect(await firstAttempt).toBeNull();
      expect(createdCalls).toHaveLength(0);
      expect(pane.hasDraftPlaceholder).toBe(true);
      expect(pane.generalError).toContain('transient store failure');

      // Retry: fresh GetProjectNewThreadDefaults succeeds with rev 3 -> CreateThread gets approval-required.
      setBindingMock('GetProjectNewThreadDefaults', async () => ({
        projectId: project.id,
        revision: 3,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-recovered',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      }));
      expect(await pane.ensureMaterializedThread()).toBe('created-after-retry');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        model: 'gpt-5-recovered',
        runtimeMode: 'approval-required',
      });
    } finally {
      warn.mockRestore();
      errLog.mockRestore();
      removeProjectLocal(project.id);
    }
  });

  it('replacing a draft interrupts its pending project-read wait so the replacement draft materializes cleanly', async () => {
    const projA = { id: 'proj-rep-wait-a', path: '/repo-rwa', name: 'RWA', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const projB = { id: 'proj-rep-wait-b', path: '/repo-rwb', name: 'RWB', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(projA);
    addProjectLocal(projB);
    noteProject(projA.id, HOME_BACKEND);
    noteProject(projB.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async (args: { projectId: string }) => ({
      provider: 'codex',
      model: args.projectId === projA.id ? 'model-a' : 'model-b',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: args.projectId === projA.id ? projA.path : projB.path,
      defaultsRevision: 2,
    }));
    let resolveGapA!: (val: unknown) => void;
    setBindingMock('GetProjectNewThreadDefaults', (projectId: string) => {
      if (projectId === projA.id) {
        return new Promise((resolve) => {
          resolveGapA = resolve;
        });
      }
      return Promise.resolve(null);
    });
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: `created-${opts.projectId}`,
        projectId: String(opts.projectId),
        projectPath: projB.path,
        workspacePath: projB.path,
        model: String(opts.model ?? ''),
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'replace-wait-pane' });
    registerPaneForTest('replace-wait-pane', pane);
    try {
      await openDraftThreadForProject({ projectId: projA.id, targetPane: pane });

      // Hold project A's gap read and begin materialization in A.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await vi.waitFor(() => expect(resolveGapA).toBeDefined());
      const matA = pane.ensureMaterializedThread();

      // Replace A with B in the same pane while A's gap read is still held.
      await openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
      expect(await matA).toBeNull();

      // B must start its own materialization immediately without inheriting A's wait.
      expect(await pane.ensureMaterializedThread()).toBe(`created-${projB.id}`);
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: projB.id,
        model: 'model-b',
      });

      resolveGapA(null);
    } finally {
      removeProjectLocal(projA.id);
      removeProjectLocal(projB.id);
    }
  });

  it('revisioned local write reply at rev 3 does not suppress a newer rev-4 gap snapshot', async () => {
    const project = { id: 'proj-rev3-vs-rev4', path: '/repo-r34', name: 'R34', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-init',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));
    let resolveWrite!: (val: unknown) => void;
    setBindingMock('UpdateNewThreadDefaults', () => new Promise((resolve) => {
      resolveWrite = resolve;
    }));
    let resolveGap!: (val: unknown) => void;
    setBindingMock('GetProjectNewThreadDefaults', () => new Promise((resolve) => {
      resolveGap = resolve;
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: 'created-rev4',
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'rev3-vs-rev4-pane' });
    registerPaneForTest('rev3-vs-rev4-pane', pane);
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: pane });

      // Start picker write (will return rev 3 full-access) and gap read (will return rev 4 approval-required).
      const writing = updatePlaceholderDefaults(pane, { model: 'gpt-5-local-rev3', runtimeMode: 'full-access' });
      await vi.waitFor(() => expect(resolveWrite).toBeDefined());
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await vi.waitFor(() => expect(resolveGap).toBeDefined());

      const mat = pane.ensureMaterializedThread();

      // Local write reply rev 3 lands first, then gap snapshot rev 4 lands.
      resolveWrite({
        provider: 'codex',
        model: 'gpt-5-local-rev3',
        reasoningEffort: 'high',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: project.path,
        defaultsRevision: 3,
      });
      await writing;

      resolveGap({
        projectId: project.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-gap-rev4',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      expect(await mat).toBe('created-rev4');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        model: 'gpt-5-gap-rev4',
        runtimeMode: 'approval-required',
      });
    } finally {
      removeProjectLocal(project.id);
    }
  });

  it('overlapping gap reads preserve newer gap failure against older success and vice versa', async () => {
    const project = { id: 'proj-overlap-gaps', path: '/repo-og', name: 'OG', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-init',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));

    const gapHandlers: Array<{ resolve: (v: unknown) => void; reject: (e: Error) => void }> = [];
    setBindingMock('GetProjectNewThreadDefaults', () => new Promise((resolve, reject) => {
      gapHandlers.push({ resolve, reject });
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: `created-og-${createdCalls.length}`,
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'overlap-gaps-pane' });
    registerPaneForTest('overlap-gaps-pane', pane);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const errLog = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: pane });

      // Case 1: Gap A and Gap B overlap; newer Gap B fails, then older Gap A
      // succeeds with pre-change rev 2. A must NOT clear B's failure.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(2));

      const mat1 = pane.ensureMaterializedThread();
      gapHandlers[1].reject(new Error('gap B failed'));
      gapHandlers[0].resolve({
        projectId: project.id,
        revision: 2,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-init',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      expect(await mat1).toBeNull();
      expect(createdCalls).toHaveLength(0);
      expect(pane.generalError).toContain('gap B failed');

      // Case 2: Retry fires Gap C (and suppose another overlap Gap D succeeds
      // while Gap C fails); older failure C must NOT re-arm after newer success D.
      const mat2 = pane.ensureMaterializedThread();
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(3));
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 5 });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(4));

      gapHandlers[3].resolve({
        projectId: project.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-rev4',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      gapHandlers[2].reject(new Error('stale gap C failed'));
      expect(await mat2).toBe('created-og-1');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        model: 'gpt-5-rev4',
        runtimeMode: 'approval-required',
      });
      expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
    } finally {
      warn.mockRestore();
      errLog.mockRestore();
      removeProjectLocal(project.id);
    }
  });

  it('retry succeeding after a newer overlapping gap failed still blocks CreateThread and delayed live rev-3 does not clear a failed rev-4 gap', async () => {
    const project = { id: 'proj-retry-newer-fail', path: '/repo-rnf', name: 'RNF', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-rev2',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));
    const gapHandlers: Array<{ resolve: (v: unknown) => void; reject: (e: Error) => void }> = [];
    setBindingMock('GetProjectNewThreadDefaults', () => new Promise((resolve, reject) => {
      gapHandlers.push({ resolve, reject });
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: 'created-rnf',
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'retry-newer-fail-pane' });
    registerPaneForTest('retry-newer-fail-pane', pane);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const errLog = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: pane });

      // 1. Initial gap fails, leaving recovery armed.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(1));
      gapHandlers[0].reject(new Error('initial gap failed'));
      await new Promise((resolve) => setTimeout(resolve, 10));

      // 2. Delayed live rev 3 arrives while rev-4 gap recovery is still failed:
      // rev 3 updates the pane, but must NOT clear the failed gap state.
      applyNewThreadDefaults({
        projectId: project.id,
        revision: 3,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-delayed-rev3',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      expect(pane.thread?.model).toBe('gpt-5-delayed-rev3');

      // 3. Materialization starts retry C; before C answers, newer gap D starts
      // and rejects, then C returns its pre-change rev-3 snapshot. Materialization
      // MUST surface D's failure instead of proceeding with full-access.
      const matRetry = pane.ensureMaterializedThread();
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(2));
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(3));

      gapHandlers[2].reject(new Error('gap D failed'));
      gapHandlers[1].resolve({
        projectId: project.id,
        revision: 3,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-delayed-rev3',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'full-access',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      expect(await matRetry).toBeNull();
      expect(createdCalls).toHaveLength(0);
      expect(pane.generalError).toContain('gap D failed');

      // 4. Final retry recovers rev 4 (approval-required) and creates the thread.
      const matFinal = pane.ensureMaterializedThread();
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(4));
      gapHandlers[3].resolve({
        projectId: project.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-rev4',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      expect(await matFinal).toBe('created-rnf');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        model: 'gpt-5-rev4',
        runtimeMode: 'approval-required',
      });
      expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
    } finally {
      warn.mockRestore();
      errLog.mockRestore();
      removeProjectLocal(project.id);
    }
  });

  it('superseded retry rejection waits for newer active gap read before deciding whether to fail or create', async () => {
    const project = { id: 'proj-superseded-retry', path: '/repo-sr', name: 'SR', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    addProjectLocal(project);
    noteProject(project.id, HOME_BACKEND);

    setBindingMock('GetThreadDefaults', async () => ({
      provider: 'codex',
      model: 'gpt-5-rev2',
      reasoningEffort: 'high',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'full-access',
      branch: 'main',
      workspacePath: project.path,
      defaultsRevision: 2,
    }));
    const gapHandlers: Array<{ resolve: (v: unknown) => void; reject: (e: Error) => void }> = [];
    setBindingMock('GetProjectNewThreadDefaults', () => new Promise((resolve, reject) => {
      gapHandlers.push({ resolve, reject });
    }));
    const createdCalls: Array<Record<string, unknown>> = [];
    setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
      createdCalls.push(opts);
      return makeThread({
        id: 'created-after-d',
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
        isDraft: true,
      });
    });

    const pane = createThreadPane({ paneId: 'superseded-retry-pane' });
    registerPaneForTest('superseded-retry-pane', pane);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const errLog = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      await openDraftThreadForProject({ projectId: project.id, targetPane: pane });

      // Gap B fails -> arms stored failure.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(1));
      gapHandlers[0].reject(new Error('gap B failed'));
      await new Promise((resolve) => setTimeout(resolve, 10));

      // Send starts retry C; before C settles, newer gap D starts.
      let settled = false;
      const sendPromise = pane.ensureMaterializedThread().then((id) => {
        settled = true;
        return id;
      });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(2));
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await vi.waitFor(() => expect(gapHandlers).toHaveLength(3));

      // Reject superseded retry C while D is still held: send MUST stay pending.
      gapHandlers[1].reject(new Error('superseded retry C failed'));
      await new Promise((resolve) => setTimeout(resolve, 15));
      expect(settled).toBe(false);
      expect(createdCalls).toHaveLength(0);

      // Now D succeeds with rev 4 (approval-required): original send completes
      // and calls CreateThread exactly once with approval-required.
      gapHandlers[2].resolve({
        projectId: project.id,
        revision: 4,
        defaults: {
          provider: 'codex',
          model: 'gpt-5-rev4',
          reasoningEffort: 'high',
          fastMode: false,
          contextWindow: 0,
          runtimeMode: 'approval-required',
          branch: 'main',
          workspacePath: project.path,
        },
      });
      expect(await sendPromise).toBe('created-after-d');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({
        projectId: project.id,
        model: 'gpt-5-rev4',
        runtimeMode: 'approval-required',
      });
      expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
    } finally {
      warn.mockRestore();
      errLog.mockRestore();
      removeProjectLocal(project.id);
    }
  });

  it('chatbar:new-thread-defaults respects launchId restarts, fresh-draft baselines, and overlapping local writes', async () => {
    const makeHello = (launchId: string): TransportHello => ({
      protocolVersion: 1,
      capabilities: [],
      backendId: 'home-id',
      backendName: 'Home',
      serverTimeMs: 0,
      clockSkewMs: 0,
      bundleId: '',
      bundleVersion: '',
      minShellBuild: 0,
      launchId,
    });
    __setTransportHelloForTest(makeHello('launch-1'));

    const paneA = createThreadPane({ paneId: 'draft-baseline-a' });
    paneA.startDraftPlaceholder(
      { id: 'proj-a', path: '/repo-a', name: 'Repo A', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false },
      'chat',
      { provider: 'claude', model: 'fallback', runtimeMode: 'approval-required', workspacePath: '/repo-a', branch: 'main' },
    );
    registerPaneForTest('draft-baseline-a', paneA);

    // Scenario A (P1 #3): project A wrote Claude at rev 1, project B wrote Codex
    // at rev 2, then a fresh draft opened on A seeded Codex with defaultsRevision 2.
    // An unrelated gap reading A's historical rev 1 must NOT revert A to Claude.
    applyInitialDraftDefaults(paneA, HOME_BACKEND, {
      provider: 'codex',
      model: 'gpt-5-codex',
      runtimeMode: 'full-access',
      defaultsRevision: 2,
    });
    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: 'proj-a',
      revision: 1,
      defaults: {
        provider: 'claude',
        model: 'claude-sonnet',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'approval-required',
        branch: 'main',
        workspacePath: '/repo-a',
      },
    }));
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 1 });
    await new Promise((resolve) => setTimeout(resolve, 15));
    expect(paneA.thread?.model).toBe('gpt-5-codex');
    expect(paneA.thread?.runtimeMode).toBe('full-access');

    // Scenario B (P2 #4): local RPC reply rev 5 arriving AFTER live rev 6 must
    // NOT overwrite rev 6.
    let resolveLocalWrite!: (value: unknown) => void;
    setBindingMock('UpdateNewThreadDefaults', () => new Promise((resolve) => {
      resolveLocalWrite = resolve;
    }));
    const pendingLocal = updatePlaceholderDefaults(paneA, { model: 'older-local-model' });
    await vi.waitFor(() => expect(resolveLocalWrite).toBeDefined());
    applyNewThreadDefaults({
      projectId: 'proj-a',
      revision: 6,
      defaults: {
        provider: 'codex',
        model: 'newer-live-model',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-a',
      },
    });
    resolveLocalWrite({
      provider: 'codex',
      model: 'older-local-model',
      reasoningEffort: '',
      fastMode: false,
      contextWindow: 0,
      runtimeMode: 'approval-required',
      branch: 'main',
      workspacePath: '/repo-a',
      defaultsRevision: 5,
    });
    await pendingLocal;
    expect(paneA.thread?.model).toBe('newer-live-model');

    // Scenario C (P1 #2): after backend restarts (new launchId, Go counter resets
    // to 1), revisions 1 and 2 from the replacement backend MUST apply even
    // though launch-1 reached rev 6 (or 30).
    __setTransportHelloForTest(makeHello('launch-2'));
    applyNewThreadDefaults({
      projectId: 'proj-a',
      revision: 1,
      defaults: {
        provider: 'claude',
        model: 'post-restart-live',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'auto',
        branch: 'main',
        workspacePath: '/repo-a',
      },
    });
    expect(paneA.thread?.model).toBe('post-restart-live');

    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: 'proj-a',
      revision: 2,
      defaults: {
        provider: 'claude',
        model: 'post-restart-gap',
        reasoningEffort: '',
        fastMode: false,
        contextWindow: 0,
        runtimeMode: 'full-access',
        branch: 'main',
        workspacePath: '/repo-a',
      },
    }));
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
    await vi.waitFor(() => expect(paneA.thread?.model).toBe('post-restart-gap'));
  });

  it('provider:usage gap reconciles removed quota accounts and fences against newer live removals', async () => {
    const futureReset = Math.floor(Date.now() / 1000) + 3600;
    const acct1Snapshot = {
      provider: 'claude',
      accountId: 'acct-1',
      limits: [{ limitId: 'primary', limitName: '5h', usedPercent: 40, windowMins: 300, resetsAt: futureReset }],
      updatedAt: 100,
    };
    setProviderRateLimits(acct1Snapshot, HOME_BACKEND);
    expect(getProviderRateLimits('claude', 'acct-1', HOME_BACKEND)).toHaveLength(1);

    // 1. Missed rate_limits_removed: GetRateLimitsSnapshots answers [] and clears stale acct-1.
    setBindingMock('GetRateLimitsSnapshots', async () => []);
    applyTransportGap({ channel: 'provider:usage', seq: 1 });
    await vi.waitFor(() => expect(getProviderRateLimits('claude', 'acct-1', HOME_BACKEND)).toEqual([]));

    // 2. Live rate_limits_removed lands while GetRateLimitsSnapshots is in flight:
    // the late snapshot containing pre-removal acct-1 must NOT reinsert it.
    setProviderRateLimits(acct1Snapshot, HOME_BACKEND);
    let resolveSnapshots!: (rows: unknown[]) => void;
    setBindingMock('GetRateLimitsSnapshots', () => new Promise<unknown[]>((resolve) => {
      resolveSnapshots = resolve;
    }));
    applyTransportGap({ channel: 'provider:usage', seq: 2 });
    await vi.waitFor(() => expect(resolveSnapshots).toBeDefined());

    applyUsageEvent({
      threadId: '',
      action: 'rate_limits_removed',
      rateLimits: { provider: 'claude', accountId: 'acct-1', limits: [], updatedAt: 200 },
    });
    expect(getProviderRateLimits('claude', 'acct-1', HOME_BACKEND)).toEqual([]);

    resolveSnapshots([acct1Snapshot]);
    await new Promise((resolve) => setTimeout(resolve, 15));
    expect(getProviderRateLimits('claude', 'acct-1', HOME_BACKEND)).toEqual([]);

    // 3. Overlapping hydrations: older read resolving AFTER newer empty read
    // must NOT resurrect the removed account.
    let resolveFirstHydrate!: (rows: unknown[]) => void;
    let resolveSecondHydrate!: (rows: unknown[]) => void;
    let hydrateCalls = 0;
    setBindingMock('GetRateLimitsSnapshots', () => new Promise<unknown[]>((resolve) => {
      hydrateCalls += 1;
      if (hydrateCalls === 1) resolveFirstHydrate = resolve;
      else resolveSecondHydrate = resolve;
    }));
    applyTransportGap({ channel: 'provider:usage', seq: 3 });
    await vi.waitFor(() => expect(resolveFirstHydrate).toBeDefined());
    applyTransportGap({ channel: 'provider:usage', seq: 4 });
    await vi.waitFor(() => expect(resolveSecondHydrate).toBeDefined());

    resolveSecondHydrate([]);
    await new Promise((resolve) => setTimeout(resolve, 10));
    resolveFirstHydrate([acct1Snapshot]);
    await new Promise((resolve) => setTimeout(resolve, 15));
    expect(getProviderRateLimits('claude', 'acct-1', HOME_BACKEND)).toEqual([]);
    expect(getRateLimitsTrackedMutationCountForTest()).toBe(0);

    // 4. Live removals outside an active hydration must not accumulate revision
    // tombstones in memory.
    clearProviderRateLimits('claude', 'removed-while-idle', HOME_BACKEND);
    expect(getRateLimitsTrackedMutationCountForTest()).toBe(0);
  });

  it('provider:status refreshes computer-wide provider binary statuses on gap', async () => {
    const statuses = setBindingMock('GetProviderStatuses', async () => [
      { provider: 'codex', status: 'not_found', message: 'missing binary' },
    ]);

    applyTransportGap({ channel: 'provider:status', seq: 4 });

    await vi.waitFor(() => expect(statuses).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect(getProviderStatus('codex', HOME_BACKEND)?.status).toBe('not_found'));
  });

  it('keybindings:updated and tracker:setup_updated run targeted recovery without a blanket refresh', async () => {
    const kb = setBindingMock('GetKeybindings', async () => ({ bindings: {}, warnings: [] }));
    const trackerSeen: string[] = [];
    onTrackerSetupUpdated((backend) => trackerSeen.push(backend));

    applyTransportGap({ channel: 'keybindings:updated', seq: 1 });
    applyTransportGap({ channel: 'tracker:setup_updated', seq: 2 });

    await vi.waitFor(() => expect(kb).toHaveBeenCalledTimes(1));
    expect(trackerSeen).toContain(HOME_BACKEND);
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
  });

  it('owner-handled and backend-only channels do not warn or trigger a blanket pane refresh', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    try {
      for (const channel of [
        'workflow:gate-notify',
        'provider:background_tray',
        'computer-routes:changed',
        'provider:terminal_output',
      ] as const) {
        applyTransportGap({ channel, seq: 8 });
      }
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(warn).not.toHaveBeenCalled();
      expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    } finally {
      warn.mockRestore();
    }
  });
});
