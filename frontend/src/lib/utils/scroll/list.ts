import { reportReaderNavigation, watchReaderJumps, watchReaderScrollInput } from './readerInput';
import { revealDelta } from './reveal';
import { ScrollbarGeometry } from './overlayScrollbar';
import { claimScrollbarPosition, shiftWithContent } from './ledger';
import type {
  ContentGeometryListener,
  OverlayScrollbarControl,
  ScrollDestination,
  StandaloneListConnection,
  StandaloneVirtualizerScrollHost,
  VirtualizerConnection,
} from './types';

type Release = () => void;

// Either the scroller or its keyed list may arrive first. Bind geometry
// only for their shared lifetime. Publish the new write recipient before
// subscribing: the geometry replay may immediately place the viewport.
export function createListBinding<List extends VirtualizerConnection>(onDisconnect?: Release) {
  let current: List | undefined;
  let observe: (() => Release | undefined) | undefined;
  let stop: Release | undefined;

  function replace(next: List | undefined) {
    const previous = current;
    previous?.restoreRange();
    stop?.();
    current = next;
    if (previous) onDisconnect?.();
    stop = observe?.();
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
    attachViewport(receive: ContentGeometryListener, whileEmpty?: () => Release) {
      const start = () => current ? current.subscribeContentGeometry(receive) : whileEmpty?.();
      stop?.();
      observe = start;
      stop = start();
      return () => {
        if (observe !== start) return;
        stop?.();
        stop = undefined;
        observe = undefined;
      };
    },
  };
}

export type ListAnchor = 'offset' | 'row' | 'row-or-start';

type Scroller = () => HTMLElement | undefined;
type Options = Pick<StandaloneVirtualizerScrollHost, 'trackReadingAnchor'>;
export interface StandaloneListHost extends StandaloneVirtualizerScrollHost {
  readonly scrollbar: OverlayScrollbarControl & { geometry: ScrollbarGeometry };
  /** One viewport owns the list until detached or replaced. */
  attachViewport(receive: ContentGeometryListener, whileEmpty?: () => Release): Release;
  restoreRange(): void;
}
type OffsetHost = StandaloneListHost & {
  dragBy(delta: number): void;
  watchReveals(scroller: HTMLElement): Release;
};
type RowHost = StandaloneListHost & Pick<StandaloneListConnection, 'preserveScrollAnchor' | 'scrollToElement'>;

// Dragging a row moves an offset list. A review diff can refine its row
// anchor after layout. Neither capability belongs to the other host.
export function standaloneScrollHost(scroller: Scroller, anchor: 'offset'): OffsetHost;
export function standaloneScrollHost(scroller: Scroller, anchor: 'row', options?: Options): RowHost;
export function standaloneScrollHost(scroller: Scroller, anchor: ListAnchor, options?: Options): StandaloneListHost | RowHost | OffsetHost;
export function standaloneScrollHost(scroller: Scroller, anchor: ListAnchor, options: Options = {}): StandaloneListHost | RowHost | OffsetHost {
  let revision = 0;
  const list = createListBinding<StandaloneListConnection>();
  const geometry = new ScrollbarGeometry();
  function move(el: HTMLElement, delta: number, kind: 'place' | 'reader') {
    shiftWithContent(el, delta);
    list.current?.noteScrollTopWritten(el.scrollTop, kind);
  }
  const host = {
    kind: 'standalone',
    connect: list.connect,
    attachViewport: list.attachViewport,
    restoreRange: list.restoreRange,
    applyScrollTarget(to) {
      const el = scroller();
      if (el) move(el, list.resolve(to) - el.scrollTop, 'place');
    },
    scrollbar: {
      geometry,
      following: false,
      restoreRange: list.restoreRange,
      begin() { reportReaderNavigation(scroller()); },
      scrollTo(top) {
        const el = scroller();
        if (!el) return;
        const after = claimScrollbarPosition(el, list.resolve(top));
        list.current?.noteScrollTopWritten(after, 'reader');
      },
      end() {},
    },
    publishScroll(top) {
      geometry.handleScroll(top);
      list.current?.handleScroll(Math.max(0, top));
    },
    readerInputRevision: () => revision,
    watchReaderInput(el) {
      return watchReaderScrollInput(el, () => el, () => { revision++; });
    },
    trackReadingAnchor: anchor === 'offset' ? () => false : options.trackReadingAnchor,
    onCompensation: anchor === 'offset' ? undefined : (change, liveTop) => {
      if (anchor === 'row-or-start' && liveTop === 0 && change.delta > 0) return;
      const el = scroller();
      if (el) shiftWithContent(el, change.target - liveTop);
    },
  } satisfies StandaloneListHost;
  if (anchor === 'offset') {
    return {
      ...host,
      dragBy(delta: number) {
        if (!delta) return;
        const el = scroller();
        if (!el) return;
        revision++;
        move(el, delta, 'reader');
      },
      watchReveals(el: HTMLElement) {
        return watchReaderJumps(el, ({ target, align }) => {
          const delta = revealDelta(el.getBoundingClientRect(), target.getBoundingClientRect(), align);
          if (delta) move(el, delta, 'reader');
        });
      },
    };
  }
  if (anchor !== 'row') return host;
  return {
    ...host,
    scrollToElement(target: HTMLElement, align: number | 'nearest') {
      list.current?.scrollToElement(target, align);
    },
    preserveScrollAnchor(delta: number) {
      if (delta) list.current?.preserveScrollAnchor(delta);
    },
  };
}
