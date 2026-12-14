<script lang="ts">
  // Icon-only button. Consistent sizing + hit area + focus ring so the
  // toolbar pickers (model, effort, mode, access) and sidebar affordances
  // share one visual language. Callers pass their icon markup through the
  // `children` snippet; we own chrome (size, border, hover, aria-label).
  //
  // `label` is both the aria-label (required for screen readers on
  // icon-only controls) AND the native title, so a hovering user sees the
  // same thing the AT user hears. `title` overrides only the hover text,
  // for the case where the tooltip has to explain why the control is
  // unavailable (`grantBlockedTitle`, or "Local only" for a host-presence
  // gate) while the aria-label still names the action.

  import type { Snippet } from 'svelte';

  interface Props {
    label: string;
    /** Hover tooltip. Defaults to `label`; pass this only when the tooltip
     *  must say something the aria-label shouldn't (e.g. a disabled reason). */
    title?: string;
    disabled?: boolean;
    /** Optional `data-testid` stamp — mirrors Button's `testId` so icon-only
     *  controls can migrate to this primitive without losing their test hook. */
    testId?: string;
    onClick?: (e: MouseEvent) => void;
    onMouseDown?: (e: MouseEvent) => void;
    /** Raw pointerdown passthrough. Close-the-pane affordances use it to
     *  stopPropagation so PaneHost's pointer-focus handler doesn't treat
     *  the click as a focus transition — which would smooth-scroll a pane
     *  that is about to be destroyed (see PaneCloseButton's rationale). */
    onPointerDown?: (e: PointerEvent) => void;
    size?: 'xs' | 'sm' | 'md';
    variant?: 'ghost' | 'subtle' | 'tint';
    ariaHaspopup?: 'dialog' | 'menu' | 'listbox' | 'tree' | 'grid' | boolean;
    ariaExpanded?: boolean;
    children: Snippet;
  }

  let {
    label,
    title,
    disabled = false,
    testId,
    onClick,
    onMouseDown,
    onPointerDown,
    size = 'md',
    variant = 'ghost',
    ariaHaspopup,
    ariaExpanded,
    children,
  }: Props = $props();

  // Two fixed hit-area sizes keep vertical rhythm inside the toolbar. The
  // inner icon sizing is the caller's responsibility — the button just
  // guarantees the box is consistent.
  const SIZE_CLASSES: Record<NonNullable<Props['size']>, string> = {
    xs: 'h-5 w-5 compact:h-9 compact:w-9',
    sm: 'h-7 w-7 compact:h-9 compact:w-9',
    md: 'h-8 w-8 compact:h-10 compact:w-10',
  };

  // Ghost = transparent until hover. Subtle = shows a low-contrast fill
  // at rest so it reads as a control rather than blank space. Both share
  // the same hover tint so hover feedback is identical. Tint takes the
  // surrounding text colour, for controls on a coloured notice.
  const VARIANT_CLASSES: Record<NonNullable<Props['variant']>, string> = {
    ghost: 'bg-transparent hover:bg-surface-2/60',
    subtle: 'bg-surface-2/40 hover:bg-surface-2/70',
    tint: 'text-current opacity-70 hover:opacity-100 bg-transparent hover:bg-fg/10',
  };

  function handleClick(e: MouseEvent) {
    if (disabled) return;
    onClick?.(e);
  }
</script>

<button
  type="button"
  {disabled}
  aria-label={label}
  aria-haspopup={ariaHaspopup}
  aria-expanded={ariaExpanded}
  title={title ?? label}
  onclick={handleClick}
  onmousedown={onMouseDown}
  onpointerdown={onPointerDown}
  class={[
    `inline-flex shrink-0 items-center justify-center rounded-md${variant === 'tint' ? '' : ' text-text-secondary'}`,
    'transition-colors cursor-pointer',
    variant === 'tint' ? '' : 'hover:text-text-primary',
    'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50',
    'disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:bg-transparent disabled:hover:text-text-secondary',
    SIZE_CLASSES[size],
    VARIANT_CLASSES[variant],
  ]}
  data-icon-button
  data-testid={testId}
>
  {@render children()}
</button>
