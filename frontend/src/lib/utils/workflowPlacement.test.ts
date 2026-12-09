import { expect, it } from 'vitest';
import { phasePlacementInMap, placementOf, unitPlacementInMap } from './workflowPlacement';
import { mapRun, mapUnit, mapView, phaseAttempt, skeletonPhase } from '../../test/fixtures/runMap';

it('has no placement for an element on the run’s own computer', () => {
  expect(placementOf('', 'GPU box')).toBeNull();
  expect(placementOf(undefined, undefined)).toBeNull();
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
