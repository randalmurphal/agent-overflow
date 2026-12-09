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
import { backendById, getPinnedBackend } from '../transport/backends';
import { forgetThread, noteThread } from '../transport/entityIndex';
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
  hasLoadedThreadProposedPlans,
  refreshPlanComments,
  refreshThreadProposedPlans,
  retainProposedPlanEventListener,
} from './proposedPlans.svelte';
import {
  liveUsageSnapshotRevision,
  resetLiveUsageSnapshotsForTest,
} from './threadContextWindow';
import { applyUsageEvent } from './eventsProvider';
import {
  applyNewThreadDefaults,
} from './newThreadDefaults';
import {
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
  getProviderRateLimits,
  getRateLimitsTrackedMutationCountForTest,
  resetForTest as resetRateLimitsForTest,
  setProviderRateLimits,
} from './rateLimitsInfo.svelte';
import { emitWailsEvent } from '../../test/mocks/wailsio-runtime';
import {
  onGlobalUsageRefresh,
  onThreadUsageRefresh,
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

async function flushMicrotasks(rounds = 8): Promise<void> {
  for (let i = 0; i < rounds; i += 1) await Promise.resolve();
}

function stageLaptop(launchId: string, capabilities: string[] = []) {
  const laptop = stageBackend({
    hello: {
      protocolVersion: 1,
      capabilities,
      backendId: REMOTE_BACKEND_UUID,
      backendName: 'Laptop',
      serverTimeMs: 0,
      clockSkewMs: 0,
      bundleId: '',
      bundleVersion: '',
      minShellBuild: 0, shellBuild: 0,
      launchId,
    },
  });
  setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, `gen-${launchId}`, 'Laptop', 'laptop');
  return laptop;
}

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
      clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0, launchId: 'launch-1',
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
        snapToReceived: () => {},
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
    await flushMicrotasks();
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
  });

  it('recovers every thread once for an unattributed loss', async () => {
    const { paneRefresh, surfaceRefresh } = await twoThreads();
    // A surface the gap's own computer owns, which a per-computer pass
    // ahead of the blanket one would refresh twice.
    const owned = vi.fn(async () => {});
    releases.push(registerTimelineSurface({
      snapToReceived: () => {},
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
    __resetMcpServersStoreForTest();
    __resetRemoteJobsForTest();
    resetSubagentProgressForTest();
    resetEditorsForTest();
    resetReadAloudSourcesForTest();
    resetProviderStatusForTest();
    resetLiveUsageSnapshotsForTest();
    resetServiceUpdatesForTest();
    resetUpdatesForTest();
    resetRateLimitsForTest();
    __setTransportHelloForTest(null);
    resetStagedBackends();
  });

  it('thread:transfer refreshes transfers on the origin computer and holds recovery until settled', async () => {
    const laptop = stageLaptop('laptop-launch-1', ['conversation.transfer.v1']);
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

  it('usage:thread_cost notifies mounted thread and aggregate listeners without a blanket refresh', async () => {
    threadItemCache.set('t-cost-stamp', snapshot('t-cost-stamp', { epoch: 1, rev: 12, attested: false }));
    const notified = vi.fn();
    const aggregate = vi.fn();
    const stopThread = onThreadUsageRefresh('thread-cost', notified);
    const stopGlobal = onGlobalUsageRefresh(aggregate);
    const stop = () => { stopThread(); stopGlobal(); };
    try {
      applyTransportGap({ channel: 'usage:thread_cost', seq: 5 });
      await flushMicrotasks();
      expect(notified).toHaveBeenCalledTimes(1);
      expect(aggregate).toHaveBeenCalledTimes(1);
      expect(threadItemCache.get('t-cost-stamp')?.historyStamp).toEqual({ epoch: 1, rev: 12, attested: false });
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

  it('settings:updated re-reads loaded editor, dictation, and read-aloud sources on the origin computer only', async () => {
    stageLaptop('laptop-settings-1');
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
      { channel: 'settings:updated', seq: 7 },
      { backendId: backendById('laptop')!.backendId },
    );
    await flushMicrotasks();
    expect(editorSettings).toHaveBeenCalledTimes(1);
    expect(dictation).toHaveBeenCalledTimes(1);
    expect(readAloud).toHaveBeenCalledTimes(1);

    // Gap originating on home refetches all three loaded stores.
    applyTransportGap({ channel: 'settings:updated', seq: 8 });
    await vi.waitFor(() => expect(editorSettings).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(dictation).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(readAloud).toHaveBeenCalledTimes(2));
  });

  it('provider:usage scopes recovery to the origin computer and preserves newer live usage ticks and resets', async () => {
    stageLaptop('laptop-usage-1');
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
      await flushMicrotasks();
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
      await flushMicrotasks();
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

  it('chatbar:new-thread-defaults recovers updated project drafts while leaving unrelated projects untouched and fencing stale replies', async () => {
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
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async (projectId: string) =>
      projectId === 'proj-a' ? { projectId: 'proj-a', defaults: recoveredDefaults, revision: 1 } : null,
    );

    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
    await vi.waitFor(() => expect(paneA.thread?.model).toBe('claude-opus-4-6'));
    expect(paneA.thread?.runtimeMode).toBe('auto');
    expect(readProjectDefaults).toHaveBeenCalledWith('proj-a');
    expect(readProjectDefaults).toHaveBeenCalledWith('proj-b');
    expect(paneB.thread?.model).toBe('gpt-5-codex');
    expect(paneB.thread?.runtimeMode).toBe('full-access');
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();

    // Deferred gap reply fenced by a newer live event.
    let resolveDeferredLive!: (val: unknown) => void;
    setBindingMock('GetProjectNewThreadDefaults', (projectId: string) =>
      projectId === 'proj-a' ? new Promise((resolve) => { resolveDeferredLive = resolve; }) : Promise.resolve(null),
    );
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
    await flushMicrotasks();
    expect(paneA.thread?.model).toBe('claude-live-newest');
    expect(paneA.thread?.runtimeMode).toBe('full-access');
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

  it('updater:* gap after a remote request canceled its download returns to rest and checks again', async () => {
    const check = setBindingMock('CheckForUpdate', async () => ({ supported: true, available: false, currentVersion: '1.0.0' }));
    setBindingMock('GetUpdaterStatus', async () => ({ phase: '', restartPhase: 'canceled' }));
    const stop = initUpdates();
    try {
      await vi.waitFor(() => expect(getUpdateState().phase).toBe('up-to-date'));
      check.mockClear();
      emitWailsEvent('updater:progress', { written: 512, total: 1024 });
      expect(getUpdateState().phase).toBe('downloading');
      // The canceled frame was dropped; the gap's read finds the download
      // abandoned and the restart canceled.
      applyTransportGap({ channel: 'updater:restart', seq: 1 });
      await vi.waitFor(() => expect(getUpdateState().phase).toBe('up-to-date'));
      expect(check).toHaveBeenCalledOnce();
      expect(getUpdateState().written).toBe(0);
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
      await flushMicrotasks();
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
      await flushMicrotasks();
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

  it('provider:usage gap reconciles removed quota accounts and fences against newer live removals and overlapping hydrations', async () => {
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
    await flushMicrotasks();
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
    await flushMicrotasks();
    resolveFirstHydrate([acct1Snapshot]);
    await flushMicrotasks();
    expect(getProviderRateLimits('claude', 'acct-1', HOME_BACKEND)).toEqual([]);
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
      await flushMicrotasks();
      expect(warn).not.toHaveBeenCalled();
      expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
    } finally {
      warn.mockRestore();
    }
  });

  it('provider:subagent_progress refreshes only affected panes on the origin computer without a blanket refresh', async () => {
    stageLaptop('laptop-subagent-1');
    noteThread('t-home-a', HOME_BACKEND);
    noteThread('t-home-b', HOME_BACKEND);
    noteThread('t-remote', 'laptop');
    const homeA = await buildPane(makeThread({ id: 't-home-a' }), [], 'pane-home-a');
    const homeB = await buildPane(makeThread({ id: 't-home-b' }), [], 'pane-home-b');
    const remotePane = await buildPane(makeThread({ id: 't-remote' }), [], 'pane-remote');
    const refreshHomeB = vi.spyOn(homeB, 'refreshFromBackend').mockResolvedValue();
    const refreshRemote = vi.spyOn(remotePane, 'refreshFromBackend').mockResolvedValue();
    const liveState = setBindingMock('GetThreadLiveState', async (threadId: string) => ({
      threadId,
      subagentProgress: threadId === 't-home-a'
        ? [{ threadId: 't-home-a', itemId: 'agent-1', progress: { toolUses: 4, totalTokens: 250 }, updatedAt: 42 }]
        : [],
      codexAgents: [],
    }));

    // Named-thread gap: only t-home-a refreshes, not t-home-b, t-remote, or sidebar catalogs.
    getBindingMock('ListThreads')?.mockClear();
    applyTransportGap({ channel: 'provider:subagent_progress', seq: 3, threads: ['t-home-a'] });
    await vi.waitFor(() => expect(liveState).toHaveBeenCalledWith('t-home-a'));
    await vi.waitFor(() => expect(liveSubagentProgress('t-home-a', 'agent-1')?.toolUses).toBe(4));
    expect(refreshHomeB).not.toHaveBeenCalled();
    expect(refreshRemote).not.toHaveBeenCalled();
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();

    // Unscoped gap on laptop: only laptop's pane refreshes, never home's panes or ListThreads.
    const refreshHomeA = vi.spyOn(homeA, 'refreshFromBackend').mockResolvedValue();
    applyTransportGap(
      { channel: 'provider:subagent_progress', seq: 4 },
      { backendId: backendById('laptop')!.backendId },
    );
    await flushMicrotasks();
    expect(refreshRemote).toHaveBeenCalledOnce();
    expect(refreshHomeA).not.toHaveBeenCalled();
    expect(refreshHomeB).not.toHaveBeenCalled();
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
  });

  it('provider:todo_update refreshes mounted panes on the origin computer without a blanket refresh', async () => {
    stageLaptop('laptop-todo-1');
    noteThread('t-todo-a', HOME_BACKEND);
    noteThread('t-todo-b', HOME_BACKEND);
    noteThread('t-todo-remote', 'laptop');
    const todoA = await buildPane(makeThread({ id: 't-todo-a' }), [], 'pane-todo-a');
    const todoB = await buildPane(makeThread({ id: 't-todo-b' }), [], 'pane-todo-b');
    const todoRemote = await buildPane(makeThread({ id: 't-todo-remote' }), [], 'pane-todo-remote');
    const refreshTodoRemote = vi.spyOn(todoRemote, 'refreshFromBackend').mockResolvedValue();
    const liveState = setBindingMock('GetThreadLiveState', async (threadId: string) => ({
      threadId,
      todo: threadId === 't-todo-a'
        ? { threadId: 't-todo-a', steps: [{ step: 'Verify fix', status: 'in_progress' }], updatedAt: Date.now() }
        : { threadId, steps: [{ step: 'Second pane', status: 'pending' }], updatedAt: Date.now() },
    }));

    // Production provider:todo_update gaps are unscoped (not EntityFiltered):
    // all mounted panes on the origin computer re-hydrate, while other computers
    // and sidebar catalogs stay untouched.
    getBindingMock('ListThreads')?.mockClear();
    applyTransportGap({ channel: 'provider:todo_update', seq: 5 });
    await vi.waitFor(() => expect(liveState).toHaveBeenCalledWith('t-todo-a'));
    await vi.waitFor(() => expect(liveState).toHaveBeenCalledWith('t-todo-b'));
    await vi.waitFor(() => expect(todoA.liveTodo?.steps).toEqual([{ step: 'Verify fix', status: 'in_progress' }]));
    await vi.waitFor(() => expect(todoB.liveTodo?.steps).toEqual([{ step: 'Second pane', status: 'pending' }]));
    expect(refreshTodoRemote).not.toHaveBeenCalled();
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();

    // Unscoped gap on laptop: only laptop's pane refreshes.
    const refreshTodoA = vi.spyOn(todoA, 'refreshFromBackend').mockResolvedValue();
    const refreshTodoB = vi.spyOn(todoB, 'refreshFromBackend').mockResolvedValue();
    applyTransportGap(
      { channel: 'provider:todo_update', seq: 6 },
      { backendId: backendById('laptop')!.backendId },
    );
    await flushMicrotasks();
    expect(refreshTodoRemote).toHaveBeenCalledOnce();
    expect(refreshTodoA).not.toHaveBeenCalled();
    expect(refreshTodoB).not.toHaveBeenCalled();
    expect(getBindingMock('ListThreads')).not.toHaveBeenCalled();
  });

  it('scopes broad refreshEverything gaps to panes, timeline surfaces, and sidebar projections of the origin backend', async () => {
    stageLaptop('laptop-broad-1');
    setBindingMock('GetThread', async (id: string) => makeThread({ id }));
    const listThreadsTargets: Array<string | null> = [];
    const listWakesTargets: Array<string | null> = [];
    const listWorkerSummariesTargets: Array<string | null> = [];
    setBindingMock('ListThreads', async () => {
      listThreadsTargets.push(getPinnedBackend());
      return [];
    });
    setBindingMock('ListStandingAgentWakes', async () => {
      listWakesTargets.push(getPinnedBackend());
      return [];
    });
    setBindingMock('ListThreadWorkerSummaries', async () => {
      listWorkerSummariesTargets.push(getPinnedBackend());
      return { summaries: [], next: '' };
    });

    noteThread('t-home-broad', HOME_BACKEND);
    noteThread('t-remote-broad', 'laptop');
    const homePane = await buildPane(makeThread({ id: 't-home-broad' }), [], 'pane-home-broad');
    const remotePane = await buildPane(makeThread({ id: 't-remote-broad' }), [], 'pane-remote-broad');
    const refreshHome = vi.spyOn(homePane, 'refreshFromBackend').mockResolvedValue();
    const refreshRemote = vi.spyOn(remotePane, 'refreshFromBackend').mockResolvedValue();

    const homeSurfaceRefresh = vi.fn(async () => {});
    const remoteSurfaceRefresh = vi.fn(async () => {});
    const unregHome = registerTimelineSurface({
      snapToReceived: () => {},
      threadId: 't-home-broad',
      backend: () => HOME_BACKEND,
      apply: () => {},
      refresh: homeSurfaceRefresh,
    });
    const unregRemote = registerTimelineSurface({
      snapToReceived: () => {},
      threadId: 't-remote-broad',
      backend: () => 'laptop',
      apply: () => {},
      refresh: remoteSurfaceRefresh,
    });

    const releasePlans = retainProposedPlanEventListener(() => 't-home-broad');
    setBindingMock('ListThreadProposedPlans', async () => []);

    try {
      await refreshThreadProposedPlans('t-home-broad');
      await refreshThreadProposedPlans('t-remote-broad');
      expect(hasLoadedThreadProposedPlans('t-home-broad')).toBe(true);
      expect(hasLoadedThreadProposedPlans('t-remote-broad')).toBe(true);
      threadItemCache.set('t-home-broad', snapshot('t-home-broad', { epoch: 1, rev: 10, attested: false }));
      threadItemCache.set('t-remote-broad', snapshot('t-remote-broad', { epoch: 1, rev: 20, attested: false }));
      listThreadsTargets.length = 0;
      listWakesTargets.length = 0;
      listWorkerSummariesTargets.length = 0;

      // Gap on laptop refreshes laptop's pane, surface, stamps, plans, and sidebar projections — NOT home's.
      applyTransportGap(
        { channel: 'thread:updated', seq: 10 },
        { backendId: backendById('laptop')!.backendId },
      );
      await vi.waitFor(() => expect(listThreadsTargets).toEqual(['laptop']));
      await vi.waitFor(() => expect(listWakesTargets).toEqual(['laptop']));
      await vi.waitFor(() => expect(listWorkerSummariesTargets).toEqual(['laptop']));
      expect(refreshRemote).toHaveBeenCalledOnce();
      expect(remoteSurfaceRefresh).toHaveBeenCalledOnce();
      expect(refreshHome).not.toHaveBeenCalled();
      expect(homeSurfaceRefresh).not.toHaveBeenCalled();
      expect(threadItemCache.get('t-remote-broad')?.historyStamp).toBeNull();
      expect(threadItemCache.get('t-home-broad')?.historyStamp).toEqual({ epoch: 1, rev: 10, attested: false });
      expect(hasLoadedThreadProposedPlans('t-remote-broad')).toBe(false);
      expect(hasLoadedThreadProposedPlans('t-home-broad')).toBe(true);

      listThreadsTargets.length = 0;
      listWakesTargets.length = 0;
      listWorkerSummariesTargets.length = 0;

      // Gap on home refreshes home's pane, surface, stamps, plans, and sidebar projections — NOT laptop's.
      applyTransportGap({ channel: 'thread:updated', seq: 11 });
      await vi.waitFor(() => expect(listThreadsTargets).toEqual([HOME_BACKEND]));
      await vi.waitFor(() => expect(listWakesTargets).toEqual([HOME_BACKEND]));
      await vi.waitFor(() => expect(listWorkerSummariesTargets).toEqual([HOME_BACKEND]));
      expect(refreshHome).toHaveBeenCalledOnce();
      expect(homeSurfaceRefresh).toHaveBeenCalledOnce();
      expect(refreshRemote).toHaveBeenCalledOnce();
      expect(remoteSurfaceRefresh).toHaveBeenCalledOnce();
      expect(threadItemCache.get('t-home-broad')?.historyStamp).toBeNull();
      expect(hasLoadedThreadProposedPlans('t-home-broad')).toBe(false);
    } finally {
      releasePlans();
      unregHome();
      unregRemote();
    }
  });

  it('refreshes unowned open panes defensively on non-home backend gaps without breaking on unindexed lookup failures', async () => {
    stageLaptop('laptop-unowned-1');
    setBindingMock('GetThread', async (id: string) => makeThread({ id }));
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListStandingAgentWakes', async () => []);
    setBindingMock('ListThreadWorkerSummaries', async () => ({ summaries: [], next: '' }));

    noteThread('t-owned-home', HOME_BACKEND);
    noteThread('t-unowned-remote', 'laptop');
    const homePane = await buildPane(makeThread({ id: 't-owned-home' }), [], 'pane-owned-home');
    const unownedPane = await buildPane(makeThread({ id: 't-unowned-remote' }), [], 'pane-unowned-remote');
    // Drop ownership after mount so neither threadId nor projectId is indexed
    // when the remote backend gap arrives.
    forgetThread('t-unowned-remote');
    const refreshHome = vi.spyOn(homePane, 'refreshFromBackend').mockResolvedValue();
    const refreshUnowned = vi.spyOn(unownedPane, 'refreshFromBackend').mockResolvedValue();

    applyTransportGap(
      { channel: 'thread:updated', seq: 20 },
      { backendId: backendById('laptop')!.backendId },
    );
    await vi.waitFor(() => expect(refreshUnowned).toHaveBeenCalledOnce());
    expect(refreshHome).not.toHaveBeenCalled();

    // Also verifies provider:todo_update targeted gap refreshes an unowned pane on laptop.
    applyTransportGap(
      { channel: 'provider:todo_update', seq: 21, threads: ['t-unowned-remote'] },
      { backendId: backendById('laptop')!.backendId },
    );
    await vi.waitFor(() => expect(refreshUnowned).toHaveBeenCalledTimes(2));
    expect(refreshHome).not.toHaveBeenCalled();
  });
});
