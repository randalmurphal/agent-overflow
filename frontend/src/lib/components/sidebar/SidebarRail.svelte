<script lang="ts">
  // The collapsed desktop sidebar is a column of icons. The toggle on
  // top, then one tile per listed project (and one for the assistants) in a
  // scroll area, the tools, and Search and Settings at the bottom.
  //
  // A project or Assistants tile opens that part of the sidebar beside the
  // rail on hover or click, and Search lays the whole sidebar over the panes;
  // `Sidebar.svelte` owns that peek (docs/decisions.md).
  //
  // The component stays mounted while the rail does not show, so a project
  // menu's confirmation or icon dialog outlives the sidebar expanding.
  import Search from '@lucide/svelte/icons/search';
  import Settings from '@lucide/svelte/icons/settings';
  import UsersRound from '@lucide/svelte/icons/users-round';
  import { hasMacIntegratedChrome } from '../../native/macWindowChrome.svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { anyAssistantsOn, assistantsOffOn, assistantsOn } from '../../stores/assistants.svelte';
  import { chordHintSuffix, isKeybindingsLoaded, keybindingForCommand } from '../../stores/keybindings.svelte';
  import { getRailJumpHintsVisible } from '../../stores/keyboardModifiers.svelte';
  import { openNewAssistantDialog } from '../../stores/newAssistant.svelte';
  import { selectedBackend } from '../../stores/selectedBackend.svelte';
  import { isSamePeek, type SidebarPeekState, type SidebarPeekTarget } from '../../stores/sidebarLayout.svelte';
  import { openTerminalThread } from '../../stores/threadCreation.svelte';
  import { getThreadFilterQuery } from '../../stores/threadFilter.svelte';
  import { hasPendingUpdate } from '../../stores/updates.svelte';
  import { projectIcon } from '../../stores/projectIcons.svelte';
  import { scopeGrant } from '../../transport/scopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import type { Thread } from '../../types/models';
  import { formatPathLabel } from '../../utils/pathDisplay';
  import { airspaceSurfaces } from '../../utils/paneAirspace.svelte';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import { createLifetime } from '../../utils/lifetime';
  import { createSurfaceEnter } from '../../utils/sidebarAnimate.svelte';
  import { trackScrollEdges, type ScrollEdges } from '../../utils/scrollEdges';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import Menu from '../primitives/Menu.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import Popover from '../primitives/Popover.svelte';
  import ProjectIcon from '../shared/ProjectIcon.svelte';
  import ProjectContextMenu from './ProjectContextMenu.svelte';
  import { createProjectActions } from './projectActions.svelte';
  import { newThreadInProject } from './projectNewThread';
  import { projectTarget, type ProjectTarget, type SidebarEntry } from './sidebarEntries';
  import type { SidebarModel } from './sidebarModel.svelte';
  import SidebarRailTile from './SidebarRailTile.svelte';
  import SidebarToggleButton from './SidebarToggleButton.svelte';
  import ToolsRow from './ToolsRow.svelte';

  interface Props {
    model: SidebarModel;
    pane: ThreadPane | null;
    /** Whether the rail shows: the sidebar is collapsed, a peek open or not. */
    shown: boolean;
    /** The full peek lies over the rail, which then takes no focus. */
    covered: boolean;
    /** The part of the sidebar laid open beside the rail. */
    peek: SidebarPeekState;
    /** A tile was pressed: open its part of the sidebar, or close it again. */
    onTogglePeek: (target: SidebarPeekTarget, tile: HTMLElement) => void;
    /** Open that part of the sidebar and pin it open (e.g. New Group from the tile menu). */
    onOpenPeek: (target: SidebarPeekTarget, tile: HTMLElement) => void;
    /** The mouse entered a project or Assistants tile. */
    onHoverPeek: (event: PointerEvent, target: SidebarPeekTarget, tile: HTMLElement) => void;
    /** The mouse left a project or Assistants tile. */
    onLeavePeek: (event: PointerEvent) => void;
    /** Cancel any pending hover dwell (e.g. menu opened or rail left). */
    onCancelHover: () => void;
    /** Report the rail `<aside>` element while mounted, or null on unmount. */
    onRailMount?: (el: HTMLElement | null) => void;
    onSearch: () => void;
    onOpenSettings?: () => void;
  }

  let {
    model,
    pane,
    shown,
    covered,
    peek,
    onTogglePeek,
    onOpenPeek,
    onHoverPeek,
    onLeavePeek,
    onCancelHover,
    onRailMount,
    onSearch,
    onOpenSettings,
  }: Props = $props();

  const NO_THREADS: readonly Thread[] = [];
  const ASSISTANTS: SidebarPeekTarget = { kind: 'assistants' };
  const enter = createSurfaceEnter('left');

  let filtering = $derived(getThreadFilterQuery().trim() !== '');
  let updatePending = $derived(hasPendingUpdate());
  let showJumpHints = $derived(!covered && getRailJumpHintsVisible() && airspaceSurfaces().length === 0);
  let edges = $state.raw<ScrollEdges>({ start: false, end: false });

  function railJumpHint(index: number): string | null {
    if (!showJumpHints) return null;
    if (isKeybindingsLoaded() && keybindingForCommand(`sidebar.rail.jump.${index}`) === null) return null;
    return String(index);
  }

  function labelOf(entry: SidebarEntry): string {
    const label = model.labels.get(entry.id);
    return label ? formatPathLabel(label) : entry.name;
  }

  // One menu for the rail, on the project its gesture named. `menu` outlives
  // the menu's close, for the dialogs it opened; the tile it hangs from is
  // let go then, and when the rail goes.
  const actions = createProjectActions();
  let menu = $state.raw<{ target: ProjectTarget; peek: SidebarPeekTarget } | null>(null);
  let menuTile = $state.raw<HTMLElement | null>(null);
  let assistantsMenuTile = $state.raw<HTMLElement | null>(null);
  let newAssistantGrant = $derived(scopeGrant('threads:autonomy', selectedBackend()));
  let newAssistantOff = $derived(!assistantsOn(selectedBackend()));

  function closeMenu(reason?: PopoverCloseReason): void {
    const returnTo = reason === 'escape' ? menuTile : null;
    menuTile = null;
    if (returnTo?.isConnected) returnTo.focus({ preventScroll: true });
  }

  function closeAssistantsMenu(reason?: PopoverCloseReason): void {
    const returnTo = reason === 'escape' ? assistantsMenuTile : null;
    assistantsMenuTile = null;
    if (returnTo?.isConnected) returnTo.focus({ preventScroll: true });
  }

  function openMenu(entry: SidebarEntry, tile: HTMLElement): void {
    onCancelHover();
    closeAssistantsMenu();
    menu = {
      target: projectTarget(entry, labelOf(entry)),
      peek: { kind: 'project', rowKey: entry.rowKey },
    };
    menuTile = tile;
  }

  function openAssistantsMenu(tile: HTMLElement): void {
    onCancelHover();
    closeMenu();
    assistantsMenuTile = tile;
  }

  function hoverTile(event: PointerEvent, target: SidebarPeekTarget, tile: HTMLElement): void {
    if (menuTile !== null || assistantsMenuTile !== null) return;
    onHoverPeek(event, target, tile);
  }
  function railLifecycle(node: HTMLElement): () => void {
    onRailMount?.(node);
    const life = createLifetime();
    life.listen(window, 'blur', () => onCancelHover());
    life.add(() => {
      onRailMount?.(null);
      closeMenu();
      closeAssistantsMenu();
      onCancelHover();
    });
    return life.dispose;
  }
</script>

{#if shown}
  {#if hasMacIntegratedChrome()}
    <!-- Outside the scrolling rail and pane stacking contexts. -->
    <div class="mac-corner absolute left-0 top-0 z-[32] flex items-center justify-center bg-surface-0" inert={covered} data-testid="mac-sidebar-corner">
      <SidebarToggleButton />
      <div
        class="pointer-events-none absolute bottom-0 left-[48px] right-0 h-px bg-border-subtle"
        aria-hidden="true"
        data-testid="mac-corner-hairline"
      ></div>
    </div>
  {/if}
  <aside
    class="sidebar-rail list-scroll-surface flex h-full w-12 shrink-0 flex-col items-center overflow-x-hidden overflow-y-auto border-r border-border-subtle bg-transparent pt-3"
    aria-label="Sidebar rail"
    data-testid="sidebar-rail"
    inert={covered}
    {@attach enter}
    {@attach railLifecycle}
  >
    {#if !hasMacIntegratedChrome()}
      <div class="flex shrink-0"><SidebarToggleButton /></div>
    {/if}
    {#if anyAssistantsOn()}
      <div class="flex w-full shrink-0 flex-col items-center pt-2" data-testid="sidebar-rail-assistants-slot">
        <SidebarRailTile
          name="Assistants"
          threads={model.assistants}
          {pane}
          open={peek?.kind === 'assistants'}
          railKey="assistants"
          jumpHint={railJumpHint(0)}
          testId="sidebar-rail-assistants"
          onPress={(tile) => onTogglePeek(ASSISTANTS, tile)}
          onHover={(event, tile) => hoverTile(event, ASSISTANTS, tile)}
          onLeave={onLeavePeek}
          onMenu={openAssistantsMenu}
        >
          <span class="grid size-8 place-items-center rounded-[22%] bg-surface-2 text-fg-muted">
            <Icon icon={UsersRound} size={18} class="opacity-100" />
          </span>
        </SidebarRailTile>
      </div>
      <div class="my-1.5 h-px w-5 shrink-0 bg-border-subtle" role="separator" aria-hidden="true" data-testid="sidebar-rail-assistants-divider"></div>
    {/if}
    <!-- Never less than a few tiles: a window too short for that and the rest
         scrolls the whole rail. -->
    <div class={['relative flex min-h-24 w-full flex-1 flex-col', anyAssistantsOn() ? '' : 'mt-2']}>
      <div
        class="list-scroll-surface flex min-h-0 flex-1 flex-col items-center gap-2 overflow-y-auto scroll-py-5 py-1.5"
        data-testid="sidebar-rail-projects"
        {@attach trackScrollEdges((next) => { edges = next; })}
      >
        {#each model.visibleEntries as entry, i (entry.rowKey)}
          {@const target = { kind: 'project', rowKey: entry.rowKey } as const}
          <SidebarRailTile
            name={labelOf(entry)}
            threads={model.threadsByProject.get(entry.rowKey) ?? NO_THREADS}
            {pane}
            open={isSamePeek(peek, target)}
            railKey={entry.rowKey}
            jumpHint={i < 9 ? railJumpHint(i + 1) : null}
            testId="sidebar-rail-project"
            projectId={entry.id}
            onPress={(tile) => onTogglePeek(target, tile)}
            onHover={(event, tile) => hoverTile(event, target, tile)}
            onLeave={onLeavePeek}
            onMenu={(tile) => openMenu(entry, tile)}
          >
            <ProjectIcon icon={projectIcon(entry.id)} name={entry.name} prefix={model.labels.get(entry.id)?.prefix} size={32} tile />
          </SidebarRailTile>
        {/each}
      </div>
      {#if edges.start}
        <div class="pointer-events-none absolute inset-x-0 top-0 h-4 bg-linear-to-b from-surface-0 to-transparent" data-testid="sidebar-rail-fade-start"></div>
      {/if}
      {#if edges.end}
        <div class="pointer-events-none absolute inset-x-0 bottom-0 h-4 bg-linear-to-t from-surface-0 to-transparent" data-testid="sidebar-rail-fade-end"></div>
      {/if}
    </div>
    <div class="my-1.5 h-px w-5 shrink-0 bg-border-subtle" role="separator" aria-hidden="true" data-testid="sidebar-rail-bottom-divider"></div>
    <ToolsRow vertical />
    <div class="mt-2 flex w-full shrink-0 flex-col items-center gap-1 pb-2">
      <span class="relative flex">
        <IconButton
          label={`Search${chordHintSuffix('sidebar.focus-search')}`}
          title={filtering ? `Search: filtering by “${getThreadFilterQuery().trim()}”` : undefined}
          testId="sidebar-rail-search"
          onClick={onSearch}
        >
          <Icon icon={Search} size={16} class={filtering ? 'text-accent opacity-100' : ''} />
        </IconButton>
      </span>
      {#if onOpenSettings}
        <span class="relative flex">
          <IconButton
            label={updatePending ? 'Settings (update available)' : 'Settings'}
            testId="sidebar-rail-settings"
            onClick={onOpenSettings}
          >
            <Icon icon={Settings} size={16} />
          </IconButton>
          {#if updatePending}
            <span
              class="pointer-events-none absolute right-1.5 top-1.5 size-1.5 rounded-full bg-accent ring-[1.5px] ring-surface-0"
              data-testid="sidebar-rail-update-dot"
            ></span>
          {/if}
        </span>
      {/if}
    </div>
  </aside>
{/if}

<Popover
  anchor={assistantsMenuTile ?? undefined}
  open={assistantsMenuTile !== null}
  onClose={closeAssistantsMenu}
  dismissOnAnchorClick
  placement="bottom-start"
  role="none"
>
  {#snippet children()}
    <Menu ariaLabel="Assistants Actions" onClose={() => closeAssistantsMenu('escape')}>
      {#snippet children()}
        <MenuItem
          label="New Assistant…"
          disabled={newAssistantGrant !== 'granted' || newAssistantOff}
          title={grantBlockedTitle(newAssistantGrant) ?? (newAssistantOff ? assistantsOffOn(selectedBackend()) : undefined)}
          onSelect={() => {
            closeAssistantsMenu();
            openNewAssistantDialog({ targetPane: pane });
          }}
        />
      {/snippet}
    </Menu>
  {/snippet}
</Popover>

{#if menu}
  {@const { target, peek: rows } = menu}
  <ProjectContextMenu
    {target}
    {actions}
    anchor={menuTile ?? undefined}
    open={menuTile !== null}
    onClose={closeMenu}
    onRevealRows={() => { if (menuTile) onOpenPeek(rows, menuTile); }}
    onNewThread={() => void newThreadInProject(pane, target.id)}
    onNewAssistant={() => openNewAssistantDialog({ projectId: target.id, targetPane: pane })}
    onNewTerminal={() => void openTerminalThread({ projectId: target.id })}
  />
{/if}
