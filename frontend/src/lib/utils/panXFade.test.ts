import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import { afterEach, describe, expect, it, vi } from 'vitest';
import appCss from '../../app.css?raw';
import {
  PAN_X_FADE_ATTR,
  PAN_X_FADE_END_ATTR,
  PAN_X_FADE_START_ATTR,
  PAN_X_FADE_SUPPORTS,
  installPanXFade,
  observePanX,
  observePanXIn,
  panXFadeAt,
  unobservePanXIn,
} from './panXFade';

setFlagsFromString('--expose-gc');
const gc = runInNewContext('gc') as () => void;

describe('panXFadeAt', () => {
  // The keyframes the scroll-driven animation had: 0% start 0 / end 1,
  // 1%..99% both 1, 100% start 1 / end 0, linear between.
  it.each([
    [0, [0, 1]],
    [0.005, [0.5, 1]],
    [0.01, [1, 1]],
    [0.5, [1, 1]],
    [0.99, [1, 1]],
    [0.995, [1, 0.5]],
    [1, [1, 0]],
  ])('follows the keyframes at progress %s', (progress, expected) => {
    const [start, end] = panXFadeAt(progress * 1000, 1000);
    expect(start).toBeCloseTo(expected[0], 9);
    expect(end).toBeCloseTo(expected[1], 9);
  });

  it('has no fade when the box does not overflow', () => {
    expect(panXFadeAt(0, 0)).toEqual([0, 0]);
    expect(panXFadeAt(0, -1)).toEqual([0, 0]);
  });

  it('clamps offsets outside the scroll range', () => {
    expect(panXFadeAt(-5, 100)).toEqual([0, 1]);
    expect(panXFadeAt(150, 100)).toEqual([1, 0]);
  });

  it('counts a pixel from an edge as at it', () => {
    // Chromium under page zoom: a box panned to its end reports a
    // fractional scrollLeft short of the integer range.
    expect(panXFadeAt(2.5, 3)).toEqual([1, 0]);
    expect(panXFadeAt(13.6, 14)).toEqual([1, 0]);
    expect(panXFadeAt(0.6, 14)).toEqual([0, 1]);
    // A box overflowing by a fraction of a pixel reports a 1px range.
    expect(panXFadeAt(0, 1)).toEqual([0, 0]);
    expect(panXFadeAt(1, 1)).toEqual([0, 0]);
  });
});

describe('pan-x fade styles', () => {
  it('drives the fade without a scroll-driven animation', () => {
    // WebKit never frees a scroll timeline's source element (panXFade.ts).
    // The `@supports` feature query that gates the mask is not one.
    const css = appCss.replace(/\/\*[\s\S]*?\*\//g, '');
    expect(css).not.toMatch(/(?:animation|scroll|view)-timeline\s*:[^;{})]*;/);
    expect(css).not.toMatch(/@keyframes\s+pan-x-fade\b/);
  });

  it('writes the factors on the engines whose mask uses them', () => {
    expect(appCss).toContain(`@supports (${PAN_X_FADE_SUPPORTS})`);
  });

  it('gates overscroll-behavior-x and .pan-x-frame edge overlays without mask-image', () => {
    const css = appCss.replace(/\/\*[\s\S]*?\*\//g, '');
    const supportsStart = css.indexOf(`@supports (${PAN_X_FADE_SUPPORTS})`);
    expect(supportsStart).toBeGreaterThanOrEqual(0);
    const openBrace = css.indexOf('{', supportsStart);
    let depth = 1;
    let pos = openBrace + 1;
    while (pos < css.length && depth > 0) {
      if (css[pos] === '{') depth += 1;
      else if (css[pos] === '}') depth -= 1;
      pos += 1;
    }
    const block = css.slice(openBrace + 1, pos - 1);
    expect(css).toMatch(/@property\s+--pan-x-fade-start\s*\{[^}]*inherits:\s*false;/s);
    expect(css).toMatch(/@property\s+--pan-x-fade-end\s*\{[^}]*inherits:\s*false;/s);
    expect(block).toMatch(
      new RegExp(String.raw`:is\([^)]+\)\[${PAN_X_FADE_ATTR}\]\s*\{[^}]*overscroll-behavior-x:\s*contain;`, 's'),
    );
    expect(block).not.toMatch(/mask-image:/);
    expect(block).toMatch(
      new RegExp(String.raw`\.pan-x-frame\[${PAN_X_FADE_START_ATTR}\]::before\s*\{[^}]*--pan-x-fade-start:\s*inherit;[^}]*linear-gradient\(to right,`, 's'),
    );
    expect(block).toMatch(
      new RegExp(String.raw`\.pan-x-frame\[${PAN_X_FADE_END_ATTR}\]::after\s*\{[^}]*--pan-x-fade-end:\s*inherit;[^}]*linear-gradient\(to left,`, 's'),
    );
  });
});

/** Answer the engine's `CSS.supports` (a prototype method: happy-dom
 * makes a new `CSS` object on every read). */
function engineSupports(value: boolean) {
  return vi.spyOn(Object.getPrototypeOf(window.CSS) as { supports(condition: string): boolean }, 'supports').mockReturnValue(value);
}

/** An observer that reports nothing, recording observe/unobserve calls. */
function silentObserver(): { observed: Element[]; unobserved: Element[] } {
  const record = { observed: [] as Element[], unobserved: [] as Element[] };
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe(target: Element): void {
        record.observed.push(target);
      }
      unobserve(target: Element): void {
        record.unobserved.push(target);
      }
      disconnect(): void {}
    },
  );
  return record;
}

describe('pan-x fade bookkeeping', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('does nothing on an engine without the mask', () => {
    const supports = engineSupports(false);
    const record = silentObserver();
    const release = installPanXFade();
    try {
      const block = document.body.appendChild(document.createElement('div'));
      block.className = 'pan-x';
      observePanX(block);
      expect(supports).toHaveBeenCalledWith(PAN_X_FADE_SUPPORTS);
      expect(record.observed).toEqual([]);
      expect(block.hasAttribute(PAN_X_FADE_ATTR)).toBe(false);
    } finally {
      release();
    }
  });

  it('does not keep a block alive that the observer never reports again', async () => {
    // A block removed before it was ever laid out (inside a closed
    // <details>, say) keeps the size it was observed at, so the observer
    // never reports it and the module never releases it. A stand-in
    // observer that reports nothing isolates the module's own references.
    engineSupports(true);
    const record = silentObserver();
    const release = installPanXFade();
    try {
      const ref = ((): WeakRef<HTMLElement> => {
        const block = document.body.appendChild(document.createElement('div'));
        block.className = 'pan-x';
        block.appendChild(document.createElement('table'));
        observePanX(block);
        block.remove();
        return new WeakRef(block);
      })();
      // The module took it: the probe is not vacuous.
      expect(record.observed.length).toBe(2);
      record.observed.length = 0;
      // A WeakRef keeps its target until the task that made it ends, so
      // collect across task turns until it is gone.
      for (let turn = 0; turn < 50 && ref.deref(); turn += 1) {
        await new Promise((resolve) => setImmediate(resolve));
        gc();
      }
      expect(ref.deref()).toBeUndefined();
    } finally {
      release();
    }
  });

  it('unobservePanXIn synchronously unobserves candidate blocks and their content without waiting for a detach callback', () => {
    engineSupports(true);
    const record = silentObserver();
    const release = installPanXFade();
    try {
      const container = document.body.appendChild(document.createElement('div'));
      const frame = container.appendChild(document.createElement('div'));
      frame.className = 'pan-x-frame';
      const wrapper = frame.appendChild(document.createElement('div'));
      wrapper.setAttribute('data-streamdown-table', 't');
      const table = wrapper.appendChild(document.createElement('table'));

      const direct = document.body.appendChild(document.createElement('div'));
      direct.className = 'pan-x';
      const directContent = direct.appendChild(document.createElement('div'));

      observePanXIn([container, direct]);
      expect(record.observed).toEqual([wrapper, table, direct, directContent]);
      expect(record.unobserved).toEqual([]);

      unobservePanXIn([container, direct]);
      expect(record.unobserved).toEqual([wrapper, table, direct, directContent]);
      // Repeated unobserve is a no-op.
      unobservePanXIn([container, direct]);
      expect(record.unobserved).toHaveLength(4);
    } finally {
      release();
    }
  });
});
