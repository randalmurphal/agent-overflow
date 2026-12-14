import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  READING_ANCHOR_UNSTABLE_ATTR,
  measureReadingAnchorShift,
  readingAnchorContainsOffset,
  sampleReadingAnchor,
} from './readingAnchor';

// happy-dom reports zero geometry, so every rect in this suite is stubbed.
// Rects are the ONLY input the module reads besides the hit test, which
// makes stubbing them a faithful model rather than a shortcut.
function stubRect(el: Element, top: number, width = 800, height = 100): void {
  vi.spyOn(el, 'getBoundingClientRect').mockImplementation(
    () => ({ top, left: 0, width, height, bottom: top + height, right: width, x: 0, y: top, toJSON: () => ({}) }) as DOMRect,
  );
}

function makeScroller(): { scroller: HTMLElement; row: HTMLElement; inner: HTMLElement } {
  const scroller = document.createElement('div');
  const row = document.createElement('div');
  const inner = document.createElement('p');
  row.appendChild(inner);
  scroller.appendChild(row);
  document.body.appendChild(scroller);
  stubRect(scroller, 0);
  return { scroller, row, inner };
}

let hit: Element | null = null;

beforeEach(() => {
  hit = null;
  vi.spyOn(document, 'elementFromPoint').mockImplementation(() => hit);
});

afterEach(() => {
  vi.restoreAllMocks();
  document.body.innerHTML = '';
});

describe('sampleReadingAnchor', () => {
  it('records the hit element offset from its own row top', () => {
    const { scroller, row, inner } = makeScroller();
    stubRect(row, -300); // row top 300px above the viewport top
    stubRect(inner, -40);
    hit = inner;

    const anchor = sampleReadingAnchor({ scroller, row, scrollTop: 300, previous: null });

    expect(anchor).not.toBeNull();
    expect(anchor?.rowEl).toBe(row);
    expect(anchor?.rowHeight).toBe(100);
    expect(anchor?.scrollTop).toBe(300);
    expect(anchor?.anchorEl).toBe(inner);
    expect(anchor?.intraRowOffset).toBe(260); // -40 - (-300)
    expect(anchor?.offsetWithinAnchor).toBe(41); // (0 + 0 + 1) - (-40)
    expect(anchor?.anchorHeight).toBe(100);
  });

  it('rejects a hit outside the measured row', () => {
    const { scroller, row } = makeScroller();
    hit = scroller;
    expect(sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null })).toBeNull();
  });

  it('returns null when the hit IS the row (no sub-row information)', () => {
    // The row wrapper's offset from its own top is identically zero and can
    // never change, so such an anchor could only ever report a zero shift.
    // Rejecting it at sample time keeps "we have an anchor" meaningful.
    const { scroller, row } = makeScroller();
    stubRect(row, -300);
    hit = row;
    expect(sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null })).toBeNull();
  });

  it('returns null when nothing is painted at the point', () => {
    const { scroller, row } = makeScroller();
    hit = null;
    expect(sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null })).toBeNull();
  });

  it('returns null for a zero-sized scroller (hidden pane, unmeasured mount)', () => {
    const { scroller, row, inner } = makeScroller();
    vi.spyOn(scroller, 'getBoundingClientRect').mockReturnValue(
      { top: 0, left: 0, width: 0, height: 0, bottom: 0, right: 0, x: 0, y: 0, toJSON: () => ({}) } as DOMRect,
    );
    hit = inner;
    expect(sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null })).toBeNull();
  });

  it('hit-tests one px inside the content box, at the horizontal center', () => {
    const { scroller, row, inner } = makeScroller();
    vi.spyOn(scroller, 'getBoundingClientRect').mockReturnValue(
      { top: 120, left: 40, width: 800, height: 600, bottom: 720, right: 840, x: 40, y: 120, toJSON: () => ({}) } as DOMRect,
    );
    Object.defineProperty(scroller, 'clientTop', { value: 3, configurable: true });
    stubRect(row, 0);
    stubRect(inner, 0);
    hit = inner;

    sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null });

    expect(document.elementFromPoint).toHaveBeenCalledWith(440, 124); // left + width/2, top + clientTop + 1
  });

  it('returns null when the hit sits inside a container marked data-reading-anchor-unstable', () => {
    const { scroller, row, inner } = makeScroller();
    const volatile = document.createElement('div');
    volatile.setAttribute(READING_ANCHOR_UNSTABLE_ATTR, '');
    const volatileBlock = document.createElement('p');
    volatile.appendChild(volatileBlock);
    row.appendChild(volatile);
    stubRect(row, -300);
    stubRect(inner, -200);
    stubRect(volatile, -60);
    stubRect(volatileBlock, -40);

    hit = volatileBlock;
    expect(sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null })).toBeNull();

    hit = volatile;
    expect(sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null })).toBeNull();

    // Sibling content outside the unstable container remains eligible.
    hit = inner;
    const stableAnchor = sampleReadingAnchor({ scroller, row, scrollTop: 0, previous: null });
    expect(stableAnchor?.anchorEl).toBe(inner);
  });
});

describe('measureReadingAnchorShift', () => {
  function sample() {
    const { scroller, row, inner } = makeScroller();
    stubRect(row, -300, 800, 400);
    stubRect(inner, -40);
    hit = inner;
    const anchor = sampleReadingAnchor({ scroller, row, scrollTop: 300, previous: null })!;
    return { row, inner, anchor };
  }

  it('keeps the same fraction of a rewrapped paragraph even if its last lines disappear', () => {
    const { row, inner, anchor } = sample();
    // The reading point is 41% down a paragraph which now ends above it.
    stubRect(row, -300, 2000, 340);
    stubRect(inner, -40, 2000, 40);
    expect(measureReadingAnchorShift(anchor)).toBeCloseTo(-24.6);
  });

  it('ignores a change below the reading point at the same wrap width', () => {
    const { row, inner, anchor } = sample();
    stubRect(row, -300, 800, 450);
    stubRect(inner, -40, 800, 150);
    expect(measureReadingAnchorShift(anchor)).toBe(0);
  });

  it('reports intra-row movement, ignoring movement of the row itself', () => {
    const { row, inner, anchor } = sample();
    // Sampled: row at -300, anchor at -40 → intraRowOffset 260.
    // Now the whole row moved down 500px (rows above it grew, already
    // compensated exactly by the engine) AND 30px appeared inside the row
    // above the anchor. Only the 30 is ours to report.
    stubRect(row, 200);
    stubRect(inner, 490);

    expect(measureReadingAnchorShift(anchor)).toBe(30);
  });

  it('reports zero when nothing moved inside the row', () => {
    const { anchor } = sample();
    expect(measureReadingAnchorShift(anchor)).toBe(0);
  });

  it('reports negative for a shrink above the reading position', () => {
    const { inner, anchor } = sample();
    stubRect(inner, -90);
    expect(measureReadingAnchorShift(anchor)).toBe(-50);
  });

  it.each([
    ['returns null once the anchor element leaves the DOM', 'inner'],
    ['returns null once the row element leaves the DOM', 'row'],
  ] as const)('%s', (_, removed) => {
    const elements = sample();
    elements[removed].remove();
    const { anchor } = elements;
    expect(measureReadingAnchorShift(anchor)).toBeNull();
  });
});

describe('readingAnchorContainsOffset', () => {
  it('stays true while undelivered travel remains within the sampled element bounds', () => {
    const anchor = { scrollTop: 1500, offsetWithinAnchor: 100, anchorHeight: 800 };
    expect(readingAnchorContainsOffset(anchor, 1500)).toBe(true);
    expect(readingAnchorContainsOffset(anchor, 1501)).toBe(true);
    expect(readingAnchorContainsOffset(anchor, 1400)).toBe(true);
    expect(readingAnchorContainsOffset(anchor, 2199)).toBe(true);
    expect(readingAnchorContainsOffset(anchor, 1399)).toBe(false);
    expect(readingAnchorContainsOffset(anchor, 2200)).toBe(false);
  });
});
