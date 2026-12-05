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
