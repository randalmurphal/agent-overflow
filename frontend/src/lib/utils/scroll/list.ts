import { resolveScrollDestination } from './layout';
import { watchReaderScrollInput } from './readerInput';
import { shiftWithContent } from './ledger';
import type { ScrollDestination } from './types';
import type { StandaloneListConnection, StandaloneVirtualizerScrollHost } from '../virtual/types';

export type ListAnchor = 'offset' | 'row' | 'row-or-start';

type Scroller = () => HTMLElement | undefined;
type Options = Pick<StandaloneVirtualizerScrollHost, 'trackReadingAnchor'>;
type RowHost = StandaloneVirtualizerScrollHost & Pick<StandaloneListConnection, 'preserveScrollAnchor'>;

/** Only a list that holds rows can refine its anchor after layout. */
export function standaloneScrollHost(scroller: Scroller, anchor: 'row', options?: Options): RowHost;
export function standaloneScrollHost(scroller: Scroller, anchor: ListAnchor, options?: Options): StandaloneVirtualizerScrollHost | RowHost;
export function standaloneScrollHost(scroller: Scroller, anchor: ListAnchor, options: Options = {}): StandaloneVirtualizerScrollHost | RowHost {
  let revision = 0;
  let list: StandaloneListConnection | undefined;
  const host = {
    kind: 'standalone',
    connect(connection) {
      list = connection;
      return () => { if (list === connection) list = undefined; };
    },
    applyScrollTarget(to: ScrollDestination) {
      const el = scroller();
      if (!el) return;
      const target = resolveScrollDestination(el, to);
      // A scrollbar drag and an index placement are both authored writes.
      // Publish the readback before the scroll event can look like travel.
      shiftWithContent(el, target - el.scrollTop);
      list?.noteScrollTopWritten(el.scrollTop, 'place');
    },
    readerInputRevision: () => revision,
    watchReaderInput(el) {
      return watchReaderScrollInput(el, () => el, () => { revision++; });
    },
    trackReadingAnchor: anchor === 'offset' ? () => false : options.trackReadingAnchor,
    onCompensation: anchor === 'offset' ? undefined : (change, liveTop) => {
      if (anchor === 'row-or-start' && liveTop === 0 && change.delta > 0) return 'place';
      const el = scroller();
      if (el) shiftWithContent(el, change.target - liveTop);
      return 'shift';
    },
  } satisfies StandaloneVirtualizerScrollHost;
  if (anchor !== 'row') return host;
  return {
    ...host,
    preserveScrollAnchor(delta: number) {
      if (delta) list?.preserveScrollAnchor(delta);
    },
  };
}
