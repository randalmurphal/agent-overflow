import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createUseStickToBottomController,
  type UseStickToBottomController,
  type UseStickToBottomOptions,
} from './index.svelte';
import type { ScrollCorrection } from '../virtual/types';
import { registerNestedScroller } from './wheelAttribution';
import { GESTURE_SESSION_GAP_MS } from './readerInput';
import { RETAIN_ANIMATION_DURATION_MS } from './spring';
import { isLiveContentActive, LIVE_CONTENT_ACTIVE_HOLD_MS } from '../liveContentActivity';
import { clearUiRenderTrace, getUiRenderTraceRecords, setUiRenderTraceEnabled } from '../uiRenderTrace';
import { getSettings } from '../../stores/settings.svelte';
import {
  MockResizeObserver,
  connectTestList,
  stubGeometry,
  type Geometry,
} from './testGeometry';
import { installDiagnosticsCapture } from '../../../test/helpers/diagnostics';

// Stub the geometry that `handlePointerDown` reads to classify a
// pointerdown as "in the scrollbar gutter": offsetWidth (200) wider
// than clientWidth (180) so scrollbarWidth=20, with a bounding rect
// whose right edge is 200. Tests that synthesize scrollbar pointer
// taps use clientX=195 to land inside the 180..200 gutter.
function stubScrollbarGutter(scrollEl: HTMLElement): void {
  Object.defineProperty(scrollEl, 'offsetWidth', { configurable: true, get: () => 200 });
  Object.defineProperty(scrollEl, 'clientWidth', { configurable: true, get: () => 180 });
  vi.spyOn(scrollEl, 'getBoundingClientRect').mockReturnValue({
    x: 0, y: 0, top: 0, left: 0, right: 200, bottom: 600,
    width: 200, height: 600, toJSON: () => ({}),
  } as DOMRect);
}

// rAF frames advance performance.now in 16.67ms steps so the
// scroll-follow spring makes real
// progress per tick in the test environment (happy-dom's rAF doesn't drive
// performance.now on its own). Tests that assert event-driven behavior
// (sync-pin, scroll handler, gesture handlers) don't depend on this — those
// happen synchronously without rAF.
let mockNow = 0;
function nextFrame(): Promise<void> {
  return new Promise<void>((resolve) =>
    requestAnimationFrame(() => {
      mockNow += 16.67;
      resolve();
    }),
  );
}
/** A rAF whose wall-clock gap differs from the steady 16.67ms — models
 * high-refresh frames (8.33), dropped frames (33.34), or a long stall. */
function nextFrameAfter(ms: number): Promise<void> {
  return new Promise<void>((resolve) =>
    requestAnimationFrame(() => {
      mockNow += ms;
      resolve();
    }),
  );
}
// Keep animation frames independent of the warm-up and reader-idle timers.
beforeEach(() => {
  setUiRenderTraceEnabled(false);
  clearUiRenderTrace();
  MockResizeObserver.instances = [];
  vi.stubGlobal('ResizeObserver', MockResizeObserver);
  mockNow = 0;
  vi.spyOn(performance, 'now').mockImplementation(() => mockNow);
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
});
afterEach(() => {
  setUiRenderTraceEnabled(false);
  clearUiRenderTrace();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function getRO(): MockResizeObserver {
  const ro = MockResizeObserver.instances.at(-1);
  if (!ro) throw new Error('no ResizeObserver was created');
  return ro;
}

function mountScroller() {
  const scrollEl = document.createElement('div');
  const contentEl = document.createElement('div');
  scrollEl.appendChild(contentEl);
  document.body.appendChild(scrollEl);
  const geom = { scrollHeight: 1000, clientHeight: 600, scrollTop: 400, contentHeight: 800 };
  stubGeometry(scrollEl, contentEl, geom);
  return { scrollEl, contentEl, geom };
}


async function waitMs(ms: number): Promise<void> {
  await vi.advanceTimersByTimeAsync(ms);
}
async function elapseInput(ms: number): Promise<void> {
  mockNow += ms;
  await waitMs(ms);
}

function fireWheel(target: HTMLElement, deltaY: number): void {
  target.dispatchEvent(new WheelEvent('wheel', { deltaY, bubbles: true }));
}
function fireKey(el: HTMLElement, key: string): void {
  el.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true }));
}
function fireTouchStart(el: HTMLElement, clientY: number): void {
  el.dispatchEvent(new TouchEvent('touchstart', { bubbles: true, touches: [{ clientX: 0, clientY } as Touch] }));
}
function fireTouchMove(el: HTMLElement, clientY: number): void {
  el.dispatchEvent(new TouchEvent('touchmove', { bubbles: true, touches: [{ clientX: 0, clientY } as Touch] }));
}
function fireScroll(el: HTMLElement): void {
  el.dispatchEvent(new Event('scroll'));
}
function fireScrollEnd(el: HTMLElement): void {
  el.dispatchEvent(new Event('scrollend'));
}

// Synchronous delivery. Tests with intervening travel capture their own
// mark at the time the virtualizer would queue the change.
function compensate(
  controller: UseStickToBottomController,
  change: ScrollCorrection,
  preTop = change.target - change.delta,
) {
  const host = controller.virtualizerHost;
  return host.onCompensation(change, host.captureShiftMark(preTop));
}

describe('createUseStickToBottomController', () => {
  let scrollEl: HTMLDivElement;
  let contentEl: HTMLDivElement;
  let geom: Geometry;
  let controller: UseStickToBottomController;

  beforeEach(() => {
    ({ scrollEl, contentEl, geom } = mountScroller());

    controller = createUseStickToBottomController();
    controller.attach(scrollEl, contentEl);
  });

  afterEach(() => {
    controller.detach();
    scrollEl.remove();
  });

  describe('reconnect recovery', () => {
    beforeEach(() => {
      vi.spyOn(contentEl, 'getBoundingClientRect').mockImplementation(() => ({
        height: geom.contentHeight, width: 400,
      } as DOMRect));
      controller.skipWarmup();
    });

    it('accumulates small batches into one large catch-up snap', () => {
      const recovery = controller.beginReconnectRecovery();
      for (let i = 0; i < 3; i++) {
        geom.contentHeight += 250;
        geom.scrollHeight += 250;
        controller.observe('live-content');
        expect(geom.scrollTop).toBe(400);
      }
      recovery.finish();
      expect(geom.scrollTop).toBe(1150);
      expect(controller.owner).toBe('following');
    });

    it('glides through a small catch-up instead of snapping', async () => {
      const recovery = controller.beginReconnectRecovery();
      geom.contentHeight += 100;
      geom.scrollHeight += 100;
      recovery.finish();
      expect(geom.scrollTop).toBe(400);
      expect(controller.autoScrollInFlight()).toBe(true);
      await nextFrame();
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(500);
    });

    it.each(['reading', 'up', 'down', 'cancel'] as const)('preserves user position: %s', (action) => {
      if (action === 'reading') controller.stopFollowing();
      const recovery = controller.beginReconnectRecovery();
      if (action === 'up' || action === 'down') {
        scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: action === 'up' ? -100 : 100 }));
      }
      if (action === 'cancel') recovery.cancel();
      geom.contentHeight += 1200;
      geom.scrollHeight += 1200;
      recovery.finish();
      expect(geom.scrollTop).toBe(400);
    });

    it('does not mistake a keyboard resize for recovered content', () => {
      const recovery = controller.beginReconnectRecovery();
      geom.clientHeight = 100;
      recovery.finish();
      expect(geom.scrollTop).toBe(400);
    });

    it.each([false, true])('a viewport clamp during recovery preserves explicit reader intent (wheel=%s)', (wheel) => {
      controller.detach();
      controller = createUseStickToBottomController();
      const publish = connectTestList(controller);
      controller.attach(scrollEl, 'virtualizer');
      const sample = () => publish({
        height: geom.contentHeight, width: 400,
        viewportHeight: geom.clientHeight - 200,
        windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
      });
      sample();
      controller.skipWarmup();
      const recovery = controller.beginReconnectRecovery();
      if (wheel) fireWheel(scrollEl, -100);
      // A disappearing banner grows the viewport. Chromium clamps the old
      // bottom before replay adds content; the pause deliberately prevents
      // authored scroll writes that could otherwise tag this event.
      geom.clientHeight += 32;
      geom.scrollTop -= 32;
      sample();
      fireScroll(scrollEl);
      geom.contentHeight += 1200;
      geom.scrollHeight += 1200;
      sample();
      recovery.finish();
      expect(geom.scrollTop).toBe(wheel ? 368 : 1568);
    });

    it('a viewport clamp whose scroll event precedes its geometry sample still catches up', () => {
      controller.detach();
      controller = createUseStickToBottomController();
      const publish = connectTestList(controller);
      controller.attach(scrollEl, 'virtualizer');
      const sample = () => publish({
        height: geom.contentHeight, width: 400,
        viewportHeight: geom.clientHeight - 200,
        windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
      });
      sample();
      controller.skipWarmup();
      // The reader's own scroll to the bottom leaves the ledger there.
      fireScroll(scrollEl);
      const recovery = controller.beginReconnectRecovery();
      // The banner row's text change grows the viewport; the virtualizer's
      // sample for it lands a frame after the browser's clamp event.
      geom.clientHeight += 32;
      geom.scrollTop -= 32;
      fireScroll(scrollEl);
      sample();
      geom.contentHeight += 1200;
      geom.scrollHeight += 1200;
      sample();
      recovery.finish();
      expect(geom.scrollTop).toBe(1568);
    });

    it('measures full virtual growth without a mounted content element', () => {
      controller.detach();
      controller = createUseStickToBottomController();
      const publish = connectTestList(controller);
      controller.attach(scrollEl, 'virtualizer');
      publish({
        height: geom.contentHeight,
        width: 400,
        viewportHeight: geom.clientHeight - 200,
        windowMeasured: true,
        maxFirstMeasureCorrectionPx: 0,
      });
      controller.skipWarmup();

      const recovery = controller.beginReconnectRecovery();
      // Multi-viewport replay arrives while disconnected; no contentEl rect exists.
      geom.contentHeight += 1500;
      geom.scrollHeight += 1500;
      publish({
        height: geom.contentHeight,
        width: 400,
        viewportHeight: geom.clientHeight - 200,
        windowMeasured: true,
        maxFirstMeasureCorrectionPx: 0,
      });
      recovery.finish();
      expect(geom.scrollTop).toBe(1900);
    });
  });

  it('resets typesetting on attach, initial rows, a switch and the landing after a load', () => {
    const onWarmupArmed = vi.fn();
    const c = createUseStickToBottomController({
      onWarmupArmed,
    });
    c.attach(scrollEl, 'virtualizer');
    expect(onWarmupArmed).toHaveBeenCalledTimes(1);

    c.skipWarmup();
    c.armWarmup();
    expect(onWarmupArmed).toHaveBeenCalledTimes(2);

    c.skipWarmup();
    c.beginRestore();
    expect(c.isWarm).toBe(false);
    expect(onWarmupArmed).toHaveBeenCalledTimes(3);

    // A load can outlast warm-up on an empty pane.
    c.skipWarmup();
    c.finishRestore('bottom');
    expect(c.isWarm).toBe(false);
    expect(onWarmupArmed).toHaveBeenCalledTimes(4);
    c.detach();
  });

  it('one observation reports content and viewport changes after positioning', () => {
    controller.detach();
    const report = vi.fn();
    controller = createUseStickToBottomController({ onElementGeometry: report });
    controller.attach(scrollEl, contentEl);
    const ro = getRO();
    const height = vi.spyOn(scrollEl, 'scrollHeight', 'get');
    ro.fireTogether([scrollEl, 600], [contentEl, 800]);
    expect(height).toHaveBeenCalledTimes(1);
    controller.skipWarmup();
    expect(geom.scrollTop).toBe(400);

    // Viewport/cap shrinks (e.g. ActivityRun cap retracts) while content height is unchanged:
    // the controller's own scrollEl observation updates cachedBottomTarget and pins without
    // requiring a manual observe('composer-geometry') call.
    geom.clientHeight = 500; // maxScroll grows 400 -> 500
    report.mockClear();
    height.mockClear();
    ro.fire(scrollEl, 500);
    expect(height).toHaveBeenCalledTimes(1);
    expect(geom.scrollTop).toBe(500);
    expect(report).toHaveBeenCalledExactlyOnceWith({ scrollTop: 500, scrollHeight: 1000, clientHeight: 500 });

    controller.readAt(120);
    geom.clientHeight = 540;
    geom.contentHeight = 920;
    geom.scrollHeight = 1120;
    report.mockClear();
    height.mockClear();
    ro.fireTogether([scrollEl, 540], [contentEl, 920, 400]);
    expect(height).toHaveBeenCalledTimes(1);
    expect(geom.scrollTop).toBe(120);
    expect(report).toHaveBeenCalledExactlyOnceWith({ scrollTop: 120, scrollHeight: 1120, clientHeight: 540 });
  });

  it('RO-sourced spring ticks reuse their target and authoritative write readback', async () => {
    getRO().fire(contentEl, 800);
    controller.skipWarmup();
    controller.markStructuralContentPending();
    geom.scrollHeight = 1600;
    geom.contentHeight = 1400;
    getRO().fire(contentEl, 1400);
    const height = vi.spyOn(scrollEl, 'scrollHeight', 'get');
    const top = vi.spyOn(scrollEl, 'scrollTop', 'get');
    const writes = vi.spyOn(scrollEl, 'scrollTop', 'set');
    for (let i = 0; i < 6; i++) await nextFrame();
    expect(writes).toHaveBeenCalledTimes(6);
    expect(height).not.toHaveBeenCalled();
    expect(top).toHaveBeenCalledTimes(12); // live travel check and write readback
    expect(geom.scrollTop).toBeGreaterThan(400);
    expect(geom.scrollTop).toBeLessThan(1000);
    // A cap change redirects the existing chase without skipping to its end.
    geom.clientHeight = 700;
    getRO().fire(scrollEl, 700);
    await nextFrame();
    expect(geom.scrollTop).toBeLessThan(900);
    for (let i = 0; i < 90 && geom.scrollTop !== 900; i++) await nextFrame();
    expect(geom.scrollTop).toBe(900);
    controller.stopFollowing();
    fireScroll(scrollEl);
    expect(controller.owner).toBe('reading');
  });

  describe('virtualizerHost', () => {
    it('moves both geometry and write receipts to the replacement before the old list cleans up', () => {
      geom.scrollTop = 120;
      controller.attach(scrollEl, 'virtualizer');
      const host = controller.virtualizerHost;
      const stopFirst = vi.fn();
      const stopSecond = vi.fn();
      const oldWrite = vi.fn();
      const write = vi.fn();
      const oldScroll = vi.fn();
      const scroll = vi.fn();
      const first = host.connect({
        handleScroll: oldScroll,
        beginReading() {},
        restoreRange() { controller.applyMeasuredShift(60); },
        noteScrollTopWritten: oldWrite,
        subscribeContentGeometry: () => stopFirst,
      });
      const second = host.connect({
        handleScroll: scroll,
        beginReading() {},
        restoreRange() {},
        noteScrollTopWritten: write,
        subscribeContentGeometry: () => stopSecond,
      });
      expect(stopFirst).toHaveBeenCalledOnce();
      expect(oldWrite).toHaveBeenCalledWith(180, 'shift');
      first();
      controller.readAt(90);
      fireScroll(scrollEl);
      expect(scroll).toHaveBeenCalledExactlyOnceWith(90);
      expect(oldScroll).not.toHaveBeenCalled();
      expect(oldWrite).toHaveBeenCalledOnce();
      expect(write).toHaveBeenCalledOnce();
      expect(write).toHaveBeenCalledWith(90, 'place');
      expect(stopSecond).not.toHaveBeenCalled();
      second();
      expect(stopSecond).toHaveBeenCalledOnce();
    });

    it('is one stable controlled host over the controller ports', () => {
      const host = controller.virtualizerHost;
      expect(controller.virtualizerHost).toBe(host);
      expect(host.kind).toBe('controlled');
      host.applyScrollTarget(120);
      expect(host.knownScrollTop()).toBe(120);
      expect(geom.scrollTop).toBe(120);
      expect(controller.owner).toBe('following');
      expect(host.liveScrollTopForMutation).toBe(controller.liveScrollTopForMutation);
      expect(host.readerInputRevision()).toBe(controller.readerInputRevision);
    });

    it('hands ownership to the reader before placing a row or pixel destination', () => {
      const host = controller.virtualizerHost;
      const list = {
        scrollToIndex(index: number) {
          expect(host.followsBottom()).toBe(false);
          host.applyScrollTarget(index * 100);
        },
      };
      controller.readAt({ list, index: 2, align: 'center' });
      expect(geom.scrollTop).toBe(200);
      expect(controller.owner).toBe('reading');

      controller.jumpToBottom();
      const placed: number[] = [];
      const beginReading = vi.fn();
      const unsubscribe = host.connect({
        beginReading,
        handleScroll() {},
        restoreRange() {},
        noteScrollTopWritten(top) {
          expect(controller.owner).toBe('reading');
          placed.push(top);
        },
        subscribeContentGeometry: () => () => {},
      });
      controller.readAt(90);
      unsubscribe();
      controller.jumpToBottom();
      expect(beginReading).toHaveBeenCalledOnce();
      expect(placed).toEqual([90]);
    });

    it('tracks a reading anchor exactly while the controller is not sticky', () => {
      const host = controller.virtualizerHost;
      expect(controller.isSticky).toBe(true);
      expect(host.followsBottom()).toBe(true);
      geom.scrollTop = 100;
      controller.stopFollowing();
      fireScroll(scrollEl);
      expect(controller.isSticky).toBe(false);
      expect(host.followsBottom()).toBe(false);
      controller.jumpToBottom();
      expect(controller.isSticky).toBe(true);
      expect(host.followsBottom()).toBe(true);
    });
  });

  describe('initial state', () => {
    it('starts following the end', () => {
      expect(controller.isSticky).toBe(true);
      expect(controller.owner).toBe('following');
    });

    it('keeps a reader in history after movement', () => {
      geom.scrollTop = 100;
      controller.stopFollowing();
      fireScroll(scrollEl);
      expect(controller.isSticky).toBe(false);
      expect(controller.owner).toBe('reading');
    });

    it('first content RO fire snaps scrollTop to target when sticky', () => {
      geom.scrollTop = 0; // start at top
      const ro = getRO();
      ro.fire(contentEl, 800);
      // target = max(0, scrollHeight - clientHeight) = 1000 - 600 = 400
      expect(geom.scrollTop).toBe(400);
    });

    it('escape suppresses both first-fire snap AND positive-delta sync-pin', async () => {
      controller.stopFollowing();
      geom.scrollTop = 0;
      const ro = getRO();
      // First fire — would snap to bottom in the default sticky state,
      // but escape must hold.
      ro.fire(contentEl, 800);
      expect(geom.scrollTop).toBe(0);

      // Subsequent positive-delta fire (the engine finishes measuring more
      // rows). Sync-pin would write scrollTop if escape were false.
      ro.fire(contentEl, 1000);
      // Allow rAF + tick for any pin that wrongly fired.
      await nextFrame();
      await nextFrame();
      expect(geom.scrollTop).toBe(0);
      expect(controller.owner).toBe('reading');

      // jumpToBottom clears escape and snaps to target — this is what
      // the scroll-to-bottom chip does.
      controller.jumpToBottom();
      expect(geom.scrollTop).toBe(400);
      expect(controller.owner).toBe('following');
    });
  });

  it('reports native and scrollbar travel once, excluding authored movement', () => {
    controller.detach();
    const travel: number[][] = [];
    controller = createUseStickToBottomController({
      onViewportTravel: (top, delta) => travel.push([top, delta]),
    });
    controller.attach(scrollEl, contentEl);
    controller.jumpToBottom();
    fireScroll(scrollEl);
    controller.readAt(100);
    fireScroll(scrollEl);
    expect(travel).toEqual([]);

    geom.scrollTop = 75;
    fireScroll(scrollEl);
    const thumb = controller.overlayScrollbarControl;
    thumb.begin();
    thumb.scrollTo(150);
    fireScroll(scrollEl);
    thumb.end(false);
    expect(travel).toEqual([[75, -25], [150, 75]]);
  });

  describe('onScrollTopWritten', () => {
    it('reports every chokepoint write with the browser readback', () => {
      controller.detach();
      const written: number[] = [];
      controller = createUseStickToBottomController({
        onScrollTopWritten: (top) => written.push(top),
      });
      controller.attach(scrollEl, contentEl);
      written.length = 0;
      geom.scrollTop = 0;
      controller.jumpToBottom();
      expect(geom.scrollTop).toBe(400);
      expect(written).toEqual([400]);
      // The readback, not the request: a write past the max clamps.
      controller.virtualizerHost.applyScrollTarget(5000);
      expect(written.at(-1)).toBe(geom.scrollTop);
      expect(written.at(-1)).toBeLessThanOrEqual(400);
    });
  });

  describe('wheel handler', () => {
    it('wheel up on outer scrollEl escapes immediately', () => {
      fireWheel(scrollEl, -50);
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('unattributed movement after a resize leaves follow enabled', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);

      geom.scrollTop = 350;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');

      await elapseInput(180);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
      expect(geom.scrollTop).toBe(350);
    });

    it('confirms wheel-up escape even when the scroll event overlaps content resize', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 399;
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      expect(geom.scrollTop).toBe(399);
    });

    it('a wheel at the top of a nested scroller escapes the outer follow', () => {
      const nested = document.createElement('div');
      contentEl.appendChild(nested);
      const unregister = registerNestedScroller(nested);
      try {
        fireWheel(nested, -50);
        expect(controller.owner).toBe('reading');
      } finally {
        unregister();
      }
    });

    it('wheel down while sticky is a no-op', () => {
      fireWheel(scrollEl, 50);
      expect(controller.owner).toBe('following');
    });

    it('scrollbar pointer interaction escapes immediately', () => {
      stubScrollbarGutter(scrollEl);

      scrollEl.dispatchEvent(
        new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, clientY: 300 }),
      );
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('scrollbar drag down to the bottom re-sticks', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      stubScrollbarGutter(scrollEl);
      scrollEl.dispatchEvent(
        new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, clientY: 300 }),
      );
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('accepts a native thumb landing delivered after release', () => {
      getRO().fire(contentEl, 800);
      stubScrollbarGutter(scrollEl);
      scrollEl.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, pointerId: 1 }));
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      scrollEl.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, pointerId: 1 }));
      expect(controller.owner).toBe('reading');

      geom.scrollTop = 400;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');
    });

    it('scrollbar drag upward escapes after an earlier drag-to-bottom re-stick', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);

      stubScrollbarGutter(scrollEl);
      scrollEl.dispatchEvent(
        new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, clientY: 300 }),
      );
      geom.scrollTop = 400;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');

      geom.scrollTop = 300;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it.each(['pointerup', 'pointercancel'])(
      '%s ends scrollbar drag restick consent for later bottom scrolls',
      (eventName) => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        fireWheel(scrollEl, -50);
        geom.scrollTop = 300;
        fireScroll(scrollEl);
        expect(controller.owner).toBe('reading');

        stubScrollbarGutter(scrollEl);
        scrollEl.dispatchEvent(
          new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, clientY: 300 }),
        );
        document.dispatchEvent(new PointerEvent(eventName, { bubbles: true, isPrimary: true }));

        geom.scrollTop = 400;
        fireScroll(scrollEl);

        expect(controller.owner).toBe('reading');
        expect(controller.isSticky).toBe(false);
      },
    );

    it('middle-button autoscroll pointer input escapes immediately', () => {
      scrollEl.dispatchEvent(
        new PointerEvent('pointerdown', { bubbles: true, button: 1, isPrimary: true, clientX: 80, clientY: 300 }),
      );

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('wheel up does nothing when content fits in viewport', () => {
      geom.scrollHeight = 600; // = clientHeight, no overflow
      fireWheel(scrollEl, -50);
      expect(controller.owner).toBe('following');
    });
  });

  describe('keyboard handler', () => {
    it.each(['ArrowUp', 'PageUp', 'Home'])('%s escapes immediately', (key) => {
      fireKey(scrollEl, key);
      expect(controller.owner).toBe('reading');
    });

    it.each(['ArrowDown', 'PageDown', 'End'])('%s does not escape (handled by re-stick path)', (key) => {
      fireKey(scrollEl, key);
      expect(controller.owner).toBe('following');
    });

    it.each([
      ['a textarea', () => document.createElement('textarea')],
      ['an input', () => document.createElement('input')],
      ['a select', () => document.createElement('select')],
      ['inside a contenteditable', () => {
        const editor = document.createElement('div');
        editor.setAttribute('contenteditable', 'true');
        const line = document.createElement('p');
        editor.append(line);
        return line;
      }],
    ])('%s: ArrowUp moves the caret and keeps follow', (_name, make) => {
      const field = make();
      contentEl.append(field.closest('[contenteditable]') ?? field);
      fireKey(field, 'ArrowUp');
      expect(controller.owner).toBe('following');
    });
  });

  describe('touch handler', () => {
    it('finger moves down (dy > 1) escapes immediately', () => {
      fireTouchStart(scrollEl, 100);
      fireTouchMove(scrollEl, 130); // dy = +30
      expect(controller.owner).toBe('reading');
    });

    it('finger moves up (dy < -1) is a no-op (re-stick path handles it)', () => {
      fireTouchStart(scrollEl, 200);
      fireTouchMove(scrollEl, 150); // dy = -50
      expect(controller.owner).toBe('following');
    });

    it('ignores tiny touch deltas (≤ 1px)', () => {
      fireTouchStart(scrollEl, 100);
      fireTouchMove(scrollEl, 100.5);
      expect(controller.owner).toBe('following');
    });
  });

  describe('content ResizeObserver', () => {
    it('positive delta + sticky sync-pins scrollTop to the new target in the same callback', async () => {
      // Sync pin: contentEl growing AND scrollTop catching up happen in
      // the same paint frame. No rAF gap, no perceptible motion.
      const ro = getRO();
      ro.fire(contentEl, 800); // initial
      // Content grows; scroll target also grows.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      // Single synchronous write inside the RO callback.
      expect(geom.scrollTop).toBe(600);
      // No rAF tick advances scrollTop further.
      const after = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(after);
    });

    it('escaped thinking-style grow, same-height, shrink, and grow updates do not re-stick', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      controller.stopFollowing();
      geom.scrollTop = 200;

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      ro.fire(contentEl, 1000);

      geom.scrollHeight = 1160;
      geom.contentHeight = 960;
      ro.fire(contentEl, 960);

      geom.scrollHeight = 1320;
      geom.contentHeight = 1120;
      ro.fire(contentEl, 1120);
      await nextFrame();

      expect(geom.scrollTop).toBe(200);
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('shrinking content re-pins a following viewport', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial; scrollTop becomes 400
      geom.scrollHeight = 800;
      geom.contentHeight = 600;
      // Without a re-pin, scrollTop=400 means distance = 800 - 400 - 600 = -200.
      ro.fire(contentEl, 600);
      // Re-pinned to target = max(0, 800 - 600) = 200.
      expect(geom.scrollTop).toBe(200);
    });

    it('re-pins on shrink when remeasurement moved follow far from the bottom', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial end at 400
      expect(controller.owner).toBe('following');

      // Simulate a virtualizer compensation moving scrollTop away from
      // bottom AND the content shrinking at the same layout pass.
      compensate(controller, { kind: 'remeasure-above', delta: -200, target: 200 });
      fireScroll(scrollEl);
      geom.scrollHeight = 900;
      geom.contentHeight = 700;
      ro.fire(contentEl, 700);

      expect(geom.scrollTop).toBe(300);
    });

    it('keeps an escaped reader in place through a shrink near the end', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial; scrollTop=400, target=400
      geom.scrollTop = 340; // distance = 1000 - 340 - 600 = 60 (near-bottom)
      controller.stopFollowing();
      expect(controller.owner).toBe('reading');

      // Shrink contentEl without changing scrollHeight: delta=-100,
      // target unchanged at 400, scrollTop=340 < target so no overshoot.
      geom.contentHeight = 700;
      ro.fire(contentEl, 700);
      await nextFrame();
      expect(geom.scrollTop).toBe(340);
    });

    it('negative delta does NOT re-pin while pauseAutoScroll lease is held', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial; scrollTop=400
      geom.scrollTop = 340;
      const release = controller.pauseAutoScroll();

      geom.contentHeight = 700;
      ro.fire(contentEl, 700);
      await nextFrame();
      expect(geom.scrollTop).toBe(340);

      release();
    });

    it('overscroll guard clamps scrollTop > target', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial
      // Force scrollTop above target externally (e.g. a compensation mis-landing).
      geom.scrollTop = 500; // target = 400
      geom.scrollHeight = 900; // shrink
      geom.contentHeight = 700;
      ro.fire(contentEl, 700);
      // Target now = max(0, 900 - 600) = 300; clamped.
      expect(geom.scrollTop).toBeLessThanOrEqual(300);
    });

    it('overscroll guard does NOT clamp when escaped (preserves user mid-history position)', () => {
      // The overshoot guard's purpose is to fix invalid scrollTop
      // states from compensation mis-landings or browser auto-clamping,
      // but when the user has explicitly escaped, the browser's own
      // clamp will fix any out-of-range scrollTop on the next paint
      // and we must NOT yank the user to the bottom. Without this
      // gate, a compensation write that nudges scrollTop past a freshly
      // shrunk target could snap the user from mid-history to bottom
      // as a side-effect of an above-viewport row remeasure.
      const ro = getRO();
      ro.fire(contentEl, 800); // initial — sets previousHeight=800
      controller.stopFollowing();
      // Simulate the shift-then-shrink scenario: scrollTop now
      // sits past the new target.
      geom.scrollTop = 500;
      geom.scrollHeight = 900;
      geom.contentHeight = 700;
      ro.fire(contentEl, 700); // delta = -100, overshoot would fire
      // Escape gate: NO write. scrollTop stays at 500. The browser
      // will clamp it itself on the next paint, or the user can
      // intentionally scroll. The controller does NOT slam them down.
      expect(geom.scrollTop).toBe(500);
      // And escape is still set.
      expect(controller.owner).toBe('reading');
    });

    it('overscroll guard does NOT clamp while pauseAutoScroll lease is held', () => {
      // Symmetric guard: the resizer/drawer-during-drag lease should
      // also suppress the overshoot snap, matching the positive and
      // negative pin branches that already check pauseDepth.
      const ro = getRO();
      ro.fire(contentEl, 800); // initial
      const release = controller.pauseAutoScroll();
      geom.scrollTop = 500;
      geom.scrollHeight = 900;
      geom.contentHeight = 700;
      ro.fire(contentEl, 700);
      expect(geom.scrollTop).toBe(500);
      release();
    });

    it('stops re-pinning an idle sub-pixel oscillation at the bottom (settle-vibration deadband)', () => {
      // Reproduces the idle full-viewport "vibration" limit cycle confirmed
      // from bug-report-20260701T012813Z (WSLg, fractional DPR). While pinned
      // at the bottom with NO spring in flight (springToken === 0),
      // `contentRect.height` lands on an X.5 boundary and flips ±2px every
      // ResizeObserver delivery; the bottom target flips with it. The sync-pin
      // used to re-pin scrollTop on EVERY nonzero delta — that write perturbed
      // fractional layout, the RO re-fired the opposite delta, and the cycle
      // sustained itself (~2 writes per cycle, forever; the whole viewport
      // shimmers). The IDLE_REPIN_DEADBAND_PX gate stops re-pinning once
      // scrollTop is already within the deadband of the bottom, breaking the
      // feedback at its source. Without the gate this asserts FAILS (~24
      // writes across 12 cycles).
      const ro = getRO();
      // Pin at the exact bottom (scrollTop 400 === scrollHeight - clientHeight).
      ro.fire(contentEl, 800);
      expect(geom.scrollTop).toBe(400);

      // Count the controller's scrollTop write DECISIONS — each writeScrollTop
      // assigns scrollEl.scrollTop exactly once. The test's own browser-clamp
      // simulation writes the `geom` field directly and is NOT counted.
      let controllerWrites = 0;
      const desc = Object.getOwnPropertyDescriptor(scrollEl, 'scrollTop')!;
      const realGet = desc.get as () => number;
      const realSet = desc.set as (value: number) => void;
      Object.defineProperty(scrollEl, 'scrollTop', {
        configurable: true,
        get: realGet,
        set(value: number) {
          controllerWrites += 1;
          realSet.call(this, value);
        },
      });

      // 12 net-zero ±2px cycles. scrollHeight tracks contentHeight (constant
      // padding). On each shrink the browser clamps scrollTop into range
      // synchronously before the RO fires — modeled by writing geom directly.
      for (let i = 0; i < 12; i++) {
        geom.contentHeight = 802; // grow +2
        geom.scrollHeight = 1002;
        ro.fire(contentEl, 802);
        geom.contentHeight = 800; // shrink -2
        geom.scrollHeight = 1000;
        geom.scrollTop = Math.min(geom.scrollTop, geom.scrollHeight - geom.clientHeight);
        ro.fire(contentEl, 800);
      }

      // With the deadband the controller recognizes it is within the band of
      // the bottom and stops re-pinning. Without it, ~24 writes accumulate.
      expect(controllerWrites).toBeLessThanOrEqual(2);
    });

    it('still pins line-sized growth beyond the deadband (deadband is sub-line)', () => {
      // Guards the upper bound: the deadband must not swallow a genuine line
      // of streaming content. A wrapped line (~24px, gap ≫ IDLE_REPIN_DEADBAND
      // _PX) still pins exactly to the new bottom on the sync-pin path — real
      // growth moves the target a line-height away, clearing the deadband.
      const ro = getRO();
      ro.fire(contentEl, 800);
      expect(geom.scrollTop).toBe(400);
      geom.contentHeight = 824;
      geom.scrollHeight = 1024;
      ro.fire(contentEl, 824);
      expect(geom.scrollTop).toBe(424); // target = 1024 - 600, pinned exactly
    });
  });

  describe('programmatic scroll write', () => {
    it('preserves inline scroll behavior during an explicit jump', () => {
      scrollEl.style.scrollBehavior = 'smooth';
      geom.scrollTop = 100;
      controller.jumpToBottom();
      expect(geom.scrollTop).toBe(400);
      expect(scrollEl.style.scrollBehavior).toBe('smooth');
    });

    it('does not read computed styles during scroll writes', () => {
      const getComputedStyleSpy = vi.spyOn(window, 'getComputedStyle');
      const ro = getRO();
      ro.fire(contentEl, 800);
      expect(getComputedStyleSpy).not.toHaveBeenCalled();
    });

    it('reads scroll geometry once in its scroll event for downstream sharing', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      let reads = 0;
      Object.defineProperty(scrollEl, 'scrollTop', {
        configurable: true,
        get: () => {
          reads++;
          return geom.scrollTop;
        },
        set: (value: number) => {
          geom.scrollTop = Math.max(
            0,
            Math.min(value, geom.scrollHeight - geom.clientHeight),
          );
        },
      });

      fireScroll(scrollEl);

      expect(reads).toBe(1);
    });

    it('counts only actual travel when native events arrive late or more than once', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      expect(geom.scrollTop).toBe(500);

      const before = controller.readerInputRevision;
      mockNow += 600;
      fireScroll(scrollEl);
      fireScroll(scrollEl);
      expect(controller.readerInputRevision).toBe(before);

      geom.scrollTop = 460;
      fireScroll(scrollEl);
      expect(controller.readerInputRevision).toBe(before + 1);
      expect(controller.owner).toBe('following');
    });

    it('re-sticks when an above-viewport shift coalesces with a downward landing at the new bottom', () => {
      const ro = getRO();
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900); // maxScroll = 500
      controller.stopFollowing();
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      // Reader wheels +100 toward bottom (500), while +100 above-viewport growth
      // shifts content so bottom becomes 600 and scrollTop shifts 400 -> 500.
      fireWheel(scrollEl, 100);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      compensate(controller, { kind: 'remeasure-above', delta: 100, target: 500 });
      expect(geom.scrollTop).toBe(500);

      // First scroll event lands at 600 (coalesced commit + reader's +100 down motion).
      geom.scrollTop = 600;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
    });

    it('the measured shift does not double-subtract a post-clamp ActivityRun delta', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // scrollTop = 400, maxScroll = 400
      // Simulate head-advance: -100 above + +60 below -> browser clamped 400 -> 360.
      geom.scrollHeight = 960;
      geom.contentHeight = 760;
      geom.scrollTop = 360;

      const outcome = controller.applyMeasuredShift(-60);
      expect(outcome).toMatchObject({ status: 'applied', kind: 'shift', top: 300 });
      expect(geom.scrollTop).toBe(300);
    });

    function withNestedScroller(
      parent: HTMLElement,
      initial: { scrollHeight: number; clientHeight: number; scrollTop: number },
      fn: (nested: HTMLDivElement, state: { scrollTop: number }) => void,
    ): void {
      const nested = document.createElement('div');
      const state = { scrollTop: initial.scrollTop };
      Object.defineProperty(nested, 'scrollHeight', { configurable: true, get: () => initial.scrollHeight });
      Object.defineProperty(nested, 'clientHeight', { configurable: true, get: () => initial.clientHeight });
      Object.defineProperty(nested, 'scrollTop', {
        configurable: true,
        get: () => state.scrollTop,
        set: (v: number) => {
          state.scrollTop = v;
        },
      });
      parent.appendChild(nested);
      const unregister = registerNestedScroller(nested);
      try {
        fn(nested, state);
      } finally {
        unregister();
        nested.remove();
      }
    }

    function withActiveSelection(container: HTMLElement, fn: () => void): void {
      document.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, buttons: 1, pointerType: 'mouse' }));
      const fakeRange = { commonAncestorContainer: container } as unknown as Range;
      const selSpy = vi.spyOn(window, 'getSelection').mockReturnValue({
        rangeCount: 1,
        getRangeAt: () => fakeRange,
      } as unknown as Selection);
      try {
        fn();
      } finally {
        selSpy.mockRestore();
        document.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, buttons: 0, pointerType: 'mouse' }));
      }
    }

    it('partial multi-shift commits do not transfer a nested gesture (up or down) or infer selection input', () => {
      const ro = getRO();
      geom.scrollHeight = 1800;
      geom.contentHeight = 1600;
      ro.fire(contentEl, 1600); // maxScroll = 1200

      // 1. Escaped at 1000 with a nested downward wheel session: +120 and +80 shifts land at 1200 (bottom),
      //    then events arrive for exact (1120 -> 1200) and coalesced-motion (1118 -> 1198) partial commits.
      //    Neither may transfer the wheel session to outer or re-stick at bottom.
      for (const [firstTop, secondTop] of [[1120, 1200], [1118, 1198]] as const) {
        controller.stopFollowing();
        geom.scrollTop = 1000;
        fireScroll(scrollEl);
        const revBeforeDown = controller.readerInputRevision;
        withNestedScroller(contentEl, { scrollHeight: 600, clientHeight: 200, scrollTop: 50 }, (nested) => {
          fireWheel(nested, 80);
          expect(controller.owner).toBe('reading');

          controller.applyMeasuredShift(120);
          controller.applyMeasuredShift(80);
          expect(geom.scrollTop).toBe(1200);

          geom.scrollTop = firstTop;
          fireScroll(scrollEl);
          geom.scrollTop = secondTop;
          fireScroll(scrollEl);
          expect(controller.owner).toBe('reading');
          expect(controller.readerInputRevision).toBe(revBeforeDown);
        });
      }

      // 2. Pinned with a nested upward wheel session: same-sign (+120, +80) and opposing-sign
      //    (-120, +120, net 0) partial commits must not escape outer follow.
      controller.jumpToBottom();
      geom.scrollHeight = 3200;
      geom.contentHeight = 3000;
      ro.fire(contentEl, 3000); // pinned at 2600
      geom.scrollHeight = 3400;
      geom.contentHeight = 3200;
      withNestedScroller(contentEl, { scrollHeight: 600, clientHeight: 200, scrollTop: 120 }, (nested) => {
        fireWheel(nested, -40);
        controller.applyMeasuredShift(120);
        controller.applyMeasuredShift(80);

        geom.scrollTop = 2720;
        fireScroll(scrollEl);
        geom.scrollTop = 2800;
        fireScroll(scrollEl);
        expect(controller.owner).toBe('following');

        // Opposing-sign zero-net shifts (-120 then +120) from 2800: 2680 then 2800 must stay pinned.
        controller.applyMeasuredShift(-120);
        controller.applyMeasuredShift(120);
        geom.scrollTop = 2680;
        fireScroll(scrollEl);
        geom.scrollTop = 2800;
        fireScroll(scrollEl);
        expect(controller.owner).toBe('following');
      });

      // 3. Pinned with a stationary held selection: intermediate partial commit (2920) and final
      //    commit (3000) must neither escape nor advance readerInputRevision.
      geom.scrollHeight = 3600;
      geom.contentHeight = 3400;
      const revBeforeSel = controller.readerInputRevision;
      withActiveSelection(scrollEl, () => {
        controller.applyMeasuredShift(120);
        controller.applyMeasuredShift(80);

        geom.scrollTop = 2920;
        fireScroll(scrollEl);
        geom.scrollTop = 3000;
        fireScroll(scrollEl);
        expect(controller.owner).toBe('following');
        expect(controller.readerInputRevision).toBe(revBeforeSel);
      });
    });

    it('a slight upward scroll from the bottom with a one-pixel rebound stays escaped, and growth does not pull the reader back', async () => {
      const ro = getRO();
      geom.scrollHeight = 2200;
      geom.contentHeight = 2000;
      ro.fire(contentEl, 2000); // pinned at maxScroll = 1600
      controller.skipWarmup();
      expect(geom.scrollTop).toBe(1600);

      fireWheel(scrollEl, -3);
      geom.scrollTop = 1597;
      fireScroll(scrollEl);
      fireWheel(scrollEl, 1);
      geom.scrollTop = 1598;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      for (let i = 0; i < 4; i++) {
        geom.scrollHeight += 40;
        geom.contentHeight += 40;
        ro.fire(contentEl, geom.contentHeight);
        await nextFrame();
      }
      expect(controller.autoScrollInFlight()).toBe(false);
      expect(geom.scrollTop).toBe(1598);
    });

    it('a nested-owned upward gesture that chains to the outer scroller under a pending shift escapes, and growth after the gesture stops does not pull the reader back', async () => {
      const ro = getRO();
      geom.scrollHeight = 2200;
      geom.contentHeight = 2000;
      ro.fire(contentEl, 2000); // pinned at maxScroll = 1600
      controller.skipWarmup();
      expect(geom.scrollTop).toBe(1600);
      expect(controller.owner).toBe('following');

      withNestedScroller(contentEl, { scrollHeight: 600, clientHeight: 200, scrollTop: 30 }, (nested, nestedState) => {
        // The gesture starts inside a nested box that can still move up: it owns the session.
        fireWheel(nested, -30);
        nestedState.scrollTop = 0;
        expect(controller.owner).toBe('following');

        // A row above the viewport grows; engine compensation queues a +20 shift whose
        // scroll event has not arrived yet.
        geom.scrollHeight += 20;
        geom.contentHeight += 20;
        controller.applyMeasuredShift(20);
        const authored = geom.scrollTop;
        expect(authored).toBe(1620);

        // The nested box is at its top; the continuing gesture chains to the outer scroller,
        // which moves up 60px. The browser coalesces the shift and the travel into one event.
        fireWheel(nested, -60);
        geom.scrollTop = authored - 60;
        fireScroll(scrollEl);
      });
      expect(controller.owner).toBe('reading');

      const readerTop = geom.scrollTop;
      for (let i = 0; i < 4; i++) {
        geom.scrollHeight += 40;
        geom.contentHeight += 40;
        ro.fire(contentEl, geom.contentHeight);
        await nextFrame();
      }
      // Past the reader-idle tail: quiescence retires the pending epoch.
      await elapseInput(400);
      geom.scrollHeight += 40;
      geom.contentHeight += 40;
      ro.fire(contentEl, geom.contentHeight);
      for (let i = 0; i < 6; i++) await nextFrame();
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(readerTop);
    });

    it('applyEngineCompensation forwards captureShiftMark in both directions (ignores pre-mark clamp, deducts post-mark clamp)', () => {
      const ro = getRO();
      geom.scrollHeight = 1650;
      geom.contentHeight = 1450;
      ro.fire(contentEl, 1450); // maxScroll = 1050, scrollTop = 1050

      // 1. Pre-mark tail shrink clamps 1050 -> 950; regrow to 1050, capture mark, move to 940,
      //    then shrink to 950: stale pre-mark clamp must be ignored (940 - 100 = 840).
      geom.scrollHeight = 1550;
      geom.contentHeight = 1350;
      geom.scrollTop = 950;
      fireScroll(scrollEl);

      geom.scrollHeight = 1650;
      geom.contentHeight = 1450;
      controller.stopFollowing();
      geom.scrollTop = 1050;
      fireScroll(scrollEl);
      const staleMark = controller.virtualizerHost.captureShiftMark(1050);

      geom.scrollTop = 940;
      fireScroll(scrollEl);
      geom.scrollHeight = 1550;
      geom.contentHeight = 1350;
      expect(controller.virtualizerHost.onCompensation({ kind: 'remeasure-above', delta: -100, target: 840 }, staleMark).status).toBe('applied');
      expect(geom.scrollTop).toBe(840);
      fireScroll(scrollEl);

      // 2. Post-mark shrink clamp + upward coast: capture mark at 1000, range shrinks 1000 -> 950
      //    (-50 clamp witnessed after mark), reader coasts 950 -> 940 before compensation delivers.
      //    Forwarding the mark deducts the -50 clamp so only -50 remains (940 - 50 = 890);
      //    dropping the mark would apply the full -100 and wrongly land at 840.
      geom.scrollHeight = 1600;
      geom.contentHeight = 1400;
      geom.scrollTop = 1000;
      fireScroll(scrollEl);
      const liveMark = controller.virtualizerHost.captureShiftMark(1000);

      geom.scrollHeight = 1550;
      geom.contentHeight = 1350;
      geom.scrollTop = 950;
      fireScroll(scrollEl);
      geom.scrollTop = 940;
      fireScroll(scrollEl);
      expect(controller.virtualizerHost.onCompensation({ kind: 'remeasure-above', delta: -100, target: 890 }, liveMark).status).toBe('applied');
      expect(geom.scrollTop).toBe(890);
    });

    it('a zero-travel pre-commit duplicate during a stationary selection does not escape outer follow', () => {
      const ro = getRO();
      geom.scrollHeight = 3000;
      geom.contentHeight = 2800;
      ro.fire(contentEl, 2800); // pinned at 2400

      withActiveSelection(scrollEl, () => {
        geom.scrollHeight = 4500;
        geom.contentHeight = 4300;
        controller.applyMeasuredShift(1500);
        expect(geom.scrollTop).toBe(3900);

        // Pre-commit duplicate at old coordinate 2400 must remain authored and never escape.
        geom.scrollTop = 2400;
        fireScroll(scrollEl);
        expect(controller.owner).toBe('following');
      });
    });

    it('markStructuralContentPending is a no-op while escaped and autoScrollInFlight is false while escaped', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);

      // Arming while pinned reports in-flight.
      controller.markStructuralContentPending();
      expect(controller.autoScrollInFlight()).toBe(true);

      // Escaping immediately clears in-flight, and re-marking while escaped stays a no-op.
      fireWheel(scrollEl, -50);
      expect(controller.owner).toBe('reading');
      expect(controller.autoScrollInFlight()).toBe(false);

      controller.markStructuralContentPending();
      expect(controller.autoScrollInFlight()).toBe(false);
    });

    it('short non-scrollable window keeps nested upward wheel continuity without emitting outer reader input', () => {
      const inputs: Array<{ source: string; direction: number }> = [];
      const shortCtrl = createUseStickToBottomController({
        onAttributedReaderInput: (input) => inputs.push(input),
      });
      const shortScrollEl = document.createElement('div');
      const shortContentEl = document.createElement('div');
      shortScrollEl.appendChild(shortContentEl);
      document.body.appendChild(shortScrollEl);
      stubGeometry(shortScrollEl, shortContentEl, {
        scrollHeight: 600,
        clientHeight: 600,
        scrollTop: 0,
        contentHeight: 400,
      });
      shortCtrl.attach(shortScrollEl, shortContentEl);

      try {
        withNestedScroller(shortContentEl, { scrollHeight: 500, clientHeight: 200, scrollTop: 40 }, (nested, state) => {
          // 1. Start wheeling up inside nested box while nested still has room.
          fireWheel(nested, -30);
          expect(inputs).toHaveLength(0);

          // 2. Nested hits 0 mid-gesture: continuity keeps ownership with nested box.
          state.scrollTop = 0;
          mockNow += 20;
          fireWheel(nested, -30);
          expect(inputs).toHaveLength(0);

          // 3. After session expiry (>160ms), a fresh upward wheel on the outer pane emits input without escaping.
          mockNow += 300;
          fireWheel(shortScrollEl, -30);
          expect(inputs).toEqual([{ source: 'wheel', direction: -1 }]);
          expect(shortCtrl.owner).toBe('following');
        });
      } finally {
        shortCtrl.detach();
        shortScrollEl.remove();
      }
    });
  });

  describe('scroll handler', () => {
    it('keeps downward gesture consent through continuous native motion', async () => {
      getRO().fire(contentEl, 800);
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      fireWheel(scrollEl, 300);
      for (const top of [160, 220, 280, 340, 400]) {
        await elapseInput(80);
        geom.scrollTop = top;
        fireScroll(scrollEl);
      }
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('does not extend downward gesture consent through coordinate-shift compensation', async () => {
      // Coordinate-frame shifts (above-viewport remeasures) are authored writes,
      // not reader motion: they must not renew the recent-down-intent window so
      // an unattributed jump to the bottom after the window expires stays escaped.
      const ro = getRO();
      ro.fire(contentEl, 800);
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      fireWheel(scrollEl, 60);
      geom.scrollTop = 160;
      fireScroll(scrollEl);
      for (let i = 0; i < 4; i++) {
        await elapseInput(80);
        geom.scrollHeight += 60;
        geom.contentHeight += 60;
        compensate(controller, {
          kind: 'remeasure-above',
          delta: 60,
          target: geom.scrollTop + 60,
        });
        fireScroll(scrollEl);
      }
      geom.scrollTop = geom.scrollHeight - geom.clientHeight;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('scrolling during a selection escapes', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial setup

      // Simulate a selection inside scrollEl. happy-dom's selection API
      // is limited; we simulate the necessary state by holding the primary
      // button (a pointerdown with the button bit set) and stubbing getSelection.
      document.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, buttons: 1, pointerType: 'mouse' }));
      // Fake a selection range whose commonAncestorContainer === scrollEl.
      const fakeRange = { commonAncestorContainer: scrollEl } as unknown as Range;
      const realGetSelection = window.getSelection;
      vi.spyOn(window, 'getSelection').mockReturnValue({
        rangeCount: 1,
        getRangeAt: () => fakeRange,
      } as unknown as Selection);

      // Move scrollTop and fire scroll.
      geom.scrollTop = 200;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');

      // Cleanup
      vi.spyOn(window, 'getSelection').mockImplementation(realGetSelection);
      document.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, buttons: 0, pointerType: 'mouse' }));
    });

    it('reaching the end on reader input resumes follow', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial, scrollTop=400

      // User wheel-up moves the outer scroller away from bottom.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);

      fireWheel(scrollEl, 50);
      geom.scrollTop = 250;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);

      geom.scrollTop = 399.75; // distance = 0.25
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('resumes at the new bottom after a row grows during the gesture', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      fireWheel(scrollEl, -300);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      geom.scrollHeight += 20;
      geom.contentHeight += 20;
      ro.fire(contentEl, geom.contentHeight);
      fireWheel(scrollEl, 320);
      geom.scrollTop = 420;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');
    });

    it('stays escaped when near the bottom visually but outside the auto-follow epsilon', () => {
      // A scroll-event trajectory that lands close to the bottom but
      // outside AUTO_FOLLOW_BOTTOM_EPSILON_PX (4) must not re-stick.
      // The visual near-bottom band (70px) is wider on purpose, but
      // explicit escape wins over that band. Auto-follow only re-engages
      // once the user has recent down intent and actually REACHED the
      // bottom within browser-rounding tolerance.
      const ro = getRO();
      ro.fire(contentEl, 800);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // distance = 1000 - 395 - 600 = 5. Inside the visual 70px band
      // but outside the 4px auto-follow epsilon.
      geom.scrollTop = 395;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    // Regressions for "scroll up one notch yanks back to bottom while
    // streaming". STICK_TO_BOTTOM_OFFSET_PX (70) is used for button
    // visibility / negative-delta repin; the scroll handler's re-stick
    // path uses an actual-bottom epsilon. With the old code, a small
    // wheel-up on a sticky session would set escape and then the same
    // scroll event would observe distance ≤ 70 and immediately re-stick,
    // undoing the user's gesture. Distance from bottom is 31 and 1 px.
    it.each([
      ['a small wheel-up that lands within the geometric near-bottom band but outside the auto-follow epsilon stays escaped', -30, 369],
      ['wheel-up gesture is NOT undone by its own scroll event landing near bottom', -1, 399],
    ])('%s', async (_name, deltaY, landedTop) => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial, geom.scrollTop=400 (target=400, distance=0)
      // First scroll event consumes the programmatic-write tag.
      fireScroll(scrollEl);
      expect(controller.isSticky).toBe(true);
      expect(controller.owner).toBe('following');

      fireWheel(scrollEl, deltaY);
      geom.scrollTop = landedTop;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('plain untagged upward scroll without input preserves bottom-follow intent', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      fireScroll(scrollEl); // consumes programmatic tag from first-fire pin

      geom.scrollTop = 399;
      fireScroll(scrollEl);
      await elapseInput(GESTURE_SESSION_GAP_MS);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(600);
    });

    it('wheel-backed upward scroll after a sticky content-growth pin compares against the new bottom', () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      fireScroll(scrollEl);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000); // sticky pin from 400 -> 600
      expect(geom.scrollTop).toBe(600);
      fireScroll(scrollEl); // tagged programmatic event, should still refresh baseline via write path

      fireWheel(scrollEl, -1);
      geom.scrollTop = 599;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      expect(geom.scrollTop).toBe(599);
    });

  });

  describe('jumpToBottom', () => {
    it('clears escape and writes scrollTop to target', () => {
      controller.stopFollowing();
      geom.scrollTop = 100;
      expect(controller.owner).toBe('reading');

      controller.jumpToBottom();
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(400);
    });

    it('subsequent contentRO positive deltas sync-pin without rAF gap', async () => {
      // jumpToBottom is the click-to-snap entry; this test pins down the
      // sequel — once jumpToBottom lands at target, subsequent autonomous
      // content growth (streaming, async typesetting) must sync-pin
      // synchronously inside the contentRO callback, with no rAF gap
      // that would let scrollTop fall behind. A regression that
      // re-introduced an autonomous chase loop would let scrollTop trail
      // target by a frame or more between ro.fire and the next
      // nextFrame.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      controller.jumpToBottom();
      expect(geom.scrollTop).toBe(400);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      const ro = getRO();
      ro.fire(contentEl, 800); // initialize previousHeight
      ro.fire(contentEl, 1000); // positive delta — sync pin
      expect(geom.scrollTop).toBe(600);

      // No rAF tick advances scrollTop further — there's no chase loop
      // running in the background that could overshoot the sync pin.
      const after = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(after);
    });
  });

  describe('restore ownership', () => {
    it('suspends follow during growth and lands once at the updated bottom', () => {
      controller.beginRestore();
      expect(controller.owner).toBe('restoring');
      geom.scrollTop = 100;
      geom.scrollHeight = 1100;
      controller.observe('content');
      expect(geom.scrollTop).toBe(100);

      controller.finishRestore('bottom');
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(500);

      geom.scrollTop = 100;
      controller.finishRestore('bottom');
      expect(geom.scrollTop).toBe(100);
    });

    it('can restore a reader across detach and reattach', () => {
      controller.stopFollowing();
      controller.beginRestore();
      controller.detach();
      controller.attach(scrollEl, contentEl);
      expect(controller.owner).toBe('restoring');
      geom.scrollTop = 100;
      controller.finishRestore('bottom');
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(400);
    });

    it('completes an empty restore without moving the viewport', () => {
      controller.beginRestore();
      geom.scrollTop = 180;
      controller.finishRestore('empty');
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(180);
    });

    it('cancels a restore without placing the viewport', () => {
      controller.beginRestore();
      geom.scrollTop = 100;
      controller.cancelRestore();
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(100);

      controller.finishRestore('bottom');
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(100);
    });

    it('an explicit jump supersedes a pending restore', () => {
      controller.beginRestore();
      controller.jumpToBottom();
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(400);

      controller.stopFollowing();
      geom.scrollTop = 100;
      controller.finishRestore('bottom');
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(100);
    });

    it.each([
      ['wheel up', () => fireWheel(scrollEl, -50)],
      ['PageUp', () => fireKey(scrollEl, 'PageUp')],
      ['touch drag', () => {
        fireTouchStart(scrollEl, 100);
        fireTouchMove(scrollEl, 200);
      }],
    ] as const)('%s keeps the reader in place when a pending restore finishes', (_, move) => {
      controller.beginRestore();
      move();
      geom.scrollTop = 350;
      fireScroll(scrollEl);

      controller.finishRestore('bottom');
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(350);
    });
  });

  describe('followReplacement', () => {
    it('follows replacement content without writing scrollTop', () => {
      // Caller (MessageTimeline bottom-restore) has just landed the user
      // at the geometric bottom via listRef.scrollToIndex(last, 'end').
      // followReplacement must flip the intent flag WITHOUT also issuing a
      // redundant scrollTop write that would fight the virtualizer's measurement
      // loop still in progress.
      controller.stopFollowing();
      geom.scrollTop = 250;
      controller.followReplacement();
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
      expect(geom.scrollTop).toBe(250); // unchanged
    });

    it('subsequent positive-delta RO fire sync-pins to the new target (streaming follow resumes)', async () => {
      // Re-entry into an active streaming thread: scrollToIndex landed
      // us at the current bottom, followReplacement flipped intent, then a
      // streaming chunk arrives. The contentRO positive-delta path must
      // sync-pin to the new target so the user follows the live tail
      // without any visible scroll motion.
      controller.stopFollowing();
      geom.scrollTop = 400;
      controller.followReplacement();
      const ro = getRO();
      ro.fire(contentEl, 800); // initialize previousHeight
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000); // positive delta — sync pin
      expect(geom.scrollTop).toBe(600); // single-write convergence
      const after = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(after);
    });

    it('first contentRO fire BEFORE followReplacement does not advance scrollTop while escaped', () => {
      // Bottom-restore sequence: $effect.pre sets escape=true, the engine
      // mounts, contentRO observes initial height. The first fire's
      // first-fire branch must NOT snap to target (escape gate). Only
      // then does restoreToBottom call scrollToIndex(last,'end') and
      // followReplacement. If the first-fire branch leaked through escape,
      // it would snap to a stale target before the engine's measurement
      // loop ran — exactly the bug the new path avoids.
      controller.stopFollowing();
      geom.scrollTop = 250;
      const ro = getRO();
      ro.fire(contentEl, 800);
      expect(geom.scrollTop).toBe(250); // first-fire snap suppressed by escape
      controller.followReplacement();
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(250); // followReplacement doesn't write either
    });
  });

  describe('preserveScrollAnchor', () => {
    it('releases the layout pause and propagates a rejected disclosure', async () => {
      const anchor = document.createElement('button');
      contentEl.appendChild(anchor);
      const action = controller.preserveScrollAnchor(anchor, () => Promise.reject());
      await expect(action).rejects.toBeUndefined();
      expect(controller.isSticky).toBe(true);
    });

    it('keeps sticky users pinned to bottom across explicit row growth', async () => {
      const anchor = document.createElement('button');
      contentEl.appendChild(anchor);
      let anchorTop = 200;
      vi.spyOn(anchor, 'getBoundingClientRect').mockImplementation(() => ({
        top: anchorTop,
        bottom: anchorTop + 20,
        left: 0,
        right: 100,
        width: 100,
        height: 20,
        x: 0,
        y: anchorTop,
        toJSON: () => ({}),
      } as DOMRect));

      const ro = getRO();
      await controller.preserveScrollAnchor(anchor, () => {
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        anchorTop = 260;
        ro.fire(contentEl, 1000);
      });

      expect(geom.scrollTop).toBe(600);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it.each([0, 40])('preserves native travel through a disclosure with %ipx already compensated', async (shifted) => {
      const anchor = contentEl.appendChild(document.createElement('button'));
      let rowTop = 600;
      vi.spyOn(anchor, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, rowTop - geom.scrollTop, 80, 24));
      controller.readAt(400);
      await controller.preserveScrollAnchor(anchor, () => {
        // Reader moves before the scroll event. The layout can also
        // compensate part of the growth during the same flush.
        geom.scrollTop -= 80;
        geom.scrollHeight += 60;
        rowTop += 60;
        if (shifted) controller.applyMeasuredShift(shifted);
      });
      expect(geom.scrollTop).toBe(380);
      expect(anchor.getBoundingClientRect().top).toBe(280);
    });

    it('keeps the anchor at the same viewport position for escaped users', async () => {
      const anchor = document.createElement('button');
      contentEl.appendChild(anchor);
      let anchorTop = 200;
      vi.spyOn(anchor, 'getBoundingClientRect').mockImplementation(() => ({
        top: anchorTop,
        bottom: anchorTop + 20,
        left: 0,
        right: 100,
        width: 100,
        height: 20,
        x: 0,
        y: anchorTop,
        toJSON: () => ({}),
      } as DOMRect));

      controller.stopFollowing();
      const ro = getRO();
      await controller.preserveScrollAnchor(anchor, () => {
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        anchorTop = 260;
        ro.fire(contentEl, 1000);
      });

      expect(geom.scrollTop).toBe(460);
      expect(controller.owner).toBe('reading');
    });

    it('releases the scroll pause after the immediate disclosure flush, before slow content work settles', async () => {
      const anchor = document.createElement('button');
      contentEl.appendChild(anchor);
      let anchorTop = 200;
      vi.spyOn(anchor, 'getBoundingClientRect').mockImplementation(() => ({
        top: anchorTop,
        bottom: anchorTop + 20,
        left: 0,
        right: 100,
        width: 100,
        height: 20,
        x: 0,
        y: anchorTop,
        toJSON: () => ({}),
      } as DOMRect));
      let resolveContentWork: (() => void) | undefined;

      const ro = getRO();
      const preserve = controller.preserveScrollAnchor(anchor, () => {
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        anchorTop = 260;
        ro.fire(contentEl, 1000);
        return new Promise<void>((resolve) => {
          resolveContentWork = resolve;
        });
      });
      await Promise.resolve();
      await Promise.resolve();

      expect(geom.scrollTop).toBe(600);
      expect(controller.isSticky).toBe(true);

      resolveContentWork?.();
      await preserve;
    });

    it('yields to an active spring chase instead of teleporting it when a disclosure toggles mid-glide', async () => {
      const anchor = document.createElement('button');
      contentEl.appendChild(anchor);
      const ro = getRO();
      ro.fire(contentEl, 800);
      controller.skipWarmup();

      // Start a spring chase toward target=800.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      expect(controller.autoScrollInFlight()).toBe(true);
      const midGlide = geom.scrollTop;
      expect(midGlide).toBeLessThan(800);

      // Disclosure toggles before a virtualizer's RO updates scrollHeight:
      // must NOT cancel and teleport the active chase to the old bottom.
      await controller.preserveScrollAnchor(anchor, () => {});
      expect(geom.scrollTop).toBe(midGlide);
      expect(controller.autoScrollInFlight()).toBe(true);
    });
  });

  describe('pauseAutoScroll', () => {
    it('depth-counted; idempotent dispose', async () => {
      const r1 = controller.pauseAutoScroll();
      const r2 = controller.pauseAutoScroll();
      // Even sticky+grew, no scroll happens during lease.
      const ro = getRO();
      ro.fire(contentEl, 800); // initial
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000); // would sync-pin; lease blocks
      const before = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(before);

      r1();
      r1(); // idempotent
      // Still leased by r2.
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(before);

      r2();
      // Now released — re-pinned synchronously.
      expect(geom.scrollTop).toBe(600);
    });

    it('release leaves the reader in place', () => {
      controller.stopFollowing();
      geom.scrollTop = 100;
      const release = controller.pauseAutoScroll();
      release();
      expect(geom.scrollTop).toBe(100); // unchanged
    });
  });

  describe("observe('content') (composer-height path)", () => {
    it('writes scrollTop=target when sticky', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial

      // Composer grew → scrollHeight grew but contentEl.scrollHeight
      // didn't, so the content RO won't fire. Caller must invoke
      // observe('content') explicitly.
      geom.scrollHeight = 1100;
      controller.observe('content');
      expect(geom.scrollTop).toBe(500);
      const revision = controller.readerInputRevision;
      fireScroll(scrollEl);
      expect(controller.readerInputRevision).toBe(revision);
    });

    it('no-op when escaped', () => {
      controller.stopFollowing();
      geom.scrollTop = 100;
      geom.scrollHeight = 1100;
      controller.observe('content');
      expect(geom.scrollTop).toBe(100);
    });

    it('no-op when leased', () => {
      const release = controller.pauseAutoScroll();
      geom.scrollHeight = 1100;
      const before = geom.scrollTop;
      controller.observe('content');
      expect(geom.scrollTop).toBe(before);
      release();
    });
  });

  describe('lifecycle', () => {
    it('re-attach is a no-op with same elements', () => {
      const beforeCount = MockResizeObserver.instances.length;
      controller.attach(scrollEl, contentEl);
      expect(MockResizeObserver.instances.length).toBe(beforeCount);
    });

    it('detach disconnects resize and input listeners', () => {
      const observer = getRO();
      expect(observer.observed).toContain(contentEl);
      controller.detach();
      expect(observer.observed).toEqual([]);
      // Listeners removed: a wheel event must not flip escape.
      fireWheel(scrollEl, -50);
      expect(controller.owner).toBe('following');
    });

    it('clears only its own debug stick-state hook on detach', () => {
      setUiRenderTraceEnabled(true);
      try {
        controller.detach();
        controller.attach(scrollEl, contentEl);
        expect(window.__stickState).toBeTypeOf('function');

        controller.detach();
        expect(window.__stickState).toBeUndefined();

        controller.attach(scrollEl, contentEl);
        const replacementHook = () => ({ owner: 'newer-controller' });
        window.__stickState = replacementHook;

        controller.detach();
        expect(window.__stickState).toBe(replacementHook);
      } finally {
        delete window.__stickState;
      }
    });

    it('attach with new elements detaches old listeners', () => {
      const newScrollEl = document.createElement('div');
      const newContentEl = document.createElement('div');
      newScrollEl.appendChild(newContentEl);
      document.body.appendChild(newScrollEl);
      const newGeom = { scrollHeight: 500, clientHeight: 400, scrollTop: 99, contentHeight: 400 };
      stubGeometry(newScrollEl, newContentEl, newGeom);

      controller.attach(newScrollEl, newContentEl);
      // Wheel on OLD scrollEl should be ignored now.
      fireWheel(scrollEl, -50);
      expect(controller.owner).toBe('following');
      // Input on the replacement must work immediately.
      fireWheel(newScrollEl, -50);
      expect(controller.owner).toBe('reading');

      newScrollEl.remove();
    });
  });

  describe('immediate escape and return to follow', () => {
    it.each([false, true])('requires downward input to resume on the same landing (wheel=%s)', (wheel) => {
      controller.stopFollowing();
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      if (wheel) fireWheel(scrollEl, 300);
      geom.scrollTop = 400;
      fireScroll(scrollEl);
      expect(controller.owner).toBe(wheel ? 'following' : 'reading');
    });

    it.each([[4, 'following'], [5, 'reading']] as const)('a large wheel landing %i px short stays %s', (gap, owner) => {
      getRO().fire(contentEl, 800);
      fireWheel(scrollEl, -300);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      fireWheel(scrollEl, 300 - gap);
      geom.scrollTop = 400 - gap;
      fireScroll(scrollEl);
      expect(controller.owner).toBe(owner);
    });

    // A jump to the end lands at the bottom the input aimed at, and rows
    // mounting there can measure taller first: the scroll event then
    // reports the jump short of a bottom that moved. Reaching the aimed-at
    // end re-sticks and follows to the moved bottom.
    async function escapeTo(top: number): Promise<void> {
      getRO().fire(contentEl, 800);
      fireWheel(scrollEl, -50);
      geom.scrollTop = top;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
    }
    function growTail(): void {
      // The bottom target moves from 400 to 977.
      geom.scrollHeight = 1577;
      geom.contentHeight = 1377;
      getRO().fire(contentEl, 1377);
    }

    it('a wheel to the end re-sticks and follows when the bottom grew before its scroll event', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 100_000);
      growTail();
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
      expect(geom.scrollTop).toBe(977);
    });

    it('an End key scroll re-sticks and follows when the bottom grew while it animated', async () => {
      await escapeTo(0);
      fireKey(scrollEl, 'End');
      geom.scrollTop = 150;
      fireScroll(scrollEl);
      growTail();
      geom.scrollTop = 300;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
      // The animation keeps the target it started with.
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(977);
    });

    it('a down scroll short of the end its input aimed at stays escaped', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 290);
      growTail();
      geom.scrollTop = 390;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(390);
    });

    it('each down input aims at the bottom as it stands then, not where an earlier one aimed', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 100);
      growTail();
      // The reader is still scrolling: this input aims at the moved
      // bottom (977), so a step that stops on the earlier end (400) is
      // not arrival.
      fireWheel(scrollEl, 300);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(400);
    });

    it('a step that passes the aimed-at end after the bottom moved is not arrival', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 400);
      growTail();
      // The browser computed the step after the bottom moved, so it was
      // not clamped to the end the input aimed at.
      geom.scrollTop = 500;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(500);
    });

    it('content inserted above that shifts the reader onto the aimed-at end is not arrival', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 100);
      // 300px of rows land above the reader; the browser's scroll anchoring
      // moves scrollTop with them, exactly onto the end the wheel aimed at.
      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      getRO().fire(contentEl, 1100);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(400);
    });

    it('content inserted above that shifts the reader past the aimed-at end is not arrival', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 100);
      geom.scrollTop = 200;
      fireScroll(scrollEl);
      geom.scrollHeight = 1622;
      geom.contentHeight = 1422;
      getRO().fire(contentEl, 1422);
      geom.scrollTop = 822;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(822);
    });

    it('reaching an earlier aimed-at end after the down input was spent stays escaped', async () => {
      await escapeTo(100);
      // One notch, spent by its own scroll short of the end it aimed at.
      fireWheel(scrollEl, 100);
      geom.scrollTop = 200;
      fireScroll(scrollEl);
      await elapseInput(300);
      growTail();
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(400);
    });

    it('a wheel to the end whose scroll lands on the aimed-at end after the window re-sticks and follows', async () => {
      await escapeTo(100);
      fireWheel(scrollEl, 100_000);
      await elapseInput(300);
      growTail();
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      for (let i = 0; i < 120 && geom.scrollTop < 977; i += 1) await nextFrame();
      expect(geom.scrollTop).toBe(977);
    });

    it('pointer-tap on the scrollbar escapes immediately and does not safety-net repin', async () => {
      stubScrollbarGutter(scrollEl);

      const ro = getRO();
      ro.fire(contentEl, 800);

      scrollEl.dispatchEvent(
        new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, clientY: 300 }),
      );

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(400);

      let writesAfterPin = 0;
      Object.defineProperty(scrollEl, 'scrollTop', {
        configurable: true,
        get: () => geom.scrollTop,
        set: (v: number) => {
          writesAfterPin++;
          geom.scrollTop = Math.max(0, Math.min(v, geom.scrollHeight - geom.clientHeight));
        },
      });

      await elapseInput(180);

      expect(writesAfterPin).toBe(0);
      expect(geom.scrollTop).toBe(400);
    });

    it("observe('content') does not pin after scrollbar pointer escape", () => {
      stubScrollbarGutter(scrollEl);

      const ro = getRO();
      ro.fire(contentEl, 800);

      scrollEl.dispatchEvent(
        new PointerEvent('pointerdown', { bubbles: true, isPrimary: true, clientX: 195, clientY: 300 }),
      );

      geom.scrollHeight = 1100;
      controller.observe('content');
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(400);
    });

    it('sub-pixel upward input escapes before browser scroll movement confirms it', () => {
      // The controller treats the upward wheel itself as intent, so
      // small trackpad deltas do not need to cross a pixel boundary
      // before auto-follow breaks.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 399.5; // sub-pixel trackpad nudge
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
    });

    it('zero-movement wheel-up escapes immediately', () => {
      fireWheel(scrollEl, -50);
      fireScroll(scrollEl); // no scrollTop change
      expect(controller.owner).toBe('reading');
    });

    it('wheel-only escape blocks content growth without a fallback repin', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);

      fireWheel(scrollEl, -50);

      // Escape is synchronous, so the streaming/contentRO growth that
      // lands in the same frame must not pin, even though the chat
      // scroller never moves.
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      expect(geom.scrollTop).toBe(400);
      expect(controller.owner).toBe('reading');

      await elapseInput(180);
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
      expect(geom.scrollTop).toBe(400);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(400);
    });

    it('pinch-zoom (wheel + ctrlKey) does not arm intent', () => {
      // Mac trackpad pinch-zoom arrives as `wheel + ctrlKey=true`.
      // handleWheel early-returns on ctrlKey so pinch never escapes.
      //
      // happy-dom 20.9 doesn't honor ctrlKey from WheelEventInit (spike-
      // verified: new WheelEvent('wheel',{ctrlKey:true}).ctrlKey ===
      // undefined), so defineProperty it explicitly.
      const event = new WheelEvent('wheel', { deltaY: -50, bubbles: true });
      Object.defineProperty(event, 'ctrlKey', { value: true });
      scrollEl.dispatchEvent(event);

      // No escape intent recorded: a follow-up scroll event with
      // movement does not escape.
      geom.scrollTop = 350;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });
  });
});

// Spring chase + warm-up gate. These tests construct their own controller
// reporting live content so they can exercise the post-arrival sentinel
// that the default (no options) controller ends immediately.
describe('createUseStickToBottomController — spring chase', () => {
  let scrollEl: HTMLDivElement;
  let contentEl: HTMLDivElement;
  let geom: Geometry;
  let controller: UseStickToBottomController;
  let liveContent = true;

  async function advanceUntil(predicate: () => boolean, maxFrames = 200): Promise<void> {
    for (let i = 0; i < maxFrames; i++) {
      if (predicate()) return;
      await nextFrame();
    }
    throw new Error(`advanceUntil: predicate not satisfied within ${maxFrames} frames`);
  }

  beforeEach(() => {
    ({ scrollEl, contentEl, geom } = mountScroller());

    liveContent = true;
    controller = createUseStickToBottomController({
      liveContentActive: () => liveContent,
    });
    controller.attach(scrollEl, contentEl);
  });

  afterEach(() => {
    controller.detach();
    scrollEl.remove();
  });

  // The cold-thread-switch flicker: after the controller has pinned the DOM
  // to true bottom, the engine reports an anchor-preserving compensation
  // BELOW bottom (its delta only compensates above-viewport remeasure,
  // not at/below-fold growth). The routed compensation must be redirected to
  // true bottom instead of painting one frame short. These lock the resolver
  // DECISION as exercised through the controller's applier entry point; the
  // actual no-flicker is only observable in the real app (happy-dom has no
  // layout), so the assertions are on where the redirected write lands.
  describe('engine compensation anchor redirect (routed)', () => {
    it('redirects a stale below-bottom compensation to true bottom (instant mode, dormant)', async () => {
      // Idle cold-switch thread reports no live content, so no spring
      // in flight; without the redirect the compensation resolves through
      // the dormant pass tier and the short frame lands.
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800); // initial; warm still false
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      // Content grows; the controller sync-pins the DOM to the new bottom.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      // Growth glides now (warm + at bottom), so let it land: the tier
      // under test needs the DOM pinned at true bottom, however it got there.
      await advanceUntil(() => geom.scrollTop === 600);
      expect(geom.scrollTop).toBe(600); // DOM at true bottom → domAlreadyPinned
      // The engine now reports a stale anchor 390px short.
      expect(compensate(controller, { kind: 'remeasure-above', delta: -390, target: 210 }).status).toBe('applied');
      // Redirected to true bottom, not left at the stale 210.
      expect(geom.scrollTop).toBe(600);
    });

    it('redirects a stale below-bottom compensation to true bottom (spring mode, no chase)', async () => {
      // mode='spring' with no chase in flight (springToken===0) would exit
      // through the resolver's final pass tier — the second exit the
      // redirect must also cover.
      liveContent = true;
      const ro = getRO();
      ro.fire(contentEl, 800); // initial; DOM already at bottom (400)
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(geom.scrollTop).toBe(400); // at bottom, no spring engaged
      // Engine stale anchor, 350px short.
      expect(compensate(controller, { kind: 'remeasure-above', delta: -350, target: 50 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(400); // redirected to bottom
    });

    it('redirects an idle displaced compensation to the bottom (bug-report-20260822T020840Z)', async () => {
      // Warm, intent pinned, no chase in flight, but the DOM sits well
      // below the bottom (a remeasure burst displaced it). Pre-W1 this
      // tier passed the compensation verbatim, preserving the
      // displacement for the next growth's spring to pay off visibly
      // (the reopen "viewport high, then glide" bug). Now the idle
      // displaced case redirects to the bottom; only an in-flight chase
      // keeps verbatim relocation.
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      compensate(controller, { kind: 'head-splice', delta: -100, target: 300 });
      fireScroll(scrollEl);
      expect(compensate(controller, { kind: 'remeasure-above', delta: 50, target: 350 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(600); // redirected to the bottom, no spring owed
    });

    it('a displaced redirect opens the settle window: trailing growth sync-pins instead of gliding', async () => {
      // W2 companion to the displaced redirect: the same remeasure wave
      // that displaced the anchor keeps landing after the redirect, as
      // contentRO growth. Inside the 250ms settle window that growth is
      // layout correction, not the bottom advancing — it pins
      // synchronously. liveContent keeps animation in spring mode so a
      // glide would be observable if the window failed to suppress it.
      liveContent = true;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      compensate(controller, { kind: 'head-splice', delta: -100, target: 300 });
      fireScroll(scrollEl);
      compensate(controller, { kind: 'remeasure-above', delta: 50, target: 350 });
      expect(geom.scrollTop).toBe(600);

      // Trailing correction growth, same frame family (well inside 250ms).
      geom.scrollHeight = 1250;
      geom.contentHeight = 1050;
      ro.fire(contentEl, 1050);
      expect(geom.scrollTop).toBe(650); // sync-pinned, no glide owed
      await nextFrame();
      expect(geom.scrollTop).toBe(650);
    });

    it('growth after the settle window lapses glides as usual', async () => {
      liveContent = true;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      compensate(controller, { kind: 'head-splice', delta: -100, target: 300 });
      fireScroll(scrollEl);
      compensate(controller, { kind: 'remeasure-above', delta: 50, target: 350 });
      expect(geom.scrollTop).toBe(600);

      // Advance the MOCKED clock (waitMs runs real timers only) past
      // PINNED_REMEASURE_SETTLE_WINDOW_MS.
      await nextFrameAfter(300);

      geom.scrollHeight = 1250;
      geom.contentHeight = 1050;
      ro.fire(contentEl, 1050);
      expect(geom.scrollTop).toBe(600); // spring armed, not teleported
      await advanceUntil(() => Math.abs(geom.scrollTop - 650) <= 1);
    });

    it('does NOT redirect a compensation that stops just short of the epsilon band', async () => {
      // Boundary: a target exactly AUTO_FOLLOW_BOTTOM_EPSILON_PX (4px) short
      // of bottom is NOT "moving away" (movesAwayFromBottom is strict
      // `> epsilon`), so it must pass through, not snap to bottom. Pins that
      // threshold — without it a predicate mutation to always-true survives.
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      await advanceUntil(() => geom.scrollTop === 600);
      expect(geom.scrollTop).toBe(600); // pinned at true bottom
      // 4px short — exactly the epsilon boundary.
      expect(compensate(controller, { kind: 'remeasure-above', delta: -4, target: 596 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(596); // passes through, not redirected to 600
    });
  });

  // Regression bug-report-20260731T141600Z: the activity-run auto-collapse
  // gate released an off-screen run in the same frame a tool-call append
  // landed. The collapse (-67) outweighed the appended row (+27), the
  // browser clamp put the pinned reader onto the new row, and every
  // bottom-seeking write (anchor redirect, pause-release re-pin) confirmed
  // that position — so the append's armed spring found zero distance and
  // the row teleported in. With the structural-append window open, those
  // writes yield: preserve the pre-append view, let the spring glide.
  describe('structural-append yield on bottom-seeking writes', () => {
    it('engine compensation preserves position over the redirect while an append is armed, then the nudge glides in', async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(geom.scrollTop).toBe(400); // pinned at bottom

      // The append arms; merged with the off-screen collapse (-66px above + 26px
      // append = -40px net), the browser clamps the pinned DOM from 400 to 360
      // before the engine's delivery arrives. Subtracting the -40px already
      // absorbed by the browser clamp leaves -26px, placing the viewport at the
      // exact pre-append position (334 = 400 - 66) instead of double-subtracting
      // to 294.
      controller.markStructuralContentPending();
      geom.scrollHeight = 960;
      geom.contentHeight = 760;
      geom.scrollTop = 360; // native clamp onto the new (append-containing) bottom
      expect(compensate(controller, { kind: 'remeasure-above', delta: -66, target: 334 }).status).toBe('applied');
      // Position-preserving compensation (the pre-append view), not a
      // redirect back to 360 and not a double-subtracted jump to 294.
      expect(geom.scrollTop).toBe(334);

      // The arm's follow-up nudge hands the remaining 26px to the spring:
      // the appended row glides into view.
      controller.observe('live-content');
      expect(geom.scrollTop).toBe(334); // no instant write
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(334);
      expect(geom.scrollTop).toBeLessThan(360);
      await advanceUntil(() => Math.abs(geom.scrollTop - 360) <= 1);
    });

    it('pause release with a pending structural append glides to the bottom instead of the instant re-pin', async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400);

      const release = controller.pauseAutoScroll();
      // An append lands during the lease (the auto-collapse transaction's
      // window): arms the one-shot and grows the content.
      controller.markStructuralContentPending();
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000); // lease defers any write
      expect(geom.scrollTop).toBe(400);

      release();
      // Not the legacy instant write to 600 — the re-pin routes through
      // the live-content path and springs the distance.
      expect(geom.scrollTop).toBe(400);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(600);
      await advanceUntil(() => Math.abs(geom.scrollTop - 600) <= 1);
    });

    it('pause release without a pending append keeps the instant re-pin', async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      const release = controller.pauseAutoScroll();
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(400);

      release();
      // Layout-lease semantics unchanged: sticky users re-pin instantly.
      expect(geom.scrollTop).toBe(600);
    });
  });

  describe('explicit jumps and layout repins', () => {
    // Warm the controller and start a real chase toward 600 (content
    // grows 800 → 1000 while pinned at the bottom of a 600px viewport).
    async function warmThenStartChase(): Promise<void> {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      // Glide, not instant: the chase owns the trip to 600.
      expect(geom.scrollTop).toBe(400);
    }

    it("'claim' mid-chase cancels the glide, places instantly, and leaves the spring re-engageable", async () => {
      await warmThenStartChase();
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(600);

      controller.jumpToBottom();
      expect(geom.scrollTop).toBe(600);
      // The program is dead — no lingering tick moves the viewport.
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(600);

      // clearStopRequest ordering (same as jumpToBottom): the next chunk
      // re-engages the spring rather than finding a stale stop flag.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      getRO().fire(contentEl, 1200);
      expect(geom.scrollTop).toBe(600);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(600);
      await advanceUntil(() => Math.abs(geom.scrollTop - 800) <= 1);
    });

    it("'yield' mid-chase writes nothing — the chase keeps the trip and arrives on its own", async () => {
      await warmThenStartChase();
      await nextFrame();
      const midGlide = geom.scrollTop;
      expect(midGlide).toBeGreaterThan(400);
      expect(midGlide).toBeLessThan(600);

      controller.repinBottom();
      // No one-shot absolute write landed over the running program.
      expect(geom.scrollTop).toBe(midGlide);
      await advanceUntil(() => Math.abs(geom.scrollTop - 600) <= 1);
    });

    it("'yield' with a structural append armed (chase not yet started) hands the trip to the armed spring", async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400);

      // The armed gap before the spring's first frame: the arm exists,
      // no tick has run — still the reader's animation.
      controller.markStructuralContentPending();
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      controller.repinBottom();
      expect(geom.scrollTop).toBe(400);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      await advanceUntil(() => Math.abs(geom.scrollTop - 600) <= 1);
    });

    it("'yield' with no program engaged places the bottom instantly", async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400);

      // The bottom moved without any delivery arming a program (a
      // layout change during a lease, reported after release).
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      controller.repinBottom();
      expect(geom.scrollTop).toBe(600);
    });

    it("'yield' while escaped writes nothing, program or not — the gate is the API's, not the caller's", async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // The reader wheels up and away; no program is running, so a
      // earlier yield would have placed the bottom over them.
      fireWheel(scrollEl, -100);
      geom.scrollTop = 200;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      const write = vi.fn();
      controller.repinBottom();
      controller.repinBottom({ source: 'automatic', list: { scrollToIndex: write }, lastIndex: 8 });
      expect(geom.scrollTop).toBe(200);
      expect(write).not.toHaveBeenCalled();
      expect(controller.owner).toBe('reading');
    });

    it("a jump resumes follow at the bottom", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -100);
      geom.scrollTop = 200;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      controller.jumpToBottom();
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(400);
      expect(controller.isSticky).toBe(true);

      // Transition, not just state: follow actually works again — the
      // next growth glides to the new bottom instead of being ignored.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      await advanceUntil(() => Math.abs(geom.scrollTop - 600) <= 1);
    });

    it("a re-pin respects an escape after a jump", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      fireWheel(scrollEl, -100);
      geom.scrollTop = 200;
      fireScroll(scrollEl);

      controller.jumpToBottom();
      expect(controller.owner).toBe('following');
      expect(geom.scrollTop).toBe(400);

      fireWheel(scrollEl, -100);
      geom.scrollTop = 150;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      controller.repinBottom();
      expect(geom.scrollTop).toBe(150);
      expect(controller.owner).toBe('reading');
    });

    it('a layout repin yields to the glide and a jump places the last virtual row', async () => {
      await warmThenStartChase();
      await nextFrame();
      const midGlide = geom.scrollTop;

      const write = vi.fn();
      controller.repinBottom({ source: 'automatic', list: { scrollToIndex: write }, lastIndex: 8 });
      // A pending glide owns the end.
      expect(write).not.toHaveBeenCalled();
      expect(geom.scrollTop).toBe(midGlide);

      controller.jumpToBottom({ list: { scrollToIndex: write }, lastIndex: 8 });
      // Claim resolves to "place now": the spring is cancelled and the
      // callback owns the placement — the controller writes nothing.
      expect(write).toHaveBeenCalledExactlyOnceWith(8, { align: 'end' });
      expect(geom.scrollTop).toBe(midGlide);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(midGlide);
    });

    it("a virtual re-pin yields to upward travel before the scroll event", async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      // Native upward scroll moves DOM before the scroll/wheel event arrives.
      geom.scrollTop = 260;

      const write = vi.fn();
      controller.repinBottom({ source: 'automatic', list: { scrollToIndex: write }, lastIndex: 8 });
      expect(write).not.toHaveBeenCalled();
      expect(geom.scrollTop).toBe(260);
    });
  });

  describe('unobserved upward travel guard across spring, sentinel, and reduced motion', () => {
    it('keeps the first upward frame through layout, compensation and a late wheel', async () => {
      getRO().fire(contentEl, 800);
      await waitMs(150);
      geom.scrollTop = 300;
      fireScroll(scrollEl);
      expect(controller.virtualizerHost.knownScrollTop()).toBe(300);
      expect(controller.owner).toBe('following');

      controller.observe('content');
      expect(geom.scrollTop).toBe(300);
      const write = vi.fn();
      controller.repinBottom({ source: 'automatic', list: { scrollToIndex: write }, lastIndex: 8 });
      expect(write).not.toHaveBeenCalled();

      geom.scrollHeight += 40;
      compensate(controller, { kind: 'remeasure-above', delta: 40, target: 340 }, 300);
      expect(geom.scrollTop).toBe(340);
      controller.observe('content');
      expect(geom.scrollTop).toBe(340);

      // A timer turn is not a gesture boundary.
      await nextFrameAfter(32);
      await waitMs(32);
      expect(geom.scrollTop).toBe(340);
      fireWheel(scrollEl, -100);
      await waitMs(250);
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(340);
    });

    it('resumes a contested idle pin at the current bottom if no input arrives', async () => {
      liveContent = false;
      getRO().fire(contentEl, 800);
      geom.scrollTop = 300;
      fireScroll(scrollEl);
      controller.observe('content');
      expect(geom.scrollTop).toBe(300);
      geom.scrollHeight += 50;
      await elapseInput(GESTURE_SESSION_GAP_MS);
      expect(geom.scrollTop).toBe(450);
      expect(controller.isSticky).toBe(true);
    });

    it('publishes an upward gesture only after follow has relinquished the viewport', () => {
      controller.detach();
      controller = createUseStickToBottomController({
        onAttributedReaderInput: () => controller.observe('content'),
      });
      controller.attach(scrollEl, contentEl);
      getRO().fire(contentEl, 800);
      geom.scrollHeight += 120;
      fireWheel(scrollEl, -100);
      expect(geom.scrollTop).toBe(400);
    });

    it('yields mid-chase without overwriting or latching write refusal, escapes on scroll+wheel, and resumes on unattributed scroll alone', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400);

      // Start a spring chase toward 700.
      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      ro.fire(contentEl, 1100);
      await nextFrame();
      const midChase = geom.scrollTop;
      expect(midChase).toBeGreaterThan(400);
      expect(midChase).toBeLessThan(700);

      // Unobserved upward scroll moves DOM before the scroll/wheel events arrive.
      const scrolledUp = midChase - 120;
      geom.scrollTop = scrolledUp;

      // Across more than SPRING_WRITE_REFUSAL_LATCH_TICKS ticks, no follow write
      // overwrites the upward position and no write-refusal latch triggers.
      setUiRenderTraceEnabled(true);
      clearUiRenderTrace();
      for (let i = 0; i < 8; i++) await nextFrame();
      expect(geom.scrollTop).toBe(scrolledUp);
      const refusalTraces = getUiRenderTraceRecords().filter((r) => r.label === 'scroll.writeRefusal');
      expect(refusalTraces).toEqual([]);
      setUiRenderTraceEnabled(false);

      // Unattributed scroll event alone (e.g. find-in-page / focus scroll):
      // knownTop catches up to scrolledUp and follow resumes cleanly from there.
      fireScroll(scrollEl);
      await advanceUntil(() => Math.abs(geom.scrollTop - 700) <= 1);
      expect(controller.owner).toBe('following');

      // Now repeat mid-chase followed by scroll + wheel: escapes cleanly at upward top.
      geom.scrollHeight = 1600;
      geom.contentHeight = 1400;
      ro.fire(contentEl, 1400);
      await nextFrame();
      const secondMid = geom.scrollTop;
      const escapedTop = secondMid - 140;
      geom.scrollTop = escapedTop;
      await nextFrame();
      await nextFrame();
      expect(geom.scrollTop).toBe(escapedTop);

      fireScroll(scrollEl);
      await nextFrame();
      expect(geom.scrollTop).toBe(escapedTop);
      fireWheel(scrollEl, -120);
      expect(controller.owner).toBe('reading');
      for (let i = 0; i < 6; i++) await nextFrame();
      expect(geom.scrollTop).toBe(escapedTop);
    });

    it('yields at sentinel settle when unobserved upward travel lands right as the chase arrives', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Chase to 600 and settle into the live sentinel.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      await advanceUntil(() => Math.abs(geom.scrollTop - 600) <= 1);
      for (let i = 0; i < 25; i++) await nextFrame();

      // Unobserved upward scroll right at sentinel settle + concurrent tail growth.
      geom.scrollTop = 440;
      geom.scrollHeight = 1280;
      geom.contentHeight = 1080;
      ro.fire(contentEl, 1080);
      for (let i = 0; i < 8; i++) await nextFrame();
      expect(geom.scrollTop).toBe(440);

      fireWheel(scrollEl, -80);
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');
      for (let i = 0; i < 6; i++) await nextFrame();
      expect(geom.scrollTop).toBe(440);
    });

    it('yields on reduced-motion contentRO.positiveDelta when DOM moved upward before the scroll event', async () => {
      const settings = getSettings();
      const prevLowPower = settings.lowPowerMode;
      settings.lowPowerMode = true;
      try {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);
        expect(geom.scrollTop).toBe(400);

        // Unobserved upward scroll + immediate content growth under reduced motion.
        geom.scrollTop = 260;
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        ro.fire(contentEl, 1000);

        expect(geom.scrollTop).toBe(260);
        // Find or focus can produce the same order without a wheel.
        fireScroll(scrollEl);
        expect(geom.scrollTop).toBe(260);
        await elapseInput(GESTURE_SESSION_GAP_MS);
        expect(geom.scrollTop).toBe(600);
      } finally {
        settings.lowPowerMode = prevLowPower;
      }
    });

    it('falls back to relative engine compensation when anchorRedirect yields on unobserved upward travel', async () => {
      liveContent = false;
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(geom.scrollTop).toBe(400);

      // Native upward scroll moves DOM 400 -> 200 before scroll/wheel arrive,
      // then a row above the viewport grows +150px (bottomTarget becomes 550).
      geom.scrollTop = 200;
      geom.scrollHeight = 1150;
      geom.contentHeight = 950;
      const applied = compensate(controller,
        { kind: 'remeasure-above', delta: 150, target: 350 },
        200,
      );
      // Must NOT jump to bottom (550), AND must NOT drop the +150 compensation:
      // relative shift holds the reader's position at 200 + 150 = 350.
      expect(applied.status).toBe('applied');
      expect(geom.scrollTop).toBe(350);

      // Follow writes still yield (the -200 upward travel is preserved until observed).
      controller.repinBottom();
      expect(geom.scrollTop).toBe(350);
    });

    it('does not wedge bottom follow after an unattributed upward move, shift, and coalesced shrink-clamp scroll event', async () => {
      liveContent = false;
      const ro = getRO();
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(geom.scrollTop).toBe(500);

      // Unattributed native move (e.g. focus scroll) 500 -> 480, then +100 above-viewport
      // shift lands at 580 with pendingPreShiftTravel = -20.
      geom.scrollTop = 480;
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      expect(compensate(controller, { kind: 'remeasure-above', delta: 100, target: 580 }, 480).status).toBe('applied');
      expect(geom.scrollTop).toBe(580);

      // Tail height shrinks so maxScroll = 530 and browser clamps scrollTop 580 -> 530.
      geom.scrollHeight = 1130;
      geom.contentHeight = 930;
      geom.scrollTop = 530;

      // Coalesced scroll event arrives at 530; intent observes the -20 unattributed move
      // without escaping, and drains pendingPreShiftTravel so bottom follow is not wedged.
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');

      // Later tail growth must follow to bottom on every step.
      for (const target of [600, 650, 700, 1000]) {
        geom.scrollHeight = target + geom.clientHeight;
        geom.contentHeight = target + geom.clientHeight;
        controller.observe('content');
        expect(geom.scrollTop).toBe(target);
      }
    });
  });

  describe('warm-up gate', () => {
    it('sync-pins (no spring) during the warm-up window even when mode=spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial; warm is still false
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      // Sync-pin: scrollTop already at the new target inside the RO callback.
      expect(geom.scrollTop).toBe(600);
      // No spring rAF was scheduled. Advance frames; scrollTop is stable.
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(600);
    });

    it('exposes isWarm=false during warm-up, isWarm=true after quiet timer fires, and detach resets both', async () => {
      // Consumers (chat's MessageTimeline) read isWarm to hide
      // contentEl during the measurement cascade on uncached loads.
      // The signal must be false at attach and after jumpToBottom, and
      // must flip true exactly when the controller decides
      // measurements have settled. warmReason reports which transition
      // opened the gate.
      expect(controller.isWarm).toBe(false);
      expect(controller.warmReason).toBeNull();
      const ro = getRO();
      ro.fire(contentEl, 800);
      // Still warming — quiet timer armed but not yet fired.
      expect(controller.isWarm).toBe(false);
      expect(controller.warmReason).toBeNull();
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('quiet');

      controller.detach();
      expect(controller.isWarm).toBe(false);
      expect(controller.warmReason).toBeNull();
    });

    it('user jumpToBottom keeps already-warm content visible', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      controller.jumpToBottom();
      expect(controller.isWarm).toBe(true);
    });

    it('a restore waits for fresh measurements before becoming warm again', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      controller.beginRestore();
      controller.finishRestore('bottom');
      expect(controller.isWarm).toBe(false);

      // The quiet timer is gated on contentRO evidence — without an RO
      // fire, isWarm stays false. Fire a second RO to start the next
      // cascade window, then wait past QUIET_MS for warm to flip back.
      ro.fire(contentEl, 810);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
    });

    it('restarts warm-up without moving the reader or resuming follow', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      controller.stopFollowing();
      geom.scrollTop = 123;
      expect(controller.owner).toBe('reading');

      controller.armWarmup();

      expect(controller.isWarm).toBe(false);
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(123);

      // The quiet timer is gated on contentRO evidence — without an RO
      // fire, isWarm stays false (only the FAILSAFE_MS=2500ms ceiling
      // would trip it, which we don't wait for here).
      await waitMs(150);
      expect(controller.isWarm).toBe(false);

      // Once an RO fires (cascade kicks off), the quiet timer arms;
      // QUIET_MS later, warm flips true.
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
    });

    it('armWarmup() called twice in close succession holds the gate closed; only a final RO + quiet window flips warm', async () => {
      // beginWarmup no longer arms the quiet timer eagerly — repeated
      // armWarmup() calls cannot, by themselves, ever flip warm true;
      // only a contentRO event followed by QUIET_MS of silence can.
      // This test pins that guarantee: across two armWarmup() bursts
      // and 250ms of wall clock with no RO, warm stays false.
      controller.armWarmup();
      expect(controller.isWarm).toBe(false);
      await waitMs(50);
      controller.armWarmup();
      expect(controller.isWarm).toBe(false);
      await waitMs(200);
      expect(controller.isWarm).toBe(false);

      // RO fires; QUIET_MS=100ms later, warm flips.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
    });

    it('quiescence: warms after QUIET_MS of no contentRO fires', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      // Wait past the quiet window. Real timers — happy-dom runs them.
      await waitMs(150);

      // Next positive delta should kick the spring instead of sync-pinning.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);

      // Spring path: scrollTop didn't land instantly at the new target.
      // It's interpolating across rAF ticks.
      expect(geom.scrollTop).toBeLessThan(600);
      expect(geom.scrollTop).toBeGreaterThanOrEqual(400);
    });

    it('ends warm-up at the deadline even while rows are still changing, then glides', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      // Keep restarting the 100 ms quiet timer through 2450 ms.
      for (let elapsed = 50; elapsed < 2500; elapsed += 50) {
        await waitMs(50);
        geom.scrollHeight++;
        geom.contentHeight++;
        ro.fire(contentEl, geom.contentHeight);
      }
      expect(controller.isWarm).toBe(false);
      await waitMs(50);
      expect(controller.warmReason).toBe('failsafe');

      const before = geom.scrollTop;
      geom.scrollHeight = 1500;
      geom.contentHeight = 1300;
      ro.fire(contentEl, geom.contentHeight);
      await advanceUntil(() => geom.scrollTop > before);
      expect(geom.scrollTop).toBeLessThan(900);
    });

    it('restoring to bottom reopens warm-up so settling rows pin without animation', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      // Cross the quiet window so we're warm.
      await waitMs(150);

      controller.beginRestore();
      controller.finishRestore('bottom');

      // Mount-time settling immediately after restore: positive delta
      // should sync-pin, NOT spring.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      // Sync-pin landed scrollTop at target in the same callback.
      expect(geom.scrollTop).toBe(600);
    });

    it('pins after a shrink during warm-up even when the browser did not clamp', () => {
      const ro = getRO();
      ro.fire(contentEl, 800); // initial, before warm-up

      // A routed remeasure is an authored displacement, even when
      // its scroll event arrives before the shrink notification.
      compensate(controller, { kind: 'remeasure-above', delta: -100, target: 300 });
      expect(geom.scrollTop).toBe(300);
      fireScroll(scrollEl);

      // The new bottom (340) is still below the compensated position (300).
      geom.scrollHeight = 940;
      geom.contentHeight = 740;
      ro.fire(contentEl, 740);
      expect(geom.scrollTop).toBe(340);
    });
  });

  describe('warmReason', () => {
    it('resets to null on armWarmup() re-arm', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.warmReason).toBe('quiet');

      controller.armWarmup();
      expect(controller.isWarm).toBe(false);
      expect(controller.warmReason).toBeNull();

      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.warmReason).toBe('quiet');
    });

    it("is 'skip' after skipWarmup() forces the gate open", () => {
      controller.skipWarmup();
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('skip');
    });
  });

  describe('warm-up gate — quietContextSignal', () => {
    // These tests construct their own controller because they need to
    // pass a quietContextSignal option that the outer beforeEach's
    // controller does not provide.

    let localScrollEl: HTMLDivElement;
    let localContentEl: HTMLDivElement;
    let localGeom: Geometry;
    let localController: UseStickToBottomController;
    let settled = false;

    function getLocalRO(): MockResizeObserver {
      const ro = MockResizeObserver.instances.at(-1);
      if (!ro) throw new Error('no ResizeObserver was created');
      return ro;
    }

    // Returns the options object the controller was constructed with so
    // tests can pin the live-read contract (assigning quietContextSignal
    // after construction must be honored).
    function buildLocalController(
      opts: { signal: (() => boolean) | undefined },
    ): UseStickToBottomOptions {
      localScrollEl = document.createElement('div');
      localContentEl = document.createElement('div');
      localScrollEl.appendChild(localContentEl);
      document.body.appendChild(localScrollEl);
      localGeom = { scrollHeight: 1000, clientHeight: 600, scrollTop: 400, contentHeight: 800 };
      stubGeometry(localScrollEl, localContentEl, localGeom);
      const options: UseStickToBottomOptions = {
        liveContentActive: () => false,
        quietContextSignal: opts.signal,
      };
      localController = createUseStickToBottomController(options);
      localController.attach(localScrollEl, localContentEl);
      return options;
    }

    beforeEach(() => {
      settled = false;
    });

    afterEach(() => {
      localController?.detach();
      localScrollEl?.remove();
    });

    it('shortens the quiet window once geometry holds still and the signal is on', async () => {
      // The shortened SETTLED_QUIET_MS (16ms) window is only used once the
      // surface has stopped moving. The FIRST fire has no baseline, so it
      // is treated as still-moving and holds the conservative QUIET_MS
      // (100ms) window; a subsequent small (≤ WARMUP_SETTLE_EPSILON_PX)
      // delta with the signal on then admits the shortcut.
      settled = true;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800); // first fire — unknown geometry
      // 30ms is past SETTLED_QUIET_MS (16ms) but short of QUIET_MS (100ms):
      // a buggy first-fire shortcut would already be warm here.
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      ro.fire(localContentEl, 804); // +4px — surface settled, signal on
      // 45ms clears SETTLED_QUIET_MS (16ms) with real-timer slack, still
      // well under QUIET_MS (100ms) so a conservative-window regression fails.
      await waitMs(45);
      expect(localController.isWarm).toBe(true);
    });

    it('detach drops the warm-up baseline: a post-detach signal flip cannot arm the gate', async () => {
      // detach() documents "reset all classification + warm-up state". A
      // stale hasFirstContentRO baseline would let this notify arm a
      // quiet timer and flip warm on a detached controller.
      settled = false;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800); // a content delivery was seen
      localController.detach();
      settled = true;
      localController.notifyQuietContextSignalChanged();
      await waitMs(150); // past QUIET_MS — a stale baseline would have fired by now
      expect(localController.isWarm).toBe(false);
    });

    it('reads quietContextSignal live off the options object, not a construction-time snapshot', async () => {
      const options = buildLocalController({ signal: undefined });
      options.quietContextSignal = () => false;
      getLocalRO().fire(localContentEl, 800);
      // Past QUIET_MS (100ms): the not-settled signal must hold warm-up
      // open (only the FAILSAFE_MS ceiling may warm it now).
      await waitMs(130);
      expect(localController.isWarm).toBe(false);
      // Flip the same late-assigned option to settled: the notify path
      // must also read it live and arm the quiet window.
      options.quietContextSignal = () => true;
      localController.notifyQuietContextSignalChanged();
      await waitMs(130);
      expect(localController.isWarm).toBe(true);
    });

    it('flipping the signal back to falsy disarms an already-armed quiet timer', async () => {
      // Presence-based signals (MessageTimeline: "no ChatMarkdown mounted
      // → nothing to typeset") can go true→false when a markdown row
      // mounts AFTER the quiet timer armed. The armed timer must not
      // survive the flip: it was armed on the promise that no typesetting
      // wave is coming, and the mount just withdrew that promise.
      settled = true;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800); // arms the conservative QUIET_MS timer
      await waitMs(30);
      settled = false;
      localController.notifyQuietContextSignalChanged(); // must disarm
      await waitMs(130); // past the armed timer's original deadline
      expect(localController.isWarm).toBe(false);
      // Flipping back to settled re-arms and the gate opens on quiet.
      settled = true;
      localController.notifyQuietContextSignalChanged();
      await waitMs(130);
      expect(localController.isWarm).toBe(true);
    });

    it('keeps warm false through an estimate→measure cascade even with the settle signal on', async () => {
      // Idle-thread flicker regression: the engine mounts rows at the
      // ESTIMATED_ROW_SIZE then corrects to measured heights over a series
      // of contentRO fires spaced wider than SETTLED_QUIET_MS. With the
      // settle signal already on (the markdown renderer idle for an
      // already-rendered thread), a shortened window would fire in the gap
      // between two corrections and reveal a still-growing surface. Warm
      // must stay false until the cascade goes quiet — geometry, not the
      // settle signal, gates the reveal.
      settled = true;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      // Mount estimate, then large corrections ~30ms apart (each well past
      // SETTLED_QUIET_MS=16ms). After each, warm must still be false.
      ro.fire(localContentEl, 1000);
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      ro.fire(localContentEl, 2000);
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      ro.fire(localContentEl, 3000);
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      // Cascade goes quiet → warm reveals after the conservative QUIET_MS
      // RO-silence window (geometry-driven, not a cascade-duration guess).
      await waitMs(150);
      expect(localController.isWarm).toBe(true);
    });

    it('a width-only (height delta 0) reflow between cascade steps does not admit the short window', async () => {
      // Cold-boot residual: a padding-var / width-only reflow fires a
      // contentRO with height delta exactly 0. It carries no new height
      // information, so it must NOT reset geometry-stability to "settled"
      // mid-cascade — otherwise the shortened window fires before the next
      // correction lands. (The contentRO's own delta===0 early-out runs
      // AFTER the quiet-timer bump, so this RO does reach the gate.) The
      // gate keeps the prior large magnitude → stays conservative.
      settled = true;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 1000); // mount estimate (first fire, no baseline)
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      ro.fire(localContentEl, 2000); // +1000 cascade correction (still moving)
      ro.fire(localContentEl, 2000); // width-only reflow: delta 0, no height info
      // 30ms is past SETTLED_QUIET_MS (16ms): a delta-0 RO that wrongly
      // counted as "settled" would have already revealed here.
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      // Cascade quiet → conservative QUIET_MS window reveals.
      await waitMs(150);
      expect(localController.isWarm).toBe(true);
    });

    it('signal falsy at first RO fire blocks quiet timer until settled', async () => {
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800);
      await waitMs(150);
      // Signal still false → no quiet timer armed → warm stays false.
      expect(localController.isWarm).toBe(false);

      // Flip signal; notify arms the quiet timer. Only the first (baseline)
      // fire has happened, so geometry is still unknown — the conservative
      // QUIET_MS window applies, not the shortened one.
      settled = true;
      localController.notifyQuietContextSignalChanged();
      await waitMs(120);
      expect(localController.isWarm).toBe(true);
    });

    it('notifyQuietContextSignalChanged is a no-op when signal is still falsy', async () => {
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800);
      await waitMs(50);
      expect(localController.isWarm).toBe(false);

      // Signal remains false; notify is a no-op — no timer armed.
      localController.notifyQuietContextSignalChanged();
      await waitMs(150);
      // No quiet timer ever armed → warm stays false (only failsafe
      // could fire, which is 2500ms out).
      expect(localController.isWarm).toBe(false);
    });

    it('notifyQuietContextSignalChanged is a no-op when already warm', async () => {
      // Start with signal true so the quiet timer can fire and warm. The
      // single baseline fire holds the conservative QUIET_MS window.
      settled = true;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800);
      await waitMs(120);
      expect(localController.isWarm).toBe(true);

      // Notify after warm should be a safe no-op.
      expect(() => localController.notifyQuietContextSignalChanged()).not.toThrow();
      expect(localController.isWarm).toBe(true);
    });

    it('notifyQuietContextSignalChanged is a no-op when no quiet timer is armed', () => {
      // beginWarmup only arms the failsafe; the quiet timer arms on
      // the first contentRO event. If the consumer notifies before any
      // RO fired (e.g. signal flips while the slice is still loading
      // and contentEl is unmounted), the call must be safe.
      buildLocalController({ signal: () => settled });
      settled = true;
      expect(() => localController.notifyQuietContextSignalChanged()).not.toThrow();
      expect(localController.isWarm).toBe(false);
    });

    it('armWarmup() re-armed cascade: signal toggled mid-cycle does not leak across re-arm', async () => {
      // First cycle: signal true → the baseline fire warms after the
      // conservative QUIET_MS window (geometry not yet proven stable).
      settled = true;
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 800);
      await waitMs(120);
      expect(localController.isWarm).toBe(true);

      // Second cycle: armWarmup() drops warm. Reset signal to false
      // through onWarmupArmed. New RO fires
      // but quiet timer won't arm — warm stays false until signal
      // flips or failsafe fires.
      settled = false;
      localController.armWarmup();
      expect(localController.isWarm).toBe(false);
      ro.fire(localContentEl, 810);
      await waitMs(150);
      expect(localController.isWarm).toBe(false);

      // Signal flips → notify arms the quiet timer. The last RO delta
      // (10px > WARMUP_SETTLE_EPSILON_PX) leaves geometry "still moving",
      // so the conservative QUIET_MS window applies.
      settled = true;
      localController.notifyQuietContextSignalChanged();
      await waitMs(120);
      expect(localController.isWarm).toBe(true);
    });

    it('notifyQuietContextSignalChanged holds the conservative window when geometry is still moving', async () => {
      // The notify arming site must pick its window by geometry too: when
      // the settle signal flips on mid-cascade (large last delta), it must
      // NOT take the shortened window. A regression hardcoding
      // SETTLED_QUIET_MS here passes every end-state test (warm eventually
      // true) — this pins the INTERMEDIATE hold that distinguishes the two.
      // signal starts false → the cascade fires arm no quiet timer, but
      // they still record geometry as moving.
      buildLocalController({ signal: () => settled });
      const ro = getLocalRO();
      ro.fire(localContentEl, 1000); // first fire — no baseline, signal off
      ro.fire(localContentEl, 2200); // +1200 cascade step (geometry moving), signal off
      await waitMs(30);
      expect(localController.isWarm).toBe(false); // no timer armed while signal off
      // Settle signal flips on → notify arms the quiet timer. Last delta
      // 1200 > WARMUP_SETTLE_EPSILON_PX → conservative QUIET_MS, not 16ms.
      settled = true;
      localController.notifyQuietContextSignalChanged();
      // 30ms is past SETTLED_QUIET_MS (16ms) but short of QUIET_MS (100ms):
      // a shortened-window regression would already be warm here.
      await waitMs(30);
      expect(localController.isWarm).toBe(false);
      await waitMs(150);
      expect(localController.isWarm).toBe(true);
    });
  });

  describe('spring chase', () => {
    it('engages on positive delta when warm AND mode=spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      // First spring tick has not yet run; scrollTop unchanged.
      expect(geom.scrollTop).toBe(400);

      // Advance frames; spring should interpolate scrollTop toward 800
      // (= 1400 - 600).
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(800);
    });

    it('dropped frames keep the same broad motion shape', async () => {
      // Same chase twice: steady 60Hz vs 30Hz (every gap a dropped
      // frame). Sampled at equal wall-clock points the trajectories
      // must match — the old integrator (one velocity update per rAF,
      // position advanced by velocity·dt) converged measurably slower
      // per second at 30Hz, so the chase changed shape exactly when the
      // app was already stuttering.
      //
      // Time alignment: sample both runs at roughly the same wall-clock
      // points. The dropped-frame run integrates multiple bounded internal
      // steps in one rAF, so it should stay close to the steady run without
      // needing byte-identical positions.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      const at60: number[] = [];
      await nextFrame();
      at60.push(geom.scrollTop);
      for (let i = 0; i < 6; i++) {
        await nextFrame();
        await nextFrame();
        at60.push(geom.scrollTop);
      }

      // Fresh controller + geometry for the dropped-frames run.
      controller.detach();
      MockResizeObserver.instances = [];
      controller = createUseStickToBottomController({ liveContentActive: () => liveContent });
      geom.scrollHeight = 1000;
      geom.contentHeight = 800;
      geom.scrollTop = 400;
      controller.attach(scrollEl, contentEl);
      const ro2 = getRO();
      ro2.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro2.fire(contentEl, 1200);

      const at30: number[] = [];
      for (let i = 0; i < 7; i++) {
        await nextFrameAfter(33.34);
        at30.push(geom.scrollTop);
      }

      expect(at60[0]).toBeGreaterThan(400); // both chases actually moved
      for (let i = 0; i < at60.length; i++) {
        expect(Math.abs(at60[i] - at30[i])).toBeLessThan(25);
      }
    });

    it('a long rAF stall integrates a bounded catch-up burst, not the whole gap', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      await nextFrame(); // first tick: one step
      const afterFirst = geom.scrollTop;
      expect(afterFirst).toBeGreaterThan(400);

      // 200ms stall ≈ 12 dropped frames. rAF callbacks run in registration
      // order, so the spring tick in a flush executes BEFORE the helper
      // advances mockNow — the stalled delta is observed by the tick in the
      // FOLLOWING frame, hence the extra plain nextFrame before sampling.
      // The cap must prevent paying the whole gap in one visible lurch.
      await nextFrameAfter(200);
      await nextFrame();
      const afterStall = geom.scrollTop;
      expect(afterStall).toBeGreaterThan(afterFirst);
      expect(afterStall).toBeLessThan(600);
    });

    it('advances every sub-step frame at 120Hz', async () => {
      // At ~120Hz each rAF is ~8.33ms. The spring integrates a fractional
      // step every frame and writes whatever whole device pixel has
      // accrued: a cold onset on a 1× grid runs under a pixel a frame, so
      // most frames land a pixel, none moves backwards, and none jumps
      // (a model that skipped frames would show as a stationary run or a
      // multi-pixel catch-up).
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      const samples: number[] = [];
      for (let i = 0; i < 14; i++) {
        await nextFrameAfter(1000 / 120); // ~8.33ms
        samples.push(geom.scrollTop);
      }

      // The chase really was animating (net forward progress)…
      expect(samples[samples.length - 1]).toBeGreaterThan(samples[0]);
      // …and stayed below the 800px target the whole window, so no clamp
      // collision can fake a monotonic run.
      expect(samples[samples.length - 1]).toBeLessThan(800);
      let advancing = 0;
      for (let i = 1; i < samples.length; i += 1) {
        expect(samples[i]).toBeGreaterThanOrEqual(samples[i - 1]);
        expect(samples[i] - samples[i - 1]).toBeLessThanOrEqual(2);
        if (samples[i] > samples[i - 1]) advancing += 1;
      }
      expect(advancing).toBeGreaterThanOrEqual(Math.floor((samples.length - 1) / 2));
    });

    it('sync-pins a positive delta caused by content width reflow instead of spring-chasing it', async () => {
      // Mermaid diagrams rendered with useMaxWidth can change height when
      // the pane width changes. If that row is still mounted in the engine's
      // overscan window while live content recently advanced, the spring
      // latch still reports "spring" even though the resize is layout
      // correction, not new assistant output. That must land instantly;
      // otherwise the user watches the viewport chase a stale bottom by
      // a third or half screen.
      const ro = getRO();
      ro.fire(contentEl, 800, 900);
      await waitMs(150); // warm

      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      ro.fire(contentEl, 1100, 640);

      expect(geom.scrollTop).toBe(700);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(700);
    });

    it('sync-pins height correction when width and height reflow arrive in separate ResizeObserver deliveries', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800, 900);
      await waitMs(150); // warm

      // Width-only delivery first. This happens on some pane/window
      // reflows before async renderer layout reports the new height.
      ro.fire(contentEl, 800, 640);

      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      ro.fire(contentEl, 1100, 640);

      expect(geom.scrollTop).toBe(700);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(700);
    });

    it('springs same-width live growth after the width-reflow settle window expires', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800, 900);
      await waitMs(150); // warm

      ro.fire(contentEl, 800, 640);
      for (let i = 0; i < 20; i++) await nextFrame();

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000, 640);

      expect(geom.scrollTop).toBe(400);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(600);
    });

    it('sync-pins a negative delta caused by content width reflow even during an active spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800, 900);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200, 900);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(800);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000, 640);

      expect(geom.scrollTop).toBe(600);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(600);
    });

    // The 'composer-geometry' rows pin the observe() kind→path mapping
    // itself: ChatView reports composer growth with this kind precisely
    // so active output can spring through an activity-rail height change
    // (chat AGENTS.md operational rule). Remapping the kind to the
    // instant path would pass every component-level test (they assert
    // only the kind string at the pane adapter) but break that behavior;
    // these rows fail instead.
    it.each([
      ["observe('live-content') spring-chases when warm AND mode=spring", 'live-content'],
      ["observe('composer-geometry') spring-chases when warm AND mode=spring", 'composer-geometry'],
    ] as const)('%s', async (_name, kind) => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      controller.observe(kind);

      // The nudge should not sync-pin to the new target. It uses the
      // same spring policy as contentRO positive deltas.
      expect(geom.scrollTop).toBe(400);

      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(800);
    });

    // Live kinds sync-pin once nothing reports live output. 'content' and
    // 'host-layout' stay instant even with live output: MessageTimeline's
    // pane adapter intercepts 'host-layout' before it reaches the
    // controller, so its row pins the controller's own terminal mapping.
    it.each([
      ["observe('live-content') sync-pins when animation mode is instant", 'live-content', false],
      ["observe('composer-geometry') sync-pins when animation mode is instant", 'composer-geometry', false],
      ["observe('content') remains an instant layout nudge even in spring mode", 'content', true],
      ["observe('host-layout') sync-pins even in spring mode (raw-controller mapping)", 'host-layout', true],
    ] as const)('%s', async (_name, kind, live) => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      liveContent = live;

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      controller.observe(kind);

      expect(geom.scrollTop).toBe(800);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(800);
    });

    // The mid-flight absorb contract (absorbedByActiveSpring): the
    // instant fallback of BOTH notify paths defers to a chase already
    // in flight. Liveness (500ms) and the structural one-shot (250ms)
    // are short clocks that mid-chase retargets deliberately don't
    // refresh, so a glide extended by async row settling outlives both
    // while still animating — the tool-call-boundary state where a
    // composer-rail resize used to land as an instant write over the
    // running animation (the "spring starts, then snaps to the bottom"
    // bug). These four pin the contract's edges: no snap mid-flight for
    // either observation kind, idle behavior intact once the chase is
    // gone, and the large-overshoot instant snap preserved.
    it("observe('composer-geometry') mid-chase with lapsed liveness rides the glide instead of snapping", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      // Live growth starts a chase (the reveal-gate release stamp).
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await advanceUntil(() => geom.scrollTop > 400);
      const midGlide = geom.scrollTop;
      expect(midGlide).toBeLessThan(800);

      // The tool executes silently: liveness lapses mid-flight, then a
      // composer-rail resize lands.
      liveContent = false;
      controller.observe('composer-geometry');

      // No instant write over the animation…
      expect(geom.scrollTop).toBe(midGlide);
      // …and the chase still completes on its own.
      await advanceUntil(() => geom.scrollTop === 800);
    });

    it("observe('content') mid-chase defers to the active spring instead of snapping", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await advanceUntil(() => geom.scrollTop > 400);
      const midGlide = geom.scrollTop;
      expect(midGlide).toBeLessThan(800);

      liveContent = false;
      controller.observe('content');

      expect(geom.scrollTop).toBe(midGlide);
      await advanceUntil(() => geom.scrollTop === 800);
    });

    it('lapsed-liveness observation after the chase arrives still sync-pins (absorb is mid-flight only)', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await advanceUntil(() => geom.scrollTop === 800);

      // Liveness lapses; the post-arrival sentinel cancels on its next
      // tick, leaving no active chase.
      liveContent = false;
      for (let i = 0; i < 3; i++) await nextFrame();

      // Idle geometry change must still sync-pin — the designed
      // composer-draft behavior the absorb must not swallow.
      geom.scrollHeight = 1600;
      geom.contentHeight = 1400;
      controller.observe('composer-geometry');

      expect(geom.scrollTop).toBe(1000);
    });

    it('keeps the instant snap for a large overshoot even while a chase is in flight', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await advanceUntil(() => geom.scrollTop > 400);

      // Content collapses out from under the viewport: the target moves
      // far ABOVE the glide. Animating upward across that is the
      // artifact the overshoot threshold exists to prevent — instant.
      liveContent = false;
      geom.scrollHeight = 900;
      geom.contentHeight = 700;
      controller.observe('composer-geometry');

      expect(geom.scrollTop).toBe(300);
    });

    it('damps a small overshoot through the active chase instead of snapping', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await advanceUntil(() => geom.scrollTop > 500);
      const midGlide = geom.scrollTop;

      // The target retreats to just under the glide position (≤ the
      // overshoot snap threshold): the symmetric spring damps back.
      liveContent = false;
      const shrink = 800 - (midGlide - 30);
      geom.scrollHeight = 1400 - shrink;
      geom.contentHeight = 1200 - shrink;
      controller.observe('composer-geometry');

      expect(geom.scrollTop).toBe(midGlide);
      await advanceUntil(() => Math.abs(geom.scrollTop - (midGlide - 30)) <= 1);
    });

    it.each([0, 550])('glides the first append measured %i ms after its mark without a live stamp', async (delay) => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      liveContent = false;

      controller.markStructuralContentPending();
      // A delayed layout may outlast both the append mark and the live hold.
      mockNow += delay;
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);

      expect(geom.scrollTop).toBe(400);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(600);
    });

    it('structural append spring cancels after arrival in instant mode', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      liveContent = false;

      controller.markStructuralContentPending();
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);

      // The floor lands the last pixel exactly, on its own frame, and
      // that landing is what zeroes the velocity the arrival check needs.
      await advanceUntil(() => geom.scrollTop === 600);
      // The structural-append flag keeps momentum carry alive until the
      // retain window lapses (markTargetChanged at ~150ms + 350ms). Wait
      // past that so the spring's arrival check can cancel it.
      while (mockNow < 520) await nextFrame();

      // Spring canceled (instant mode never enters the sentinel), so a
      // routed compensation resolves as IDLE — since W1 the idle
      // displaced tier redirects to the new bottom (1300 - 600 = 700)
      // instead of landing verbatim at 650. A still-active spring would
      // have landed the 650 verbatim, so the redirect doubles as the
      // cancellation observable.
      geom.scrollHeight = 1300;
      expect(compensate(controller, { kind: 'remeasure-above', delta: 50, target: 650 }).status).toBe('applied');

      expect(geom.scrollTop).toBe(700);
    });

    it('structural append spring absorbs a quick measured-height correction', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      liveContent = false;

      controller.markStructuralContentPending();
      geom.scrollHeight = 1250;
      geom.contentHeight = 1050;
      ro.fire(contentEl, 1050);
      expect(geom.scrollTop).toBe(400);

      // The command row's estimate is corrected before the first spring
      // paint. The correction must not sync-write to the corrected bottom;
      // the active spring should read the new target and move there.
      geom.scrollHeight = 1180;
      geom.contentHeight = 980;
      ro.fire(contentEl, 980);
      expect(geom.scrollTop).toBe(400);

      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(580);
      await advanceUntil(() => Math.abs(geom.scrollTop - 580) <= 1);
    });

    it("observe('live-content') clamps instead of springing when already past target", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Simulate a structural live-content nudge after content shrank or
      // the browser left scrollTop beyond the new bottom. A spring cannot
      // advance because current >= target, so the hook must use the
      // instant clamp path.
      geom.scrollHeight = 950;
      geom.contentHeight = 750;
      controller.observe('live-content');

      expect(geom.scrollTop).toBe(350);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(350);
    });

    it("observe('live-content') does nothing while escaped", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      controller.stopFollowing();

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      controller.observe('live-content');

      expect(geom.scrollTop).toBe(400);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(400);
    });

    it("observe('live-content') does nothing while auto-scroll is paused", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      const release = controller.pauseAutoScroll();

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      controller.observe('live-content');

      expect(geom.scrollTop).toBe(400);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(400);
      release();
    });

    it("observe('live-content') does nothing while user scroll intent is pending", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      fireWheel(scrollEl, -10);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      controller.observe('live-content');

      expect(geom.scrollTop).toBe(400);
      for (let i = 0; i < 3; i++) await nextFrame();
      expect(geom.scrollTop).toBe(400);
    });

    describe('stuck spring from instant pin during active chase', () => {
      // When an external instant write lands while a chase is active,
      // the next tick sees diff = 0, the velocity update block is
      // skipped, and velocity stays frozen at its mid-chase value
      // (e.g., 28). When content then grows slightly (+10px), the
      // frozen velocity causes an immediate overshoot+clamp instead of
      // the smooth interpolation a clean sentinel would produce.
      //
      // Historically the vehicle here was observe('content') — the
      // composer RO routed there and its mid-chase pin was the write.
      // The absorb contract (absorbedByActiveSpring) now defers
      // observation-driven pins to the running chase, so the writes
      // that remain mid-chase are the large-overshoot carve-out and
      // the resolver's width-reflow / cross-target paths — the first
      // and second cases below. The third pins the absorb itself:
      // a deferred observation must leave the chase's integration
      // untouched for the growth that follows.
      //
      // These cases also pin the carry rule's safety bound. The
      // momentum-carry behavior (see the sibling 'momentum carry across
      // catch-up' describe) keeps upward velocity across diff === 0,
      // CLAMPED to the carry ceiling (4) instead of zeroed. The remnant
      // velocities here (~28, ~8) exceed the ceiling, so each clamps
      // down to 4, which is provably snap-safe for the small follow-up
      // growths below. The assertions still demand a smooth
      // partial-progress first frame, which a carried-above-bound
      // remnant would violate by cross-clamping instantly.

      it('content growth after an overshoot instant pin during spring should chase smoothly, not overshoot+clamp', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Start spring chase: content grows 400px, spring engages.
        geom.scrollHeight = 1400;
        geom.contentHeight = 1200;
        ro.fire(contentEl, 1200); // target = 800
        // Advance 3 frames to build velocity (~28 px/frame).
        for (let i = 0; i < 3; i++) await nextFrame();
        expect(geom.scrollTop).toBeGreaterThan(400);
        expect(geom.scrollTop).toBeLessThan(800);

        // Content collapses far below the glide (negative delta is
        // suppressed mid-spring), then an observation lands: the
        // large-overshoot carve-out instant-pins mid-chase — the one
        // observation-driven write the absorb deliberately lets
        // through.
        geom.scrollHeight = 900;
        geom.contentHeight = 700;
        ro.fire(contentEl, 700);
        controller.observe('composer-geometry'); // target = 300
        expect(geom.scrollTop).toBe(300);

        // Advance one frame so the spring tick sees diff=0 and zeroes
        // velocity.
        await nextFrame();

        // Small content growth (+10px). If velocity was properly
        // zeroed, the spring chases smoothly from 300 toward 310
        // (~0.4px per frame). If velocity stayed frozen at ~28 (no
        // zeroing), the spring overshoots and cross-target clamps to
        // 310 on the first frame.
        geom.scrollHeight = 910;
        geom.contentHeight = 710;
        ro.fire(contentEl, 710); // target = 310

        await nextFrame();
        // DESIRED: smooth chase — scrollTop moved partway toward 310
        // but did NOT arrive in a single frame.
        // BUG: frozen velocity causes overshoot → clamp → scrollTop = 310.
        expect(geom.scrollTop).toBeGreaterThan(300);
        expect(geom.scrollTop).toBeLessThan(310);
      });

      it('cross-target clamped spring zeros velocity so subsequent small growth chases smoothly', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Build velocity with a 200px chase.
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        ro.fire(contentEl, 1000); // target = 600
        for (let i = 0; i < 3; i++) await nextFrame();
        const midChase = geom.scrollTop;
        expect(midChase).toBeGreaterThan(400);

        // Grow to a target just past current position — spring
        // overshoots and cross-target clamps on first tick.
        const nearTarget = Math.ceil(midChase) + 2;
        geom.scrollHeight = nearTarget + 600;
        geom.contentHeight = nearTarget + 400;
        ro.fire(contentEl, nearTarget + 400);
        await advanceUntil(() => geom.scrollTop === nearTarget, 50);

        // Advance frames with diff=0. Without the fix, velocity stays
        // frozen at ~8; with the fix, velocity is zeroed immediately.
        for (let i = 0; i < 3; i++) await nextFrame();

        // Small growth (+3px). With clean velocity (0) the spring's cold
        // onset runs under a pixel a frame, so the grid shows its first
        // pixel a frame or two in and the rest follow one at a time.
        // With frozen velocity (~8), the first frame would land all 3px
        // (overshoot + clamp).
        geom.scrollHeight = nearTarget + 603;
        geom.contentHeight = nearTarget + 403;
        ro.fire(contentEl, nearTarget + 403); // target = nearTarget + 3
        let moved = false;
        for (let i = 0; i < 3; i++) {
          await nextFrame();
          expect(geom.scrollTop).toBeGreaterThanOrEqual(nearTarget);
          expect(geom.scrollTop).toBeLessThan(nearTarget + 3);
          if (geom.scrollTop > nearTarget) moved = true;
        }
        expect(moved).toBe(true);
      });

      it("observe('content') during spring defers to the chase, and follow-up growth stays smooth", async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Start spring with a 200px chase to build velocity.
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        ro.fire(contentEl, 1000); // target = 600
        for (let i = 0; i < 3; i++) await nextFrame();
        const midGlide = geom.scrollTop;
        expect(midGlide).toBeGreaterThan(400);

        // Absorbed: no write over the running animation.
        controller.observe('content');
        expect(geom.scrollTop).toBe(midGlide);

        // Small content growth (+5px) retargets the SAME chase — the
        // deferred observation must not have corrupted its integration
        // state: still smooth, no snap, and it lands exactly.
        geom.scrollHeight = 1205;
        geom.contentHeight = 1005;
        ro.fire(contentEl, 1005); // target = 605

        await nextFrame();
        expect(geom.scrollTop).toBeGreaterThan(midGlide);
        expect(geom.scrollTop).toBeLessThan(605);

        await advanceUntil(() => geom.scrollTop === 605);
      });
    });

    describe('integer scrollTop rendering', () => {
      // Chromium and WebKit round programmatic scrollTop writes to whole
      // CSS pixels. The controller must remain monotone and land exactly
      // without applying a second visual position to the content element.
      function stubRoundingScrollTop(): void {
        stubGeometry(scrollEl, contentEl, geom, {
          setScrollTop: (v, g) => {
            g.scrollTop = Math.round(
              Math.max(0, Math.min(v, g.scrollHeight - g.clientHeight)),
            );
          },
        });
      }

      it('moves monotonically and never transforms the content plane', async () => {
        stubRoundingScrollTop();
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150); // warm

        geom.scrollHeight = 1400;
        geom.contentHeight = 1200;
        ro.fire(contentEl, 1200);

        const positions: number[] = [];
        for (let i = 0; i < 100 && geom.scrollTop !== 800; i++) {
          await nextFrame();
          positions.push(geom.scrollTop);
          expect(contentEl.style.getPropertyValue('translate')).toBe('');
          expect(contentEl.style.getPropertyValue('rotate')).toBe('');
          expect(contentEl.style.transform).toBe('');
        }
        expect(geom.scrollTop).toBe(800);
        for (let i = 1; i < positions.length; i++) {
          expect(positions[i]).toBeGreaterThanOrEqual(positions[i - 1]);
        }
      });

      it('keeps instant placement transform-free', async () => {
        stubRoundingScrollTop();
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150); // warm

        geom.scrollHeight = 1400;
        geom.contentHeight = 1200;
        ro.fire(contentEl, 1200);

        await nextFrame();
        expect(geom.scrollTop).toBeLessThan(800);

        controller.jumpToBottom();
        expect(geom.scrollTop).toBe(800);
        expect(contentEl.style.getPropertyValue('translate')).toBe('');
        expect(contentEl.style.getPropertyValue('rotate')).toBe('');
        expect(contentEl.style.transform).toBe('');
      });
    });

    describe('momentum carry across catch-up during streaming', () => {
      // Content height grows in line-sized quanta while streaming, so the
      // spring repeatedly reaches the bottom and idles between line wraps.
      // Unconditionally zeroing velocity on every catch-up forced each new
      // line to re-accelerate from rest — a steady stream read as a series
      // of slow-start lurches. While still inside the retain window the
      // spring now KEEPS upward follow velocity across the catch-up —
      // clamped to the carry ceiling (4) — so the next line continues
      // the existing motion instead of restarting it. Carry is scoped to
      // growth-follow: downward (shrink-follow) remnants are shed so a
      // resumed growth never starts by nudging the viewport the wrong way.

      it('keeps gentle velocity across a catch-up within the retain window so the next line does not restart from rest', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150); // warm

        // Build a gentle follow velocity (below the carry ceiling — the
        // slew ramp reaches ~2.5 px/frame in 8 frames), then a
        // cross-target clamp lands exactly on target so the diff === 0
        // catch-up tick runs quickly — well inside the retain window,
        // where the carry path (not the settle path) applies. A natural
        // single-growth catch-up takes > the retain window,
        // which is the streaming case where consecutive lines keep
        // refreshing the window; the clamp reproduces "caught up shortly
        // after the last growth" deterministically.
        geom.scrollHeight = 1050;
        geom.contentHeight = 850;
        ro.fire(contentEl, 850); // target = 450
        for (let i = 0; i < 8; i++) await nextFrame();
        const mid = geom.scrollTop;
        const nearTarget = Math.ceil(mid) + 1;
        geom.scrollHeight = nearTarget + 600;
        geom.contentHeight = nearTarget + 400;
        ro.fire(contentEl, nearTarget + 400);
        await advanceUntil(() => geom.scrollTop === nearTarget, 50);
        await nextFrame(); // diff === 0 catch-up tick — velocity carried
        expect(performance.now()).toBeLessThan(RETAIN_ANIMATION_DURATION_MS);

        // Small +3px growth. With momentum carried, the first frame moves
        // noticeably more than a cold start from rest would (cold
        // first-frame move for a 3px diff is ~0.19px, under every
        // ceiling); with velocity zeroed (old behavior) it would BE that
        // cold value.
        geom.scrollHeight = nearTarget + 603;
        geom.contentHeight = nearTarget + 403;
        ro.fire(contentEl, nearTarget + 403); // target = nearTarget + 3
        const beforeWarm = geom.scrollTop; // nearTarget
        await nextFrame();
        const warmFirstFrameMove = geom.scrollTop - beforeWarm;

        expect(warmFirstFrameMove).toBeGreaterThan(0.5); // > cold (~0.19)
        // Still a smooth chase, not a snap to the new bottom.
        expect(geom.scrollTop).toBeLessThan(nearTarget + 3);
      });

      it('sheds a downward (shrink-follow) remnant so a resumed growth never starts the wrong way', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150); // warm

        // Phase 1: jump up and cross-clamp. The clamp velocity is well
        // above the carry ceiling, so the diff === 0 tick clamps it down
        // to the ceiling floor (4) — a small residual upward drift the
        // downward chase in phase 2 decays within a frame or two.
        geom.scrollHeight = 1300;
        geom.contentHeight = 1100;
        ro.fire(contentEl, 1100); // target = 700
        for (let i = 0; i < 2; i++) await nextFrame();
        const up = Math.ceil(geom.scrollTop) + 1;
        geom.scrollHeight = up + 600;
        geom.contentHeight = up + 400;
        ro.fire(contentEl, up + 400); // target = up
        await advanceUntil(() => geom.scrollTop === up, 50);
        await nextFrame(); // diff === 0: above-ceiling velocity shed → at rest

        // Phase 2: shrink so the spring chases DOWN from rest and
        // cross-clamps onto the lower target with a NEGATIVE velocity. The
        // negative delta bumps the retain timestamp, so the catch-up lands
        // inside the retain window — the carry path applies, and the sign
        // gate is what decides shed-vs-carry here. The 12px drop keeps the
        // clamp velocity solidly negative (~-0.8), not a near-zero remnant
        // that both code paths would treat alike.
        const down = up - 12;
        geom.scrollHeight = down + 600;
        geom.contentHeight = down + 400;
        ro.fire(contentEl, down + 400); // target = down (shrink)
        await advanceUntil(() => geom.scrollTop === down, 60);
        await nextFrame(); // diff === 0 catch-up — downward remnant must shed

        // Resumed growth. Carry is scoped to growth-follow, so the negative
        // remnant was dropped and this is a clean cold start that moves
        // TOWARD the new bottom. Without the sign gate the carried negative
        // velocity would pull scrollTop the wrong way (away from bottom)
        // on the first frame.
        geom.scrollHeight = down + 603;
        geom.contentHeight = down + 403;
        ro.fire(contentEl, down + 403); // target = down + 3
        const beforeResume = geom.scrollTop; // down
        // A cold 3px onset runs under a pixel a frame, so the grid shows
        // its first pixel a frame or two in; what the sign gate
        // guarantees is that no frame moves AWAY from the bottom.
        let moved = false;
        for (let i = 0; i < 3; i++) {
          await nextFrame();
          expect(geom.scrollTop).toBeGreaterThanOrEqual(beforeResume);
          if (geom.scrollTop > beforeResume) moved = true;
        }
        expect(moved).toBe(true);
        // A real (small) move toward the bottom, not a snap.
        expect(geom.scrollTop).toBeLessThan(down + 3);
      });
    });

    describe('spring chase distance invariants', () => {
      // The spring's total visual distance must equal the actual
      // geometry change (scrollHeight delta), not the engine estimate.
      // These tests verify the distance invariant under timing
      // variations that could produce wrong starting positions.

      it('estimate-correct pair: spring lands at corrected target, not the estimate', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        const startScrollTop = geom.scrollTop; // 400

        // +90 estimate (mimics the engine provisionally placing a row).
        geom.scrollHeight = 1090;
        geom.contentHeight = 890;
        ro.fire(contentEl, 890); // estimate target = 490

        // -50 correction within the same RO burst.
        geom.scrollHeight = 1040;
        geom.contentHeight = 840;
        ro.fire(contentEl, 840); // corrected target = 440

        // Spring should land at 440 (corrected), not 490 (estimate).
        await advanceUntil(() => geom.scrollTop === 440);
        // Total distance: 440 - 400 = 40px (the actual row height).
        expect(geom.scrollTop - startScrollTop).toBe(40);
      });

      it('two rows in quick succession: total distance is sum of actual heights', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        const startScrollTop = geom.scrollTop; // 400

        // Row 1: +90 estimate, then -50 correction (actual 40px).
        geom.scrollHeight = 1090;
        geom.contentHeight = 890;
        ro.fire(contentEl, 890);
        geom.scrollHeight = 1040;
        geom.contentHeight = 840;
        ro.fire(contentEl, 840);

        // Row 2: +90 estimate, then -55 correction (actual 35px).
        geom.scrollHeight = 1130;
        geom.contentHeight = 930;
        ro.fire(contentEl, 930);
        geom.scrollHeight = 1075;
        geom.contentHeight = 875;
        ro.fire(contentEl, 875);

        // Target = 1075 - 600 = 475. Total height: 40+35 = 75px.
        await advanceUntil(() => geom.scrollTop === 475);
        expect(geom.scrollTop - startScrollTop).toBe(75);
      });

      it('row appearing mid-chase does not double-count distance', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        const startScrollTop = geom.scrollTop; // 400

        // Row 1 appears (actual 40px after correction).
        geom.scrollHeight = 1090;
        geom.contentHeight = 890;
        ro.fire(contentEl, 890);
        geom.scrollHeight = 1040;
        geom.contentHeight = 840;
        ro.fire(contentEl, 840); // target = 440

        // Spring runs a few frames — partial progress.
        for (let i = 0; i < 3; i++) await nextFrame();
        const midChase = geom.scrollTop;
        expect(midChase).toBeGreaterThan(400);
        expect(midChase).toBeLessThan(440);

        // Row 2 appears mid-chase (actual 30px).
        geom.scrollHeight = 1120;
        geom.contentHeight = 920;
        ro.fire(contentEl, 920);
        geom.scrollHeight = 1070;
        geom.contentHeight = 870;
        ro.fire(contentEl, 870); // target = 470

        // Spring continues from midChase toward 470.
        await advanceUntil(() => geom.scrollTop === 470);
        // Total distance from start: 70px = 40px + 30px. Correct.
        expect(geom.scrollTop - startScrollTop).toBe(70);
      });

      it('new row after sentinel starts fresh chase from correct position (no carryover offset)', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Row 1: spring chases and arrives.
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // target = 500
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame(); // sentinel

        const posBeforeRow2 = geom.scrollTop; // 500

        // Row 2 appears (actual 40px).
        geom.scrollHeight = 1190;
        geom.contentHeight = 990;
        ro.fire(contentEl, 990);
        geom.scrollHeight = 1140;
        geom.contentHeight = 940;
        ro.fire(contentEl, 940); // target = 540

        // Sentinel sees the new target (diff > 0), starts chasing.
        // With the velocity-zero fix, velocity starts at 0 (not
        // carried over from the previous chase).
        await nextFrame();
        // First frame should move a small amount — proportional to
        // the actual 40px diff, not influenced by prior velocity.
        const firstFrameMove = geom.scrollTop - posBeforeRow2;
        // With vel=0, stiffness=0.05, diff=40, mass=1.25:
        // vel = 0.05*40/1.25 = 1.6, move = 1.6px.
        // Allow some tolerance but it should be small, not the ~16px
        // a carryover velocity would produce.
        expect(firstFrameMove).toBeLessThan(5);
        expect(firstFrameMove).toBeGreaterThan(0);

        await advanceUntil(() => geom.scrollTop === 540);
        expect(geom.scrollTop - posBeforeRow2).toBe(40);
      });

      it("observe('live-content') during sentinel does not add phantom distance", async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900);
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame();

        const posBeforeNudge = geom.scrollTop;

        // Structural nudge fires but nothing actually grew.
        controller.observe('live-content');
        for (let i = 0; i < 5; i++) await nextFrame();

        // scrollTop must not have moved — no geometry change.
        expect(geom.scrollTop).toBe(posBeforeNudge);

        // Now actual content grows. Distance should be exactly the
        // growth amount, not growth + phantom.
        geom.scrollHeight = 1150;
        geom.contentHeight = 950;
        ro.fire(contentEl, 950); // target = 550

        await advanceUntil(() => geom.scrollTop === 550);
        expect(geom.scrollTop - posBeforeNudge).toBe(50);
      });
    });

    it('lands at target eventually and stops ticking', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      // Spring should arrive at 800 (= 1400 - 600).
      await advanceUntil(() => geom.scrollTop === 800);

      // After arrival, additional frames shouldn't change anything.
      const after = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(after);
    });

    it('keeps chasing across multiple positive deltas (no per-chunk restart)', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // First chunk.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      await nextFrame();
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(800);

      // Second chunk arrives mid-flight.
      geom.scrollHeight = 1800;
      geom.contentHeight = 1600;
      ro.fire(contentEl, 1600);

      // Spring continues from current position toward new target (1200).
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(midScrollTop);

      // Eventually arrives at the moving target.
      await advanceUntil(() => geom.scrollTop === 1200);
    });

    it('keeps sticky intent across thinking-style grow, same-height, shrink, and grow updates', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Thinking text starts streaming and grows the row.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // A tail-scroll/body text update can leave outer row height
      // unchanged. It must not change follow intent.
      ro.fire(contentEl, 1000);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // Tail-clamping or a row remeasurement can shrink the row while a
      // spring is active. This must still be treated as layout, not user
      // escape.
      geom.scrollHeight = 1160;
      geom.contentHeight = 960;
      ro.fire(contentEl, 960);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // More thinking text arrives after the shrink. The controller
      // should keep following the new moving bottom.
      geom.scrollHeight = 1320;
      geom.contentHeight = 1120;
      ro.fire(contentEl, 1120);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
      await advanceUntil(() => geom.scrollTop === 720);
    });

    it('escape (wheel-up) cancels in-flight spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(800);

      // User wheel-ups and the outer scroller actually moves up.
      fireWheel(scrollEl, -40);
      geom.scrollTop = midScrollTop - 40;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Spring stops; scrollTop should not advance further.
      const afterEscape = geom.scrollTop;
      for (let i = 0; i < 20; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterEscape);
    });

    it('detach cancels in-flight spring and clears warm state', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();

      controller.detach();
      const afterDetach = geom.scrollTop;
      for (let i = 0; i < 20; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterDetach);
    });

    it('chases growth that arrives with no live content stamped (past the cold-load window)', async () => {
      // Regression guard for the 2026-07-25 jump classes (a background
      // completion's late enrichment; drain growth in a reveal gap).
      // Liveness false is the state those growths land in — nothing
      // stamped them — and they must still glide, not teleport. Scoped
      // since W5 to AFTER the cold-load settle window: those classes are
      // mid-session events, and within the window the same shape is the
      // load cascade, which sync-pins (next test).
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm
      await nextFrameAfter(8100); // past COLD_LOAD_SETTLE_MAX_MS on the mocked clock

      liveContent = false;

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);

      // No same-frame teleport to the new bottom.
      expect(geom.scrollTop).toBe(400);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(600);
      // And it still arrives.
      await advanceUntil(() => geom.scrollTop === 600);
      expect(geom.scrollTop).toBe(600);
    });

    it('sync-pins unstamped post-warm growth inside the cold-load settle window', async () => {
      // The 2026-08-22 boot-restart trace: warm opened on ~100ms of RO
      // quiet, then measurement bursts and the window sync grew the
      // content 8.5kpx with no live stamp — and glided for ~2s. Inside
      // the cold-load window that growth is coordinate correction:
      // instant re-pin to the bottom, before paint.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm; cold-load window still open

      liveContent = false;

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(600); // pinned to the new bottom, same delivery
      await nextFrame();
      expect(geom.scrollTop).toBe(600); // and no glide follows
    });

    it('keeps gliding when liveness lapses mid-settle', async () => {
      // The post-turn drain symptom, as a transition rather than a
      // state: streaming glides, the turn ends, the liveness hold
      // lapses, and the tail keeps growing as markdown / highlight
      // spans settle. Under the retired mode latch that lapse flipped
      // the physics mid-settle, so the drain alternated glide and
      // teleport ("it keeps jumping until the text settles"). It also
      // pins that a live-content stamp retires the cold-load window for
      // good: the unstamped growth after the lapse still glides.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm; cold-load window open

      // Streaming starts: the delivery that observes liveness both ends
      // the window and glides.
      liveContent = true;
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(400);
      await advanceUntil(() => geom.scrollTop === 600);

      // Turn ends; nothing stamps live content any more.
      liveContent = false;

      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      ro.fire(contentEl, 1100);

      expect(geom.scrollTop).toBe(600); // no same-frame teleport to 700
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(600);
      expect(geom.scrollTop).toBeLessThan(700);
      await advanceUntil(() => geom.scrollTop === 700);
      expect(geom.scrollTop).toBe(700);
    });

    it('prefers-reduced-motion suppresses the spring', async () => {
      vi.spyOn(window, 'matchMedia').mockImplementation((query: string) => ({
        matches: query === '(prefers-reduced-motion: reduce)',
        media: query,
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      } as unknown as MediaQueryList));

      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      // Sync-pin: scrollTop already at target, no spring.
      expect(geom.scrollTop).toBe(800);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(800);
    });

    it('low-power setting suppresses the spring like prefers-reduced-motion', async () => {
      getSettings().lowPowerMode = true;

      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      // Sync-pin: scrollTop already at target, no spring.
      expect(geom.scrollTop).toBe(800);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(800);
    });

    it('low-power flipped on mid-chase lands the spring at the target instantly', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(800);

      getSettings().lowPowerMode = true;

      // The next spring tick samples the gate, writes the exact target,
      // and cancels — no multi-frame glide to the bottom.
      await nextFrame();
      expect(geom.scrollTop).toBe(800);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(800);
    });

    it('mode flipping from spring to instant mid-flight lets spring land cleanly', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(800);

      // Turn ends mid-spring.
      liveContent = false;

      // Spring should still land at target (no abrupt cancel).
      await advanceUntil(() => geom.scrollTop === 800);
    });

    it('paused lease blocks spring from starting', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      const release = controller.pauseAutoScroll();

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      // Lease active — no spring, no sync-pin write.
      expect(geom.scrollTop).toBe(400);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(400);

      // Release: re-pins via pauseAutoScroll.release path (sync write).
      release();
      expect(geom.scrollTop).toBe(800);
    });
  });

  describe('pauseDepth during active spring — disclosure toggle contract', () => {
    // pauseDepth is the ONLY engagement condition that can flip
    // independently during streaming without canceling the spring. These
    // tests lock the current contract: preserveScrollAnchor disengages
    // arbitration via pauseAutoScroll(); the spring self-cancels on the
    // next rAF tick.

    it('a routed compensation passes during pauseDepth > 0 even with springToken !== 0', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200); // target = 800
      await nextFrame();
      const midChase = geom.scrollTop;
      expect(midChase).toBeGreaterThan(400);

      // Pause lease (simulates disclosure toggle starting).
      const release = controller.pauseAutoScroll();

      // Compensation passes as a relative shift — the resolver sees paused and
      // steps aside even though the spring token is still live for one more tick.
      geom.scrollHeight = 1500;
      expect(compensate(controller, { kind: 'remeasure-above', delta: 100, target: midChase + 100 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(midChase + 100);

      release();
    });

    it('spring tick bails and cancels when it sees pauseDepth > 0', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const midChase = geom.scrollTop;
      expect(midChase).toBeGreaterThan(400);

      const release = controller.pauseAutoScroll();
      // Advance one frame — spring tick sees pauseDepth > 0, cancels.
      await nextFrame();
      const afterCancel = geom.scrollTop;

      // scrollTop stopped advancing (spring dead).
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterCancel);

      // Release re-pins to target.
      release();
      expect(geom.scrollTop).toBe(800);
    });

    it('sticky user remains pinned after pause lease completes during spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000); // target = 600
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);

      // Pause, advance (spring cancels), release (re-pins).
      const release = controller.pauseAutoScroll();
      await nextFrame();
      release();
      expect(geom.scrollTop).toBe(600);

      // Subsequent content growth should resume bottom-following.
      geom.scrollHeight = 1600;
      geom.contentHeight = 1400;
      ro.fire(contentEl, 1400); // target = 1000
      // New spring starts (previous was canceled by pause).
      await advanceUntil(() => geom.scrollTop === 1000);
      expect(controller.isSticky).toBe(true);
    });
  });

  describe('spring cancellation', () => {

    it('wheel-up escape during spring cancels spring and stops advancement', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const midChase = geom.scrollTop;
      expect(midChase).toBeGreaterThan(400);

      // User escape — cancels spring immediately.
      fireWheel(scrollEl, -10);
      expect(controller.owner).toBe('reading');

      // scrollTop stopped advancing.
      const afterEscape = geom.scrollTop;
      for (let i = 0; i < 10; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterEscape);

      // Escaped: the user is reading mid-thread, so a routed compensation
      // passes as a relative shift (above-viewport visual stability wins).
      geom.scrollHeight = 1500;
      expect(compensate(controller, { kind: 'remeasure-above', delta: -100, target: afterEscape - 100 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(afterEscape - 100);
    });

    it('finishRestore re-arms warmup and cancels spring — compensations pass while warm=false', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);

      controller.beginRestore();
      controller.finishRestore('bottom');
      expect(controller.isWarm).toBe(false);

      geom.scrollHeight = 1500;
      expect(compensate(controller, { kind: 'remeasure-above', delta: -300, target: 500 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(500);
    });

    it('stopFollowing cancels the spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);

      controller.stopFollowing();
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);

      // Spring canceled — scrollTop stops.
      const afterEscape = geom.scrollTop;
      for (let i = 0; i < 20; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterEscape);
      expect(geom.scrollTop).toBeLessThan(800); // didn't arrive after stop
    });
  });

  describe('scrollbar and interaction during spring', () => {
    it('scrollbar pointer in gutter during spring chase escapes and cancels spring', async () => {
      stubScrollbarGutter(scrollEl);
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);

      // Pointer in scrollbar gutter.
      const ev = new PointerEvent('pointerdown', {
        clientX: 195, isPrimary: true, button: 0, bubbles: true,
      });
      Object.defineProperty(ev, 'target', { value: scrollEl });
      scrollEl.dispatchEvent(ev);

      expect(controller.owner).toBe('reading');

      // Spring dead — scrollTop stops.
      const afterEscape = geom.scrollTop;
      for (let i = 0; i < 10; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterEscape);
    });

    it("observe('content') during spring does not leave the spring token stuck live", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);

      // Absorbed by the active chase (no write), which then arrives on
      // its own.
      const midGlide = geom.scrollTop;
      controller.observe('content');
      expect(geom.scrollTop).toBe(midGlide);
      await advanceUntil(() => geom.scrollTop === 800);

      // Turn ends. Mode flips to instant. Spring should cancel.
      liveContent = false;
      for (let i = 0; i < 10; i++) await nextFrame();

      // Spring canceled (springToken=0): a negative contentRO delta
      // sync-pins instead of deferring to a chase (the carve-out is
      // springActive-keyed). A stuck-live token would defer and leave
      // scrollTop at 800.
      geom.scrollHeight = 1500; // target 900, current 800 — no overshoot
      geom.contentHeight = 1190;
      ro.fire(contentEl, 1190); // delta -10
      expect(geom.scrollTop).toBe(900);
    });
  });

  describe('manual scrolling during streaming', () => {
    it('full send + streaming + wheel-up + re-stick + streaming flow keeps bottom following', async () => {
      const ro = getRO();
      // Mount-time first contentRO fire, warm passes 150ms later.
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      controller.beginRestore();
      controller.finishRestore('bottom');
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // The restore re-armed warm; cross past it again before streaming.
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      // 1. Composer grows during typing — ChatView's composer-RO calls
      //    observe('content') with scrollEl padding-bottom larger.
      geom.scrollHeight = 1050;
      controller.observe('content');
      expect(geom.scrollTop).toBe(450); // pinned to new bottom

      // 2. User hits Enter. Composer text clears (shrinks); composer-RO
      //    fires again with smaller height.
      geom.scrollHeight = 1000;
      controller.observe('content');

      // 3. User message added — the engine mounts the row, contentRO fires
      //    positive delta. Spring mode is now active.
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      // Spring should engage; sync-pin would land at 500 immediately.
      // Either way scrollTop must advance toward the new bottom across
      // frames.
      await advanceUntil(() => geom.scrollTop >= 500, 50);
      expect(controller.owner).toBe('following');

      // 4. Streaming chunks (3 in a row). The combined 600px chase runs
      // at the hard velocity cap (27px/frame), so it needs ~23 frames
      // plus the arrival tail — budget accordingly.
      for (let i = 0; i < 3; i++) {
        geom.scrollHeight += 200;
        geom.contentHeight += 200;
        ro.fire(contentEl, geom.contentHeight);
      }
      await advanceUntil(() => geom.scrollTop >= geom.scrollHeight - geom.clientHeight - 4, 90);
      expect(controller.owner).toBe('following');

      // 5. User wheels UP to read. Should escape.
      fireWheel(scrollEl, -50);
      const beforeWheel = geom.scrollTop;
      geom.scrollTop = beforeWheel - 100; // browser scrolled up
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // 6. More streaming chunks arrive while escaped. They must NOT
      //    pin.
      const afterEscape = geom.scrollTop;
      geom.scrollHeight += 200;
      geom.contentHeight += 200;
      ro.fire(contentEl, geom.contentHeight);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(afterEscape);
      expect(controller.owner).toBe('reading');

      // 7. User wheels DOWN to the bottom (re-stick).
      fireWheel(scrollEl, 200);
      // Land exactly at bottom.
      geom.scrollTop = geom.scrollHeight - geom.clientHeight;
      fireScroll(scrollEl);
      // Re-stick must fire.
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // 8. More streaming chunks after re-stick. They MUST pin. From a
      // standstill the 200px chase ramps up (×1.1/frame), hands off to
      // the 0.09·remaining envelope, then rides the 1.6px/frame floor
      // in — ~55 frames end to end.
      const beforeMoreStream = geom.scrollHeight;
      geom.scrollHeight += 200;
      geom.contentHeight += 200;
      ro.fire(contentEl, geom.contentHeight);
      await advanceUntil(
        () => geom.scrollTop >= geom.scrollHeight - geom.clientHeight - 4,
        75,
      );
      // Final assertion: streaming should follow.
      expect(geom.scrollTop).toBeGreaterThanOrEqual(beforeMoreStream - geom.clientHeight);
      expect(controller.owner).toBe('following');
    });

    it('separate wheel-down steps across native scrollend re-stick at bottom', async () => {
      // Two-step re-stick: user can't make it to bottom in one wheel.
      // Step 1 remains escaped. Step 2 records fresh down intent,
      // scrolls to bottom, and re-sticks. The native scrollend between
      // steps must not change either outcome.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Establish escape.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Step 1: wheel down by 100. Land 200px from bottom.
      fireWheel(scrollEl, 100);
      geom.scrollTop = 200;
      fireScroll(scrollEl);
      // Not at bottom yet; should stay escaped.
      expect(controller.owner).toBe('reading');

      // Scrollend fires after wheel scroll settles.
      fireScrollEnd(scrollEl);

      // Step 2: wheel down more. Land at bottom.
      fireWheel(scrollEl, 200);
      geom.scrollTop = 400;
      fireScroll(scrollEl);
      // Re-stick must fire.
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('native scrollend during spring chase mid-stream does not escape', async () => {
      // Spring writes scrollTop every rAF (60Hz). Some browsers may fire
      // scrollend between frames if the spring isn't writing fast
      // enough. The event is not observed by the controller and must
      // never escape.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Start a spring chase with a streaming chunk.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const mid = geom.scrollTop;
      expect(mid).toBeGreaterThan(400);
      expect(mid).toBeLessThan(800);
      expect(controller.owner).toBe('following');

      // Scrollend fires mid-spring. Must NOT escape.
      fireScrollEnd(scrollEl);
      await nextFrame();
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // Spring continues to land.
      await advanceUntil(() => geom.scrollTop === 800);
    });

    it('stale native scrollend from prior spring write does not affect immediate wheel-up escape', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // settle warm-up gate so spring path engages

      // Content grows during streaming. Spring begins chasing
      // target=500 (1100-600). One nextFrame advances the spring
      // tick — scrollTop lands mid-flight, distance > 4 epsilon
      // (otherwise safety-net repin wouldn't fire and the test
      // wouldn't isolate the bug).
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(500);
      expect(500 - midScrollTop).toBeGreaterThan(4);

      fireWheel(scrollEl, -100);
      expect(controller.owner).toBe('reading');

      fireScroll(scrollEl);

      fireScrollEnd(scrollEl);

      expect(geom.scrollTop).toBe(midScrollTop);

      geom.scrollTop = Math.max(0, midScrollTop - 100);
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);

      const scrollTopAfterEscape = geom.scrollTop;
      fireScrollEnd(scrollEl);
      await elapseInput(180);
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(scrollTopAfterEscape);
    });

    it('continuous wheel-up events (trackpad momentum) keep escape latched', async () => {
      // Trackpad momentum fires wheel events at high frequency. Each
      // upward wheel is an escape input. During this whole window,
      // escape must stay set.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Initial wheel sets escape.
      fireWheel(scrollEl, -10);
      geom.scrollTop = 390;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Simulate momentum: 10 more wheels at 16ms intervals (each one
      // moves up further by 5px).
      for (let i = 0; i < 10; i++) {
        fireWheel(scrollEl, -5);
        geom.scrollTop = Math.max(0, geom.scrollTop - 5);
        fireScroll(scrollEl);
      }

      expect(controller.owner).toBe('reading');

      // Streaming chunk arrives during momentum. Must NOT pin.
      const beforeChunk = geom.scrollTop;
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(beforeChunk);
    });

  });

  describe('returning to the bottom', () => {
    it('wheel-up + wait + wheel-down to absolute bottom re-sticks', async () => {
      // User wheels up, waits, then wheels down to the absolute bottom.
      // No momentum interference. Re-stick MUST fire from the fresh
      // down intent.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      await waitMs(200);

      // Fresh wheel-down to absolute bottom (scrollHeight - clientHeight = 400).
      fireWheel(scrollEl, 200);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('wheel-up + quick wheel-down with momentum overshoot still re-sticks at bottom', async () => {
      // The seq 371-374 dump pattern: leftover momentum from wheel-up
      // carries scrollTop UP after wheel-down records down intent.
      // Trajectory then reverses and reaches the bottom inside the
      // recent intent window. Re-stick MUST fire.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // User wheels DOWN from scrollTop=200.
      geom.scrollTop = 200;
      fireWheel(scrollEl, 100);

      // Residual momentum moves up before the new gesture takes effect.
      geom.scrollTop = 195;
      fireScroll(scrollEl);

      // Trajectory reverses, reaches absolute bottom (400 = max).
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('wheel-up + incremental wheel-downs re-stick at bottom', async () => {
      // User wheels down in multiple separate steps. The final wheel
      // reaches the bottom and MUST re-stick.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 50;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Step 1: small wheel-down, not enough to reach bottom.
      fireWheel(scrollEl, 100);
      geom.scrollTop = 150;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Step 2: another small wheel-down, still not bottom.
      fireWheel(scrollEl, 100);
      geom.scrollTop = 250;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Step 3: final wheel-down reaches absolute bottom.
      fireWheel(scrollEl, 200);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('jumpToBottom after escape + multiple in-flight scrolls clears all transient state', async () => {
      // User wheels up + several momentum scroll events, then clicks the
      // chip. The chip's jumpToBottom MUST clear EVERY transient flag so
      // subsequent streaming chunks pin correctly (via spring chase in
      // this describe block reports live content).
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Wheel up + 5 momentum scroll events going up.
      fireWheel(scrollEl, -50);
      for (let i = 0; i < 5; i++) {
        geom.scrollTop = Math.max(0, geom.scrollTop - 20);
        fireScroll(scrollEl);
      }
      expect(controller.owner).toBe('reading');

      // Chip click.
      controller.jumpToBottom();
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // Next streaming chunk arrives. The spring should chase to the
      // new bottom over the next several rAF ticks.
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);

      // Spring is mode='spring' inside this describe — wait for it to land.
      await advanceUntil(() => geom.scrollTop >= 500, 100);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('jumpToBottom + multiple streaming chunks all pin (no leaked block state)', async () => {
      // Cumulative variant: 5 streaming chunks after a chip click. Each
      // MUST pin (eventually, via spring) — proves no state leaks between chunks.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Escape, then chip click.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      controller.jumpToBottom();
      expect(controller.isSticky).toBe(true);

      // 5 streaming chunks. Each must pin to the new bottom (via spring).
      for (let i = 0; i < 5; i++) {
        geom.scrollHeight += 100;
        geom.contentHeight += 100;
        ro.fire(contentEl, geom.contentHeight);
        const expectedTop = geom.scrollHeight - geom.clientHeight;
        await advanceUntil(() => geom.scrollTop >= expectedTop, 100);
      }
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('pauseAutoScroll lease released during escape does not strand the user', async () => {
      // Companion pane layout changes can hold a leaseDuringSettle while the user is
      // escaped. The lease release MUST NOT silently re-pin the user
      // to the bottom and MUST NOT leak pauseDepth.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Establish escape.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Companion pane mounts: acquires lease, then releases after settle.
      const release = controller.pauseAutoScroll();
      release();

      // Escape must hold; scrollTop must not jump.
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(100);
    });

    it('overlapping pauseAutoScroll leases all release; pauseDepth returns to 0', async () => {
      // Multiple concurrent layout leases. Each must decrement
      // pauseDepth independently — none should leak.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Sticky, at bottom.
      expect(controller.isSticky).toBe(true);

      const r1 = controller.pauseAutoScroll();
      const r2 = controller.pauseAutoScroll();
      const r3 = controller.pauseAutoScroll();

      // While leased, contentRO positive delta MUST NOT pin (pauseDepth>0).
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      expect(geom.scrollTop).toBe(400); // unchanged

      // Release in arbitrary order. r3() re-pins via the lease-release
      // path (scrollTop = current target = 500).
      r2();
      r1();
      r3();
      expect(geom.scrollTop).toBe(500);

      // pauseDepth back to 0. Next chunk must pin (eventually, via spring).
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      await advanceUntil(() => geom.scrollTop >= 600, 100);
    });

    it('follows new output after switching away from a thread the reader scrolled up in', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      controller.beginRestore();
      controller.finishRestore('bottom');

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      expect(geom.scrollTop).toBe(500);
    });

    it('repeated wheel-up events without intervening scroll events still allow later re-stick', async () => {
      // Trackpad sends many wheel events at high frequency. Upward
      // inputs keep escape latched. A later down wheel to the bottom
      // must still re-stick.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Burst of wheel-up + scroll events going up (10 micro-deltas).
      for (let i = 0; i < 10; i++) {
        fireWheel(scrollEl, -5);
        geom.scrollTop = Math.max(0, geom.scrollTop - 5);
        fireScroll(scrollEl);
      }
      expect(controller.owner).toBe('reading');

      // Now wheel down all the way to bottom.
      fireWheel(scrollEl, 500);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('untagged scroll-event trajectory landing at distFromBottom=0 does not re-stick without recent down intent', async () => {
      // The rewritten intent model requires a current down input before
      // a bottom-landing scroll event can re-engage auto-follow. That
      // keeps layout/applyJump/clamp scrolls from silently clearing an
      // escaped reader.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Establish escape.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      await waitMs(200);

      const trajectory = [200, 250, 300, 350, 400];
      for (const top of trajectory) {
        geom.scrollTop = top;
        fireScroll(scrollEl);
      }

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('wheel-down at distFromBottom=0 + escaped re-sticks AND a subsequent streaming chunk pins', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Simulate the trapped state directly: happy-dom doesn't model the
      // scroll/contentRO ordering of the clamp. distFromBottom =
      // 1000 - 400 - 600 = 0.
      controller.stopFollowing();
      expect(controller.owner).toBe('reading');
      expect(geom.scrollTop).toBe(400);

      // Browser would refuse to scroll past max → no scroll event fires.
      // Re-stick MUST happen from the wheel handler.
      fireWheel(scrollEl, 100);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // Streaming chunk arrives — spring should chase to new bottom.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await advanceUntil(() => geom.scrollTop === 800);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('content shrink that clamps scrollTop DOWN to the bottom does NOT auto-re-stick (no scrolledDown trajectory)', async () => {
      // Adjacent invariant to bug #2: a content shrink moves scrollTop
      // DOWN to the new max. scrolledDown is false for any clamp event
      // (current scrollTop < previous), so willRestick=false even when
      // distFromBottomAtEvent=0. Layout-driven changes must not yank
      // an escaped reader to the bottom — only explicit user action
      // (wheel-at-boundary, chip click, etc.) re-engages.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Escape mid-thread, then scroll DOWN to within the visual band
      // but above the auto-follow epsilon so a future clamp at the
      // bottom has a baseline above the clamp value.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Move forward to scrollTop=395 (baseline=395, distance=5,
      // outside the 4px auto-follow epsilon — does NOT re-stick yet).
      geom.scrollTop = 395;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Content shrink: scrollHeight 1000 → 800. Browser clamps
      // scrollTop from 395 down to new max 200 (800 - 600). distance
      // is now 0 but scrolledDown = 200 > 395 = FALSE.
      geom.scrollHeight = 800;
      geom.contentHeight = 600;
      geom.scrollTop = 200;
      fireScroll(scrollEl);

      // No re-stick from the clamp alone. User stays escaped — to
      // re-engage, they must wheel down (handleWheel re-stick path).
      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('wheel-down at distFromBottom > 4 + escaped records down intent without immediate re-stick', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Escape with scrollTop well above the bottom.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 100; // distFromBottom = 1000 - 100 - 600 = 300
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // Wheel down, but still far from bottom. Re-stick MUST NOT fire
      // from the wheel handler alone — recent down intent is reserved
      // for the next scroll event to interpret.
      fireWheel(scrollEl, 50);
      expect(controller.owner).toBe('reading');
    });

    it('a down gesture re-sticks when its scroll lands at the bottom after the down-intent window', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      fireWheel(scrollEl, 300);
      await waitMs(300);

      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);
    });

    it('a landing starts following content that grows in the same task', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      fireWheel(scrollEl, 50);
      geom.scrollTop = 400;
      fireScroll(scrollEl);
      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      ro.fire(contentEl, 1100);
      expect(geom.scrollTop).toBe(400);

      expect(controller.isSticky).toBe(true);
      for (let i = 0; i < 120 && geom.scrollTop < 700; i += 1) await nextFrame();
      expect(geom.scrollTop).toBe(700);
    });

    it('an old down intent does not consent to an unrelated later landing at the bottom', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // The wheel's own scroll lands short of the bottom.
      fireWheel(scrollEl, 50);
      geom.scrollTop = 150;
      fireScroll(scrollEl);
      await nextFrameAfter(300);
      await waitMs(300);

      // A scroll with no input reaches the end later.
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('up input clears recent down intent before a bottom-landing scroll', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      fireWheel(scrollEl, 50);
      fireWheel(scrollEl, -10);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });

    it('up input immediately after landing leaves the bottom again', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      fireWheel(scrollEl, -50);
      geom.scrollTop = 100;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      fireWheel(scrollEl, 50);
      geom.scrollTop = 400;
      fireScroll(scrollEl);

      expect(controller.owner).toBe('following');
      fireWheel(scrollEl, -10);

      expect(controller.owner).toBe('reading');
      expect(controller.isSticky).toBe(false);
    });
  });

  describe('edge cases', () => {
    it('jumpToBottom called twice during warmup keeps the gate closed', async () => {
      // Idempotency: a second jumpToBottom before warm fires must not
      // accidentally satisfy the quiet timer or leave warm=true. The
      // user reason no longer re-arms warmup, but attach already did
      // and the controller must preserve that gate.
      const ro = getRO();
      ro.fire(contentEl, 800);

      controller.jumpToBottom();
      controller.jumpToBottom();

      // Still warming — positive delta sync-pins, doesn't spring.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      ro.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(600); // sync-pin landed at target

      // Confirm no spring rAF is in flight.
      const after = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(after);
    });

    it('detach + reattach resets warm state and re-arms the gate', async () => {
      // Symmetric with the "detach cancels spring" test: detach should
      // also reset warm, so a re-attach starts fresh in sync-pin mode
      // even if the previous session warmed long ago.
      const firstRo = getRO();
      firstRo.fire(contentEl, 800);
      await waitMs(150); // warm

      controller.detach();

      // Re-stub geometry on a fresh element pair so attach kicks a new
      // contentRO. Use the same scrollEl — happy-dom doesn't care.
      controller.attach(scrollEl, contentEl);
      const secondRo = getRO();
      expect(secondRo).not.toBe(firstRo);

      // First post-attach positive delta must sync-pin (we're warming
      // again from scratch), not spring.
      secondRo.fire(contentEl, 800); // initial fire on the new RO
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      secondRo.fire(contentEl, 1000);
      expect(geom.scrollTop).toBe(600);

      // No spring rAF; confirm scrollTop stable.
      const after = geom.scrollTop;
      for (let i = 0; i < 5; i++) await nextFrame();
      expect(geom.scrollTop).toBe(after);
    });

    it('negative delta mid-spring lets the spring converge on the new (lower) target', async () => {
      // Negative deltas (content shrinking — Streamdown removing a
      // typesetting placeholder, a row collapsing) change the moving
      // bottom without cancelling an in-flight spring. The spring's
      // tick branch is `if (diff !== 0)`, so it chases a lower target
      // with the same damping/stiffness/mass as it chases higher
      // targets. This test isolates the symmetric-down convergence
      // path: pick a shrink whose overshoot magnitude stays under the
      // SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX (50 px) so the
      // overshoot guard does NOT snap, leaving the spring as the sole
      // writer. The complementary "small negative delta" test below
      // checks the synchronous no-snap and the final convergence; this
      // one captures the intermediate frame to prove the spring walks
      // DOWN gradually across rAF ticks instead of arriving in one
      // step.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      // Kick spring then take ONE frame so it's still well in flight
      // (positive velocity, lastTargetChangedAt fresh) when the shrink
      // fires. Avoids the retain-window-expired branch where the spring
      // has already arrived and springToken === 0.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const beforeShrink = geom.scrollTop;
      expect(beforeShrink).toBeGreaterThan(400);
      expect(beforeShrink).toBeLessThan(800);

      // Shrink so the new target sits 40 px below beforeShrink — under
      // the 50 px threshold, so the overshoot guard does NOT snap.
      // Spring sees diff < 0 and damps `current` down toward target.
      const newTarget = beforeShrink - 40;
      const newScrollHeight = newTarget + 600;
      geom.scrollHeight = newScrollHeight;
      geom.contentHeight = newScrollHeight - 200;
      ro.fire(contentEl, geom.contentHeight);

      // Synchronous RO callback did not snap (threshold-gated guard).
      expect(geom.scrollTop).toBe(beforeShrink);

      // Continued damping converges on the new (lower) target. We
      // cannot assert an intermediate scrollTop strictly between
      // beforeShrink and newTarget on the next tick because the
      // spring's residual upward velocity from the kick produces a
      // would-be `next` greater than current — the browser clamps
      // scrollTop to scrollHeight - clientHeight = newTarget, so the
      // first post-shrink frame lands exactly at newTarget. The
      // bidirectional `if (diff !== 0)` branch is what allows velocity
      // to decay and the spring to settle there; the asymmetric
      // pre-fix branch (`if (current < target)`) skipped the velocity
      // update entirely and left the spring chasing forever.
      await advanceUntil(() => Math.abs(geom.scrollTop - newTarget) <= 1);
      expect(Math.abs(geom.scrollTop - newTarget)).toBeLessThanOrEqual(1);
    });

    it('small negative delta mid-spring (<50px overshoot) is absorbed by the symmetric spring', async () => {
      // The streaming jitter regression: parseIncompleteMarkdown
      // auto-closes a partial code fence between chunks, scrollHeight
      // transiently shrinks by a few pixels, then the next chunk
      // reopens it. Old behavior — the unconditional overshoot guard
      // snapped scrollTop downward inside the RO callback, and the
      // spring re-extended on the next tick — visible as per-chunk
      // up-down jitter. New behavior — overshoots below the threshold
      // fall through both guard clauses and are absorbed by the
      // symmetric spring (current > target damps toward target across
      // rAF ticks).
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      // Kick a small spring chase: target 500, spring starts at 400.
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(500);

      // Shrink so the new target is ~30 px below midScrollTop —
      // overshoot magnitude ≈ 30, comfortably under the 50 px
      // threshold.
      const newTarget = midScrollTop - 30;
      const newScrollHeight = newTarget + 600;
      geom.scrollHeight = newScrollHeight;
      geom.contentHeight = newScrollHeight - 200;
      ro.fire(contentEl, geom.contentHeight);

      // Critical assertion: scrollTop did NOT snap inside the RO
      // callback. The threshold-gated overshoot guard let the spring
      // be the single writer.
      expect(geom.scrollTop).toBe(midScrollTop);

      // The symmetric spring converges to the new (lower) target
      // across ticks.
      await advanceUntil(() => Math.abs(geom.scrollTop - newTarget) <= 1);
    });

    it('large negative delta mid-spring (>50px overshoot) still snaps instantly via threshold bypass', async () => {
      // The "negative delta mid-spring lets the spring converge" test
      // above asserts the post-snap value. This isolates the "snap
      // happens inside the RO callback" timing — the symmetric spring
      // would have taken many frames to converge from a 100+ px
      // overshoot, and the threshold bypasses that path because the
      // user would see the viewport drift down across many frames.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);

      // 100 px overshoot — well over threshold.
      const newTarget = midScrollTop - 100;
      const newScrollHeight = newTarget + 600;
      geom.scrollHeight = newScrollHeight;
      geom.contentHeight = newScrollHeight - 200;
      ro.fire(contentEl, geom.contentHeight);

      // Snapped inside the RO callback, before any further rAF.
      expect(geom.scrollTop).toBe(newTarget);
    });

    it('streamdown token-close-then-reopen pattern (~22px shrink mid-chunk) does not jump the viewport', async () => {
      // Reproduces the user-visible streaming bug: while streaming
      // chat text through the markdown renderer with
      // parseIncompleteMarkdown=true, an unclosed code fence is
      // auto-balanced (DOM transiently shrinks), then the next chunk
      // reopens it (DOM grows again). Pre-fix, the shrink's
      // unconditional overshoot guard snapped scrollTop downward
      // inside the RO callback; the spring was already mid-chase and
      // re-extended on the next tick — visible as per-chunk up-down
      // jitter on plain-text streams that contain partial markdown
      // tokens.
      //
      // For the bug to trigger, the spring must be near its target
      // when the shrink lands so scrollTop > new target (overshoot).
      // Streaming reproduces this naturally because the spring chases
      // each chunk's growth to within a pixel before the next one
      // arrives; we mirror it by advancing many frames after the
      // initial kick so the spring is close to converged.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Small chunk arrives. Smaller kick reaches near-target inside
      // the retain window: the spring is overdamped so it approaches
      // target exponentially and a 50 px chase settles in a handful
      // of frames (well under RETAIN_ANIMATION_DURATION_MS = 350 ms).
      // Use advanceUntil so the test is not coupled to specific
      // spring-tuning constants (damping/stiffness/mass).
      geom.scrollHeight = 1050;
      geom.contentHeight = 850;
      ro.fire(contentEl, 850); // target=450, spring starts at 400

      // Wait for the spring to reach near its target.
      await advanceUntil(() => geom.scrollTop >= 440);
      const beforeShrink = geom.scrollTop;
      expect(beforeShrink).toBeLessThanOrEqual(450);

      // parseIncompleteMarkdown closes an unclosed fence — content
      // shrinks by ~22 px (well below the 50 px threshold). Spring is
      // still chasing (springToken !== 0); new target ≈ beforeShrink
      // - 22, so scrollTop > target → overshoot magnitude ≈ 22.
      const shrinkPx = 22;
      geom.scrollHeight = 1050 - shrinkPx;
      geom.contentHeight = 850 - shrinkPx;
      ro.fire(contentEl, geom.contentHeight);

      // Bug regression: scrollTop must NOT snap inside the RO call.
      // Pre-fix the unconditional overshoot guard would have written
      // scrollTop to the new (lower) target before this line returned.
      expect(geom.scrollTop).toBe(beforeShrink);

      // The next chunk grows scrollHeight back; the spring is still
      // in flight (the carve-out's else branch bumped
      // lastTargetChangedAt on the suppressed negative write, keeping
      // the retain window alive across the shrink) and chases the new
      // (higher) target. The synchronous RO callback for the new
      // chunk does not cause another snap.
      geom.scrollHeight = 1070;
      geom.contentHeight = 870;
      ro.fire(contentEl, 870);
      expect(geom.scrollTop).toBe(beforeShrink);

      // Spring converges to the final target.
      await advanceUntil(() => Math.abs(geom.scrollTop - 470) <= 1);
    });

    it('animates toward the measured size when an estimate changes before the first frame', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      // +90 estimate-grow (mimics the engine provisionally placing a new
      // row at ESTIMATED_ROW_SIZE). Spring engages.
      geom.scrollHeight = 1090;
      geom.contentHeight = 890;
      ro.fire(contentEl, 890);
      // Spring not yet ticked — scrollTop unchanged inside the RO call.
      expect(geom.scrollTop).toBe(400);

      // Advance one frame so the spring runs its first tick and
      // scrollTop walks part of the way toward the estimate-target (490).
      await nextFrame();
      const midScrollTop = geom.scrollTop;
      expect(midScrollTop).toBeGreaterThan(400);
      expect(midScrollTop).toBeLessThan(490);

      // -56 correction within the same RO burst (the engine measured the
      // actual row size, totalSize -= 56). negativeWillPin would be
      // true; the spring carve-out must SUPPRESS the sync write.
      // Corrected target = 1034 - 600 = 434.
      geom.scrollHeight = 1034;
      geom.contentHeight = 834;
      ro.fire(contentEl, 834);

      // Critical assertion: scrollTop did NOT jump to the corrected
      // target inside the RO callback. The spring is the single
      // writer; its position is unchanged from the mid-chase value.
      expect(geom.scrollTop).toBe(midScrollTop);

      // Subsequent frames: the spring reads the new targetScrollTop()
      // (434) and walks scrollTop there over multiple ticks — visible
      // motion, not an instantaneous snap.
      await advanceUntil(() => geom.scrollTop === 434);
      expect(geom.scrollTop).toBe(434);
    });

    describe('content height oscillation during sentinel — browser auto-clamp', () => {
      // When contentEl oscillates (-Npx then +Npx from async
      // Streamdown typesetting), the browser auto-clamps scrollTop
      // during the low point (a native engine operation — not a
      // scrollTop write the controller could arbitrate). When
      // contentEl height restores, scrollTop
      // is stranded at the clamped position and the sentinel sees
      // diff > 0. Current behavior: the sentinel enters spring physics
      // and visibly chases back to the original target — a 105px
      // animation for zero net content change.
      //
      // Fix: track the target at sentinel entry. When the sentinel
      // tick sees diff > 0 but target === sentinelEntryTarget, the
      // oscillation returned to the same height — snap instantly
      // instead of spring-chasing. When target !== sentinelEntryTarget,
      // it's real content growth — spring-chase normally.

      it('content oscillation returning to sentinel entry target snaps instead of springing', async () => {
        setUiRenderTraceEnabled(true);
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Spring chases to target 500, arrives, enters sentinel.
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // target = 500
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame(); // past retain → sentinel
        // Advance well past the sentinel snap age guard (50ms) so the
        // oscillation snap is eligible. The trace showed ~180ms
        // between sentinel entry and the oscillation.
        while (mockNow < 500) await nextFrame();

        // Content oscillation: -105 then +105 (async typesetting).
        // The -105 makes browser auto-clamp scrollTop from 500 to 395.
        geom.scrollHeight = 995; // scrollHeight - 105
        geom.contentHeight = 795;
        geom.scrollTop = 395; // browser auto-clamp: max = 995-600 = 395
        ro.fire(contentEl, 795); // contentRO delta = -105

        // Grow back immediately.
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // contentRO delta = +105, target back to 500

        // Next sentinel tick should SNAP back to 500 (target ===
        // sentinel entry target), not start a spring chase.
        await nextFrame();

        // DESIRED: scrollTop snapped to 500 in one frame.
        expect(geom.scrollTop).toBe(500);
      });

      it('oscillation recovery snaps SYNCHRONOUSLY in the contentRO callback (no rAF gap)', async () => {
        // Regression: bug-report-20260615T182227Z. An above-viewport row
        // remeasure (an image user-message row remounted by windowing)
        // transiently dips contentEl, the browser auto-clamps scrollTop
        // during the dip, then the row regrows and strands scrollTop below
        // the restored bottom. The spring-tick oscillationSnap recovers it
        // — but rAF callbacks fire BEFORE ResizeObserver callbacks within a
        // frame (HTML "update the rendering"), so a snap reacting to the
        // regrow's RO delivery always lands one frame late, painting the
        // stranded position as a one-frame jump. Recovery must happen
        // synchronously inside the regrow's contentRO callback, before any
        // rAF tick.
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Spring chases to target 500, arrives, enters sentinel
        // (sentinelEntryTarget = 500).
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // target = 500
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame(); // past retain → sentinel

        // Dip: above-viewport row shrinks -37, browser auto-clamps
        // scrollTop 500 → 463 (max = 1063 - 600).
        geom.scrollHeight = 1063;
        geom.contentHeight = 863;
        geom.scrollTop = 463; // native clamp during the low point
        ro.fire(contentEl, 863); // contentRO delta = -37
        // The dip itself does not snap (target 463 ≠ sentinel entry 500);
        // the negative-delta carve-out leaves scrollTop at the clamp.
        expect(geom.scrollTop).toBe(463);

        // Regrow: row returns +37, total back to the pre-dip value, target
        // back to the sentinel entry (500), scrollTop still stranded at 463.
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // contentRO delta = +37

        // FIX: re-pinned to the bottom synchronously inside the ro.fire
        // above — asserted WITHOUT awaiting a frame. Without the fix
        // scrollTop is still 463 here and only the next spring tick (rAF)
        // would recover it.
        expect(geom.scrollTop).toBe(500);

        // And it stays put — no late spring-tick correction re-moves it.
        for (let i = 0; i < 5; i++) await nextFrame();
        expect(geom.scrollTop).toBe(500);
      });

      it('real content growth during sentinel still spring-chases normally', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900);
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame();

        // Real content growth: target moves to a NEW value (not
        // the sentinel entry value). Should spring-chase, not snap.
        geom.scrollHeight = 1200;
        geom.contentHeight = 1000;
        ro.fire(contentEl, 1000); // target = 600

        await nextFrame();
        // Spring should be interpolating, not snapping.
        expect(geom.scrollTop).toBeGreaterThan(500);
        expect(geom.scrollTop).toBeLessThan(600);

        await advanceUntil(() => geom.scrollTop === 600);
      });

      it('content oscillation to a DIFFERENT height spring-chases (not snap)', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900);
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame();

        // Oscillation that does NOT return to sentinel entry value:
        // target goes 500 → 400 → 520 (net +20px growth).
        geom.scrollHeight = 1000;
        geom.contentHeight = 800;
        geom.scrollTop = 400;
        ro.fire(contentEl, 800);
        geom.scrollHeight = 1120;
        geom.contentHeight = 920;
        ro.fire(contentEl, 920); // target = 520 ≠ sentinelEntry(500)

        // Should spring-chase to 520 (different target), not snap.
        await nextFrame();
        expect(geom.scrollTop).toBeGreaterThan(400);
        expect(geom.scrollTop).toBeLessThan(520);
        await advanceUntil(() => geom.scrollTop === 520);
      });

      it('estimate-correct pair during active chase still uses carve-out (no snap regression)', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Start a fresh spring chase (NOT in sentinel).
        geom.scrollHeight = 1400;
        geom.contentHeight = 1200;
        ro.fire(contentEl, 1200); // target = 800
        await nextFrame();
        const midChase = geom.scrollTop;
        expect(midChase).toBeGreaterThan(400);
        expect(midChase).toBeLessThan(800);

        // Estimate-correct pair mid-chase: +90 then -56.
        geom.scrollHeight = 1490;
        geom.contentHeight = 1290;
        ro.fire(contentEl, 1290); // +90 → target = 890

        geom.scrollHeight = 1434;
        geom.contentHeight = 1234;
        ro.fire(contentEl, 1234); // -56 → target = 834

        // The -56 should NOT sync-pin (carve-out suppresses it
        // because the spring is actively chasing, not in sentinel).
        expect(geom.scrollTop).toBe(midChase);

        // Spring should arrive at the corrected target.
        await advanceUntil(() => geom.scrollTop === 834);
      });
    });

    describe('pause lease released mid-glide — repin yields to the active chase', () => {
      // The recent-window prune runs inside a sub-frame pause lease
      // (acquire → mutate → restore → release within one flush), so a
      // spring gliding streamed growth never ticks while paused and is
      // still in flight at release. The release's repin used to write
      // the target directly, collapsing the glide's remaining distance
      // into an instant hop in front of the reader
      // (bug-report-20260801T214455Z). It must hand the trip to the
      // live-content path instead — the chase already owns it.
      it('does not write the remaining distance instantly; the chase lands it', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Start a chase toward a distant target.
        geom.scrollHeight = 1400;
        geom.contentHeight = 1200;
        ro.fire(contentEl, 1200); // target = 800
        await nextFrame();
        const midChase = geom.scrollTop;
        expect(midChase).toBeGreaterThan(400);
        expect(midChase).toBeLessThan(800);

        // Sub-frame lease: no frame elapses while paused, so the spring
        // survives to the release still mid-glide.
        const release = controller.pauseAutoScroll();
        release();
        expect(geom.scrollTop).toBe(midChase);

        // The chase continues from where it was and lands normally.
        await nextFrame();
        expect(geom.scrollTop).toBeGreaterThan(midChase);
        expect(geom.scrollTop).toBeLessThan(800);
        await advanceUntil(() => geom.scrollTop === 800);
      });
    });

    describe('head-splice compensation during sentinel — authored displacement glides', () => {
      // A tail-following activity-run clip (or the paged timeline)
      // advances its mount window when a row is appended: the incoming
      // head row's viewport position is held by a head-splice engine
      // compensation (scrollTop -= headDelta) with the TOTAL content
      // height — and so the bottom target — unchanged, and the growth
      // the splice hides is then owed a GLIDE back to the bottom
      // (ActivityRun.svelte's hold + markStructuralContentPending pair).
      // To the sentinel's baseline heuristic that displacement was
      // indistinguishable from a browser clamp after a dip-restore
      // (diff > 0, target === sentinel entry), so it snapped the new
      // row in instead of gliding — bug-report-20260801T213259Z
      // (think → bash inside a run clip). The provenance ledger is
      // what tells them apart now: the splice is an AUTHORED write, so
      // the guard finds no witnessed unexplained movement and glides;
      // a native clamp is unexplained by construction and still snaps.
      it('glides the splice remainder back to the bottom instead of snapping, then still snap-recovers a real oscillation', async () => {
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        // Arrive at 500 and enter the sentinel.
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900);
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame(); // past retain → sentinel

        // Head splice: a row dropped off the window head as another
        // appended — total height unchanged (target still 500), the
        // anchor-hold write displaces scrollTop 500 → 474.
        expect(compensate(controller, { kind: 'head-splice', delta: -26, target: 474 }).status).toBe('applied');
        expect(geom.scrollTop).toBe(474);

        // The stated growth glides in: intermediate frames interpolate
        // 474 → 500 rather than one instant oscillationSnap write.
        await nextFrame();
        expect(geom.scrollTop).toBeGreaterThan(474);
        expect(geom.scrollTop).toBeLessThan(500);
        await advanceUntil(() => geom.scrollTop === 500);

        // Transition coverage: re-arrival re-arms the sentinel baseline,
        // so a GENUINE dip-and-restore afterwards still snap-recovers
        // synchronously in the regrow's contentRO callback.
        for (let i = 0; i < 5; i++) await nextFrame(); // sentinel re-entry
        geom.scrollHeight = 995;
        geom.contentHeight = 795;
        geom.scrollTop = 395; // native clamp during the low point
        ro.fire(contentEl, 795); // dip −105
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // restore +105, target back to 500
        expect(geom.scrollTop).toBe(500); // snapped, no frame awaited
      });

      it('a compensation ratifying the clamped position does not launder the witnessed clamp', async () => {
        // The evidence is LATCHED per sentinel session, not read
        // point-in-time: an authored write landing between the clamp
        // and the restore (an engine compensation delivered during the
        // dip — its anchor redirect confirms the clamped position, so
        // the ledger then explains it) must not erase a strand the
        // recovery still owes a rescue.
        const ro = getRO();
        ro.fire(contentEl, 800);
        await waitMs(150);

        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // target = 500
        await advanceUntil(() => geom.scrollTop === 500);
        while (mockNow < 520) await nextFrame(); // past retain → sentinel

        // Dip + native clamp; a sentinel tick witnesses the unexplained
        // movement before anything authored touches scrollTop.
        geom.scrollHeight = 995;
        geom.contentHeight = 795;
        geom.scrollTop = 395;
        ro.fire(contentEl, 795); // dip −105
        await nextFrame();

        // An above-viewport remeasure delivers mid-dip; its anchor
        // redirect writes the clamped position back — an authored,
        // ledger-updating write at the exact strand value.
        expect(compensate(controller, { kind: 'remeasure-above', delta: -20, target: 375 }).status).toBe('applied');
        expect(geom.scrollTop).toBe(395);

        // Restore: the latched witness still licenses the synchronous
        // stranded-oscillation snap.
        geom.scrollHeight = 1100;
        geom.contentHeight = 900;
        ro.fire(contentEl, 900); // restore +105, target back to 500
        expect(geom.scrollTop).toBe(500);
      });
    });

    it('spring stays sentinel-alive during streaming when arrived past the retain window — negative deltas defer to the chase', async () => {
      // The inter-chunk dead-zone bug: spring arrives, 350ms pass with
      // no new content (async shiki load, parseIncompleteMarkdown
      // rebalance, slow model cadence), cancelSpring sets springToken=0.
      // In that window a negative contentRO delta sync-pins — a
      // user-visible instant snap mid-stream where the spring should
      // have smoothly chased. Code blocks exacerbate this because shiki
      // language loads are async and parseIncompleteMarkdown rebalances
      // create timing gaps > 350ms.
      //
      // Fix: when arrived but live content is still arriving, the
      // spring re-rAFs as a sentinel (springToken stays non-zero) so the
      // resolver's negative-delta carve-out remains engaged. The next
      // chunk's positive contentRO delta bumps lastTargetChangedAt and
      // the chase resumes.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      // Kick a spring chase: content grows, spring starts.
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900); // target = 500

      // Let the spring fully arrive AND advance mockNow past
      // RETAIN_ANIMATION_DURATION_MS (350ms). advanceUntil advances
      // mockNow by 16.67ms per frame; ~25 frames reaches 416ms.
      // lastTargetChangedAt was set when the positive contentRO fired
      // (mockNow=0 at that point), so mockNow > 350 means the retain
      // window has expired. The sentinel branch keeps the spring alive.
      await advanceUntil(() => geom.scrollTop === 500);
      // Ensure we're past the retain window.
      while (mockNow < 520) await nextFrame();

      // Widen the scroll range so the compensation target sits above the
      // current position without being clamped by the stub geometry
      // (maxTarget = scrollHeight - clientHeight).
      geom.scrollHeight = 1200;
      // contentHeight unchanged — no contentRO fire.

      // The engine compensates for an above-viewport row remeasure while
      // the model is between chunks. A compensation is an exact
      // coordinate shift (content already moved by the same delta), so
      // it applies verbatim — sentinel or not — and is NOT the snap the
      // sentinel exists to prevent.
      expect(compensate(controller, { kind: 'remeasure-above', delta: 10, target: 510 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(510);

      // The snap the sentinel DOES prevent: a small negative contentRO
      // delta (parseIncompleteMarkdown rebalance) must NOT sync-pin —
      // the carve-out defers to the live chase, which absorbs the
      // corrected target on its next tick.
      geom.scrollHeight = 1190;
      geom.contentHeight = 890;
      ro.fire(contentEl, 890); // target = 590, current=510, no overshoot
      expect(geom.scrollTop).toBe(510);

      // Next streaming chunk arrives — spring resumes chasing.
      geom.scrollHeight = 1300;
      geom.contentHeight = 1100;
      ro.fire(contentEl, 1100); // target = 700
      await advanceUntil(() => Math.abs(geom.scrollTop - 700) <= 1);
      expect(Math.abs(geom.scrollTop - 700)).toBeLessThanOrEqual(1);
    });

    it('spring sentinel cancels cleanly when live content goes inactive (turn ends)', async () => {
      // The sentinel must not keep the spring alive after the turn ends.
      // When liveContentActive() goes false, the next sentinel tick
      // sees wantsSpringNow=false, the retain window is expired, and the
      // standard cancel branch fires.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await advanceUntil(() => geom.scrollTop === 500);
      // Ensure past retain window so spring enters sentinel.
      while (mockNow < 520) await nextFrame();

      // Turn ends — mode flips to instant. The sentinel tick's next
      // arrival evaluation sees wantsSpringNow=false and takes the
      // cancel branch (springToken→0). Multiple frames because the
      // sentinel's pending rAF and nextFrame's rAF interleave — the
      // cancel may land one frame after the mode flip is visible.
      liveContent = false;
      for (let i = 0; i < 10; i++) await nextFrame();

      // With the sentinel cancelled (springToken=0), a negative
      // contentRO delta sync-pins instead of deferring to a chase — the
      // carve-out (resolver negativeWillPin, springActive branch) is the
      // one springActive-keyed behavior observable from here. Widen the
      // range so the target isn't clamped by the stub geometry.
      geom.scrollHeight = 1190;
      geom.contentHeight = 890;
      ro.fire(contentEl, 890); // target = 590, current=500, no overshoot
      expect(geom.scrollTop).toBe(590);
    });

    it('text selection mid-spring pauses scrollTop advancement', async () => {
      // The spring tick checks isSelectingInside() and re-rAFs without
      // advancing scrollTop when the user is dragging a selection
      // across the scroll element. This is the spring counterpart to
      // the scroll-handler escape-on-selection path: gestures the user
      // takes mid-stream must not be fought.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame(); // let spring run one tick
      const beforeSelect = geom.scrollTop;
      expect(beforeSelect).toBeGreaterThan(400);
      expect(beforeSelect).toBeLessThan(800);

      // Begin a selection drag inside scrollEl.
      document.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, buttons: 1, pointerType: 'mouse' }));
      const fakeRange = { commonAncestorContainer: scrollEl } as unknown as Range;
      vi.spyOn(window, 'getSelection').mockReturnValue({
        rangeCount: 1,
        getRangeAt: () => fakeRange,
      } as unknown as Selection);

      // Spring should be paused — additional frames don't advance scrollTop.
      for (let i = 0; i < 10; i++) await nextFrame();
      expect(geom.scrollTop).toBe(beforeSelect);

      // Release the selection: spring resumes and lands at target.
      document.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, buttons: 0, pointerType: 'mouse' }));
      vi.spyOn(window, 'getSelection').mockReturnValue(null);
      await advanceUntil(() => geom.scrollTop === 800);
    });

    it('re-stick after wheel-up escape re-arms the spring for subsequent streaming chunks', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150); // warm

      // User wheel-ups: spring stops, escape sets when the outer scroll moves.
      fireWheel(scrollEl, -50);
      geom.scrollTop = 200;
      fireScroll(scrollEl);
      expect(controller.owner).toBe('reading');

      // User scrolls BACK to the bottom (re-stick path).
      geom.scrollTop = 100; // intermediate
      fireScroll(scrollEl);
      fireWheel(scrollEl, 100);
      geom.scrollTop = 400; // right at bottom; distance=0
      fireScroll(scrollEl);
      expect(controller.owner).toBe('following');
      expect(controller.isSticky).toBe(true);

      // Next streaming chunk arrives — spring should engage again.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);

      // Confirm spring is interpolating, not sync-pinning.
      expect(geom.scrollTop).toBeLessThan(800);
      expect(geom.scrollTop).toBeGreaterThanOrEqual(400);
      await advanceUntil(() => geom.scrollTop === 800);
    });
  });

  describe('virtualizer corrections', () => {
    it('accounts for a shift and an index placement without recording either as reader travel', async () => {
      getRO().fire(contentEl, 800);
      await waitMs(150);
      const revision = controller.readerInputRevision;
      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      const handled = compensate(controller, { kind: 'remeasure-above', delta: 100, target: 500 });
      expect(handled.status).toBe('applied');
      expect(geom.scrollTop).toBe(500);
      fireScroll(scrollEl);
      expect(controller.readerInputRevision).toBe(revision);

      controller.virtualizerHost.applyScrollTarget(120);
      expect(geom.scrollTop).toBe(120);
      fireScroll(scrollEl);
      expect(controller.readerInputRevision).toBe(revision);
      expect(controller.owner).toBe('following');
    });

    it('applies a small compensation mid-chase; the chase continues from the shifted position', async () => {
      // Regression (2026-07-21, the background-completion jump): a
      // backgrounded task settles while the drain chase runs, growing
      // its collapsed tool row ABOVE the viewport. The compensation is
      // an exact coordinate shift — content already moved by the same
      // delta — so it must WRITE; the legacy decline left the content
      // shifted under a stationary viewport (the visible jump) and the
      // spring then re-chased the same distance. The spring re-reads
      // scrollTop each tick, so the applied shift leaves the remaining
      // gap unchanged and the glide continues seamlessly.
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Start a spring chase.
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      ro.fire(contentEl, 1200);
      await nextFrame();
      const springStart = geom.scrollTop;
      expect(springStart).toBeGreaterThan(400);
      expect(springStart).toBeLessThan(800);

      const handled = compensate(controller, { kind: 'remeasure-above', delta: 10, target: springStart + 10 });
      expect(handled.status).toBe('applied');
      expect(geom.scrollTop).toBe(springStart + 10);

      // The chase still completes.
      await advanceUntil(() => geom.scrollTop === 800);
    });

    it('redirects a pinned moves-away compensation to the bottom target', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(geom.scrollTop).toBe(400); // pinned at bottom (target 400)

      setUiRenderTraceEnabled(true);
      clearUiRenderTrace();
      // Above-viewport shrink compensation: the engine wants 300,
      // meaningfully above the pinned bottom.
      const handled = compensate(controller, { kind: 'remeasure-above', delta: -100, target: 300 });

      expect(handled.status).toBe('applied');
      expect(geom.scrollTop).toBe(400); // stayed at the bottom
      const writes = getUiRenderTraceRecords().filter((r) => r.label === 'scroll.write');
      expect(writes).toHaveLength(1);
      expect((writes[0].data as { caller: string; requested: number }).caller).toBe('engine.anchorRedirect');
      expect((writes[0].data as { caller: string; requested: number }).requested).toBe(400);
    });

    it('returns false when detached (nothing to write; the engine needs no re-sync)', () => {
      controller.detach();
      expect(compensate(controller, { kind: 'remeasure-above', delta: 100, target: 500 }).status).toBe('declined');
    });

    it('post-restore warm settle re-arms the anchor redirect (restore does not permanently disarm)', async () => {
      // Restore drops the controller to !warm, which routes every
      // compensation through the pass tier verbatim. Once the warm-up
      // settles, the engaged tiers must be back: a pinned moves-away
      // compensation redirects to the bottom target again instead of
      // passing verbatim (which would visibly lift a pinned viewport).
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      controller.beginRestore();
      controller.finishRestore('bottom');
      expect(controller.isWarm).toBe(false);

      // Settle the restore warm-up: fire RO once to start the quiet
      // timer, then wait it out.
      ro.fire(contentEl, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(geom.scrollTop).toBe(400); // pinned at bottom (target 400)

      expect(compensate(controller, { kind: 'remeasure-above', delta: -100, target: 300 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(400); // redirected — stayed at the bottom
    });

    it('sentinel + content-latch hold cover a wire-round gap — pinned moves-away compensation is redirected', async () => {
      // The historical "snap up, spring down" cycle: between wire rounds
      // (a tool round-trip, the end-of-turn drain) the pane stops
      // stamping lastLiveContentAt; the activity window holds it live
      // for LIVE_CONTENT_ACTIVE_HOLD_MS so the sentinel survives the
      // gap and springActive stays true. An engine compensation arriving
      // in the gap that would move a pinned viewport away from the
      // bottom is redirected — and because the resolver's redirect tier
      // outranks the verbatim apply, the no-displacement outcome holds
      // even if the sentinel has already died (the reason the
      // HOLD > RETAIN cross-file invariant could be retired). Uses the
      // REAL production window so this can't drift from MessageTimeline.
      let contentAdvancing = true;
      let lastContentAt = 0;
      controller.detach();
      controller = createUseStickToBottomController({
        liveContentActive: () => {
          if (contentAdvancing) lastContentAt = mockNow;
          return isLiveContentActive(mockNow, lastContentAt, LIVE_CONTENT_ACTIVE_HOLD_MS);
        },
      });
      controller.attach(scrollEl, contentEl);
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await advanceUntil(() => geom.scrollTop === 500); // pinned at bottom
      while (mockNow < 520) await nextFrame(); // retain expired → sentinel

      // Wire-round gap: content stops advancing, well within the hold.
      contentAdvancing = false;
      for (let i = 0; i < 5; i++) await nextFrame();

      // The latch-held sentinel is what keeps springActive true through
      // the gap: a small negative contentRO delta defers to the chase
      // (the carve-out) instead of sync-pinning (widen the range so the
      // target isn't clamped and there's no overshoot). With a broken
      // latch the sentinel cancels on its next tick and this would
      // sync-pin to 600.
      geom.scrollHeight = 1200;
      geom.contentHeight = 890;
      ro.fire(contentEl, 890); // target = 600, current=500, no overshoot
      expect(geom.scrollTop).toBe(500);
      geom.scrollHeight = 1100; // pinned again (bottomTarget back to 500)

      // The engine requests a stale anchor 60px above the pinned bottom.
      // Redirect outranks decline, so this holds with or without the
      // sentinel — it pins the no-displacement outcome itself.
      expect(compensate(controller, { kind: 'remeasure-above', delta: -60, target: 440 }).status).toBe('applied');
      expect(geom.scrollTop).toBe(500); // redirected to the bottom target
    });

  });

  describe("observe('live-content') during sentinel — pane structural nudges", () => {
    it("multiple observe('live-content') calls during sentinel do not cause visible scroll motion", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await advanceUntil(() => geom.scrollTop === 500);
      while (mockNow < 520) await nextFrame();

      // Sentinel running. scrollTop === target === 500.
      const scrollTopBefore = geom.scrollTop;
      for (let i = 0; i < 4; i++) {
        controller.observe('live-content');
        expect(geom.scrollTop).toBe(scrollTopBefore);
        await nextFrame();
        await nextFrame();
      }

      // scrollTop must not have moved — no content grew.
      expect(geom.scrollTop).toBe(scrollTopBefore);
    });

    it("observe('live-content') with scrollTop 1px below target bumps retain but does not restart spring", async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);
      await advanceUntil(() => geom.scrollTop === 500);
      while (mockNow < 520) await nextFrame();

      // Simulate sub-pixel rounding leaving scrollTop 1px short.
      geom.scrollTop = 499;
      fireScroll(scrollEl);
      controller.observe('live-content');

      expect(geom.scrollTop).toBe(499);

      // Should NOT start a visible spring animation for 1px.
      // The nudge bumps lastTargetChangedAt and calls
      // startSpringIfNeeded which returns (spring still in sentinel).
      await nextFrame();
      await nextFrame();
      // Spring sentinel absorbs the 1px and lands at 500.
      await advanceUntil(() => geom.scrollTop === 500);
    });

    it('does not keep writing when browser readback stays one pixel short of target', async () => {
      controller.detach();
      const writes: number[] = [];
      stubGeometry(scrollEl, contentEl, geom, {
        setScrollTop: (value, g) => {
          writes.push(value);
          const max = Math.max(0, g.scrollHeight - g.clientHeight);
          const clamped = Math.max(0, Math.min(value, max));
          g.scrollTop = clamped >= max ? Math.max(0, max - 1) : clamped;
        },
      });
      controller = createUseStickToBottomController({ liveContentActive: () => liveContent });
      controller.attach(scrollEl, contentEl);

      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);
      writes.length = 0;

      geom.scrollHeight = 1100;
      geom.contentHeight = 900;
      ro.fire(contentEl, 900);

      await advanceUntil(() => Math.abs(geom.scrollTop - 500) <= 1);
      while (mockNow < 520) await nextFrame();
      // The floor's last write (500, read back 499) and the settle it
      // triggers take a frame or two past the band; count after them.
      for (let i = 0; i < 3; i++) await nextFrame();

      const writesAfterSettling = writes.length;
      for (let i = 0; i < 20; i++) await nextFrame();

      expect(geom.scrollTop).toBe(499);
      expect(writes.length).toBe(writesAfterSettling);
    });

    it('delayed structural nudge does not snap a small corrected-target overshoot mid-spring', async () => {
      const ro = getRO();
      ro.fire(contentEl, 800);
      await waitMs(150);

      // Row identity changed at the tail (for example Read ->
      // read_group). The virtualizer first publishes the 90px estimate,
      // which starts a spring chase toward target 490.
      geom.scrollHeight = 1090;
      geom.contentHeight = 890;
      ro.fire(contentEl, 890);

      // Let the spring chase far enough that the later measured
      // correction leaves scrollTop slightly above the true target.
      // This is the exact case contentRO's small-overshoot threshold
      // is meant to damp instead of snapping.
      await advanceUntil(() => geom.scrollTop > 445);
      const beforeCorrection = geom.scrollTop;

      // The row measures at 40px. Corrected target = 1040 - 600 =
      // 440. contentRO must not snap the small overshoot; the spring
      // remains the single writer and will damp down naturally.
      geom.scrollHeight = 1040;
      geom.contentHeight = 840;
      ro.fire(contentEl, 840);
      expect(geom.scrollTop).toBe(beforeCorrection);
      expect(geom.scrollTop - 440).toBeGreaterThan(0);
      expect(geom.scrollTop - 440).toBeLessThan(50);

      // MessageTimeline's structural-change nudge runs after
      // tick+rAF. It must not bypass the contentRO overshoot policy
      // and instantly clamp the same small overshoot.
      controller.observe('live-content');
      expect(geom.scrollTop).toBe(beforeCorrection);

      await advanceUntil(() => Math.abs(geom.scrollTop - 440) <= 1);
    });
  });
});

// List samples carry row measurement evidence for the warm-up gate.
describe('createUseStickToBottomController — external content-geometry source', () => {
  let scrollEl: HTMLDivElement;
  let contentEl: HTMLDivElement;
  let geom: Geometry;
  let controller: UseStickToBottomController;
  let publish: ReturnType<typeof connectTestList>;
  let liveContent = false;
  // Tri-state for the quiet-context signal: undefined models a consumer
  // that passed no option; boolean models chat's
  // markdown-settled signal.
  let signal: boolean | undefined;

  /** Deliver one engine-sourced sample. Settle evidence defaults to
   * "window not yet fully measured" — the pre-settle shape. */
  function deliver(
    height: number,
    width = 800,
    settle: { windowMeasured: boolean; maxFirstMeasureCorrectionPx: number } = {
      windowMeasured: false,
      maxFirstMeasureCorrectionPx: 0,
    },
  ): void {
    publish({
      height,
      width,
      viewportHeight: geom.clientHeight - 200,
      windowMeasured: settle.windowMeasured,
      maxFirstMeasureCorrectionPx: settle.maxFirstMeasureCorrectionPx,
    });
  }

  beforeEach(() => {
    ({ scrollEl, contentEl, geom } = mountScroller());

    liveContent = false;
    signal = undefined;
    controller = createUseStickToBottomController({
      liveContentActive: () => liveContent,
      // Live-read like production: `signal === undefined` models the
      // option being absent (the getter itself returns undefined).
      get quietContextSignal() {
        const current = signal;
        return current === undefined ? undefined : () => current;
      },
    });
    publish = connectTestList(controller);
    controller.attach(scrollEl, 'virtualizer');
  });

  afterEach(() => {
    controller.detach();
    scrollEl.remove();
  });

  it('holds overlapping history corrections through live activity and releases back to streaming', () => {
    controller.skipWarmup();
    liveContent = true;
    deliver(800);
    const first = controller.beginContentReconciliation();
    const second = controller.beginContentReconciliation();
    first();
    first();
    geom.scrollHeight = 1200;
    deliver(1000);
    expect(geom.scrollTop).toBe(600);
    second();
    geom.scrollHeight = 1400;
    deliver(1200);
    expect(geom.scrollTop).toBe(600); // growth is once again a glide
  });

  it('history correction obeys reader escape and cannot survive detach', () => {
    controller.skipWarmup();
    deliver(800);
    const stale = controller.beginContentReconciliation();
    controller.stopFollowing();
    geom.scrollTop = 100;
    geom.scrollHeight = 1200;
    deliver(1000);
    expect(geom.scrollTop).toBe(100);
    controller.detach();
    controller.attach(scrollEl, 'virtualizer');
    controller.skipWarmup();
    controller.followReplacement();
    liveContent = true;
    deliver(1000);
    const current = controller.beginContentReconciliation();
    stale();
    geom.scrollHeight = 1400;
    deliver(1200);
    expect(geom.scrollTop).toBe(800);
    current();
    geom.scrollHeight = 1600;
    deliver(1400);
    expect(geom.scrollTop).toBe(800);
  });

  describe('source parity', () => {
    it('creates no contentEl ResizeObserver', () => {
      // The RO-backed default creates exactly one on attach; the external
      // source must create none — a second observer on the same element
      // would double-deliver every height change.
      expect(MockResizeObserver.instances.length).toBe(0);
    });

    it('first sample snaps scrollTop to target when sticky', () => {
      geom.scrollTop = 0;
      deliver(800);
      // target = scrollHeight - clientHeight = 400 (RO first-fire parity).
      expect(geom.scrollTop).toBe(400);
    });

    it('escape suppresses both the first-sample snap and delta sync-pins', () => {
      controller.stopFollowing();
      geom.scrollTop = 0;
      deliver(800);
      expect(geom.scrollTop).toBe(0);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      deliver(1000);
      expect(geom.scrollTop).toBe(0);
    });

    it('positive delta samples sync-pin to the new bottom', () => {
      deliver(800);
      expect(geom.scrollTop).toBe(400);
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      deliver(1000);
      expect(geom.scrollTop).toBe(600);
    });

    it('a width-only sample opens the width-reflow settle window', async () => {
      // During the settle window a negative delta is layout correction
      // and must sync-pin (contentRO.negativeDeltaReflow) even though a
      // spring chase is in flight — the reflow override on the
      // carve-out. If the width sample failed to open the window, the
      // carve-out would defer and scrollTop would stay mid-chase.
      liveContent = true;
      deliver(800);
      await waitMs(150); // warm via quiet timer (no signal option)
      expect(controller.isWarm).toBe(true);

      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      deliver(1200);
      await nextFrame();
      const midChase = geom.scrollTop;
      expect(midChase).toBeGreaterThan(400);
      expect(midChase).toBeLessThan(800);

      // Same height, new width → delta 0, reflow window opens.
      deliver(1200, 640);

      // Reflow shrink at the same width: sync-pin to the new bottom.
      geom.scrollHeight = 1390;
      geom.contentHeight = 1190;
      deliver(1190, 640); // delta -10, target 790 — above midChase
      expect(geom.scrollTop).toBe(790);
    });
  });

  describe('warm-up gate — settled fast-path', () => {
    it.each([
      ['reveals immediately on settle evidence when no quietContextSignal option exists', undefined, 0],
      ['reveals immediately on settle evidence once the typesetting signal is settled', true, 2],
    ] as const)('%s', (_name, signalValue, correctionPx) => {
      signal = signalValue;
      deliver(800); // first sample: window not yet measured
      expect(controller.isWarm).toBe(false);
      expect(controller.warmReason).toBeNull();
      deliver(800, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: correctionPx });
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('settled');
    });

    it('holds the gate while the typesetting signal is falsy, then reveals on notifyQuietContextSignalChanged', () => {
      // The priors-hit revisit where measurements settle BEFORE the
      // markdown-settled signal flips: settle evidence alone must not
      // reveal (a late typesetting wave could still land), but once the
      // signal confirms, the reveal is immediate — no quiet wait.
      signal = false;
      deliver(800);
      deliver(800, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: 0 });
      expect(controller.isWarm).toBe(false);
      signal = true;
      controller.notifyQuietContextSignalChanged();
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('settled');
    });

    it('large first-measure corrections never fast-path (cold estimate cascade)', async () => {
      // A cold mount's corrections are tens-to-hundreds of px; the fast
      // path must stay closed and the conservative quiet window must
      // decide, exactly as before V4.
      signal = true;
      deliver(800);
      deliver(1400, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: 240 });
      expect(controller.isWarm).toBe(false);
      // The quiet timer still closes the gate once the cascade goes
      // quiet (delta magnitude keeps the conservative QUIET_MS window).
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
    });

    it('windowMeasured=false evidence never fast-paths, even with zero corrections', () => {
      signal = true;
      deliver(800);
      deliver(900, 800, { windowMeasured: false, maxFirstMeasureCorrectionPx: 0 });
      expect(controller.isWarm).toBe(false);
    });

    it('armWarmup clears prior settle evidence', () => {
      // Thread switch re-arms the gate; the outgoing thread's settled
      // state must not leak into the incoming one through the
      // notifyQuietContextSignalChanged fast-path.
      signal = false;
      deliver(800);
      deliver(800, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: 0 });
      controller.armWarmup();
      signal = true;
      controller.notifyQuietContextSignalChanged();
      expect(controller.isWarm).toBe(false);
    });

    it('a later unmeasured-window sample revokes settle evidence before the signal flips', async () => {
      // Evidence is per-sample, not sticky. Measurements settled while
      // the typesetting signal was still falsy, then unmeasured rows
      // entered the window (restore scroll / load-older during warm-up).
      // The signal flipping afterwards must NOT fast-path off the stale
      // evidence — the geometry-gated quiet timer decides instead.
      signal = false;
      deliver(800, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: 0 });
      deliver(810, 800, { windowMeasured: false, maxFirstMeasureCorrectionPx: 0 });
      signal = true;
      controller.notifyQuietContextSignalChanged();
      expect(controller.isWarm).toBe(false);
      // The re-armed quiet window (conservative — the surface moved 10px,
      // past WARMUP_SETTLE_EPSILON_PX) still closes the gate on its own.
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
    });
  });

  // The fetch-path cold open, end to end at the controller. The
  // load-bearing fact this pins is that an EMPTY mount window is still a
  // geometry delivery — it arms the quiet timer and legitimately opens
  // the gate against nothing, ~QUIET_MS into a round trip that has not
  // returned yet. Under the RO-backed source that could not happen
  // (no contentEl mounted → no observer → no fire), which is why the
  // gate's own "arm the quiet timer only on evidence" rule reads as
  // sufficient and is not. The pane data layer's re-arm on initial-slice
  // application (PaneScrollController.armWarmup) is what closes it again
  // for the mount it exists for.
  describe('warm-up gate — cold-load re-arm', () => {
    it('re-arming as the slice lands hides the cascade and reveals once it quiets', async () => {
      controller.armWarmup();
      // The empty mount window (totalSize 0, nothing measured) opens the
      // gate while the slice is in flight.
      deliver(0, 800);
      expect(controller.isWarm).toBe(false);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('quiet');

      // Initial slice applied: the pane re-arms synchronously with the
      // item mutation, before the flush that mounts those rows.
      controller.armWarmup();
      expect(controller.isWarm).toBe(false);
      expect(controller.warmReason).toBeNull();

      // The estimate→measure cascade. Each step resets the conservative
      // quiet window, so the gate stays shut across the whole thing even
      // though the steps are spaced wider than SETTLED_QUIET_MS.
      deliver(4000, 800);
      await waitMs(60);
      expect(controller.isWarm).toBe(false);
      deliver(4600, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: 180 });
      await waitMs(60);
      expect(controller.isWarm).toBe(false);
      deliver(4740, 800, { windowMeasured: true, maxFirstMeasureCorrectionPx: 180 });
      expect(controller.isWarm).toBe(false);

      // Cascade quiet → one clean reveal.
      await waitMs(150);
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('quiet');
    });

    it('a second re-arm for the same pane re-closes an already-revealed gate', async () => {
      // Switch away and back, or a re-issued slice for the same pane:
      // the re-arm is idempotent in effect and total over call order —
      // it never leaves the gate open on the strength of a prior cycle.
      controller.armWarmup();
      deliver(0, 800);
      await waitMs(150);
      controller.armWarmup();
      deliver(4000, 800);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      controller.armWarmup();
      expect(controller.isWarm).toBe(false);
      deliver(0, 800);
      deliver(3000, 800);
      await waitMs(60);
      expect(controller.isWarm).toBe(false);
      await waitMs(100);
      expect(controller.isWarm).toBe(true);
    });

    it('the FAILSAFE_MS ceiling still bounds a re-armed gate', async () => {
      // A pathological surface that never goes quiet after the re-arm
      // must not stay hidden — the failsafe restarts with the re-arm and
      // is the upper bound on the whole hidden window.
      controller.armWarmup();
      deliver(0, 800);
      await waitMs(150);
      controller.armWarmup();
      signal = false;
      // Continuous deliveries: the quiet window never closes (and the
      // falsy typesetting signal disarms it outright).
      const interval = setInterval(() => deliver(4000 + Math.random(), 800), 20);
      try {
        await waitMs(2600);
      } finally {
        clearInterval(interval);
      }
      expect(controller.isWarm).toBe(true);
      expect(controller.warmReason).toBe('failsafe');
    });
  });

  // The read-free delivery path: a delivery whose sample carries a
  // stable content-box viewport height decides from the sample's
  // authoritative `content height - viewport height` geometry instead
  // of forced-layout reads. The lying-getter tests prove WHICH path ran
  // by making the two paths produce different targets. The read-counter
  // tests prove the decision-only deliveries (escaped) touch no DOM
  // geometry at all.
  describe('read-free content geometry', () => {
    function deliverWithViewport(height: number, viewportHeight: number): void {
      publish({
        height,
        width: 800,
        windowMeasured: false,
        maxFirstMeasureCorrectionPx: 0,
        viewportHeight,
      });
    }

    /** Redefine scrollEl's scrollHeight getter to report `lie` while the
     * stub's scrollTop clamp keeps using the true geom values. */
    function lieAboutScrollHeight(lie: number): void {
      Object.defineProperty(scrollEl, 'scrollHeight', {
        configurable: true,
        get: () => lie,
      });
    }

    function countGeometryReads(): () => number {
      let reads = 0;
      for (const prop of ['scrollHeight', 'clientHeight', 'scrollTop'] as const) {
        const real = () => geom[prop === 'scrollHeight' ? 'scrollHeight' : prop === 'clientHeight' ? 'clientHeight' : 'scrollTop'];
        Object.defineProperty(scrollEl, prop, {
          configurable: true,
          get: () => {
            reads++;
            return real();
          },
          ...(prop === 'scrollTop'
            ? {
                set: (v: number) => {
                  geom.scrollTop = Math.max(0, Math.min(v, geom.scrollHeight - geom.clientHeight));
                },
              }
            : {}),
        });
      }
      return () => reads;
    }

    function countLayoutRangeReads(): () => number {
      let reads = 0;
      for (const prop of ['scrollHeight', 'clientHeight'] as const) {
        Object.defineProperty(scrollEl, prop, {
          configurable: true,
          get: () => {
            reads++;
            return geom[prop];
          },
        });
      }
      return () => reads;
    }

    function countScrollTopAccesses(): { reads: () => number; writes: () => number } {
      let reads = 0;
      let writes = 0;
      Object.defineProperty(scrollEl, 'scrollTop', {
        configurable: true,
        get: () => {
          reads++;
          return geom.scrollTop;
        },
        set: (value: number) => {
          writes++;
          geom.scrollTop = Math.max(0, Math.min(value, geom.scrollHeight - geom.clientHeight));
        },
      });
      return { reads: () => reads, writes: () => writes };
    }

    it.each([false, true])('a down gesture samples the position and target together with tracing=%s', (tracing) => {
      deliverWithViewport(800, 400);
      controller.readAt(300);
      const accesses = countScrollTopAccesses();
      setUiRenderTraceEnabled(tracing);
      fireWheel(scrollEl, 100);
      expect(accesses.reads()).toBe(1);
      expect(accesses.writes()).toBe(0);
      expect(controller.owner).toBe('reading');
    });

    it.each([false, true])('a live nudge stays on the delivered target with tracing=%s', async (tracing) => {
      liveContent = true;
      deliverWithViewport(800, 400);
      controller.skipWarmup();
      geom.scrollHeight += 150;
      deliverWithViewport(950, 400);
      expect(controller.autoScrollInFlight()).toBe(true);

      // Layout has not published its next size. Inspection must leave the
      // target at 550 rather than replacing it with the stale DOM end.
      setUiRenderTraceEnabled(tracing);
      lieAboutScrollHeight(900);
      const reads = countLayoutRangeReads();
      controller.observe('live-content');
      expect(geom.scrollTop).toBe(400);
      expect(reads()).toBe(0);
      await nextFrame();
      await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(550);
    });

    it('stable viewport: the sync-pin target comes from sample geometry, not a layout read', () => {
      // The DOM has 200px of padding. clientHeight is the 600px padding
      // box while the virtualizer reports the 400px content box.
      deliverWithViewport(800, 400);
      expect(geom.scrollTop).toBe(400);
      // Content grows by 200. The true geometry (used by the scrollTop
      // clamp) moves to 1200, but the GETTER keeps reporting the stale
      // 1000: a real-read path would compute target 400 and go nowhere.
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      lieAboutScrollHeight(1000);
      deliverWithViewport(1000, 400);
      // The sample path computes 1000 - 400 = 600. The lie never mattered.
      expect(geom.scrollTop).toBe(600);
    });

    it('a real-read resync between deliveries cannot double-count the next delivery', () => {
      deliverWithViewport(800, 400);
      expect(geom.scrollTop).toBe(400);
      // Content shrinks by 92 and the browser clamps scrollTop DOWN,
      // firing a scroll event BEFORE the RO delivery for the same
      // shrink arrives. The resync sees post-shrink DOM.
      geom.scrollHeight = 908;
      geom.contentHeight = 708;
      geom.scrollTop = 308;
      scrollEl.dispatchEvent(new Event('scroll'));
      deliverWithViewport(708, 400);
      // Delta arithmetic double-counted this: the resync rebased the
      // cached target to 308 (post-shrink DOM), then the delivery's
      // -92 applied AGAIN -> target 216, resting the pane 92px short
      // (2026-08-26, the subagent digest 8px short of bottom).
      // Absolute sample geometry computes 708 - 400 = 308 exactly.
      expect(geom.scrollTop).toBe(308);
    });

    it('a padding-only composer resize cannot corrupt the next content target', () => {
      deliverWithViewport(800, 400);

      // In production the composer becomes 102px taller. Its
      // clearance is scrollEl padding, so DOM clientHeight stays fixed,
      // scrollHeight grows, and the virtualizer's content-box viewport
      // shrinks. The content height itself does not move.
      geom.scrollHeight = 1102;
      controller.observe('composer-geometry');
      expect(geom.scrollTop).toBe(502);
      deliverWithViewport(800, 298);

      // The next streamed row grows 38px. The target must advance from
      // 502 to 540. A stale pre-composer offset instead computes 438,
      // fires contentRO.overshoot, and visibly jumps backward before the
      // spring reads the real DOM target and chases forward again.
      geom.scrollHeight = 1140;
      geom.contentHeight = 838;
      deliverWithViewport(838, 298);
      expect(geom.scrollTop).toBe(540);
    });

    it('a viewport that shrinks under a pinned reader re-pins to the new bottom', () => {
      deliverWithViewport(800, 400);
      expect(geom.scrollTop).toBe(400);
      // The soft keyboard takes 300px of the layout viewport: the padding
      // box shrinks, scrollHeight is unchanged, and the browser leaves
      // scrollTop where it was — so the last 300px of the tail sits
      // under the new bottom edge (the phone composer, 2026-09-04).
      geom.clientHeight = 300;
      deliverWithViewport(800, 100);
      expect(geom.scrollTop).toBe(700);
      expect(controller.owner).toBe('following');
    });

    it('a viewport that shrinks under an escaped reader leaves the reader alone', () => {
      deliverWithViewport(800, 400);
      controller.stopFollowing();
      geom.clientHeight = 300;
      deliverWithViewport(800, 100);
      expect(geom.scrollTop).toBe(400);
    });

    it.each([30, 60, 120, 165, 220, 240])('viewport deliveries preserve a send glide at %sHz, even after its append window expires', async (hz) => {
      deliverWithViewport(800, 400);
      controller.skipWarmup();
      controller.markStructuralContentPending();
      geom.contentHeight = 1072;
      geom.scrollHeight = 1272;
      deliverWithViewport(1072, 400);
      await nextFrameAfter(1000 / hz);
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(672);

      // The viewport signal can arrive after the 250ms structural mark.
      // An in-flight glide remains the owner independently of that clock.
      mockNow += 251;
      const before = geom.scrollTop;
      geom.scrollHeight += 205;
      deliverWithViewport(1072, 195);
      expect(geom.scrollTop).toBe(before);
      // The other announcer of exactly the same viewport change agrees.
      controller.observe('composer-geometry');
      expect(geom.scrollTop).toBe(before);
      await nextFrameAfter(1000 / hz);
      expect(geom.scrollTop).toBeGreaterThanOrEqual(before);
      expect(geom.scrollTop - before).toBeLessThanOrEqual(27);
      expect(geom.scrollTop).toBeLessThan(877);
    });

    it('keeps sample geometry current across escaped grow, shrink, and repeated resize transitions', () => {
      deliverWithViewport(800, 400);
      controller.stopFollowing();

      // Grow while escaped. The observation must not move the reader,
      // but its zero-content-delta viewport sample must still refresh the
      // cached scroll position used by later read-free deliveries.
      geom.scrollHeight = 1102;
      controller.observe('composer-geometry');
      deliverWithViewport(800, 298);
      geom.scrollHeight = 1140;
      geom.contentHeight = 838;
      deliverWithViewport(838, 298);
      expect(geom.scrollTop).toBe(400);

      // Re-enter bottom follow, then shrink back to the baseline padding.
      // The next content delivery advances from the new target, not either
      // of the two older viewport sizes.
      controller.jumpToBottom();
      expect(geom.scrollTop).toBe(540);
      geom.scrollHeight = 1038;
      controller.observe('composer-geometry');
      expect(geom.scrollTop).toBe(438);
      deliverWithViewport(838, 400);
      geom.scrollHeight = 1058;
      geom.contentHeight = 858;
      deliverWithViewport(858, 400);
      expect(geom.scrollTop).toBe(458);

      // A second growth transition is independent of the first cycle.
      geom.scrollHeight = 1079;
      controller.observe('composer-geometry');
      expect(geom.scrollTop).toBe(479);
      deliverWithViewport(858, 379);
      geom.scrollHeight = 1088;
      geom.contentHeight = 867;
      deliverWithViewport(867, 379);
      expect(geom.scrollTop).toBe(488);
    });

    it('escaped + stable viewport: a delta delivery reads no geometry at all', () => {
      deliverWithViewport(800, 400);
      controller.stopFollowing();
      const reads = countGeometryReads();
      geom.scrollHeight = 1200;
      geom.contentHeight = 1000;
      deliverWithViewport(1000, 400);
      expect(reads()).toBe(0);
      expect(geom.scrollTop).toBe(400);
    });

    it('does not reread layout range on each external-geometry spring frame', async () => {
      liveContent = true;
      deliverWithViewport(800, 400);
      await waitMs(150);
      expect(controller.isWarm).toBe(true);

      const layoutReads = countLayoutRangeReads();
      const scrollTopAccesses = countScrollTopAccesses();
      geom.scrollHeight = 1400;
      geom.contentHeight = 1200;
      deliverWithViewport(1200, 400);
      expect(layoutReads()).toBe(0);

      for (let frame = 0; frame < 6; frame++) await nextFrame();
      expect(geom.scrollTop).toBeGreaterThan(400);
      expect(geom.scrollTop).toBeLessThan(800);
      expect(layoutReads()).toBe(0);
      // Each frame performs one pre-write guard read + one post-write readback, with 0 layout reads.
      expect(scrollTopAccesses.reads()).toBe(scrollTopAccesses.writes() * 2);
    });

    it('cache synced while floored (content shorter than viewport) stays on real reads', () => {
      // Rebuild short geometry: content 300 + 200 padding = 500, floored
      // to clientHeight 600 by the browser. A cache synced here cannot
      // know how far below the viewport content really sits.
      controller.detach();
      geom = { scrollHeight: 600, clientHeight: 600, scrollTop: 0, contentHeight: 300 };
      stubGeometry(scrollEl, contentEl, geom);
      controller.attach(scrollEl, 'virtualizer');
      deliverWithViewport(300, 400);
      expect(geom.scrollTop).toBe(0);
      controller.stopFollowing();
      const reads = countGeometryReads();
      geom.scrollHeight = 900;
      geom.contentHeight = 700;
      deliverWithViewport(700, 400);
      // The floored guard forced the real-read fallback (contrast with
      // the escaped read-free case above).
      expect(reads()).toBeGreaterThan(0);
    });
  });
});

// An activity run attaches a SECOND controller to its own clip while the
// timeline's instance owns the pane. Nothing in the factory is element-global,
// but "nothing is global" is exactly the kind of property that decays
// silently, so the isolation is pinned rather than assumed.
describe('createUseStickToBottomController — two instances', () => {
  let outerScroll: HTMLDivElement;
  let outerContent: HTMLDivElement;
  let innerScroll: HTMLDivElement;
  let innerContent: HTMLDivElement;
  let outerGeom: Geometry;
  let innerGeom: Geometry;
  let outer: UseStickToBottomController;
  let inner: UseStickToBottomController;

  beforeEach(() => {
    outerScroll = document.createElement('div');
    outerContent = document.createElement('div');
    outerScroll.appendChild(outerContent);
    document.body.appendChild(outerScroll);
    // The run's clip lives INSIDE the timeline's content, as it does in the
    // DOM: an inner gesture's target is an outer descendant.
    innerScroll = document.createElement('div');
    innerContent = document.createElement('div');
    innerScroll.appendChild(innerContent);
    outerContent.appendChild(innerScroll);

    outerGeom = { scrollHeight: 2000, clientHeight: 600, scrollTop: 1400, contentHeight: 1800 };
    innerGeom = { scrollHeight: 900, clientHeight: 300, scrollTop: 600, contentHeight: 900 };
    stubGeometry(outerScroll, outerContent, outerGeom);
    stubGeometry(innerScroll, innerContent, innerGeom);

    outer = createUseStickToBottomController();
    inner = createUseStickToBottomController();
    outer.attach(outerScroll, outerContent);
    inner.attach(innerScroll, innerContent);
  });

  afterEach(() => {
    inner.detach();
    outer.detach();
    outerScroll.remove();
  });

  /** The RO the nth-created controller built, in attach order. */
  function ro(index: number): MockResizeObserver {
    const found = MockResizeObserver.instances[index];
    if (!found) throw new Error(`no ResizeObserver at ${index}`);
    return found;
  }

  it('pins its own element and writes nothing to the other', () => {
    innerGeom.scrollTop = 0;
    outerGeom.scrollTop = 0;

    // Inner content grew: the inner instance follows it.
    ro(1).fire(innerContent, 900);

    expect(innerGeom.scrollTop).toBe(900 - 300);
    // The outer element never moved — the run streaming inside its cap is
    // the whole reason the prose above it stays put.
    expect(outerGeom.scrollTop).toBe(0);
  });

  it('keeps escape state per instance', () => {
    inner.stopFollowing();

    expect(inner.owner).toBe('reading');
    expect(outer.owner).toBe('following');

    // And the escaped inner instance stops following while the outer one,
    // untouched, still pins its own growth.
    innerGeom.scrollTop = 0;
    outerGeom.scrollTop = 0;
    ro(1).fire(innerContent, 900);
    expect(innerGeom.scrollTop).toBe(0);
    ro(0).fire(outerContent, 1800);
    expect(outerGeom.scrollTop).toBe(2000 - 600);
  });

  it('detaching one leaves the other working', () => {
    inner.detach();
    outerGeom.scrollTop = 0;

    ro(0).fire(outerContent, 1800);

    expect(outerGeom.scrollTop).toBe(2000 - 600);
  });
});

describe('createUseStickToBottomController — write-refusal diagnostics wiring', () => {
  // Controller-level pin for the spring's write-refusal guard
  // (spring.ts, bug-report-20260818T003129Z): the controller's
  // reportWriteRefusal dep must attach element diagnostics (computed
  // overflow, connectedness, surface id) to the trace record — those
  // are exactly the discriminating facts the original capture lacked —
  // and the heal must arrive as bounded per-frame motion, never a
  // teleport. The kinematic contract itself is pinned in spring.test.ts.
  let scrollEl: HTMLDivElement;
  let contentEl: HTMLDivElement;
  let geom: Geometry;
  let controller: UseStickToBottomController;
  let refusing = true;

  beforeEach(() => {
    setUiRenderTraceEnabled(true);
    scrollEl = document.createElement('div');
    scrollEl.dataset.testid = 'wedged-clip';
    contentEl = document.createElement('div');
    scrollEl.appendChild(contentEl);
    document.body.appendChild(scrollEl);

    refusing = true;
    geom = { scrollHeight: 1500, clientHeight: 600, scrollTop: 0, contentHeight: 1400 };
    stubGeometry(scrollEl, contentEl, geom, {
      // The wedged non-scroll-container: writes are swallowed whole
      // while geometry stays real. Flipping `refusing` restores the
      // engine's normal clamped-store behavior (the heal).
      setScrollTop: (value, g) => {
        if (refusing) return;
        g.scrollTop = Math.max(0, Math.min(value, g.scrollHeight - g.clientHeight));
      },
    });

    controller = createUseStickToBottomController({ liveContentActive: () => true });
    controller.attach(scrollEl, contentEl);
    controller.skipWarmup();
  });

  afterEach(() => {
    controller.detach();
    scrollEl.remove();
  });

  function refusalRecords(phase: string): Record<string, unknown>[] {
    return getUiRenderTraceRecords()
      .filter((r) => r.label === 'scroll.writeRefusal')
      .map((r) => r.data as Record<string, unknown>)
      .filter((d) => d.phase === phase);
  }

  it('latch carries element diagnostics; heal glides bounded per-frame motion', async () => {
    controller.observe('live-content'); // starts the chase toward 900

    for (let i = 0; i < 30; i++) await nextFrame();

    const latched = refusalRecords('latched');
    expect(latched).toHaveLength(1);
    expect(latched[0].surface).toBe('wedged-clip');
    expect(latched[0].connected).toBe(true);
    // The diagnostic reads must come from a live getComputedStyle, not
    // the catch fallback — 'unreadable' here means the capture is dead
    // exactly when the wedge recurs.
    expect(latched[0].overflowY).not.toBe('unreadable');
    expect(typeof latched[0].overflowY).toBe('string');
    expect(typeof latched[0].scrollBehavior).toBe('string');
    expect(typeof latched[0].display).toBe('string');
    expect(typeof latched[0].position).toBe('string');
    expect(latched[0].scrollTop).toBe(0);
    expect(latched[0].scrollHeight).toBe(1500);
    expect(latched[0].clientHeight).toBe(600);
    expect(geom.scrollTop).toBe(0);

    // Re-anchoring bounds every wedge-era write to one velocity-capped
    // step from the element's true position (the sampled spring-tick
    // trace records a subset of them).
    const wedgeWrites = getUiRenderTraceRecords()
      .filter((r) => r.label === 'scroll.write')
      .map((r) => r.data as { requested: number });
    expect(wedgeWrites.length).toBeGreaterThan(0);
    for (const w of wedgeWrites) {
      expect(w.requested).toBeLessThanOrEqual(28);
    }

    // Element becomes a scroll container again.
    refusing = false;
    let maxMove = 0;
    for (let i = 0; i < 90; i++) {
      const before = geom.scrollTop;
      await nextFrame();
      maxMove = Math.max(maxMove, geom.scrollTop - before);
    }

    // The heal is a bounded glide from the element's true position —
    // never the pre-guard full-target teleport (900px in one frame).
    expect(maxMove).toBeLessThanOrEqual(28);
    expect(geom.scrollTop).toBeGreaterThan(850);
    const healed = refusalRecords('healed');
    expect(healed).toHaveLength(1);
    expect(healed[0].surface).toBe('wedged-clip');
    expect(healed[0].wedgeMs as number).toBeGreaterThan(0);
  });

  describe('frontend-errors diagnostics', () => {
    // Asserts through the REAL capture pipeline (dedupe → serialize →
    // batch → binding mock) — see test/helpers/diagnostics.ts for why a
    // spy on reportFrontendDiagnostic would prove too little.
    const diagnostics = installDiagnosticsCapture();

    const LATCHED_MARK = 'refusing scrollTop writes';
    const HEALED_MARK = 'write-refusing element healed';

    async function wedgeEpisode(): Promise<void> {
      refusing = true;
      // Grow content so a fresh chase target exists beyond the current
      // position, then nudge the controller the way streaming does.
      geom.scrollHeight += 900;
      geom.contentHeight += 900;
      controller.observe('live-content');
      for (let i = 0; i < 30; i++) await nextFrame(); // latch
      refusing = false;
      for (let i = 0; i < 150; i++) await nextFrame(); // heal + glide out
    }

    it('rate-limits to the first latch per window plus its matching bookend', async () => {
      await wedgeEpisode();
      let records = await diagnostics.all();
      expect(records.filter((r) => r.message.includes(LATCHED_MARK))).toHaveLength(1);
      expect(records.filter((r) => r.message.includes(HEALED_MARK))).toHaveLength(1);
      const first = records.find((r) => r.message.includes(LATCHED_MARK))!;
      // Constant message; every variable rides in detail.
      expect(first.message).not.toContain('wedged-clip');
      expect(first.detail).toContain('surface wedged-clip');
      expect(first.detail).toContain('overflow-y');
      expect(first.detail).toContain('behavior');
      // The paired console.warn carries the same facts — the only
      // surviving evidence in a non-loopback session.
      expect(diagnostics.warnings().some((w) => w.includes(LATCHED_MARK))).toBe(true);

      // Second episode inside the 10s cooldown: latch suppressed, and
      // its heal files no orphan bookend (the pairing flag belongs to
      // the DIAGNOSED latch — the cooldown must not touch it).
      await wedgeEpisode();
      records = await diagnostics.all();
      expect(records.filter((r) => r.message.includes(LATCHED_MARK))).toHaveLength(1);
      expect(records.filter((r) => r.message.includes(HEALED_MARK))).toHaveLength(1);

      // Past the cooldown, a new episode files again — with the SAME
      // constant message (the dedupe key).
      await nextFrameAfter(10_001);
      await wedgeEpisode();
      records = await diagnostics.all();
      const latchedMsgs = records
        .filter((r) => r.message.includes(LATCHED_MARK))
        .map((r) => r.message);
      expect(latchedMsgs).toHaveLength(2);
      expect(latchedMsgs[0]).toBe(latchedMsgs[1]);
      expect(records.filter((r) => r.message.includes(HEALED_MARK))).toHaveLength(2);
    });
  });

  describe('audit regressions — zero-layout escaped input, short-thread touch/key, sub-pixel overflow', () => {
    it('already-escaped upward wheel and touchmove perform zero synchronous DOM layout reads', () => {
      const el = document.createElement('div');
      const content = document.createElement('div');
      el.appendChild(content);
      document.body.appendChild(el);

      let topVal = 400;
      let scrollH = 1000;
      let clientH = 600;
      let reads = { scrollTop: 0, scrollHeight: 0, clientHeight: 0 };
      Object.defineProperty(el, 'scrollTop', {
        configurable: true,
        get: () => { reads.scrollTop += 1; return topVal; },
        set: (v: number) => { topVal = v; },
      });
      Object.defineProperty(el, 'scrollHeight', {
        configurable: true,
        get: () => { reads.scrollHeight += 1; return scrollH; },
      });
      Object.defineProperty(el, 'clientHeight', {
        configurable: true,
        get: () => { reads.clientHeight += 1; return clientH; },
      });

      const ctrl = createUseStickToBottomController();
      const publish = connectTestList(ctrl);
      ctrl.attach(el, 'virtualizer');
      ctrl.jumpToBottom();
      publish({
        height: 1000,
        width: 400,
        viewportHeight: 600,
        windowMeasured: true,
        maxFirstMeasureCorrectionPx: 0,
      });

      // Escape upward and commit a scroll away from bottom so the scroller is
      // escaped and far from the bottom clamp.
      fireWheel(content, -40);
      topVal = 150;
      fireScroll(el);
      expect(ctrl.owner).toBe('reading');

      // Reset read counters: subsequent upward wheel and touchmove events
      // while already escaped away from bottom must trigger 0 layout reads.
      reads = { scrollTop: 0, scrollHeight: 0, clientHeight: 0 };
      for (let i = 0; i < 10; i++) {
        fireWheel(content, -20);
      }
      const fireTouch = (type: string, clientY: number) => {
        const ev = new Event(type, { bubbles: true, cancelable: true }) as TouchEvent;
        Object.defineProperty(ev, 'touches', { value: [{ clientX: 50, clientY }] });
        content.dispatchEvent(ev);
      };
      fireTouch('touchstart', 100);
      for (let i = 1; i <= 10; i++) {
        fireTouch('touchmove', 100 + i * 10);
      }
      fireTouch('touchend', 200);

      expect(reads).toEqual({ scrollTop: 0, scrollHeight: 0, clientHeight: 0 });
      ctrl.detach();
      el.remove();
    });

    it('uses the same CSSOM range to reveal and size the thumb on a fractional viewport', () => {
      const el = document.createElement('div');
      const content = el.appendChild(document.createElement('div'));
      document.body.appendChild(el);
      const g: Geometry = { scrollTop: 0, scrollHeight: 501, clientHeight: 500, contentHeight: 501 };
      stubGeometry(el, content, g);
      const ctrl = createUseStickToBottomController();
      const publish = connectTestList(ctrl);
      ctrl.attach(el, 'virtualizer');
      const geometry = ctrl.overlayScrollbarControl.geometry;
      const sample = { width: 400, viewportHeight: 499.75, windowMeasured: true, maxFirstMeasureCorrectionPx: 0 };
      publish({ ...sample, height: 501.25 });
      expect(geometry.scrollable).toBe(false); // 1.5 layout pixels, one scrollable pixel
      g.scrollHeight = 502;
      publish({ ...sample, height: 501.75 });
      expect(geometry.scrollable).toBe(true);
      ctrl.detach();
      el.remove();
    });

    it('sub-pixel fractional external geometry (<= 1px overflow) does not escape follow on wheel, touch, or key', () => {
      const el = document.createElement('div');
      const content = document.createElement('div');
      el.appendChild(content);
      document.body.appendChild(el);
      const g: Geometry = { scrollTop: 0, scrollHeight: 500, clientHeight: 500, contentHeight: 500 };
      stubGeometry(el, content, g);

      const ctrl = createUseStickToBottomController();
      const publish = connectTestList(ctrl);
      ctrl.attach(el, 'virtualizer');
      ctrl.jumpToBottom();
      // Sub-pixel DPR measurement: 500.4px content in a 500px viewport rounds
      // to CSSOM maxScroll === 0 and must not be treated as scrollable.
      publish({
        height: 500.4,
        width: 400,
        viewportHeight: 500,
        windowMeasured: true,
        maxFirstMeasureCorrectionPx: 0,
      });

      fireWheel(content, -30);
      expect(ctrl.owner, 'wheel up on sub-pixel non-scrollable viewport').toBe('following');

      const fireTouch = (type: string, clientY: number) => {
        const ev = new Event(type, { bubbles: true, cancelable: true }) as TouchEvent;
        Object.defineProperty(ev, 'touches', { value: [{ clientX: 50, clientY }] });
        content.dispatchEvent(ev);
      };
      fireTouch('touchstart', 100);
      fireTouch('touchmove', 130);
      fireTouch('touchend', 130);
      expect(ctrl.owner, 'touch drag on sub-pixel non-scrollable viewport').toBe('following');

      fireKey(el, 'ArrowUp');
      fireKey(el, 'PageUp');
      fireKey(el, 'Home');
      expect(ctrl.owner, 'keyboard up on sub-pixel non-scrollable viewport').toBe('following');
      expect(ctrl.isSticky).toBe(true);

      // Once real streaming overflow arrives, follow remains active and scrolls to bottom.
      g.scrollHeight = 900;
      g.contentHeight = 900;
      publish({
        height: 900,
        width: 400,
        viewportHeight: 500,
        windowMeasured: true,
        maxFirstMeasureCorrectionPx: 0,
      });
      expect(ctrl.owner).toBe('following');
      expect(ctrl.isSticky).toBe(true);

      ctrl.detach();
      el.remove();
    });
  });
});
