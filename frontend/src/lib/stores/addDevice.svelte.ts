// Where each Add device flow runs. The sheet opens from Computers and from
// Access & network, and each flow runs on the page that owns it: a phone or
// another computer pairs on Access & network, beside the network settings
// it may have to turn on; SSH and an address or pairing link connect this
// window on Computers. A flow chosen on the other page goes there and the
// page takes it when it mounts.
//
// Only Settings pages import this module, so it loads with them.
import { isNativeShell } from '../native/platform';
import { isClientMode, isFrontendOnly } from '../transport/runMode';
import { hasScope } from '../transport/scopes';
import { createStore } from '../utils/store.svelte';
import { openSettingsOverlay } from './settingsOverlay.svelte';

export type AddDeviceFlow = 'phone' | 'computer' | 'ssh' | 'manual';

const store = createStore();
const requested = store.state<AddDeviceFlow | null>(() => null);

/**
 * How this window adds computers to its own list: the desktop's profile
 * list, which `host` gates (`host`); the phone's own pairings (`shell`);
 * or not at all (a paired browser, which manages nothing here).
 */
export function computersManagedHere(): 'host' | 'shell' | null {
  const clientMode = isClientMode();
  if (isNativeShell() && !clientMode) return 'shell';
  if ((!clientMode || isFrontendOnly()) && hasScope('host')) return 'host';
  return null;
}

/** Opens the page that runs `flow` and leaves the flow for it to take. */
export function requestAddDeviceFlow(flow: AddDeviceFlow): void {
  openSettingsOverlay(flow === 'phone' || flow === 'computer' ? 'remote' : 'systems');
  requested.current = flow;
}

/**
 * The flow a page was opened for, taken once. A page takes whatever is
 * waiting when it mounts, so a flow never surfaces on a later visit; it
 * runs only the flows it owns.
 */
export function takeAddDeviceFlow(): AddDeviceFlow | null {
  const flow = requested.current;
  requested.current = null;
  return flow;
}
