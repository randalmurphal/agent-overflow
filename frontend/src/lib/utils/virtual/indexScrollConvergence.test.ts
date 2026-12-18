import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createEngine } from './engine';
import {
  createIndexScrollConvergence,
  INDEX_SCROLL_MAX_PASSES,
  INDEX_SCROLL_SETTLE_FRAMES,
  INDEX_SCROLL_SETTLE_MS,
} from './indexScrollConvergence';

const ROWS = 100;
const ROW_PX = 100;
const VIEWPORT_PX = 500;

function setup(header = 0, footer = 0) {
  const engine = createEngine({
    itemCount: ROWS,
    estimate: { at: () => ROW_PX },
    bufferSize: 0,
    renderAll: false,
  });
  engine.applyViewportResize(VIEWPORT_PX);
  engine.applyMeasurements(Array.from({ length: ROWS }, (_, index) => [index, ROW_PX] as const));
  const state = {
    keys: Array.from({ length: ROWS }, (_, index): unknown => `row-${index}`),
    top: 0,
    revision: 0,
    writes: [] as number[],
  };
  const contentHeight = () => header + engine.getTotalSize() + footer;
  const convergence = createIndexScrollConvergence({
    engine,
    heldPosition(key) {
      const index = state.keys.indexOf(key);
      return index < 0 ? undefined : index;
    },
    rowStart: () => header,
    contentHeight,
    scroller: () => ({ scrollHeight: contentHeight(), clientHeight: VIEWPORT_PX }),
    viewportTop: () => state.top,
    readerInputRevision: () => state.revision,
    applyScrollTarget: (top) => {
      state.writes.push(top);
      state.top = Math.max(0, Math.min(top, contentHeight() - VIEWPORT_PX));
      return state.top;
    },
  });
  /** A row above the viewport resizes and the adapter compensates it. */
  function resizeAbove(index: number, size: number): void {
    const delta = size - engine.sizeAt(index);
    engine.applyMeasurements([[index, size]]);
    state.top += delta;
    convergence.noteCompensation(delta);
  }
  return { engine, state, convergence, resizeAbove };
}

describe('createIndexScrollConvergence', () => {
  beforeEach(() => {
    vi.useFakeTimers({
      toFake: ['setTimeout', 'clearTimeout', 'requestAnimationFrame', 'cancelAnimationFrame'],
    });
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it.each([
    // The header takes 60px of the initial viewport. Row 4 spans [460, 560).
    [4, 'start', -20, 0, 440],
    [4, 'end', 0, 0, 60],
    [4, 'center', 0, 0, 260],
    [4, 'nearest', 0, 0, 60],
    [4, 'nearest', 0, 600, 460],
    [0, 'nearest', 0, 15, 15],
    [0, 'start', -45, 0, 15],
    [0, 'start', -90, 0, 0],
    // The final row ends at 10,060. The footer adds 80px of scroll range.
    [99, 'start', 0, 0, 9640],
    [99, 'end', 0, 0, 9560],
    [99, 'end', 60, 0, 9620],
  ] as const)('aligns row %i by %s with offset %i from %i', (index, align, offset, from, top) => {
    const { state, convergence } = setup(60, 80);
    state.top = from;
    convergence.start(state.keys[index], { align, offset });
    expect(state.writes).toEqual([top]);
  });

  it('clamps each alignment to zero on a short list', () => {
    const { state, engine, convergence } = setup(60, 80);
    engine.applyLength(2);
    for (const align of ['start', 'end', 'center', 'nearest'] as const) {
      convergence.start(state.keys[1], { align });
    }
    expect(state.writes).toEqual([0, 0, 0, 0]);
  });

  it('writes the destination once when the readback reaches it', () => {
    const { state, convergence } = setup();
    convergence.start('row-30');
    expect(state.writes).toEqual([30 * ROW_PX]);
    expect(state.top).toBe(30 * ROW_PX);
    expect(convergence.isActive()).toBe(true);

    // A landed, unchanged target writes nothing.
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
    convergence.clear();
  });

  it('re-converges when a compensated row above the destination remeasures', () => {
    const { state, convergence, resizeAbove } = setup();
    convergence.start('row-30', { align: 'start' });
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX, 30 * ROW_PX + 50]);
    expect(convergence.isActive()).toBe(true);
    convergence.clear();
  });

  it('dies on motion it did not cause instead of fighting it', () => {
    const { engine, state, convergence } = setup();
    convergence.start('row-30');
    engine.applyMeasurements([[10, ROW_PX + 50]]);
    state.top += 200; // a reader gesture or follow write
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
    expect(convergence.isActive()).toBe(false);
  });

  it('cancels mid-convergence when the reader-input revision changes', () => {
    const { state, convergence, resizeAbove } = setup();
    convergence.start('row-30');
    state.revision = 1;
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
    expect(convergence.isActive()).toBe(false);
  });

  it('follows its destination row by key across a head splice and dies when it is removed', () => {
    const { engine, state, convergence } = setup();
    convergence.start('row-30');
    state.keys = ['new-0', 'new-1', ...state.keys];
    engine.applyLength(ROWS + 2, 2);
    engine.applyMeasurements([[0, ROW_PX], [1, ROW_PX]]);
    state.top += 2 * ROW_PX;
    convergence.noteCompensation(2 * ROW_PX);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX, 32 * ROW_PX]);

    state.keys = state.keys.filter((key) => key !== 'row-30');
    convergence.converge();
    expect(convergence.isActive()).toBe(false);
  });

  it('waits out the settle floor and then rendered frames before ending', () => {
    const { convergence } = setup();
    convergence.start('row-30');
    vi.advanceTimersByTime(INDEX_SCROLL_SETTLE_MS - 1);
    expect(convergence.isActive()).toBe(true);
    vi.advanceTimersByTime(1);
    for (let frame = 1; frame < INDEX_SCROLL_SETTLE_FRAMES; frame++) {
      expect(convergence.isActive()).toBe(true);
      vi.advanceTimersToNextFrame();
    }
    expect(convergence.isActive()).toBe(true);
    vi.advanceTimersToNextFrame();
    expect(convergence.isActive()).toBe(false);
  });

  it('renews the settle window on each writing pass', () => {
    const { convergence, resizeAbove } = setup();
    convergence.start('row-30');
    vi.advanceTimersByTime(INDEX_SCROLL_SETTLE_MS - 1);
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    // The first window would have ended, frames included, by now.
    vi.advanceTimersByTime(INDEX_SCROLL_SETTLE_MS - 1);
    expect(convergence.isActive()).toBe(true);
    convergence.clear();
  });

  it('stops after the pass budget', () => {
    const { state, convergence, resizeAbove } = setup();
    convergence.start('row-30');
    for (let pass = 1; pass < INDEX_SCROLL_MAX_PASSES; pass++) {
      resizeAbove(10, ROW_PX + pass * 10);
      convergence.converge();
    }
    expect(state.writes).toHaveLength(INDEX_SCROLL_MAX_PASSES);
    expect(convergence.isActive()).toBe(true);
    resizeAbove(10, ROW_PX + 1000);
    convergence.converge();
    expect(state.writes).toHaveLength(INDEX_SCROLL_MAX_PASSES);
    expect(convergence.isActive()).toBe(false);
  });

  it('clear drops the navigation and its settle timers', () => {
    const { state, convergence, resizeAbove } = setup();
    convergence.start('row-30');
    expect(vi.getTimerCount()).toBeGreaterThan(0);
    convergence.clear();
    expect(convergence.isActive()).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
  });
});
