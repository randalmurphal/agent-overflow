import { mount, unmount, untrack, type Component } from 'svelte';
import type { LucideProps } from '@lucide/svelte';

export type LucideIconComponent = Component<LucideProps>;

export interface ResolvedLucideMask {
  readonly nameClass: string;
  readonly maskClass: string;
  readonly maskId: string;
}

/** Build the inline box size style for a square icon span. */
export function maskIconStyle(size: number): string {
  return `width:${size}px;height:${size}px`;
}

// Per-(IconComponent, strokeWidth) cache of resolved same-document mask sprite
// metadata. Probing each distinct lucide icon component once extracts the
// `ao-lucide-N` mask class and `lucide-<name>` class registered by the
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
    // Re-probe if the sprite root or its stylesheet was removed (e.g. a test
    // cleared body/head) so @lucide/svelte reattaches both.
    if (
      cached === null
      || (
        document.getElementById(cached.maskId) !== null
        && document.querySelector('style[data-mask-sprite-styles="lucide"]') !== null
      )
    ) {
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
        let maskClass = '';
        let nameClass = '';
        for (const cls of span.classList) {
          if (cls.startsWith('ao-lucide-')) {
            maskClass = cls;
          } else if (cls.startsWith('lucide-') && cls !== 'lucide-icon') {
            nameClass = cls;
          }
        }
        if (maskClass) {
          result = {
            nameClass,
            maskClass,
            maskId: maskClass,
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
