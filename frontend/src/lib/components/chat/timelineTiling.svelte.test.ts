import { flushSync } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { projectTurnCompleted, projectTurnStarted } from '../../stores/threadStatuses.svelte';
import { createAnimationFrameBatcher } from '../../utils/animationFrameBatcher';
import { createTimelineTiling, isWebKitEngine } from './timelineTiling.svelte';

describe('isWebKitEngine', () => {
  it('matches macOS WKWebView, Safari, and iOS WebKit while rejecting Chromium, HeadlessChrome, Edge, and Firefox', () => {
    expect(isWebKitEngine('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)')).toBe(true);
    expect(isWebKitEngine('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Safari/605.1.15')).toBe(true);
    expect(isWebKitEngine('Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1')).toBe(true);

    expect(isWebKitEngine('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/145.0.0.0 Safari/537.36')).toBe(false);
    expect(isWebKitEngine('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36')).toBe(false);
    expect(isWebKitEngine('Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chromium/134.0.0.0 Safari/537.36')).toBe(false);
    expect(isWebKitEngine('Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Edg/134.0.0.0')).toBe(false);
    expect(isWebKitEngine('Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:136.0) Gecko/20100101 Firefox/136.0')).toBe(false);
    expect(isWebKitEngine('Mozilla/5.0 (X11; Linux x64) AppleWebKit/537.36 (KHTML, like Gecko) HappyDOM/20.0.0')).toBe(false);
  });
});

describe('a short WebKit timeline', () => {
  let stop: () => void;

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['performance', 'setTimeout', 'clearTimeout', 'requestAnimationFrame', 'cancelAnimationFrame'] });
    vi.spyOn(navigator, 'userAgent', 'get').mockReturnValue('AppleWebKit/605.1.15');
  });

  afterEach(() => {
    stop();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  function mount() {
    const pane = $state({ threadId: 'tiled', lastLiveContentAt: undefined as number | undefined });
    let tiling: ReturnType<typeof createTimelineTiling>;
    stop = $effect.root(() => {
      tiling = createTimelineTiling(() => pane, createAnimationFrameBatcher('timeline'));
    });
    flushSync();
    if (!tiling) throw new Error('missing WebKit tiling');
    return { pane, tiling };
  }

  function frame(): void {
    flushSync();
    vi.advanceTimersToNextFrame();
    flushSync();
  }

  it('stays narrow at startup unless a real append was stamped at time zero', () => {
    const { pane, tiling } = mount();
    tiling.measure(800);
    flushSync();
    expect(vi.getTimerCount()).toBe(0);
    pane.lastLiveContentAt = 0;
    tiling.measure(900);
    frame();
    expect(tiling.widthRule).toContain('2049px');
    expect(vi.getTimerCount()).toBe(1);
    pane.threadId = 'other';
    pane.lastLiveContentAt = undefined;
    frame();
    expect(tiling.widthRule).toBe('');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('waits only after the turn ends and releases two seconds after the last live measurement', () => {
    const { pane, tiling } = mount();
    projectTurnStarted(pane.threadId, 'turn', 1, Date.now());
    frame();
    pane.lastLiveContentAt = performance.now();
    tiling.measure(800);
    flushSync();
    expect(vi.getTimerCount()).toBe(0);
    projectTurnCompleted(pane.threadId, 'turn');
    flushSync();
    expect(vi.getTimerCount()).toBe(1);

    vi.advanceTimersByTime(300);
    tiling.measure(900);
    flushSync();
    expect(vi.getTimerCount()).toBe(1);
    vi.advanceTimersByTime(1800);
    frame();
    expect(tiling.widthRule).toContain('2049px');
    vi.advanceTimersByTime(200);
    frame();
    expect(tiling.widthRule).toBe('');
    expect(vi.getTimerCount()).toBe(0);
  });
});
