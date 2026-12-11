<script module lang="ts">
  type ModelPopoverComponent = typeof import('./ModelProviderPopover.svelte').default;
  // Loaded on first open (or trigger hover/focus) so the favorites, provider
  // submenus, effort/fast/context UI, and keyboard nav stay out of the startup
  // bundle. Once resolved, cache the component synchronously so later opens
  // mount at full size on frame 0 and Popover never measures an empty slot.
  let popoverComponent = $state.raw<ModelPopoverComponent | null>(null);
  let popoverModule: Promise<ModelPopoverComponent> | null = null;
  function loadModelPopover(): Promise<ModelPopoverComponent> {
    if (!popoverModule) {
      popoverModule = import('./ModelProviderPopover.svelte').then(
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
  // Combined Model, Effort, Fast Mode, and Context Window picker.
  // Renders the fast-mode monochrome Zap indicator (when active) left of the
  // options slot and right-clustered Model + Effort (+ non-default context)
  // trigger. Registers both `model` (Cmd+Shift+M) and `effort` (Cmd+Shift+E)
  // in composerPickerRegistry so both chords and `/model` / `/effort` land on
  // the right section with full hjkl and arrow-key navigation across all rows.
  import type { Snippet } from 'svelte';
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

  interface Props {
    pane: ThreadPane;
    optionsSlot?: Snippet;
  }

  let { pane, optionsSlot }: Props = $props();
  let backend = $derived(threadMachine(pane.threadId ?? '', pane.thread?.projectId));

  let triggerEl: HTMLButtonElement | undefined = $state(undefined);
  let popoverInstance: { focusSectionNow: (section: ModelFocusSection) => void } | undefined = $state(undefined);
  let open = $state(false);
  let applying = $state(false);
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
  let currentContextWindow = $derived(pane.thread?.contextWindow ?? 0);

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

  // Eagerly load the model catalog once provider/model is known so effort
  // tiers and non-default context chips render accurately on first paint.
  $effect(() => {
    if (!activeProvider || !requestedModel) return;
    void ignoreRejection(ensureProviderModels(activeProvider, backend), 'best-effort');
  });

  function preloadPopover(): void {
    void ignoreRejection(loadModelPopover(), 'best-effort');
  }

  function openSection(section: ModelFocusSection): void {
    if (!pane.thread) return;
    focusSection = section;
    if (!open) {
      open = true;
    } else {
      popoverInstance?.focusSectionNow(section);
    }
  }

  function handleTrigger(): void {
    if (open) {
      closeMenu();
      return;
    }
    openSection('model');
  }

  function handleFastPointerDown(e: Event): void {
    // Keep Popover's document outside-press listener from closing before click
    // when this popover is already open (mirrors the anchor exemption for triggerEl).
    if (open) e.stopPropagation();
  }

  function handleFastIndicatorClick(): void {
    if (open && focusSection === 'fast') {
      closeMenu();
      return;
    }
    openSection('fast');
  }

  function closeMenu(reason?: PopoverCloseReason): void {
    open = false;
    restorePickerFocus(reason, { paneId: pane.paneId, triggerEl });
  }

  $effect(() => {
    const unregModel = registerComposerPicker(pane.paneId, 'model', {
      isOpen: () => open && focusSection !== 'effort',
      open: () => openSection('model'),
      close: closeMenu,
    });
    const unregEffort = registerComposerPicker(pane.paneId, 'effort', {
      isOpen: () => open && focusSection === 'effort',
      open: () => {
        if (!pane.thread || !hasModelOptionsFooter) return;
        openSection('effort');
      },
      close: closeMenu,
    });
    return () => {
      unregModel();
      unregEffort();
    };
  });
</script>

<div class="flex shrink-0 items-center [&:not(:empty)]:-mr-0.5" data-testid="composer-icon-cluster">
  {#if currentFast}
    <button
      type="button"
      onpointerenter={preloadPopover}
      onfocus={preloadPopover}
      onpointerdown={handleFastPointerDown}
      onmousedown={handleFastPointerDown}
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
  {@render optionsSlot?.()}
</div>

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

{#snippet renderPopover(PopoverContent: ModelPopoverComponent)}
  <PopoverContent
    bind:this={popoverInstance}
    {pane}
    {backend}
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
{/snippet}

<Popover
  anchor={triggerEl}
  {open}
  onClose={closeMenu}
  placement="top-end"
  role="none"
>
  {#if popoverComponent}
    {@render renderPopover(popoverComponent)}
  {:else}
    {#await loadModelPopover()}
      <div class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[270px] px-3 py-2 text-xs text-fg-muted">
        Loading models…
      </div>
    {:then PopoverContent}
      {@render renderPopover(PopoverContent)}
    {:catch err}
      <div
        class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[270px] px-3 py-2 text-xs text-error"
        data-testid="composer-model-error"
      >
        Failed to load model picker: {errString(err)}
      </div>
    {/await}
  {/if}
</Popover>
