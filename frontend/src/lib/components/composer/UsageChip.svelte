<script lang="ts">
  // Per-thread usage chip: the "what has this cost" counterpart to the
  // header's "where am I". Two hosts: the composer's workspace strip on
  // desktop (`strip`), and the right end of the activity rail under
  // compact (`rail`), where it wears the rail's chip box so the row stays
  // the height twin of the composer's reservation spacer.
  // Hidden until the lifetime usage bucket has data: a fresh thread with
  // no settled turns has no cost to report. Click opens a popover with the full token/cost
  // breakdown; the per-model split is fetched lazily on first open since
  // the closed chip never needs it.
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { UsageQuery } from '../../stores/bindings';
  import { createUsageStats, type UsageStats } from '../../stores/usageQuery.svelte';
  import { formatCountdownSpan, formatTokens } from '../../utils/format';
  import { compositeKey } from '../../utils/compositeKey';
  import { displayUsageModelLabel } from '../../utils/modelLabels';
  import { formatUsageCostOrNull } from '../../utils/usageDisplay';
  import { getSettings } from '../../stores/settings.svelte';
  import {
    getProviderRateLimitsForWindow,
    rateLimitDisplayName,
    rateLimitWindowLabel,
  } from '../../stores/rateLimitsInfo.svelte';
  import {
    resolveComposerMeterTarget,
    usageChipVisible,
  } from './composerTelemetry';
  import { composerTriggerClasses } from './triggerClasses';
  import { activityRailChipClasses } from './activityRailClasses';
  import Gauge from '@lucide/svelte/icons/gauge';
  import Icon from '../primitives/Icon.svelte';
  import MeterBar from '../chat/MeterBar.svelte';
  import Popover from '../primitives/Popover.svelte';

  interface Props {
    pane: ThreadPane;
    variant?: 'strip' | 'rail';
    /** A host-owned lifetime query to render from instead of fetching one
     *  here (the activity rail host shares its own with its predicate). */
    stats?: UsageStats;
  }

  let { pane, variant = 'strip', stats }: Props = $props();

  const railTriggerClasses = [
    activityRailChipClasses,
    'shrink-0 text-fg-muted transition-colors cursor-pointer hover:bg-surface-2/45 hover:text-fg',
    'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35',
  ].join(' ');
  let triggerClasses = $derived(variant === 'rail' ? railTriggerClasses : composerTriggerClasses);

  let triggerEl: HTMLButtonElement | undefined = $state(undefined);
  let open = $state(false);
  let openedAtMs = $state(0);

  // Both queries subscribe to reported usage while mounted. The chip's own
  // lifetime query stays null (no fetch) while a host supplies `stats`.
  const ownLifetime = createUsageStats(() => {
    const threadId = pane.threadId;
    if (stats || !threadId) return null;
    return new UsageQuery({ threadId });
  });
  let lifetime = $derived(stats ?? ownLifetime);

  let lifetimeBucket = $derived(lifetime.buckets?.[0] ?? null);

  // The per-model breakdown only appears in the popover, so the query
  // stays null (no fetch) until it's open.
  const models = createUsageStats(() => {
    const threadId = pane.threadId;
    if (!open || !threadId) return null;
    return new UsageQuery({ threadId, groupBy: 'model' });
  });

  let modelBuckets = $derived(models.buckets ?? []);
  let modelBucketsLoading = $derived(open && Boolean(pane.threadId) && models.loading && models.buckets === null);

  function togglePopover(): void {
    open = !open;
    if (open) openedAtMs = Date.now();
  }

  function closePopover(): void {
    open = false;
  }

  // Output tokens only: input counts re-bill the growing context every
  // turn, so in+out balloons into a number that says little about what
  // the thread produced. The popover's split has the full picture.
  let tokenTotal = $derived(lifetimeBucket?.outputTokens ?? 0);

  // A bucket with unpriced rows carries a partial CostUSD, not a total.
  // formatUsageCostOrNull both omits the segment when there's no priced
  // data at all and prefixes the `≥` lower-bound marker otherwise, so
  // this reads exactly the same as the sidebar footer / usage modal.
  let chipCost = $derived(
    lifetimeBucket ? formatUsageCostOrNull(lifetimeBucket.costUsd, lifetimeBucket.unpricedRows) : null,
  );
  // `costSource` is set only when a PROVIDER priced this thread itself and
  // its figure replaced AO's rate-table arithmetic wholesale (Codex >= 0.148
  // — see app_usage.go's overlay). Empty means the ordinary composition, so
  // the Codex labels appear only when the number on screen is somebody else's.
  let providerEstimated = $derived(lifetimeBucket?.costSource === 'provider-estimate');

  let settings = $derived(getSettings());
  let showTokens = $derived(settings.composerShowUsageTokens);
  let showCost = $derived(settings.composerShowUsageCost);
  let usageEnabled = $derived(usageChipVisible(lifetime, settings));

  // On compact (`rail`), 5h/7d rate limits live inside this popover (while the
  // compact Context ring rides inline beside UsageChip on the rail) so active
  // turns with working/todos/background/agents never crowd on phone widths.
  let railMeterTarget = $derived(variant === 'rail' ? resolveComposerMeterTarget(pane, settings) : null);
  let hasRailLimitMeters = $derived(
    variant === 'rail' && (railMeterTarget?.limitWindows.length ?? 0) > 0,
  );
  let showPopoverMeters = $derived(
    variant === 'rail' &&
      railMeterTarget !== null &&
      (railMeterTarget.limitWindows.length > 0 || railMeterTarget.showContext),
  );

  function clampPercent(value: number | undefined): number {
    return typeof value === 'number' && Number.isFinite(value)
      ? Math.max(0, Math.min(100, value))
      : 0;
  }

  function meterFillClass(percentage: number, exceeded = false): string {
    return exceeded || percentage > 95
      ? 'bg-error'
      : percentage > 80
        ? 'bg-warning'
        : 'bg-fg-subtle';
  }

  let railLimitSections = $derived.by(() => {
    if (!showPopoverMeters || !open || !railMeterTarget) return [];
    const nowMs = openedAtMs;
    return railMeterTarget.limitWindows.map((windowMins) => {
      const group = getProviderRateLimitsForWindow(
        railMeterTarget.providerID ?? undefined,
        windowMins,
        railMeterTarget.accountId,
        railMeterTarget.backend,
      );
      const base =
        windowMins === 300
          ? '5-hour'
          : windowMins === 10080
            ? '7-day'
            : rateLimitWindowLabel(windowMins);
      return {
        windowMins,
        slug: rateLimitWindowLabel(windowMins),
        title: `${base} ${group.limits.length > 1 ? 'limits' : 'limit'}`,
        entries: group.limits.map((limit) => {
          const pct = clampPercent(limit.usedPercent);
          const span = formatCountdownSpan(limit.resetsAt * 1000, nowMs);
          return {
            key: compositeKey(limit.limitId, limit.windowMins),
            name: group.limits.length > 1 ? rateLimitDisplayName(limit) : `${base} limit`,
            percentage: pct,
            displayPct: Math.round(pct),
            fillClass: meterFillClass(pct),
            countdown: span && span !== 'now' ? `Resets in ${span}` : '',
          };
        }),
      };
    });
  });

  let railContextSummary = $derived.by(() => {
    if (!showPopoverMeters || !open || !railMeterTarget?.showContext || !pane.contextWindow) return null;
    const cw = pane.contextWindow;
    const pct = clampPercent(cw.usedPercentage);
    const exceeded = cw.exceeded === true;
    const used = formatTokens(cw.usedTokens ?? 0);
    const max = cw.maxTokens ? formatTokens(cw.maxTokens) : '';
    return {
      percentage: pct,
      displayPct: exceeded ? 'MAX' : `${Math.round(pct)}%`,
      fillClass: meterFillClass(pct, exceeded),
      tokens: max ? `${used} / ${max}` : used,
    };
  });

  let chipLabel = $derived.by(() => {
    if (!lifetimeBucket || !usageEnabled) return '';
    const tokens = showTokens ? formatTokens(tokenTotal) : '';
    const cost = showCost && chipCost ? chipCost : '';
    if (variant === 'rail') {
      // Compact rail prefers tokens only to save horizontal width, falling
      // back to cost when the user hides tokens but keeps cost enabled.
      return tokens || cost;
    }
    if (tokens && cost) return `${tokens} · ${cost}`;
    return tokens || cost;
  });

  let hasTrigger = $derived(Boolean((lifetimeBucket && chipLabel) || hasRailLimitMeters));

  let splitRows = $derived.by(() => {
    if (!lifetimeBucket) return [];
    const rows = [
      { label: 'Input', value: lifetimeBucket.inputTokens },
      { label: 'Output', value: lifetimeBucket.outputTokens },
      { label: 'Cache read', value: lifetimeBucket.cacheReadInputTokens },
      { label: 'Cache write', value: lifetimeBucket.cacheCreationInputTokens },
    ];
    if (lifetimeBucket.reasoningOutputTokens > 0) {
      rows.push({ label: 'Reasoning', value: lifetimeBucket.reasoningOutputTokens });
    }
    return rows;
  });

  let turnCount = $derived(lifetimeBucket?.turnCount ?? 0);

  // Precomputed so the template renders fields instead of calling a
  // formatting function twice per row.
  let modelRows = $derived(
    modelBuckets.map((bucket) => ({
      name: bucket.bucket ? displayUsageModelLabel(bucket.bucket) : 'unknown',
      slug: bucket.bucket,
      tokens: formatTokens(bucket.outputTokens),
      cost: formatUsageCostOrNull(bucket.costUsd, bucket.unpricedRows),
    })),
  );

  function turnLabel(count: number): string {
    return `${count} turn${count === 1 ? '' : 's'}`;
  }
</script>

{#if hasTrigger}
  <button
    bind:this={triggerEl}
    type="button"
    onclick={togglePopover}
    aria-haspopup="dialog"
    aria-expanded={open}
    aria-label={chipLabel ? undefined : 'Usage and limits'}
    data-testid="usage-chip-trigger"
    title={lifetime.error ?? (chipLabel ? undefined : 'Usage and limits')}
    class="{triggerClasses} tabular-nums"
  >
    {#if chipLabel}
      {chipLabel}
    {:else}
      <Icon icon={Gauge} size={12} strokeWidth={1.85} class="shrink-0 opacity-85" />
    {/if}
  </button>

  <Popover anchor={triggerEl} {open} onClose={closePopover} placement="top-end" role="none">
    {#snippet children()}
      <div
        class="bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu px-3 py-2 min-w-[230px] max-w-[min(20rem,calc(100vw-1rem))]"
        data-testid="usage-chip-popover"
      >
        {#if showPopoverMeters}
          <div class="space-y-2" data-testid="usage-chip-meters">
            <p class="text-[0.625rem] font-semibold text-fg-subtle uppercase tracking-wider">
              Limits &amp; context
            </p>
            {#each railLimitSections as section (section.windowMins)}
              <div class="space-y-1 text-xs text-fg-muted" data-testid={`usage-chip-limit-${section.slug}`}>
                {#if section.entries.length === 0}
                  <div class="flex items-center justify-between gap-3">
                    <span>{section.title}</span>
                    <span class="text-[0.6875rem] text-fg-hint">Awaiting update</span>
                  </div>
                {:else}
                  {#if section.entries.length > 1}
                    <p class="text-[0.6875rem] font-medium text-fg-subtle">{section.title}</p>
                  {/if}
                  {#each section.entries as entry (entry.key)}
                    <div class="flex items-center justify-between gap-3">
                      <span class="truncate">{entry.name}</span>
                      <span class="flex shrink-0 items-center gap-1.5 tabular-nums">
                        <MeterBar percentage={entry.percentage} fillClass={entry.fillClass} />
                        <span class="w-8 text-right text-fg">{entry.displayPct}%</span>
                        {#if entry.countdown}
                          <span class="text-[0.6875rem] text-fg-hint">{entry.countdown}</span>
                        {/if}
                      </span>
                    </div>
                  {/each}
                {/if}
              </div>
            {/each}
            {#if railContextSummary}
              <div class="flex items-center justify-between gap-3 text-xs text-fg-muted" data-testid="usage-chip-context">
                <span>Context</span>
                <span class="flex shrink-0 items-center gap-1.5 tabular-nums">
                  <MeterBar percentage={railContextSummary.percentage} fillClass={railContextSummary.fillClass} />
                  <span class="w-8 text-right text-fg">{railContextSummary.displayPct}</span>
                  <span class="text-[0.6875rem] text-fg-hint">{railContextSummary.tokens}</span>
                </span>
              </div>
            {/if}
          </div>
        {/if}

        {#if lifetimeBucket}
          <div class={showPopoverMeters ? 'mt-2.5 border-t border-border-subtle pt-2' : ''}>
            <p class="mb-1.5 text-[0.625rem] font-semibold text-fg-subtle uppercase tracking-wider">
              Usage
            </p>
            <div class="space-y-0.5 text-xs text-fg-muted">
              {#each splitRows as row (row.label)}
                <div class="flex items-center justify-between gap-4">
                  <span>{row.label}</span>
                  <span class="tabular-nums">{formatTokens(row.value)}</span>
                </div>
              {/each}
            </div>

            {#if chipCost}
              <div class="mt-2 flex items-center justify-between gap-4 text-xs text-fg-muted" data-testid="usage-chip-cost">
                <span>{providerEstimated ? 'Estimated cost' : 'Cost'}</span>
                <span class="tabular-nums">{chipCost}</span>
              </div>
            {/if}

            {#if lifetime.error || models.error}
              <p role="status" class="mt-2 text-xs text-fg-hint">{lifetime.error ?? models.error}</p>
            {/if}

            {#if modelBucketsLoading}
              <p class="mt-2 text-xs text-fg-hint">Loading models…</p>
            {:else if modelRows.length > 0}
              <div class="mt-2 border-t border-border-subtle pt-2 space-y-0.5 text-xs text-fg-muted">
                {#each modelRows as row (row.slug)}
                  <div class="flex items-center justify-between gap-4">
                    <span class="truncate max-w-[140px]" title={row.slug}>{row.name}</span>
                    <span class="tabular-nums shrink-0">
                      {row.tokens}{#if row.cost}
                        &nbsp;· {row.cost}
                      {/if}
                    </span>
                  </div>
                {/each}
              </div>
            {/if}

            <p
              class="mt-2 border-t border-border-subtle pt-2 text-xs text-fg-hint"
              title={providerEstimated
                ? "The total is Codex's own estimate for this thread. The per-model split above is priced from Agent Overflow's rate table, so the two need not agree."
                : undefined}
            >
              {turnLabel(turnCount)}{#if providerEstimated}&nbsp;· est. by Codex{/if}
            </p>
          </div>
        {:else if lifetime.error}
          <p role="status" class="mt-2 border-t border-border-subtle pt-2 text-xs text-fg-hint">{lifetime.error}</p>
        {/if}
      </div>
    {/snippet}
  </Popover>
{:else if lifetime.error && usageEnabled}
  <span role="status" class="{variant === 'rail' ? `${activityRailChipClasses} shrink-0` : ''} text-xs text-fg-hint" title={lifetime.error}>Usage unavailable</span>
{/if}
