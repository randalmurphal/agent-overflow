/**
 * Same-document mask sprite: one hidden <svg> of <mask> elements paired with
 * one shared `<style data-mask-sprite-styles="">` stylesheet whose `.ao-mi-N`
 * classes reference `url(#ao-mi-N)`; the shared `.lucide-icon`/`.mask-icon`
 * rule in app.css owns size/position/repeat.
 *
 * Why not `mask-image: url(data:image/svg+xml,...)`:
 * Blink builds an isolated SVG document (internal page, LocalDOMWindow and
 * its full singleton roster) per distinct image URI, and sprite fragments do
 * not dedupe (measured 2026-08-25: 47 icon URIs held ~57 such documents alive,
 * pinning near-empty 128KB Oilpan pages).
 *
 * Why a generated CSS class rather than inline `mask-image: url(#id)`:
 * WebKit bypasses `inlineStyleCache` when `mask-image: url(#...)` is placed
 * in an element's inline `style` attribute, retaining an un-evicted
 * `Style::CachedImage` and `MatchedDeclarationsCache` entry on every icon
 * mount. Moving the declaration to a shared stylesheet class keeps WebKit
 * flat across mount/unmount cycles while preserving Blink's zero-SVG-document
 * same-document `<mask>` win.
 *
 * Mechanics: masks are `mask-type: alpha` (same semantics the data URIs had
 * under mask-mode: match-source), with maskUnits + maskContentUnits both
 * objectBoundingBox and the content wrapped in `scale(1/viewBox)` so the
 * shape stretches to the span's box. The spans are square and app.css uses
 * `mask-size: 100% 100%` to avoid a macOS WKWebView `contain` sizing bug.
 */

interface SpriteEntry {
  id: string; // 'ao-mi-N', also the CSS class name
  markup: string; // the <mask> outerHTML-equivalent, kept for root rebuilds
  rule: string; // `.ao-mi-N{-webkit-mask-image:url(#ao-mi-N);mask-image:url(#ao-mi-N)}`
}

const SVG_NS = 'http://www.w3.org/2000/svg';
const entries = new Map<string, SpriteEntry>();
let root: SVGSVGElement | undefined;
let styleRoot: HTMLStyleElement | undefined;
let seq = 0;

function ensureRoot(): SVGSVGElement {
  if (root === undefined || !root.isConnected) {
    root = document.createElementNS(SVG_NS, 'svg');
    root.setAttribute('width', '0');
    root.setAttribute('height', '0');
    root.setAttribute('aria-hidden', 'true');
    root.setAttribute('data-mask-sprite', '');
    root.style.position = 'absolute';
    // A replaced root would orphan every registered mask, so rebuild them all.
    let markup = '';
    for (const e of entries.values()) markup += e.markup;
    if (markup !== '') root.innerHTML = markup;
    document.body.appendChild(root);
  }
  return root;
}

function ensureStyleRoot(): HTMLStyleElement {
  if (styleRoot === undefined || !styleRoot.isConnected) {
    styleRoot = document.createElement('style');
    styleRoot.setAttribute('data-mask-sprite-styles', '');
    // A replaced sheet would orphan every registered mask class, so rebuild them all.
    let rules = '';
    for (const e of entries.values()) rules += e.rule;
    if (rules !== '') styleRoot.textContent = rules;
    document.head.appendChild(styleRoot);
  }
  return styleRoot;
}

/**
 * Register (idempotently, keyed) a mask shape and its shared stylesheet rule,
 * returning the CSS class name (`ao-mi-N`) to place on the icon span.
 *
 * @param key      stable identity for the shape (e.g. `tool:terminal`)
 * @param viewBoxW natural width of the shape's coordinate space
 * @param viewBoxH natural height of the shape's coordinate space
 * @param attrs    presentation attributes for the content group
 *                 (e.g. `fill="none" stroke="black" stroke-width="2"`)
 * @param body     inner SVG markup in viewBox coordinates
 */
export function maskSpriteClass(
  key: string,
  viewBoxW: number,
  viewBoxH: number,
  attrs: string,
  body: string,
): string {
  const hit = entries.get(key);
  if (hit !== undefined) {
    ensureRoot();
    ensureStyleRoot();
    return hit.id;
  }
  const id = `ao-mi-${seq++}`;
  const markup =
    `<mask id="${id}" maskUnits="objectBoundingBox" maskContentUnits="objectBoundingBox" style="mask-type:alpha">` +
    `<g transform="scale(${1 / viewBoxW} ${1 / viewBoxH})" ${attrs}>${body}</g></mask>`;
  const rule = `.${id}{-webkit-mask-image:url(#${id});mask-image:url(#${id})}`;
  const spriteEl = ensureRoot();
  const styleEl = ensureStyleRoot();
  const entry: SpriteEntry = { id, markup, rule };
  entries.set(key, entry);
  spriteEl.insertAdjacentHTML('beforeend', markup);
  styleEl.appendChild(document.createTextNode(rule));
  return entry.id;
}
