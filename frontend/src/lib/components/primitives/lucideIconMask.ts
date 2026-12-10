import { mount, unmount, untrack, type Component } from 'svelte';
import type { LucideProps } from '@lucide/svelte';

export type LucideIconComponent = Component<LucideProps>;

export interface ResolvedLucideMask {
  readonly nameClass: string;
  readonly maskRef: string;
  readonly maskId: string;
}

/** Build the inline box + same-document mask-sprite style for a square icon span. */
export function maskIconStyle(size: number, maskRef: string): string {
  return `width:${size}px;height:${size}px;-webkit-mask-image:${maskRef};mask-image:${maskRef}`;
}

// Per-(IconComponent, strokeWidth) cache of resolved same-document mask sprite
// metadata. Probing each distinct lucide icon component once extracts the
// `url(#ao-lucide-N)` reference and `lucide-<name>` class registered by the
// @lucide/svelte mask-icon patch so mounted <Icon> and hot-path icon call sites
// render a single lightweight <span> directly (1 Svelte component instead of 3,
// zero dynamic $.component() anchors, zero $.rest_props / $.spread_props).
const resolvedCache = new WeakMap<LucideIconComponent, Map<number, ResolvedLucideMask | null>>();

export function resolveLucideMask(
  IconComponent: LucideIconComponent,
  strokeWidth = 2,
): ResolvedLucideMask | null {
  if (typeof document === 'undefined') return null;
  let byStroke = resolvedCache.get(IconComponent);
  const cached = byStroke?.get(strokeWidth);
  if (cached !== undefined) {
    // Re-probe if the sprite root was removed from document.body (e.g. a test
    // cleared body) so @lucide/svelte's ensureSpriteRoot() reattaches the mask.
    if (cached === null || document.getElementById(cached.maskId) !== null) {
      return cached;
    }
  }

  let result: ResolvedLucideMask | null = null;
  untrack(() => {
    const host = document.createElement('div');
    const instance = mount(IconComponent, {
      target: host,
      props: { size: 16, strokeWidth },
    });
    try {
      const span = host.firstElementChild;
      if (
        span instanceof HTMLSpanElement
        && host.childElementCount === 1
        && span.classList.contains('lucide-icon')
      ) {
        const style = span.getAttribute('style') ?? '';
        const match = /mask-image:\s*url\(\s*["']?(#(ao-lucide-\d+))["']?\s*\)/.exec(style);
        if (match) {
          let nameClass = '';
          for (const cls of span.classList) {
            if (cls.startsWith('lucide-') && cls !== 'lucide-icon') {
              nameClass = cls;
              break;
            }
          }
          result = {
            nameClass,
            maskRef: `url(${match[1]})`,
            maskId: match[2],
          };
        }
      }
    } finally {
      void unmount(instance);
    }
  });

  if (!byStroke) {
    byStroke = new Map();
    resolvedCache.set(IconComponent, byStroke);
  }
  byStroke.set(strokeWidth, result);
  return result;
}
