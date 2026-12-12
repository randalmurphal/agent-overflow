import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  BODY_TEXT_PX,
  MAX_FONT_SIZE,
  MIN_FONT_SIZE,
  OWNS_WHEEL_ZOOM_ATTR,
  WHEEL_ZOOM_STEP_PX,
  accumulateWheelZoom,
  applyFontScale,
  installZoomKeybindings,
  installZoomWheel,
} from './zoom';
import { getSettings, updateSetting } from './settings.svelte';
import { WHEEL_ZOOM_MIN_INTERVAL_MS } from '../pageTiming';

function getRootFontSize(): string {
  return document.documentElement.style.getPropertyValue('font-size');
}

function fontSize(): number {
  return getSettings().fontSize;
}

describe('applyFontScale', () => {
  afterEach(() => {
    document.documentElement.style.removeProperty('font-size');
  });

  it.each([
    ['larger', 16, /^19\.69\d*px$/],
    ['smaller', 10, /^12\.30\d*px$/],
  ])('sets root font-size for a %s value', (_size, size, expected) => {
    applyFontScale(size);
    expect(getRootFontSize()).toMatch(expected);
  });

  it('skips redundant DOM writes for the same value', () => {
    applyFontScale(16);
    const spy = vi.spyOn(document.documentElement.style, 'setProperty');
    applyFontScale(16);
    expect(spy).not.toHaveBeenCalled();
    spy.mockRestore();
  });

  it('removes the property when switching back to default', () => {
    applyFontScale(16);
    expect(getRootFontSize()).not.toBe('');
    applyFontScale(13);
    expect(getRootFontSize()).toBe('');
  });
});

describe('installZoomKeybindings', () => {
  let uninstall: (() => void) | null = null;

  beforeEach(() => {
    uninstall = installZoomKeybindings();
  });

  afterEach(() => {
    uninstall?.();
    uninstall = null;
  });

  it('ignores AltGr (Ctrl+Alt) chords so international keyboard characters are not hijacked', () => {
    for (const key of ['=', '+', '-', '0']) {
      const ev = new KeyboardEvent('keydown', { key, ctrlKey: true, altKey: true, cancelable: true });
      window.dispatchEvent(ev);
      expect(ev.defaultPrevented).toBe(false);
    }
    expect(fontSize()).toBe(BODY_TEXT_PX);
  });

  it('adjusts and resets font size on Ctrl/Meta zoom chords without Alt', () => {
    const zoomIn = new KeyboardEvent('keydown', { key: '=', ctrlKey: true, cancelable: true });
    window.dispatchEvent(zoomIn);
    expect(zoomIn.defaultPrevented).toBe(true);
    expect(fontSize()).toBe(BODY_TEXT_PX + 1);

    void updateSetting('fontSize', 16);
    const zoomOut = new KeyboardEvent('keydown', { key: '-', metaKey: true, cancelable: true });
    window.dispatchEvent(zoomOut);
    expect(zoomOut.defaultPrevented).toBe(true);
    expect(fontSize()).toBe(15);

    const reset = new KeyboardEvent('keydown', { key: '0', ctrlKey: true, cancelable: true });
    window.dispatchEvent(reset);
    expect(reset.defaultPrevented).toBe(true);
    expect(fontSize()).toBe(BODY_TEXT_PX);
  });

  it('steps down to MIN_FONT_SIZE and up to MAX_FONT_SIZE without crossing the bounds', () => {
    void updateSetting('fontSize', MIN_FONT_SIZE + 1);
    for (let i = 0; i < 2; i++) {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: '-', ctrlKey: true, cancelable: true }));
    }
    expect(fontSize()).toBe(MIN_FONT_SIZE);

    void updateSetting('fontSize', MAX_FONT_SIZE - 1);
    for (let i = 0; i < 2; i++) {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: '=', ctrlKey: true, cancelable: true }));
    }
    expect(fontSize()).toBe(MAX_FONT_SIZE);
  });
});

const STEP = WHEEL_ZOOM_STEP_PX;

describe('accumulateWheelZoom', () => {
  it.each([
    // [title, carry, deltaY, deltaMode, cooling, carry', step]
    ['carries pixel travel below one step', 0, -40, 0, false, -40, 0],
    ['steps in when upward travel reaches one step', -60, -40, 0, false, -0, 1],
    ['steps out on downward travel and keeps the remainder', 30, 90, 0, false, 20, -1],
    ['keeps less than one step after a large pixel delta', 0, -350, 0, false, -(STEP - 1), 1],
    ['counts a line-mode notch as one full step', 0, -3, 1, false, -0, 1],
    ['counts a page-mode notch as one full step', 0, 1, 2, false, 0, -1],
    ['drops the carry when the direction flips', -90, 30, 0, false, 30, 0],
    ['saturates at one step while a recent step cools down', -60, -500, 0, true, -STEP, 0],
    ['ignores a zero delta', -40, 0, 0, false, -40, 0],
  ])('%s', (_title, carry, deltaY, deltaMode, stepped, nextCarry, step) => {
    const result = accumulateWheelZoom(carry, deltaY, deltaMode, stepped);
    expect(result.step).toBe(step);
    expect(result.carry).toBe(nextCarry);
  });

  it('a saturated carry steps once the interval has passed', () => {
    const held = accumulateWheelZoom(0, -900, 0, true);
    expect(held.step).toBe(0);
    const next = accumulateWheelZoom(held.carry, -1, 0, false);
    expect(next.step).toBe(1);
    expect(Math.abs(next.carry)).toBeLessThan(STEP);
  });
});

describe('installZoomWheel', () => {
  let uninstall: (() => void) | null = null;

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['performance'] });
    uninstall = installZoomWheel();
  });

  afterEach(() => {
    uninstall?.();
    uninstall = null;
    vi.useRealTimers();
  });

  function coolDown(): void {
    vi.advanceTimersByTime(WHEEL_ZOOM_MIN_INTERVAL_MS);
  }

  function ctrlDown(init: KeyboardEventInit = {}): void {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Control', ctrlKey: true, ...init }));
  }

  function wheel(init: WheelEventInit, target: EventTarget = document.body): WheelEvent {
    const ev = new WheelEvent('wheel', { bubbles: true, cancelable: true, ...init });
    // happy-dom's WheelEvent drops the modifier flags of its init.
    Object.defineProperty(ev, 'ctrlKey', { value: init.ctrlKey ?? false });
    Object.defineProperty(ev, 'altKey', { value: init.altKey ?? false });
    target.dispatchEvent(ev);
    return ev;
  }

  it('leaves plain scrolling alone and registers no wheel listener until Ctrl is down', () => {
    const add = vi.spyOn(window, 'addEventListener');
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'a' }));
    const ev = wheel({ deltaY: -STEP });
    expect(ev.defaultPrevented).toBe(false);
    expect(add.mock.calls.some(([type]) => type === 'wheel')).toBe(false);
    ctrlDown();
    expect(add.mock.calls.filter(([type]) => type === 'wheel')).toEqual([
      ['wheel', expect.any(Function), { capture: true, passive: false }],
    ]);
    add.mockRestore();
    expect(fontSize()).toBe(BODY_TEXT_PX);
  });

  it('steps Interface scale on Ctrl+wheel, at most once per interval', () => {
    ctrlDown();
    const first = wheel({ deltaY: -STEP, ctrlKey: true });
    expect(first.defaultPrevented).toBe(true);
    expect(fontSize()).toBe(BODY_TEXT_PX + 1);
    wheel({ deltaY: -STEP * 5, ctrlKey: true });
    vi.advanceTimersByTime(WHEEL_ZOOM_MIN_INTERVAL_MS - 1);
    wheel({ deltaY: -1, ctrlKey: true });
    expect(fontSize()).toBe(BODY_TEXT_PX + 1);
    vi.advanceTimersByTime(1);
    wheel({ deltaY: -1, ctrlKey: true });
    expect(fontSize()).toBe(BODY_TEXT_PX + 2);
    coolDown();
    wheel({ deltaY: STEP, ctrlKey: true });
    expect(fontSize()).toBe(BODY_TEXT_PX + 1);
  });

  it('a momentum flick walks the range one step per interval', () => {
    ctrlDown();
    // 60 events at a 5ms cadence, each a full step of travel: 300ms.
    for (let i = 0; i < 60; i++) {
      wheel({ deltaY: -STEP, ctrlKey: true });
      vi.advanceTimersByTime(5);
    }
    expect(fontSize()).toBe(BODY_TEXT_PX + Math.ceil(300 / WHEEL_ZOOM_MIN_INTERVAL_MS));
  });

  it('drops the carry at either edge of the range', () => {
    // [edge, wheel direction toward it]
    for (const [edge, toward] of [[MAX_FONT_SIZE, -1], [MIN_FONT_SIZE, 1]] as const) {
      const inside = edge + toward; // one step back from the edge
      void updateSetting('fontSize', inside);
      ctrlDown();
      coolDown();
      // One step lands on the edge with most of another step carried.
      wheel({ deltaY: toward * (STEP * 2 - 1), ctrlKey: true });
      expect(fontSize(), `${edge}`).toBe(edge);
      // The scale moves back by other means (a keyboard step, Settings);
      // a tiny turn toward the edge later must not land the carried step.
      void updateSetting('fontSize', inside);
      coolDown();
      wheel({ deltaY: toward, ctrlKey: true });
      expect(fontSize(), `${edge}`).toBe(inside);
      window.dispatchEvent(new Event('blur'));
    }
  });

  it('ignores a trackpad pinch (ctrlKey wheel with no keydown)', () => {
    const ev = wheel({ deltaY: -STEP, ctrlKey: true });
    expect(ev.defaultPrevented).toBe(false);
    expect(fontSize()).toBe(BODY_TEXT_PX);
  });

  it('yields to AltGr and to a surface that zooms its own content', () => {
    ctrlDown();
    const altGr = wheel({ deltaY: -STEP, ctrlKey: true, altKey: true });
    expect(altGr.defaultPrevented).toBe(false);
    const owner = document.createElement('div');
    owner.setAttribute(OWNS_WHEEL_ZOOM_ATTR, '');
    const inner = document.createElement('span');
    owner.appendChild(inner);
    document.body.appendChild(owner);
    const ev = wheel({ deltaY: -STEP, ctrlKey: true }, inner);
    owner.remove();
    expect(ev.defaultPrevented).toBe(false);
    expect(fontSize()).toBe(BODY_TEXT_PX);
  });

  it('runs before a scroller that consumes every wheel (xterm), and claims it first', () => {
    ctrlDown();
    const scroller = document.createElement('div');
    document.body.appendChild(scroller);
    let seenPrevented: boolean | null = null;
    scroller.addEventListener('wheel', (e) => {
      seenPrevented = e.defaultPrevented;
      e.preventDefault();
      e.stopPropagation();
    }, { passive: false });
    wheel({ deltaY: -STEP, ctrlKey: true }, scroller);
    scroller.remove();
    expect(seenPrevented).toBe(true);
    expect(fontSize()).toBe(BODY_TEXT_PX + 1);
  });

  it('disarms on Control keyup, on blur and when a wheel arrives without Ctrl', () => {
    const disarmers: Array<[string, () => void]> = [
      ['keyup', () => window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Control' }))],
      ['blur', () => window.dispatchEvent(new Event('blur'))],
      // The keyup went to an iframe or native view: the next wheel says so.
      ['lost keyup', () => wheel({ deltaY: -10 })],
    ];
    for (const [name, disarm] of disarmers) {
      ctrlDown();
      wheel({ deltaY: -60, ctrlKey: true });
      disarm();
      // A pinch after disarm stays with the platform, and the carry is gone.
      const pinch = wheel({ deltaY: -60, ctrlKey: true });
      expect(pinch.defaultPrevented, name).toBe(false);
      ctrlDown();
      wheel({ deltaY: -60, ctrlKey: true });
      expect(fontSize(), name).toBe(BODY_TEXT_PX);
      window.dispatchEvent(new Event('blur'));
    }
  });
});
