<script module lang="ts">
  type Panels = typeof import('./composerPickerPanels');
  // Cache both panels together so switching tabs never moves focus to a loader.
  let loaded = $state.raw<Panels | null>(null);
  let pending: Promise<Panels> | null = null;
  function loadPanels(): Promise<Panels> {
    return pending ??= import('./composerPickerPanels').then(
      (panels) => (loaded = panels),
      (err: unknown) => {
        pending = null;
        throw err;
      },
    );
  }
</script>

<script lang="ts">
  import { getSettings } from '../../../stores/settings.svelte';
  import { getProviderDefinition } from '../../../providers/catalog';
  import { threadMachine } from '../../../stores/attachedBackends.svelte';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import type {
    ContextWindowOption,
    ModelInfo,
    ReasoningEffortOption,
  } from '../../../types/settings';
  import { asProviderID } from '../../../providers/catalog';
  import {
    ensureProviderModels,
    getProviderModels,
  } from '../../../stores/providerModels.svelte';
  import { errString } from '../../../utils/errors';
  import { formatTokens } from '../../../utils/format';
  import { effortLabel, FALLBACK_EFFORTS } from '../../../utils/effortLabels';
  import { displayModelLabel } from '../../../utils/modelLabels';
  import { getFastModeReport } from '../../../stores/fastModeState.svelte';
  import { fastModeContradictionText, isFastModeContradicted } from '../../../utils/fastMode';
  import { ignoreRejection } from '../../../utils/ignoreFailure';
  import Zap from '@lucide/svelte/icons/zap';
  import Icon from '../../primitives/Icon.svelte';
  import Popover from '../../primitives/Popover.svelte';
  import ModelProviderTrigger from './ModelProviderTrigger.svelte';
  import type { Effort, ModelFocusSection } from './ModelProviderPopover.svelte';
  import { registerComposerPicker } from '../../../stores/composerPickerRegistry.svelte';
  import { restorePickerFocus } from '../../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../../utils/popoverOwnership';

  import type { RuntimeMode } from '../../../types/models';
  import type { CycleMode } from '../../../utils/modeCycle';
  import {
    attachMcpServers,
    mcpTargetFor,
    peekMcpServers,
  } from '../../../stores/mcpServers.svelte';
  import { chordHintSuffix } from '../../../stores/keybindings.svelte';
  import { currentAgentMode } from './agentModeCycle';
  import {
    ACCESS_TIERS,
    DEFAULT_ACCESS_MODE,
    DEFAULT_ACCESS_TIER,
    type OptionsSection,
  } from './threadOptionsMeta';
  import Compass from '@lucide/svelte/icons/compass';
  import ListTodo from '@lucide/svelte/icons/list-todo';

  interface Props {
    pane: ThreadPane;
    showMode?: boolean;
    showAccess?: boolean;
    showMcp?: boolean;
    hasCurrentPlan?: boolean;
  }

  let { pane, showMode = false, showAccess = false, showMcp = false, hasCurrentPlan = false }: Props = $props();
  let backend = $derived(threadMachine(pane.threadId ?? '', pane.thread?.projectId));

  let triggerEl: HTMLButtonElement | undefined = $state(undefined);
  let popoverInstance: { focusSectionNow: (section: ModelFocusSection) => void } | undefined = $state(undefined);
  const tabClasses = 'flex-1 rounded-[var(--radius-field)] px-1 py-1.5 compact:py-2 cursor-pointer hover:text-fg aria-pressed:bg-surface-3 aria-pressed:text-fg focus-visible:ring-2 focus-visible:ring-accent';
  let applying = $state(false);
  let panel = $state<'model' | 'options' | null>(null);
  let open = $derived(panel !== null);
  let optionsInstance: { focusSection: (target: OptionsSection | 'first') => void } | undefined =
    $state(undefined);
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

  let focusSection = $state<ModelFocusSection>('model');

  let activeProvider = $derived(asProviderID(pane.thread?.provider));
  // Effort/context/fast-mode settings belong to the durable requested model.
  // A classifier fallback changes only the live model display; applying Opus
  // capabilities here would mutate the saved Fable profile with the wrong menu.
  let requestedModel = $derived(pane.thread?.model ?? '');
  let activeModelInfo = $derived<ModelInfo | undefined>(
    activeProvider
      ? getProviderModels(activeProvider, backend).find((candidate) => candidate.slug === requestedModel)
      : undefined,
  );
  let currentEffort = $derived<Effort>(
    (pane.thread?.reasoningEffort as Effort | undefined) ?? 'medium',
  );
  let currentFast = $derived(pane.thread?.fastMode === true);
  const currentContextWindow = $derived.by(() => {
    const thread = pane.thread;
    if (!thread) return 0;
    const name = getProviderDefinition(thread.provider).dependsOnProvider ?? thread.provider;
    const prefs = getSettings(backend).contextPreferences;
    const selected = [thread.contextOverride, prefs?.[name + '/' + requestedModel], prefs?.[name]].find(p => p?.window);
    if (selected?.window === 'max') return Math.max(0,...contextOptions.map(option => option.tokens));
    if (selected?.window === 'base') return defaultContextTokens;
    if (selected?.window === 'tokens') return selected.size ?? 0;
    return defaultContextTokens;
  });

  let contextOptions = $derived<ContextWindowOption[]>(activeModelInfo?.contextWindows ?? []);
  let reasoningOptions = $derived<ReasoningEffortOption[]>(activeModelInfo?.reasoningEfforts ?? []);
  let fastModeSupported = $derived(activeModelInfo?.capabilities?.includes('fast_mode') ?? false);
  let fastModeTier = $derived(activeModelInfo?.fastModeTier);
  let fastModeLabel = $derived(fastModeTier?.name?.trim() || 'Fast');
  let fastModeSectionLabel = $derived(
    fastModeLabel === 'Fast' ? 'Fast mode' : `${fastModeLabel} mode`,
  );
  let fastModeDescription = $derived(fastModeTier?.description?.trim() || undefined);
  let fastModeReport = $derived(getFastModeReport(pane.threadId));
  let fastModeContradicted = $derived(isFastModeContradicted(currentFast, fastModeReport));
  let fastModeContradiction = $derived(
    fastModeContradicted ? fastModeContradictionText(fastModeReport) : '',
  );
  let fastModeTitle = $derived(fastModeContradiction || fastModeDescription);

  let availableEfforts = $derived<readonly ReasoningEffortOption[]>(
    activeModelInfo ? reasoningOptions : FALLBACK_EFFORTS,
  );
  let showEffortSelection = $derived(availableEfforts.length > 0);
  let currentEffortOption = $derived(
    availableEfforts.find((option) => option.slug === currentEffort),
  );

  function contextLabel(tokens: number): string {
    if (tokens === 1_050_000 || tokens === 1_048_576 || tokens === 1_000_000) return '1M';
    if (tokens === 272_000) return '272k';
    if (tokens === 128_000) return '128k';
    if (tokens === 200_000) return '200k';
    return formatTokens(tokens);
  }

  let showContextSelection = $derived(contextOptions.length > 1);
  let defaultContextTokens = $derived(
    contextOptions.find((option) => option.default)?.tokens ?? contextOptions[0]?.tokens ?? 0,
  );
  let currentContextOption = $derived(
    contextOptions.find((option) => option.tokens === currentContextWindow),
  );
  let effectiveContextTokens = $derived(
    currentContextWindow > 0 ? currentContextWindow : defaultContextTokens,
  );
  let nonDefaultContextChip = $derived.by(() => {
    if (!showContextSelection || currentContextWindow <= 0) return '';
    if (defaultContextTokens > 0 && currentContextWindow === defaultContextTokens) return '';
    return currentContextOption
      ? (currentContextOption.label || contextLabel(currentContextOption.tokens))
      : contextLabel(currentContextWindow);
  });

  let showFastControl = $derived(fastModeSupported || currentFast);
  let hasModelOptionsFooter = $derived(
    showEffortSelection || showFastControl || showContextSelection,
  );

  let triggerEffortLabel = $derived(
    showEffortSelection ? effortLabel(currentEffort, currentEffortOption?.label) : '',
  );

  let modelLabel = $derived.by(() => {
    if (!pane.activeModel) return 'Provider default';
    const prov = pane.thread?.provider ?? '';
    const catalogModel = activeProvider
      ? getProviderModels(activeProvider, backend).find((m) => m.slug === pane.activeModel)
      : undefined;
    return displayModelLabel(prov, pane.activeModel, catalogModel?.name);
  });

  const selectionLabel = $derived(
    [modelLabel, triggerEffortLabel, nonDefaultContextChip].filter(Boolean).join(' · '),
  );

  // Eagerly load the model catalog once provider/model is known so effort
  // tiers and non-default context chips render accurately on first paint.
  $effect(() => {
    if (!activeProvider || !requestedModel) return;
    void ignoreRejection(ensureProviderModels(activeProvider, backend), 'best-effort');
  });

  function preloadPopover(): void {
    void ignoreRejection(loadPanels(), 'best-effort');
  }

  function openSection(section: ModelFocusSection): void {
    if (!pane.thread) return;
    focusSection = section;
    panel = 'model';
    popoverInstance?.focusSectionNow(section);
  }

  function openOptions(section: OptionsSection | null = null): void {
    if (!pane.thread || !hasAnyOption || applying) return;
    expandedSection = section;
    focusTarget = section ?? 'first';
    panel = 'options';
    optionsInstance?.focusSection(focusTarget);
  }

  function handleStatusIndicatorClick(section: OptionsSection): void {
    if (panel === 'options' && expandedSection === section) {
      closeMenu();
      return;
    }
    openOptions(section);
  }

  function handleTrigger(): void {
    if (open) {
      closeMenu();
      return;
    }
    openSection('model');
  }

  function handleIndicatorPointerDown(e: Event): void {
    // Keep Popover's document outside-press listener from closing before click
    // when this popover is already open (mirrors the anchor exemption for triggerEl).
    if (open) e.stopPropagation();
  }

  function handleFastIndicatorClick(): void {
    if (panel === 'model' && focusSection === 'fast') {
      closeMenu();
      return;
    }
    openSection('fast');
  }

  function closeMenu(reason?: PopoverCloseReason): void {
    panel = null;
    restorePickerFocus(reason, { paneId: pane.paneId, triggerEl });
  }

  $effect(() => {
    const unregModel = registerComposerPicker(pane.paneId, 'model', {
      isOpen: () => panel === 'model' && focusSection !== 'effort',
      open: () => openSection('model'),
      close: closeMenu,
    });
    const unregEffort = registerComposerPicker(pane.paneId, 'effort', {
      isOpen: () => panel === 'model' && focusSection === 'effort',
      open: () => {
        if (!pane.thread || !hasModelOptionsFooter) return;
        openSection('effort');
      },
      close: closeMenu,
    });
    const unregOptions = registerComposerPicker(pane.paneId, 'options', {
      isOpen: () => panel === 'options' && expandedSection !== 'access',
      open: () => openOptions(null),
      close: closeMenu,
    });
    const unregAccess = registerComposerPicker(pane.paneId, 'access', {
      isOpen: () => panel === 'options' && expandedSection === 'access',
      open: () => {
        if (!showAccess) return;
        openOptions('access');
      },
      close: closeMenu,
    });
    return () => {
      unregOptions();
      unregAccess();
      unregModel();
      unregEffort();
    };
  });
</script>

<ModelProviderTrigger
  bind:buttonEl={triggerEl}
  {open}
  disabled={!pane.thread || applying}
  provider={pane.thread?.provider ?? ''}
  {modelLabel}
  effortLabel={triggerEffortLabel}
  contextChip={nonDefaultContextChip}
  titleDetail={fastModeContradiction}
  onClick={handleTrigger}
  onPreload={preloadPopover}
/>

<div class="flex shrink-0 items-center rounded" data-testid="composer-icon-cluster">
  {#if currentFast}
    <button
      type="button"
      onpointerenter={preloadPopover}
      onfocus={preloadPopover}
      onpointerdown={handleIndicatorPointerDown}
      onmousedown={handleIndicatorPointerDown}
      onclick={handleFastIndicatorClick}
      disabled={!pane.thread || applying}
      aria-label={fastModeContradicted ? `${fastModeLabel} mode (off by provider)` : `${fastModeLabel} mode active`}
      title={fastModeContradiction || `${fastModeSectionLabel} active`}
      data-testid="composer-fast-indicator"
      data-contradicted={fastModeContradicted ? 'true' : undefined}
      class={[
        'inline-flex h-7 w-6 compact:h-9 compact:w-7 shrink-0 items-center justify-center rounded-[var(--radius-field)]',
        'transition-colors cursor-pointer',
        fastModeContradicted
          ? 'text-fg-hint/60 hover:text-fg-muted hover:bg-surface-2/30'
          : 'text-fg-muted hover:text-fg hover:bg-surface-2/30',
        'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
        'disabled:opacity-60 disabled:cursor-not-allowed',
      ].join(' ')}
    >
      <span class="inline-flex" data-meter-icon="zap">
        <Icon icon={Zap} size={13} strokeWidth={1.75} />
      </span>
    </button>
  {/if}
  {#if hasAnyOption}
    <div class="flex shrink-0 items-center" data-testid="composer-options-cluster">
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
          onpointerenter={preloadPopover}
          onpointerdown={handleIndicatorPointerDown}
          onmousedown={handleIndicatorPointerDown}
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
          onpointerenter={preloadPopover}
          onpointerdown={handleIndicatorPointerDown}
          onmousedown={handleIndicatorPointerDown}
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
    </div>
  {/if}
</div>

{#snippet renderPanels(panels: Panels)}
  {#if panel === 'options' && hasAnyOption}
    <panels.OptionsPanel
      bind:this={optionsInstance}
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
  {:else}
    <panels.ModelPanel
      bind:this={popoverInstance}
      {pane}
      {backend}
      selection={selectionLabel}
      {activeProvider}
      {currentEffort}
      {currentFast}
      {contextOptions}
      {availableEfforts}
      {showEffortSelection}
      {showFastControl}
      {showContextSelection}
      {hasModelOptionsFooter}
      {effectiveContextTokens}
      {fastModeSectionLabel}
      {fastModeContradicted}
      {fastModeTitle}
      {focusSection}
      {applying}
      onApplyingChange={(next) => (applying = next)}
      onClose={closeMenu}
    />
  {/if}
{/snippet}

<Popover
  anchor={triggerEl}
  {open}
  onClose={closeMenu}
  placement="top-end"
  role="none"
>
  <div class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[270px] max-w-[min(22rem,calc(100vw-1rem))] overflow-hidden">
    {#if hasAnyOption}
      <div class="flex gap-1 rounded-[var(--radius-field)] bg-surface-2/40 m-1 p-0.5 text-xs text-fg-muted">
        <button
          type="button"
          aria-pressed={panel === 'model'}
          data-testid="composer-model-tab"
          class={tabClasses}
          onclick={() => openSection('model')}
        >Model &amp; effort</button>
        <button
          type="button"
          aria-pressed={panel === 'options'}
          title={`Thread options${optionsChordSuffix}`}
          data-testid="composer-options-trigger"
          class={tabClasses}
          disabled={applying}
          onclick={() => openOptions()}
        >Thread options</button>
      </div>
    {/if}
    {#if loaded}
      {@render renderPanels(loaded)}
    {:else}
      {#await loadPanels()}
        <div class="px-3 py-2 text-xs text-fg-muted">Loading…</div>
      {:then panels}
        {@render renderPanels(panels)}
      {:catch err}
        <div class="px-3 py-2 text-xs text-error" role="alert">
          Failed to load composer settings: {errString(err)}
        </div>
      {/await}
    {/if}
  </div>
</Popover>
