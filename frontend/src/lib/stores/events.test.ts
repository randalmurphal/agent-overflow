import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readSidebarCatalogs } from '../../test/helpers/sidebarCatalogs';
import { modelCatalog } from '../../test/helpers/modelCatalog';
import { setupEventListeners } from './events';
import { __setTransportHelloForTest } from './transportStatus.svelte';
import { createThreadPane } from './thread.svelte';
import { findPaneShowingThread, registerPaneForTest } from './panes.svelte';
import {
  getActiveTurn,
  getThreadStatus,
  hasPendingSend,
  projectSendStarted,
} from './threadStatuses.svelte';
import { markItemsFlushed, getFlushedForThread, registerQueueItem } from './sendQueue.svelte';
import { onThreadDrop, getThreads, getThreadLiveActivityAt } from './threads.svelte';
import { loadSidebarCatalogs } from './sidebarCatalogs';
import { hasUnread } from '../utils/threadStatusPill';
import { sidebarListsThread } from '../components/sidebar/sidebarBuckets';
import { claimLocalReadMarker } from './threadReadWrites';
import { withEmptyDraftCleanup } from './emptyDraftCleanup';
import { createComposerDraftStore, type ComposerDraftStore } from './composerDraft.svelte';
import { registerComposerDraft } from './composerDraftRegistry.svelte';
import { getToasts } from './toast.svelte';
import { getProjectLiveActivityAt, getProjects } from './projects.svelte';
import {
  getProviderRateLimitsForWindow,
} from './rateLimitsInfo.svelte';
import {
  getProviderStatus,
} from './providerStatus.svelte';
import { transportGapChannel } from '../transport/wsClient';
import { attachPR } from './prReviewStore.svelte';
import { peekPRCI } from './prReviewCI.svelte';
import { setPRCILogFollow } from './prReviewCIFollows.svelte';
import { prKey } from '../utils/prReference';
import { setPullsReceiver } from './pullsStore.svelte';
import { attachTrackerBoard } from './trackerBoard.svelte';
import { HOME_BACKEND } from '../transport/backendKey';
import { getConnectionId } from '../transport/clientIdentity';
import { emitWailsEvent, wailsListenerCount } from '../../test/mocks/wailsio-runtime';
import { setBindingMock } from '../../test/mocks/bindings-app';
import {
  buildPane,
  installPaneMocks,
  makeItem,
  makeThread,
  stubScrollController,
} from '../../test/helpers/chat';
import type { ProviderStatusEvent } from '../types/events';
import type { Item, ProjectWithCounts } from '../types/models';

function providerStatusEvent(overrides: Partial<ProviderStatusEvent> = {}): ProviderStatusEvent {
  return {
    provider: 'claude',
    status: 'not_found',
    message: 'Claude CLI not found',
    actionable: true,
    ...overrides,
  };
}

function projectWithCounts(id: string, lastActive = 0): ProjectWithCounts {
  return {
    project: {
      id,
      path: `/tmp/${id}`,
      name: id,
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    },
    threadCount: 1,
    lastActive,
  };
}

// Live-activity reads: streaming bumps live in per-entity boxes, not on
// the row objects (see threads/projects stores), so activity assertions
// go through the live getters. This also keeps the negative tests
// honest — a bump that lands in the box alone still trips them.
function liveThreadActivity(id: string): number | undefined {
  const thread = getThreads().find((t) => t.id === id);
  return thread ? getThreadLiveActivityAt(thread) : undefined;
}

function liveProjectActivity(id: string): number | undefined {
  const project = getProjects().find((p) => p.project.id === id);
  return project ? getProjectLiveActivityAt(project) : undefined;
}

function nextFrame(): Promise<void> {
  return new Promise((resolve) => {
    requestAnimationFrame(() => resolve());
  });
}

describe('setupEventListeners', () => {
  let cleanup: () => void;

  beforeEach(() => {
    setBindingMock('AutoResumeThread', async () => {});
    setBindingMock('GetRateLimitsSnapshots', async () => []);
    setBindingMock('ListProviderAccounts', async () => []);
    setBindingMock('ListThreads', async () => []);
    setBindingMock('ListProjects', async () => []);
    cleanup = setupEventListeners();
  });

  afterEach(() => {
    cleanup();
  });

  it('registers and unregisters the unified listener set', () => {
    expect(wailsListenerCount('provider:approval')).toBe(1);
    expect(wailsListenerCount('provider:usage')).toBe(1);
    expect(wailsListenerCount('provider:updates')).toBe(1);
    expect(wailsListenerCount('provider:model_fallback')).toBe(1);
    expect(wailsListenerCount('provider:status')).toBe(1);
    expect(wailsListenerCount('provider:session_account')).toBe(1);
    expect(wailsListenerCount('provider:account_usage_error')).toBe(1);
    expect(wailsListenerCount('provider:account_auto_switch')).toBe(1);
    expect(wailsListenerCount('provider:item_event')).toBe(1);
    expect(wailsListenerCount('provider:turn_started')).toBe(1);
    expect(wailsListenerCount('provider:turn_completed')).toBe(1);
    expect(wailsListenerCount('provider:sends_pending')).toBe(1);
    expect(wailsListenerCount('thread:updated')).toBe(1);
    expect(wailsListenerCount('thread-group:updated')).toBe(1);
    expect(wailsListenerCount('workflow:error')).toBe(1);
    expect(wailsListenerCount('notification:sound')).toBe(1);
    // The REMOTE screen's presenter installs only where the host does not
    // already present for this screen. The suite runs on a loopback origin,
    // which IS the host's screen, so `notification:send` has no subscriber
    // here; browserNotificationPresenter.test.ts covers the other arm.
    expect(wailsListenerCount('notification:send')).toBe(0);

    cleanup();

    expect(wailsListenerCount('provider:approval')).toBe(0);
    expect(wailsListenerCount('provider:usage')).toBe(0);
    expect(wailsListenerCount('provider:updates')).toBe(0);
    expect(wailsListenerCount('provider:model_fallback')).toBe(0);
    expect(wailsListenerCount('provider:status')).toBe(0);
    expect(wailsListenerCount('provider:session_account')).toBe(0);
    expect(wailsListenerCount('provider:account_usage_error')).toBe(0);
    expect(wailsListenerCount('provider:account_auto_switch')).toBe(0);
    expect(wailsListenerCount('provider:item_event')).toBe(0);
    expect(wailsListenerCount('provider:turn_started')).toBe(0);
    expect(wailsListenerCount('provider:turn_completed')).toBe(0);
    expect(wailsListenerCount('provider:sends_pending')).toBe(0);
    expect(wailsListenerCount('thread:updated')).toBe(0);
    expect(wailsListenerCount('thread-group:updated')).toBe(0);
    expect(wailsListenerCount('workflow:error')).toBe(0);
    expect(wailsListenerCount('notification:sound')).toBe(0);

    cleanup = setupEventListeners();
  });

  it('toasts an auto-switch the home computer reports', () => {
    emitWailsEvent('provider:account_auto_switch', {
      provider: 'claude',
      toLabel: 'b@y.com',
      fromLabel: 'a@x.com',
      reason: 'refused',
    });
    expect(getToasts().map((toast) => toast.message)).toContain(
      'Switched Claude account to b@y.com. a@x.com was refused for a usage limit.',
    );
  });

  it('routes the PR CI channels to the PR they name', async () => {
    expect(wailsListenerCount('pr:ci_updated')).toBe(1);
    expect(wailsListenerCount('pr:ci_log')).toBe(1);
    const ref = { forge: 'gitlab', host: 'gitlab.com', namespace: 'group', repo: 'repo', number: 5 } as const;
    const key = prKey(ref);
    setBindingMock('SubscribePRUpdates', async () => ({
      id: 'sub-1', prKey: key, detail: null, threads: [], headSHA: '', error: '', seq: 1, ci: null, ciError: '',
    }));
    setBindingMock('UnsubscribePRUpdates', async () => undefined);
    setBindingMock('SetPRUpdatesActive', async () => undefined);
    setBindingMock('SetPRCILogFollows', async () => ({
      logs: { 20: { version: 1, totalLines: 1, totalBytes: 2, stableLines: 0, sections: [], available: true, downloading: false, error: '', seq: 3 } },
    }));
    const pr = attachPR(key, { ref });
    try {
      await pr.ready();
      emitWailsEvent('pr:ci_updated', { prKey: key, pipeline: { status: 'running', stages: [] }, seq: 2 });
      expect(peekPRCI(key).pipeline?.status).toBe('running');

      setPRCILogFollow(key, Symbol('pane'), '20');
      await vi.waitFor(() => {
        expect(peekPRCI(key).logs.get('20')?.totalLines).toBe(1);
      });
      emitWailsEvent('pr:ci_log', {
        prKey: key, jobId: '20', seq: 4, version: 2, totalLines: 2, totalBytes: 4, stableLines: 1,
        sections: [], available: true, downloading: false, error: '',
      });
      expect(peekPRCI(key).logs.get('20')).toMatchObject({ version: 2, totalLines: 2, stableLines: 1 });
    } finally {
      pr.release();
    }

    cleanup();
    expect(wailsListenerCount('pr:ci_updated')).toBe(0);
    expect(wailsListenerCount('pr:ci_log')).toBe(0);
    cleanup = setupEventListeners();
  });

  it('routes the Pull requests channels to the page store with their computer', () => {
    expect(wailsListenerCount('pulls:updated')).toBe(1);
    expect(wailsListenerCount('ci:pipeline_updated')).toBe(1);
    const got: string[] = [];
    const remove = setPullsReceiver({
      pulls: (snapshot, backend) => got.push(`pulls ${snapshot.seq} ${backend}`),
      pipeline: (event, backend) => got.push(`pipeline ${event.key} ${event.seq} ${backend}`),
      pipelineLog: (event, backend) => got.push(`log ${event.pipelineKey} ${event.jobId} ${backend}`),
    });
    try {
      emitWailsEvent('pulls:updated', { seq: 7, fetchedAt: '', projects: [] });
      emitWailsEvent('pulls:updated', { seq: 8 });
      emitWailsEvent('ci:pipeline_updated', { key: 'github:o/r:pipeline:41', seq: 9 });
      emitWailsEvent('ci:pipeline_updated', { seq: 10 });
      emitWailsEvent('pr:ci_log', {
        prKey: '', pipelineKey: 'github:o/r:pipeline:41', repoKey: 'github:o/r', jobId: '20', seq: 11, version: 1,
        totalLines: 1, totalBytes: 2, stableLines: 0, sections: [], available: true, downloading: false, error: '',
      });
      expect(got).toEqual([
        `pulls 7 ${HOME_BACKEND}`,
        `pipeline github:o/r:pipeline:41 9 ${HOME_BACKEND}`,
        `log github:o/r:pipeline:41 20 ${HOME_BACKEND}`,
      ]);
    } finally {
      remove();
    }
    emitWailsEvent('pulls:updated', { seq: 12, projects: [] });
    expect(got).toHaveLength(3);

    cleanup();
    expect(wailsListenerCount('pulls:updated')).toBe(0);
    expect(wailsListenerCount('ci:pipeline_updated')).toBe(0);
    cleanup = setupEventListeners();
  });

  it('routes tracker:board_updated to the board it names on its computer', async () => {
    expect(wailsListenerCount('tracker:board_updated')).toBe(1);
    const view = {
      id: '1', lifetime: 1, revision: 1, totals_revision: 1, name: 'WEB board', plans_sprints: false, estimate: { unit: 'none' }, counts: 'none',
      columns: [], sprints: [], all: { rows: 0, estimate: 0 }, backlog: { rows: 0, estimate: 0 }, sync: {}, screen: [], sections: [],
    };
    setBindingMock('SubscribeTrackerBoard', async () => ({ id: 'sub-1', seq: 4, loaded: true, view, poll_every: 10_000 }));
    setBindingMock('ReleaseTrackerSubscription', async () => undefined);
    const patch = setBindingMock('TrackerBoardPatch', async () => ({ lifetime: 1, revision: 2, sections: [] }));
    const board = attachTrackerBoard({ backend: HOME_BACKEND, projectId: 'p1', connection: 'c1', board: '1' }, true);
    try {
      await vi.waitFor(() => expect(board.current).not.toBeNull());
      emitWailsEvent('tracker:board_updated', { scope: { connection: 'c1', board: '2' }, seq: 5, changed: ['10101'] });
      emitWailsEvent('tracker:board_updated', { scope: { connection: 'c1', board: '1' }, seq: 6, changed: ['10101'] });
      await vi.waitFor(() => expect(patch).toHaveBeenCalledWith('sub-1', [], ['10101'], { lifetime: 1, revision: 1, groups: '' }));
      expect(patch).toHaveBeenCalledTimes(1);
    } finally {
      board.release();
    }

    cleanup();
    expect(wailsListenerCount('tracker:board_updated')).toBe(0);
    cleanup = setupEventListeners();
  });

  it('hydrates rate limits retained before the frontend connected', async () => {
    cleanup();
    setBindingMock('GetRateLimitsSnapshots', async () => [{
      provider: 'codex',
      limits: [
        { limitId: 'codex', limitName: '', usedPercent: 31, windowMins: 300, resetsAt: 4102444800 },
        { limitId: 'codex', limitName: '', usedPercent: 30, windowMins: 10080, resetsAt: 4103049600 },
      ],
      updatedAt: 1783629000000,
    }]);

    cleanup = setupEventListeners();
    await vi.waitFor(() => {
      expect(getProviderRateLimitsForWindow('codex', 300).primary?.usedPercent).toBe(31);
      expect(getProviderRateLimitsForWindow('codex', 10080).primary?.usedPercent).toBe(30);
    });
  });

  it('hydrates the selected provider account when connecting after the startup probe', async () => {
    const accountInfo = await import('./accountInfo.svelte');
    cleanup();
    // The backend probed at boot and cached the result, so no
    // provider:account event will ever arrive on this connection. The
    // pull is the only hydration path.
    setBindingMock('ListProviderAccounts', async () => [
      {
        id: 'claude-account',
        provider: 'claude',
        email: 'user@example.com',
        subscriptionType: 'Claude Max',
        active: true,
        generation: 7,
      },
      {
        id: 'claude-other',
        provider: 'claude',
        email: 'other@example.com',
        subscriptionType: 'Claude Max',
        active: false,
        generation: 7,
      },
    ]);

    cleanup = setupEventListeners();
    await vi.waitFor(() => {
      expect(accountInfo.getProviderAccount('claude')?.accountId).toBe('claude-account');
      expect(accountInfo.getProviderAccount('claude')?.subscriptionType).toBe('Claude Max');
    });
    // Codex reported no accounts at all — the selection must read as
    // signed out, not as whatever an earlier session left behind.
    expect(accountInfo.getProviderAccount('codex')).toBeNull();
  });

  it('routes item_event upserts only to the matching pane', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [], 'b');

    const item = makeItem({
      id: 'tool-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      status: 'running',
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: item.threadId,
      item,
    });
    await nextFrame();

    expect(paneA.items.map((item) => item.id)).toEqual(['tool-1']);
    expect(paneB.items).toEqual([]);
  });

  it('routes provider:todo_update to the matching pane and clears on empty/null steps', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [], 'b');

    // A non-empty update populates only the matching pane.
    emitWailsEvent('provider:todo_update', {
      threadId: 'thread-a',
      steps: [{ step: 'write tests', status: 'pending' }],
    });
    expect(paneA.liveTodo?.steps).toEqual([{ step: 'write tests', status: 'pending' }]);
    expect(paneB.liveTodo).toBeNull();

    // An empty update is the backend's clear signal (Task* delete-to-empty) —
    // it must drop the list, not freeze on the last item.
    emitWailsEvent('provider:todo_update', { threadId: 'thread-a', steps: [] });
    expect(paneA.liveTodo).toBeNull();

    // A null steps payload (a Go nil slice on the wire) must also clear via the
    // handler's Array.isArray guard, not throw.
    emitWailsEvent('provider:todo_update', {
      threadId: 'thread-a',
      steps: [{ step: 're-added', status: 'pending' }],
    });
    expect(paneA.liveTodo?.steps).toHaveLength(1);
    emitWailsEvent('provider:todo_update', { threadId: 'thread-a', steps: null });
    expect(paneA.liveTodo).toBeNull();
  });

  it('evicts the cached snapshot when an active-thread item upsert changes the pane window', async () => {
    const cacheModule = await import('./threadItemCache');
    cacheModule.threadItemCache.clear();
    // Seed snapshots for two threads.
    cacheModule.threadItemCache.set('thread-a', {
      items: [makeItem({ id: 'cached-a', threadId: 'thread-a' })],
      oldestLoadedTurnIndex: 0,
      newestLoadedTurnIndex: 0,
      hasMoreHistory: false,
      hasMoreNewer: false,
      latestSettledTurn: null,
    });
    cacheModule.threadItemCache.set('thread-other', {
      items: [makeItem({ id: 'cached-other', threadId: 'thread-other' })],
      oldestLoadedTurnIndex: 0,
      newestLoadedTurnIndex: 0,
      hasMoreHistory: false,
      hasMoreNewer: false,
      latestSettledTurn: null,
    });
    expect(cacheModule.threadItemCache.size).toBe(2);

    await buildPane(makeThread({ id: 'thread-a' }));

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({
        id: 'fresh', threadId: 'thread-a', kind: 'assistant_text',
      }),
    });
    await nextFrame();

    // 'thread-a' changed in the active pane — its snapshot must be gone.
    expect(cacheModule.threadItemCache.get('thread-a')).toBeNull();
    // 'thread-other' was untouched — its snapshot survives.
    expect(cacheModule.threadItemCache.get('thread-other')).not.toBeNull();

    // An upsert naming a thread with no pane still evicts defensively:
    // we cannot value-dedupe a window nobody owns. A client that is not
    // watching a thread stops getting these frames once the channel is
    // narrowed; its turn events (never narrowed) evict instead, below.
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-other',
      item: makeItem({ id: 'fresh-other', threadId: 'thread-other', kind: 'assistant_text' }),
    });
    await nextFrame();
    expect(cacheModule.threadItemCache.get('thread-other')).toBeNull();

    cacheModule.threadItemCache.clear();
  });

  it('evicts the cached snapshot on turn lifecycle events, pane or no pane', async () => {
    // `provider:item_event` is entity-filtered to watched threads, so a
    // thread with no pane never evicts through it; the turn channels reach
    // every client, and a turn boundary always changes the thread's rows.
    const cacheModule = await import('./threadItemCache');
    cacheModule.threadItemCache.clear();
    const snapshot = (threadId: string) => ({
      items: [makeItem({ id: `cached-${threadId}`, threadId })],
      oldestLoadedTurnIndex: 0,
      newestLoadedTurnIndex: 0,
      hasMoreHistory: false,
      hasMoreNewer: false,
      latestSettledTurn: null,
    });
    cacheModule.threadItemCache.set('thread-a', snapshot('thread-a'));
    cacheModule.threadItemCache.set('thread-closed', snapshot('thread-closed'));
    cacheModule.threadItemCache.set('thread-untouched', snapshot('thread-untouched'));
    await buildPane(makeThread({ id: 'thread-a' }));

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-closed', turnId: 'turn-1', turnIndex: 1, startedAt: 100,
    });
    expect(cacheModule.threadItemCache.get('thread-closed')).toBeNull();
    expect(cacheModule.threadItemCache.get('thread-a')).not.toBeNull();
    expect(cacheModule.threadItemCache.get('thread-untouched')).not.toBeNull();

    cacheModule.threadItemCache.set('thread-closed', snapshot('thread-closed'));
    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-closed', turnId: 'turn-1', turnIndex: 1, startedAt: 100,
      completedAt: 200, stopReason: 'end_turn', assistantMessageId: '', tokenUsage: '',
    });
    expect(cacheModule.threadItemCache.get('thread-closed')).toBeNull();

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-a', turnId: 'turn-1', turnIndex: 1, startedAt: 100,
      completedAt: 200, stopReason: 'end_turn', assistantMessageId: '', tokenUsage: '',
    });
    expect(cacheModule.threadItemCache.get('thread-a')).toBeNull();
    expect(cacheModule.threadItemCache.get('thread-untouched')).not.toBeNull();

    cacheModule.threadItemCache.clear();
  });

  it('preserves the cached snapshot and the lastLiveContentAt stamp for a redundant active-thread item upsert', async () => {
    // The stamp lives inside `if (pane.upsertItems(...))`, gated on a real
    // change. An echo of an existing row dedupes to no change, so the
    // controller stays sync-pinned.
    const cacheModule = await import('./threadItemCache');
    cacheModule.threadItemCache.clear();
    const item = makeItem({
      id: 'cached-a',
      threadId: 'thread-a',
      kind: 'assistant_text',
      summary: 'same',
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.lastLiveContentAt).toBe(0);
    cacheModule.threadItemCache.set('thread-a', {
      items: [item],
      oldestLoadedTurnIndex: 0,
      newestLoadedTurnIndex: 0,
      hasMoreHistory: false,
      hasMoreNewer: false,
      latestSettledTurn: null,
    });

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: { ...item },
    });
    await nextFrame();

    expect(cacheModule.threadItemCache.get('thread-a')).not.toBeNull();
    expect(pane.lastLiveContentAt).toBe(0);
    cacheModule.threadItemCache.clear();
  });

  it('stamps lastLiveContentAt when an assistant-text provider upsert changes the pane window', async () => {
    // A new text-like provider row arriving is live content — the events.ts
    // fan-out marks it so the chat scroll controller spring-chases
    // (content-keyed animation latch). lastLiveContentAt is 0 until
    // something streams, then carries a real performance.now() reading.
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    expect(pane.lastLiveContentAt).toBe(0);

    const before = performance.now();
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({ id: 'fresh', threadId: 'thread-a', kind: 'assistant_text' }),
    });
    await nextFrame();
    const after = performance.now();

    expect(pane.items.map((item) => item.id)).toEqual(['fresh']);
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
    // Bracket the stamp inside the real-clock window: this pins the stamp
    // to the SAME `performance.now()` timebase the MessageTimeline latch
    // reads. A regression that stamped via a different clock (e.g. Date.now,
    // ~1.7e12) would pass `> 0` but blow past `after` — and would make the
    // production latch compute a huge negative delta → permanently 'spring'.
    expect(pane.lastLiveContentAt).toBeGreaterThanOrEqual(before);
    expect(pane.lastLiveContentAt).toBeLessThanOrEqual(after);
  });

  it('does not stamp lastLiveContentAt through the events predicate for new Bash rows', async () => {
    // Scope: the per-row predicate (providerUpsertAdvancesLiveContent)
    // stamps inserts only for text-like kinds. Non-text appends stamp
    // through the pane's gated arm site instead
    // (armLiveContentAppendSpring — requires an attached scroll
    // controller, absent here; see 'stamps lastLiveContentAt when a
    // background completion batch lands post-turn' below and the
    // structural-append describe in thread.svelte.test.ts).
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({
        id: 'bash-1',
        threadId: 'thread-a',
        kind: 'tool_call',
        role: 'assistant',
        status: 'running',
        toolName: 'Bash',
        summary: 'Bash: ls',
        meta: JSON.stringify({ input: { command: 'ls' } }),
      }),
    });
    await nextFrame();

    expect(pane.items.map((item) => item.id)).toEqual(['bash-1']);
    expect(pane.lastLiveContentAt).toBe(0);
  });

  it('stamps lastLiveContentAt when same-row Bash completion lands result chrome', async () => {
    // running→completed on an already mounted row grows it (result chrome,
    // output preview). That growth must spring like text — sync-pinning it
    // landed a whole-viewport teleport between spring glides
    // (bug-report-20260702T184236Z).
    const item = makeItem({
      id: 'bash-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Bash',
      summary: 'Bash: sleep 1',
      meta: JSON.stringify({ input: { command: 'sleep 1' } }),
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: {
        ...item,
        status: 'completed',
        payloadId: 'payload-bash-1',
        payloadKind: 'command_output',
        payloadMeta: JSON.stringify({
          command: 'sleep 1',
          exitCode: 0,
          lineCount: 1,
          preview: 'done',
        }),
        updatedAt: item.updatedAt + 1,
      },
    });
    await nextFrame();

    expect(pane.items[0].status).toBe('completed');
    expect(pane.items[0].payloadKind).toBe('command_output');
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
  });

  it('stamps lastLiveContentAt when a running Bash row grows its output preview', async () => {
    // Streaming command output has no wire delta channel — each flush
    // window re-upserts the row with fresh payloadMeta (preview/stats)
    // while status stays 'running'. That is the row visibly growing.
    const item = makeItem({
      id: 'bash-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Bash',
      summary: 'Bash: make build',
      meta: JSON.stringify({ input: { command: 'make build' } }),
      payloadId: 'payload-bash-1',
      payloadKind: 'command_output',
      payloadMeta: JSON.stringify({ command: 'make build', lineCount: 2, preview: 'compiling…' }),
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: {
        ...item,
        payloadMeta: JSON.stringify({ command: 'make build', lineCount: 9, preview: 'linking…' }),
        updatedAt: item.updatedAt + 1,
      },
    });
    await nextFrame();

    expect(pane.items[0].status).toBe('running');
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
  });

  it('does not stamp lastLiveContentAt for an updatedAt-only tool row bump', async () => {
    // A re-upsert whose only change is the timestamp renders nothing new;
    // it must not hold the spring latch open.
    const item = makeItem({
      id: 'bash-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Bash',
      summary: 'Bash: sleep 30',
      meta: JSON.stringify({ input: { command: 'sleep 30' } }),
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: { ...item, updatedAt: item.updatedAt + 1 },
    });
    await nextFrame();

    // The bump must actually APPLY (itemsAreEqual includes updatedAt, so
    // this upsert passes the changed-items gate) — otherwise the no-stamp
    // assertion below would be vacuous.
    expect(pane.items[0].updatedAt).toBe(item.updatedAt + 1);
    expect(pane.lastLiveContentAt).toBe(0);
  });

  it('stamps lastLiveContentAt when a running tool row is flagged background', async () => {
    // Both backgrounding paths persist an upsert whose only rendered
    // change is the isBackground flip (Claude: tool_lifecycle.go launch-row
    // refresh; Codex: stampCodexItemBackgrounded). The flip swaps mounted
    // row chrome (spinner → backgrounded-launch), so it must spring like
    // any other visible-field update.
    const item = makeItem({
      id: 'bash-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Bash',
      summary: 'Bash: npm run watch',
      meta: JSON.stringify({ input: { command: 'npm run watch' } }),
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: { ...item, isBackground: true, updatedAt: item.updatedAt + 1 },
    });
    await nextFrame();

    expect(pane.items[0].isBackground).toBe(true);
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
  });

  it('stamps lastLiveContentAt when an approval decision lands on a mounted row', async () => {
    // Approval resolution persists only the decision (plus updatedAt) when
    // summary/toolName are already set (approvals.go) — decision chips are
    // rendered chrome, so the standalone flip must stamp.
    const item = makeItem({
      id: 'tool-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Edit',
      summary: 'Edit: src/app.ts',
      decision: '',
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: { ...item, decision: 'approved', updatedAt: item.updatedAt + 1 },
    });
    await nextFrame();

    expect(pane.items[0].decision).toBe('approved');
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
  });

  it('does not stamp lastLiveContentAt through the events predicate for a same-batch tool row insert plus completion', async () => {
    // Both upserts compare against the pre-batch snapshot, so the
    // completion still resolves down the insert path — correct, because a
    // row that mounted this flush is in its estimate phase for the whole
    // flush. Pins the once-per-batch snapshot: a refactor to per-upsert
    // lookup would silently start stamping these bursts through the
    // UNGATED events predicate. In production the append itself stamps
    // via the pane's gated arm site (no controller is attached here, so
    // that path stays closed — see the post-turn background-completion
    // test below). (This test is also why buildPane owns pane
    // registration: registering the same pane under a second key made
    // iterPanes() apply value-different batches twice, and the
    // re-application stamped spuriously.)
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    expect(pane.lastLiveContentAt).toBe(0);

    const item = makeItem({
      id: 'bash-1',
      threadId: 'thread-a',
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Bash',
      summary: 'Bash: true',
      meta: JSON.stringify({ input: { command: 'true' } }),
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item,
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: {
        ...item,
        status: 'completed',
        payloadId: 'payload-bash-1',
        payloadKind: 'command_output',
        payloadMeta: JSON.stringify({ command: 'true', exitCode: 0, lineCount: 0, preview: '' }),
        updatedAt: item.updatedAt + 1,
      },
    });
    await nextFrame();

    expect(pane.items[0].status).toBe('completed');
    expect(pane.lastLiveContentAt).toBe(0);
  });

  it('stamps lastLiveContentAt when a background completion batch lands post-turn', async () => {
    // The reported regression: a backgrounded task completing after the
    // turn ended arrives as NEW rows (task-notification + tool_completion
    // sibling, with same-batch enrichment resolving down the insert
    // path), so the per-row predicate never stamped and the rows
    // teleported in once the structural one-shot lapsed — while the
    // identical rows arriving mid-turn glided (streaming kept the latch
    // fresh). With a scroll controller attached (a mounted timeline),
    // the pane's append arm must stamp the latch AND open the one-shot
    // so the completion spring-scrolls in exactly like it does while
    // the agent is working.
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [
      makeItem({ id: 'seed', threadId: 'thread-a', turnIndex: 0, itemIndex: 0 }),
    ]);
    const markStructuralContentPending = vi.fn();
    pane.attachScrollController(
      stubScrollController({ markStructuralContentPending }),
    );
    expect(pane.lastLiveContentAt).toBe(0);

    const notification = makeItem({
      id: 'task-notification:task-1',
      threadId: 'thread-a',
      turnIndex: 0,
      itemIndex: 1,
      kind: 'notification',
      role: 'system',
      status: 'completed',
      summary: 'Background task completed',
      meta: JSON.stringify({ task_id: 'task-1', source: 'task_notification', output_file_state: 'loading' }),
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: notification,
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({
        id: 'bash-1:completion',
        threadId: 'thread-a',
        turnIndex: 0,
        itemIndex: 2,
        kind: 'tool_completion',
        role: 'assistant',
        status: 'completed',
        toolName: 'Bash',
        summary: 'Background command finished',
        completionOf: 'bash-1',
        meta: JSON.stringify({ task_id: 'task-1', status_source: 'task_notification' }),
      }),
    });
    // Enrichment re-upsert of the notification in the same batch — still
    // resolves down the insert path against the pre-batch snapshot.
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: {
        ...notification,
        meta: JSON.stringify({ task_id: 'task-1', source: 'task_notification', output_file_state: 'loaded' }),
        updatedAt: notification.updatedAt + 1,
      },
    });
    await nextFrame();

    expect(pane.items.map((item) => item.id)).toEqual([
      'seed',
      'task-notification:task-1',
      'bash-1:completion',
    ]);
    expect(markStructuralContentPending).toHaveBeenCalled();
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
  });

  it('does not let off-window new rows stamp over a visible no-op bump', async () => {
    // The stamp decision is based on rows actually APPLIED to the visible
    // pane window. The batch pairs a visible updatedAt-only bump (applied,
    // so the changed-items gate is open, but renders nothing new) with a
    // new text-like row below the loaded floor (dropped by the window
    // guard). Neither may keep spring mode alive — an implementation that
    // stamped from the incoming batch instead of the applied rows would
    // fail here.
    const item = makeItem({
      id: 'bash-1',
      threadId: 'thread-a',
      turnIndex: 5,
      itemIndex: 0,
      kind: 'tool_call',
      role: 'assistant',
      status: 'running',
      toolName: 'Bash',
      summary: 'Bash: sleep 1',
      meta: JSON.stringify({ input: { command: 'sleep 1' } }),
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [item]);
    expect(pane.oldestLoadedTurnIndex).toBe(5);
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: { ...item, updatedAt: item.updatedAt + 1 },
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({
        id: 'below-window',
        threadId: 'thread-a',
        turnIndex: 2,
        itemIndex: 0,
        kind: 'assistant_text',
        summary: 'older content',
      }),
    });
    await nextFrame();

    expect(pane.items.map((item) => item.id)).toEqual(['bash-1']);
    expect(pane.items[0].updatedAt).toBe(item.updatedAt + 1);
    expect(pane.lastLiveContentAt).toBe(0);
  });

  it('drops item_event upserts whose item thread does not match the event envelope', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [], 'b');

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({
        id: 'cross-thread',
        threadId: 'thread-b',
        kind: 'assistant_text',
        status: 'streaming',
      }),
    });
    await nextFrame();

    expect(paneA.items).toEqual([]);
    expect(paneB.items).toEqual([]);
    expect(getThreadStatus('thread-a')).toBe('idle');
    expect(getThreadStatus('thread-b')).toBe('idle');
  });

  it('drops item_event upserts without a stable item id', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }));

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({
        id: '',
        threadId: 'thread-a',
        kind: 'assistant_text',
        status: 'streaming',
      }),
    });
    await nextFrame();

    expect(pane.items).toEqual([]);
    expect(getThreadStatus('thread-a')).toBe('idle');
  });

  it('drops item_event upserts whose row carries no rev', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }));

    const unstamped = makeItem({
      id: 'no-rev',
      threadId: 'thread-a',
      kind: 'assistant_text',
      status: 'streaming',
    }) as Partial<Item>;
    delete unstamped.rev;

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-a',
      item: unstamped,
    });
    await nextFrame();

    expect(pane.items).toEqual([]);
    expect(getThreadStatus('thread-a')).toBe('idle');
  });

  it('routes item_event deltas only to the matching pane', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [], 'b');
    paneA.upsertItem(makeItem({
      id: 'text:0:0',
      threadId: 'thread-a',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'hello',
    }));
    paneB.upsertItem(makeItem({
      id: 'text:0:0',
      threadId: 'thread-b',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'hello',
    }));

    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-a',
      itemId: 'text:0:0',
      kind: 'assistant_text',
      delta: ' world',
      updatedAt: 123,
    });
    await nextFrame();
    // Smoothing routes streaming text through a per-item rAF smoother;
    // flush it so the assertion sees the fully revealed accumulated text.
    paneA.__flushItemSmoothersForTest();
    paneB.__flushItemSmoothersForTest();

    expect(paneA.items.find((it) => it.id === 'text:0:0')?.summary).toBe('hello world');
    expect(paneB.items.find((it) => it.id === 'text:0:0')?.summary).toBe('hello');
  });

  it('adds and resolves pending approvals through provider:approval', async () => {
    const pane = await buildPane();

    emitWailsEvent('provider:approval', {
      action: 'request',
      threadId: 'thread-1',
      request: {
        requestId: 'req-1',
        threadId: 'thread-1',
        toolName: 'bash',
        description: 'Allow bash?',
        input: null,
        title: 'Approve bash',
      },
    });

    expect(pane.pendingApprovals).toHaveLength(1);
    expect(getThreadStatus('thread-1')).toBe('pending-approval');

    emitWailsEvent('provider:approval', {
      action: 'resolve',
      threadId: 'thread-1',
      requestId: 'req-1',
      decision: 'approved',
    });

    expect(pane.pendingApprovals).toEqual([]);
    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('shows an approval failure only on the connection that answered', async () => {
    const pane = await buildPane();
    const request = {
      requestId: 'req-1',
      threadId: 'thread-1',
      toolName: 'bash',
      description: 'Allow bash?',
      input: null,
      title: 'Approve bash',
    };
    const openIt = () => emitWailsEvent('provider:approval', {
      action: 'request',
      threadId: 'thread-1',
      request,
    });

    // Another screen answered and the write failed. The prompt is still
    // open here and this client did nothing, so a sticky banner it can
    // never clear is the wrong thing to put on it.
    openIt();
    emitWailsEvent('provider:approval', {
      action: 'fail',
      threadId: 'thread-1',
      requestId: 'req-1',
      decision: 'failed',
      detail: 'provider closed the pipe',
      connectionId: 'some-other-connection',
    });
    expect(pane.generalError).toBeNull();

    // This client's own failure still reaches it: the RPC rejection lands
    // in an event handler and goes nowhere, so this banner is the only
    // surfacing the person who pressed the button gets.
    openIt();
    emitWailsEvent('provider:approval', {
      action: 'fail',
      threadId: 'thread-1',
      requestId: 'req-1',
      decision: 'failed',
      detail: 'provider closed the pipe',
      connectionId: getConnectionId(),
    });
    expect(pane.generalError).toBe('Failed to respond to approval: provider closed the pipe');
  });

  it('shows a user-input failure only on the connection that submitted', async () => {
    const pane = await buildPane();
    const request = {
      requestId: 'input-1',
      threadId: 'thread-1',
      toolName: 'user_input',
      title: 'User Input Required',
      questions: [{ id: 'scope', header: 'Scope', question: 'Choose a scope' }],
    };
    const openIt = () => emitWailsEvent('provider:user_input', {
      action: 'request',
      threadId: 'thread-1',
      request,
    });

    openIt();
    emitWailsEvent('provider:user_input', {
      action: 'fail',
      threadId: 'thread-1',
      requestId: 'input-1',
      detail: 'provider closed the pipe',
      connectionId: 'some-other-connection',
    });
    expect(pane.generalError).toBeNull();

    openIt();
    emitWailsEvent('provider:user_input', {
      action: 'fail',
      threadId: 'thread-1',
      requestId: 'input-1',
      detail: 'provider closed the pipe',
      connectionId: getConnectionId(),
    });
    expect(pane.generalError).toBe('Failed to submit input: provider closed the pipe');
  });

  it('shows an unstamped approval failure, as a pre-stamp backend produced it', async () => {
    const pane = await buildPane();
    emitWailsEvent('provider:approval', {
      action: 'request',
      threadId: 'thread-1',
      request: {
        requestId: 'req-1',
        threadId: 'thread-1',
        toolName: 'bash',
        description: 'Allow bash?',
        input: null,
        title: 'Approve bash',
      },
    });
    emitWailsEvent('provider:approval', {
      action: 'fail',
      threadId: 'thread-1',
      requestId: 'req-1',
      decision: 'failed',
      detail: 'provider closed the pipe',
    });
    expect(pane.generalError).toBe('Failed to respond to approval: provider closed the pipe');
  });

  it('records resolve tombstones even when a pane missed the original request', async () => {
    let releaseSnapshot!: (value: unknown) => void;
    setBindingMock('SwitchThread', async (threadId: unknown) =>
      makeThread({ id: typeof threadId === 'string' ? threadId : 'thread-1' }));
    // The live snapshot fails, so the pane takes the pending-request fallback.
    setBindingMock('GetThreadLiveState', async () => { throw new Error('live state unavailable'); });
    setBindingMock('ListPendingInteractiveRequests', () => new Promise((resolve) => {
      releaseSnapshot = resolve;
    }));
    setBindingMock('ListRecentTurns', async () => []);

    const pane = createThreadPane();
    registerPaneForTest('main', pane);
    const switching = pane.switchThread(makeThread({ id: 'thread-1' }));
    for (let i = 0; i < 5 && !releaseSnapshot; i++) {
      await Promise.resolve();
    }
    expect(releaseSnapshot).toBeDefined();

    emitWailsEvent('provider:approval', {
      action: 'resolve',
      threadId: 'thread-1',
      requestId: 'approval-1',
      decision: 'approved',
    });
    emitWailsEvent('provider:user_input', {
      action: 'resolve',
      threadId: 'thread-1',
      requestId: 'input-1',
      decision: 'answered',
    });
    releaseSnapshot({
      approvals: [{
        requestId: 'approval-1',
        threadId: 'thread-1',
        toolName: 'bash',
        description: 'Allow bash?',
        input: null,
        title: 'Approve bash',
      }],
      userInputs: [{
        requestId: 'input-1',
        threadId: 'thread-1',
        toolName: 'user_input',
        title: 'User Input Required',
        questions: [{
          id: 'scope',
          header: 'Scope',
          question: 'Choose a scope',
        }],
      }],
    });
    await switching;

    expect(pane.pendingApprovals).toEqual([]);
    expect(pane.pendingUserInputs).toEqual([]);
  });

  it('sets thread error status from a thread:error_notice', async () => {
    await buildPane();

    emitWailsEvent('thread:error_notice', { threadId: 'thread-1', itemId: 'error-1' });

    expect(getThreadStatus('thread-1')).toBe('error');
  });

  it('projects provider:sends_pending onto a thread this client has no pane for', () => {
    __setTransportHelloForTest({
      protocolVersion: PROTOCOL_VERSION, capabilities: ['sends-pending.v1'], backendId: '', backendName: '',
      serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
    });
    try {
      emitWailsEvent('provider:sends_pending', { threadId: 'thread-unmounted', pending: true }, undefined, { sequence: 1 });
      expect(getThreadStatus('thread-unmounted')).toBe('running');
      emitWailsEvent('provider:sends_pending', { threadId: 'thread-unmounted', pending: false }, undefined, { sequence: 2 });
      expect(getThreadStatus('thread-unmounted')).toBe('idle');
    } finally {
      __setTransportHelloForTest(null);
    }
  });

  it("keeps this client's queued message running across the frames batched before its reply", async () => {
    __setTransportHelloForTest({
      protocolVersion: PROTOCOL_VERSION, capabilities: ['sends-pending.v1'], backendId: '', backendName: '',
      serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
    });
    const frame = (pending: boolean, sequence: number) => emitWailsEvent(
      'provider:sends_pending', { threadId: 'thread-queued', pending }, undefined, { sequence });
    try {
      setBindingMock('RegisterQueueItem', async () => ({
        id: 'queue:1', sendId: 'send-1', threadId: 'thread-queued', message: 'next', enqueuedAt: 1, attachmentIds: [],
        sendsPending: { pending: true, sequence: 4 },
      }));
      await registerQueueItem('thread-queued', 'next', { sendId: 'send-1' } as Parameters<typeof registerQueueItem>[2]);
      // The reply beat the batched frames; one written before it follows.
      frame(false, 3);
      expect(getThreadStatus('thread-queued')).toBe('running');
      // A gap marker on the channel carries no payload and changes nothing.
      emitWailsEvent('provider:sends_pending', null, undefined, { sequence: 4 });
      expect(getThreadStatus('thread-queued')).toBe('running');
      frame(false, 5);
      expect(getThreadStatus('thread-queued')).toBe('idle');
    } finally {
      __setTransportHelloForTest(null);
    }
  });

  it('sets thread error status for a thread this client has no row or pane for', async () => {
    await buildPane();

    // The whole point of the wildcard carrier: the Failed pill is read on
    // threads with no surface, which the narrowed transcript stream no
    // longer reaches.
    emitWailsEvent('thread:error_notice', { threadId: 'thread-unmounted', itemId: 'error-9' });

    expect(getThreadStatus('thread-unmounted')).toBe('error');
  });

  it('does not set thread error status from an error item upsert', async () => {
    await buildPane();

    // The item carries the prose; the badge is the notice's job. Keeping
    // both would double-fire on the watched thread and fire on neither for
    // an unwatched one.
    const item = makeItem({
      id: 'error-1',
      kind: 'error',
      role: 'system',
      summary: 'boom',
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: item.threadId, item });
    await nextFrame();

    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  // Durable Plan Ready is a derived column of the thread row, so the
  // backend broadcasts the whole row from every proposed-plan write
  // (the in-turn persist, the implemented mark, and the ensure-state
  // settles). The frontend no longer derives it from plan item upserts:
  // it cannot, for a thread it is not watching.
  it('raises cached durable Plan Ready from a thread:updated full row', async () => {
    const cached = makeThread({ id: 'thread-1', hasActionableProposedPlan: false });
    setBindingMock('ListThreads', async () => [cached]);
    await loadSidebarCatalogs();
    const pane = await buildPane(cached);

    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: { ...cached, hasActionableProposedPlan: true },
    });

    expect(getThreads()[0]?.hasActionableProposedPlan).toBe(true);
    expect(pane.thread?.hasActionableProposedPlan).toBe(true);
  });

  it('clears cached durable Plan Ready from a thread:updated full row', async () => {
    const cached = makeThread({ id: 'thread-1', hasActionableProposedPlan: true });
    setBindingMock('ListThreads', async () => [cached]);
    await loadSidebarCatalogs();
    const pane = await buildPane(cached);

    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: { ...cached, hasActionableProposedPlan: false },
    });

    expect(getThreads()[0]?.hasActionableProposedPlan).toBe(false);
    expect(pane.thread?.hasActionableProposedPlan).toBe(false);
  });

  it('does not move durable Plan Ready from a proposed-plan item upsert', async () => {
    const cached = makeThread({ id: 'thread-1', hasActionableProposedPlan: false });
    setBindingMock('ListThreads', async () => [cached]);
    await loadSidebarCatalogs();

    const item = makeItem({
      id: 'plan-1',
      threadId: 'thread-1',
      kind: 'tool_call',
      role: 'assistant',
      payloadKind: 'proposed_plan',
      status: 'completed',
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: item.threadId, item });
    await nextFrame();

    expect(getThreads()[0]?.hasActionableProposedPlan).toBe(false);
  });

  it('does not project thread running from ordered item_event upserts', async () => {
    await buildPane();

    const streamingItem = makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: streamingItem.threadId,
      item: streamingItem,
    });
    await nextFrame();
    expect(getThreadStatus('thread-1')).toBe('idle');

    const completedItem = makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'completed',
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: completedItem.threadId,
      item: completedItem,
    });
    await nextFrame();
    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('does not derive status from item rows while timeline upserts wait for the frame batch', async () => {
    const pane = await buildPane();

    const streamingItem = makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: streamingItem.threadId,
      item: streamingItem,
    });

    expect(getThreadStatus('thread-1')).toBe('idle');
    expect(pane.items).toEqual([]);

    await nextFrame();
    expect(pane.items.map((item) => item.id)).toEqual(['text-1']);
  });

  it('flushes item_event batches on a bounded timeout when animation frames are delayed', async () => {
    vi.useFakeTimers();
    vi.stubGlobal('requestAnimationFrame', vi.fn(() => 1));
    vi.stubGlobal('cancelAnimationFrame', vi.fn());
    try {
      const pane = await buildPane();

      const item = makeItem({ id: 'timeout-flush', kind: 'terminal_interaction' });
      emitWailsEvent('provider:item_event', {
        action: 'upsert',
        threadId: item.threadId,
        item,
      });

      expect(pane.items).toEqual([]);
      await vi.advanceTimersByTimeAsync(60);

      expect(pane.items.map((item) => item.id)).toEqual(['timeout-flush']);
    } finally {
      // The stubs replaced fake-timer globals, so they come off first.
      vi.unstubAllGlobals();
      vi.useRealTimers();
    }
  });

  it('flushes a Codex spawn/wait completion burst into the active pane before refresh', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a', provider: 'codex' }));
    const items = [
      makeItem({
        id: 'assistant-before-review',
        threadId: 'thread-a',
        itemIndex: 32,
        kind: 'assistant_text',
        summary: 'The diff is tiny.',
      }),
      makeItem({
        id: 'wait-review',
        threadId: 'thread-a',
        itemIndex: 33,
        kind: 'tool_call',
        toolName: 'wait_agent',
        summary: 'wait_agent',
        meta: JSON.stringify({
          input: {
            tool: 'wait_agent',
            receiverThreadIds: ['child-review'],
            agentsStates: {
              'child-review': { status: 'completed', message: 'Review finished' },
            },
          },
        }),
      }),
      makeItem({
        id: 'complete-wait-review',
        threadId: 'thread-a',
        itemIndex: 68,
        kind: 'tool_completion',
        toolName: 'wait_agent',
        completionOf: 'wait-review',
        payloadId: 'payload-wait-review',
        payloadKind: 'tool_call_result',
        summary: 'wait_agent',
      }),
      makeItem({
        id: 'complete-spawn-review',
        threadId: 'thread-a',
        itemIndex: 69,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        completionOf: 'spawn-review',
        payloadId: 'payload-wait-review',
        payloadKind: 'tool_call_result',
        summary: 'collab_agent: review -> done',
        meta: JSON.stringify({ wait_carrier_id: 'wait-review', item_status: 'completed' }),
      }),
      makeItem({
        id: 'assistant-after-review',
        threadId: 'thread-a',
        itemIndex: 70,
        kind: 'assistant_text',
        summary: 'The review caught one edge I agree with.',
      }),
    ];

    for (const item of items) {
      emitWailsEvent('provider:item_event', {
        action: 'upsert',
        threadId: item.threadId,
        item,
      });
    }

    expect(pane.items).toEqual([]);
    await nextFrame();

    expect(pane.items.map((item) => item.id)).toEqual([
      'assistant-before-review',
      'wait-review',
      'complete-wait-review',
      'complete-spawn-review',
      'assistant-after-review',
    ]);
  });

  it('flushes a queued item_event batch on listener cleanup', async () => {
    vi.useFakeTimers();
    vi.stubGlobal('requestAnimationFrame', vi.fn(() => 1));
    vi.stubGlobal('cancelAnimationFrame', vi.fn());
    try {
      const pane = await buildPane();

      const item = makeItem({ id: 'cancelled-flush', kind: 'terminal_interaction' });
      emitWailsEvent('provider:item_event', {
        action: 'upsert',
        threadId: item.threadId,
        item,
      });
      cleanup();
      cleanup = () => {};

      await vi.advanceTimersByTimeAsync(60);

      expect(pane.items.map((entry) => entry.id)).toEqual(['cancelled-flush']);
    } finally {
      // The stubs replaced fake-timer globals, so they come off first.
      vi.unstubAllGlobals();
      vi.useRealTimers();
    }
  });

  it('applies same-frame upsert bursts as one timeline revision', async () => {
    const pane = await buildPane();
    const revisionBeforeBurst = pane.timelineRevision;

    const first = makeItem({ id: 'wait-1', kind: 'terminal_interaction', itemIndex: 2 });
    const second = makeItem({ id: 'wait-2', kind: 'terminal_interaction', itemIndex: 1 });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: first.threadId, item: first });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: second.threadId, item: second });

    expect(pane.items).toEqual([]);
    await nextFrame();

    expect(pane.items.map((item) => item.id)).toEqual(['wait-2', 'wait-1']);
    expect(pane.timelineRevision).toBe(revisionBeforeBurst + 1);
  });

  it('ignores stale item_event deltas after the item has completed', async () => {
    const pane = await buildPane();

    const streamingItem = makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'yield ',
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: streamingItem.threadId,
      item: streamingItem,
    });
    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: 'timeouts',
      updatedAt: 2,
    });
    await nextFrame();
    pane.__flushItemSmoothersForTest();
    expect(pane.items.find((item) => item.id === 'text-1')?.summary).toBe('yield timeouts');

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-1',
      item: makeItem({
        id: 'text-1',
        kind: 'assistant_text',
        status: 'completed',
        summary: 'yield timeouts',
      }),
    });
    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: ' stale',
      updatedAt: 3,
    });
    await nextFrame();
    pane.__flushItemSmoothersForTest();

    expect(pane.items.find((item) => item.id === 'text-1')?.summary).toBe('yield timeouts');
  });

  it('coalesces contiguous deltas without crossing upsert boundaries', async () => {
    const pane = await buildPane();

    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: 'pre ',
      updatedAt: 1,
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-1',
      item: makeItem({
        id: 'text-1',
        kind: 'assistant_text',
        status: 'streaming',
        summary: 'base ',
      }),
    });
    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: 'post',
      updatedAt: 2,
    });
    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: ' stream',
      updatedAt: 3,
    });
    await nextFrame();
    pane.__flushItemSmoothersForTest();

    // The events.ts batch flushes pending deltas around every upsert
    // boundary (`flushPendingDeltas()` at the upsert, then
    // `flushPendingUpserts()` before the next delta queues). Under the
    // collapsed architecture the upsert REPLACES `items[i]` with its
    // canonical summary — the upsert is authoritative and supersedes
    // any unflushed deltas before it. Deltas after the upsert append
    // to the upsert's summary. The "doesn't cross" contract is: the
    // post-upsert delta group sees the upsert's base, not the
    // pre-upsert delta state.
    expect(pane.items.find((item) => item.id === 'text-1')?.summary).toBe('base post stream');
  });

  it('applies item_event meta to the matching row and replaces by reference', async () => {
    const pane = await buildPane();
    const base = makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'see src/foo.ts and more',
      meta: '',
    });
    pane.upsertItem(base);
    const before = pane.items.find((item) => item.id === 'text-1');
    expect(before).toBeDefined();

    const metaJson = '{"pathRefs":[{"path":"src/foo.ts"}]}';
    emitWailsEvent('provider:item_event', {
      action: 'meta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      meta: metaJson,
      updatedAt: 5,
    });
    await nextFrame();

    const after = pane.items.find((item) => item.id === 'text-1');
    expect(after?.meta).toBe(metaJson);
    // ChatMarkdown derives its path-link extension from item.meta and
    // re-runs only when the reference changes — mutating in place would
    // not trigger the $derived rebuild and links would stay raw until
    // the next upsert.
    expect(after).not.toBe(before);
    // The producer (UpdateItemMeta) intentionally does not bump
    // updated_at; the frontend must preserve it so the size priors + thread
    // cache don't treat this re-render as a content change.
    expect(after?.updatedAt).toBe(before?.updatedAt);
    expect(after?.summary).toBe(before?.summary);
  });

  it('flushes pending deltas before applying item_event meta', async () => {
    const pane = await buildPane();
    pane.upsertItem(makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'see src/foo.ts',
      meta: '',
    }));

    // Same-batch delta + meta. The meta must land against the appended
    // text the user has already seen, so deltas have to flush FIRST.
    // End-state assertions (summary + meta) can't discriminate ordering
    // because `applyItemDelta` and `applyItemMeta` both spread from the
    // current row and preserve non-target fields — flipping their call
    // order produces the same final summary/meta. Spy on both methods
    // so the test asserts the actual call sequence the flush contract
    // promises, not just an incidentally-equivalent end state.
    const deltaSpy = vi.spyOn(pane, 'applyItemDelta');
    const metaSpy = vi.spyOn(pane, 'applyItemMeta');

    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: ' padding',
      updatedAt: 4,
    });
    emitWailsEvent('provider:item_event', {
      action: 'meta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      meta: '{"pathRefs":[{"path":"src/foo.ts"}]}',
      updatedAt: 5,
    });
    await nextFrame();
    pane.__flushItemSmoothersForTest();

    expect(deltaSpy).toHaveBeenCalledOnce();
    expect(metaSpy).toHaveBeenCalledOnce();
    // Vitest exposes invocationCallOrder on every spy; it's a monotonic
    // counter across all spies. Asserting delta < meta proves the
    // flush loop ran the pending delta queue before applying the meta.
    expect(deltaSpy.mock.invocationCallOrder[0]).toBeLessThan(
      metaSpy.mock.invocationCallOrder[0],
    );

    const row = pane.items.find((item) => item.id === 'text-1');
    expect(row?.summary).toBe('see src/foo.ts padding');
    expect(row?.meta).toBe('{"pathRefs":[{"path":"src/foo.ts"}]}');
  });

  it('flushes pending upserts in the same batch before applying meta', async () => {
    const pane = await buildPane();

    // No prior upsert via pane.upsertItem — the row is created by the
    // queued upsert in the same batch as the meta. Both arrive in one
    // microtask; the meta event references the new row by id, so the
    // upsert MUST flush before the meta or applyItemMeta finds no
    // index and drops silently.
    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-1',
      item: makeItem({
        id: 'text-1',
        kind: 'assistant_text',
        status: 'streaming',
        summary: 'see src/foo.ts',
        meta: '',
      }),
    });
    emitWailsEvent('provider:item_event', {
      action: 'meta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      meta: '{"pathRefs":[{"path":"src/foo.ts"}]}',
      updatedAt: 5,
    });
    await nextFrame();

    const row = pane.items.find((item) => item.id === 'text-1');
    expect(row?.meta).toBe('{"pathRefs":[{"path":"src/foo.ts"}]}');
  });

  it('ignores item_event meta for a thread without a matching pane', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    pane.upsertItem(makeItem({
      id: 'text-1',
      threadId: 'thread-a',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'stable',
      meta: '',
    }));

    emitWailsEvent('provider:item_event', {
      action: 'meta',
      threadId: 'thread-other',
      itemId: 'text-1',
      kind: 'assistant_text',
      meta: '{"pathRefs":[{"path":"src/foo.ts"}]}',
      updatedAt: 5,
    });
    await nextFrame();

    expect(pane.items.find((item) => item.id === 'text-1')?.meta).toBe('');
  });

  it('drops item_event meta payloads that fail validation', async () => {
    const pane = await buildPane();
    pane.upsertItem(makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'stable',
      meta: '',
    }));

    emitWailsEvent('provider:item_event', {
      action: 'meta',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      // meta intentionally non-string to trip isBoundedString
      meta: { pathRefs: [{ path: 'src/foo.ts' }] },
      updatedAt: 5,
    });
    await nextFrame();

    expect(pane.items.find((item) => item.id === 'text-1')?.meta).toBe('');
  });

  it('drops item_event patches that carry no row revision', async () => {
    const pane = await buildPane();
    pane.upsertItem(makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'stable',
      rev: -1,
    }));

    // The settle patch is the only place a streaming row (sent unstamped
    // at rev -1 because its wire summary was blanked) gets its real
    // revision, so a patch without one is refused rather than applied as
    // a row nothing can describe.
    emitWailsEvent('provider:item_event', {
      action: 'patch',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      patch: { status: 'completed', updatedAt: 5 },
    });
    await nextFrame();

    const untouched = pane.items.find((item) => item.id === 'text-1');
    expect(untouched?.status).toBe('streaming');
    expect(untouched?.rev).toBe(-1);

    emitWailsEvent('provider:item_event', {
      action: 'patch',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      patch: { rev: 12, status: 'completed', updatedAt: 5 },
    });
    await nextFrame();

    const settled = pane.items.find((item) => item.id === 'text-1');
    expect(settled?.status).toBe('completed');
    expect(settled?.rev).toBe(12);
  });

  it('drops item_event payloads with unknown actions', async () => {
    const pane = await buildPane();
    pane.upsertItem(makeItem({
      id: 'text-1',
      kind: 'assistant_text',
      status: 'streaming',
      summary: 'stable',
    }));

    emitWailsEvent('provider:item_event', {
      action: 'mystery',
      threadId: 'thread-1',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: ' mutated',
      updatedAt: 2,
    });
    await nextFrame();

    expect(pane.items.find((item) => item.id === 'text-1')?.summary).toBe('stable');
  });

  it('does not re-read a thread window for a resync item event', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1' }));
    const liveState = setBindingMock('GetThreadLiveState', async (threadId: string) => ({
      threadId, activeTurn: null, queueItems: [], interactive: { approvals: [], userInputs: [] }, todo: null,
    }));
    const slice = setBindingMock('ListThreadSliceAround', async () => ({ items: [], hasMoreOlder: false, hasMoreNewer: false }));

    emitWailsEvent('provider:item_event', { action: 'resync', threadId: 'thread-1' });
    await nextFrame();
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(pane.threadId).toBe('thread-1');
    expect(liveState).not.toHaveBeenCalled();
    expect(slice).not.toHaveBeenCalled();
  });

  it('updates cached thread rows from thread:updated', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({
        id: 'thread-1',
        title: 'Old',
        model: 'claude-sonnet-4-6',
        lastReadAt: 300,
        latestTurnCompletedAt: 300,
      }),
    ]);
    await loadSidebarCatalogs();

    const pane = await buildPane(makeThread({
      id: 'thread-1',
      title: 'Old',
      model: 'claude-sonnet-4-6',
      lastReadAt: 200,
      latestTurnCompletedAt: 200,
    }));
    await loadSidebarCatalogs();

    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({
        id: 'thread-1',
        title: 'New title',
        model: 'claude-opus-4-1',
        lastReadAt: 100,
        latestTurnCompletedAt: 100,
      }),
    });

    expect(pane.thread?.title).toBe('New title');
    expect(pane.thread?.model).toBe('claude-opus-4-1');
    expect(pane.thread?.lastReadAt).toBe(300);
    expect(pane.thread?.latestTurnCompletedAt).toBe(300);
    expect(getThreads()[0]?.title).toBe('New title');
    expect(getThreads()[0]?.model).toBe('claude-opus-4-1');
    expect(getThreads()[0]?.lastReadAt).toBe(300);
    expect(getThreads()[0]?.latestTurnCompletedAt).toBe(300);
  });

  it("carries group membership on a SetThreadGroup 'full' row", async () => {
    // SetThreadGroup emits a full row per touched thread rather than a
    // patch, so the sidebar's group membership arrives on this path and
    // nowhere else — including for a second connected client.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', pinnedAt: 900, pinGroup: 1 }),
    ]);
    await loadSidebarCatalogs();
    const pane = await buildPane(makeThread({ id: 'thread-1', pinnedAt: 900, pinGroup: 1 }));

    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({ id: 'thread-1', groupId: 'group-1' }),
    });

    expect(getThreads()[0]?.groupId).toBe('group-1');
    // Grouping strips the pin, and the row is the whole truth here.
    expect(getThreads()[0]?.pinnedAt).toBeUndefined();
    expect(pane.thread?.groupId).toBe('group-1');
  });

  it('merges a sessionRef patch into the sidebar row and pane copies', async () => {
    // A thread created mid-run has no sessionRef until the provider's
    // system/init assigns one; the backend announces the assignment as
    // a thread:updated patch. The sidebar row is what gates the Fork
    // context-menu item, so both copies must pick it up.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', title: 'Fresh' }),
    ]);
    await loadSidebarCatalogs();
    const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Fresh' }));
    expect(getThreads()[0]?.sessionRef).toBeUndefined();

    emitWailsEvent('thread:updated', {
      action: 'patch',
      id: 'thread-1',
      sessionRef: 'session-abc',
    });

    expect(getThreads()[0]?.sessionRef).toBe('session-abc');
    expect(pane.thread?.sessionRef).toBe('session-abc');
    expect(getThreads()[0]?.title).toBe('Fresh');
  });

  // The convergence half of "every persisted thread-row mutation emits".
  // These four exercise the case the RPC return value cannot reach: a
  // client that did NOT issue the mutation. Each drives a row this pane
  // never touched and asserts the store lands where the mutating client's
  // own optimistic apply would have put it.
  describe('thread:updated converges a client that did not mutate', () => {
    it("applies every field a full row carries, not just the mutating client's field", async () => {
      setBindingMock('ListThreads', async () => [
        makeThread({
          id: 'thread-1',
          title: 'Before',
          model: 'claude-sonnet-4-6',
          reasoningEffort: 'medium',
          fastMode: false,
          contextWindow: 200000,
          branch: 'main',
          workspacePath: '/repo',
        }),
      ]);
      await loadSidebarCatalogs();

      emitWailsEvent('thread:updated', {
        action: 'full',
        thread: makeThread({
          id: 'thread-1',
          title: 'After',
          model: 'claude-opus-4-1',
          reasoningEffort: 'xhigh',
          fastMode: true,
          contextWindow: 1000000,
          branch: 'feature/live',
          workspacePath: '/repo/wt',
          pinnedAt: 42,
          pinGroup: 1,
        }),
      });

      const row = getThreads()[0];
      expect(row?.title).toBe('After');
      expect(row?.model).toBe('claude-opus-4-1');
      expect(row?.reasoningEffort).toBe('xhigh');
      expect(row?.fastMode).toBe(true);
      expect(row?.contextWindow).toBe(1000000);
      expect(row?.branch).toBe('feature/live');
      expect(row?.workspacePath).toBe('/repo/wt');
      expect(row?.pinnedAt).toBe(42);
      expect(row?.pinGroup).toBe(1);
    });

    it('inserts a row this client has never seen from a listed event', async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1' })]);
      await loadSidebarCatalogs();
      expect(getThreads().map((t) => t.id)).toEqual(['thread-1']);

      emitWailsEvent('thread:updated', {
        action: 'listed',
        thread: makeThread({ id: 'thread-new', title: 'Made elsewhere' }),
      });

      expect(getThreads().map((t) => t.id)).toEqual(['thread-new', 'thread-1']);
      expect(getThreads()[0]?.title).toBe('Made elsewhere');

      // A second listed frame for the same row (this client's own echo of
      // a creation it already prepended) must not duplicate it.
      emitWailsEvent('thread:updated', {
        action: 'listed',
        thread: makeThread({ id: 'thread-new', title: 'Made elsewhere' }),
      });
      expect(getThreads().map((t) => t.id)).toEqual(['thread-new', 'thread-1']);
    });

    it('drops the row from the sidebar on unlisted and on deleted', async () => {
      setBindingMock('ListThreads', async () => [
        makeThread({ id: 'thread-1' }),
        makeThread({ id: 'thread-2' }),
      ]);
      await loadSidebarCatalogs();

      emitWailsEvent('thread:updated', {
        action: 'unlisted',
        thread: makeThread({ id: 'thread-1', archived: true }),
      });
      expect(getThreads().map((t) => t.id)).toEqual(['thread-2']);

      emitWailsEvent('thread:updated', { action: 'deleted', id: 'thread-2' });
      expect(getThreads()).toEqual([]);
    });

    it("moves a pane showing an assistant's old thread to the one its handoff listed", async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' }));
      const successor = makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' });
      setBindingMock('GetThread', async () => successor);

      emitWailsEvent('thread:updated', { action: 'listed', thread: successor });
      emitWailsEvent('thread:updated', {
        action: 'unlisted',
        thread: makeThread({ id: 'thread-1', title: 'Ops', archived: true, pastAgentId: 'agent-1' }),
        handOffTo: 'thread-2',
      });

      await vi.waitFor(() => expect(pane.threadId).toBe('thread-2'));
      expect(getThreads().map((t) => t.id)).toEqual(['thread-2']);
    });

    it("moves a pane on a handoff whose old thread was unarchived first, and keeps that row listed", async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' }));
      const successor = makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' });
      setBindingMock('GetThread', async () => successor);

      emitWailsEvent('thread:updated', { action: 'listed', thread: successor });
      emitWailsEvent('thread:updated', {
        action: 'full',
        thread: makeThread({ id: 'thread-1', title: 'Ops', archived: false, pastAgentId: 'agent-1' }),
        handOffTo: 'thread-2',
      });

      await vi.waitFor(() => expect(pane.threadId).toBe('thread-2'));
      expect(getThreads().map((t) => t.id).sort()).toEqual(['thread-1', 'thread-2']);
      expect(getThreads().find((t) => t.id === 'thread-1')?.pastAgentId).toBe('agent-1');
    });

    it("moves a pane on a handoff whose frame was lost, from the catalog naming the assistant's new thread", async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' }));
      const successor = makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' });
      setBindingMock('GetThread', async () => successor);

      // No frame: the next catalog lists the new thread and not the old one.
      setBindingMock('ListThreads', async () => [successor]);
      await loadSidebarCatalogs();

      await vi.waitFor(() => expect(pane.threadId).toBe('thread-2'));
    });

    it("moves a pane on a handoff whose unlisted frame was lost after the new thread's listed frame", async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' }));
      const successor = makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' });
      setBindingMock('GetThread', async () => successor);

      emitWailsEvent('thread:updated', { action: 'listed', thread: successor });
      setBindingMock('ListThreads', async () => [successor]);
      await loadSidebarCatalogs();

      await vi.waitFor(() => expect(pane.threadId).toBe('thread-2'));
    });

    it('moves a pane to the new thread from a catalog read while the handoff ran, listing both as current', async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' }));
      const successor = makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' });
      setBindingMock('GetThread', async () => successor);

      // The list holds the new thread as current and the old one as past.
      setBindingMock('ListThreads', async () => [successor, makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();

      expect(getThreads().find((t) => t.id === 'thread-1')?.pastAgentId).toBe('agent-1');
      await vi.waitFor(() => expect(pane.threadId).toBe('thread-2'));
    });

    it('keeps a pane a live handoff moved when a catalog read from before the handoff lands', async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' }));
      const successor = makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' });
      setBindingMock('GetThread', async () => successor);
      let answer!: (rows: unknown[]) => void;
      setBindingMock('ListThreads', () => new Promise((resolve) => { answer = resolve; }));
      const read = loadSidebarCatalogs();
      await vi.waitFor(() => expect(answer).toBeDefined());

      emitWailsEvent('thread:updated', { action: 'listed', thread: successor });
      emitWailsEvent('thread:updated', {
        action: 'unlisted',
        thread: makeThread({ id: 'thread-1', title: 'Ops', archived: true, pastAgentId: 'agent-1' }),
        handOffTo: 'thread-2',
      });
      await vi.waitFor(() => expect(pane.threadId).toBe('thread-2'));
      answer([makeThread({ id: 'thread-1', title: 'Ops', agentId: 'agent-1' })]);
      await read;

      expect(getThreads().map((t) => t.id)).toEqual(['thread-2']);
      expect(pane.threadId).toBe('thread-2');
    });

    it("leaves a pane opened on an assistant's past thread where it is when the catalog lands", async () => {
      setBindingMock('ListThreads', async () => [
        makeThread({ id: 'thread-1', title: 'Ops', pastAgentId: 'agent-1' }),
        makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' }),
      ]);
      await loadSidebarCatalogs();
      const pane = await buildPane(makeThread({ id: 'thread-1', title: 'Ops', pastAgentId: 'agent-1' }));

      await loadSidebarCatalogs();

      expect(pane.threadId).toBe('thread-1');
      expect(findPaneShowingThread('thread-2')).toBeNull();
    });

    it("closes the pane of an assistant's past thread archived again, which no handoff names", async () => {
      setBindingMock('ListThreads', async () => [
        makeThread({ id: 'thread-1', title: 'Ops', pastAgentId: 'agent-1' }),
        makeThread({ id: 'thread-2', title: 'Ops', agentId: 'agent-1' }),
      ]);
      await loadSidebarCatalogs();
      await buildPane(makeThread({ id: 'thread-1', title: 'Ops', pastAgentId: 'agent-1' }));

      emitWailsEvent('thread:updated', {
        action: 'unlisted',
        thread: makeThread({ id: 'thread-1', title: 'Ops', archived: true, pastAgentId: 'agent-1' }),
      });

      expect(findPaneShowingThread('thread-1')).toBeNull();
      expect(findPaneShowingThread('thread-2')).toBeNull();
    });

    it('closes the pane of an archived thread that no handoff replaced', async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1', agentId: 'agent-1' })]);
      await loadSidebarCatalogs();
      await buildPane(makeThread({ id: 'thread-1', agentId: 'agent-1' }));

      emitWailsEvent('thread:updated', { action: 'unlisted', thread: makeThread({ id: 'thread-1', archived: true, agentId: 'agent-1' }) });

      expect(findPaneShowingThread('thread-1')).toBeNull();
    });

    it('closes a pane whose thread was deleted elsewhere', async () => {
      const pane = await buildPane(makeThread({ id: 'thread-1' }));
      expect(pane.threadId).toBe('thread-1');

      emitWailsEvent('thread:updated', { action: 'deleted', id: 'thread-1' });

      expect(findPaneShowingThread('thread-1')).toBeNull();
    });

    it('takes an emptied thread off the sidebar and keeps the pane showing it', async () => {
      const thread = makeThread({ id: 'thread-1', isDraft: true });
      setBindingMock('ListThreads', async () => [thread, makeThread({ id: 'thread-2' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);
      const removed: string[] = [];
      const stopObserving = onThreadDrop('removed', (id) => removed.push(id));

      emitWailsEvent('thread:updated', { action: 'emptied', thread: { ...thread, title: 'Renamed' } });

      expect(getThreads().map((t) => t.id)).toEqual(['thread-2']);
      expect(findPaneShowingThread('thread-1')).toBe(pane);
      expect(pane.thread?.title).toBe('Renamed');
      // The thread still exists, so its per-thread state stays.
      expect(removed).toEqual([]);

      emitWailsEvent('thread:updated', { action: 'listed', thread: { ...thread, title: 'Renamed' } });
      expect(getThreads().map((t) => t.id)).toEqual(['thread-1', 'thread-2']);
      stopObserving();
    });

    it('keeps an owned worker off the sidebar whatever frame announces it, and a pane on it open', async () => {
      const worker = makeThread({ id: 'worker', placement: 'standalone' });
      setBindingMock('ListThreads', async () => [worker, makeThread({ id: 'thread-2' })]);
      await loadSidebarCatalogs();
      const pane = await buildPane(worker);
      const removed: string[] = [];
      const stopObserving = onThreadDrop('removed', (id) => removed.push(id));
      const sidebar = () => getThreads().filter(sidebarListsThread).map((t) => t.id);
      expect(sidebar()).toEqual(['worker', 'thread-2']);

      // A placement write that makes it owned announces it `full`: the
      // sidebar drops it, the pane stays and follows the row.
      emitWailsEvent('thread:updated', { action: 'full', thread: { ...worker, placement: 'owned', title: 'Owned' } });
      expect(sidebar()).toEqual(['thread-2']);
      expect(findPaneShowingThread('worker')).toBe(pane);
      expect(pane.thread?.placement).toBe('owned');

      // A draft or worktree write that takes it off the listing.
      emitWailsEvent('thread:updated', { action: 'emptied', thread: { ...worker, placement: 'owned' } });
      expect(sidebar()).toEqual(['thread-2']);
      expect(findPaneShowingThread('worker')).toBe(pane);

      // A listing frame never makes an owned worker a sidebar row.
      emitWailsEvent('thread:updated', { action: 'listed', thread: { ...worker, placement: 'owned' } });
      expect(sidebar()).toEqual(['thread-2']);
      expect(findPaneShowingThread('worker')).toBe(pane);
      expect(removed).toEqual([]);

      // Show in Sidebar lists it again.
      emitWailsEvent('thread:updated', { action: 'listed', thread: { ...worker, placement: 'standalone' } });
      expect(sidebar()).toEqual(['worker', 'thread-2']);
      stopObserving();
    });

    it('evicts an empty draft during local cleanup but lets its composer restage, releasing on failure', async () => {
      const thread = makeThread({ id: 'thread-1', isDraft: true });
      setBindingMock('ListThreads', async () => [thread]);
      await loadSidebarCatalogs();
      const pane = await buildPane(thread);

      await expect(withEmptyDraftCleanup(thread.id, async () => {
        emitWailsEvent('thread:updated', { action: 'deleted', id: thread.id });
        expect(getThreads()).toEqual([]);
        expect(findPaneShowingThread(thread.id)).toBe(pane);
        throw new Error('cleanup interrupted');
      }, async (deleted) => {
        expect(deleted).toBe(true);
        throw new Error('restoration failed');
      })).rejects.toThrow('restoration failed');

      expect(findPaneShowingThread(thread.id)).toBeNull();
      // The completed claim cannot retain a later pane on the same ID.
      await buildPane(thread);
      emitWailsEvent('thread:updated', { action: 'deleted', id: thread.id });
      expect(findPaneShowingThread(thread.id)).toBeNull();
    });

    it('leaves a full row for an unknown thread alone', async () => {
      setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1' })]);
      await loadSidebarCatalogs();

      // 'full' says what the row IS, never that it belongs in the sidebar:
      // listing also depends on items and draft content, which only the
      // backend knows. Inventing the row here would show a draft the
      // mutating client's own sidebar does not.
      emitWailsEvent('thread:updated', {
        action: 'full',
        thread: makeThread({ id: 'thread-unknown' }),
      });

      expect(getThreads().map((t) => t.id)).toEqual(['thread-1']);
    });
  });

  it('projects a model fallback without overwriting the requested model', async () => {
    const pane = await buildPane(makeThread({
      id: 'thread-1',
      provider: 'claude',
      model: 'claude-fable-5',
    }));

    emitWailsEvent('provider:model_fallback', {
      threadId: 'thread-1',
      requestedModel: 'claude-fable-5',
      effectiveModel: 'claude-opus-4-8',
      reason: 'Fable safeguards flagged this message.',
      category: 'cyber',
      revision: 1,
    });

    expect(pane.thread?.model).toBe('claude-fable-5');
    expect(pane.activeModel).toBe('claude-opus-4-8');

    emitWailsEvent('provider:model_fallback', { threadId: 'thread-1', revision: 2 });
    expect(pane.activeModel).toBe('claude-fable-5');

    emitWailsEvent('provider:model_fallback', {
      threadId: 'thread-1',
      effectiveModel: 'claude-opus-4-8',
      revision: 1,
    });
    expect(pane.activeModel).toBe('claude-fable-5');
  });

  it.each([
    ['patches the sidebar row and every matching pane from thread:mode_changed, and toasts when needsReconnect', true,
      [expect.objectContaining({ type: 'warning', message: expect.stringContaining('plan') })]],
    ['patches without a toast from thread:mode_changed when needsReconnect is false', false, []],
  ])('%s', async (_name, needsReconnect, toasts) => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', mode: 'chat' }),
    ]);
    await loadSidebarCatalogs();
    const pane = await buildPane(makeThread({ id: 'thread-1', mode: 'chat' }));
    const toastCountBefore = getToasts().length;

    emitWailsEvent('thread:mode_changed', { threadId: 'thread-1', mode: 'plan', needsReconnect });

    expect(getThreads()[0]?.mode).toBe('plan');
    expect(pane.thread?.mode).toBe('plan');
    expect(getToasts().slice(toastCountBefore)).toEqual(toasts);
  });

  it('patches the sidebar row and every matching pane from thread:runtime_mode_changed', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', runtimeMode: 'approval-required' }),
    ]);
    await loadSidebarCatalogs();
    const paneA = await buildPane(makeThread({ id: 'thread-1', runtimeMode: 'approval-required' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-2', runtimeMode: 'approval-required' }), [], 'b');

    emitWailsEvent('thread:runtime_mode_changed', {
      threadId: 'thread-1',
      runtimeMode: 'full-access',
      needsReconnect: false,
    });

    expect(getThreads()[0]?.runtimeMode).toBe('full-access');
    expect(paneA.thread?.runtimeMode).toBe('full-access');
    expect(paneB.thread?.runtimeMode).toBe('approval-required');
  });

  it('does NOT bump cached project activity from non-user_text item_event upserts', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
      makeThread({ id: 'thread-fresh', projectId: 'project-fresh', updatedAt: 9000 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
      projectWithCounts('project-fresh', 9000),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();
    const pane = await buildPane(makeThread({
      id: 'thread-stale',
      projectId: 'project-stale',
      updatedAt: 100,
    }));

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-stale',
      item: makeItem({
        id: 'item-new',
        threadId: 'thread-stale',
        kind: 'assistant_text',
        updatedAt: 10_000,
      }),
    });
    await nextFrame();

    // assistant_text upserts must not advance the sidebar activity —
    // that's the bug fix for "sidebar reshuffles on every chunk".
    expect(liveThreadActivity('thread-stale')).toBe(100);
    expect(pane.thread?.updatedAt).toBe(100);
    expect(liveProjectActivity('project-stale')).toBe(100);
  });

  it('bumps a spawned thread\'s own project, and no project for an assistant or its helper', async () => {
    // Project work lists in its own project under the assistant's row
    // there; the assistant and its helpers live outside every project.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'agent', projectId: '', agentId: 'ops', updatedAt: 100 }),
      makeThread({ id: 'helper', projectId: '', helperOfAgentId: 'ops', spawnedByThreadId: 'agent', updatedAt: 100 }),
      makeThread({ id: 'child', projectId: 'project-child', spawnedByThreadId: 'agent', updatedAt: 100 }),
      makeThread({ id: 'plain', projectId: 'project-other', updatedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-child', 100),
      projectWithCounts('project-other', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();
    const complete = (threadId: string, completedAt: number) => emitWailsEvent('provider:turn_completed', {
      threadId, turnId: 'turn-1', turnIndex: 0, startedAt: 150,
      completedAt, stopReason: 'end_turn', assistantMessageId: '', tokenUsage: '',
    });

    complete('child', 5000);
    expect(liveProjectActivity('project-child')).toBe(5000);
    complete('agent', 6000);
    complete('helper', 7000);
    expect(liveProjectActivity('project-child')).toBe(5000);
    expect(liveProjectActivity('project-other')).toBe(100);
    complete('plain', 8000);
    expect(liveProjectActivity('project-other')).toBe(8000);
  });

  it('does NOT bump cached project activity from item_event deltas', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
      makeThread({ id: 'thread-fresh', projectId: 'project-fresh', updatedAt: 9000 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
      projectWithCounts('project-fresh', 9000),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    emitWailsEvent('provider:item_event', {
      action: 'delta',
      threadId: 'thread-stale',
      itemId: 'text-1',
      kind: 'assistant_text',
      delta: 'streamed',
      updatedAt: 10_000,
    });
    await nextFrame();

    // Streaming deltas are the most-frequent firing path; they must
    // never advance the sidebar timestamp.
    expect(liveThreadActivity('thread-stale')).toBe(100);
    expect(liveProjectActivity('project-stale')).toBe(100);
  });

  // The user_text sidebar bump rides a thread:updated PATCH carrying
  // `updatedAt` and nothing else. Which user_text persists produce one is
  // the backend's call (triage.userTextCountsAsThreadActivity: top-level,
  // not wire-only) — wire-only and subagent-parented rows simply never
  // emit a patch, so the frontend has no predicate left to get wrong.
  it('bumps cached project activity from a thread:updated activity patch', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
      makeThread({ id: 'thread-fresh', projectId: 'project-fresh', updatedAt: 9000 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
      projectWithCounts('project-fresh', 9000),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();
    const pane = await buildPane(makeThread({
      id: 'thread-stale',
      projectId: 'project-stale',
      updatedAt: 100,
    }));

    emitWailsEvent('thread:updated', {
      action: 'patch',
      id: 'thread-stale',
      updatedAt: 10_000,
    });

    expect(liveThreadActivity('thread-stale')).toBe(10_000);
    // Neither the row array nor pane.thread is replaced by an activity
    // beat — per-beat object churn re-rendered every pane.thread reader.
    expect(pane.thread?.updatedAt).toBe(100);
    expect(getThreads().find((thread) => thread.id === 'thread-stale')?.updatedAt).toBe(100);
    expect(liveProjectActivity('project-stale')).toBe(10_000);
  });

  it('does NOT bump cached project activity from user_text item upserts', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    emitWailsEvent('provider:item_event', {
      action: 'upsert',
      threadId: 'thread-stale',
      item: makeItem({
        id: 'user:0',
        threadId: 'thread-stale',
        kind: 'user_text',
        updatedAt: 10_000,
      }),
    });
    await nextFrame();

    expect(liveThreadActivity('thread-stale')).toBe(100);
    expect(liveProjectActivity('project-stale')).toBe(100);
  });

  it('clears an error badge from a thread:updated activity patch', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
    ]);
    await loadSidebarCatalogs();
    emitWailsEvent('thread:error_notice', { threadId: 'thread-stale', itemId: 'error-1' });
    expect(getThreadStatus('thread-stale')).toBe('error');

    emitWailsEvent('thread:updated', {
      action: 'patch',
      id: 'thread-stale',
      updatedAt: 10_000,
    });

    expect(getThreadStatus('thread-stale')).toBe('idle');
  });

  it('applies an activity patch for a thread this client holds no row for', async () => {
    setBindingMock('ListThreads', async () => []);
    await loadSidebarCatalogs();
    emitWailsEvent('thread:error_notice', { threadId: 'thread-unlisted', itemId: 'error-1' });

    // The patch branch's cached-row guard covers the FIELD merges only:
    // the activity bump and the badge clear both self-guard and must run
    // for a thread the sidebar has not listed.
    emitWailsEvent('thread:updated', {
      action: 'patch',
      id: 'thread-unlisted',
      updatedAt: 10_000,
      title: 'ignored without a row',
    });

    expect(getThreadStatus('thread-unlisted')).toBe('idle');
    expect(getThreads().find((thread) => thread.id === 'thread-unlisted')).toBeUndefined();
  });

  it('bumps cached project activity on provider:turn_completed', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-stale',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 100,
      completedAt: 12_000,
      stopReason: 'end_turn',
      assistantMessageId: '',
      tokenUsage: '',
      aborted: false,
      errorMessage: '',
    });
    await nextFrame();

    expect(liveThreadActivity('thread-stale')).toBe(12_000);
    expect(liveProjectActivity('project-stale')).toBe(12_000);
  });

  it('does NOT bump cached project activity when provider:turn_completed is internal', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({
        id: 'thread-stale',
        projectId: 'project-stale',
        updatedAt: 100,
        latestTurnCompletedAt: 100,
      }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-stale',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 100,
      completedAt: 12_000,
      stopReason: 'end_turn',
      assistantMessageId: '',
      tokenUsage: '',
      aborted: false,
      errorMessage: '',
      countsAsActivity: false,
    });
    await nextFrame();

    expect(liveThreadActivity('thread-stale')).toBe(100);
    expect(getThreads().find((thread) => thread.id === 'thread-stale')?.latestTurnCompletedAt).toBe(100);
    expect(liveProjectActivity('project-stale')).toBe(100);
  });

  it('keeps a quiet tick from moving the thread, and its row from lighting Completed', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-tick', projectId: 'project-tick', updatedAt: 100, lastReadAt: 150, latestTurnCompletedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-tick', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    // The row triage sent before the event: the read marker it kept past
    // the tick's completion.
    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({ id: 'thread-tick', projectId: 'project-tick', updatedAt: 100, lastReadAt: 12_000, latestTurnCompletedAt: 12_000 }),
    });
    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-tick',
      turnId: 'turn-2',
      turnIndex: 1,
      startedAt: 11_000,
      completedAt: 12_000,
      stopReason: 'end_turn',
      countsAsActivity: true,
      quiet: true,
    });
    await nextFrame();

    expect(liveThreadActivity('thread-tick')).toBe(100);
    expect(liveProjectActivity('project-tick')).toBe(100);
    const row = getThreads().find((thread) => thread.id === 'thread-tick');
    expect(row?.latestTurnCompletedAt).toBe(12_000);
    expect(hasUnread(row!)).toBe(false);
  });

  it('bumps cached project activity on provider:approval request', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();
    await buildPane(makeThread({
      id: 'thread-stale',
      projectId: 'project-stale',
      updatedAt: 100,
    }));

    const requestedAt = Date.now();
    emitWailsEvent('provider:approval', {
      action: 'request',
      threadId: 'thread-stale',
      requestedAt,
      request: {
        requestId: 'req-1',
        threadId: 'thread-stale',
        turnId: 'turn-1',
        kind: 'tool_call',
        toolName: 'Bash',
        title: 'Approve command',
      },
    });
    await nextFrame();

    // Wire-pushed requestedAt is what the backend wrote to
    // threads.updated_at via MarkThreadActivity; the cached value
    // should match exactly so live order and persisted order agree.
    expect(liveThreadActivity('thread-stale')).toBe(requestedAt);
    expect(liveProjectActivity('project-stale')).toBe(requestedAt);
  });

  it('bumps cached project activity on provider:user_input request', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();
    await buildPane(makeThread({
      id: 'thread-stale',
      projectId: 'project-stale',
      updatedAt: 100,
    }));

    const requestedAt = Date.now();
    emitWailsEvent('provider:user_input', {
      action: 'request',
      threadId: 'thread-stale',
      requestedAt,
      request: {
        requestId: 'input-1',
        threadId: 'thread-stale',
        turnId: 'turn-1',
        toolName: 'user_input',
        title: 'Choose one',
        questions: [
          {
            id: 'scope',
            question: 'Which scope?',
            options: [
              { label: 'turn', description: 'Just this turn' },
            ],
          },
        ],
      },
    });
    await nextFrame();

    // Wire-pushed requestedAt is what the backend wrote to
    // threads.updated_at; the cached value should match exactly so live
    // and persisted order agree.
    expect(liveThreadActivity('thread-stale')).toBe(requestedAt);
    expect(liveProjectActivity('project-stale')).toBe(requestedAt);
  });

  it('does NOT bump activity on provider:approval resolve', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    emitWailsEvent('provider:approval', {
      action: 'resolve',
      threadId: 'thread-stale',
      requestId: 'req-1',
      decision: 'approved',
    });
    await nextFrame();

    // Approval resolutions ride on the user's reply (a user_text
    // upsert path) — no separate bump here.
    expect(liveThreadActivity('thread-stale')).toBe(100);
    expect(liveProjectActivity('project-stale')).toBe(100);
  });

  it('does not regress project activity from stale thread:updated events', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', projectId: 'project-1', title: 'Old', updatedAt: 500 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-1', 500),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({
        id: 'thread-1',
        projectId: 'project-1',
        title: 'New title',
        updatedAt: 100,
      }),
    });

    expect(getThreads()[0]?.title).toBe('New title');
    expect(getThreads()[0]?.updatedAt).toBe(500);
    expect(getProjects()[0]?.lastActive).toBe(500);
  });

  it('refreshes sidebar project activity after provider event transport gaps', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 100 }),
      makeThread({ id: 'thread-fresh', projectId: 'project-fresh', updatedAt: 9000 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 100),
      projectWithCounts('project-fresh', 9000),
    ]);
    await loadSidebarCatalogs();
    await readSidebarCatalogs();

    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-stale', projectId: 'project-stale', updatedAt: 10_000 }),
      makeThread({ id: 'thread-fresh', projectId: 'project-fresh', updatedAt: 9000 }),
    ]);
    setBindingMock('ListProjects', async () => [
      projectWithCounts('project-stale', 10_000),
      projectWithCounts('project-fresh', 9000),
    ]);

    emitWailsEvent(transportGapChannel, {
      channel: 'provider:item_event',
      seq: 42,
    });
    await vi.waitFor(() => { expect(liveThreadActivity('thread-stale')).toBe(10_000); });
    expect(liveProjectActivity('project-stale')).toBe(10_000);
  });

  it('refreshes the context meter via GetThread after a provider:usage transport gap', async () => {
    // Fix 7: provider:usage events run through the meter pipeline, not
    // refreshFromBackend, so a gap that drops a usage event leaves the
    // meter stale forever without an explicit re-fetch. The handler must
    // call GetThread per affected pane and re-seed `lastTokenUsage`.
    const stale = makeThread({
      id: 'thread-meter',
      provider: 'codex',
      contextWindow: 200000,
      lastTokenUsage: JSON.stringify({
        usedTokens: 50000,
        maxTokens: 200000,
        contextPercent: 25,
      }),
    });
    const pane = await buildPane(stale);
    expect(pane.contextWindow?.usedTokens).toBe(50000);

    setBindingMock('GetThread', async (threadId: unknown) => {
      if (threadId !== 'thread-meter') return null;
      return {
        ...stale,
        lastTokenUsage: JSON.stringify({
          usedTokens: 175000,
          maxTokens: 200000,
          contextPercent: 87.5,
        }),
      };
    });
    setBindingMock('GetRateLimitsSnapshots', async () => [{
      provider: 'codex',
      limits: [
        { limitId: 'codex', limitName: '', usedPercent: 47, windowMins: 300, resetsAt: 4102444800 },
        { limitId: 'codex', limitName: '', usedPercent: 28, windowMins: 10080, resetsAt: 4103049600 },
      ],
      updatedAt: 1783629000000,
    }]);

    emitWailsEvent(transportGapChannel, {
      channel: 'provider:usage',
      seq: 7,
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(pane.contextWindow?.usedTokens).toBe(175000);
    expect(pane.contextWindow?.usedPercentage).toBe(87.5);
    expect(getProviderRateLimitsForWindow('codex', 300).primary?.usedPercent).toBe(47);
    expect(getProviderRateLimitsForWindow('codex', 10080).primary?.usedPercent).toBe(28);
  });

  it('does not revert local read state when a provider:usage gap refreshes the thread row', async () => {
    const local = makeThread({
      id: 'thread-usage-read',
      lastReadAt: 2_000,
      latestTurnCompletedAt: 1_000,
    });
    const pane = await buildPane(local);
    const freshUsage = JSON.stringify({ usedTokens: 1_000, maxTokens: 200_000, contextPercent: 0.5 });
    // The re-fetched row's job is lastTokenUsage; its read marker can
    // predate the debounced MarkThreadRead persist and must merge
    // forward, not revert the pane copy.
    setBindingMock('GetThread', async () => ({
      ...local,
      lastReadAt: 500,
      lastTokenUsage: freshUsage,
    }));

    emitWailsEvent(transportGapChannel, {
      channel: 'provider:usage',
      seq: 8,
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(pane.thread?.lastTokenUsage).toBe(freshUsage);
    expect(pane.thread?.lastReadAt).toBe(2_000);
  });

  it('preserves a newer local read marker across a transport-gap thread resync', async () => {
    // ChatView marks a thread read locally and debounces the
    // MarkThreadRead persist; a gap-triggered ListThreads snapshot can
    // be read before that persist lands. Replacing rows verbatim would
    // revert lastReadAt and resurrect a "Completed" pill the focused
    // pane already cleared — and could never clear again, because the
    // read-mark effect keys off the (still-read) pane copy.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 2_000, latestTurnCompletedAt: 1_000 }),
    ]);
    await loadSidebarCatalogs();

    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 500, latestTurnCompletedAt: 1_000 }),
    ]);
    emitWailsEvent(transportGapChannel, {
      channel: 'thread:updated',
      seq: 3,
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(getThreads()[0]?.lastReadAt).toBe(2_000);
    expect(getThreads()[0]?.latestTurnCompletedAt).toBe(1_000);
  });

  it('preserves an explicit unread marker across a transport-gap thread resync while its own write is in flight', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 0, latestTurnCompletedAt: 300 }),
    ]);
    await loadSidebarCatalogs();

    // The mark-unread RPC has not answered yet, so the backend's row
    // still carries the old stamp. Epoch 0 is the SMALLEST value the
    // field takes, so nothing in the numbers says it is the newer of
    // the two; the claim is what says it.
    const release = claimLocalReadMarker('thread-1', 0);
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 500, latestTurnCompletedAt: 300 }),
    ]);
    emitWailsEvent(transportGapChannel, {
      channel: 'thread:updated',
      seq: 4,
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(getThreads()[0]?.lastReadAt).toBe(0);
    release();
  });

  it('converges on another device read after the local mark-unread write settles', async () => {
    // Device B marked the thread unread, so its cached row holds 0.
    // Device A then opened the thread and the backend broadcast the real
    // stamp. With no write of its own in flight, B has nothing newer
    // than the wire row and must take it — the cached 0 used to absorb
    // every later timestamp for the life of the page.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 0, latestTurnCompletedAt: 300 }),
    ]);
    await loadSidebarCatalogs();

    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 500, latestTurnCompletedAt: 300 }),
    ]);
    emitWailsEvent(transportGapChannel, {
      channel: 'thread:updated',
      seq: 4,
    });
    await vi.waitFor(() => { expect(getThreads()[0]?.lastReadAt).toBe(500); });
  });

  it('converges pane thread rows on completions backfilled by a transport-gap resync', async () => {
    // The final turn_completed fell into the gap: the backend snapshot
    // carries the completion but no pane ever saw the event. The resync
    // must fan the merged row out to panes — ChatView's read-mark
    // effect keys off pane.thread, so a pane left on the stale copy
    // can never clear the sidebar "Completed" pill.
    const stale = makeThread({
      id: 'thread-gap',
      lastReadAt: 350,
      latestTurnCompletedAt: 300,
    });
    const pane = await buildPane(stale);
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-gap', lastReadAt: 350, latestTurnCompletedAt: 900 }),
    ]);

    emitWailsEvent(transportGapChannel, {
      channel: 'provider:turn_completed',
      seq: 11,
    });
    await vi.waitFor(() => { expect(getThreads().find((t) => t.id === 'thread-gap')?.latestTurnCompletedAt).toBe(900); });
    expect(pane.thread?.latestTurnCompletedAt).toBe(900);
    expect(pane.thread?.lastReadAt).toBe(350);
  });

  it('preserves an explicit unread marker when thread:updated is stale mid-write', async () => {
    setBindingMock('ListThreads', async () => [
      makeThread({
        id: 'thread-1',
        title: 'Old',
        lastReadAt: 0,
        latestTurnCompletedAt: 300,
      }),
    ]);
    await loadSidebarCatalogs();

    const release = claimLocalReadMarker('thread-1', 0);
    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({
        id: 'thread-1',
        title: 'New title',
        lastReadAt: 300,
        latestTurnCompletedAt: 300,
      }),
    });

    expect(getThreads()[0]?.title).toBe('New title');
    expect(getThreads()[0]?.lastReadAt).toBe(0);
    release();
  });

  it('takes a thread:updated unread from another device once nothing local is in flight', async () => {
    // The mirror image: this client read the thread, another device
    // marked it unread, and the backend row now says 0. A forward-only
    // merge would leave this client the only one seeing it as read.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 900, latestTurnCompletedAt: 300 }),
    ]);
    await loadSidebarCatalogs();

    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({ id: 'thread-1', lastReadAt: 0, latestTurnCompletedAt: 300 }),
    });

    expect(getThreads()[0]?.lastReadAt).toBe(0);
  });

  it('keeps a local read-ahead when a stale unread row lands during its own write', async () => {
    // The read-mark persist is in flight and the row the backend still
    // has says unread. The claim carries the value this client wrote,
    // so the pane does not flip to unread and back.
    setBindingMock('ListThreads', async () => [
      makeThread({ id: 'thread-1', lastReadAt: 900, latestTurnCompletedAt: 300 }),
    ]);
    await loadSidebarCatalogs();

    const release = claimLocalReadMarker('thread-1', 900);
    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({ id: 'thread-1', lastReadAt: 0, latestTurnCompletedAt: 300 }),
    });
    expect(getThreads()[0]?.lastReadAt).toBe(900);

    release();
    emitWailsEvent('thread:updated', {
      action: 'full',
      thread: makeThread({ id: 'thread-1', lastReadAt: 900, latestTurnCompletedAt: 300 }),
    });
    expect(getThreads()[0]?.lastReadAt).toBe(900);
  });

  it('updates global provider status from app-wide provider:status', async () => {
    const pane = await buildPane(makeThread({ provider: 'claude' }));

    emitWailsEvent('provider:status', providerStatusEvent({
      status: 'unauthenticated',
      message: 'Claude not authenticated',
    }));

    expect(pane.providerBanner).toBeUndefined();
    expect(getProviderStatus('claude')?.status).toBe('unauthenticated');

    emitWailsEvent('provider:status', providerStatusEvent({ status: 'ready', actionable: false }));
    expect(pane.providerBanner).toBeUndefined();
    expect(getProviderStatus('claude')?.status).toBe('ready');
  });

  it('hydrates accountInfo store from provider:account', async () => {
    const accountInfo = await import('./accountInfo.svelte');
    // An account change reads the provider's model list again.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    emitWailsEvent('provider:account', {
      provider: 'claude',
      account: { subscriptionType: 'Claude Max', tokenSource: 'oauth', apiProvider: 'firstParty' },
    });

    expect(accountInfo.getProviderAccount('claude')?.subscriptionType).toBe('Claude Max');
    expect(accountInfo.getProviderAccount('codex')).toBeNull();

    emitWailsEvent('provider:account', {
      provider: 'codex',
      account: { subscriptionType: 'pro', apiProvider: 'openai' },
    });

    expect(accountInfo.getProviderAccount('codex')?.subscriptionType).toBe('pro');
    // Both providers populate independently — Claude entry survives the codex update.
    expect(accountInfo.getProviderAccount('claude')?.subscriptionType).toBe('Claude Max');

  });

  it('clears selected account state from a provider:account removal event', async () => {
    const accountInfo = await import('./accountInfo.svelte');
    // An account change reads the provider's model list again.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    accountInfo.setProviderAccount('claude', { subscriptionType: 'Claude Max' }, 'account-one');

    emitWailsEvent('provider:account', {
      provider: 'claude',
      account: {},
      cleared: true,
    });

    expect(accountInfo.getProviderAccount('claude')).toBeNull();
  });

  // A card's resets changing re-reads the listing and nothing that follows the
  // saved set: provider:accounts_changed also re-asks dictation.
  it('re-lists accounts on provider:account_listing without the set change effects', async () => {
    const dictation = await import('./dictation.svelte');
    const sources = setBindingMock('DictationSources', async () => ({ live: false, subscription: false, chatGPTSignIn: false }));
    await dictation.refreshDictationSources(HOME_BACKEND);
    const list = setBindingMock('ListProviderAccounts', async () => []);
    const asked = sources.mock.calls.length;

    emitWailsEvent('provider:account_listing', null);
    await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(1));
    expect(sources.mock.calls.length).toBe(asked);

    emitWailsEvent('provider:accounts_changed', null);
    await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(sources.mock.calls.length).toBe(asked + 1));
  });

  // provider:account names the account the composer shows as in use, with
  // its usage rings. Another card's change comes as provider:account_listing,
  // which re-reads the listing and leaves that account as it was.
  it('keeps the account in use when another card changes', async () => {
    const accountInfo = await import('./accountInfo.svelte');
    // An account change reads the provider's model list again.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    emitWailsEvent('provider:account', {
      provider: 'codex',
      accountId: 'selected',
      account: { email: 'selected@example.com', subscriptionType: 'pro' },
      generation: 4,
    });
    const list = setBindingMock('ListProviderAccounts', async () => []);

    emitWailsEvent('provider:account_listing', null);
    await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(1));
    expect(accountInfo.getProviderAccount('codex')).toMatchObject({
      accountId: 'selected',
      email: 'selected@example.com',
      generation: 4,
    });
  });

  it('clears retired account limits from provider:usage', async () => {
    const rateLimits = await import('./rateLimitsInfo.svelte');
    rateLimits.setProviderRateLimits({
      provider: 'codex',
      accountId: 'retired',
      limits: [{
        limitId: 'codex',
        limitName: 'All models',
        usedPercent: 80,
        windowMins: 300,
        resetsAt: 4102444800,
      }],
      updatedAt: 1776283000,
    });

    emitWailsEvent('provider:usage', {
      action: 'rate_limits_removed',
      rateLimits: {
        provider: 'codex',
        accountId: 'retired',
        limits: [],
        updatedAt: 0,
      },
    });

    expect(rateLimits.getProviderRateLimits('codex', 'retired')).toEqual([]);
  });

  it('routes provider session identity only to the matching thread pane', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a', provider: 'codex' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-b', provider: 'codex' }), [], 'b');

    emitWailsEvent('provider:session_account', {
      threadId: 'thread-a',
      provider: 'codex',
      accountId: 'account-old',
      account: { email: 'old@example.com', subscriptionType: 'pro' },
      connected: true,
    });

    expect(paneA.providerSessionAccount?.account.email).toBe('old@example.com');
    expect(paneB.providerSessionAccount).toBeNull();

    emitWailsEvent('provider:session_account', {
      threadId: 'thread-a',
      provider: 'codex',
      account: {},
      connected: false,
    });

    expect(paneA.providerSessionAccount).toBeNull();
  });

  it('drops malformed provider:account events before hitting the store', async () => {
    const accountInfo = await import('./accountInfo.svelte');
    // An account change reads the provider's model list again.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    // Unknown provider name — should be ignored, not silently inserted.
    emitWailsEvent('provider:account', {
      provider: 'mystery',
      account: { subscriptionType: 'enterprise' },
    });
    // account is a string instead of object — passes a "truthy account"
    // gate but type-narrowed validation must drop it.
    emitWailsEvent('provider:account', {
      provider: 'claude',
      account: 'not-an-object',
    });
    // No account at all.
    emitWailsEvent('provider:account', { provider: 'claude' });

    expect(accountInfo.getProviderAccount('claude')).toBeNull();
    expect(accountInfo.getProviderAccount('codex')).toBeNull();

  });

  it('updates and clears the context meter through provider:usage', async () => {
    const pane = await buildPane();

    emitWailsEvent('provider:usage', {
      action: 'usage',
      threadId: 'thread-1',
      usedTokens: 2048,
      maxTokens: 200000,
      contextPercent: 1.024,
    });
    expect(pane.contextWindow).toEqual({
      usedTokens: 2048,
      maxTokens: 200000,
      usedPercentage: 1.024,
      autoCompactPercent: 90,
      autoCompactTokenLimit: 180000,
    });

    emitWailsEvent('provider:usage', {
      action: 'reset',
      threadId: 'thread-1',
    });
    expect(pane.contextWindow).toBeNull();
  });

  it('mid-turn usage events update the meter without rewriting the thread row', async () => {
    const thread = makeThread({ id: 'thread-1', contextWindow: 200000 });
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);

    emitWailsEvent('provider:usage', {
      action: 'usage',
      threadId: 'thread-1',
      usedTokens: 60000,
      maxTokens: 200000,
      contextPercent: 30,
    });

    // Live meter at full cadence…
    expect(pane.contextWindow?.usedTokens).toBe(60000);
    // …but no per-event sidebar-row / pane.thread churn: the snapshot
    // sits in the side cache until the turn-completion flush.
    expect(getThreads().find((t) => t.id === 'thread-1')?.lastTokenUsage).toBeUndefined();
    expect(pane.thread?.lastTokenUsage).toBeUndefined();

    // A pane seeding the same thread mid-turn (thread switch) must get
    // the cached snapshot, not the stale row value.
    const pane2 = await buildPane(thread, [], 'secondary');
    expect(pane2.contextWindow?.usedTokens).toBe(60000);
    expect(pane2.contextWindow?.usedPercentage).toBe(30);
  });

  it('flushes the cached usage snapshot into the thread row at turn completion', async () => {
    const thread = makeThread({ id: 'thread-1', contextWindow: 200000 });
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);

    emitWailsEvent('provider:usage', {
      action: 'usage',
      threadId: 'thread-1',
      usedTokens: 60000,
      maxTokens: 200000,
      contextPercent: 30,
    });
    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-1',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1,
      completedAt: 2,
      stopReason: 'end_turn',
    });

    const persisted = JSON.parse(pane.thread?.lastTokenUsage ?? '{}') as { usedTokens?: number };
    expect(persisted.usedTokens).toBe(60000);
    const row = getThreads().find((t) => t.id === 'thread-1');
    expect(JSON.parse(row?.lastTokenUsage ?? '{}')).toMatchObject({ usedTokens: 60000 });
    // The row-driven re-seed keeps the meter on the same values.
    expect(pane.contextWindow?.usedTokens).toBe(60000);
  });

  it('a stale mid-turn usage snapshot cannot shadow provider:usage gap recovery', async () => {
    const stale = makeThread({
      id: 'thread-gap-shadow',
      provider: 'codex',
      contextWindow: 200000,
      lastTokenUsage: JSON.stringify({
        usedTokens: 50000,
        maxTokens: 200000,
        contextPercent: 25,
      }),
    });
    const pane = await buildPane(stale);

    // A live usage event lands before the gap — the side cache now holds
    // a pre-gap snapshot.
    emitWailsEvent('provider:usage', {
      action: 'usage',
      threadId: 'thread-gap-shadow',
      usedTokens: 60000,
      maxTokens: 200000,
      contextPercent: 30,
    });
    expect(pane.contextWindow?.usedTokens).toBe(60000);

    // Gap recovery re-reads the persisted row; the DB value must win
    // over the cached pre-gap snapshot.
    setBindingMock('GetThread', async (threadId: unknown) => {
      if (threadId !== 'thread-gap-shadow') return null;
      return {
        ...stale,
        lastTokenUsage: JSON.stringify({
          usedTokens: 175000,
          maxTokens: 200000,
          contextPercent: 87.5,
        }),
      };
    });
    emitWailsEvent(transportGapChannel, {
      channel: 'provider:usage',
      seq: 9,
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(pane.contextWindow?.usedTokens).toBe(175000);
    expect(pane.contextWindow?.usedPercentage).toBe(87.5);
  });

  it('a pane.thread replacement mid-turn re-seeds the meter from the side cache, not the stale row', async () => {
    const thread = makeThread({
      id: 'thread-1',
      contextWindow: 200000,
      lastTokenUsage: JSON.stringify({
        usedTokens: 10000,
        maxTokens: 200000,
        contextPercent: 5,
      }),
    });
    setBindingMock('ListThreads', async () => [thread]);
    await loadSidebarCatalogs();
    const pane = await buildPane(thread);
    expect(pane.contextWindow?.usedTokens).toBe(10000);

    emitWailsEvent('provider:usage', {
      action: 'usage',
      threadId: 'thread-1',
      usedTokens: 60000,
      maxTokens: 200000,
      contextPercent: 30,
    });
    expect(pane.contextWindow?.usedTokens).toBe(60000);

    // A mode-change patch replaces pane.thread mid-turn (row still holds
    // the boot-time usage). The re-seed must keep the fresher cached
    // snapshot instead of rewinding the meter to 10000.
    emitWailsEvent('thread:mode_changed', {
      threadId: 'thread-1',
      mode: 'plan',
      needsReconnect: false,
    });
    expect(pane.thread?.mode).toBe('plan');
    expect(pane.contextWindow?.usedTokens).toBe(60000);
  });

  // Chat-rewrite routing: EventRateLimits folds onto provider:usage
  // via `action: 'rate_limits'`. The listener must NOT treat this as a
  // reset — the last-seen context-window ring stays in place — and it
  // MUST land the snapshot in the provider-keyed global store
  // (`rateLimitsInfo.svelte.ts`).
  it('routes EventRateLimits to the provider-global store without clobbering the context ring', async () => {
    const pane = await buildPane();

    // Seed a real context window first; the rate-limits event must not
    // wipe this state.
    emitWailsEvent('provider:usage', {
      action: 'usage',
      threadId: 'thread-1',
      usedTokens: 5000,
      maxTokens: 200000,
      contextPercent: 2.5,
    });
    expect(pane.contextWindow?.usedTokens).toBe(5000);

    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'claude',
        limits: [
          { limitId: 'five_hour', limitName: '5h', usedPercent: 62.5, windowMins: 300, resetsAt: 4102444800 },
        ],
        updatedAt: 1776283000,
      },
    });

    // Context window untouched.
    expect(pane.contextWindow?.usedTokens).toBe(5000);
    expect(pane.contextWindow?.maxTokens).toBe(200000);

    // Global store populated with the 5h entry under provider 'claude'.
    const fiveHour = getProviderRateLimitsForWindow('claude', 300).primary;
    expect(fiveHour).not.toBeNull();
    expect(fiveHour?.usedPercent).toBe(62.5);
    expect(fiveHour?.resetsAt).toBe(4102444800);
  });

  // A partial reading can carry one window (5h XOR 7d). A subsequent
  // reading for the OTHER window must merge into the same provider
  // slot, not replace it.
  it('merges Claude single-window updates without clobbering the other window', async () => {
    await buildPane();

    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'claude',
        limits: [
          { limitId: 'five_hour', limitName: '5h', usedPercent: 30, windowMins: 300, resetsAt: 4102444800 },
        ],
        updatedAt: 1776283000,
      },
    });

    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'claude',
        limits: [
          { limitId: 'seven_day', limitName: '7d', usedPercent: 51, windowMins: 10080, resetsAt: 4103049600 },
        ],
        updatedAt: 1776283500,
      },
    });

    expect(getProviderRateLimitsForWindow('claude', 300).primary?.usedPercent).toBe(30);
    expect(getProviderRateLimitsForWindow('claude', 10080).primary?.usedPercent).toBe(51);
  });

  // Unknown rate-limit types arrive with windowMins=0 from the parser
  // (Claude's `windowMinsForRateLimitType` fallback). The store must
  // drop those rather than write a 0-keyed slot — the toolbar reads
  // `getProviderRateLimitsForWindow(provider, 300)` / `(provider, 10080)` and a
  // stray 0 entry would let an unrenderable window fill memory forever.
  it('keeps unknown-duration limits out of the toolbar lookup', async () => {
    await buildPane();

    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'claude',
        limits: [
          { limitId: 'thirty_day', limitName: 'thirty_day', usedPercent: 10, windowMins: 0, resetsAt: 4102444800 },
          { limitId: 'five_hour', limitName: '5h', usedPercent: 42, windowMins: 300, resetsAt: 4102444800 },
        ],
        updatedAt: 1776283000,
      },
    });

    expect(getProviderRateLimitsForWindow('claude', 300).primary?.usedPercent).toBe(42);
    expect(getProviderRateLimitsForWindow('claude', 0).primary).toBeNull();
  });

  // Provider isolation: a Codex snapshot must not bleed into the
  // Claude slot, even though both flow through the same UsageEvent
  // listener. The store keys by `snapshot.provider`.
  it('isolates provider slots so codex snapshots do not bleed into claude', async () => {
    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'codex',
        limits: [
          { limitId: 'codex', limitName: '5h', usedPercent: 88, windowMins: 300, resetsAt: 4102444800 },
        ],
        updatedAt: 1776283000,
      },
    });

    expect(getProviderRateLimitsForWindow('codex', 300).primary?.usedPercent).toBe(88);
    expect(getProviderRateLimitsForWindow('claude', 300).primary).toBeNull();
  });

  // Empty snapshots (no `limits` entries) arrive in edge cases — the
  // store must NOT wipe its last-known state. Holding on to the
  // previous good value is the entire reason for the global store
  // (the per-pane prior implementation had a wipe-on-replaceThread
  // bug that flickered the rings during a session). No pane is open:
  // rate limits are account-wide, and the store takes them without one.
  it('does not wipe last-known values on an empty rate_limits snapshot', async () => {
    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'claude',
        limits: [
          { limitId: 'five_hour', limitName: '5h', usedPercent: 42, windowMins: 300, resetsAt: 4102444800 },
        ],
        updatedAt: 1776283000,
      },
    });

    expect(getProviderRateLimitsForWindow('claude', 300).primary?.usedPercent).toBe(42);

    // Empty-limits snapshot — must be a no-op, not a wipe.
    emitWailsEvent('provider:usage', {
      action: 'rate_limits',
      threadId: 'thread-1',
      rateLimits: {
        provider: 'claude',
        limits: [],
        updatedAt: 1776284000,
      },
    });

    expect(getProviderRateLimitsForWindow('claude', 300).primary?.usedPercent).toBe(42);
  });

  // EventSessionStatus routing: persistent kinds surface on
  // provider:status (banner update). Only boot-time presence kinds
  // remain on this channel — retry vocabulary moved to the api_retry
  // timeline row, and session-death drives provider:session_died →
  // pane.generalError instead.
  it('routes persistent EventSessionStatus to provider:status; drops unknown kinds', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));

    emitWailsEvent('provider:status', {
      kind: 'unauthenticated',
      provider: 'claude',
      threadId: 'thread-1',
      message: 'Re-authenticate',
    } as unknown as ProviderStatusEvent);
    expect(pane.providerBanner?.status).toBe('unauthenticated');
    expect(pane.providerBanner?.message).toBe('Re-authenticate');

    emitWailsEvent('provider:status', {
      kind: 'version_incompatible',
      provider: 'claude',
      threadId: 'thread-1',
      message: 'Update Claude CLI',
    } as unknown as ProviderStatusEvent);
    expect(pane.providerBanner?.status).toBe('version_too_old');

    emitWailsEvent('provider:status', {
      kind: 'binary_missing',
      provider: 'claude',
      threadId: 'thread-1',
      message: 'Install Claude CLI',
    } as unknown as ProviderStatusEvent);
    expect(pane.providerBanner?.status).toBe('not_found');

    // Unknown kind → dropped. Use a console.warn spy to confirm the
    // emit landed on the "drop with warn" path rather than silently
    // mutating banner state. Retry vocabulary (rate_limited_retrying,
    // transient_retry, ok) is now in the closed unknown set.
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    emitWailsEvent('provider:status', {
      kind: 'rate_limited_retrying',
      provider: 'claude',
      threadId: 'thread-1',
    } as unknown as ProviderStatusEvent);
    expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('unknown kind'));
    warnSpy.mockRestore();
  });

  // `binary_stale` is thread-scoped: the CLI was replaced under THIS
  // session. It has no legacy binary-detect counterpart, so the kind maps
  // onto itself and must survive the unknown-kind drop.
  it('carries binary_stale, with its versions, to the matching pane only', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    const other = await buildPane(
      makeThread({ id: 'thread-2', provider: 'claude' }),
      [],
      'second',
    );

    emitWailsEvent('provider:status', {
      kind: 'binary_stale',
      provider: 'claude',
      threadId: 'thread-1',
      sessionVersion: '2.1.219',
      installedVersion: '2.1.257',
    } as unknown as ProviderStatusEvent);

    expect(pane.sessionBanners.map((b) => b.kind)).toEqual(['binary_stale']);
    expect(pane.sessionBanners[0].sessionVersion).toBe('2.1.219');
    expect(pane.sessionBanners[0].installedVersion).toBe('2.1.257');
    expect(pane.providerBanner).toBeUndefined();
    // A second pane on the same provider is running its own session on its
    // own binary — a thread-scoped status must not leak into it.
    expect(other.sessionBanners).toEqual([]);
    // Nor into the provider-global cache the next thread switch seeds from.
    expect(getProviderStatus('claude')?.status).not.toBe('binary_stale');
  });

  // The withdrawal is a thread-scoped `status: 'ready'` naming the kind it
  // withdraws; without a name it takes every thread-owned banner down.
  it('withdraws one session banner by kind and leaves the other', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    emitWailsEvent('provider:status', {
      kind: 'binary_stale',
      provider: 'claude',
      threadId: 'thread-1',
      installedVersion: '2.1.257',
    } as unknown as ProviderStatusEvent);
    emitWailsEvent('provider:status', {
      kind: 'prompt_stale',
      provider: 'claude',
      threadId: 'thread-1',
      revision: 3,
    } as unknown as ProviderStatusEvent);
    // Prompt first: it is the row the user caused.
    expect(pane.sessionBanners.map((b) => b.kind)).toEqual(['prompt_stale', 'binary_stale']);
    expect(pane.sessionBanners[0].revision).toBe(3);

    emitWailsEvent('provider:status', {
      provider: 'claude',
      status: 'ready',
      threadId: 'thread-1',
      withdrawKind: 'prompt_stale',
    } as unknown as ProviderStatusEvent);
    expect(pane.sessionBanners.map((b) => b.kind)).toEqual(['binary_stale']);

    // A later change re-raises the same kind in place, revision and all.
    emitWailsEvent('provider:status', {
      kind: 'prompt_stale',
      provider: 'claude',
      threadId: 'thread-1',
      revision: 4,
    } as unknown as ProviderStatusEvent);
    expect(pane.sessionBanners.map((b) => b.revision ?? 0)).toEqual([4, 0]);
  });

  it('clears every thread-scoped banner on an unnamed ready event for that thread', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    emitWailsEvent('provider:status', {
      kind: 'binary_stale',
      provider: 'claude',
      threadId: 'thread-1',
      installedVersion: '2.1.257',
    } as unknown as ProviderStatusEvent);
    emitWailsEvent('provider:status', {
      kind: 'prompt_stale',
      provider: 'claude',
      threadId: 'thread-1',
      revision: 1,
    } as unknown as ProviderStatusEvent);
    expect(pane.sessionBanners).toHaveLength(2);

    emitWailsEvent('provider:status', {
      provider: 'claude',
      status: 'ready',
      threadId: 'thread-1',
    } as unknown as ProviderStatusEvent);

    expect(pane.sessionBanners).toEqual([]);
    expect(pane.providerBanner).toBeUndefined();
  });

  // The banner claims a RUNNING session is pinned to the old binary. Once
  // the session is gone the claim is false however it ended, and no ready
  // event is owed for a session that no longer exists.
  it('clears the session banners when the session disconnects', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    emitWailsEvent('provider:status', {
      kind: 'binary_stale',
      provider: 'claude',
      threadId: 'thread-1',
      installedVersion: '2.1.257',
    } as unknown as ProviderStatusEvent);
    emitWailsEvent('provider:status', {
      kind: 'prompt_stale',
      provider: 'claude',
      threadId: 'thread-1',
      revision: 1,
    } as unknown as ProviderStatusEvent);

    emitWailsEvent('provider:session_account', {
      provider: 'claude',
      threadId: 'thread-1',
      connected: false,
      account: {},
    });

    expect(pane.sessionBanners).toEqual([]);
  });

  // A withdrawn thread-scoped banner must not hide the provider-global one:
  // the pane falls back to what every other pane on that provider shows.
  it('falls back to the provider-global banner after a thread-scoped clear', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    emitWailsEvent('provider:status', {
      kind: 'binary_stale',
      provider: 'claude',
      threadId: 'thread-1',
      installedVersion: '2.1.257',
    } as unknown as ProviderStatusEvent);
    emitWailsEvent('provider:status', {
      kind: 'unauthenticated',
      provider: 'claude',
      message: 'Re-authenticate',
    } as unknown as ProviderStatusEvent);
    expect(pane.sessionBanners.map((b) => b.kind)).toEqual(['binary_stale']);

    emitWailsEvent('provider:status', {
      provider: 'claude',
      status: 'ready',
      threadId: 'thread-1',
      withdrawKind: 'binary_stale',
    } as unknown as ProviderStatusEvent);

    expect(pane.sessionBanners).toEqual([]);
    expect(pane.providerBanner).toBeUndefined();
    expect(getProviderStatus('claude')?.status).toBe('unauthenticated');
  });

  it('leaves other banner kinds alone when the session disconnects', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    emitWailsEvent('provider:status', {
      kind: 'unauthenticated',
      provider: 'claude',
      threadId: 'thread-1',
      message: 'Re-authenticate',
    } as unknown as ProviderStatusEvent);

    emitWailsEvent('provider:session_account', {
      provider: 'claude',
      threadId: 'thread-1',
      connected: false,
      account: {},
    });

    expect(pane.providerBanner?.status).toBe('unauthenticated');
  });

  it('session death clears pending-send bridge state before turn start', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    projectSendStarted('thread-1');

    emitWailsEvent('provider:session_died', {
      threadId: 'thread-1',
      exitCode: 1,
      reason: 'provider exited before turn start',
    });

    expect(hasPendingSend('thread-1')).toBe(false);
    expect(getThreadStatus('thread-1')).toBe('error');
    expect(pane.generalError).toBe('provider exited before turn start');
    expect(pane.generalErrorKind).toBe('session');
  });

  it('a fresh turn_started clears a stale session-death banner for the same thread', async () => {
    // Simulates the recovery UX: provider died → banner set →
    // user sends a new message → auto-reconnect (or lazy-start) →
    // turn_started arrives. The banner must auto-dismiss because
    // a wire-level turn-start is unambiguous proof the session is
    // alive again.
    const pane = await buildPane(makeThread({ id: 'thread-recovery', provider: 'claude' }));

    emitWailsEvent('provider:session_died', {
      threadId: 'thread-recovery',
      exitCode: 1,
      reason: 'session died on us',
    });
    expect(pane.generalError).toBe('session died on us');
    expect(pane.generalErrorKind).toBe('session');

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-recovery',
      turnId: 'turn-recover',
      turnIndex: 0,
      startedAt: 1234,
    });

    expect(pane.generalError).toBeNull();
    expect(pane.generalErrorKind).toBeNull();
  });

  it('turn_started preserves orthogonal generalError (e.g. failed rename) that shares the slot', async () => {
    // The grab-bag generalError slot is used by ~16 surfaces beyond
    // session-death (failed rename, git status, thread load, builtin
    // commands, etc). A new turn invalidates session errors but does
    // NOT invalidate those — a rename that failed is still a failure
    // even after the next prompt produces a turn.
    const pane = await buildPane(makeThread({ id: 'thread-other-err', provider: 'claude' }));

    pane.setGeneralError('Failed to rename thread');
    expect(pane.generalErrorKind).toBeNull();

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-other-err',
      turnId: 'turn-noclear',
      turnIndex: 0,
      startedAt: 1234,
    });

    expect(pane.generalError).toBe('Failed to rename thread');
    expect(pane.generalErrorKind).toBeNull();
  });

  it('turn_started for thread A does not clear a session-death banner on thread B', async () => {
    await buildPane(makeThread({ id: 'thread-aa', provider: 'claude' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-bb', provider: 'claude' }), [], 'b');

    emitWailsEvent('provider:session_died', {
      threadId: 'thread-bb',
      exitCode: 1,
      reason: 'thread-bb is dead',
    });
    expect(paneB.generalError).toBe('thread-bb is dead');

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-aa',
      turnId: 'turn-aa',
      turnIndex: 0,
      startedAt: 1234,
    });

    expect(paneB.generalError).toBe('thread-bb is dead');
    expect(paneB.generalErrorKind).toBe('session');
  });

  // --- Turn lifecycle routing (Wave 2) ---------------------------------------

  it('routes provider:turn_started to pane.setActiveTurn for the matching thread only', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [], 'b');

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-a',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1000,
    });

    expect(getActiveTurn(paneA.threadId)).toEqual({ turnId: 'turn-1', turnIndex: 0, startedAt: 1000 });
    expect(getActiveTurn(paneA.threadId) !== null).toBe(true);
    expect(getActiveTurn(paneB.threadId)).toBeNull();
    expect(getActiveTurn(paneB.threadId) !== null).toBe(false);
  });

  it('routes provider:turn_completed to pane.settleTurn and clears activeTurn', async () => {
    setBindingMock('ListThreads', async () => [makeThread({ id: 'thread-1' })]);
    await loadSidebarCatalogs();
    const pane = await buildPane(makeThread({ id: 'thread-1' }));

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-1',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1000,
    });
    expect(getActiveTurn(pane.threadId) !== null).toBe(true);

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-1',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1000,
      completedAt: 2000,
      stopReason: 'end_turn',
      assistantMessageId: 'text:0:3',
    });

    expect(getActiveTurn(pane.threadId)).toBeNull();
    expect(getActiveTurn(pane.threadId) !== null).toBe(false);
    expect(pane.latestSettledTurn?.turnId).toBe('turn-1');
    expect(pane.latestSettledTurn?.assistantMessageId).toBe('text:0:3');
    expect(pane.latestSettledTurn?.completedAt).toBe(2000);
    expect(pane.latestSettledTurn?.stopReason).toBe('end_turn');
    expect(pane.thread?.latestTurnCompletedAt).toBe(2000);
    expect(getThreads().find((thread) => thread.id === 'thread-1')?.latestTurnCompletedAt).toBe(2000);
  });

  it('does not turn on the pending-send bridge for boundary queue snapshots', async () => {
    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-1',
      turnId: 'turn-boundary',
      turnIndex: 0,
      startedAt: 1000,
    });

    emitWailsEvent('provider:queue_state_changed', {
      threadId: 'thread-1',
      items: [],
    });

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-1',
      turnId: 'turn-boundary',
      turnIndex: 0,
      startedAt: 1000,
      completedAt: 2000,
      stopReason: 'end_turn',
    });

    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('parses tokenUsage JSON from provider:turn_completed into a typed summary', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1' }));

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-1',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1,
      completedAt: 2,
      stopReason: 'end_turn',
      // The wire payload's `tokenUsage` is a JSON-encoded string because
      // triage round-trips it through SQLite's token_usage_json column.
      // We accept snake_case too (Claude's wire shape).
      tokenUsage: JSON.stringify({
        input_tokens: 120,
        output_tokens: 45,
        cache_read_input_tokens: 10,
        total_cost_usd: 0.0034,
      }),
    });

    expect(pane.latestSettledTurn?.tokenUsage).toEqual({
      inputTokens: 120,
      outputTokens: 45,
      cacheReadInputTokens: 10,
      totalCostUsd: 0.0034,
    });
  });

  it('tolerates malformed tokenUsage without crashing — tokenUsage becomes null', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1' }));

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-1',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1,
      completedAt: 2,
      stopReason: 'end_turn',
      tokenUsage: '{this is not json',
    });

    expect(pane.latestSettledTurn).not.toBeNull();
    expect(pane.latestSettledTurn?.tokenUsage).toBeNull();
  });

  it('routes provider:turn_completed.aborted into the settled projection', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1' }));

    emitWailsEvent('provider:turn_completed', {
      threadId: 'thread-1',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1,
      completedAt: 2,
      stopReason: 'interrupted',
      aborted: true,
      errorMessage: 'user interrupted',
    });

    expect(pane.latestSettledTurn?.aborted).toBe(true);
    expect(pane.latestSettledTurn?.errorMessage).toBe('user interrupted');
    expect(pane.latestSettledTurn?.stopReason).toBe('interrupted');
  });

  it('drops provider:turn_started for non-matching threadIds', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-1' }));

    emitWailsEvent('provider:turn_started', {
      threadId: 'thread-other',
      turnId: 'turn-1',
      turnIndex: 0,
      startedAt: 1,
    });

    expect(getActiveTurn(pane.threadId)).toBeNull();
    expect(getActiveTurn(pane.threadId) !== null).toBe(false);
  });

  // `user_message:reverted` mirrors the backend's
  // `DeleteConversationFromTurn` truncate. If the optimistic frontend
  // path missed a row (or this is the only path, e.g. cross-pane
  // reflection), this handler is the safety net that removes every
  // item at the reverted turn — not just the user_text.
  it.each([
    ['removes every item at the reverted turn on user_message:reverted', 0, [
      makeItem({ id: 'u:0', threadId: 'thread-a', turnIndex: 0, kind: 'user_text', role: 'user' }),
      makeItem({ id: 'think:0:0', threadId: 'thread-a', turnIndex: 0, kind: 'thinking', role: 'assistant', status: 'streaming' }),
      makeItem({ id: 'retry:0', threadId: 'thread-a', turnIndex: 0, kind: 'api_retry', role: 'system', status: 'running' }),
    ], []],
    ['does not disturb earlier turns when handling user_message:reverted', 1, [
      makeItem({ id: 'u:0', threadId: 'thread-a', turnIndex: 0, kind: 'user_text', role: 'user' }),
      makeItem({ id: 'a:0', threadId: 'thread-a', turnIndex: 0, kind: 'assistant_text', role: 'assistant' }),
      makeItem({ id: 'u:1', threadId: 'thread-a', turnIndex: 1, kind: 'user_text', role: 'user' }),
      makeItem({ id: 'think:1:0', threadId: 'thread-a', turnIndex: 1, kind: 'thinking', role: 'assistant', status: 'streaming' }),
    ], ['a:0', 'u:0']],
  ])('%s', async (_name, turnIndex, items, survivors) => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    pane.upsertItems(items);
    expect(pane.items.map((it) => it.id).sort()).toEqual(items.map((it) => it.id).sort());

    emitWailsEvent('user_message:reverted', { threadId: 'thread-a', userItemId: `u:${turnIndex}`, turnIndex });

    // Explicit-length assertion guards against an item silently
    // surviving at the reverted turn (sort would still pass if a
    // hidden id sorted before a survivor).
    expect(pane.items).toHaveLength(survivors.length);
    expect(pane.items.map((it) => it.id).sort()).toEqual(survivors);
  });

  // The handler iterates every pane via iterPanes(); a regression that
  // breaks out of the loop early or scopes the truncate to the first
  // match would ship silently without this coverage. (e.g. two panes
  // viewing the same thread side-by-side.)
  it('mirrors the truncate to every pane viewing the reverted thread', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-x' }), [], 'a');
    const paneB = await buildPane(makeThread({ id: 'thread-x' }), [], 'b');
    const seed = (pane: typeof paneA): void => {
      pane.upsertItems([
        makeItem({ id: 'u:0', threadId: 'thread-x', turnIndex: 0, kind: 'user_text', role: 'user' }),
        makeItem({ id: 'think:0:0', threadId: 'thread-x', turnIndex: 0, kind: 'thinking', role: 'assistant', status: 'streaming' }),
      ]);
    };
    seed(paneA);
    seed(paneB);

    emitWailsEvent('user_message:reverted', {
      threadId: 'thread-x',
      userItemId: 'u:0',
      turnIndex: 0,
    });

    expect(paneA.items).toEqual([]);
    expect(paneB.items).toEqual([]);
  });

  // The cut names the last item and turn frames it already reflects; the
  // listeners fence a later-delivered frame by the sequence it arrived with.
  it('fences pre-cut item and turn frames by the sequence each arrived with', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    emitWailsEvent('user_message:reverted', {
      threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1,
      itemEventSequence: 10, turnStartedSequence: 8,
    });
    const row = (id: string, itemIndex: number) =>
      makeItem({ id, threadId: 'thread-a', turnIndex: 1, itemIndex, kind: 'assistant_text', role: 'assistant' });

    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: 'thread-a', item: row('stale', 1) }, undefined, { sequence: 10 });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: 'thread-a', item: row('fresh', 2) }, undefined, { sequence: 11 });
    emitWailsEvent('provider:turn_started', { threadId: 'thread-a', turnId: 'old', turnIndex: 1, startedAt: 1 }, undefined, { sequence: 8 });
    await nextFrame();

    expect(pane.items.map((it) => it.id)).toEqual(['fresh']);
    expect(getActiveTurn('thread-a')).toBeNull();
    emitWailsEvent('provider:turn_started', { threadId: 'thread-a', turnId: 'new', turnIndex: 1, startedAt: 2 }, undefined, { sequence: 9 });
    expect(getActiveTurn('thread-a')?.turnId).toBe('new');
  });

  // The strict `typeof payload.turnIndex !== 'number'` guard exists
  // because `payload.turnIndex` of 0 is a VALID revert target (first
  // turn of a fresh thread) and a truthy check would reject it. A
  // regression that loosens the guard to `!payload.turnIndex` would
  // strand the user message in the timeline; this test pins the
  // contract.
  it('rejects user_message:reverted events with non-number turnIndex', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-a' }));
    pane.upsertItem(makeItem({ id: 'u:0', threadId: 'thread-a', turnIndex: 0, kind: 'user_text', role: 'user' }));

    // Missing turnIndex — wire would not include the field.
    emitWailsEvent('user_message:reverted', {
      threadId: 'thread-a',
      userItemId: 'u:0',
    });
    expect(pane.items).toHaveLength(1);

    // NaN slips past `typeof === 'number'` in JS, so
    // removeRevertedItems' own Number.isFinite guard is the second
    // line of defense.
    emitWailsEvent('user_message:reverted', {
      threadId: 'thread-a',
      userItemId: 'u:0',
      turnIndex: Number.NaN,
    });
    expect(pane.items).toHaveLength(1);
  });

  it('retains an unmounted thread preview when a quiet reservation is emitted by a placement shift', async () => {
    const row = makeItem({ id: 'user:flush:pending', threadId: 'unmounted', kind: 'user_text', meta: '{"pendingFlush":true}' });
    markItemsFlushed(row.threadId, [{ queueItemId: 'q-pending', userItemId: row.id, message: row.summary }]);
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: row.threadId, item: row });
    await nextFrame();
    expect(getFlushedForThread(row.threadId)).toHaveLength(1);
    // `false` is the shape rows persisted before the marker became
    // presence-only still carry; confirmation now drops the key, and
    // both read as confirmed.
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: row.threadId, item: { ...row, meta: '{"pendingFlush":false}', updatedAt: 1 } });
    await nextFrame();
    expect(getFlushedForThread(row.threadId)).toHaveLength(0);
  });

  // The hand-off for a quiet row the pane already holds (loaded from
  // SQLite after a thread switch or reload while the message was still
  // unconsumed). Confirmation moves the row past the output that streamed
  // since dispatch: a rewrite in place, not an append. The window's tail
  // has to follow it, the preview has to let go in the same pass, and the
  // hand-off has to arm the spring the way a wire append does, because
  // this IS the queued send appearing.
  it('hands a held quiet row over to the timeline when its confirmation moves it past the tail', async () => {
    const quiet = makeItem({
      id: 'user:1:flush:1', threadId: 'thread-a', turnIndex: 1, itemIndex: 1,
      kind: 'user_text', role: 'user', summary: 'queued mid-turn', meta: '{"pendingFlush":true}',
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [
      makeItem({ id: 'a:0', threadId: 'thread-a', turnIndex: 1, itemIndex: 0 }),
      quiet,
      makeItem({ id: 'tool:1', threadId: 'thread-a', turnIndex: 1, itemIndex: 2, kind: 'tool_call', role: 'assistant', toolName: 'Bash', status: 'completed' }),
    ]);
    markItemsFlushed('thread-a', [{ queueItemId: 'q-1', userItemId: quiet.id, message: quiet.summary }]);
    const markStructuralContentPending = vi.fn();
    pane.attachScrollController(stubScrollController({ markStructuralContentPending }));
    await nextFrame();
    expect(getFlushedForThread('thread-a')).toHaveLength(1);
    expect(pane.newestLoadedCursor).toEqual({ turnIndex: 1, itemIndex: 2, itemId: 'tool:1' });
    expect(pane.lastLiveContentAt).toBe(0);

    emitWailsEvent('provider:item_event', {
      action: 'upsert', threadId: 'thread-a',
      item: { ...quiet, itemIndex: 3, meta: '{}', updatedAt: quiet.updatedAt + 1 },
    });
    await nextFrame();

    expect(pane.items.map((item) => item.id)).toEqual(['a:0', 'tool:1', quiet.id]);
    expect(pane.newestLoadedCursor).toEqual({ turnIndex: 1, itemIndex: 3, itemId: quiet.id });
    expect(getFlushedForThread('thread-a')).toHaveLength(0);
    expect(markStructuralContentPending).toHaveBeenCalled();
    expect(pane.lastLiveContentAt).toBeGreaterThan(0);
  });

  // The turn's closing text streams right before the confirmation, and one
  // flush applies its creation upsert in the same batch as the moved row,
  // ahead of its deltas. The text row is the reveal frontier from that
  // upsert, so the moved row stays withheld and the preview keeps it until
  // the text has revealed.
  it('keeps the preview while a text row streaming in the same flush withholds the confirmed row', async () => {
    const quiet = makeItem({
      id: 'user:1:flush:1', threadId: 'thread-a', turnIndex: 1, itemIndex: 1,
      kind: 'user_text', role: 'user', summary: 'queued mid-turn', meta: '{"pendingFlush":true}',
    });
    const pane = await buildPane(makeThread({ id: 'thread-a' }), [
      makeItem({ id: 'a:0', threadId: 'thread-a', turnIndex: 1, itemIndex: 0 }),
      quiet,
      makeItem({ id: 'tool:1', threadId: 'thread-a', turnIndex: 1, itemIndex: 2, kind: 'tool_call', role: 'assistant', toolName: 'Bash', status: 'completed' }),
    ]);
    markItemsFlushed('thread-a', [{ queueItemId: 'q-1', userItemId: quiet.id, message: quiet.summary }]);
    await nextFrame();
    expect(getFlushedForThread('thread-a')).toHaveLength(1);

    const closing = makeItem({
      id: 'a:final', threadId: 'thread-a', turnIndex: 1, itemIndex: 3,
      kind: 'assistant_text', role: 'assistant', status: 'streaming', summary: '', streamEnd: 0, rev: -1,
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: 'thread-a', item: closing });
    emitWailsEvent('provider:item_event', {
      action: 'delta', threadId: 'thread-a', itemId: closing.id, kind: 'assistant_text',
      delta: 'The tree has one change.', offset: 0, updatedAt: closing.updatedAt,
    });
    emitWailsEvent('provider:item_event', {
      action: 'upsert', threadId: 'thread-a',
      item: { ...quiet, itemIndex: 4, meta: '{}', updatedAt: quiet.updatedAt + 1 },
    });
    await nextFrame();

    expect(pane.revealBoundary).toEqual({ turnIndex: 1, itemIndex: 3 });
    expect(getFlushedForThread('thread-a')).toHaveLength(1);

    emitWailsEvent('provider:item_event', {
      action: 'patch', threadId: 'thread-a', itemId: closing.id,
      patch: { status: 'completed', updatedAt: closing.updatedAt + 1, rev: 7 },
    });
    await nextFrame();
    pane.__flushItemSmoothersForTest();

    expect(pane.revealBoundary).toBeNull();
    expect(getFlushedForThread('thread-a')).toHaveLength(0);
  });

  // The same confirmation reaching a pane scrolled back into history: the
  // ceiling holds (unloaded rows lie between it and the moved row), so the
  // row is not in this timeline and the preview keeps the message.
  it('keeps the preview when the confirmed row moves past a ceiling with unloaded rows beyond it', async () => {
    const quiet = makeItem({
      id: 'user:1:flush:1', threadId: 'thread-b', turnIndex: 1, itemIndex: 1,
      kind: 'user_text', role: 'user', summary: 'queued mid-turn', meta: '{"pendingFlush":true}',
    });
    const items = [
      makeItem({ id: 'a:0', threadId: 'thread-b', turnIndex: 1, itemIndex: 0 }),
      quiet,
      makeItem({ id: 'tool:1', threadId: 'thread-b', turnIndex: 1, itemIndex: 2, kind: 'tool_call', role: 'assistant', toolName: 'Bash', status: 'completed' }),
    ];
    installPaneMocks(items);
    setBindingMock('ListThreadSliceAround', async () => ({
      items, oldestTurnIndex: 1, newestTurnIndex: 1,
      hasMoreOlder: false, hasMoreNewer: true,
    }));
    const pane = createThreadPane({ paneId: 'main' });
    await pane.switchThread(makeThread({ id: 'thread-b' }));
    registerPaneForTest('main', pane);
    markItemsFlushed('thread-b', [{ queueItemId: 'q-1', userItemId: quiet.id, message: quiet.summary }]);
    const markStructuralContentPending = vi.fn();
    pane.attachScrollController(stubScrollController({ markStructuralContentPending }));
    await nextFrame();
    expect(getFlushedForThread('thread-b')).toHaveLength(1);

    emitWailsEvent('provider:item_event', {
      action: 'upsert', threadId: 'thread-b',
      item: { ...quiet, itemIndex: 3, meta: '{}', updatedAt: quiet.updatedAt + 1 },
    });
    await nextFrame();

    expect(pane.newestLoadedCursor).toEqual({ turnIndex: 1, itemIndex: 2, itemId: 'tool:1' });
    expect(getFlushedForThread('thread-b')).toHaveLength(1);
    // No hand-off, so no hand-off arm. (The wire fan-out's own liveness
    // stamp for an advanced row is a separate signal and still applies.)
    expect(markStructuralContentPending).not.toHaveBeenCalled();
  });

  // provider:queue_restored reports queued messages whose store rows
  // the backend deleted when it restored their content to the composer
  // draft (failed Codex resend, session death). Rows the event names
  // must leave the mounted timeline — without this, a deleted store
  // row keeps a ghost row on screen until the next full reload — and
  // rows it does not name must stay.
  it('removes only the restored rows from the timeline on provider:queue_restored', async () => {
    const pane = await buildPane(makeThread({ id: 'thread-q' }));
    pane.upsertItems([
      makeItem({ id: 'u:keep', threadId: 'thread-q', turnIndex: 0, kind: 'user_text', role: 'user' }),
      makeItem({ id: 'user:1:flush:1', threadId: 'thread-q', turnIndex: 1, kind: 'user_text', role: 'user' }),
      makeItem({ id: 'user:1:flush:2', threadId: 'thread-q', turnIndex: 1, kind: 'user_text', role: 'user' }),
    ]);

    emitWailsEvent('provider:queue_restored', {
      threadId: 'thread-q',
      reason: 'resend_failed',
      userItemIds: ['user:1:flush:1', 'user:1:flush:2'],
    });
    await nextFrame();

    expect(pane.items.map((it) => it.id)).toEqual(['u:keep']);

    // Absent ids are a no-op, not an error (the session-death restore
    // can name rows that were never promoted into the timeline).
    emitWailsEvent('provider:queue_restored', {
      threadId: 'thread-q',
      reason: 'session_died',
      userItemIds: ['user:9:flush:9'],
    });
    await nextFrame();
    expect(pane.items.map((it) => it.id)).toEqual(['u:keep']);
  });

  // The backend's draft row for one thread, read by GetDraft and written by
  // SaveDraft, behind a real composer draft store registered for the pane.
  async function paneWithComposer(threadId: string, stored: string, options: { debounceMs?: number } = {}) {
    const row = { content: stored };
    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id, content: row.content, attachmentIds: [], terminalChips: [], updatedAt: 1,
    }));
    const saves = setBindingMock('SaveDraft', async (_id: string, content: string) => { row.content = content; });
    const pane = await buildPane(makeThread({ id: threadId }));
    const draft = createComposerDraftStore(options);
    registerComposerDraft(pane.paneId, draft);
    await draft.setThread(threadId);
    return { pane, draft, row, saves };
  }

  // What the backend sends when it restores messages to the composer: the
  // row write's `draft:updated` frame (unattributed), then the restore.
  function emitRestore(threadId: string, ids: { queueItemIds?: string[]; userItemIds?: string[] }) {
    emitWailsEvent('draft:updated', { threadId, updatedAt: 2 });
    emitWailsEvent('provider:queue_restored', { threadId, reason: 'session_died', ...ids });
  }

  async function settledDraft(draft: ComposerDraftStore, content: string) {
    await vi.waitFor(() => {
      expect(draft.hydrating).toBe(false);
      expect(draft.content).toBe(content);
    });
  }

  // The steer's eager upsert and the teardown's restore can both arrive
  // before the next render flush. The restore must not leave the row the
  // backend deleted to be inserted by that flush beside the draft that
  // holds its text.
  it('leaves no sent row when a steered message is upserted and restored before one flush', async () => {
    const { pane, draft, row } = await paneWithComposer('thread-q', '');
    const steered = makeItem({
      id: 'user:1:flush:1', threadId: 'thread-q', turnIndex: 1, itemIndex: 0,
      kind: 'user_text', role: 'user', summary: 'steer this way',
    });

    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: 'thread-q', item: steered });
    row.content = 'steer this way';
    emitRestore('thread-q', { userItemIds: [steered.id] });
    await nextFrame();

    expect(pane.items.map((it) => it.id)).not.toContain(steered.id);
    await settledDraft(draft, 'steer this way');
    expect(pane.items.map((it) => it.id)).not.toContain(steered.id);
  });

  // ===== flushItemEventQueue per-item batching =====
  // A tool burst arrives on the wire as upserts, patches, and deltas of
  // many DIFFERENT rows interleaved. The flush must not fragment on
  // action-type transitions — only a genuine per-item conflict (the
  // same row pending in another buffer) forces an early apply. Each
  // fragment used to pay an O(window) items-array copy plus a full
  // structural timeline regroup, which is what made simultaneous bash
  // rows stutter (2026-06-12 streaming-jank investigation).
  it('applies an interleaved cross-item tool burst as a single upsert batch', async () => {
    const pane = await buildPane();

    // Seed two rows so the patch and delta below target existing items.
    const seededTool = makeItem({
      id: 'tool-existing', kind: 'tool_call', status: 'running', summary: 'running', itemIndex: 0,
    });
    const seededOut = makeItem({
      id: 'out-existing', kind: 'tool_call', status: 'streaming', summary: 'partial', itemIndex: 1,
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: seededTool.threadId, item: seededTool });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: seededOut.threadId, item: seededOut });
    await nextFrame();
    expect(pane.items).toHaveLength(2);

    const applySpy = vi.spyOn(pane, 'applyProviderItemUpserts');

    const tool1 = makeItem({ id: 'tool-1', kind: 'tool_call', status: 'running', turnIndex: 1, itemIndex: 0 });
    const tool2 = makeItem({ id: 'tool-2', kind: 'tool_call', status: 'running', turnIndex: 1, itemIndex: 1 });
    const tool3 = makeItem({ id: 'tool-3', kind: 'tool_call', status: 'running', turnIndex: 1, itemIndex: 2 });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: tool1.threadId, item: tool1 });
    emitWailsEvent('provider:item_event', {
      action: 'patch', threadId: seededTool.threadId, itemId: 'tool-existing', patch: { rev: 1, status: 'completed' },
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: tool2.threadId, item: tool2 });
    emitWailsEvent('provider:item_event', {
      action: 'delta', threadId: seededOut.threadId, itemId: 'out-existing', kind: 'tool_call', delta: ' more', updatedAt: 2,
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: tool3.threadId, item: tool3 });
    await nextFrame();

    expect(applySpy).toHaveBeenCalledTimes(1);
    expect(applySpy.mock.calls[0][0].map((item: Item) => item.id)).toEqual(['tool-1', 'tool-2', 'tool-3']);
    expect(pane.getItemById('tool-existing')?.status).toBe('completed');
    expect(pane.getItemById('out-existing')?.summary).toBe('partial more');
  });

  it('batches successive same-item upserts without fragmentation (last wins)', async () => {
    const pane = await buildPane();
    const applySpy = vi.spyOn(pane, 'applyProviderItemUpserts');

    // Codex foreground exec emits a full-item upsert per output chunk;
    // a chain for the same row must still land as one batch with
    // sequential (last-wins) semantics.
    for (const summary of ['line1', 'line1+2', 'line1+2+3']) {
      const item = makeItem({ id: 'exec-1', kind: 'tool_call', status: 'running', summary });
      emitWailsEvent('provider:item_event', { action: 'upsert', threadId: item.threadId, item });
    }
    await nextFrame();

    expect(applySpy).toHaveBeenCalledTimes(1);
    expect(pane.getItemById('exec-1')?.summary).toBe('line1+2+3');
    expect(pane.lastLiveContentAt).toBe(0);
  });

  it('preserves per-item apply order when upserts and deltas interleave on one row', async () => {
    const pane = await buildPane();

    const u1 = makeItem({ id: 'out-1', kind: 'tool_call', status: 'streaming', summary: 'A' });
    const u2 = makeItem({ id: 'out-1', kind: 'tool_call', status: 'streaming', summary: 'B' });
    const threadId = u1.threadId;

    // u1, +1, u2, +2 — u2 carries the full backend summary and
    // supersedes u1 and the first delta; the trailing delta extends u2.
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId, item: u1 });
    emitWailsEvent('provider:item_event', {
      action: 'delta', threadId, itemId: 'out-1', kind: 'tool_call', delta: '+1', updatedAt: 2,
    });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId, item: u2 });
    emitWailsEvent('provider:item_event', {
      action: 'delta', threadId, itemId: 'out-1', kind: 'tool_call', delta: '+2', updatedAt: 3,
    });
    await nextFrame();

    expect(pane.getItemById('out-1')?.summary).toBe('B+2');
  });

  it('runs no global-store projection off the item batch at all', async () => {
    await buildPane();

    // The projection this batch used to carry (thread status, sidebar
    // activity, durable plan status) has moved to wildcard channels, so an
    // item upsert now touches the pane and the caches and nothing global.
    // Neither before the frame nor after it.
    const item = makeItem({ id: 'err-1', kind: 'error', role: 'system', summary: 'boom' });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: item.threadId, item });

    expect(getThreadStatus('thread-1')).toBe('idle');
    await nextFrame();
    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  // Multi-pane beats land in ONE frame by design. Rotating them (one
  // mounted thread per rAF) was built and refuted by a 3-pane
  // clone-replay A/B on 2026-08-26: busy p95 3.0 → 5.0/5.5ms, worst
  // frame no better. The merged flush amortizes per-flush fixed costs;
  // see the NOTE in eventsItemStream.ts#flushItemEventQueue.
  it('applies every mounted pane\'s beat in the same frame', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'pane-a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [], 'pane-b');
    const applyA = vi.spyOn(paneA, 'applyProviderItemUpserts');
    const applyB = vi.spyOn(paneB, 'applyProviderItemUpserts');

    const a1 = makeItem({ id: 'a-1', threadId: 'thread-a', summary: 'A1' });
    const b1 = makeItem({ id: 'b-1', threadId: 'thread-b', summary: 'B1' });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: 'thread-a', item: a1 });
    emitWailsEvent('provider:item_event', { action: 'upsert', threadId: 'thread-b', item: b1 });
    await nextFrame();

    expect(applyA).toHaveBeenCalledTimes(1);
    expect(applyB).toHaveBeenCalledTimes(1);
    expect(paneA.getItemById('a-1')?.summary).toBe('A1');
    expect(paneB.getItemById('b-1')?.summary).toBe('B1');
  });

});
