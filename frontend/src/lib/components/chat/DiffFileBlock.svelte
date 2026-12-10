<script lang="ts">
  import { threadMachine } from '../../stores/attachedBackends.svelte';
  /*
   * Inline per-file diff block. Visually structured to match
   * GenericToolCallRow — chevron + ToolKindIcon + lowercase label +
   * path preview, body indented `ml-5 border-l border-border-subtle
   * bg-surface-0/35`, no kind-chip pill, no outer card chrome. One
   * Claude tool call = one file = one row; Codex apply_patch with N
   * files renders N stacked rows.
   *
   * The header is a real disclosure: default expansion follows
   * settings.collapseDiffPreviews (off → expanded), and a per-card
   * toggle overrides it, persisted on the pane keyed by
   * (itemId, file.path) so it survives windowing remounts. The registry
   * stores only a deviation from the current default, so a card whose
   * override the setting later agrees with goes back to following it.
   * Files over the inline preview cap
   * render only the capped rows with a fade-out gradient + an "Open in
   * review pane" CTA.
   * Empty `file.lines` (loading or pre-upgrade summary-only) keeps
   * the row's outer shell stable — the body region goes absent and
   * the chevron renders inert.
   *
   * Highlighting: one file-level span request per expanded block
   * (requestFileSpans; the shared cache dedupes across blocks and
   * remounts). Collapsed blocks skip the request entirely. Lines
   * render with the line-tint background until spans land.
   */
  import PanelRightOpen from '@lucide/svelte/icons/panel-right-open';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import { panXFade } from '../../utils/panXFade';
  import { untrack } from 'svelte';
  import EditorLink from '../common/EditorLink.svelte';
  import Icon from '../primitives/Icon.svelte';
  import ToolKindIcon from './ToolKindIcon.svelte';
  import ToolHeaderMeta from './ToolHeaderMeta.svelte';
  import ToolRowStatusIndicator from './ToolRowStatusIndicator.svelte';
  import RowError from './RowError.svelte';
  import DiffLineContent from './DiffLineContent.svelte';
  import TranscriptDisclosureHeader from './TranscriptDisclosureHeader.svelte';
  import { buildInlineDiffRowsCached } from './inlineDiffRows';
  import type {
    PaneSession,
    RowUiRegistry,
    ScrollHost,
  } from '../../stores/threadPaneRoles';
  import { getSettings } from '../../stores/settings.svelte';
  import type { PatchFile } from '../../utils/patchFiles';
  import type { Item } from '../../types/models';
  import { lineTintClass } from '../../utils/diffLineTint';
  import {
    diffSpanCacheGeneration,
    getSpansForFile,
    needsFileSpanRetry,
    requestFileSpans,
    resolvePatchLineSpan,
    retainFileSpanPin,
  } from '../../stores/diffSpanCache.svelte';
  import { openReviewForItem, isPromoteModifier } from './reviewTrigger';
  import { preservePaneScrollAnchor } from './preserveScrollAnchor';
  import { classifyToolName } from './toolCardHeader';
  import { formatTimeOfDay } from '../../utils/format';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import { indicatorStateForItem, rowErrorWithFallback } from '../../utils/chatRowState';

  interface Props {
    pane?: PaneSession & RowUiRegistry & ScrollHost;
    file: PatchFile;
    payloadId?: string;
    threadId: string;
    /** Owning timeline item id. Keys the per-pane expand/collapse
     *  override together with `file.path`; without it the toggle
     *  falls back to block-local state. */
    itemId?: string;
    workspacePath?: string;
    /** Tool name the file edit originated from (Edit / Write /
     *  MultiEdit / NotebookEdit / fileChange). Drives the icon +
     *  category label. Falls back to a generic "diff" label. */
    toolName?: string;
    /** Owning item's creation time (ms epoch). Renders the right-edge
     *  clock time every other tool row shows; omitted → no timestamp. */
    createdAt?: number;
    /** Owning item status. When present, the diff row reserves the same
     *  status slot as generic tool rows so pending/completed/error edits
     *  keep stable header geometry. */
    statusItem?: Pick<Item, 'kind' | 'status' | 'isBackground' | 'payloadMeta'>;
    hasMoreDiffContent?: boolean;
    /**
     * Present only while this file's preview patch is still behind a
     * wire-projection marker (`previewElided`, internal/itemwire) — the
     * row arrived without patch text this client did not ask for, or
     * that was over the preview byte budget.
     *
     * Its presence is what makes the disclosure live for a file with no
     * body yet: expanding calls `request()`, and the block renders the
     * same Loading… / Retry affordance every other lazily-loaded body
     * uses (ExpandablePayloadBody) until the patch arrives. DiffFileStack
     * owns the fetch because it is per ITEM, not per file, and drops this
     * prop once the patch is in hand.
     *
     * Collapsed, a file carrying this renders identically to one whose
     * patch arrived inline: the header, path, and +/- counts all come
     * from metadata the projection never touches.
     */
    elidedPreview?: {
      readonly loading: boolean;
      readonly error: string | null;
      request(): void;
      retry(): void;
    };
    /** Acquires a retention lease on the parent row's recovered projection
     *  source while this file block is expanded; returns its release callback. */
    retainProjectionSource?: () => () => void;
  }

  let {
    pane,
    file,
    payloadId,
    threadId,
    itemId,
    workspacePath,
    toolName,
    createdAt,
    statusItem,
    hasMoreDiffContent = false,
    elidedPreview,
    retainProjectionSource,
  }: Props = $props();

  let inlineRows = $derived(buildInlineDiffRowsCached(file.lines));
  let visibleRows = $derived(inlineRows.rows);
  let hasBody = $derived(visibleRows.length > 0);
  let isLong = $derived(inlineRows.hasOverflow);
  let canPromoteToReview = $derived(pane !== undefined);
  let shouldShowFullCTA = $derived(canPromoteToReview && (isLong || hasMoreDiffContent));
  let maxLineNo = $derived(inlineRows.maxLineNo);
  let gutterChars = $derived(Math.max(2, String(maxLineNo).length));

  // Default expansion follows the global setting; a per-card user
  // toggle overrides it. Overrides live on the pane so they survive
  // windowing remounts; the local fallback covers pane-less renders.
  let defaultExpanded = $derived(!getSettings().collapseDiffPreviews);
  let localOverride = $state<boolean | undefined>(undefined);
  let userOverride = $derived(
    pane && itemId ? pane.diffCardExpandedOverride(itemId, file.path) : localOverride,
  );
  let effectiveExpanded = $derived(userOverride ?? defaultExpanded);
  // A file whose patch is still behind the projection marker has no body
  // YET, so the disclosure has to stay live on its own account —
  // otherwise the one interaction that recovers the patch is the one the
  // reader cannot perform.
  let canToggle = $derived(hasBody || shouldShowFullCTA || elidedPreview !== undefined);
  // Components are encoded separately so the literal `:` joiner stays
  // unambiguous even when item ids or paths contain `:` themselves.
  let regionDomId = $derived(chatRowDomId(
    pane,
    'diff-file-region',
    `${encodeURIComponent(itemId ?? payloadId ?? 'local')}:${encodeURIComponent(file.path)}`,
  ));

  let timestampSlot = $derived(
    createdAt === undefined
      ? undefined
      : { testId: 'diff-file-time', value: createdAt, label: formatTimeOfDay(createdAt) },
  );
  let showHeaderMeta = $derived(statusItem !== undefined || timestampSlot !== undefined);
  let statusPayloadMeta = $derived(parseJsonObject(statusItem?.payloadMeta));
  let indicatorState = $derived(
    statusItem ? indicatorStateForItem(statusItem, { payloadMeta: statusPayloadMeta }) : null,
  );
  let rowError = $derived(
    statusItem
      ? rowErrorWithFallback(statusItem, { meta: statusPayloadMeta, fallback: 'File edit failed' })
      : null,
  );

  let classification = $derived(classifyToolName(toolName ?? null));
  let labelText = $derived(toolName ? classification.label : 'diff');

  let displayPath = $derived.by(() => {
    if (file.kind !== 'renamed') return file.path;
    const renameLine = file.lines.find(
      (l) => l.type === 'meta' && l.content.startsWith('rename from '),
    );
    if (!renameLine) return file.path;
    const previousPath = renameLine.content.slice('rename from '.length).trim();
    if (!previousPath) return file.path;
    return `${previousPath} → ${file.path}`;
  });

  // Resolve the file's span array once per block, subscribed to this file's
  // entry only, instead of once per line.
  let fileSpans = $derived(getSpansForFile(file));

  // Keep an expanded block's entry resident: it no longer re-requests on
  // every sibling landing, so LRU pressure from siblings must not evict it.
  $effect(() => {
    if (!effectiveExpanded || !hasBody) return;
    return retainFileSpanPin(file);
  });

  $effect(() => {
    if (!effectiveExpanded || !hasBody) return;
    // A highlighted block wakes only when its own entry changes: `fileSpans`
    // tracks the file's base key, which an eviction or reset also moves, so
    // the block re-requests. A block still missing its entry (in flight, or
    // its request failed) also follows every landing, so a failure retries;
    // it drops that subscription once its own entry lands.
    if (fileSpans === null || needsFileSpanRetry(file)) diffSpanCacheGeneration();
    const fileNow = file;
    const id = threadId;
    untrack(() => {
      void requestFileSpans(fileNow, id);
    });
  });

  // Retain the recovered projection source while this file is expanded (and
  // before requesting its RPC below), releasing as soon as it collapses or
  // unmounts so collapsed rows stay evictable under cache and idle trim caps.
  $effect(() => {
    if (!effectiveExpanded) return;
    const retain = retainProjectionSource;
    if (!retain) return;
    return untrack(() => retain());
  });

  // Expand-time recovery. Deliberately keyed on expansion rather than on
  // mount: a collapsed card renders nothing the projection removed, so a
  // mount-time fetch would spend on the wire exactly what it saved. It
  // fires at mount only for a card that is ALREADY expanded — a reader's
  // pinned-open override, or `collapseDiffPreviews` off — which is the
  // same "this is on screen" condition, arriving earlier.
  $effect(() => {
    if (!effectiveExpanded) return;
    const handle = elidedPreview;
    if (!handle) return;
    untrack(() => handle.request());
  });

  function openReview(event: MouseEvent | KeyboardEvent): void {
    if (!pane) return;
    if (event && 'stopPropagation' in event) event.stopPropagation();
    openReviewForItem(pane, { filePath: file.path, editItemId: itemId });
  }

  function onHeaderClick(event: MouseEvent): void {
    if (!isPromoteModifier(event)) return;
    if (!pane) return;
    event.preventDefault();
    openReviewForItem(pane, { filePath: file.path, editItemId: itemId });
  }

  function onToggle(event: MouseEvent): void {
    // Modifier-click promotes to the review pane instead of toggling —
    // bail so the click bubbles to the header wrapper's handler.
    if (isPromoteModifier(event)) return;
    const next = !effectiveExpanded;
    void preservePaneScrollAnchor(pane, event, () => {
      if (pane && itemId) {
        // The registry drops an override that matches the current default,
        // so the card keeps following future setting flips.
        pane.setDiffCardExpanded(itemId, file.path, next);
      } else {
        localOverride = next === defaultExpanded ? undefined : next;
      }
    });
  }
</script>

{#snippet fullDiffCTA()}
  <div class="ml-5 border-l border-border-subtle px-3 py-2 bg-surface-0/35">
    <button
      type="button"
      onclick={openReview}
      data-testid="diff-file-show-full"
      class="text-xs text-accent hover:underline cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 rounded"
    >
      Open in review pane →
    </button>
  </div>
{/snippet}

<div
  class="ao-tool-row overflow-hidden"
  data-testid="diff-file-block"
  data-file-path={file.path}
>
  <!--
    Wrapper keeps the full-row modifier-click promote hotzone; the
    disclosure button inside owns plain-click toggling (its modifier
    clicks bubble up here untoggled).
  -->
  <div class="ao-tool-header-wrap" onclick={onHeaderClick} role="presentation" data-testid="diff-file-header">
    <TranscriptDisclosureHeader
      expanded={effectiveExpanded}
      expandable={canToggle}
      controls={canToggle ? regionDomId : undefined}
      testId="diff-file-toggle"
      interactiveBody
      class="rounded-[var(--radius-control)] px-1 py-1 text-[0.8125rem] {canToggle ? 'hover:bg-surface-2/20' : ''}"
      {onToggle}
    >
      {#snippet icon()}<ToolKindIcon kind={classification.icon} ariaLabel={labelText} />{/snippet}
      {#snippet label()}<span data-testid="diff-file-label">{labelText}</span>{/snippet}
      {#snippet body()}
        <span
          class="min-w-0 flex-1 truncate text-[0.75rem] text-fg-muted/75 font-mono"
          data-testid="diff-file-path"
        >
          <EditorLink backend={threadMachine(threadId, null)}
            path={file.path}
            workspacePath={workspacePath ?? ''}
            label={displayPath}
            openLabel={displayPath}
            stopPropagation
            tone="inherit"
            class="max-w-full truncate align-baseline hover:text-accent focus-visible:text-accent"
          />
        </span>
      {/snippet}
      {#snippet actions()}
        <span
          class="flex gap-2 text-[0.6875rem] shrink-0 tabular-nums"
          data-testid="diff-file-counts"
        >
          {#if file.additions > 0}<span class="text-success">+{file.additions}</span>{/if}
          {#if file.deletions > 0}<span class="text-error">-{file.deletions}</span>{/if}
        </span>
        {#if canPromoteToReview}
          <button
            type="button"
            onclick={openReview}
            title="Open in review pane"
            aria-label="Open diff in review pane: {file.path}"
            data-testid="diff-file-open-sidebar"
            class="ao-hover-reveal opacity-0 focus-visible:opacity-100 compact:opacity-100 rounded p-0.5 text-text-secondary hover:text-text-primary cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
          >
            <Icon icon={PanelRightOpen} size={12} />
          </button>
        {/if}
        {#if showHeaderMeta}
          <!-- Last in the actions row so the clock time column-aligns
               with every other tool row's right-edge timestamp. -->
          <ToolHeaderMeta statusSlotTestId="diff-file-status-slot" timestamp={timestampSlot}>
            {#snippet status()}
              {#if statusItem}
                <ToolRowStatusIndicator item={statusItem} state={indicatorState} testId="diff-file-status" />
              {/if}
            {/snippet}
          </ToolHeaderMeta>
        {/if}
      {/snippet}
    </TranscriptDisclosureHeader>
  </div>

  {#if rowError}
    <div class="ml-5 px-3 pb-1">
      <RowError tone={rowError.tone} msg={rowError.msg} />
    </div>
  {/if}

  {#if effectiveExpanded && canToggle}
    <div id={regionDomId}>
      {#if !hasBody && elidedPreview}
        <!-- Same body chrome and same Loading… / Retry affordance as
             every other lazily-loaded payload body
             (ExpandablePayloadBody), so a recovered patch and a
             lazily-fetched one read identically while they load. -->
        <div class="ml-5 border-l border-border-subtle bg-surface-0/35" data-testid="diff-file-recovering">
          {#if elidedPreview.error}
            <div class="space-y-2 px-3 py-2">
              <p class="text-[0.6875rem] text-error" role="alert">
                Failed to load: {elidedPreview.error}
              </p>
              <button
                type="button"
                class="text-[0.6875rem] text-accent hover:underline cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 rounded"
                onclick={() => elidedPreview?.retry()}
                data-testid="diff-file-recover-retry"
              >
                Retry
              </button>
            </div>
          {:else}
            <p
              class="px-3 py-2 text-[0.6875rem] text-fg-subtle animate-pulse"
              role="status"
              aria-live="polite"
            >
              Loading…
            </p>
          {/if}
        </div>
      {/if}
      {#if hasBody}
        <div class="ml-5 border-l border-border-subtle bg-surface-0/35 relative pan-x-frame">
          <!-- Lines keep their layout (`whitespace-pre` rows). A line wider
               than the column pans inside this scroller (app.css pan-x)
               instead of being clipped by the card. The body sizes to its
               widest row so row tints span the whole pannable width. The
               scroller is a separate element so the fade overlay below
               stays anchored to the card, not to the scrolled content. -->
          <div class="pan-x" data-testid="diff-file-scroller" {@attach panXFade}>
          <div
            class="font-mono text-xs leading-tight py-1 text-fg w-max min-w-full"
            data-testid="diff-file-body"
            style="--gutter-w: {gutterChars + 1}ch"
          >
            {#each visibleRows as row, i (i)}
              {#if row.kind === 'separator'}
                <div
                  class="my-1 flex items-center gap-2 px-3 select-none"
                  aria-hidden="true"
                  data-testid="diff-file-hunk-separator"
                >
                  <span class="flex-1 border-t border-border-subtle"></span>
                  <span class="text-[0.625rem] text-fg-subtle">⋮</span>
                  <span class="flex-1 border-t border-border-subtle"></span>
                </div>
              {:else}
                <div class="flex whitespace-pre {lineTintClass(row.line.type)}">
                  <span
                    class="select-none tabular-nums text-fg-subtle px-3 text-right shrink-0"
                    style="width: var(--gutter-w)"
                    aria-hidden="true"
                  >{row.lineNo > 0 ? row.lineNo : ''}</span><span class="pl-1 pr-3 flex-1 min-w-0"
                    ><DiffLineContent line={row.line} spans={resolvePatchLineSpan(file, row.line, fileSpans)} /></span>
                </div>
              {/if}
            {/each}
          </div>
          </div>

          {#if isLong || hasMoreDiffContent}
            <div
              class="absolute inset-x-0 bottom-0 h-16 pointer-events-none"
              style="background: linear-gradient(to bottom, transparent, var(--color-surface-0))"
              aria-hidden="true"
              data-testid="diff-file-fade"
            ></div>
          {/if}
        </div>
      {/if}
      {#if shouldShowFullCTA}
        {@render fullDiffCTA()}
      {/if}
    </div>
  {/if}
</div>
