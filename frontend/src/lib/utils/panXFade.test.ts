import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import { describe, expect, it, vi } from 'vitest';
import appCss from '../../app.css?raw';
import { installPanXFade, observePanX, panXFadeAt } from './panXFade';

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
});

describe('pan-x fade styles', () => {
  it('drives the fade without a scroll-driven animation', () => {
    // WebKit never frees a scroll timeline's source element (panXFade.ts).
    // The `@supports` feature query that gates the mask is not one.
    const css = appCss.replace(/\/\*[\s\S]*?\*\//g, '');
    expect(css).not.toMatch(/(?:animation|scroll|view)-timeline\s*:[^;{})]*;/);
    expect(css).not.toMatch(/@keyframes\s+pan-x-fade\b/);
  });
});

describe('pan-x fade bookkeeping', () => {
  it('does not keep a block alive that the observer never reports again', async () => {
    // A block removed before it was ever laid out (inside a closed
    // <details>, say) keeps the size it was observed at, so the observer
    // never reports it and the module never releases it. A stand-in
    // observer that reports nothing isolates the module's own references.
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe(): void {}
        unobserve(): void {}
        disconnect(): void {}
      },
    );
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
      for (let i = 0; i < 5; i += 1) {
        gc();
        await new Promise((resolve) => setTimeout(resolve, 25));
      }
      expect(ref.deref()).toBeUndefined();
    } finally {
      release();
    }
  });
});
