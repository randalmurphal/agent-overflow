// In-app APK updates for the sideloaded phone app (ApkUpdatePlugin.java,
// mobile/AGENTS.md § APK updates).
//
// The phone polls nothing. Each paired computer's hello carries the
// `shellBuild` released with its `bundleVersion` (mobile/shell-build.txt),
// and the APK at that release is the one to offer when its build is newer
// than the installed `versionCode`. Only a published release names an APK:
// a development or prerelease build has none, so it is never offered.
// Among several computers the newest release wins and home breaks ties,
// the order the bundle updater picks its source by (bundleSync.ts).
//
// The page names the release version and nothing else; the plugin builds
// the GitHub URL itself, streams the APK into Android's PackageInstaller,
// and publishes its process-scoped flow as `state` events, which this
// module mirrors into the store. A page that reloads mid-update reads the
// flow again from `state()`. Every step starts from a tap
// (stores/apkUpdate.svelte.ts).

import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import type { TransportHello } from '../transport/wsClient';
import { onBackendHelloChange } from '../stores/transportStatus.svelte';
import {
  apkOffer,
  apkUpdatePhase,
  setApkOffer,
  setApkUpdateDriver,
  setApkUpdatePhase,
  setApkUpdateProgress,
  type ApkOffer,
  type ApkUpdatePhase,
} from '../stores/apkUpdate.svelte';
import { errString } from '../utils/errors';
import { pickBundleSource } from './bundleSync';
import { isNativeShell } from './platform';
import { apkUpdatePlugin, type ApkFlowState, type ApkUpdatePlugin, type ApkUpdateState } from './plugins';

/** A computer whose release published an APK, flattened out of its hello. */
export interface ApkCandidate {
  backend: BackendKey;
  backendName: string;
  bundleId: string;
  bundleVersion: string;
  shellBuild: number;
}

// Mirrors ApkRelease.RELEASE: the plugin refuses anything else.
const PUBLISHED_RELEASE = /^(0|[1-9]\d{0,8})\.(0|[1-9]\d{0,8})\.(0|[1-9]\d{0,8})$/;

/** Whether `version` names a published release with an APK. */
export function isPublishedRelease(version: string): boolean {
  return PUBLISHED_RELEASE.test(version);
}

/** One computer's hello as a candidate, or null when it offers no APK. */
export function apkCandidateFrom(backend: BackendKey, hello: TransportHello | null | undefined): ApkCandidate | null {
  if (!hello || hello.bundleId === '' || hello.shellBuild <= 0 || !isPublishedRelease(hello.bundleVersion)) return null;
  return {
    backend,
    backendName: hello.backendName,
    bundleId: hello.bundleId,
    bundleVersion: hello.bundleVersion,
    shellBuild: hello.shellBuild,
  };
}

/**
 * The APK to offer: among computers advertising a build strictly newer than
 * `versionCode`, the newest release (home breaks ties). Null when the
 * installed build is unknown (0), which never authorizes an update.
 */
export function pickApkOffer(candidates: readonly ApkCandidate[], versionCode: number): ApkOffer | null {
  if (!(versionCode > 0)) return null;
  const best = pickBundleSource(candidates.filter((candidate) => candidate.shellBuild > versionCode));
  if (best === null) return null;
  return {
    version: best.bundleVersion,
    shellBuild: best.shellBuild,
    backendName: best.backendName.trim() || (best.backend === HOME_BACKEND ? 'this computer' : 'a paired computer'),
  };
}

export interface ApkUpdaterDeps {
  plugin: () => Promise<ApkUpdatePlugin | null>;
  onHello: (listener: (backend: BackendKey, hello: TransportHello | null | undefined) => void) => () => void;
}

const ACTIVE: ReadonlySet<ApkUpdatePhase> = new Set(['downloading', 'installing', 'confirm']);

/** Mirror one reading of the native flow into the store. */
function applyFlow(flow: ApkFlowState): void {
  switch (flow.phase) {
    case 'downloading':
      if (apkUpdatePhase() !== 'downloading') setApkUpdatePhase('downloading');
      setApkUpdateProgress(flow.written, flow.total);
      return;
    case 'installing':
    case 'confirm':
      setApkUpdatePhase(flow.phase);
      return;
    case 'idle':
      if (flow.outcome === 'failed') setApkUpdatePhase('error', flow.message || 'The update failed.');
      // Idle with no outcome is a reading, not an ending: it clears only a
      // phase the page still thinks is running (a page that reloaded and
      // missed the end), never a permission prompt or an error shown.
      else if (flow.outcome === 'canceled' || ACTIVE.has(apkUpdatePhase())) setApkUpdatePhase('idle');
      return;
  }
}

function codeOf(err: unknown): unknown {
  return (err as { code?: unknown } | null)?.code;
}

/** The driver, over its two seams so a test can stand in for both. */
export function createApkUpdater(deps: ApkUpdaterDeps): { start(): Promise<() => void>; stop(): void } {
  const candidates = new Map<BackendKey, ApkCandidate>();
  let generation = 0;
  let teardown: (() => void)[] = [];

  function stop(): void {
    generation++;
    for (const cancel of teardown) cancel();
    teardown = [];
    candidates.clear();
    setApkUpdateDriver(null, null);
  }

  async function start(): Promise<() => void> {
    stop();
    const launch = generation;
    const current = () => launch === generation;
    const plugin = await deps.plugin();
    // No plugin: an APK built before in-app updates, which cannot update
    // itself. The phone card says so (installedApk() stays null).
    if (!current() || plugin === null) return () => {};
    // The release a permission prompt was raised for: the update the person
    // asked for continues with exactly that release when they come back.
    let awaitingPermission = '';

    async function refresh(): Promise<void> {
      try {
        const flow = await plugin!.state();
        if (current()) applyFlow(flow);
      } catch (err) {
        if (current()) setApkUpdatePhase('error', `The phone app did not answer: ${errString(err)}`);
      }
    }

    async function install(version: string): Promise<void> {
      if (!current() || ACTIVE.has(apkUpdatePhase())) return;
      setApkUpdatePhase('downloading');
      try {
        await plugin!.install({ version });
        // Normally the plugin's own events have moved on already.
        if (current() && apkUpdatePhase() === 'downloading') setApkUpdatePhase('installing');
      } catch (err) {
        if (!current()) return;
        const code = codeOf(err);
        if (code === 'permission-needed') {
          awaitingPermission = version;
          setApkUpdatePhase('permission-needed');
        } else if (code === 'busy' || code === 'cancelled') {
          await refresh();
        } else if (apkUpdatePhase() === 'downloading') {
          // A failure the plugin's terminal event has not already shown.
          setApkUpdatePhase('error', errString(err));
        }
      }
    }

    async function cancel(): Promise<void> {
      const phase = apkUpdatePhase();
      if (!current() || (phase !== 'downloading' && phase !== 'confirm')) return;
      try {
        await plugin!.cancel();
      } catch (err) {
        if (current()) setApkUpdatePhase('error', `The update could not be cancelled: ${errString(err)}`);
        return;
      }
      // Reconcile with what the plugin has now: after a page reload the
      // download this page shows may already have ended.
      if (current()) await refresh();
    }

    async function confirm(): Promise<void> {
      if (!current() || apkUpdatePhase() !== 'confirm') return;
      try {
        await plugin!.confirmInstall();
      } catch (err) {
        if (!current()) return;
        if (codeOf(err) === 'not-waiting') await refresh();
        else setApkUpdatePhase('error', errString(err));
      }
    }

    async function allowInstalls(): Promise<void> {
      const version = awaitingPermission || apkOffer()?.version || '';
      if (!current() || version === '') return;
      try {
        const { canRequestInstalls } = await plugin!.openInstallSettings();
        if (!current()) return;
        // The person came back having allowed it: carry on with the release
        // they asked for, even if the offer moved meanwhile.
        if (canRequestInstalls) {
          awaitingPermission = '';
          setApkUpdatePhase('idle');
          await install(version);
        } else {
          setApkUpdatePhase('permission-needed');
        }
      } catch (err) {
        if (current()) setApkUpdatePhase('error', errString(err));
      }
    }

    let state: ApkUpdateState;
    try {
      state = await plugin.state();
    } catch (err) {
      console.warn('apkUpdate: the native plugin did not answer', err);
      return () => {};
    }
    if (!current()) return () => {};
    try {
      const handle = await plugin.addListener('state', (flow) => {
        if (current()) applyFlow(flow);
      });
      teardown.push(() => void handle.remove().catch((err: unknown) => console.warn('apkUpdate: a listener did not detach', err)));
    } catch (err) {
      console.warn('apkUpdate: the native plugin did not accept a listener', err);
      if (current()) stop();
      return () => {};
    }
    if (!current()) return () => {};

    setApkUpdateDriver({ install, cancel, allowInstalls, confirm }, { versionCode: state.versionCode, versionName: state.versionName });
    // Resume what the plugin still has in flight after a page reload.
    applyFlow({ ...state, outcome: '', message: '' });
    const versionCode = state.versionCode;
    teardown.push(deps.onHello((backend, hello) => {
      const candidate = apkCandidateFrom(backend, hello);
      if (candidate === null) candidates.delete(backend);
      else candidates.set(backend, candidate);
      const all = [...candidates.values()];
      setApkOffer(pickApkOffer(all, versionCode), versionCode > 0 && all.length > 0);
    }));
    return () => { if (current()) stop(); };
  }

  return { start, stop };
}

const updater = createApkUpdater({ plugin: apkUpdatePlugin, onHello: onBackendHelloChange });

/** Called once by `native/boot.ts` on a paired shell. Inert elsewhere. */
export async function startApkUpdate(): Promise<() => void> {
  if (!isNativeShell()) return () => {};
  return await updater.start();
}
