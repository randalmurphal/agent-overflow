import { shiftWithContent } from './ledger';
import type { StandaloneVirtualizerScrollHost } from '../virtual/types';

export type ListAnchor = 'offset' | 'row' | 'row-or-start';

/** A list without bottom follow chooses what stays fixed as rows change. */
export function standaloneScrollHost(
  scroller: () => HTMLElement | undefined,
  anchor: ListAnchor,
  options: Pick<StandaloneVirtualizerScrollHost, 'trackReadingAnchor' | 'readerInputRevision'> = {},
): StandaloneVirtualizerScrollHost {
  // An index target can be corrected over several frames. Native scrolling
  // may already be ahead of the DOM when any of those corrections lands.
  function moveTo(top: number, liveTop?: number): void {
    const el = scroller();
    if (el) shiftWithContent(el, top - (liveTop ?? el.scrollTop));
  }

  return {
    kind: 'standalone',
    applyScrollTarget: moveTo,
    readerInputRevision: options.readerInputRevision,
    trackReadingAnchor: anchor === 'offset' ? () => false : options.trackReadingAnchor,
    onCompensation: anchor === 'offset' ? undefined : (change, liveTop) => {
      if (anchor === 'row-or-start' && liveTop === 0 && change.delta > 0) return 'place';
      moveTo(change.target, liveTop);
      return 'shift';
    },
  };
}
