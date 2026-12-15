<script lang="ts">
  // Composer toolbar telemetry cluster: renders configurable 5h/7d
  // rate-limit meters, context-window meter, and the per-thread UsageChip with
  // a dot separator only when both meters and usage text are visible.
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { UsageQuery } from '../../stores/bindings';
  import { createUsageStats } from '../../stores/usageQuery.svelte';
  import { getSettings } from '../../stores/settings.svelte';
  import { rateLimitWindowLabel } from '../../stores/rateLimitsInfo.svelte';
  import RateLimitMeter from '../chat/RateLimitMeter.svelte';
  import ContextWindowMeter from '../chat/ContextWindowMeter.svelte';
  import UsageChip from './UsageChip.svelte';
  import {
    hasVisibleComposerMeters,
    resolveComposerMeterTarget,
    usageChipVisible,
  } from './composerTelemetry';

  interface Props {
    pane: ThreadPane;
    embedded?: boolean;
  }

  let { pane, embedded = false }: Props = $props();

  let settings = $derived(getSettings());
  let meterTarget = $derived(resolveComposerMeterTarget(pane, settings));
  let hasMeters = $derived(hasVisibleComposerMeters(meterTarget));
  let meterStyle = $derived(settings.composerMeterStyle);
  let meterLabel = $derived(settings.composerMeterLabel);
  let showContextIcon = $derived(settings.composerMeterContextIcon);

  // Share one lifetime UsageStats between the separator check and UsageChip.
  const lifetimeStats = createUsageStats(() => {
    const threadId = pane.threadId;
    if (!threadId) return null;
    return new UsageQuery({ threadId });
  });
  let hasVisibleUsage = $derived(usageChipVisible(lifetimeStats, settings));
</script>

<div
  class="composer-control composer-telemetry rounded ml-auto flex shrink-0 items-center gap-1.5 compact:gap-0 whitespace-nowrap"
  data-testid="composer-telemetry"
  data-meter-style={meterStyle}
>
  {#if hasMeters}
    <div
      class="flex shrink-0 items-center {meterStyle === 'bars' ? 'gap-2.5' : 'gap-0.5'}"
      data-testid="composer-telemetry-meters"
    >
      {#each meterTarget.limitWindows as windowMins (windowMins)}
        <div
          class="flex shrink-0 items-center"
          data-composer-meter data-rate-limit
          data-testid={`composer-rate-limit-${rateLimitWindowLabel(windowMins)}`}
        >
          <RateLimitMeter
            backend={meterTarget.backend}
            {windowMins}
            provider={meterTarget.providerID ?? undefined}
            accountId={meterTarget.accountId}
            accountEmail={meterTarget.accountEmail}
            subscriptionType={meterTarget.accountPlan}
            style={meterStyle}
            labelMode={meterLabel}
          />
        </div>
      {/each}
      {#if meterTarget.showContext}
        <div
          class="flex shrink-0 items-center"
          data-composer-meter
          data-testid="composer-context-meter"
        >
          <ContextWindowMeter
            data={pane.contextWindow!}
            thread={pane.thread}
            threadId={pane.threadId}
            style={meterStyle}
            showIcon={showContextIcon}
          />
        </div>
      {/if}
    </div>
  {/if}
  {#if hasMeters && hasVisibleUsage}
    <span
      class="shrink-0 select-none text-fg-hint/60"
      data-meter-divider data-testid="composer-telemetry-sep"
      aria-hidden="true"
    >·</span>
  {/if}
  <UsageChip {pane} includeLimits={embedded} stats={lifetimeStats} />
</div>

<style>
  :global([data-composer-toolbar]:not([data-density='full'])) [data-meter-divider],
  :global([data-composer-toolbar]:not([data-density='full'])) [data-rate-limit] {
    display: none;
  }
</style>
