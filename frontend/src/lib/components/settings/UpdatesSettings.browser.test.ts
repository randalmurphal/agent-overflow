// The waiting restart's row at a phone's width and a desktop's: its two
// actions wrap below the words rather than squeezing them, and stay on
// screen.
import { it, expect } from 'vitest';
import { page } from 'vitest/browser';
import { render } from '@testing-library/svelte';
import '../../../app.css';
import UpdatesSettings from './UpdatesSettings.svelte';
import { getUpdateState } from '../../stores/updates.svelte';

it.each([360, 1280])('keeps the waiting words readable and both actions on screen at %ipx', async (width) => {
  await page.viewport(width, 800);
  const s = getUpdateState();
  s.phase = 'waiting';
  s.waitingFor = 'Close this computer’s terminals to finish the update.';
  s.waitingKind = 'terminals';
  const view = render(UpdatesSettings);
  const words = view.getByText('Agent Overflow restarts to update once it is done.').getBoundingClientRect();
  const buttons = ['Close terminals', 'Cancel restart'].map((name) => view.getByRole('button', { name }).getBoundingClientRect());
  for (const button of buttons) {
    expect(button.left).toBeGreaterThanOrEqual(0);
    expect(button.right).toBeLessThanOrEqual(width);
  }
  if (width < 600) {
    // Wrapped: the words take the row, the actions sit below them.
    expect(words.width).toBeGreaterThan(width / 2);
    for (const button of buttons) expect(button.top).toBeGreaterThanOrEqual(words.bottom);
  } else {
    // Room enough: the actions stay beside the words.
    for (const button of buttons) expect(button.left).toBeGreaterThanOrEqual(words.right);
  }
});
