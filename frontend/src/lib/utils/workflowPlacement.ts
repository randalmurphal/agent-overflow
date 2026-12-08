import { backendDisplayName, getAttachedBackends } from '../stores/attachedBackends.svelte';
import type { WorkflowRunMapView } from '../types/workflow';

/**
 * Where a phase or unit is placed: the paired computer's stable backend
 * ID, and its name as the run's own computer knows it (empty when that
 * computer no longer has it paired).
 */
export interface RunMapPlacement {
  computerId: string;
  name: string;
}

export function placementOf(computerId: string | undefined, name: string | undefined): RunMapPlacement | null {
  return computerId ? { computerId, name: name ?? '' } : null;
}

interface PlacedRecord {
  computer?: string;
  computerName?: string;
}

/**
 * Where one phase attempt runs: the computer its record names, else the one
 * its definition declares (a fan-out record names none; its units carry
 * their own).
 */
export function attemptPlacement(record: PlacedRecord, declared: RunMapPlacement | null): RunMapPlacement | null {
  return placementOf(record.computer, record.computerName) ?? declared;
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

/**
 * The name to show for a placement. This window's own name for the computer
 * wins, so a nickname set here applies; then the run's computer's name for
 * it; then the start of its ID, said to be not paired, because a computer
 * neither side can name is one a person has to pair or edit the workflow
 * for.
 */
export function placementLabel(placement: RunMapPlacement): string {
  const attached = getAttachedBackends().find((entry) => entry.backendId === placement.computerId);
  if (attached) return backendDisplayName(attached);
  if (placement.name) return placement.name;
  return `computer ${placement.computerId.slice(0, 8)} (not paired)`;
}

/** Why a placed phase or unit's thread does not open from here. */
export function placedThreadReason(placement: RunMapPlacement): string {
  return `Runs on ${placementLabel(placement)}; open it from that computer`;
}

/** Why a placed unit cannot be taken over from here. */
export function placedTakeOverReason(placement: RunMapPlacement): string {
  return `Runs on ${placementLabel(placement)}; take over is not available for work on another computer`;
}
