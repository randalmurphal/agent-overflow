import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { stageBackend } from '../../test/helpers/backends';
import { installComputerHydration } from './computerHydration';
import { refreshSidebarProjections } from './eventsThreadRows';
import { refreshAgentWakes } from './threadWakes.svelte';
import { refreshThreadWorkerSummaries } from './threadWorkerSummaries.svelte';
import { mirrorFrontendPreferences } from './settings.svelte';
import { refreshWorkflowRunsSoon } from './workflowRuns.svelte';
import { installThreadPaneTestEnv } from '../../test/helpers/threadPane';
import { buildPane, makeThread } from '../../test/helpers/chat';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { noteThread } from '../transport/entityIndex';
import { getActiveTurn, getThreadStatus, projectTurnStarted } from './threadStatuses.svelte';
import { setCarriedSessionScopes } from '../transport/scopes';
import type { TransportHello } from '../transport/wsClient';
import { refreshBrowserCompanionStates } from './browserCompanion.svelte';
import { HOME_BACKEND } from '../transport/backendKey';
import { __setBackendStatusForTest, __setTransportHelloForTest } from './transportStatus.svelte';

vi.mock('./eventsThreadRows', () => ({ refreshSidebarProjections: vi.fn() }));
vi.mock('./threadWakes.svelte', () => ({ refreshAgentWakes: vi.fn() }));
vi.mock('./threadWorkerSummaries.svelte', () => ({ refreshThreadWorkerSummaries: vi.fn() }));
vi.mock('./settings.svelte', async (original) => ({ ...await original<object>(), mirrorFrontendPreferences: vi.fn(), loadSettings: vi.fn() }));
vi.mock('./workflowRuns.svelte', () => ({ refreshWorkflowRunsSoon: vi.fn(), isWorkflowOverlayLoaded: () => false, resyncWorkflowEngineState: vi.fn() }));
vi.mock('./browserCompanion.svelte', async (original) => ({ ...await original<object>(), refreshBrowserCompanionStates: vi.fn() }));

let stop: (() => void) | undefined;
beforeEach(() => { vi.clearAllMocks(); });
afterEach(() => { stop?.(); stop = undefined; });

it('refreshes a computer when it reconnects with unchanged hello metadata', async () => {
  const gpu = stageBackend({ id: 'gpu' });
  gpu.setHello({ backendId: 'gpu', protocolVersion: PROTOCOL_VERSION } as TransportHello);
  gpu.setStatus('reconnecting');
  stop = installComputerHydration();
  await Promise.resolve();
  expect(mirrorFrontendPreferences).not.toHaveBeenCalledWith('gpu');
  gpu.setStatus('connected');
  await Promise.resolve();
  expect(mirrorFrontendPreferences).toHaveBeenCalledWith('gpu');
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
  expect(refreshWorkflowRunsSoon).toHaveBeenCalledTimes(1);
  gpu.setStatus('reconnecting');
  gpu.setStatus('connected');
  await Promise.resolve();
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(2);
});

it('waits for the initial hello, coalesces same-tick edges, and releases scheduled hydration on teardown', async () => {
  const gpu = stageBackend({ id: 'gpu' });
  stop = installComputerHydration();
  await Promise.resolve();
  expect(mirrorFrontendPreferences).not.toHaveBeenCalledWith('gpu');
  gpu.setHello({ backendId: 'gpu', protocolVersion: PROTOCOL_VERSION } as TransportHello);
  gpu.setStatus('reconnecting');
  gpu.setStatus('connected');
  await Promise.resolve();
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
  gpu.setStatus('reconnecting');
  gpu.setStatus('connected');
  stop();
  await Promise.resolve();
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
});

it('restores provider activity on ordinary reconnect even when history loaded successfully', async () => {
  installThreadPaneTestEnv();
  await buildPane(makeThread({ id: 'remote-active' }));
  noteThread('remote-active', 'gpu');
  const gpu = stageBackend({ id: 'gpu', status: 'reconnecting', hello: { backendId: 'gpu', protocolVersion: PROTOCOL_VERSION } as TransportHello });
  setCarriedSessionScopes('gpu', ['threads:read', 'threads:operate']);
  const read = vi.fn(async () => ({ threadId: 'remote-active', activeTurn: { threadId: 'remote-active', turnId: 'provider-running', turnIndex: 4, startedAt: 100 } }));
  setBindingMock('GetThreadLiveState', read);
  setBindingMock('ListThreadLiveActivity', async () => []);
  setBindingMock('GetRateLimitsSnapshots', async () => []);
  stop = installComputerHydration();
  await Promise.resolve();
  expect(getActiveTurn('remote-active')).toBeNull();
  gpu.setStatus('connected');
  await vi.waitFor(() => expect(getActiveTurn('remote-active')?.turnId).toBe('provider-running'));
  expect(read).toHaveBeenCalledTimes(1);
});

it('reconciles every thread of a computer with threads:read, panes or not', async () => {
  setBindingMock('GetRateLimitsSnapshots', async () => []);
  // A row with no pane: the turn this client saw start ended while it was
  // away, and only the computer's snapshot can say so.
  noteThread('gpu-ended', 'gpu');
  projectTurnStarted('gpu-ended', 'round-1', 1, 10);
  const activity = setBindingMock('ListThreadLiveActivity', async () => [
    { threadId: 'gpu-started', activeTurn: { threadId: 'gpu-started', turnId: 'round-2', turnIndex: 2, startedAt: 20 }, approvalRequestIds: [], userInputRequestIds: [] },
  ]);
  const gpu = stageBackend({ id: 'gpu', status: 'reconnecting', hello: { backendId: 'gpu', protocolVersion: PROTOCOL_VERSION } as TransportHello });
  setCarriedSessionScopes('gpu', ['threads:read']);
  stop = installComputerHydration();
  await Promise.resolve();
  expect(activity).not.toHaveBeenCalled();
  gpu.setStatus('connected');
  await vi.waitFor(() => expect(getThreadStatus('gpu-started')).toBe('running'));
  expect(activity).toHaveBeenCalledTimes(1);
  expect(getActiveTurn('gpu-ended')).toBeNull();
});

it('reads which flushed messages are settled on every connection edge', async () => {
  setBindingMock('ListThreadLiveActivity', async () => []);
  setBindingMock('GetRateLimitsSnapshots', async () => []);
  const settlement = setBindingMock('ListUnsettledFlushes', async () => ({ flushedThrough: 0, unsettledThreadIds: [] }));
  const gpu = stageBackend({
    id: 'gpu',
    status: 'reconnecting',
    hello: {
      protocolVersion: PROTOCOL_VERSION, capabilities: ['flush-settlement.v1'], backendId: 'gpu', backendName: 'gpu', serverTimeMs: 0,
      clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0, launchId: 'launch-1',
    },
  });
  setCarriedSessionScopes('gpu', ['threads:read', 'threads:operate']);
  stop = installComputerHydration();
  await Promise.resolve();
  expect(settlement).not.toHaveBeenCalled();
  gpu.setStatus('connected');
  await vi.waitFor(() => expect(settlement).toHaveBeenCalledTimes(1));
  gpu.setStatus('reconnecting');
  gpu.setStatus('connected');
  await vi.waitFor(() => expect(settlement).toHaveBeenCalledTimes(2));
});

it('reads provider update state on a connection edge only for a computer this session administers', async () => {
  setBindingMock('ListThreadLiveActivity', async () => []);
  setBindingMock('GetRateLimitsSnapshots', async () => []);
  const settlement = setBindingMock('ListUnsettledFlushes', async () => ({ flushedThrough: 0, unsettledThreadIds: [] }));
  const updates = setBindingMock('GetProviderUpdates', async () => []);
  const statuses = setBindingMock('GetProviderStatuses', async () => []);
  const gpu = stageBackend({
    id: 'gpu',
    status: 'reconnecting',
    hello: {
      protocolVersion: PROTOCOL_VERSION, capabilities: ['flush-settlement.v1'], backendId: 'gpu', backendName: 'gpu', serverTimeMs: 0,
      clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0, launchId: 'launch-1',
    },
  });
  setCarriedSessionScopes('gpu', ['threads:read', 'threads:operate']);
  stop = installComputerHydration();
  gpu.setStatus('connected');
  await vi.waitFor(() => expect(settlement).toHaveBeenCalledTimes(1));
  expect(updates).not.toHaveBeenCalled();
  expect(statuses).not.toHaveBeenCalled();

  setCarriedSessionScopes('gpu', ['threads:read', 'threads:operate', 'access:admin']);
  gpu.setStatus('reconnecting');
  gpu.setStatus('connected');
  await vi.waitFor(() => expect(updates).toHaveBeenCalledTimes(1));
  await vi.waitFor(() => expect(statuses).toHaveBeenCalledTimes(1));
});

it('rechecks the owning computer grants on every reconnect', async () => {
  installThreadPaneTestEnv();
  await buildPane(makeThread({ id: 'remote-scoped' }));
  noteThread('remote-scoped', 'gpu');
  const gpu = stageBackend({ id: 'gpu', status: 'reconnecting', hello: { backendId: 'gpu', protocolVersion: PROTOCOL_VERSION } as TransportHello });
  const read = setBindingMock('GetThreadLiveState', async () => ({ threadId: 'remote-scoped' }));
  const activity = setBindingMock('ListThreadLiveActivity', async () => []);
  setBindingMock('GetRateLimitsSnapshots', async () => []);
  stop = installComputerHydration();

  for (const granted of [false, true, false, true]) {
    gpu.setStatus('reconnecting');
    setCarriedSessionScopes('gpu', granted ? ['threads:read', 'threads:operate'] : []);
    read.mockClear();
    activity.mockClear();
    gpu.setStatus('connected');
    await Promise.resolve();
    if (granted) await vi.waitFor(() => expect(read).toHaveBeenCalledTimes(1));
    else expect(read).not.toHaveBeenCalled();
    expect(activity).toHaveBeenCalledTimes(granted ? 1 : 0);
  }
});

// The browser's state channel has no replay, so each connection of the
// home backend reads the browser state of the threads on screen again; a
// paired computer's threads have no native browser here.
it('reads the browser state again on every home connection edge, and on no other computer\'s', async () => {
  const gpu = stageBackend({ id: 'gpu', status: 'reconnecting', hello: { backendId: 'gpu', protocolVersion: PROTOCOL_VERSION } as TransportHello });
  __setTransportHelloForTest({ backendId: '' } as TransportHello, HOME_BACKEND);
  __setBackendStatusForTest(HOME_BACKEND, { status: 'reconnecting', nextAttemptAt: null });
  // Each home connection edge reads the keybindings and the provider
  // update status again too.
  setBindingMock('GetKeybindings', async () => ({ bindings: [] }));
  setBindingMock('GetProviderUpdates', async () => []);
  setBindingMock('GetProviderStatuses', async () => []);
  stop = installComputerHydration();
  await Promise.resolve();
  vi.mocked(refreshBrowserCompanionStates).mockClear();
  gpu.setStatus('connected');
  await Promise.resolve();
  expect(refreshBrowserCompanionStates).not.toHaveBeenCalled();
  __setBackendStatusForTest(HOME_BACKEND, { status: 'connected', nextAttemptAt: null });
  await Promise.resolve();
  expect(refreshBrowserCompanionStates).toHaveBeenCalledTimes(1);
  __setBackendStatusForTest(HOME_BACKEND, { status: 'reconnecting', nextAttemptAt: null });
  __setBackendStatusForTest(HOME_BACKEND, { status: 'connected', nextAttemptAt: null });
  await Promise.resolve();
  expect(refreshBrowserCompanionStates).toHaveBeenCalledTimes(2);
  __setTransportHelloForTest(null, HOME_BACKEND);
});

it('skips duplicate sidebar and keybindings refreshes on initial HOME boot once loaded, recovers after starting boot, and refreshes on reconnect', async () => {
  const { listCatalogTreesForTest } = await import('./sidebarCatalogs');
  const { loadKeybindings, resetKeybindingsStore } = await import('./keybindings.svelte');
  const keybindings = setBindingMock('GetKeybindings', async () => ({ bindings: [] }));
  setBindingMock('GetProviderUpdates', async () => []);
  setBindingMock('GetProviderStatuses', async () => []);
  setBindingMock('ListThreadLiveActivity', async () => []);
  setBindingMock('GetRateLimitsSnapshots', async () => []);
  __setBackendStatusForTest(HOME_BACKEND, { status: 'disconnected', nextAttemptAt: null });
  __setTransportHelloForTest(null, HOME_BACKEND);
  listCatalogTreesForTest([HOME_BACKEND]);
  await loadKeybindings();
  expect(keybindings).toHaveBeenCalledTimes(1);

  stop = installComputerHydration();
  await Promise.resolve();

  // Initial HOME boot connect + hello with only HOME attached: boot already
  // loaded HOME's sidebar and keybindings, so HOME skips a duplicate catalog
  // fetch while still hydrating sidebar worker summaries and wakes.
  __setBackendStatusForTest(HOME_BACKEND, { status: 'connected', nextAttemptAt: null });
  __setTransportHelloForTest({ backendId: '' } as TransportHello, HOME_BACKEND);
  await Promise.resolve();
  expect(refreshSidebarProjections).not.toHaveBeenCalled();
  expect(refreshAgentWakes).toHaveBeenCalledTimes(1);
  expect(refreshThreadWorkerSummaries).toHaveBeenCalledTimes(1);
  expect(keybindings).toHaveBeenCalledTimes(1);

  // Mid-session outage + reconnect: full refresh must run.
  __setBackendStatusForTest(HOME_BACKEND, { status: 'reconnecting', nextAttemptAt: null });
  __setBackendStatusForTest(HOME_BACKEND, { status: 'connected', nextAttemptAt: null });
  await Promise.resolve();
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
  expect(refreshSidebarProjections).toHaveBeenCalledWith();
  expect(keybindings).toHaveBeenCalledTimes(2);
  stop();
  stop = undefined;

  // Initial HOME boot with an offline attached computer that has no catalog
  // read yet: runs an atomic full sidebar refresh so both computers commit
  // together (with offline replica rows) without a late-arriving reveal.
  vi.mocked(refreshSidebarProjections).mockClear();
  const offlineRemote = stageBackend({ id: 'gpu-offline' });
  offlineRemote.setStatus('disconnected');
  __setBackendStatusForTest(HOME_BACKEND, { status: 'disconnected', nextAttemptAt: null });
  __setTransportHelloForTest(null, HOME_BACKEND);
  stop = installComputerHydration();
  await Promise.resolve();
  __setBackendStatusForTest(HOME_BACKEND, { status: 'connected', nextAttemptAt: null });
  __setTransportHelloForTest({ backendId: '' } as TransportHello, HOME_BACKEND);
  await Promise.resolve();
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
  expect(refreshSidebarProjections).toHaveBeenCalledWith();
  stop();
  stop = undefined;

  // Boot against a backend reporting "starting": initial loadKeybindings fails
  // passively; transitioning starting -> connected must load keybindings without
  // waiting for another reconnect.
  resetKeybindingsStore();
  keybindings.mockClear();
  vi.mocked(refreshSidebarProjections).mockClear();
  __setBackendStatusForTest(HOME_BACKEND, { status: 'starting', nextAttemptAt: null });
  __setTransportHelloForTest(null, HOME_BACKEND);
  stop = installComputerHydration();
  await Promise.resolve();
  __setBackendStatusForTest(HOME_BACKEND, { status: 'connected', nextAttemptAt: null });
  __setTransportHelloForTest({ backendId: '' } as TransportHello, HOME_BACKEND);
  await Promise.resolve();
  expect(keybindings).toHaveBeenCalledTimes(1);
  expect(refreshSidebarProjections).toHaveBeenCalledTimes(1);
  __setTransportHelloForTest(null, HOME_BACKEND);
});
