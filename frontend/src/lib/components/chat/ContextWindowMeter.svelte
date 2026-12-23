<script lang="ts" module>
  import { retryingLoad } from '../../utils/retryingLoad';
  import { errString } from '../../utils/errors';

  const loadEditor = retryingLoad(() => import('../context/ThreadContextEditor.svelte'));
  const loadBreakdown = retryingLoad(() => import('./ContextBreakdown.svelte'));
</script>

<script lang="ts">
  import type { ContextWindow } from '../../types/events';
  import type { Thread } from '../../types/models';
  import type { ComposerMeterStyle } from '../../types/settings';
  import { formatTokens } from '../../utils/format';
  import { openSettingsOverlay } from '../../stores/settingsOverlay.svelte';
  import { getProviderDefinition, providerHasFeature } from '../../providers/catalog';
  import { providerSettingsSection } from '../../stores/settingsSections';
  import Brain from '@lucide/svelte/icons/brain';
  import SlidersHorizontal from '@lucide/svelte/icons/sliders-horizontal';
  import Icon from '../primitives/Icon.svelte';
  import { useHoverPopover } from './hoverPopover.svelte';
  import MeterBar from './MeterBar.svelte';
  import MeterRing, { METER_BUTTON_CLASS } from './MeterRing.svelte';
  import Popover from '../primitives/Popover.svelte';

  // `threadId` is the materialized row's id: null while the pane holds a draft
  // placeholder, which has no session to break down.
  let {
    data,
    thread,
    threadId = null,
    style = 'rings',
    showIcon = false,
  }: {
    data: ContextWindow;
    thread?: Thread | null;
    threadId?: string | null;
    style?: ComposerMeterStyle;
    showIcon?: boolean;
  } = $props();

  let buttonEl: HTMLButtonElement | undefined = $state(undefined);
  // Expanding the breakdown is a click, not a hover: it costs a control
  // round-trip to the live CLI plus a full re-tokenization of the
  // conversation, so it must stay user-initiated. Hovering the meter is
  // free and keeps showing the streaming estimate.
  //
  // Opening or closing the popover collapses the breakdown, which is what
  // keeps the exact reading from outliving the moment it was taken (Core
  // Principle 2: no cached copy of provider state). Reopening re-reads.
  const popover = useHoverPopover();
  const def = $derived(getProviderDefinition(thread?.provider));
  let edit = $derived.by(() => (void popover.show, false));
  let breakdownOpen = $derived.by(() => (void popover.show, false));

  // A provider that reports context as a running token count with no
  // categories (Codex) has nothing to expand.
  let canReadBreakdown = $derived(providerHasFeature(thread?.provider, 'contextBreakdown'));

  let maxTokens = $derived(data.maxTokens ?? 0);
  // Trust the wire `usedPercentage`. The canonical normalizer lives in
  // `stores/threadContextWindow.ts` (provider-aware, clamps NaN/±Infinity
  // / negative); by the time data reaches this component it has been
  // through that pipeline. Don't recompute `usedTokens / maxTokens` here:
  // it would silently undo the Codex baseline correction.
  // The Number.isFinite guard only defends the display against a
  // normalizer bug: without it a non-finite value would render a
  // literal "NaN"/"Infinity" ring label and aria text.
  let percentage = $derived(
    Number.isFinite(data.usedPercentage) ? (data.usedPercentage as number) : 0,
  );

  let exceeded = $derived(data.exceeded === true);

  let strokeColor = $derived(
    exceeded || percentage > 95 ? 'stroke-error' : percentage > 80 ? 'stroke-warning' : 'stroke-fg-subtle',
  );
  let fillColor = $derived(
    exceeded || percentage > 95 ? 'bg-error' : percentage > 80 ? 'bg-warning' : 'bg-fg-subtle',
  );

  let displayPct = $derived(Math.round(percentage));
  // Keep the small numeric label readable; the popover spells out
  // "exceeded" so the precise wire signal isn't lost.
  let displayLabel = $derived(exceeded ? 'MAX' : `${displayPct}`);
  let ariaLabel = $derived(
    exceeded ? 'Context Window: exceeded (model returned ContextWindowExceeded)' : `Context Window: ${displayPct}% used`,
  );

  function openContextSettings(): void {
    const section = thread && providerHasFeature(thread.provider, 'autoCompact')
      ? providerSettingsSection(thread.provider)
      : 'claude';
    openSettingsOverlay(section);
    popover.show = false;
  }
</script>

<button
  bind:this={buttonEl}
  type="button"
  class={METER_BUTTON_CLASS}
  aria-label={ariaLabel}
  onmouseenter={popover.open}
  onpointerdown={popover.pointerDown}
  onclick={popover.click}
  onmouseleave={popover.scheduleClose}
  onfocus={popover.open}
  onblur={popover.scheduleClose}
>
  {#if showIcon}
    <span class="inline-flex shrink-0" data-meter-icon="brain">
      <Icon icon={Brain} size={11} strokeWidth={1.8} class="text-fg-subtle opacity-80" />
    </span>
  {/if}
  {#if style === 'bars'}
    <MeterBar {percentage} fillClass={fillColor} />
    <span class="shrink-0 tabular-nums text-fg-muted">{exceeded ? 'MAX' : `${displayPct}%`}</span>
  {:else}
    <MeterRing label={displayLabel} {percentage} strokeClass={strokeColor} />
  {/if}
</button>

<Popover
  anchor={buttonEl}
  open={popover.show}
  onClose={() => (popover.show = false)}
  placement="top-end"
  role="none"
>
  {#snippet children()}
    <div
      role="dialog" tabindex="-1" aria-label="Context window"
      onfocusin={popover.open}
      onfocusout={(event) => { if (!edit && !event.currentTarget.contains(event.relatedTarget as Node | null)) popover.scheduleClose(); }}
      onmouseenter={popover.open}
      onmouseleave={() => {if (!edit) popover.scheduleClose();}}
      class="relative bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu px-3 py-2 min-w-[190px]"
    >
      {#if thread && providerHasFeature(thread.provider, 'autoCompact')}
        <button
          type="button"
          onclick={openContextSettings}
          title="Context settings"
          aria-label="Context settings"
          class="absolute right-2 top-2 inline-flex h-6 w-6 compact:h-9 compact:w-9 compact:right-1 compact:top-1 items-center justify-center rounded-[var(--radius-field)] text-fg-hint hover:text-fg hover:bg-surface-2/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 transition-colors cursor-pointer"
        >
          <Icon icon={SlidersHorizontal} size={13} strokeWidth={1.8} />
        </button>
      {/if}
      <p class="mb-1.5 pr-7 text-[0.625rem] font-semibold text-fg-subtle uppercase tracking-wider">Context window</p>
      <div class="space-y-0.5 text-xs text-fg-muted">
        {#if exceeded}
          <p class="text-error">Context window exceeded</p>
        {:else}
          <p>{displayPct}% used</p>
        {/if}
        {#if maxTokens > 0 || data.usedTokens}
          <p>{formatTokens(data.usedTokens)}{maxTokens > 0 ? ` / ${formatTokens(maxTokens)}` : ''} tokens</p>
        {:else}
          <p>Awaiting provider usage</p>
        {/if}
        {#if maxTokens > 0}
          <MeterBar
            percentage={data.usedTokens / maxTokens * 100}
            fillClass="bg-accent"
            expanded
            threshold={data.autoCompactTokenLimit ? data.autoCompactTokenLimit / maxTokens * 100 : undefined}
          />
        {/if}
        {#if data.autoCompactTokenLimit || data.autoCompactPercent}
          <p class="text-fg-hint">
            Compact at {data.autoCompactPercent ? data.autoCompactPercent + '%' : ''}{data.autoCompactTokenLimit ? (data.autoCompactPercent ? ' (' + formatTokens(data.autoCompactTokenLimit) + ')' : formatTokens(data.autoCompactTokenLimit) + ' tokens') : ''}
          </p>
        {/if}
      </div>
      {#if threadId && def?.features.autoCompact}
        {#if edit}
          {#await loadEditor()}
            <p class="text-xs text-fg-hint">Opening settings…</p>
          {:then editor}
            {#key threadId}<editor.default {threadId} {def} />{/key}
          {:catch err}
            <p role="alert" class="text-xs text-error">{errString(err)}</p>
          {/await}
        {:else}
          <button type="button" onclick={() => edit = true}
            class="mt-2 block cursor-pointer text-xs text-accent hover:underline">Edit for this thread</button>
        {/if}
      {/if}
      {#if canReadBreakdown && threadId}
        {#if breakdownOpen}
          {#await loadBreakdown()}
            <p class="text-xs text-fg-hint">Opening breakdown…</p>
          {:then breakdown}
            <breakdown.default {threadId} />
          {:catch err}
            <p role="alert" class="text-xs text-error">{errString(err)}</p>
          {/await}
        {:else}
          <button
            type="button"
            onclick={() => (breakdownOpen = true)}
            class="mt-1.5 text-xs text-fg-hint hover:text-fg underline underline-offset-2 decoration-dotted cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 rounded-[var(--radius-field)]"
          >
            Show exact breakdown
          </button>
        {/if}
      {/if}
    </div>
  {/snippet}
</Popover>
