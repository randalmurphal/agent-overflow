<script lang="ts">
  // ProjectList: iterates the sorted entries and renders a ProjectItem per
  // row. Virtualization via VirtualList when scale warrants; flat
  // iteration is fine at ~50 projects / 1000 threads.
  //
  // What a row shows is the entry (./sidebarEntries.ts). This file reads no
  // project row and derives nothing from one.

  import type { Thread, ThreadGroup } from '../../types/models';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { NO_GROUPS } from '../../stores/threadGroups.svelte';
  import type { PathLabel } from '../../utils/pathDisplay';
  import { createSidebarMotion } from '../../utils/sidebarAnimate.svelte';
  import ProjectItem from './ProjectItem.svelte';
  import type { SidebarEntry } from './sidebarEntries';
  import type { ProjectNewThreadHandler, ProjectNewTerminalHandler } from './projectNewThread';

  interface Props {
    entries: readonly SidebarEntry[];
    /** Each entry's label by entry id (./sidebarModel.svelte.ts). */
    labels: ReadonlyMap<string, PathLabel>;
    emptyMessage?: string;
    /** Map of entry rowKey -> visible threads for that entry. */
    threadsByProject: Map<string, Thread[]>;
    /** Map of entry rowKey -> visible thread groups for that entry. */
    groupsByProject?: Map<string, ThreadGroup[]>;
    pane: ThreadPane | null;
    onNewThread?: ProjectNewThreadHandler;
    onNewTerminal?: ProjectNewTerminalHandler;
    /** Commit a new ordering. Wired by ProjectsSection only when manual
     *  sort mode is active; ProjectItem ignores it otherwise. */
    onReorder?: (newOrderedIds: string[]) => void;
    /** Fold or unfold one entry. */
    onSetExpanded?: (entry: SidebarEntry, expanded: boolean) => void;
    /** The rows a search shows open whatever their fold, by rowKey. */
    searchOpened?: ReadonlySet<string>;
    /** The rows show open and cannot be folded: a project's own peek. */
    pinnedOpen?: boolean;
  }

  const NO_ROWS: ReadonlySet<string> = new Set();

  let {
    entries,
    labels,
    emptyMessage = 'No projects yet. Click + to add one.',
    threadsByProject,
    groupsByProject,
    pane,
    onNewThread,
    onNewTerminal,
    onReorder,
    onSetExpanded,
    searchOpened = NO_ROWS,
    pinnedOpen = false,
  }: Props = $props();

  // One array for every project with no threads, so its list is not
  // handed a new empty one on each render.
  const NO_THREADS: Thread[] = [];

  const { track, reveal } = createSidebarMotion(() => entries, entry => entry.rowKey, 0);
  let orderedIds = $derived(entries.map((entry) => entry.id));
</script>

{#if entries.length === 0}
  <div
    class="px-3 pt-4 text-center text-xs text-fg-muted"
    data-testid="sidebar-projects-empty"
  >
    {emptyMessage}
  </div>
{:else}
  <div
    class={['px-2', pinnedOpen ? '' : 'py-1']}
    data-testid="sidebar-project-list"
  >
    {#each entries as entry, index (entry.rowKey)}
      {@const id = entry.rowKey}
      <div {@attach track(id)} transition:reveal={null}>
        <ProjectItem
          {entry}
          displayLabel={labels.get(entry.id) ?? { prefix: '', name: entry.name }}
          threads={threadsByProject.get(entry.rowKey) ?? NO_THREADS}
          groups={groupsByProject?.get(entry.rowKey) ?? NO_GROUPS}
          {pane}
          {onNewThread}
          {onNewTerminal}
          {orderedIds}
          {onReorder}
          {onSetExpanded}
          searchOpened={searchOpened.has(entry.rowKey)}
          {pinnedOpen}
          separatedFromPrevious={index > 0}
        />
      </div>
    {/each}
  </div>
{/if}
