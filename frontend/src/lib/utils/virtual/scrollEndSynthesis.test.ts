import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createScrollEndSynthesis,
  SCROLL_END_IDLE_MS,
  WHEEL_CONTINUATION_MAX_MS,
  WHEEL_CONTINUATION_MIN_MS,
  type ScrollEndSynthesis,
} from './scrollEndSynthesis';

const WHEEL = { ctrlKey: false, deltaY: 40 };

describe('createScrollEndSynthesis', () => {
  let ended: number;
  let synthesis: ScrollEndSynthesis;

  function scroll(): void {
    synthesis.noteScroll();
    synthesis.arm();
  }

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
    ended = 0;
    synthesis = createScrollEndSynthesis(() => ended++);
  });

  afterEach(() => {
    synthesis.cancel();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it('fires once after scroll events go idle', () => {
    scroll();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - 1);
    expect(ended).toBe(0);
    vi.advanceTimersByTime(1);
    expect(ended).toBe(1);
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS * 4);
    expect(ended).toBe(1);
  });

  it('measures idleness from the last scroll event with one standing timer', () => {
    const setTimeoutSpy = vi.spyOn(globalThis, 'setTimeout');
    scroll();
    for (let frame = 0; frame < 10; frame++) {
      vi.advanceTimersByTime(10);
      scroll();
    }
    expect(setTimeoutSpy).toHaveBeenCalledTimes(1);
    // The standing timer comes due 150ms after the FIRST event, finds the
    // last one 50ms old, and re-arms only for the remainder.
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - 100);
    expect(ended).toBe(0);
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - 50 - 1);
    expect(ended).toBe(0);
    vi.advanceTimersByTime(1);
    expect(ended).toBe(1);
  });

  it('holds for one more idle window when a wheel event continues the gesture', () => {
    scroll();
    vi.advanceTimersByTime(WHEEL_CONTINUATION_MIN_MS + 10);
    synthesis.noteWheel(WHEEL);
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - WHEEL_CONTINUATION_MIN_MS - 10);
    expect(ended).toBe(0);
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - 1);
    expect(ended).toBe(0);
    vi.advanceTimersByTime(1);
    expect(ended).toBe(1);
  });

  it('ignores wheel events outside the continuation window', () => {
    scroll();
    vi.advanceTimersByTime(WHEEL_CONTINUATION_MIN_MS);
    synthesis.noteWheel(WHEEL); // at the window's open lower bound
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - WHEEL_CONTINUATION_MIN_MS);
    expect(ended).toBe(1);

    // Arm only after the wheel so the timer cannot fire first.
    synthesis.noteScroll();
    vi.advanceTimersByTime(WHEEL_CONTINUATION_MAX_MS);
    synthesis.noteWheel(WHEEL); // at the window's open upper bound
    synthesis.arm();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(ended).toBe(2);
  });

  it('excludes ctrl-wheel pinch zoom and zero-delta wheel events', () => {
    scroll();
    vi.advanceTimersByTime(WHEEL_CONTINUATION_MIN_MS + 10);
    synthesis.noteWheel({ ctrlKey: true, deltaY: 40 });
    synthesis.noteWheel({ ctrlKey: false, deltaY: 0 });
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS - WHEEL_CONTINUATION_MIN_MS - 10);
    expect(ended).toBe(1);
  });

  it('holds while a touch is down and releases on touch end or cancel', () => {
    synthesis.noteTouchStart();
    scroll();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS * 5);
    expect(ended).toBe(0);
    synthesis.noteTouchEnd();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(ended).toBe(1);
  });

  it('cancel mid-touch releases the hold for the next scroller', () => {
    synthesis.noteTouchStart();
    scroll();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS * 2);
    expect(ended).toBe(0);
    // Listeners detach mid-touch; the touchend is never delivered.
    synthesis.cancel();
    scroll();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(ended).toBe(1);
  });

  it('cancel clears the standing timer and a later scroll re-arms', () => {
    scroll();
    synthesis.cancel();
    expect(vi.getTimerCount()).toBe(0);
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS * 2);
    expect(ended).toBe(0);
    scroll();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(ended).toBe(1);
  });
});
