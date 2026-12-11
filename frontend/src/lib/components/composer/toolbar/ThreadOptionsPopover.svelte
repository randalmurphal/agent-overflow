<script module lang="ts">
  type McpListComponent = typeof import('./McpServersList.svelte').default;
  // Loaded on first expand of the MCP servers section so its OAuth, reconnect,
  // and row-action helpers stay out of the startup bundle. Once resolved, cache
  // the component synchronously so later expands mount without an empty await frame.
  let mcpListComponent = $state.raw<McpListComponent | null>(null);
  let mcpListModule: Promise<McpListComponent> | null = null;
  function loadMcpServersList(): Promise<McpListComponent> {
    if (!mcpListModule) {
      mcpListModule = import('./McpServersList.svelte').then(
        (mod) => {
          mcpListComponent = mod.default;
          return mod.default;
        },
        (err: unknown) => {
          mcpListModule = null;
          throw err;
        },
      );
    }
    return mcpListModule;
  }
</script>

<script lang="ts">
  import { tick } from 'svelte';
  import { isEmptyDraftCleanupPending, settleEmptyDraftCleanup } from '../../../stores/emptyDraftCleanup';
  import { threadMachine } from '../../../stores/attachedBackends.svelte';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import type { RuntimeMode, Thread } from '../../../types/models';
  import type { CycleMode } from '../../../utils/modeCycle';
  import { asProviderID } from '../../../types/providers';
  import {
    ensureProviderModels,
    getProviderModels,
  } from '../../../stores/providerModels.svelte';
  import { UpdateThreadRuntimeMode } from '../../../stores/bindings';
  import { updatePlaceholderDefaults } from '../../../stores/newThreadDefaults';
  import { syncThreadReply } from '../../../stores/panes.svelte';
  import { threadRowFrameMark } from '../../../stores/threadRowFrames';
  import { addErrorToast } from '../../../stores/toast.svelte';
  import { errString } from '../../../utils/errors';
  import { isLocalEnter } from '../../../utils/localEnter';
  import type { PopoverCloseReason } from '../../../utils/popoverOwnership';
  import { chordHintForCommand } from '../../../stores/keybindings.svelte';
  import { setAgentMode } from './agentModeCycle';
  import { attachPopoverPanelFocus } from './popoverFocus';
  import { ACCESS_TIERS, type AccessTierMeta, type OptionsSection } from './threadOptionsMeta';
  import Icon from '../../primitives/Icon.svelte';
  import Bot from '@lucide/svelte/icons/bot';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Compass from '@lucide/svelte/icons/compass';
  import ListTodo from '@lucide/svelte/icons/list-todo';
  import Plug from '@lucide/svelte/icons/plug';

  interface Props {
    pane: ThreadPane;
    showMode: boolean;
    showAccess: boolean;
    showMcp: boolean;
    hasCurrentPlan: boolean;
    currentMode: CycleMode;
    currentAccess: RuntimeMode;
    currentAccessMeta: AccessTierMeta;
    enabledMcpCount: number;
    expandedSection: OptionsSection | null;
    focusTarget: OptionsSection | 'first';
    onExpandedChange: (next: OptionsSection | null) => void;
    onClose: (reason?: PopoverCloseReason) => void;
  }

  let {
    pane,
    showMode,
    showAccess,
    showMcp,
    hasCurrentPlan,
    currentMode,
    currentAccess,
    currentAccessMeta,
    enabledMcpCount,
    expandedSection,
    focusTarget,
    onExpandedChange,
    onClose,
  }: Props = $props();

  const MODE_OPTIONS: ReadonlyArray<{
    mode: CycleMode;
    label: string;
    description: string;
    icon: typeof Bot;
  }> = [
    { mode: 'chat', label: 'Build', description: 'Edit files and run commands.', icon: Bot },
    { mode: 'plan', label: 'Plan', description: 'Draft and refine a plan before making edits.', icon: Compass },
  ];

  let backend = $derived(threadMachine(pane.threadId ?? '', pane.thread?.projectId));
  let currentModeLabel = $derived(currentMode === 'plan' ? 'Plan' : 'Build');
  let modeCycleHint = $derived(chordHintForCommand('mode.cycle'));
  let optionsChordHint = $derived(chordHintForCommand('composer.picker.options'));

  let activeProvider = $derived(asProviderID(pane.thread?.provider));
  let activeModel = $derived(pane.thread?.model ?? '');
  let autoModeUnsupported = $derived.by(() => {
    if (!activeProvider || !activeModel) return false;
    const info = getProviderModels(activeProvider, backend).find(
      (candidate) => candidate.slug === activeModel,
    );
    return info?.supportsAutoMode === false;
  });

  function warmModelCapabilities(): void {
    const provider = activeProvider;
    if (!provider || !activeModel) return;
    ensureProviderModels(provider, backend).catch((err: unknown) => {
      console.error('GetModelsForProvider failed:', err);
    });
  }

  $effect(() => {
    if (expandedSection === 'access') warmModelCapabilities();
  });

  function toggleSection(section: OptionsSection): void {
    onExpandedChange(expandedSection === section ? null : section);
  }

  async function selectMode(mode: CycleMode): Promise<void> {
    if (!pane.thread) return;
    onClose();
    await setAgentMode(pane, mode);
  }

  async function selectAccess(mode: RuntimeMode): Promise<void> {
    if (!pane.thread || mode === currentAccess) {
      onClose();
      return;
    }
    onClose();
    try {
      if (isEmptyDraftCleanupPending(pane.threadId)) await settleEmptyDraftCleanup(pane.threadId);
      if (pane.hasDraftPlaceholder) {
        await updatePlaceholderDefaults(pane, { runtimeMode: mode });
      } else {
        const threadId = pane.threadId;
        if (!threadId) return;
        const mark = threadRowFrameMark();
        const updated = (await UpdateThreadRuntimeMode(threadId, mode)) as Thread;
        syncThreadReply(updated, mark);
      }
    } catch (err) {
      addErrorToast(`Failed to set access mode: ${errString(err)}`, err);
    }
  }

  function getFocusableItems(container: HTMLElement): HTMLElement[] {
    return Array.from(
      container.querySelectorAll<HTMLElement>(
        '[data-options-focusable], [role="menuitem"], [role="menuitemcheckbox"], [role="menuitemradio"]',
      ),
    ).filter(
      (el) => !el.hasAttribute('disabled') && el.getAttribute('aria-disabled') !== 'true',
    );
  }

  function focusItem(container: HTMLElement, target: HTMLElement): void {
    const items = getFocusableItems(container);
    for (const el of items) el.tabIndex = el === target ? 0 : -1;
    target.focus({ preventScroll: true });
  }

  function focusSectionTarget(container: HTMLElement, target: OptionsSection | 'first'): void {
    const items = getFocusableItems(container);
    if (items.length === 0) return;
    if (target !== 'first') {
      const body = container.querySelector<HTMLElement>(`[data-options-body="${target}"]`);
      if (body) {
        const bodyItems = getFocusableItems(body);
        const preferred =
          bodyItems.find((el) => el.getAttribute('aria-checked') === 'true') ?? bodyItems[0];
        if (preferred) {
          focusItem(container, preferred);
          return;
        }
      }
      const header = container.querySelector<HTMLElement>(`[data-options-section="${target}"]`);
      if (header) {
        focusItem(container, header);
        return;
      }
    }
    focusItem(container, items[0]);
  }

  let panelEl: HTMLElement | undefined;
  export function focusSection(target: OptionsSection | 'first'): void {
    void tick().then(() => {
      if (panelEl) focusSectionTarget(panelEl, target);
    });
  }

  function attachPanel(node: HTMLDivElement): () => void {
    return attachPopoverPanelFocus(
      node,
      (el) => focusSectionTarget(el, focusTarget),
      (el) => {
        panelEl = el;
      },
    );
  }

  function handlePanelKeydown(e: KeyboardEvent): void {
    const container = e.currentTarget as HTMLElement;
    const items = getFocusableItems(container);
    if (items.length === 0) return;
    const active = document.activeElement as HTMLElement | null;
    const idx = active ? items.indexOf(active) : -1;

    const plain = !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;
    const isDown = e.key === 'ArrowDown' || (plain && e.key === 'j');
    const isUp = e.key === 'ArrowUp' || (plain && e.key === 'k');
    const isRight = e.key === 'ArrowRight' || (plain && e.key === 'l');
    const isLeft = e.key === 'ArrowLeft' || (plain && e.key === 'h');

    if (e.key === 'Escape') {
      e.preventDefault();
      onClose('escape');
      return;
    }

    if (isDown) {
      e.preventDefault();
      const next = idx < 0 ? 0 : (idx + 1) % items.length;
      focusItem(container, items[next]);
      return;
    }
    if (isUp) {
      e.preventDefault();
      const prev = idx < 0 ? items.length - 1 : (idx - 1 + items.length) % items.length;
      focusItem(container, items[prev]);
      return;
    }
    if (e.key === 'Home') {
      e.preventDefault();
      focusItem(container, items[0]);
      return;
    }
    if (e.key === 'End') {
      e.preventDefault();
      focusItem(container, items[items.length - 1]);
      return;
    }

    if (isRight && active?.dataset.optionsSection) {
      const section = active.dataset.optionsSection as OptionsSection;
      e.preventDefault();
      if (expandedSection !== section) onExpandedChange(section);
      void tick().then(() => {
        if (panelEl) focusSectionTarget(panelEl, section);
      });
      return;
    }

    if (isLeft && active) {
      const bodyEl = active.closest<HTMLElement>('[data-options-body]');
      const section =
        (bodyEl?.dataset.optionsBody as OptionsSection | undefined) ??
        (active.dataset.optionsSection as OptionsSection | undefined);
      if (section && expandedSection === section) {
        e.preventDefault();
        onExpandedChange(null);
        const header = container.querySelector<HTMLElement>(`[data-options-section="${section}"]`);
        if (header) focusItem(container, header);
      }
      return;
    }

    if ((isLocalEnter(e) || e.key === ' ') && active?.dataset.optionsFocusable !== undefined) {
      e.preventDefault();
      if (!e.repeat) active.click();
    }
  }
</script>

<div
  {@attach attachPanel}
  role="menu"
  tabindex={-1}
  aria-label="Thread options"
  onkeydown={handlePanelKeydown}
  class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[260px] max-w-[min(22rem,calc(100vw-1rem))] overflow-hidden focus-visible:outline-none"
  data-menu
  data-testid="composer-options-popover"
>
  <div class="flex items-center justify-between border-b border-border-subtle px-3 py-1.5 text-[0.625rem] font-semibold uppercase tracking-wider text-fg-subtle">
    <span>Thread options</span>
    {#if optionsChordHint}
      <span class="font-mono font-normal tracking-normal text-fg-hint">{optionsChordHint}</span>
    {/if}
  </div>

  {#if showMode}
    <div class="border-b border-border-subtle last:border-b-0">
      <button
        type="button"
        tabindex={-1}
        aria-expanded={expandedSection === 'mode'}
        data-options-focusable=""
        data-options-section="mode"
        data-testid="composer-options-mode-row"
        onclick={() => toggleSection('mode')}
        class="flex w-full items-center justify-between gap-2 px-3 py-2 text-xs text-fg transition-colors cursor-pointer hover:bg-surface-2/40 focus:bg-surface-2/40 focus-visible:outline-none compact:py-2.5"
      >
        <span class="inline-flex items-center gap-2 text-fg-muted">
          <Icon icon={currentMode === 'plan' ? Compass : Bot} size={13} strokeWidth={1.8} />
          <span class="text-fg">Mode</span>
        </span>
        <span class="inline-flex items-center gap-1.5 font-mono text-[0.6875rem] text-fg-muted">
          <span>{currentModeLabel}</span>
          <Icon icon={expandedSection === 'mode' ? ChevronDown : ChevronRight} size={12} strokeWidth={2} class="opacity-70" />
        </span>
      </button>
      {#if expandedSection === 'mode'}
        <div class="space-y-0.5 bg-surface-2/20 px-2 pb-2 pt-1" data-options-body="mode" role="group" aria-label="Agent mode">
          {#each MODE_OPTIONS as opt (opt.mode)}
            {@const selected = currentMode === opt.mode}
            <button
              type="button"
              role="menuitemradio"
              aria-checked={selected}
              tabindex={-1}
              data-options-focusable=""
              data-testid={`composer-options-mode-${opt.mode}`}
              onclick={() => void selectMode(opt.mode)}
              class={[
                'flex w-full items-start gap-2 rounded-[var(--radius-field)] px-2 py-1.5 text-left text-xs transition-colors cursor-pointer compact:py-2',
                'focus-visible:outline-none focus:bg-surface-2/60',
                selected ? 'bg-accent/12 text-fg' : 'text-fg-muted hover:bg-surface-2/45 hover:text-fg',
              ].join(' ')}
            >
              <Icon icon={opt.icon} size={13} strokeWidth={1.8} class="mt-0.5 shrink-0 opacity-85" />
              <span class="min-w-0 flex-1">
                <span class="flex items-center justify-between gap-2">
                  <span class="font-medium text-fg">{opt.label}</span>
                  {#if selected}
                    <span class="text-accent/85" aria-hidden="true">&#10003;</span>
                  {:else if modeCycleHint}
                    <span class="font-mono text-[0.625rem] text-fg-hint">{modeCycleHint}</span>
                  {/if}
                </span>
                <span class="block text-[0.6875rem] leading-4 text-fg-hint">{opt.description}</span>
              </span>
            </button>
          {/each}
        </div>
      {/if}
    </div>
  {/if}

  {#if showAccess}
    <div class="border-b border-border-subtle last:border-b-0">
      <button
        type="button"
        tabindex={-1}
        aria-expanded={expandedSection === 'access'}
        data-options-focusable=""
        data-options-section="access"
        data-testid="composer-options-access-row"
        onclick={() => toggleSection('access')}
        class="flex w-full items-center justify-between gap-2 px-3 py-2 text-xs text-fg transition-colors cursor-pointer hover:bg-surface-2/40 focus:bg-surface-2/40 focus-visible:outline-none compact:py-2.5"
      >
        <span class="inline-flex items-center gap-2 text-fg-muted">
          <Icon icon={currentAccessMeta.icon} size={13} strokeWidth={1.8} />
          <span class="text-fg">Access</span>
        </span>
        <span class="inline-flex items-center gap-1.5 font-mono text-[0.6875rem] text-fg-muted">
          <span>{currentAccessMeta.label}</span>
          <Icon icon={expandedSection === 'access' ? ChevronDown : ChevronRight} size={12} strokeWidth={2} class="opacity-70" />
        </span>
      </button>
      {#if expandedSection === 'access'}
        <div class="space-y-0.5 bg-surface-2/20 px-2 pb-2 pt-1" data-options-body="access" role="group" aria-label="Runtime Access Mode">
          {#each ACCESS_TIERS as tier (tier.mode)}
            {@const unavailable = tier.mode === 'auto' && autoModeUnsupported}
            {@const selected = tier.mode === currentAccess}
            <button
              type="button"
              role="menuitemradio"
              aria-checked={selected}
              aria-disabled={unavailable ? 'true' : undefined}
              disabled={unavailable}
              tabindex={-1}
              data-options-focusable=""
              data-testid={`composer-options-access-${tier.mode}`}
              onclick={() => void selectAccess(tier.mode)}
              class={[
                'flex w-full items-start gap-2 rounded-[var(--radius-field)] px-2 py-1.5 text-left text-xs transition-colors compact:py-2',
                'focus-visible:outline-none focus:bg-surface-2/60',
                unavailable
                  ? 'cursor-not-allowed opacity-50'
                  : selected
                    ? 'cursor-pointer bg-accent/12 text-fg'
                    : 'cursor-pointer text-fg-muted hover:bg-surface-2/45 hover:text-fg',
              ].join(' ')}
            >
              <Icon icon={tier.icon} size={13} strokeWidth={1.8} class="mt-0.5 shrink-0 opacity-85" />
              <span class="min-w-0 flex-1">
                <span class="flex items-center justify-between gap-2">
                  <span class="font-medium text-fg">{tier.label}</span>
                  {#if selected}
                    <span class="text-accent/85" aria-hidden="true">&#10003;</span>
                  {/if}
                </span>
                <span class="block text-[0.6875rem] leading-4 text-fg-hint">
                  {unavailable ? 'Not supported by the current model.' : tier.description}
                </span>
              </span>
            </button>
          {/each}
        </div>
      {/if}
    </div>
  {/if}

  {#if showMcp}
    <div class="border-b border-border-subtle last:border-b-0">
      <button
        type="button"
        tabindex={-1}
        aria-expanded={expandedSection === 'mcp'}
        data-options-focusable=""
        data-options-section="mcp"
        data-enabled-count={enabledMcpCount}
        data-testid="composer-options-mcp-row"
        onclick={() => toggleSection('mcp')}
        class="flex w-full items-center justify-between gap-2 px-3 py-2 text-xs text-fg transition-colors cursor-pointer hover:bg-surface-2/40 focus:bg-surface-2/40 focus-visible:outline-none compact:py-2.5"
      >
        <span class="inline-flex items-center gap-2 text-fg-muted">
          <Icon icon={Plug} size={13} strokeWidth={1.8} />
          <span class="text-fg">MCP servers</span>
        </span>
        <span class="inline-flex items-center gap-1.5 font-mono text-[0.6875rem] text-fg-muted">
          <span data-testid="composer-mcp-count">{enabledMcpCount} on</span>
          <Icon icon={expandedSection === 'mcp' ? ChevronDown : ChevronRight} size={12} strokeWidth={2} class="opacity-70" />
        </span>
      </button>
      {#if expandedSection === 'mcp'}
        <div class="max-h-[260px] overflow-y-auto bg-surface-2/20 py-1" data-options-body="mcp">
          {#if mcpListComponent}
            {@const McpList = mcpListComponent}
            <McpList {pane} />
          {:else}
            {#await loadMcpServersList()}
              <div class="px-3 py-3 text-[0.75rem] text-fg-muted" data-testid="mcp-menu-loading">
                Loading MCP servers…
              </div>
            {:then McpList}
              <McpList {pane} />
            {:catch err}
              <div class="px-3 py-2 text-[0.75rem] text-error" data-testid="mcp-menu-error">
                Failed to load MCP servers: {errString(err)}
              </div>
            {/await}
          {/if}
        </div>
      {/if}
    </div>
  {/if}

  {#if hasCurrentPlan}
    <div class="border-b border-border-subtle last:border-b-0">
      <button
        type="button"
        role="menuitemcheckbox"
        aria-checked={pane.showPlanSidebar}
        tabindex={-1}
        data-options-focusable=""
        data-testid="composer-options-plan-row"
        onclick={() => {
          pane.togglePlanSidebar();
          onClose();
        }}
        class="flex w-full items-center justify-between gap-2 px-3 py-2 text-xs text-fg transition-colors cursor-pointer hover:bg-surface-2/40 focus:bg-surface-2/40 focus-visible:outline-none compact:py-2.5"
      >
        <span class="inline-flex items-center gap-2 text-fg-muted">
          <Icon icon={ListTodo} size={13} strokeWidth={1.8} />
          <span class="text-fg">Plan sidebar</span>
        </span>
        <span class="font-mono text-[0.6875rem] text-fg-muted">
          {pane.showPlanSidebar ? 'Shown' : 'Hidden'}
        </span>
      </button>
    </div>
  {/if}
</div>
