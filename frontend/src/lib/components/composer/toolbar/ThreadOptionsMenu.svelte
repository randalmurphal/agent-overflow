<script module lang="ts">
  type OptionsPopoverComponent = typeof import('./ThreadOptionsPopover.svelte').default;
  // Loaded on first open (or trigger hover/focus) so the accordion UI and
  // keyboard nav stay out of the startup bundle. Once resolved, cache the
  // component synchronously so later opens mount at full size on frame 0 and
  // Popover never measures an empty pending {#await} slot.
  let popoverComponent = $state.raw<OptionsPopoverComponent | null>(null);
  let popoverModule: Promise<OptionsPopoverComponent> | null = null;
  function loadOptionsPopover(): Promise<OptionsPopoverComponent> {
    if (!popoverModule) {
      popoverModule = import('./ThreadOptionsPopover.svelte').then(
        (mod) => {
          popoverComponent = mod.default;
          return mod.default;
        },
        (err: unknown) => {
          popoverModule = null;
          throw err;
        },
      );
    }
    return popoverModule;
  }
</script>

<script lang="ts">
  // Consolidates thread-level options (Agent Mode, Runtime Access Mode, MCP
  // servers, Plan sidebar) behind a single icon-only SlidersHorizontal trigger
  // immediately left of the fast/model cluster. Non-default states (Plan mode,
  // restricted Access) surface as compact monochrome/tinted Lucide icons right
  // beside the sliders button (zero text) and jump straight to their expanded
  // inline section when clicked.
  import { threadMachine } from '../../../stores/attachedBackends.svelte';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import type { RuntimeMode } from '../../../types/models';
  import type { CycleMode } from '../../../utils/modeCycle';
  import {
    attachMcpServers,
    mcpTargetFor,
    peekMcpServers,
  } from '../../../stores/mcpServers.svelte';
  import { registerComposerPicker } from '../../../stores/composerPickerRegistry.svelte';
  import { restorePickerFocus } from '../../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../../utils/popoverOwnership';
  import { errString } from '../../../utils/errors';
  import { ignoreRejection } from '../../../utils/ignoreFailure';
  import { chordHintSuffix } from '../../../stores/keybindings.svelte';
  import { currentAgentMode } from './agentModeCycle';
  import {
    ACCESS_TIERS,
    DEFAULT_ACCESS_MODE,
    DEFAULT_ACCESS_TIER,
    type OptionsSection,
  } from './threadOptionsMeta';
  import Icon from '../../primitives/Icon.svelte';
  import Popover from '../../primitives/Popover.svelte';
  import Compass from '@lucide/svelte/icons/compass';
  import ListTodo from '@lucide/svelte/icons/list-todo';
  import SlidersHorizontal from '@lucide/svelte/icons/sliders-horizontal';

  interface Props {
    pane: ThreadPane;
    showMode: boolean;
    showAccess: boolean;
    showMcp: boolean;
    hasCurrentPlan?: boolean;
  }

  let {
    pane,
    showMode,
    showAccess,
    showMcp,
    hasCurrentPlan = false,
  }: Props = $props();

  let backend = $derived(threadMachine(pane.threadId ?? '', pane.thread?.projectId));

  let anchorEl: HTMLDivElement | undefined = $state(undefined);
  let triggerEl: HTMLButtonElement | undefined = $state(undefined);
  let popoverInstance: { focusSection: (target: OptionsSection | 'first') => void } | undefined =
    $state(undefined);
  let open = $state(false);
  let expandedSection = $state<OptionsSection | null>(null);
  let focusTarget = $state<OptionsSection | 'first'>('first');

  let currentMode = $derived<CycleMode>(currentAgentMode(pane));
  let modeCycleSuffix = $derived(chordHintSuffix('mode.cycle'));

  let currentAccess = $derived<RuntimeMode>(
    ((pane.thread?.runtimeMode || DEFAULT_ACCESS_MODE) as RuntimeMode),
  );
  let currentAccessMeta = $derived(
    ACCESS_TIERS.find((t) => t.mode === currentAccess) ?? DEFAULT_ACCESS_TIER,
  );
  let accessRestricted = $derived(showAccess && currentAccess !== DEFAULT_ACCESS_MODE);
  let accessIndicatorTone = $derived(
    currentAccess === 'read-only' || currentAccess === 'approval-required'
      ? 'text-warning hover:bg-warning/10'
      : 'text-accent hover:bg-accent/10',
  );

  // Hold the MCP entity while mounted so the enabled count stays warm.
  let scopeProvider = $derived(pane.thread?.provider ?? '');
  let scopeThreadId = $derived(pane.threadId ?? '');
  let scopeWorkspacePath = $derived(pane.thread?.workspacePath ?? '');
  let mcpTarget = $derived(
    showMcp ? mcpTargetFor(scopeProvider, scopeThreadId, scopeWorkspacePath, backend) : null,
  );
  let enabledMcpCount = $derived(
    mcpTarget ? peekMcpServers(mcpTarget.key).filter((r) => !r.disabled).length : 0,
  );
  let mcpKey = $derived(mcpTarget?.key ?? null);
  $effect(() => {
    const key = mcpKey;
    if (key === null) return;
    const handle = attachMcpServers(key, {
      get backend() { return backend; },
      get provider() { return mcpTarget?.provider ?? ''; },
      get threadId() { return mcpTarget?.threadId ?? ''; },
      get workspacePath() { return mcpTarget?.workspacePath ?? ''; },
    });
    return () => handle.release();
  });

  let hasAnyOption = $derived(showMode || showAccess || showMcp || hasCurrentPlan);
  let optionsChordSuffix = $derived(chordHintSuffix('composer.picker.options'));
  let accessChordSuffix = $derived(chordHintSuffix('composer.picker.access'));

  function openMenu(section: OptionsSection | null = null): void {
    if (!pane.thread || !hasAnyOption) return;
    expandedSection = section;
    focusTarget = section ?? 'first';
    if (!open) {
      open = true;
    } else {
      popoverInstance?.focusSection(focusTarget);
    }
  }

  function closeMenu(reason?: PopoverCloseReason): void {
    open = false;
    expandedSection = null;
    restorePickerFocus(reason, { paneId: pane.paneId, triggerEl });
  }

  function handleTriggerClick(): void {
    if (open) {
      closeMenu();
      return;
    }
    openMenu(null);
  }

  function handleStatusIndicatorClick(section: OptionsSection): void {
    if (open && expandedSection === section) {
      closeMenu();
      return;
    }
    openMenu(section);
  }

  $effect(() => {
    const unregOptions = registerComposerPicker(pane.paneId, 'options', {
      isOpen: () => open && expandedSection !== 'access',
      open: () => openMenu(null),
      close: closeMenu,
    });
    const unregAccess = registerComposerPicker(pane.paneId, 'access', {
      isOpen: () => open && expandedSection === 'access',
      open: () => {
        if (!showAccess) return;
        openMenu('access');
      },
      close: closeMenu,
    });
    return () => {
      unregOptions();
      unregAccess();
    };
  });
</script>

{#if hasAnyOption}
  <div bind:this={anchorEl} class="flex shrink-0 items-center" data-testid="composer-options-cluster">
    {#if hasCurrentPlan}
      <button
        type="button"
        onclick={() => pane.togglePlanSidebar()}
        data-testid="composer-plan-sidebar-toggle"
        aria-label="Toggle Plan Sidebar"
        aria-pressed={pane.showPlanSidebar ? 'true' : 'false'}
        title="Toggle Plan Sidebar"
        class={[
          'inline-flex h-7 w-6 compact:h-9 compact:w-7 shrink-0 items-center justify-center rounded-[var(--radius-field)]',
          'transition-colors cursor-pointer',
          pane.showPlanSidebar
            ? 'bg-surface-2/60 text-fg ring-1 ring-inset ring-border-subtle'
            : 'text-fg-muted hover:text-fg hover:bg-surface-2/30',
          'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
        ].join(' ')}
      >
        <Icon icon={ListTodo} size={13} strokeWidth={1.75} class="opacity-85" />
      </button>
    {/if}

    {#if showMode && currentMode === 'plan'}
      <button
        type="button"
        onpointerenter={() => void ignoreRejection(loadOptionsPopover(), 'best-effort')}
        onclick={() => handleStatusIndicatorClick('mode')}
        disabled={!pane.thread}
        aria-label="Agent mode: Plan"
        title={`Plan mode${modeCycleSuffix}`}
        data-testid="composer-mode-indicator"
        data-mode="plan"
        class="inline-flex h-7 w-6 compact:h-9 compact:w-7 shrink-0 items-center justify-center rounded-[var(--radius-field)] text-accent transition-colors cursor-pointer hover:bg-accent/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:opacity-60 disabled:cursor-not-allowed"
      >
        <Icon icon={Compass} size={13} strokeWidth={1.85} />
      </button>
    {/if}

    {#if accessRestricted}
      <button
        type="button"
        onpointerenter={() => void ignoreRejection(loadOptionsPopover(), 'best-effort')}
        onclick={() => handleStatusIndicatorClick('access')}
        disabled={!pane.thread}
        aria-label={`Runtime Access Mode: ${currentAccessMeta.label}`}
        title={`${currentAccessMeta.label}: ${currentAccessMeta.description}${accessChordSuffix}`}
        data-testid="composer-access-indicator"
        data-mode={currentAccess}
        class="inline-flex h-7 w-6 compact:h-9 compact:w-7 shrink-0 items-center justify-center rounded-[var(--radius-field)] transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:opacity-60 disabled:cursor-not-allowed {accessIndicatorTone}"
      >
        <Icon icon={currentAccessMeta.icon} size={13} strokeWidth={1.85} />
      </button>
    {/if}

    <button
      bind:this={triggerEl}
      type="button"
      onpointerenter={() => void ignoreRejection(loadOptionsPopover(), 'best-effort')}
      onclick={handleTriggerClick}
      disabled={!pane.thread}
      aria-haspopup="menu"
      aria-expanded={open}
      aria-label="Thread options"
      title={`Thread options${optionsChordSuffix}`}
      data-testid="composer-options-trigger"
      class={[
        'inline-flex h-7 w-6 compact:h-9 compact:w-7 shrink-0 items-center justify-center rounded-[var(--radius-field)]',
        'transition-colors cursor-pointer',
        open
          ? 'bg-surface-2/60 text-fg ring-1 ring-inset ring-border-subtle'
          : 'text-fg-muted hover:text-fg hover:bg-surface-2/30',
        'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
        'disabled:opacity-60 disabled:cursor-not-allowed',
      ].join(' ')}
    >
      <Icon icon={SlidersHorizontal} size={14} strokeWidth={1.75} class="opacity-85" />
    </button>
  </div>

  {#snippet renderPopover(PopoverContent: OptionsPopoverComponent)}
    <PopoverContent
      bind:this={popoverInstance}
      {pane}
      {showMode}
      {showAccess}
      {showMcp}
      {hasCurrentPlan}
      {currentMode}
      {currentAccess}
      {currentAccessMeta}
      {enabledMcpCount}
      {expandedSection}
      {focusTarget}
      onExpandedChange={(next) => (expandedSection = next)}
      onClose={closeMenu}
    />
  {/snippet}

  <Popover
    anchor={anchorEl}
    {open}
    onClose={closeMenu}
    placement="top-end"
    role="none"
  >
    {#if popoverComponent}
      {@render renderPopover(popoverComponent)}
    {:else}
      {#await loadOptionsPopover()}
        <div class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[260px] px-3 py-2 text-xs text-fg-muted">
          Loading options…
        </div>
      {:then PopoverContent}
        {@render renderPopover(PopoverContent)}
      {:catch err}
        <div
          class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[260px] px-3 py-2 text-xs text-error"
          data-testid="composer-options-error"
        >
          Failed to load thread options: {errString(err)}
        </div>
      {/await}
    {/if}
  </Popover>
{/if}
