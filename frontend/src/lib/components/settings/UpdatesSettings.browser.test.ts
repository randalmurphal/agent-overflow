// The Updates page at a phone's width and a desktop's: the waiting
// restart's two actions wrap below the words rather than squeezing them,
// and the whole fleet (summary, cards, footer, muted rows) stays on screen.
import { it, expect, vi } from 'vitest';
import { page } from 'vitest/browser';
import { render, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import UpdatesSettings from './UpdatesSettings.svelte';
import { getUpdateState } from '../../stores/updates.svelte';
import { initServiceUpdates, type ServiceUpdateStatus } from '../../stores/serviceUpdate.svelte';
import { UNREACHABLE_SETTLE_MS } from '../../stores/transportStatus.svelte';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { REMOTE_BACKEND_UUID, stageBackend } from '../../../test/helpers/backends';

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

it.each([360, 1280])('fits the whole fleet on screen at %ipx with nothing clipped', async (width) => {
  await page.viewport(width, 900);
  const local = getUpdateState();
  local.supported = true;
  local.currentVersion = '1.2.0';
  local.phase = 'available';
  local.latestVersion = '1.3.0';
  local.releaseName = 'Agent Overflow 1.3.0 with a long release name';
  local.releaseNotes = 'Fixes';
  initServiceUpdates();
  stageBackend({ name: 'A paired workstation with a very long computer name' });
  // Offline for the settle time, so its row is the offline one.
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  try {
    stageBackend({ id: 'studio', backendId: '11111111-2222-4333-8444-555555555555', name: 'Studio offline machine with a long name', status: 'reconnecting' });
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
  } finally {
    vi.useRealTimers();
  }
  const view = render(UpdatesSettings);
  emitWailsEvent('service:update-status', {
    supervised: true, remoteUpdatable: true, available: true, currentVersion: '1.2.0',
    latestVersion: '1.3.0', latestTag: 'v1.3.0', phase: 'idle',
  } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  await view.findByTestId('machine-update');
  await waitFor(() => expect(view.getByTestId('muted-computer').getAttribute('data-reason')).toBe('offline'));
  expect(view.getByRole('button', { name: 'Connection details →' })).toBeTruthy();
  const checkAll = view.getByRole('button', { name: 'Check all' });

  const root = view.container.firstElementChild as HTMLElement;
  expect(root.scrollWidth).toBeLessThanOrEqual(root.clientWidth);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(width);
  for (const node of root.querySelectorAll<HTMLElement>('button, summary, section, [data-testid="muted-computer"]')) {
    const box = node.getBoundingClientRect();
    expect(box.left, node.textContent ?? '').toBeGreaterThanOrEqual(0);
    expect(box.right, node.textContent ?? '').toBeLessThanOrEqual(width);
  }
  // A button is never squeezed below its label.
  for (const button of root.querySelectorAll<HTMLElement>('button')) {
    expect(button.scrollWidth, button.textContent ?? '').toBeLessThanOrEqual(button.clientWidth + 1);
  }
  // A longer summary line wraps beside Check all and never moves it.
  const before = checkAll.getBoundingClientRect();
  const line = view.getByTestId('fleet-summary').querySelector('p')!;
  const lineHeight = line.getBoundingClientRect().height;
  local.phase = 'checking';
  await waitFor(() => expect(line.textContent).toContain('Checking for updates…'));
  if (width < 600) expect(line.getBoundingClientRect().height).toBeGreaterThan(lineHeight);
  const after = view.getByTestId('fleet-summary').querySelector('button')!.getBoundingClientRect();
  expect(after.top).toBe(before.top);
  expect(after.right).toBe(before.right);
  local.phase = 'available';

  // Each card keeps its action beside or below its name, never over it.
  for (const card of root.querySelectorAll<HTMLElement>('section')) {
    const name = card.querySelector('span.truncate')!.getBoundingClientRect();
    const action = card.querySelector('button')!.getBoundingClientRect();
    expect(action.left >= name.right || action.top >= name.bottom).toBe(true);
  }
});
