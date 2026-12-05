// The app-wide choice against the catalog of a desktop: the page's own
// computer plus the list its manifest publishes.
import { beforeEach, expect, it } from 'vitest';
import { stageBackend } from '../../test/helpers/backends';
import { __resetBackendsForTest, attachedBackends, detachBackend, syncAttachedBackends } from '../transport/backends';
import { HOME_BACKEND } from '../transport/backendKey';
import {
  __resetManifestBackendsForTest,
  descriptorForAttachedId,
  publishManifestBackends,
} from '../transport/manifestBackends';
import { Call } from '../transport/runtime';
import {
  __resetSelectedBackendForTest,
  SELECTED_BACKEND_KEY,
  selectedBackend,
  setSelectedBackend,
} from './selectedBackend.svelte';
import { readFrontendValue } from './frontendStorage';

beforeEach(() => {
  localStorage.clear();
  __resetManifestBackendsForTest();
  __resetBackendsForTest();
  __resetSelectedBackendForTest();
});

it('moves a remembered computer the first manifest does not list to this computer', () => {
  setSelectedBackend('gpu');
  // A desktop with no other computer: the list equals the unpublished one.
  publishManifestBackends([]);
  expect(selectedBackend()).toBe(HOME_BACKEND);
  expect(readFrontendValue(SELECTED_BACKEND_KEY)).toBe(HOME_BACKEND);
});

it('judges nothing before a manifest has named the list', () => {
  setSelectedBackend('gpu');
  // The registry's own sweep at page load: the source names this computer alone.
  syncAttachedBackends();
  expect(attachedBackends().map((entry) => entry.id)).toEqual([HOME_BACKEND]);
  expect(selectedBackend()).toBe('gpu');
});

it('keeps a remembered computer the first manifest lists, attached by that sync after another', () => {
  // Staged so the sync's attach takes a fake client, then left unattached.
  stageBackend({ id: 'mac', backendId: 'mac' });
  stageBackend({ id: 'gpu', backendId: 'gpu' });
  detachBackend('mac');
  detachBackend('gpu');
  setSelectedBackend('gpu');
  publishManifestBackends([
    descriptorForAttachedId('mac', 'Mac', '', '', 'mac'),
    descriptorForAttachedId('gpu', 'GPU', '', '', 'gpu'),
  ]);
  expect(attachedBackends().map((entry) => entry.id)).toEqual([HOME_BACKEND, 'mac', 'gpu']);
  expect(selectedBackend()).toBe('gpu');
});

it('moves the choice to this computer when the chosen one is removed while running', () => {
  stageBackend({ id: 'gpu', backendId: 'gpu' });
  stageBackend({ id: 'mac', backendId: 'mac' });
  setSelectedBackend('gpu');
  detachBackend('mac');
  expect(selectedBackend()).toBe('gpu');
  detachBackend('gpu');
  expect(selectedBackend()).toBe(HOME_BACKEND);
  expect(readFrontendValue(SELECTED_BACKEND_KEY)).toBe(HOME_BACKEND);
});

it('moves the choice when a later manifest drops the chosen computer', () => {
  stageBackend({ id: 'gpu', backendId: 'gpu' });
  const listed = [descriptorForAttachedId('gpu', 'GPU', '', '', 'gpu')];
  publishManifestBackends(listed);
  setSelectedBackend('gpu');
  publishManifestBackends(listed);
  expect(selectedBackend()).toBe('gpu');
  publishManifestBackends([]);
  expect(selectedBackend()).toBe(HOME_BACKEND);
});

it('still rejects a call whose chosen computer is not attached', async () => {
  publishManifestBackends([]);
  setSelectedBackend('gone');
  await expect(Call.ByID(320967638, '/project')).rejects.toThrow(); // BrowseDirectory
  expect(selectedBackend()).toBe('gone');
});
