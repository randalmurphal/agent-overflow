<script lang="ts">
  // A long press and a right-click both anchor the menu at a viewport point.
  import { onMount, type Snippet } from 'svelte';
  import Menu from './Menu.svelte';
  import { airspaceSurface } from '../../utils/paneAirspace.svelte';
  import { portalToBodyAnchored } from '../../utils/popoverOwnership';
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
  let viewport = $state.raw(viewportSize());

  const width = $derived(viewport.width - 2 * MARGIN_PX);
  const height = $derived(viewport.height - 2 * MARGIN_PX);

  // The first grid track takes the space up to the press, giving it back
  // as the menu grows. The second holds the menu at its intrinsic size.
  function tracks(point: number): string {
    return `minmax(0, ${Math.max(0, point - MARGIN_PX)}px) max-content`;
  }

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
    const life = createLifetime();
    // A soft keyboard changes the visual viewport without resizing the menu.
    life.listen(window.visualViewport ?? window, 'resize', () => { viewport = viewportSize(); });
    life.listen(document, 'pointerdown', handleDocPointerDown, true);
    life.listen(document, 'mousedown', handleDocPointer, true);
    life.listen(document, 'keydown', handleDocKey, true);
    return life.dispose;
  });
</script>

<div
  class="pointer-events-none fixed z-[80] grid"
  style:left={`${MARGIN_PX}px`}
  style:top={`${MARGIN_PX}px`}
  style:width={`${width}px`}
  style:height={`${height}px`}
  style:grid-template={`${tracks(y)} / ${tracks(x)}`}
  data-context-menu
  data-placement="point"
  {@attach portalToBodyAnchored}
>
  <div
    bind:this={menuEl}
    class="pointer-events-auto"
    style:grid-area="2 / 2"
    style:max-width={`${width}px`}
    use:airspaceSurface
  >
    <Menu {ariaLabel} onClose={onDismiss} {minWidthClass} maxHeight={height}>
      {@render children()}
    </Menu>
  </div>
</div>
