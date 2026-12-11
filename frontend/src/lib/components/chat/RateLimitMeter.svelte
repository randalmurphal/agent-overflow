<script lang="ts">
  import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
  import { compositeKey } from '../../utils/compositeKey';
  import { formatResetCountdown } from '../../utils/format';
  import { getProviderAccount } from '../../stores/accountInfo.svelte';
  import {
    getProviderRateLimitsForWindow,
    rateLimitDisplayName,
    rateLimitWindowLabel,
  } from '../../stores/rateLimitsInfo.svelte';
  import type { ProviderID } from '../../types/providers';
  import type { ComposerMeterLabel, ComposerMeterStyle } from '../../types/settings';
  import Clock from '@lucide/svelte/icons/clock';
  import CalendarDays from '@lucide/svelte/icons/calendar-days';
  import Icon from '../primitives/Icon.svelte';
  import { useHoverPopover } from './hoverPopover.svelte';
  import MeterBar from './MeterBar.svelte';
  import MeterRing, { METER_BUTTON_CLASS } from './MeterRing.svelte';
  import Popover from '../primitives/Popover.svelte';

  // The ring face shows a static window label ("5h"/"7d"); the
  // percentage and reset countdown live in the popover. `windowMins`
  // identifies the window slot to look up — both the label and the
  // popover header derive from it so the two can never drift.
  //
  // `provider` keys into the global rate-limits store
  // (`rateLimitsInfo.svelte.ts`). The store is account-scoped, so a
  // freshly switched-to thread shows the same data its sibling thread
  // had. When provider is undefined (transient state during thread
  // setup) the entry resolves to null and the ring renders empty.
  let {
    backend = HOME_BACKEND,
    windowMins,
    provider,
    accountId,
    accountEmail,
    subscriptionType,
    style = 'rings',
    labelMode = 'window',
  }: {
    backend?: BackendKey;
    windowMins: number;
    provider?: ProviderID;
    accountId?: string;
    accountEmail?: string;
    subscriptionType?: string;
    style?: ComposerMeterStyle;
    labelMode?: ComposerMeterLabel;
  } = $props();

  // The recognized provider-wide default is the sole source for the main
  // ring. The most-used scoped limit gets its own inner ring beside it, so
  // a scoped Fable/Spark quota can never make the account-wide ring look
  // exhausted. Without a provider-wide default there is no inner ring
  // either: the meter stays on its "no data yet" track.
  let limitGroup = $derived(
    getProviderRateLimitsForWindow(provider, windowMins, accountId, backend),
  );
  let entries = $derived(limitGroup.limits);
  let entry = $derived(limitGroup.primary);
  let scopedEntry = $derived(entry ? limitGroup.secondary : null);

  let buttonEl: HTMLButtonElement | undefined = $state(undefined);
  // Touched on every hover-open so countdowns recompute against current wall
  // time even when the provider has not pushed a new snapshot.
  let countdownGeneration = $state(0);
  const popover = useHoverPopover(() => {
    countdownGeneration += 1;
  });

  let label = $derived(rateLimitWindowLabel(windowMins));
  let popoverHeader = $derived.by(() => {
    const base = windowMins === 300 ? '5-hour' : windowMins === 10080 ? '7-day' : label;
    return `${base} ${entries.length > 1 ? 'limits' : 'limit'}`;
  });

  // Number.isFinite filters out NaN / Infinity so a wire glitch can't
  // leak NaN into the threshold palette, displayPct, or the aria label.
  // (MeterRing guards its own dashoffset math independently.)
  function normalizedPercentage(usedPercent: number): number {
    return Number.isFinite(usedPercent)
      ? Math.max(0, Math.min(100, usedPercent))
      : 0;
  }

  let percentage = $derived(entry ? normalizedPercentage(entry.usedPercent) : 0);
  let displayedEntries = $derived.by(() => {
    // Explicit dependency: formatResetCountdown reads Date.now(), which is not
    // reactive by itself.
    void countdownGeneration;
    return entries.map((limit) => ({
      key: compositeKey(limit.limitId, limit.windowMins),
      name: rateLimitDisplayName(limit),
      percentage: Math.round(normalizedPercentage(limit.usedPercent)),
      countdown: formatResetCountdown(limit.resetsAt),
    }));
  });

  // Same threshold palette as ContextWindowMeter — percent-only,
  // provider-agnostic. Claude's status field intentionally does not
  // override; rings stay visually consistent with Codex.
  function thresholdStroke(value: number): string {
    return value > 95
      ? 'stroke-error'
      : value > 80
        ? 'stroke-warning'
        : 'stroke-fg-subtle';
  }
  function thresholdFill(value: number): string {
    return value > 95
      ? 'bg-error'
      : value > 80
        ? 'bg-warning'
        : 'bg-fg-subtle';
  }
  let strokeColor = $derived(entry ? thresholdStroke(percentage) : 'stroke-fg-subtle');
  let fillColor = $derived(entry ? thresholdFill(percentage) : 'bg-fg-subtle');
  let innerRing = $derived.by(() => {
    if (!scopedEntry) return undefined;
    const scopedPercentage = normalizedPercentage(scopedEntry.usedPercent);
    return { percentage: scopedPercentage, strokeClass: thresholdStroke(scopedPercentage) };
  });
  let innerBar = $derived.by(() => {
    if (!scopedEntry) return undefined;
    const scopedPercentage = normalizedPercentage(scopedEntry.usedPercent);
    return { percentage: scopedPercentage, fillClass: thresholdFill(scopedPercentage) };
  });

  let displayPct = $derived(Math.round(percentage));
  let windowIcon = $derived(
    windowMins === 300 ? Clock : windowMins === 10080 ? CalendarDays : null,
  );
  let windowIconName = $derived(
    windowMins === 300 ? 'clock' : windowMins === 10080 ? 'calendar' : null,
  );
  let ringLabel = $derived(
    labelMode === 'window' ? label : entry ? `${displayPct}` : '–',
  );
  let ariaLabel = $derived.by(() => {
    if (!entry) return `${popoverHeader}: awaiting first update`;
    const main = `${popoverHeader}: ${displayPct}% used`;
    if (!scopedEntry || !innerRing) return main;
    return `${main}, ${rateLimitDisplayName(scopedEntry)} ${Math.round(innerRing.percentage)}% used`;
  });

  // Pull plan info (subscriptionType) out of the global accountInfo store
  // when a provider is known. The store is reactive — calling
  // `getProviderAccount` inside `$derived` re-runs when the underlying
  // Map identity flips on `setProviderAccount`.
  let planLabel = $derived.by(() => {
    if (subscriptionType) return subscriptionType;
    if (accountId) return '';
    if (!provider) return '';
    const acc = getProviderAccount(provider, backend);
    return acc?.subscriptionType ?? '';
  });
  let emailLabel = $derived.by(() => {
    if (accountEmail) return accountEmail;
    if (accountId) return '';
    if (!provider) return '';
    return getProviderAccount(provider, backend)?.email ?? '';
  });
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
  {#if style === 'bars'}
    {#if labelMode === 'icon-percent' && windowIcon}
      <span class="inline-flex shrink-0" data-meter-icon={windowIconName ?? undefined}>
        <Icon icon={windowIcon} size={11} strokeWidth={1.8} class="text-fg-subtle opacity-80" />
      </span>
    {:else}
      <span class="shrink-0 text-fg-subtle">{label}</span>
    {/if}
    <MeterBar
      {percentage}
      fillClass={fillColor}
      showArc={!!entry}
      inner={innerBar}
    />
    {#if labelMode !== 'window'}
      <span class="shrink-0 tabular-nums text-fg-muted">{entry ? `${displayPct}%` : '–'}</span>
    {/if}
  {:else}
    {#if labelMode === 'icon-percent'}
      {#if windowIcon}
        <span class="inline-flex shrink-0" data-meter-icon={windowIconName ?? undefined}>
          <Icon icon={windowIcon} size={11} strokeWidth={1.8} class="text-fg-subtle opacity-80" />
        </span>
      {:else}
        <span class="shrink-0 text-fg-subtle">{label}</span>
      {/if}
    {:else if labelMode === 'percent'}
      <span class="shrink-0 text-fg-subtle">{label}</span>
    {/if}
    <MeterRing
      label={ringLabel}
      {percentage}
      strokeClass={strokeColor}
      showArc={!!entry}
      inner={innerRing}
    />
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
      role="tooltip"
      onmouseenter={popover.open}
      onmouseleave={popover.scheduleClose}
      class="relative bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu px-3 py-2 min-w-[210px] max-w-[280px]"
    >
      <p class="mb-1.5 text-[0.625rem] font-semibold text-fg-subtle uppercase tracking-wider">{popoverHeader}</p>
      <div class="text-xs text-fg-muted">
        {#if displayedEntries.length > 0}
          <div class="space-y-2">
            {#each displayedEntries as limit (limit.key)}
              <div>
                <div class="flex items-baseline justify-between gap-4">
                  <p class="min-w-0 truncate" title={limit.name}>{limit.name}</p>
                  <p class="shrink-0 tabular-nums">{limit.percentage}% used</p>
                </div>
                {#if limit.countdown}
                  <p class="mt-0.5 text-fg-hint">{limit.countdown}</p>
                {/if}
              </div>
            {/each}
          </div>
        {:else}
          <p class="text-fg-hint">Awaiting first update…</p>
        {/if}
        {#if planLabel}
          <p class="mt-1.5 text-fg-hint">Plan: {planLabel}</p>
        {/if}
        {#if emailLabel}
          <p class="mt-0.5 max-w-[250px] truncate text-fg-hint" title={emailLabel}>
            Account: {emailLabel}
          </p>
        {/if}
      </div>
    </div>
  {/snippet}
</Popover>
