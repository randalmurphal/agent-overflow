// Where focus goes when a key closes an inline rename.
import { tick } from 'svelte';

/**
 * Puts focus on the row an Escape just closed the rename field of, or, where
 * the row takes none (a header pinned open in its peek), on what holds it.
 * The field took focus with it, and an Escape pressed on the page's body is
 * the thread's Interrupt.
 */
export async function focusRowAfterRename(row: HTMLElement | undefined): Promise<void> {
  await tick();
  const active = document.activeElement;
  if (active !== null && active !== document.body) return;
  row?.closest<HTMLElement>('[tabindex]')?.focus({ preventScroll: true });
}
