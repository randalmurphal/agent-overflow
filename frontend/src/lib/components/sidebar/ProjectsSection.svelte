<script lang="ts">
  import { ignoreRejection } from '../../utils/ignoreFailure';
  import { selectedBackend } from '../../stores/selectedBackend.svelte';
  // The sidebar's two sections, Assistants above Projects, in one scroll
  // area: the Projects header and list here, the Assistants section
  // (AssistantsSection) fed from the same bucketing, absent while no
  // computer this window shows has assistants on, and without the rows of
  // a computer that has them off (hiddenAssistantThread). What they list is
  // the sidebar's one model (./sidebarModel.svelte.ts). Owns the "Add project"
  // modal open state.
  //
  // A peek at one project (`onlyRowKey`) or at the assistants
  // (`onlyAssistants`) is this component showing that part alone, open
  // whatever its fold says.

  import { onDestroy, untrack } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { reorderProjects } from '../../stores/projects.svelte';
  import type { SidebarEntry } from './sidebarEntries';
  import { entryHasRows } from './sidebarListing';
  import type { SidebarModel } from './sidebarModel.svelte';
  import { revealProject, setEntryExpanded } from '../../stores/sidebarEntryContinuity.svelte';
  import {
    isSidebarSectionShown,
    setSidebarSectionExpanded,
  } from '../../stores/sidebar.svelte';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { userFacingError } from '../../utils/userFacingError';
  import { createLifetime } from '../../utils/lifetime';
  import { openTerminalThread } from '../../stores/threadCreation.svelte';
  import { openSessionImport } from '../../stores/sessionImport.svelte';
  import { scopeGrant } from '../../transport/scopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import History from '@lucide/svelte/icons/history';
  import Plus from '@lucide/svelte/icons/plus';
  import IconButton from '../primitives/IconButton.svelte';
  import Icon from '../primitives/Icon.svelte';
  import SidebarDeviceFilter from './SidebarDeviceFilter.svelte';
  import { sidebarBackendVisible, sidebarDeviceFilterActive } from '../../stores/sidebarDevices.svelte';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import {
    backendDisplayName,
    getAttachedBackends,
    hasMultipleBackends,
  } from '../../stores/attachedBackends.svelte';
  import { computerCatalogPending, loadSidebarCatalogs } from '../../stores/sidebarCatalogs';
  import { backendUnreachableSettled, getTransportStatusFor } from '../../stores/transportStatus.svelte';
  import { isTerminalConnectionStatus } from '../../transport/connectionRefusal';
  import CatalogStatusRow from './CatalogStatusRow.svelte';
  import ProjectList from './ProjectList.svelte';
  import {
    newThreadInProject,
    type ProjectNewThreadHandler,
    type ProjectNewTerminalHandler,
  } from './projectNewThread';
  import ProjectSortMenu from './ProjectSortMenu.svelte';
  import AddProjectModal from './AddProjectModal.svelte';
  import AssistantsSection from './AssistantsSection.svelte';
  import { anyAssistantsOn } from '../../stores/assistants.svelte';
  import SidebarSectionToggle from './SidebarSectionToggle.svelte';

  interface Props {
    model: SidebarModel;
    pane: ThreadPane | null;
    /** Show only this entry, without its section's header. */
    onlyRowKey?: string | null;
    /** Show only the Assistants section. */
    onlyAssistants?: boolean;
  }

  let { model, pane, onlyRowKey = null, onlyAssistants = false }: Props = $props();

  let addProjectOpen = $state(false);
  let flashProjectId: string | null = $state(null);

  // Session import walks the provider homes and writes threads.
  let importGrant = $derived(scopeGrant('threads:operate', selectedBackend()));

  let query = $derived(model.query);
  let scoped = $derived(onlyRowKey !== null || onlyAssistants);
  let projectsShown = $derived(scoped || isSidebarSectionShown('projects', query !== ''));
  let shownEntries = $derived(onlyRowKey === null
    ? model.visibleEntries
    : model.visibleEntries.filter((entry) => entry.rowKey === onlyRowKey));

  // Visible computers with a catalog that has not loaded, or whose thread
  // list is still held.
  let pendingCatalogs = $derived.by(() => getAttachedBackends().flatMap((entry) => {
    if (!sidebarBackendVisible(entry.id)) return [];
    const pending = computerCatalogPending(entry.id);
    if (pending === null) return [];
    return [{ backend: entry.id, name: hasMultipleBackends() ? backendDisplayName(entry) : '', ...pending }];
  }));

  // Only this computer's own pending lists get a line, and only while a load
  // can make progress: the computer is starting, dialing for the first time,
  // or connected and reading. While it is unreachable the banner says so and
  // carries Retry. A paired computer's connection and load state live in
  // the Projects menu (SidebarDeviceFilter.svelte), so a computer that is
  // off or keeps dropping changes nothing here but its own rows.
  let homeStatus = $derived(getTransportStatusFor(HOME_BACKEND).status);
  let homeLine = $derived(homeStatus === 'reconnecting' || isTerminalConnectionStatus(homeStatus)
    ? undefined
    : pendingCatalogs.find((pending) => pending.backend === HOME_BACKEND));

  // While a pending computer may still answer, what the list shows is
  // incomplete, so it is never presented as empty. One unreachable for
  // UNREACHABLE_SETTLE_MS no longer holds the empty state off: a person
  // with no projects is not left with a blank list while a computer is off.
  let awaitingCatalogs = $derived(pendingCatalogs.some((pending) => !backendUnreachableSettled(pending.backend)));

  // A search opens every row whose threads or groups matched, so its results
  // show without a chevron click. The opening is this section's view of the
  // search, never a write to the row's fold: a fold written here would be
  // copied to a checkout that splits off mid-search, and kept by a client
  // closed mid-search. A row shows open while its fold says so or the search
  // opens it.
  //
  // A row the user folds or unfolds during the search is theirs again: its
  // fold is written as always, and the search stops opening it until the row
  // stops matching or the search clears.
  const NO_ROWS: ReadonlySet<string> = new Set();
  let searchMatched = $derived.by(() => {
    if (!query) return NO_ROWS;
    const matched = new Set<string>();
    for (const entry of model.entries) {
      if (entryHasRows(entry, model)) matched.add(entry.rowKey);
    }
    return matched;
  });
  /** `toggled` less the rows `matched` lacks; the same set when it keeps them all. */
  function keepMatched(toggled: ReadonlySet<string>, matched: ReadonlySet<string>): ReadonlySet<string> {
    if (toggled.size === 0) return toggled;
    const kept = new Set([...toggled].filter((rowKey) => matched.has(rowKey)));
    if (kept.size === toggled.size) return toggled;
    return kept.size === 0 ? NO_ROWS : kept;
  }
  // Pruned from its own value: a row that stops matching drops its toggle,
  // which a derived would bring back when the row matched again.
  let searchToggled: ReadonlySet<string> = $state.raw(NO_ROWS);
  $effect.pre(() => {
    const matched = searchMatched;
    untrack(() => {
      searchToggled = keepMatched(searchToggled, matched);
    });
  });
  let searchOpened = $derived.by(() => {
    if (searchMatched.size === 0) return NO_ROWS;
    if (searchToggled.size === 0) return searchMatched;
    return new Set([...searchMatched].filter((rowKey) => !searchToggled.has(rowKey)));
  });

  function setRowExpanded(entry: SidebarEntry, expanded: boolean): void {
    if (searchMatched.has(entry.rowKey) && !searchToggled.has(entry.rowKey)) {
      searchToggled = new Set(searchToggled).add(entry.rowKey);
    }
    setEntryExpanded(entry.key, expanded);
  }

  const handleNewThread: ProjectNewThreadHandler = (projectId, options) => newThreadInProject(pane, projectId, options);

  // Per-project New Terminal from the compact menu (rooted at the project). openTerminalThread owns
  // its own error toast, so there's nothing to catch here.
  const handleNewTerminal: ProjectNewTerminalHandler = (projectId) => {
    void openTerminalThread({ projectId });
  };

  // Commit a manual reorder. The operation is the store's
  // (stores/projects.svelte.ts#reorderProjects): it writes the positions
  // locally so the list does not wait for the round trip, and puts back
  // what it wrote, where it is still what it wrote, if the write is
  // refused. What the user sees of a failure is this section's: the toast,
  // and a refresh of the tree, which reconciles an order the computer
  // applied in part.
  async function handleReorder(newOrderedIds: string[]): Promise<void> {
    try {
      await reorderProjects(newOrderedIds);
    } catch (err) {
      addErrorToast(userFacingError(err), err);
      await ignoreRejection(() => loadSidebarCatalogs(), 'observed-elsewhere');
    }
  }

  function handleAddClick(): void {
    addProjectOpen = true;
  }

  function handleAddClose(): void {
    addProjectOpen = false;
  }

  // Owns the flash-clear timer, so a quick unmount (or a back-to-back
  // flash) doesn't leave a stale timer firing against a disposed
  // component and writing to $state in an orphaned reactivity scope.
  const flashLife = createLifetime();
  onDestroy(flashLife.dispose);
  let endFlash: (() => void) | null = null;
  function flashProject(id: string): void {
    // The added or duplicate project is brought into view: a folded
    // Projects section unfolds, and so does its row.
    setSidebarSectionExpanded('projects', true);
    revealProject(id);
    flashProjectId = id;
    endFlash?.();
    // 1.2s feels substantial but not distracting.
    endFlash = flashLife.timeout(() => {
      if (flashProjectId === id) flashProjectId = null;
    }, 1200);
  }
</script>

<!--
  One scroll area for both sections: the Assistants section above, then
  the Projects header and list. ProjectList itself doesn't scroll. A peek at
  one part is as tall as that part, up to the peek's own limit.
-->
<div class={['min-h-0 overflow-y-auto', scoped ? 'py-1' : 'flex-1']} data-testid="sidebar-sections">
  {#if onlyRowKey === null && anyAssistantsOn()}
    <AssistantsSection
      assistants={model.assistants}
      {pane}
      searching={query !== ''}
      pinnedOpen={onlyAssistants}
    />
  {/if}
  {#if !onlyAssistants}
    <section
      class="flex flex-col"
      aria-label="Projects"
      data-testid="sidebar-projects-section"
    >
      {#if !scoped}
        <header class="flex items-center gap-1 px-3 pt-2 pb-1.5">
          <SidebarSectionToggle section="projects" label="Projects" shown={projectsShown} />
          <h2 class="flex-1 min-w-0"><SidebarDeviceFilter /></h2>
          <ProjectSortMenu />
          <IconButton
            label="Import Sessions"
            title={grantBlockedTitle(importGrant)}
            size="sm"
            disabled={importGrant !== 'granted'}
            onClick={() => openSessionImport()}
          >
            {#snippet children()}
              <span data-testid="sidebar-import-sessions-icon" class="flex items-center">
                <Icon icon={History} size={13} strokeWidth={2} class="opacity-80" />
              </span>
            {/snippet}
          </IconButton>
          <IconButton
            label="Add Project"
            size="sm"
            onClick={handleAddClick}
          >
            {#snippet children()}
              <span data-testid="sidebar-add-project-icon" class="flex items-center">
                <Icon icon={Plus} size={14} strokeWidth={2.2} class="opacity-80" />
              </span>
            {/snippet}
          </IconButton>
        </header>
      {/if}

      {#if projectsShown}
        <div data-flashing-project={flashProjectId}>
          {#if homeLine && !scoped}
            <div class="px-2 pt-1" data-testid="sidebar-catalog-status">
              <CatalogStatusRow backend={homeLine.backend} name={homeLine.name} kind={homeLine.kind} error={homeLine.error} />
            </div>
          {/if}
          {#if shownEntries.length > 0 || !awaitingCatalogs}
            <!-- Another project's peek is another list, not this one's rows moving. -->
            {#key onlyRowKey}
              <ProjectList
                entries={shownEntries}
                labels={model.labels}
                pinnedOpen={scoped}
                onSetExpanded={setRowExpanded}
                {searchOpened}
                emptyMessage={sidebarDeviceFilterActive() ? 'No projects on the selected computers.' : undefined}
                threadsByProject={model.threadsByProject}
                groupsByProject={model.groupsByProject}
                {pane}
                onNewThread={handleNewThread}
                onNewTerminal={handleNewTerminal}
                onReorder={handleReorder}
              />
            {/key}
          {/if}
        </div>
      {/if}
    </section>
  {/if}
</div>

<AddProjectModal
  open={addProjectOpen}
  onClose={handleAddClose}
  onDuplicate={(id) => flashProject(id)}
  onCreated={(p) => flashProject(p.id)}
/>
<!--
  The import surface itself is NOT mounted here. Sidebar renders this
  section only while expanded, so a mod+b collapse would unmount the modal
  mid-run. It hangs off App.svelte with the other store-gated overlays; this
  header owns the trigger only.
-->
