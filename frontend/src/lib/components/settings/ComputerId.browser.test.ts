// Settings → Devices → Computers shows each computer's ID, the one a workflow's `computer:`
// takes. The ID and its copy button stay inside the row, at the compact
// width and on a desktop.

import { afterEach, expect, it } from 'vitest';
import { page } from 'vitest/browser';
import { cleanup, render, waitFor, within } from '@testing-library/svelte';
import '../../../app.css';
import SystemsSection from './SystemsSection.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { REMOTE_BACKEND_UUID, resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { HOME_BACKEND } from '../../transport/backendKey';

const HOME_UUID = '11111111-2222-4333-8444-555555555555';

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
