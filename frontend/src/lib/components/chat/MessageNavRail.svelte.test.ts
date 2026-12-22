// Wiring-level coverage for the nav rail component: baseline ticks
// arrive over the binding and render for unloaded history, the strip
// click routes to onJumpToItem with a real tick id, hover raises the
// preview card (locally for loaded ticks, over the RPC for unloaded
// ones), and the visibility gate holds. The pointer→index and merge
// math is covered in messageNavRail.test.ts, and the clipped-strip
// slide + arrow visibility in messageNavRailSync.test.ts. Arrow
// routing is untested here on purpose: arrows render only for an
// overflowing rail, and happy-dom's ResizeObserver never delivers a
// height.
import { describe, expect, it, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { makeThread } from '../../../test/helpers/chat';
import type { Item } from '../../types/models';
import type { TimelineNode } from '../../utils/subagentGrouping';
import { createThreadPane, type ThreadPane } from '../../stores/thread.svelte';
import { getToasts } from '../../stores/toast.svelte';
import MessageNavRail from './MessageNavRail.svelte';
import {
  NAV_RAIL_TICK_LEFT_PX,
  TICK_FULL_WIDTH_PX,
  TICK_REST_WIDTH_PX,
  type CompactNavTicksPayload,
} from './messageNavRail';

function item(partial: Partial<Item>): Item {
  return {
    id: 'i',
    threadId: 't',
    turnIndex: 0,
    itemIndex: 0,
    kind: 'user_text',
    role: 'user',
    status: 'completed',
    summary: '',
    createdAt: 0,
    updatedAt: 0,
    ...partial,
  } as Item;
}

function leaf(partial: Partial<Item>): TimelineNode {
  return { kind: 'leaf', item: item(partial) } as TimelineNode;
}

function makePane(overrides: Partial<ThreadPane> = {}): ThreadPane {
  const pane = {
    threadId: 't1',
    switchGeneration: 0,
    historyRevision: 0,
    hasMoreHistory: false,
    hasMoreNewer: false,
    items: [] as Item[],
    getItemById: (id: string) => pane.items.find((it) => it.id === id),
    ...overrides,
  } as unknown as ThreadPane;
  return pane;
}

const threeMessageNodes: TimelineNode[] = [
  leaf({ id: 'u1', summary: 'first ask', turnIndex: 0 }),
  leaf({ id: 'a1', kind: 'assistant_text', role: 'assistant', summary: 'reply one', turnIndex: 0, itemIndex: 1 }),
  leaf({ id: 'u2', summary: 'second ask', turnIndex: 1 }),
  leaf({ id: 'u3', summary: 'third ask', turnIndex: 2 }),
];

function compactFrom(ticks: { id: string; turnIndex: number; itemIndex: number }[]): CompactNavTicksPayload {
  const runs: number[] = [];
  for (const t of ticks) runs.push(t.turnIndex, t.itemIndex, 1);
  return {
    runs,
    firstItemId: ticks[0]?.id ?? '',
    lastItemId: ticks[ticks.length - 1]?.id ?? '',
  };
}

function renderRail(
  props: Record<string, unknown> = {},
  baseline: { id: string; turnIndex: number; itemIndex: number }[] | CompactNavTicksPayload = [],
) {
  const payload = Array.isArray(baseline) ? compactFrom(baseline) : baseline;
  setBindingMock('GetTimelineNavTicks', async () => payload);
  const onJumpToItem = vi.fn();
  const utils = render(MessageNavRail, {
    props: {
      pane: makePane(),
      nodes: threeMessageNodes,
      getListRef: () => undefined,
      onJumpToItem,
      ...props,
    },
  });
  return { ...utils, onJumpToItem };
}

describe('MessageNavRail', () => {
  it('hides entirely for a lone fully-loaded message', () => {
    const { queryByTestId } = renderRail({ nodes: [leaf({ id: 'u1', summary: 'only' })] });
    expect(queryByTestId('message-nav-rail')).toBeNull();
  });

  it('renders a tick per reader-authored user message, each resting with its width in its box and no inline transform', () => {
    const { getByTestId } = renderRail({ pane: makePane(), nodes: threeMessageNodes });
    // 3 user messages → 3 ticks (the current flag is the marker attribute).
    const ticks = getByTestId('message-nav-rail').querySelectorAll<HTMLElement>('[data-current]');
    expect(ticks.length).toBe(3);
    for (const el of ticks) {
      expect(el.style.transform).toBe('');
      expect(el.style.width).toBe(`${TICK_REST_WIDTH_PX}px`);
    }
  });

  it('acquires through the resting tick width, then keeps the full fisheye width active', async () => {
    const { getByTestId } = renderRail();
    const strip = getByTestId('nav-rail-strip');

    expect(strip.style.left).toBe(`${NAV_RAIL_TICK_LEFT_PX}px`);
    expect(strip.style.width).toBe(`${TICK_REST_WIDTH_PX}px`);

    await fireEvent.mouseMove(strip);
    expect(strip.style.width).toBe(`${TICK_FULL_WIDTH_PX}px`);

    await fireEvent.mouseLeave(strip);
    expect(strip.style.width).toBe(`${TICK_REST_WIDTH_PX}px`);
  });

  it('renders baseline ticks for unloaded history, spliced under the window', async () => {
    // Two unloaded older messages + one loaded window message.
    const baseline = [
      { id: 'old1', turnIndex: 0, itemIndex: 0 },
      { id: 'old2', turnIndex: 1, itemIndex: 0 },
      { id: 'u9', turnIndex: 5, itemIndex: 0 },
    ];
    const loadedNodes = [leaf({ id: 'u9', summary: 'loaded ask', turnIndex: 5 })];
    const { getByTestId } = renderRail(
      {
        nodes: loadedNodes,
        pane: makePane({
          hasMoreHistory: true,
          items: [item({ id: 'u9', turnIndex: 5 })],
        }),
      },
      baseline,
    );
    await waitFor(() => {
      expect(getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(3);
    });
  });

  it('skips fetching nav ticks when the entire thread fits in the loaded window', async () => {
    const fetchTicks = vi.fn(async () => ({ runs: [0, 0, 3], firstItemId: 'u1', lastItemId: 'u3', epoch: 1, rev: 1 }));
    setBindingMock('GetTimelineNavTicks', fetchTicks);
    render(MessageNavRail, {
      props: {
        pane: makePane({ hasMoreHistory: false, hasMoreNewer: false }),
        nodes: threeMessageNodes,
        getListRef: () => undefined,
        onJumpToItem: vi.fn(),
      },
    });
    await tick();
    await tick();
    expect(fetchTicks).not.toHaveBeenCalled();
  });

  it('does not refetch or blink the baseline when the thread object is replaced with the same id', async () => {
    // Mode toggles replace the pane's thread OBJECT with the same id;
    // the rail must keep its baseline and avoid refetching.
    let fetches = 0;
    setBindingMock('GetTimelineNavTicks', async () => {
      fetches += 1;
      return { runs: [0, 0, 2], firstItemId: 'old1', lastItemId: 'old2', epoch: 1, rev: 1 };
    });
    const pane = createThreadPane();
    pane.replaceThread(makeThread({ id: 't1', mode: 'chat' }));
    const windowedPane = Object.create(pane, {
      hasMoreHistory: { get: () => true },
    }) as ThreadPane;
    const { getByTestId } = render(MessageNavRail, {
      props: {
        pane: windowedPane,
        nodes: threeMessageNodes,
        getListRef: () => undefined,
        onJumpToItem: vi.fn(),
      },
    });
    const tickCount = () =>
      getByTestId('message-nav-rail').querySelectorAll('[data-current]').length;
    await waitFor(() => expect(fetches).toBe(1));
    expect(tickCount()).toBe(3);

    // The mode toggle: same id, new object. No refetch, no tick change.
    pane.replaceThread(makeThread({ id: 't1', mode: 'plan' }));
    await tick();
    await tick();
    expect(fetches).toBe(1);
    expect(tickCount()).toBe(3);

    // A genuine thread switch still loads the incoming thread's baseline.
    pane.replaceThread(makeThread({ id: 't2', mode: 'chat' }));
    await waitFor(() => expect(fetches).toBe(2));
  });

  it('routes a strip click to onJumpToItem with a tick id', async () => {
    const { getByTestId, onJumpToItem } = renderRail();
    await fireEvent.click(getByTestId('nav-rail-strip'));
    expect(onJumpToItem).toHaveBeenCalledWith('u1');
  });

  it('waits once on rail entry, then follows the agent transcript until leave', async () => {
    vi.useFakeTimers();
    const parentId = 'launch';
    const items = [
      item({ id: 'u1', parentId, summary: 'first ask' }),
      item({ id: 'a1', parentId, kind: 'assistant_text', role: 'assistant', summary: 'reply one', itemIndex: 1 }),
      item({ id: 'u2', parentId, summary: 'second ask', turnIndex: 1 }),
      item({ id: 'a2', parentId, kind: 'assistant_text', role: 'assistant', summary: 'reply two', turnIndex: 1, itemIndex: 1 }),
      item({ id: 'u3', parentId, summary: 'third ask', turnIndex: 2 }),
    ];
    try {
      const ticks = vi.fn(async () => ({ runs: [], firstItemId: '', lastItemId: '' }));
      setBindingMock('GetTimelineNavTicks', ticks);
      const pane = makePane({ items, agentScopeRootId: parentId, hasMoreHistory: true });
      const { getByTestId, queryByTestId } = render(MessageNavRail, {
        props: {
          pane,
          nodes: items.map(leaf),
          getListRef: () => undefined,
          onJumpToItem: vi.fn(),
        },
      });
      expect(ticks).toHaveBeenCalledWith(pane.threadId, { scopeRootId: parentId });
      const strip = getByTestId('nav-rail-strip');
      expect(queryByTestId('nav-rail-preview')).toBeNull();

      await fireEvent.mouseMove(strip);
      expect(queryByTestId('nav-rail-preview'), 'entry transit must stay quiet').toBeNull();
      await vi.advanceTimersByTimeAsync(119);
      await tick();
      expect(queryByTestId('nav-rail-preview')).toBeNull();
      await vi.advanceTimersByTimeAsync(1);
      await tick();
      expect(getByTestId('nav-rail-preview').textContent).toContain('first ask');
      expect(getByTestId('nav-rail-preview').textContent).toContain('reply one');

      // offsetY 28 maps past the vertical grace to the final tick.
      // Once the rail session is active, this update pays no second dwell.
      const moveToThird = new MouseEvent('mousemove', { bubbles: true });
      Object.defineProperty(moveToThird, 'offsetY', { value: 28 });
      strip.dispatchEvent(moveToThird);
      await tick();
      expect(getByTestId('nav-rail-preview').textContent).toContain('third ask');

      await fireEvent.mouseLeave(strip);
      expect(queryByTestId('nav-rail-preview')).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('cancels an entry transit and charges the grace again on re-entry', async () => {
    vi.useFakeTimers();
    try {
      const { getByTestId, queryByTestId } = renderRail({
        pane: makePane({
          items: [
            item({ id: 'u1', summary: 'first ask' }),
            item({ id: 'u2', summary: 'second ask', turnIndex: 1 }),
          ],
        }),
      });
      const strip = getByTestId('nav-rail-strip');

      await fireEvent.mouseMove(strip);
      await vi.advanceTimersByTimeAsync(60);
      await fireEvent.mouseLeave(strip);
      await vi.advanceTimersByTimeAsync(120);
      await tick();
      expect(queryByTestId('nav-rail-preview')).toBeNull();

      await fireEvent.mouseMove(strip);
      await vi.advanceTimersByTimeAsync(119);
      await tick();
      expect(queryByTestId('nav-rail-preview')).toBeNull();
      await vi.advanceTimersByTimeAsync(1);
      await tick();
      expect(getByTestId('nav-rail-preview').textContent).toContain('first ask');
    } finally {
      vi.useRealTimers();
    }
  });

  it('an unloaded tick fetches its preview over the RPC after a hover dwell', async () => {
    const previewCalls: unknown[][] = [];
    setBindingMock('GetThreadTurnPreview', async (...args: unknown[]) => {
      previewCalls.push(args);
      return { userText: 'ancient ask', assistantText: 'ancient reply' };
    });
    const baseline = [
      { id: 'old1', turnIndex: 0, itemIndex: 0 },
      { id: 'old2', turnIndex: 1, itemIndex: 0 },
    ];
    // Nothing loaded at all: strip hover at railH 0 resolves index 0.
    const { getByTestId } = renderRail(
      { nodes: [], pane: makePane({ hasMoreHistory: true }) },
      baseline,
    );
    await waitFor(() => {
      expect(getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(2);
    });
    await fireEvent.mouseMove(getByTestId('nav-rail-strip'));
    const card = await waitFor(() => getByTestId('nav-rail-preview'));
    expect(card.textContent).toContain('ancient ask');
    expect(card.textContent).toContain('ancient reply');
    expect(previewCalls).toEqual([['t1', 'old1']]);
  });

  it('hydrates full tick ids once across hover and click without duplicating GetTimelineUserMessageTicks', async () => {
    vi.useFakeTimers();
    try {
      let resolveHydrate!: (value: { id: string; turnIndex: number; itemIndex: number }[]) => void;
      const hydrateTicks = vi.fn(() => new Promise<{ id: string; turnIndex: number; itemIndex: number }[]>((r) => {
        resolveHydrate = r;
      }));
      setBindingMock('GetTimelineUserMessageTicks', hydrateTicks);
      setBindingMock('GetThreadTurnPreview', async () => ({ userText: 'mid ask', assistantText: 'mid reply' }));
      setBindingMock('GetTimelineNavTicks', async () => ({
        runs: [0, 0, 3],
        firstItemId: 'u0',
        lastItemId: 'u2',
      }));
      const onJumpToItem = vi.fn();
      const { getByTestId } = render(MessageNavRail, {
        props: {
          pane: makePane({ threadId: 't-pos', hasMoreHistory: true, items: [item({ id: 'u2', turnIndex: 2 })] }),
          nodes: [leaf({ id: 'u2', turnIndex: 2 })],
          getListRef: () => undefined,
          onJumpToItem,
        },
      });
      await vi.runAllTimersAsync();
      await tick();
      const strip = getByTestId('nav-rail-strip');
      // Hovering starts one shared GetTimelineUserMessageTicks hydration.
      const move = new MouseEvent('mousemove', { bubbles: true });
      Object.defineProperty(move, 'offsetY', { value: 14 });
      strip.dispatchEvent(move);
      // Bare mousemove does NOT trigger tick-id hydration before preview grace expires.
      const hover = new MouseEvent('mousemove', { bubbles: true });
      Object.defineProperty(hover, 'offsetY', { value: 14 });
      strip.dispatchEvent(hover);
      await vi.advanceTimersByTimeAsync(40);
      await tick();
      expect(hydrateTicks).not.toHaveBeenCalled();

      // Hovering past the preview grace hydrates full tick IDs once.
      await vi.advanceTimersByTimeAsync(90);
      await tick();
      expect(hydrateTicks).toHaveBeenCalledTimes(1);
      expect(hydrateTicks).toHaveBeenCalledWith('t-pos', { scopeRootId: '' });

      // Clicking middle tick while hydration is still in flight reuses the exact same promise.
      const click = new MouseEvent('click', { bubbles: true });
      Object.defineProperty(click, 'offsetY', { value: 14 });
      strip.dispatchEvent(click);
      expect(hydrateTicks).toHaveBeenCalledTimes(1);

      resolveHydrate([
        { id: 'u0', turnIndex: 0, itemIndex: 0 },
        { id: 'mid-real-id', turnIndex: 1, itemIndex: 0 },
        { id: 'u2', turnIndex: 2, itemIndex: 0 },
      ]);
      await vi.runAllTimersAsync();
      await tick();
      expect(onJumpToItem).toHaveBeenCalledWith('mid-real-id');
    } finally {
      vi.useRealTimers();
    }
  });

  it('ignores a late tick-id hydration after a newer loaded click supersedes it and surfaces hydration errors', async () => {
    let resolveA!: (value: { id: string; turnIndex: number; itemIndex: number }[]) => void;
    let callCount = 0;
    const hydrateTicks = vi.fn(() => {
      callCount += 1;
      if (callCount === 1) {
        return new Promise<{ id: string; turnIndex: number; itemIndex: number }[]>((r) => {
          resolveA = r;
        });
      }
      return Promise.reject(new Error('hydration timeout'));
    });
    setBindingMock('GetTimelineUserMessageTicks', hydrateTicks);
    setBindingMock('GetTimelineNavTicks', async () => ({
      runs: [0, 0, 4],
      firstItemId: 'u0',
      lastItemId: 'u3',
    }));
    const onJumpToItem = vi.fn();
    const rail1 = render(MessageNavRail, {
      props: {
        pane: makePane({ threadId: 't-race', hasMoreHistory: true, items: [item({ id: 'u3', turnIndex: 3 })] }),
        nodes: [leaf({ id: 'u3', turnIndex: 3 })],
        getListRef: () => undefined,
        onJumpToItem,
      },
    });
    await waitFor(() => {
      expect(rail1.getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(4);
    });
    const strip = rail1.getByTestId('nav-rail-strip');
    // Click unloaded tick 1 (offsetY = 14 -> index 1), leaving hydration pending.
    const clickA = new MouseEvent('click', { bubbles: true });
    Object.defineProperty(clickA, 'offsetY', { value: 14 });
    strip.dispatchEvent(clickA);
    expect(hydrateTicks).toHaveBeenCalledTimes(1);

    // Immediately click loaded tick 3 (offsetY = 38 -> index 3).
    const clickB = new MouseEvent('click', { bubbles: true });
    Object.defineProperty(clickB, 'offsetY', { value: 38 });
    strip.dispatchEvent(clickB);
    expect(onJumpToItem).toHaveBeenCalledTimes(1);
    expect(onJumpToItem).toHaveBeenCalledWith('u3');

    // Late hydration reply for tick 1 arrives -> must NOT override click B!
    resolveA([
      { id: 'u0', turnIndex: 0, itemIndex: 0 },
      { id: 'u1-late', turnIndex: 1, itemIndex: 0 },
      { id: 'u2', turnIndex: 2, itemIndex: 0 },
      { id: 'u3', turnIndex: 3, itemIndex: 0 },
    ]);
    await Promise.resolve();
    await tick();
    expect(onJumpToItem).toHaveBeenCalledTimes(1);
    rail1.unmount();

    // Separate mounted rail where hydration rejects -> surfaces error toast on click.
    const rail2 = render(MessageNavRail, {
      props: {
        pane: makePane({ threadId: 't-race-err', hasMoreHistory: true, items: [item({ id: 'u3', turnIndex: 3 })] }),
        nodes: [leaf({ id: 'u3', turnIndex: 3 })],
        getListRef: () => undefined,
        onJumpToItem: vi.fn(),
      },
    });
    await waitFor(() => {
      expect(rail2.getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(4);
    });
    const beforeToasts = getToasts().length;
    const clickErr = new MouseEvent('click', { bubbles: true });
    Object.defineProperty(clickErr, 'offsetY', { value: 26 });
    rail2.getByTestId('nav-rail-strip').dispatchEvent(clickErr);
    expect(hydrateTicks).toHaveBeenCalledTimes(2);
    await waitFor(() => expect(getToasts().length).toBeGreaterThan(beforeToasts));
    rail2.unmount();
  });

  it('cancels delayed tick-id hydration via the shared timeline restore controller on reader gesture or non-rail jump', async () => {
    const { createTimelineRestore } = await import('./timelineRestore.svelte');
    let resolveHydrate!: (value: { id: string; turnIndex: number; itemIndex: number }[]) => void;
    let rejectHydrate!: (err: Error) => void;
    let hydrateCall = 0;
    const hydrateTicks = vi.fn(() => {
      hydrateCall += 1;
      if (hydrateCall === 1) {
        return new Promise<{ id: string; turnIndex: number; itemIndex: number }[]>((r) => {
          resolveHydrate = r;
        });
      }
      return new Promise<{ id: string; turnIndex: number; itemIndex: number }[]>((_r, rej) => {
        rejectHydrate = rej;
      });
    });
    setBindingMock('GetTimelineUserMessageTicks', hydrateTicks);
    setBindingMock('GetTimelineNavTicks', async () => ({
      runs: [0, 0, 4],
      firstItemId: 'u0',
      lastItemId: 'u3',
    }));

    const loaded = [item({ id: 'u3', turnIndex: 3 })];
    const pane = Object.assign(
      makePane({ threadId: 't-shared-nav', hasMoreHistory: true, items: loaded }),
      { releaseEndedNavigation: vi.fn() },
    );
    const restore = createTimelineRestore({
      getPane: () => pane as never,
      getListRef: () => undefined,
      getScrollEl: () => undefined,
      getRevealedNodes: () => [leaf({ id: 'u3', turnIndex: 3 })],
      getGroupedNodes: () => [leaf({ id: 'u3', turnIndex: 3 })],
      windowVerified: () => true,
      resolveTimelineNode: () => null,
      persistSizePriorsExact: vi.fn(),
      resetAutoLoadGates: vi.fn(),
      stick: {
        pauseAutoScroll: vi.fn(),
        resumeAutoScroll: vi.fn(),
        scrollToBottom: vi.fn(),
        reconcilePinnedBottom: vi.fn(),
        reconcileOnMount: vi.fn(),
        isAtBottom: () => true,
        autoScrollInFlight: () => false,
        armWarmup: vi.fn(),
        observe: vi.fn(),
        preserveScrollAnchor: vi.fn(),
        markStructuralContentPending: vi.fn(),
        followReplacement: vi.fn(),
        cancelRestore: vi.fn(),
        userScroll: vi.fn(),
        dispose: vi.fn(),
      } as never,
    });
    const onJumpToItem = vi.fn();
    const { getByTestId, unmount } = render(MessageNavRail, {
      props: {
        pane,
        nodes: [leaf({ id: 'u3', turnIndex: 3 })],
        getListRef: () => undefined,
        onJumpToItem,
        beginNavigation: () => restore.beginNavigation(),
      },
    });
    await waitFor(() => {
      expect(getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(4);
    });
    const strip = getByTestId('nav-rail-strip');

    // Case A: click unloaded tick, then user wheels the transcript -> late reply must NOT steal viewport.
    const clickA = new MouseEvent('click', { bubbles: true });
    Object.defineProperty(clickA, 'offsetY', { value: 14 });
    strip.dispatchEvent(clickA);
    await waitFor(() => expect(resolveHydrate).toBeTypeOf('function'));
    restore.noteReaderGesture();
    resolveHydrate([
      { id: 'u0', turnIndex: 0, itemIndex: 0 },
      { id: 'u1-late', turnIndex: 1, itemIndex: 0 },
      { id: 'u2', turnIndex: 2, itemIndex: 0 },
      { id: 'u3', turnIndex: 3, itemIndex: 0 },
    ]);
    await Promise.resolve();
    await tick();
    expect(onJumpToItem).not.toHaveBeenCalled();

    // Case B: click unloaded tick on a fresh rail, then a non-rail jump (e.g. search/Latest) claims navigation
    // before hydration rejects -> must neither jump nor show an error toast.
    unmount();
    const rail2 = render(MessageNavRail, {
      props: {
        pane: makePane({ threadId: 't-shared-nav-2', hasMoreHistory: true, items: loaded }),
        nodes: [leaf({ id: 'u3', turnIndex: 3 })],
        getListRef: () => undefined,
        onJumpToItem,
        beginNavigation: () => restore.beginNavigation(),
      },
    });
    await waitFor(() => {
      expect(rail2.getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(4);
    });
    const toastsBefore = getToasts().length;
    const clickB = new MouseEvent('click', { bubbles: true });
    Object.defineProperty(clickB, 'offsetY', { value: 14 });
    rail2.getByTestId('nav-rail-strip').dispatchEvent(clickB);
    await waitFor(() => expect(rejectHydrate).toBeTypeOf('function'));
    restore.beginNavigation();
    rejectHydrate(new Error('network abort'));
    await Promise.resolve();
    await tick();
    expect(onJumpToItem).not.toHaveBeenCalled();
    expect(getToasts().length).toBe(toastsBefore);
    rail2.unmount();
  });

  it('refetches nav ticks on same-generation historyRevision bumps without blanking existing ticks while in flight', async () => {
    let resolveThird!: (val: unknown) => void;
    const fetchTicks = vi.fn()
      .mockRejectedValueOnce(new Error('offline boot'))
      .mockResolvedValueOnce({ runs: [0, 0, 2], firstItemId: 'u0', lastItemId: 'u1' })
      .mockImplementationOnce(() => new Promise((r) => { resolveThird = r; }));
    setBindingMock('GetTimelineNavTicks', fetchTicks);

    const loadedItem = item({ id: 'u5', turnIndex: 5 });
    const nodes = [leaf({ id: 'u5', turnIndex: 5 })];
    const onJumpToItem = vi.fn();

    const { getByTestId, rerender, unmount } = render(MessageNavRail, {
      props: {
        pane: makePane({ threadId: 't-rec-mounted', switchGeneration: 1, historyRevision: 1, hasMoreHistory: true, items: [loadedItem] }),
        nodes,
        getListRef: () => undefined,
        onJumpToItem,
      },
    });
    await waitFor(() => expect(fetchTicks).toHaveBeenCalledTimes(1));

    // Same-generation historyRevision bump (e.g. reconnect recovery) retries and loads 3 ticks (u0, u1 + loaded u5).
    await rerender({
      pane: makePane({ threadId: 't-rec-mounted', switchGeneration: 1, historyRevision: 2, hasMoreHistory: true, items: [loadedItem] }),
      nodes,
      getListRef: () => undefined,
      onJumpToItem,
    });
    await waitFor(() => {
      expect(getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(3);
    });

    // Another authoritative refresh bumps historyRevision while reply is held:
    // existing 3 ticks MUST stay rendered until replacement arrives (no blanking).
    await rerender({
      pane: makePane({ threadId: 't-rec-mounted', switchGeneration: 1, historyRevision: 3, hasMoreHistory: true, items: [loadedItem] }),
      nodes,
      getListRef: () => undefined,
      onJumpToItem,
    });
    await waitFor(() => expect(resolveThird).toBeTypeOf('function'));
    expect(getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(3);

    resolveThird({ runs: [0, 0, 5], firstItemId: 'u0', lastItemId: 'u4' });
    await waitFor(() => {
      expect(getByTestId('message-nav-rail').querySelectorAll('[data-current]').length).toBe(6);
    });
    expect(fetchTicks).toHaveBeenCalledTimes(3);
    unmount();
  });
});
