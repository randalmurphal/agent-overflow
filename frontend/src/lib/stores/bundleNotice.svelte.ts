// Bundle-sync notices describe actionable state: a verified newer release
// awaiting restart, or a release requiring a newer APK. Cancelling the native
// pending selection clears its notice. Dismissal lasts while that selection
// remains staged; reconnects must not show the same notice again.
//
// The bundle updater (native/bundleSync.ts) is the only writer, and what it
// has confirmed is published here as reactive `bundleUpdate`: a release
// downloading, one staged for the next start, or neither. Refusal wording
// (stores/versionMismatch.ts) and the mismatch banner
// (stores/protocolMismatchBanner.ts) read it.

import { clampString } from '../transport/frames';
import { createStore } from '../utils/store.svelte';

// A backend's display name is its hostname, which nothing here controls.
// Clamped so a long one cannot push the banner's own sentence out of a
// one-line strip.
const MACHINE_NAME_MAX = 60;

const store = createStore();
const notice = store.state(() => '');
// Whether `notice` is the too-old sentence, beside which the strip offers an
// APK update when a paired computer advertises one (stores/apkUpdate.svelte.ts).
const tooOld = store.state(() => false);

/** What the bundle updater has confirmed about the next release. */
export type BundleUpdate =
  | { readonly kind: 'none' }
  | { readonly kind: 'downloading' | 'ready'; readonly version: string };

const NO_UPDATE: BundleUpdate = { kind: 'none' };

// A release staged for the next start keeps dismissal stable until the
// pending update is cancelled. Reactive so protocolMismatchBanner updates
// live as bundleSync progresses none -> downloading -> ready.
const update = store.raw<BundleUpdate>(() => NO_UPDATE);

/**
 * The native pending selection was cancelled, or is being: no restart
 * loads it, so neither the notice nor a remedy may promise one.
 */
export function clearBundleNotice(): void {
  update.current = NO_UPDATE;
  setNotice('', false);
}

function setNotice(sentence: string, isTooOld: boolean): void {
  notice.current = sentence;
  tooOld.current = isTooOld;
}

/** What the bundle updater has confirmed about the next release. Reactive. */
export function bundleUpdate(): BundleUpdate {
  return update.current;
}

/** The updater started fetching release `version`. */
export function noteBundleDownloading(version: string): void {
  if (update.current.kind === 'ready') return;
  update.current = { kind: 'downloading', version };
}

/** The fetch ended without staging anything. */
export function noteBundleDownloadStopped(): void {
  if (update.current.kind === 'downloading') update.current = NO_UPDATE;
}

/** The sentence to show, or '' when there is nothing to say. Reactive. */
export function getBundleNotice(): string {
  return notice.current;
}

/** Whether the notice shown says this APK is too old. Reactive. */
export function isBundleNoticeTooOld(): boolean {
  return tooOld.current;
}

/**
 * A bundle of release `version` is downloaded, verified and staged. The
 * next cold start picks it up; nothing else is required and nothing is
 * interrupted.
 */
export function noteBundleReady(version: string): void {
  const told = update.current.kind === 'ready';
  update.current = { kind: 'ready', version };
  if (told) return;
  setNotice('A newer Agent Overflow is ready. It loads the next time the app starts.', false);
}

/**
 * The person has read the sentence. It re-appears next launch if the
 * staged bundle still has not been adopted, which is the right nag rate:
 * once per launch, never once per minute. The staged release survives so
 * a later floor refusal still cannot replace what dismissal cleared.
 */
export function dismissBundleNotice(): void {
  setNotice('', false);
}

export function noteBundleTooOld(machineName: string): void {
  if (update.current.kind === 'ready') return;
  const machine = clampString(machineName.trim() || 'this backend', MACHINE_NAME_MAX);
  setNotice(`This app is too old for ${machine}. Install a newer Agent Overflow on this phone.`, true);
}
