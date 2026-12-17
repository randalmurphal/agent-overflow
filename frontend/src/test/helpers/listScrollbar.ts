import { expect } from 'vitest';
import { waitFor } from './browserFrames';

function trackFor(scroller: HTMLElement): HTMLElement {
  return scroller.parentElement!.querySelector<HTMLElement>(':scope > [data-testid="overlay-scrollbar"]')!;
}

export async function expectReaderThumb(scroller: HTMLElement): Promise<void> {
  const track = trackFor(scroller);
  await waitFor(() => track.dataset.shown === 'true', 'thumb to show on reader scroll');
  const range = scroller.scrollHeight - scroller.clientHeight;
  expect(range).toBeGreaterThan(0);
  expect(track.getAttribute('aria-valuenow')).toBe(String(Math.round(100 * scroller.scrollTop / range)));
}

// Mounts outside PaneHost need the same clearance as a desktop pane.
export async function expectClearOfScrollbar(scroller: HTMLElement, testId: string): Promise<void> {
  const viewport = scroller.parentElement!;
  viewport.classList.add('pane-with-dividers');
  const track = trackFor(scroller);
  await waitFor(() => track.dataset.visible === 'true', 'the list scrollbar');
  const action = scroller.querySelector<HTMLElement>(`[data-testid="${testId}"]`)!;
  expect(track.getBoundingClientRect().width).toBeGreaterThan(0);
  const rect = action.getBoundingClientRect();
  expect(rect.width).toBeGreaterThan(0);
  expect(rect.right, testId).toBeLessThanOrEqual(track.getBoundingClientRect().left);
}
