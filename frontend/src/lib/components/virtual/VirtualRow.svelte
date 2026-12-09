<script lang="ts" generics="T">
  import { untrack, type Snippet } from 'svelte';

  // One absolutely-positioned row wrapper for TimelineVirtualizer. The
  // style contract is ported from virtua's ListItem (MIT — see
  // utils/virtual/VIRTUA_LICENSE): `contain: layout style` keeps row
  // layout self-contained, absolute positioning against the engine's
  // offset keeps reflow local, and rows stay `visibility: hidden` until
  // their first measurement so an estimate-placed row is never visible
  // at a wrong position.

  interface Props {
    children: Snippet<[item: T, index: number]>;
    item: T;
    index: number;
    /** Row top in content coordinates (engine geometry). */
    offset: number;
    /** False until the row's first ResizeObserver delivery. */
    measured: boolean;
    /** Observes the element for its lifetime; returns cleanup. MUST be a
     * stable function reference: an inline closure would change identity
     * every parent render and re-run the registration attachment (the
     * unobserve/observe churn the split below exists to avoid). */
    register: (element: HTMLElement) => () => void;
    /** Points measurement bookkeeping at the row's CURRENT index. Same
     * stable-identity requirement as `register`. */
    setRowIndex: (element: HTMLElement, index: number) => void;
    /** False for rows whose estimate is exact (RowEstimate.isExact): no
     * ResizeObserver is attached at all — the engine already treats them
     * as measured. Static per row identity by contract (exactness derives
     * from row kind, and a mode switch that changes it rebuilds the
     * virtualizer). */
    observe?: boolean;
  }

  let { children, item, index, offset, measured, register, setRowIndex, observe = true }: Props = $props();

  // Static-per-lifetime by contract (see Props doc), and it MUST be read
  // untracked: the prop expression is `row.observe` off the parent's
  // windowed `$derived`, so a tracked read would chain the attachments below
  // to every geometry update, re-running them for the whole window (the
  // unobserve/observe churn the observe-once contract exists to prevent,
  // caught by the head-splice registration browser test).
  const shouldObserve = untrack(() => observe);

  // Observe once per element lifetime; cleanup on unmount only.
  function registerRow(element: HTMLElement): (() => void) | undefined {
    if (!shouldObserve) return;
    return register(element);
  }

  // Head splices change a row's index without remounting it (keys are
  // item identity): update the index bookkeeping WITHOUT re-observing.
  // Per the RO spec every observe() schedules a fresh delivery, so
  // re-registering here would buy a spurious O(window) RO burst on every
  // load-older prepend / head-drop prune — exactly when the user is
  // paging at the window edge.
  function trackRowIndex(element: HTMLElement): void {
    if (shouldObserve) setRowIndex(element, index);
  }
</script>

<div
  {@attach registerRow}
  {@attach trackRowIndex}
  data-virtual-row
  style="contain: layout style; position: absolute; width: 100%; left: 0px;"
  style:top="{offset}px"
  style:visibility={measured ? undefined : 'hidden'}
>
  {@render children(item, index)}
</div>
