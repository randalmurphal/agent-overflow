// Real-Chromium suite for a textarea fitted to its text: it stands as
// tall as the text up to most of its scroller, grows as text is typed,
// and never shrinks a height the person gave it.

import { afterEach, describe, expect, it } from 'vitest';
import { FIT_MAX_SHARE, fitTextarea } from './fitTextarea';

const made: HTMLElement[] = [];
afterEach(() => {
  for (const el of made.splice(0)) el.remove();
});

function mountIn(text: string, scrollerHeight = 600): { area: HTMLTextAreaElement; destroy: () => void } {
  const scroller = document.createElement('div');
  scroller.setAttribute('data-pane-scroller', '');
  scroller.style.cssText = `height: ${scrollerHeight}px; overflow: auto; width: 400px;`;
  const area = document.createElement('textarea');
  area.rows = 8;
  area.style.cssText = 'width: 100%; box-sizing: border-box; line-height: 20px; font-size: 14px; padding: 4px; border: 1px solid;';
  area.value = text;
  scroller.appendChild(area);
  document.body.appendChild(scroller);
  made.push(scroller);
  const { destroy } = fitTextarea(area);
  return { area, destroy };
}

const lines = (n: number) => Array.from({ length: n }, (_, i) => `line ${i}`).join('\n');

describe('a fitted textarea', () => {
  it('opens as tall as its text, with nothing to scroll', () => {
    const { area } = mountIn(lines(15));
    expect(area.scrollHeight).toBeLessThanOrEqual(area.clientHeight);
    expect(area.offsetHeight).toBeGreaterThan(15 * 20);
  });

  it('stops at its share of the scroller and scrolls inside past it', () => {
    const { area } = mountIn(lines(200), 500);
    expect(area.offsetHeight).toBe(Math.floor(500 * FIT_MAX_SHARE));
    expect(area.scrollHeight).toBeGreaterThan(area.clientHeight);
  });

  it('keeps its rows for a short text', () => {
    const { area } = mountIn('one line');
    expect(area.style.height).toBe('');
  });

  it('grows as text is typed and keeps a taller height the person dragged it to', () => {
    const { area } = mountIn(lines(2));
    const before = area.offsetHeight;
    area.value = lines(14);
    area.dispatchEvent(new Event('input'));
    expect(area.offsetHeight).toBeGreaterThan(before);
    area.style.height = '400px';
    area.value = lines(3);
    area.dispatchEvent(new Event('input'));
    expect(area.offsetHeight).toBe(400);
  });
});
