// A frontend-only controller (the native shell) keeps HOME out of the
// attached computers, so a detach there must not read HOME's absence as
// HOME going.

import { expect, it, vi } from 'vitest';
import { createTrackerHolds, type HeldEntry } from './trackerHolds.svelte';
import { stageBackend } from '../../test/helpers/backends';
import { attachedBackends, detachBackend } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';

vi.hoisted(() => vi.resetModules());
vi.mock('../transport/runMode', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../transport/runMode')>()),
  isFrontendOnly: () => true,
  isClientMode: () => true,
  initialComputer: () => 'first',
}));

function entry(computer: BackendKey): HeldEntry & { computer: BackendKey } {
  return { computer, read: () => Promise.resolve() };
}

it('keeps HOME’s entries when another computer is detached and HOME is not an attached computer', () => {
  const held = createTrackerHolds<string, ReturnType<typeof entry>>({ computerOf: (e) => e.computer });
  stageBackend({ id: 'first', backendId: 'first' });
  expect(attachedBackends().map((b) => b.id)).toEqual(['first']);
  const home = held.hold('home', () => entry(HOME_BACKEND));
  held.hold('first', () => entry('first'));

  detachBackend('first');
  expect(held.get('first')).toBeUndefined();
  expect(held.get('home')).toBe(home.entry);
  home.release();
});
