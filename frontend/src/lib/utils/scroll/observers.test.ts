import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createContentObserver, type ContentObserverDeps } from './observers';
import { setUiRenderTraceEnabled } from '../uiRenderTrace';
import type { ContentGeometrySample } from '../virtual/types';

function makeObserver(overrides: Partial<ContentObserverDeps> = {}) {
  const scrollEl = document.createElement('div');
  let warmReason: string | null = null;
  const readBottomGeometry = vi.fn(() => ({ scrollTop: 0, target: 0 }));
  const viewportGeometryChanged = vi.fn();
  const pinBottom = vi.fn(() => ({
    status: 'applied' as const,
    kind: 'place' as const,
    top: 0,
    actualDelta: 0,
  }));

  const subject = createContentObserver({
    getScrollEl: () => scrollEl,
    getContentEl: () => undefined,
    liveContentActive: () => false,
    quietContextSettled: () => undefined,
    warm: () => warmReason !== null,
    setWarmReason: (reason) => { warmReason = reason; },
    pauseDepth: () => 0,
    readBottomGeometry,
    viewportGeometryChanged,
    acceptVirtualGrowth: () => null,
    pinBottom,
    resolverStateSnapshot: () => ({
      following: true,
      paused: false,
      warm: warmReason !== null,
      springActive: false,
      structuralAppendPending: false,
      sentinelEntryTarget: -1,
      sentinelClampWitnessed: false,
    }),
    prefersReducedMotion: () => false,
    elementResized: vi.fn(),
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
    getWarm: () => warmReason !== null,
    getWarmReason: () => warmReason,
    readBottomGeometry,
    viewportGeometryChanged,
    pinBottom,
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
    h.readBottomGeometry.mockClear();
    h.viewportGeometryChanged.mockClear();

    h.subject.deliverSample({
      height: 1000,
      width: 400,
      viewportHeight: 632,
      windowMeasured: true,
      maxFirstMeasureCorrectionPx: 0,
    });

    expect(h.readBottomGeometry).toHaveBeenCalledTimes(1);
    expect(h.viewportGeometryChanged).toHaveBeenCalledTimes(1);
    expect(h.viewportGeometryChanged).toHaveBeenCalledWith(h.readBottomGeometry.mock.results[0].value);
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
      getContentEl: () => contentEl,
      getScrollEl: () => scrollEl,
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

  it('waits for the replacement list even when the old list was about to become quiet', () => {
    const h = makeObserver();
    h.subject.beginWarmup();
    const sample = {
      height: 1000, width: 400, viewportHeight: 600,
      windowMeasured: false, maxFirstMeasureCorrectionPx: 100,
    };
    h.subject.deliverSample(sample);
    vi.advanceTimersByTime(95);
    h.subject.resetBaseline();
    vi.advanceTimersByTime(105);
    expect(h.getWarmReason()).toBeNull();
    h.subject.deliverSample(sample);
    vi.advanceTimersByTime(100);
    expect(h.getWarmReason()).toBe('quiet');
    h.subject.detach();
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
