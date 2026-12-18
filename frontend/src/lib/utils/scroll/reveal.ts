import { shiftWithContent } from './ledger';
import { requestReaderJump } from './readerInput';

type Alignment = 'start' | 'nearest';

/** Vertical movement confined to one viewport. Show the start of a
 * target that cannot fit, so its first control remains reachable. */
export function revealDelta(view: DOMRect, box: DOMRect, align: Alignment): number {
  const start = box.top - view.top;
  if (align === 'start' || start < 0) return start;
  return Math.max(0, Math.min(start, box.bottom - view.bottom));
}

/** Stop at the first scroll container, even if it already fits. Native
 * scrollIntoView can also move the pane strip or an enclosing timeline. */
export function revealInParent(target: HTMLElement, align: Alignment = 'nearest', from: Element = target): void {
  for (let el = from.parentElement; el; el = el.parentElement) {
    const overflow = getComputedStyle(el).overflowY;
    if (overflow !== 'auto' && overflow !== 'scroll' && overflow !== 'overlay') continue;
    if (!requestReaderJump(el, target, align)) {
      shiftWithContent(el, revealDelta(el.getBoundingClientRect(), target.getBoundingClientRect(), align));
    }
    return;
  }
}

/** Focus normally scrolls every ancestor again after the local reveal. */
export function focusInParent(target: HTMLElement): void {
  revealInParent(target);
  target.focus({ preventScroll: true });
}
