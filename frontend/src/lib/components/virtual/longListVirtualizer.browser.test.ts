// Real-Chromium suite for LongListVirtualizer: a list taller than the
// browser can lay out is held a range at a time, and reading across a
// move of the range, jumping outside it, and changing the data under it
// all keep the reader exactly where they were.

import { afterEach, describe, expect, it } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import LongListVirtualizerHarness, { type LongListRow } from './LongListVirtualizerHarness.svelte';
import type { ListAnchor } from '../../utils/scroll/list';
import { HELD_LIMITS, type HeldLimits } from '../../utils/virtual/heldRows';
import { raf, waitFor, wheelIntent } from '../../../test/helpers/browserFrames';

const VIEWPORT_PX = 600;
const LIMITS: HeldLimits = { span: 20_000, limit: 30_000, edge: 5_000 };

const mounted: { app: object; host: HTMLElement }[] = [];

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

function makeRows(count: number, heightPx = 100, estimatePx = heightPx, prefix = 'r'): LongListRow[] {
  return Array.from({ length: count }, (_, index) => ({ id: `${prefix}${index}`, index, heightPx, estimatePx }));
}

async function mountHarness(
  rows: LongListRow[],
  limits: HeldLimits = LIMITS,
  opts: { anchor?: ListAnchor; onRowLeave?: (id: string) => void } = {},
) {
  const host = document.createElement('div');
  document.body.appendChild(host);
  const harness = mount(LongListVirtualizerHarness, {
    target: host,
    props: {
      initialRows: rows,
      limits,
      viewportPx: VIEWPORT_PX,
      ...opts,
    },
  });
  mounted.push({ app: harness, host });
  const scrollEl = host.querySelector('[data-testid="long-scroll"]') as HTMLElement;
  await settle(scrollEl);
  return { harness, scrollEl };
}

/** Geometry stable for three frames: moves, compensations and their
 * scroll events have all landed. */
async function settle(scrollEl: HTMLElement): Promise<void> {
  let last = '';
  let stable = 0;
  await waitFor(() => {
    const now = `${scrollEl.scrollTop}:${scrollEl.scrollHeight}`;
    stable = now === last ? stable + 1 : 0;
    last = now;
    return stable >= 3;
  }, 'stable geometry');
}

/** The row under the viewport top and the pixels from its top. */
function topRow(scrollEl: HTMLElement): { id: string; index: number; into: number } {
  const top = scrollEl.getBoundingClientRect().top;
  for (const el of scrollEl.querySelectorAll<HTMLElement>('[data-row-id]')) {
    const rect = el.getBoundingClientRect();
    if (rect.top <= top && rect.bottom > top) {
      return { id: el.dataset.rowId!, index: Number(el.dataset.rowIndex), into: top - rect.top };
    }
  }
  throw new Error('no row under the viewport top');
}

/** The reader's position in the whole list, from rendered rows alone. */
function contentPosition(scrollEl: HTMLElement, rowPx: number): number {
  const row = topRow(scrollEl);
  return row.index * rowPx + row.into;
}

describe('LongListVirtualizer', () => {
  it('publishes the held extent and renders its rows before the wheel moves', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(200));
    harness.moveThumb(2000);
    await settle(scrollEl);
    const oldHeights: number[] = [];
    const detachOld = harness.observeHeight(height => oldHeights.push(height));
    const heights: number[] = [];
    const off = harness.observeHeight(height => heights.push(height));
    detachOld();
    wheelIntent(scrollEl, 120);
    harness.preserveScrollAnchor(5000);
    await raf();
    expect(scrollEl.scrollTop).toBe(2000);
    expect(topRow(scrollEl).index).toBe(70);
    expect(oldHeights).toEqual([20000]);
    expect(heights.at(-1)).toBe(15000);
    off();
  });

  it.each([
    ['exact', 100, 100],
    ['estimated', 1000, 60],
  ] as const)('opens %s rows at the start without a scroll event', async (_, count, estimate) => {
    const { scrollEl } = await mountHarness(makeRows(count, 100, estimate));
    expect(topRow(scrollEl)).toEqual({ id: 'r0', index: 0, into: 0 });
    expect(scrollEl.querySelector('[data-row-id="r5"]')).not.toBeNull();
    expect(scrollEl.scrollTop).toBe(0);
  });

  it.each([
    ['row', 'r0', 'r1'],
    ['row-or-start', 'first0', 'r1'],
    ['offset', 'first0', 'r0'],
  ] as const)('anchors a prepend by %s at the start and partway through a row', async (anchor, start, middle) => {
    const rows = makeRows(40);
    const { harness, scrollEl } = await mountHarness(rows, LIMITS, { anchor });
    const first = [...makeRows(1, 100, 100, 'first'), ...rows];
    harness.setRows(first);
    await settle(scrollEl);
    expect(topRow(scrollEl)).toMatchObject({ id: start, into: 0 });
    scrollEl.scrollTop = 235;
    await settle(scrollEl);
    expect(topRow(scrollEl)).toMatchObject({ id: 'r1', into: 35 });
    harness.setRows([...makeRows(1, 100, 100, 'second'), ...first]);
    await settle(scrollEl);
    expect(topRow(scrollEl)).toMatchObject({ id: middle, into: 35 });
  });

  it('accounts for scrollbar placements through unmeasured rows before their scroll events', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(200, 100, 60));
    const list = harness.handle()!;
    // Pointer moves can outnumber scroll events. Publish each position
    // without replacing the mounted rows for an intermediate position.
    harness.moveThumb(3100);
    await tick();
    expect(list.getScrollOffset()).toBe(3100);
    expect(scrollEl.querySelector('[data-row-id="r0"]')).not.toBeNull();
    for (const top of [4800, 8200]) {
      harness.moveThumb(top);
      expect(list.getScrollOffset()).toBe(top);
      scrollEl.dispatchEvent(new Event('scroll'));
      await settle(scrollEl);
      const before = contentPosition(scrollEl, 100);
      const placed = scrollEl.scrollTop;
      scrollEl.dispatchEvent(new Event('scrollend'));
      expect(scrollEl.scrollTop).toBe(placed);
      expect(contentPosition(scrollEl, 100)).toBe(before);
    }
  });

  it('holds a list that fits whole', async () => {
    const { scrollEl } = await mountHarness(makeRows(100));
    expect(scrollEl.scrollHeight).toBe(10_000);
    scrollEl.scrollTop = 10_000;
    await settle(scrollEl);
    expect(topRow(scrollEl).index).toBe(94);
  });

  it('scrolls a list past the limit one pixel for one pixel across every move, down and back up', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000));
    expect(scrollEl.scrollHeight).toBeLessThanOrEqual(LIMITS.limit);
    const firstHeld = new Set<number>();
    let position = contentPosition(scrollEl, 100);
    let deepest = 0;
    for (const step of [1690, -1690]) {
      for (let i = 0; i < 60; i += 1) {
        scrollEl.scrollTop += step;
        await settle(scrollEl);
        const next = contentPosition(scrollEl, 100);
        const expected = Math.max(0, Math.min(100_000 - VIEWPORT_PX, position + step));
        expect(next).toBe(expected);
        expect(scrollEl.scrollHeight).toBeLessThanOrEqual(LIMITS.limit);
        firstHeld.add(harness.handle()!.findItemIndex(0));
        position = next;
        deepest = Math.max(deepest, position);
      }
    }
    // The held range moved, and the reader reached both ends of the list.
    expect(deepest).toBe(100_000 - VIEWPORT_PX);
    expect(position).toBe(0);
    expect(firstHeld.size).toBeGreaterThan(4);
  });

  it('jumps to rows outside the held range and back', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000, 100, 90));
    const list = harness.handle()!;
    const signal = new AbortController().signal;
    await list.scrollToRowForFocus(900, AbortSignal.abort());
    await list.scrollToRowForFocus(1000, signal);
    expect(list.rowTop(900)).toBeUndefined();
    expect(topRow(scrollEl).index).toBe(0);
    for (const target of [120, 900, 5, 640, 999]) {
      await list.scrollToRowForFocus(target, signal);
      const shown = scrollEl.querySelector<HTMLElement>(`[data-row-id="r${target}"]`);
      expect(shown, `row ${target} mounted before focus`).toBeTruthy();
      expect(getComputedStyle(shown!).visibility).toBe('visible');
      await settle(scrollEl);
      if (target === 999) {
        const last = scrollEl.querySelector('[data-row-id="r999"]')!.getBoundingClientRect();
        expect(last.bottom).toBe(scrollEl.getBoundingClientRect().bottom);
      } else {
        expect(topRow(scrollEl)).toEqual({ id: `r${target}`, index: target, into: 0 });
      }
      expect(list.rowTop(target)).toBeDefined();
    }
  });

  it('opens the logical start and supersedes pending and converging row jumps', async () => {
    const rows = makeRows(1000);
    const { harness, scrollEl } = await mountHarness(rows, LIMITS, { anchor: 'row-or-start' });
    const list = harness.handle()!;
    list.scrollToIndex(900);
    await settle(scrollEl);
    expect(list.rowTop(0)).toBeUndefined();
    list.scrollToStart();
    expect(list.rowTop(0)).toBe(0);
    expect(scrollEl.scrollTop).toBe(0);
    // No scroll event yet. The window must already cover the landing.
    await tick();
    expect(topRow(scrollEl).id).toBe('r0');
    await settle(scrollEl);
    expect(topRow(scrollEl).id).toBe('r0');

    // The pending jump's row will still be held at the start.
    list.scrollToIndex(900);
    list.scrollToIndex(5);
    list.scrollToStart();
    await settle(scrollEl);
    expect(topRow(scrollEl).id).toBe('r0');

    list.scrollToIndex(0);
    list.scrollToStart();
    harness.setRows([...makeRows(1, 100, 100, 'first'), ...rows]);
    await settle(scrollEl);
    expect(topRow(scrollEl).id).toBe('first0');
  });

  it('lands a jump made while a move is pending, even to a row the move would drop', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000));
    expect(harness.handle()!.rowTop(5)).toBeDefined();
    // The first jump leaves a move around row 900 pending; the second
    // targets a row held now that the move would drop.
    harness.handle()!.scrollToIndex(900);
    harness.handle()!.scrollToIndex(5);
    await settle(scrollEl);
    expect(topRow(scrollEl)).toEqual({ id: 'r5', index: 5, into: 0 });
  });

  it('lands a jump made in the same flush as the rows it targets', async () => {
    // The inner write runs before the DOM holds the appended rows, so the
    // browser clamps it to the old end; the next pass writes it again.
    const { harness, scrollEl } = await mountHarness(makeRows(40));
    harness.handle()!.scrollToIndex(39);
    await settle(scrollEl);
    harness.setRows([...makeRows(40), ...makeRows(30, 100, 100, 'new')]);
    harness.handle()!.scrollToIndex(55);
    await settle(scrollEl);
    expect(topRow(scrollEl)).toEqual({ id: 'new15', index: 15, into: 0 });
  });

  it('keeps the row being read in place when rows change around the held range', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000));
    harness.handle()!.scrollToIndex(500);
    await settle(scrollEl);
    scrollEl.scrollTop += 37;
    await settle(scrollEl);
    const before = topRow(scrollEl);

    // Rows arrive above everything, some go below, and more arrive at the end.
    const rows = [...makeRows(50, 100, 100, 'new'), ...makeRows(1000).filter((row) => row.index < 700 || row.index > 710), ...makeRows(80, 100, 100, 'tail')];
    harness.setRows(rows);
    await settle(scrollEl);
    expect(topRow(scrollEl)).toEqual(before);
    expect(scrollEl.scrollHeight).toBeLessThanOrEqual(LIMITS.limit);

    // Every row of the list stays reachable.
    harness.handle()!.scrollToIndex(rows.length - 1);
    await settle(scrollEl);
    expect(scrollEl.querySelector('[data-row-id="tail79"]')).not.toBeNull();
    harness.handle()!.scrollToIndex(0);
    await settle(scrollEl);
    expect(topRow(scrollEl).id).toBe('new0');
  });

  it('uses the inner key pass alone when the list is far below the limit', async () => {
    const rows = makeRows(100);
    let reads = 0;
    rows[99] = { ...rows[99], get id() { reads += 1; return 'r99'; } };
    const { harness, scrollEl } = await mountHarness(rows);
    reads = 0;
    harness.setRows([{ ...rows[0] }, ...rows.slice(1)]);
    expect(harness.handle()!.rowEnd(99)).toBe(10_000);
    await settle(scrollEl);
    expect(reads).toBe(1);
  });

  it('follows measured keys through a reorder and a cut before and after render', async () => {
    const rows = makeRows(299);
    rows[2].heightPx = 200;
    rows[3].heightPx = 50;
    const { harness, scrollEl } = await mountHarness(rows);
    const list = harness.handle()!;
    expect(scrollEl.scrollHeight).toBe(29_950);
    const next = rows.slice();
    [next[2], next[7]] = [next[7], next[2]];
    [next[3], next[8]] = [next[8], next[3]];
    harness.setRows(next);

    function checkOrder() {
      expect(list.rowEnd(7)! - list.rowTop(7)!).toBe(200);
      expect(list.rowEnd(8)! - list.rowTop(8)!).toBe(50);
      expect(list.rowEnd(298)).toBe(29_950);
    }
    checkOrder();
    await settle(scrollEl);
    checkOrder();

    // Estimates alone fit exactly. The tall row puts the list over
    // the limit but leaves the new range. The short row stays held.
    const longer = [...next, ...makeRows(1, 100, 100, 'tail')];
    [longer[7], longer[250]] = [longer[250], longer[7]];
    [longer[8], longer[80]] = [longer[80], longer[8]];
    harness.setRows(longer);
    function checkRange() {
      expect(list.rowEnd(80)! - list.rowTop(80)!).toBe(50);
      expect(list.rowEnd(199)).toBe(19_950);
      expect(list.rowTop(200)).toBeUndefined();
    }
    checkRange();
    await settle(scrollEl);
    checkRange();
    expect(scrollEl.scrollHeight).toBe(19_950);
  });

  it('keeps the first surviving row below a removed top in the new range', async () => {
    const rows = makeRows(1000);
    const { harness, scrollEl } = await mountHarness(rows);
    const list = harness.handle()!;
    list.scrollToIndex(500);
    await settle(scrollEl);
    expect(topRow(scrollEl).id).toBe('r500');
    const next = rows.slice();
    next.splice(500, 2);
    next.splice(800, 0, rows[501]);
    harness.setRows(next);
    expect(list.rowTop(800)).toBe(10_000);
    await settle(scrollEl);
    expect(list.rowTop(800)).toBe(10_000);
    expect(list.rowTop(499)).toBeUndefined();
  });

  it('keeps the new range when a leaving row reads its item', async () => {
    const left: string[] = [];
    const rows = makeRows(1000);
    const { harness, scrollEl } = await mountHarness(rows, LIMITS, { onRowLeave: (id) => left.push(id) });
    const list = harness.handle()!;
    list.scrollToIndex(500);
    await settle(scrollEl);
    left.length = 0;
    const top = list.findItemIndex(scrollEl.scrollTop);
    expect(topRow(scrollEl).id).toBe(`r${top}`);
    const next = rows.slice();
    next[top + 1] = { ...rows[top + 1], id: 'replacement' };
    harness.setRows([...makeRows(50, 100, 100, 'new'), ...next]);
    await settle(scrollEl);
    expect(left).toEqual([`r${top + 1}`]);
    expect(topRow(scrollEl).id).toBe(`r${top}`);
    expect(list.findItemIndex(scrollEl.scrollTop)).toBe(top + 50);
  });

  it('answers reads made before a data change renders against the new rows', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000));
    const handle = harness.handle()!;
    handle.scrollToIndex(500);
    await settle(scrollEl);
    let last = 500;
    while (handle.rowTop(last + 1) !== undefined) last += 1;
    const lastOffset = handle.rowTop(last);
    expect(handle.rowEnd(last)).toBe(scrollEl.scrollHeight);
    const top = handle.findItemIndex(scrollEl.scrollTop);

    // Rows arrive above the held range; the held rows keep their offsets.
    harness.setRows([...makeRows(50, 100, 100, 'new'), ...makeRows(1000)]);
    expect(handle.rowTop(last + 50)).toBe(lastOffset);
    expect(handle.rowEnd(last + 50)).toBe(scrollEl.scrollHeight);
    expect(handle.rowTop(last + 51)).toBeUndefined();
    expect(handle.rowEnd(last + 51)).toBeUndefined();
    expect(handle.findItemIndex(scrollEl.scrollTop)).toBe(top + 50);
    await settle(scrollEl);
    expect(topRow(scrollEl).id).toBe(`r${top}`);
  });

  it('hits both halves of a row in a shifted range before native scroll delivery', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000));
    const handle = harness.handle()!;
    handle.scrollToIndex(500);
    await settle(scrollEl);
    const row = scrollEl.querySelector<HTMLElement>('[data-row-id="r501"]')!;
    scrollEl.scrollTop += 17;
    const middle = row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top + 50;
    expect(handle.hitTest(middle)).toEqual({ index: 501, below: false });
    expect(handle.hitTest(middle + 1)).toEqual({ index: 501, below: true });
    harness.setRows([]);
    expect(handle.hitTest(middle)).toBeUndefined();
  });

  it('keeps the row being read when a list that fit grows past the limit', async () => {
    // A diff still arriving: held whole, then too tall to hold.
    const { harness, scrollEl } = await mountHarness(makeRows(200));
    scrollEl.scrollTop = 150 * 100 + 37;
    await settle(scrollEl);
    const before = topRow(scrollEl);
    harness.setRows(makeRows(1000));
    await settle(scrollEl);
    expect(topRow(scrollEl)).toEqual(before);
    expect(scrollEl.scrollHeight).toBeLessThanOrEqual(LIMITS.limit);
    expect(harness.handle()!.rowTop(0)).toBeUndefined();
  });

  it('moves the held range when rows measure taller than estimated', async () => {
    // Estimated at 100 px, rendered at 400: the held rows pass the limit
    // as they are measured, and the range shrinks to fit.
    const { scrollEl } = await mountHarness(makeRows(1000, 400, 100));
    let position = contentPosition(scrollEl, 400);
    let largest = 0;
    for (let i = 0; i < 100; i += 1) {
      scrollEl.scrollTop += 2000;
      await settle(scrollEl);
      const next = contentPosition(scrollEl, 400);
      expect(next).toBe(position + 2000);
      position = next;
      largest = Math.max(largest, scrollEl.scrollHeight);
    }
    // Mounted rows can grow the range past the limit until the next
    // scroll moves it: at most the rows a scroll mounts, at 4x.
    expect(largest).toBeLessThanOrEqual(LIMITS.limit + 4 * (VIEWPORT_PX + 2 * 1200 + 2000));
    expect(scrollEl.scrollHeight).toBeLessThanOrEqual(LIMITS.limit);
  });

  it('reaches every row of a list taller than the browser can lay out', async () => {
    // 40M px, past Chromium's ~33.5M px element height limit.
    const count = 400_000;
    const { harness, scrollEl } = await mountHarness(makeRows(count), HELD_LIMITS);
    expect(scrollEl.scrollHeight).toBe(HELD_LIMITS.span);

    harness.handle()!.scrollToIndex(count - 1);
    await settle(scrollEl);
    const last = scrollEl.querySelector(`[data-row-id="r${count - 1}"]`)!.getBoundingClientRect();
    expect(last.bottom).toBe(scrollEl.getBoundingClientRect().bottom);

    harness.handle()!.scrollToIndex(333_333);
    await settle(scrollEl);
    expect(topRow(scrollEl)).toEqual({ id: 'r333333', index: 333_333, into: 0 });
    const position = contentPosition(scrollEl, 100);
    scrollEl.scrollTop += 1234;
    await settle(scrollEl);
    expect(contentPosition(scrollEl, 100)).toBe(position + 1234);
    await raf();
  });

  it('a row drag cancels a pending jump and publishes its position before the scroll event', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000), LIMITS, { anchor: 'offset' });
    const handle = harness.handle()!;
    handle.scrollToIndex(900);
    harness.dragBy(137);
    expect(handle.getScrollOffset()).toBe(137);
    expect(handle.hitTest(14)).toEqual({ index: 1, below: true });
    await settle(scrollEl);
    expect(handle.rowTop(900)).toBeUndefined();
    expect(topRow(scrollEl)).toEqual({ id: 'r1', index: 1, into: 37 });
  });

  it('cancels a deferred off-range scrollToIndex on a wheel before the list renders', async () => {
    const { harness, scrollEl } = await mountHarness(makeRows(1000));
    const before = topRow(scrollEl);
    expect(harness.handle()!.rowTop(900)).toBeUndefined();

    // Only input after the request can revoke it.
    wheelIntent(scrollEl, -1);
    harness.handle()!.scrollToIndex(900);
    wheelIntent(scrollEl, -1);
    await settle(scrollEl);

    expect(harness.handle()!.rowTop(900)).toBeUndefined();
    expect(topRow(scrollEl)).toEqual(before);
    expect(scrollEl.scrollTop).toBe(0);

    harness.handle()!.scrollToIndex(900);
    await settle(scrollEl);
    expect(topRow(scrollEl).index).toBe(900);
  });
});
