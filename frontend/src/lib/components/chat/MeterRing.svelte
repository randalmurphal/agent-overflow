<script module lang="ts">
  // Single definition of the meter button chrome so side-by-side meters in the
  // desktop workspace strip and compact activity rail share size, hover, and
  // focus ring.
  export const METER_BUTTON_CLASS =
    'inline-flex items-center justify-center gap-1 rounded-[var(--radius-field)] px-1 py-0.5 text-[0.6875rem] leading-none text-fg-muted bg-transparent border-none cursor-help focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 hover:bg-surface-2/30 hover:text-fg transition-colors compact:px-0.5 compact:py-1 compact:select-none';
</script>

<script lang="ts">
  // Shared 22px ring face for ContextWindowMeter and RateLimitMeter — one
  // geometry definition so adjacent meters always line up visually.
  //
  // The label is SVG <text> in the ring's own viewBox, not an HTML
  // span centered over the ring. The app zoom (stores/zoom.ts) makes
  // the root font-size fractional at every non-default step, and
  // Blink rounds a line box's ascent/descent to whole CSS pixels
  // before grid-fitting glyphs to the device pixel grid — so an HTML
  // label drifts up to a device pixel off the ring's true fractional
  // center, clearly visible on small digits (worst at high DPR). SVG
  // text shares the ring's coordinate system and scales geometrically
  // with it, so the label cannot drift.
  //
  // `percentage` (0–100) is clamped and NaN/Infinity-guarded here so a
  // wire glitch can't produce a NaN or negative dashoffset (which
  // renders as a no-arc or longer-than-full circle in some browsers).
  //
  // `showArc={false}` renders just the grey track: RateLimitMeter's
  // pre-first-update ring must read as "no data yet", distinct from a
  // genuine 0% fill (which would also leak a rounded-linecap dot).
  //
  // `inner` adds a second, concentric limit. Both rings then thin to
  // fit the same 22-unit box, with the main limit outside so it keeps
  // the single ring's position.
  let {
    label,
    percentage,
    strokeClass,
    showArc = true,
    inner,
  }: {
    label: string;
    percentage: number;
    /** Tailwind stroke-* class for the progress arc. */
    strokeClass: string;
    showArc?: boolean;
    inner?: { percentage: number; strokeClass: string };
  } = $props();

  const BOX = 22;
  const CENTER = 11;
  const SINGLE = { radius: 9, width: 2.5 } as const;
  const OUTER = { radius: 9.5, width: 1.7 } as const;
  const INNER = { radius: 7, width: 1.6 } as const;

  let labelFontSize = $derived(label.length >= 3 ? 5.5 : 6.4);

  function dashFor(radius: number, value: number): { array: number; offset: number } {
    const circumference = 2 * Math.PI * radius;
    const clamped = Number.isFinite(value) ? Math.max(0, Math.min(100, value)) : 0;
    return { array: circumference, offset: circumference - (clamped / 100) * circumference };
  }

  let rings = $derived.by(() => {
    const shape = inner ? OUTER : SINGLE;
    const main = {
      ...shape,
      key: 'main',
      strokeClass,
      showArc,
      dash: dashFor(shape.radius, percentage),
    };
    if (!inner) return [main];
    return [
      main,
      {
        ...INNER,
        key: 'inner',
        strokeClass: inner.strokeClass,
        showArc: true,
        dash: dashFor(INNER.radius, inner.percentage),
      },
    ];
  });
</script>

<!-- The circles rotate -90° (arc origin at 12 o'clock) via the <g>;
     the label sits outside the group so it does not rotate.

     The 22-unit viewBox matches the rendered h-[1.375rem]/w-[1.375rem] (22px at
     default 16px root) box on purpose: an <svg> rendered at a size other than
     its viewBox is a SCALED replaced-content node in Blink, and Blink
     re-allocates that node's GeometryMapperTransformCache on every dashoffset
     tick while a turn streams. At identity scale the node is skipped, while rem
     units still scale smoothly with app zoom. -->
<svg class="h-[1.375rem] w-[1.375rem] shrink-0" viewBox={`0 0 ${BOX} ${BOX}`} aria-hidden="true">
  <g transform={`rotate(-90 ${CENTER} ${CENTER})`}>
    {#each rings as ring (ring.key)}
      <circle
        cx={CENTER} cy={CENTER} r={ring.radius}
        fill="none"
        stroke-width={ring.width}
        class="stroke-text-secondary/20"
      />
      {#if ring.showArc}
        <circle
          cx={CENTER} cy={CENTER} r={ring.radius}
          fill="none"
          stroke-width={ring.width}
          stroke-linecap="round"
          stroke-dasharray={ring.dash.array}
          stroke-dashoffset={ring.dash.offset}
          class={ring.strokeClass}
          data-meter-arc={ring.key}
        />
      {/if}
    {/each}
  </g>
  <text
    x={CENTER} y={CENTER}
    text-anchor="middle"
    dominant-baseline="central"
    font-size={labelFontSize}
    text-rendering="geometricPrecision"
    class="fill-text-secondary font-semibold tabular-nums"
  >{label}</text>
</svg>
