import { watchReaderScrollInput } from './readerInput';
import { shiftWithContent } from './ledger';
import type { ScrollDestination } from './types';
import type { StandaloneListConnection, StandaloneVirtualizerScrollHost, VirtualizerConnection } from '../virtual/types';

type Release = () => void;
type ObserveList = (list: Pick<VirtualizerConnection, 'subscribeContentGeometry'> | undefined) => Release | undefined;

// Either the scroller or its keyed list may arrive first. Bind geometry
// only for their shared lifetime. Publish the new write recipient before
// subscribing: the geometry replay may immediately place the viewport.
export function createListBinding<List extends VirtualizerConnection>(onDisconnect?: Release) {
  let current: List | undefined;
  let observer: ObserveList | undefined;
  let stop: Release | undefined;

  function replace(next: List | undefined) {
    stop?.();
    if (current) onDisconnect?.();
    current = next;
    stop = observer?.(current);
  }

  function restoreRange() {
    current?.restoreRange();
  }

  return {
    restoreRange,
    resolve(to: ScrollDestination) {
      restoreRange();
      return typeof to === 'number' ? to : to();
    },
    get current() { return current; },
    connect(list: List) {
      replace(list);
      return () => { if (current === list) replace(undefined); };
    },
    observeList(observe: ObserveList) {
      stop?.();
      observer = observe;
      stop = observe(current);
      return () => {
        if (observer !== observe) return;
        stop?.();
        stop = undefined;
        observer = undefined;
      };
    },
  };
}

export type ListAnchor = 'offset' | 'row' | 'row-or-start';

type Scroller = () => HTMLElement | undefined;
type Options = Pick<StandaloneVirtualizerScrollHost, 'trackReadingAnchor'>;
export interface StandaloneListHost extends StandaloneVirtualizerScrollHost {
  observeList(observe: ObserveList): Release;
  restoreRange(): void;
}
type RowHost = StandaloneListHost & Pick<StandaloneListConnection, 'preserveScrollAnchor'>;

/** Only a list that holds rows can refine its anchor after layout. */
export function standaloneScrollHost(scroller: Scroller, anchor: 'row', options?: Options): RowHost;
export function standaloneScrollHost(scroller: Scroller, anchor: ListAnchor, options?: Options): StandaloneListHost | RowHost;
export function standaloneScrollHost(scroller: Scroller, anchor: ListAnchor, options: Options = {}): StandaloneListHost | RowHost {
  let revision = 0;
  const list = createListBinding<StandaloneListConnection>();
  const host = {
    kind: 'standalone',
    connect: list.connect,
    observeList: list.observeList,
    restoreRange: list.restoreRange,
    applyScrollTarget(to: ScrollDestination) {
      const el = scroller();
      if (!el) return;
      const target = list.resolve(to);
      // A scrollbar drag and an index placement are both authored writes.
      // Publish the readback before the scroll event can look like travel.
      shiftWithContent(el, target - el.scrollTop);
      list.current?.noteScrollTopWritten(el.scrollTop, 'place');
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
  } satisfies StandaloneListHost;
  if (anchor !== 'row') return host;
  return {
    ...host,
    preserveScrollAnchor(delta: number) {
      if (delta) list.current?.preserveScrollAnchor(delta);
    },
  };
}
