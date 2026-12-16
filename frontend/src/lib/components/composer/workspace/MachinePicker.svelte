<script lang="ts">
  // A draft stays on its repository when changing computers. If the target
  // has no registered checkout, ask for that folder explicitly.

  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import MonitorIcon from '@lucide/svelte/icons/monitor';
  import Icon from '../../primitives/Icon.svelte';
  import { composerTriggerClasses } from '../triggerClasses';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import Popover from '../../primitives/Popover.svelte';
  import { restorePickerFocus } from '../../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../../utils/popoverOwnership';
  import type { PopoverPlacement } from '../../../utils/popoverGeometry';
  import Menu from '../../primitives/Menu.svelte';
  import MenuItem from '../../primitives/MenuItem.svelte';
  import { getProject, projectSiblingOn } from '../../../stores/projects.svelte';
  import { switchDraftProject } from '../../../stores/threadCreation.svelte';
  import { setPaneBackend, setSelectedBackend } from '../../../stores/selectedBackend.svelte';
  import {
    attachedBackendEntry,
    backendDisplayName,
    backendOfflineLabel,
    backendReachable,
    getAttachedBackends,
    threadMachine,
  } from '../../../stores/attachedBackends.svelte';
  import { HOME_BACKEND, type BackendKey } from '../../../transport/backendKey';
  import { rememberProjectTarget } from '../../../stores/projectTargets';
  import { addComputerCheckout } from '../../../stores/computerProjects';
  import { hasRepoIdentity } from '../../../utils/repoKey';
  import AddProjectModal from '../../sidebar/AddProjectModal.svelte';
  import type { Project } from '../../../types/models';
  import { addErrorToast } from '../../../stores/toast.svelte';
  import { userFacingError } from '../../../utils/userFacingError';
  import { canOfferConversationTransfer, openConversationTransfer, supportsConversationTransfer } from '../../../stores/conversationTransfers.svelte';
  import { scopeGrant } from '../../../transport/scopes';
  import { grantBlockedTitle } from '../../../transport/scopeRefusal';
  import MenuDivider from '../../primitives/MenuDivider.svelte';
  import { openComputerConnectionDetails, openSettingsOverlay } from '../../../stores/settingsOverlay.svelte';
  import { settingsSectionAvailable } from '../../../stores/settingsSections';
  import { isCompactLayout } from '../../../stores/layoutMode.svelte';
  import { computerConnectionDetailsAvailable } from '../../../stores/computerConnectionDetails';

  interface Props {
    pane: ThreadPane;
    /** Host-owned trigger the menu anchors to when `hideTrigger` is set. */
    anchor?: HTMLElement;
    hideTrigger?: boolean;
    placement?: PopoverPlacement;
  }

  let { pane, anchor, hideTrigger = false, placement = 'top-start' }: Props = $props();

  let triggerEl: HTMLButtonElement | undefined = $state(undefined);
  let open = $state(false);
  let switching = $state(false);
  let addOn = $state<BackendKey | null>(null);
  let addForThread: string | null = null;
  let addFor = $state<Project | null>(null);

  // An assistant's new thread stays in its home on this computer (the
  // backend refuses the move): the assistant moves to it there.
  let isLocked = $derived(
    !pane.thread || Boolean(pane.thread.nextOfAgentId) || (!pane.hasDraftPlaceholder && pane.thread.isDraft !== true),
  );

  let backends = $derived(getAttachedBackends());
  let activeKey = $derived.by((): BackendKey => {
    const thread = pane.thread;
    if (!thread) return HOME_BACKEND;
    return threadMachine(thread.id, thread.projectId);
  });
  let activeLabel = $derived.by(() => {
    const entry = attachedBackendEntry(activeKey);
    return entry ? backendDisplayName(entry) : 'Computer';
  });
  let canTransfer = $derived(Boolean(pane.thread && !pane.thread.nextOfAgentId && isLocked && canOfferConversationTransfer(pane.thread) && scopeGrant('threads:operate', activeKey) === 'granted'));
  let selectable = $derived(!isLocked || canTransfer);
  // Read by a host that draws its own trigger (the compact chat header's
  // facts line): the label, and whether a tap does anything.
  export function label(): string { return activeLabel; }
  export function canPick(): boolean { return selectable; }
  export function openPicker(): void {
    if (!open && selectable && !switching) open = true;
  }

  function handleTrigger(): void {
    if (!selectable) return;
    open = !open;
  }

  function closeMenu(reason?: PopoverCloseReason): void {
    open = false;
    restorePickerFocus(reason, { triggerEl: anchor ?? triggerEl });
  }

  async function selectMachine(key: BackendKey): Promise<void> {
    if (!selectable || switching) return;
    if (!backendReachable(key) || scopeGrant('threads:operate', key) !== 'granted') return;
    const thread = pane.thread;
    if (!thread) return;
    if (key === activeKey) {
      closeMenu();
      return;
    }
    if (isLocked) {
      closeMenu();
      openConversationTransfer(thread, key);
      return;
    }
    switching = true;
    try {
      const entry = attachedBackendEntry(key);
      if (!entry) throw new Error('That computer is no longer attached');
      const project = thread.projectId ? projectSiblingOn(thread.projectId, key)?.project : undefined;
      if (!project) {
        addForThread = thread.id;
        addFor = thread.projectId ? getProject(thread.projectId)?.project ?? null : null;
        addOn = key;
        return;
      }
      await switchToProject(project, key);
    } catch (err) {
      addErrorToast(userFacingError(err), err);
    } finally {
      switching = false;
      closeMenu();
    }
  }
  // Settings → Devices → Computers: an offline computer cannot be picked,
  // and its Details open its row with the connection details.
  function manage(key?: BackendKey): void {
    closeMenu();
    if (key) openComputerConnectionDetails(key);
    else openSettingsOverlay('systems');
  }

  async function switchToProject(project: Project, key: BackendKey): Promise<void> {
    if (await switchDraftProject(pane, project)) {
      setPaneBackend(pane.paneId, key);
      setSelectedBackend(key);
      rememberProjectTarget(project, key);
    }
  }

  async function useAddedProject(project: Project): Promise<void> {
    const key = addOn;
    addOn = null;
    if (key === null || pane.thread?.id !== addForThread || isLocked) return;
    switching = true;
    try {
      await switchToProject(project, key);
    } catch (err) {
      addErrorToast(userFacingError(err), err);
    } finally {
      switching = false;
    }
  }

</script>

{#if pane.thread}
  {#if !hideTrigger}
  <button
    bind:this={triggerEl}
    type="button"
    onclick={handleTrigger}
    disabled={!selectable || switching}
    aria-haspopup={selectable ? 'menu' : undefined}
    aria-expanded={selectable ? open : undefined}
    data-workspace-location
    title={`Computer: ${activeLabel}`}
    aria-label={`Computer: ${activeLabel}`}
    data-header-picker="machine"
    data-testid="machine-picker-trigger"
    data-locked={!selectable || undefined}
    class={[
      composerTriggerClasses,
      // Same read as the locked project picker: a label, not a broken
      // control.
      !selectable ? '!opacity-100 !cursor-default hover:!bg-transparent' : '',
    ].join(' ')}
  >
    <Icon icon={MonitorIcon} size={12} strokeWidth={2} class="opacity-70" />
    <span class="truncate max-w-[160px] text-fg">{activeLabel}</span>
    {#if selectable}
      <Icon icon={ChevronDown} size={12} strokeWidth={2} class="opacity-60" />
    {/if}
  </button>
  {/if}

  {#if selectable}
    <Popover
      anchor={anchor ?? triggerEl}
      {open}
      onClose={closeMenu}
      {placement}
      role="none"
    >
      <Menu ariaLabel="Computer" onClose={closeMenu}>
        {#each backends as entry (entry.id)}
          {@const reachable = backendReachable(entry.id)}
          {@const grant = scopeGrant('threads:operate', entry.id)}
          {@const viewOnly = grant === 'refused'}
          {@const transferUnavailable = isLocked && entry.id !== activeKey && !supportsConversationTransfer(entry.id)}
          {@const details = !reachable && computerConnectionDetailsAvailable(entry.id)}
          <MenuItem
            label={backendDisplayName(entry)}
            description={!reachable ? backendOfflineLabel(entry.id) : viewOnly ? 'View only' : transferUnavailable ? 'Update required' : isLocked && entry.id !== activeKey ? 'Move or copy conversation…' : undefined}
            checked={entry.id === activeKey}
            disabled={!reachable || grant !== 'granted' || transferUnavailable}
            title={!reachable
              ? 'This computer is offline right now.'
              : viewOnly
                ? 'This connection can view threads but cannot create or move them'
                : grantBlockedTitle(grant)}
            onSelect={() => void selectMachine(entry.id)}
            actionText={details ? 'Details' : undefined}
            actionLabel={details ? `${backendDisplayName(entry)} details` : undefined}
            onAction={details ? () => manage(entry.id) : undefined}
          />
        {/each}
        {#if isCompactLayout() && settingsSectionAvailable('systems')}
          <MenuDivider />
          <MenuItem label="Manage computers" onSelect={() => manage()} />
        {/if}
      </Menu>
    </Popover>
  {/if}
{/if}


{#if addOn !== null}
  {@const target = attachedBackendEntry(addOn)}
  {@const computerName = target ? backendDisplayName(target) : 'that computer'}
  {@const source = addFor}
  <AddProjectModal
    open={true}
    initialBackend={addOn}
    lockBackend={true}
    title={source ? `Choose ${source.name} on ${computerName}` : undefined}
    description={source && hasRepoIdentity(source)
      ? `${computerName} has no checkout of ${source.name} yet. Pick the folder where it is cloned there.`
      : source?.identityError ? `The repository for ${source.name} could not be read. Adding will retry verification before choosing its checkout.`
      : source ? `Pick a folder on ${computerName}. It becomes its own project there.` : undefined}
    createProject={source ? (backend, path) => addComputerCheckout(source.id, backend, path) : undefined}
    onClose={() => { addOn = null; }}
    onCreated={(project) => void useAddedProject(project)}
    onDuplicate={(id) => {
      const project = getProject(id)?.project;
      if (project) void useAddedProject(project);
    }}
  />
{/if}
