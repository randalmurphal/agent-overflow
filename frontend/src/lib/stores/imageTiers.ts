// Display-density tiers for the images markdown paints, and the one
// measurement that picks them.
//
// The backend serves a local or forge image at a ladder width
// (GetLocalImage, FetchForgeAttachment): the smallest tier at least the
// display width in device pixels, or the original above the ladder. A
// handful of widths then serve every pane and device pixel ratio, and each
// is derived and cached once. A host asks for the tier its box needs and
// moves up when the box grows; it never moves down, because the bytes it
// holds already cover a narrower box.
//
// Measurement is one module-level ResizeObserver shared by every image
// host, plus one `matchMedia` listener that re-dispatches the last widths
// when the device pixel ratio changes (browser zoom, a move to another
// display). No host reads layout itself: a synchronous width read in a
// mount effect forces layout in the frame the virtualizer is mounting rows
// (docs/architecture/timeline-rendering.md#markdown-and-media).

import { isCompactLayout } from './layoutMode.svelte';
import { createAnimationFrameBatcher } from '../utils/animationFrameBatcher';
import { createStore } from '../utils/store.svelte';
import { IMAGE_TIER_WIDTHS as DERIVE_WIDTHS } from '../generated/storeConstants';

/**
 * The ladder, in device pixels: `internal/attachment/derive.go`
 * (`DeriveWidths`), generated, so a request never falls between two tiers
 * the backend derives.
 */
export const IMAGE_TIER_WIDTHS: readonly number[] = DERIVE_WIDTHS;

/**
 * The tier that serves a box `cssWidth` CSS pixels wide at
 * `devicePixelRatio`: the smallest ladder width at least
 * `ceil(cssWidth * devicePixelRatio)`. 0, the original, for a box wider
 * than the ladder or a width that is not positive.
 */
export function imageTierFor(cssWidth: number, devicePixelRatio: number): number {
  if (!(cssWidth > 0)) return 0;
  const ratio = devicePixelRatio > 0 ? devicePixelRatio : 1;
  const device = Math.ceil(cssWidth * ratio);
  for (const width of IMAGE_TIER_WIDTHS) {
    if (width >= device) return width;
  }
  return 0;
}

/** Whether `candidate` serves more pixels than `current`; 0, the original, is the top. */
export function isHigherImageTier(candidate: number, current: number): boolean {
  if (current === 0) return false;
  return candidate === 0 || candidate > current;
}

/**
 * The widest variant a full-size view (the lightbox, Copy Image) decodes on
 * this device: 0, the original, on a desktop layout; the top ladder tier on
 * compact, where a phone's webview decoding a 50 megapixel original can
 * take the page down. The backend's derivative pixel cap bounds that tier
 * further. A save never decodes, so it always takes the original.
 */
export function fullSizeMaxWidth(): number {
  return isCompactLayout() ? IMAGE_TIER_WIDTHS[IMAGE_TIER_WIDTHS.length - 1]! : 0;
}

// Elements markdown and sanitized HTML render inline. An inline box has no
// content width of its own (a ResizeObserver reports it as 0x0), so an
// image inside a link or emphasis is bounded by the block around it.
const INLINE_TAGS = new Set([
  'A', 'ABBR', 'B', 'BDI', 'BDO', 'CITE', 'CODE', 'DEL', 'DFN', 'EM', 'I', 'INS', 'KBD',
  'MARK', 'Q', 'S', 'SAMP', 'SMALL', 'SPAN', 'STRIKE', 'STRONG', 'SUB', 'SUP', 'TT', 'U', 'VAR',
]);

/**
 * The element whose content box bounds an image hosted at `element`: the
 * nearest ancestor that is not an inline element, usually the paragraph.
 * The image's own wrapper is `w-fit`, so its width follows the image
 * rather than the space the image may fill. A DOM walk, not a layout read.
 */
export function imageBoxContainer(element: Element): Element | null {
  let current = element.parentElement;
  while (current && INLINE_TAGS.has(current.tagName)) current = current.parentElement;
  return current;
}

type BoxCallback = (cssWidth: number) => void;

interface ObservedBox {
  callbacks: Set<BoxCallback>;
  /** The last content-box width reported for the element; null before the first. */
  width: number | null;
}

// Owns the shared observer and the ratio listener.
const store = createStore();
const boxes = store.collection(new Map<Element, ObservedBox>());
const observer = store.value<ResizeObserver | null>(() => null);
// Removes the ratio query's listener; set while any element is observed.
const stopRatioWatch = store.value<(() => void) | null>(() => null);

// A cache hit can replace the chip immediately. Doing that during resize
// delivery would resize the paragraph and its enclosing virtual row after
// the browser has measured them. Publish width changes in the DOM phase.
const frames = createAnimationFrameBatcher('markdown image widths');
const pending = store.collection(new Set<ObservedBox>());
const frame = store.value<number | undefined>(() => undefined);

function cancelFrame(): void {
  if (frame.current === undefined) return;
  frames.cancel(frame.current);
  frame.current = undefined;
}
store.onReset(cancelFrame);

/**
 * Reports changes to the content width in CSS pixels and device pixel ratio.
 * Images in the same paragraph share one measurement. A later subscriber
 * joins the pending frame or gets the last published width immediately.
 *
 * Returns the function that stops this callback.
 */
export function observeImageBox(element: Element, callback: BoxCallback): () => void {
  let box = boxes.get(element);
  if (!box) {
    box = { callbacks: new Set(), width: null };
    boxes.set(element, box);
    if (observer.current) store.lifetime.observe(observer.current, element);
    else observer.current = store.lifetime.observe(new ResizeObserver(dispatchResize), element);
    if (!stopRatioWatch.current) watchDevicePixelRatio();
  }
  box.callbacks.add(callback);
  if (box.width !== null && !pending.has(box)) callback(box.width);
  const held = box;
  return () => {
    if (!held.callbacks.delete(callback) || held.callbacks.size > 0) return;
    if (pending.delete(held) && pending.size === 0) cancelFrame();
    boxes.delete(element);
    observer.current?.unobserve(element);
    if (boxes.size === 0) unwatchDevicePixelRatio();
  };
}

function dispatchResize(entries: ResizeObserverEntry[]): void {
  for (const entry of entries) {
    const box = boxes.get(entry.target);
    if (!box || box.width === entry.contentRect.width) continue;
    box.width = entry.contentRect.width;
    pending.add(box);
  }
  if (pending.size) frame.current ??= frames.request(publishWidths);
}

function publishWidths(): void {
  frame.current = undefined;
  try {
    for (const box of pending) publish(box);
  } finally {
    pending.clear();
  }
}

function publish(box: ObservedBox): void {
  if (box.width === null) return;
  for (const callback of box.callbacks) callback(box.width);
}

// A resolution query matches one ratio, so it fires once when the ratio
// leaves it; the listener re-arms at the new ratio.
function watchDevicePixelRatio(): void {
  if (typeof matchMedia !== 'function') return;
  const query = matchMedia(`(resolution: ${globalThis.devicePixelRatio || 1}dppx)`);
  stopRatioWatch.current = store.lifetime.listen(query, 'change', handleRatioChange);
}

function unwatchDevicePixelRatio(): void {
  stopRatioWatch.current?.();
  stopRatioWatch.current = null;
}

function handleRatioChange(): void {
  unwatchDevicePixelRatio();
  if (boxes.size === 0) return;
  watchDevicePixelRatio();
  for (const box of boxes.values()) {
    if (!pending.has(box)) publish(box);
  }
}

/**
 * Most recent tier per image identity, so a remount (a scroll away and
 * back, the side chat forked from a thread) can read the cache in the frame
 * it mounts, before anything is measured. Bounded like the media cache it
 * indexes; least recently remembered first.
 */
const lastTiers = store.collection(new Map<string, number>());
export const IMAGE_TIER_MEMO_MAX_ENTRIES = 512;

export function rememberImageTier(key: string, tier: number): void {
  lastTiers.delete(key);
  lastTiers.set(key, tier);
  if (lastTiers.size <= IMAGE_TIER_MEMO_MAX_ENTRIES) return;
  const oldest = lastTiers.keys().next();
  if (!oldest.done) lastTiers.delete(oldest.value);
}

export function lastImageTier(key: string): number | undefined {
  return lastTiers.get(key);
}

/**
 * Report `cssWidth` as if the observer had measured it, for every observed
 * element or only `element`. happy-dom lays nothing out, so a component
 * test drives measurement through this.
 */
export function __reportImageBoxForTest(cssWidth: number, element?: Element): void {
  for (const [target, box] of boxes) {
    if (element && target !== element) continue;
    box.width = cssWidth;
    publish(box);
  }
}
