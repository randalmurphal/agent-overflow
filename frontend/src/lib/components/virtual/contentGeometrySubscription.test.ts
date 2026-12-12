// Real list and controller with only layout and ResizeObserver supplied by the test.
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import TimelineVirtualizerHarness, { type HarnessRow } from './TimelineVirtualizerHarness.svelte';
import type { ContentGeometrySample, RowEstimate } from '../../utils/virtual/types';
import {
  createUseStickToBottomController,
  type UseStickToBottomController,
} from '../../utils/scroll/index.svelte';
import { MockResizeObserver, stubGeometry, type Geometry } from '../../utils/scroll/testGeometry';

const ROW_PX = 100;
const ROW_COUNT = 10;
const VIEWPORT_PX = 600;
const CONTENT_WIDTH_PX = 800;
// 10 rows × 100px in a 600px viewport → the bottom target is 400.
const CONTENT_PX = ROW_PX * ROW_COUNT;
const BOTTOM_TARGET_PX = CONTENT_PX - VIEWPORT_PX;

function makeRows(count: number): HarnessRow[] {
  return Array.from({ length: count }, (_, i) => ({
    id: `row-${i}`,
    heightPx: ROW_PX,
    label: `Row ${i}`,
  }));
}

function mountHarness(
  target: HTMLElement,
  props: {
    initialRows: HarnessRow[];
    intrinsicViewportMaxHeight?: string;
    controlledHost?: UseStickToBottomController['virtualizerHost'];
    renderAll: boolean;
    estimate: RowEstimate;
    onContentGeometry: (sample: ContentGeometrySample) => void;
  },
) {
  return mount(TimelineVirtualizerHarness, { target, props });
}

/**
 * The harness instance's exported surface (`handle()`, `scroller()`,
 * `setRows()`), inferred from a real call. `mount` is generic over
 * <Props, Exports> rather than over the component type, so naming its
 * return type by hand does not type-check.
 */
type HarnessApp = ReturnType<typeof mountHarness>;

interface MountedSource {
  app: HarnessApp;
  host: HTMLDivElement;
  /** Samples taken by the consumer subscribed at mount (before the
   * first publish, so it never sees a replay). */
  propSamples: ContentGeometrySample[];
  /** Deliver the scroller's RO entry — the adapter's first-sample gate. */
  reportScrollerBox(height?: number, width?: number): Promise<void>;
}

describe('TimelineVirtualizer content-geometry subscription', () => {
  let originalRO: typeof ResizeObserver | undefined;
  const mounted: MountedSource[] = [];
  let controller: UseStickToBottomController | undefined;

  function mountSource(rows = makeRows(ROW_COUNT), intrinsicViewportMaxHeight?: string): MountedSource {
    const host = document.createElement('div');
    document.body.appendChild(host);
    const propSamples: ContentGeometrySample[] = [];
    const app = mountHarness(host, {
      initialRows: rows,
      intrinsicViewportMaxHeight,
      controlledHost: controller?.virtualizerHost,
      renderAll: true,
      estimate: { at: () => ROW_PX },
      onContentGeometry: (sample) => propSamples.push(sample),
    });
    const source: MountedSource = {
      app,
      host,
      propSamples,
      async reportScrollerBox(height = VIEWPORT_PX, width = CONTENT_WIDTH_PX): Promise<void> {
        await tick();
        const scroller = app.scroller();
        // The adapter's observer is lazy, and each instance owns exactly
        // one — find it by the scroller it registered.
        const observer = MockResizeObserver.instances.find((candidate) =>
          scroller ? candidate.observed.includes(scroller) : false,
        );
        if (!scroller || !observer) throw new Error('harness scroller / observer missing');
        observer.fire(scroller, height, width);
        await tick();
      },
    };
    mounted.push(source);
    return source;
  }

  function stubScroller(source: MountedSource): { scrollEl: HTMLElement; geom: Geometry } {
    const scrollEl = source.app.scroller()!;
    const geom: Geometry = {
      scrollHeight: CONTENT_PX,
      clientHeight: VIEWPORT_PX,
      scrollTop: 0,
      contentHeight: CONTENT_PX,
    };
    stubGeometry(scrollEl, scrollEl.firstElementChild as HTMLElement, geom);
    return { scrollEl, geom };
  }

  beforeEach(() => {
    MockResizeObserver.instances = [];
    originalRO = globalThis.ResizeObserver;
    (globalThis as unknown as { ResizeObserver: typeof MockResizeObserver }).ResizeObserver =
      MockResizeObserver;
  });

  afterEach(() => {
    controller?.detach();
    controller = undefined;
    for (const source of mounted.splice(0)) {
      unmount(source.app);
      source.host.remove();
    }
    if (originalRO) {
      (globalThis as unknown as { ResizeObserver: typeof ResizeObserver }).ResizeObserver = originalRO;
    }
  });

  it.each(['row', 'limit'])('waits for complete intrinsic geometry with the %s first', async (first) => {
    const source = mountSource(makeRows(ROW_COUNT), '600px');
    await tick();
    const limit = source.host.querySelector('[data-virtual-intrinsic-viewport-limit]')!;
    const observer = MockResizeObserver.instances.find((ro) => ro.observed.includes(limit))!;
    const row = observer.observed.find((element) => element.querySelector('[data-row-index]'))!;
    const fireRow = () => observer.fire(row, ROW_PX, CONTENT_WIDTH_PX);
    const fireLimit = () => observer.fire(limit, VIEWPORT_PX);
    const [start, finish] = first === 'row' ? [fireRow, fireLimit] : [fireLimit, fireRow];
    start();
    await tick();
    expect(source.propSamples).toHaveLength(0);
    finish();
    await tick();
    expect(source.propSamples).toMatchObject([{
      height: CONTENT_PX, width: CONTENT_WIDTH_PX, viewportHeight: VIEWPORT_PX,
    }]);
  });

  it('replays the already-published sample to a subscriber that arrives after it', async () => {
    const source = mountSource();
    await source.reportScrollerBox();
    // Published once, to the consumer that was wired at mount. The
    // dedupe now holds this tuple: nothing will offer it again.
    expect(source.propSamples).toHaveLength(1);

    const received: ContentGeometrySample[] = [];
    source.app.handle()?.subscribeContentGeometry((sample) => received.push(sample));

    expect(received).toHaveLength(1);
    expect(received[0]).toMatchObject({
      height: CONTENT_PX,
      width: CONTENT_WIDTH_PX,
      viewportHeight: VIEWPORT_PX,
    });
    // Replay is for the new subscriber only — the earlier consumer must
    // not see the same tuple twice.
    expect(source.propSamples).toHaveLength(1);
  });

  it.each(['sample', 'attachment'])('lands at the bottom with %s first', async (first) => {
    controller = createUseStickToBottomController();
    const source = mountSource();
    await tick();
    const { scrollEl, geom } = stubScroller(source);
    if (first === 'sample') await source.reportScrollerBox();
    expect(geom.scrollTop).toBe(0);
    controller.attach(scrollEl, 'virtualizer');
    if (first === 'attachment') await source.reportScrollerBox();
    expect(geom.scrollTop).toBe(BOTTOM_TARGET_PX);
    expect(controller.owner).toBe('following');
    expect(source.app.handle()?.getScrollOffset()).toBe(BOTTOM_TARGET_PX);
  });

  it('stops delivering on detach and replays current geometry on reattachment', async () => {
    const received: number[] = [];
    controller = createUseStickToBottomController({
      onVirtualGeometry: (sample) => { if (sample) received.push(sample.height); },
    });
    const source = mountSource();
    await tick();
    const { scrollEl, geom } = stubScroller(source);
    controller.attach(scrollEl, 'virtualizer');
    await source.reportScrollerBox();
    controller.detach();
    geom.scrollHeight += ROW_PX;
    source.app.setRows(makeRows(ROW_COUNT + 1));
    await source.reportScrollerBox();
    expect(received).toEqual([CONTENT_PX]);
    expect(geom.scrollTop).toBe(BOTTOM_TARGET_PX);
    controller.attach(scrollEl, 'virtualizer');
    expect(geom.scrollTop).toBe(BOTTOM_TARGET_PX + ROW_PX);
    expect(received).toEqual([CONTENT_PX, CONTENT_PX + ROW_PX]);
  });

  it('reconnects a keyed list on the same scroller and follows growth on the new list', async () => {
    const heights: number[] = [];
    controller = createUseStickToBottomController({
      onVirtualGeometry: (sample) => { if (sample) heights.push(sample.height); },
    });
    const source = mountSource();
    await tick();
    const { scrollEl, geom } = stubScroller(source);
    controller.attach(scrollEl, 'virtualizer');
    await source.reportScrollerBox();
    const first = source.app.handle();
    expect(geom.scrollTop).toBe(BOTTOM_TARGET_PX);
    controller.readAt(120);

    source.app.setListKey('second');
    await source.reportScrollerBox();
    expect(source.app.scroller()).toBe(scrollEl);
    expect(source.app.handle()).not.toBe(first);
    expect(heights).toEqual([CONTENT_PX, CONTENT_PX]);
    expect(geom.scrollTop).toBe(120);
    expect(controller.owner).toBe('reading');

    controller.jumpToBottom();
    geom.scrollHeight += ROW_PX;
    source.app.setRows(makeRows(ROW_COUNT + 1));
    await source.reportScrollerBox();
    expect(heights.at(-1)).toBe(CONTENT_PX + ROW_PX);
    expect(geom.scrollTop).toBe(BOTTOM_TARGET_PX + ROW_PX);

    // Detach clears the controller's cached offset, exposing the list's own copy.
    controller.detach();
    expect(source.app.handle()?.getScrollOffset()).toBe(BOTTOM_TARGET_PX + ROW_PX);
  });

  it('stops delivering to an unsubscribed consumer', async () => {
    const source = mountSource();
    await source.reportScrollerBox();
    const received: ContentGeometrySample[] = [];
    const unsubscribe = source.app.handle()?.subscribeContentGeometry((sample) =>
      received.push(sample),
    );
    expect(received).toHaveLength(1);

    unsubscribe?.();
    // A real geometry change: one more row of content.
    source.app.setRows(makeRows(ROW_COUNT + 1));
    await tick();
    await source.reportScrollerBox();

    expect(received).toHaveLength(1);
    // The mount-time subscriber is still wired, so the change did
    // publish — the unsubscribed one simply did not hear it.
    expect(source.propSamples.length).toBeGreaterThan(1);
    expect(source.propSamples.at(-1)?.height).toBe(CONTENT_PX + ROW_PX);
  });
});
