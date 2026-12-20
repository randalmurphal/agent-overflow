// What a workflow element's placement (utils/workflowPlacement.ts) is
// called in this window: the attached computer's name here wins.

import { backendDisplayName, getAttachedBackends } from './attachedBackends.svelte';
import type { RunMapPlacement } from '../utils/workflowPlacement';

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

export function placementSummary(placement: RunMapPlacement): string {
  const name = placementLabel(placement);
  const count = placement.retainedChanges;
  if (!count) return name;
  return `${name} · Kept ${count} uncommitted ${count === 1 ? 'change' : 'changes'} in the worktree on branch ${placement.retainedBranch}`;
}

/** Why a placed phase or unit's thread does not open from here. */
export function placedThreadReason(placement: RunMapPlacement): string {
  return `Runs on ${placementLabel(placement)}; open it from that computer`;
}

/** Why a placed unit cannot be taken over from here. */
export function placedTakeOverReason(placement: RunMapPlacement): string {
  return `Runs on ${placementLabel(placement)}; take over is not available for work on another computer`;
}
