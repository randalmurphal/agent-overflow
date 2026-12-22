// stores/threadTimelineWindow.svelte.test.ts
//
// threadTimelineWindow.svelte.ts through the pane: the bounded live window
// — its floor and ceiling, loadOlder/loadNewer/loadUntilItem paging and
// their generation guards, subagent-child hydration, and the authoritative
// refresh that must fold in the rows SQLite structurally cannot hold.

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { flushSync, tick } from 'svelte';
import { createThreadPane, type ThreadPane } from './thread.svelte';
import { getToasts } from './toast.svelte';
import { type Item } from '../types/models';
import type { PagedItems } from '../../../bindings/agent-overflow/internal/store/models';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { makeItem, makeThread, makeTimelinePage, stubScrollController } from '../../test/helpers/chat';
import { flushMicrotasks, installThreadPaneTestEnv } from '../../test/helpers/threadPane';
import { createAutoLoadGate } from '../components/chat/timelineScroll';
import {
  ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS,
  ACTIVE_TIMELINE_WINDOW_MAX_ITEMS,
  ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS,
  SLICE_AROUND_ITEM_BUDGET,
} from './threadPaneShared';

describe('threadTimelineWindow', () => {
  beforeEach(installThreadPaneTestEnv);

  describe('upserted page boundaries', () => {
    async function pagedPane() {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'floor', turnIndex: 2, itemIndex: 2 }),
          makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 4 }),
        ],
        oldestTurnIndex: 2, newestTurnIndex: 2,
        hasMoreOlder: true, hasMoreNewer: true,
      }));
      await pane.switchThread(makeThread());
      return pane;
    }

    it.each([false, true])('follows shifted cursor anchors with appended rows=%s', async (append) => {
      const pane = await pagedPane();
      pane.applyProviderItemUpserts([
        makeItem({ id: 'floor', turnIndex: 2, itemIndex: 4 }),
        makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 6 }),
        ...(append ? [makeItem({ id: 'added', turnIndex: 2, itemIndex: 4 })] : []),
      ]);
      expect(pane.oldestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 4, itemId: 'floor' });
      expect(pane.newestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 6, itemId: 'ceiling' });
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.hasMoreNewer).toBe(true);
      // Subsequent admission uses the new coordinates, without admitting
      // rows from the still-unloaded history on either side.
      pane.applyProviderItemUpserts([
        makeItem({ id: 'older-gap', turnIndex: 2, itemIndex: 2 }),
        makeItem({ id: 'inside', turnIndex: 2, itemIndex: 5 }),
        makeItem({ id: 'newer-gap', turnIndex: 2, itemIndex: 7 }),
      ]);
      expect(pane.getItemById('inside')).toBeDefined();
      expect(pane.getItemById('older-gap')).toBeUndefined();
      expect(pane.getItemById('newer-gap')).toBeUndefined();
      const older = setBindingMock('ListItemsBeforeCursor', async () => ({ items: [], hasMoreOlder: true }));
      const newer = setBindingMock('ListItemsAfterCursor', async () => ({ items: [], hasMoreNewer: true }));
      await pane.loadOlder();
      await pane.loadNewer();
      expect(older.mock.calls[0]?.[1]).toEqual({ turnIndex: 2, itemIndex: 4, itemId: 'floor' });
      expect(newer.mock.calls[0]?.[1]).toEqual({ turnIndex: 2, itemIndex: 6, itemId: 'ceiling' });
    });

    it.each([false, true])('admits an insertion inside a shifted same-batch ceiling, insertion first=%s', async (first) => {
      const pane = await pagedPane();
      const shifted = makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 6 });
      const inserted = makeItem({ id: 'inserted', turnIndex: 2, itemIndex: 5 });
      pane.applyProviderItemUpserts(first ? [inserted, shifted] : [shifted, inserted]);
      expect(pane.items.map((item) => item.id)).toEqual(['floor', 'inserted', 'ceiling']);
      expect(pane.oldestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 2, itemId: 'floor' });
      expect(pane.newestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 6, itemId: 'ceiling' });
    });

    it('admits a row in a translated page even when a live plan notification stayed behind', async () => {
      const pane = await pagedPane();
      pane.applyProviderItemUpserts([
        makeItem({ id: 'plan', turnIndex: 2, itemIndex: 3, kind: 'notification', toolName: 'plan_update' }),
      ]);
      pane.applyProviderItemUpserts([
        makeItem({ id: 'floor', turnIndex: 2, itemIndex: 6 }),
        makeItem({ id: 'inserted', turnIndex: 2, itemIndex: 7 }),
        makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 8 }),
      ]);
      expect(pane.oldestLoadedCursor?.itemIndex).toBe(6);
      expect(pane.newestLoadedCursor?.itemIndex).toBe(8);
      expect(pane.getItemById('inserted')).toBeDefined();
    });

    it.each([false, true])('a plan update accounts for its own slot when the ceiling moves, gap=%s', async (gap) => {
      const pane = await pagedPane();
      pane.applyProviderItemUpserts([
        makeItem({ id: 'middle', turnIndex: 2, itemIndex: 3 }),
        makeItem({ id: 'plan', turnIndex: 2, itemIndex: 5, kind: 'notification', toolName: 'plan_update' }),
        makeItem({ id: 'inserted', turnIndex: 2, itemIndex: 6 }),
        makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: gap ? 8 : 7 }),
      ]);
      const cursor = gap
        ? { turnIndex: 2, itemIndex: 4, itemId: '' }
        : { turnIndex: 2, itemIndex: 7, itemId: 'ceiling' };
      expect(pane.getItemById('middle')).toBeDefined();
      expect(pane.getItemById('inserted') !== undefined).toBe(!gap);
      expect(pane.newestLoadedCursor).toEqual(cursor);
      const newer = setBindingMock('ListItemsAfterCursor', async () => makeTimelinePage([]));
      await pane.loadNewer();
      expect(newer.mock.calls[0]?.[1]).toEqual(cursor);
    });

    // A queued message confirmed after later output: its held row is
    // rewritten in place past the ceiling, with nothing appended in the
    // batch. An edge with no unloaded history beyond it follows the row,
    // so the projection admits it at once; an edge with unloaded history
    // holds (the moved-outlier rule), and the row waits outside the page.
    it.each([false, true])('a held row moved past the tail extends the ceiling only when nothing newer is unloaded, hasMoreNewer=%s', async (hasMoreNewer) => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'floor', turnIndex: 2, itemIndex: 2 }),
          makeItem({ id: 'queued', turnIndex: 2, itemIndex: 3, kind: 'user_text', role: 'user' }),
          makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 4 }),
        ],
        oldestTurnIndex: 2, newestTurnIndex: 2,
        hasMoreOlder: true, hasMoreNewer,
      }));
      await pane.switchThread(makeThread());

      pane.applyProviderItemUpserts([
        makeItem({ id: 'queued', turnIndex: 2, itemIndex: 6, kind: 'user_text', role: 'user', updatedAt: 2 }),
      ]);

      expect(pane.items.map((item) => item.id)).toEqual(['floor', 'ceiling', 'queued']);
      expect(pane.oldestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 2, itemId: 'floor' });
      expect(pane.newestLoadedCursor).toEqual(hasMoreNewer
        ? { turnIndex: 2, itemIndex: 4, itemId: 'ceiling' }
        : { turnIndex: 2, itemIndex: 6, itemId: 'queued' });
      expect(pane.hasMoreNewer).toBe(hasMoreNewer);
    });
  });

  describe('reordered page coverage', () => {
    async function pagedPane() {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [10, 11, 12].map((itemIndex) => makeItem({ id: `row-${itemIndex}`, turnIndex: 2, itemIndex })),
        oldestTurnIndex: 2, newestTurnIndex: 2, hasMoreOlder: true, hasMoreNewer: true,
      }));
      await pane.switchThread(makeThread());
      return pane;
    }

    // Whether auto-load would page this edge now, read through the gate
    // from the pane's own state, with the reader in the trigger zone.
    function autoLoadAdmits(pane: ThreadPane, direction: 'older' | 'newer'): boolean {
      const older = direction === 'older';
      return createAutoLoadGate().shouldLoad({
        hasMore: older ? pane.hasMoreHistory : pane.hasMoreNewer,
        loading: older ? pane.loadingOlder : pane.loadingNewer,
        stalled: older ? pane.olderStalled : pane.newerStalled,
        floorCursor: older ? pane.oldestLoadedCursor : pane.newestLoadedCursor,
        restoredThreadId: pane.threadId,
        threadId: pane.threadId,
        inTriggerZone: () => true,
      });
    }

    it.each([10, 12])('moving boundary %s to an unloaded tail cannot skip intervening history', async (boundary) => {
      const pane = await pagedPane();
      pane.applyProviderItemUpserts([makeItem({ id: `row-${boundary}`, turnIndex: 2, itemIndex: 20 })]);
      expect(pane.oldestLoadedCursor?.itemIndex).toBe(boundary === 10 ? 11 : 10);
      expect(pane.newestLoadedCursor?.itemIndex).toBe(12);
      const newer = setBindingMock('ListItemsAfterCursor', async () => ({
        items: Array.from({ length: 7 }, (_, index) => makeItem({ id: `gap-${index}`, turnIndex: 2, itemIndex: index + 13 })),
        hasMoreNewer: true,
      }));
      await pane.loadNewer();
      expect(newer.mock.calls[0]?.[1]).toMatchObject({ itemIndex: 12 });
      for (let index = 0; index < 7; index++) expect(pane.getItemById(`gap-${index}`)).toBeDefined();
      expect(pane.newestLoadedCursor?.itemIndex).toBe(19);
    });

    it('does not infer a whole-span translation from shifted endpoints', async () => {
      const pane = await pagedPane();
      pane.applyProviderItemUpserts([
        makeItem({ id: 'row-10', turnIndex: 2, itemIndex: 20 }),
        makeItem({ id: 'row-12', turnIndex: 2, itemIndex: 22 }),
      ]);
      expect(pane.oldestLoadedCursor?.itemIndex).toBe(11);
      expect(pane.newestLoadedCursor?.itemIndex).toBe(12);
    });

    it('an inward floor cannot exclude a surviving covered row', async () => {
      const pane = await pagedPane();
      pane.applyProviderItemUpserts([makeItem({ id: 'row-10', turnIndex: 2, itemIndex: 12 })]);
      expect(pane.oldestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 11, itemId: 'row-11' });
      expect(pane.newestLoadedCursor?.itemIndex).toBe(12);
    });

    it.each(['older', 'newer'] as const)('an in-flight %s page preserves live opposite-boundary shifts', async (direction) => {
      const pane = await pagedPane();
      let release!: (value: { items: Item[]; hasMoreOlder: boolean; hasMoreNewer: boolean }) => void;
      setBindingMock(direction === 'older' ? 'ListItemsBeforeCursor' : 'ListItemsAfterCursor',
        () => new Promise((resolve) => { release = resolve; }));
      const loading = direction === 'older' ? pane.loadOlder() : pane.loadNewer();
      pane.applyProviderItemUpserts([10, 11, 12].map((original) =>
        makeItem({ id: `row-${original}`, turnIndex: 2, itemIndex: original + 2 })));
      release({ items: [], hasMoreOlder: true, hasMoreNewer: true });
      await loading;
      expect(pane.oldestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 12, itemId: 'row-10' });
      expect(pane.newestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 14, itemId: 'row-12' });
      // The edge is no longer where the page asked from, so its empty
      // answer says nothing about the edge: automatic paging still asks.
      expect(direction === 'older' ? pane.olderStalled : pane.newerStalled).toBe(false);
      expect(autoLoadAdmits(pane, direction)).toBe(true);
    });

    it.each([false, true])('a stale page anchor preserves newer live coverage, full page=%s', async (fullPage) => {
      const pane = await pagedPane();
      let release!: (value: { items: Item[]; hasMoreNewer: boolean }) => void;
      setBindingMock('ListItemsAfterCursor', () => new Promise((resolve) => { release = resolve; }));
      const loading = pane.loadNewer();
      pane.applyProviderItemUpserts([10, 11, 12].map((original) =>
        makeItem({ id: `row-${original}`, turnIndex: 2, itemIndex: original + 2 })));
      release({ items: (fullPage ? [10, 11, 12] : [12]).map((itemIndex) => makeItem({ id: `row-${itemIndex}`, turnIndex: 2, itemIndex })), hasMoreNewer: true });
      await loading;
      expect(pane.newestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 14, itemId: 'row-12' });
      expect(pane.newerStalled).toBe(false);
      expect(autoLoadAdmits(pane, 'newer')).toBe(true);
    });

    // The page asked from item 12; live rows carried the ceiling to the
    // page's own end before it landed, and the page's ceiling is clamped
    // to it. The ceiling did not move in this commit, but it is not where
    // the page asked from either.
    it('a newer page that lands where live rows already carried the ceiling leaves the edge open', async () => {
      const pane = await pagedPane();
      let release!: (value: { items: Item[]; hasMoreNewer: boolean }) => void;
      const newer = setBindingMock('ListItemsAfterCursor', () => new Promise((resolve) => { release = resolve; }));
      const loading = pane.loadNewer();
      pane.applyProviderItemUpserts([10, 11, 12].map((original) =>
        makeItem({ id: `row-${original}`, turnIndex: 2, itemIndex: original + 200 })));
      expect(pane.newestLoadedCursor).toEqual({ turnIndex: 2, itemIndex: 212, itemId: 'row-12' });
      release({
        items: Array.from({ length: 200 }, (_, index) => makeItem({ id: `page-${index + 13}`, turnIndex: 2, itemIndex: index + 13 })),
        hasMoreNewer: true,
      });
      await loading;
      expect(newer.mock.calls[0]?.[1]).toMatchObject({ itemIndex: 12 });
      expect(pane.newestLoadedCursor?.itemIndex).toBe(212);
      expect(pane.newerStalled).toBe(false);
      expect(autoLoadAdmits(pane, 'newer')).toBe(true);
    });
  });

  describe('windowed history', () => {
    it('upsertItem drops new items below the window floor', async () => {
      const pane = createThreadPane();
      const seed: Item[] = [
        makeItem({
          id: 'at-floor',
          threadId: 'thread-windowed',
          turnIndex: 5,
          itemIndex: 0,
        }),
      ];
      setBindingMock('ListThreadSliceAround', async () => ({
        items: seed,
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      await pane.switchThread(makeThread({ id: 'thread-windowed' }));
      expect(pane.oldestLoadedTurnIndex).toBe(5);

      // Upsert for a turn below the floor (e.g. interrupt-queue replay
      // of an older tool_completion). Must NOT land in the window — the
      // canonical row stays in SQLite and surfaces via loadOlder later.
      pane.upsertItem(
        makeItem({
          id: 'below',
          threadId: 'thread-windowed',
          turnIndex: 2,
          itemIndex: 0,
        }),
      );
      expect(pane.items.map((it) => it.id)).toEqual(['at-floor']);
    });

    it('upsertItem still accepts replacements for known ids below the floor', async () => {
      const pane = createThreadPane();
      const seed: Item[] = [
        makeItem({
          id: 'known',
          threadId: 't',
          turnIndex: 5,
          itemIndex: 0,
          summary: 'old',
        }),
      ];
      setBindingMock('ListThreadSliceAround', async () => ({
        items: seed,
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      await pane.switchThread(makeThread({ id: 't' }));

      // Known id, turn below floor — cross-turn correction path. Must
      // still replace because the id is clearly in-window already.
      pane.upsertItem(
        makeItem({
          id: 'known',
          threadId: 't',
          turnIndex: 2,
          itemIndex: 0,
          summary: 'new',
        }),
      );
      expect(pane.items.find((it) => it.id === 'known')?.summary).toBe('new');
    });

    it('upsertItem rejects new streaming rows below the floor', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({
            id: 'at-floor',
            threadId: 't',
            turnIndex: 5,
            itemIndex: 0,
          }),
        ],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      await pane.switchThread(makeThread({ id: 't' }));

      pane.upsertItem(
        makeItem({
          id: 'below-streaming',
          threadId: 't',
          turnIndex: 2,
          itemIndex: 0,
          status: 'streaming',
          summary: 'old output',
        }),
      );

      // Window-floor guard rejects the below-floor item; nothing
      // lingers anywhere because the pane no longer carries a parallel
      // streaming overlay.
      expect(pane.items.map((it) => it.id)).toEqual(['at-floor']);
    });

    it('loadOlder prepends older items and updates the floor + hasMore', async () => {
      const pane = createThreadPane();
      const tail: Item[] = [
        makeItem({ id: 't5', threadId: 't', turnIndex: 5, itemIndex: 0 }),
      ];
      setBindingMock('ListThreadSliceAround', async () => ({
        items: tail,
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [
          makeItem({ id: 't3', threadId: 't', turnIndex: 3, itemIndex: 0 }),
          makeItem({ id: 't4', threadId: 't', turnIndex: 4, itemIndex: 0 }),
        ],
        oldestTurnIndex: 3,
        hasMore: true,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      const revisionBeforeLoadOlder = pane.timelineRevision;
      const result = await pane.loadOlder();

      expect(pane.items.map((it) => it.id)).toEqual(['t3', 't4', 't5']);
      expect(pane.timelineRevision).toBeGreaterThan(revisionBeforeLoadOlder);
      expect(pane.oldestLoadedTurnIndex).toBe(3);
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.loadingOlder).toBe(false);
      expect(result).toEqual({
        status: 'loaded',
        insertedBeforeWindow: true,
        insertedRows: true,
      });
    });

    it('keeps paging cursors paired with a window committed before bookkeeping fails', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 't5', threadId: 't', turnIndex: 5, itemIndex: 0 }),
        ],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [
          makeItem({ id: 't3', threadId: 't', turnIndex: 3, itemIndex: 0 }),
          makeItem({ id: 't4', threadId: 't', turnIndex: 4, itemIndex: 0 }),
        ],
        oldestTurnIndex: 3,
        hasMore: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      const bookkeeping = vi.spyOn(pane.activityRuns, 'noteWholesaleReplace').mockImplementation(() => {
        throw new Error('activity replacement bookkeeping failed');
      });
      const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});

      const result = await pane.loadOlder();
      // The pane is cleared at teardown, which replaces its rows again.
      bookkeeping.mockRestore();

      expect(result.status).toBe('error');
      expect(pane.items.map((item) => item.id)).toEqual(['t3', 't4', 't5']);
      expect(pane.oldestLoadedTurnIndex).toBe(3);
      expect(pane.newestLoadedTurnIndex).toBe(5);
      expect(pane.hasMoreHistory).toBe(false);
      consoleError.mockRestore();
    });

    it('loadOlder is a no-op when hasMoreHistory is false', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'a', turnIndex: 0, itemIndex: 0 })],
        oldestTurnIndex: 0,
        hasMore: false,
      }));
      let calls = 0;
      setBindingMock('ListItemsBeforeCursor', async () => {
        calls += 1;
        return { items: [], oldestTurnIndex: -1, hasMore: false };
      });
      await pane.switchThread(makeThread({ id: 't' }));
      const result = await pane.loadOlder();
      expect(calls).toBe(0);
      expect(result).toEqual({
        status: 'noop',
        insertedBeforeWindow: false,
        insertedRows: false,
      });
    });

    it('loadOlder guards against a thread swap mid-fetch', async () => {
      const pane = createThreadPane();
      let resolveOlder!: (v: {
        items: Item[];
        oldestTurnIndex: number;
        hasMore: boolean;
      }) => void;
      const olderPromise = new Promise<{
        items: Item[];
        oldestTurnIndex: number;
        hasMore: boolean;
      }>((r) => {
        resolveOlder = r;
      });
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'tail', turnIndex: 5 })],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', () => olderPromise);

      await pane.switchThread(makeThread({ id: 'thread-a' }));
      const olderPending = pane.loadOlder();
      // Swap before the older fetch resolves.
      await pane.switchThread(makeThread({ id: 'thread-b' }));
      resolveOlder({
        items: [makeItem({ id: 'stale', turnIndex: 3, threadId: 'thread-a' })],
        oldestTurnIndex: 3,
        hasMore: true,
      });
      await olderPending;

      // thread-b has its own fresh window; the stale thread-a older
      // fetch must not leak into it.
      expect(pane.threadId).toBe('thread-b');
      expect(pane.items.some((it) => it.id === 'stale')).toBe(false);
    });

    it('loadUntilItem reports loaded when the item is already in-window', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'here', threadId: 't', turnIndex: 5 })],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      let fetched = 0;
      setBindingMock('GetThreadItem', async () => {
        fetched += 1;
        return makeItem({ id: 'here', turnIndex: 5 });
      });
      await pane.switchThread(makeThread({ id: 't' }));
      const ok = await pane.loadUntilItem('here');
      expect(ok).toBe('loaded');
      expect(fetched).toBe(0);
    });

    it('loadUntilItem looks up a held row that lies outside the paging edges', async () => {
      // The moved-outlier rule: a queued message confirmed after later
      // output is held past a ceiling with newer history unloaded, so the
      // timeline does not show it and a jump must load the span around it.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'floor', turnIndex: 2, itemIndex: 2 }),
          makeItem({ id: 'queued', turnIndex: 2, itemIndex: 3, kind: 'user_text', role: 'user' }),
          makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 4 }),
        ],
        oldestTurnIndex: 2, newestTurnIndex: 2,
        hasMoreOlder: true, hasMoreNewer: true,
      }));
      await pane.switchThread(makeThread());
      const moved = makeItem({ id: 'queued', turnIndex: 2, itemIndex: 6, kind: 'user_text', role: 'user', updatedAt: 2 });
      pane.applyProviderItemUpserts([moved]);
      expect(pane.getItemById('queued')).toBeDefined();
      expect(pane.newestLoadedCursor?.itemId).toBe('ceiling');
      const lookup = setBindingMock('GetThreadItem', async () => moved);
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'ceiling', turnIndex: 2, itemIndex: 4 }),
          makeItem({ id: 'between', turnIndex: 2, itemIndex: 5 }),
          moved,
        ],
        oldestTurnIndex: 2, newestTurnIndex: 2,
        hasMoreOlder: true, hasMoreNewer: false,
      }));

      expect(await pane.loadUntilItem('queued')).toBe('loaded');
      expect(lookup).toHaveBeenCalledOnce();
      expect(pane.items.map((item) => item.id)).toEqual(['ceiling', 'between', 'queued']);
      expect(pane.newestLoadedCursor?.itemId).toBe('queued');
    });

    it('loadUntilItem holds both paging edges while its lookup is in flight', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'here', threadId: 't', turnIndex: 5 })],
        oldestTurnIndex: 5, newestTurnIndex: 5,
        hasMoreOlder: true, hasMoreNewer: true,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      let answer!: (item: Item | null) => void;
      setBindingMock('GetThreadItem', () => new Promise((resolve) => { answer = resolve; }));
      const older = setBindingMock('ListItemsBeforeCursor', async () => ({ items: [], hasMoreOlder: true }));
      const newer = setBindingMock('ListItemsAfterCursor', async () => ({ items: [], hasMoreNewer: true }));

      const jump = pane.loadUntilItem('gone');
      expect(pane.loadingOlder).toBe(true);
      expect(pane.loadingNewer).toBe(true);
      await pane.loadOlder();
      await pane.loadNewer();
      expect(older).not.toHaveBeenCalled();
      expect(newer).not.toHaveBeenCalled();
      answer(null);
      expect(await jump).toBe('missing');
      expect(pane.loadingOlder).toBe(false);
      expect(pane.loadingNewer).toBe(false);
      await pane.loadOlder();
      expect(older).toHaveBeenCalledOnce();
    });

    it('a jump to a row the window shows supersedes an earlier jump still loading', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'here', threadId: 't', turnIndex: 5 })],
        oldestTurnIndex: 5, newestTurnIndex: 5,
        hasMoreOlder: true, hasMoreNewer: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      setBindingMock('GetThreadItem', async () => makeItem({ id: 'far', threadId: 't', turnIndex: 1 }));
      let land!: (page: unknown) => void;
      setBindingMock('ListThreadSliceAround', () => new Promise((resolve) => { land = resolve; }));

      const earlier = pane.loadUntilItem('far');
      await vi.waitFor(() => expect(land).toBeTypeOf('function'));
      expect(await pane.loadUntilItem('here')).toBe('loaded');
      land({
        items: [makeItem({ id: 'far', threadId: 't', turnIndex: 1 })],
        oldestTurnIndex: 1, newestTurnIndex: 1,
        hasMoreOlder: false, hasMoreNewer: true,
      });

      expect(await earlier).toBe('superseded');
      expect(pane.items.map((item) => item.id)).toEqual(['here']);
      expect(pane.loadingOlder).toBe(false);
      expect(pane.loadingNewer).toBe(false);
    });

    it('loadUntilItem replaces the window to cover a below-floor item', async () => {
      const pane = createThreadPane();
      let sliceCalls = 0;
      setBindingMock(
        'ListThreadSliceAround',
        async (_threadId: string, anchorItemId: string) => {
          sliceCalls += 1;
          if (anchorItemId === 'target') {
            return {
              items: [
                makeItem({ id: 'target', threadId: 't', turnIndex: 1 }),
                makeItem({ id: 't2', threadId: 't', turnIndex: 2 }),
                makeItem({ id: 't3', threadId: 't', turnIndex: 3 }),
              ],
              oldestTurnIndex: 1,
              newestTurnIndex: 3,
              hasMore: false,
              hasMoreOlder: false,
              hasMoreNewer: true,
            };
          }
          return {
            items: [makeItem({ id: 't5', threadId: 't', turnIndex: 5 })],
            oldestTurnIndex: 5,
            newestTurnIndex: 5,
            hasMore: true,
            hasMoreOlder: true,
            hasMoreNewer: false,
          };
        },
      );
      setBindingMock(
        'GetThreadItem',
        async (_threadId: string, itemId: string) =>
          itemId === 'target'
            ? makeItem({ id: 'target', threadId: 't', turnIndex: 1 })
            : null,
      );
      await pane.switchThread(makeThread({ id: 't' }));
      const revisionBeforeLoadUntil = pane.timelineRevision;
      const ok = await pane.loadUntilItem('target');

      expect(ok).toBe('loaded');
      expect(pane.timelineRevision).toBeGreaterThan(revisionBeforeLoadUntil);
      expect(pane.oldestLoadedTurnIndex).toBe(1);
      expect(pane.newestLoadedTurnIndex).toBe(3);
      expect(pane.hasMoreNewer).toBe(true);
      expect(pane.items.map((it) => it.id)).toEqual(['target', 't2', 't3']);
      expect(sliceCalls).toBe(2);
    });

    it('loadUntilItem re-centers a held run on a member the page did not ship', async () => {
      // The window holds b..d of a five-member run and a stub counting a
      // and e (timeline-window-pages §6). A jump to `e` is one members
      // call, not a window reload: the rest of the window stays put.
      const pane = createThreadPane();
      const member = (id: string, itemIndex: number) =>
        makeItem({ id, threadId: 't', turnIndex: 0, itemIndex, kind: 'tool_call', toolName: 'Bash', rev: 1 });
      const sliceCalls = vi.fn(async () => ({
        items: [
          makeItem({ id: 'p0', threadId: 't', turnIndex: 0, itemIndex: 0, kind: 'assistant_text' }),
          member('b', 2), member('c', 3), member('d', 4),
        ],
        oldestTurnIndex: 0, newestTurnIndex: 0,
        hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
        runs: [{
          firstItemId: 'a', lastItemId: 'e', memberCount: 5,
          firstTurnIndex: 0, firstItemIndex: 1, lastTurnIndex: 0, lastItemIndex: 5,
          loadedFirstItemId: 'b', loadedLastItemId: 'd',
          unshippedBefore: 1, unshippedAfter: 1, unshippedDigest: '0000000000000000',
          unshippedGroups: [], unshippedPairedLaunchIds: [], shippedSupersededLaunchIds: [],
          unshippedFailed: false, runningBefore: null, runningAfter: null,
        }],
      }));
      setBindingMock('ListThreadSliceAround', sliceCalls);
      setBindingMock('GetThreadItem', async () => member('e', 5));
      const members = vi.fn(async (..._args: unknown[]) => ({
        items: [member('c', 3), member('d', 4), member('e', 5)],
        stub: {
          firstItemId: 'a', lastItemId: 'e', memberCount: 5,
          firstTurnIndex: 0, firstItemIndex: 1, lastTurnIndex: 0, lastItemIndex: 5,
          loadedFirstItemId: 'c', loadedLastItemId: 'e',
          unshippedBefore: 2, unshippedAfter: 0, unshippedDigest: '0000000000000000',
          unshippedGroups: [], unshippedPairedLaunchIds: [], shippedSupersededLaunchIds: [],
          unshippedFailed: false, runningBefore: null, runningAfter: null,
        },
      }));
      setBindingMock('ListActivityRunMembers', members);
      await pane.switchThread(makeThread({ id: 't' }));
      expect(sliceCalls).toHaveBeenCalledTimes(1);

      expect(await pane.loadUntilItem('e')).toBe('loaded');
      expect(members).toHaveBeenCalledOnce();
      expect(members.mock.calls[0]?.[1]).toMatchObject({ direction: 'around', aroundItemId: 'e' });
      expect(sliceCalls).toHaveBeenCalledTimes(1);
      expect(pane.items.map((it) => it.id)).toEqual(['p0', 'c', 'd', 'e']);
    });

    it('loadUntilItem reloads the window for a row older than a run the window opens on', async () => {
      // The tail page's oldest unit is a run: the window holds b..d, the
      // stub counts a before them, and the turn's user message u0 sits
      // older than a. Jumping to u0 is a whole-window slice, not a members
      // call: u0 is not a member, and asking the run for it is refused.
      const pane = createThreadPane();
      const member = (id: string, itemIndex: number) =>
        makeItem({ id, threadId: 't', turnIndex: 0, itemIndex, kind: 'tool_call', toolName: 'Bash', rev: 1 });
      const u0 = makeItem({ id: 'u0', threadId: 't', turnIndex: 0, itemIndex: 0, kind: 'user_message', role: 'user' });
      const runStub = {
        firstItemId: 'a', lastItemId: 'e', memberCount: 5,
        firstTurnIndex: 0, firstItemIndex: 1, lastTurnIndex: 0, lastItemIndex: 5,
        loadedFirstItemId: 'b', loadedLastItemId: 'd',
        unshippedBefore: 1, unshippedAfter: 1, unshippedDigest: '0000000000000000',
        unshippedGroups: [], unshippedPairedLaunchIds: [], shippedSupersededLaunchIds: [],
        unshippedFailed: false, runningBefore: null, runningAfter: null,
      };
      const page = (items: Item[]) => ({
        items,
        oldestTurnIndex: 0, newestTurnIndex: 0,
        hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
        runs: [runStub],
      });
      const sliceCalls = vi.fn(async (_threadId: unknown, anchor: unknown) =>
        anchor === 'u0'
          ? page([u0, member('b', 2), member('c', 3), member('d', 4)])
          : page([member('b', 2), member('c', 3), member('d', 4)]));
      setBindingMock('ListThreadSliceAround', sliceCalls);
      setBindingMock('GetThreadItem', async () => u0);
      const members = vi.fn(async (..._args: unknown[]) => ({ items: [], stub: runStub }));
      setBindingMock('ListActivityRunMembers', members);
      await pane.switchThread(makeThread({ id: 't' }));
      expect(pane.items.map((it) => it.id)).toEqual(['b', 'c', 'd']);

      expect(await pane.loadUntilItem('u0')).toBe('loaded');
      expect(members).not.toHaveBeenCalled();
      expect(sliceCalls).toHaveBeenCalledTimes(2);
      expect(pane.items.map((it) => it.id)).toEqual(['u0', 'b', 'c', 'd']);
    });

    it('loadUntilItem reports missing when the item is unknown to the backend', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 't5', turnIndex: 5 })],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('GetThreadItem', async () => makeItem({ id: '' }));
      await pane.switchThread(makeThread({ id: 't' }));
      const ok = await pane.loadUntilItem('ghost');
      expect(ok).toBe('missing');
    });

    it('loadUntilItem reports failed and toasts when the loaded window does not contain the item', async () => {
      // The backend confirmed the row exists; the window it shipped lacks
      // it. That is a contract fault, not a deleted row, so the caller
      // must not tell the reader the message is gone.
      const { getToasts } = await import('./toast.svelte');
      const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 't5', threadId: 't', turnIndex: 5 })],
        oldestTurnIndex: 5,
        newestTurnIndex: 5,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: false,
      }));
      setBindingMock('GetThreadItem', async () =>
        makeItem({ id: 'dropped', threadId: 't', turnIndex: 1 }));
      await pane.switchThread(makeThread({ id: 't' }));
      const toastsBefore = getToasts().length;
      const ok = await pane.loadUntilItem('dropped');
      expect(ok).toBe('failed');
      const added = getToasts().slice(toastsBefore);
      expect(added.map((t) => t.type)).toEqual(['error']);
      expect(consoleError).toHaveBeenCalledWith(
        expect.stringContaining('window loaded around dropped does not contain it'),
      );
      consoleError.mockRestore();
    });

    it('loadUntilItem reports failed and toasts when the item lookup rejects', async () => {
      const { getToasts } = await import('./toast.svelte');
      const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 't5', threadId: 't', turnIndex: 5 })],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      setBindingMock('GetThreadItem', async () => {
        throw new Error('socket closed');
      });
      const toastsBefore = getToasts().length;
      const ok = await pane.loadUntilItem('anything');
      expect(ok).toBe('failed');
      expect(getToasts().slice(toastsBefore).map((t) => t.type)).toEqual(['error']);
      consoleError.mockRestore();
    });

    it('loadUntilItem reports superseded, silently, when a thread switch lands mid-flight', async () => {
      const { getToasts } = await import('./toast.svelte');
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async (threadId: string) => ({
        items: [makeItem({ id: `${threadId}-tail`, threadId, turnIndex: 5 })],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      let releaseLookup: (() => void) | undefined;
      setBindingMock('GetThreadItem', () => new Promise<Item>((resolve) => {
        releaseLookup = () => resolve(makeItem({ id: 'deep', threadId: 't', turnIndex: 1 }));
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      const toastsBefore = getToasts().length;
      const pending = pane.loadUntilItem('deep');
      await flushMicrotasks();
      await pane.switchThread(makeThread({ id: 'u' }));
      releaseLookup?.();
      expect(await pending).toBe('superseded');
      expect(getToasts().length).toBe(toastsBefore);
      expect(pane.items.map((it) => it.id)).toEqual(['u-tail']);
    });

    it('holds one scroll-to-item request until a consumer takes it', () => {
      const pane = createThreadPane();
      expect(pane.scrollToItemRequest).toBeNull();
      expect(pane.takeScrollToItemRequest()).toBeNull();
      pane.requestScrollToItem('a');
      pane.requestScrollToItem('b');
      expect(pane.scrollToItemRequest?.itemId).toBe('b');
      expect(pane.takeScrollToItemRequest()).toBe('b');
      // Taken once: a second consumer (a remounted timeline) gets nothing.
      expect(pane.scrollToItemRequest).toBeNull();
      expect(pane.takeScrollToItemRequest()).toBeNull();
    });

    it('carries whether the landing is marked, and a newer request decides it', () => {
      const pane = createThreadPane();
      pane.requestScrollToItem('a', { mark: true });
      expect(pane.scrollToItemRequest?.mark).toBe(true);
      pane.requestScrollToItem('b');
      expect(pane.scrollToItemRequest?.mark).toBe(false);
    });

    it.each([
      ['a switch to another thread', (pane: ThreadPane) => pane.switchThread(makeThread({ id: 'other' }))],
      ['a forced reload of the same thread', (pane: ThreadPane) => pane.switchThread(pane.thread!)],
      ['a clear', (pane: ThreadPane) => { pane.clear(); }],
    ])('drops an untaken scroll-to-item request on %s', async (_label, change) => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [],
        oldestTurnIndex: -1,
        hasMore: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      pane.requestScrollToItem('before');
      await change(pane);
      expect(pane.takeScrollToItemRequest()).toBeNull();
      expect(pane.scrollToItemRequest).toBeNull();
      pane.requestScrollToItem('after');
      expect(pane.takeScrollToItemRequest()).toBe('after');
    });

    it('loadUntilItem loads the target turn when the pane has no floor yet', async () => {
      // An empty-thread pane (or one whose switchThread returned 0 items)
      // has `oldestLoadedTurnIndex = null`. The loader must still be able
      // to pull in history when the user triggers scroll-to-item from
      // search — not skip the fetch and short-circuit to `true`. The jump
      // requests a bounded centered slice, not an unbounded page from the
      // target to the tail (the MAX_SAFE_INTEGER itemBudget bug).
      const pane = createThreadPane();
      let sliceAnchor: string | null = null;
      let sliceTargetCount = 0;
      setBindingMock(
        'ListThreadSliceAround',
        async (_threadId: string, anchorItemId: string, targetCount: number) => {
          sliceAnchor = anchorItemId;
          sliceTargetCount = targetCount;
          if (anchorItemId === 'deep') {
            return {
              items: [makeItem({ id: 'deep', threadId: 't', turnIndex: 3 })],
              oldestTurnIndex: 3,
              newestTurnIndex: 3,
              hasMore: true,
              hasMoreOlder: true,
              hasMoreNewer: true,
            };
          }
          return {
            items: [],
            oldestTurnIndex: -1,
            newestTurnIndex: -1,
            hasMore: false,
            hasMoreOlder: false,
            hasMoreNewer: false,
          };
        },
      );
      setBindingMock('GetThreadItem', async () =>
        makeItem({ id: 'deep', threadId: 't', turnIndex: 3 }),
      );

      await pane.switchThread(makeThread({ id: 't' }));
      expect(pane.oldestLoadedTurnIndex).toBeNull();

      const ok = await pane.loadUntilItem('deep');
      expect(ok).toBe('loaded');
      expect(sliceAnchor).toBe('deep');
      expect(sliceTargetCount).toBeLessThanOrEqual(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
      expect(sliceTargetCount).toBeGreaterThan(0);
      expect(pane.items.some((it) => it.id === 'deep')).toBe(true);
      expect(pane.oldestLoadedTurnIndex).toBe(3);
      expect(pane.newestLoadedTurnIndex).toBe(3);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('loadUntilItem rejects an item whose threadId does not match the current pane', async () => {
      // Defense-in-depth: a mislayered binding or stale cache that
      // returns a row from a different thread should never cross-pollute
      // a pane. loadUntilItem must treat the mismatch as "not found"
      // rather than trying to page an item that doesn't belong here.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'tail', threadId: 't', turnIndex: 5 })],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('GetThreadItem', async () =>
        makeItem({ id: 'wrong', threadId: 'other-thread', turnIndex: 1 }),
      );
      let paged = 0;
      setBindingMock('ListItemsBeforeCursor', async () => {
        paged += 1;
        return { items: [], oldestTurnIndex: -1, hasMore: false };
      });
      await pane.switchThread(makeThread({ id: 't' }));

      const ok = await pane.loadUntilItem('wrong');
      expect(ok).toBe('missing');
      expect(paged).toBe(0);
    });

    it('loadUntilItem reports a subagent child as missing without touching the window', async () => {
      // History windows hold top-level rows only; a child target opens in
      // its agent's scoped surface (`navigateToThreadItem`), never here.
      const pane = createThreadPane();
      setBindingMock('GetThreadItem', async () => makeItem({
        id: 'deep-child',
        threadId: 't',
        turnIndex: 4,
        itemIndex: 3,
        parentId: 'mid-launch',
      }));
      const sliceAnchors: string[] = [];
      setBindingMock('ListThreadSliceAround', async (_threadId: string, anchorItemId: string) => {
        sliceAnchors.push(anchorItemId);
        return {
          items: [makeItem({ id: 'tail', threadId: 't', turnIndex: 9 })],
          oldestTurnIndex: 9,
          newestTurnIndex: 9,
          hasMore: true,
          hasMoreOlder: true,
          hasMoreNewer: false,
        };
      });
      await pane.switchThread(makeThread({ id: 't' }));
      const before = pane.items;
      const opened = sliceAnchors.length;

      expect(await pane.loadUntilItem('deep-child')).toBe('missing');
      expect(sliceAnchors).toHaveLength(opened);
      expect(pane.items).toBe(before);
    });

    it('loadOlder takes hasMoreHistory from the page, empty or not', async () => {
      // An empty page reports hasMore=false itself (store
      // finalizePagedItems); the client never invents a "no more" the
      // backend did not send, so a transient empty answer that still
      // claims more keeps the Load older affordance instead of hiding
      // history. The auto-load gate's progress guard stops re-probing.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'tail', threadId: 't', turnIndex: 10 })],
        oldestTurnIndex: 10,
        hasMore: true,
      }));
      let calls = 0;
      let claimsMore = true;
      setBindingMock('ListItemsBeforeCursor', async () => {
        calls += 1;
        return { items: [], oldestTurnIndex: 10, hasMore: claimsMore };
      });

      await pane.switchThread(makeThread({ id: 't' }));
      expect(pane.hasMoreHistory).toBe(true);
      await pane.loadOlder();
      expect(calls).toBe(1);
      expect(pane.hasMoreHistory).toBe(true);
      claimsMore = false;
      await pane.loadOlder();
      expect(calls).toBe(2);
      expect(pane.hasMoreHistory).toBe(false);
      // Now the store short-circuits; no network call.
      await pane.loadOlder();
      expect(calls).toBe(2);
    });

    it('loadOlder clears loadingOlder even when a concurrent loadUntilItem bumps the paging generation', async () => {
      // Regression pin: `loadingOlder` is a UI-only flag. If a
      // concurrent `loadUntilItem` increments `pagingGeneration`
      // while `loadOlder` is mid-fetch, the generation-guarded
      // finally block used to skip clearing the flag, greying out
      // the Load Older button forever. The fix resets the flag
      // unconditionally.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'tail', threadId: 't', turnIndex: 10 })],
        oldestTurnIndex: 10,
        hasMore: true,
      }));
      let releaseOlder!: (v: {
        items: ReturnType<typeof makeItem>[];
        oldestTurnIndex: number;
        hasMore: boolean;
      }) => void;
      const olderPending = new Promise<{
        items: ReturnType<typeof makeItem>[];
        oldestTurnIndex: number;
        hasMore: boolean;
      }>((r) => {
        releaseOlder = r;
      });
      setBindingMock('ListItemsBeforeCursor', () => olderPending);

      await pane.switchThread(makeThread({ id: 't' }));
      const olderPromise = pane.loadOlder();
      expect(pane.loadingOlder).toBe(true);

      // Kick off loadUntilItem, which increments pagingGeneration and
      // takes its own path. It must not deadlock loadOlder's cleanup.
      setBindingMock('GetThreadItem', async () =>
        makeItem({ id: 'deep', threadId: 't', turnIndex: 3 }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'deep', threadId: 't', turnIndex: 3 })],
        oldestTurnIndex: 3,
        newestTurnIndex: 3,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: true,
      }));
      await pane.loadUntilItem('deep');

      releaseOlder({ items: [], oldestTurnIndex: 10, hasMore: false });
      await olderPromise;

      expect(pane.loadingOlder).toBe(false);
    });

    it('pagingGeneration stays monotonic across switchThread', async () => {
      // Regression: earlier the reset to 0 on swap meant a stale
      // in-flight paging fetch could see its captured generation
      // match the freshly-reset counter and proceed to clobber
      // state. The switchGeneration guard catches the common case
      // but pinning the monotonicity invariant here prevents a
      // future refactor from reintroducing the reset.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'a', threadId: 't', turnIndex: 0 })],
        oldestTurnIndex: 0,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [],
        oldestTurnIndex: -1,
        hasMore: false,
      }));
      setBindingMock('GetThreadItem', async () =>
        makeItem({ id: 'x', threadId: 't', turnIndex: 0 }),
      );

      await pane.switchThread(makeThread({ id: 't' }));
      // Trigger a paging call so pagingGeneration advances to 1.
      await pane.loadOlder();
      await pane.switchThread(makeThread({ id: 't2' }));
      // After switch, another paging call should advance the counter
      // further — never regress to a prior value. We observe by
      // chaining two calls and ensuring the second still makes a
      // network call (i.e. the guards remain accurate).
      let postSwitchCalls = 0;
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [makeItem({ id: 'b', threadId: 't2', turnIndex: 3 })],
        oldestTurnIndex: 3,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => {
        postSwitchCalls += 1;
        return { items: [], oldestTurnIndex: 2, hasMore: false };
      });
      await pane.switchThread(makeThread({ id: 't3' }));
      await pane.loadOlder();
      expect(postSwitchCalls).toBe(1);
    });

    it('loadOlder dedupes by id when the backend re-returns a loaded row', async () => {
      // Defensive contract: a paging response can re-return a row the
      // window already holds (overlapping ranges after a prune, or a
      // row that arrived via a streamed upsert mid-fetch). The store
      // must not duplicate it in `items` — the dedup happens via
      // `mergeItemsById`.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'ancestor', threadId: 't', turnIndex: 0 }),
          makeItem({ id: 'child', threadId: 't', turnIndex: 5 }),
        ],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        // Backend legitimately returns the ancestor again (it sits
        // below the new paging floor and the recursive CTE pulls it
        // in for any child-in-range query).
        items: [
          makeItem({ id: 'ancestor', threadId: 't', turnIndex: 0 }),
          makeItem({ id: 'between', threadId: 't', turnIndex: 3 }),
        ],
        oldestTurnIndex: 3,
        hasMore: false,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      expect(pane.items.map((it) => it.id)).toEqual(['ancestor', 'child']);

      await pane.loadOlder();
      // 'ancestor' appears once — duplicates are filtered out.
      const ancestors = pane.items.filter((it) => it.id === 'ancestor');
      expect(ancestors.length).toBe(1);
      // Ordering: the newly prepended 'between' sits before the
      // existing tail. The duplicate ancestor row was dropped so the
      // original position is preserved.
      expect(pane.items.map((it) => it.id)).toEqual([
        'ancestor',
        'between',
        'child',
      ]);
    });

    it('loadOlder replaces duplicate rows with enriched backend copies', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({
            id: 'ancestor',
            threadId: 't',
            turnIndex: 0,
            summary: 'summary-only',
          }),
          makeItem({ id: 'child', threadId: 't', turnIndex: 5 }),
        ],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [
          makeItem({
            id: 'ancestor',
            threadId: 't',
            turnIndex: 0,
            summary: 'enriched',
            payloadId: 'payload-ancestor',
          }),
          makeItem({ id: 'between', threadId: 't', turnIndex: 3 }),
        ],
        oldestTurnIndex: 3,
        hasMore: false,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      await pane.loadOlder();

      const ancestor = pane.items.find((it) => it.id === 'ancestor');
      expect(ancestor?.summary).toBe('enriched');
      expect(ancestor?.payloadId).toBe('payload-ancestor');
      expect(pane.items.filter((it) => it.id === 'ancestor')).toHaveLength(1);
    });

    it('loadOlder reports rows inserted after an ancestor above the floor', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'ancestor', threadId: 't', turnIndex: 0 }),
          makeItem({ id: 'child', threadId: 't', turnIndex: 5 }),
        ],
        oldestTurnIndex: 5,
        hasMore: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [makeItem({ id: 'between', threadId: 't', turnIndex: 3 })],
        oldestTurnIndex: 3,
        hasMore: false,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      const result = await pane.loadOlder();

      expect(pane.items.map((it) => it.id)).toEqual([
        'ancestor',
        'between',
        'child',
      ]);
      expect(result).toEqual({
        status: 'loaded',
        insertedBeforeWindow: false,
        insertedRows: true,
      });
    });

    it('loadUntilItem dedupes by id when pulling in a below-floor target', async () => {
      // Same contract as loadOlder's dedup, but via the scroll-to-item
      // entry point. The centered replacement can include rows that were
      // already present by id; no duplicate should land in the window.
      const pane = createThreadPane();
      setBindingMock(
        'ListThreadSliceAround',
        async (_threadId: string, anchorItemId: string) => {
          if (anchorItemId === 'deep') {
            return {
              items: [
                makeItem({ id: 'ancestor', threadId: 't', turnIndex: 0 }),
                makeItem({ id: 'deep', threadId: 't', turnIndex: 2 }),
              ],
              oldestTurnIndex: 2,
              newestTurnIndex: 2,
              hasMore: false,
              hasMoreOlder: false,
              hasMoreNewer: true,
            };
          }
          return {
            items: [
              makeItem({ id: 'ancestor', threadId: 't', turnIndex: 0 }),
              makeItem({ id: 'tail', threadId: 't', turnIndex: 5 }),
            ],
            oldestTurnIndex: 5,
            newestTurnIndex: 5,
            hasMore: true,
            hasMoreOlder: true,
            hasMoreNewer: false,
          };
        },
      );
      setBindingMock('GetThreadItem', async () =>
        makeItem({ id: 'deep', threadId: 't', turnIndex: 2 }),
      );

      await pane.switchThread(makeThread({ id: 't' }));
      const ok = await pane.loadUntilItem('deep');
      expect(ok).toBe('loaded');
      expect(pane.items.filter((it) => it.id === 'ancestor').length).toBe(1);
      expect(pane.items.some((it) => it.id === 'deep')).toBe(true);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('upsertItem accepts new items when the pane floor is null (empty thread)', async () => {
      // Regression: the floor guard short-circuits when
      // `oldestLoadedTurnIndex` is null so streamed upserts on a
      // fresh pane still land. Without the null check, every first
      // item on a brand-new thread would be dropped.
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [],
        oldestTurnIndex: -1,
        hasMore: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      expect(pane.oldestLoadedTurnIndex).toBeNull();
      pane.upsertItem(
        makeItem({ id: 'first', threadId: 't', turnIndex: 0, itemIndex: 0 }),
      );
      expect(pane.items.map((it) => it.id)).toEqual(['first']);
    });

    it('holds newer upserts behind the newer-history gap when reading an old window', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({
            id: 'old-window',
            threadId: 't',
            turnIndex: 3,
            itemIndex: 0,
          }),
        ],
        oldestTurnIndex: 3,
        newestTurnIndex: 3,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: true,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      const changed = pane.upsertItem(
        makeItem({ id: 'newer', threadId: 't', turnIndex: 9, itemIndex: 0 }),
      );

      expect(changed).toBe(true);
      expect(pane.items.map((it) => it.id)).toEqual(['old-window']);
      expect(pane.hasMoreNewer).toBe(true);
      expect(pane.newestLoadedTurnIndex).toBe(3);
    });

    it('loadNewer pages forward from the current ceiling', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 't3', threadId: 't', turnIndex: 3, itemIndex: 0 }),
        ],
        oldestTurnIndex: 3,
        newestTurnIndex: 3,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: true,
      }));
      let afterCursor: unknown = null;
      setBindingMock('ListItemsAfterCursor', async (_threadId, after) => {
        afterCursor = after;
        return {
          items: [
            makeItem({ id: 't4', threadId: 't', turnIndex: 4, itemIndex: 0 }),
            makeItem({ id: 't5', threadId: 't', turnIndex: 5, itemIndex: 0 }),
          ],
          oldestTurnIndex: 4,
          newestTurnIndex: 5,
          hasMore: true,
          hasMoreOlder: true,
          hasMoreNewer: false,
        };
      });

      await pane.switchThread(makeThread({ id: 't' }));
      const result = await pane.loadNewer();

      expect(afterCursor).toEqual({ turnIndex: 3, itemIndex: 0, itemId: 't3' });
      expect(result).toEqual({
        status: 'loaded',
        insertedBeforeWindow: true,
        insertedRows: true,
      });
      expect(pane.items.map((it) => it.id)).toEqual(['t3', 't4', 't5']);
      expect(pane.newestLoadedTurnIndex).toBe(5);
      expect(pane.hasMoreNewer).toBe(false);
    });

    it('loadNewer preserves the older-history flag when the merged window still starts at the thread head', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 't0', threadId: 't', turnIndex: 0, itemIndex: 0 }),
        ],
        oldestTurnIndex: 0,
        newestTurnIndex: 0,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: true,
      }));
      setBindingMock('ListItemsAfterCursor', async () => ({
        items: [
          makeItem({ id: 't1', threadId: 't', turnIndex: 1, itemIndex: 0 }),
        ],
        oldestTurnIndex: 1,
        newestTurnIndex: 1,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: false,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      await pane.loadNewer();

      expect(pane.items.map((it) => it.id)).toEqual(['t0', 't1']);
      expect(pane.oldestLoadedTurnIndex).toBe(0);
      expect(pane.hasMoreHistory).toBe(false);
      expect(pane.hasMoreNewer).toBe(false);
    });

    // === user-pinned history ===
    // A successful loadOlder pins the window: the reader asked to see this
    // history, so no automatic prune — not the opposite-edge drop, not the
    // streaming or settle prunes — may take it back (user ruling
    // 2026-08-31). The window grows as far as the reader pages.
    it('loadOlder over the cap keeps the page it fetched and drops the tail behind the reader', async () => {
      const pane = createThreadPane();
      const initial = Array.from(
        { length: ACTIVE_TIMELINE_WINDOW_MAX_ITEMS },
        (_, index) =>
          makeItem({
            id: `t${index}`,
            threadId: 't',
            turnIndex: 1000 + index,
            itemIndex: 0,
          }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: initial,
        oldestTurnIndex: 1000,
        newestTurnIndex: 1000 + ACTIVE_TIMELINE_WINDOW_MAX_ITEMS - 1,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: false,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [
          makeItem({ id: 'older', threadId: 't', turnIndex: 999, itemIndex: 0 }),
        ],
        oldestTurnIndex: 999,
        hasMore: true,
        hasMoreOlder: true,
      }));
      // The reader is looking at the head of the window.
      pane.attachScrollController(
        stubScrollController({
          visibleTimelineItemIds: () => new Set(['t0', 't1', 't2']),
        }),
      );

      await pane.switchThread(makeThread({ id: 't' }));
      expect(pane.items).toHaveLength(ACTIVE_TIMELINE_WINDOW_MAX_ITEMS);

      await pane.loadOlder();
      await tick();

      // The prepend and the opposite-edge cut land together: the fetched
      // page and the visible rows survive, the tail is dropped and offered
      // back as newer history.
      expect(pane.items).toHaveLength(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
      expect(pane.items[0]?.id).toBe('older');
      expect(pane.items.some((it) => it.id === 't2')).toBe(true);
      expect(pane.items.at(-1)?.id).toBe(`t${ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS - 2}`);
      expect(pane.oldestLoadedTurnIndex).toBe(999);
      expect(pane.newestLoadedTurnIndex).toBe(1000 + ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS - 2);
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.hasMoreNewer).toBe(true);

      // Live rows past the dropped ceiling are not appended into the gap;
      // they stay the backend's until the reader pages back down.
      pane.upsertItems(
        Array.from({ length: 5 }, (_, index) =>
          makeItem({
            id: `live${index}`,
            threadId: 't',
            turnIndex: 5000 + index,
            itemIndex: 0,
          }),
        ),
      );
      expect(pane.items[0]?.id).toBe('older');
      expect(pane.items.some((it) => it.id === 'live0')).toBe(false);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('a fresh thread after paging prunes its own tail growth', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'seed', threadId: 't', turnIndex: 10, itemIndex: 0 }),
        ],
        oldestTurnIndex: 10,
        hasMore: true,
        hasMoreOlder: true,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [
          makeItem({ id: 'older', threadId: 't', turnIndex: 9, itemIndex: 0 }),
        ],
        oldestTurnIndex: 9,
        hasMore: true,
        hasMoreOlder: true,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      await pane.loadOlder();

      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'other', threadId: 'u', turnIndex: 0, itemIndex: 0 }),
        ],
        oldestTurnIndex: 0,
        hasMore: false,
      }));
      await pane.switchThread(makeThread({ id: 'u' }));

      // Fresh thread, fresh bounded window: tail growth past the cap cuts
      // around the tail (no controller, so the tail is the anchor).
      pane.upsertItems(
        Array.from({ length: ACTIVE_TIMELINE_WINDOW_MAX_ITEMS + 50 }, (_, index) =>
          makeItem({
            id: `u${index}`,
            threadId: 'u',
            turnIndex: 100 + index,
            itemIndex: 0,
          }),
        ),
      );
      expect(pane.items).toHaveLength(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
    });

    it('loadNewer appends and head-prunes in one render flush', async () => {
      const pane = createThreadPane();
      const initial = Array.from(
        { length: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS },
        (_, index) =>
          makeItem({
            id: `t${index}`,
            threadId: 't',
            turnIndex: index,
            itemIndex: 0,
          }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: initial,
        oldestTurnIndex: 0,
        newestTurnIndex: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS - 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: true,
      }));
      setBindingMock('ListItemsAfterCursor', async () => ({
        items: [
          makeItem({
            id: `t${ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS}`,
            threadId: 't',
            turnIndex: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS,
            itemIndex: 0,
          }),
        ],
        oldestTurnIndex: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS,
        newestTurnIndex: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: true,
      }));

      await pane.switchThread(makeThread({ id: 't' }));

      const snapshots: number[] = [];
      const stop = $effect.root(() => {
        $effect(() => {
          snapshots.push(pane.items.length);
        });
      });
      try {
        flushSync();
        snapshots.length = 0;

        await pane.loadNewer();
        await tick();
        flushSync();
      } finally {
        stop();
      }

      expect(snapshots).not.toContain(ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS + 1);
      expect(snapshots).toContain(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
      expect(pane.items).toHaveLength(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.hasMoreNewer).toBe(true);
    });

    // Incident 2026-08-25: one giant activity run (~700 tool rows rendering
    // as a single collapsed node) held most of the item budget, so paging
    // older past MAX_ITEMS evicted the on-screen conversation tail and
    // flipped the pane into windowed mid-history. The paged prunes now
    // tolerate up to the hard ceiling; only the streaming prune keeps the
    // tight MAX bound.
    it('loadOlder keeps the fetched page whole while paging through a giant activity run', async () => {
      const pane = createThreadPane();
      const runChildren = Array.from(
        { length: ACTIVE_TIMELINE_WINDOW_MAX_ITEMS + 90 },
        (_, index) =>
          makeItem({
            id: `run${index}`,
            threadId: 't',
            turnIndex: 1000,
            itemIndex: index,
            kind: 'tool_call',
            role: 'assistant',
          }),
      );
      const tail = Array.from({ length: 10 }, (_, index) =>
        makeItem({
          id: `tail${index}`,
          threadId: 't',
          turnIndex: 1001 + index,
          itemIndex: 0,
        }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [...runChildren, ...tail],
        oldestTurnIndex: 1000,
        newestTurnIndex: 1010,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: false,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: Array.from({ length: 200 }, (_, index) =>
          makeItem({
            id: `older${index}`,
            threadId: 't',
            turnIndex: 999,
            itemIndex: index,
            kind: 'tool_call',
            role: 'assistant',
          }),
        ),
        oldestTurnIndex: 999,
        hasMore: true,
        hasMoreOlder: true,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      await pane.loadOlder();

      // The window is over the cap, so the cut keeps the head: the whole
      // fetched page, then the target's worth of rows after it. The
      // dropped tail is offered back as newer history.
      expect(pane.items).toHaveLength(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
      expect(pane.items[0]?.id).toBe('older0');
      expect(pane.items[199]?.id).toBe('older199');
      expect(pane.items[200]?.id).toBe('run0');
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('pulls a cut\'s newer edge back off the inside of an activity run', async () => {
      // A record can only account for members shed off its span's OLDER
      // side (timeline-window-pages §6), so a cut that would land inside
      // a run takes the whole run instead — the rows it drops are offered
      // back as newer history.
      const pane = createThreadPane();
      const runFrom = 595;
      const runTo = 605;
      const slice = Array.from({ length: 1010 }, (_, index) =>
        makeItem({
          id: `s${index}`,
          threadId: 't',
          turnIndex: 1000,
          itemIndex: index,
          ...(index >= runFrom && index < runTo
            ? { kind: 'tool_call', role: 'assistant', toolName: 'Bash' }
            : {}),
        }),
      );
      const older = Array.from({ length: 200 }, (_, index) =>
        makeItem({ id: `o${index}`, threadId: 't', turnIndex: 999, itemIndex: index }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: slice,
        oldestTurnIndex: 1000,
        newestTurnIndex: 1000,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: false,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: older,
        oldestTurnIndex: 999,
        hasMore: false,
        hasMoreOlder: false,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      await pane.loadOlder();

      // The unconstrained cut would have kept 800 rows, which is merged
      // index 800 — inside the run at merged 795..804.
      expect(pane.items).toHaveLength(older.length + runFrom);
      expect(pane.items.at(-1)?.id).toBe(`s${runFrom - 1}`);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('loadOlder does not invent a newer-history gap from the older page response', async () => {
      const pane = createThreadPane();
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [
          makeItem({ id: 'tail', threadId: 't', turnIndex: 5, itemIndex: 0 }),
        ],
        oldestTurnIndex: 5,
        newestTurnIndex: 5,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: false,
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [
          makeItem({ id: 'older', threadId: 't', turnIndex: 4, itemIndex: 0 }),
        ],
        oldestTurnIndex: 4,
        newestTurnIndex: 4,
        hasMore: true,
        hasMoreOlder: true,
        hasMoreNewer: true,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      await pane.loadOlder();

      expect(pane.items.map((it) => it.id)).toEqual(['older', 'tail']);
      expect(pane.hasMoreNewer).toBe(false);
    });

    it('recovers a historical window without replacing its loaded prefix with newer history', async () => {
      const pane = createThreadPane();
      const rows = Array.from({ length: 1000 }, (_, i) => makeItem({ id: `historical-${i}`, threadId: 't', turnIndex: i + 100, itemIndex: 0 }));
      const paged = { items: rows,
        oldestCursor: { turnIndex: 100, itemIndex: 0, itemId: rows[0].id },
        newestCursor: { turnIndex: 1099, itemIndex: 0, itemId: rows.at(-1)!.id },
        oldestTurnIndex: 100, newestTurnIndex: 1099, hasMore: true, hasMoreOlder: true, hasMoreNewer: true };
      setBindingMock('ListThreadSliceAround', async () => paged);
      await pane.switchThread(makeThread({ id: 't' }));
      const before = vi.fn(async (..._args: unknown[]) => paged);
      setBindingMock('ListItemsBeforeCursor', before);
      await pane.refreshFromBackend(true);
      expect(before.mock.calls[0][1]).toEqual({ turnIndex: 1099, itemIndex: 1, itemId: '' });
      expect(pane.items.map(item => item.id)).toEqual(rows.map(item => item.id));
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('revalidates explicitly loaded history across bounded pages during mutation recovery', async () => {
      const pane = createThreadPane();
      const rows = Array.from({ length: 1200 }, (_, i) => makeItem({ id: `loaded-${i}`, threadId: 't', turnIndex: i, itemIndex: 0 }));
      const page = (items: typeof rows, more: boolean) => ({ items,
        oldestCursor: { turnIndex: items[0].turnIndex, itemIndex: 0, itemId: items[0].id },
        newestCursor: { turnIndex: items.at(-1)!.turnIndex, itemIndex: 0, itemId: items.at(-1)!.id },
        oldestTurnIndex: items[0].turnIndex, newestTurnIndex: items.at(-1)!.turnIndex,
        hasMore: more, hasMoreOlder: more, hasMoreNewer: false });
      setBindingMock('ListThreadSliceAround', async () => page(rows.slice(-200), true));
      await pane.switchThread(makeThread({ id: 't' }));
      setBindingMock('ListItemsBeforeCursor', async () => page(rows.slice(0, 1000), false));
      await pane.loadOlder();
      const slice = vi.fn(async (..._args: unknown[]) => page(rows.slice(-800), true));
      const older = vi.fn(async () => page(rows.slice(0, 400), false));
      setBindingMock('ListThreadSliceAround', slice);
      setBindingMock('ListItemsBeforeCursor', older);
      await pane.refreshFromBackend(true);
      // One page's row ceiling, not the whole retained budget: every page
      // is now sized in bytes under `SLICE_AROUND_ITEM_BUDGET` rows, and
      // the loop below walks the rest.
      expect(slice.mock.calls[0][2]).toBe(SLICE_AROUND_ITEM_BUDGET);
      expect(older).toHaveBeenCalledOnce();
      expect(pane.items.map(item => item.id)).toEqual(rows.map(item => item.id));
      expect(pane.hasMoreHistory).toBe(false);
    });

    it('keeps live item mutations that land while a gap snapshot is in flight', async () => {
      const pane = createThreadPane();
      let sliceCall = 0;
      let releaseRefresh!: (value: unknown) => void;
      setBindingMock('ListThreadSliceAround', async () => {
        sliceCall += 1;
        if (sliceCall === 1) {
          return {
            items: [
              makeItem({
                id: 'streaming',
                threadId: 't',
                turnIndex: 1,
                itemIndex: 0,
                kind: 'assistant_text',
                role: 'assistant',
                status: 'streaming',
                summary: 'persisted before stream',
              }),
              makeItem({
                id: 'obsolete',
                threadId: 't',
                turnIndex: 1,
                itemIndex: 2,
              }),
              makeItem({
                id: 'removed-live',
                threadId: 't',
                turnIndex: 1,
                itemIndex: 3,
              }),
            ],
            oldestTurnIndex: 1,
            newestTurnIndex: 1,
            hasMore: false,
            hasMoreOlder: false,
            hasMoreNewer: false,
          };
        }
        return new Promise((resolve) => {
          releaseRefresh = resolve;
        });
      });

      await pane.switchThread(makeThread({ id: 't' }));
      const refreshing = pane.refreshFromBackend();
      await flushMicrotasks();

      pane.applyItemPatch({
        threadId: 't',
        itemId: 'streaming',
        kind: 'assistant_text',
        patch: { rev: 0, status: 'completed', updatedAt: 2 },
      });
      pane.upsertItem(makeItem({
        id: 'live-only',
        threadId: 't',
        turnIndex: 2,
        itemIndex: 0,
        summary: 'not persisted yet',
      }));
      expect(pane.removeItemById('removed-live', 't')?.id).toBe('removed-live');

      releaseRefresh({
        items: [
          makeItem({
            id: 'streaming',
            threadId: 't',
            turnIndex: 1,
            itemIndex: 0,
            kind: 'assistant_text',
            role: 'assistant',
            status: 'streaming',
            summary: 'persisted before stream',
          }),
          makeItem({
            id: 'missed-event',
            threadId: 't',
            turnIndex: 1,
            itemIndex: 1,
            summary: 'recovered from snapshot',
          }),
          makeItem({
            id: 'removed-live',
            threadId: 't',
            turnIndex: 1,
            itemIndex: 3,
          }),
        ],
        oldestTurnIndex: 1,
        newestTurnIndex: 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      });
      await refreshing;

      expect(pane.items.map((item) => [item.id, item.summary, item.status])).toEqual([
        ['streaming', 'persisted before stream', 'completed'],
        ['missed-event', 'recovered from snapshot', 'completed'],
        ['live-only', 'not persisted yet', 'completed'],
      ]);
      expect(pane.newestLoadedTurnIndex).toBe(2);
    });

    it('answers a refresh requested mid-refresh with one trailing run that converges the window', async () => {
      // Single-flight: the overlapping request opens no second concurrent
      // fetch (the stale-overwrites-newer interleaving is structurally
      // impossible), and is answered by exactly one trailing run whose
      // page the window converges to.
      const pane = createThreadPane();
      const releases: Array<(value: unknown) => void> = [];
      let sliceCall = 0;
      setBindingMock('ListThreadSliceAround', async () => {
        sliceCall += 1;
        if (sliceCall === 1) {
          return {
            items: [makeItem({ id: 'initial', threadId: 't' })],
            oldestTurnIndex: 0,
            newestTurnIndex: 0,
            hasMore: false,
            hasMoreOlder: false,
            hasMoreNewer: false,
          };
        }
        return new Promise((resolve) => releases.push(resolve));
      });

      await pane.switchThread(makeThread({ id: 't' }));
      const older = pane.refreshFromBackend();
      await flushMicrotasks();
      const newer = pane.refreshFromBackend();
      await flushMicrotasks();
      expect(releases).toHaveLength(1);

      releases[0]({
        items: [makeItem({ id: 'older', threadId: 't', turnIndex: 1 })],
        oldestTurnIndex: 1,
        newestTurnIndex: 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      });
      await older;
      expect(pane.items.map((item) => item.id)).toEqual(['older']);

      await vi.waitFor(() => expect(releases).toHaveLength(2), {
        timeout: 2000,
      });
      releases[1]({
        items: [makeItem({ id: 'newer', threadId: 't', turnIndex: 2 })],
        oldestTurnIndex: 2,
        newestTurnIndex: 2,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      });
      await newer;

      expect(pane.items.map((item) => item.id)).toEqual(['newer']);
      expect(pane.newestLoadedTurnIndex).toBe(2);
    });

    it('prunes older rows when live tail growth exceeds the active window cap', async () => {
      const pane = createThreadPane();
      const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
      const target = ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS;
      const initial = Array.from({ length: max }, (_, index) =>
        makeItem({
          id: `t${index}`,
          threadId: 't',
          turnIndex: index,
          itemIndex: 0,
        }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: initial,
        oldestTurnIndex: 0,
        newestTurnIndex: max - 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      }));

      await pane.switchThread(makeThread({ id: 't' }));
      pane.upsertItem(
        makeItem({ id: `t${max}`, threadId: 't', turnIndex: max, itemIndex: 0 }),
      );

      expect(pane.items).toHaveLength(target);
      expect(pane.items[0].id).toBe(`t${max + 1 - target}`);
      expect(pane.items.at(-1)?.id).toBe(`t${max}`);
      expect(pane.oldestLoadedTurnIndex).toBe(max + 1 - target);
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.hasMoreNewer).toBe(false);
    });

    it('counts only windowed rows toward the active window cap', async () => {
      const pane = createThreadPane();
      const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
      const conversation = Array.from({ length: max - 1 }, (_, index) =>
        makeItem({ id: `t${index}`, threadId: 't', turnIndex: index, itemIndex: 0 }),
      );
      const planUpdates = Array.from({ length: 5 }, (_, index) =>
        makeItem({ id: `plan${index}`, threadId: 't', turnIndex: index, itemIndex: 1, kind: 'notification', toolName: 'plan_update' }),
      );
      const initial = [...conversation, ...planUpdates]
        .sort((a, b) => a.turnIndex - b.turnIndex || a.itemIndex - b.itemIndex);
      setBindingMock('ListThreadSliceAround', async () => ({
        items: initial,
        oldestTurnIndex: 0,
        newestTurnIndex: max - 2,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));

      // Reaches the cap exactly: the plan updates are not rows the window
      // pages, so nothing is pruned.
      pane.upsertItem(makeItem({ id: `t${max - 1}`, threadId: 't', turnIndex: max - 1, itemIndex: 0 }));
      expect(pane.items).toHaveLength(max + 5);
      expect(pane.hasMoreHistory).toBe(false);

      // A kind change in place moves a row out of the count too.
      pane.upsertItem({ ...conversation[10], kind: 'notification', toolName: 'plan_update', updatedAt: conversation[10].updatedAt + 1 });
      pane.upsertItem(makeItem({ id: `t${max}`, threadId: 't', turnIndex: max, itemIndex: 0 }));
      expect(pane.items).toHaveLength(max + 6);
      expect(pane.hasMoreHistory).toBe(false);

      pane.upsertItem(makeItem({ id: `t${max + 1}`, threadId: 't', turnIndex: max + 1, itemIndex: 0 }));
      expect(pane.items.length).toBeLessThan(max);
      expect(pane.hasMoreHistory).toBe(true);
    });

    // Incident 2026-08-31: a busy subagent with an open companion pane held
    // 1000+ live child rows loaded (the companion scope blocks fold
    // eviction), the raw-count caps read that invisible mass as a full
    // window, and the forced prune evicted the actual conversation —
    // leaving one launch card and a "Load older" button whose pages the
    // next prune cycle ate again. The caps now count TOP-LEVEL rows only,
    // the same rule as the backend pagers' topLevelItemsFilter.
    it('a streaming cut under a reader up in history keeps the visible rows and drops the tail', async () => {
      const pane = createThreadPane();
      const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
      const target = ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS;
      const initial = Array.from({ length: max }, (_, index) =>
        makeItem({ id: `t${index}`, threadId: 't', turnIndex: index, itemIndex: 0 }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: initial,
        oldestTurnIndex: 0,
        newestTurnIndex: max - 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      // The reader is looking at rows 100..110, far from the tail.
      const visible = new Set(Array.from({ length: 11 }, (_, i) => `t${100 + i}`));
      pane.attachScrollController(
        stubScrollController({
          visibleTimelineItemIds: () => visible,
          canPreserveTimelineWindow: (keepsItem) => keepsItem('t100'),
        }),
      );

      pane.upsertItem(makeItem({ id: `t${max}`, threadId: 't', turnIndex: max, itemIndex: 0 }));

      // Centered: the visible range survives with buffer on both sides,
      // the live tail is dropped and offered back as newer history.
      expect(pane.items).toHaveLength(target);
      const ids = pane.items.map((it) => it.id);
      for (const id of visible) expect(ids).toContain(id);
      expect(ids).not.toContain(`t${max}`);
      expect(pane.items[0].id).toBe('t0');
      expect(pane.hasMoreHistory).toBe(false);
      expect(pane.hasMoreNewer).toBe(true);

      // Later live rows land in the gap the backend owns, not the window.
      pane.upsertItem(makeItem({ id: `t${max + 1}`, threadId: 't', turnIndex: max + 1, itemIndex: 0 }));
      expect(pane.items).toHaveLength(target);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('a streaming cut under a reader mid-window buffers both sides', async () => {
      const pane = createThreadPane();
      const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
      const target = ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS;
      const initial = Array.from({ length: max }, (_, index) =>
        makeItem({ id: `t${index}`, threadId: 't', turnIndex: index, itemIndex: 0 }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: initial,
        oldestTurnIndex: 0,
        newestTurnIndex: max - 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));
      const middle = Math.floor(max / 2);
      pane.attachScrollController(
        stubScrollController({
          visibleTimelineItemIds: () => new Set([`t${middle}`]),
        }),
      );

      pane.upsertItem(makeItem({ id: `t${max}`, threadId: 't', turnIndex: max, itemIndex: 0 }));

      expect(pane.items).toHaveLength(target);
      const half = Math.floor((target - 1) / 2);
      expect(pane.items[0].id).toBe(`t${middle - half}`);
      expect(pane.items.at(-1)?.id).toBe(`t${middle - half + target - 1}`);
      expect(pane.hasMoreHistory).toBe(true);
      expect(pane.hasMoreNewer).toBe(true);
    });

    it('loaded subagent children never trigger the window prune', async () => {
      const pane = createThreadPane();
      const conversation = Array.from({ length: 20 }, (_, index) =>
        makeItem({
          id: `top${index}`,
          threadId: 't',
          turnIndex: index,
          itemIndex: 0,
        }),
      );
      const anchor = makeItem({
        id: 'anchor',
        threadId: 't',
        turnIndex: 20,
        itemIndex: 0,
        kind: 'tool_call',
        role: 'assistant',
        status: 'running',
        toolName: 'Agent',
      });
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [...conversation, anchor],
        oldestTurnIndex: 0,
        newestTurnIndex: 20,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));

      // Stream far more child rows than the hard ceiling. Active status
      // keeps them out of fold eviction, exactly like a companion hold.
      pane.upsertItems(
        Array.from(
          { length: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS + 100 },
          (_, index) =>
            makeItem({
              id: `child${index}`,
              threadId: 't',
              turnIndex: 20,
              itemIndex: index + 1,
              parentId: 'anchor',
              kind: 'tool_call',
              role: 'assistant',
              status: 'running',
            }),
        ),
      );

      // Every top-level conversation row survives — the child mass is not
      // "screens of content" and must not arm any prune.
      for (const item of conversation) {
        expect(pane.items.some((it) => it.id === item.id)).toBe(true);
      }
      expect(pane.items.some((it) => it.id === 'anchor')).toBe(true);
      expect(pane.hasMoreHistory).toBe(false);
    });

    it('the forced prune cuts by top-level position and keeps children with their anchor', async () => {
      const pane = createThreadPane();
      // Old anchor with children, then a long top-level tail that pushes
      // the TOP-LEVEL count itself past the hard ceiling mid-turn.
      const oldAnchor = makeItem({
        id: 'old-anchor',
        threadId: 't',
        turnIndex: 0,
        itemIndex: 0,
        kind: 'tool_call',
        role: 'assistant',
        status: 'running',
        toolName: 'Agent',
      });
      const oldChildren = Array.from({ length: 40 }, (_, index) =>
        makeItem({
          id: `old-child${index}`,
          threadId: 't',
          turnIndex: 0,
          itemIndex: index + 1,
          parentId: 'old-anchor',
          kind: 'tool_call',
          role: 'assistant',
          status: 'running',
        }),
      );
      const newAnchor = makeItem({
        id: 'new-anchor',
        threadId: 't',
        turnIndex: 1,
        itemIndex: 0,
        kind: 'tool_call',
        role: 'assistant',
        status: 'running',
        toolName: 'Agent',
      });
      const newChildren = Array.from({ length: 40 }, (_, index) =>
        makeItem({
          id: `new-child${index}`,
          threadId: 't',
          turnIndex: 1,
          itemIndex: index + 1,
          parentId: 'new-anchor',
          kind: 'tool_call',
          role: 'assistant',
          status: 'running',
        }),
      );
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [oldAnchor, ...oldChildren, newAnchor, ...newChildren],
        oldestTurnIndex: 0,
        newestTurnIndex: 1,
        hasMore: false,
        hasMoreOlder: false,
        hasMoreNewer: false,
      }));
      await pane.switchThread(makeThread({ id: 't' }));

      pane.upsertItems(
        Array.from(
          { length: ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS + 10 },
          (_, index) =>
            makeItem({
              id: `tail${index}`,
              threadId: 't',
              turnIndex: 10 + index,
              itemIndex: 0,
            }),
        ),
      );

      // The cut kept the newest TARGET top-level rows; the old anchor and
      // its whole subtree fell together (no stranded children), and the
      // kept side holds no child whose anchor was dropped.
      expect(pane.items.some((it) => it.id === 'old-anchor')).toBe(false);
      expect(pane.items.some((it) => it.id.startsWith('old-child'))).toBe(false);
      const keptIds = new Set(pane.items.map((it) => it.id));
      for (const item of pane.items) {
        const parentId = item.parentId ?? '';
        if (parentId !== '') expect(keptIds.has(parentId)).toBe(true);
      }
      expect(pane.hasMoreHistory).toBe(true);
    });
  });
});

// Each page claims only the edge it extends. A page at one edge never
// refuses a page at the other; a page is refused only when a cut or a
// replacement dropped the edge it was asked from.
describe('pages at both edges', () => {
  beforeEach(installThreadPaneTestEnv);

  function held() {
    const answers: ((page: PagedItems) => void)[] = [];
    const call = () => new Promise<PagedItems>((resolve) => answers.push(resolve));
    return { call, answer: (page: PagedItems) => answers.shift()!(page), get pending() { return answers.length; } };
  }
  const row = (turnIndex: number) => makeItem({ id: `t${turnIndex}`, threadId: 't', turnIndex, itemIndex: 0 });
  const rows = (from: number, count: number) => Array.from({ length: count }, (_, index) => row(from + index));

  async function windowPane(initial: Item[], edges: { older: boolean; newer: boolean }) {
    const pane = createThreadPane();
    setBindingMock('ListThreadSliceAround', async () =>
      makeTimelinePage(initial, { hasMoreOlder: edges.older, hasMoreNewer: edges.newer }));
    await pane.switchThread(makeThread({ id: 't' }));
    return pane;
  }

  it.each([
    ['newer', 'newer'], ['newer', 'older'], ['older', 'older'], ['older', 'newer'],
  ] as const)('both pages land when the %s page starts first and the %s answer lands first', async (startsFirst, landsFirst) => {
    const pane = await windowPane(rows(10, 3), { older: true, newer: true });
    const older = held();
    const newer = held();
    setBindingMock('ListItemsBeforeCursor', older.call);
    setBindingMock('ListItemsAfterCursor', newer.call);

    const loads = startsFirst === 'newer'
      ? { newer: pane.loadNewer(), older: pane.loadOlder() }
      : { older: pane.loadOlder(), newer: pane.loadNewer() };
    expect(pane.loadingOlder).toBe(true);
    expect(pane.loadingNewer).toBe(true);
    const answer = {
      older: () => older.answer(makeTimelinePage([row(9)], { hasMoreOlder: true })),
      newer: () => newer.answer(makeTimelinePage([row(13)], { hasMoreOlder: true, hasMoreNewer: true })),
    };
    const other = landsFirst === 'older' ? 'newer' : 'older';
    answer[landsFirst]();
    expect((await loads[landsFirst]).status).toBe('loaded');
    answer[other]();
    expect((await loads[other]).status).toBe('loaded');

    expect(pane.items.map((it) => it.id)).toEqual(['t9', 't10', 't11', 't12', 't13']);
    expect(pane.oldestLoadedCursor).toEqual({ turnIndex: 9, itemIndex: 0, itemId: 't9' });
    expect(pane.newestLoadedCursor).toEqual({ turnIndex: 13, itemIndex: 0, itemId: 't13' });
    expect(pane.loadingOlder).toBe(false);
    expect(pane.loadingNewer).toBe(false);
  });

  it('an older page whose cut drops the tail refuses the newer page in flight', async () => {
    const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
    const target = ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS;
    const pane = await windowPane(rows(1000, max), { older: true, newer: true });
    // The reader is at the head, where the older page lands.
    pane.attachScrollController(stubScrollController({ visibleTimelineItemIds: () => new Set(['t1000', 't1001']) }));
    const newer = held();
    setBindingMock('ListItemsAfterCursor', newer.call);
    setBindingMock('ListItemsBeforeCursor', async () => makeTimelinePage([row(999)], { hasMoreOlder: true }));

    const newerLoad = pane.loadNewer();
    expect((await pane.loadOlder()).status).toBe('loaded');
    const ceiling = { turnIndex: 999 + target - 1, itemIndex: 0, itemId: `t${999 + target - 1}` };
    expect(pane.newestLoadedCursor).toEqual(ceiling);

    // Its rows follow the ceiling the cut dropped; attached, they would
    // leave a gap inside the window.
    newer.answer(makeTimelinePage([row(1000 + max)], { hasMoreOlder: true, hasMoreNewer: true }));
    expect((await newerLoad).status).toBe('stale');
    expect(pane.items).toHaveLength(target);
    expect(pane.items.some((it) => it.id === `t${1000 + max}`)).toBe(false);
    expect(pane.newestLoadedCursor).toEqual(ceiling);
    expect(pane.hasMoreNewer).toBe(true);
  });

  it('a newer page whose cut drops the head refuses the older page in flight', async () => {
    const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
    const target = ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS;
    const pane = await windowPane(rows(1000, max), { older: true, newer: true });
    const older = held();
    setBindingMock('ListItemsBeforeCursor', older.call);
    setBindingMock('ListItemsAfterCursor', async () => makeTimelinePage([row(1000 + max)], { hasMoreOlder: true, hasMoreNewer: true }));

    const olderLoad = pane.loadOlder();
    expect((await pane.loadNewer()).status).toBe('loaded');
    const floor = { turnIndex: 1000 + max + 1 - target, itemIndex: 0, itemId: `t${1000 + max + 1 - target}` };
    expect(pane.oldestLoadedCursor).toEqual(floor);

    older.answer(makeTimelinePage([row(999)], { hasMoreOlder: true }));
    expect((await olderLoad).status).toBe('stale');
    expect(pane.items).toHaveLength(target);
    expect(pane.items.some((it) => it.id === 't999')).toBe(false);
    expect(pane.oldestLoadedCursor).toEqual(floor);
  });

  it.each([
    ['the tail only, and the older page lands', true, 'loaded'],
    ['the head, and the older page is refused', false, 'stale'],
  ] as const)('a streaming cut that drops %s', async (_name, readerAtHead, status) => {
    const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
    const pane = await windowPane(rows(1000, max), { older: true, newer: false });
    // A reader at the head keeps it (the cut is centered on them); with
    // nobody reading, the cut keeps the tail.
    if (readerAtHead) {
      pane.attachScrollController(stubScrollController({
        visibleTimelineItemIds: () => new Set(['t1000', 't1001']),
        canPreserveTimelineWindow: (keepsItem) => keepsItem('t1000'),
      }));
    }
    const older = held();
    setBindingMock('ListItemsBeforeCursor', older.call);
    const olderLoad = pane.loadOlder();

    pane.upsertItem(row(1000 + max));
    expect(pane.items).toHaveLength(ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS);
    expect(pane.items[0].id).toBe(readerAtHead ? 't1000' : `t${1000 + max + 1 - ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS}`);

    older.answer(makeTimelinePage([row(999)], { hasMoreOlder: true }));
    expect((await olderLoad).status).toBe(status);
    expect(pane.items.some((it) => it.id === 't999')).toBe(status === 'loaded');
  });

  // Jump to latest replaces the window. An older page started while it
  // loads would land on the window it replaces, and its start used to
  // refuse the jump.
  it('jump to latest holds both edges while it loads', async () => {
    const pane = await windowPane(rows(10, 3), { older: true, newer: true });
    const older = held();
    const tail = held();
    setBindingMock('ListItemsBeforeCursor', older.call);
    setBindingMock('ListThreadSliceAround', tail.call);

    const jump = pane.loadRecentTail();
    expect(pane.loadingOlder).toBe(true);
    expect(pane.loadingNewer).toBe(true);
    expect((await pane.loadOlder()).status).toBe('noop');
    expect(older.pending).toBe(0);

    tail.answer(makeTimelinePage(rows(40, 3), { hasMoreOlder: true }));
    expect(await jump).toBe(true);
    expect(pane.items.map((it) => it.id)).toEqual(['t40', 't41', 't42']);
    expect(pane.loadingOlder).toBe(false);
    expect(pane.loadingNewer).toBe(false);
  });

  it('jump to latest refuses an older page already out', async () => {
    const pane = await windowPane(rows(10, 3), { older: true, newer: true });
    const older = held();
    setBindingMock('ListItemsBeforeCursor', older.call);
    const olderLoad = pane.loadOlder();
    setBindingMock('ListThreadSliceAround', async () =>
      makeTimelinePage(rows(40, 3), { hasMoreOlder: true }));

    expect(await pane.loadRecentTail()).toBe(true);
    older.answer(makeTimelinePage([row(9)], { hasMoreOlder: true }));
    expect((await olderLoad).status).toBe('stale');
    expect(pane.items.map((it) => it.id)).toEqual(['t40', 't41', 't42']);
    expect(pane.loadingOlder).toBe(false);
  });
});

// The window owns its edges, so it owns whether the last page at an edge
// went anywhere (`olderStalled` / `newerStalled`), decided from what that
// page committed and cleared wherever the edge moves. Automatic paging
// skips a stalled edge (timelinePaging.test.ts).
describe('a stalled edge', () => {
  beforeEach(installThreadPaneTestEnv);

  const row = (turnIndex: number, itemIndex = 0) =>
    makeItem({ id: `t${turnIndex}.${itemIndex}`, threadId: 't', turnIndex, itemIndex });
  const rows = (from: number, count: number) => Array.from({ length: count }, (_, index) => row(from + index));
  const more = (older: boolean, newer: boolean, items: Item[]): PagedItems =>
    makeTimelinePage(items, { hasMoreOlder: older, hasMoreNewer: newer });
  const failing = async () => { throw new Error('page failed'); };
  function held() {
    const calls: { resolve: (page: PagedItems) => void; reject: (error: Error) => void }[] = [];
    const call = () => new Promise<PagedItems>((resolve, reject) => calls.push({ resolve, reject }));
    return { call, calls };
  }

  async function windowPane(initial: Item[], newer = true) {
    const pane = createThreadPane();
    setBindingMock('ListThreadSliceAround', async () => more(true, newer, initial));
    await pane.switchThread(makeThread({ id: 't' }));
    return pane;
  }

  const edges = {
    older: {
      binding: 'ListItemsBeforeCursor',
      load: (pane: ThreadPane) => pane.loadOlder(),
      stalled: (pane: ThreadPane) => pane.olderStalled,
      other: (pane: ThreadPane) => pane.newerStalled,
      moved: () => more(true, true, [row(9)]),
      unmoved: () => more(true, true, [row(10)]),
    },
    newer: {
      binding: 'ListItemsAfterCursor',
      load: (pane: ThreadPane) => pane.loadNewer(),
      stalled: (pane: ThreadPane) => pane.newerStalled,
      other: (pane: ThreadPane) => pane.olderStalled,
      moved: () => more(true, true, [row(13)]),
      unmoved: () => more(true, true, [row(12)]),
    },
  } as const;

  it.each(['older', 'newer'] as const)('an error stalls the %s edge, a retry that fails keeps it stalled, and a page that moves it clears it', async (name) => {
    const edge = edges[name];
    const pane = await windowPane(rows(10, 3));
    setBindingMock(edge.binding, failing);
    expect((await edge.load(pane)).status).toBe('error');
    expect(edge.stalled(pane)).toBe(true);
    expect(edge.other(pane)).toBe(false);

    // A load starting does not clear it.
    const retry = held();
    setBindingMock(edge.binding, retry.call);
    const out = edge.load(pane);
    expect(edge.stalled(pane)).toBe(true);
    retry.calls[0].reject(new Error('page failed again'));
    expect((await out).status).toBe('error');
    expect(edge.stalled(pane)).toBe(true);

    setBindingMock(edge.binding, async () => edge.moved());
    expect((await edge.load(pane)).status).toBe('loaded');
    expect(edge.stalled(pane)).toBe(false);
  });

  it.each(['older', 'newer'] as const)('a page that leaves the %s edge where it was stalls it', async (name) => {
    const edge = edges[name];
    const pane = await windowPane(rows(10, 3));
    setBindingMock(edge.binding, async () => edge.unmoved());
    expect((await edge.load(pane)).status).toBe('loaded');
    expect(edge.stalled(pane)).toBe(true);
  });

  // Regression: bug-report-20260616T143320Z. In a window that is one long
  // turn, paging older moves the item floor and never the turn floor; a
  // guard keyed on the turn index read that as no progress and latched
  // auto-load off.
  it('counts item-level movement within one turn as movement', async () => {
    const pane = await windowPane([row(57, 400), row(57, 401)]);
    setBindingMock('ListItemsBeforeCursor', async () => more(true, true, [row(57, 200), row(57, 399)]));
    expect((await pane.loadOlder()).status).toBe('loaded');
    expect(pane.oldestLoadedCursor).toMatchObject({ turnIndex: 57, itemIndex: 200 });
    expect(pane.olderStalled).toBe(false);
  });

  // A navigation to a row the window already shows refuses the pages out
  // and leaves the edges where they are: the stall stays as it was.
  it.each([true, false])('a refused page leaves the stall as it was (stalled before: %s)', async (stalledBefore) => {
    const pane = await windowPane(rows(10, 3));
    if (stalledBefore) {
      setBindingMock('ListItemsBeforeCursor', failing);
      await pane.loadOlder();
    }
    const retry = held();
    setBindingMock('ListItemsBeforeCursor', retry.call);
    const out = pane.loadOlder();
    expect(await pane.loadUntilItem('t11.0')).toBe('loaded');
    retry.calls[0].reject(new Error('page failed'));
    expect((await out).status).toBe('stale');
    expect(pane.olderStalled).toBe(stalledBefore);
  });

  it('a cut that drops a stalled edge clears it', async () => {
    const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
    const pane = await windowPane(rows(1000, max));
    // The reader is at the head, where the older page lands.
    pane.attachScrollController(stubScrollController({ visibleTimelineItemIds: () => new Set(['t1000.0']) }));
    setBindingMock('ListItemsAfterCursor', failing);
    await pane.loadNewer();
    expect(pane.newerStalled).toBe(true);

    setBindingMock('ListItemsBeforeCursor', async () => more(true, false, [row(999)]));
    expect((await pane.loadOlder()).status).toBe('loaded');
    expect(pane.newestLoadedCursor?.turnIndex).toBeLessThan(1000 + max - 1);
    expect(pane.newerStalled).toBe(false);
  });

  it('a streaming cut that drops a stalled head clears it', async () => {
    const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
    // At the live tail, where new rows land.
    const pane = await windowPane(rows(1000, max), false);
    setBindingMock('ListItemsBeforeCursor', failing);
    await pane.loadOlder();
    expect(pane.olderStalled).toBe(true);

    pane.upsertItem(row(1000 + max));
    expect(pane.oldestLoadedCursor?.turnIndex).toBeGreaterThan(1000);
    expect(pane.olderStalled).toBe(false);
  });

  // A replacement is a new window: no edge in it is the one a page went
  // nowhere from, even where its cursor is the same as before.
  it('a replacement clears both edges, also one that lands on the same cursor', async () => {
    const pane = await windowPane(rows(10, 3));
    setBindingMock('ListItemsBeforeCursor', failing);
    setBindingMock('ListItemsAfterCursor', failing);
    await pane.loadOlder();
    await pane.loadNewer();
    expect([pane.olderStalled, pane.newerStalled]).toEqual([true, true]);

    setBindingMock('ListThreadSliceAround', async () => more(true, false, rows(10, 3)));
    expect(await pane.loadRecentTail()).toBe(true);
    expect(pane.oldestLoadedCursor).toMatchObject({ turnIndex: 10, itemIndex: 0 });
    expect([pane.olderStalled, pane.newerStalled]).toEqual([false, false]);
  });

  // A revert rewrote the history past the window: the page that went
  // nowhere from the newer edge asked about history that no longer exists.
  it('a conversation revert clears both edges', async () => {
    const pane = await windowPane(rows(10, 3));
    setBindingMock('ListItemsBeforeCursor', failing);
    setBindingMock('ListItemsAfterCursor', failing);
    await pane.loadOlder();
    await pane.loadNewer();
    pane.removeRevertedItems(20, []);
    expect(pane.newestLoadedCursor).toMatchObject({ turnIndex: 12, itemIndex: 0 });
    expect([pane.olderStalled, pane.newerStalled]).toEqual([false, false]);
  });

  // To a thread opened fresh, and back to one the pane holds a snapshot of.
  it('a thread switch clears both edges', async () => {
    const pane = await windowPane(rows(10, 3));
    const stallBoth = async () => {
      setBindingMock('ListItemsBeforeCursor', failing);
      setBindingMock('ListItemsAfterCursor', failing);
      await pane.loadOlder();
      await pane.loadNewer();
      expect([pane.olderStalled, pane.newerStalled]).toEqual([true, true]);
    };
    await stallBoth();

    setBindingMock('ListThreadSliceAround', async (threadId: string) =>
      more(true, true, rows(10, 3).map(item => ({ ...item, threadId }))));
    await pane.switchThread(makeThread({ id: 'u' }));
    expect([pane.olderStalled, pane.newerStalled]).toEqual([false, false]);

    await stallBoth();
    await pane.switchThread(makeThread({ id: 't' }));
    expect(pane.paneErrorList).toEqual([]);
    expect(pane.items).toEqual(rows(10, 3));
    expect([pane.olderStalled, pane.newerStalled]).toEqual([false, false]);
  });
});

describe('activity-run tail growth after a jump', () => {
  beforeEach(installThreadPaneTestEnv);

  it('refuses a live member past a jump into the tail run and refreshes the run', async () => {
    // The window holds b..d of a run a..d; a jump to `a` leaves the pane
    // holding a alone, with b..d counted after it. A live `e` continues
    // the run past b..d, so it is refused and the run refreshes.
    const pane = createThreadPane();
    const member = (id: string, itemIndex: number) =>
      makeItem({ id, threadId: 't', turnIndex: 0, itemIndex, kind: 'tool_call', toolName: 'Bash', rev: 1 });
    const stub = (last: string, lastIndex: number, count: number, loadedFirst: string, loadedLast: string,
      before: number, after: number) => ({
      firstItemId: 'a', lastItemId: last, memberCount: count,
      firstTurnIndex: 0, firstItemIndex: 1, lastTurnIndex: 0, lastItemIndex: lastIndex,
      loadedFirstItemId: loadedFirst, loadedLastItemId: loadedLast,
      unshippedBefore: before, unshippedAfter: after, unshippedDigest: '0000000000000000',
      unshippedGroups: [], unshippedPairedLaunchIds: [], shippedSupersededLaunchIds: [],
      unshippedFailed: false, runningBefore: null, runningAfter: null,
    });
    setBindingMock('ListThreadSliceAround', async () => ({
      items: [
        makeItem({ id: 'p0', threadId: 't', turnIndex: 0, itemIndex: 0, kind: 'assistant_text' }),
        member('b', 2), member('c', 3), member('d', 4),
      ],
      oldestTurnIndex: 0, newestTurnIndex: 0,
      hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
      runs: [stub('d', 4, 4, 'b', 'd', 1, 0)],
    }));
    setBindingMock('GetThreadItem', async () => member('a', 1));
    const members = vi.fn(async (_threadId: unknown, request: unknown) => {
      const req = request as { direction: string; limit: number };
      if (req.direction === 'around') return { items: [member('a', 1)], stub: stub('d', 4, 4, 'a', 'a', 0, 3) };
      return { items: [], stub: stub('e', 5, 5, 'a', 'a', 0, 4) };
    });
    setBindingMock('ListActivityRunMembers', members);
    await pane.switchThread(makeThread({ id: 't' }));
    expect(await pane.loadUntilItem('a')).toBe('loaded');
    expect(pane.items.map((it) => it.id)).toEqual(['p0', 'a']);

    pane.applyProviderItemUpserts([member('e', 5)]);
    expect(pane.items.map((it) => it.id)).toEqual(['p0', 'a']);
    await vi.waitFor(() => expect(members).toHaveBeenCalledTimes(2), { timeout: 3000 });
    expect(members.mock.calls[1]?.[1]).toMatchObject({ limit: 0, loadedFirstItemId: 'a', loadedLastItemId: 'a' });
    await new Promise(resolve => setTimeout(resolve, 0));
    expect(pane.items.map((it) => it.id)).toEqual(['p0', 'a']);

    // Prose past the run appends and ends it.
    pane.applyProviderItemUpserts([
      makeItem({ id: 'reply', threadId: 't', turnIndex: 0, itemIndex: 6, kind: 'assistant_text' }),
    ]);
    expect(pane.items.map((it) => it.id)).toEqual(['p0', 'a', 'reply']);
  });

  it('reverts collapsed 1-shipped runs cleanly and reloads surviving tail when a partial window empties', async () => {
    const pane = createThreadPane();
    const oneShippedStub = (first: string, last: string, turn: number, firstIdx: number, lastIdx: number) => ({
      firstItemId: first, lastItemId: last, memberCount: 3,
      firstTurnIndex: turn, firstItemIndex: firstIdx, lastTurnIndex: turn, lastItemIndex: lastIdx,
      loadedFirstItemId: last, loadedLastItemId: last,
      unshippedBefore: 2, unshippedAfter: 0, unshippedDigest: '0000000000000000',
      unshippedGroups: [{ kind: 'tool_call', toolName: 'Bash', mcp: '', rows: 2 }],
      unshippedPairedLaunchIds: [], shippedSupersededLaunchIds: [],
      unshippedFailed: false, runningBefore: null, runningAfter: null,
    });

    // 1. Revert a turn containing a collapsed 1-shipped run -> drops run and item.
    setBindingMock('ListThreadSliceAround', async () => ({
      items: [
        makeItem({ id: 'u0', threadId: 't-rev', turnIndex: 0, itemIndex: 0, kind: 'user_text' }),
        makeItem({ id: 'r1_last', threadId: 't-rev', turnIndex: 1, itemIndex: 3, kind: 'tool_call', toolName: 'Bash' }),
      ],
      oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'u0' },
      newestCursor: { turnIndex: 1, itemIndex: 3, itemId: 'r1_last' },
      oldestTurnIndex: 0, newestTurnIndex: 1,
      hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
      runs: [oneShippedStub('r1_first', 'r1_last', 1, 1, 3)],
    }));
    await pane.switchThread(makeThread({ id: 't-rev' }));
    expect(pane.activityRuns.snapshotStubs()?.map((r) => r.firstItemId)).toEqual(['r1_first']);
    pane.removeRevertedItems(1, []);
    expect(pane.activityRuns.snapshotStubs()).toEqual([]);
    expect(pane.items.map((it) => it.id)).toEqual(['u0']);

    // Reverting turn 0 on a thread with hasMoreOlder=false clears everything to empty without reloading.
    const emptyReloadSpy = setBindingMock('ListThreadSliceAround', async () => {
      throw new Error('must not reload when thread is truly empty');
    });
    pane.removeRevertedItems(0, []);
    expect(pane.items).toEqual([]);
    expect(pane.activityRuns.snapshotStubs()).toEqual([]);
    expect(pane.oldestLoadedCursor).toBeNull();
    expect(pane.newestLoadedCursor).toBeNull();
    expect(emptyReloadSpy).not.toHaveBeenCalled();

    // Reverting the entire loaded tail when older turns survive (hasMoreOlder=true)
    // reloads the surviving tail through ListThreadSliceAround instead of stranding empty.
    const survivingOlder = [makeItem({ id: 'u-old', threadId: 't-partial-rev', turnIndex: 1, itemIndex: 0, kind: 'user_text' })];
    let sliceCalls = 0;
    setBindingMock('ListThreadSliceAround', async () => {
      sliceCalls += 1;
      if (sliceCalls === 1) {
        return {
          items: [
            makeItem({ id: 'r5_last', threadId: 't-partial-rev', turnIndex: 5, itemIndex: 9, kind: 'tool_call', toolName: 'Bash' }),
            makeItem({ id: 'a-tail', threadId: 't-partial-rev', turnIndex: 5, itemIndex: 10, kind: 'assistant_text' }),
          ],
          oldestCursor: { turnIndex: 5, itemIndex: 0, itemId: 'r5_first' },
          newestCursor: { turnIndex: 5, itemIndex: 10, itemId: 'a-tail' },
          oldestTurnIndex: 5, newestTurnIndex: 5,
          hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
          runs: [oneShippedStub('r5_first', 'r5_last', 5, 0, 9)],
        };
      }
      return {
        items: survivingOlder,
        oldestCursor: { turnIndex: 1, itemIndex: 0, itemId: 'u-old' },
        newestCursor: { turnIndex: 1, itemIndex: 0, itemId: 'u-old' },
        oldestTurnIndex: 1, newestTurnIndex: 1,
        hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
        runs: [],
      };
    });
    await pane.switchThread(makeThread({ id: 't-partial-rev' }));
    expect(pane.hasMoreHistory).toBe(true);
    pane.removeRevertedItems(5, []);
    await vi.waitFor(() => expect(pane.items.map((it) => it.id)).toEqual(['u-old']));
    expect(sliceCalls).toBe(2);
    expect(pane.hasMoreHistory).toBe(false);
    pane.clear();
  });

  it('keeps older history reachable and preserves replacement/live rows when edit-and-resend empties a partial tail', async () => {
    const { applyUserMessageReverted } = await import('./eventsMessageRevert');
    const { buildPane } = await import('../../test/helpers/chat');
    const threadId = 't-edit-resend-cut';
    const pane = await buildPane(makeThread({ id: 't-seed' }));
    try {
      // Case A: tail recovery rejects after edit-and-resend empties a partial tail;
      // replacement must seed oldestLoadedCursor so loadOlder() still recovers earlier turns.
      let releaseTailA!: (rejectWith: Error) => void;
      let sliceCallsA = 0;
      setBindingMock('ListThreadSliceAround', async () => {
        sliceCallsA += 1;
        if (sliceCallsA === 1) {
          return {
            items: [makeItem({ id: 'tail-u5', threadId, turnIndex: 5, itemIndex: 0, kind: 'user_text' })],
            oldestCursor: { turnIndex: 5, itemIndex: 0, itemId: 'tail-u5' },
            newestCursor: { turnIndex: 5, itemIndex: 0, itemId: 'tail-u5' },
            oldestTurnIndex: 5, newestTurnIndex: 5,
            hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
            runs: [],
          };
        }
        return new Promise((_res, rej) => { releaseTailA = rej; });
      });
      await pane.switchThread(makeThread({ id: threadId }));
      const replacementA = makeItem({ id: 'repl-u5', threadId, turnIndex: 5, itemIndex: 0, kind: 'user_text', summary: 'edited prompt' });
      applyUserMessageReverted({
        threadId,
        userItemId: 'tail-u5',
        turnIndex: 5,
        keptAnchorTurnItemIds: [],
        replacement: replacementA,
        historyRev: 10,
      } as never);
      await vi.waitFor(() => expect(releaseTailA).toBeTypeOf('function'));
      releaseTailA(new Error('offline'));
      await Promise.resolve();
      await tick();

      // Replacement established a usable floor even though hasMoreHistory is true and recovery failed.
      expect(pane.items.map((it) => it.id)).toEqual(['repl-u5']);
      expect(pane.oldestLoadedCursor?.itemId).toBe('repl-u5');
      expect(pane.hasMoreHistory).toBe(true);
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [makeItem({ id: 'older-u1', threadId, turnIndex: 1, itemIndex: 0, kind: 'user_text' })],
        oldestCursor: { turnIndex: 1, itemIndex: 0, itemId: 'older-u1' },
        newestCursor: { turnIndex: 1, itemIndex: 0, itemId: 'older-u1' },
        oldestTurnIndex: 1, newestTurnIndex: 1,
        hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
        runs: [],
      }));
      expect((await pane.loadOlder()).status).toBe('loaded');
      expect(pane.items.map((it) => it.id)).toEqual(['older-u1', 'repl-u5']);

      // Case B: tail recovery resolves late AFTER replacement + newer streaming provider output landed;
      // onMissedLiveTail schedules an authoritative refresh so neither replacement nor newer output is lost.
      let releaseTailB!: (val: unknown) => void;
      let sliceCallsB = 0;
      const threadIdB = 't-edit-resend-late';
      const oldB4 = makeItem({ id: 'old-b4', threadId: threadIdB, turnIndex: 4, itemIndex: 0, kind: 'assistant_text' });
      const replacementB = makeItem({ id: 'repl-b5', threadId: threadIdB, turnIndex: 5, itemIndex: 0, kind: 'user_text', summary: 'edited B' });
      const liveAssistant = makeItem({ id: 'live-a5', threadId: threadIdB, turnIndex: 5, itemIndex: 1, kind: 'assistant_text', status: 'streaming', summary: 'streaming reply' });
      setBindingMock('ListThreadSliceAround', async () => {
        sliceCallsB += 1;
        if (sliceCallsB === 1) {
          return {
            items: [makeItem({ id: 'tail-b5', threadId: threadIdB, turnIndex: 5, itemIndex: 0, kind: 'user_text' })],
            oldestCursor: { turnIndex: 5, itemIndex: 0, itemId: 'tail-b5' },
            newestCursor: { turnIndex: 5, itemIndex: 0, itemId: 'tail-b5' },
            oldestTurnIndex: 5, newestTurnIndex: 5,
            hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
            runs: [],
          };
        }
        if (sliceCallsB === 2) {
          return new Promise((res) => { releaseTailB = res; });
        }
        return makeTimelinePage([oldB4, replacementB, liveAssistant], { hasMoreOlder: false, hasMoreNewer: false });
      });
      await pane.switchThread(makeThread({ id: threadIdB }));
      applyUserMessageReverted({
        threadId: threadIdB,
        userItemId: 'tail-b5',
        turnIndex: 5,
        keptAnchorTurnItemIds: [],
        replacement: replacementB,
        historyRev: 20,
      } as never);
      await vi.waitFor(() => expect(releaseTailB).toBeTypeOf('function'));
      pane.applyProviderItemUpserts([liveAssistant]);
      // Stale tail recovery returns turns 1..4 without repl-b5 or live-a5.
      releaseTailB(makeTimelinePage([oldB4], { hasMoreOlder: false, hasMoreNewer: false }));
      await vi.waitFor(() => expect(pane.items.map((it) => it.id)).toEqual(['old-b4', 'repl-b5', 'live-a5']));
      expect(pane.newestLoadedCursor?.itemId).toBe('live-a5');
      expect(pane.activityRuns.loadedItems(pane.items).map((it) => it.id)).toEqual(['old-b4', 'repl-b5', 'live-a5']);
    } finally {
      pane?.clear();
    }
  });

  it('triggers authoritative catch-up when live messages race Jump to Latest or final loadNewer, without refreshing a newly switched thread', async () => {
    const threadId = 't-latest-race';
    const pane = createThreadPane();
    const rowA = makeItem({ id: 'a', threadId, turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', status: 'running', rev: 1 });
    const rowC = makeItem({ id: 'c', threadId, turnIndex: 5, itemIndex: 0, kind: 'assistant_text', status: 'completed', summary: 'reply c', rev: 5 });
    const rowD = makeItem({ id: 'd', threadId, turnIndex: 5, itemIndex: 1, kind: 'assistant_text', status: 'completed', summary: 'reply d', rev: 6 });

    // 1. Clicking Latest while scrolled up on a slow link and a new message D arrives past ceiling:
    // Latest keeps hasMoreNewer=true and catches up via loadNewer() delivering [c, d].
    let resolveLatest!: (val: unknown) => void;
    let sliceCount = 0;
    setBindingMock('ListThreadSliceAround', async () => {
      sliceCount += 1;
      if (sliceCount === 1) return makeTimelinePage([rowA], { hasMoreOlder: false, hasMoreNewer: true });
      return new Promise((r) => { resolveLatest = r; });
    });
    const afterCatchup = setBindingMock('ListItemsAfterCursor', async () =>
      makeTimelinePage([rowD], { hasMoreOlder: false, hasMoreNewer: false }),
    );

    await pane.switchThread(makeThread({ id: threadId }));
    expect(pane.hasMoreNewer).toBe(true);
    const latestPromise = pane.loadRecentTail();
    await vi.waitFor(() => expect(resolveLatest).toBeTypeOf('function'));
    pane.applyProviderItemUpserts([rowD]);
    resolveLatest(makeTimelinePage([rowC], { hasMoreOlder: true, hasMoreNewer: false }));
    expect(await latestPromise).toBe(true);
    expect(afterCatchup).toHaveBeenCalledOnce();
    expect(pane.items.map((it) => it.id)).toEqual(['c', 'd']);
    expect(pane.newestLoadedCursor?.itemId).toBe('d');
    expect(pane.hasMoreNewer).toBe(false);

    // 2. Mirror for final loadNewer: a refused row beyond ceiling keeps hasMoreNewer=true,
    // while an update to an already-held row does not leave hasMoreNewer stuck true.
    const threadId2 = 't-newer-race';
    const rowE = makeItem({ id: 'e', threadId: threadId2, turnIndex: 2, itemIndex: 0, kind: 'assistant_text', rev: 2 });
    const rowF = makeItem({ id: 'f', threadId: threadId2, turnIndex: 2, itemIndex: 1, kind: 'assistant_text', rev: 3 });
    setBindingMock('ListThreadSliceAround', async () => makeTimelinePage([
      makeItem({ id: 'a2', threadId: threadId2, turnIndex: 0, itemIndex: 0, kind: 'assistant_text', rev: 1 }),
    ], { hasMoreOlder: false, hasMoreNewer: true }));
    let resolveNewer!: (val: unknown) => void;
    setBindingMock('ListItemsAfterCursor', () => new Promise((r) => { resolveNewer = r; }));
    await pane.switchThread(makeThread({ id: threadId2 }));
    const newerPromise = pane.loadNewer();
    await vi.waitFor(() => expect(resolveNewer).toBeTypeOf('function'));
    pane.applyProviderItemUpserts([rowF]);
    resolveNewer(makeTimelinePage([rowE], { hasMoreOlder: false, hasMoreNewer: false }));
    await newerPromise;
    expect(pane.hasMoreNewer).toBe(true);

    const threadId3 = 't-newer-held-only';
    const heldTool = makeItem({ id: 'h0', threadId: threadId3, turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', status: 'running', rev: 1 });
    const heldToolDone = makeItem({ id: 'h0', threadId: threadId3, turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', status: 'completed', rev: 2 });
    const tailRow = makeItem({ id: 'h1', threadId: threadId3, turnIndex: 1, itemIndex: 0, kind: 'assistant_text', status: 'completed', rev: 3 });
    setBindingMock('ListThreadSliceAround', async () => makeTimelinePage([heldTool], { hasMoreOlder: false, hasMoreNewer: true }));
    let resolveNewer3!: (val: unknown) => void;
    setBindingMock('ListItemsAfterCursor', () => new Promise((r) => { resolveNewer3 = r; }));
    await pane.switchThread(makeThread({ id: threadId3 }));
    const newerPromise3 = pane.loadNewer();
    await vi.waitFor(() => expect(resolveNewer3).toBeTypeOf('function'));
    pane.applyProviderItemUpserts([heldToolDone]);
    resolveNewer3(makeTimelinePage([tailRow], { hasMoreOlder: false, hasMoreNewer: false }));
    await newerPromise3;
    expect(pane.hasMoreNewer).toBe(false);
    expect(pane.items.map((it) => it.id)).toEqual(['h0', 'h1']);

    // 3. Switching to thread B while A's Latest is in flight returns false and triggers zero extra reads on B.
    const threadA = 't-stale-latest-a';
    const threadB = 't-stale-latest-b';
    const a0 = makeItem({ id: 'a0', threadId: threadA, turnIndex: 0, itemIndex: 0, kind: 'assistant_text', rev: 1 });
    const aC = makeItem({ id: 'ac', threadId: threadA, turnIndex: 5, itemIndex: 0, kind: 'assistant_text', rev: 5 });
    const aD = makeItem({ id: 'ad', threadId: threadA, turnIndex: 5, itemIndex: 1, kind: 'assistant_text', rev: 6 });
    const b0 = makeItem({ id: 'b0', threadId: threadB, turnIndex: 0, itemIndex: 0, kind: 'assistant_text', rev: 1 });
    let resolveLatestA!: (val: unknown) => void;
    let aSlices = 0;
    let bSliceReads = 0;
    setBindingMock('ListThreadSliceAround', (tid: string) => {
      if (tid === threadB) {
        bSliceReads += 1;
        return Promise.resolve(makeTimelinePage([b0], { hasMoreOlder: false, hasMoreNewer: false }));
      }
      aSlices += 1;
      if (aSlices === 1) return Promise.resolve(makeTimelinePage([a0], { hasMoreOlder: false, hasMoreNewer: true }));
      return new Promise((r) => { resolveLatestA = r; });
    });
    await pane.switchThread(makeThread({ id: threadA }));
    const latestA = pane.loadRecentTail();
    await vi.waitFor(() => expect(resolveLatestA).toBeTypeOf('function'));
    pane.applyProviderItemUpserts([aD]);
    await pane.switchThread(makeThread({ id: threadB }));
    const bSlicesAfterSwitch = bSliceReads;
    resolveLatestA(makeTimelinePage([aC], { hasMoreOlder: true, hasMoreNewer: false }));
    expect(await latestA).toBe(false);
    await tick();
    await flushMicrotasks();
    expect(bSliceReads).toBe(bSlicesAfterSwitch);
    expect(pane.thread?.id).toBe(threadB);
    expect(pane.items.map((it) => it.id)).toEqual(['b0']);
    pane.clear();
  });

  it('recovers cleanly when a split revert cuts the only shipped member of a collapsed run, exposing reachable retry flags with or without surviving rows', async () => {
    const { ActivityRunStub } = await import('../../../bindings/agent-overflow/internal/store/models');
    const threadId = 't-split-revert-run';
    const pane = createThreadPane();
    const p0 = makeItem({ id: 'p0', threadId, turnIndex: 0, itemIndex: 0, kind: 'assistant_text', summary: 'before', rev: 1 });
    const r0 = makeItem({ id: 'r0', threadId, turnIndex: 0, itemIndex: 1, kind: 'tool_call', toolName: 'Bash', rev: 2 });
    const r2 = makeItem({ id: 'r2', threadId, turnIndex: 0, itemIndex: 3, kind: 'tool_call', toolName: 'Bash', rev: 4 });
    const p3 = makeItem({ id: 'p3', threadId, turnIndex: 0, itemIndex: 4, kind: 'assistant_text', summary: 'after', rev: 5 });
    const collapsedStub = new ActivityRunStub({
      firstItemId: 'r0',
      lastItemId: 'r2',
      firstTurnIndex: 0,
      firstItemIndex: 1,
      lastTurnIndex: 0,
      lastItemIndex: 3,
      memberCount: 3,
      loadedFirstItemId: 'r2',
      loadedLastItemId: 'r2',
      unshippedBefore: 2,
      unshippedAfter: 0,
      unshippedDigest: '0000000000000001',
      unshippedGroups: [{ kind: 'tool_call', toolName: 'Bash', mcp: '', rows: 2 }],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
    });

    let sliceCall = 0;
    let rejectRecovery!: (err: Error) => void;
    setBindingMock('ListThreadSliceAround', async () => {
      sliceCall += 1;
      if (sliceCall === 1) {
        return makeTimelinePage([p0, r2, p3], { runs: [collapsedStub] });
      }
      if (sliceCall === 2) {
        return new Promise((_res, rej) => { rejectRecovery = rej; });
      }
      return makeTimelinePage([p0, r0], { runs: [] });
    });

    await pane.switchThread(makeThread({ id: threadId }));
    expect(pane.items.map((it) => it.id)).toEqual(['p0', 'r2', 'p3']);

    // Case A: p0 survives while r0 sits unshipped AFTER p0. Failed recovery MUST set hasMoreNewer=true
    // so both "Load newer" (ListItemsAfterCursor(p0)) and "Jump to bottom" (loadRecentTail) recover r0.
    const toastsBefore = getToasts().length;
    pane.removeRevertedItems(0, ['p0', 'r0']);
    await vi.waitFor(() => expect(rejectRecovery).toBeTypeOf('function'));
    rejectRecovery(new Error('network blip'));
    await vi.waitFor(() => expect(getToasts().length).toBeGreaterThan(toastsBefore));
    expect(pane.hasMoreNewer).toBe(true);
    expect(pane.newestLoadedCursor?.itemId).toBe('p0');

    setBindingMock('ListItemsAfterCursor', async () => makeTimelinePage([r0], { hasMoreOlder: false, hasMoreNewer: false }));
    expect((await pane.loadNewer()).status).toBe('loaded');
    expect(pane.items.map((it) => it.id)).toEqual(['p0', 'r0']);
    expect(pane.hasMoreNewer).toBe(false);

    // Case B: NO shipped row survives (r2 cut, r0 unshipped survives, previously complete history hasMoreHistory=false).
    // Failed recovery MUST set hasMoreHistory=true so the empty-window Retry control shows.
    const threadIdEmpty = 't-split-revert-empty';
    const r0b = makeItem({ id: 'r0b', threadId: threadIdEmpty, turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', rev: 1 });
    const r2b = makeItem({ id: 'r2b', threadId: threadIdEmpty, turnIndex: 0, itemIndex: 2, kind: 'tool_call', toolName: 'Bash', rev: 3 });
    const emptyStub = new ActivityRunStub({
      ...collapsedStub,
      firstItemId: 'r0b', lastItemId: 'r2b', firstItemIndex: 0, lastItemIndex: 2,
      loadedFirstItemId: 'r2b', loadedLastItemId: 'r2b',
    });
    let emptySlice = 0;
    let rejectEmpty!: (err: Error) => void;
    setBindingMock('ListThreadSliceAround', async () => {
      emptySlice += 1;
      if (emptySlice === 1) return makeTimelinePage([r2b], { runs: [emptyStub], hasMoreOlder: false, hasMoreNewer: false });
      if (emptySlice === 2) return new Promise((_res, rej) => { rejectEmpty = rej; });
      return makeTimelinePage([r0b], { runs: [], hasMoreOlder: false, hasMoreNewer: false });
    });
    await pane.switchThread(makeThread({ id: threadIdEmpty }));
    expect(pane.hasMoreHistory).toBe(false);
    pane.removeRevertedItems(0, ['r0b']);
    await vi.waitFor(() => expect(rejectEmpty).toBeTypeOf('function'));
    rejectEmpty(new Error('offline'));
    await Promise.resolve();
    await tick();
    expect(pane.items).toEqual([]);
    expect(pane.hasMoreHistory).toBe(true);
    expect(await pane.loadRecentTail()).toBe(true);
    expect(pane.items.map((it) => it.id)).toEqual(['r0b']);
    expect(pane.hasMoreHistory).toBe(false);
    pane.clear();
  });

  it('snaps older-page retention cuts outward past a trailing suppressed bell so the visible command and cursor stay aligned', async () => {
    const threadId = 't-bell-cut';
    const pane = createThreadPane();
    // 1000 initial rows where index 820 is a visible completed Bash command and index 821 is its suppressed bell.
    const initial: Item[] = [];
    for (let i = 0; i < 1000; i += 1) {
      if (i === 820) {
        initial.push(makeItem({
          id: 'cmd-820', threadId, turnIndex: 820, itemIndex: 0, kind: 'tool_call', toolName: 'Bash',
          status: 'completed', meta: JSON.stringify({ task_id: 'task-820' }), rev: 1,
        }));
      } else if (i === 821) {
        initial.push(makeItem({
          id: 'bell-821', threadId, turnIndex: 820, itemIndex: 1, kind: 'notification', toolName: 'task_notification',
          status: 'completed', meta: JSON.stringify({ task_id: 'task-820' }), rev: 1,
        }));
      } else {
        initial.push(makeItem({
          id: `m-${i}`, threadId, turnIndex: i, itemIndex: 0, kind: 'assistant_text', rev: 1,
        }));
      }
    }
    setBindingMock('ListThreadSliceAround', async () => ({
      items: initial,
      oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'm-0' },
      newestCursor: { turnIndex: 999, itemIndex: 0, itemId: 'm-999' },
      oldestTurnIndex: 0, newestTurnIndex: 999,
      hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
      runs: [],
    }));
    await pane.switchThread(makeThread({ id: threadId }));

    // Reader is scrolled to prose + cmd-820 (its suppressed bell-821 is NOT in visibleTimelineItemIds).
    pane.attachScrollController(stubScrollController({
      visibleTimelineItemIds: () => new Set(['m-818', 'm-819', 'cmd-820']),
    }));

    // Older page pushes total past ACTIVE_TIMELINE_WINDOW_MAX_ITEMS (1200) -> trims the newer end right after cmd-820.
    const older = Array.from({ length: 400 }, (_, i) =>
      makeItem({ id: `pre-${i}`, threadId, turnIndex: -400 + i, itemIndex: 0, kind: 'assistant_text', rev: 1 }),
    );
    setBindingMock('ListItemsBeforeCursor', async () => ({
      items: older,
      oldestCursor: { turnIndex: -400, itemIndex: 0, itemId: 'pre-0' },
      newestCursor: { turnIndex: -1, itemIndex: 0, itemId: 'pre-399' },
      oldestTurnIndex: -400, newestTurnIndex: -1,
      hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
      runs: [],
    }));
    await pane.loadOlder();

    // Outward snap MUST retain both cmd-820 and its same-run bell-821, and newestLoadedCursor MUST match items.at(-1)!
    expect(pane.items.some((it) => it.id === 'cmd-820')).toBe(true);
    expect(pane.items.some((it) => it.id === 'bell-821')).toBe(true);
    expect(pane.newestLoadedCursor?.itemId).toBe(pane.items.at(-1)?.id);
    expect(pane.hasMoreNewer).toBe(true);
    pane.clear();
  });

  it('preserves a scrolled-up viewport and exposes newer history on 200->201 gap recovery without evicting row 0', async () => {
    const threadId = 't-gap-scrolled-up';
    const pane = createThreadPane();
    const rows200 = Array.from({ length: 200 }, (_, i) =>
      makeItem({ id: `row-${i}`, threadId, turnIndex: i, itemIndex: 0, kind: 'assistant_text', rev: 1 }),
    );
    const row200 = makeItem({ id: 'row-200', threadId, turnIndex: 200, itemIndex: 0, kind: 'assistant_text', rev: 2 });
    const sliceCalls: Array<string> = [];
    let afterGap = false;
    setBindingMock('ListThreadSliceAround', async (_tid: string, anchor: string) => {
      sliceCalls.push(anchor);
      if (!afterGap) {
        return {
          items: rows200,
          oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'row-0' },
          newestCursor: { turnIndex: 199, itemIndex: 0, itemId: 'row-199' },
          oldestTurnIndex: 0, newestTurnIndex: 199,
          hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
          runs: [],
        };
      }
      // Anchored on row-0 returns 0..199 with hasMoreNewer=true (row-200 lies past it).
      if (anchor === 'row-0') {
        return {
          items: rows200,
          oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'row-0' },
          newestCursor: { turnIndex: 199, itemIndex: 0, itemId: 'row-199' },
          oldestTurnIndex: 0, newestTurnIndex: 199,
          hasMore: false, hasMoreOlder: false, hasMoreNewer: true,
          runs: [],
        };
      }
      // Unanchored tail would drop row-0!
      return {
        items: [...rows200.slice(1), row200],
        oldestCursor: { turnIndex: 1, itemIndex: 0, itemId: 'row-1' },
        newestCursor: { turnIndex: 200, itemIndex: 0, itemId: 'row-200' },
        oldestTurnIndex: 1, newestTurnIndex: 200,
        hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
        runs: [],
      };
    });
    const beforeSpy = setBindingMock('ListItemsBeforeCursor', async () => {
      throw new Error('anchored slice already covers row-0');
    });
    await pane.switchThread(makeThread({ id: threadId }));
    // Reader is scrolled up viewing row-0 while hasMoreNewer is still false.
    pane.attachScrollController(stubScrollController({
      visibleTimelineItemIds: () => new Set(['row-0', 'row-1']),
    }));
    afterGap = true;
    sliceCalls.length = 0;

    await pane.refreshFromBackend(true);
    expect(sliceCalls).toEqual(['row-0']);
    expect(beforeSpy).not.toHaveBeenCalled();
    expect(pane.items[0].id).toBe('row-0');
    expect(pane.hasMoreNewer).toBe(true);
    pane.clear();
  });

  it('bounds gap recovery to one RPC when a cold collapsed page already covers the captured floor', async () => {
    const threadId = 't-gap-single-rpc';
    const pane = createThreadPane();
    const coldRows = Array.from({ length: 25 }, (_, i) =>
      makeItem({ id: `cold-${788 + i}`, threadId, turnIndex: 788 + i, itemIndex: 0, kind: 'assistant_text', rev: 1 }),
    );
    const coldPage = {
      items: coldRows,
      oldestCursor: { turnIndex: 788, itemIndex: 0, itemId: 'cold-788' },
      newestCursor: { turnIndex: 812, itemIndex: 0, itemId: 'cold-812' },
      oldestTurnIndex: 788, newestTurnIndex: 812,
      hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
      runs: [],
    };
    const sliceSpy = setBindingMock('ListThreadSliceAround', async () => coldPage);
    const beforeSpy = setBindingMock('ListItemsBeforeCursor', async () => {
      throw new Error('gap recovery should stop at the captured floor without walking 800 rows');
    });
    await pane.switchThread(makeThread({ id: threadId }));
    sliceSpy.mockClear();

    await pane.refreshFromBackend(true);
    expect(sliceSpy).toHaveBeenCalledOnce();
    expect(beforeSpy).not.toHaveBeenCalled();
    expect(pane.items.map((it) => it.id)).toEqual(coldRows.map((it) => it.id));
    pane.clear();
  });
});
