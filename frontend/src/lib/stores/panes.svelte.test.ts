import { installPaneMocks, makeThread as makeBaseThread } from '../../test/helpers/chat';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createPane,
  addPaneThreadMountedObserver,
  closePanesShowingThread,
  closePanesShowingThreads,
  destroyPane,
  ensureMainPane,
  focusAdjacentPane,
  focusPane,
  getAllPanes,
  getFocusedPane,
  getFocusedPaneId,
  getFocusedThreadPaneId,
  getMainPane,
  getPaneActivation,
  hydrateRestoredPaneRegistry,
  isThreadVisible,
  listPanes,
  mountThreadInPane,
  moveFocusedPane,
  openEmptyPane,
  openThreadInNewPane,
  openThreadFromNavigation,
  openThreadInPane,
  panesShowingThread,
  registerPaneForTest,
  revealPane,
  syncThread,
} from './panes.svelte';
import { wsClient } from '../transport/wsClient';
import { onPaneReveal } from './uiChannels';
import { createThreadPane } from './thread.svelte';
import {
  getThreads,
  prependThread,
} from './threads.svelte';
import {
  addPaneLayoutItem,
  getPaneLayoutItems,
  setMainPaneLayoutForTest,
  setPaneLayoutItemsForTest,
  setPaneLayoutPersistenceHandlers,
} from './paneLayout.svelte';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { resetRegistry } from '../../test/resetRegistry';
import type { Thread } from '../types/models';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    title: 'Test',
    workspacePath: '/tmp',
    projectPath: '/tmp',
    ...overrides,
  });
}

function mockThreadSwitch(thread: Thread): void {
  setBindingMock('SwitchThread', async () => thread);
  setBindingMock('ListThreadSliceAround', async () => ({
    items: [], oldestTurnIndex: -1, hasMore: false,
  }));
  setBindingMock('ListRecentTurns', async () => []);
  setBindingMock('GetThreadLiveState', async () => null);
  setBindingMock('ListPendingInteractiveRequests', async () => null);
}

describe('panes store', () => {
  function setUp(): void {
    setMainPaneLayoutForTest();
    setBindingMock('AutoResumeThread', async () => {});
  }
  beforeEach(setUp);

  describe('getMainPane()', () => {
    it('fails visibly when the main pane is missing', () => {
      expect(getAllPanes().size).toBe(0);
      expect(() => getMainPane()).toThrow(/missing the main pane/i);
    });

    it('ensureMainPane creates the main pane explicitly', () => {
      expect(getAllPanes().size).toBe(0);
      const pane = ensureMainPane();
      expect(pane).toBeDefined();
      expect(getAllPanes().size).toBe(1);
      expect(getAllPanes().get('main')).toBe(pane);
    });

    it('returns the same instance on subsequent calls', () => {
      const a = ensureMainPane();
      const b = getMainPane();
      expect(a).toBe(b);
    });

    it('exposes a usable pane contract', () => {
      const pane = ensureMainPane();
      expect(pane.thread).toBeNull();
      expect(pane.items).toEqual([]);
      expect(pane.pendingApprovals).toEqual([]);
      expect(typeof pane.upsertItem).toBe('function');
    });
  });

  describe('pane routing', () => {
    it('tracks focused pane separately from the main pane singleton', () => {
      const main = ensureMainPane();
      const secondary = createPane('secondary');

      expect(getFocusedPane()).toBe(main);
      focusPane('secondary');

      expect(getFocusedPane()).toBe(secondary);
      expect(getFocusedPaneId()).toBe('secondary');
    });

    it('lists panes without exposing the registry as the production iteration contract', () => {
      const main = ensureMainPane();
      const secondary = createPane('secondary');

      expect(listPanes()).toEqual([main, secondary]);
    });

    it('destroys a pane and moves focus to a remaining pane', () => {
      const main = ensureMainPane();
      createPane('secondary');
      focusPane('secondary');

      destroyPane('secondary');

      expect(listPanes()).toEqual([main]);
      expect(getFocusedPane()).toBe(main);
      expect(getPaneActivation('secondary')).toBe('committed');
    });

    it.each([
      ['destroying a focused pane moves focus to the adjacent left neighbor', ['left', 'middle', 'right'], 'right', 'middle'],
      ['destroying the leftmost focused pane moves focus to the new leftmost pane', ['left', 'right'], 'left', 'right'],
    ])('%s', (_name, ids, destroyed, successor) => {
      const panes = ids.map((id) => createPane(id));
      setPaneLayoutItemsForTest(ids.map((id) => ({ id, paneId: id, kind: 'thread' as const, widthPx: 1 })));
      focusPane(destroyed);

      destroyPane(destroyed);

      expect(getFocusedPane()).toBe(panes[ids.indexOf(successor)]);
      expect(listPanes()).toEqual(panes.filter((pane) => pane.paneId !== destroyed));
    });

    it('destroying the last focused pane leaves no focused pane and no layout items', () => {
      const main = ensureMainPane();
      focusPane('main');

      destroyPane(main.paneId);

      expect(getFocusedPaneId()).toBeNull();
      expect(getAllPanes().size).toBe(0);
      expect(getPaneLayoutItems()).toEqual([]);
    });

    it('opens a thread in the requested pane when it is not already visible', async () => {
      const thread = makeFixtureThread({ id: 'target' });
      const pane = createThreadPane({ paneId: 'external' });
      mockThreadSwitch(thread);

      await openThreadInPane(thread, pane);

      expect(pane.threadId).toBe('target');
      expect(getFocusedPaneId()).toBe('external');
    });

    it('throws when replacing a thread into a missing string-target pane', async () => {
      const thread = makeFixtureThread({ id: 'target' });

      await expect(openThreadInPane(thread, 'missing-pane')).rejects.toThrow(/missing-pane/);
      expect(getAllPanes().size).toBe(0);
    });

    it('promotes an existing preview pane when opened through the committed path', async () => {
      const thread = makeFixtureThread({ id: 'previewed' });
      mockThreadSwitch(thread);
      const left = createPane('left');
      const right = createPane('right');

      const preview = await openThreadFromNavigation(thread, left);
      expect(preview).toBe(left);
      expect(getPaneActivation('left')).toBe('preview');

      const committed = await openThreadInPane(thread, right);
      expect(committed).toBe(left);
      expect(right.threadId).toBeNull();
      expect(getPaneActivation('left')).toBe('committed');
    });

    it('opens a thread in a new pane with layout when it is not already visible', async () => {
      const thread = makeFixtureThread({ id: 'new-pane-thread' });
      mockThreadSwitch(thread);

      const pane = await openThreadInNewPane(thread);

      expect(pane.threadId).toBe(thread.id);
      expect(getFocusedPaneId()).toBe(pane.paneId);
      expect(getPaneLayoutItems().some((item) => item.paneId === pane.paneId)).toBe(true);
    });

    it('opens a new thread pane immediately to the right of the focused pane', async () => {
      const thread = makeFixtureThread({ id: 'right-of-focused' });
      mockThreadSwitch(thread);
      createPane('left');
      createPane('middle');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'middle', paneId: 'middle', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('middle');

      const pane = await openThreadInNewPane(thread);

      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual([
        'left',
        'middle',
        pane.paneId,
        'right',
      ]);
      expect(getFocusedPaneId()).toBe(pane.paneId);
    });

    it('appends a new thread pane when the focused pane is already rightmost', async () => {
      const thread = makeFixtureThread({ id: 'right-edge-new-pane' });
      mockThreadSwitch(thread);
      createPane('left');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('right');

      const pane = await openThreadInNewPane(thread);

      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left', 'right', pane.paneId]);
    });

    it('appends a new thread pane when there is no valid focused layout pane', async () => {
      const thread = makeFixtureThread({ id: 'missing-focus-new-pane' });
      mockThreadSwitch(thread);
      createPane('left');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);

      const pane = await openThreadInNewPane(thread);

      expect(getFocusedPaneId()).toBe(pane.paneId);
      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left', 'right', pane.paneId]);
    });

    it('uses an explicit new-pane insertion index instead of focused-pane placement', async () => {
      const thread = makeFixtureThread({ id: 'explicit-index-new-pane' });
      mockThreadSwitch(thread);
      createPane('left');
      createPane('middle');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'middle', paneId: 'middle', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('middle');

      const pane = await openThreadInNewPane(thread, 0);

      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual([
        pane.paneId,
        'left',
        'middle',
        'right',
      ]);
    });

    it('opens an empty pane immediately to the right of the focused pane', () => {
      createPane('left');
      createPane('middle');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'middle', paneId: 'middle', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('middle');

      const pane = openEmptyPane();

      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual([
        'left',
        'middle',
        pane.paneId,
        'right',
      ]);
      expect(getFocusedPaneId()).toBe(pane.paneId);
    });

    it('new-pane routing focuses the existing pane instead of duplicating a visible thread', async () => {
      const thread = makeFixtureThread({ id: 'visible-new-pane' });
      mockThreadSwitch(thread);
      const left = createPane('left');
      await left.switchThread(thread);
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
      ]);

      const focused = await openThreadInNewPane(thread);

      expect(focused).toBe(left);
      expect(listPanes()).toEqual([left]);
      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left']);
      expect(getFocusedPaneId()).toBe('left');
    });

    it('mountThreadInPane reveals the pane already showing the thread instead of mounting a second copy', async () => {
      // The one-thread-one-pane invariant, at the chokepoint every open path
      // goes through: `mountThreadInPane` is the only door into the registry,
      // so a duplicate cannot be produced by picking the wrong helper.
      const thread = makeFixtureThread({ id: 'already-open' });
      mockThreadSwitch(thread);
      const left = createPane('left');
      const right = createPane('right');
      await mountThreadInPane(thread, left);
      focusPane('right');

      const reveals: string[] = [];
      const onReveal = (paneId: string) => {
        reveals.push(paneId);
      };
      const offReveal = onPaneReveal(onReveal);
      try {
        const mounted = await mountThreadInPane(thread, right);
        expect(mounted).toBe(left);
      } finally {
        offReveal();
      }

      expect(panesShowingThread('already-open')).toEqual([left]);
      expect(isThreadVisible('already-open')).toBe(true);
      expect(right.threadId).toBeNull();
      expect(getFocusedPaneId()).toBe('left');
      expect(reveals).toEqual(['left']);
    });

    it('mountThreadInPane promotes the existing pane only when the mount is committed', async () => {
      const thread = makeFixtureThread({ id: 'previewed-mount' });
      mockThreadSwitch(thread);
      const left = createPane('left');
      const right = createPane('right');

      await mountThreadInPane(thread, left, 'preview');
      expect(getPaneActivation('left')).toBe('preview');

      // A second preview-intent mount reveals without committing…
      expect(await mountThreadInPane(thread, right, 'preview')).toBe(left);
      expect(getPaneActivation('left')).toBe('preview');

      // …a committed one promotes it, still without a second mount.
      expect(await mountThreadInPane(thread, right, 'committed')).toBe(left);
      expect(getPaneActivation('left')).toBe('committed');
      expect(panesShowingThread('previewed-mount')).toEqual([left]);
    });

    it('mountThreadInPane falls back to the focused pane when no target is given', async () => {
      const thread = makeFixtureThread({ id: 'no-target' });
      mockThreadSwitch(thread);
      createPane('left');
      const right = createPane('right');
      focusPane('right');

      const mounted = await mountThreadInPane(thread);

      expect(mounted).toBe(right);
      expect(right.threadId).toBe('no-target');
    });

    it('notifies thread-owned companion state after a mount commits', async () => {
      const thread = makeFixtureThread({ id: 'browser-return' });
      mockThreadSwitch(thread);
      const pane = createPane('main');
      const mounted: Array<[string, string]> = [];
      const off = addPaneThreadMountedObserver((paneId, threadId) => {
        mounted.push([paneId, threadId]);
      });
      try {
        await mountThreadInPane(thread, pane);
      } finally {
        off();
      }
      expect(mounted).toEqual([['main', 'browser-return']]);
    });

    it('reopens companions when ownership changes during the same mount', async () => {
      installPaneMocks();
      const thread = makeFixtureThread({ id: 'transfer' });
      const pane = createPane('main');
      const mounted = vi.fn();
      const off = addPaneThreadMountedObserver(mounted);
      let finish!: () => void;
      setBindingMock('SwitchThread', () => new Promise<Thread>((resolve) => { finish = () => resolve(thread); }));
      setBindingMock('GetThread', async () => thread);
      const opening = mountThreadInPane(thread, pane);
      await vi.waitFor(() => expect(finish).toBeDefined());
      const transfer = pane.refreshOwnership();
      finish();
      await Promise.all([opening, transfer]);
      expect(mounted.mock.calls).toEqual([['main', thread.id]]);
      off();
    });

    it('withdraws the speculative watch when a switch fails before publishing', async () => {
      const pane = createPane('main');
      const watched = vi.spyOn(wsClient, 'setWatchedThreads').mockImplementation(() => {});
      try {
        vi.spyOn(pane, 'switchThread').mockRejectedValueOnce(new Error('switch failed'));
        await expect(mountThreadInPane(makeFixtureThread({ id: 'failed' }), pane)).rejects.toThrow('switch failed');
        expect(watched.mock.calls.some(([ids]) => ids.includes('failed'))).toBe(true);
        expect(watched.mock.calls.at(-1)?.[0]).not.toContain('failed');
      } finally {
        watched.mockRestore();
      }
    });

    it.each(['switch', 'return', 'recreate'])('reports only the current mount after a %s', async (action) => {
      installPaneMocks();
      const a = makeFixtureThread({ id: 'first' });
      const b = makeFixtureThread({ id: 'second' });
      const pane = createPane('main');
      const mounted = vi.fn();
      const off = addPaneThreadMountedObserver(mounted);
      let finish!: () => void;
      setBindingMock('SwitchThread', () => new Promise<Thread>((resolve) => { finish = () => resolve(a); }));
      const first = mountThreadInPane(a, pane);
      await vi.waitFor(() => expect(finish).toBeDefined());
      if (action === 'recreate') destroyPane('main');
      const target = createPane('main');
      installPaneMocks();
      if (action !== 'recreate') await mountThreadInPane(b, target);
      if (action !== 'switch') await mountThreadInPane(a, target);
      expect(mounted).toHaveBeenLastCalledWith('main', target.threadId);
      mounted.mockClear();
      finish();
      await first;
      expect(mounted).not.toHaveBeenCalled();
      off();
    });

    it('focusPane sets logical focus without dispatching a reveal', () => {
      createPane('left');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      const onReveal = vi.fn();
      const offReveal = onPaneReveal(onReveal);
      try {
        focusPane('right');
        expect(getFocusedPaneId()).toBe('right');
        expect(onReveal).not.toHaveBeenCalled();

        revealPane('right');
        expect(onReveal).toHaveBeenCalledTimes(1);
      } finally {
        offReveal();
      }
    });

    it('a focused companion resolves to its source for thread-scoped consumers', () => {
      const source = createPane('source');
      setPaneLayoutItemsForTest([
        { id: 'source', paneId: 'source', kind: 'thread', widthPx: 1 },
        { id: 'review-source', paneId: 'review-source', kind: 'review', widthPx: 1, sourcePaneId: 'source' },
      ]);

      focusPane('review-source');

      expect(getFocusedPaneId()).toBe('review-source');
      expect(getFocusedThreadPaneId()).toBe('source');
      expect(getFocusedPane()).toBe(source);
    });

    it('focusPane rejects ids that are neither registered panes nor layout items', () => {
      createPane('only');
      setPaneLayoutItemsForTest([
        { id: 'only', paneId: 'only', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('only');

      focusPane('ghost');

      expect(getFocusedPaneId()).toBe('only');
    });

    it('focusAdjacentPane stops on companion panes in layout order', () => {
      createPane('left');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'review-left', paneId: 'review-left', kind: 'review', widthPx: 1, sourcePaneId: 'left' },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('left');

      const first = focusAdjacentPane(1);
      expect(first?.paneId).toBe('review-left');
      expect(first?.kind).toBe('review');
      expect(getFocusedPaneId()).toBe('review-left');

      const second = focusAdjacentPane(1);
      expect(second?.paneId).toBe('right');
      expect(focusAdjacentPane(1)).toBeNull();
      expect(getFocusedPaneId()).toBe('right');
    });

    it('moves the focused pane through the layout order and clamps at edges', () => {
      createPane('left');
      createPane('middle');
      createPane('right');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'middle', paneId: 'middle', kind: 'thread', widthPx: 1 },
        { id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 },
      ]);
      focusPane('middle');

      moveFocusedPane(-1);
      moveFocusedPane(-1);
      moveFocusedPane(1);

      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['left', 'middle', 'right']);
    });

    it('moveFocusedPane with a focused companion moves the whole source block', () => {
      createPane('left');
      createPane('source');
      setPaneLayoutItemsForTest([
        { id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 },
        { id: 'source', paneId: 'source', kind: 'thread', widthPx: 1 },
        { id: 'review-source', paneId: 'review-source', kind: 'review', widthPx: 1, sourcePaneId: 'source' },
      ]);
      focusPane('review-source');

      moveFocusedPane(-1);

      // The [source + companion] block steps past 'left' as one unit —
      // a companion can never be separated from its source.
      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual([
        'source',
        'review-source',
        'left',
      ]);
      expect(getFocusedPaneId()).toBe('review-source');
    });

    it('destroys every pane showing a removed thread', async () => {
      const thread = makeFixtureThread({ id: 'removed-thread' });
      const other = makeFixtureThread({ id: 'other-thread' });
      const left = createPane('left');
      const right = createPane('right');
      const untouched = createPane('untouched');
      addPaneLayoutItem({ id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 });
      addPaneLayoutItem({ id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 });
      addPaneLayoutItem({ id: 'untouched', paneId: 'untouched', kind: 'thread', widthPx: 1 });

      await left.replaceThread(thread);
      await right.replaceThread(thread);
      await untouched.replaceThread(other);

      closePanesShowingThread(thread.id);

      expect(getAllPanes().has('left')).toBe(false);
      expect(getAllPanes().has('right')).toBe(false);
      expect(getAllPanes().has('untouched')).toBe(true);
      expect(getPaneLayoutItems().find((i) => i.paneId === 'left')).toBeUndefined();
      expect(getPaneLayoutItems().find((i) => i.paneId === 'right')).toBeUndefined();
      expect(untouched.threadId).toBe(other.id);
    });

    it('transfers focus to adjacent pane when focused pane is destroyed', async () => {
      const thread = makeFixtureThread({ id: 'doomed-thread' });
      const other = makeFixtureThread({ id: 'survivor-thread' });
      const left = createPane('left');
      const right = createPane('right');
      addPaneLayoutItem({ id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 });
      addPaneLayoutItem({ id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 });

      await left.replaceThread(other);
      await right.replaceThread(thread);
      focusPane('right');

      closePanesShowingThread(thread.id);

      expect(getFocusedPaneId()).toBe('left');
    });

    it('destroys every pane showing one of a removed project thread set', async () => {
      const first = makeFixtureThread({ id: 'first-deleted' });
      const second = makeFixtureThread({ id: 'second-deleted' });
      const other = makeFixtureThread({ id: 'other-thread' });
      const left = createPane('left');
      const right = createPane('right');
      const untouched = createPane('untouched');
      addPaneLayoutItem({ id: 'left', paneId: 'left', kind: 'thread', widthPx: 1 });
      addPaneLayoutItem({ id: 'right', paneId: 'right', kind: 'thread', widthPx: 1 });
      addPaneLayoutItem({ id: 'untouched', paneId: 'untouched', kind: 'thread', widthPx: 1 });

      await left.replaceThread(first);
      await right.replaceThread(second);
      await untouched.replaceThread(other);

      closePanesShowingThreads([first.id, second.id]);

      expect(getAllPanes().has('left')).toBe(false);
      expect(getAllPanes().has('right')).toBe(false);
      expect(getAllPanes().has('untouched')).toBe(true);
      expect(getPaneLayoutItems().find((i) => i.paneId === 'left')).toBeUndefined();
      expect(getPaneLayoutItems().find((i) => i.paneId === 'right')).toBeUndefined();
      expect(untouched.threadId).toBe(other.id);
    });
  });

  describe('hydrateRestoredPaneRegistry()', () => {
    // Restore is the other door into the registry: it builds panes from a
    // persisted snapshot rather than from a mount. `paneLayoutPersistence`
    // drops repeated thread ids while parsing, so a duplicate arriving here
    // means that filter regressed — the restore must refuse it rather than
    // rebuild two panes on one thread.
    it('drops a restore entry that would mount one thread in two panes', async () => {
      const thread = makeFixtureThread({ id: 'restored-dup' });
      mockThreadSwitch(thread);
      setPaneLayoutItemsForTest([
        { id: 'a', paneId: 'a', kind: 'thread', widthPx: 1 },
        { id: 'b', paneId: 'b', kind: 'thread', widthPx: 1 },
      ]);
      const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      let reported: unknown[][];
      try {
        await hydrateRestoredPaneRegistry(
          [{ paneId: 'a', thread }, { paneId: 'b', thread }],
          'a',
        );
        // Snapshot before mockRestore, which also clears the recorded calls.
        reported = errorSpy.mock.calls.map((call) => [...call]);
      } finally {
        errorSpy.mockRestore();
      }

      expect(listPanes().map((pane) => pane.paneId)).toEqual(['a']);
      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['a']);
      expect(getFocusedPaneId()).toBe('a');
      expect(panesShowingThread('restored-dup').map((pane) => pane.paneId)).toEqual(['a']);
      expect(reported).toHaveLength(1);
      expect(String(reported[0]?.[0])).toContain('restored-dup');
    });

    it('falls back to a surviving pane when the focused one was deduplicated away', async () => {
      const thread = makeFixtureThread({ id: 'restored-dup' });
      mockThreadSwitch(thread);
      setPaneLayoutItemsForTest([
        { id: 'a', paneId: 'a', kind: 'thread', widthPx: 1 },
        { id: 'b', paneId: 'b', kind: 'thread', widthPx: 1 },
      ]);
      const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      try {
        await hydrateRestoredPaneRegistry(
          [{ paneId: 'a', thread }, { paneId: 'b', thread }],
          'b',
        );
      } finally {
        errorSpy.mockRestore();
      }

      expect(listPanes().map((pane) => pane.paneId)).toEqual(['a']);
      expect(getFocusedPaneId()).toBe('a');
    });

    it('saves a thread change once a restore begun before the reset finishes', async () => {
      const held = makeFixtureThread({ id: 'restore-held' });
      mockThreadSwitch(held);
      let finishRestore: (() => void) | undefined;
      setBindingMock('SwitchThread', () => new Promise<Thread>((resolve) => { finishRestore = () => resolve(held); }));
      void hydrateRestoredPaneRegistry([{ paneId: 'a', thread: held }], 'a');
      await vi.waitFor(() => expect(finishRestore).toBeDefined());

      expect(await resetRegistry.reset()).toEqual([]); // as between two tests
      setUp();
      const thread = makeFixtureThread({ id: 'after-reset' });
      mockThreadSwitch(thread);
      const persisted = vi.fn();
      setPaneLayoutPersistenceHandlers({ immediate: persisted, debounced: vi.fn(), flush: async () => {} });
      finishRestore?.();
      for (let i = 0; i < 10; i += 1) await Promise.resolve();
      persisted.mockClear();

      createPane('b').replaceThread(thread);
      expect(persisted).toHaveBeenCalled();
    });

    it('restores distinct threads into their own panes', async () => {
      const first = makeFixtureThread({ id: 'restored-1' });
      const second = makeFixtureThread({ id: 'restored-2' });
      mockThreadSwitch(first);
      // mockThreadSwitch pins one thread; this restore drives two.
      setBindingMock('SwitchThread', async (threadId: unknown) => (
        threadId === 'restored-1' ? first : second
      ));
      setPaneLayoutItemsForTest([
        { id: 'a', paneId: 'a', kind: 'thread', widthPx: 1 },
        { id: 'b', paneId: 'b', kind: 'thread', widthPx: 1 },
      ]);

      await hydrateRestoredPaneRegistry(
        [{ paneId: 'a', thread: first }, { paneId: 'b', thread: second }],
        'b',
      );

      expect(listPanes().map((pane) => pane.paneId)).toEqual(['a', 'b']);
      expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['a', 'b']);
      expect(getFocusedPaneId()).toBe('b');
    });
  });

  describe('syncThread()', () => {
    async function buildPaneWithThread(thread: Thread) {
      setBindingMock('SwitchThread', async () => thread);
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [], oldestTurnIndex: -1, hasMore: false,
      }));
      setBindingMock('ListRecentTurns', async () => []);
      setBindingMock('MarkThreadRead', async () => {});
      setBindingMock('MarkThreadUnread', async () => {});
      const pane = createThreadPane();
      await pane.switchThread(thread);
      registerPaneForTest('main', pane);
      return pane;
    }

    it('updates a pane currently displaying the thread', async () => {
      const original = makeFixtureThread({ id: 't', title: 'Old' });
      const pane = await buildPaneWithThread(original);

      syncThread({ ...original, title: 'New' });

      expect(pane.thread?.title).toBe('New');
    });

    it('does not update a pane displaying a different thread', async () => {
      const other = makeFixtureThread({ id: 'other', title: 'Other' });
      const pane = await buildPaneWithThread(other);

      syncThread(makeFixtureThread({ id: 't', title: 'Unrelated' }));

      expect(pane.thread?.title).toBe('Other');
    });

    it('is a no-op for unknown thread ids in the registry (registry only replaces existing)', () => {
      // No pane registered, no entry in registry. syncThread should not throw.
      expect(() => syncThread(makeFixtureThread({ id: 'ghost' }))).not.toThrow();
      expect(getThreads().find((t) => t.id === 'ghost')).toBeUndefined();
    });

    it('replaces existing registry entry without touching siblings', async () => {
      prependThread(makeFixtureThread({ id: 'a', title: 'A' }));
      prependThread(makeFixtureThread({ id: 'b', title: 'B' }));

      syncThread(makeFixtureThread({ id: 'a', title: 'A renamed' }));

      const list = getThreads();
      expect(list.find((t) => t.id === 'a')?.title).toBe('A renamed');
      expect(list.find((t) => t.id === 'b')?.title).toBe('B');
    });
  });
});
