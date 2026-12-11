<script lang="ts">
  // Combined Model, Effort, Fast Mode, and Context Window picker.
  // Renders the fast-mode monochrome Zap indicator (when active) immediately
  // left of the single right-clustered Model + Effort (+ non-default context)
  // trigger. Registers both `model` (Cmd+Shift+M) and `effort` (Cmd+Shift+E)
  // in composerPickerRegistry so both chords and `/model` / `/effort` land on
  // the right section with full hjkl and arrow-key navigation across all rows.
  import { tick, type Snippet } from 'svelte';
  import { threadMachine } from '../../../stores/attachedBackends.svelte';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import type {
    ContextWindowOption,
    ModelInfo,
    ReasoningEffortOption,
  } from '../../../types/settings';
  import type { ChatBarFavorite } from '../../../stores/bindings';
  import {
    ensureChatBarFavorites,
    peekChatBarFavorites,
    peekChatBarFavoritesError,
    setChatBarFavorite,
  } from '../../../stores/chatBarFavorites.svelte';
  import {
    applyThreadContextWindow,
    applyThreadFastMode,
    applyThreadModelSelection,
    applyThreadReasoningEffort,
  } from '../../../stores/threadModelControls';
  import {
    asProviderID,
    getProviderDefinition,
    providerIsEnabled,
    PROVIDER_MODEL_MENU_ORDER,
    type ProviderID,
  } from '../../../providers/catalog';
  import {
    ensureProviderModels,
    getProviderModels,
  } from '../../../stores/providerModels.svelte';
  import { providerBinaryInstalled } from '../../../stores/providerStatus.svelte';
  import ProviderIcon from '../../shared/ProviderIcon.svelte';
  import { computerHasSetting, getSettings } from '../../../stores/settings.svelte';
  import { addErrorToast, addToast } from '../../../stores/toast.svelte';
  import { errString } from '../../../utils/errors';
  import { formatTokens } from '../../../utils/format';
  import { effortLabel, FALLBACK_EFFORTS } from '../../../utils/effortLabels';
  import { hiddenModelSlugs, pickerOffers } from '../../../utils/hiddenModels';
  import { displayModelLabel } from '../../../utils/modelLabels';
  import { getFastModeReport } from '../../../stores/fastModeState.svelte';
  import { fastModeContradictionText, isFastModeContradicted } from '../../../utils/fastMode';
  import { ignoreRejection } from '../../../utils/ignoreFailure';
  import { isLocalEnter } from '../../../utils/localEnter';
  import { attachPopoverPanelFocus } from './popoverFocus';
  import Gauge from '@lucide/svelte/icons/gauge';
  import Zap from '@lucide/svelte/icons/zap';
  import Icon from '../../primitives/Icon.svelte';
  import Popover from '../../primitives/Popover.svelte';
  import MenuSubmenuItem from '../../primitives/MenuSubmenuItem.svelte';
  import ChatBarFavoritesSection from './ChatBarFavoritesSection.svelte';
  import ModelProviderTrigger from './ModelProviderTrigger.svelte';
  import ProviderModelsSubmenu from './ProviderModelsSubmenu.svelte';
  import { registerComposerPicker } from '../../../stores/composerPickerRegistry.svelte';
  import { restorePickerFocus } from '../../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../../utils/popoverOwnership';
  import { chordHintForCommand } from '../../../stores/keybindings.svelte';

  type Effort = 'none' | 'minimal' | 'low' | 'medium' | 'high' | 'xhigh' | 'max' | 'ultra';
  type FocusSection = 'model' | 'effort' | 'fast';

  interface Props {
    pane: ThreadPane;
    optionsSlot?: Snippet;
  }

  let { pane, optionsSlot }: Props = $props();
  let backend = $derived(threadMachine(pane.threadId ?? '', pane.thread?.projectId));

  let triggerEl: HTMLButtonElement | undefined = $state(undefined);
  let open = $state(false);
  let applying = $state(false);
  let focusSection = $state<FocusSection>('model');
  let effortFocused = $state(false);

  let favorites = $derived(peekChatBarFavorites());
  let favoritesError = $derived(peekChatBarFavoritesError());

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

  function contextOptionLabel(option: ContextWindowOption): string {
    return option.label || contextLabel(option.tokens);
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
      ? contextOptionLabel(currentContextOption)
      : contextLabel(currentContextWindow);
  });

  let showFastControl = $derived(fastModeSupported || currentFast);
  let hasModelOptionsFooter = $derived(
    showEffortSelection || showFastControl || showContextSelection,
  );

  let triggerEffortLabel = $derived(
    showEffortSelection ? effortLabel(currentEffort, currentEffortOption?.label) : '',
  );

  let modelChordHint = $derived(chordHintForCommand('composer.picker.model'));
  let effortChordHint = $derived(chordHintForCommand('composer.picker.effort'));
  let headerChordHint = $derived(
    [modelChordHint, effortChordHint].filter(Boolean).join(' / '),
  );

  // Eagerly load the model catalog once provider/model is known so effort
  // tiers and non-default context chips render accurately on first paint.
  $effect(() => {
    if (!activeProvider || !requestedModel) return;
    void ignoreRejection(ensureProviderModels(activeProvider, backend), 'best-effort');
  });

  async function ensureModels(provider: ProviderID): Promise<void> {
    try {
      await ensureProviderModels(provider, backend);
    } catch (err) {
      const label = getProviderDefinition(provider).label;
      console.error('GetModelsForProvider failed:', err);
      addErrorToast(`Failed to load ${label} models`, err);
    }
  }

  function getModels(provider: ProviderID): ModelInfo[] {
    return getProviderModels(provider, backend);
  }

  function openSection(section: FocusSection): void {
    if (!pane.thread) return;
    focusSection = section;
    effortFocused = section === 'effort';
    if (!open) {
      open = true;
      if (activeProvider) void ensureModels(activeProvider);
      ensureChatBarFavorites();
    } else {
      void tick().then(() => {
        if (panelEl) focusRequestedSection(panelEl, section);
      });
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
    effortFocused = false;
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

  async function handleSelectModel(provider: ProviderID, slug: string): Promise<void> {
    if (!pane.thread || applying) return;
    applying = true;
    closeMenu();
    try {
      const result = await applyThreadModelSelection(pane, provider, slug);
      if (!result.ok && result.error) addToast('error', result.error);
    } finally {
      applying = false;
    }
  }

  async function handleEffort(next: Effort): Promise<void> {
    closeMenu();
    const result = await applyThreadReasoningEffort(pane, next);
    if (!result.ok && result.error) addToast('error', result.error);
  }

  async function handleFastMode(on: boolean): Promise<void> {
    closeMenu();
    const result = await applyThreadFastMode(pane, on);
    if (!result.ok && result.error) addToast('error', result.error);
  }

  async function handleContextWindow(tokens: number): Promise<void> {
    closeMenu();
    const result = await applyThreadContextWindow(pane, tokens);
    if (!result.ok && result.error) addToast('error', result.error);
  }

  function isModelFavorite(provider: ProviderID, slug: string): boolean {
    return favorites.some((fav) => fav.kind === 'model' && fav.provider === provider && fav.value === slug);
  }

  async function setFavorite(fav: ChatBarFavorite, starred: boolean): Promise<void> {
    try {
      await setChatBarFavorite(fav, starred);
    } catch (err) {
      console.error('setChatBarFavorite failed:', err);
      addErrorToast(`Failed to update favorites: ${errString(err)}`, err);
    }
  }

  function toggleModelFavorite(provider: ProviderID, model: ModelInfo): void {
    const starred = !isModelFavorite(provider, model.slug);
    void setFavorite(
      {
        kind: 'model',
        provider,
        value: model.slug,
        label: displayModelLabel(provider, model.slug, model.name),
        createdAt: 0,
      },
      starred,
    );
  }

  let modelLabel = $derived.by(() => {
    if (!pane.activeModel) return 'Provider default';
    const prov = pane.thread?.provider ?? '';
    const catalogModel = activeProvider
      ? getModels(activeProvider).find((m) => m.slug === pane.activeModel)
      : undefined;
    return displayModelLabel(prov, pane.activeModel, catalogModel?.name);
  });

  let settings = $derived(getSettings(backend));
  let isLocked = $derived(pane.isLocked);
  let visibleFavorites = $derived.by(() => {
    if (!open) return [];
    const hiddenByProvider = new Map<ProviderID, ReadonlySet<string>>();
    return favorites.filter((fav) => {
      const provider = asProviderID(fav.provider);
      if (!provider) return false;
      let hidden = hiddenByProvider.get(provider);
      if (!hidden) {
        hidden = hiddenModelSlugs(settings, provider);
        hiddenByProvider.set(provider, hidden);
      }
      if (hidden.has(fav.value)) return false;
      if (getModels(provider).some((model) => model.slug === fav.value && !pickerOffers(model))) return false;
      return showProviderSubmenu(provider);
    });
  });

  function showProviderSubmenu(provider: ProviderID): boolean {
    if (activeProvider === provider) return true;
    if (isLocked) return false;
    const def = getProviderDefinition(provider);
    if (!computerHasSetting(def.settings.enabledKey, backend)) return false;
    if (!providerIsEnabled(settings, provider)) return false;
    if (!providerBinaryInstalled(provider, backend)) return false;
    return true;
  }

  // ---- Unified hjkl + arrow keyboard navigation across models, effort, fast, context ----

  type NavStop =
    | { kind: 'item'; el: HTMLElement }
    | { kind: 'group'; name: string; items: HTMLElement[] };

  function collectStops(container: HTMLElement): NavStop[] {
    const stops: NavStop[] = [];
    const modelItems = Array.from(
      container.querySelectorAll<HTMLElement>(
        '[data-model-section] [role="menuitem"], [data-model-section] [role="menuitemcheckbox"]',
      ),
    ).filter((el) => el.getAttribute('aria-disabled') !== 'true');
    for (const el of modelItems) stops.push({ kind: 'item', el });

    for (const groupName of ['effort', 'context']) {
      const groupEl = container.querySelector<HTMLElement>(`[data-nav-group="${groupName}"]`);
      if (groupEl) {
        const items = Array.from(groupEl.querySelectorAll<HTMLElement>('[role="menuitemradio"]')).filter(
          (el) => !el.hasAttribute('disabled') && el.getAttribute('aria-disabled') !== 'true',
        );
        if (items.length > 0) {
          stops.push({ kind: 'group', name: groupName, items });
        }
      }
      if (groupName === 'effort') {
        const fastEl = container.querySelector<HTMLElement>('[data-nav-item="fast"]');
        if (fastEl && fastEl.getAttribute('aria-disabled') !== 'true') {
          stops.push({ kind: 'item', el: fastEl });
        }
      }
    }
    return stops;
  }

  function focusElement(container: HTMLElement, target: HTMLElement): void {
    const all = container.querySelectorAll<HTMLElement>(
      '[role="menuitem"], [role="menuitemcheckbox"], [role="menuitemradio"]',
    );
    for (const el of all) el.tabIndex = el === target ? 0 : -1;
    target.focus({ preventScroll: true });
  }

  function preferredGroupItem(items: HTMLElement[]): HTMLElement {
    return items.find((el) => el.getAttribute('aria-checked') === 'true') ?? items[0];
  }

  function focusStop(container: HTMLElement, stop: NavStop): void {
    const target = stop.kind === 'item' ? stop.el : preferredGroupItem(stop.items);
    focusElement(container, target);
  }

  function focusRequestedSection(container: HTMLElement, section: FocusSection): void {
    const stops = collectStops(container);
    if (stops.length === 0) return;
    if (section === 'effort') {
      const effortStop = stops.find((s) => s.kind === 'group' && s.name === 'effort');
      if (effortStop) {
        focusStop(container, effortStop);
        return;
      }
      const fastStop = stops.find((s) => s.kind === 'item' && s.el.dataset.navItem === 'fast');
      if (fastStop) {
        focusStop(container, fastStop);
        return;
      }
      const ctxStop = stops.find((s) => s.kind === 'group' && s.name === 'context');
      if (ctxStop) {
        focusStop(container, ctxStop);
        return;
      }
    } else if (section === 'fast') {
      const fastStop = stops.find((s) => s.kind === 'item' && s.el.dataset.navItem === 'fast');
      if (fastStop) {
        focusStop(container, fastStop);
        return;
      }
    }
    focusStop(container, stops[0]);
  }

  let panelEl: HTMLElement | undefined;
  function attachPanelFocus(container: HTMLDivElement): () => void {
    return attachPopoverPanelFocus(
      container,
      (el) => focusRequestedSection(el, focusSection),
      (el) => {
        panelEl = el;
      },
    );
  }

  function handlePanelKeydown(e: KeyboardEvent): void {
    const container = e.currentTarget as HTMLElement;
    const stops = collectStops(container);
    if (stops.length === 0) return;

    const active = document.activeElement as HTMLElement | null;
    const stopIdx = stops.findIndex((s) =>
      s.kind === 'item' ? s.el === active : active !== null && s.items.includes(active),
    );
    const currentStop = stopIdx >= 0 ? stops[stopIdx] : null;

    const plain = !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;
    const isDown = e.key === 'ArrowDown' || (plain && e.key === 'j');
    const isUp = e.key === 'ArrowUp' || (plain && e.key === 'k');
    const isRight = e.key === 'ArrowRight' || (plain && e.key === 'l');
    const isLeft = e.key === 'ArrowLeft' || (plain && e.key === 'h');

    if (e.key === 'Escape') {
      e.preventDefault();
      closeMenu('escape');
      return;
    }

    if (isDown) {
      e.preventDefault();
      const next = stopIdx < 0 ? 0 : (stopIdx + 1) % stops.length;
      focusStop(container, stops[next]);
      return;
    }
    if (isUp) {
      e.preventDefault();
      const prev = stopIdx < 0 ? stops.length - 1 : (stopIdx - 1 + stops.length) % stops.length;
      focusStop(container, stops[prev]);
      return;
    }
    if (e.key === 'Home') {
      e.preventDefault();
      focusStop(container, stops[0]);
      return;
    }
    if (e.key === 'End') {
      e.preventDefault();
      focusStop(container, stops[stops.length - 1]);
      return;
    }

    if (currentStop?.kind === 'group' && active) {
      const idx = currentStop.items.indexOf(active);
      if (isRight) {
        e.preventDefault();
        const next = (idx + 1) % currentStop.items.length;
        focusElement(container, currentStop.items[next]);
        return;
      }
      if (isLeft) {
        e.preventDefault();
        const prev = (idx - 1 + currentStop.items.length) % currentStop.items.length;
        focusElement(container, currentStop.items[prev]);
        return;
      }
      if (isLocalEnter(e) || e.key === ' ') {
        e.preventDefault();
        if (!e.repeat) active.click();
        return;
      }
    }

    if (
      currentStop?.kind === 'item' &&
      currentStop.el.dataset.navItem === 'fast' &&
      (isLocalEnter(e) || e.key === ' ')
    ) {
      e.preventDefault();
      if (!e.repeat) void handleFastMode(!currentFast);
    }
  }
</script>

<div class="flex shrink-0 items-center [&:not(:empty)]:-mr-0.5" data-testid="composer-icon-cluster">
  {#if currentFast}
    <button
      type="button"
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
/>

<Popover
  anchor={triggerEl}
  {open}
  onClose={closeMenu}
  placement="top-end"
  role="none"
>
  <div
    {@attach attachPanelFocus}
    role="menu"
    tabindex={-1}
    aria-label="Model and Effort"
    onkeydown={handlePanelKeydown}
    onfocusin={(e) => {
      effortFocused = Boolean((e.target as HTMLElement | null)?.closest('[data-nav-group="effort"]'));
    }}
    class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu min-w-[270px] max-w-[min(22rem,calc(100vw-1rem))] overflow-hidden focus-visible:outline-none"
    data-menu
    data-testid="composer-model-effort-popover"
  >
    <div class="flex items-center justify-between border-b border-border-subtle px-3 py-1.5 text-[0.625rem] font-semibold uppercase tracking-wider text-fg-subtle">
      <span>Model &amp; Effort</span>
      {#if headerChordHint}
        <span class="font-mono font-normal tracking-normal text-fg-hint">{headerChordHint}</span>
      {/if}
    </div>

    <div class="py-1" data-model-section>
      <ChatBarFavoritesSection
        favorites={visibleFavorites}
        error={favoritesError}
        {activeProvider}
        currentModel={pane.activeModel}
        onSelectModel={(provider, model) => void handleSelectModel(provider, model)}
      />

      {#each PROVIDER_MODEL_MENU_ORDER as provider (provider)}
        {@const definition = getProviderDefinition(provider)}
        {#if showProviderSubmenu(provider)}
          <MenuSubmenuItem label={definition.label}>
            {#snippet icon()}
              <ProviderIcon {provider} size={13} />
            {/snippet}
            {#snippet children()}
              <ProviderModelsSubmenu
                {pane}
                {provider}
                {getModels}
                {ensureModels}
                onSelect={(slug) => handleSelectModel(provider, slug)}
                isFavorite={isModelFavorite}
                onToggleFavorite={(model) => toggleModelFavorite(provider, model)}
              />
            {/snippet}
          </MenuSubmenuItem>
        {/if}
      {/each}
    </div>

    {#if hasModelOptionsFooter}
      <div
        class={[
          'border-t border-border-subtle px-3 py-2.5 transition-colors',
          effortFocused
            ? 'bg-accent/6 ring-1 ring-inset ring-accent/45'
            : 'bg-surface-2/20',
        ].join(' ')}
        data-testid="composer-effort-section"
        data-effort-highlighted={effortFocused ? 'true' : undefined}
      >
        {#if showEffortSelection}
          <div class="mb-1.5 flex items-center text-[0.6875rem] font-medium text-fg-muted">
            <span class="inline-flex items-center gap-1.5">
              <Icon icon={Gauge} size={12} strokeWidth={1.8} class="opacity-80" />
              <span>Reasoning effort</span>
            </span>
          </div>
          <div
            role="group"
            aria-label="Reasoning effort"
            data-nav-group="effort"
            class="grid gap-1"
            style:grid-template-columns={`repeat(${Math.min(availableEfforts.length, 5)}, minmax(0, 1fr))`}
          >
            {#each availableEfforts as tier (tier.slug)}
              {@const selected = tier.slug === currentEffort}
              <button
                type="button"
                role="menuitemradio"
                aria-checked={selected}
                tabindex={-1}
                data-effort-option={tier.slug}
                data-testid={`composer-effort-option-${tier.slug}`}
                onclick={() => void handleEffort(tier.slug)}
                class={[
                  'rounded-[var(--radius-field)] border px-1.5 py-1 text-center text-[0.6875rem] font-medium transition-colors cursor-pointer compact:py-2',
                  'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50',
                  selected
                    ? 'border-accent/60 bg-accent/15 text-fg'
                    : 'border-border-subtle bg-surface-1/80 text-fg-muted hover:border-border hover:text-fg',
                ].join(' ')}
              >
                {effortLabel(tier.slug, tier.label)}
              </button>
            {/each}
          </div>
        {/if}

        {#if showFastControl || showContextSelection}
          <div class="{showEffortSelection ? 'mt-2.5 border-t border-border-subtle pt-2' : ''} space-y-1.5">
            {#if showFastControl}
              <button
                type="button"
                role="menuitemcheckbox"
                aria-checked={currentFast}
                tabindex={-1}
                title={fastModeTitle}
                data-nav-item="fast"
                data-testid="composer-fast-toggle"
                onclick={() => void handleFastMode(!currentFast)}
                class="flex w-full items-center justify-between gap-2 rounded-[var(--radius-field)] px-1.5 py-1 text-xs text-fg-muted transition-colors cursor-pointer hover:bg-surface-2/50 hover:text-fg focus:bg-surface-2/50 focus:text-fg focus-visible:outline-none compact:py-2"
              >
                <span class="inline-flex items-center gap-1.5">
                  <Icon icon={Zap} size={12} strokeWidth={1.8} class="opacity-80" />
                  <span>{fastModeSectionLabel}</span>
                </span>
                <span class="inline-flex items-center gap-1.5">
                  {#if fastModeContradicted}
                    <span class="text-[0.625rem] text-fg-hint">provider: off</span>
                  {/if}
                  <span
                    class="relative inline-flex h-4 w-7 shrink-0 items-center rounded-full border transition-[background-color,border-color] duration-200
                      {currentFast ? 'border-accent/40 bg-accent/85' : 'border-border bg-surface-2/80'}"
                    aria-hidden="true"
                    data-fast-switch={currentFast ? 'on' : 'off'}
                  >
                    <span
                      class="block h-3 w-3 rounded-full bg-text-primary shadow-sheet transition-transform duration-200
                        {currentFast ? 'translate-x-[13px]' : 'translate-x-[1px]'}"
                    ></span>
                  </span>
                </span>
              </button>
            {/if}

            {#if showContextSelection}
              <div class="flex items-center justify-between gap-2 px-1.5 py-0.5 text-xs text-fg-muted">
                <span>Context</span>
                <div
                  role="group"
                  aria-label="Context window"
                  data-nav-group="context"
                  class="inline-flex items-center gap-1"
                >
                  {#each contextOptions as option (option.tokens)}
                    {@const selected = option.tokens === effectiveContextTokens}
                    <button
                      type="button"
                      role="menuitemradio"
                      aria-checked={selected}
                      tabindex={-1}
                      data-context-option={option.tokens}
                      data-testid={`composer-context-option-${option.tokens}`}
                      onclick={() => void handleContextWindow(option.tokens)}
                      class={[
                        'rounded-[var(--radius-field)] border px-2 py-0.5 font-mono text-[0.6875rem] transition-colors cursor-pointer compact:py-1.5',
                        'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50',
                        selected
                          ? 'border-accent/60 bg-accent/15 text-fg font-medium'
                          : 'border-border-subtle bg-surface-1/80 text-fg-muted hover:border-border hover:text-fg',
                      ].join(' ')}
                    >
                      {contextOptionLabel(option)}
                    </button>
                  {/each}
                </div>
              </div>
            {/if}
          </div>
        {/if}
      </div>
    {/if}
  </div>
</Popover>
