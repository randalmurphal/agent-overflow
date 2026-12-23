// Stable APKs come from release hellos. A development computer opts the
// phone into the signed main APK, independently of web bundle selection.
// Only the plugin knows download URLs. Preparation never starts an install.

import { clientLease, onClientLeaseChange } from '../transport/lease';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import type { TransportHello } from '../transport/wsClient';
import { onBackendHelloChange } from '../stores/transportStatus.svelte';
import {
  apkOffer,
  apkUpdatePhase,
  setApkOffer,
  setMainApkCheck,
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

// Mirrors ApkRelease.RELEASE.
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
 * `versionCode`, the highest build (release and home break ties). Null when the
 * installed build is unknown (0), which never authorizes an update.
 */
export function pickApkOffer(candidates: readonly ApkCandidate[], versionCode: number): ApkOffer | null {
  if (!(versionCode > 0)) return null;
  const highest = candidates.reduce((build, candidate) => Math.max(build, candidate.shellBuild), versionCode);
  if (highest <= versionCode) return null;
  const best = pickBundleSource(candidates.filter((candidate) => candidate.shellBuild === highest));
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
    if (!current()) return () => {};
    const developers = new Set<BackendKey>();
    function updateDeveloper(backend: BackendKey, hello: TransportHello | null | undefined): void {
      const match = /^(.*)-dev\.\d+$/.exec(hello?.bundleVersion ?? '');
      if (hello?.bundleId && hello.shellBuild > 0 && match && isPublishedRelease(match[1])) developers.add(backend);
      else developers.delete(backend);
    }
    if (!plugin) {
      teardown.push(deps.onHello((backend, hello) => {
        updateDeveloper(backend, hello);
        setMainApkCheck(developers.size ? 'manual' : 'off');
      }));
      return () => { if (current()) stop(); };
    }
    let awaitingPermission: ApkOffer | null = null;

    async function refresh(): Promise<void> {
      try {
        const flow = await plugin!.state();
        if (current()) applyFlow(flow);
      } catch (err) {
        if (current()) setApkUpdatePhase('error', `The phone app did not answer: ${errString(err)}`);
      }
    }

    async function install(offer: ApkOffer): Promise<void> {
      if (!current() || ACTIVE.has(apkUpdatePhase())) return;
      setApkUpdatePhase('downloading');
      try {
        await plugin!.install(state.canPrepare ? target(offer) : { version: offer.version });
        // Normally the plugin's own events have moved on already.
        if (current() && apkUpdatePhase() === 'downloading') setApkUpdatePhase('installing');
      } catch (err) {
        if (!current()) return;
        const code = codeOf(err);
        if (code === 'permission-needed') {
          awaitingPermission = offer;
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
      const offer = awaitingPermission ?? apkOffer();
      if (!current() || !offer) return;
      try {
        const { canRequestInstalls } = await plugin!.openInstallSettings();
        if (!current()) return;
        // The person came back having allowed it: carry on with the release
        // they asked for, even if the offer moved meanwhile.
        if (canRequestInstalls) {
          awaitingPermission = null;
          setApkUpdatePhase('idle');
          await install(offer);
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
      const remove = () => void handle.remove().catch((err: unknown) => console.warn('apkUpdate: a listener did not detach', err));
      if (!current()) remove();
      else teardown.push(remove);
    } catch (err) {
      console.warn('apkUpdate: the native plugin did not accept a listener', err);
      if (current()) stop();
      return () => {};
    }
    if (!current()) return () => {};

    const { versionCode, canPrepare } = state;
    let mainCode = 0;
    let unavailable = false;
    let checking = false;
    let retryAt = 0;
    let preparing = false;
    let attempted = '';
    let prepared = '';
    let retryOnResume = false;

    function target(offer: ApkOffer) {
      return { version: offer.version, versionCode: offer.shellBuild };
    }

    function select(): void {
      const all = [...candidates.values()];
      let offer = pickApkOffer(all, versionCode);
      if (developers.size && versionCode > 0 && mainCode > (offer?.shellBuild ?? versionCode)) {
        offer = { version: `main.${mainCode}`, shellBuild: mainCode, backendName: 'main' };
      }
      if (offer && prepared === offer.version) offer = { ...offer, ready: true };
      if (apkUpdatePhase() === 'error' && apkOffer()?.version !== offer?.version) setApkUpdatePhase('idle');
      setApkOffer(offer, versionCode > 0 && (developers.size ? mainCode > 0 && !unavailable : all.length > 0));
      // Coalesce the synchronous replay of already connected computers.
      if (canPrepare && offer && !checking && !preparing && attempted !== offer.version) void prepare(offer);
    }

    async function prepare(offer: ApkOffer): Promise<void> {
      await Promise.resolve();
      if (!current() || preparing || checking || apkOffer()?.version !== offer.version ||
          attempted === offer.version || apkUpdatePhase() !== 'idle' || clientLease() !== 'active') return;
      preparing = true;
      prepared = '';
      attempted = offer.version;
      retryOnResume = false;
      setApkUpdatePhase('downloading');
      try {
        await plugin!.prepare(target(offer));
        prepared = offer.version;
        if (current() && apkUpdatePhase() === 'downloading') setApkUpdatePhase('idle');
      } catch (err) {
        if (!current()) return;
        if (codeOf(err) === 'busy' || codeOf(err) === 'cancelled') await refresh();
        else {
          console.warn('apkUpdate: background download failed', err);
          retryOnResume = true;
          setApkUpdatePhase('idle');
        }
      } finally {
        preparing = false;
        if (current()) select();
      }
    }

    async function checkMain(force = true): Promise<void> {
      if (!current() || !developers.size || !canPrepare || versionCode <= 0 || checking ||
          clientLease() !== 'active' || (!force && Date.now() < retryAt)) return;
      checking = true;
      setMainApkCheck('checking');
      try {
        const { versionCode: latest } = await plugin!.mainBuild();
        if (latest > 0) mainCode = latest;
        unavailable = !latest;
      } catch (err) {
        console.warn('apkUpdate: main build unavailable', err);
        unavailable = true;
      } finally {
        retryAt = Date.now() + (unavailable ? 5 : 60) * 60_000;
        checking = false;
        if (current()) evaluate();
      }
    }

    function evaluate(): void {
      if (!developers.size) setMainApkCheck('off');
      else if (!canPrepare || versionCode <= 0) setMainApkCheck('manual');
      else {
        void checkMain(false);
        setMainApkCheck(checking ? 'checking' : unavailable || !mainCode ? 'unavailable' : 'checked');
      }
      select();
    }

    setApkUpdateDriver({
      install, cancel, allowInstalls, confirm, checkMain,
    }, { versionCode, versionName: state.versionName });
    applyFlow({ ...state, outcome: '', message: '' });
    teardown.push(deps.onHello((backend, hello) => {
      updateDeveloper(backend, hello);
      const candidate = apkCandidateFrom(backend, hello);
      if (candidate === null) candidates.delete(backend);
      else candidates.set(backend, candidate);
      evaluate();
    }));
    teardown.push(onClientLeaseChange((lease) => {
      if (lease !== 'active') return;
      if (retryOnResume) attempted = '';
      evaluate();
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
