// SSH configuration belongs to the frontend desktop that can execute it.
// Store host aliases/paths only; credentials stay in the user's SSH agent.
import { readFrontendValue, writeFrontendValue, onFrontendValueChanged } from './frontendStorage';
import { onBackendDetached } from '../transport/backends';
import { createStore } from '../utils/store.svelte';
import { GetSSHConnection } from './bindings';
import { addErrorToast, addToast } from './toast.svelte';
import { errString } from '../utils/errors';
import { offerComputerSetup } from './computerSetup.svelte';

const KEY = 'computer-ssh';
const LIMIT = 64;
export interface ComputerSSH { target: string; binary: string }
function readProfiles(): Record<string, ComputerSSH> {
  const raw = readFrontendValue(KEY);
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
  return Object.fromEntries(Object.entries(raw).slice(-LIMIT).filter(([id, value]) => id.length <= 256
    && value && typeof value === 'object' && !Array.isArray(value)
    && typeof value.target === 'string' && value.target.length > 0 && value.target.length <= 255
    && typeof value.binary === 'string' && value.binary.length > 0 && value.binary.length <= 4096));
}

const store = createStore();
const profiles = store.raw<Readonly<Record<string, ComputerSSH>>>(readProfiles);

// Page-lifetime registries, wired once by importing this module, like the
// other per-computer stores: another window's edit and a removed computer
// both reach every reader.
onFrontendValueChanged(KEY, () => { profiles.current = readProfiles(); });
onBackendDetached(({ backendId }) => {
  if (!Object.hasOwn(profiles.current, backendId)) return;
  const next = { ...profiles.current };
  delete next[backendId];
  profiles.current = next;
  writeFrontendValue(KEY, next);
});

export function computerSSH(id: string): ComputerSSH | undefined { return profiles.current[id]; }
export function saveComputerSSH(id: string, profile: ComputerSSH): void {
  const next = { ...profiles.current };
  delete next[id];
  next[id] = { target: profile.target, binary: profile.binary };
  profiles.current = Object.fromEntries(Object.entries(next).slice(-LIMIT));
  writeFrontendValue(KEY, profiles.current);
}

// A setup the backend runs after the person agreed to it. The store, not the
// dialog, follows it to its end: a dialog closed after consent still saves
// the computer's SSH profile on success, and the outcome is toasted when no
// dialog shows it.
export type SSHSetupStatus = Awaited<ReturnType<typeof GetSSHConnection>>;
export interface SSHSetup {
  status: SSHSetupStatus;
  /** Set when reading the setup failed; `retrySSHSetup` reads it again. */
  readError: string;
  /** Whether a dialog shows this setup. */
  shown: boolean;
}

// How often a running setup is reread, and how many reads in a row may fail
// (a reconnecting transport) before the failure is shown.
export const SSH_SETUP_POLL_MS = 500;
const SSH_SETUP_READ_RETRIES = 6;

const setups = store.raw<ReadonlyMap<string, SSHSetup>>(() => new Map());
const failedReads = store.collection(new Map<string, number>());

function settled(state: string): boolean {
  return state === 'connected' || state === 'error' || state === 'canceled';
}

function put(id: string, setup: SSHSetup | null): void {
  const next = new Map(setups.current);
  if (setup) next.set(id, setup);
  else next.delete(id);
  setups.current = next;
}

/** The setup a dialog shows, by id. */
export function sshSetup(id: string): SSHSetup | undefined {
  return setups.current.get(id);
}

/** Follow a setup the backend just began, shown by the calling dialog. */
export function trackSSHSetup(status: SSHSetupStatus): void {
  put(status.id, { status, readError: '', shown: true });
  failedReads.delete(status.id);
  store.lifetime.timeout(() => void readSetup(status.id), SSH_SETUP_POLL_MS);
}

/** The dialog showing a setup closed. A running setup is still followed. */
export function releaseSSHSetup(id: string): void {
  const setup = setups.current.get(id);
  if (!setup) return;
  if (settled(setup.status.state) || setup.readError) put(id, null);
  else put(id, { ...setup, shown: false });
}

/** Read a setup again after `readError`. */
export function retrySSHSetup(id: string): void {
  const setup = setups.current.get(id);
  if (!setup || !setup.readError) return;
  failedReads.delete(id);
  put(id, { ...setup, readError: '' });
  void readSetup(id);
}

async function readSetup(id: string): Promise<void> {
  if (!setups.current.has(id)) return;
  let status: SSHSetupStatus;
  try {
    status = await GetSSHConnection(id);
  } catch (err) {
    const setup = setups.current.get(id);
    if (!setup) return;
    const failures = (failedReads.get(id) ?? 0) + 1;
    failedReads.set(id, failures);
    if (failures < SSH_SETUP_READ_RETRIES) {
      store.lifetime.timeout(() => void readSetup(id), SSH_SETUP_POLL_MS * failures);
      return;
    }
    failedReads.delete(id);
    if (!setup.shown) {
      put(id, null);
      addErrorToast(`Could not follow the SSH setup of ${setup.status.target}`, err);
      return;
    }
    put(id, { ...setup, readError: errString(err) });
    return;
  }
  const setup = setups.current.get(id);
  if (!setup) return;
  failedReads.delete(id);
  if (status.state === 'connected' && status.computerId) {
    saveComputerSSH(status.computerId, { target: status.target, binary: status.binary || 'agent-overflow' });
  }
  if (!settled(status.state)) {
    put(id, { ...setup, status });
    store.lifetime.timeout(() => void readSetup(id), SSH_SETUP_POLL_MS);
    return;
  }
  // An SSH setup is a pairing this window started, so it offers computer
  // setup once, when it settles connected.
  if (status.state === 'connected' && status.computerId) offerComputerSetup(status.computerId);
  if (setup.shown) {
    put(id, { ...setup, status });
    return;
  }
  put(id, null);
  if (status.state === 'connected') addToast('success', `Connected to ${status.target}`);
  else if (status.state === 'error') addToast('error', `Could not connect ${status.target}: ${status.error || 'the SSH setup failed'}`);
}
