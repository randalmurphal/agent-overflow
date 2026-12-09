<script lang="ts">
  import { SvelteSet } from 'svelte/reactivity';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import FileText from '@lucide/svelte/icons/file-text';
  import Folder from '@lucide/svelte/icons/folder';
  import ListFilter from '@lucide/svelte/icons/list-filter';
  import ListTree from '@lucide/svelte/icons/list-tree';
  import Search from '@lucide/svelte/icons/search';
  import Icon from '../primitives/Icon.svelte';
  import Menu from '../primitives/Menu.svelte';
  import { restorePickerFocus } from '../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import { createLifetime } from '../../utils/lifetime';
  import type { CommentFileCounts } from '../../utils/reviewComments';
  import MenuDivider from '../primitives/MenuDivider.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import Popover from '../primitives/Popover.svelte';
  import VirtualList from '../shared/VirtualList.svelte';
  import type { DiffFileSummary } from '../../utils/patchParser';
  import {
    buildReviewTree,
    fileExtensionLabel,
    filterReviewFiles,
    flattenReviewTree,
    isTestPath,
    type ReviewTreeNode,
  } from '../../utils/reviewTree';

  // The rail's Files tab. Sizing/resize lives in ReviewRail; this
  // component fills whatever width the rail gives it. Only the rows in
  // view are mounted: a diff can change thousands of files.

  /** A row's height in px before the first measurement: `h-7` at a 16px root. */
  const ROW_FALLBACK_PX = 28;

  interface Props {
    files: readonly DiffFileSummary[];
    activeFileIndex?: number;
    onSelectFile: (filePath: string) => void;
    /** Comments and drafts per file; the badge tints warning while any is unresolved. */
    commentCounts?: ReadonlyMap<string, CommentFileCounts>;
    /** Hides the tree; the button renders only when a handler is
     * provided (the rail's strip shows it again). */
    onToggleOpen?: () => void;
    /** Shared extension-filter set. ReviewPane owns it so the filter can
     * also apply to the diff body; standalone use falls back to a local
     * set (rail-only filtering). */
    activeExtensions?: SvelteSet<string>;
    /** The dropdown's "Hide tests" toggle (utils/reviewTree.ts
     * isTestPath). The item renders only when a handler is provided. */
    hideTests?: boolean;
    onHideTestsChange?: (value: boolean) => void;
    /** The dropdown's "Apply filter to diff" toggle, on unless the user
     * turns it off. The item renders only when a handler is provided. */
    filterDiff?: boolean;
    onFilterDiffChange?: (value: boolean) => void;
    /** Paths an explicit jump revealed; the type filter and hide-tests keep
     * them (utils/reviewTree.ts filterReviewFiles). */
    revealedPaths?: ReadonlySet<string>;
    /** Called when the user changes the type filter or hide-tests, which
     * ends every reveal. */
    onFilterSelectionChange?: () => void;
  }

  let {
    files,
    activeFileIndex = -1,
    onSelectFile,
    commentCounts,
    onToggleOpen,
    activeExtensions = new SvelteSet<string>(),
    hideTests = false,
    onHideTestsChange,
    filterDiff = true,
    onFilterDiffChange,
    revealedPaths,
    onFilterSelectionChange,
  }: Props = $props();

  let query = $state('');
  // The user's collapsed folders, applied to the full tree and to the tree
  // the type filter and hide-tests narrow.
  const collapsedPaths = new SvelteSet<string>();
  // Folders collapsed during a text query. It starts empty and empties on
  // every edit of the query, so a typed query shows its matches expanded,
  // and clearing the query returns to collapsedPaths untouched.
  const queryCollapsedPaths = new SvelteSet<string>();
  let extMenuOpen = $state(false);
  let extTriggerEl: HTMLButtonElement | undefined = $state(undefined);

  // Chips come from the FULL file set so toggling one never removes the
  // others from the strip; counts stay stable under an active search. A
  // picked type the file list no longer has (another commit picked) is
  // listed at 0 so it can be unchecked.
  const extensionCounts = $derived.by(() => {
    const counts = new Map<string, number>();
    for (const file of files) {
      const ext = fileExtensionLabel(file.path);
      counts.set(ext, (counts.get(ext) ?? 0) + 1);
    }
    for (const ext of activeExtensions) {
      if (!counts.has(ext)) counts.set(ext, 0);
    }
    return [...counts.entries()].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
  });

  const testFileCount = $derived(files.reduce((count, file) => count + (isTestPath(file.path) ? 1 : 0), 0));
  const menuFilterCount = $derived(activeExtensions.size + (hideTests ? 1 : 0));
  // The menu exists when there is something to choose (more than one type,
  // or tests to hide) and whenever a menu filter is on, so the filter, Clear
  // filters and the diff switch stay reachable when the list changes under
  // it.
  const filterMenuShown = $derived(
    menuFilterCount > 0 || extensionCounts.length > 1 || (onHideTestsChange !== undefined && testFileCount > 0),
  );
  const queryActive = $derived(query.trim() !== '');
  const filtered = $derived(filterReviewFiles(files, query, activeExtensions, hideTests, revealedPaths));
  const tree = $derived(buildReviewTree(filtered.files, filtered.fileIndexes));
  const collapsedInEffect = $derived(queryActive ? queryCollapsedPaths : collapsedPaths);
  const visibleNodes = $derived(flattenReviewTree(tree, collapsedInEffect));

  // The windowed list needs a row's height in px. A row is `h-7`, a rem
  // length, so it is measured off a probe of that height: the px follow
  // the font size setting and the browser's own default.
  let rowHeight = $state(ROW_FALLBACK_PX);
  function measureRowHeight(probe: HTMLDivElement): () => void {
    const life = createLifetime();
    life.observe(new ResizeObserver((entries) => {
      const height = entries[entries.length - 1]?.contentRect.height ?? 0;
      // A hidden rail measures 0; keep the last real height.
      if (height > 0) rowHeight = height;
    }), probe);
    return life.dispose;
  }

  function toggleDirectory(path: string): void {
    if (collapsedInEffect.has(path)) collapsedInEffect.delete(path);
    else collapsedInEffect.add(path);
  }

  function toggleExtension(ext: string): void {
    if (activeExtensions.has(ext)) activeExtensions.delete(ext);
    else activeExtensions.add(ext);
    onFilterSelectionChange?.();
  }

  function toggleHideTests(): void {
    onHideTestsChange?.(!hideTests);
    onFilterSelectionChange?.();
  }

  function clearFilters(): void {
    activeExtensions.clear();
    if (hideTests) onHideTestsChange?.(false);
    onFilterSelectionChange?.();
    closeExtMenu();
  }

  function closeExtMenu(reason?: PopoverCloseReason): void {
    extMenuOpen = false;
    restorePickerFocus(reason, { triggerEl: extTriggerEl });
  }

  function isActive(node: ReviewTreeNode): boolean {
    return node.kind === 'file' && node.fileIndex === activeFileIndex;
  }

  function fileNameClass(fileKind: string): string {
    switch (fileKind) {
      case 'added':
        return 'text-success';
      case 'deleted':
        return 'text-error line-through';
      case 'renamed':
        return 'text-accent';
      default:
        return '';
    }
  }
</script>

{#snippet indentGuides(depth: number)}
  {#each { length: depth } as _, level (level)}
    <span class="ml-2 w-1.5 shrink-0 self-stretch border-l border-border-subtle/70" aria-hidden="true"></span>
  {/each}
{/snippet}

<div class="flex min-h-0 flex-1 flex-col" data-testid="review-file-tree">
  <div class="flex shrink-0 items-center gap-1.5 px-2 pb-1.5 pt-2">
    {#if onToggleOpen}
      <button
        type="button"
        class="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-[var(--radius-field)] border border-border-subtle bg-surface-2 text-fg compact:h-8 compact:w-8"
        aria-label="Hide file tree"
        aria-pressed="true"
        title="Hide file tree"
        data-testid="review-tree-toggle"
        onclick={onToggleOpen}
      >
        <Icon icon={ListTree} size={13} />
      </button>
    {/if}
    <div class="relative min-w-0 flex-1">
      <Icon
        icon={Search}
        size={12}
        class="pointer-events-none absolute left-2 top-1/2 -translate-y-1/2 text-fg-subtle"
      />
      <input
        type="text"
        class="h-6 w-full rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 pl-7 pr-2 text-xs text-fg placeholder:text-fg-subtle focus:border-border focus:outline-none compact:h-8"
        placeholder="Filter files"
        aria-label="Filter files"
        data-testid="review-tree-search"
        bind:value={query}
        oninput={() => queryCollapsedPaths.clear()}
      />
    </div>
    {#if filterMenuShown}
      <button
        bind:this={extTriggerEl}
        type="button"
        class="inline-flex h-6 shrink-0 items-center gap-1 rounded-[var(--radius-field)] border px-1.5 text-[0.6875rem] compact:h-8 {menuFilterCount > 0
          ? 'border-accent/60 bg-accent/15 text-accent'
          : 'border-border-subtle text-fg-muted hover:text-fg'}"
        aria-haspopup="menu"
        aria-expanded={extMenuOpen}
        aria-label="Filter files by type"
        title="Filter files by type"
        data-testid="review-tree-ext-trigger"
        onclick={() => { extMenuOpen = !extMenuOpen; }}
      >
        <Icon icon={ListFilter} size={13} />
        {#if menuFilterCount > 0}
          <span class="tabular-nums">{menuFilterCount}</span>
        {/if}
      </button>
      <Popover anchor={extTriggerEl} open={extMenuOpen} onClose={closeExtMenu} placement="bottom-end" role="none">
        <Menu ariaLabel="Filter files by type" onClose={closeExtMenu} minWidthClass="min-w-[160px]">
          {#each extensionCounts as [ext, count] (ext)}
            <MenuItem
              label={ext}
              suffix={String(count)}
              checked={activeExtensions.has(ext)}
              onSelect={() => toggleExtension(ext)}
            />
          {/each}
          {#if onHideTestsChange && (testFileCount > 0 || hideTests)}
            <MenuDivider />
            <MenuItem
              label="Hide tests"
              suffix={String(testFileCount)}
              checked={hideTests}
              testId="review-tree-hide-tests"
              onSelect={toggleHideTests}
            />
          {/if}
          {#if onFilterDiffChange}
            <MenuDivider />
            <MenuItem
              label="Apply filter to diff"
              checked={filterDiff}
              testId="review-tree-filter-diff"
              onSelect={() => onFilterDiffChange?.(!filterDiff)}
            />
          {/if}
          {#if menuFilterCount > 0}
            <MenuDivider />
            <MenuItem label="Clear filters" onSelect={clearFilters} />
          {/if}
        </Menu>
      </Popover>
    {/if}
  </div>

  <nav class="relative flex min-h-0 flex-1 flex-col" aria-label="Changed files">
    <div
      {@attach measureRowHeight}
      class="pointer-events-none invisible absolute h-7 w-0"
      aria-hidden="true"
      data-testid="review-tree-row-probe"
    ></div>
    {#if visibleNodes.length === 0}
      <div class="px-3 py-2 text-xs text-fg-muted" data-testid="review-tree-empty">
        No matching files.
      </div>
    {:else}
      <VirtualList
        items={visibleNodes}
        {rowHeight}
        overscan={8}
        class="min-h-0 flex-1 pb-2"
        key={(entry) => entry.node.path}
      >
        {#snippet children(entry)}
          {@const node = entry.node}
          {#if node.kind === 'directory'}
            <button
              type="button"
              class="flex h-full w-full min-w-0 items-center pr-2 text-left text-xs text-fg-muted hover:bg-surface-2/50 hover:text-fg"
              aria-expanded={!collapsedInEffect.has(node.path)}
              onclick={() => toggleDirectory(node.path)}
              data-testid="review-tree-dir"
            >
              {@render indentGuides(entry.depth)}
              <span class="flex min-w-0 items-center gap-1 pl-0.5">
                <Icon
                  icon={ChevronRight}
                  size={12}
                  class={collapsedInEffect.has(node.path) ? 'shrink-0' : 'shrink-0 rotate-90'}
                />
                <Icon icon={Folder} size={12} class="shrink-0 opacity-80" />
                <span class="min-w-0 truncate">{node.name}</span>
              </span>
            </button>
          {:else}
            {@const commentCount = commentCounts?.get(node.path)?.total ?? 0}
            {@const openCount = commentCounts?.get(node.path)?.unresolved ?? 0}
            <button
              type="button"
              class="flex h-full w-full min-w-0 items-center pr-2 text-left text-xs hover:bg-surface-2/50 {isActive(node) ? 'bg-accent/15 text-fg' : 'text-fg-muted hover:text-fg'}"
              onclick={() => onSelectFile(node.path)}
              data-testid="review-tree-file"
              data-file-path={node.path}
              aria-current={isActive(node) ? 'true' : undefined}
            >
              {@render indentGuides(entry.depth)}
              <span class="flex min-w-0 flex-1 items-center gap-1.5 pl-0.5">
                <Icon icon={FileText} size={12} class="shrink-0 opacity-75" />
                <span class="min-w-0 flex-1 truncate {fileNameClass(node.fileKind)}">{node.name}</span>
                {#if commentCount > 0}
                  <span
                    class="shrink-0 rounded-full px-1.5 text-[0.625rem] tabular-nums {openCount > 0 ? 'bg-warning/12 text-warning' : 'bg-surface-2 text-fg-muted'}"
                    title="{commentCount} comment{commentCount === 1 ? '' : 's'}{openCount > 0 ? `, ${openCount} unresolved` : ''}"
                    data-open-count={openCount}
                    data-testid="review-tree-comment-count"
                  >{commentCount}</span>
                {/if}
                {#if node.additions > 0}
                  <span class="shrink-0 text-[0.6875rem] tabular-nums text-success">+{node.additions}</span>
                {/if}
                {#if node.deletions > 0}
                  <span class="shrink-0 text-[0.6875rem] tabular-nums text-error">-{node.deletions}</span>
                {/if}
              </span>
            </button>
          {/if}
        {/snippet}
      </VirtualList>
    {/if}
  </nav>
</div>
