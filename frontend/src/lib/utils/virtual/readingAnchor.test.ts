import { describe, it, expect, onTestFinished, beforeEach, afterEach, vi } from 'vitest';
import { invalidateReadingRow, setReadingPrefix } from '../readingPrefix';
import { createLifetime } from '../lifetime';
import { createEngine } from './engine';
import * as readingEdge from '../findReadingEdge';
import {
  READING_ANCHOR_UNSTABLE_ATTR,
  createReadingTracker,
  measureReadingAnchorShift,
  sampleReadingAnchor,
} from './readingAnchor';

// happy-dom provides no layout, so supply the rectangles and hit tests.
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

function sampleAt(scroller: HTMLElement, row: HTMLElement, rowDepth: number) {
  return sampleReadingAnchor({ scroller, row, rowDepth, rowRect: row.getBoundingClientRect() });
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

describe('reading across consecutive measurements', () => {
  it.each(['above', 'below'])('counts only the next change %s the line when layout gets ahead of sampling', (where) => {
    const { scroller, row, inner } = makeScroller();
    const engine = createEngine({ itemCount: 1, estimate: { at: () => 1200 }, bufferSize: 0 });
    engine.applyViewportResize(100);
    engine.applyMeasurements([[0, 1200]]);
    engine.applyScroll(500);
    const life = createLifetime();
    onTestFinished(life.dispose);
    const tracker = createReadingTracker({
      engine, life, rows: new Map([[0, row]]), indices: new WeakMap([[row, 0]]),
      onReflow: vi.fn(), resample: vi.fn(),
    });
    hit = inner;
    stubRect(row, -500, 800, 1200.25);
    stubRect(inner, -40);
    tracker.sample(scroller, 500, true);

    stubRect(row, -500, 800, 1260);
    stubRect(inner, 20);
    const first = engine.applyMeasurements([[0, 1260]], tracker.reference(500));
    expect(first?.compensation?.delta).toBe(60);
    engine.noteScrollOffset(560);
    // Before the post-layout sample another 50 px has appeared. The
    // browser cannot hit-test the intermediate 1260 px layout anymore.
    stubRect(row, -560, 800, 1310);
    stubRect(inner, where === 'above' ? 10 : -40);
    tracker.sample(scroller, 560, true);
    const next = engine.applyMeasurements([[0, 1310]], tracker.reference(560));
    expect(next?.compensation?.delta ?? 0).toBe(where === 'above' ? 50 : 0);
  });
});

describe('sampleReadingAnchor', () => {
  it('records the hit element offset from its own row top', () => {
    const { scroller, row, inner } = makeScroller();
    stubRect(row, -300); // row top 300px above the viewport top
    stubRect(inner, -40);
    hit = inner;

    const anchor = sampleAt(scroller, row, 300);

    expect(anchor).not.toBeNull();
    expect(anchor?.rowEl).toBe(row);
    expect(anchor?.sampledHeight).toBe(100);
    expect(anchor?.rowDepth).toBe(300);
    expect(anchor?.block.el).toBe(inner);
    expect(anchor?.block.top).toBe(260); // -40 - (-300)
    expect(anchor?.point).toBe(301); // one pixel inside the viewport
    expect(anchor?.block.height).toBe(100);
  });

  it('rejects a hit outside the measured row', () => {
    const { scroller, row } = makeScroller();
    hit = scroller;
    expect(sampleAt(scroller, row, 0)).toBeNull();
  });

  it('checks the identity of the finished item the wheel entered and excludes the open suffix', () => {
    const { scroller, row, inner } = makeScroller();
    inner.setAttribute(READING_ANCHOR_UNSTABLE_ATTR, '');
    const [first, second, open] = [0, 1, 2].map(() => document.createElement('li'));
    inner.append(first, second, open);
    setReadingPrefix(inner, second);
    stubRect(row, -300);
    stubRect(first, -120);
    stubRect(second, -20);
    hit = open;
    expect(sampleAt(scroller, row, 300)).toBeNull();
    hit = second;
    const anchor = sampleAt(scroller, row, 300)!;
    expect(anchor.above?.el).toBe(first);
    invalidateReadingRow(first);
    stubRect(first, -150);
    expect(measureReadingAnchorShift(anchor, 260)).toBeNull();
    expect(measureReadingAnchorShift(anchor)).toBe(0);
  });

  it('returns null when the hit IS the row (no sub-row information)', () => {
    // The row wrapper's offset from its own top is identically zero and can
    // never change, so such an anchor could only ever report a zero shift.
    // Rejecting it at sample time keeps "we have an anchor" meaningful.
    const { scroller, row } = makeScroller();
    stubRect(row, -300);
    hit = row;
    expect(sampleAt(scroller, row, 0)).toBeNull();
  });

  it('returns null when nothing is painted at the point', () => {
    const { scroller, row } = makeScroller();
    hit = null;
    expect(sampleAt(scroller, row, 0)).toBeNull();
  });

  it('returns null for a zero-sized scroller (hidden pane, unmeasured mount)', () => {
    const { scroller, row, inner } = makeScroller();
    vi.spyOn(scroller, 'getBoundingClientRect').mockReturnValue(
      { top: 0, left: 0, width: 0, height: 0, bottom: 0, right: 0, x: 0, y: 0, toJSON: () => ({}) } as DOMRect,
    );
    hit = inner;
    expect(sampleAt(scroller, row, 0)).toBeNull();
  });

  it('hit-tests one px inside the content box, at the horizontal center', () => {
    const { scroller, row, inner } = makeScroller();
    vi.spyOn(scroller, 'getBoundingClientRect').mockReturnValue(
      { top: 120, left: 40, width: 800, height: 600, bottom: 720, right: 840, x: 40, y: 120, toJSON: () => ({}) } as DOMRect,
    );
    Object.defineProperty(scroller, 'clientTop', { value: 3, configurable: true });
    stubRect(row, 0, 900);
    stubRect(inner, 0);
    hit = inner;

    sampleAt(scroller, row, 0);

    expect(document.elementFromPoint).toHaveBeenCalledWith(440, 124); // left + width/2, top + clientTop + 1
  });

  it('samples the visible row when a wider WebKit scroller is clipped', () => {
    const { scroller, row, inner } = makeScroller();
    stubRect(scroller, 0, 2049);
    stubRect(row, -300, 560);
    stubRect(inner, -40, 560);
    hit = inner;

    sampleAt(scroller, row, 300);

    expect(document.elementFromPoint).toHaveBeenCalledWith(280, 1);
  });

  it('keeps the sample inside the window when both row and scroller extend past it', () => {
    const { scroller, row, inner } = makeScroller();
    const wide = window.innerWidth * 3;
    stubRect(scroller, 0, wide);
    stubRect(row, -300, wide);
    stubRect(inner, -40, wide);
    hit = inner;

    sampleAt(scroller, row, 300);

    expect(document.elementFromPoint).toHaveBeenCalledWith(window.innerWidth / 2, 1);
  });

  it('uses the block below a gap even if the caret lands at the end of the previous block', () => {
    const { scroller, row, inner } = makeScroller();
    const group = document.createElement('div');
    const next = document.createElement('p');
    const link = document.createElement('a');
    link.textContent = 'Previous';
    inner.append(link);
    group.append(inner, next);
    row.append(group);
    stubRect(row, -300);
    stubRect(group, -300);
    stubRect(inner, -105);
    stubRect(next, 8);
    hit = group;
    vi.spyOn(readingEdge, 'caretAt').mockReturnValue({ node: link.firstChild!, offset: 8 });
    const sample = () => sampleAt(scroller, row, 300)!;

    const anchor = sample();
    expect(anchor.block.el).toBe(next);
    stubRect(next, 28);
    expect(measureReadingAnchorShift({ ...anchor }, 294)).toBe(20); // start of gap
    expect(measureReadingAnchorShift({ ...anchor }, 293)).toBe(0); // preceding line
    expect(measureReadingAnchorShift({ ...anchor }, 307)).toBe(20); // following line
    stubRect(next, 8);
    next.setAttribute(READING_ANCHOR_UNSTABLE_ATTR, '');
    expect(sample().block.el).toBe(group);
    next.removeAttribute(READING_ANCHOR_UNSTABLE_ATTR);

    // While the edge is in whitespace, a change in the paragraph's own
    // height on rewrap is entirely below it.
    stubRect(row, -300, 600);
    stubRect(next, -33, 600, 250);
    expect(measureReadingAnchorShift(anchor)).toBe(-41);
  });

  it('counts whitespace between blocks as a gap and stops at intervening text', () => {
    const { scroller, row, inner } = makeScroller();
    const earlier = document.createElement('p');
    const separation = document.createTextNode(' ');
    row.prepend(earlier, separation, document.createComment(''));
    stubRect(row, -300);
    stubRect(earlier, -116);
    stubRect(inner, -2);
    hit = inner;
    const sample = () => sampleAt(scroller, row, 300)!;
    expect(sample().above?.el).toBe(earlier);
    separation.data = 'A line between them.';
    expect(sample().above).toBeNull();
  });

  it('does not use a transient or detached preceding block as a reference', () => {
    const { scroller, row, inner } = makeScroller();
    const earlier = document.createElement('div');
    row.prepend(earlier);
    stubRect(row, -300);
    stubRect(earlier, -116);
    stubRect(inner, -2);
    hit = inner;
    const anchor = () => sampleAt(scroller, row, 300)!;
    earlier.setAttribute(READING_ANCHOR_UNSTABLE_ATTR, '');
    expect(anchor().above).toBeNull();
    earlier.removeAttribute(READING_ANCHOR_UNSTABLE_ATTR);
    const sample = anchor();
    earlier.remove();
    expect(measureReadingAnchorShift(sample, 270)).toBeNull();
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
    expect(sampleAt(scroller, row, 0)).toBeNull();

    hit = volatile;
    expect(sampleAt(scroller, row, 0)).toBeNull();

    // Sibling content outside the unstable container remains eligible.
    hit = inner;
    const stableAnchor = sampleAt(scroller, row, 0);
    expect(stableAnchor?.block.el).toBe(inner);
  });
});

describe('measureReadingAnchorShift', () => {
  function sample() {
    const { scroller, row, inner } = makeScroller();
    stubRect(row, -300, 800, 400);
    stubRect(inner, -40);
    hit = inner;
    const anchor = sampleAt(scroller, row, 300)!;
    return { row, inner, anchor };
  }

  it('keeps the same fraction of a rewrapped paragraph even if its last lines disappear', () => {
    const { row, inner, anchor } = sample();
    // The reading point is 41% down a paragraph which now ends above it.
    stubRect(row, -300, 2000, 340);
    stubRect(inner, -40, 2000, 40);
    expect(measureReadingAnchorShift(anchor)).toBeCloseTo(-24.6);
  });

  it.each([
    ['keeps the text below a partly visible placeholder fixed', 600, -200],
    ['keeps progress when a placeholder fills the viewport', 70, -150],
  ] as const)('%s', (_, viewport, expected) => {
    const { scroller, row, inner } = makeScroller();
    const source = document.createElement('pre');
    inner.setAttribute('data-reading-anchor-reflow', '');
    inner.append(source);
    stubRect(scroller, 0, 800, viewport);
    stubRect(row, -300, 800, 1000);
    stubRect(inner, -299, 800, 400);
    hit = source;
    const anchor = sampleAt(scroller, row, 300)!;
    expect(anchor.block.el).toBe(inner);

    const drawing = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    inner.replaceChildren(drawing);
    stubRect(inner, -299, 800, 200);
    expect(measureReadingAnchorShift(anchor)).toBe(expected);
    hit = drawing;
    stubRect(inner, -100, 800, 200);
    expect(sampleAt(scroller, row, 300)?.block.el).toBe(inner);
  });

  it('includes growth of the sampled block only once the reading point has passed it', () => {
    const { inner, anchor } = sample();
    stubRect(inner, -40, 800, 140);
    // The inset puts the sample 41 px into a 100 px block at depth 300.
    for (const depth of [258, 259, 300, 301, 358]) {
      expect(measureReadingAnchorShift({ ...anchor }, depth)).toBe(0);
    }
    expect(measureReadingAnchorShift(anchor, 359)).toBe(40);
  });

  it('ignores a change below the reading point at the same wrap width', () => {
    const { row, inner, anchor } = sample();
    stubRect(row, -300, 800, 450);
    stubRect(inner, -40, 800, 150);
    expect(measureReadingAnchorShift(anchor)).toBe(0);
  });

  it('reports intra-row movement, ignoring movement of the row itself', () => {
    const { row, inner, anchor } = sample();
    // Sampled: row at -300, anchor at -40 → block.top 260.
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
