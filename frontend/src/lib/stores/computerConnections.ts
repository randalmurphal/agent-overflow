import type { BackendKey } from '../transport/backendKey';
import { backendById } from '../transport/backends';
import { isNativeShell } from '../native/platform';
import { checkPairedComputerRoutes, pairedComputerRoutes, repairPairedComputerAddress } from '../transport/deviceSession';
import type { ComputerRouteStatus } from '../transport/computerRoute';
import { isTerminalConnectionStatus } from '../transport/connectionRefusal';
import { CheckBackendRoutes, RepairBackendAddress } from './bindings';
import { loadSystems, systemStatus } from './systems.svelte';

/** Repair belongs to this frontend's connection, never the selected host's
 * settings. Capture the connection so removal/re-pair cannot redirect a retry. */
export async function repairComputerConnection(backend: BackendKey, address: string): Promise<string> {
  const connection = backendById(backend);
  if (!connection) throw new Error('This computer is no longer connected.');
  const value = address.trim();
  const endpoint = value.includes('://') ? value : `https://${value}`;
  const verified = isNativeShell() ? await repairPairedComputerAddress(backend, endpoint)
    : await RepairBackendAddress(backend, endpoint);
  if (backendById(backend) === connection) connection.client.triggerReconnect();
  return verified;
}

/** The routes this page last knows for `backend`. No route is checked: a
 * phone reads its own record, a desktop rereads its host's list. */
export async function computerConnectionRoutes(backend: BackendKey): Promise<readonly ComputerRouteStatus[]> {
  if (isNativeShell()) return pairedComputerRoutes(backend);
  await loadSystems();
  return systemStatus(backend)?.routes ?? [];
}

/** Check now: verifies every route of `backend` without a credential. A
 * computer still offline with a route that answered reconnects now. The
 * pairing, its credential, saved addresses and thread owners are untouched. */
export async function checkComputerConnection(backend: BackendKey): Promise<readonly ComputerRouteStatus[]> {
  const connection = backendById(backend);
  if (!connection) throw new Error('This computer is no longer connected.');
  const routes = isNativeShell() ? await checkPairedComputerRoutes(backend) : await CheckBackendRoutes(backend);
  const status = connection.client.getStatus().status;
  // A refused credential or a missing pairing is not an outage: an answering
  // address changes nothing there, and its banner owns that recovery.
  if (backendById(backend) === connection && status !== 'connected' && !isTerminalConnectionStatus(status)
    && routes.some((route) => route.outcome === 'ok')) {
    connection.client.triggerReconnect();
  }
  return routes;
}
