import { createLifetime } from '../../utils/lifetime';

// Keep the keyboard up through a tap without cancelling pointerdown.
// Mobile WebKit can suppress the click when pointerdown is cancelled.
// Only the synthesized mousedown needs to skip its focus transfer.
export function keepInputFocusOnTap(node: HTMLButtonElement): () => void {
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
