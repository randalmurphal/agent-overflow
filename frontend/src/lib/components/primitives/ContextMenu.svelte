<script lang="ts">
  /**
   * Cursor-anchored menu shell. Owns the three things every right-click
   * menu needs and nothing else: viewport clamping (the menu stands no
   * taller than the visual viewport, its rows scrolling inside it),
   * click-outside, and Escape. Callers supply the rows as `<MenuItem>` children and keep
   * ownership of what the rows do.
   *
   * Paired with `Menu` (roles + roving tabindex + arrow nav) rather than
   * `Popover`, which anchors to an element rather than a point.
   *
   * The same on the phone: a long press is a point too, and the menu
   * opens where the finger is, clamped into the viewport (owner ruling
   * 2026-09-13; it was a bottom sheet before, which put every menu at
   * the bottom edge regardless of where the press was).
   */

  import { onMount, type Snippet } from 'svelte';
  import Menu from './Menu.svelte';
  import { airspaceSurface } from '../../utils/paneAirspace.svelte';
  import { createLifetime } from '../../utils/lifetime';
  import { viewportSize } from '../../utils/viewportSize';

  interface Props {
    /** Viewport coordinates of the invoking pointer event. */
    x: number;
    y: number;
    ariaLabel: string;
    onDismiss: () => void;
    minWidthClass?: string;
    children: Snippet;
  }

  let { x, y, ariaLabel, onDismiss, minWidthClass, children }: Props = $props();

  const MARGIN_PX = 4;

  // Read by the outside-click handler.
  let menuEl: HTMLDivElement | undefined;
  let adjustedX = $state(0);
  let adjustedY = $state(0);
  let maxHeight = $state(viewportSize().height - 2 * MARGIN_PX);

  // Moved to `document.body` on mount, as Modal and Popover are. A menu is
  // rendered where its owner sits, and an owner inside a stacking context
  // (every pane section, a header's `z-10`) would cap the menu's z-index
  // at that context's level, so a neighboring pane or the composer overlay
  // painted over the part of the menu that reached it. Declared before the
  // clamp so the clamp measures the menu where it is shown. The node is
  // removed explicitly because Svelte only knows its original parent.
  function portalToBody(node: HTMLDivElement): () => void {
    document.body.appendChild(node);
    return () => {
      node.remove();
    };
  }

  // Menu dimensions are only known once it is in the DOM, so the clamp runs
  // in an attachment rather than at init: it runs after the insert and before
  // paint, so the menu is never seen at the unclamped position, and it ends
  // with the element. Re-runs when `x` or `y` change.
  function clampToViewport(node: HTMLDivElement): void {
    const rect = node.getBoundingClientRect();
    // The visual viewport, not the layout one: with the soft keyboard up a
    // long-press menu near the bottom would otherwise be clamped under it.
    const viewport = viewportSize();
    maxHeight = viewport.height - 2 * MARGIN_PX;
    const maxX = viewport.width - rect.width - MARGIN_PX;
    const maxY = viewport.height - rect.height - MARGIN_PX;
    adjustedX = Math.max(MARGIN_PX, Math.min(x, maxX));
    adjustedY = Math.max(MARGIN_PX, Math.min(y, maxY));
  }

  // A menu whose rows change while open (a Show more, a page of it) is
  // clamped again at its new size.
  function reclampOnResize(node: HTMLDivElement): (() => void) | undefined {
    if (typeof ResizeObserver === 'undefined') return;
    const life = createLifetime();
    life.observe(new ResizeObserver(() => clampToViewport(node)), node);
    return life.dispose;
  }

  let style = $derived(`left: ${adjustedX}px; top: ${adjustedY}px;`);

  onMount(() => {
    // Capture phase so dismissal runs before any child click handler.
    // A right-click elsewhere dismisses and re-opens at the new spot —
    // the owning host re-raises with fresh coordinates.
    // `pointerdown` first (a touch tap may never raise its compatibility
    // mousedown; see Popover), `mousedown` for mouse-only paths, one
    // dismissal per press.
    let pointerDownHandled = false;
    const handleOutside = (e: Event): void => {
      if (menuEl && e.target instanceof Node && !menuEl.contains(e.target)) {
        onDismiss();
      }
    };
    const handleDocPointerDown = (e: PointerEvent): void => {
      pointerDownHandled = true;
      handleOutside(e);
    };
    const handleDocPointer = (e: MouseEvent): void => {
      if (pointerDownHandled) {
        pointerDownHandled = false;
        return;
      }
      handleOutside(e);
    };
    // Escape anywhere in the document closes the menu. Without it a user
    // who opened via keyboard (or tabbed in) could only leave by picking
    // an action, which violates the WAI-ARIA menu pattern.
    // Claimed, not merely handled, the way Popover claims it: the phone
    // shell's hardware back button reads `defaultPrevented` to learn whether
    // the press was absorbed (`native/lifecycle.ts`). Without the claim one
    // back press closed the long-press menu AND the thread under it.
    const handleDocKey = (e: KeyboardEvent): void => {
      if (e.key !== 'Escape') return;
      e.stopPropagation();
      e.preventDefault();
      onDismiss();
    };
    document.addEventListener('pointerdown', handleDocPointerDown, true);
    document.addEventListener('mousedown', handleDocPointer, true);
    document.addEventListener('keydown', handleDocKey, true);
    return () => {
      document.removeEventListener('pointerdown', handleDocPointerDown, true);
      document.removeEventListener('mousedown', handleDocPointer, true);
      document.removeEventListener('keydown', handleDocKey, true);
    };
  });
</script>

<div
  bind:this={menuEl}
  class="fixed z-[80]"
  {style}
  data-context-menu
  data-placement="point"
  use:airspaceSurface
  {@attach portalToBody}
  {@attach reclampOnResize}
  {@attach clampToViewport}
>
  <Menu {ariaLabel} onClose={onDismiss} {minWidthClass} {maxHeight}>
    {@render children()}
  </Menu>
</div>
