// The paired computers' update actions only Settings → Updates runs: the
// version picker, Cancel update and Close terminals. They live apart from
// serviceUpdate.svelte.ts, which the startup bundle loads for every
// computer's status and the update badge, so they load with the Settings
// page that calls them. Each machine's state stays in that store.

import { CancelServiceUpdate, CloseTerminalsForUpdate } from './bindings';
import {
  isServiceUpdateInFlight,
  loadMachineUpdate,
  machineUpdate,
  patchMachineUpdate,
} from './serviceUpdate.svelte';
import { withBackendTarget } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { hasScope } from '../transport/scopes';
import { userFacingError } from '../utils/userFacingError';

export function selectServiceRelease(key: BackendKey, tag: string): void {
  patchMachineUpdate(key, { selectedTag: tag });
}

/**
 * Whether the picker's Install is valid: a listed, non-current release
 * while nothing is in flight on that machine.
 */
export function canInstallSelectedRelease(key: BackendKey): boolean {
  const m = machineUpdate(key);
  const pick = m.releases.find((r) => r.tag === m.selectedTag);
  if (!pick || pick.isCurrent) return false;
  return !m.requesting && !isServiceUpdateInFlight(m.status?.phase ?? '');
}

/** The status advertises this operation, so old hosts never receive it. */
export async function cancelServiceUpdate(key: BackendKey): Promise<void> {
  const m = machineUpdate(key);
  if (!m.status?.cancelable || m.canceling) return;
  patchMachineUpdate(key, { canceling: true, requestError: '' });
  try {
    await withBackendTarget(key, () => CancelServiceUpdate());
    await loadMachineUpdate(key);
  } catch (err) {
    patchMachineUpdate(key, { requestError: userFacingError(err, 'Could not cancel the update.') });
  } finally {
    patchMachineUpdate(key, { canceling: false });
  }
}

/**
 * Whether the machine's update waits for its open terminals alone, and
 * this session may close them there. A computer that predates the kind
 * never names it, so it is never offered one.
 */
export function canCloseTerminalsForUpdate(key: BackendKey): boolean {
  const status = machineUpdate(key).status;
  return (
    status?.phase === 'waiting' &&
    status.waitingKind === 'terminals' &&
    hasScope('access:admin', key) &&
    hasScope('terminal:operate', key)
  );
}

/**
 * Close the machine's open terminals so its waiting update restarts. The
 * backend refuses unless the update still waits for them alone; its status
 * frames report the restart that follows.
 */
export async function closeTerminalsForUpdate(key: BackendKey): Promise<void> {
  if (!canCloseTerminalsForUpdate(key) || machineUpdate(key).closingTerminals) return;
  patchMachineUpdate(key, { closingTerminals: true, requestError: '' });
  try {
    await withBackendTarget(key, () => CloseTerminalsForUpdate());
  } catch (err) {
    patchMachineUpdate(key, { requestError: userFacingError(err, 'Could not close the terminals.') });
  } finally {
    patchMachineUpdate(key, { closingTerminals: false });
  }
}
