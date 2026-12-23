// The phone app's own APK update, as Settings → Updates and the transport
// strip show it. `native/apkUpdate.ts` is the only writer: it reads the
// installed build, picks the APK a paired computer advertises, and mirrors
// the native plugin's update flow. Components read here and act through the
// actions it installs, so nothing outside the shell's lazily loaded native
// code imports the plugin.
//
// New shells can cache an update automatically. Only a tap starts installation.

import { createStore } from '../utils/store.svelte';

/**
 * - `permission-needed`: Android's "Install unknown apps" is off for this
 *   app; the person must allow it in Settings first.
 * - `installing`: the APK is committed and Android is installing it.
 * - `confirm`: Android needs the person to confirm, and is holding the
 *   session until they do or cancel.
 */
export type ApkUpdatePhase = 'idle' | 'permission-needed' | 'downloading' | 'installing' | 'confirm' | 'error';

export interface InstalledApk {
  readonly versionCode: number;
  readonly versionName: string;
}

/** A newer APK a paired computer's release published. */
export interface ApkOffer {
  readonly version: string;
  readonly shellBuild: number;
  readonly ready?: boolean;
  readonly backendName: string;
}

export interface ApkProgress {
  readonly written: number;
  /** 0 when the server named no size. */
  readonly total: number;
}

/** What the native driver does on a tap. None of these reject. */
export interface ApkUpdateActions {
  install(offer: ApkOffer): Promise<void>;
  checkMain?(): Promise<void>;
  cancel(): Promise<void>;
  allowInstalls(): Promise<void>;
  confirm(): Promise<void>;
}

const NO_PROGRESS: ApkProgress = { written: 0, total: 0 };

const store = createStore();
const installed = store.raw<InstalledApk | null>(() => null);
const offer = store.raw<ApkOffer | null>(() => null);
type MainCheck = 'off' | 'manual' | 'checking' | 'checked' | 'unavailable';
const mainCheck = store.state<MainCheck>(() => 'off');

// Whether a connected computer advertised an APK build at all: only then
// can the card say this phone is up to date.
const advertised = store.state(() => false);
const phase = store.state<ApkUpdatePhase>(() => 'idle');
const progress = store.raw<ApkProgress>(() => NO_PROGRESS);
const error = store.state(() => '');
const actions = store.value<ApkUpdateActions | null>(() => null);

export function mainApkCheck(): MainCheck {
  return mainCheck.current;
}

export function setMainApkCheck(next: MainCheck): void {
  mainCheck.current = next;
}

export async function checkMainApk(): Promise<void> {
  await actions.current?.checkMain?.();
}

/** The installed APK, or null when this app cannot update itself (a
 *  browser, or an APK built before in-app updates). Reactive. */
export function installedApk(): InstalledApk | null {
  return installed.current;
}

/** The APK to offer, or null. Reactive. */
export function apkOffer(): ApkOffer | null {
  return offer.current;
}

export function apkOfferLabel(): string {
  const next = offer.current;
  if (!next) return '';
  return next.version.startsWith('main.') ? `Android build ${next.shellBuild}` : next.version;
}

/** Whether a connected computer advertised the APK its release published. */
export function apkBuildAdvertised(): boolean {
  return advertised.current;
}

export function apkUpdatePhase(): ApkUpdatePhase {
  return phase.current;
}

export function apkUpdateProgress(): ApkProgress {
  return progress.current;
}

/** The failure to show while the phase is `error`; Android's own words
 *  for an installer failure. */
export function apkUpdateError(): string {
  return error.current;
}

/** Install the offered release; a no-op without one. */
export function installApkUpdate(): void {
  if (offer.current) void actions.current?.install(offer.current);
}

export function cancelApkUpdate(): void {
  void actions.current?.cancel();
}

export function allowApkInstalls(): void {
  void actions.current?.allowInstalls();
}

export function confirmApkUpdate(): void {
  void actions.current?.confirm();
}

// ---- Written by native/apkUpdate.ts only ----

/** Install the driver, or remove it (null) with everything it published. */
export function setApkUpdateDriver(next: ApkUpdateActions | null, apk: InstalledApk | null): void {
  actions.current = next;
  installed.current = next === null ? null : apk;
  if (next === null) {
    offer.current = null;
    advertised.current = false;
    mainCheck.current = 'off';
    setApkUpdatePhase('idle');
  }
}

/**
 * The offer, and whether any connected computer advertised a build. An
 * error about an offer that is gone has nothing left to retry, so it clears.
 */
export function setApkOffer(next: ApkOffer | null, anyAdvertised: boolean): void {
  advertised.current = anyAdvertised;
  if (next === null && phase.current === 'error') setApkUpdatePhase('idle');
  offer.current = next;
}

/** Move to `next`; `message` is kept only for `error`. Progress resets
 *  whenever a download starts or ends. */
export function setApkUpdatePhase(next: ApkUpdatePhase, message = ''): void {
  if (next !== 'downloading' || phase.current !== 'downloading') progress.current = NO_PROGRESS;
  phase.current = next;
  error.current = next === 'error' ? message : '';
}

export function setApkUpdateProgress(written: number, total: number): void {
  if (phase.current !== 'downloading') return;
  progress.current = { written, total: total > 0 ? total : 0 };
}
