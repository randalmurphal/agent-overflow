<script lang="ts" module>
  import type { ScrollToIndexAlign } from '../../utils/virtual/types';

  type JumpOptions = { align?: ScrollToIndexAlign; offset?: number };

  /** The handle of a LongListVirtualizer. Indices are indices of `data`;
   * offsets are scroll offsets of the rows the DOM holds. */
  export interface LongListHandle {
    /** Place at the start without tracking the first row by key. A
     * controlled surface ends bottom follow through its controller. */
    scrollToStart(): void;
    scrollToIndex(index: number, opts?: JumpOptions): void;
    /** Jump to the chosen row and wait for its first measurement. Aborting
     * withdraws the wait. The caller checks focus ownership before focusing. */
    scrollToRowForFocus(index: number, signal: AbortSignal): Promise<void>;
    revalidate(): void;
    /** The scroll offset the virtualizer last saw. */
    getScrollOffset(): number;
    /** The scroller's content-box height. */
    getViewportSize(): number;
    /** The row at a scroll offset. */
    findItemIndex(offset: number): number;
    /** Row edges in this range. A row outside it has no scroll offset. */
    rowTop(index: number): number | undefined;
    rowEnd(index: number): number | undefined;
    /** Hit at a distance from the viewport top, including live movement. */
    hitTest(viewportY: number): { index: number; below: boolean } | undefined;
  }
</script>

<script lang="ts" generics="T">
  import { tick, untrack, type Snippet } from 'svelte';
  import TimelineVirtualizer from './TimelineVirtualizer.svelte';
  import {
    fitsWhole,
    HELD_LIMITS,
    heldHeight,
    rangeAround,
    shouldMoveHeld,
    type HeldLimits,
    type HeldRange,
  } from '../../utils/virtual/heldRows';
  import type { VirtualizerScrollHost } from '../../utils/scroll/types';
  import type { RowEstimate } from '../../utils/virtual/types';

  // A TimelineVirtualizer over a list that may be taller than a browser
  // can lay out. The virtualizer holds a contiguous range of rows that
  // fits (utils/virtual/heldRows.ts); scrolling near an end of the range
  // or jumping outside it moves the range. The virtualizer sees the move
  // as a keyed change and keeps the row under the viewport top in place,
  // so scrolling across a move is continuous. A list that fits is passed
  // through as is.
  //
  // Across a data change the range keeps the rows it held, and grows with
  // the list at an end it shares with it. Heights come from the
  // virtualizer's measurements where it has them, else from the estimate.

  interface Props {
    data: readonly T[];
    getKey: (item: T, index: number) => unknown;
    estimate: RowEstimate;
    scrollRef?: HTMLElement;
    renderAll?: boolean;
    /** Compact screens may cover a mounted list without resizing it. */
    shown?: boolean;
    /** The virtualizer's mounted-row plane: a scroll controller's content element. */
    renderPlane?: HTMLDivElement;
    /** Forwarded to the virtualizer; see `VirtualizerScrollHost`. */
    scrollHost: VirtualizerScrollHost;
    onscroll?: (offset: number) => void;
    /** Test seam: smaller limits so a test list can pass them. */
    limits?: HeldLimits;
    children: Snippet<[item: T]>;
  }

  let {
    data,
    getKey,
    estimate,
    scrollRef,
    renderAll = false,
    shown = true,
    renderPlane = $bindable(),
    scrollHost,
    onscroll,
    limits = HELD_LIMITS,
    children: renderRow,
  }: Props = $props();

  let list: ReturnType<typeof TimelineVirtualizer> | undefined = $state();

  // The first visible flush needs mounted rows for focus and hit testing.
  // A compact screen can also uncover this element without a box resize.
  $effect(() => {
    if (shown && scrollRef && scrollHost.kind === 'standalone' && list) untrack(() => list?.revalidate());
  });

  let range: HeldRange = { start: 0, end: 0 };
  let heldCount = 0;

  // A request to hold the rows around a key: a scroll near an end, rows
  // grown past the limit, or a jump. Each request is a new object, and a
  // plan consumes it once. Jump requests carry `jumpInputRevision` so a
  // reader gesture arriving before flush cancels the range move itself
  // instead of leaving the reader teleported onto the jump's slice.
  let request: { key: unknown; jumpInputRevision?: number } | null = $state(null);
  let planned: { key: unknown; jumpInputRevision?: number } | null = null;
  // The last scroll request, to skip asking again for the range already
  // held when a tall row keeps the reader near an end.
  let lastAsked: { key: unknown; total: number } | null = null;

  // Stable identities for the virtualizer's constructor, reading the
  // range its engine holds.
  const localEstimate: RowEstimate = {
    at: (index) => estimate.at(index + range.start),
    isExact: (index) => estimate.isExact?.(index + range.start) ?? false,
  };
  const localKey = (item: T, index: number) => getKey(item, index + range.start);

  const held = $derived.by(() => {
    const items = data;
    const move = request;
    return untrack(() => {
      range = plan(items, move);
      heldCount = items.length;
      return range.start === 0 && range.end === items.length ? items : items.slice(range.start, range.end);
    });
  });

  function plan(
    items: readonly T[],
    move: { key: unknown; jumpInputRevision?: number } | null,
  ): HeldRange {
    const cancelledJump =
      move !== null
      && move.jumpInputRevision !== undefined
      && scrollHost.readerInputRevision() !== move.jumpInputRevision;
    const fresh = move !== null && move !== planned && !cancelledJump;
    planned = move;
    const count = items.length;
    // The inner list applies each plan as it reads its data. Its held
    // positions still describe the previous range throughout this call.
    const inner = list;
    const measured = inner?.measuredSize;
    const sizeAt = (i: number) => measured?.(getKey(items[i], i)) ?? estimate.at(i);
    // The new range uses a subset of the previous heights and the new
    // estimates. Far below the limit this bound needs no key lookups.
    if (fitsWhole(count, i => estimate.at(i), limits.limit - (inner?.heldHeight() ?? 0))
      || (inner && fitsWhole(count, sizeAt, limits.limit))) return { start: 0, end: count };
    if (fresh) {
      const focus = items.findIndex((item, i) => getKey(item, i) === move.key);
      if (focus >= 0) return rangeAround(count, sizeAt, focus, limits.span);
    }
    if (!inner || range.start === range.end) return rangeAround(count, sizeAt, 0, limits.span);

    // Locate the first and last surviving keys in their old order, and
    // the first survivor at or below the old viewport top.
    const previousCount = range.end - range.start;
    const oldTop = inner.heldPosition(inner.keyAt(inner.getScrollOffset()));
    let first = -1;
    let last = -1;
    let top = -1;
    let min = previousCount;
    let max = -1;
    let nearest = previousCount;
    for (let i = 0; i < count; i += 1) {
      const old = inner.heldPosition(getKey(items[i], i));
      if (old === undefined) continue;
      if (old < min) { min = old; first = i; }
      if (old > max) { max = old; last = i; }
      if (oldTop !== undefined && old >= oldTop && old < nearest) { nearest = old; top = i; }
      if (min === 0 && max === previousCount - 1 && nearest === oldTop) break;
    }
    if (first >= 0) {
      const start = range.start === 0 ? 0 : first;
      const end = range.end === heldCount ? count : last + 1;
      const holdsTop = top < 0 || (top >= start && top < end);
      if (start < end && holdsTop && heldHeight(sizeAt, start, end) <= limits.limit) return { start, end };
    }
    return rangeAround(count, sizeAt, Math.max(0, top >= 0 ? top : first), limits.span);
  }

  /** The virtualizer, after it and `held` have taken the current data. */
  function current(): typeof list {
    // Reading the inner data also runs the range plan. Translate an
    // index only after the engine and range.start refer to the same rows.
    list?.reconcile();
    return list;
  }

  function handleScroll(offset: number): void {
    onscroll?.(offset);
    const inner = current();
    if (!inner || range.start === range.end) return;
    const view = { offset, viewport: inner.getViewportSize(), total: inner.getTotalSize() };
    if (!shouldMoveHeld(range, heldCount, view, limits)) return;
    const key = inner.keyAt(offset + view.viewport / 2);
    if (lastAsked && key === lastAsked.key && view.total === lastAsked.total) return;
    lastAsked = { key, total: view.total };
    request = { key };
  }

  let jumpSeq = 0;

  export function scrollToStart(): void {
    jumpSeq++;
    // Hold the beginning now. Zero is reachable even before the new
    // rows mount, and a later prepend must leave the list at zero.
    if (data.length) request = { key: getKey(data[0], 0) };
    current()?.scrollToStart();
  }

  export function scrollToIndex(index: number, opts: JumpOptions = {}): void {
    void placeRow(index, opts);
  }

  function placeRow(index: number, opts: JumpOptions): void | Promise<void> {
    const inner = current();
    if (!inner || data.length === 0) return;
    const seq = ++jumpSeq;
    const target = Math.max(0, Math.min(data.length - 1, index));
    // A move still pending could leave the target behind.
    if (inRange(target) && request === planned) {
      inner.scrollToIndex(target - range.start, opts);
      return;
    }
    const key = getKey(data[target], target);
    const startInputRevision = scrollHost.readerInputRevision();
    request = { key, jumpInputRevision: startInputRevision };
    return tick().then(() => {
      if (seq !== jumpSeq) return;
      if (scrollHost.readerInputRevision() !== startInputRevision) return;
      const local = list?.heldPosition(key);
      if (local !== undefined) list?.scrollToIndex(local, opts);
    });
  }

  export async function scrollToRowForFocus(index: number, signal: AbortSignal): Promise<void> {
    if (signal.aborted || index < 0 || index >= data.length) return;
    const key = getKey(data[index], index);
    // A jump outside the held range defers placement until the range
    // commits. The placement itself mounts the destination on flush.
    const placement = placeRow(index, {});
    if (placement) await placement;
    await tick();
    if (!signal.aborted) await list?.waitForRowMeasurement(key, signal);
  }

  export function revalidate(): void {
    list?.revalidate();
  }

  export function getScrollOffset(): number {
    return list?.getScrollOffset() ?? 0;
  }

  export function getViewportSize(): number {
    return list?.getViewportSize() ?? 0;
  }

  export function findItemIndex(offset: number): number {
    const local = current()?.findItemIndex(offset) ?? 0;
    return local + range.start;
  }

  function inRange(index: number): boolean {
    return index >= range.start && index < range.end;
  }

  export function rowTop(index: number): number | undefined {
    const inner = current();
    return inner && inRange(index) ? inner.getItemOffset(index - range.start) : undefined;
  }

  export function rowEnd(index: number): number | undefined {
    const inner = current();
    // The size store includes the edge after its final row.
    return inner && inRange(index) ? inner.getItemOffset(index - range.start + 1) : undefined;
  }

  export function hitTest(viewportY: number): { index: number; below: boolean } | undefined {
    const inner = current();
    if (!inner || !scrollRef || range.start === range.end) return;
    // Drag scrolling can precede its scroll event by a frame.
    const y = scrollRef.scrollTop + viewportY;
    const local = inner.findItemIndex(y);
    const middle = inner.getItemOffset(local) + inner.sizeAt(local) / 2;
    return { index: range.start + local, below: y > middle };
  }
</script>

<TimelineVirtualizer
  bind:this={list}
  bind:renderPlane
  data={held}
  getKey={localKey}
  {scrollRef}
  estimate={localEstimate}
  {renderAll}
  {scrollHost}
  onscroll={handleScroll}
>
  {#snippet children(item: T)}
    {@render renderRow(item)}
  {/snippet}
</TimelineVirtualizer>
