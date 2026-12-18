import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { createScrollLayout } from './layout';
import { registerNestedScroller } from './wheelAttribution';

afterEach(() => vi.useRealTimers());

function fixture() {
  vi.useFakeTimers({
    toFake: ['setTimeout', 'clearTimeout', 'performance', 'requestAnimationFrame', 'cancelAnimationFrame'],
  });
  const el = document.createElement('div');
  const box = document.createElement('div');
  el.append(box);
  Object.defineProperty(el, 'clientHeight', { value: 600 });
  Object.defineProperty(el, 'scrollHeight', { value: 5000 });
  const moved = vi.fn((delta: number) => {
    expect(box.style.marginTop).toBe('');
    el.scrollTop += delta;
    layout.place(el.scrollTop);
  });
  const layout = createScrollLayout(moved);
  layout.place(0);
  const detach = layout.attach(el);
  onTestFinished(detach);
  function travel(top: number) {
    el.scrollTop = top;
    layout.handleScroll(top);
  }
  return { el, box, moved, layout, travel, detach };
}

describe('content shifts during native scrolling', () => {
  it('holds the entire change until native scrollend, however long the browser is busy', () => {
    const { el, layout, travel, box, moved } = fixture();
    travel(2000);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -490 }));
    travel(1900);
    expect(layout.shift(box, 1900, 160)).toBeNull();

    // Timers can run before the rest of an animated wheel reaches JS.
    // An intervening scrollBy would cancel the remaining 390 px.
    vi.advanceTimersByTime(10_000);
    expect(moved).not.toHaveBeenCalled();
    travel(1510);
    expect(layout.shift(box, 1510, -40)).toBeNull();
    expect(layout.origin).toBe(-120);
    expect(box.style.marginTop).toBe('-120px');
    vi.advanceTimersByTime(10_000);
    expect(moved).not.toHaveBeenCalled();

    el.dispatchEvent(new Event('scrollend'));
    el.dispatchEvent(new Event('scrollend'));
    expect(el.scrollTop).toBe(1630);
    expect(layout.origin).toBe(0);
    expect(moved).toHaveBeenCalledOnce();
  });

  it.each(['wheel', 'PageUp'])('protects the first %s step before the first scroll event', (input) => {
    const { el, box, layout, travel, moved } = fixture();
    el.scrollTop = 500;
    layout.place(el.scrollTop);
    el.dispatchEvent(input === 'wheel'
      ? new WheelEvent('wheel', { deltaY: 120 })
      : new KeyboardEvent('keydown', { key: input }));
    vi.advanceTimersByTime(10_000);
    expect(layout.shift(box, 500, 160)).toBeNull();
    expect(moved).not.toHaveBeenCalled();
    travel(input === 'wheel' ? 620 : 80);
    el.dispatchEvent(new Event('scrollend'));
    expect(moved).toHaveBeenCalledOnce();
    expect(el.scrollTop).toBe(input === 'wheel' ? 780 : 240);
  });

  it('needs no end event for an input without travel before a placement', () => {
    const { el, box, layout, moved } = fixture();
    el.scrollTop = 300;
    layout.place(el.scrollTop);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -80 }));
    expect(layout.shift(box, 300, 40)).toBeNull();
    vi.advanceTimersByTime(10_000);
    expect(moved).not.toHaveBeenCalled();
    layout.settle();
    expect(el.scrollTop).toBe(340);
    expect(layout.origin).toBe(0);
    expect(layout.shift(box, 340, 10)).toBe(10);
  });

  it.each([0, 140])('allows a prepend once Home reaches the start from %i px without scrollend', (top) => {
    const { el, box, layout, travel } = fixture();
    travel(top);
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home' }));
    if (top) travel(0);
    expect(layout.shift(box, 0, 220)).toBe(220);
  });

  it.each([160, -160, 3200])('keeps Home aimed at the real start through a %i px change', (delta) => {
    const { el, box, layout, travel } = fixture();
    el.scrollTop = 1000;
    layout.place(el.scrollTop);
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
    layout.place(el.scrollTop);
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
    layout.place(el.scrollTop);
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

  it.each([3500, -200])('restores the range after a full step near the start with a %i px change', (delta) => {
    const { layout, travel, box, moved, el } = fixture();
    travel(895);
    expect(layout.shift(box, 895, delta)).toBeNull();
    const step = delta > 0 ? 490 : 160;
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -step }));
    travel(895 - step + 10);
    expect(moved).not.toHaveBeenCalled();
    travel(895 - step);
    expect(el.scrollTop).toBe(895 - step + delta);
    expect(layout.origin).toBe(0);
    expect(moved).toHaveBeenCalledOnce();
  });

  it('restores the range when whole-pixel readback leaves a fractional wheel remainder', () => {
    const { layout, travel, box, moved, el } = fixture();
    travel(620);
    layout.shift(box, 620, 1200);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -40.75 }));
    travel(581);
    expect(moved).not.toHaveBeenCalled();
    travel(580);
    expect(el.scrollTop).toBe(1780);
    expect(layout.origin).toBe(0);
  });

  it('does not treat a fractional wheel as landed before any travel', () => {
    const { layout, travel, box, moved, el } = fixture();
    travel(480);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -0.75 }));
    expect(layout.shift(box, 480, 1000)).toBeNull();
    expect(moved).not.toHaveBeenCalled();
    travel(479);
    expect(el.scrollTop).toBe(1479);
  });

  it('ignores an authored scrollend between input and the first native movement', () => {
    const { el, layout, travel, box, moved } = fixture();
    travel(1800);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -160 }));
    expect(layout.shift(box, 1800, 120)).toBeNull();
    layout.handleScroll(1800);
    el.dispatchEvent(new Event('scrollend'));
    expect(moved).not.toHaveBeenCalled();
    travel(1640);
    el.dispatchEvent(new Event('scrollend'));
    expect(el.scrollTop).toBe(1760);
    expect(moved).toHaveBeenCalledOnce();
  });

  it('keeps the untraveled part of the first wheel step when a second arrives', () => {
    const { layout, travel, box, el, moved } = fixture();
    travel(800);
    layout.shift(box, 800, 1200);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -230 }));
    travel(740);
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -230 }));
    travel(510);
    expect(moved).not.toHaveBeenCalled();
    travel(341);
    expect(moved).not.toHaveBeenCalled();
    travel(340);
    expect(el.scrollTop).toBe(1540);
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
    // The outer step is still in progress when input moves to the child.
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -16 }));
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

  it('settles before an overlay gesture and releases the listeners on detach', () => {
    const { el, box, layout, travel, detach, moved } = fixture();
    travel(400);
    layout.shift(box, 400, 100);
    layout.settle();
    expect(el.scrollTop).toBe(500);
    travel(490);
    layout.shift(box, 490, 20);
    detach();
    expect(el.scrollTop).toBe(510);
    layout.settle();
    el.dispatchEvent(new Event('scrollend'));
    expect(vi.getTimerCount()).toBe(0);
    expect(moved).toHaveBeenCalledTimes(2);
  });
});
