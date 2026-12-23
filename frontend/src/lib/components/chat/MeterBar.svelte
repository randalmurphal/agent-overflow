<script lang="ts">
  // Mini progress bar face for RateLimitMeter and ContextWindowMeter.
  // Mirrors MeterRing's contract: NaN/Infinity-safe percentage clamping,
  // `showArc={false}` renders only the empty track ("awaiting first update"),
  // and `inner` switches to a stacked dual micro-bar (primary outer bar on
  // top, scoped inner limit underneath) so a scoped quota is immediately
  // distinguishable from the account-wide bar.
  let {
    percentage,
    fillClass,
    showArc = true,
    inner,
    expanded = false,
    threshold,
  }: {
    percentage: number;
    /** Semantic Tailwind bg-* class for the fill bar. */
    fillClass: string;
    showArc?: boolean;
    expanded?: boolean;
    threshold?: number;
    inner?: { percentage: number; fillClass: string };
  } = $props();

  function clampPct(value: number): number {
    return Number.isFinite(value) ? Math.max(0, Math.min(100, value)) : 0;
  }

  let mainWidth = $derived(clampPct(percentage));
  let innerWidth = $derived(inner ? clampPct(inner.percentage) : 0);
</script>

{#if inner}
  <span
    class="inline-flex flex-col gap-[1.5px] w-6 compact:w-4 shrink-0"
    aria-hidden="true"
    data-meter-bar="stacked"
  >
    <span class="block h-[3.5px] w-full overflow-hidden rounded-full bg-text-secondary/20">
      {#if showArc}
        <span
          class="block h-full rounded-full {fillClass}"
          style:width={`${mainWidth}%`}
          data-meter-bar-fill="main"
        ></span>
      {/if}
    </span>
    <span class="block h-[2px] w-full overflow-hidden rounded-full bg-text-secondary/15">
      <span
        class="block h-full rounded-full {inner.fillClass}"
        style:width={`${innerWidth}%`}
        data-meter-bar-fill="inner"
      ></span>
    </span>
  </span>
{:else}
  <span
    class="relative inline-flex shrink-0 overflow-hidden rounded-full bg-text-secondary/20 {expanded ? 'my-2 h-1.5 w-full' : 'h-[5px] w-6 compact:w-4'}"
    aria-hidden="true"
    data-meter-bar="single"
  >
    {#if showArc}
      <span
        class="block h-full rounded-full {fillClass}"
        style:width={`${mainWidth}%`}
        data-meter-bar-fill="main"
      ></span>
    {/if}
    {#if threshold !== undefined}
      <span class="absolute inset-y-0 w-0.5 bg-fg" style:left={Math.min(99, clampPct(threshold)) + '%'}></span>
    {/if}
  </span>
{/if}
