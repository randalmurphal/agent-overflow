<script lang="ts">
  import { getContext } from 'svelte';
  import type { BackendKey } from '../../transport/backendKey';
  import EditorLink from '../common/EditorLink.svelte';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Icon from '../primitives/Icon.svelte';
  import {
    REVIEW_FILE_GAP_PX,
    REVIEW_FILE_HEADER_BAR_PX,
    REVIEW_FILE_HEADER_PX,
  } from '../../utils/reviewRows';
  import type { DiffFileSummary } from '../../utils/patchParser';
  import { findHeaderKey } from '../../utils/reviewFindIdentity';

  // File header row — rendered both as a virtualized row and as the
  // sticky overlay copy. The virtualized row paints the between-files
  // separation gap above its header bar, so total rendered height
  // (borders included) must equal REVIEW_FILE_HEADER_PX exactly: the
  // row estimate is exact, no ResizeObserver corrects drift, and a
  // drifted height misplaces every row below it. The gap band's top
  // edge carries the PREVIOUS file's closing hairline (suppressed via
  // `first`). The overlay renders the bar alone
  // (REVIEW_FILE_HEADER_BAR_PX) — a floating copy has no gap to paint,
  // and its background must stay opaque over content.

  interface Props {
    file: DiffFileSummary;
    collapsed: boolean;
    onToggle: () => void;
    /** First file on the surface: no previous slab to close, so the
     * gap band paints no hairline. */
    first?: boolean;
    /** Sticky-overlay mode: bar only (no gap band), and the path button
     * jumps back to the file's top instead of toggling collapse (the
     * chevron still toggles). */
    overlay?: boolean;
    onJump?: () => void;
    /** A text SVG: whether it shows rendered, and the toggle. Undefined
     * for every other file (no toggle). */
    rendered?: boolean;
    onToggleRendered?: () => void;
  }

  let { file, collapsed, onToggle, first = false, overlay = false, onJump, rendered, onToggleRendered }: Props = $props();

  const readCheckout = getContext<() => { backend: BackendKey; workspacePath: string } | null>('reviewCheckout');
  const checkout = $derived(readCheckout?.());
  const pathSplit = $derived.by(() => {
    const slash = file.path.lastIndexOf('/');
    if (slash < 0) return { dir: '', base: file.path };
    return { dir: file.path.slice(0, slash + 1), base: file.path.slice(slash + 1) };
  });
</script>

<div
  class="box-border flex flex-col"
  style:height="{overlay ? REVIEW_FILE_HEADER_BAR_PX : REVIEW_FILE_HEADER_PX}px"
  data-testid="review-file-header"
  data-path={file.path}
>
  {#if !overlay}
    <div style:height="{REVIEW_FILE_GAP_PX}px" class="shrink-0">
      {#if !first}
        <!-- Closing cap: the PREVIOUS file's slab ends here, so the gap
             band's top hosts its rounded bottom edge (the slab inset matches the
             slab inset every row carries). -->
        <div class="mx-[var(--review-slab-inset)] h-2 rounded-b-[var(--radius-control)] border-x border-b border-border-subtle bg-surface-1"></div>
      {/if}
    </div>
  {/if}
  <!-- Neutral opaque bar (the accent wash competed with the add/del
       tints): the sticky overlay renders this same bar over scrolled
       diff content, so it must stay opaque — a see-through tint would
       let lines bleed through. Rounded top only in normal flow; the
       overlay floats mid-file where rounded corners would leak the
       code scrolling behind them. -->
  <div
    class="box-border flex min-h-0 flex-1 items-center border-border bg-surface-2 {overlay
      ? 'border-y'
      : 'mx-[var(--review-slab-inset)] rounded-t-[var(--radius-control)] border-x border-t border-b border-b-border-subtle'}"
  >
    <button
      type="button"
      class="flex h-full shrink-0 cursor-pointer items-center pl-2 pr-1 text-fg-muted hover:text-fg"
      aria-expanded={!collapsed}
      aria-label="{collapsed ? 'Expand' : 'Collapse'} {file.path}"
      onclick={onToggle}
    >
      <Icon icon={collapsed ? ChevronRight : ChevronDown} size={13} />
    </button>
    <button
      type="button"
      class="flex h-full min-w-0 flex-1 cursor-pointer items-center gap-2 pr-3 text-left"
      data-testid="review-file-header-path"
      onclick={onJump ?? onToggle}
    >
      <span class="min-w-0 flex-1 truncate font-mono text-xs" data-find-key={overlay ? undefined : findHeaderKey(file.path)}>
        {#if pathSplit.dir}<span class="text-fg-muted">{pathSplit.dir}</span>{/if}<span class="font-medium text-fg">{pathSplit.base}</span>
      </span>
      {#if file.conflicts}
        <span class="shrink-0 rounded bg-warning/15 px-1.5 text-[0.625rem] text-warning" data-testid="review-conflict-count">
          {file.conflicts} conflict{file.conflicts === 1 ? '' : 's'}
        </span>
      {:else if file.conflictLabel}
        <span class="shrink-0 rounded bg-warning/15 px-1.5 text-[0.625rem] text-warning" data-testid="review-conflict-label">
          {file.conflictLabel}
        </span>
      {:else if file.kind !== 'modified'}
        <span class="shrink-0 rounded bg-surface-0/50 px-1.5 py-px text-[0.625rem] uppercase tracking-wide {file.kind === 'added' ? 'text-success' : file.kind === 'deleted' ? 'text-error' : 'text-fg-subtle'}">{file.kind}</span>
      {/if}
      {#if file.additions > 0}
        <span class="shrink-0 text-[0.6875rem] tabular-nums text-success">+{file.additions}</span>
      {/if}
      {#if file.deletions > 0}
        <span class="shrink-0 text-[0.6875rem] tabular-nums text-error">-{file.deletions}</span>
      {/if}
    </button>
    {#if checkout && file.kind !== 'deleted'}
      <EditorLink {...checkout} path={file.path} asIcon class="mr-2" />
    {/if}
    {#if rendered !== undefined}
      <!-- A text SVG's one toggle: its text diff by default, the image
           (an <img>, never inlined) when on. -->
      <button
        type="button"
        class="mr-2 shrink-0 rounded-[var(--radius-field)] border px-1.5 py-px text-[0.6875rem] compact:select-none {rendered ? 'border-accent/40 bg-accent/15 text-accent' : 'border-border-subtle text-fg-muted hover:bg-surface-1 hover:text-fg'}"
        aria-pressed={rendered}
        title={rendered ? 'Show the SVG\'s text diff' : 'Show the SVG as an image'}
        data-testid="review-svg-rendered"
        onclick={onToggleRendered}
      >Rendered</button>
    {/if}
  </div>
</div>
