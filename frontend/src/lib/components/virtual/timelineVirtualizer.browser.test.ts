// Exercise the DOM adapter against a controlled row set with real
// measurement and scroll events. Chat integration lives in the
// MessageTimeline browser suites.

import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import TimelineVirtualizerHarness, { type HarnessRow } from './TimelineVirtualizerHarness.svelte';
import type { ControlledVirtualizerScrollHost, ScrollCorrection } from '../../utils/scroll/types';
import type { ContentGeometrySample, RowEstimate, TimelineVirtualizerHandle } from '../../utils/virtual/types';
import { raf, waitFor, wheelIntent } from '../../../test/helpers/browserFrames';
import { captureResizeObserverLoopErrors } from '../../../test/helpers/resizeObserverLoopErrors';
import { createUseStickToBottomController } from '../../utils/scroll/index.svelte';
import {
  frontendErrorCaptureStateForTest,
  resetFrontendErrorCaptureForTest,
} from '../../utils/frontendErrorCapture';

const VIEWPORT_PX = 600;
const BUFFER_PX = 400;
const ROW_PX = 100;
const ESTIMATE_PX = 56;
const ROW_COUNT = 60;

const mounted: { app: object; host: HTMLElement }[] = [];

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

function waitMs(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function makeRows(count: number, heightPx = ROW_PX): HarnessRow[] {
  return Array.from({ length: count }, (_, i) => ({
    id: `row-${i}`,
    heightPx,
    label: `Row ${i}`,
  }));
}

function mountHarness(
  props: Partial<{
    initialRows: HarnessRow[];
    bufferSize: number;
    renderAll: boolean;
    headerSize: number;
    footerSize: number;
    footerPx: number;
    intrinsicViewportMaxHeight: string;
    estimate: RowEstimate;
    onscroll: (offset: number) => void;
    onRowRender: (id: string) => void;
    onCompensation: (compensation: ScrollCorrection) => void;
    applyScrollTarget: (top: number) => void;
    onContentGeometry: (sample: ContentGeometrySample) => void;
    trackReadingAnchor: () => boolean;
    controlledHost: ControlledVirtualizerScrollHost;
  }> = {},
) {
  const host = document.createElement('div');
  document.body.appendChild(host);
  const harness = mount(TimelineVirtualizerHarness, {
    target: host,
    props: {
      initialRows: makeRows(ROW_COUNT),
      bufferSize: BUFFER_PX,
      viewportPx: VIEWPORT_PX,
      ...props,
    },
  });
  mounted.push({ app: harness, host });
  const scrollEl = host.querySelector('[data-testid="virt-scroll"]') as HTMLElement;
  return { harness, host, scrollEl };
}

// Observe the controlled list's initial window before its controller places it.
function mountTailHarness() {
  const controller = createUseStickToBottomController();
  onTestFinished(() => controller.detach());
  return mountHarness({ controlledHost: controller.virtualizerHost });
}

function mountedRowIndexes(scrollEl: HTMLElement): number[] {
  return [...scrollEl.querySelectorAll('[data-row-index]')].map((el) =>
    Number(el.getAttribute('data-row-index')),
  );
}

function rowEl(scrollEl: HTMLElement, id: string): HTMLElement | null {
  return scrollEl.querySelector(`[data-row-id="${id}"]`);
}

function trackResizeObserverTargets(): {
  observed(target: Element): boolean;
  restore(): void;
} {
  const NativeResizeObserver = window.ResizeObserver;
  const targetsByObserver = new Map<ResizeObserver, Set<Element>>();

  class TrackingResizeObserver extends NativeResizeObserver {
    constructor(callback: ResizeObserverCallback) {
      super(callback);
      targetsByObserver.set(this, new Set());
    }

    override observe(target: Element, options?: ResizeObserverOptions): void {
      targetsByObserver.get(this)?.add(target);
      super.observe(target, options);
    }

    override unobserve(target: Element): void {
      targetsByObserver.get(this)?.delete(target);
      super.unobserve(target);
    }

    override disconnect(): void {
      targetsByObserver.get(this)?.clear();
      super.disconnect();
    }
  }

  window.ResizeObserver = TrackingResizeObserver;
  return {
    observed(target) {
      for (const targets of targetsByObserver.values()) {
        if (targets.has(target)) return true;
      }
      return false;
    },
    restore() {
      window.ResizeObserver = NativeResizeObserver;
    },
  };
}

// Settle: geometry stable for `stableFrames` consecutive frames.
async function waitForStableGeometry(scrollEl: HTMLElement, label: string): Promise<void> {
  let lastHeight = -1;
  let stable = 0;
  await waitFor(() => {
    const height = scrollEl.scrollHeight;
    if (height === lastHeight) {
      stable++;
    } else {
      stable = 0;
      lastHeight = height;
    }
    return stable >= 5;
  }, label);
}

// Emulates the scroll controller's pinned-follow: the engine deliberately
// never self-pins, so as newly mounted estimate-sized rows measure larger,
// "bottom" moves and must be re-written each beat until geometry settles.
async function pinToBottomAndSettle(scrollEl: HTMLElement, label: string): Promise<void> {
  let lastHeight = -1;
  let stable = 0;
  await waitFor(() => {
    const max = scrollEl.scrollHeight - scrollEl.clientHeight;
    if (scrollEl.scrollTop !== max) scrollEl.scrollTop = max;
    if (scrollEl.scrollHeight === lastHeight && scrollEl.scrollTop === max) {
      stable++;
    } else {
      stable = 0;
      lastHeight = scrollEl.scrollHeight;
    }
    return stable >= 5;
  }, label);
}

describe('mount + tail seeding', () => {
  it('opens after a hidden, empty mount and reuses the live offset on replacement', async () => {
    const { harness, host, scrollEl } = mountHarness({
      initialRows: [],
      estimate: { at: () => ROW_PX, isExact: () => true },
    });
    host.style.display = 'none';
    await tick();
    harness.setRows(makeRows(ROW_COUNT));
    await tick();
    await raf();
    expect(harness.handle()!.getViewportSize()).toBe(0);

    host.style.display = '';
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'first visible rows');
    scrollEl.scrollTop = 2650;
    await waitFor(() => rowEl(scrollEl, 'row-26') !== null, 'reader in the middle');
    harness.setListKey('replacement');
    await tick();
    await waitFor(() => harness.handle()!.getViewportSize() > 0, 'replacement viewport');
    expect(scrollEl.scrollTop).toBe(2650);
    expect(rowEl(scrollEl, 'row-26')!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top).toBe(-50);
  });

  for (const exact of [false, true]) it(`renders the actual viewport after an unchanged-bottom redirect (exact=${exact})`, async () => {
    const controller = createUseStickToBottomController();
    onTestFinished(() => controller.detach());
    const compensations: ScrollCorrection[] = [];
    const ctx = mountHarness({
      estimate: { at: () => ROW_PX, isExact: () => exact },
      controlledHost: {
        ...controller.virtualizerHost,
        onCompensation(compensation, mark) {
          compensations.push(compensation);
          return controller.virtualizerHost.onCompensation(compensation, mark);
        },
      },
    });
    const scroller = ctx.scrollEl;
    controller.attach(scroller, 'virtualizer');
    await waitForStableGeometry(scroller, 'initial mount');
    await pinToBottomAndSettle(scroller, 'initial bottom');
    if (!exact) {
      // Previously visited rows retain measurements. Mounting them again
      // reports the same sizes, so RO cannot repair a stale render window.
      for (let index = 0; index < ROW_COUNT; index += 6) {
        ctx.harness.handle()!.scrollToIndex(index);
        await waitForStableGeometry(scroller, 'visit history');
      }
      const handle = ctx.harness.handle()!;
      expect(ctx.harness.getRows()).toHaveLength(ROW_COUNT);
      for (const row of ctx.harness.getRows()) expect(handle.measuredSize(row.id)).toBe(ROW_PX);
    }
    await pinToBottomAndSettle(scroller, 'initial bottom');
    controller.skipWarmup();
    compensations.length = 0;
    const top = scroller.scrollTop;
    const scrolls = vi.fn();
    scroller.addEventListener('scroll', scrolls);
    const before = ctx.harness.getRows();
    ctx.harness.setRows([...before.slice(-6), ...before.slice(0, -6)]);
    await waitForStableGeometry(scroller, 'redirected compensation');
    const viewport = scroller.getBoundingClientRect();
    const visible = [...scroller.querySelectorAll('[data-row-id]')].filter((row) => {
      const rect = row.getBoundingClientRect();
      return rect.bottom > viewport.top && rect.top < viewport.bottom;
    });
    expect(compensations).toHaveLength(1);
    expect(compensations[0].target).toBe(0);
    expect(scroller.scrollTop).toBe(top);
    expect(scrolls).not.toHaveBeenCalled();
    expect(visible.length).toBeGreaterThan(0);
    expect(rowEl(scroller, 'row-53')).not.toBeNull();
  });

  it('renders the actual viewport when the surface has no compensation consumer', async () => {
    const ctx = mountHarness({ estimate: { at: () => ROW_PX, isExact: () => true } });
    await pinToBottomAndSettle(ctx.scrollEl, 'initial bottom');
    const before = ctx.harness.getRows();
    ctx.harness.setRows([...before.slice(-6), ...before.slice(0, -6)]);
    await waitForStableGeometry(ctx.scrollEl, 'unconsumed compensation');
    expect(rowEl(ctx.scrollEl, 'row-53')).not.toBeNull();
  });

  it('skips reading-point hit tests when scrolling through exact rows', async () => {
    const { scrollEl } = mountHarness({ estimate: { at: () => ROW_PX, isExact: () => true } });
    await pinToBottomAndSettle(scrollEl, 'initial bottom');
    const hit = vi.spyOn(document, 'elementFromPoint');
    try {
      scrollEl.scrollTop -= 5;
      scrollEl.dispatchEvent(new Event('scroll'));
      expect(hit).not.toHaveBeenCalled();
    } finally {
      hit.mockRestore();
    }
  });

  async function mountPinnedList(exact: boolean) {
    const samples = vi.fn();
    const stick = createUseStickToBottomController({ onVirtualGeometry: samples });
    onTestFinished(stick.detach);
    const { harness, scrollEl } = mountHarness({
      estimate: { at: () => ROW_PX, isExact: () => exact },
      controlledHost: stick.virtualizerHost,
    });
    stick.attach(scrollEl, 'virtualizer');
    await waitForStableGeometry(scrollEl, 'initial rows');
    stick.jumpToBottom();
    await waitForStableGeometry(scrollEl, 'pinned');
    stick.skipWarmup();
    samples.mockClear();
    return { harness, scrollEl, stick, samples, start: scrollEl.scrollTop };
  }

  it('mounts the saved reading row when a replacement needs no scroll event', async () => {
    const { harness, scrollEl, stick } = await mountPinnedList(true);
    stick.readAt(1450);
    await waitForStableGeometry(scrollEl, 'reading');
    expect(rowEl(scrollEl, 'row-14')).not.toBeNull();

    harness.setListKey('replacement');
    await tick();
    stick.readAt({ list: harness.handle()!, index: 14, offset: 50 });
    await waitForStableGeometry(scrollEl, 'replacement');
    expect(scrollEl.scrollTop).toBe(1450);
    expect(rowEl(scrollEl, 'row-14')).not.toBeNull();
  });

  it('mounts only the tail when a bottom jump precedes the new spacer', async () => {
    const rendered: string[] = [];
    const stick = createUseStickToBottomController();
    onTestFinished(stick.detach);
    const { harness, scrollEl } = mountHarness({
      initialRows: [],
      estimate: { at: () => ROW_PX, isExact: () => true },
      controlledHost: stick.virtualizerHost,
      onRowRender: id => rendered.push(id),
    });
    stick.attach(scrollEl, 'virtualizer');
    await waitFor(() => harness.handle()?.getViewportSize() === VIEWPORT_PX, 'empty list');

    harness.setRows(makeRows(ROW_COUNT));
    stick.jumpToBottom({ list: harness.handle()!, lastIndex: ROW_COUNT - 1 });
    await waitForStableGeometry(scrollEl, 'new bottom');
    expect(scrollEl.scrollTop).toBe(ROW_COUNT * ROW_PX - VIEWPORT_PX);
    expect(rendered).toContain('row-59');
    expect(rendered).not.toContain('row-0');
  });

  it.each(['following', 'reading', 'reconciling', 'paused', 'measuring'] as const)(
    'accounts for a same-height live window slide while %s', async (owner) => {
      const { harness, scrollEl, stick, samples, start } = await mountPinnedList(owner !== 'measuring');
      if (owner === 'reading') stick.stopFollowing();
      if (owner === 'reconciling') onTestFinished(stick.beginContentReconciliation());
      const resume = owner === 'paused' ? stick.pauseAutoScroll() : undefined;

      // The tail grows by exactly the height removed above the viewport.
      // Even if rows need measuring, no later delivery changes the range.
      stick.markStructuralContentPending();
      const rows = harness.getRows();
      harness.setRows([...rows.slice(1), { id: 'fresh', heightPx: ROW_PX, label: 'Fresh' }]);
      await tick();
      expect(scrollEl.scrollHeight - scrollEl.clientHeight).toBe(start);
      if (owner === 'measuring') {
        expect(samples).toHaveBeenCalledWith(expect.objectContaining({ windowMeasured: false }));
      } else {
        expect(samples).not.toHaveBeenCalled();
      }
      if (owner === 'reconciling') {
        expect(scrollEl.scrollTop).toBe(start);
        return;
      }
      expect(scrollEl.scrollTop).toBe(start - ROW_PX);
      if (owner === 'reading') {
        await waitForStableGeometry(scrollEl, 'reader settled');
        expect(scrollEl.scrollTop).toBe(start - ROW_PX);
        expect(stick.owner).toBe('reading');
        return;
      }
      if (resume) {
        await raf();
        expect(scrollEl.scrollTop).toBe(start - ROW_PX);
        resume();
      }
      const steps: number[] = [];
      await waitFor(() => {
        steps.push(scrollEl.scrollTop);
        return start - scrollEl.scrollTop <= 1;
      }, 'glide to the new tail');
      expect(steps.some((top) => top > start - ROW_PX && top < start - 1)).toBe(true);
    },
  );

  it('keeps the tail pinned when an unmarked head cut and tail replacement commit together', async () => {
    const { harness, scrollEl, start } = await mountPinnedList(true);
    const rest = harness.getRows().slice(1);
    harness.setRows(rest);
    // A lookup reconciles the head cut before the rest of the update.
    expect(harness.handle()!.getTotalSize()).toBe(scrollEl.scrollHeight - ROW_PX);
    harness.setRows([...rest, { id: 'replaced', heightPx: ROW_PX, label: 'Replacement' }]);
    await tick();
    expect(scrollEl.scrollHeight - scrollEl.clientHeight).toBe(start);
    expect(scrollEl.scrollTop).toBe(start);
  });

  it('renders an offscreen edit only when that row slides into the window', async () => {
    const rendered: string[] = [];
    const isExact = vi.fn(() => true);
    const { harness, scrollEl } = mountHarness({
      estimate: { at: () => ROW_PX, isExact },
      onRowRender: (id) => rendered.push(id),
    });
    await waitForStableGeometry(scrollEl, 'mount');
    scrollEl.scrollTop = 10 * ROW_PX + 10;
    await waitForStableGeometry(scrollEl, 'mid-list');
    const before = mountedRowIndexes(scrollEl);
    const entering = before[before.length - 1] + 1;
    const rows = harness.getRows().slice();
    rows[entering] = { ...rows[entering], label: 'Edited while away' };
    rendered.length = 0;
    isExact.mockClear();
    harness.setRows(rows);
    await tick();
    expect(isExact).not.toHaveBeenCalled();
    expect(rendered).toEqual([]);

    scrollEl.scrollTop += ROW_PX;
    await waitForStableGeometry(scrollEl, 'one row later');
    expect(mountedRowIndexes(scrollEl)).toEqual([...before.slice(1), entering]);
    expect(rendered).toEqual([rows[entering].id]);
    expect(rowEl(scrollEl, rows[entering].id)?.textContent).toContain('Edited while away');
  });

  it('delivers one event-time position to the controller, list and thumb', async () => {
    const stick = createUseStickToBottomController();
    onTestFinished(() => stick.detach());
    const positions: number[] = [];
    const thumb: number[] = [];
    const { scrollEl } = mountHarness({
      controlledHost: stick.virtualizerHost,
      onscroll: (top) => positions.push(top),
    });
    stick.attach(scrollEl, 'virtualizer');
    await waitForStableGeometry(scrollEl, 'initial placement');
    stick.stopFollowing();
    const unbind = stick.overlayScrollbarControl.geometry.subscribe({
      onGeometry() {},
      onScroll(top) { thumb.push(top); },
    });
    onTestFinished(unbind);
    positions.length = 0;
    scrollEl.scrollTop = 430;
    const read = vi.spyOn(scrollEl, 'scrollTop', 'get');
    try {
      scrollEl.dispatchEvent(new Event('scroll'));
      expect(read).toHaveBeenCalledOnce();
      expect(stick.virtualizerHost.knownScrollTop()).toBe(430);
      expect(positions).toEqual([430]);
      expect(thumb).toEqual([430]);

      // The thumb sees the raw elastic sample. The rendered window
      // still belongs to the last accepted position.
      read.mockReturnValueOnce(-8);
      scrollEl.dispatchEvent(new Event('scroll'));
      expect(read).toHaveBeenCalledTimes(2);
      expect(positions).toEqual([430, 430]);
      expect(thumb).toEqual([430, -8]);
    } finally {
      read.mockRestore();
    }
  });

  it('mounts a tail-anchored subset and keeps totalSize === scrollHeight', async () => {
    const { harness, scrollEl } = mountTailHarness();
    await waitFor(() => mountedRowIndexes(scrollEl).length > 0, 'rows to mount');

    const indexes = mountedRowIndexes(scrollEl);
    // Real windowing: a subset, anchored at the tail.
    expect(indexes.length).toBeGreaterThan(0);
    expect(indexes.length).toBeLessThan(ROW_COUNT);
    expect(indexes).toContain(ROW_COUNT - 1);
    expect(indexes).not.toContain(0);

    await waitForStableGeometry(scrollEl, 'mount measurements');
    const handle = harness.handle()!;
    expect(scrollEl.scrollHeight).toBe(Math.round(handle.getTotalSize()));
    expect(handle.getViewportSize()).toBe(VIEWPORT_PX);

    // Mounted rows are measured and revealed.
    const firstMounted = scrollEl.querySelector('[data-row-index]') as HTMLElement;
    expect(getComputedStyle(firstMounted.parentElement as HTMLElement).visibility).toBe('visible');
  });

  it('isolates the row plane its rows paint in', async () => {
    // Without it WebKit composites every row after a horizontally scrolling
    // block into one pane-sized backing store (TimelineVirtualizer.svelte).
    const { scrollEl } = mountHarness();
    await waitFor(() => mountedRowIndexes(scrollEl).length > 0, 'rows to mount');
    const plane = scrollEl.querySelector('[data-virtual-row-plane]') as HTMLElement;
    expect(getComputedStyle(plane).isolation).toBe('isolate');
  });

  it('renderAll mounts every row', async () => {
    const { scrollEl } = mountHarness({ renderAll: true });
    await waitFor(
      () => mountedRowIndexes(scrollEl).length === ROW_COUNT,
      'renderAll to mount everything',
    );
  });

  it('sizes to short content, caps growth, and handles intrinsic-mode transitions', async () => {
    const resizeObserverErrors = captureResizeObserverLoopErrors();
    onTestFinished(resizeObserverErrors.stop);
    const resizeTargets = trackResizeObserverTargets();
    onTestFinished(resizeTargets.restore);
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(2),
      intrinsicViewportMaxHeight: '320px',
    });

    await waitFor(
      () => scrollEl.clientHeight === 200 && harness.handle()?.getViewportSize() === 200,
      'short intrinsic viewport',
    );
    expect(scrollEl.scrollHeight).toBe(200);
    expect(scrollEl.style.maxHeight).toBe('320px');
    const firstLimit = scrollEl.querySelector('[data-virtual-intrinsic-viewport-limit]')!;
    expect(resizeTargets.observed(scrollEl)).toBe(false);
    expect(resizeTargets.observed(firstLimit)).toBe(true);

    harness.setRows(makeRows(10));
    await waitFor(
      () => scrollEl.clientHeight === 320 && harness.handle()?.getViewportSize() === 320,
      'capped intrinsic viewport',
    );
    expect(scrollEl.scrollHeight).toBe(1000);

    harness.setIntrinsicViewportMaxHeight(undefined);
    await waitFor(
      () => scrollEl.clientHeight === VIEWPORT_PX &&
        harness.handle()?.getViewportSize() === VIEWPORT_PX,
      'fixed viewport after intrinsic opt-out',
    );
    expect(scrollEl.style.maxHeight).toBe('');
    expect(resizeTargets.observed(firstLimit)).toBe(false);
    expect(resizeTargets.observed(scrollEl)).toBe(true);

    harness.setIntrinsicViewportMaxHeight('240px');
    await waitFor(
      () => scrollEl.clientHeight === 240 && harness.handle()?.getViewportSize() === 240,
      'intrinsic viewport after re-entry',
    );
    expect(scrollEl.style.maxHeight).toBe('240px');
    const secondLimit = scrollEl.querySelector('[data-virtual-intrinsic-viewport-limit]')!;
    expect(secondLimit).not.toBe(firstLimit);
    expect(resizeTargets.observed(scrollEl)).toBe(false);
    expect(resizeTargets.observed(firstLimit)).toBe(false);
    expect(resizeTargets.observed(secondLimit)).toBe(true);
    for (let frame = 0; frame < 3; frame += 1) await raf();
    expect(resizeObserverErrors.messages).toEqual([]);
  });
});

describe('windowing', () => {
  it('never leaves a newly mounted viewport row hidden for a paint', async () => {
    const resizeObserverErrors = captureResizeObserverLoopErrors();
    onTestFinished(resizeObserverErrors.stop);
    const { scrollEl } = mountHarness({
      initialRows: makeRows(200, 10),
      bufferSize: 0,
      estimate: { at: () => 100 },
    });
    await pinToBottomAndSettle(scrollEl, 'short tail rows to settle');

    const paintedHiddenRows = new Set<string>();
    let previousHiddenRows = new Set<string>();
    let monitoring = true;
    let monitorFrame = 0;
    const sampleBeforePaint = () => {
      const viewport = scrollEl.getBoundingClientRect();
      const hiddenRows = new Set<string>();
      for (const candidate of scrollEl.querySelectorAll<HTMLElement>('[data-virtual-row]')) {
        const rect = candidate.getBoundingClientRect();
        if (
          getComputedStyle(candidate).visibility === 'hidden' &&
          rect.bottom > viewport.top &&
          rect.top < viewport.bottom
        ) {
          hiddenRows.add(
            candidate.querySelector('[data-row-id]')?.getAttribute('data-row-id') ?? 'unknown',
          );
        }
      }
      // A row hidden at two consecutive rAF boundaries was hidden through
      // the intervening paint. A first-notification row may be hidden at the
      // first boundary and still be revealed by ResizeObserver before that
      // paint, so a one-boundary sample would report a false blank.
      for (const id of hiddenRows) {
        if (previousHiddenRows.has(id)) paintedHiddenRows.add(id);
      }
      previousHiddenRows = hiddenRows;
      if (monitoring) monitorFrame = requestAnimationFrame(sampleBeforePaint);
    };
    monitorFrame = requestAnimationFrame(sampleBeforePaint);

    scrollEl.scrollTop = 0;
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'top rows to mount');
    for (let frame = 0; frame < 3; frame += 1) await raf();
    monitoring = false;
    cancelAnimationFrame(monitorFrame);

    expect([...paintedHiddenRows]).toEqual([]);
    expect(resizeObserverErrors.messages).toEqual([]);
  });

  it('evicts on scroll away and remounts on return', async () => {
    const { scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');

    // In production the controller's pin write provides the first scroll
    // input; the harness has no controller, so emulate it — assigning an
    // unchanged scrollTop (0 → 0) fires no scroll event at all.
    await pinToBottomAndSettle(scrollEl, 'bottom settle');

    scrollEl.scrollTop = 0;
    await waitFor(
      () =>
        rowEl(scrollEl, `row-${ROW_COUNT - 1}`) === null && rowEl(scrollEl, 'row-0') !== null,
      'tail to unmount at top',
    );
    // Window stays bounded: viewport + 2×buffer of ~100px rows + margin.
    expect(mountedRowIndexes(scrollEl).length).toBeLessThan(30);

    await pinToBottomAndSettle(scrollEl, 'return to bottom');
    await waitFor(
      () =>
        rowEl(scrollEl, `row-${ROW_COUNT - 1}`) !== null && rowEl(scrollEl, 'row-0') === null,
      'tail to remount at bottom',
    );
    expect(mountedRowIndexes(scrollEl).length).toBeLessThan(30);
  });
});

describe('ownership: the adapter never writes scrollTop', () => {
  it('reports an above-viewport remeasure as compensation and leaves scrollTop alone', async () => {
    const compensations: ScrollCorrection[] = [];
    const { harness, scrollEl } = mountHarness({
      onCompensation: (c) => compensations.push(c),
    });
    await waitForStableGeometry(scrollEl, 'mount');

    await pinToBottomAndSettle(scrollEl, 'bottom settle');
    const scrollTopBefore = scrollEl.scrollTop;
    compensations.length = 0;

    // A mounted row entirely above the viewport grows by 200px.
    const grownIndex = mountedRowIndexes(scrollEl)[0];
    harness.resizeRow(`row-${grownIndex}`, ROW_PX + 200);
    await waitFor(() => compensations.length > 0, 'remeasure compensation');

    expect(compensations[0].kind).toBe('remeasure-above');
    expect(compensations[0].delta).toBe(200);
    expect(compensations[0].target).toBe(scrollTopBefore + 200);
    // Single-writer: with no controller attached, nothing wrote scrollTop.
    expect(scrollEl.scrollTop).toBe(scrollTopBefore);
  });

  it('reports a head splice as compensation and keeps row DOM identity', async () => {
    const compensations: ScrollCorrection[] = [];
    const { harness, scrollEl } = mountHarness({
      onCompensation: (c) => compensations.push(c),
    });
    await waitForStableGeometry(scrollEl, 'mount');

    const row0Before = rowEl(scrollEl, 'row-0');
    compensations.length = 0;

    harness.setRows([
      { id: 'prepended', heightPx: ROW_PX, label: 'Prepended' },
      ...harness.getRows(),
    ]);
    await waitFor(() => compensations.length > 0, 'head-splice compensation');

    expect(compensations[0].kind).toBe('head-splice');
    // The new head row enters at the flat estimate until measured.
    expect(compensations[0].delta).toBe(ESTIMATE_PX);
    expect(compensations[0].target).toBe(ESTIMATE_PX);
    expect(scrollEl.scrollTop).toBe(0);

    // Keyed identity: the old first row keeps its DOM node and re-registers
    // under its shifted index.
    await waitFor(
      () => rowEl(scrollEl, 'row-0')?.getAttribute('data-row-index') === '1',
      'row-0 to re-index',
    );
    expect(rowEl(scrollEl, 'row-0')).toBe(row0Before);
    expect(rowEl(scrollEl, 'prepended')).not.toBeNull();
  });

  it('keeps the mounted row plane and surviving row coordinates stable across a head prune', async () => {
    let scrollEl: HTMLElement | undefined;
    const ctx = mountHarness({
      onCompensation: (compensation) => {
        if (scrollEl) scrollEl.scrollTop = compensation.target;
      },
    });
    scrollEl = ctx.scrollEl;
    await pinToBottomAndSettle(scrollEl, 'bottom settle');

    const tail = rowEl(scrollEl, `row-${ROW_COUNT - 1}`);
    const tailWrapper = tail?.parentElement as HTMLElement | null;
    const plane = scrollEl.querySelector('[data-virtual-row-plane]') as HTMLElement | null;
    expect(tail).not.toBeNull();
    expect(tailWrapper).not.toBeNull();
    expect(plane).not.toBeNull();
    const planePaint = getComputedStyle(plane!);
    expect(planePaint.willChange).toBe('auto');
    expect(planePaint.transform).toBe('none');
    expect(planePaint.translate).toBe('none');
    expect(planePaint.rotate).toBe('none');
    expect(planePaint.scale).toBe('none');
    const rowPaint = getComputedStyle(tailWrapper!);
    expect(rowPaint.willChange).toBe('auto');
    expect(rowPaint.transform).toBe('none');
    expect(rowPaint.translate).toBe('none');
    expect(rowPaint.rotate).toBe('none');
    expect(rowPaint.scale).toBe('none');
    expect(plane!.style.top).toMatch(/px$/);
    const localTopBefore = tailWrapper!.style.top;

    ctx.harness.setRows(ctx.harness.getRows().slice(20));
    await waitFor(
      () => rowEl(scrollEl!, `row-${ROW_COUNT - 1}`)?.getAttribute('data-row-index') === '39',
      'tail to survive the head prune',
    );
    await waitForStableGeometry(scrollEl, 'head-prune settle');

    expect(scrollEl.querySelector('[data-virtual-row-plane]')).toBe(plane);
    expect(rowEl(scrollEl, `row-${ROW_COUNT - 1}`)).toBe(tail);
    expect((tail!.parentElement as HTMLElement).style.top).toBe(localTopBefore);
    expect(scrollEl.scrollTop).toBe(scrollEl.scrollHeight - scrollEl.clientHeight);
  });

  it('keeps surviving row identity across a combined head prune and tail append', async () => {
    let scrollEl: HTMLElement | undefined;
    const ctx = mountHarness({
      onCompensation: (compensation) => {
        if (scrollEl) scrollEl.scrollTop = compensation.target;
      },
    });
    scrollEl = ctx.scrollEl;
    await pinToBottomAndSettle(scrollEl, 'bottom settle');
    const tail = rowEl(scrollEl, `row-${ROW_COUNT - 1}`);
    const tailWrapper = tail?.parentElement;
    expect(tail).not.toBeNull();
    expect(tailWrapper).not.toBeNull();
    const localTopBefore = tailWrapper!.style.top;

    ctx.harness.setRows([
      ...ctx.harness.getRows().slice(20),
      { id: 'new-tail', heightPx: ROW_PX, label: 'New tail' },
    ]);
    await waitFor(() => rowEl(scrollEl!, 'new-tail') !== null, 'new tail to mount');
    await waitForStableGeometry(scrollEl, 'combined mutation settle');

    expect(rowEl(scrollEl, `row-${ROW_COUNT - 1}`)?.parentElement).toBe(tailWrapper);
    expect(rowEl(scrollEl, `row-${ROW_COUNT - 1}`)).toBe(tail);
    expect(tailWrapper!.style.top).toBe(localTopBefore);
  });
});

describe('exact leading header', () => {
  it('holds the first loaded reading rows while prepended estimates measure', async () => {
    let scrollEl: HTMLElement | undefined;
    const ctx = mountHarness({
      headerSize: 60,
      trackReadingAnchor: () => false,
      onCompensation: (compensation) => {
        if (scrollEl) scrollEl.scrollTop = compensation.target;
      },
    });
    scrollEl = ctx.scrollEl;
    await waitForStableGeometry(scrollEl, 'header mount');
    await pinToBottomAndSettle(scrollEl, 'header bottom seed');
    scrollEl.scrollTop = 0;
    await waitFor(() => rowEl(scrollEl!, 'row-1') !== null, 'first reading rows to mount');
    await waitForStableGeometry(scrollEl, 'history head settle');

    const anchor = rowEl(scrollEl, 'row-1')!;
    const anchorTop = anchor.getBoundingClientRect().top;
    const prepended = Array.from({ length: 20 }, (_, index) => ({
      id: `prepended-${index}`,
      heightPx: ROW_PX,
      label: `Prepended ${index}`,
    }));
    ctx.harness.setRows([...prepended, ...ctx.harness.getRows()]);

    await waitFor(
      () => rowEl(scrollEl!, 'row-1')?.getAttribute('data-row-index') === '21',
      'retained reading row to re-index',
    );
    await waitForStableGeometry(scrollEl, 'prepended estimate corrections');
    expect(rowEl(scrollEl, 'row-1')).toBe(anchor);
    expect(anchor.getBoundingClientRect().top).toBeCloseTo(anchorTop, 0);
  });

  // Move and resize in the same task, before Chromium can send scrollend.
  // This exercises the same frame conversion as a slow wheel on WebKit.
  async function readingThroughHeaderResize(header = 60, next = 220, top = 416) {
    const shifts: number[] = [];
    const ctx = mountHarness({
      initialRows: makeRows(20),
      estimate: { at: () => ROW_PX },
      renderAll: true,
      headerSize: header,
      footerSize: 40,
      onCompensation: ({ delta, target }) => {
        shifts.push(delta);
        ctx.scrollEl.scrollTop = target;
      },
    });
    const { scrollEl, harness } = ctx;
    await waitForStableGeometry(scrollEl, 'reading frame');
    const list = harness.handle()!;
    scrollEl.scrollTop = top;
    scrollEl.dispatchEvent(new Event('scroll'));
    shifts.length = 0;
    harness.setHeaderSize(next);
    await tick();
    return { scrollEl, harness, list, shifts };
  }

  it('reports the same visible rows and extent as the DOM on both sides of scrollend', async () => {
    const { scrollEl, list, shifts, harness } = await readingThroughHeaderResize();
    function check(top: number, height: number) {
      expect(list.getScrollOffset()).toBe(scrollEl.scrollTop);
      expect(list.getScrollOffset()).toBe(top);
      expect(list.getTotalSize()).toBe(scrollEl.scrollHeight);
      expect(list.getScrollSize()).toBe(height);
      const index = list.findItemIndex(top);
      expect(index).toBe(3);
      const y = rowEl(scrollEl, 'row-3')!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top;
      expect(list.getItemOffset(index) - top).toBe(y);
      expect(y).toBe(-56);
    }
    check(416, 2100);
    // A second correction combines with the first one. The reader moves
    // another 10 px while the margin is still in effect.
    scrollEl.scrollTop = 406;
    scrollEl.dispatchEvent(new Event('scroll'));
    harness.setHeaderSize(190);
    await tick();
    expect(list.getItemOffset(3) - list.getScrollOffset()).toBe(-46);
    expect(shifts).toEqual([]);
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(shifts).toEqual([130]);
    expect(list.getScrollOffset()).toBe(536);
    expect(list.getItemOffset(3) - list.getScrollOffset()).toBe(-46);
    expect(scrollEl.scrollHeight).toBe(2230);
    expect(list.getTotalSize()).toBe(scrollEl.scrollHeight);
  });

  it('keeps the current line until the browser finishes the scroll, even across a long pause', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });
    const { scrollEl, list, shifts } = await readingThroughHeaderResize();
    const hold = (event: Event) => event.stopImmediatePropagation();
    scrollEl.addEventListener('scrollend', hold, true);
    onTestFinished(() => scrollEl.removeEventListener('scrollend', hold, true));
    const line = () => list.getItemOffset(3) - list.getScrollOffset();
    expect(line()).toBe(-56);

    // Simulate the browser delivering timers before the remainder of a wheel.
    const now = vi.spyOn(performance, 'now').mockReturnValue(performance.now() + 10_000);
    onTestFinished(() => now.mockRestore());
    vi.advanceTimersByTime(10_000);
    expect(shifts).toEqual([]);
    expect(scrollEl.scrollTop).toBe(416);
    expect(line()).toBe(-56);
    scrollEl.scrollTop -= 40;
    scrollEl.dispatchEvent(new Event('scroll'));
    expect(line()).toBe(-16);
    scrollEl.removeEventListener('scrollend', hold, true);
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(shifts).toEqual([160]);
    expect(scrollEl.scrollTop).toBe(536);
    expect(line()).toBe(-16);
  });

  it('releases a change when measurement saw the travel before the scroll event', async () => {
    const { scrollEl, harness, shifts } = await readingThroughHeaderResize(60, 60, 1250);
    await waitForStableGeometry(scrollEl, 'reader away from both edges');
    wheelIntent(scrollEl, -40);
    scrollEl.scrollTop -= 40;
    harness.setHeaderSize(220);
    await tick();
    expect(shifts).toEqual([]);
    expect(scrollEl.scrollTop).toBe(1210);

    await waitForStableGeometry(scrollEl, 'scrollend after measurement');
    expect(shifts).toEqual([160]);
    expect(scrollEl.scrollTop).toBe(1370);
  });

  it('counts wheel travel across a correction whose scroll event is still pending', async () => {
    const { scrollEl, harness, list, shifts } = await readingThroughHeaderResize(60, 260, 420);
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(shifts).toEqual([200]);
    expect(scrollEl.scrollTop).toBe(620);

    // Input reaches the new range before WebKit reports the +200 write.
    // A subpixel readback difference on that write is not reader travel.
    wheelIntent(scrollEl, -15);
    const echo = vi.spyOn(scrollEl, 'scrollTop', 'get').mockReturnValueOnce(620.0001);
    try {
      scrollEl.dispatchEvent(new Event('scroll'));
    } finally {
      echo.mockRestore();
    }
    scrollEl.dispatchEvent(new Event('scrollend'));
    wheelIntent(scrollEl, -15);

    // A host resize and a header measurement see 10 px each before
    // the next scroll event. Its echo contributes no further movement.
    scrollEl.scrollTop = 610;
    list.revalidate();
    scrollEl.scrollTop = 600;
    harness.setHeaderSize(360);
    await tick();
    scrollEl.dispatchEvent(new Event('scroll'));
    scrollEl.scrollTop = 595;
    scrollEl.dispatchEvent(new Event('scroll'));
    expect(shifts).toEqual([200]);

    scrollEl.scrollTop = 590;
    scrollEl.dispatchEvent(new Event('scroll'));
    expect(shifts).toEqual([200, 100]);
    expect(scrollEl.scrollTop).toBe(690);
  });

  it.each(['host', 'event'])('excludes a resize clamp from a wheel step seen first by the %s', async (first) => {
    const { scrollEl, list, shifts } = await readingThroughHeaderResize(60, 220, 700);
    wheelIntent(scrollEl, -100);
    scrollEl.style.height = '1500px';
    expect(scrollEl.scrollTop).toBe(600);
    if (first === 'host') list.revalidate();
    scrollEl.dispatchEvent(new Event('scroll'));
    expect(shifts).toEqual([]);

    scrollEl.scrollTop -= 100;
    scrollEl.dispatchEvent(new Event('scroll'));
    expect(shifts).toEqual([160]);
    expect(scrollEl.scrollTop).toBe(660);
  });

  it('restores the full range before computing an index placement', async () => {
    const { scrollEl, list, shifts } = await readingThroughHeaderResize();
    expect(shifts).toEqual([]);
    list.scrollToIndex(1, { align: 'start' });
    expect(shifts).toEqual([160]);
    expect(scrollEl.scrollTop).toBe(320);
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(rowEl(scrollEl, 'row-1')!.getBoundingClientRect().top).toBe(scrollEl.getBoundingClientRect().top);
  });

  it('keeps the first wheel step when the header shrinks before scrollend', async () => {
    const { scrollEl, harness, shifts } = await readingThroughHeaderResize(260, 260, 1700);
    const line = rowEl(scrollEl, 'row-15')!;
    const start = line.getBoundingClientRect().top;
    wheelIntent(scrollEl, -120);
    scrollEl.scrollTop -= 120;
    scrollEl.dispatchEvent(new Event('scroll'));
    harness.setHeaderSize(60);
    await tick();

    expect(shifts).toEqual([]);
    expect(line.getBoundingClientRect().top - start).toBe(120);
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(shifts).toEqual([-200]);
    expect(line.getBoundingClientRect().top - start).toBe(120);
  });

  it('keeps unreported travel through the clamp when returning a shrink near the bottom', async () => {
    const { scrollEl, list, shifts } = await readingThroughHeaderResize(220, 60, 1590);
    expect(shifts).toEqual([]);
    expect(scrollEl.scrollHeight).toBe(2260);
    scrollEl.scrollTop += 20;
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(shifts).toEqual([-160]);
    expect(scrollEl.scrollHeight).toBe(2100);
    expect(list.getScrollOffset()).toBe(1450);
    expect(scrollEl.scrollTop).toBe(1450);
  });

  it('keeps the reader at the same line when the keyed list remounts on the same scroller', async () => {
    const { scrollEl, harness, shifts, list } = await readingThroughHeaderResize();
    expect(shifts).toEqual([]);
    harness.setListKey('remount');
    await tick();
    expect(harness.handle()).not.toBe(list);
    await waitForStableGeometry(scrollEl, 'remounted list');
    expect(shifts).toEqual([160]);
    expect(rowEl(scrollEl, 'row-3')!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top).toBe(-56);
  });

  it('does not apply a former list correction to the next thread placement', async () => {
    const { scrollEl, harness, shifts } = await readingThroughHeaderResize();
    expect(shifts).toEqual([]);
    harness.setListKey('next thread');
    harness.setHeaderSize(80);
    harness.setRows(makeRows(20).map((row) => ({ ...row, id: 'next-' + row.id })));
    await tick();
    harness.handle()!.scrollToIndex(2, { align: 'start' });
    scrollEl.dispatchEvent(new Event('scrollend'));
    await waitForStableGeometry(scrollEl, 'next thread');
    expect(scrollEl.scrollTop).toBe(280);
    expect(rowEl(scrollEl, 'next-row-2')!.getBoundingClientRect().top).toBe(scrollEl.getBoundingClientRect().top);
  });

  it('restores the full range on pause release after a clamp during follow', async () => {
    const stick = createUseStickToBottomController();
    onTestFinished(() => stick.detach());
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(20),
      estimate: { at: () => ROW_PX },
      renderAll: true,
      headerSize: 60,
      footerSize: 200,
      controlledHost: stick.virtualizerHost,
    });
    stick.attach(scrollEl, 'virtualizer');
    await waitForStableGeometry(scrollEl, 'before layout pause');
    stick.jumpToBottom();
    const release = stick.pauseAutoScroll();
    harness.setFooterSize(40);
    await tick();
    expect(scrollEl.scrollTop).toBe(1500);
    scrollEl.dispatchEvent(new Event('scroll'));
    expect(stick.owner).toBe('following');
    harness.setHeaderSize(220);
    await tick();
    release();
    expect(harness.handle()!.getTotalSize()).toBe(2260);
    expect(scrollEl.scrollTop).toBe(1660);
  });

  it('lets a native wheel finish the last pixels after follow resumes inside the landing tolerance', async () => {
    const stick = createUseStickToBottomController();
    onTestFinished(() => stick.detach());
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(20),
      estimate: { at: () => ROW_PX },
      renderAll: true,
      headerSize: 60,
      controlledHost: stick.virtualizerHost,
    });
    stick.attach(scrollEl, 'virtualizer');
    await waitForStableGeometry(scrollEl, 'wheel landing');
    const end = scrollEl.scrollHeight - scrollEl.clientHeight;
    const step = (top: number) => {
      scrollEl.scrollTop = top;
      scrollEl.dispatchEvent(new Event('scroll'));
    };
    stick.readAt(end - 120);
    wheelIntent(scrollEl, 330);
    step(end - 100);
    harness.setHeaderSize(220);
    await tick();
    expect(stick.owner).toBe('reading');
    expect(scrollEl.scrollTop).toBe(end - 100);

    // A scroll write here would terminate the browser's animation.
    step(end - 3);
    expect(stick.owner).toBe('following');
    expect(scrollEl.scrollTop).toBe(end - 3);
    step(end);
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(scrollEl.scrollTop).toBe(end + 160);
    expect(scrollEl.scrollHeight - scrollEl.clientHeight).toBe(scrollEl.scrollTop);
  });

  for (const action of ['placement', 'relative', 'follow', 'shrink'] as const) {
    it(`reconciles a pending layout shift with the controller on ${action}`, async () => {
      const stick = createUseStickToBottomController();
      onTestFinished(() => stick.detach());
      const shrinking = action === 'shrink';
      const { harness, scrollEl } = mountHarness({
        initialRows: makeRows(20),
        estimate: { at: () => ROW_PX },
        renderAll: true,
        headerSize: shrinking ? 220 : 60,
        footerSize: 40,
        controlledHost: stick.virtualizerHost,
      });
      stick.attach(scrollEl, 'virtualizer');
      await waitForStableGeometry(scrollEl, 'initial controlled list');
      const list = harness.handle()!;
      const start = shrinking ? 1590 : 416;
      stick.readAt(start + 10);
      scrollEl.scrollTop = start;
      scrollEl.dispatchEvent(new Event('scroll'));
      harness.setHeaderSize(shrinking ? 60 : 220);
      await tick();
      expect(list.getScrollOffset()).toBe(start);
      expect(list.getTotalSize()).toBe(shrinking ? 2260 : 2100);
      if (action === 'placement') stick.readAt(200);
      if (action === 'relative') stick.readAt(() => scrollEl.scrollTop + 40);
      if (action === 'follow') stick.followReplacement();
      if (shrinking) {
        scrollEl.scrollTop += 20;
        scrollEl.dispatchEvent(new Event('scrollend'));
      }
      expect(list.getTotalSize()).toBe(shrinking ? 2100 : 2260);
      const expected = { placement: 200, relative: 616, shrink: 1450, follow: 576 }[action];
      expect(list.getScrollOffset()).toBe(expected);
      expect(scrollEl.scrollTop).toBe(expected);
      scrollEl.dispatchEvent(new Event('scrollend'));
      expect(scrollEl.scrollTop).toBe(expected);
    });
  }

  it('keeps transcript identity and reading geometry stable across prepend and header resize', async () => {
    let scrollEl: HTMLElement | undefined;
    const ctx = mountHarness({
      headerSize: 60,
      onCompensation: (compensation) => {
        if (scrollEl) scrollEl.scrollTop = compensation.target;
      },
    });
    scrollEl = ctx.scrollEl;
    await waitForStableGeometry(scrollEl, 'header mount');
    await pinToBottomAndSettle(scrollEl, 'header bottom seed');
    scrollEl.scrollTop = 0;
    await waitFor(
      () => scrollEl!.querySelector('[data-virtual-header]') !== null,
      'header to enter the mounted window',
    );
    await waitForStableGeometry(scrollEl, 'header head settle');

    const handle = ctx.harness.handle()!;
    const header = scrollEl.querySelector('[data-virtual-header]') as HTMLElement;
    expect(header.getBoundingClientRect().height).toBe(60);
    expect(handle.getItemOffset(0)).toBe(60);
    expect(handle.findItemIndex(20)).toBe(0);
    expect(handle.keyAt(20)).toBe('row-0');

    scrollEl.scrollTop = 860;
    await waitFor(() => handle.getScrollOffset() === 860, 'reading scroll input');
    await waitForStableGeometry(scrollEl, 'reading position');
    const readingRow = [...scrollEl.querySelectorAll<HTMLElement>('[data-row-id]')].find((row) => {
      const rect = row.getBoundingClientRect();
      return rect.top >= 100 && rect.bottom <= VIEWPORT_PX - 100;
    });
    expect(readingRow).toBeDefined();
    const readingId = readingRow!.dataset.rowId!;
    const readingIndex = Number(readingRow!.dataset.rowIndex);
    const readingTop = readingRow!.getBoundingClientRect().top;

    ctx.harness.setRows([
      { id: 'prepended-a', heightPx: ROW_PX, label: 'Prepended A' },
      { id: 'prepended-b', heightPx: ROW_PX, label: 'Prepended B' },
      ...ctx.harness.getRows(),
    ]);
    await waitFor(
      () => rowEl(scrollEl!, readingId)?.getAttribute('data-row-index') === String(readingIndex + 2),
      'reading row to re-index after prepend',
    );
    await waitForStableGeometry(scrollEl, 'prepended rows to measure');
    expect(rowEl(scrollEl, readingId)).toBe(readingRow);
    expect(readingRow!.getBoundingClientRect().top).toBeCloseTo(readingTop, 0);

    const totalBeforeResize = handle.getTotalSize();
    ctx.harness.setHeaderSize(24);
    await waitFor(() => handle.getTotalSize() === totalBeforeResize - 36, 'header resize');
    await waitForStableGeometry(scrollEl, 'header resize settle');
    expect(readingRow!.getBoundingClientRect().top).toBeCloseTo(readingTop, 0);
    expect(handle.getTotalSize()).toBe(totalBeforeResize - 36);
    expect(handle.getItemOffset(0)).toBe(24);
    expect(handle.keyAt(30)).toBe('prepended-a');

    scrollEl.scrollTop = 0;
    await waitFor(
      () =>
        (scrollEl!.querySelector('[data-virtual-header]') as HTMLElement | null)
          ?.getBoundingClientRect().height === 24,
      'resized header to re-enter the mounted window',
    );
  });
});

describe('head-splice hold and authored writes', () => {
  // A head splice holds the retained reading row while the inserted rows
  // measure. The hold is valid only against the position it was taken at:
  // a write the scroll owner places anywhere else (a bottom pin, a
  // restore, a redirected compensation) owns the viewport from then on,
  // and no later correction may pull it back.
  const TAKEOVER_PX = 150;

  async function mountReadingAtHead(
    write: (compensation: ScrollCorrection) => number = (c) => c.target,
    afterWrite: (compensation: ScrollCorrection) => void = () => {},
  ) {
    const compensations: ScrollCorrection[] = [];
    const ctx = mountHarness({
      // The header offsets the splice so a still-unmeasured inserted row
      // spans the viewport top: the case only the hold corrects.
      headerSize: 60,
      // The controller's topology: every write goes through the owner and
      // its readback is forwarded.
      onCompensation: (c) => {
        compensations.push(c);
        ctx.scrollEl.scrollTop = write(c);
        afterWrite(c);
      },
    });
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom seed');
    scrollEl.scrollTop = 0;
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'head rows to mount');
    await waitForStableGeometry(scrollEl, 'head settle');
    compensations.length = 0;
    const authoredWrite = (top: number) => {
      scrollEl.scrollTop = top;
      harness.externalWrite(scrollEl.scrollTop, 'place');
    };
    const prepend = () =>
      harness.setRows([
        ...Array.from({ length: 20 }, (_, index) => ({
          id: `prepended-${index}`,
          heightPx: ROW_PX,
          label: `Prepended ${index}`,
        })),
        ...harness.getRows(),
      ]);
    const viewportTop = (id: string) =>
      rowEl(scrollEl, id)!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top;
    return { harness, scrollEl, compensations, authoredWrite, prepend, viewportTop };
  }

  it('keeps the hold across its own compensation writes', async () => {
    const { scrollEl, compensations, prepend, viewportTop } = await mountReadingAtHead();
    const readingTop = viewportTop('row-1');

    prepend();
    await waitForStableGeometry(scrollEl, 'prepended estimates measure');

    expect(compensations.some((c) => c.kind === 'head-splice')).toBe(true);
    expect(viewportTop('row-1')).toBeCloseTo(readingTop, 0);
  });

  it('ends the hold when the owner writes elsewhere after the splice', async () => {
    const { scrollEl, compensations, authoredWrite, prepend, viewportTop } =
      await mountReadingAtHead();

    prepend();
    await tick();
    expect(compensations.some((c) => c.kind === 'head-splice')).toBe(true);
    // The pin: the owner moves the viewport before the inserted rows
    // measure, as restore's bottom pin does after a cache-refresh prepend.
    authoredWrite(scrollEl.scrollTop + TAKEOVER_PX);
    const pinnedTop = viewportTop('row-3');
    const afterPin = compensations.length;
    await waitForStableGeometry(scrollEl, 'prepended estimates measure');

    expect(compensations.slice(afterPin).filter((c) => c.kind === 'head-splice')).toEqual([]);
    expect(viewportTop('row-3')).toBeCloseTo(pinnedTop, 0);
  });

  it('holds the position the owner wrote just before the splice', async () => {
    const { scrollEl, authoredWrite, prepend, viewportTop } = await mountReadingAtHead();

    // Same task, before the write's scroll event: the hold must be taken
    // at the written position, not at the last scroll input's.
    authoredWrite(TAKEOVER_PX);
    const writtenTop = viewportTop('row-3');
    prepend();
    await waitForStableGeometry(scrollEl, 'prepended estimates measure');

    expect(viewportTop('row-3')).toBeCloseTo(writtenTop, 0);
  });

  it('ends the hold when the owner redirects a compensation it was handed', async () => {
    // Pinned intent redirects a remeasure to the bottom: the write lands
    // somewhere other than the target the virtualizer requested.
    let redirect = false;
    let redirected: { index: number; top: number } | undefined;
    const ctx = await mountReadingAtHead(
      (c) => (redirect && c.kind === 'remeasure-above' ? c.target + TAKEOVER_PX : c.target),
      (c) => {
        if (!redirect || c.kind !== 'remeasure-above') return;
        ctx.harness.externalWrite(ctx.scrollEl.scrollTop, 'place');
        redirect = false;
        redirected = { index: ctx.compensations.length, top: ctx.viewportTop('row-3') };
      },
    );

    ctx.prepend();
    await tick();
    expect(ctx.compensations.some((c) => c.kind === 'head-splice')).toBe(true);
    redirect = true;
    await waitFor(() => redirected !== undefined, 'a remeasure compensation to redirect');
    await waitForStableGeometry(ctx.scrollEl, 'prepended estimates measure');

    expect(
      ctx.compensations.slice(redirected!.index).filter((c) => c.kind === 'head-splice'),
    ).toEqual([]);
    expect(ctx.viewportTop('row-3')).toBeCloseTo(redirected!.top, 0);
  });

  it('ends the hold on a glide made of pixel-sized writes', async () => {
    const { scrollEl, compensations, authoredWrite, prepend, viewportTop } =
      await mountReadingAtHead();

    prepend();
    await tick();
    // A spring at a high refresh rate moves about a pixel per frame: no
    // single step is a takeover by size, the travel is. It travels past
    // the inserted rows, as the pin does, so none spans the viewport top.
    for (let step = 0; step < TAKEOVER_PX; step++) authoredWrite(scrollEl.scrollTop + 1);
    const glidedTop = viewportTop('row-3');
    const afterGlide = compensations.length;
    await waitForStableGeometry(scrollEl, 'prepended estimates measure');

    expect(compensations.slice(afterGlide).filter((c) => c.kind === 'head-splice')).toEqual([]);
    expect(viewportTop('row-3')).toBeCloseTo(glidedTop, 0);
  });

  it('preserves an unobserved user scroll when a head splice lands before its scroll event', async () => {
    const { scrollEl, prepend, viewportTop } = await mountReadingAtHead();
    const readingTop = viewportTop('row-1');
    const USER_SCROLL_PX = 20;

    // Move the scroller without forwarding noteScrollTopWritten or awaiting
    // the scroll event, modeling a wheel tick arriving right before a prepend.
    scrollEl.scrollTop += USER_SCROLL_PX;
    prepend();
    await waitForStableGeometry(scrollEl, 'unobserved scroll plus prepended estimates');

    // Settled reading position must reflect the +20px user scroll rather than
    // pulling row-1 back to its pre-scroll viewport offset.
    expect(viewportTop('row-1')).toBeCloseTo(readingTop - USER_SCROLL_PX, 0);
  });

  it('classifies a mid-list insertion against live scrollTop after undelivered scroll up or down', async () => {
    const { harness, scrollEl, viewportTop } = await mountReadingAtHead();
    const handle = harness.handle()!;

    // Direction 1: last reported scrollTop is 300 (row-2 at offset 260..360);
    // user scrolls UP to 80 (row-0 at offset 60..160) without a scroll event,
    // and a row is inserted at index 2 (below live 80, above stale 300).
    scrollEl.scrollTop = 300;
    await waitFor(() => handle.getScrollOffset() === 300, 'scroll settle at 300');
    await waitForStableGeometry(scrollEl, 'settle at 300');

    scrollEl.scrollTop = 80;
    const rowsBeforeUp = harness.getRows();
    harness.setRows([
      ...rowsBeforeUp.slice(0, 2),
      { id: 'mid-insert-below', heightPx: ROW_PX, label: 'Mid Below' },
      ...rowsBeforeUp.slice(2),
    ]);
    await waitForStableGeometry(scrollEl, 'mid-list insert after undelivered scroll up');
    expect(scrollEl.scrollTop).toBeCloseTo(80, 0);

    // Direction 2: last reported scrollTop is 80; user scrolls DOWN to 360
    // (row-2) without a scroll event, and a row is inserted at index 2 (above
    // live 360, below stale 80). Row-2 must stay stationary in the viewport.
    scrollEl.scrollTop = 80;
    await waitFor(() => handle.getScrollOffset() === 80, 'scroll settle at 80');
    await waitForStableGeometry(scrollEl, 'settle at 80');

    scrollEl.scrollTop = 360;
    const row2TopBefore = viewportTop('row-2');
    const rowsBeforeDown = harness.getRows();
    harness.setRows([
      ...rowsBeforeDown.slice(0, 2),
      { id: 'mid-insert-above', heightPx: ROW_PX, label: 'Mid Above' },
      ...rowsBeforeDown.slice(2),
    ]);
    await waitForStableGeometry(scrollEl, 'mid-list insert after undelivered scroll down');
    expect(viewportTop('row-2')).toBeCloseTo(row2TopBefore, 0);
  });
});

describe('content geometry target contract', () => {
  it('matches the DOM bottom through composer padding, header, and short-content transitions', async () => {
    const samples: ContentGeometrySample[] = [];
    const ctx = mountHarness({
      headerSize: 60,
      onContentGeometry: (sample) => samples.push(sample),
    });
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'target-contract mount');

    function assertLatestTarget(label: string): void {
      const sample = samples.at(-1);
      expect(sample, `${label}: geometry sample`).toBeDefined();
      expect(sample?.viewportHeight, `${label}: content-box viewport`).toBeTypeOf('number');
      if (!sample || sample.viewportHeight === undefined) return;
      const sampleTarget = Math.max(0, sample.height - sample.viewportHeight);
      const domTarget = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
      expect(sampleTarget, `${label}: sample target`).toBeCloseTo(domTarget, 0);
    }

    assertLatestTarget('header baseline');

    // Production composer clearance is padding on the scroller. Its
    // padding box (clientHeight) stays fixed while the RO content-box
    // viewport shrinks by the padding delta.
    const baselineClientHeight = scrollEl.clientHeight;
    const baselineSampleCount = samples.length;
    scrollEl.style.paddingBottom = '160px';
    await waitFor(() => samples.length > baselineSampleCount, 'composer grow sample');
    expect(scrollEl.clientHeight).toBe(baselineClientHeight);
    assertLatestTarget('composer grow');

    const grownSampleCount = samples.length;
    scrollEl.style.paddingBottom = '40px';
    await waitFor(() => samples.length > grownSampleCount, 'composer shrink sample');
    expect(scrollEl.clientHeight).toBe(baselineClientHeight);
    assertLatestTarget('composer shrink');

    const headerSampleCount = samples.length;
    harness.setHeaderSize(24);
    await waitFor(() => samples.length > headerSampleCount, 'header resize sample');
    await waitForStableGeometry(scrollEl, 'header resize target settle');
    assertLatestTarget('header resize');

    const shortSampleCount = samples.length;
    harness.setRows(makeRows(2));
    await waitFor(() => samples.length > shortSampleCount, 'short-content sample');
    await waitForStableGeometry(scrollEl, 'short-content settle');
    assertLatestTarget('short content');
    expect(Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight)).toBe(0);
  });
});

describe('straddling-row attribution (reading anchor)', () => {
  // A tall row spanning the viewport top is the one row whole-row
  // [index, height] can't classify: growth in its off-screen-above part
  // shifts everything visible down; growth below the top is ordinary
  // reflow. The adapter measures the split against a hit-tested anchor and
  // the engine folds the bounded result into the same compensation.
  //
  // Fixture: 10 short rows (1000px), then one 1200px row split into a
  // 400px head and an 800px body, then more short rows. At scrollTop 1500
  // the tall row spans [1000, 2200) and the viewport top sits 500px into
  // it — inside the BODY, 100px past the head. Growing the head therefore
  // pushes the reading position down by exactly the head's growth.
  const SHORT_PX = 100;
  const TALL_PX = 1200;
  const HEAD_PX = 400;
  const TALL_INDEX = 10;
  const STRADDLE_SCROLL_TOP = 1500;

  function straddleRows(clipContentPx?: number): HarnessRow[] {
    return [
      ...Array.from({ length: TALL_INDEX }, (_, i) => ({
        id: `row-${i}`,
        heightPx: SHORT_PX,
        label: `Row ${i}`,
      })),
      { id: 'tall', heightPx: TALL_PX, headPx: HEAD_PX, label: 'Tall', clipContentPx },
      ...Array.from({ length: 20 }, (_, i) => ({
        id: `row-${TALL_INDEX + 1 + i}`,
        heightPx: SHORT_PX,
        label: `Row ${TALL_INDEX + 1 + i}`,
      })),
    ];
  }

  async function mountStraddled(trackReadingAnchor?: () => boolean, clipContentPx?: number) {
    const compensations: ScrollCorrection[] = [];
    const { harness, scrollEl } = mountHarness({
      initialRows: straddleRows(clipContentPx),
      onCompensation: (c) => compensations.push(c),
      trackReadingAnchor,
    });
    await waitForStableGeometry(scrollEl, 'mount');
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP;
    await waitFor(() => rowEl(scrollEl, 'tall') !== null, 'tall row to mount');
    await waitForStableGeometry(scrollEl, 'straddle settle');
    // Sanity: the fixture really does straddle the viewport top.
    const handle = harness.handle()!;
    const top = handle.getItemOffset(TALL_INDEX);
    expect(top).toBeLessThan(scrollEl.scrollTop);
    expect(top + TALL_PX).toBeGreaterThan(scrollEl.scrollTop);
    const rect = scrollEl.getBoundingClientRect();
    const hit = document.elementFromPoint(rect.left + rect.width / 2, rect.top + 1);
    expect(hit?.closest('[data-row-id]')?.getAttribute('data-row-id')).toBe('tall');
    compensations.length = 0;
    return { harness, scrollEl, compensations };
  }

  it('compensates growth that landed above the reading position', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    const scrollTopBefore = scrollEl.scrollTop;

    harness.growRowHead('tall', 60);
    await waitFor(() => compensations.length > 0, 'straddle compensation');

    const total = compensations.reduce((sum, c) => sum + c.delta, 0);
    expect(total).toBe(60);
    // Still an observation, never a write — the adapter's ownership
    // contract is unchanged by sub-row attribution.
    expect(scrollEl.scrollTop).toBe(scrollTopBefore);
  });

  it('compensates nothing when the growth landed below the reading position', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();

    // Grow the row's TAIL instead: total height up, head unchanged, so
    // nothing above the reading position moved.
    harness.resizeRow('tall', TALL_PX + 60);
    await waitForStableGeometry(scrollEl, 'tail growth settle');

    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);
  });

  it('reports nothing while the viewport top is not a reading position', async () => {
    // trackReadingAnchor false models the controller holding bottom-follow
    // intent: the per-beat pin write already absorbs the growth, so no
    // anchor is sampled and the engine falls back to attributing nothing.
    const { harness, scrollEl, compensations } = await mountStraddled(() => false);

    harness.growRowHead('tall', 60);
    await waitForStableGeometry(scrollEl, 'growth while following');

    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);
  });

  it('drops a live anchor the moment bottom-follow intent is regained', async () => {
    // Follow can resume without another scroll event or measurement.
    let tracking = true;
    const { harness, compensations } = await mountStraddled(() => tracking);

    tracking = false;
    harness.growRowHead('tall', 60);
    await raf();
    await raf();
    await raf();

    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);
  });

  it('does not read a scroll inside the straddling row as growth above the reader', async () => {
    // An activity run's clip scrolls in place: its content moves within the
    // row with no scroll event on the timeline. Scrolled up (a row above
    // brought into view), the element at the viewport top moves down inside
    // its row; measured against the old sample, the row's next growth below
    // the reader would be compensated as growth above it, pushing the row
    // the reader just opened up the screen by its whole growth.
    const { harness, scrollEl, compensations } = await mountStraddled(undefined, 2000);
    const clip = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-clip]')!;
    clip.scrollTop = 300;
    await raf();
    await raf();
    // A timeline scroll samples the anchor over the scrolled clip.
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP + 1;
    await waitForStableGeometry(scrollEl, 'resample over the clip');
    const rect = scrollEl.getBoundingClientRect();
    const hit = document.elementFromPoint(rect.left + rect.width / 2, rect.top + 1);
    expect(hit?.hasAttribute('data-clip-block')).toBe(true);

    clip.scrollTop = 150;
    await raf();
    await raf();
    compensations.length = 0;
    harness.resizeRow('tall', TALL_PX + 60);
    await waitForStableGeometry(scrollEl, 'growth below the reader');

    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);
  });

  it('tracks the overflowing clip itself through an inner scroll and a resize above it', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled(undefined, 2000);
    const clip = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-clip]')!;
    clip.scrollTop = 100;
    clip.firstElementChild!.setAttribute('style', 'height: 90px');
    await waitForStableGeometry(scrollEl, 'inner scroll and reflow');
    expect(compensations).toHaveLength(0);

    harness.growRowHead('tall', 60);
    await waitForStableGeometry(scrollEl, 'growth above the clip');
    expect(compensations.map(c => c.delta)).toEqual([60]);
  });

  it('tracks the text inside a clip while its contents fit', async () => {
    const { scrollEl, compensations } = await mountStraddled(undefined, 600);
    const clip = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-clip]')!;
    expect(clip.scrollHeight).toBe(clip.clientHeight);
    clip.firstElementChild!.setAttribute('style', 'height: 90px');
    await waitForStableGeometry(scrollEl, 'reflow inside the uncapped clip');
    expect(compensations.map(c => c.delta)).toEqual([40]);
  });

  it('keeps the first scroll local when a clip starts overflowing', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled(undefined, 600);
    const clip = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-clip]')!;
    const tail = document.createElement('div');
    tail.style.height = '300px';
    clip.append(tail);
    clip.scrollTop = 100;
    await waitForStableGeometry(scrollEl, 'first inner scroll');
    expect(clip.scrollTop).toBe(100);
    expect(compensations).toHaveLength(0);
    harness.growRowHead('tall', 60);
    await waitForStableGeometry(scrollEl, 'growth above the newly scrolling clip');
    expect(compensations.map(c => c.delta)).toEqual([60]);
  });

  it('keeps the reader in place after a sideways scroll beside the anchor in its row', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    const row = rowEl(scrollEl, 'tall')!;
    // A code block in the row that scrolls sideways: it moves nothing vertically.
    const code = document.createElement('div');
    code.style.cssText = 'position:absolute;left:0;top:0;width:100px;height:20px;overflow-x:auto;overflow-y:hidden';
    const wide = document.createElement('div');
    wide.style.cssText = 'width:1000px;height:20px';
    code.appendChild(wide);
    row.appendChild(code);
    code.scrollLeft = 200;
    await raf();
    await raf();
    expect(code.scrollLeft).toBe(200);
    compensations.length = 0;
    harness.growRowHead('tall', 60);
    await waitForStableGeometry(scrollEl, 'head growth after a sideways scroll');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(60);
  });

  it('keeps the reader in place after a textarea scroll beside the anchor in its row', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    const row = rowEl(scrollEl, 'tall')!;
    const area = document.createElement('textarea');
    area.style.cssText = 'position:absolute;left:0;top:0;width:100px;height:40px';
    area.value = Array.from({ length: 40 }, (_, i) => `line ${i}`).join('\n');
    row.appendChild(area);
    area.scrollTop = 120;
    await raf();
    await raf();
    expect(area.scrollTop).toBeGreaterThan(0);
    compensations.length = 0;
    harness.growRowHead('tall', 60);
    await waitForStableGeometry(scrollEl, 'head growth after a textarea scroll');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(60);
  });

  it('re-anchors between passes so successive growths each compensate once', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    const scrollTopBefore = scrollEl.scrollTop;

    for (const by of [40, 30, 50]) {
      compensations.length = 0;
      harness.growRowHead('tall', by);
      await waitFor(() => compensations.length > 0, `growth of ${by}`);
      await waitForStableGeometry(scrollEl, `settle after ${by}`);
      expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(by);
    }
    // The anchor is re-sampled post-flush, so nothing accumulated across
    // passes and the adapter still never wrote.
    expect(scrollEl.scrollTop).toBe(scrollTopBefore);
  });

  it('compensates head growth immediately after scrolling inside a tall row', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();

    // Move inside the same tall row and trigger head growth on the very next
    // frame without waiting out any artificial cooldown.
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP + 24;
    await raf();
    compensations.length = 0;

    harness.growRowHead('tall', 55);
    await waitFor(() => compensations.length > 0, 'immediate post-scroll head growth compensation');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(55);
  });

  it.each([
    { resize: 640, scrollUp: 5, expected: 640 },
    { resize: -320, scrollUp: 5, expected: -320 },
    { resize: 640, scrollUp: 250, expected: 0 }, // The reader moved into the head.
  ])('compensates $expected px when scrolling up $scrollUp px during a $resize px resize', async ({
    resize, scrollUp, expected,
  }) => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    // Deliver the scroll after the image changes size but before ResizeObserver.
    harness.growRowHead('tall', resize);
    await tick();
    scrollEl.scrollTop -= scrollUp;
    scrollEl.dispatchEvent(new Event('scroll'));
    await waitForStableGeometry(scrollEl, 'scroll during head resize');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(expected);
  });

  it('keeps the reading position when a new reply arrives during head growth', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    harness.growRowHead('tall', 640);
    harness.setRows([...harness.getRows(), { id: 'reply', heightPx: SHORT_PX, label: 'Reply' }]);
    await waitForStableGeometry(scrollEl, 'append during head growth');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(640);
  });

  it.each([
    ['inside', 9],
    ['into', 18],
  ] as const)('keeps travel %s a paragraph margin when the head shrinks in the same frame', async (_, start) => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    const row = rowEl(scrollEl, 'tall')!;
    const body = row.querySelector<HTMLElement>('[data-row-body]')!;
    body.style.marginTop = '16px';
    body.textContent = 'Reading here';
    // This moves the body inside an unchanged row. Account for the
    // setup reflow before placing the reader beside the new margin.
    await waitForStableGeometry(scrollEl, 'new paragraph margin');
    expect(compensations.map(c => c.delta)).toEqual([16]);
    compensations.length = 0;
    const top = TALL_INDEX * SHORT_PX + HEAD_PX + start;
    scrollEl.scrollTop = top;
    await waitForStableGeometry(scrollEl, 'reading point by the margin');
    const rect = scrollEl.getBoundingClientRect();
    expect(document.elementFromPoint(rect.left + rect.width / 2, rect.top + 1)).toBe(start < 16 ? row : body);
    await new Promise<void>((resolve) => {
      requestAnimationFrame(() => {
        scrollEl.scrollTop -= 5;
        harness.growRowHead('tall', -190);
        resolve();
      });
    });
    await waitForStableGeometry(scrollEl, 'head shrink during scroll');

    expect(compensations.map((c) => c.delta)).toEqual([-190]);
    expect(compensations[0].target).toBe(top - 5 - 190);
  });

  async function followTallRow() {
    const stick = createUseStickToBottomController();
    const { harness, scrollEl } = mountHarness({
      initialRows: straddleRows().slice(0, TALL_INDEX + 1),
      renderAll: true,
      controlledHost: stick.virtualizerHost,
    });
    stick.attach(scrollEl, 'virtualizer');
    onTestFinished(stick.detach);
    await waitForStableGeometry(scrollEl, 'last message measured');
    stick.jumpToBottom();
    await waitForStableGeometry(scrollEl, 'following at the bottom');
    expect(stick.isSticky).toBe(true);
    const body = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-body]')!;
    return { stick, harness, scrollEl, body };
  }

  it('holds the line under a finger before the first drag without making a tap leave follow', async () => {
    const { stick, harness, scrollEl, body } = await followTallRow();
    await waitFor(() => stick.isWarm, 'the bottom follow glide is ready');
    stick.markStructuralContentPending();
    const start = body.getBoundingClientRect().top;
    scrollEl.dispatchEvent(new TouchEvent('touchstart'));
    harness.growRowHead('tall', 160);
    await raf();
    await raf();
    expect(body.getBoundingClientRect().top).toBe(start);
    expect(stick.isSticky).toBe(true);
    scrollEl.dispatchEvent(new TouchEvent('touchend'));
    expect(stick.isSticky).toBe(true);
  });

  it.each([
    { delta: 160, lead: 0 },
    { delta: -160, lead: 0 },
    { delta: 55, lead: 120 },
  ])('holds the line through a $delta px resize on the first wheel off the bottom ($lead px ahead)', async ({ delta, lead }) => {
    const { stick, harness, scrollEl, body } = await followTallRow();
    const start = body.getBoundingClientRect().top;
    expect(start).toBeLessThan(scrollEl.getBoundingClientRect().top);
    const top = scrollEl.scrollTop;
    // Native scrolling may already have moved the text when the wheel
    // hands it to the reader. Resize before the first scroll event.
    await raf();
    scrollEl.scrollTop -= lead;
    wheelIntent(scrollEl, -90);
    expect(stick.isSticky).toBe(false);
    // An end queued by the previous follow write can arrive before
    // this gesture has moved the viewport.
    if (!lead) scrollEl.dispatchEvent(new Event('scrollend'));
    harness.growRowHead('tall', delta);
    await raf();
    await raf();
    expect(body.getBoundingClientRect().top).toBe(start + lead);
    if (!lead) expect(scrollEl.scrollTop).toBe(top);
    scrollEl.scrollTop -= 90;
    await waitForStableGeometry(scrollEl, 'first wheel through resize');
    expect(body.getBoundingClientRect().top).toBe(start + lead + 90);
  });

  async function mountMeasuredRows() {
    const { harness, scrollEl } = mountHarness({
      initialRows: straddleRows(), renderAll: true,
      onCompensation: ({ target }) => { scrollEl.scrollTop = target; },
    });
    await waitForStableGeometry(scrollEl, 'all rows measured');
    return { harness, scrollEl };
  }

  it.each([
    { step: 12, delta: 160, offset: 0, observed: false },
    { step: 12, delta: -160, offset: 3, observed: false },
    { step: 12, delta: -160, offset: 0, observed: true },
    { step: 12, delta: 160, offset: 3, observed: true },
    { step: 180, delta: 160, offset: 0, observed: false },
    { step: 180, delta: -60, offset: 3, observed: true },
  ])('preserves a $step px move into or past a resizing row (change $delta, event $observed)', async ({ step, delta, offset, observed }) => {
    const { harness, scrollEl } = await mountMeasuredRows();
    const crossing = step > SHORT_PX;
    const next = rowEl(scrollEl, crossing ? 'row-12' : 'row-11')!;
    scrollEl.scrollTop = TALL_INDEX * SHORT_PX + TALL_PX + (crossing ? SHORT_PX : 0) + offset;
    await waitForStableGeometry(scrollEl, 'at the start of the next row');
    const before = next.getBoundingClientRect().top;
    await raf();
    scrollEl.scrollTop -= step;
    if (crossing) harness.resizeRow('row-11', SHORT_PX + delta);
    else harness.growRowHead('tall', delta);
    await tick();
    if (observed) scrollEl.dispatchEvent(new Event('scroll'));
    await waitForStableGeometry(scrollEl, 'entered the resizing row');
    expect(next.getBoundingClientRect().top).toBe(before + step);
  });

  it('resamples after a resize at the exact start of a row', async () => {
    const { harness, scrollEl } = await mountMeasuredRows();
    scrollEl.scrollTop = TALL_INDEX * SHORT_PX;
    await waitForStableGeometry(scrollEl, 'aligned to row top');
    harness.growRowHead('tall', 160);
    await waitForStableGeometry(scrollEl, 'first resize below the top');
    // At depth 500 the old 400 px head would be behind us. The new
    // head still contains the reading point, so its end can grow freely.
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP;
    await waitForStableGeometry(scrollEl, 'inside the enlarged head');
    harness.growRowHead('tall', 55);
    await waitForStableGeometry(scrollEl, 'second resize below the top');
    expect(scrollEl.scrollTop).toBe(STRADDLE_SCROLL_TOP);
  });

  it('releases the previous line when the reader moves a viewport past it', async () => {
    const { harness, scrollEl } = await mountMeasuredRows();
    scrollEl.scrollTop = TALL_INDEX * SHORT_PX + TALL_PX + SHORT_PX;
    await waitForStableGeometry(scrollEl, 'at the next reply');
    expect(scrollEl.scrollTop - STRADDLE_SCROLL_TOP).toBeGreaterThan(scrollEl.clientHeight);
    await raf();
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP;
    harness.resizeRow('row-11', SHORT_PX + 160);
    await tick();
    scrollEl.dispatchEvent(new Event('scroll'));
    await waitForStableGeometry(scrollEl, 'after a jump over the resizing row');
    expect(scrollEl.scrollTop).toBe(STRADDLE_SCROLL_TOP);
  });

  it('leaves a new placement alone when a row crossed on the way is still resizing', async () => {
    const { harness, scrollEl } = await mountMeasuredRows();
    scrollEl.scrollTop = TALL_INDEX * SHORT_PX + TALL_PX + SHORT_PX;
    await waitForStableGeometry(scrollEl, 'at the next reply');
    await raf();
    const target = scrollEl.scrollTop - 180;
    scrollEl.scrollTop = target;
    harness.externalWrite(target, 'place');
    harness.resizeRow('row-11', SHORT_PX + 160);
    await tick();
    scrollEl.dispatchEvent(new Event('scroll'));
    await waitForStableGeometry(scrollEl, 'after a placement during resize');
    expect(scrollEl.scrollTop).toBe(target);
  });

  it('separates a held header correction from travel within a resizing row', async () => {
    const shifts: number[] = [];
    const { scrollEl, harness } = mountHarness({
      initialRows: straddleRows(), headerSize: 400, renderAll: true,
      onCompensation: ({ delta, target }) => {
        shifts.push(delta);
        scrollEl.scrollTop = target;
      },
    });
    await waitForStableGeometry(scrollEl, 'tall row below the header');
    const list = harness.handle()!;
    const body = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-body]')!;
    await raf();
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP + 400;
    scrollEl.dispatchEvent(new Event('scroll'));
    shifts.length = 0;
    const start = body.getBoundingClientRect().top;
    harness.setHeaderSize(60);
    await tick();
    expect(list.getItemOffset(TALL_INDEX) - scrollEl.scrollTop).toBe(-500);
    expect(shifts).toEqual([]);
    harness.growRowHead('tall', 55);
    await tick();
    // Release after the row grew, before the measurement. The viewport
    // remains 500 px into the row, despite a 340 px change in scrollTop.
    scrollEl.dispatchEvent(new Event('scrollend'));
    expect(shifts).toEqual([-340]);
    await waitForStableGeometry(scrollEl, 'row growth after header release');
    expect(shifts).toEqual([-340, 55]);
    expect(body.getBoundingClientRect().top).toBe(start);
  });

  it.each([
    { resize: -160, travel: -9, report: true },
    { resize: 160, travel: -9, report: false },
    { resize: -160, travel: 9, report: true },
    { resize: 160, travel: 9, report: false },
    { resize: -160, travel: -108, report: false },
    { resize: 160, travel: 108, report: true },
  ])('holds the text across a paragraph edge during a $resize px resize and $travel px scroll (reported $report)', async ({
    resize, travel, report,
  }) => {
    const { harness, scrollEl, compensations } = await mountStraddled();
    const body = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-body]')!;
    body.style.display = 'flow-root';
    const line = document.createElement('p');
    line.style.cssText = 'height:24px;margin:0 0 12px';
    line.textContent = 'Read here';
    body.append(line, ...Array.from({ length: 4 }, () => line.cloneNode(true)));
    const start = travel === -108 ? 128 : travel < 0 ? 27 : 20;
    const top = TALL_INDEX * SHORT_PX + HEAD_PX + start;
    scrollEl.scrollTop = top;
    await waitForStableGeometry(scrollEl, 'reading point at the paragraph edge');
    const rect = scrollEl.getBoundingClientRect();
    const hit = document.elementFromPoint(rect.left + rect.width / 2, rect.top + 1);
    expect(hit).toBe(travel === -108 ? body.children[3] : travel < 0 ? body : line);

    await raf();
    harness.growRowHead('tall', resize);
    await tick();
    scrollEl.scrollTop += travel;
    if (report) scrollEl.dispatchEvent(new Event('scroll'));
    await waitForStableGeometry(scrollEl, 'paragraph edge crossed during resize');
    expect(compensations.map((c) => c.delta)).toEqual([resize]);
    expect(compensations[0].target).toBe(top + travel + resize);
  });

  it('preserves reading-anchor compensation across a same-frame undelivered 1px scroll inside the same element', async () => {
    // Same-element 1px undelivered scroll + head growth in one rAF callback:
    // reading point stays inside the 800px body element, so head growth (+55px)
    // must still be compensated rather than dropped to 0.
    const { harness, scrollEl, compensations } = await mountStraddled();
    await new Promise<void>((resolve) => {
      requestAnimationFrame(() => {
        scrollEl.scrollTop = STRADDLE_SCROLL_TOP + 1;
        harness.growRowHead('tall', 55);
        resolve();
      });
    });
    await waitFor(() => compensations.length > 0, 'same-frame 1px scroll head growth compensation');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(55);
  });

  it('clears reading-anchor compensation across a same-frame undelivered scroll that crosses elements', async () => {
    // Cross-element undelivered scroll + head growth in one rAF callback:
    // scrolling up 250px moves the reading point from body [1400,2200) into
    // head [1000,1400), so head growth below the new top must NOT compensate.
    const { harness, scrollEl, compensations } = await mountStraddled();
    await new Promise<void>((resolve) => {
      requestAnimationFrame(() => {
        scrollEl.scrollTop = STRADDLE_SCROLL_TOP - 250;
        harness.growRowHead('tall', 55);
        resolve();
      });
    });
    await waitForStableGeometry(scrollEl, 'cross-element undelivered scroll settle');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);
  });

  it('resamples the reading anchor across two successive undelivered scroll-and-resize passes', async () => {
    // Pass 1 moves from 1500 to 1420 (still inside the body starting at 1400)
    // while the tail grows 40px (0 compensation). The post-flush refresh must
    // resample the anchor at 1420 so Pass 2's move from 1420 to 1380 (into
    // the head) recognizes it crossed out of the body and compensates 0px
    // rather than applying a stale +55px body shift.
    const { harness, scrollEl, compensations } = await mountStraddled();
    await new Promise<void>((resolve) => {
      requestAnimationFrame(() => {
        scrollEl.scrollTop = STRADDLE_SCROLL_TOP - 80; // 1420
        harness.resizeRow('tall', TALL_PX + 40);
        resolve();
      });
    });
    await waitForStableGeometry(scrollEl, 'two-pass first scroll and tail growth');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);

    compensations.length = 0;
    await new Promise<void>((resolve) => {
      requestAnimationFrame(() => {
        scrollEl.scrollTop = STRADDLE_SCROLL_TOP - 120; // 1380 (inside head)
        harness.growRowHead('tall', 55);
        resolve();
      });
    });
    await waitForStableGeometry(scrollEl, 'two-pass second scroll into head and head growth');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);
  });

  it('re-arms the reading anchor after an inner clip scroll followed by tail growth', async () => {
    const { harness, scrollEl, compensations } = await mountStraddled(undefined, 2000);
    const clip = rowEl(scrollEl, 'tall')!.querySelector<HTMLElement>('[data-row-clip]')!;
    clip.scrollTop = 300;
    await raf();
    await raf();
    scrollEl.scrollTop = STRADDLE_SCROLL_TOP + 1;
    await waitForStableGeometry(scrollEl, 'sample over clip');

    // Inner clip scroll clears the anchor; subsequent tail growth must re-arm
    // it so later head growth above the reader is still compensated.
    clip.scrollTop = 180;
    await raf();
    await raf();
    compensations.length = 0;
    harness.resizeRow('tall', TALL_PX + 40);
    await waitForStableGeometry(scrollEl, 'tail growth after clip scroll');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(0);

    compensations.length = 0;
    harness.growRowHead('tall', 60);
    await waitFor(() => compensations.length > 0, 'head growth after inner clip scroll re-arm');
    expect(compensations.reduce((sum, c) => sum + c.delta, 0)).toBe(60);
  });
});

describe('write timing: compensation is delivered post-flush', () => {
  // The scroll controller's resolver reads live DOM geometry (bottom
  // target = scrollHeight − clientHeight) and may write a target beyond
  // the PRE-update scrollHeight. Delivered before the template flush,
  // that write clamps against the stale spacer and the pinned tail
  // visibly shifts by the growth delta (the compensationOutcome failure
  // shapes). Pin the contract at the adapter level: at onCompensation
  // time the DOM must already reflect the engine's new totalSize.
  it('the DOM reflects the new totalSize at onCompensation time', async () => {
    const samples: { kind: string; scrollHeight: number; totalSize: number }[] = [];
    const ctx = mountHarness({
      onCompensation: (c) => {
        samples.push({
          kind: c.kind,
          scrollHeight: ctx.scrollEl.scrollHeight,
          totalSize: ctx.harness.handle()!.getTotalSize(),
        });
      },
    });
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom settle');

    // Above-viewport remeasure.
    const grownIndex = mountedRowIndexes(scrollEl)[0];
    harness.resizeRow(`row-${grownIndex}`, ROW_PX + 200);
    await waitFor(() => samples.some((s) => s.kind === 'remeasure-above'), 'remeasure delivery');

    // Head splice observed from the top.
    scrollEl.scrollTop = 0;
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'top rows to mount');
    await waitForStableGeometry(scrollEl, 'top settle');
    harness.setRows([
      { id: 'prepended-timing', heightPx: ROW_PX, label: 'Prepended' },
      ...harness.getRows(),
    ]);
    await waitFor(() => samples.some((s) => s.kind === 'head-splice'), 'head-splice delivery');

    for (const sample of samples) {
      expect(
        sample.scrollHeight,
        `${sample.kind} compensation delivered before the spacer updated`,
      ).toBe(Math.round(sample.totalSize));
    }
  });
});

describe('content geometry samples (engine-sourced contentRO replacement)', () => {
  // The adapter is the scroll controller's content-geometry source under
  // The list's geometry samples replace the
  // controller's contentEl ResizeObserver. These pin the source contract:
  // post-flush delivery (sample.height already in the DOM), change-only
  // delivery, per-row settle evidence, and width sampling from the
  // scroller's RO entry.
  interface GeometryCapture {
    sample: ContentGeometrySample;
    spacerHeight: string;
    scrollHeight: number;
  }

  function exactEstimate(): RowEstimate {
    // Models a priors-hit revisit: every row's estimate matches its real
    // rendered height, so first measurements land with zero correction.
    return { at: () => ROW_PX };
  }

  it('delivers post-flush (height already in the DOM) and only on change', async () => {
    const captures: GeometryCapture[] = [];
    const ctx = mountHarness({
      onContentGeometry: (sample) => {
        captures.push({
          sample,
          spacerHeight: (ctx.scrollEl.firstElementChild as HTMLElement).style.height,
          scrollHeight: ctx.scrollEl.scrollHeight,
        });
      },
    });
    const { scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom settle');
    await waitFor(() => captures.length > 0, 'geometry samples');

    // Post-flush contract: at delivery time the spacer style already
    // carries the reported height — the same timing argument as
    // compensation delivery (a pre-flush sample would make the controller
    // pin against a stale bottom target).
    for (const capture of captures) {
      expect(
        capture.spacerHeight,
        'sample delivered before the spacer updated',
      ).toBe(`${capture.sample.height}px`);
    }

    // Once the window is fully measured, the DOM's scrollHeight agrees
    // with the reported height exactly. (Mid-cascade samples are exempt:
    // an unmeasured row renders at its natural height and overflows its
    // estimate-derived offset until the engine records the measurement,
    // so scrollHeight can transiently exceed the spacer.)
    const measured = captures.filter((capture) => capture.sample.windowMeasured);
    expect(measured.length).toBeGreaterThan(0);
    for (const capture of measured) {
      expect(capture.scrollHeight).toBe(Math.round(capture.sample.height));
    }

    // Change-only contract: a scroll within the settled, fully-measured
    // window changes no geometry and must deliver nothing (the controller
    // would otherwise process a delta-0 sample per scroll event).
    const settledCount = captures.length;
    scrollEl.scrollTop -= 10;
    await raf();
    await raf();
    expect(captures.length).toBe(settledCount);
  });

  it('reports zero corrections under exact estimates and the real error under flat ones', async () => {
    // Exact estimates (priors-hit shape): the window measures fully with
    // maxFirstMeasureCorrectionPx === 0 — the evidence the controller's
    // warm gate fast-paths on.
    const exact: ContentGeometrySample[] = [];
    const exactCtx = mountHarness({
      estimate: exactEstimate(),
      onContentGeometry: (sample) => exact.push(sample),
    });
    await waitForStableGeometry(exactCtx.scrollEl, 'exact-estimate mount');
    await waitFor(() => exact.at(-1)?.windowMeasured === true, 'exact window to measure');
    expect(exact.at(-1)!.maxFirstMeasureCorrectionPx).toBe(0);

    // Flat default estimate (cold-mount shape): rows render at ROW_PX but
    // were placed at ESTIMATE_PX, so the evidence carries the real error
    // and the fast-path can never fire.
    const flat: ContentGeometrySample[] = [];
    const flatCtx = mountHarness({
      onContentGeometry: (sample) => flat.push(sample),
    });
    await waitForStableGeometry(flatCtx.scrollEl, 'flat-estimate mount');
    await waitFor(() => flat.at(-1)?.windowMeasured === true, 'flat window to measure');
    expect(flat.at(-1)!.maxFirstMeasureCorrectionPx).toBe(ROW_PX - ESTIMATE_PX);

    // Mount-lifetime max: a later first measurement landing exactly on
    // its estimate (correction 0) must not lower the recorded max — a
    // mid-mount warm re-arm would otherwise fast-path off evidence that
    // predates the cascade.
    const heightBefore = flat.at(-1)!.height;
    flatCtx.harness.setRows([
      ...flatCtx.harness.getRows(),
      { id: 'row-extra', heightPx: ESTIMATE_PX, label: 'Row extra' },
    ]);
    await waitFor(
      () => flat.at(-1)!.height > heightBefore && flat.at(-1)!.windowMeasured,
      'appended row to measure',
    );
    expect(flat.at(-1)!.maxFirstMeasureCorrectionPx).toBe(ROW_PX - ESTIMATE_PX);
  });

  it('a scroller width change delivers a width-only sample at unchanged height', async () => {
    const captures: ContentGeometrySample[] = [];
    const ctx = mountHarness({
      onContentGeometry: (sample) => captures.push(sample),
    });
    const { host, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom settle');
    await waitFor(() => captures.length > 0, 'geometry samples');

    const before = captures.at(-1)!;
    // Narrow the fixed host; the scroller (width: 100%) follows and its
    // RO entry carries the new content-box width. Rows are fixed-height,
    // so this is the width-only reflow shape the controller classifies
    // with (delta 0 + widthChanged → width-reflow settle window).
    (host.firstElementChild as HTMLElement).style.width = '640px';
    await waitFor(
      () => captures.length > 0 && captures.at(-1)!.width < before.width,
      'width sample',
    );
    const after = captures.at(-1)!;
    expect(after.height).toBe(before.height);
    expect(after.width).toBeLessThan(before.width);
  });
});

describe('row registration across head splices', () => {
  it('joins the mounted row by key when a prepend has reconciled but not rendered', async () => {
    const [first, target] = makeRows(2);
    const { harness, scrollEl } = mountHarness({ initialRows: [] });
    await waitFor(() => Boolean(harness.handle()?.getViewportSize()), 'viewport measured');
    const list = harness.handle()!;
    harness.setRows([target]);
    await tick();
    const node = rowEl(scrollEl, target.id)!;
    harness.setRows([first, target]);
    expect(list.heldPosition(target.id)).toBe(0);
    expect(list.isMeasuredAt(1)).toBe(false);
    expect(list.heldPosition(target.id)).toBe(1);
    expect(node.dataset.rowIndex).toBe('0');
    await list.waitForRowMeasurement(target.id, new AbortController().signal);
    expect(node.dataset.rowIndex).toBe('1');
    expect(list.isMeasuredAt(1)).toBe(true);
    // Leave the resize delivery before the next test mounts a list.
    await raf();
  });

  it('re-indexes mounted rows without re-observing them', async () => {
    const { harness, scrollEl } = mountTailHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    const observeSpy = vi.spyOn(ResizeObserver.prototype, 'observe');
    const unobserveSpy = vi.spyOn(ResizeObserver.prototype, 'unobserve');
    try {
      // Prepend 3 rows far above the mounted tail window: every mounted
      // row's index shifts (+3) under identical item keys, so no row
      // remounts — and none may be re-observed, because per spec each
      // observe() schedules a fresh delivery and re-registering the
      // window would buy a spurious O(window) RO burst per prepend.
      const prepended: HarnessRow[] = Array.from({ length: 3 }, (_, i) => ({
        id: `older-${i}`,
        heightPx: ROW_PX,
        label: `Older ${i}`,
      }));
      harness.setRows([...prepended, ...harness.getRows()]);
      await waitForStableGeometry(scrollEl, 'splice settle');
      expect(observeSpy).not.toHaveBeenCalled();
      expect(unobserveSpy).not.toHaveBeenCalled();
    } finally {
      observeSpy.mockRestore();
      unobserveSpy.mockRestore();
    }

    // Measurement bookkeeping follows the live index: the row that
    // mounted as index 50 is index 53 now, and its resize must record
    // there (a stale WeakMap entry would leave sizeAt(53) unchanged).
    harness.resizeRow('row-50', 150);
    await waitFor(() => handle.sizeAt(53) === 150, 'measured under live index');
    expect(handle.getItemOffset(54) - handle.getItemOffset(53)).toBe(150);
  });
});

describe('scrollToIndex', () => {
  it('converges onto an unmeasured destination', async () => {
    const { harness, scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    handle.scrollToIndex(30, { align: 'start' });
    await waitForStableGeometry(scrollEl, 'index scroll settle');

    // Self-consistent landing: scrollTop sits on the row's final offset
    // and the row's box starts at the viewport top.
    expect(Math.abs(scrollEl.scrollTop - handle.getItemOffset(30))).toBeLessThanOrEqual(1);
    const row = rowEl(scrollEl, 'row-30')!;
    const scrollRect = scrollEl.getBoundingClientRect();
    const rowRect = row.getBoundingClientRect();
    expect(Math.abs(rowRect.top - scrollRect.top)).toBeLessThanOrEqual(1);
  });

  it('aligns end onto the last row', async () => {
    const { harness, scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    handle.scrollToIndex(ROW_COUNT - 1, { align: 'end' });
    await waitForStableGeometry(scrollEl, 'align-end settle');

    const row = rowEl(scrollEl, `row-${ROW_COUNT - 1}`)!;
    const scrollRect = scrollEl.getBoundingClientRect();
    expect(Math.abs(row.getBoundingClientRect().bottom - scrollRect.bottom)).toBeLessThanOrEqual(1);
  });

  it('a viewport taken over mid-convergence is never yanked back', async () => {
    // A pending index scroll outlives its first write by settle windows of
    // real time — the shape every bottom-held restore leaves behind. If the
    // reader (or the spring) moves the viewport inside that window, a later
    // engine update must not re-fire the stale absolute target over them:
    // that write was the release-then-glide "snaps mid-animation" bug.
    const { harness, scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom settle');
    const handle = harness.handle()!;

    handle.scrollToIndex(ROW_COUNT - 1, { align: 'end' });
    await raf();

    // Takeover: scroll away from where the navigation's write left things.
    const takeover = scrollEl.scrollTop - 350;
    scrollEl.scrollTop = takeover;
    await raf();

    // A mounted row above the new viewport re-measures, moving the stale
    // target — the late-typesetting shape that used to re-fire it.
    const grownIndex = mountedRowIndexes(scrollEl)[0];
    harness.resizeRow(`row-${grownIndex}`, ROW_PX + 200);
    await waitForStableGeometry(scrollEl, 'remeasure settle');

    expect(Math.abs(scrollEl.scrollTop - takeover)).toBeLessThanOrEqual(2);
  });

  it.each([true, false])('a prepend mid-convergence keeps the navigation on its row, not on its old index (controlled: %s)', async (controlled) => {
    // The production sequence behind a rail jump landing rows early: the
    // navigation is still converging (its destination and the rows above
    // it are estimates) when the viewport fill's load-older prepends a
    // page. A navigation held as an absolute index would re-resolve to
    // the row now sitting at that index, twenty rows up. Priors resolve
    // per row against live data, so the prepended rows carry their own
    // estimate: with one estimate for every row, index k's offset is k
    // times it on both sides of the splice and a stale index would be
    // invisible.
    let liveRows: () => HarnessRow[] = () => [];
    const stick = controlled ? createUseStickToBottomController() : null;
    const ctx = mountHarness({
      estimate: {
        at: (index) => (liveRows()[index]?.id.startsWith('pre-') ? 2 * ROW_PX : ESTIMATE_PX),
      },
      controlledHost: stick?.virtualizerHost,
      onCompensation: (c) => { ctx.scrollEl.scrollTop = c.target; },
    });
    const { harness, scrollEl } = ctx;
    liveRows = () => harness.getRows();
    if (stick) {
      stick.attach(scrollEl, 'virtualizer');
      stick.stopFollowing();
      onTestFinished(stick.detach);
    }
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    handle.scrollToIndex(30, { align: 'start' });
    await raf();
    const prepended = Array.from({ length: 20 }, (_, index) => ({
      id: `pre-${index}`,
      heightPx: ROW_PX,
      label: `Pre ${index}`,
    }));
    harness.setRows([...prepended, ...harness.getRows()]);
    await waitForStableGeometry(scrollEl, 'prepend settle');

    // The destination is still the row the caller named, now twenty
    // indexes further down, and it is what sits at the viewport top.
    const row = rowEl(scrollEl, 'row-30');
    expect(row).not.toBeNull();
    expect(row!.getAttribute('data-row-index')).toBe('50');
    expect(
      Math.abs(row!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top),
    ).toBeLessThanOrEqual(2);
  });

  it.each([true, false])('reads a navigation\'s own write back at once (controlled: %s)', async (controlled) => {
    // The adapter performed the write and read where it landed, so its
    // offset is that landing before the scroll event, whether or not the
    // consumer forwards readbacks. A correction computed in the same flush
    // starts from it rather than from where the reader was.
    const stick = controlled ? createUseStickToBottomController() : null;
    const ctx = mountHarness({ controlledHost: stick?.virtualizerHost });
    if (stick) {
      stick.attach(ctx.scrollEl, 'virtualizer');
      stick.stopFollowing();
      onTestFinished(stick.detach);
    }
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom seed');
    const handle = harness.handle()!;
    const before = handle.getScrollOffset();

    handle.scrollToIndex(10, { align: 'start' });

    expect(scrollEl.scrollTop).not.toBe(before);
    expect(handle.getScrollOffset()).toBe(scrollEl.scrollTop);
  });

  it('a navigation issued between a prepend and its flush lands on its row', async () => {
    // Handle calls apply an unrendered data change first, so the splice's
    // compensation is queued at the pre-navigation offset and delivered
    // after the navigation has written.
    const ctx = mountHarness({
      onCompensation: (c) => {
        ctx.scrollEl.scrollTop = c.target;
      },
    });
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom seed');
    scrollEl.scrollTop = 0;
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'head rows to mount');
    await waitForStableGeometry(scrollEl, 'head settle');

    harness.setRows([
      ...Array.from({ length: 20 }, (_, index) => ({
        id: `pre-${index}`,
        heightPx: ROW_PX,
        label: `Pre ${index}`,
      })),
      ...harness.getRows(),
    ]);
    harness.handle()!.scrollToIndex(40, { align: 'start' });
    await waitForStableGeometry(scrollEl, 'navigation settle');

    const row = rowEl(scrollEl, 'row-20');
    expect(row).not.toBeNull();
    expect(
      Math.abs(row!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top),
    ).toBeLessThanOrEqual(2);
  });

  it('a navigation between two unrendered prepends lands on its row', async () => {
    // The navigation's write lands while the rows still render the data
    // before the first prepend; the second prepend then arms a hold from
    // whatever retained-row sample that write left.
    const ctx = mountHarness({
      onCompensation: (c) => {
        ctx.scrollEl.scrollTop = c.target;
      },
    });
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom seed');
    scrollEl.scrollTop = 0;
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'head rows to mount');
    await waitForStableGeometry(scrollEl, 'head settle');
    const prepend = (prefix: string) => harness.setRows([
      ...Array.from({ length: 3 }, (_, index) => ({
        id: `${prefix}-${index}`,
        heightPx: ROW_PX,
        label: `${prefix} ${index}`,
      })),
      ...harness.getRows(),
    ]);

    prepend('first');
    harness.handle()!.scrollToIndex(5, { align: 'start' });
    prepend('second');
    await waitForStableGeometry(scrollEl, 'navigation settle');

    const row = rowEl(scrollEl, 'row-2');
    expect(row).not.toBeNull();
    expect(
      Math.abs(row!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top),
    ).toBeLessThanOrEqual(2);
  });

  it('keeps converging when compensation writes move the position on its behalf', async () => {
    // The production topology: a consumer (the controller) performs every
    // compensation write. Converging into unmeasured content triggers
    // above-viewport re-measures whose compensations move the position for
    // the navigation's own good — the takeover check must expect those
    // shifts, not read its own side's writes as a takeover and die early.
    const ctx = mountHarness({
      onCompensation: (c) => {
        ctx.scrollEl.scrollTop = c.target;
      },
    });
    const { harness, scrollEl } = ctx;
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    handle.scrollToIndex(30, { align: 'start' });
    await waitForStableGeometry(scrollEl, 'index scroll settle');

    expect(Math.abs(scrollEl.scrollTop - handle.getItemOffset(30))).toBeLessThanOrEqual(2);
    const row = rowEl(scrollEl, 'row-30')!;
    expect(
      Math.abs(row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top),
    ).toBeLessThanOrEqual(2);
  });

  it('a navigation stays pending past its settle floor until frames render', async () => {
    // A loaded machine can render no frame for longer than the settle
    // floor, and the measurement that moves the destination arrives with
    // the first frame after that. Held animation frames stand in for the
    // frames that machine has not rendered yet once the time floor passed.
    const { harness, scrollEl } = mountHarness({ estimate: { at: () => ROW_PX } });
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    const nativeRequest = window.requestAnimationFrame;
    const nativeCancel = window.cancelAnimationFrame;
    const held = new Map<number, FrameRequestCallback>();
    let nextFrame = 1;
    const releaseFrames = () => {
      window.requestAnimationFrame = nativeRequest;
      window.cancelAnimationFrame = nativeCancel;
      for (const callback of held.values()) nativeRequest(callback);
      held.clear();
    };
    onTestFinished(releaseFrames);

    handle.scrollToIndex(30, { align: 'center' });
    window.requestAnimationFrame = (callback) => {
      held.set(nextFrame, callback);
      return nextFrame++;
    };
    window.cancelAnimationFrame = (id) => {
      held.delete(id);
    };
    // The settle timer's own delay, registered after it, so this resumes
    // once that timer has fired.
    await waitMs(150);
    // Between the viewport top and the destination, so it pushes the
    // destination down when it measures.
    harness.resizeRow('row-28', ROW_PX + 300);
    await waitMs(100);
    releaseFrames();
    await waitForStableGeometry(scrollEl, 'late measurement settle');

    expect(Math.abs(rowCenterInViewport(scrollEl, 'row-30') - VIEWPORT_PX / 2)).toBeLessThanOrEqual(2);
  });
});

function rowCenterInViewport(scrollEl: HTMLElement, id: string): number {
  const row = rowEl(scrollEl, id);
  if (!row) return Number.NaN;
  const rect = row.getBoundingClientRect();
  return (rect.top + rect.bottom) / 2 - scrollEl.getBoundingClientRect().top;
}

describe('scrollToIndex against the browser scroll range', () => {
  it('restores a reading position inside the header and footer', async () => {
    const { harness, scrollEl } = mountHarness({
      headerSize: 60, footerSize: 80,
      estimate: { at: () => ROW_PX, isExact: () => true },
    });
    await waitForStableGeometry(scrollEl, 'list with edges');
    const list = harness.handle()!;
    list.scrollToIndex(0, { offset: -45 });
    await waitForStableGeometry(scrollEl, 'partly visible header');
    const view = scrollEl.getBoundingClientRect();
    expect(rowEl(scrollEl, 'row-0')!.getBoundingClientRect().top - view.top).toBe(45);

    list.scrollToIndex(ROW_COUNT - 1, { align: 'end', offset: 60 });
    await waitForStableGeometry(scrollEl, 'partly visible footer');
    expect(view.bottom - rowEl(scrollEl, 'row-59')!.getBoundingClientRect().bottom).toBe(60);
  });

  it('content after the rows does not read a shrink under the navigation as a takeover', async () => {
    // Chat renders "Load newer messages" inside the scroller after the rows,
    // outside the engine's range. When the rows under a landed navigation
    // shrink, the browser keeps the position as long as that content still
    // covers it. The next pass must expect what the browser did, or it
    // cancels the navigation and later growth above the destination carries
    // the destination out of view.
    const { harness, scrollEl } = mountHarness({ footerPx: 200, estimate: { at: () => ROW_PX } });
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    handle.scrollToIndex(55, { align: 'center' });
    await raf();
    harness.resizeRow('row-58', 0);
    harness.resizeRow('row-59', 0);
    await raf();
    await raf();
    harness.resizeRow('row-54', ROW_PX + 500);
    await waitForStableGeometry(scrollEl, 'index scroll settle');

    const row = rowEl(scrollEl, 'row-55')!.getBoundingClientRect();
    const viewport = scrollEl.getBoundingClientRect();
    expect(row.top).toBeGreaterThanOrEqual(viewport.top);
    expect(row.bottom).toBeLessThanOrEqual(viewport.top + VIEWPORT_PX);
  });

  it('retries a write the browser clamped before the DOM held the new rows', async () => {
    // A navigation issued in the same flush as the data change writes
    // before the spacer grows, so the browser clamps it to the old
    // content's end. Exact estimates: no measurement pass follows, only
    // the flush of the data change itself.
    const { harness, scrollEl } = mountHarness({ estimate: { at: () => ROW_PX } });
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom');
    const handle = harness.handle()!;

    const appended = Array.from({ length: 20 }, (_, index) => ({
      id: `new-${index}`,
      heightPx: ROW_PX,
      label: `New ${index}`,
    }));
    harness.setRows([...harness.getRows(), ...appended]);
    handle.scrollToIndex(ROW_COUNT + 10, { align: 'center' });
    await waitForStableGeometry(scrollEl, 'index scroll settle');

    expect(Math.abs(rowCenterInViewport(scrollEl, 'new-10') - VIEWPORT_PX / 2)).toBeLessThanOrEqual(2);
  });

  // A target past the list's end lands at the end. Content that arrives
  // after that is not part of the navigation: a view that follows growth
  // has an owner for it, and one that does not must stay where it landed.
  // 40px leaves the target out of reach; 500px brings it within reach.
  for (const growth of ['the destination row grows', 'a row below grows', 'rows are appended'] as const) {
    for (const by of [40, 500]) {
      it(`a navigation the list's end stopped short stays put when ${growth} by ${by}px`, async () => {
        const { harness, scrollEl } = mountHarness({ estimate: { at: () => ROW_PX } });
        await waitForStableGeometry(scrollEl, 'mount');
        const handle = harness.handle()!;

        // Two rows from the end: its start is 400px short of the viewport top.
        handle.scrollToIndex(ROW_COUNT - 2, { align: 'start' });
        await raf();
        await raf();
        const landed = scrollEl.scrollTop;
        expect(landed).toBe(scrollEl.scrollHeight - scrollEl.clientHeight);
        expect(handle.getItemOffset(ROW_COUNT - 2) - landed).toBe(400);

        // Inside the navigation's settle window.
        if (growth === 'the destination row grows') harness.resizeRow(`row-${ROW_COUNT - 2}`, ROW_PX + by);
        else if (growth === 'a row below grows') harness.resizeRow(`row-${ROW_COUNT - 1}`, ROW_PX + by);
        else harness.setRows([...harness.getRows(), { id: 'new-0', heightPx: by, label: 'New 0' }]);
        await waitForStableGeometry(scrollEl, 'growth settle');

        expect(scrollEl.scrollHeight - scrollEl.clientHeight).toBe(landed + by);
        expect(scrollEl.scrollTop).toBe(landed);
      });
    }
  }

  it('a navigation stopped short by estimated rows reaches its row once they measure', async () => {
    // The rows after the destination are estimates smaller than the rows
    // they stand for, so the end the first write hits is not the list's.
    const { harness, scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    scrollEl.scrollTop = 0;
    await waitForStableGeometry(scrollEl, 'top');
    const handle = harness.handle()!;

    const appended = Array.from({ length: 8 }, (_, index) => ({
      id: `new-${index}`,
      heightPx: ROW_PX,
      label: `New ${index}`,
    }));
    harness.setRows([...harness.getRows(), ...appended]);
    await raf();
    await raf();
    handle.scrollToIndex(ROW_COUNT, { align: 'start' });
    await waitForStableGeometry(scrollEl, 'index scroll settle');

    const top = rowEl(scrollEl, 'new-0')!.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top;
    expect(Math.abs(top)).toBeLessThanOrEqual(1);
  });
});

describe('revalidate', () => {
  it('ends tail seeding when a controlled list stops following before its first scroll', async () => {
    const { harness, scrollEl } = mountTailHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    expect(scrollEl.scrollTop).toBe(0);
    expect(rowEl(scrollEl, 'row-0')).toBeNull();
    harness.handle()!.revalidate();
    await waitFor(() => rowEl(scrollEl, 'row-0') !== null, 'top rows after revalidate');
    expect(rowEl(scrollEl, `row-${ROW_COUNT - 1}`)).toBeNull();
  });

  it('feeds the engine the content-box viewport (unit parity with the RO path)', async () => {
    const { harness, scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;
    expect(handle.getViewportSize()).toBe(VIEWPORT_PX);

    // Composer clearance uses padding-bottom on the production border-box
    // scroller. Its padding box stays fixed while the content
    // box shrinks, and revalidate() must report the same content-box unit
    // as ResizeObserver rather than clientHeight's padding box.
    scrollEl.style.paddingBottom = '160px';
    harness.handle()!.revalidate();
    expect(handle.getViewportSize()).toBe(VIEWPORT_PX - 160);

    // Outcome: an align-end scroll after revalidate lands on the true
    // bottom (an inflated viewport lands short by the padding).
    handle.scrollToIndex(ROW_COUNT - 1, { align: 'end' });
    await waitForStableGeometry(scrollEl, 'align-end settle');
    expect(
      Math.abs(scrollEl.scrollTop - (scrollEl.scrollHeight - scrollEl.clientHeight)),
    ).toBeLessThanOrEqual(1);
  });
});

describe('hidden pane guard (display:none RO deliveries)', () => {
  it('classifies visibility from the delivered box without reading offsetParent', async () => {
    const { harness, host, scrollEl } = mountTailHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;
    const index = ROW_COUNT - 1;
    const row = rowEl(scrollEl, `row-${index}`);
    const measured = row?.parentElement;
    if (!measured) throw new Error('tail row measurement wrapper did not mount');

    let offsetParentReads = 0;
    Object.defineProperty(measured, 'offsetParent', {
      configurable: true,
      get: () => {
        offsetParentReads++;
        return host;
      },
    });

    harness.resizeRow(`row-${index}`, 150);
    await waitFor(() => handle.sizeAt(index) === 150, 'resized tail row');
    expect(offsetParentReads).toBe(0);
  });

  it('zero-size deliveries from a hidden subtree never record', async () => {
    const { harness, host, scrollEl } = mountHarness();
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;
    const totalBefore = handle.getTotalSize();
    const measurements = () => harness.getRows().map(row => handle.measuredSize(row.id));
    const before = measurements();
    expect(before).not.toContain(0);

    // Hiding the pane makes the RO deliver 0×0 for the scroller and every
    // mounted row; without the offsetParent guard those would collapse
    // totalSize and poison the priors snapshot persisted for the thread.
    host.style.display = 'none';
    await raf();
    await raf();
    await raf();
    expect(handle.getTotalSize()).toBe(totalBefore);
    expect(handle.getViewportSize()).toBe(VIEWPORT_PX);
    expect(measurements()).toEqual(before);

    host.style.display = '';
    await raf();
    await raf();
    expect(handle.getTotalSize()).toBe(totalBefore);
  });

  it('ignores a zero intrinsic-height probe while its pane is hidden', async () => {
    const resizeObserverErrors = captureResizeObserverLoopErrors();
    onTestFinished(resizeObserverErrors.stop);
    const { harness, host, scrollEl } = mountHarness({
      initialRows: makeRows(10),
      intrinsicViewportMaxHeight: '320px',
    });
    await waitFor(
      () => scrollEl.clientHeight === 320 && harness.handle()?.getViewportSize() === 320,
      'intrinsic viewport mount',
    );

    host.style.display = 'none';
    for (let frame = 0; frame < 3; frame += 1) await raf();
    expect(harness.handle()?.getViewportSize()).toBe(320);
    expect(resizeObserverErrors.messages).toEqual([]);

    host.style.display = '';
    await waitFor(
      () => scrollEl.clientHeight === 320 && harness.handle()?.getViewportSize() === 320,
      'intrinsic viewport after pane reveal',
    );
    expect(resizeObserverErrors.messages).toEqual([]);
  });
});

describe('teardown', () => {
  it('survives mount/unmount churn, including unmount before first frame', async () => {
    for (let i = 0; i < 4; i++) {
      const host = document.createElement('div');
      document.body.appendChild(host);
      const app = mount(TimelineVirtualizerHarness, {
        target: host,
        props: { initialRows: makeRows(20), bufferSize: BUFFER_PX, viewportPx: VIEWPORT_PX },
      });
      if (i % 2 === 0) {
        // Tear down immediately — no rAF, no RO delivery yet (the
        // upstream tick().then teardown race).
        unmount(app);
        host.remove();
        continue;
      }
      const scrollEl = host.querySelector('[data-testid="virt-scroll"]') as HTMLElement;
      await waitFor(() => scrollEl.querySelectorAll('[data-row-index]').length > 0, 'rows');
      scrollEl.scrollTop = 0;
      app.resizeRow('row-19', 300);
      unmount(app);
      host.remove();
    }
    // Reaching here without an unhandled error is the assertion; give any
    // stray timers/observers a beat to surface.
    await raf();
    await raf();
  });
});

describe('handle reads across a data change the virtualizer has not rendered', () => {
  // Another animation-frame owner can read the handle after a reveal grew
  // the rows and before Svelte flushes the change.
  // Each read is the first after the change, so it is the one that has to
  // take the new rows. The prepended head row is unmeasured and moves every
  // measured row down by its estimate.
  it.each<[string, (handle: TimelineVirtualizerHandle, top: number) => number | boolean, (total: number, top: number) => number | boolean]>([
    ['getTotalSize', (handle) => handle.getTotalSize(), (total) => total + ESTIMATE_PX],
    ['getScrollSize', (handle) => handle.getScrollSize(), (total) => total + ESTIMATE_PX],
    ['getItemOffset', (handle) => handle.getItemOffset(1), (_total, top) => top + ESTIMATE_PX],
    ['sizeAt', (handle) => handle.sizeAt(0), () => ESTIMATE_PX],
    ['isMeasuredAt', (handle) => handle.isMeasuredAt(0), () => false],
    ['findItemIndex', (handle, top) => handle.findItemIndex(top + ESTIMATE_PX), () => 1],
  ])('answers %s against the new rows', async (_name, read, expected) => {
    const { harness, scrollEl } = mountHarness({ initialRows: makeRows(ROW_COUNT), renderAll: true });
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;
    const total = handle.getTotalSize();
    const top = handle.getItemOffset(0);

    harness.setRows([{ id: 'new-head', heightPx: ROW_PX, label: 'New head' }, ...harness.getRows()]);
    expect(read(handle, top)).toBe(expected(total, top));
  });

  it('publishes an offscreen append even when a handle read and a text update precede the flush', async () => {
    const samples: ContentGeometrySample[] = [];
    const { harness, scrollEl } = mountHarness({ onContentGeometry: (sample) => samples.push(sample) });
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;
    const before = handle.getTotalSize();
    samples.length = 0;
    const rows = harness.getRows();
    const added = { id: 'added', heightPx: ROW_PX, label: 'Starting' };
    harness.setRows([...rows, added]);
    expect(handle.getTotalSize()).toBe(before + ESTIMATE_PX);
    harness.setRows([...rows, { ...added, label: 'Done' }]);
    await tick();
    expect(rowEl(scrollEl, added.id)).toBeNull();
    expect(samples.map(({ height }) => height)).toEqual([before + ESTIMATE_PX]);
    expect(scrollEl.scrollHeight).toBe(before + ESTIMATE_PX);
  });

  it('retains a moved row’s local position across a handle read then an append', async () => {
    const { harness, scrollEl } = mountHarness({ initialRows: makeRows(6), renderAll: true });
    await waitForStableGeometry(scrollEl, 'mount');
    const wrapper = rowEl(scrollEl, 'row-4')!.parentElement!;
    const local = wrapper.style.top;
    const rows = harness.getRows();
    const reordered = [...rows.slice(0, 4), rows[5], rows[4]];
    harness.setRows(reordered);
    expect(harness.handle()!.getItemOffset(5)).toBe(5 * ROW_PX);
    harness.setRows([...reordered, { id: 'added', heightPx: ROW_PX, label: 'Added' }]);
    await tick();
    expect(rowEl(scrollEl, 'row-4')!.parentElement).toBe(wrapper);
    expect(wrapper.style.top).toBe(local);
  });

  it('navigates to a row the virtualizer has not rendered yet', async () => {
    const { harness, scrollEl } = mountHarness({ initialRows: makeRows(ROW_COUNT) });
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom');
    const handle = harness.handle()!;

    harness.setRows([{ id: 'new-head', heightPx: ROW_PX, label: 'New head' }, ...harness.getRows()]);
    handle.scrollToIndex(0);
    await waitFor(() => rowEl(scrollEl, 'new-head') !== null, 'new head row to mount');
    await waitForStableGeometry(scrollEl, 'navigation');
    expect(scrollEl.scrollTop).toBe(0);
    expect(mountedRowIndexes(scrollEl)[0]).toBe(0);
  });

  it('keyed reads describe the rows it holds and apply nothing', async () => {
    // A multi-row append must index each new key at its own position.
    const rows = makeRows(ROW_COUNT);
    rows[ROW_COUNT - 2].heightPx -= 20;
    rows[ROW_COUNT - 1].heightPx += 20;
    const { harness, scrollEl } = mountHarness({ initialRows: rows.slice(0, -3), renderAll: true });
    await waitForStableGeometry(scrollEl, 'mount');
    harness.setRows(rows);
    await waitForStableGeometry(scrollEl, 'append');
    await pinToBottomAndSettle(scrollEl, 'bottom');
    const handle = harness.handle()!;
    // Pinned: the viewport top is exactly the top of row 54.
    const offset = handle.getScrollOffset();
    expect(offset).toBe((ROW_COUNT - VIEWPORT_PX / ROW_PX) * ROW_PX);
    expect(handle.keyAt(offset)).toBe('row-54');
    const measured = handle.mountedSizes();
    expect(measured.size).toBe(ROW_COUNT);
    for (const [id, height] of measured) expect(handle.measuredSize(id)).toBe(height);

    harness.setRows([{ id: 'new-head', heightPx: ROW_PX, label: 'New head' }, ...harness.getRows()]);
    expect(handle.keyAt(offset)).toBe('row-54');
    expect(handle.measuredSize('new-head')).toBeUndefined();
    for (const [id, height] of measured) expect(handle.measuredSize(id)).toBe(height);
    // An index read takes the new rows. The unmeasured head row moved
    // everything down by its estimate, so row 53 now spans the offset.
    expect(handle.findItemIndex(offset)).toBe(54);
    expect(handle.keyAt(offset)).toBe('row-53');
    // Resize reports still belong to the rendered rows until the flush.
    expect(handle.mountedSizes()).toEqual(measured);
    expect(handle.measuredSize('new-head')).toBeUndefined();
    for (const [id, height] of measured) expect(handle.measuredSize(id)).toBe(height);
  });

  it('keeps rendering after reads past the end of the rendered rows', async () => {
    // The nav-rail shape: indices from the new rows read before the flush,
    // then a growth of several rows. A read that planted geometry past the
    // engine's end left the window empty.
    const { harness, scrollEl } = mountHarness({ initialRows: makeRows(ROW_COUNT) });
    await waitForStableGeometry(scrollEl, 'mount');
    await pinToBottomAndSettle(scrollEl, 'bottom');
    const handle = harness.handle()!;
    for (let step = 0; step < 3; step++) {
      const rows = harness.getRows();
      harness.setRows([
        ...rows,
        ...[0, 1, 2].map((i) => ({ id: `grown-${step}-${i}`, heightPx: ROW_PX, label: 'grown' })),
      ]);
      for (let index = rows.length; index < rows.length + 3; index++) {
        expect(Number.isFinite(handle.getItemOffset(index))).toBe(true);
      }
      await raf();
    }
    await waitForStableGeometry(scrollEl, 'growth');
    expect(Number.isFinite(handle.getTotalSize())).toBe(true);
    expect(mountedRowIndexes(scrollEl).length).toBeGreaterThan(0);
    expect(rowEl(scrollEl, 'grown-0-0')).not.toBeNull();
  });

  it('reports a content size that is not finite', async () => {
    resetFrontendErrorCaptureForTest();
    onTestFinished(resetFrontendErrorCaptureForTest);
    const { scrollEl } = mountHarness({
      initialRows: makeRows(4),
      estimate: { at: () => Number.NaN },
    });
    await raf();
    await raf();
    expect(scrollEl.isConnected).toBe(true);
    expect(frontendErrorCaptureStateForTest().distinctSignatures).toBe(1);
  });
});

describe('controller-backed virtualizer contracts', () => {
  it('classifies a row resize against liveScrollTopForMutation when native scroll outruns cached knownTop', async () => {
    const compensations: ScrollCorrection[] = [];
    let staleKnownTop = 0;
    let liveScrollTop: number | null = null;
    const controller = createUseStickToBottomController();
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(30),
      bufferSize: 1200,
      controlledHost: {
        ...controller.virtualizerHost,
        knownScrollTop: () => staleKnownTop,
        liveScrollTopForMutation: () => liveScrollTop ?? scrollEl.scrollTop,
        onCompensation(change, mark) {
          compensations.push(change);
          return controller.virtualizerHost.onCompensation(change, mark);
        },
      },
    });
    controller.attach(scrollEl, 'virtualizer');
    controller.stopFollowing();
    onTestFinished(controller.detach);
    await waitForStableGeometry(scrollEl, 'mount');

    // Park at row 5 (offset 500) so row 8 (800..900) is initially inside the viewport.
    scrollEl.scrollTop = 500;
    staleKnownTop = 500;
    await waitForStableGeometry(scrollEl, 'park at 500');
    compensations.length = 0;

    // Simulate compositor native scrolling having moved to 1100 (past row 8) BEFORE its
    // scroll event has been delivered: knownScrollTop is still 500, but liveScrollTopForMutation
    // sees live DOM 1100.
    liveScrollTop = 1100;
    harness.resizeRow('row-8', ROW_PX + 120);
    await waitForStableGeometry(scrollEl, 'resize while native scroll ahead');

    // Because row 8 (800..900) is ABOVE live offset 1100, the engine must emit a +120
    // compensation (had it read stale knownTop 500, row 8 would be classified below!).
    expect(compensations.some((c) => c.kind === 'remeasure-above' && c.delta === 120)).toBe(true);
  });

  it('preserves a queued head-splice compensation across follow writes, while place writes drop it', async () => {
    const compensations: ScrollCorrection[] = [];
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(20),
      estimate: { at: () => ROW_PX },
      onCompensation: (c) => {
        compensations.push(c);
        scrollEl.scrollTop = c.target;
      },
    });
    await waitForStableGeometry(scrollEl, 'mount');
    scrollEl.scrollTop = 500;
    await waitForStableGeometry(scrollEl, 'scroll to 500');
    const handle = harness.handle()!;
    compensations.length = 0;

    // 1. Prepend a row and force reconcile() before Svelte's post-flush $effect runs,
    //    then report an incremental 'follow' write (e.g. a spring tick). The queued
    //    head-splice compensation must NOT be dropped.
    harness.setRows([
      { id: 'prep-follow', heightPx: ROW_PX, label: 'Prepended' },
      ...harness.getRows(),
    ]);
    // Trigger reconcile synchronously before the post-flush $effect runs.
    void handle.getTotalSize();
    harness.externalWrite(510, 'follow');
    await waitForStableGeometry(scrollEl, 'follow preserves pending compensation');
    expect(compensations.some((c) => c.kind === 'head-splice' && c.delta === ROW_PX)).toBe(true);

    // 2. Repeat with a 'place' write (explicit navigation/restore): the queued
    //    head-splice compensation MUST be dropped so it does not pull the placement back.
    compensations.length = 0;
    harness.setRows([
      { id: 'prep-place', heightPx: ROW_PX, label: 'Prepended 2' },
      ...harness.getRows(),
    ]);
    void handle.getTotalSize();
    harness.externalWrite(200, 'place');
    await waitForStableGeometry(scrollEl, 'place drops pending compensation');
    expect(compensations).toEqual([]);
  });

  it('cancels an in-flight scrollToIndex on PageUp before the browser moves', async () => {
    const writes: number[] = [];
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(60),
      estimate: { at: () => ROW_PX },
      applyScrollTarget: (top) => {
        writes.push(top);
        scrollEl.scrollTop = top;
      },
    });
    await waitForStableGeometry(scrollEl, 'mount');
    const handle = harness.handle()!;

    // Start an index scroll to row 30 (lands at 3000, stays pending for settle frames).
    handle.scrollToIndex(30, { align: 'start' });
    await raf();
    const writesBeforeInput = writes.length;
    expect(writesBeforeInput).toBeGreaterThan(0);

    scrollEl.dispatchEvent(new KeyboardEvent('keydown', { key: 'PageUp', bubbles: true }));

    // A row above row 30 grows by 300px while the settle window is still open.
    // Without the readerInputRevision guard, index-scroll convergence would re-write scrollTop
    // to chase row 30 down by 300px.
    harness.resizeRow('row-28', ROW_PX + 300);
    await waitForStableGeometry(scrollEl, 'post-input resize');

    expect(writes.length).toBe(writesBeforeInput);
  });

  it('includes footerSize in ContentGeometrySample height, getTotalSize, and scrollHeight and updates when toggled', async () => {
    const samples: ContentGeometrySample[] = [];
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(20),
      estimate: { at: () => ROW_PX },
      footerSize: 72,
      onContentGeometry: (sample) => samples.push(sample),
    });
    await waitForStableGeometry(scrollEl, 'mount with footer');
    const handle = harness.handle()!;

    const expectedWithFooter = 20 * ROW_PX + 72;
    expect(handle.getTotalSize()).toBe(expectedWithFooter);
    expect(scrollEl.scrollHeight).toBe(expectedWithFooter);
    expect(samples.at(-1)?.height).toBe(expectedWithFooter);
    expect(scrollEl.querySelector('[data-virtual-footer]')).not.toBeNull();

    // Toggling footerSize to 0 removes the footer and delivers updated height immediately.
    harness.setFooterSize(0);
    await waitForStableGeometry(scrollEl, 'footer hidden');

    const expectedWithoutFooter = 20 * ROW_PX;
    expect(handle.getTotalSize()).toBe(expectedWithoutFooter);
    expect(scrollEl.scrollHeight).toBe(expectedWithoutFooter);
    expect(samples.at(-1)?.height).toBe(expectedWithoutFooter);
    expect(scrollEl.querySelector('[data-virtual-footer]')).toBeNull();
  });

  it('captures the last accepted reading position even if it revisits the same offset', async () => {
    const controller = createUseStickToBottomController();
    const host = controller.virtualizerHost;
    const { harness, scrollEl } = mountHarness({
      initialRows: makeRows(40),
      renderAll: true,
      controlledHost: host,
    });
    controller.attach(scrollEl, 'virtualizer');
    onTestFinished(controller.detach);
    await waitForStableGeometry(scrollEl, 'controlled mount');
    const list = harness.handle()!;
    controller.readAt(400);
    await waitForStableGeometry(scrollEl, 'reading at 400');

    // Before the write echoes, the list measures 20 px of upward travel.
    host.onCompensation({ kind: 'head-splice', target: 500, delta: 100 }, host.captureShiftMark(400));
    expect(scrollEl.scrollTop).toBe(500);
    scrollEl.scrollTop = 480;
    list.revalidate();
    expect(list.getScrollOffset()).toBe(480);

    // Hiding retires the pending write by sampling the DOM. Its 500 is
    // newer than the list measurement, even without a scroll event.
    scrollEl.scrollTop = 500;
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    let saved: number;
    try {
      document.dispatchEvent(new Event('visibilitychange'));
      saved = list.getScrollOffset();
    } finally {
      hidden.mockRestore();
      document.dispatchEvent(new Event('visibilitychange'));
    }
    expect(saved).toBe(500);
    const index = list.findItemIndex(saved);
    const offset = saved - list.getItemOffset(index);
    controller.readAt(900);
    controller.readAt({ list, index, offset, align: 'start' });
    await waitForStableGeometry(scrollEl, 'restored reading position');
    expect(scrollEl.scrollTop).toBe(500);
  });

  it('reports a standalone placement before its scroll event', async () => {
    const { harness: uncontrolled, scrollEl: uncontrolledEl } = mountHarness({
      initialRows: makeRows(40),
      estimate: { at: () => ROW_PX },
    });
    await waitForStableGeometry(uncontrolledEl, 'uncontrolled mount');
    const uncontrolledHandle = uncontrolled.handle()!;
    uncontrolledEl.scrollTop = 750;
    uncontrolled.externalWrite(750, 'place');
    expect(uncontrolledHandle.getScrollOffset()).toBe(750);
  });
});
