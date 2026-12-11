// Edge fade of the horizontally panning blocks (app.css `.pan-x` rules):
// markdown tables, unwrapped code and inline diff bodies.
//
// The fade widths follow the block's horizontal scroll position. A CSS
// scroll-driven animation (`animation-timeline: scroll(self x)`) used to
// express that without script, but WebKit never frees a scroll timeline's
// source element: every block that carried one stayed alive with its whole
// subtree after it left the document (WKWebView heap: 1,046 detached tables
// and 34,518 cells for 4 mounted tables after six thread switches). This
// module writes the same two values from script instead.
//
// The values are the old keyframes: each edge fades across 1.5rem while
// there is content to reveal on that side, and the fade ramps to nothing
// within the last 1% of the scroll range on the side that has none left. A
// block that does not overflow has no fade, as an inactive timeline had,
// and a pixel from an edge counts as at it (EDGE_SLOP_PX). Nothing runs on
// an engine without the fade's @supports condition.
//
// One ResizeObserver sees every observed block appear, resize, grow and
// leave the document (a detached target reports once more and is then
// unobserved), and one capture-phase scroll listener follows panning. A
// value is written only when it changes, so panning across the middle of a
// wide table writes nothing.
import { createLifetime, type Lifetime } from './lifetime';

/** The blocks app.css pans and fades. Keep in step with the `.pan-x` rules. */
export const PAN_X_SELECTOR =
  '.pan-x, .markdown-body [data-streamdown-table], .markdown-body .streamdown-code-host[data-code-unwrapped] pre';

/** Blocks that pan, or can start panning in place (a code block's unwrap
 * toggle). Observing the wider set lets a toggle take effect without a
 * remount. */
const CANDIDATE_SELECTOR = '.pan-x, [data-streamdown-table], .streamdown-code-host pre';

export const PAN_X_FADE_START = '--pan-x-fade-start';
export const PAN_X_FADE_END = '--pan-x-fade-end';
/** Attribute app.css gates `overscroll-behavior-x: contain` on while a block overflows. */
export const PAN_X_FADE_ATTR = 'data-pan-x-fade';
/** Per-edge attributes app.css gates `.pan-x-frame` overlay fade strips on. */
export const PAN_X_FADE_START_ATTR = 'data-pan-x-fade-start';
export const PAN_X_FADE_END_ATTR = 'data-pan-x-fade-end';
const PAN_X_FRAME_CLASS = 'pan-x-frame';

/** The app.css `@supports` condition for the pan-x edge fade. Where it fails
 * the fade strips are not applied, so the factors are not written either. */
export const PAN_X_FADE_SUPPORTS = 'animation-timeline: scroll(self x)';

/** Share of the scroll range over which a fade ramps out at either end. */
const RAMP = 0.01;

/** Distance from an edge, in CSS px, that counts as at it. Under page zoom
 * Chromium reports a fractional scrollLeft against integer scrollWidth and
 * clientWidth: a box panned to its end stops short of the integer range,
 * and a box overflowing by a fraction of a pixel reports a 1px range. */
const EDGE_SLOP_PX = 1;

/** Fade factors (0 none, 1 the full 1.5rem) for a scroll offset. */
export function panXFadeAt(offset: number, maxOffset: number): readonly [start: number, end: number] {
  if (!(maxOffset > EDGE_SLOP_PX)) return [0, 0];
  const clamped = Math.min(maxOffset, Math.max(0, offset));
  const progress = clamped / maxOffset;
  return [
    clamped <= EDGE_SLOP_PX ? 0 : Math.min(1, progress / RAMP),
    maxOffset - clamped <= EDGE_SLOP_PX ? 0 : Math.min(1, (1 - progress) / RAMP),
  ];
}

interface Fader {
  readonly life: Lifetime;
  /** Created with the first block, which it is owned with. */
  observer: ResizeObserver | null;
  readonly report: ResizeObserverCallback;
  /** Observed blocks, held weakly: a block removed before it was ever
   *  laid out is not reported again, so it may never be released. */
  readonly blocks: WeakSet<HTMLElement>;
  /** A block's content element, observed for growth inside a fixed box. */
  readonly contentOf: WeakMap<HTMLElement, Element>;
  readonly blockOf: WeakMap<Element, HTMLElement>;
}

let fader: Fader | null = null;
let installs = 0;

function write(el: HTMLElement, name: string, value: number): void {
  const text = value === 0 ? '' : String(Math.round(value * 1000) / 1000);
  if (!text && !el.hasAttribute('style')) return;
  if (el.style.getPropertyValue(name) === text) return;
  if (text) el.style.setProperty(name, text);
  else el.style.removeProperty(name);
}

function frameOf(el: HTMLElement): HTMLElement | null {
  const parent = el.parentElement;
  return parent && parent.classList.contains(PAN_X_FRAME_CLASS) ? parent : null;
}

function applyFrame(el: HTMLElement, start: number, end: number): void {
  const frame = frameOf(el);
  if (!frame) return;
  write(frame, PAN_X_FADE_START, start);
  write(frame, PAN_X_FADE_END, end);
  const hasStart = start > 0;
  const hasEnd = end > 0;
  if (hasStart !== frame.hasAttribute(PAN_X_FADE_START_ATTR)) {
    frame.toggleAttribute(PAN_X_FADE_START_ATTR, hasStart);
  }
  if (hasEnd !== frame.hasAttribute(PAN_X_FADE_END_ATTR)) {
    frame.toggleAttribute(PAN_X_FADE_END_ATTR, hasEnd);
  }
}

function apply(el: HTMLElement): void {
  const [start, end] = el.matches(PAN_X_SELECTOR)
    ? panXFadeAt(Math.abs(el.scrollLeft), el.scrollWidth - el.clientWidth)
    : [0, 0];
  const active = start > 0 || end > 0;
  if (active !== el.hasAttribute(PAN_X_FADE_ATTR)) el.toggleAttribute(PAN_X_FADE_ATTR, active);
  applyFrame(el, start, end);
}

function watch(state: Fader, target: Element): void {
  if (state.observer) state.observer.observe(target);
  else state.observer = state.life.observe(new ResizeObserver(state.report), target);
}

function release(state: Fader, block: HTMLElement): void {
  state.blocks.delete(block);
  state.blockOf.delete(block);
  state.observer?.unobserve(block);
  const content = state.contentOf.get(block);
  if (content) {
    state.contentOf.delete(block);
    state.blockOf.delete(content);
    state.observer?.unobserve(content);
  }
}

function install(doc: Document): Fader {
  const life = createLifetime();
  const blocks = new WeakSet<HTMLElement>();
  const contentOf = new WeakMap<HTMLElement, Element>();
  const blockOf = new WeakMap<Element, HTMLElement>();
  const report: ResizeObserverCallback = (entries) => {
    for (const entry of entries) {
      const block = blockOf.get(entry.target);
      if (!block || !blocks.has(block)) continue;
      if (!block.isConnected) release(state, block);
      else apply(block);
    }
  };
  const state: Fader = { life, observer: null, report, blocks, contentOf, blockOf };
  life.listen(doc, 'scroll', (event) => {
    const target = event.target;
    if (target instanceof HTMLElement && blocks.has(target)) apply(target);
  }, { capture: true, passive: true });
  return state;
}

/**
 * Start the fade for the page, on an engine that supports its fade rules.
 * Idempotent and reference-counted; the returned function releases this
 * caller's hold.
 */
export function installPanXFade(doc: Document = document): () => void {
  if (!doc.defaultView?.CSS.supports(PAN_X_FADE_SUPPORTS)) return () => {};
  if (installs === 0) fader = install(doc);
  installs += 1;
  let held = true;
  return () => {
    if (!held) return;
    held = false;
    installs -= 1;
    if (installs > 0 || !fader) return;
    fader.life.dispose();
    fader = null;
  };
}

/** Fade `el` from now on. Its first frame is faded: the observer reports
 * after the layout that places it, before it paints. */
export function observePanX(el: HTMLElement): void {
  const state = fader;
  if (!state || state.blocks.has(el)) return;
  state.blocks.add(el);
  state.blockOf.set(el, el);
  watch(state, el);
  const content = el.firstElementChild;
  if (content) {
    state.contentOf.set(el, content);
    state.blockOf.set(content, el);
    watch(state, content);
  }
}

/** Stop fading `el` and clear what it was given. */
export function unobservePanX(el: HTMLElement): void {
  const state = fader;
  if (!state || !state.blocks.has(el)) return;
  release(state, el);
  el.removeAttribute(PAN_X_FADE_ATTR);
  const frame = frameOf(el);
  if (frame) {
    if (frame.hasAttribute('style')) {
      frame.style.removeProperty(PAN_X_FADE_START);
      frame.style.removeProperty(PAN_X_FADE_END);
    }
    frame.removeAttribute(PAN_X_FADE_START_ATTR);
    frame.removeAttribute(PAN_X_FADE_END_ATTR);
  }
}

/** Observe every candidate block in freshly inserted nodes. */
export function observePanXIn(nodes: Iterable<Node>): void {
  if (!fader) return;
  for (const node of nodes) {
    if (!(node instanceof HTMLElement)) continue;
    if (node.matches(CANDIDATE_SELECTOR)) observePanX(node);
    for (const el of node.querySelectorAll<HTMLElement>(CANDIDATE_SELECTOR)) observePanX(el);
  }
}

/** Stop observing every candidate block in nodes leaving the document.
 *  Paired with `observePanXIn` so engines that do not deliver a post-detach
 *  ResizeObserver callback (e.g. WebKit) still unobserve removed subtrees. */
export function unobservePanXIn(nodes: Iterable<Node>): void {
  if (!fader) return;
  for (const node of nodes) {
    if (!(node instanceof HTMLElement)) continue;
    if (node.matches(CANDIDATE_SELECTOR)) unobservePanX(node);
    for (const el of node.querySelectorAll<HTMLElement>(CANDIDATE_SELECTOR)) unobservePanX(el);
  }
}

/**
 * Re-read `el` after its content changed without resizing a box the
 * observer watches (a streamed code line growing). Observing again makes
 * the observer report it once more after the next layout, so this forces
 * no layout of its own. A block that does not pan now (wrapped code) has
 * nothing to re-read; the box it changes when it starts panning is
 * observed.
 */
export function refreshPanX(el: HTMLElement): void {
  const state = fader;
  if (!state?.observer || !state.blocks.has(el) || !el.matches(PAN_X_SELECTOR)) return;
  state.observer.unobserve(el);
  state.observer.observe(el);
}

/** Svelte attachment: `{@attach panXFade}` on a block that pans. */
export function panXFade(el: HTMLElement): () => void {
  observePanX(el);
  return () => unobservePanX(el);
}
