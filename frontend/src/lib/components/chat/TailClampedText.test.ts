import { describe, expect, it, vi } from 'vitest';
import { render } from '@testing-library/svelte';
import { flushSync } from 'svelte';
import TailClampedText from './TailClampedText.svelte';
import { TAIL_WINDOW_CAP_CHARS, TAIL_WINDOW_MIN_KEEP_CHARS } from '../../utils/tailWindow';
import { observeDisplayFrameStepMs } from '../../utils/scroll/cadence';
import { installFakeRafClock } from '../../../test/helpers/fakeRafClock';

describe('<TailClampedText>', () => {

  it('renders the text and wires id + testId', () => {
    const { container } = render(TailClampedText, {
      props: { text: 'reasoning tail', expanded: false, id: 'row-1', testId: 'body' },
    });
    const el = container.querySelector('[data-testid="body"]');
    expect(el?.textContent).toBe('reasoning tail');
    expect(el?.getAttribute('id')).toBe('row-1');
  });

  it('clamps to 3 lines and bottom-anchors the tail when collapsed', () => {
    const { container } = render(TailClampedText, {
      props: { text: 'x', expanded: false, testId: 'body' },
    });
    const className = container.querySelector('[data-testid="body"]')?.className ?? '';
    expect(className).toMatch(/max-h-\[3lh\]/);
    expect(className).toMatch(/overflow-hidden/);
    // The flex bottom-anchor IS the fix (replaces the old imperative
    // `scrollTop = scrollHeight` pin). Lock it here so its removal fails fast in
    // happy-dom; the real-geometry behaviour is guarded in
    // tailClampedText.browser.test.ts.
    expect(className).toMatch(/justify-end/);
  });

  it('drops the clamp when expanded', () => {
    const { container } = render(TailClampedText, {
      props: { text: 'x', expanded: true, testId: 'body' },
    });
    const className = container.querySelector('[data-testid="body"]')?.className ?? '';
    expect(className).not.toMatch(/max-h-\[3lh\]/);
    expect(className).not.toMatch(/overflow-hidden/);
  });

  // The wrap-stable layout window (tailWindow.ts). Only the newline-cut
  // path is reachable under happy-dom — the measured cut needs real
  // geometry and is covered in tailClampedText.browser.test.ts.
  describe('layout window', () => {
    const LINE = 'w'.repeat(99); // + '\n' → 100 chars per logical line
    const longText = (lines: number): string => Array.from({ length: lines }, () => LINE).join('\n');
    const bodyText = (container: HTMLElement): string =>
      container.querySelector('[data-testid="body"]')?.textContent ?? '';

    it('windows an over-cap collapsed tail at a hard newline', () => {
      const text = longText(120); // ~12k chars, well over the cap
      const { container } = render(TailClampedText, {
        props: { text, expanded: false, testId: 'body' },
      });
      flushSync();

      const shown = bodyText(container);
      expect(shown.length).toBeLessThanOrEqual(TAIL_WINDOW_CAP_CHARS);
      expect(shown.length).toBeGreaterThanOrEqual(TAIL_WINDOW_MIN_KEEP_CHARS);
      // The window is a suffix of the full text, cut just after a '\n' —
      // the wrap-stable boundary.
      expect(text.endsWith(shown)).toBe(true);
      expect(text[text.length - shown.length - 1]).toBe('\n');
    });

    it('seeds the window at mount, before effects run', () => {
      const text = longText(120);
      const { container } = render(TailClampedText, {
        props: { text, expanded: false, testId: 'body' },
      });
      // No flushSync: the init-time seed must window the FIRST render,
      // so a windowing remount with a large retained tail never lays
      // out the full string even once.
      const shown = bodyText(container);
      expect(shown.length).toBeLessThanOrEqual(TAIL_WINDOW_CAP_CHARS);
      expect(text.endsWith(shown)).toBe(true);
    });

    it('keeps rendering the full text while under the cap', async () => {
      const under = longText(50); // ~5k chars
      const { container, rerender } = render(TailClampedText, {
        props: { text: under, expanded: false, testId: 'body' },
      });
      flushSync();
      expect(bodyText(container)).toBe(under);

      // Streaming append past the cap → the window engages.
      const over = under + '\n' + longText(50);
      await rerender({ text: over });
      flushSync();
      const shown = bodyText(container);
      expect(shown.length).toBeLessThan(over.length);
      expect(over.endsWith(shown)).toBe(true);
    });

    it('shows the full text when expanded, even after a collapsed cut', async () => {
      const text = longText(120);
      const { container, rerender } = render(TailClampedText, {
        props: { text, expanded: false, testId: 'body' },
      });
      flushSync();
      expect(bodyText(container).length).toBeLessThan(text.length);

      await rerender({ expanded: true });
      flushSync();
      expect(bodyText(container)).toBe(text);

      // Collapsing again re-windows.
      await rerender({ expanded: false });
      flushSync();
      expect(bodyText(container).length).toBeLessThan(text.length);
    });

    it('resets the window when the text is replaced instead of appended', async () => {
      const { container, rerender } = render(TailClampedText, {
        props: { text: longText(120), expanded: false, testId: 'body' },
      });
      flushSync();
      expect(bodyText(container).length).toBeLessThan(longText(120).length);

      // A dropped retained tail (prune/eviction/overwrite): live tail →
      // shorter rune-trimmed summary.
      await rerender({ text: 'settled summary tail' });
      flushSync();
      expect(bodyText(container)).toBe('settled summary tail');
    });
  });

  it('advances its line slide on every 240Hz frame even under repeated 60Hz presentation timestamps', () => {
    const clock = installFakeRafClock();
    let roCallback: ResizeObserverCallback | null = null;
    const observed: Element[] = [];
    vi.stubGlobal(
      'ResizeObserver',
      class MockResizeObserver {
        constructor(cb: ResizeObserverCallback) {
          roCallback = cb;
        }
        observe(el: Element): void {
          observed.push(el);
        }
        disconnect(): void {}
      },
    );
    try {
      const { container } = render(TailClampedText, {
        props: { text: 'line 1\nline 2\nline 3', expanded: false, testId: 'body' },
      });
      flushSync();
      const outer = container.querySelector<HTMLElement>('[data-testid="body"]')!;
      const inner = outer.firstElementChild as HTMLElement;
      expect(observed).toEqual([inner, outer]);

      const emitSizes = (innerH: number, outerH: number) => {
        roCallback?.(
          [
            { target: inner, borderBoxSize: [{ blockSize: innerH, inlineSize: 400 }] } as unknown as ResizeObserverEntry,
            { target: outer, borderBoxSize: [{ blockSize: outerH, inlineSize: 400 }] } as unknown as ResizeObserverEntry,
          ],
          {} as ResizeObserver,
        );
      };
      const inlineTranslateY = (el: HTMLElement): number => {
        const match = /^translateY\(([-\d.]+)px\)$/.exec(el.style.transform);
        return match ? Number(match[1]) : 0;
      };

      // Establish 240Hz display cadence on the shared observer, then set up a
      // clamped baseline (3 lines = 60px) and grow by one 20px line to arm a 20px slide.
      const interval = 1000 / 240;
      const timestampInterval = 1000 / 60;
      for (let i = 0; i < 6; i++) observeDisplayFrameStepMs(interval);
      emitSizes(60, 60);
      emitSizes(80, 60);
      expect(inlineTranslateY(inner)).toBe(20);

      // Advance across a full 60Hz tick boundary (4 delivered 240Hz frames, 3 of
      // which repeat the previous presentation timestamp). Every single frame must
      // move the slide strictly closer to 0.
      let prevY = inlineTranslateY(inner);
      let repeatedTicksObserved = 0;
      let lastTs = -1;
      for (let i = 0; i < 6; i++) {
        const ts = Math.floor((clock.now() + interval) / timestampInterval) * timestampInterval;
        if (ts === lastTs) repeatedTicksObserved += 1;
        lastTs = ts;
        clock.tick(interval, ts);
        const nextY = inlineTranslateY(inner);
        expect(nextY).toBeLessThan(prevY);
        prevY = nextY;
      }
      expect(repeatedTicksObserved).toBeGreaterThanOrEqual(3);
    } finally {
      clock.restore();
      vi.unstubAllGlobals();
    }
  });

  it('bounds frame 1 of a slide to a single frame even after a slow ~49ms mount frame polluted shared cadence', () => {
    const clock = installFakeRafClock();
    let roCallback: ResizeObserverCallback | null = null;
    vi.stubGlobal(
      'ResizeObserver',
      class MockResizeObserver {
        constructor(cb: ResizeObserverCallback) {
          roCallback = cb;
        }
        observe(): void {}
        disconnect(): void {}
      },
    );
    try {
      const { container } = render(TailClampedText, {
        props: { text: 'line 1\nline 2\nline 3', expanded: false, testId: 'body' },
      });
      flushSync();
      const outer = container.querySelector<HTMLElement>('[data-testid="body"]')!;
      const inner = outer.firstElementChild as HTMLElement;
      const emitSizes = (innerH: number, outerH: number) => {
        roCallback?.(
          [
            { target: inner, borderBoxSize: [{ blockSize: innerH, inlineSize: 400 }] } as unknown as ResizeObserverEntry,
            { target: outer, borderBoxSize: [{ blockSize: outerH, inlineSize: 400 }] } as unknown as ResizeObserverEntry,
          ],
          {} as ResizeObserver,
        );
      };
      const inlineTranslateY = (el: HTMLElement): number => {
        const match = /^translateY\(([-\d.]+)px\)$/.exec(el.style.transform);
        return match ? Number(match[1]) : 0;
      };

      // Simulate one slow 49ms layout frame during timeline mount seeding shared cadence.
      observeDisplayFrameStepMs(49, 49);

      // Arm one 19.5px line slide, then advance a single normal 60Hz (16.67ms) frame.
      emitSizes(58.5, 58.5);
      emitSizes(78, 58.5);
      expect(inlineTranslateY(inner)).toBe(19.5);

      clock.tick(1000 / 60);
      // One 60Hz frame drains 35% of 19.5px -> ~12.75px (dy ~-6.75px),
      // never a 49ms teleport down to 5.25px (dy -14.25px).
      expect(inlineTranslateY(inner)).toBeGreaterThanOrEqual(12);
    } finally {
      clock.restore();
      vi.unstubAllGlobals();
    }
  });
});
