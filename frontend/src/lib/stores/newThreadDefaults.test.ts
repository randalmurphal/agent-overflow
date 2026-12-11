import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { errString } from '../utils/errors';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createThreadPane, type ThreadPane } from './thread.svelte';
import { registerPaneForTest } from './panes.svelte';
import {
  applyInitialDraftDefaults,
  applyNewThreadDefaults,
  getNewThreadDefaultsTrackedProjectOpsForTest,
  pendingDraftDefaultsForMaterialize,
  updatePlaceholderDefaults,
} from './newThreadDefaults';
import { applyTransportGap } from './eventsTransportGap';
import { openDraftThreadForProject, switchDraftProject } from './threadCreation.svelte';
import { addProjectLocal, removeProjectLocal } from './projects.svelte';
import { __setTransportHelloForTest } from './transportStatus.svelte';
import { noteProject } from '../transport/entityIndex';
import { HOME_BACKEND } from '../transport/backendKey';
import type { TransportHello } from '../transport/wsClient';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { resetRegistry } from '../../test/resetRegistry';
import { makeThread } from '../../test/helpers/chat';
import type { Project } from '../types/models';
import type { ThreadDefaults } from './bindings';

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: Error) => void;
};

function deferred<T = unknown>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: Error) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flushMicrotasks(rounds = 8): Promise<void> {
  for (let i = 0; i < rounds; i += 1) await Promise.resolve();
}

const registeredProjectIds: string[] = [];

function makeProject(id: string): Project {
  return {
    id,
    name: id,
    path: `/repo-${id}`,
    sortPosition: 0,
    createdAt: 0,
    updatedAt: 0,
    archived: false,
  };
}

function registerProject(id: string): Project {
  const proj = makeProject(id);
  addProjectLocal(proj);
  noteProject(proj.id, HOME_BACKEND);
  registeredProjectIds.push(proj.id);
  return proj;
}

function makeDefaults(
  overrides: Partial<ThreadDefaults & { defaultsRevision?: number }> = {},
): ThreadDefaults & { defaultsRevision?: number } {
  return {
    provider: 'codex',
    model: 'gpt-5-codex',
    reasoningEffort: 'high',
    fastMode: false,
    contextWindow: 0,
    runtimeMode: 'full-access',
    branch: 'main',
    workspacePath: '/repo-default',
    ...overrides,
  };
}

function makeHello(launchId: string): TransportHello {
  return {
    protocolVersion: PROTOCOL_VERSION,
    capabilities: [],
    backendId: 'home-id',
    backendName: 'Home',
    serverTimeMs: 0,
    clockSkewMs: 0,
    bundleId: '',
    bundleVersion: '',
    minShellBuild: 0, shellBuild: 0,
    launchId,
  };
}

function placeholderPane(paneId: string, projectId: string, register = true): ThreadPane {
  const pane = createThreadPane({ paneId });
  pane.startDraftPlaceholder(makeProject(projectId), 'chat', {
    provider: 'claude',
    model: 'sonnet',
    runtimeMode: 'approval-required',
    workspacePath: `/repo-${projectId}`,
    branch: 'main',
  });
  if (register) registerPaneForTest(paneId, pane);
  return pane;
}

function registeredPane(paneId: string): ThreadPane {
  const pane = createThreadPane({ paneId });
  registerPaneForTest(paneId, pane);
  return pane;
}

function mockCreateThread(prefix = 'created') {
  const createdCalls: Array<Record<string, unknown>> = [];
  setBindingMock('CreateThread', async (opts: Record<string, unknown>) => {
    createdCalls.push(opts);
    const projectId = String(opts.projectId);
    return makeThread({
      id: `${prefix}-${createdCalls.length}`,
      projectId,
      projectPath: `/repo-${projectId}`,
      workspacePath: `/repo-${projectId}`,
      provider: (opts.provider as 'codex' | 'claude') ?? 'codex',
      model: String(opts.model ?? ''),
      branch: String(opts.branch ?? ''),
      runtimeMode: opts.runtimeMode as 'approval-required' | 'full-access',
      isDraft: true,
    });
  });
  return createdCalls;
}

beforeEach(() => {
  __setTransportHelloForTest(null);
  setBindingMock('UpdateNewThreadDefaults', async (input: { model?: string; runtimeMode?: string }) =>
    makeDefaults({
      provider: 'claude',
      model: input.model ?? 'sonnet',
      reasoningEffort: '',
      runtimeMode: input.runtimeMode ?? 'full-access',
    }),
  );
});

afterEach(() => {
  for (const id of registeredProjectIds.splice(0)) removeProjectLocal(id);
  __setTransportHelloForTest(null);
});

describe('updatePlaceholderDefaults', () => {
  it('fans new defaults out to siblings on the project and leaves other projects alone', async () => {
    const acting = placeholderPane('main', 'proj-1');
    const sibling = placeholderPane('pane-1', 'proj-1');
    const elsewhere = placeholderPane('pane-2', 'proj-2');

    await updatePlaceholderDefaults(acting, { model: 'opus' });

    expect(acting.thread?.model).toBe('opus');
    expect(sibling.thread?.model).toBe('opus');
    expect(elsewhere.thread?.model).toBe('sonnet');
  });

  it('still applies to an unregistered acting pane and no-ops when the pane has no project', async () => {
    const acting = placeholderPane('main', 'proj-1', false);
    await updatePlaceholderDefaults(acting, { model: 'opus' });
    expect(acting.thread?.model).toBe('opus');

    const empty = createThreadPane({ paneId: 'empty' });
    expect(await updatePlaceholderDefaults(empty, { model: 'opus' })).toBeNull();
  });
});

// `chatbar:new-thread-defaults` is the same fan-out, driven by another client's write.
describe('applyNewThreadDefaults', () => {
  const defaults = makeDefaults({ provider: 'claude', model: 'opus', reasoningEffort: '', branch: '', workspacePath: '' });

  it('converges every draft placeholder on the named project and leaves other projects alone', () => {
    const a = placeholderPane('main', 'proj-1');
    const b = placeholderPane('pane-1', 'proj-1');
    const elsewhere = placeholderPane('pane-2', 'proj-2');

    applyNewThreadDefaults({ projectId: 'proj-1', defaults });

    expect(a.thread?.model).toBe('opus');
    expect(b.thread?.model).toBe('opus');
    expect(elsewhere.thread?.model).toBe('sonnet');
  });

  it('ignores frames with no project or no defaults', () => {
    const pane = placeholderPane('main', 'proj-1');

    applyNewThreadDefaults({ projectId: '', defaults });
    applyNewThreadDefaults({ projectId: 'proj-1', defaults: null as unknown as ThreadDefaults });

    expect(pane.thread?.model).toBe('sonnet');
  });
});

describe('draft defaults seeding, revision fencing, and gap recovery', () => {
  it('defers gaps during seeding and keeps the replacement seed guard intact when an older seed settles', async () => {
    const projA = registerProject('rep-a');
    const projB = registerProject('rep-b');
    const seedA = deferred();
    const seedB = deferred();
    setBindingMock('GetThreadDefaults', (args: { projectId: string }) =>
      args.projectId === projA.id ? seedA.promise : seedB.promise,
    );
    const readProjectDefaults = setBindingMock('GetProjectNewThreadDefaults', async (projectId: string) => ({
      projectId,
      revision: 1,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-historical', runtimeMode: 'approval-required', workspacePath: projB.path }),
    }));

    const pane = registeredPane('draft-replace-pane');
    const openingA = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
    await flushMicrotasks();
    const openingB = openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
    await flushMicrotasks();

    // Gap arrives while replacement draft B is seeding: must defer.
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 1 });
    await flushMicrotasks();
    expect(readProjectDefaults).not.toHaveBeenCalled();

    // Superseded draft A finishes first: must NOT clear B's seed guard or drop B's queued gap.
    seedA.resolve(makeDefaults({ provider: 'claude', model: 'stale-a', workspacePath: projA.path, defaultsRevision: 1 }));
    expect(await openingA).toBeNull();

    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
    await flushMicrotasks();
    expect(readProjectDefaults).not.toHaveBeenCalled();

    // B finishes seeding at rev 2: queued gap resync runs, ignores historical rev 1, keeps Codex.
    seedB.resolve(makeDefaults({ model: 'gpt-5-codex', runtimeMode: 'full-access', workspacePath: projB.path, defaultsRevision: 2 }));
    expect(await openingB).toBe(pane);
    await flushMicrotasks();

    expect(readProjectDefaults).toHaveBeenCalledTimes(1);
    expect(readProjectDefaults).toHaveBeenCalledWith(projB.id);
    expect(pane.thread?.model).toBe('gpt-5-codex');
    expect(pane.thread?.runtimeMode).toBe('full-access');
  });

  it('buffers delayed live events during seeding, fences stale local replies, and resets revisions on launchId restart', async () => {
    __setTransportHelloForTest(makeHello('launch-1'));
    const proj = registerProject('rev-order');
    const seed = deferred();
    setBindingMock('GetThreadDefaults', () => seed.promise);
    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: proj.id,
      revision: 2,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-rev2', runtimeMode: 'approval-required', workspacePath: proj.path }),
    }));

    const pane = registeredPane('rev-order-pane');
    const opening = openDraftThreadForProject({ projectId: proj.id, targetPane: pane });
    await flushMicrotasks();

    // 1. Delayed rev-2 event arrives while fresh rev-3 seed is pending (zero packet loss):
    // buffered without flashing rev 2, then rejected once rev-3 baseline lands.
    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 2,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-rev2', runtimeMode: 'approval-required', workspacePath: proj.path }),
    });
    expect(pane.thread?.model).toBe('');

    seed.resolve(makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 3 }));
    expect(await opening).toBe(pane);
    expect(pane.thread?.model).toBe('gpt-5-rev3');
    expect(pane.thread?.runtimeMode).toBe('full-access');

    // Historical rev-2 gap read also stays rejected against baseline 3.
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
    await flushMicrotasks();
    expect(pane.thread?.model).toBe('gpt-5-rev3');

    // 2. Local RPC reply rev 5 arriving after live rev 6 must not overwrite rev 6.
    const localWrite = deferred();
    setBindingMock('UpdateNewThreadDefaults', () => localWrite.promise);
    const pendingLocal = updatePlaceholderDefaults(pane, { model: 'older-local-rev5' });
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 6,
      defaults: makeDefaults({ model: 'newer-live-rev6', runtimeMode: 'full-access', workspacePath: proj.path }),
    });
    localWrite.resolve(makeDefaults({ model: 'older-local-rev5', runtimeMode: 'approval-required', workspacePath: proj.path, defaultsRevision: 5 }));
    await pendingLocal;
    expect(pane.thread?.model).toBe('newer-live-rev6');

    // 3. Backend restart (new launchId) resets server revisions to 1: rev 1 live & rev 2 gap must apply.
    __setTransportHelloForTest(makeHello('launch-2'));
    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 1,
      defaults: makeDefaults({ provider: 'claude', model: 'post-restart-live', runtimeMode: 'auto', workspacePath: proj.path }),
    });
    expect(pane.thread?.model).toBe('post-restart-live');

    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: proj.id,
      revision: 2,
      defaults: makeDefaults({ provider: 'claude', model: 'post-restart-gap', runtimeMode: 'full-access', workspacePath: proj.path }),
    }));
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
    await flushMicrotasks();
    expect(pane.thread?.model).toBe('post-restart-gap');
    expect(pane.thread?.runtimeMode).toBe('full-access');
  });

  it('reconciles a live update and a queued gap that land while an older seed is pending', async () => {
    const proj = registerProject('live-worktree');
    mockCreateThread('branch');

    // Subcase A: rev-2 live + rev-3 gap while older rev-1 seed is pending -> settles to rev 3.
    const seedA = deferred();
    setBindingMock('GetThreadDefaults', () => seedA.promise);
    const readDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: proj.id,
      revision: 3,
      defaults: makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: proj.path }),
    }));
    const paneA = registeredPane('live-gap-a');
    const openA = openDraftThreadForProject({ projectId: proj.id, targetPane: paneA });
    await flushMicrotasks();

    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 2,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-rev2', runtimeMode: 'auto', workspacePath: proj.path }),
    });
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
    await flushMicrotasks();
    expect(readDefaults).not.toHaveBeenCalled();

    seedA.resolve(makeDefaults({ provider: 'claude', model: 'claude-rev1', runtimeMode: 'approval-required', workspacePath: proj.path, defaultsRevision: 1 }));
    await openA;
    await flushMicrotasks();
    expect(paneA.thread?.model).toBe('gpt-5-rev3');
    expect(paneA.thread?.runtimeMode).toBe('full-access');
  });

  it('keeps explicit worktree and branch edits made while a seed is pending', async () => {
    const proj = registerProject('live-worktree');
    const createdCalls = mockCreateThread('branch');
    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: proj.id,
      revision: 3,
      defaults: makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: proj.path }),
    }));

    // Subcase B: user picks a worktree while rev-3 seed is pending + rev-3 gap queued.
    // Discarded rev-3 seed records baseline 3-1=2 so rev-3 gap still applies while keeping user's worktree/branch.
    const seedB = deferred();
    setBindingMock('GetThreadDefaults', () => seedB.promise);
    const paneB = registeredPane('live-gap-b');
    const openB = openDraftThreadForProject({ projectId: proj.id, targetPane: paneB });
    await flushMicrotasks();

    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 2,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-rev2', runtimeMode: 'auto', workspacePath: proj.path }),
    });
    paneB.applyDraftPlaceholderWorkspace({ workspacePath: '/repo-wt', worktreePath: '/repo-wt', branch: 'feat' });
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
    seedB.resolve(makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 3 }));
    expect(await openB).toBe(paneB);
    await flushMicrotasks();
    expect(paneB.thread?.model).toBe('gpt-5-rev3');
    expect(paneB.thread?.workspacePath).toBe('/repo-wt');
    expect(paneB.thread?.branch).toBe('feat');

    // Subcase C: explicit same-workspace branch checkout ('feature') before seed ('main') lands
    // must keep 'feature' through CreateThread.
    const seedC = deferred();
    setBindingMock('GetThreadDefaults', () => seedC.promise);
    const paneC = registeredPane('branch-co');
    const openC = openDraftThreadForProject({ projectId: proj.id, targetPane: paneC });
    await flushMicrotasks();
    paneC.applyDraftPlaceholderWorkspace({ workspacePath: proj.path, worktreePath: '', branch: 'feature' });
    seedC.resolve(makeDefaults({ model: 'gpt-5-codex', branch: 'main', workspacePath: proj.path, defaultsRevision: 4 }));
    await openC;
    await paneC.ensureMaterializedThread();
    expect(createdCalls).toHaveLength(1);
    expect(createdCalls[0]).toMatchObject({ projectId: proj.id, model: 'gpt-5-codex', branch: 'feature' });
  });

  it.each([
    { name: 'openDraftThreadForProject with lower historical rev', entry: 'open' as const, srcRev: 0, seedRev: 3, histRev: 1, startMode: 'chat' as const, toggleTo: 'plan' as const },
    { name: 'switchDraftProject with equal historical rev 3', entry: 'switch' as const, srcRev: 2, seedRev: 3, histRev: 3, startMode: 'chat' as const, toggleTo: 'plan' as const },
    { name: 'switchDraftProject with equal historical rev 1', entry: 'switch' as const, srcRev: 0, seedRev: 1, histRev: 1, startMode: 'plan' as const, toggleTo: 'chat' as const },
  ])('preserves carried settings after a mode-only toggle ($name)', async (tc) => {
    const src = registerProject(`mode-src-${tc.histRev}`);
    const dst = registerProject(`mode-dst-${tc.histRev}`);
    const pane = registeredPane(`mode-pane-${tc.histRev}`);

    setBindingMock('GetThreadDefaults', async () =>
      makeDefaults({
        provider: 'claude',
        model: 'claude-carried',
        runtimeMode: 'approval-required',
        workspacePath: src.path,
        ...(tc.srcRev > 0 ? { defaultsRevision: tc.srcRev } : {}),
      }),
    );
    await openDraftThreadForProject({ projectId: src.id, targetPane: pane });
    if (tc.startMode !== 'chat') pane.setDraftPlaceholderMode(tc.startMode);
    expect(pane.thread?.mode).toBe(tc.startMode);

    const dstSeed = deferred();
    setBindingMock('GetThreadDefaults', () => dstSeed.promise);
    const readDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: dst.id,
      revision: tc.histRev,
      defaults: makeDefaults({ model: `historical-rev${tc.histRev}`, runtimeMode: 'full-access', workspacePath: dst.path }),
    }));

    const pending = tc.entry === 'open'
      ? openDraftThreadForProject({ projectId: dst.id, targetPane: pane })
      : switchDraftProject(pane, dst);
    await flushMicrotasks();
    pane.setDraftPlaceholderMode(tc.toggleTo);
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: tc.histRev + 10 });
    dstSeed.resolve(makeDefaults({
      model: tc.entry === 'open' ? 'claude-carried' : `historical-rev${tc.histRev}`,
      provider: tc.entry === 'open' ? 'claude' : 'codex',
      runtimeMode: tc.entry === 'open' ? 'approval-required' : 'full-access',
      branch: `${dst.id}-main`,
      workspacePath: dst.path,
      defaultsRevision: tc.seedRev,
    }));

    expect(await pending).toBe(tc.entry === 'open' ? pane : true);
    await flushMicrotasks();
    expect(readDefaults).toHaveBeenCalledWith(dst.id);
    expect(pane.thread?.mode).toBe(tc.toggleTo);
    expect(pane.thread?.model).toBe('claude-carried');
    expect(pane.thread?.runtimeMode).toBe('approval-required');
    expect(pane.thread?.branch).toBe(`${dst.id}-main`);
  });

  it('switchDraftProject returns true on historical push, newer push, and destination seed error while keeping revision floor', async () => {
    const src = registerProject('sw-src');
    const dstHist = registerProject('sw-hist');
    const dstNew = registerProject('sw-new');
    const dstErr = registerProject('sw-err');
    const pane = registeredPane('sw-pane');

    setBindingMock('GetThreadDefaults', async () =>
      makeDefaults({ provider: 'claude', model: 'claude-carried', runtimeMode: 'approval-required', workspacePath: src.path, defaultsRevision: 3 }),
    );
    await openDraftThreadForProject({ projectId: src.id, targetPane: pane });

    // 1. Historical rev-2 destination push during switch to baseline rev 3: returns true, keeps carried model.
    const histSeed = deferred();
    setBindingMock('GetThreadDefaults', () => histSeed.promise);
    const swHist = switchDraftProject(pane, dstHist);
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: dstHist.id,
      revision: 2,
      defaults: makeDefaults({ model: 'hist-rev2', branch: 'stale-branch', workspacePath: dstHist.path }),
    });
    histSeed.resolve(makeDefaults({ model: 'dest-seed-rev3', branch: 'dst-main', workspacePath: dstHist.path, defaultsRevision: 3 }));
    expect(await swHist).toBe(true);
    expect(pane.thread?.projectId).toBe(dstHist.id);
    expect(pane.thread?.model).toBe('claude-carried');
    expect(pane.thread?.branch).toBe('dst-main');

    // 2. Genuinely newer rev-4 destination push during switch to baseline rev 3: returns true, applies rev 4.
    const newSeed = deferred();
    setBindingMock('GetThreadDefaults', () => newSeed.promise);
    const swNew = switchDraftProject(pane, dstNew);
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: dstNew.id,
      revision: 4,
      defaults: makeDefaults({ model: 'newer-rev4', runtimeMode: 'full-access', branch: 'dst-new', workspacePath: dstNew.path }),
    });
    newSeed.resolve(makeDefaults({ model: 'dest-seed-rev3', branch: 'dst-new', workspacePath: dstNew.path, defaultsRevision: 3 }));
    expect(await swNew).toBe(true);
    expect(pane.thread?.model).toBe('newer-rev4');
    expect(pane.thread?.runtimeMode).toBe('full-access');

    // 3. Destination GetThreadDefaults rejects: returns true AND retains observed rev-4 floor
    // across both queued and subsequent historical rev-1 gaps.
    const errSeed = deferred();
    setBindingMock('GetThreadDefaults', () => errSeed.promise);
    const readDefaults = setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: dstErr.id,
      revision: 1,
      defaults: makeDefaults({ provider: 'claude', model: 'hist-rev1', runtimeMode: 'approval-required', workspacePath: dstErr.path }),
    }));
    const swErr = switchDraftProject(pane, dstErr);
    await flushMicrotasks();
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 5 });
    errSeed.reject(new Error('destination defaults timed out'));
    expect(await swErr).toBe(true);
    await flushMicrotasks();
    expect(readDefaults).toHaveBeenCalledTimes(1);
    expect(pane.thread?.projectId).toBe(dstErr.id);
    expect(pane.thread?.model).toBe('newer-rev4');

    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 6 });
    await flushMicrotasks();
    expect(readDefaults).toHaveBeenCalledTimes(2);
    expect(pane.thread?.model).toBe('newer-rev4');
  });

  it('keeps an explicit pick whose write echo lands before its reply during a higher-revision seed', async () => {
    const proj = registerProject('picker-cases');

    // Case 1: Echo before RPC reply during higher-revision machine-wide seed preserves explicit pick.
    const seed1 = deferred();
    const write1 = deferred();
    setBindingMock('GetThreadDefaults', () => seed1.promise);
    setBindingMock('UpdateNewThreadDefaults', () => write1.promise);
    const pane1 = registeredPane('picker-echo');
    const open1 = openDraftThreadForProject({ projectId: proj.id, targetPane: pane1 });
    await flushMicrotasks();

    const local1 = updatePlaceholderDefaults(pane1, { provider: 'claude', model: 'user-picked', runtimeMode: 'approval-required' });
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 4,
      defaults: makeDefaults({ provider: 'claude', model: 'user-picked', runtimeMode: 'approval-required', workspacePath: proj.path }),
    });
    seed1.resolve(makeDefaults({ model: 'other-project-rev5', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 5 }));
    expect(await open1).toBe(pane1);
    write1.resolve(makeDefaults({ provider: 'claude', model: 'user-picked', runtimeMode: 'approval-required', workspacePath: proj.path, defaultsRevision: 4 }));
    await local1;
    expect(pane1.thread?.model).toBe('user-picked');
    expect(pane1.thread?.runtimeMode).toBe('approval-required');
  });

  it('reconciles picker write rejections, cross-pane materialization waits, and revisioned vs unversioned gap fences', async () => {
    const proj = registerProject('picker-cases');
    const createdCalls = mockCreateThread('picker');

    // Case 2: Rejected picker write while multiple panes are seeding reconciles parked seed + buffered live rev 4 on every pane.
    const seeds2 = [deferred(), deferred()];
    let seedIdx = 0;
    setBindingMock('GetThreadDefaults', () => seeds2[seedIdx++].promise);
    const rejWrite = deferred();
    setBindingMock('UpdateNewThreadDefaults', () => rejWrite.promise);
    const pA = registeredPane('rej-a');
    const pB = registeredPane('rej-b');
    const oA = openDraftThreadForProject({ projectId: proj.id, targetPane: pA });
    const oB = openDraftThreadForProject({ projectId: proj.id, targetPane: pB });
    await flushMicrotasks();

    const failing = updatePlaceholderDefaults(pA, { provider: 'claude', model: 'rejected-choice', runtimeMode: 'approval-required' });
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: proj.id,
      revision: 4,
      defaults: makeDefaults({ model: 'live-rev4', runtimeMode: 'approval-required', workspacePath: proj.path }),
    });
    const seedPayload = makeDefaults({ model: 'seed-rev3', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 3 });
    seeds2[0].resolve(seedPayload);
    seeds2[1].resolve(seedPayload);
    await Promise.all([oA, oB]);
    rejWrite.reject(new Error('server rejected write'));
    await expect(failing).rejects.toThrow('server rejected write');
    expect(pA.thread?.model).toBe('live-rev4');
    expect(pB.thread?.model).toBe('live-rev4');

    // Case 3: Rejected picker write on a seeded pane does not discard an in-flight revisioned gap recovery.
    const gapAfterRej = deferred();
    setBindingMock('GetProjectNewThreadDefaults', () => gapAfterRej.promise);
    const rejSeeded = deferred();
    setBindingMock('UpdateNewThreadDefaults', () => rejSeeded.promise);
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 5 });
    await flushMicrotasks();
    const failingSeeded = updatePlaceholderDefaults(pA, { model: 'rejected-seeded' });
    await flushMicrotasks();
    rejSeeded.reject(new Error('write rejected'));
    await expect(failingSeeded).rejects.toThrow('write rejected');
    gapAfterRej.resolve({
      projectId: proj.id,
      revision: 5,
      defaults: makeDefaults({ provider: 'claude', model: 'recovered-rev5', runtimeMode: 'approval-required', workspacePath: proj.path }),
    });
    await flushMicrotasks();
    expect(pA.thread?.model).toBe('recovered-rev5');

    // Case 4: Unversioned local write reply fences a higher-revision stale deferred gap reply
    // (rev 6 > previously installed rev 5, so only the unversioned-write fence rejects it).
    const staleGap = deferred();
    setBindingMock('GetProjectNewThreadDefaults', () => staleGap.promise);
    setBindingMock('UpdateNewThreadDefaults', async () =>
      makeDefaults({ provider: 'claude', model: 'unversioned-local', runtimeMode: 'approval-required', workspacePath: proj.path }),
    );
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 6 });
    await flushMicrotasks();
    await updatePlaceholderDefaults(pA, { model: 'unversioned-local', runtimeMode: 'approval-required' });
    staleGap.resolve({
      projectId: proj.id,
      revision: 6,
      defaults: makeDefaults({ model: 'stale-over-local', runtimeMode: 'full-access', workspacePath: proj.path }),
    });
    await flushMicrotasks();
    expect(pA.thread?.model).toBe('unversioned-local');

    // Case 5: Already-seeded sibling pane B awaits an in-flight local picker write from pane A
    // BEFORE any gap arrives, and once a newer rev-8 gap overlaps a rev-7 local reply, rev 8 wins.
    const revWrite = deferred();
    const newerGap = deferred();
    setBindingMock('UpdateNewThreadDefaults', () => revWrite.promise);
    setBindingMock('GetProjectNewThreadDefaults', () => newerGap.promise);
    const writingRev7 = updatePlaceholderDefaults(pA, { model: 'local-rev7', runtimeMode: 'full-access' });
    await flushMicrotasks();

    // Start materializing pane B while pane A's local write is the ONLY in-flight blocker.
    const matB = pB.ensureMaterializedThread();
    await flushMicrotasks();
    expect(createdCalls).toHaveLength(0);

    // Now issue an overlapping gap (rev 8); local reply rev 7 lands first, then gap rev 8 wins.
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 8 });
    await flushMicrotasks();
    revWrite.resolve(makeDefaults({ model: 'local-rev7', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 7 }));
    await writingRev7;
    await flushMicrotasks();
    expect(createdCalls).toHaveLength(0);

    newerGap.resolve({
      projectId: proj.id,
      revision: 8,
      defaults: makeDefaults({ model: 'gap-rev8', runtimeMode: 'approval-required', workspacePath: proj.path }),
    });
    expect(await matB).toBe('picker-1');
    expect(createdCalls).toHaveLength(1);
    expect(createdCalls[0]).toMatchObject({ projectId: proj.id, model: 'gap-rev8', runtimeMode: 'approval-required' });
    expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
  });

  it('materialization settles cold historical pushes, standalone gaps, newer live updates, and draft replacement cleanly', async () => {
    const projB = registerProject('mat-b');
    const projA = registerProject('mat-a');
    const createdCalls = mockCreateThread('mat');
    const pane = registeredPane('mat-pane');

    // 1. Cold client (rev 0) + held rev-3 seed + delayed rev-2 event -> waits for seed, rejects rev 2.
    const coldSeed = deferred();
    setBindingMock('GetThreadDefaults', () => coldSeed.promise);
    const openCold = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: projA.id,
      revision: 2,
      defaults: makeDefaults({ provider: 'claude', model: 'hist-rev2', runtimeMode: 'approval-required', workspacePath: projA.path }),
    });
    const matCold = pane.ensureMaterializedThread();
    await flushMicrotasks();
    expect(createdCalls).toHaveLength(0);
    coldSeed.resolve(makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: projA.path, defaultsRevision: 3 }));
    expect(await matCold).toBe('mat-1');
    await openCold;
    expect(createdCalls[0]).toMatchObject({ projectId: projA.id, model: 'gpt-5-rev3', runtimeMode: 'full-access' });

    // 2. Carried full-access draft + standalone gap during held seed -> waits for seed AND gap read -> rev 4 approval-required.
    const gapSeed = deferred();
    const gapRead = deferred();
    setBindingMock('GetThreadDefaults', (args: { projectId: string }) =>
      args.projectId === projB.id
        ? Promise.resolve(makeDefaults({ model: 'carried', runtimeMode: 'full-access', workspacePath: projB.path, defaultsRevision: 3 }))
        : gapSeed.promise,
    );
    setBindingMock('GetProjectNewThreadDefaults', () => gapRead.promise);
    await openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
    const openGap = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
    await flushMicrotasks();
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
    const matGap = pane.ensureMaterializedThread();
    await flushMicrotasks();
    expect(createdCalls).toHaveLength(1);
    gapSeed.resolve(makeDefaults({ model: 'carried', runtimeMode: 'full-access', workspacePath: projA.path, defaultsRevision: 3 }));
    await flushMicrotasks();
    expect(createdCalls).toHaveLength(1);
    gapRead.resolve({
      projectId: projA.id,
      revision: 4,
      defaults: makeDefaults({ model: 'gap-rev4', runtimeMode: 'approval-required', workspacePath: projA.path }),
    });
    expect(await matGap).toBe('mat-2');
    await openGap;
    expect(createdCalls[1]).toMatchObject({ projectId: projA.id, model: 'gap-rev4', runtimeMode: 'approval-required' });

    // 3. Newer live rev-5 during held rev-4 seed -> waits for seed, applies rev 5 before CreateThread.
    const liveSeed = deferred();
    setBindingMock('GetThreadDefaults', () => liveSeed.promise);
    const openLive = openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
    await flushMicrotasks();
    applyNewThreadDefaults({
      projectId: projA.id,
      revision: 5,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-rev5', runtimeMode: 'approval-required', workspacePath: projA.path }),
    });
    const matLive = pane.ensureMaterializedThread();
    liveSeed.resolve(makeDefaults({ model: 'gpt-5-rev4', runtimeMode: 'full-access', workspacePath: projA.path, defaultsRevision: 4 }));
    expect(await matLive).toBe('mat-3');
    await openLive;
    expect(createdCalls[2]).toMatchObject({ projectId: projA.id, provider: 'claude', model: 'claude-rev5', runtimeMode: 'approval-required' });

    // 4. Replacing a draft interrupts its pending gap-read wait so replacement materializes immediately.
    const heldA = deferred();
    setBindingMock('GetThreadDefaults', async (args: { projectId: string }) =>
      makeDefaults({
        model: args.projectId === projA.id ? 'model-a' : 'model-b',
        workspacePath: args.projectId === projA.id ? projA.path : projB.path,
        defaultsRevision: 5,
      }),
    );
    setBindingMock('GetProjectNewThreadDefaults', (projectId: string) =>
      projectId === projA.id ? heldA.promise : Promise.resolve(null),
    );
    await openDraftThreadForProject({ projectId: projA.id, targetPane: pane });
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 6 });
    await flushMicrotasks();
    const matA = pane.ensureMaterializedThread();
    await openDraftThreadForProject({ projectId: projB.id, targetPane: pane });
    expect(await matA).toBeNull();
    expect(await pane.ensureMaterializedThread()).toBe('mat-4');
    expect(createdCalls[3]).toMatchObject({ projectId: projB.id, model: 'model-b' });
    heldA.resolve(null);
    await flushMicrotasks();
    expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
  });

  it('tracks overlapping gap failures, retries, delayed live events, and superseded retry waits without stale CreateThread calls', async () => {
    const proj = registerProject('gap-retry');
    const createdCalls = mockCreateThread('retry');
    const gapReads: Deferred<unknown>[] = [];
    setBindingMock('GetThreadDefaults', async () =>
      makeDefaults({ model: 'gpt-5-rev2', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 2 }),
    );
    setBindingMock('GetProjectNewThreadDefaults', () => {
      const d = deferred();
      gapReads.push(d);
      return d.promise;
    });

    const pane = registeredPane('gap-retry-pane');
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const errLog = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      await openDraftThreadForProject({ projectId: proj.id, targetPane: pane });

      // Wait until the failure handler's catch branch has logged and recorded the failure
      // before settling an older read (a synchronous reject + resolve in one turn runs
      // older .then() ahead of newer .then().catch()).
      const waitForGapWarn = async (needle: string) => {
        await vi.waitFor(() => {
          const matched = warn.mock.calls.some((args) =>
            args.some((arg) => (errString(arg)).includes(needle)),
          );
          expect(matched).toBe(true);
        });
      };

      // 1. Standalone failure surfaces an error without calling CreateThread, and pressing
      // send again recovers cleanly on retry with zero further external events.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 2 });
      await flushMicrotasks();
      expect(gapReads).toHaveLength(1);
      const failedAttempt = pane.ensureMaterializedThread();
      gapReads[0].reject(new Error('transient store failure'));
      expect(await failedAttempt).toBeNull();
      expect(createdCalls).toHaveLength(0);
      expect(pane.hasDraftPlaceholder).toBe(true);
      expect(pane.generalError).toContain('transient store failure');

      const standaloneRetry = pane.ensureMaterializedThread();
      await flushMicrotasks();
      expect(gapReads).toHaveLength(2);
      gapReads[1].resolve({
        projectId: proj.id,
        revision: 3,
        defaults: makeDefaults({ model: 'gpt-5-standalone-retry', runtimeMode: 'approval-required', workspacePath: proj.path }),
      });
      expect(await standaloneRetry).toBe('retry-1');
      expect(createdCalls).toHaveLength(1);
      expect(createdCalls[0]).toMatchObject({ projectId: proj.id, model: 'gpt-5-standalone-retry', runtimeMode: 'approval-required' });
      expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);

      // Re-open a fresh draft at rev 3 (full-access) for overlapping-gap cases.
      setBindingMock('GetThreadDefaults', async () =>
        makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: proj.path, defaultsRevision: 3 }),
      );
      await openDraftThreadForProject({ projectId: proj.id, targetPane: pane });

      // 2. Overlapping gaps A & B: newer B fails FIRST (catch runs), then older A returns rev 3 ->
      // A must NOT clear B's failure.
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 3 });
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 4 });
      await flushMicrotasks();
      expect(gapReads).toHaveLength(4);
      const attempt1 = pane.ensureMaterializedThread();
      gapReads[3].reject(new Error('gap B failed'));
      await waitForGapWarn('gap B failed');
      gapReads[2].resolve({
        projectId: proj.id,
        revision: 3,
        defaults: makeDefaults({ model: 'gpt-5-rev3', runtimeMode: 'full-access', workspacePath: proj.path }),
      });
      expect(await attempt1).toBeNull();
      expect(createdCalls).toHaveLength(1);
      expect(pane.hasDraftPlaceholder).toBe(true);
      expect(pane.generalError).toContain('gap B failed');

      // 3. Delayed live rev-4 updates the pane but must NOT clear the failed gap state.
      applyNewThreadDefaults({
        projectId: proj.id,
        revision: 4,
        defaults: makeDefaults({ model: 'gpt-5-delayed-rev4', runtimeMode: 'full-access', workspacePath: proj.path }),
      });
      expect(pane.thread?.model).toBe('gpt-5-delayed-rev4');

      // 4. Retry C starts; newer gap D starts and rejects FIRST (catch runs) before C returns
      // pre-change rev 4 -> C must NOT release CreateThread; D's error must surface.
      const attempt2 = pane.ensureMaterializedThread();
      await flushMicrotasks();
      expect(gapReads).toHaveLength(5);
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 5 });
      await flushMicrotasks();
      expect(gapReads).toHaveLength(6);
      gapReads[5].reject(new Error('gap D failed'));
      await waitForGapWarn('gap D failed');
      gapReads[4].resolve({
        projectId: proj.id,
        revision: 4,
        defaults: makeDefaults({ model: 'gpt-5-delayed-rev4', runtimeMode: 'full-access', workspacePath: proj.path }),
      });
      expect(await attempt2).toBeNull();
      expect(createdCalls).toHaveLength(1);
      expect(pane.generalError).toContain('gap D failed');

      // 5. Superseded retry E rejects while newer gap F is STILL HELD ->
      // send stays pending until F resolves, then calls CreateThread once with rev 5 approval-required.
      let settled = false;
      const attempt3 = pane.ensureMaterializedThread().then((id) => {
        settled = true;
        return id;
      });
      await flushMicrotasks();
      expect(gapReads).toHaveLength(7);
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 6 });
      await flushMicrotasks();
      expect(gapReads).toHaveLength(8);

      gapReads[6].reject(new Error('superseded retry E failed'));
      await waitForGapWarn('superseded retry E failed');
      await flushMicrotasks();
      expect(settled).toBe(false);
      expect(createdCalls).toHaveLength(1);

      gapReads[7].resolve({
        projectId: proj.id,
        revision: 5,
        defaults: makeDefaults({ model: 'gpt-5-rev5', runtimeMode: 'approval-required', workspacePath: proj.path }),
      });
      expect(await attempt3).toBe('retry-2');
      expect(createdCalls).toHaveLength(2);
      expect(createdCalls[1]).toMatchObject({ projectId: proj.id, model: 'gpt-5-rev5', runtimeMode: 'approval-required' });
      expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);

      // 6. Conversely, newer gap H succeeding BEFORE older retry G fails must NOT re-arm failure.
      await openDraftThreadForProject({ projectId: proj.id, targetPane: pane });
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 7 });
      await flushMicrotasks();
      gapReads[8].reject(new Error('arm failure'));
      await waitForGapWarn('arm failure');

      const attempt4 = pane.ensureMaterializedThread();
      await flushMicrotasks();
      applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 8 });
      await flushMicrotasks();
      expect(gapReads).toHaveLength(11);

      gapReads[10].resolve({
        projectId: proj.id,
        revision: 6,
        defaults: makeDefaults({ model: 'gpt-5-rev6', runtimeMode: 'approval-required', workspacePath: proj.path }),
      });
      await flushMicrotasks();
      gapReads[9].reject(new Error('stale retry G failed'));
      expect(await attempt4).toBe('retry-3');
      expect(createdCalls[2]).toMatchObject({ projectId: proj.id, model: 'gpt-5-rev6', runtimeMode: 'approval-required' });
      expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
    } finally {
      warn.mockRestore();
      errLog.mockRestore();
    }
  });
});

describe('applyInitialDraftDefaults baseline check', () => {
  it('rejects historical project snapshots older than the initial seed baseline', async () => {
    const pane = placeholderPane('baseline-pane', 'proj-a');
    applyInitialDraftDefaults(pane, HOME_BACKEND, {
      provider: 'codex',
      model: 'gpt-5-codex',
      runtimeMode: 'full-access',
      defaultsRevision: 2,
    });
    setBindingMock('GetProjectNewThreadDefaults', async () => ({
      projectId: 'proj-a',
      revision: 1,
      defaults: makeDefaults({ provider: 'claude', model: 'claude-sonnet', runtimeMode: 'approval-required' }),
    }));
    applyTransportGap({ channel: 'chatbar:new-thread-defaults', seq: 1 });
    await flushMicrotasks();
    expect(pane.thread?.model).toBe('gpt-5-codex');
    expect(pane.thread?.runtimeMode).toBe('full-access');
  });
});

describe('the store across a reset', () => {
  // No pane owns the waiting draft, so closing the test's panes, which
  // cancels their own drafts' waits, cannot release it.
  it('releases a materialization waiting on an unanswered picker write', async () => {
    let released = false;
    const proj = registerProject('reset-wait');
    const write = deferred();
    setBindingMock('UpdateNewThreadDefaults', () => write.promise);
    const pane = placeholderPane('reset-wait', proj.id);
    void updatePlaceholderDefaults(pane, { model: 'picked' });
    await flushMicrotasks();

    const wait = pendingDraftDefaultsForMaterialize('draft-without-pane', proj.id);
    expect(wait).not.toBeNull();
    void wait?.then(() => { released = true; });
    await flushMicrotasks();
    expect(released).toBe(false);

    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    await flushMicrotasks();
    expect(released).toBe(true);
    expect(getNewThreadDefaultsTrackedProjectOpsForTest()).toBe(0);
  });
});
