// Read-aloud in OpenAI voices per computer: whether a computer reads
// replies aloud with its API key, in which voices, and the fetch of one
// section's audio from it.
//
// A computer is asked from a mount boundary (the thread surface while
// read-aloud is on here, Settings > Voice for its computer), never from a
// getter. A Settings > Voice change there re-reads it, as does this window
// coming back into view, because the key file changes outside the app.

import { SvelteMap } from 'svelte/reactivity';
import { MintReadAloudTicket, ReadAloudSource, ReleaseReadAloudTicket, type ReadAloudSourceStatus, type ReadAloudVoice } from './bindings';
import { onBackendDetached, withBackendTarget } from '../transport/backends';
import { fetchTicketedBytes, TransferRefusedError } from '../transport/attachmentTransfer';
import { TransportError } from '../transport/wsClient';
import { hasScope } from '../transport/scopes';
import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import type { BackendKey } from '../transport/backendKey';
import type { FetchClip } from '../native/clipSpeech';
import { createLifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';

/** The mint's refusal code when the computer's switch is off or was
 * written since: `internal/readaloud` `OffCode`. */
export const READ_ALOUD_OFF_CODE = 'read_aloud_api_off';

/** The speech route's status for the same cause, a ticket revoked by a
 * write to the switch included (`internal/app/app_read_aloud.go`). */
export const READ_ALOUD_OFF_STATUS = 403;

/** Whether an OpenAI reading failed because its computer's switch is off
 * or was written. */
export function isReadAloudSwitchedOff(err: unknown): boolean {
  return (err instanceof TransportError && err.code === READ_ALOUD_OFF_CODE)
    || (err instanceof TransferRefusedError && err.status === READ_ALOUD_OFF_STATUS);
}

const store = createStore();
// What each computer answered once asked, absent until then.
const sources = store.collection(new SvelteMap<BackendKey, ReadAloudSourceStatus>());
// Each computer's newest read, an identity so a read begun before a reset
// never matches one begun after it; only the newest read applies.
const generations = store.collection(new Map<BackendKey, object>());

const NO_VOICES: readonly ReadAloudVoice[] = [];

/** Whether `backend` reads aloud in OpenAI voices now; false until known. */
export function readAloudSourceAvailable(backend: BackendKey): boolean {
  return sources.get(backend)?.available ?? false;
}

/** The OpenAI voices `backend` reads in while available; none otherwise. */
export function readAloudSourceVoices(backend: BackendKey): readonly ReadAloudVoice[] {
  const source = sources.get(backend);
  return source?.available ? source.voices : NO_VOICES;
}

/** Every OpenAI voice `backend` names, whether or not its switch is on;
 * none until known. */
export function readAloudSourceVoiceNames(backend: BackendKey): readonly ReadAloudVoice[] {
  return sources.get(backend)?.voices ?? NO_VOICES;
}

/** Ask `backend` again; the newest answer wins. A caller without
 * permission to operate threads there asks nothing. */
export async function refreshReadAloudSource(backend: BackendKey): Promise<void> {
  const generation = {};
  generations.set(backend, generation);
  if (!hasScope('threads:operate', backend)) {
    sources.delete(backend);
    return;
  }
  try {
    const answer = await withBackendTarget(backend, () => ReadAloudSource());
    if (generations.get(backend) === generation) sources.set(backend, answer);
  } catch (err) {
    if (generations.get(backend) === generation && !isPassiveConnectionFailure(err)) {
      reportFrontendDiagnostic('read aloud: could not read whether this computer offers OpenAI voices', err instanceof Error ? err.message : '');
    }
  }
}

/** The switch changed on `backend`: re-read a computer someone has asked
 * about, including one whose first answer has not arrived. */
export function applyReadAloudSourceChanged(backend: BackendKey): void {
  if (generations.has(backend)) void refreshReadAloudSource(backend);
}

/** Re-read every computer asked about when this window comes back into
 * view. Installed once, from App.svelte. */
export function installReadAloudSourceRefresh(): () => void {
  if (typeof window === 'undefined' || typeof document === 'undefined') return () => {};
  const refresh = (): void => {
    if (document.visibilityState !== 'visible') return;
    for (const backend of generations.keys()) void refreshReadAloudSource(backend);
  };
  const life = createLifetime();
  life.listen(window, 'focus', refresh);
  life.listen(document, 'visibilitychange', refresh);
  return life.dispose;
}

// Permanent wiring: a detached computer's answers go with it.
onBackendDetached(({ backendId }) => {
  sources.delete(backendId);
  generations.delete(backendId);
  releasing.delete(backendId);
});

// Sections given back to each computer whose release has not been answered
// yet. A fetch there waits for them, so the computer has freed what a skip
// abandoned before the fetch asks for a synthesis slot.
const releasing = store.collection(new Map<BackendKey, Set<Promise<void>>>());

function giveBack(backend: BackendKey, url: string): void {
  const sent = (async () => {
    try {
      await withBackendTarget(backend, () => ReleaseReadAloudTicket(url));
    } catch (err) {
      if (!isPassiveConnectionFailure(err)) {
        reportFrontendDiagnostic('read aloud: could not give back a section this reading skipped', err instanceof Error ? err.message : '');
      }
    }
  })();
  let pending = releasing.get(backend);
  if (!pending) releasing.set(backend, (pending = new Set()));
  pending.add(sent);
  void sent.then(() => {
    pending.delete(sent);
    if (pending.size === 0 && releasing.get(backend) === pending) releasing.delete(backend);
  });
}

/** Fetches one section's audio from `backend`: the text is admitted
 * there, then its ticketed URL is spent once. A section abandoned before
 * its audio arrives is given back, so a quick skip frees its place and its
 * synthesis slot on the computer at once. A failure's message is the
 * computer's reason; `isReadAloudSwitchedOff` tells its switch apart. */
export function readAloudClipFetcher(backend: BackendKey): FetchClip {
  return async (text, voice, signal) => {
    const url = await withBackendTarget(backend, () => MintReadAloudTicket(text, voice));
    const abandon = (): void => giveBack(backend, url);
    if (signal.aborted) abandon();
    signal.throwIfAborted();
    signal.addEventListener('abort', abandon, { once: true });
    try {
      const pending = releasing.get(backend);
      if (pending) await Promise.all(pending);
      signal.throwIfAborted();
      return await fetchTicketedBytes(backend, url, null, signal);
    } finally {
      signal.removeEventListener('abort', abandon);
    }
  };
}
