/**
 * Shared stylesheet classes for ChatView columns and activity panels.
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

const registered = new Map<string, string>();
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

export function composerHeightClass(heightPx: number): string {
  return heightClass(heightPx, 'composer');
}

export function composerJumpHeightClass(heightPx: number): string {
  return heightClass(heightPx, 'composer-jump');
}

export function activityHeightClass(heightPx: number): string {
  return heightClass(heightPx, 'activity');
}

function heightClass(heightPx: number, target: 'composer' | 'composer-jump' | 'activity'): string {
  const px = Math.max(0, Math.round(heightPx));
  const prefix = target === 'composer' ? 'ao-ch' : target === 'composer-jump' ? 'ao-jh' : 'ao-ah';
  const className = `${prefix}-${px}`;
  if (typeof document === 'undefined') return className;
  const sheet = ensureStyleRoot();
  if (!registered.has(className)) {
    const rule = `.${className}{--${target}-height:${px}px}`;
    registered.set(className, rule);
    sheet.appendChild(document.createTextNode(rule));
  }
  return className;
}
