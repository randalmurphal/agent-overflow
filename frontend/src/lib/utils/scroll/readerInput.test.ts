import { afterEach, describe, expect, it, vi } from 'vitest';
import { trackLiveListeners } from '../../../test/helpers/liveListeners';
import { setScrollIntentPlatformForTest } from './intent';
import { watchReaderScrollInput } from './readerInput';

// Which input events on a scroller are the reader scrolling it.
describe('watchReaderScrollInput', () => {
  let stop = () => {};
  afterEach(() => {
    stop();
    document.body.innerHTML = '';
    setScrollIntentPlatformForTest(null);
  });

  function setup() {
    const host = document.createElement('div');
    const scroller = document.createElement('div');
    const row = document.createElement('div');
    const field = document.createElement('textarea');
    const outside = document.createElement('button');
    scroller.append(row, field);
    host.append(scroller, outside);
    document.body.append(host);
    let inputs = 0;
    stop = watchReaderScrollInput(host, () => scroller, () => { inputs += 1; });
    return { host, scroller, row, field, outside, inputs: () => inputs };
  }

  const touch = (target: Element, type: string, x: number, y: number) => {
    const event = new Event(type, { bubbles: true }) as Event & { touches: { clientX: number; clientY: number }[] };
    Object.defineProperty(event, 'touches', { value: [{ clientX: x, clientY: y }] });
    target.dispatchEvent(event);
  };

  it('counts a wheel, either axis, and not a pinch zoom', () => {
    const { row, inputs } = setup();
    row.dispatchEvent(new WheelEvent('wheel', { deltaY: 40, bubbles: true }));
    row.dispatchEvent(new WheelEvent('wheel', { deltaX: 40, bubbles: true }));
    const pinch = new WheelEvent('wheel', { deltaY: 40, bubbles: true });
    // happy-dom does not read ctrlKey from a WheelEvent's init.
    Object.defineProperty(pinch, 'ctrlKey', { value: true });
    row.dispatchEvent(pinch);
    expect(inputs()).toBe(2);
  });

  it('counts scroll keys, and not keys typed into an editor or other keys', () => {
    const { row, field, inputs } = setup();
    for (const key of ['PageDown', 'PageUp', 'ArrowDown', 'ArrowUp', 'Home', 'End', 'ArrowLeft', 'ArrowRight', ' ']) {
      row.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true }));
    }
    field.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    row.dispatchEvent(new KeyboardEvent('keydown', { key: 'a', bubbles: true }));
    expect(inputs()).toBe(9);
  });

  it('counts the keys macOS scrolls with when typed into an editor, on macOS only', () => {
    const { field, inputs } = setup();
    const type = () => {
      for (const key of ['PageDown', 'PageUp', 'Home', 'End', 'ArrowDown']) {
        field.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true }));
      }
    };
    setScrollIntentPlatformForTest(false);
    type();
    expect(inputs()).toBe(0);
    setScrollIntentPlatformForTest(true);
    type();
    expect(inputs()).toBe(4);
  });

  it('does not count a macOS scroll key the editor it was typed into takes itself', () => {
    const { field, inputs } = setup();
    setScrollIntentPlatformForTest(true);
    field.style.overflowY = 'auto';
    Object.defineProperty(field, 'scrollHeight', { value: 400, configurable: true });
    Object.defineProperty(field, 'clientHeight', { value: 100, configurable: true });
    field.scrollTop = 0;
    // The field can scroll down and is at its top: End moves the field,
    // Home has nowhere to go in it and moves the reader's scroller.
    field.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    expect(inputs()).toBe(0);
    field.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home', bubbles: true }));
    expect(inputs()).toBe(1);
  });

  it('counts a touch drag, accumulates slow drags, and ignores a still finger', () => {
    const { row, inputs } = setup();
    touch(row, 'touchstart', 10, 10);
    touch(row, 'touchmove', 10, 11);
    expect(inputs()).toBe(0);
    // Another 1px move accumulates to 2px total travel from the baseline.
    touch(row, 'touchmove', 10, 12);
    expect(inputs()).toBe(1);
    touch(row, 'touchmove', 10, 40);
    expect(inputs()).toBe(2);
  });

  it('ignores Space on interactive controls and defaultPrevented scroll keys', () => {
    const { scroller, row, inputs } = setup();
    const btn = document.createElement('button');
    scroller.append(btn);
    btn.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    row.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', ctrlKey: true, bubbles: true }));
    const prevented = new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true, cancelable: true });
    prevented.preventDefault();
    row.dispatchEvent(prevented);
    expect(inputs()).toBe(0);
  });

  it('counts a middle-button press, and not a primary press on the content', () => {
    const { row, inputs } = setup();
    row.dispatchEvent(new PointerEvent('pointerdown', { button: 0, bubbles: true, isPrimary: true }));
    row.dispatchEvent(new PointerEvent('pointerdown', { button: 1, bubbles: true }));
    expect(inputs()).toBe(1);
  });

  it('ignores input outside the scroller, and nothing after it stops', () => {
    const { outside, row, inputs } = setup();
    outside.dispatchEvent(new WheelEvent('wheel', { deltaY: 40, bubbles: true }));
    outside.dispatchEvent(new KeyboardEvent('keydown', { key: 'PageDown', bubbles: true }));
    stop();
    row.dispatchEvent(new WheelEvent('wheel', { deltaY: 40, bubbles: true }));
    expect(inputs()).toBe(0);
  });

  it('adds each listener with its options and stop removes every one, once', () => {
    const host = document.createElement('div');
    const scroller = document.createElement('div');
    host.append(scroller);
    const tracker = trackLiveListeners(host);
    stop = watchReaderScrollInput(host, () => scroller, () => {});

    const added = vi.mocked(host.addEventListener).mock.calls.map(([type, , options]) =>
      `${type}${typeof options === 'object' && options.passive ? ' passive' : ''}`);
    expect(added).toEqual([
      'reader-navigation',
      'wheel passive',
      'keydown',
      'touchstart passive',
      'touchmove passive',
      'touchend passive',
      'touchcancel passive',
      'pointerdown passive',
    ]);
    expect(tracker.live()).toBe(8);
    stop();
    stop();
    expect(tracker.live()).toBe(0);
    tracker.restore();
  });

  it('stopping from inside the input callback ends the watch', () => {
    const host = document.createElement('div');
    const scroller = document.createElement('div');
    host.append(scroller);
    document.body.append(host);
    let inputs = 0;
    stop = watchReaderScrollInput(host, () => scroller, () => {
      inputs += 1;
      stop();
    });

    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: 40, bubbles: true }));
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: 40, bubbles: true }));

    expect(inputs).toBe(1);
  });
});
