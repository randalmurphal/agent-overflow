<script lang="ts">
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Monitor from '@lucide/svelte/icons/monitor';
  import Popover from '../primitives/Popover.svelte';
  import ProjectPicker from '../composer/workspace/ProjectPicker.svelte';
  import Folder from '@lucide/svelte/icons/folder';
  import FolderGit2 from '@lucide/svelte/icons/folder-git-2';
  import Icon from '../primitives/Icon.svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import MachinePicker from '../composer/workspace/MachinePicker.svelte';
  import EnvPicker from '../composer/workspace/EnvPicker.svelte';
  import BranchPicker from '../composer/workspace/BranchPicker.svelte';
  import { worktreeIntentForThread } from '../../stores/worktreeIntent.svelte';
  import WorktreeNameInput from '../composer/workspace/WorktreeNameInput.svelte';
  import { headerSegmentClasses, headerSegmentSeparatorClasses, type HeaderDensity } from './headerSegmentClasses';
  import { createWorkspaceChangeLockState } from '../../stores/workspaceChangeLock.svelte';
  import { hasMultipleBackends } from '../../stores/attachedBackends.svelte';
  import { checkoutDisplay, checkoutIcon, paneCheckout, type CheckoutKind } from '../../utils/checkout';

  let { pane, density }: { pane: ThreadPane; density?: HeaderDensity } = $props();
  const desktop = $derived(density !== undefined);
  const folded = $derived(density !== 'full');
  const inlineWorktree = $derived(!folded || density === 'checkout');
  const intent = $derived(worktreeIntentForThread(pane.thread));
  const workspaceLock = createWorkspaceChangeLockState(() => pane);
  let anchor: HTMLButtonElement | undefined = $state();
  let open = $derived.by(() => (void folded, false));
  let projectPicker: ReturnType<typeof ProjectPicker> | undefined = $state();
  let machinePicker: ReturnType<typeof MachinePicker> | undefined = $state();
  let branchPicker: ReturnType<typeof BranchPicker> | undefined = $state();
  let envPicker: ReturnType<typeof EnvPicker> | undefined = $state();

  // A single-computer app never names its computer.
  // An ask's copy (Thread.askCopy) is watched and stopped, never steered:
  // its machine, branch and worktree segments would move it or check out
  // the workspace it shares. The project stays beside the desktop title.
  let askCopy = $derived(Boolean(pane.thread?.askCopy));
  let showMachine = $derived(hasMultipleBackends() && !askCopy);
  let machineLabel = $derived(machinePicker?.label() ?? 'Computer');
  let machinePickable = $derived(machinePicker?.canPick() ?? false);
  let projectInMenu = $derived(!desktop && Boolean(pane.thread?.projectId));
  // A thread outside every project, such as an assistant's, has no
  // checkout: no branch or worktree segment.
  let hasCheckout = $derived(pane.workspace !== null && !askCopy);
  // The picker names the segment once mounted; until then, the checkout.
  let checkoutNamed = $derived(checkoutDisplay(paneCheckout(pane)));
  let branchLabel = $derived(branchPicker?.label() ?? checkoutNamed.label);
  let branchKind = $derived<CheckoutKind>(branchPicker?.kind() ?? checkoutNamed.kind);
  let branchTitle = $derived(branchPicker?.title() ?? checkoutNamed.title);
  let worktreeLabel = $derived(envPicker?.label() ?? 'Base');
  let atBase = $derived(envPicker?.atBase() ?? true);
  let hasFacts = $derived(Boolean(pane.thread && (showMachine || projectInMenu || hasCheckout)));

  let projectLabel = $derived(projectPicker?.label() || 'Project');
  const triggerLabel = $derived(hasCheckout ? branchLabel : desktop ? machineLabel : projectLabel);
  let locked = $derived(projectPicker?.locked() ?? true);
  const row = 'flex w-full items-center gap-2 rounded-[var(--radius-field)] px-2 py-2 enabled:hover:bg-surface-2 disabled:text-text-secondary';
  function choose(picker: { openPicker(): void } | undefined) {
    open = false;
    picker?.openPicker();
  }
</script>

{#if hasFacts}
  {#if desktop}
    <span class={headerSegmentSeparatorClasses} aria-hidden="true">/</span>
  {/if}
  <button
    bind:this={anchor}
    type="button"
    class="{headerSegmentClasses} workspace-toggle shrink-0 text-text-secondary {desktop ? 'desktop' : 'max-w-[32%]'}"
    aria-label="Workspace"
    aria-haspopup="dialog"
    aria-expanded={open}
    title={hasCheckout ? branchTitle : triggerLabel}
    data-testid="chat-header-facts"
    onclick={() => open = !open}
  >
    <Icon icon={hasCheckout ? checkoutIcon(branchKind) : desktop ? Monitor : Folder} size={12} class="shrink-0" />
    <span class="truncate">{triggerLabel}</span>
    <Icon icon={ChevronDown} size={11} class="shrink-0" />
  </button>

  <Popover {open} {anchor} placement="bottom-start" onClose={() => open = false} role="dialog">
    <div class="w-[min(19rem,calc(100vw-1rem))] rounded-[var(--radius-control)] border border-border-subtle bg-surface-1 p-1 text-xs text-fg shadow-menu" data-testid="workspace-menu">
      {#if showMachine}
        <button type="button" class={row} disabled={!machinePickable} data-locked={!machinePickable || undefined} data-testid="chat-header-machine" onclick={() => choose(machinePicker)}>
          <Icon icon={Monitor} size={14} class="shrink-0" /> Computer
          <span class="ml-auto truncate">{machineLabel}</span>
          {#if machinePickable}<Icon icon={ChevronRight} size={12} class="shrink-0" />{/if}
        </button>
      {/if}
      {#if projectInMenu}
        <button type="button" class={row} disabled={locked} data-locked={locked || undefined} data-testid="chat-header-project" onclick={() => choose(projectPicker)}>
          <Icon icon={Folder} size={14} class="shrink-0" /> Project
          <span class="ml-auto truncate">{projectLabel}</span>
          {#if !locked}<Icon icon={ChevronRight} size={12} class="shrink-0" />{/if}
        </button>
      {/if}
      {#if hasCheckout}
        <button type="button" class={row} title={branchTitle} data-testid="chat-header-branch" data-checkout-kind={branchKind} onclick={() => choose(branchPicker)}>
          <Icon icon={checkoutIcon(branchKind)} size={14} class="shrink-0" /> Branch
          <span class="ml-auto truncate">{branchLabel}</span>
          <Icon icon={ChevronRight} size={12} class="shrink-0" />
        </button>
        <button type="button" class={row} data-testid="chat-header-worktree" data-at-base={atBase || undefined} onclick={() => choose(envPicker)}>
          <Icon icon={atBase ? Folder : FolderGit2} size={14} class="shrink-0" /> Worktree
          <span class="ml-auto truncate" data-testid="chat-header-worktree-label">{worktreeLabel}</span>
          <Icon icon={ChevronRight} size={12} class="shrink-0" />
        </button>
      {/if}
    </div>
  </Popover>

  <!-- Keep shortcut targets mounted and anchored after the menu closes. -->
  {#if showMachine}
    <MachinePicker bind:this={machinePicker} {pane} hideTrigger={!desktop} anchor={folded ? anchor : undefined} placement="bottom-start" />
  {/if}
  {#if projectInMenu}
    <ProjectPicker bind:this={projectPicker} {pane} {anchor} />
  {/if}
  {#if hasCheckout}
    <BranchPicker bind:this={branchPicker} {pane} hideTrigger={!desktop} anchor={folded ? anchor : undefined} />
    <EnvPicker bind:this={envPicker} {pane} {workspaceLock} hideTrigger={!desktop} anchor={inlineWorktree ? undefined : anchor} />
    {#if desktop && (intent.creatingBranch || intent.mode === 'new-worktree')}
      <div class="header-naming flex min-w-0">
        <WorktreeNameInput {pane} {workspaceLock} />
      </div>
    {/if}
  {/if}
{/if}

<style>
  /* Keep each picker mounted once, including its shortcut and open menu.
     The density measurement can expose an inline trigger before committing. */
  :global([data-density='full']) .workspace-toggle.desktop,
  :global(.chat-identity:not([data-density='full']) [data-header-picker='machine']),
  :global(.chat-identity:not([data-density='full']) [data-header-picker='branch']),
  :global(.chat-identity:is([data-density='branch'], [data-density='short'], [data-density='icon']) [data-header-picker='worktree']),
  :global([data-density='icon']) .workspace-toggle.desktop > .truncate {
    display: none;
  }
  .workspace-toggle.desktop {
    max-width: 12rem;
    font-size: 0.6875rem;
  }
  :global([data-density='short']) .workspace-toggle.desktop {
    max-width: 7rem;
  }
</style>
