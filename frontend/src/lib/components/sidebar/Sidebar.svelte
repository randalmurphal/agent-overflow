<script lang="ts">
  // Sidebar layout shell. Composes the sub-sections; any domain logic
  // (filtering, project creation, settings launch) lives in the children.
  // Keep this file a layout-only file — if you're tempted to add a
  // handler here, it probably belongs in the relevant child.

  import { onDestroy } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { subscribeJumpHints, trackSidebarJumpRows } from '../../stores/keyboardModifiers.svelte';
  import {
    SIDEBAR_RAIL_WIDTH,
    getSidebarWidth,
    isSidebarCollapsed,
    persistSidebarWidth,
    setSidebarWidthLive,
  } from '../../stores/sidebarLayout.svelte';
  import { getCompactScreen, isCompactLayout } from '../../stores/layoutMode.svelte';
  import { getSectionZoom } from '../../stores/zoom';
  import SidebarToggleButton from './SidebarToggleButton.svelte';
  import SidebarSearch from './SidebarSearch.svelte';
  import ProjectsSection from './ProjectsSection.svelte';
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import UsageFooter from './UsageFooter.svelte';
  import SystemStatsFooter from './SystemStatsFooter.svelte';
  import ToolsRow from './ToolsRow.svelte';
  import SettingsFooter from './SettingsFooter.svelte';
  import SidebarResizer from './SidebarResizer.svelte';
  import { keepLinkedThreadSetups, releaseLinkedThreadSetups } from '../../stores/threadLinkMarks.svelte';

  interface Props {
    pane: ThreadPane | null;
    onOpenSettings?: () => void;
    /** Palette/command hook: receives a focus callback for the search input. */
    registerFocusSearch?: (focus: () => void) => void;
  }

  let {
    pane,
    onOpenSettings,
    registerFocusSearch,
  }: Props = $props();

  // No read of its own: the projects, their threads and their groups are one
  // tree, read as one round from boot and from every hello and gap
  // (stores/sidebarCatalogs.ts). A read here would supersede that round's
  // project read and leave its tree held.

  // Install the global Cmd/Ctrl modifier listener for the Cmd+1..9 jump
  // hints. The store refcounts subscribers so multiple sidebar mounts
  // (HMR, tests) don't duplicate listeners.
  const releaseJumpHints = subscribeJumpHints();
  onDestroy(releaseJumpHints);
  // The linked tickets' marks read their projects' status groups.
  $effect(() => keepLinkedThreadSetups());
  onDestroy(releaseLinkedThreadSetups);

  let compact = $derived(isCompactLayout());
  // Compact has no rail and no resizer: the list IS the root screen, so
  // collapsing it would leave nothing. The stored flag is kept, not
  // cleared, so a window widened back honours the user's choice.
  let collapsed = $derived(isSidebarCollapsed() && !compact);
  let listInert = $derived(compact && getCompactScreen() !== 'list');
  // CSS zoom scales the width too, so divide it back out to keep the stored width on screen.
  let sidebarStyle = $derived.by(() => {
    const zoom = getSectionZoom('sidebar');
    const parts = compact ? [] : [`width: ${getSidebarWidth() / zoom}px`];
    if (zoom !== 1) parts.push(`zoom: ${zoom}`);
    return parts.length ? parts.join('; ') : undefined;
  });
</script>

<!--
  Collapsed renders a rail, not nothing. It is the one piece of chrome
  guaranteed to exist in every app state — no thread open, settings
  surface up, no pane open at all — so the way
  back is never conditional on what happens to be mounted next to it.
  A "show sidebar" button in the chat header would have been the closer
  parallel to how companion panes reopen, but ChatHeader renders only
  `{#if pane.thread}` and once per pane: it would vanish exactly when
  the user has no thread and needs the sidebar most, and triple itself
  in a three-pane layout.

  The branch lives in the template, not around the component, so the
  script's jump-hint subscription and the PR-dialog registration the
  palette owns both survive a collapse.
-->
{#if collapsed}
  <aside
    class="relative shrink-0 border-r border-border-subtle bg-transparent flex flex-col h-full items-center pt-3"
    style="width: {SIDEBAR_RAIL_WIDTH}px"
    data-testid="sidebar-rail"
  >
    <SidebarToggleButton />
  </aside>
{:else}
  <aside
    class="compact-screen compact-screen-list relative shrink-0 border-r border-border-subtle bg-transparent flex flex-col h-full compact:border-r-0"
    style={sidebarStyle}
    inert={listInert}
    data-testid="sidebar"
    data-zoom-section="sidebar"
    data-transport-tap-hold
    use:trackSidebarJumpRows
  >
    <div class="flex items-center gap-1 px-3 pt-3 pb-2 compact:pt-[max(0.75rem,env(safe-area-inset-top))]">
      <SidebarSearch {registerFocusSearch} />
      {#if !compact}
        <SidebarToggleButton />
      {/if}
    </div>
    <!-- The thread list is the sidebar's one deep tree; a render throw in
         it reports and retries here instead of freezing the page. -->
    <RenderBoundary label="The thread list" testId="sidebar-render-error">
      <ProjectsSection {pane} />
    </RenderBoundary>
    <UsageFooter />
    <SystemStatsFooter />
    <ToolsRow />
    <SettingsFooter {onOpenSettings} />
    <!--
      The divider is mounted only while expanded. A grabbable edge on a
      36px rail would be a second, ambiguous way to expand — it would
      have to either fight the collapsed flag or leave the store saying
      "collapsed" at 250px. mod+b and the rail button are the only two
      ways out, and both restore the stored width exactly.
    -->
    {#if !compact}
      <SidebarResizer
        width={getSidebarWidth()}
        onResizeLive={setSidebarWidthLive}
        onResizeEnd={persistSidebarWidth}
        pane={pane ?? undefined}
      />
    {/if}
  </aside>
{/if}
