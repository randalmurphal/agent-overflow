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
// block that does not overflow has no fade, as an inactive timeline had.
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

/** Share of the scroll range over which a fade ramps out at either end. */
const RAMP = 0.01;

/** Fade factors (0 none, 1 the full 1.5rem) for a scroll offset. */
export function panXFadeAt(offset: number, maxOffset: number): readonly [start: number, end: number] {
  if (!(maxOffset > 0)) return [0, 0];
  const progress = Math.min(1, Math.max(0, offset / maxOffset));
  return [Math.min(1, progress / RAMP), Math.min(1, (1 - progress) / RAMP)];
}

interface Fader {
  readonly life: Lifetime;
  readonly observer: ResizeObserver;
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
  if (el.style.getPropertyValue(name) === text) return;
  if (text) el.style.setProperty(name, text);
  else el.style.removeProperty(name);
}

function apply(el: HTMLElement): void {
  const [start, end] = el.matches(PAN_X_SELECTOR)
    ? panXFadeAt(Math.abs(el.scrollLeft), el.scrollWidth - el.clientWidth)
    : [0, 0];
  write(el, PAN_X_FADE_START, start);
  write(el, PAN_X_FADE_END, end);
}

function release(state: Fader, block: HTMLElement): void {
  state.blocks.delete(block);
  state.observer.unobserve(block);
  const content = state.contentOf.get(block);
  if (content) {
    state.contentOf.delete(block);
    state.observer.unobserve(content);
  }
}

function install(doc: Document): Fader {
  const life = createLifetime();
  const blocks = new WeakSet<HTMLElement>();
  const contentOf = new WeakMap<HTMLElement, Element>();
  const blockOf = new WeakMap<Element, HTMLElement>();
  const observer: ResizeObserver = life.observe(new ResizeObserver((entries) => {
    for (const entry of entries) {
      const block = blockOf.get(entry.target);
      if (!block || !blocks.has(block)) continue;
      if (!block.isConnected) release(state, block);
      else apply(block);
    }
  }));
  const state: Fader = { life, observer, blocks, contentOf, blockOf };
  life.listen(doc, 'scroll', (event) => {
    const target = event.target;
    if (target instanceof HTMLElement && blocks.has(target)) apply(target);
  }, { capture: true, passive: true });
  return state;
}

/**
 * Start the fade for the page. Idempotent and reference-counted; the
 * returned function releases this caller's hold.
 */
export function installPanXFade(doc: Document = document): () => void {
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
  state.observer.observe(el);
  const content = el.firstElementChild;
  if (content) {
    state.contentOf.set(el, content);
    state.blockOf.set(content, el);
    state.observer.observe(content);
  }
}

/** Stop fading `el` and clear what it was given. */
export function unobservePanX(el: HTMLElement): void {
  const state = fader;
  if (!state || !state.blocks.has(el)) return;
  release(state, el);
  el.style.removeProperty(PAN_X_FADE_START);
  el.style.removeProperty(PAN_X_FADE_END);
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

/**
 * Re-read `el` after its content changed without resizing a box the
 * observer watches (an unwrap toggle, a streamed code line growing).
 * Observing again makes the observer report it once more after the next
 * layout, so this forces no layout of its own.
 */
export function refreshPanX(el: HTMLElement): void {
  const state = fader;
  if (!state || !state.blocks.has(el)) return;
  state.observer.unobserve(el);
  state.observer.observe(el);
}

/** Svelte attachment: `{@attach panXFade}` on a block that pans. */
export function panXFade(el: HTMLElement): () => void {
  observePanX(el);
  return () => unobservePanX(el);
}
