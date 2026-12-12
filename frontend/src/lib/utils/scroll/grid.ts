import type { SampledPosition } from './position';
import { createStore } from '../store.svelte';

// The engine's actual scroll lattice is not necessarily a CSS or device
// pixel: browser zoom introduces a third scale. Measure a private scroller,
// never move the reader's viewport to discover a capability.
export class ScrollGrid {
  // Whole-pixel flooring needs exact deltas. Other grids center interior
  // samples in an accepted interval. Those encodings are mutually exclusive.
  constructor(
    readonly quantum: number,
    readonly readbackError = 0,
    private readonly encoding: 'floor' | number = 0,
  ) {
    if (!Number.isFinite(quantum) || quantum <= 0 || !Number.isFinite(readbackError) || readbackError < 0
      || (encoding !== 'floor' && !Number.isFinite(encoding))) {
      throw new RangeError('Invalid scroll grid');
    }
  }

  matches(other: ScrollGrid | null): boolean {
    return other !== null && this.quantum === other.quantum && this.encoding === other.encoding;
  }

  // WKWebView floors the DOM position but independently rounds the native
  // delta. Send the displacement both accept, including for backward shifts.
  applyScrollDelta(el: HTMLElement, delta: number): number {
    const step = this.encoding === 'floor' ? Math.floor(delta) : delta;
    sendDelta(el, step);
    return step;
  }

  applyRelativePosition(el: HTMLElement, before: number, target: number, sample?: SampledPosition): number {
    let position = sample ?? target;
    if (position !== target && this.encoding !== 'floor') position += this.encoding;
    const step = this.applyScrollDelta(el, position - before);
    return step === 0 ? before : el.scrollTop;
  }
}

const TRANSITIONS = 16;
const SEARCH_STEPS = 24;

/** Pure calibration seam; read steps an isolated scroller from `from` to `requested` and returns its readback. */
export function measureScrollGrid(read: (requested: number, from: number) => number): ScrollGrid {
  if (read(0, 0) !== 0) throw new Error('Scroll grid calibration must start at zero');
  let previous = 0;
  let boundary = 0;
  let searchWidth = 1;
  let firstPosition = 0;
  let offsetSum = 0;
  const positions: number[] = [];
  for (let event = 0; event <= TRANSITIONS; event++) {
    let low = boundary;
    let high = low + searchWidth;
    let accepted = read(high, previous);
    while (accepted <= previous && high < 4096) {
      searchWidth *= 2;
      high = low + searchWidth;
      accepted = read(high, previous);
    }
    if (!Number.isFinite(accepted) || accepted <= previous) {
      throw new Error('Scroll grid calibration could not advance its private scroller');
    }
    for (let step = 0; step < SEARCH_STEPS; step++) {
      const middle = (low + high) / 2;
      const value = read(middle, previous);
      if (value > previous) high = middle;
      else low = middle;
    }
    boundary = high;
    const position = read(high, previous);
    positions.push(position);
    if (event === 0) firstPosition = position;
    offsetSum += boundary - position;
    searchWidth = Math.max(position - previous, 1 / 64) * 2;
    previous = position;
  }
  // Averaging multiple accepted positions avoids treating a readback's
  // limited precision (Android reports 1/32px) as the rendering quantum.
  const quantum = (previous - firstPosition) / TRANSITIONS;
  const offset = offsetSum / (TRANSITIONS + 1) + quantum / 2;
  const readbackError = Math.max(...positions.map((position, index) =>
    Math.abs(position - (index + 1) * quantum)));
  // Only replace fractional deltas when exact whole steps land and a
  // fractional request above either step lands on that same pixel.
  const floorsCssPixels = quantum === 1 && readbackError === 0
    && read(1, 0) === 1 && read(1.75, 0) === 1
    && read(1, 2) === 1 && read(1.75, 2) === 1;
  const writeOffset = Math.abs(offset) < quantum * 1e-5 ? 0 : offset;
  return new ScrollGrid(quantum, readbackError, floorsCssPixels ? 'floor' : writeOffset);
}

function sendDelta(el: HTMLElement, delta: number): void {
  if (delta !== 0) el.scrollBy({ top: delta, behavior: 'instant' });
}
/** Only an explicit takeover or resetting the private probe may overwrite live travel. */
export function claimScrollPosition(el: HTMLElement, top: number): number {
  const original = el.style.scrollBehavior;
  const suppress = original !== '' && original !== 'auto';
  if (suppress) el.style.scrollBehavior = 'auto';
  try {
    el.scrollTop = top;
    return el.scrollTop;
  } finally {
    if (suppress) el.style.scrollBehavior = original;
  }
}

interface DocumentGrid {
  dirty: boolean;
  ratio: number;
  visualScale: number;
  inlineZoom: string;
  computedZoom: string;
  grid: ScrollGrid | null;
}
const store = createStore();
// Each document's grid, with its resize listeners on the store's lifetime.
const documents = store.value(() => new WeakMap<Document, DocumentGrid>());

/** One cached measurement per document/scale, with no per-frame DOM geometry reads. */
export function documentScrollGrid(doc: Document): ScrollGrid {
  const win = doc.defaultView;
  if (!win) throw new Error('Scroll grid requires a document with a window');
  let state = documents.current.get(doc);
  if (!state) {
    state = {
      dirty: true,
      ratio: 0,
      visualScale: 1,
      inlineZoom: '',
      computedZoom: '',
      grid: null,
    };
    documents.current.set(doc, state);
    const ownedState = state;
    const markDirty = () => { ownedState.dirty = true; };
    store.lifetime.listen(win, 'resize', markDirty, { passive: true });
    store.lifetime.listen(win.visualViewport, 'resize', markDirty, { passive: true });
  }
  const ratio = win.devicePixelRatio;
  const visualScale = win.visualViewport?.scale ?? 1;
  const inlineZoom = doc.documentElement.style.zoom ?? '';
  if (
    state.grid
    && !state.dirty
    && state.ratio === ratio
    && state.visualScale === visualScale
    && state.inlineZoom === inlineZoom
  ) {
    return state.grid;
  }
  const computedZoom = win.getComputedStyle(doc.documentElement).zoom ?? '';
  if (
    state.grid
    && state.ratio === ratio
    && state.visualScale === visualScale
    && state.inlineZoom === inlineZoom
    && state.computedZoom === computedZoom
  ) {
    state.dirty = false;
    return state.grid;
  }
  const scroller = doc.createElement('div');
  const content = doc.createElement('div');
  scroller.style.cssText = 'all:initial;position:fixed;left:-10000px;top:0;width:1px;height:1px;overflow:scroll;visibility:hidden;pointer-events:none;contain:strict;scroll-behavior:auto;';
  content.style.cssText = 'all:initial;display:block;width:1px;height:8192px;';
  scroller.appendChild(content);
  doc.documentElement.appendChild(scroller);
  try {
    const grid = measureScrollGrid((requested, from) => {
      const current = scroller.scrollTop;
      const before = current === from ? current : claimScrollPosition(scroller, from);
      sendDelta(scroller, requested - before);
      return scroller.scrollTop;
    });
    state.grid = grid;
    state.ratio = ratio;
    state.visualScale = visualScale;
    state.inlineZoom = inlineZoom;
    state.computedZoom = computedZoom;
    state.dirty = false;
    return grid;
  } finally {
    scroller.remove();
  }
}
