import type { WorkflowRunMapView } from '../types/workflow';

/**
 * Where a phase or unit is placed: the paired computer's stable backend
 * ID, and its name as the run's own computer knows it (empty when that
 * computer no longer has it paired).
 */
export interface RunMapPlacement {
  computerId: string;
  name: string;
  retainedBranch?: string;
  retainedChanges?: number;
}

export function placementOf(computerId: string | undefined, name: string | undefined): RunMapPlacement | null {
  return computerId ? { computerId, name: name ?? '' } : null;
}

interface PlacedRecord {
  computer?: string;
  computerName?: string;
  retainedBranch?: string;
  retainedChanges?: number;
}

/**
 * Where one phase attempt runs: the computer its record names, else the one
 * its definition declares (a fan-out record names none; its units carry
 * their own).
 */
export function attemptPlacement(record: PlacedRecord, declared: RunMapPlacement | null): RunMapPlacement | null {
  const placement = placementOf(record.computer, record.computerName);
  if (!placement) return declared;
  if (record.retainedChanges && record.retainedBranch) {
    placement.retainedBranch = record.retainedBranch;
    placement.retainedChanges = record.retainedChanges;
  }
  return placement;
}

/**
 * The placement of one phase attempt of `itemId`, read from its run map.
 * Null for the run's own computer, and while the map has not loaded.
 */
export function phasePlacementInMap(
  view: WorkflowRunMapView | null,
  itemId: string,
  phaseId: string,
  attempt: number,
): RunMapPlacement | null {
  const run = view?.runs.find((candidate) => candidate.itemId === itemId);
  if (!run) return null;
  const skeleton = run.skeleton.find((phase) => phase.id === phaseId);
  const record = run.phases.find((phase) => phase.phaseId === phaseId && phase.attempt === attempt);
  return attemptPlacement(record ?? {}, placementOf(skeleton?.computer, skeleton?.computerName));
}

/**
 * The placement of a fan-out unit of `itemId` by id, from the newest attempt
 * that records it. Null for the run's own computer, and while the map has not
 * loaded.
 */
export function unitPlacementInMap(view: WorkflowRunMapView | null, itemId: string, unitId: string): RunMapPlacement | null {
  const run = view?.runs.find((candidate) => candidate.itemId === itemId);
  let newest: PlacedRecord & { attempt: number } | undefined;
  for (const unit of run?.units ?? []) {
    if (unit.unitId === unitId && (!newest || unit.attempt >= newest.attempt)) newest = unit;
  }
  return newest ? placementOf(newest.computer, newest.computerName) : null;
}
