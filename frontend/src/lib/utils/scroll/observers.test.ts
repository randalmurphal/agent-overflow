import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createContentObserver, type ContentObserverDeps } from './observers';
import { setUiRenderTraceEnabled } from '../uiRenderTrace';
import type { ContentGeometrySample } from '../virtual/types';

function makeObserver(overrides: Partial<ContentObserverDeps> = {}) {
  const scrollEl = document.createElement('div');
  let warm = false;
  let warmReason: string | null = null;
  const refreshIsNearBottom = vi.fn(() => 0);
  const viewportGeometryChanged = vi.fn();
  const contentGeometryProcessed = vi.fn();
  const writeFollow = vi.fn(() => ({
    status: 'applied' as const,
    kind: 'place' as const,
    top: 0,
    actualDelta: 0,
  }));
  const cacheExternalBottomTarget = vi.fn();

  const subject = createContentObserver({
    getScrollEl: () => scrollEl,
    getContentEl: () => undefined,
    hasExternalGeometrySource: () => true,
    liveContentActive: () => false,
    getQuietContextSignal: () => undefined,
    warm: () => warm,
    setWarm: (next) => { warm = next; },
    setWarmReason: (reason) => { warmReason = reason; },
    isAtBottom: () => true,
    setIsAtBottom: () => {},
    escaped: () => false,
    pauseDepth: () => 0,
    isNearBottom: () => true,
    targetScrollTop: () => 0,
    refreshIsNearBottom,
    viewportGeometryChanged,
    contentGeometryForSample: () => null,
    cacheExternalBottomTarget,
    writeFollow,
    resolverStateSnapshot: () => ({
      isAtBottom: true,
      isNearBottom: true,
      escaped: false,
      paused: false,
      warm,
      springActive: false,
      springStopRequested: false,
      structuralAppendPending: false,
      sentinelEntryTarget: -1,
      sentinelClampWitnessed: false,
    }),
    prefersReducedMotion: () => false,
    contentGeometryProcessed,
    spring: {
      structuralAppendPending: () => false,
      snapOscillationToBottom: () => {},
      markTargetChanged: () => {},
      start: () => {},
    },
    ...overrides,
  });

  return {
    subject,
    getWarm: () => warm,
    getWarmReason: () => warmReason,
    refreshIsNearBottom,
    viewportGeometryChanged,
    contentGeometryProcessed,
    writeFollow,
    cacheExternalBottomTarget,
  };
}

beforeEach(() => {
  setUiRenderTraceEnabled(false);
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe('content observer lifecycle and viewport-only delivery', () => {
  it('detach cancels pending warm-up timers and can be called twice', () => {
    const h = makeObserver();
    h.subject.beginWarmup();
    h.subject.deliverSample({
      height: 1000,
      width: 400,
      viewportHeight: 600,
      windowMeasured: false,
      maxFirstMeasureCorrectionPx: 100,
    } satisfies ContentGeometrySample);
    expect(vi.getTimerCount()).toBe(2);

    h.subject.detach();
    h.subject.detach();
    expect(vi.getTimerCount()).toBe(0);
    expect(h.getWarm()).toBe(false);
  });

  it('a viewport-only sample refreshes bottom geometry and notifies viewport change', () => {
    const h = makeObserver();
    h.subject.deliverSample({
      height: 1000,
      width: 400,
      viewportHeight: 600,
      windowMeasured: true,
      maxFirstMeasureCorrectionPx: 0,
    });
    h.refreshIsNearBottom.mockClear();
    h.viewportGeometryChanged.mockClear();

    h.subject.deliverSample({
      height: 1000,
      width: 400,
      viewportHeight: 632,
      windowMeasured: true,
      maxFirstMeasureCorrectionPx: 0,
    });

    expect(h.refreshIsNearBottom).toHaveBeenCalledTimes(1);
    expect(h.viewportGeometryChanged).toHaveBeenCalledTimes(1);
    expect(h.cacheExternalBottomTarget).toHaveBeenLastCalledWith(1000, 632);
    h.subject.detach();
  });
});

describe('content observer resource ownership', () => {
  class MockResizeObserver {
    static instances: MockResizeObserver[] = [];
    observed: Element[] = [];
    disconnects = 0;
    constructor(readonly callback: ResizeObserverCallback) {
      MockResizeObserver.instances.push(this);
    }
    observe(target: Element): void {
      this.observed.push(target);
    }
    unobserve(): void {}
    disconnect(): void {
      this.disconnects += 1;
    }
  }

  beforeEach(() => {
    MockResizeObserver.instances = [];
    vi.stubGlobal('ResizeObserver', MockResizeObserver);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  function observed() {
    const contentEl = document.createElement('div');
    const scrollEl = document.createElement('div');
    const h = makeObserver({
      hasExternalGeometrySource: () => false,
      getContentEl: () => contentEl,
      getScrollEl: () => scrollEl,
      cacheObservedBottomTarget: () => true,
    });
    return { ...h, contentEl, scrollEl };
  }

  it('attach observes content and scroller on one observer that detach disconnects once', () => {
    const h = observed();

    h.subject.attach();

    expect(MockResizeObserver.instances).toHaveLength(1);
    const [ro] = MockResizeObserver.instances;
    expect(ro.observed).toEqual([h.contentEl, h.scrollEl]);
    h.subject.detach();
    h.subject.detach();
    expect(ro.disconnects).toBe(1);
  });

  it('attach after detach observes on a fresh observer', () => {
    const h = observed();
    h.subject.attach();
    h.subject.detach();

    h.subject.attach();

    expect(MockResizeObserver.instances).toHaveLength(2);
    expect(MockResizeObserver.instances[1].observed).toEqual([h.contentEl, h.scrollEl]);
    expect(MockResizeObserver.instances[1].disconnects).toBe(0);
    h.subject.detach();
    expect(MockResizeObserver.instances[1].disconnects).toBe(1);
  });

  it('a repeated attach disconnects the previous observer', () => {
    const h = observed();
    h.subject.attach();

    h.subject.attach();

    expect(MockResizeObserver.instances).toHaveLength(2);
    expect(MockResizeObserver.instances[0].disconnects).toBe(1);
    expect(MockResizeObserver.instances[1].disconnects).toBe(0);
    h.subject.detach();
    expect(MockResizeObserver.instances[1].disconnects).toBe(1);
  });

  it('an external geometry source creates no observer', () => {
    const h = makeObserver();

    h.subject.attach();

    expect(MockResizeObserver.instances).toHaveLength(0);
    h.subject.detach();
  });
});

describe('content observer warm-up timers', () => {
  it('a warm-up armed after detach still warms on the failsafe', () => {
    const h = makeObserver();
    h.subject.detach();

    h.subject.beginWarmup();
    vi.runOnlyPendingTimers();

    expect(h.getWarm()).toBe(true);
    expect(h.getWarmReason()).toBe('failsafe');
  });

  it('a re-armed warm-up replaces both of the previous warm-up timers', () => {
    const h = makeObserver();
    h.subject.beginWarmup();
    h.subject.deliverSample({
      height: 1000,
      width: 400,
      viewportHeight: 600,
      windowMeasured: false,
      maxFirstMeasureCorrectionPx: 100,
    });
    expect(vi.getTimerCount()).toBe(2);

    h.subject.beginWarmup();

    expect(vi.getTimerCount()).toBe(1);
    h.subject.detach();
  });

  it('a skipped warm-up cancels the pending timers', () => {
    const h = makeObserver();
    h.subject.beginWarmup();

    h.subject.skipWarmup();

    expect(h.getWarmReason()).toBe('skip');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('a quiet window warms once and leaves no failsafe behind', () => {
    const h = makeObserver();
    h.subject.beginWarmup();
    h.subject.deliverSample({
      height: 1000,
      width: 400,
      viewportHeight: 600,
      windowMeasured: false,
      maxFirstMeasureCorrectionPx: 100,
    });

    vi.advanceTimersToNextTimer();

    expect(h.getWarmReason()).toBe('quiet');
    expect(vi.getTimerCount()).toBe(0);
  });
});
