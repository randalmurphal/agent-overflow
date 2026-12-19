import { makeThread as makeBaseThread } from '../../test/helpers/chat';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Project, Thread } from '../types/models';
import type { PaneLayoutPersistedSettings } from '../types/settings';
import {
  flushPaneLayoutPersistence,
  getPaneLayoutItems,
  paneLayoutMutationRevision,
  addPaneLayoutItem,
  setMainPaneLayoutForTest,
  applyPaneBoundaryDrag,
  setPaneLayoutItemsForTest,
  setPaneLayoutPersistenceHandlers,
} from './paneLayout.svelte';
import { getCompanionPane } from './companionPanes.svelte';
import {
  agentScopeForPane,
  disposeAgentStateForPane,
  openAgentCompanion,
} from './agentPane.svelte';
import {
  createPane,
  destroyPane,
  hydrateRestoredPaneRegistry,
  focusPane,
  getAllPanes,
  getFocusedPaneId,
  mountThreadInPane,
  openEmptyPane,
  resetPaneRegistry,
} from './panes.svelte';
import {
  installPaneLayoutPersistence,
  loadPersistedPaneLayout,
  persistPaneLayout,
  waitForPaneLayoutPersistenceForTest,
} from './paneLayoutPersistence';
import {
  appStorageGet,
  hydrateAppStorage,
  reinitAppStorageForTest,
} from './appStorage';
import { installPaneMocks, makeItem } from '../../test/helpers/chat';
import { setHostWindowFromBootstrap } from '../transport/pageHost';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { resetRegistry } from '../../test/resetRegistry';
import { restoreTicketPane, ticketPaneCarrier, ticketPaneRecord } from './ticketPanes.svelte';
import { HOME_BACKEND } from '../transport/backendKey';

const LEGACY_KEY = 'agentOverflowPaneLayout';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    title: 'Thread',
    workspacePath: '/tmp',
    projectPath: '/tmp',
    ...overrides,
  });
}

function seedPane(paneId: string, thread: Thread): void {
  const pane = createPane(paneId);
  pane.replaceThread(thread);
}

// A thread whose hydration blows up. The throw is on `contextWindow` rather than `id`
// deliberately: `id` is read by the restore path BEFORE hydration (matching
// persisted pane rows to threads, and the one-thread-one-pane dedup), so a
// counted `id` getter models "hydration failed" only until the next reader is
// added — and then it throws synchronously outside the per-pane isolation and
// takes the whole restore with it. `contextWindow` is read by `switchThread`.
function makeThreadThatThrowsDuringSwitch(threadId: string): Thread {
  const thread = makeFixtureThread({ id: threadId });
  Object.defineProperty(thread, 'contextWindow', {
    configurable: true,
    get: () => {
      throw new Error('switch failed');
    },
  });
  return thread;
}

function makeSavedLayout(
  panes: Array<
    | { paneId: string; threadId: string; widthPx: number }
    | { paneId: string; kind: 'thread'; threadId: string; widthPx: number }
    | { paneId: string; kind: 'plan' | 'review'; sourcePaneId: string; widthPx: number }
    | { paneId: string; kind: 'pulls' | 'workflows'; widthPx: number }
    | { paneId: string; kind: 'ticket'; widthPx: number; ticket?: unknown }
    | {
        paneId: string;
        kind: 'agent';
        sourcePaneId: string;
        widthPx: number;
        agentScope: { scopeItemId: string; breadcrumb: { itemId: string; label: string }[] };
      }
  >,
  focusedPaneId: string | null,
): PaneLayoutPersistedSettings {
  return {
    version: 3,
    panes: panes.map((pane) => 'kind' in pane ? pane : { ...pane, kind: 'thread' }) as PaneLayoutPersistedSettings['panes'],
    focusedPaneId,
  };
}

function makeSavedLayoutV1(
  panes: Array<{ paneId: string; threadId: string; ratio: number }>,
  focusedPaneId: string | null,
): unknown {
  return { version: 1, panes, focusedPaneId };
}

// A reload: the closing page's panes go without saving the layout, and the
// next page saves again.
function reloadPanes(): void {
  setPaneLayoutPersistenceHandlers(null);
  resetPaneRegistry('main');
  installPaneLayoutPersistence();
}

function persistedPaneLayout(): unknown {
  const raw = appStorageGet('paneLayout');
  return raw === null ? null : JSON.parse(raw);
}

/**
 * Seed the appStorage bucket with a persisted layout by hydrating from
 * a mocked GetUIState (mirrors a real boot: server bucket → memory).
 * Passing null leaves the bucket empty.
 */
async function installUIStateMock(initialPaneLayout: unknown = makeSavedLayout([], null)) {
  localStorage.clear();
  reinitAppStorageForTest();
  setBindingMock('GetUIState', async () =>
    initialPaneLayout === null ? {} : { paneLayout: JSON.stringify(initialPaneLayout) },
  );
  await hydrateAppStorage();
  const writes = vi.spyOn(localStorage, 'setItem');
  writes.mockClear();
  return { get writeCount() { return writes.mock.calls.filter(([key]) => key === 'agent-overflow:uistate:bucket').length; } };
}

describe('pane layout persistence', () => {
  it('keeps a pane opened while the initial computer was still loading', async () => {
    const revision = paneLayoutMutationRevision();
    seedPane('chosen-now', makeFixtureThread());
    addPaneLayoutItem({ id: 'chosen-now', paneId: 'chosen-now', kind: 'thread', widthPx: 500 });
    await loadPersistedPaneLayout([], revision);
    expect(getPaneLayoutItems().map((pane) => pane.id)).toContain('chosen-now');
    expect(getAllPanes().get('chosen-now')?.threadId).toBe('thread-1');
  });

  async function setUp(): Promise<void> {
    localStorage.removeItem(LEGACY_KEY);
    setMainPaneLayoutForTest();
    installPaneLayoutPersistence();
    await installUIStateMock();
  }
  beforeEach(setUp);

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('applies nothing from a restore begun before the reset', async () => {
    const left = makeFixtureThread({ id: 'left-thread' });
    let answerAbandonedRead: (() => void) | undefined;
    await installUIStateMock(makeSavedLayout([{ paneId: 'left', threadId: 'left-thread', widthPx: 660 }], 'left'));
    setBindingMock('ListThreads', () => new Promise<Thread[]>((resolve) => { answerAbandonedRead = () => resolve([left]); }));
    void loadPersistedPaneLayout();
    await vi.waitFor(() => expect(answerAbandonedRead).toBeDefined());

    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    await setUp();
    installPaneMocks();
    answerAbandonedRead?.();
    for (let i = 0; i < 10; i += 1) await Promise.resolve();
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['main']);
    expect(getAllPanes().has('left')).toBe(false);
  });

  it('round-trips panes, review/plan companions, and the focused pane id through appStorage', async () => {
    const left = makeFixtureThread({ id: 'left-thread', title: 'Left' });
    const right = makeFixtureThread({ id: 'right-thread', title: 'Right' });
    installPaneMocks();
    seedPane('left', left);
    seedPane('right', right);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
      { id: 'plan-left', paneId: 'plan-left', kind: 'plan', widthPx: 590, sourcePaneId: 'left' },
      { id: 'review-left', paneId: 'review-left', kind: 'review', widthPx: 720, sourcePaneId: 'left' },
      { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1100 },
    ]);
    focusPane('right');

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();
    reloadPanes();
    setPaneLayoutItemsForTest([]);

    await loadPersistedPaneLayout([left, right]);

    expect(persistedPaneLayout()).toEqual(makeSavedLayout([
      { paneId: 'left', threadId: 'left-thread', widthPx: 660 },
      { paneId: 'plan-left', kind: 'plan', sourcePaneId: 'left', widthPx: 590 },
      { paneId: 'review-left', kind: 'review', sourcePaneId: 'left', widthPx: 720 },
      { paneId: 'right', threadId: 'right-thread', widthPx: 1100 },
    ], 'right'));
    expect(getPaneLayoutItems()).toEqual([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
      { id: 'plan-left', paneId: 'plan-left', kind: 'plan', widthPx: 590, sourcePaneId: 'left' },
      { id: 'review-left', paneId: 'review-left', kind: 'review', widthPx: 720, sourcePaneId: 'left' },
      { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1100 },
    ]);
    expect(getAllPanes().get('left')?.threadId).toBe('left-thread');
    expect(getAllPanes().get('right')?.threadId).toBe('right-thread');
    expect(getCompanionPane('plan-left')).toEqual({
      paneId: 'plan-left',
      kind: 'plan',
      sourcePaneId: 'left',
    });
    expect(getCompanionPane('review-left')).toEqual({
      paneId: 'review-left',
      kind: 'review',
      sourcePaneId: 'left',
    });
    expect(getFocusedPaneId()).toBe('right');
  });

  it('round-trips a focused companion pane id', async () => {
    const left = makeFixtureThread({ id: 'left-thread', title: 'Left' });
    installPaneMocks();
    seedPane('left', left);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
      { id: 'review-left', paneId: 'review-left', kind: 'review', widthPx: 720, sourcePaneId: 'left' },
    ]);
    focusPane('review-left');

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();
    reloadPanes();
    setPaneLayoutItemsForTest([]);

    await loadPersistedPaneLayout([left]);

    // hydrate falls back to a thread pane first; the focused companion is
    // upgraded once its layout item is restored.
    expect(getFocusedPaneId()).toBe('review-left');
    expect(getCompanionPane('review-left')).toEqual({
      paneId: 'review-left',
      kind: 'review',
      sourcePaneId: 'left',
    });
  });

  it('round-trips tool panes in their place among threads and companions, with tool focus', async () => {
    const left = makeFixtureThread({ id: 'left-thread', title: 'Left' });
    const right = makeFixtureThread({ id: 'right-thread', title: 'Right' });
    installPaneMocks();
    seedPane('left', left);
    seedPane('right', right);
    setPaneLayoutItemsForTest([
      { id: 'tool-pulls', paneId: 'tool-pulls', kind: 'pulls', widthPx: 610 },
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
      { id: 'review-left', paneId: 'review-left', kind: 'review', widthPx: 720, sourcePaneId: 'left' },
      { id: 'tool-workflows', paneId: 'tool-workflows', kind: 'workflows', widthPx: 800 },
      { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1100 },
    ]);
    focusPane('tool-workflows');

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();
    reloadPanes();
    setPaneLayoutItemsForTest([]);

    await loadPersistedPaneLayout([left, right]);

    expect(persistedPaneLayout()).toEqual(makeSavedLayout([
      { paneId: 'tool-pulls', kind: 'pulls', widthPx: 610 },
      { paneId: 'left', threadId: 'left-thread', widthPx: 660 },
      { paneId: 'review-left', kind: 'review', sourcePaneId: 'left', widthPx: 720 },
      { paneId: 'tool-workflows', kind: 'workflows', widthPx: 800 },
      { paneId: 'right', threadId: 'right-thread', widthPx: 1100 },
    ], 'tool-workflows'));
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual([
      'tool-pulls', 'left', 'review-left', 'tool-workflows', 'right',
    ]);
    expect(getPaneLayoutItems()[0]).toEqual({ id: 'tool-pulls', paneId: 'tool-pulls', kind: 'pulls', widthPx: 610 });
    expect(getFocusedPaneId()).toBe('tool-workflows');
    expect(getAllPanes().has('tool-workflows')).toBe(false);
  });

  it('round-trips a ticket pane of the home computer in its place, focused, with its ticket', async () => {
    const thread = makeFixtureThread({ id: 'thread-a' });
    installPaneMocks();
    seedPane('left', thread);
    // What names the ticket, and nothing a tracker wrote.
    const saved = { backend: HOME_BACKEND, connection: 'c1', issue: '10001' };
    restoreTicketPane('ticket-a', saved);
    setPaneLayoutItemsForTest([
      { id: 'ticket-a', paneId: 'ticket-a', kind: 'ticket', widthPx: 640 },
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
    ]);
    focusPane('ticket-a');

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();
    reloadPanes();
    setPaneLayoutItemsForTest([]);
    expect(ticketPaneRecord('ticket-a')).toBeNull();

    await loadPersistedPaneLayout([thread]);

    expect(persistedPaneLayout()).toEqual(makeSavedLayout([
      { paneId: 'ticket-a', kind: 'ticket', ticket: saved, widthPx: 640 },
      { paneId: 'left', threadId: 'thread-a', widthPx: 660 },
    ], 'ticket-a'));
    expect(getPaneLayoutItems()).toEqual([
      { id: 'ticket-a', paneId: 'ticket-a', kind: 'ticket', widthPx: 640 },
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
    ]);
    expect(getFocusedPaneId()).toBe('ticket-a');
    expect(ticketPaneCarrier('ticket-a')).toEqual(saved);
  });

  it('reads a ticket pane saved with its key, title, board and tracker, and the next save writes none of them', async () => {
    await installUIStateMock(makeSavedLayout([
      { paneId: 'ticket-a', kind: 'ticket', widthPx: 640, ticket: { backend: HOME_BACKEND, connection: 'c1', issue: '10001', key: 'WEB-1', title: 'Issue 1', board: '1', kind: 'jira' } },
    ], 'ticket-a'));
    await loadPersistedPaneLayout([]);
    expect(ticketPaneRecord('ticket-a')).toMatchObject({ ticket: { ref: { backend: HOME_BACKEND, connection: 'c1', issue: '10001' }, seed: { key: '', title: '', card: null } }, board: null });
    setPaneLayoutItemsForTest([{ id: 'ticket-a', paneId: 'ticket-a', kind: 'ticket', widthPx: 700 }]);
    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();
    expect((persistedPaneLayout() as PaneLayoutPersistedSettings).panes).toEqual([
      { paneId: 'ticket-a', kind: 'ticket', ticket: { backend: HOME_BACKEND, connection: 'c1', issue: '10001' }, widthPx: 700 },
    ]);
  });

  it('keeps a ticket pane whose saved ticket does not read back, with no ticket, and saves it so; drops one wearing another id', async () => {
    await installUIStateMock(makeSavedLayout([
      { paneId: 'ticket-a', kind: 'ticket', widthPx: 640, ticket: { backend: HOME_BACKEND, connection: '', issue: '1' } },
      { paneId: 'ticket-b', kind: 'ticket', widthPx: 640 },
      { paneId: 'pane-9', kind: 'ticket', widthPx: 640, ticket: { backend: HOME_BACKEND, connection: 'c1', issue: '1' } },
    ], null));
    await loadPersistedPaneLayout([]);
    expect(getPaneLayoutItems()).toEqual([
      { id: 'ticket-a', paneId: 'ticket-a', kind: 'ticket', widthPx: 640 },
      { id: 'ticket-b', paneId: 'ticket-b', kind: 'ticket', widthPx: 640 },
    ]);
    expect(ticketPaneRecord('ticket-a')).toBeNull();
    expect(ticketPaneRecord('ticket-b')).toBeNull();
    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();
    expect((persistedPaneLayout() as PaneLayoutPersistedSettings).panes).toEqual([
      { paneId: 'ticket-a', kind: 'ticket', widthPx: 640 },
      { paneId: 'ticket-b', kind: 'ticket', widthPx: 640 },
    ]);
  });

  it('restores a layout holding only a tool pane, focused', async () => {
    await installUIStateMock(makeSavedLayout([
      { paneId: 'tool-workflows', kind: 'workflows', widthPx: 700 },
    ], 'tool-workflows'));
    await loadPersistedPaneLayout([]);
    expect(getPaneLayoutItems()).toEqual([
      { id: 'tool-workflows', paneId: 'tool-workflows', kind: 'workflows', widthPx: 700 },
    ]);
    expect(getFocusedPaneId()).toBe('tool-workflows');
  });

  it('drops a tool entry whose id is not its kind\'s one id, and a thread pane wearing a tool id', async () => {
    const thread = makeFixtureThread({ id: 'thread-a' });
    installPaneMocks();
    await installUIStateMock(makeSavedLayout([
      { paneId: 'tool-pulls', kind: 'workflows', widthPx: 700 },
      { paneId: 'pane-9', kind: 'pulls', widthPx: 700 },
      { paneId: 'tool-workflows', threadId: 'thread-a', widthPx: 700 },
      { paneId: 'tool-pulls', kind: 'pulls', widthPx: 640 },
      { paneId: 'tool-pulls', kind: 'pulls', widthPx: 999 },
    ], null));
    await loadPersistedPaneLayout([thread]);
    expect(getPaneLayoutItems()).toEqual([
      { id: 'tool-pulls', paneId: 'tool-pulls', kind: 'pulls', widthPx: 640 },
    ]);
  });

  it('never snapshots ephemeral take-control, browser or side-chat companions', async () => {
    const left = makeFixtureThread({ id: 'left-thread', title: 'Left' });
    installPaneMocks();
    seedPane('left', left);
    // A side chat carries a thread like any thread pane, so the snapshot has
    // to skip it on its KIND, not on the absence of a thread id.
    seedPane('side-chat-left', makeFixtureThread({ id: 'scratch-thread', mode: 'scratch' }));
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
      { id: 'take-control-left', paneId: 'take-control-left', kind: 'take-control', widthPx: 660, sourcePaneId: 'left' },
      { id: 'browser-left', paneId: 'browser-left', kind: 'browser', widthPx: 660, sourcePaneId: 'left' },
      { id: 'side-chat-left', paneId: 'side-chat-left', kind: 'side-chat', widthPx: 660, sourcePaneId: 'left' },
    ]);
    focusPane('browser-left');

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();

    // Live PTY and Chrome surfaces cannot be restored, and a side chat's
    // scratch thread is deleted with its pane, so focus falls back to the
    // source instead of pointing at a pane restore cannot produce.
    expect(persistedPaneLayout()).toEqual(makeSavedLayout([
      { paneId: 'left', threadId: 'left-thread', widthPx: 660 },
    ], 'left'));
  });

  // A saved layout written by an older build, or edited by hand, may name a
  // browser companion. Restore drops it on every client, so a page that
  // cannot host the native view never shows the pane's unavailable state.
  it('restores no browser companion a saved layout names, in a page that is not the host window', async () => {
    const left = makeFixtureThread({ id: 'left-thread' });
    await installUIStateMock({
      version: 3,
      panes: [
        { paneId: 'left', kind: 'thread', threadId: left.id, widthPx: 660 },
        { paneId: 'browser-left', kind: 'browser', sourcePaneId: 'left', widthPx: 660 },
      ],
      focusedPaneId: 'browser-left',
    });
    installPaneMocks();
    setHostWindowFromBootstrap(false);
    try {
      await loadPersistedPaneLayout([left]);
    } finally {
      setHostWindowFromBootstrap(true);
    }

    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left']);
    expect(getCompanionPane('browser-left')).toBeNull();
    expect(getFocusedPaneId()).toBe('left');
  });

  // A THREAD pane whose id would collide with the deterministic companion id
  // minted when a companion later opens for a pane named 'main'.
  it.each([
    ['side chat', 'side-chat-main'],
    ['agent', 'agent-main'],
    ['plan', 'plan-main'],
  ])('rejects a persisted THREAD pane whose id is shaped like a %s companion id', async (_kind, paneId) => {
    const good = makeFixtureThread({ id: 'good-thread' });
    const impostor = makeFixtureThread({ id: 'impostor-thread' });
    await installUIStateMock(makeSavedLayout([
      { paneId: 'main', threadId: good.id, widthPx: 1 },
      { paneId, kind: 'thread', threadId: impostor.id, widthPx: 1 },
    ], paneId));
    installPaneMocks();

    await loadPersistedPaneLayout([good, impostor]);

    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['main']);
    expect(getFocusedPaneId()).toBe('main');
  });

  it('round-trips an agent companion with its scope and seeds the state on restore', async () => {
    const left = makeFixtureThread({ id: 'left-thread', title: 'Left' });
    installPaneMocks();
    seedPane('left', left);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
    ]);
    const scoped = openAgentCompanion('left', 'left-thread', 'launch-1', 'code-review');
    // Descend one level, as a click inside the pane would.
    scoped?.pushScope('launch-2', 'Angle B');

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();

    expect(persistedPaneLayout()).toEqual(makeSavedLayout([
      { paneId: 'left', threadId: 'left-thread', widthPx: 660 },
      {
        paneId: 'agent-left',
        kind: 'agent',
        sourcePaneId: 'left',
        widthPx: 660,
        agentScope: {
          scopeItemId: 'launch-2',
          breadcrumb: [
            { itemId: '', label: 'main' },
            { itemId: 'launch-1', label: 'code-review' },
            { itemId: 'launch-2', label: 'Angle B' },
          ],
        },
      },
    ], 'left'));

    // Boot from that snapshot. Clearing the panes closes their companions,
    // and a close persists, so the boot reads the snapshot saved above.
    const saved = persistedPaneLayout();
    disposeAgentStateForPane('left');
    reloadPanes();
    setPaneLayoutItemsForTest([]);
    await installUIStateMock(saved);

    await loadPersistedPaneLayout([left]);

    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left', 'agent-left']);

    expect(getCompanionPane('agent-left')).toEqual({
      paneId: 'agent-left',
      kind: 'agent',
      sourcePaneId: 'left',
    });
    expect(agentScopeForPane('left', 'left-thread')).toEqual({
      scopeItemId: 'launch-2',
      breadcrumb: [
        { itemId: '', label: 'main' },
        { itemId: 'launch-1', label: 'code-review' },
        { itemId: 'launch-2', label: 'Angle B' },
      ],
    });
  });

  it('saves the layout when the agent scope changes with nothing else moving', async () => {
    const left = makeFixtureThread({ id: 'left-thread' });
    installPaneMocks();
    seedPane('left', left);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
    ]);
    const scoped = openAgentCompanion('left', 'left-thread', 'launch-1', 'code-review');
    await waitForPaneLayoutPersistenceForTest();

    // A breadcrumb descent moves no pane, so nothing else would ask for a
    // save — and the reload would land on the scope the reader left.
    scoped?.pushScope('launch-2', 'Angle B');
    await waitForPaneLayoutPersistenceForTest();

    const saved = persistedPaneLayout() as { panes: Array<Record<string, unknown>> };
    expect(saved.panes.find((pane) => pane.paneId === 'agent-left')?.agentScope).toEqual({
      scopeItemId: 'launch-2',
      breadcrumb: [
        { itemId: '', label: 'main' },
        { itemId: 'launch-1', label: 'code-review' },
        { itemId: 'launch-2', label: 'Angle B' },
      ],
    });
  });

  it('restores an agent pane from the local bucket alone on a same-origin reload', async () => {
    const left = makeFixtureThread({ id: 'left-thread' });
    installPaneMocks();
    seedPane('left', left);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 660 },
    ]);
    openAgentCompanion('left', 'left-thread', 'launch-1', 'code-review');
    await waitForPaneLayoutPersistenceForTest();

    // A reload keeps localStorage and drops every module-level store. The
    // host bucket is never written and must not be read again either: a
    // server copy still holding the pre-pane layout would otherwise win,
    // and the reload would land on the wrong scope (agent-visibility-pane
    // e2e). The closing page stops saving first: clearing its panes closes
    // their companions, and a close persists.
    const read = setBindingMock('GetUIState', async () => ({
      paneLayout: JSON.stringify(makeSavedLayout([{ paneId: 'left', threadId: 'left-thread', widthPx: 660 }], 'left')),
    }));
    setPaneLayoutPersistenceHandlers(null);
    disposeAgentStateForPane('left');
    reloadPanes();
    setPaneLayoutItemsForTest([]);
    reinitAppStorageForTest();

    expect(await hydrateAppStorage()).toBe(true);
    expect(read).not.toHaveBeenCalled();
    await loadPersistedPaneLayout([left]);

    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left', 'agent-left']);
    expect(getCompanionPane('agent-left')).toEqual({
      paneId: 'agent-left',
      kind: 'agent',
      sourcePaneId: 'left',
    });
    expect(agentScopeForPane('left', 'left-thread')).toEqual({
      scopeItemId: 'launch-1',
      breadcrumb: [
        { itemId: '', label: 'main' },
        { itemId: 'launch-1', label: 'code-review' },
      ],
    });
  });

  it('drops a persisted agent pane whose scope is empty, missing, or malformed', async () => {
    const thread = makeFixtureThread({ id: 'chat-thread' });
    await installUIStateMock({
      version: 3,
      focusedPaneId: 'main',
      panes: [
        { paneId: 'main', kind: 'thread', threadId: thread.id, widthPx: 1 },
        // No scope at all.
        { paneId: 'agent-main', kind: 'agent', sourcePaneId: 'main', widthPx: 700 },
      ],
    });
    installPaneMocks();

    await loadPersistedPaneLayout([thread]);

    expect(getCompanionPane('agent-main')).toBeNull();
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['main']);
    expect(agentScopeForPane('main', thread.id)).toBeNull();

    for (const agentScope of [
      { scopeItemId: '', breadcrumb: [{ itemId: '', label: 'main' }] },
      { scopeItemId: 'launch-1', breadcrumb: [] },
      // The trail must END at the scope.
      { scopeItemId: 'launch-1', breadcrumb: [{ itemId: '', label: 'main' }] },
      { scopeItemId: 'launch-1', breadcrumb: [{ itemId: 'launch-1', label: 7 }] },
      { scopeItemId: 'launch-1', breadcrumb: 'nope' },
      { scopeItemId: 7, breadcrumb: [{ itemId: 'launch-1', label: 'x' }] },
    ]) {
      reloadPanes();
      disposeAgentStateForPane('main');
      setPaneLayoutItemsForTest([]);
      await installUIStateMock({
        version: 3,
        focusedPaneId: 'main',
        panes: [
          { paneId: 'main', kind: 'thread', threadId: thread.id, widthPx: 1 },
          { paneId: 'agent-main', kind: 'agent', sourcePaneId: 'main', widthPx: 700, agentScope },
        ],
      });
      installPaneMocks();

      await loadPersistedPaneLayout([thread]);

      expect(getCompanionPane('agent-main')).toBeNull();
      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['main']);
    }
  });

  it('hydrates restored panes through the normal switchThread path', async () => {
    const thread = makeFixtureThread({ id: 'restored-thread' });
    const restoredItem = makeItem({ id: 'restored-item', threadId: thread.id, summary: 'Loaded history' });
    installPaneMocks([restoredItem]);
    await installUIStateMock(makeSavedLayout([
      { paneId: 'main', threadId: thread.id, widthPx: 1 },
    ], 'main'));

    await loadPersistedPaneLayout([thread]);

    expect(getAllPanes().get('main')?.items.map((item) => item.id)).toContain('restored-item');
  });

  // Ratios are multiples of the compact density minimum (560).
  it.each([
    [
      'parses v1 persisted panes as thread panes, migrating ratios to widths',
      makeSavedLayoutV1([{ paneId: 'main', threadId: 'migrated-thread', ratio: 1.5 }], 'main'),
      840,
    ],
    [
      'migrates v2 persisted ratios to widths',
      {
        version: 2,
        focusedPaneId: 'main',
        panes: [{ paneId: 'main', kind: 'thread', threadId: 'migrated-thread', ratio: 2 }],
      },
      1120,
    ],
  ])('%s', async (_name, saved, widthPx) => {
    const thread = makeFixtureThread({ id: 'migrated-thread' });
    await installUIStateMock(saved);
    installPaneMocks();

    await loadPersistedPaneLayout([thread]);

    expect(getPaneLayoutItems()).toEqual([
      { id: 'main', paneId: 'main', kind: 'thread', widthPx },
    ]);
    expect(getAllPanes().get('main')?.threadId).toBe(thread.id);
    expect(getFocusedPaneId()).toBe('main');
  });

  it('falls back to the default width for corrupt v3 widthPx values', async () => {
    const thread = makeFixtureThread({ id: 'corrupt-width-thread' });
    await installUIStateMock({
      version: 3,
      focusedPaneId: 'main',
      panes: [{ paneId: 'main', kind: 'thread', threadId: thread.id, widthPx: 'huge' }],
    });
    installPaneMocks();

    await loadPersistedPaneLayout([thread]);

    expect(getPaneLayoutItems()).toEqual([
      { id: 'main', paneId: 'main', kind: 'thread', widthPx: 560 },
    ]);
  });

  it('clamps oversized legacy ratios and falls back for invalid ones', async () => {
    const big = makeFixtureThread({ id: 'big-ratio-thread' });
    const bad = makeFixtureThread({ id: 'bad-ratio-thread' });
    await installUIStateMock({
      version: 2,
      focusedPaneId: 'big',
      panes: [
        { paneId: 'big', kind: 'thread', threadId: big.id, ratio: 500 },
        { paneId: 'bad', kind: 'thread', threadId: bad.id, ratio: -3 },
      ],
    });
    installPaneMocks();

    await loadPersistedPaneLayout([big, bad]);

    // 500 caps to 100x min (56000), then normalizes down to the pane-width
    // maximum; -3 is not a positive ratio so it degrades to the density min.
    expect(getPaneLayoutItems()).toEqual([
      { id: 'big', paneId: 'big', kind: 'thread', widthPx: 10000 },
      { id: 'bad', paneId: 'bad', kind: 'thread', widthPx: 560 },
    ]);
  });

  it('coalesces multiple resize persistence requests into one trailing write', async () => {
    const left = makeFixtureThread({ id: 'left-thread' });
    const right = makeFixtureThread({ id: 'right-thread' });
    seedPane('left', left);
    seedPane('right', right);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
      { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
    ]);
    // Seeding saves each pane's thread; count only the resize's writes.
    const mocks = await installUIStateMock();
    vi.useFakeTimers();

    const startWidths = new Map([['left', 800], ['right', 800]]);
    applyPaneBoundaryDrag({
      leftPaneId: 'left', rightPaneId: 'right', startWidths,
      deltaPx: 100, minPaneWidth: 560, overflowPx: 0, zeroSum: true,
    });
    applyPaneBoundaryDrag({
      leftPaneId: 'left', rightPaneId: 'right', startWidths,
      deltaPx: -100, minPaneWidth: 560, overflowPx: 0, zeroSum: true,
    });
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(199);
    expect(mocks.writeCount).toBe(0);

    await vi.advanceTimersByTimeAsync(1);
    await waitForPaneLayoutPersistenceForTest();

    expect(mocks.writeCount).toBe(1);
    const layout = persistedPaneLayout() as PaneLayoutPersistedSettings;
    expect(layout.panes.map((pane) => pane.threadId)).toEqual(['left-thread', 'right-thread']);
  });

  it('flushes a pending resize persistence write immediately', async () => {
    const left = makeFixtureThread({ id: 'left-thread' });
    const right = makeFixtureThread({ id: 'right-thread' });
    seedPane('left', left);
    seedPane('right', right);
    setPaneLayoutItemsForTest([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
      { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
    ]);
    // Seeding saves each pane's thread; count only the resize's writes.
    const mocks = await installUIStateMock();
    vi.useFakeTimers();

    applyPaneBoundaryDrag({
      leftPaneId: 'left',
      rightPaneId: 'right',
      startWidths: new Map([['left', 800], ['right', 800]]),
      deltaPx: 120,
      minPaneWidth: 560,
      overflowPx: 0,
      zeroSum: true,
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(mocks.writeCount).toBe(0);

    await flushPaneLayoutPersistence();

    expect(mocks.writeCount).toBe(1);
    await vi.advanceTimersByTimeAsync(400);
    expect(mocks.writeCount).toBe(1);
  });

  it('drops saved panes whose threads are no longer returned by ListThreads', async () => {
    await installUIStateMock(makeSavedLayout([
      { paneId: 'left', threadId: 'kept-thread', widthPx: 1 },
      { paneId: 'right', threadId: 'deleted-thread', widthPx: 1 },
    ], 'right'));

    installPaneMocks();
    await loadPersistedPaneLayout([makeFixtureThread({ id: 'kept-thread' })]);

    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left']);
    expect(getAllPanes().get('left')?.threadId).toBe('kept-thread');
    expect(getFocusedPaneId()).toBe('left');
  });

  it('drops a companion whose source thread pane is missing from the snapshot', async () => {
    const kept = makeFixtureThread({ id: 'kept-thread' });
    await installUIStateMock({
      version: 3,
      focusedPaneId: 'left',
      panes: [
        { paneId: 'left', kind: 'thread', threadId: kept.id, widthPx: 1 },
        { paneId: 'plan-ghost', kind: 'plan', sourcePaneId: 'ghost', widthPx: 1 },
      ],
    });
    installPaneMocks();

    await loadPersistedPaneLayout([kept]);

    expect(getPaneLayoutItems()).toEqual([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
    ]);
    expect(getCompanionPane('plan-ghost')).toBeNull();
  });

  it('adopts a legacy localStorage layout when the bucket is still empty', async () => {
    const left = makeFixtureThread({ id: 'left-thread', title: 'Left' });
    // The suite-wide beforeEach hydrates an empty layout into the
    // bucket; adoption only fires for a key with no bucket value at
    // all, so start this scenario from a truly empty bucket.
    const mocks = await installUIStateMock(null);
    localStorage.setItem(LEGACY_KEY, JSON.stringify(makeSavedLayout([
      { paneId: 'left', threadId: left.id, widthPx: 840 },
    ], 'left')));
    installPaneMocks();

    await loadPersistedPaneLayout([left]);
    await waitForPaneLayoutPersistenceForTest();

    expect(getPaneLayoutItems()).toEqual([
      { id: 'left', paneId: 'left', kind: 'thread', widthPx: 840 },
    ]);
    expect(persistedPaneLayout()).toEqual(makeSavedLayout([
      { paneId: 'left', threadId: left.id, widthPx: 840 },
    ], 'left'));
    expect(mocks.writeCount).toBeGreaterThan(0);
    expect(localStorage.getItem(LEGACY_KEY)).toBeNull();
  });

  it.each(['retarget', 'recreate'])('keeps a pane after %s while its old restore fails', async (action) => {
    const slow = makeFixtureThread({ id: 'loading' });
    const bad = makeThreadThatThrowsDuringSwitch('failed');
    setPaneLayoutItemsForTest([
      { id: 'slow', paneId: 'slow', kind: 'thread', widthPx: 600 },
      { id: 'slot', paneId: 'slot', kind: 'thread', widthPx: 600 },
    ]);
    installPaneMocks();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    let finish!: () => void;
    setBindingMock('SwitchThread', (id: string) => id === slow.id
      ? new Promise<Thread>((resolve) => { finish = () => resolve(slow); })
      : Promise.resolve(makeFixtureThread({ id })));
    const revision = paneLayoutMutationRevision();
    setPaneLayoutPersistenceHandlers(null);
    const restore = hydrateRestoredPaneRegistry([
      { paneId: 'slow', thread: slow }, { paneId: 'slot', thread: bad },
    ], 'slot');
    await vi.waitFor(() => expect(finish).toBeDefined());
    if (action === 'recreate') destroyPane('slot');
    const replacement = createPane('slot');
    await mountThreadInPane(makeFixtureThread({ id: 'new' }), replacement);
    finish();
    await restore;
    expect(getAllPanes().get('slot')).toBe(replacement);
    expect(replacement.threadId).toBe('new');
    expect(getPaneLayoutItems().map(item => item.paneId)).toContain('slot');
    installPaneLayoutPersistence(revision);
    expect(persistedPaneLayout()).toMatchObject({
      panes: expect.arrayContaining([expect.objectContaining({ paneId: 'slot', threadId: 'new' })]),
    });
    expect(getFocusedPaneId()).toBe('slot');
  });

  it('continues restoring other panes when one pane hydration fails', async () => {
    const good = makeFixtureThread({ id: 'good-thread' });
    const badThreadId = 'bad-thread';
    const bad = makeThreadThatThrowsDuringSwitch(badThreadId);
    await installUIStateMock(makeSavedLayout([
      { paneId: 'good', threadId: good.id, widthPx: 1 },
      { paneId: 'bad', threadId: badThreadId, widthPx: 1 },
    ], 'bad'));
    installPaneMocks();
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});

    await expect(loadPersistedPaneLayout([good, bad])).resolves.toBeUndefined();

    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['good']);
    expect(getAllPanes().get('good')?.threadId).toBe(good.id);
    expect(getAllPanes().has('bad')).toBe(false);
    expect(getFocusedPaneId()).toBe('good');
    expect(consoleError).toHaveBeenCalledWith(
      expect.stringContaining('Failed to restore pane "bad"'),
      expect.any(Error),
    );
  });

  it('ignores unsafe persisted pane ids and caps corrupt layouts', async () => {
    const panes = Array.from({ length: 30 }, (_, index) => ({
      paneId: `pane-${index + 1}`,
      threadId: `thread-${index + 1}`,
      widthPx: 1,
    }));
    await installUIStateMock(makeSavedLayout([
      { paneId: 'bad"] [data-pane-id="x', threadId: 'bad-thread', widthPx: 1 },
      ...panes,
    ], 'bad"] [data-pane-id="x'));
    installPaneMocks();

    await loadPersistedPaneLayout(
      panes.map((pane) => makeFixtureThread({ id: pane.threadId })),
    );

    expect(getPaneLayoutItems()).toHaveLength(24);
    expect(getPaneLayoutItems().map((item) => item.paneId)).not.toContain('bad"] [data-pane-id="x');
    expect(getFocusedPaneId()).toBe('pane-1');
  });

  it('falls back to an empty layout for missing, malformed, and mismatched persisted values', async () => {
    const cases: unknown[] = [
      null,
      { version: 3, panes: [], focusedPaneId: null },
      { version: 1, panes: 'bad', focusedPaneId: null },
      // Unknown/newer schema version: reject rather than misread.
      { version: 4, panes: [{ paneId: 'main', kind: 'thread', threadId: 'left-thread', widthPx: 900 }], focusedPaneId: 'main' },
    ];
    for (const paneLayout of cases) {
      reloadPanes();
      setMainPaneLayoutForTest();
      seedPane('left', makeFixtureThread({ id: 'left-thread' }));
      setPaneLayoutItemsForTest([{ id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 }]);
      await installUIStateMock(paneLayout);
      installPaneMocks();

      await loadPersistedPaneLayout([makeFixtureThread({ id: 'left-thread' })]);

      expect(getPaneLayoutItems()).toEqual([]);
      expect(getAllPanes().size).toBe(0);
      expect(getFocusedPaneId()).toBeNull();
    }
  });

  it('persists an explicit empty pane layout when saving an empty layout', async () => {
    await installUIStateMock(makeSavedLayout([
      { paneId: 'left', threadId: 'thread-1', widthPx: 1 },
    ], 'left'));
    setPaneLayoutItemsForTest([]);

    persistPaneLayout();
    await waitForPaneLayoutPersistenceForTest();

    expect(persistedPaneLayout()).toEqual(makeSavedLayout([], null));
  });

  it('saves a thread switch before the switched thread finishes loading', async () => {
    // A reload can land while the incoming thread's loads are still in
    // flight. The pane already shows the new thread, so the saved layout
    // must name it, or the reload reopens the thread the user left.
    installPaneMocks();
    await mountThreadInPane(makeFixtureThread({ id: 'left-thread' }), createPane('main'));
    expect(persistedPaneLayout()).toMatchObject({ panes: [{ paneId: 'main', threadId: 'left-thread' }] });

    let releaseTurns!: () => void;
    setBindingMock('ListRecentTurns', () => new Promise((resolve) => { releaseTurns = () => resolve([]); }));
    const mounting = mountThreadInPane(makeFixtureThread({ id: 'right-thread' }), 'main');
    try {
      expect(getAllPanes().get('main')?.threadId).toBe('right-thread');
      expect(persistedPaneLayout()).toMatchObject({
        panes: [{ paneId: 'main', threadId: 'right-thread' }],
        focusedPaneId: 'main',
      });
    } finally {
      releaseTurns();
      await mounting;
    }
  });

  it('saves the thread a draft pane materializes into', async () => {
    installPaneMocks();
    const project: Project = { id: 'project-1', path: '/repo', name: 'Repo', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project, 'chat');
    setBindingMock('CreateThread', async () => makeFixtureThread({
      id: 'created-thread', projectId: project.id, projectPath: project.path, workspacePath: project.path, isDraft: true,
    }));

    expect(await pane.ensureMaterializedThread()).toBe('created-thread');

    expect(persistedPaneLayout()).toMatchObject({
      panes: [{ paneId: pane.paneId, threadId: 'created-thread' }],
      focusedPaneId: pane.paneId,
    });
  });

  it('treats write failures as best-effort', async () => {
    seedPane('left', makeFixtureThread({ id: 'left-thread' }));
    setPaneLayoutItemsForTest([{ id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 }]);
    const write = vi.spyOn(localStorage, 'setItem').mockImplementation(() => { throw new Error('Storage full'); });
    expect(() => persistPaneLayout()).not.toThrow();
    await waitForPaneLayoutPersistenceForTest();
    expect(write).toHaveBeenCalledWith('agent-overflow:uistate:bucket', expect.stringContaining('left-thread'));
  });
});
