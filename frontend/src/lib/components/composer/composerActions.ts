import { createLifetime } from '../../utils/lifetime';

// Expand the hit area around each 32px control without enlarging its
// artwork. Each half of a split button stops at the shared divider.
export const actionTarget = 'relative compact:my-1.5 compact:before:absolute compact:before:-inset-y-1.5 compact:touch-manipulation compact:disabled:pointer-events-none';
export const singleTarget = actionTarget + ' compact:mx-1.5 compact:before:-inset-x-1.5';

// Keep the keyboard up through a tap without cancelling pointerdown.
// Mobile WebKit can suppress the click when pointerdown is cancelled.
// Only the synthesized mousedown needs to skip its focus transfer.
export function keepInputFocusOnTap(node: HTMLElement): () => void {
  let tap = false;
  function notePointer(event: PointerEvent): void {
    tap = event.pointerType !== 'mouse';
  }
  function keepFocus(event: MouseEvent): void {
    if (tap) event.preventDefault();
  }
  const life = createLifetime();
  life.listen(node, 'pointerdown', notePointer);
  life.listen(node, 'mousedown', keepFocus);
  return life.dispose;
}
