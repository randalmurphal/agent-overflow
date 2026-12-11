// Shared initial-focus attachment for custom interactive panels rendered inside
// Popover. Popover mounts with `visibility: hidden` until its first placement
// frame, and real browsers ignore `.focus()` on hidden elements; this retries
// on content and floating-wrapper style mutations until focus lands inside the
// panel, then tears down the observers.
import { createLifetime } from '../../../utils/lifetime';

export function attachPopoverPanelFocus(
  container: HTMLElement,
  applyFocus: (container: HTMLElement) => void,
  onMount?: (el: HTMLElement | undefined) => void,
): () => void {
  onMount?.(container);
  const life = createLifetime();
  const watch = createLifetime();
  life.add(watch.dispose);
  let initialized = false;
  const apply = () => {
    if (initialized) return;
    applyFocus(container);
    if (!container.contains(document.activeElement)) return;
    initialized = true;
    watch.dispose();
  };
  watch.observe(new MutationObserver(apply), container, { childList: true, subtree: true });
  const floating = container.closest<HTMLElement>('[data-popover]');
  if (floating) {
    watch.observe(new MutationObserver(apply), floating, {
      attributes: true,
      attributeFilter: ['style'],
    });
  }
  queueMicrotask(apply);
  life.add(() => onMount?.(undefined));
  return life.dispose;
}
