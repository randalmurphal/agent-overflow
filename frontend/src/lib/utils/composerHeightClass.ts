/**
 * Shared stylesheet classes for `--composer-height` on ChatView columns.
 *
 * Why a generated CSS class rather than inline `style="--composer-height: Npx"`:
 * In WebKit, setting a CSS custom property inline on an ancestor allocates a
 * fresh `StyleCustomPropertyData` pointer on every mount/write, which inherits
 * into every descendant of the pane and causes 100% cache misses in
 * `MatchedDeclarationsCache` (retaining un-evicted `RenderStyle`,
 * `Style::CachedImage`, and `CubicBezierTimingFunction` entries across pane
 * open/close and thread switches). Publishing `--composer-height` through a
 * shared stylesheet class keeps WebKit's `StyleCustomPropertyData` and
 * `MatchedDeclarationsCache` shared across mounts.
 */

const registered = new Map<number, string>();
let styleRoot: HTMLStyleElement | undefined;

function ensureStyleRoot(): HTMLStyleElement {
  if (styleRoot === undefined || !styleRoot.isConnected) {
    styleRoot = document.createElement('style');
    styleRoot.setAttribute('data-composer-height-styles', '');
    let rules = '';
    for (const rule of registered.values()) rules += rule;
    if (rules !== '') styleRoot.textContent = rules;
    document.head.appendChild(styleRoot);
  }
  return styleRoot;
}

/**
 * Register (idempotently, keyed by rounded non-negative px) a `.ao-ch-N`
 * stylesheet rule defining `--composer-height: Npx` and return its class name.
 */
export function composerHeightClass(heightPx: number): string {
  const px = Math.max(0, Math.round(heightPx));
  const className = `ao-ch-${px}`;
  if (typeof document === 'undefined') return className;
  if (registered.has(px)) {
    ensureStyleRoot();
    return className;
  }
  const rule = `.${className}{--composer-height:${px}px}`;
  const sheet = ensureStyleRoot();
  registered.set(px, rule);
  sheet.appendChild(document.createTextNode(rule));
  return className;
}
