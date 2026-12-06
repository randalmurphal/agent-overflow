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

function setup() {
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
    revision: 0 as number | undefined,
    writes: [] as number[],
    placed: [] as [number, string][],
  };
  const maxTop = () => Math.max(0, engine.getTotalSize() - VIEWPORT_PX);
  const convergence = createIndexScrollConvergence({
    engine,
    keys: () => state.keys,
    headerSize: () => 0,
    footerSize: () => 0,
    scroller: () => ({ scrollHeight: engine.getTotalSize(), clientHeight: VIEWPORT_PX }),
    viewportTop: () => state.top,
    readerInputRevision: () => state.revision,
    applyScrollTarget: (top) => {
      state.writes.push(top);
      state.top = Math.max(0, Math.min(top, maxTop()));
    },
    noteScrollTopWritten: (top, kind) => state.placed.push([top, kind]),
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

  it('writes the destination target and forwards the readback as a placement', () => {
    const { state, convergence } = setup();
    convergence.start('row-30', 30);
    expect(state.writes).toEqual([30 * ROW_PX]);
    expect(state.placed).toEqual([[30 * ROW_PX, 'place']]);
    expect(convergence.isActive()).toBe(true);

    // A landed, unchanged target writes nothing.
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
    convergence.clear();
  });

  it('re-converges when a compensated row above the destination remeasures', () => {
    const { state, convergence, resizeAbove } = setup();
    convergence.start('row-30', 30, { align: 'start' });
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX, 30 * ROW_PX + 50]);
    expect(convergence.isActive()).toBe(true);
    convergence.clear();
  });

  it('dies on motion it did not cause instead of fighting it', () => {
    const { engine, state, convergence } = setup();
    convergence.start('row-30', 30);
    engine.applyMeasurements([[10, ROW_PX + 50]]);
    state.top += 200; // a reader gesture or follow write
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
    expect(convergence.isActive()).toBe(false);
  });

  it('cancels mid-convergence when the reader-input revision changes', () => {
    const { state, convergence, resizeAbove } = setup();
    convergence.start('row-30', 30);
    state.revision = 1;
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
    expect(convergence.isActive()).toBe(false);
  });

  it('ignores reader-input revisions when the host has none', () => {
    const { state, convergence, resizeAbove } = setup();
    state.revision = undefined;
    convergence.start('row-30', 30);
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX, 30 * ROW_PX + 50]);
    convergence.clear();
  });

  it('follows its destination row by key across a head splice and dies when it is removed', () => {
    const { engine, state, convergence } = setup();
    convergence.start('row-30', 30);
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
    convergence.start('row-30', 30);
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
    convergence.start('row-30', 30);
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
    convergence.start('row-30', 30);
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
    convergence.start('row-30', 30);
    expect(vi.getTimerCount()).toBeGreaterThan(0);
    convergence.clear();
    expect(convergence.isActive()).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
    resizeAbove(10, ROW_PX + 50);
    convergence.converge();
    expect(state.writes).toEqual([30 * ROW_PX]);
  });
});
