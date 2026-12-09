// What a person reads when a call fails because its computer's connection
// did: one sentence that names the computer. Every `DisconnectedError` the
// transport builds for a backend carries it as its `message`, so a toast, a
// pane error and `errString` all say which computer, and the technical
// account (close code, peer reason, underlying error) stays on the error's
// `diagnostic` for Details and logs.
//
// The transport does not read the app's computer names itself (the stores
// that hold them import the transport). `src/main.ts` installs a namer at
// boot (stores/attachedBackends.svelte.ts installConnectionErrorNaming),
// the pattern ./dispatchRefusal.ts uses for its wording.
// Without one, or for a computer the namer does not know, the sentences say
// "The computer", so an entry point, worker or test that never installs a
// namer still reads as a sentence.

import type { BackendKey } from './backendKey';
import { createStore } from '../utils/store.svelte';

/**
 * Why a call could not reach its computer.
 *
 * - `unreachable`: a connection attempt failed.
 * - `offline`: attempts have already failed and none has succeeded since,
 *   so the call was refused without waiting on another.
 * - `lost`: the connection dropped while the call was outstanding.
 * - `starting`: the computer answered that it is still starting.
 * - `closed`: this page stopped using the computer's connection.
 * - `unauthorized`, `pairing-required`: the terminal refusals
 *   (./connectionRefusal.ts).
 */
export type DisconnectReason =
  | 'unreachable'
  | 'offline'
  | 'lost'
  | 'starting'
  | 'closed'
  | 'unauthorized'
  | 'pairing-required';

/** What a computer is called now, and whether it is the computer this window runs on. */
export interface ComputerName {
  readonly name: string;
  readonly local: boolean;
}

/** A computer's name now, or null when it is not known. Synchronous, free of I/O, and untracked. */
export type ComputerNamer = (backend: BackendKey) => ComputerName | null;

const NAMELESS = 'The computer';
const LOCAL = 'This computer';

// The name is always the sentence's subject, so a name like "This computer"
// reads correctly without case rewriting. The computer this window runs on
// is "This computer", and it is never "offline": it is there, and its
// Agent Overflow is not answering.
const SENTENCES: Record<DisconnectReason, (name: string, local: boolean) => string> = {
  unreachable: (name, local) => (local ? `${name} is not responding.` : `${name} is unreachable.`),
  offline: (name, local) => (local ? `${name} is not responding.` : `${name} is offline.`),
  lost: (name) => `${name} disconnected before answering.`,
  starting: (name) => `${name} is still starting.`,
  closed: (name) => `${name} is no longer connected.`,
  unauthorized: (name) => `${name} did not accept this browser's sign-in. Open a new link from Agent Overflow on that computer.`,
  'pairing-required': (name) => `${name} needs this device to be paired with it. Open a pairing link on this device.`,
};

// A test that installs its own namer, or none, leaves the next test the
// app's again (testResets.ts installs it before each test that loads it).
const store = createStore();
const namer = store.value<ComputerNamer | null>(() => null);

/** Installed once at boot by `src/main.ts`; null uninstalls (tests). */
export function installComputerNamer(next: ComputerNamer | null): void {
  namer.current = next;
}

/**
 * The sentence for a call to `backend` that failed for `reason`. Never
 * throws: a namer that fails or knows no name leaves "The computer".
 */
export function disconnectSentence(reason: DisconnectReason, backend: BackendKey): string {
  const { name, local } = computerName(backend);
  return SENTENCES[reason](name, local);
}

/**
 * The sentence for a computer none of whose verified addresses answered a
 * route check (./computerRoutes.ts): the cause a failed connection attempt
 * carries, and what a transfer that never left reads.
 */
export function noVerifiedRouteSentence(backend: BackendKey): string {
  return noVerifiedRouteFor(computerName(backend).name);
}

/** The same sentence for a computer known by `name` alone (a pairing not yet attached). */
export function noVerifiedRouteFor(name: string): string {
  return `${name.trim() || NAMELESS} did not answer at any verified address.`;
}

function computerName(backend: BackendKey): ComputerName {
  const nameless = { name: NAMELESS, local: false };
  const lookup = namer.current;
  if (lookup === null) return nameless;
  try {
    const known = lookup(backend);
    if (known?.local) return { name: LOCAL, local: true };
    const name = known?.name.trim();
    return name ? { name, local: false } : nameless;
  } catch (err) {
    console.error('transport: computer name lookup failed', err);
    return nameless;
  }
}
