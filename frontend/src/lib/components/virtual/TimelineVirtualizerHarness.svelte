<script module lang="ts">
  // Test fixture for TimelineVirtualizer's browser + unit suites: a plain
  // fixed-size scroller with synthetic fixed-height rows and imperative
  // mutation hooks, so the adapter is exercised without MessageTimeline's
  // pane machinery (that integration is the V2 outcome suites' job).
  export interface HarnessRow {
    id: string;
    heightPx: number;
    label: string;
    /** Height of the row's leading block. The trailing block takes the
     * remainder, so a row can grow at its HEAD (pushing its own tail down)
     * rather than uniformly — the shape the straddling-row attribution
     * exists for. Zero means a single undifferentiated block. */
    headPx?: number;
    /** With `headPx`, the trailing block is a scroll clip holding this many
     * px of 50px blocks: content that moves inside the row when the clip
     * scrolls, as an activity run's clip does. */
    clipContentPx?: number;
  }
</script>

<script lang="ts">
  import TimelineVirtualizer from './TimelineVirtualizer.svelte';
  import { standaloneScrollHost } from '../../utils/scroll/list';
  import {
    type VirtualizerScrollHost,
    type ContentGeometrySample,
    type ControlledVirtualizerScrollHost,
    type ScrollWriteListener,
    type EngineCompensation,
    type RowEstimate,
    type TimelineVirtualizerHandle,
  } from '../../utils/virtual/types';
  import { resolveScrollDestination } from '../../utils/scroll/layout';
  import type { ScrollDestination, ScrollWriteKind } from '../../utils/scroll/types';

  interface Props {
    initialRows: HarnessRow[];
    bufferSize?: number;
    estimate?: RowEstimate;
    renderAll?: boolean;
    viewportPx?: number;
    intrinsicViewportMaxHeight?: string;
    headerSize?: number;
    /** Height of the virtualizer's own trailing footer snippet. */
    footerSize?: number;
    /** Height of content after the rows inside the scroller, outside the
     * engine's range (chat's "Load newer messages" footer). */
    footerPx?: number;
    onscroll?: (offset: number) => void;
    onscrollend?: () => void;
    onCompensation?: (compensation: EngineCompensation) => void;
    /** Optional override for applyScrollTarget (e.g. controller chokepoint). */
    applyScrollTarget?: (top: number) => void;
    readerInputRevision?: () => number;
    /** Wired through the handle's `subscribeContentGeometry` (the
     * production component no longer has a geometry prop); the fixture
     * keeps the prop shape so suites stay declarative. */
    onContentGeometry?: (sample: ContentGeometrySample) => void;
    trackReadingAnchor?: () => boolean;
    /** Called from a template expression inside the row snippet, so it
     * fires once per snippet-content re-render for that row. The row-reuse
     * tripwire counts these: a projection pass that reuses an unchanged
     * row's object must not re-fire mounted rows. */
    onRowRender?: (id: string) => void;
    controlledHost?: ControlledVirtualizerScrollHost;
  }

  let {
    initialRows,
    bufferSize = 400,
    estimate,
    renderAll = false,
    viewportPx = 600,
    intrinsicViewportMaxHeight,
    headerSize = 0,
    footerSize = 0,
    footerPx = 0,
    onscroll,
    onscrollend,
    onCompensation,
    applyScrollTarget: applyScrollTargetProp,
    readerInputRevision,
    onContentGeometry,
    trackReadingAnchor,
    onRowRender,
    controlledHost,
  }: Props = $props();

  // svelte-ignore state_referenced_locally -- seed copy by design; the
  // fixture owns the rows after mount (setRows/resizeRow).
  let rows = $state.raw<HarnessRow[]>(initialRows);
  let scrollEl: HTMLElement | undefined = $state();
  let listRef: TimelineVirtualizerHandle | undefined = $state();
  // svelte-ignore state_referenced_locally -- fixture-owned after mount.
  let currentHeaderSize = $state(headerSize);
  // svelte-ignore state_referenced_locally -- fixture-owned after mount.
  let currentFooterSize = $state(footerSize);
  // svelte-ignore state_referenced_locally -- fixture-owned after mount.
  let currentIntrinsicViewportMaxHeight = $state(intrinsicViewportMaxHeight);

  /** Replace the keyed data array; the virtualizer derives the mutation. */
  export function setRows(next: HarnessRow[]): void {
    rows = next;
  }

  let listKey = $state('first');
  export function setListKey(key: string): void {
    listKey = key;
  }

  export function getRows(): HarnessRow[] {
    return rows;
  }

  /** Change one row's rendered height in place (same key → same DOM). */
  export function resizeRow(id: string, heightPx: number): void {
    rows = rows.map((row) => (row.id === id ? { ...row, heightPx } : row));
  }

  /** Grow a row's LEADING block by `byPx`, pushing its own trailing block
   * down by the same amount (total height grows, tail content unchanged).
   * Models late typesetting landing above the reading position. */
  export function growRowHead(id: string, byPx: number): void {
    rows = rows.map((row) =>
      row.id === id
        ? { ...row, headPx: (row.headPx ?? 0) + byPx, heightPx: row.heightPx + byPx }
        : row,
    );
  }

  export function handle(): TimelineVirtualizerHandle | undefined {
    return listRef;
  }

  export function scroller(): HTMLElement | undefined {
    return scrollEl;
  }

  export function setHeaderSize(next: number): void {
    currentHeaderSize = next;
  }

  export function setFooterSize(next: number): void {
    currentFooterSize = next;
  }

  export function setIntrinsicViewportMaxHeight(next: string | undefined): void {
    currentIntrinsicViewportMaxHeight = next;
  }

  let publishWrite: ScrollWriteListener | undefined;
  export function externalWrite(top: number, kind: Exclude<ScrollWriteKind, 'shift'>): void {
    publishWrite!(top, kind);
  }

  const list = standaloneScrollHost(() => scrollEl, 'offset');
  const scrollHost = $derived<VirtualizerScrollHost>(
    controlledHost ?? {
      kind: 'standalone',
      applyScrollTarget(to: ScrollDestination) {
        if (!scrollEl) return;
        if (applyScrollTargetProp) applyScrollTargetProp(resolveScrollDestination(scrollEl, to));
        else list.applyScrollTarget(to);
        publishWrite?.(scrollEl.scrollTop, 'place');
      },
      connect(list) {
        publishWrite = list.noteScrollTopWritten;
        return () => { publishWrite = undefined; };
      },
      onCompensation: onCompensation && ((change) => {
        onCompensation?.(change);
        return 'shift';
      }),
      readerInputRevision,
      trackReadingAnchor,
    },
  );

  /** Renders as '' — exists so the row snippet carries a template
   * expression whose re-execution the reuse tripwire can count. */
  function tapRowRender(id: string): string {
    onRowRender?.(id);
    return '';
  }

  $effect(() => {
    const cb = onContentGeometry;
    const list = listRef;
    if (!cb || !list) return;
    return list.subscribeContentGeometry(cb);
  });
</script>

<!-- The fixed viewport lives on the HOST, not the scroller: a
     position:fixed scroller has offsetParent === null, which the RO's
     display:none guard (ported from upstream) would skip. This mirrors
     the app topology (fixed test host > normal-flow scroll container). -->
<div
  style="position: fixed; top: 0; left: 0; width: 800px; height: {viewportPx}px; background: #111;"
>
<div
  bind:this={scrollEl}
  data-testid="virt-scroll"
  style:height={currentIntrinsicViewportMaxHeight === undefined ? '100%' : 'auto'}
  style="box-sizing: border-box; overflow-y: auto; overflow-anchor: none;"
>
  {#key listKey}
    <TimelineVirtualizer
      bind:this={listRef}
      data={rows}
      getKey={(row) => row.id}
      scrollRef={scrollEl}
      intrinsicViewportMaxHeight={currentIntrinsicViewportMaxHeight}
      {bufferSize}
      {estimate}
      {renderAll}
      {onscroll}
      {onscrollend}
      {scrollHost}
      headerSize={currentHeaderSize}
      footerSize={currentFooterSize}
    >
      {#snippet header()}
        <div data-testid="virtual-header" style="height: 100%;">Header</div>
      {/snippet}
      {#snippet footer()}
        <div data-testid="virtual-owned-footer" style="height: 100%;">Footer</div>
      {/snippet}
      {#snippet children(row: HarnessRow, index: number)}
        <div data-row-index={index} data-row-id={row.id} style="height: {row.heightPx}px;">{tapRowRender(row.id)}
          {#if row.headPx}
            <div data-row-head style="height: {row.headPx}px;">{row.label}</div>
            {#if row.clipContentPx}
              <div data-row-clip style="height: {row.heightPx - row.headPx}px; overflow-y: auto;">
                {#each { length: Math.ceil(row.clipContentPx / 50) }, block}
                  <div data-clip-block={block} style="height: 50px;">Block {block}</div>
                {/each}
              </div>
            {:else}
              <div data-row-body style="height: {row.heightPx - row.headPx}px;"></div>
            {/if}
          {:else}
            {row.label}
          {/if}
        </div>
      {/snippet}
    </TimelineVirtualizer>
  {/key}
  {#if footerPx > 0}
    <div data-testid="virtual-footer" style="height: {footerPx}px;"></div>
  {/if}
</div>
</div>
