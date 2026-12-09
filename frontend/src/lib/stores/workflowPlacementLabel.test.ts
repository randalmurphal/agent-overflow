import { afterEach, expect, it } from 'vitest';
import { stageBackend, REMOTE_BACKEND_UUID } from '../../test/helpers/backends';
import { setBackendNickname } from './attachedBackends.svelte';
import { placementOf } from '../utils/workflowPlacement';
import { placementLabel } from './workflowPlacementLabel';

afterEach(() => {
  localStorage.clear();
});

it('prefers this window’s name for the computer, then the run computer’s, then a marked ID', () => {
  const remote = placementOf(REMOTE_BACKEND_UUID, 'GPU box (as the Mac knows it)')!;
  // Not attached here: the run's computer's name.
  expect(placementLabel(remote)).toBe('GPU box (as the Mac knows it)');
  // Attached here with a nickname: this window's name wins.
  stageBackend({ id: 'gpu', backendId: REMOTE_BACKEND_UUID, name: 'gpu-host' });
  expect(placementLabel(remote)).toBe('gpu-host');
  expect(setBackendNickname('gpu', 'Workhorse')).toBe(true);
  expect(placementLabel(remote)).toBe('Workhorse');
  // Renamed or removed on the run's computer and unknown here.
  expect(placementLabel(placementOf('0b8e7d6c-5a4b-4f3e-8d2c-1b0a9f8e7d6c', '')!))
    .toBe('computer 0b8e7d6c (not paired)');
});
