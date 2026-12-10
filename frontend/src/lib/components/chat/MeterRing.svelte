<script module lang="ts">
  // Single definition of the meter button chrome so the side-by-side
  // header meters can't drift apart on size, hover, or focus ring.
  // The 2rem flex button holds the small icon naming the meter and
  // MeterRing's 1.75rem face.
  export const METER_BUTTON_CLASS =
    'inline-flex h-8 min-w-8 gap-px px-0.5 items-center justify-center bg-transparent border-none cursor-help text-fg-subtle focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 rounded-full hover:bg-surface-2/30 transition-colors';

  // Size of the icon beside the ring.
  export const METER_ICON_SIZE = 10;

  /** The ring's center text: the rounded percent, or a dash before any reading. */
  export function meterPercentLabel(percentage: number | null | undefined): string {
    if (percentage == null || !Number.isFinite(percentage)) return '–';
    return String(Math.round(Math.max(0, Math.min(100, percentage))));
  }
</script>

<script lang="ts">
  // Shared ring face for ContextWindowMeter and RateLimitMeter — one
  // geometry definition so the header meters always line up visually.
  //
  // The label is SVG <text> in the ring's own viewBox, not an HTML
  // span centered over the ring. The app zoom (stores/zoom.ts) makes
  // the root font-size fractional at every non-default step, and
  // Blink rounds a line box's ascent/descent to whole CSS pixels
  // before grid-fitting glyphs to the device pixel grid — so an HTML
  // label drifts up to a device pixel off the ring's true fractional
  // center, clearly visible on ~8px digits (worst at high DPR). SVG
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
  // fit the same 28-unit box, with the main limit outside so it keeps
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

  const SINGLE = { radius: 11.375, width: 3.5 };
  const OUTER = { radius: 12, width: 2 };
  const INNER = { radius: 9, width: 2 };
  // Label-to-ring ratio the meters have always had: 8.5px text in a
  // 28px ring at default zoom, and the 28-unit viewBox IS 28px there,
  // so the ratio is the px value.
  const LABEL_FONT_SIZE = 8.5;
  // A number gets a "%" at this share of its size.
  const PERCENT_SIGN_SCALE = 0.6;
  // Tucks the sign against the digits so "100%" clears the inner ring.
  const PERCENT_SIGN_DX = -0.3;
  let isPercent = $derived(/^\d+$/.test(label));
  // Longer labels shrink to stay inside the inner ring: "40%" and "MAX" to 7, "100%" to 6.
  let fontSize = $derived.by(() => {
    const width = label.length + (isPercent ? PERCENT_SIGN_SCALE : 0);
    if (width > 3) return 6;
    return width > 2 ? 7 : LABEL_FONT_SIZE;
  });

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

     The 28-unit viewBox matches the h-7 rendered box at default zoom
     on purpose: an <svg> rendered at a size other than its viewBox is
     a SCALED replaced-content node in Blink, and Blink re-allocates
     that node's GeometryMapperTransformCache (PlaneRootTransform) on
     every paint-property change — which for this ring is every arc
     dashoffset tick while a turn streams (measured 2026-08-24, the
     scaled-svg class was 72% of Oilpan churn before the lucide mask
     conversion). At identity scale the node is skipped. Non-default
     app zoom rescales the rem box and brings the node back; the
     default is the steady state we optimize. -->
<svg class="h-7 w-7" viewBox="0 0 28 28" aria-hidden="true">
  <g transform="rotate(-90 14 14)">
    {#each rings as ring (ring.key)}
      <circle
        cx="14" cy="14" r={ring.radius}
        fill="none"
        stroke-width={ring.width}
        class="stroke-text-secondary/20"
      />
      {#if ring.showArc}
        <circle
          cx="14" cy="14" r={ring.radius}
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
    x="14" y="14"
    text-anchor="middle"
    dominant-baseline="central"
    font-size={fontSize}
    text-rendering="geometricPrecision"
    class="fill-text-secondary font-semibold tabular-nums"
  >{label}{#if isPercent}<tspan font-size={fontSize * PERCENT_SIGN_SCALE} dx={PERCENT_SIGN_DX} data-meter-percent-sign>%</tspan>{/if}</text>
</svg>
