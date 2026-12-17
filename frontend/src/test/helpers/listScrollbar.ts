import { expect } from 'vitest';
import { waitFor } from './browserFrames';

// Mounts outside PaneHost need the same clearance as a desktop pane.
export async function expectClearOfScrollbar(scroller: HTMLElement, testId: string): Promise<void> {
  const viewport = scroller.parentElement!;
  viewport.classList.add('pane-with-dividers');
  const track = viewport.querySelector<HTMLElement>(':scope > [data-testid="overlay-scrollbar"]')!;
  await waitFor(() => track.dataset.visible === 'true', 'the list scrollbar');
  const action = scroller.querySelector<HTMLElement>(`[data-testid="${testId}"]`)!;
  expect(track.getBoundingClientRect().width).toBeGreaterThan(0);
  const rect = action.getBoundingClientRect();
  expect(rect.width).toBeGreaterThan(0);
  expect(rect.right, testId).toBeLessThanOrEqual(track.getBoundingClientRect().left);
}
