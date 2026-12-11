// Settings → Devices → Computers shows each computer's ID, the one a workflow's `computer:`
// takes, under the expanded row's More options. The ID and its copy button stay
// inside the row, at the compact width and on a desktop, and so does the
// collapsed row's face with everything it can show.

import { afterEach, beforeEach, expect, it } from 'vitest';
import { page } from 'vitest/browser';
import { cleanup, fireEvent, render, waitFor, within } from '@testing-library/svelte';
import '../../../app.css';
import SystemsSection from './SystemsSection.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { REMOTE_BACKEND_UUID, resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { HOME_BACKEND } from '../../transport/backendKey';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { initServiceUpdates } from '../../stores/serviceUpdate.svelte';
import { getUpdateState } from '../../stores/updates.svelte';
import type { ServiceUpdateStatus } from '../../stores/bindings';

const HOME_UUID = '11111111-2222-4333-8444-555555555555';

beforeEach(() => {
  setBindingMock('DiscoverComputers', async () => []);
  setBindingMock('ListAgentComputers', async () => []);
});

afterEach(() => {
  cleanup();
  resetStagedBackends();
});

it.each([360, 1280])('keeps every computer ID and its copy button inside the row at %ipx', async (width) => {
  await page.viewport(width, 800);
  stageBackend({ id: HOME_BACKEND, name: 'Mac', backendId: HOME_UUID });
  stageBackend({ name: 'Workstation-in-the-basement-with-the-big-graphics-card' });
  setBindingMock('ListBackends', async () => [{
    id: 'laptop', backendId: REMOTE_BACKEND_UUID, name: 'Workstation-in-the-basement-with-the-big-graphics-card',
    nickname: '', endpoint: 'https://laptop.example:8123', lastReachedMs: 0,
  }]);
  const view = render(SystemsSection);
  const rows = [view.getByTestId('home-computer'), await view.findByTestId('attached-system')];
  for (const row of rows) {
    await fireEvent.click(within(row).getByTestId('computer-row-toggle'));
    await fireEvent.click(within(row).getByText('More options', { exact: true }));
  }
  await waitFor(() => {
    for (const row of rows) {
      const id = within(row).getByTestId('computer-id');
      const copy = within(id).getByRole('button', { name: 'Copy computer ID' });
      const bounds = row.getBoundingClientRect();
      for (const element of [id, copy]) {
        const rect = element.getBoundingClientRect();
        expect(rect.width).toBeGreaterThan(0);
        expect(rect.left).toBeGreaterThanOrEqual(bounds.left);
        expect(rect.right).toBeLessThanOrEqual(Math.min(bounds.right, width));
      }
    }
  });
  expect(within(rows[0]).getByTestId('computer-id').textContent).toContain(HOME_UUID);
  expect(within(rows[1]).getByTestId('computer-id').textContent).toContain(REMOTE_BACKEND_UUID);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(width);
});

// The collapsed face at its fullest, on a phone and a desktop: a long
// name with an update to offer, and offline with Check now in the pill's
// place. Every part stays in the row and the page, and the name keeps
// room to be read.
it.each([
  [360, true], [360, false], [1280, true], [1280, false],
])('keeps a full collapsed row inside the page at %ipx (offline: %s)', async (width, offline) => {
  await page.viewport(width, 800);
  getUpdateState().supported = false;
  initServiceUpdates();
  const LONG = 'Workstation-in-the-basement-with-the-big-graphics-card';
  stageBackend({ name: LONG, status: offline ? 'reconnecting' : 'connected' });
  setBindingMock('ListBackends', async () => [{
    id: 'laptop', backendId: REMOTE_BACKEND_UUID, name: LONG,
    nickname: '', endpoint: 'https://laptop.example:8123', lastReachedMs: 0,
  }]);
  const view = render(SystemsSection);
  const row = await view.findByTestId('attached-system');
  emitWailsEvent('service:update-status', { supervised: true, available: true, currentVersion: '1.2.0', latestVersion: '1.30.12', phase: 'idle' } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  const parts = [within(row).getByTestId('computer-row-toggle')];
  if (offline) {
    parts.push(await within(row).findByRole('button', { name: 'Check now' }));
    expect(within(row).queryByTestId('computer-row-update')).toBeNull();
  } else {
    parts.push(await within(row).findByTestId('computer-row-update'));
  }
  const bounds = row.getBoundingClientRect();
  for (const part of parts) {
    const rect = part.getBoundingClientRect();
    expect(rect.width).toBeGreaterThan(0);
    expect(rect.left).toBeGreaterThanOrEqual(bounds.left);
    expect(rect.right).toBeLessThanOrEqual(Math.min(bounds.right, width));
  }
  // The name gives way before the actions, but keeps room to be read.
  const name = within(row).getByTestId('computer-row-name');
  expect(name.getBoundingClientRect().width).toBeGreaterThanOrEqual(width === 360 ? 120 : 400);
  if (width === 360) expect(name.scrollWidth).toBeGreaterThan(name.clientWidth);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(width);
});
