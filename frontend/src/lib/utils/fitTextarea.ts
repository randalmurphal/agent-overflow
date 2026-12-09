// A textarea that stands as tall as its text: the height its text needs
// when it mounts and as text is typed, up to most of the scroller it is
// in, past which it scrolls inside. It only grows, so a height the person
// dragged it to is kept.

import { createLifetime } from './lifetime';

/** The share of the scroller's height a fitted textarea may stand. */
export const FIT_MAX_SHARE = 0.7;

function fit(node: HTMLTextAreaElement): void {
  const scroller = node.closest<HTMLElement>('[data-pane-scroller]');
  const room = Math.floor((scroller?.clientHeight ?? window.innerHeight) * FIT_MAX_SHARE);
  // scrollHeight leaves the borders out; offsetHeight counts them.
  const needed = node.scrollHeight + (node.offsetHeight - node.clientHeight);
  const next = Math.min(needed, room);
  if (next > node.offsetHeight) node.style.height = `${next}px`;
}

/** Svelte action: fits `node` to its text on mount and on input. */
export function fitTextarea(node: HTMLTextAreaElement): { destroy(): void } {
  const life = createLifetime();
  fit(node);
  life.listen(node, 'input', () => fit(node));
  return { destroy: life.dispose };
}
