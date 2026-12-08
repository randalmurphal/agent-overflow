import { afterEach, expect, it } from 'vitest';
import { stageBackend, REMOTE_BACKEND_UUID } from '../../test/helpers/backends';
import { setBackendNickname } from '../stores/attachedBackends.svelte';
import { phasePlacementInMap, placementLabel, placementOf, unitPlacementInMap } from './workflowPlacement';
import { mapRun, mapUnit, mapView, phaseAttempt, skeletonPhase } from '../../test/fixtures/runMap';

afterEach(() => {
  localStorage.clear();
});

it('has no placement for an element on the run’s own computer', () => {
  expect(placementOf('', 'GPU box')).toBeNull();
  expect(placementOf(undefined, undefined)).toBeNull();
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

it('reads a phase attempt’s and a unit’s placement from the run map', () => {
  const GPU = '6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f';
  const at = { computer: GPU, computerName: 'GPU box' };
  const view = mapView([mapRun('run', {
    skeleton: [skeletonPhase('build', at), skeletonPhase('port', { shape: 'fan-out', ...at }), skeletonPhase('ship')],
    phases: [phaseAttempt('build', at), phaseAttempt('port'), phaseAttempt('ship')],
    units: [mapUnit('port-a', { attempt: 1 }), mapUnit('port-a', { attempt: 2, ...at })],
  })]);
  // The record's computer; a record naming none falls back to its definition.
  expect(phasePlacementInMap(view, 'run', 'build', 1)).toEqual({ computerId: GPU, name: 'GPU box' });
  expect(phasePlacementInMap(view, 'run', 'port', 1)).toEqual({ computerId: GPU, name: 'GPU box' });
  expect(phasePlacementInMap(view, 'run', 'ship', 1)).toBeNull();
  // The newest attempt that records the unit decides.
  expect(unitPlacementInMap(view, 'run', 'port-a')).toEqual({ computerId: GPU, name: 'GPU box' });
  // Another run, or a map not loaded yet, knows no placement.
  expect(phasePlacementInMap(view, 'other', 'build', 1)).toBeNull();
  expect(unitPlacementInMap(null, 'run', 'port-a')).toBeNull();
});
