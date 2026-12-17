import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { createScrollLayout, settleScrollLayout } from './layout';
import { SCROLL_END_IDLE_MS } from './scrollEndSynthesis';
import { registerNestedScroller } from './wheelAttribution';

afterEach(() => vi.useRealTimers());

function fixture() {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
  const el = document.createElement('div');
  const box = document.createElement('div');
  el.append(box);
  Object.defineProperty(el, 'clientHeight', { value: 600 });
  const positions: number[] = [];
  const moved = vi.fn((delta: number) => {
    expect(box.style.marginTop).toBe('');
    el.scrollTop += delta;
  });
  const layout = createScrollLayout(moved, () => positions.push(el.scrollTop));
  const detach = layout.attach(el);
  onTestFinished(detach);
  function travel(top: number) {
    el.scrollTop = top;
    layout.noteScroll(top, true);
  }
  return { el, box, moved, layout, travel, detach, positions };
}

describe('content shifts during native scrolling', () => {
  it('returns the whole correction before reporting the idle position, even without scrollend', () => {
    const { layout, travel, box, moved, positions } = fixture();
    travel(350);
    expect(layout.shift(box, 350, 160)).toBeNull();
    travel(300);
    expect(layout.shift(box, 300, -40)).toBeNull();
    expect(layout.origin).toBe(-120);
    expect(box.style.marginTop).toBe('-120px');
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(positions).toEqual([420]);
    expect(layout.origin).toBe(0);
    expect(moved).toHaveBeenCalledTimes(1);
  });

  it.each(['wheel', 'PageUp'])('protects the first %s step before the first scroll event', (input) => {
    const { el, box, layout, travel, moved } = fixture();
    el.scrollTop = 500;
    el.dispatchEvent(input === 'wheel'
      ? new WheelEvent('wheel', { deltaY: 120 })
      : new KeyboardEvent('keydown', { key: input }));
    expect(layout.shift(box, 500, 160)).toBeNull();
    expect(moved).not.toHaveBeenCalled();
    travel(input === 'wheel' ? 620 : 80);
    el.dispatchEvent(new Event('scrollend'));
    expect(moved).toHaveBeenCalledOnce();
    expect(el.scrollTop).toBe(input === 'wheel' ? 780 : 240);
  });

  it('releases a correction even when the input never produces a scroll event', () => {
    const { el, box, layout, positions } = fixture();
    // The first wheel on a new page cannot be continuing an earlier scroll.
    vi.advanceTimersByTime(80);
    el.scrollTop = 300;
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -80 }));
    expect(layout.shift(box, 300, 40)).toBeNull();
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(layout.origin).toBe(0);
    expect(el.scrollTop).toBe(340);
    expect(positions).toEqual([]);
  });

  it.each([160, -160, 3200])('keeps Home aimed at the real start through a %i px change', (delta) => {
    const { el, box, layout, travel } = fixture();
    el.scrollTop = 1000;
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home' }));
    travel(900);
    expect(layout.shift(box, 900, delta)).toBe(0);
    expect(layout.origin).toBe(0);
    travel(0);
    expect(layout.origin).toBe(0);
    expect(el.scrollTop).toBe(0);
  });

  it('preserves the reading point when a wheel takes over from Home', () => {
    const { el, box, layout, travel } = fixture();
    el.scrollTop = 1000;
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home' }));
    travel(50);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -50 }));
    expect(layout.shift(box, 50, 160)).toBeNull();
    expect(layout.origin).toBe(-160);
    travel(0);
    expect(el.scrollTop).toBe(160);
    expect(layout.origin).toBe(0);
  });

  it('does not hold for zoom, canceled input or input consumed by a nested scroller', () => {
    const { el, box, layout } = fixture();
    el.scrollTop = 300;
    const child = document.createElement('div');
    box.append(child);
    onTestFinished(registerNestedScroller(child));
    child.scrollTop = 60;
    child.dispatchEvent(new WheelEvent('wheel', { bubbles: true, deltaY: -20 }));
    expect(layout.shift(box, 300, 40), 'nested wheel').toBe(40);
    child.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, key: 'ArrowUp' }));
    expect(layout.shift(box, 300, 40), 'nested key').toBe(40);
    const zoom = new WheelEvent('wheel', { deltaY: -20 });
    Object.defineProperty(zoom, 'ctrlKey', { value: true }); // happy-dom ignores the constructor option.
    el.dispatchEvent(zoom);
    expect(layout.shift(box, 300, 40), 'zoom').toBe(40);
    const canceled = new WheelEvent('wheel', { deltaY: -20, cancelable: true });
    canceled.preventDefault();
    expect(canceled.defaultPrevented).toBe(true);
    el.dispatchEvent(canceled);
    expect(layout.shift(box, 300, 40)).toBe(40);
  });

  it('distinguishes a second notch from successive fully delivered trackpad steps near the start', () => {
    const { layout, travel, box, moved, el } = fixture();
    const wheel = (deltaY: number) => el.dispatchEvent(new WheelEvent('wheel', { deltaY }));
    travel(360);
    layout.shift(box, 360, 1200);
    wheel(-160);
    travel(290);
    wheel(-160);
    expect(moved).not.toHaveBeenCalled();
    travel(280);
    wheel(-6);
    travel(274);
    wheel(-6);
    expect(el.scrollTop).toBe(1474);
    expect(layout.origin).toBe(0);
    el.dispatchEvent(new Event('scrollend'));
    expect(moved).toHaveBeenCalledTimes(1);
  });

  it('leaves input in a nested scroller alone and restores the full range for Home', () => {
    const { el, box, layout, travel, moved } = fixture();
    const child = document.createElement('div');
    box.append(child);
    onTestFinished(registerNestedScroller(child));
    child.scrollTop = 50;
    travel(300);
    layout.shift(box, 300, 400);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -6 }));
    travel(294);
    child.dispatchEvent(new WheelEvent('wheel', { bubbles: true, deltaY: -6 }));
    child.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, key: 'Home' }));
    expect(moved).not.toHaveBeenCalled();
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home' }));
    expect(el.scrollTop).toBe(694);
  });

  it('cannot leave the reader above the real beginning of a shrinking list', () => {
    const { el, box, layout, travel, moved } = fixture();
    travel(320);
    layout.shift(box, 320, -120);
    travel(140);
    expect(moved).not.toHaveBeenCalled();
    expect(layout.shift(box, 140, -40)).toBe(-160);
    expect(box.style.marginTop).toBe('');
    expect(layout.origin).toBe(0);
    layout.shift(box, 140, -120);
    travel(120);
    expect(el.scrollTop).toBe(0);
  });

  it('settles before an overlay gesture and releases the listener and timer on detach', () => {
    const { el, box, layout, travel, detach, moved, positions } = fixture();
    travel(400);
    layout.shift(box, 400, 100);
    settleScrollLayout(el);
    expect(el.scrollTop).toBe(500);
    travel(490);
    layout.shift(box, 490, 20);
    detach();
    expect(el.scrollTop).toBe(510);
    settleScrollLayout(el);
    el.dispatchEvent(new Event('scrollend'));
    vi.advanceTimersByTime(SCROLL_END_IDLE_MS);
    expect(positions).toEqual([]);
    expect(moved).toHaveBeenCalledTimes(2);
  });
});
